package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var (
	// ErrContainerNameTaken is returned when the project already has a container with this name, ignoring case.
	ErrContainerNameTaken = errors.New("a container with this name already exists")
	// ErrContainerDeleting is returned when changing a container that is being deleted.
	ErrContainerDeleting = errors.New("the container is being deleted")
	// ErrContainerStopped is returned when restarting a container that is stopped.
	ErrContainerStopped = errors.New("the container is stopped; start it instead")
	// ErrSubnetHasContainers is returned when deleting a subnet that holds a container.
	ErrSubnetHasContainers = errors.New("subnet still has containers")
)

// containerSchema comes after the tables of load balancers. The targets have a table of their own, so that a
// version that knows no containers reads load_balancer_targets as before.
const containerSchema = `
CREATE TABLE IF NOT EXISTS containers (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  -- No cascade: a subnet with a container cannot be deleted.
  subnet_id text NOT NULL CONSTRAINT containers_subnet REFERENCES subnets(id),
  name text NOT NULL,
  image text NOT NULL,
  cpu_millis bigint NOT NULL,
  memory_bytes bigint NOT NULL,
  private_ip text NOT NULL,
  restart_policy text NOT NULL CHECK (restart_policy IN ('always', 'on_failure', 'never')),
  command text[] NOT NULL,
  env jsonb NOT NULL,
  -- What the user wants. A pod of an older generation is replaced; launched is whether this one had a pod.
  stopped boolean NOT NULL DEFAULT false,
  deleting boolean NOT NULL DEFAULT false,
  generation integer NOT NULL DEFAULT 1,
  launched boolean NOT NULL DEFAULT false,
  -- The exit code this generation finished with.
  ended integer,
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT containers_address UNIQUE (subnet_id, private_ip)
);
CREATE UNIQUE INDEX IF NOT EXISTS containers_name_lower ON containers (project_id, lower(name));

CREATE TABLE IF NOT EXISTS container_security_groups (
  container_id text NOT NULL REFERENCES containers(id) ON DELETE CASCADE,
  security_group_id text NOT NULL CONSTRAINT container_security_groups_group REFERENCES security_groups(id),
  PRIMARY KEY (container_id, security_group_id)
);
CREATE INDEX IF NOT EXISTS container_security_groups_by_group ON container_security_groups (security_group_id);

CREATE TABLE IF NOT EXISTS load_balancer_container_targets (
  load_balancer_id text NOT NULL,
  port integer NOT NULL,
  container_id text NOT NULL REFERENCES containers(id) ON DELETE CASCADE,
  PRIMARY KEY (load_balancer_id, port, container_id),
  FOREIGN KEY (load_balancer_id, port) REFERENCES load_balancer_listeners(load_balancer_id, port) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS load_balancer_container_targets_by_container ON load_balancer_container_targets (container_id);
`

const containerSelect = `
SELECT c.id, c.project_id, s.network_id, n.name, c.subnet_id, s.name, s.type, c.name, c.image, c.cpu_millis, c.memory_bytes,
  c.private_ip, c.restart_policy, c.command, c.env, c.stopped, c.deleting, c.generation, c.launched, c.ended, c.created_at,
  f.id, host(f.address)
FROM containers c
JOIN subnets s ON s.id = c.subnet_id
JOIN networks n ON n.id = s.network_id
LEFT JOIN floating_ips f ON f.target_type = 'container' AND f.target_id = c.id
`

func scanContainer(row pgx.CollectableRow) (domain.Container, error) {
	c := domain.Container{DiskBytes: domain.ContainerDiskBytes, SecurityGroups: []domain.SecurityGroupRef{}}
	var fipID, fipAddress *string
	err := row.Scan(&c.ID, &c.ProjectID, &c.NetworkID, &c.NetworkName, &c.SubnetID, &c.SubnetName, &c.SubnetType, &c.Name, &c.Image, &c.CPUMillis, &c.MemoryBytes,
		&c.PrivateIP, &c.RestartPolicy, &c.Command, &c.Env, &c.Stopped, &c.Deleting, &c.Generation, &c.Launched, &c.Ended, &c.CreatedAt,
		&fipID, &fipAddress)
	if fipID != nil {
		c.FloatingIP = &domain.FloatingIPRef{ID: *fipID, Address: *fipAddress}
	}
	return c, err
}

