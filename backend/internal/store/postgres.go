package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var vmNameSanitizer = regexp.MustCompile(`[^a-z0-9-]+`)

type Postgres struct {
	pool *pgxpool.Pool
}

func NewPostgres(databaseURL string) (*Postgres, error) {
	if databaseURL == "" {
		return nil, errors.New("database URL is required")
	}
	pool, err := pgxpool.New(context.Background(), databaseURL)
	if err != nil {
		return nil, err
	}
	return &Postgres{pool: pool}, nil
}

func (p *Postgres) Close() {
	if p == nil || p.pool == nil {
		return
	}
	p.pool.Close()
}

func (p *Postgres) Ping(ctx context.Context) error {
	if p == nil || p.pool == nil {
		return errors.New("postgres pool is not configured")
	}
	return p.pool.Ping(ctx)
}

func (p *Postgres) ApplySchema(ctx context.Context) error {
	if p == nil || p.pool == nil {
		return errors.New("postgres pool is not configured")
	}
	_, err := p.pool.Exec(ctx, `
-- Machine types were called flavors before the console glossary: rename the old table and column in place.
DO $$ BEGIN
  IF to_regclass('flavors') IS NOT NULL AND to_regclass('machine_types') IS NULL THEN
    ALTER TABLE flavors RENAME TO machine_types;
    ALTER INDEX IF EXISTS flavors_name_lower RENAME TO machine_types_name_lower;
  END IF;
  IF EXISTS (SELECT 1 FROM information_schema.columns
             WHERE table_schema = current_schema() AND table_name = 'virtual_machines' AND column_name = 'flavor_id') THEN
    ALTER TABLE virtual_machines RENAME COLUMN flavor_id TO machine_type_id;
  END IF;
END $$;

CREATE TABLE IF NOT EXISTS projects (
  id text PRIMARY KEY,
  name text NOT NULL,
  description text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS machine_types (
  id text PRIMARY KEY,
  name text NOT NULL,
  cpu integer NOT NULL CHECK (cpu > 0),
  memory_bytes bigint NOT NULL CHECK (memory_bytes > 0),
  root_disk_bytes bigint NOT NULL CHECK (root_disk_bytes > 0),
  enabled boolean NOT NULL DEFAULT true
);

CREATE TABLE IF NOT EXISTS images (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name text NOT NULL,
  os_type text NOT NULL,
  source_url text NOT NULL,
  status text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS virtual_machines (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name text NOT NULL,
  image_id text NOT NULL REFERENCES images(id),
  machine_type_id text REFERENCES machine_types(id),
  status text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS networks (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name text NOT NULL,
  ovn_vpc_name text NOT NULL,
  status text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (project_id, name)
);

CREATE TABLE IF NOT EXISTS subnets (
  id text PRIMARY KEY,
  network_id text NOT NULL REFERENCES networks(id) ON DELETE CASCADE,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name text NOT NULL,
  cidr text NOT NULL,
  gateway text NOT NULL,
  type text NOT NULL,
  ovn_subnet_name text NOT NULL,
  nad_name text NOT NULL,
  status text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (network_id, name)
);

ALTER TABLE virtual_machines
  ADD COLUMN IF NOT EXISTS subnet_id text REFERENCES subnets(id);

-- A VM whose size the user entered has no machine type.
ALTER TABLE virtual_machines
  ALTER COLUMN machine_type_id DROP NOT NULL;
-- A VM keeps its own size, so it stays right after its machine type is resized or deleted. VMs created
-- before this take the size of their machine type.
ALTER TABLE virtual_machines
  ADD COLUMN IF NOT EXISTS cpu integer,
  ADD COLUMN IF NOT EXISTS memory_bytes bigint,
  ADD COLUMN IF NOT EXISTS root_disk_bytes bigint;
UPDATE virtual_machines v
SET cpu = m.cpu, memory_bytes = m.memory_bytes, root_disk_bytes = m.root_disk_bytes
FROM machine_types m
WHERE v.machine_type_id = m.id AND v.cpu IS NULL;
ALTER TABLE virtual_machines
  ALTER COLUMN cpu SET NOT NULL,
  ALTER COLUMN memory_bytes SET NOT NULL,
  ALTER COLUMN root_disk_bytes SET NOT NULL;

-- One row: whether users may enter a VM size themselves (직접 입력), and the largest size they may enter.
-- Off by default: projects have no quota yet, so an admin decides.
CREATE TABLE IF NOT EXISTS custom_machine_type_settings (
  singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  enabled boolean NOT NULL,
  max_cpu integer NOT NULL,
  max_memory_bytes bigint NOT NULL,
  max_root_disk_bytes bigint NOT NULL
);
INSERT INTO custom_machine_type_settings (singleton, enabled, max_cpu, max_memory_bytes, max_root_disk_bytes)
VALUES (true, false, 8, 17179869184, 107374182400)
ON CONFLICT (singleton) DO NOTHING;

-- NULL when the image is not qcow2 or could not be probed; VM creation then skips the disk size check.
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS virtual_size_bytes bigint;

-- Public images (scope 'public') belong to no project and every project can use them.
ALTER TABLE images
  ALTER COLUMN project_id DROP NOT NULL;
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS scope text NOT NULL DEFAULT 'project';
-- The seeded CirrOS image was a Platform project image before scopes existed. It becomes public and keeps
-- its ID, which existing VMs reference.
UPDATE images SET project_id = NULL, scope = 'public' WHERE id = 'platform-cirros' AND scope = 'project';
DO $$ BEGIN
  ALTER TABLE images ADD CONSTRAINT images_scope_project
    CHECK (scope IN ('public', 'project') AND (scope = 'public') = (project_id IS NULL));
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;

-- An image of known size is imported into the cluster once (cache_volume, a DataVolume) and VMs clone it.
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS cache_volume text;
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS cache_status text NOT NULL DEFAULT '';
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS status_message text NOT NULL DEFAULT '';

-- The Ubuntu seed image was seeded as Importing, a state nothing ever moved it out of. Images are Ready when
-- registered; CDI downloads them per VM.
UPDATE images SET status = 'Ready' WHERE id = 'data-ubuntu-22' AND status = 'Importing' AND cache_status = '';

-- Where an image comes from (url, upload, snapshot), whether it is a disk or an installer ISO, and the
-- firmware VMs made from it boot with. Existing images are URL disks that boot with BIOS.
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS source_kind text NOT NULL DEFAULT 'url';
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS source_snapshot_id text;
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS source_name text NOT NULL DEFAULT '';
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS format text NOT NULL DEFAULT 'disk';
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS firmware text NOT NULL DEFAULT 'bios';
-- Percent filled while the cluster reports it.
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS progress integer;
-- The smallest root disk, when it is not worked out from virtual_size_bytes: an image made from a root disk
-- fits a disk of that root disk's size.
ALTER TABLE images
  ADD COLUMN IF NOT EXISTS min_root_disk_bytes bigint;
CREATE INDEX IF NOT EXISTS images_source_snapshot_id ON images (source_snapshot_id) WHERE source_snapshot_id IS NOT NULL;

-- NULL for VPCs created before VPC CIDRs existed; their subnets are not range-checked.
ALTER TABLE networks
  ADD COLUMN IF NOT EXISTS cidr text;

-- Volumes are extra disks. Deleting a VM detaches its volumes; they stay until deleted on their own.
CREATE TABLE IF NOT EXISTS volumes (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name text NOT NULL,
  size_bytes bigint NOT NULL CHECK (size_bytes > 0),
  vm_id text REFERENCES virtual_machines(id) ON DELETE SET NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (project_id, name)
);
CREATE INDEX IF NOT EXISTS volumes_vm_id ON volumes (vm_id);

-- Snapshots are copies of volumes. They outlive the volume, so volume_id has no foreign key and the volume's
-- name and size are kept. ready_at is set the first time the cluster reports the snapshot ready.
CREATE TABLE IF NOT EXISTS snapshots (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  name text NOT NULL,
  volume_id text NOT NULL,
  volume_name text NOT NULL,
  size_bytes bigint NOT NULL CHECK (size_bytes > 0),
  ready_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (project_id, name)
);
CREATE INDEX IF NOT EXISTS snapshots_volume_id ON snapshots (volume_id);

-- Root disk snapshots name their VM instead of a volume. vm_id is cleared when the VM is deleted, since a VM
-- created again under the same name gets the same ID.
ALTER TABLE snapshots
  ADD COLUMN IF NOT EXISTS source text NOT NULL DEFAULT 'volume',
  ADD COLUMN IF NOT EXISTS vm_id text,
  ADD COLUMN IF NOT EXISTS vm_name text NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS snapshots_vm_id ON snapshots (vm_id);

-- A VM's root disk in use, and the revert of it to a snapshot under way (as for volumes).
ALTER TABLE virtual_machines
  ADD COLUMN IF NOT EXISTS root_disk_generation integer NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS revert_disk integer NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS reverting_to text,
  ADD COLUMN IF NOT EXISTS revert_error text;

-- The snapshot a volume was made from; no foreign key, since the snapshot may be deleted later.
ALTER TABLE volumes
  ADD COLUMN IF NOT EXISTS source_snapshot_id text;

-- Reverting to a snapshot makes the volume a new disk; the generation names it. reverting_to is the snapshot
-- a revert is under way to, revert_error why the last one failed, revert_disk the newest disk a revert made.
ALTER TABLE volumes
  ADD COLUMN IF NOT EXISTS disk_generation integer NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS reverting_to text,
  ADD COLUMN IF NOT EXISTS revert_error text,
  ADD COLUMN IF NOT EXISTS revert_disk integer NOT NULL DEFAULT 0;

-- What a VM runs and boots with, kept on the VM: an ISO install chooses them, and an image made from the VM reads
-- them. A VM installed from an ISO has image_id set to the install ISO; install_iso_attached says whether it is
-- still in the first CD-ROM, driver_iso_image_id is the driver ISO in the second.
ALTER TABLE virtual_machines
  ADD COLUMN IF NOT EXISTS os_type text NOT NULL DEFAULT 'linux',
  ADD COLUMN IF NOT EXISTS firmware text NOT NULL DEFAULT 'bios',
  ADD COLUMN IF NOT EXISTS install_iso_attached boolean NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS driver_iso_image_id text;
-- Like image_id, so an image delete and a VM create that picks it as driver ISO cannot both go through.
DO $$ BEGIN
  ALTER TABLE virtual_machines ADD CONSTRAINT virtual_machines_driver_iso_image_id_fkey
    FOREIGN KEY (driver_iso_image_id) REFERENCES images(id);
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;
-- VMs made before the columns take their image's values; running it again changes nothing.
UPDATE virtual_machines v SET os_type = i.os_type, firmware = i.firmware
FROM images i
WHERE i.id = v.image_id AND i.format = 'disk' AND (v.os_type, v.firmware) IS DISTINCT FROM (i.os_type, i.firmware);

-- Admins manage machine types; the defaults go into an empty catalog only, so admin edits and deletions stick.
INSERT INTO machine_types (id, name, cpu, memory_bytes, root_disk_bytes, enabled)
SELECT * FROM (VALUES
  ('small', 'Small', 1, 536870912::bigint, 2147483648::bigint, true),
  ('medium', 'Medium', 2, 2147483648::bigint, 10737418240::bigint, true),
  ('large', 'Large', 4, 4294967296::bigint, 21474836480::bigint, true)
) AS defaults (id, name, cpu, memory_bytes, root_disk_bytes, enabled)
WHERE NOT EXISTS (SELECT 1 FROM machine_types);

CREATE UNIQUE INDEX IF NOT EXISTS machine_types_name_lower ON machine_types (lower(name));

-- The IDs of deleted projects are not given out again: records of what was done in one would seem to be about the other.
CREATE TABLE IF NOT EXISTS deleted_projects (
  id text PRIMARY KEY,
  name text NOT NULL,
  deleted_at timestamptz NOT NULL DEFAULT now()
);

-- Projects and images to start with, only while there has been no project, so that what admins delete stays deleted.
WITH first AS (
  INSERT INTO projects (id, name, description)
  SELECT * FROM (VALUES
    ('platform', 'Platform', 'Shared platform engineering workspace'),
    ('data', 'Data', 'Analytics and data engineering workspace')
  ) AS defaults (id, name, description)
  WHERE NOT EXISTS (SELECT 1 FROM projects) AND NOT EXISTS (SELECT 1 FROM deleted_projects)
  RETURNING id
)
INSERT INTO images (id, project_id, name, os_type, source_url, status, scope)
SELECT * FROM (VALUES
  ('platform-cirros', NULL, 'CirrOS 0.6.2', 'linux', 'https://download.cirros-cloud.net/0.6.2/cirros-0.6.2-x86_64-disk.img', 'Ready', 'public'),
  ('data-ubuntu-22', 'data', 'Ubuntu 22.04', 'linux', 'https://cloud-images.ubuntu.com/jammy/current/jammy-server-cloudimg-amd64.img', 'Ready', 'project')
) AS defaults (id, project_id, name, os_type, source_url, status, scope)
WHERE EXISTS (SELECT 1 FROM first)
ON CONFLICT (id) DO NOTHING;
`+securityGroupSchema+seedDefaultSecurityGroups+floatingIPSchema+loadBalancerSchema+vpcDNSSchema+vmAddressSchema+containerSchema+accountSchema+kubernetesClusterSchema+kubernetesWorkerSchema+auditSchema)
	return err
}