// queryContainers returns the containers matching where, with their security groups.
func queryContainers(ctx context.Context, q querier, where string, args ...any) ([]domain.Container, error) {
	containers, err := queryAll(ctx, q, scanContainer, containerSelect+where, args...)
	if err != nil || len(containers) == 0 {
		return containers, err
	}
	ids := make([]string, len(containers))
	byID := make(map[string]*domain.Container, len(containers))
	for i := range containers {
		ids[i] = containers[i].ID
		byID[ids[i]] = &containers[i]
	}
	type attached struct {
		containerID string
		group       domain.SecurityGroupRef
	}
	groups, err := queryAll(ctx, q, func(row pgx.CollectableRow) (attached, error) {
		var a attached
		err := row.Scan(&a.containerID, &a.group.ID, &a.group.Name, &a.group.OVNName)
		return a, err
	}, `
SELECT a.container_id, g.id, g.name, g.ovn_name
FROM container_security_groups a JOIN security_groups g ON g.id = a.security_group_id
WHERE a.container_id = ANY($1) ORDER BY g.is_default DESC, g.name`, ids)
	if err != nil {
		return nil, err
	}
	for _, a := range groups {
		c := byID[a.containerID]
		c.SecurityGroups = append(c.SecurityGroups, a.group)
	}
	return containers, nil
}

// readContainers reads in one snapshot, so a container is never paired with groups from a different moment.
func (p *Postgres) readContainers(ctx context.Context, where string, args ...any) ([]domain.Container, error) {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	return queryContainers(ctx, tx, where, args...)
}

func oneContainer(containers []domain.Container, err error) (domain.Container, error) {
	if err != nil {
		return domain.Container{}, err
	}
	if len(containers) == 0 {
		return domain.Container{}, ErrNotFound
	}
	return containers[0], nil
}

// ListContainers lists a project's containers, of one VPC when networkID is set.
func (p *Postgres) ListContainers(ctx context.Context, projectID, networkID string) ([]domain.Container, error) {
	return p.readContainers(ctx, `
WHERE c.project_id = $1 AND ($2 = '' OR s.network_id = $2) ORDER BY c.created_at DESC, c.name`, projectID, networkID)
}

func (p *Postgres) GetContainer(ctx context.Context, projectID, id string) (domain.Container, error) {
	return oneContainer(p.readContainers(ctx, `WHERE c.project_id = $1 AND c.id = $2`, projectID, id))
}

// ListAllContainers lists every project's containers, to bring them all to the state their users want.
func (p *Postgres) ListAllContainers(ctx context.Context) ([]domain.Container, error) {
	return p.readContainers(ctx, `ORDER BY c.id`)
}

// CreateContainer saves a container with the private IP the caller picked.
func (p *Postgres) CreateContainer(ctx context.Context, projectID, privateIP string, in domain.ContainerInput) (domain.Container, error) {
	in, err := domain.NormalizeContainerInput(in)
	if err != nil {
		return domain.Container{}, err
	}
	suffix, err := randomID()
	if err != nil {
		return domain.Container{}, err
	}
	id := "ctr-" + suffix
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Container{}, err
	}
	defer tx.Rollback(ctx)
	// The subnet first, as DeleteSubnet does. The lock also keeps the address free of a load balancer made at the
	// same moment, which has a table of its own.
	var networkID string
	err = tx.QueryRow(ctx, `SELECT network_id FROM subnets WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, in.SubnetID).Scan(&networkID)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Container{}, ErrNotFound
	}
	if err != nil {
		return domain.Container{}, err
	}
	taken, err := subnetReservedIPs(ctx, tx, in.SubnetID)
	if err != nil {
		return domain.Container{}, err
	}
	for _, ip := range taken {
		if ip == privateIP {
			return domain.Container{}, ErrPrivateIPTaken
		}
	}
	_, err = tx.Exec(ctx, `
INSERT INTO containers (id, project_id, subnet_id, name, image, cpu_millis, memory_bytes, private_ip, restart_policy, command, env)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, projectID, in.SubnetID, in.Name, in.Image, in.CPUMillis, in.MemoryBytes, privateIP, in.RestartPolicy, in.Command, in.Env)
	if violatesUnique(err, "containers_name_lower") {
		return domain.Container{}, ErrContainerNameTaken
	}
	if err != nil {
		return domain.Container{}, err
	}
	groupIDs := in.SecurityGroupIDs
	if len(groupIDs) == 0 {
		group, err := defaultSecurityGroupID(ctx, tx, networkID)
		if err != nil {
			return domain.Container{}, err
		}
		groupIDs = []string{group}
	}
	if _, err := replaceAttachedGroups(ctx, tx, containerGroups, projectID, id, networkID, groupIDs); err != nil {
		return domain.Container{}, err
	}
	c, err := oneContainer(queryContainers(ctx, tx, `WHERE c.id = $1`, id))
	if err != nil {
		return domain.Container{}, err
	}
	return c, tx.Commit(ctx)
}

// changeContainer locks a container that is not being deleted, runs change on it and returns it as it is then.
func (p *Postgres) changeContainer(ctx context.Context, projectID, id string, change func(tx pgx.Tx, before domain.Container) error) (domain.Container, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Container{}, err
	}
	defer tx.Rollback(ctx)
	before, err := oneContainer(queryContainers(ctx, tx, `WHERE c.project_id = $1 AND c.id = $2 FOR UPDATE OF c`, projectID, id))
	if err != nil {
		return domain.Container{}, err
	}
	if before.Deleting {
		return domain.Container{}, ErrContainerDeleting
	}
	if err := change(tx, before); err != nil {
		return domain.Container{}, err
	}
	after, err := oneContainer(queryContainers(ctx, tx, `WHERE c.id = $1`, id))
	if err != nil {
		return domain.Container{}, err
	}
	return after, tx.Commit(ctx)
}

// StartContainer makes a container start afresh, stopped or not.
func (p *Postgres) StartContainer(ctx context.Context, projectID, id string) (domain.Container, error) {
	return p.changeContainer(ctx, projectID, id, func(tx pgx.Tx, _ domain.Container) error {
		_, err := tx.Exec(ctx, `UPDATE containers SET stopped = false, generation = generation + 1, launched = false, ended = NULL WHERE id = $1`, id)
		return err
	})
}

// RestartContainer makes a container that is not stopped start afresh.
func (p *Postgres) RestartContainer(ctx context.Context, projectID, id string) (domain.Container, error) {
	return p.changeContainer(ctx, projectID, id, func(tx pgx.Tx, before domain.Container) error {
		if before.Stopped {
			return ErrContainerStopped
		}
		_, err := tx.Exec(ctx, `UPDATE containers SET generation = generation + 1, launched = false, ended = NULL WHERE id = $1`, id)
		return err
	})
}

func (p *Postgres) StopContainer(ctx context.Context, projectID, id string) (domain.Container, error) {
	return p.changeContainer(ctx, projectID, id, func(tx pgx.Tx, _ domain.Container) error {
		_, err := tx.Exec(ctx, `UPDATE containers SET stopped = true WHERE id = $1`, id)
		return err
	})
}

// SetContainerImage changes the image. A container that is not stopped starts afresh with it.
func (p *Postgres) SetContainerImage(ctx context.Context, projectID, id, image string) (domain.Container, error) {
	image, err := domain.NormalizeContainerImage(image)
	if err != nil {
		return domain.Container{}, err
	}
	return p.changeContainer(ctx, projectID, id, func(tx pgx.Tx, _ domain.Container) error {
		_, err := tx.Exec(ctx, `UPDATE containers SET image = $2, generation = generation + 1, launched = false, ended = NULL WHERE id = $1`, id, image)
		return err
	})
}

// SetContainerSecurityGroups replaces a container's groups, which must be in its VPC.
func (p *Postgres) SetContainerSecurityGroups(ctx context.Context, projectID, id string, groupIDs []string) (domain.Container, error) {
	if len(groupIDs) == 0 {
		return domain.Container{}, ErrSecurityGroupUnknown
	}
	return p.changeContainer(ctx, projectID, id, func(tx pgx.Tx, before domain.Container) error {
		_, err := replaceAttachedGroups(ctx, tx, containerGroups, projectID, id, before.NetworkID, groupIDs)
		return err
	})
}