func (p *Postgres) ListProjects(ctx context.Context) ([]domain.Project, error) {
	rows, err := p.pool.Query(ctx, `
SELECT id, name, description, created_at
FROM projects
ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []domain.Project
	for rows.Next() {
		var project domain.Project
		if err := rows.Scan(&project.ID, &project.Name, &project.Description, &project.CreatedAt); err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

func (p *Postgres) ListMachineTypes(ctx context.Context) ([]domain.MachineType, error) {
	rows, err := p.pool.Query(ctx, `
SELECT id, name, cpu, memory_bytes, root_disk_bytes, enabled
FROM machine_types
WHERE enabled = true
ORDER BY cpu, memory_bytes, root_disk_bytes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var machineTypes []domain.MachineType
	for rows.Next() {
		var machineType domain.MachineType
		if err := rows.Scan(&machineType.ID, &machineType.Name, &machineType.CPU, &machineType.MemoryBytes, &machineType.RootDiskBytes, &machineType.Enabled); err != nil {
			return nil, err
		}
		machineTypes = append(machineTypes, machineType)
	}
	return machineTypes, rows.Err()
}

func (p *Postgres) ListImages(ctx context.Context, projectID string) ([]domain.Image, error) {
	rows, err := p.pool.Query(ctx, `
SELECT `+imageSelectColumns+`
FROM images
WHERE project_id = $1 OR scope = 'public'
ORDER BY scope = 'public', created_at DESC, name`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var images []domain.Image
	for rows.Next() {
		var image domain.Image
		if err := scanImage(rows, &image); err != nil {
			return nil, err
		}
		images = append(images, image)
	}
	return images, rows.Err()
}

func (p *Postgres) ListVirtualMachines(ctx context.Context, projectID string) ([]domain.VirtualMachine, error) {
	rows, err := p.pool.Query(ctx, `
SELECT `+vmSelectColumns+`
FROM virtual_machines
WHERE project_id = $1
ORDER BY created_at DESC, name`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var vms []domain.VirtualMachine
	for rows.Next() {
		vm, err := scanVirtualMachine(rows)
		if err != nil {
			return nil, err
		}
		vms = append(vms, vm)
	}
	return vms, rows.Err()
}

const vmSelectColumns = "id, project_id, name, image_id, machine_type_id, subnet_id, status, created_at, cpu, memory_bytes, root_disk_bytes, " +
	"root_disk_generation, revert_disk, COALESCE(reverting_to, ''), COALESCE(revert_error, ''), os_type, firmware, install_iso_attached, " +
	"COALESCE(driver_iso_image_id, '')"

// scanVirtualMachine reads a row selected with vmSelectColumns.
func scanVirtualMachine(row pgx.Row) (domain.VirtualMachine, error) {
	var vm domain.VirtualMachine
	var machineTypeID, subnetID *string
	if err := row.Scan(&vm.ID, &vm.ProjectID, &vm.Name, &vm.ImageID, &machineTypeID, &subnetID, &vm.Status, &vm.CreatedAt,
		&vm.CPU, &vm.MemoryBytes, &vm.RootDiskBytes, &vm.RootDiskGeneration, &vm.RevertDisk, &vm.RevertingTo, &vm.RevertError,
		&vm.OSType, &vm.Firmware, &vm.InstallISOAttached, &vm.DriverISOImageID); err != nil {
		return domain.VirtualMachine{}, err
	}
	if machineTypeID != nil {
		vm.MachineTypeID = *machineTypeID
	}
	if subnetID != nil {
		vm.SubnetID = *subnetID
	}
	return vm, nil
}

func (p *Postgres) GetVirtualMachine(ctx context.Context, projectID string, vmID string) (domain.VirtualMachine, error) {
	return scanVirtualMachine(p.pool.QueryRow(ctx, `
SELECT `+vmSelectColumns+`
FROM virtual_machines
WHERE project_id = $1 AND id = $2`, projectID, vmID))
}

// DeleteVirtualMachine deletes a VM's record and unlinks its root disk snapshots, which stay.
func (p *Postgres) DeleteVirtualMachine(ctx context.Context, projectID string, vmID string) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	result, err := tx.Exec(ctx, `
DELETE FROM virtual_machines
WHERE project_id = $1 AND id = $2`, projectID, vmID)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.New("virtual machine not found")
	}
	if _, err := tx.Exec(ctx, `UPDATE snapshots SET vm_id = NULL WHERE project_id = $1 AND vm_id = $2`, projectID, vmID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

var (
	// ErrVirtualMachineNameTaken is returned when the project already has a VM with the same name (compared as
	// an ID). Saving over it would change the record of a VM that keeps running as it was.
	ErrVirtualMachineNameTaken = errors.New("a virtual machine with this name already exists")
	// ErrImageNotFound is returned when the image does not exist in the project.
	ErrImageNotFound = errors.New("image not found in this project")
	// ErrImageNotReady is returned when the image exists but has not finished importing.
	ErrImageNotReady = errors.New("image is not ready")
	// ErrMachineTypeNotFound is returned when the machine type does not exist or is disabled.
	ErrMachineTypeNotFound = errors.New("machine type not found")
	// ErrMachineTypeDiskTooSmall is returned when the machine type's root disk cannot hold the image.
	ErrMachineTypeDiskTooSmall = errors.New("machine type root disk is smaller than the image")
	// ErrCustomMachineTypeDisabled is returned for an entered VM size while an admin has not allowed them.
	ErrCustomMachineTypeDisabled = errors.New("entering a VM size is not allowed")
	// ErrCustomMachineTypeOutOfRange is returned for an entered VM size outside the allowed range.
	ErrCustomMachineTypeOutOfRange = errors.New("the entered VM size is out of the allowed range")
)

func (p *Postgres) CreateVirtualMachine(ctx context.Context, projectID string, input domain.CreateVirtualMachineInput) (domain.VirtualMachineProvisioningPlan, error) {
	name := strings.TrimSpace(input.Name)
	imageID := strings.TrimSpace(input.ImageID)
	machineTypeID := strings.TrimSpace(input.MachineTypeID)
	boot := input.Boot
	if boot != nil {
		if imageID != "" {
			return domain.VirtualMachineProvisioningPlan{}, errors.New("give an image ID or an install ISO, not both")
		}
		imageID = strings.TrimSpace(boot.ISO)
		if boot.OSType != "linux" && boot.OSType != "windows" {
			return domain.VirtualMachineProvisioningPlan{}, ErrImageOSTypeInvalid
		}
		if strings.TrimSpace(boot.DriverISO) == imageID {
			return domain.VirtualMachineProvisioningPlan{}, errors.New("the driver ISO must differ from the install ISO")
		}
	}
	if name == "" || imageID == "" || (machineTypeID == "") == (input.Custom == nil) {
		return domain.VirtualMachineProvisioningPlan{}, errors.New("name, image ID, and either a machine type ID or a custom size are required")
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.VirtualMachineProvisioningPlan{}, err
	}
	defer tx.Rollback(ctx)

	image, err := imageForVM(ctx, tx, projectID, imageID)
	if err != nil {
		return domain.VirtualMachineProvisioningPlan{}, err
	}
	var installISO, driverISO *domain.Image
	osType, firmware := image.OSType, image.Firmware
	if boot == nil {
		if image.Format == domain.ImageFormatISO {
			return domain.VirtualMachineProvisioningPlan{}, fmt.Errorf("image %s: %w", image.ID, ErrImageIsISO)
		}
		if image.Status != "Ready" {
			return domain.VirtualMachineProvisioningPlan{}, fmt.Errorf("image %s is %s: %w", image.ID, image.Status, ErrImageNotReady)
		}
		if image.SourceKind != domain.ImageSourceURL && image.CacheStatus != domain.ImageCacheReady {
			// No URL to download instead: the disk is cloned from the cache only.
			return domain.VirtualMachineProvisioningPlan{}, fmt.Errorf("image %s cache is %s: %w", image.ID, image.CacheStatus, ErrImageNotReady)
		}
	} else {
		if installISO, err = readyISO(image); err != nil {
			return domain.VirtualMachineProvisioningPlan{}, err
		}
		if id := strings.TrimSpace(boot.DriverISO); id != "" {
			drivers, err := imageForVM(ctx, tx, projectID, id)
			if err != nil {
				return domain.VirtualMachineProvisioningPlan{}, err
			}
			if driverISO, err = readyISO(drivers); err != nil {
				return domain.VirtualMachineProvisioningPlan{}, err
			}
		}
		// Windows installs need UEFI with Secure Boot and a TPM; Linux installers boot either way.
		osType, firmware = boot.OSType, domain.FirmwareBIOS
		if boot.OSType == "windows" {
			firmware = domain.FirmwareEFI
		}
	}

	size, err := resolveVirtualMachineSize(ctx, tx, machineTypeID, input.Custom)
	if err != nil {
		return domain.VirtualMachineProvisioningPlan{}, err
	}
	if boot == nil && image.MinRootDiskBytes != nil {
		need := *image.MinRootDiskBytes
		if image.CacheStatus == domain.ImageCacheReady {
			// The disk is cloned from the cache, and a clone cannot be smaller than its source.
			need = domain.ImageCacheBytes(need)
		}
		if size.RootDiskBytes < need {
			return domain.VirtualMachineProvisioningPlan{}, fmt.Errorf("root disk %d bytes, image %s needs %d: %w",
				size.RootDiskBytes, image.ID, need, ErrMachineTypeDiskTooSmall)
		}
	}

	subnetID := strings.TrimSpace(input.SubnetID)
	var subnet *domain.Subnet
	if subnetID != "" {
		var s domain.Subnet
		if err := tx.QueryRow(ctx, `
SELECT id, network_id, project_id, name, cidr, gateway, type, ovn_subnet_name, nad_name, status, created_at
FROM subnets
WHERE id = $1 AND project_id = $2`, subnetID, projectID).
			Scan(&s.ID, &s.NetworkID, &s.ProjectID, &s.Name, &s.CIDR, &s.Gateway, &s.Type, &s.OVNSubnetName, &s.NADName, &s.Status, &s.CreatedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.VirtualMachineProvisioningPlan{}, ErrNotFound
			}
			return domain.VirtualMachineProvisioningPlan{}, err
		}
		subnet = &s
	}

	vmID := makeVirtualMachineID(projectID, name)
	var driverISOID string
	if driverISO != nil {
		driverISOID = driverISO.ID
	}
	vm, err := scanVirtualMachine(tx.QueryRow(ctx, `
INSERT INTO virtual_machines (id, project_id, name, image_id, machine_type_id, subnet_id, status, cpu, memory_bytes, root_disk_bytes,
  os_type, firmware, install_iso_attached, driver_iso_image_id)
VALUES ($1, $2, $3, $4, $5, $6, 'Provisioning', $7, $8, $9, $10, $11, $12, $13)
RETURNING `+vmSelectColumns, vmID, projectID, name, imageID, nullableString(machineTypeID), nullableString(subnetID),
		size.CPU, size.MemoryBytes, size.RootDiskBytes, osType, firmware, installISO != nil, nullableString(driverISOID)))
	if isUniqueViolation(err) {
		return domain.VirtualMachineProvisioningPlan{}, ErrVirtualMachineNameTaken
	}
	if err != nil {
		return domain.VirtualMachineProvisioningPlan{}, err
	}
	if input.PrivateIP != "" {
		if subnet == nil {
			return domain.VirtualMachineProvisioningPlan{}, errors.New("a private IP needs a subnet")
		}
		if err := saveChosenIP(ctx, tx, vm.ID, subnet.ID, input.PrivateIP); err != nil {
			return domain.VirtualMachineProvisioningPlan{}, err
		}
	}
	var networkID string
	groupIDs := input.SecurityGroupIDs
	if subnet != nil {
		networkID = subnet.NetworkID
		if len(groupIDs) == 0 {
			id, err := defaultSecurityGroupID(ctx, tx, networkID)
			if err != nil {
				return domain.VirtualMachineProvisioningPlan{}, err
			}
			groupIDs = []string{id}
		}
	}
	groups, err := replaceAttachedGroups(ctx, tx, vmGroups, projectID, vm.ID, networkID, groupIDs)
	if err != nil {
		return domain.VirtualMachineProvisioningPlan{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.VirtualMachineProvisioningPlan{}, err
	}
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: vm,
		Image:          image,
		Subnet:         subnet,
		PrivateIP:      input.PrivateIP,
		SecurityGroups: groups,
		InstallISO:     installISO,
		DriverISO:      driverISO,
	}
	if boot == nil {
		// An installer sets up its own accounts.
		plan.CloudInit = normalizeCloudInit(input.CloudInit)
	}
	return plan, nil
}

// imageForVM reads an image the project may make VMs from: its own, or a public one.
func imageForVM(ctx context.Context, tx pgx.Tx, projectID, imageID string) (domain.Image, error) {
	var image domain.Image
	if err := tx.QueryRow(ctx, `
SELECT `+imageSelectColumns+`
FROM images
WHERE id = $1 AND (project_id = $2 OR scope = 'public')`, imageID, projectID).
		Scan(imageColumns(&image)...); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Image{}, ErrImageNotFound
		}
		return domain.Image{}, err
	}
	setMinRootDisk(&image)
	return image, nil
}

// readyISO checks that an image can go in a CD-ROM: an ISO whose cache, the disk it is cloned from, is ready.
func readyISO(image domain.Image) (*domain.Image, error) {
	if image.Format != domain.ImageFormatISO {
		return nil, fmt.Errorf("image %s: %w", image.ID, ErrImageNotISO)
	}
	if image.Status != "Ready" || image.CacheStatus != domain.ImageCacheReady {
		return nil, fmt.Errorf("image %s is %s, cache %s: %w", image.ID, image.Status, image.CacheStatus, ErrImageNotReady)
	}
	return &image, nil
}

// EjectCDROM records that a VM's CD-ROM is empty: 0 is the install ISO, 1 the driver ISO. ErrNotFound when it
// holds nothing. The install ISO stays the VM's image, so it is not deleted while the VM exists.
func (p *Postgres) EjectCDROM(ctx context.Context, projectID, vmID string, index int) error {
	query := `UPDATE virtual_machines SET install_iso_attached = false WHERE project_id = $1 AND id = $2 AND install_iso_attached`
	if index == 1 {
		query = `UPDATE virtual_machines SET driver_iso_image_id = NULL WHERE project_id = $1 AND id = $2 AND driver_iso_image_id IS NOT NULL`
	} else if index != 0 {
		return ErrNotFound
	}
	tag, err := p.pool.Exec(ctx, query, projectID, vmID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func normalizeCloudInit(input *domain.CloudInitConfig) *domain.CloudInitConfig {
	if input == nil {
		return nil
	}
	cloudInit := domain.CloudInitConfig{
		Username:     strings.TrimSpace(input.Username),
		Password:     strings.TrimSpace(input.Password),
		SSHPublicKey: strings.TrimSpace(input.SSHPublicKey),
	}
	if cloudInit.Username == "" && cloudInit.Password == "" && cloudInit.SSHPublicKey == "" {
		return nil
	}
	if cloudInit.Username == "" {
		cloudInit.Username = "cloudia"
	}
	return &cloudInit
}

// VirtualMachineID is the ID a VM of this name gets.
func VirtualMachineID(projectID, name string) string {
	return makeVirtualMachineID(projectID, strings.TrimSpace(name))
}

func makeVirtualMachineID(projectID string, name string) string {
	id := strings.ToLower(strings.TrimSpace(projectID + "-" + name))
	id = vmNameSanitizer.ReplaceAllString(id, "-")
	id = strings.Trim(id, "-")
	if id == "" {
		return "vm"
	}
	return id
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