// MarkContainerLaunched records that a generation of a container has had a pod.
func (p *Postgres) MarkContainerLaunched(ctx context.Context, id string, generation int) error {
	_, err := p.pool.Exec(ctx, `UPDATE containers SET launched = true WHERE id = $1 AND generation = $2`, id, generation)
	return err
}

// MarkContainerEnded records that a generation of a container finished, and will not run again.
func (p *Postgres) MarkContainerEnded(ctx context.Context, id string, generation, code int) error {
	_, err := p.pool.Exec(ctx, `UPDATE containers SET launched = true, ended = $3 WHERE id = $1 AND generation = $2`, id, generation, code)
	return err
}

// MarkContainerDeleting records that deleting a container was requested. Its record, and with it its address,
// stays until the cluster is done.
func (p *Postgres) MarkContainerDeleting(ctx context.Context, projectID, id string) error {
	tag, err := p.pool.Exec(ctx, `UPDATE containers SET deleting = true WHERE project_id = $1 AND id = $2`, projectID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// DeleteContainer deletes the record of a container that is gone from the cluster.
func (p *Postgres) DeleteContainer(ctx context.Context, projectID, id string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM containers WHERE project_id = $1 AND id = $2`, projectID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// ListSecurityGroupContainers lists the containers a group is attached to, each with all of its groups.
func (p *Postgres) ListSecurityGroupContainers(ctx context.Context, projectID, groupID string) ([]domain.SecurityGroupVM, error) {
	containers, err := p.readContainers(ctx, `
WHERE c.project_id = $1 AND c.id IN (SELECT container_id FROM container_security_groups WHERE security_group_id = $2)
ORDER BY c.name, c.id`, projectID, groupID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.SecurityGroupVM, len(containers))
	for i, c := range containers {
		out[i] = domain.SecurityGroupVM{ID: c.ID, Name: c.Name, SubnetID: c.SubnetID, SubnetName: c.SubnetName, PrivateIP: c.PrivateIP, SecurityGroups: c.SecurityGroups}
	}
	return out, nil
}

// ListLoadBalancersOfContainer lists the load balancers that have the container as a target.
func (p *Postgres) ListLoadBalancersOfContainer(ctx context.Context, projectID, containerID string) ([]domain.LoadBalancer, error) {
	return p.readLoadBalancers(ctx, `
WHERE lb.project_id = $1 AND lb.id IN (SELECT load_balancer_id FROM load_balancer_container_targets WHERE container_id = $2)
ORDER BY n.name, lb.name, lb.id`, projectID, containerID)
}

// RemoveLoadBalancerContainer takes a container out of every load balancer, before it is deleted.
func (p *Postgres) RemoveLoadBalancerContainer(ctx context.Context, projectID, containerID string) error {
	_, err := p.pool.Exec(ctx, `
DELETE FROM load_balancer_container_targets t USING load_balancers lb
WHERE t.load_balancer_id = lb.id AND lb.project_id = $1 AND t.container_id = $2`, projectID, containerID)
	return err
}

// ListSubnetReservedIPs lists the private IPs of a subnet that kube-ovn must not hand out: those of its load
// balancers and containers, of the VPC's DNS server, the ones users chose for VMs, and Kubernetes APIs.
func (p *Postgres) ListSubnetReservedIPs(ctx context.Context, subnetID string) ([]string, error) {
	return subnetReservedIPs(ctx, p.pool, subnetID)
}

func subnetReservedIPs(ctx context.Context, q querier, subnetID string) ([]string, error) {
	return queryAll(ctx, q, pgx.RowTo[string], `
SELECT private_ip FROM (
  SELECT 1 AS kind, id, private_ip FROM load_balancers WHERE subnet_id = $1
  UNION ALL
  SELECT 2, id, private_ip FROM containers WHERE subnet_id = $1
  UNION ALL
  SELECT 3, network_id, private_ip FROM vpc_dns WHERE subnet_id = $1
  UNION ALL
  SELECT 4, vm_id, private_ip FROM vm_private_ips WHERE subnet_id = $1
  UNION ALL
  SELECT 5, id, private_ip FROM kubernetes_clusters WHERE subnet_id = $1
) held ORDER BY kind, id`, subnetID)
}
