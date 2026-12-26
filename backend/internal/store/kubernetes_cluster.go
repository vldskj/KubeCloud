package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var (
	// ErrKubernetesNameTaken is returned when the project already has a cluster with this name.
	ErrKubernetesNameTaken = errors.New("a kubernetes cluster with this name already exists")
	// ErrKubernetesDeleting is returned when changing a cluster that is being deleted.
	ErrKubernetesDeleting = errors.New("the kubernetes cluster is being deleted")
	// ErrKubernetesChanged is returned when an upgrade starts from a version the cluster no longer is to have.
	ErrKubernetesChanged = errors.New("the kubernetes cluster was changed meanwhile")
	// ErrKubernetesLimit is returned when there are as many clusters as may be.
	ErrKubernetesLimit = errors.New("no more kubernetes clusters can be made")
	// ErrKubernetesSubnetPrivate is returned for a subnet from which workers cannot reach the internet.
	ErrKubernetesSubnetPrivate = errors.New("a kubernetes cluster needs a public subnet")
	// ErrSubnetHasKubernetes is returned when deleting a subnet that holds a cluster.
	ErrSubnetHasKubernetes = errors.New("subnet still has kubernetes clusters")
)

const kubernetesClusterSchema = `
CREATE TABLE IF NOT EXISTS kubernetes_clusters (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  -- No cascade: a subnet with a cluster cannot be deleted.
  subnet_id text NOT NULL CONSTRAINT kubernetes_clusters_subnet REFERENCES subnets(id),
  name text NOT NULL,
  version text NOT NULL,
  private_ip text NOT NULL,
  -- Not a reference: the workers' size is saved, so the machine type may go.
  machine_type_id text NOT NULL,
  cpu integer NOT NULL,
  memory_bytes bigint NOT NULL,
  root_disk_bytes bigint NOT NULL,
  worker_count integer NOT NULL,
  deleting boolean NOT NULL DEFAULT false,
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT kubernetes_clusters_address UNIQUE (subnet_id, private_ip),
  CONSTRAINT kubernetes_clusters_name UNIQUE (project_id, name)
);
-- Whether the pod network was made in the cluster. It is made once: later it is its users'.
ALTER TABLE kubernetes_clusters ADD COLUMN IF NOT EXISTS has_network boolean NOT NULL DEFAULT false;
`

const kubernetesClusterSelect = `
SELECT k.id, k.project_id, s.network_id, n.name, k.subnet_id, s.name, k.name, k.version, k.private_ip, k.machine_type_id,
  k.cpu, k.memory_bytes, k.root_disk_bytes, k.worker_count, k.has_network, k.deleting, k.created_at
FROM kubernetes_clusters k
JOIN subnets s ON s.id = k.subnet_id
JOIN networks n ON n.id = s.network_id
`

func scanKubernetesCluster(row pgx.CollectableRow) (domain.KubernetesCluster, error) {
	var k domain.KubernetesCluster
	err := row.Scan(&k.ID, &k.ProjectID, &k.NetworkID, &k.NetworkName, &k.SubnetID, &k.SubnetName, &k.Name, &k.Version, &k.PrivateIP,
		&k.MachineTypeID, &k.WorkerSize.CPU, &k.WorkerSize.MemoryBytes, &k.WorkerSize.RootDiskBytes, &k.WorkerCount, &k.HasNetwork, &k.Deleting, &k.CreatedAt)
	return k, err
}

func oneKubernetesCluster(ctx context.Context, q querier, where string, args ...any) (domain.KubernetesCluster, error) {
	found, err := queryAll(ctx, q, scanKubernetesCluster, kubernetesClusterSelect+where, args...)
	if err != nil {
		return domain.KubernetesCluster{}, err
	}
	if len(found) == 0 {
		return domain.KubernetesCluster{}, ErrNotFound
	}
	err = addKubernetesWorkers(ctx, q, found)
	return found[0], err
}

func (p *Postgres) ListKubernetesClusters(ctx context.Context, projectID string) ([]domain.KubernetesCluster, error) {
	return p.listKubernetesClusters(ctx, `WHERE k.project_id = $1 `, projectID)
}

// ListAllKubernetesClusters lists the clusters of all projects.
func (p *Postgres) ListAllKubernetesClusters(ctx context.Context) ([]domain.KubernetesCluster, error) {
	return p.listKubernetesClusters(ctx, "")
}

func (p *Postgres) listKubernetesClusters(ctx context.Context, where string, args ...any) ([]domain.KubernetesCluster, error) {
	clusters, err := queryAll(ctx, p.pool, scanKubernetesCluster, kubernetesClusterSelect+where+`ORDER BY k.created_at, k.id`, args...)
	if err != nil {
		return nil, err
	}
	return clusters, addKubernetesWorkers(ctx, p.pool, clusters)
}

func (p *Postgres) GetKubernetesCluster(ctx context.Context, projectID, id string) (domain.KubernetesCluster, error) {
	return oneKubernetesCluster(ctx, p.pool, `WHERE k.project_id = $1 AND k.id = $2`, projectID, id)
}

// CreateKubernetesCluster saves a checked cluster with the address of its API. limit is how many clusters all
// projects may have together.
func (p *Postgres) CreateKubernetesCluster(ctx context.Context, projectID, privateIP string, limit int, in domain.KubernetesClusterInput) (domain.KubernetesCluster, error) {
	none := domain.KubernetesCluster{}
	suffix, err := randomID()
	if err != nil {
		return none, err
	}
	id := "k8s-" + suffix
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return none, err
	}
	defer tx.Rollback(ctx)
	// The subnet first, as DeleteSubnet does. The lock also keeps the address free of what is made at the same
	// moment in another table.
	var subnetType string
	err = tx.QueryRow(ctx, `SELECT type FROM subnets WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, in.SubnetID).Scan(&subnetType)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, ErrNotFound
	}
	if err != nil {
		return none, err
	}
	if subnetType != "public" {
		return none, ErrKubernetesSubnetPrivate
	}
	size, err := resolveVirtualMachineSize(ctx, tx, in.MachineTypeID, nil)
	if err != nil {
		return none, err
	}
	if err := domain.CheckKubernetesWorkerSize(size); err != nil {
		return none, err
	}
	// Two requests at once must not both be the last one allowed.
	if _, err := tx.Exec(ctx, `LOCK TABLE kubernetes_clusters IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return none, err
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM kubernetes_clusters`).Scan(&count); err != nil {
		return none, err
	}
	if count >= limit {
		return none, ErrKubernetesLimit
	}
	taken, err := subnetReservedIPs(ctx, tx, in.SubnetID)
	if err != nil {
		return none, err
	}
	for _, ip := range taken {
		if ip == privateIP {
			return none, ErrPrivateIPTaken
		}
	}
	_, err = tx.Exec(ctx, `
INSERT INTO kubernetes_clusters (id, project_id, subnet_id, name, version, private_ip, machine_type_id, cpu, memory_bytes, root_disk_bytes, worker_count)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, projectID, in.SubnetID, in.Name, in.Version, privateIP, in.MachineTypeID, size.CPU, size.MemoryBytes, size.RootDiskBytes, in.WorkerCount)
	if violatesUnique(err, "kubernetes_clusters_name") {
		return none, ErrKubernetesNameTaken
	}
	if err != nil {
		return none, err
	}
	k, err := oneKubernetesCluster(ctx, tx, `WHERE k.id = $1`, id)
	if err != nil {
		return none, err
	}
	return k, tx.Commit(ctx)
}

// changeKubernetesCluster locks a cluster that is not being deleted, runs change on it and returns it as it is then.
func (p *Postgres) changeKubernetesCluster(ctx context.Context, projectID, id string, change func(tx pgx.Tx, before domain.KubernetesCluster) error) (domain.KubernetesCluster, error) {
	none := domain.KubernetesCluster{}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return none, err
	}
	defer tx.Rollback(ctx)
	k, err := oneKubernetesCluster(ctx, tx, `WHERE k.project_id = $1 AND k.id = $2 FOR UPDATE OF k`, projectID, id)
	if err != nil {
		return none, err
	}
	if k.Deleting {
		return none, ErrKubernetesDeleting
	}
	if err := change(tx, k); err != nil {
		return none, err
	}
	if k, err = oneKubernetesCluster(ctx, tx, `WHERE k.id = $1`, id); err != nil {
		return none, err
	}
	return k, tx.Commit(ctx)
}

// UpgradeKubernetesCluster sets the version a cluster is to have, which must be a step up from the one it runs.
// from is that one, so that two upgrades at once do not add up to two steps.
func (p *Postgres) UpgradeKubernetesCluster(ctx context.Context, projectID, id, from, version string, versions []string) (domain.KubernetesCluster, error) {
	return p.changeKubernetesCluster(ctx, projectID, id, func(tx pgx.Tx, before domain.KubernetesCluster) error {
		if before.Version != from {
			return ErrKubernetesChanged
		}
		if err := domain.CheckKubernetesUpgrade(before.Version, version, versions); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE kubernetes_clusters SET version = $2 WHERE id = $1`, id, version)
		return err
	})
}

func (p *Postgres) SetKubernetesWorkerCount(ctx context.Context, projectID, id string, count int) (domain.KubernetesCluster, error) {
	if err := domain.CheckKubernetesWorkerCount(count); err != nil {
		return domain.KubernetesCluster{}, err
	}
	return p.changeKubernetesCluster(ctx, projectID, id, func(tx pgx.Tx, _ domain.KubernetesCluster) error {
		_, err := tx.Exec(ctx, `UPDATE kubernetes_clusters SET worker_count = $2 WHERE id = $1`, id, count)
		return err
	})
}

// MarkKubernetesClusterDeleting comes before DeleteKubernetesCluster, which only removes the record. It can be repeated.
func (p *Postgres) MarkKubernetesClusterDeleting(ctx context.Context, projectID, id string) (domain.KubernetesCluster, error) {
	if _, err := p.pool.Exec(ctx, `UPDATE kubernetes_clusters SET deleting = true WHERE project_id = $1 AND id = $2`, projectID, id); err != nil {
		return domain.KubernetesCluster{}, err
	}
	return p.GetKubernetesCluster(ctx, projectID, id)
}

// SetKubernetesNetwork records that the pod network was made in a cluster.
func (p *Postgres) SetKubernetesNetwork(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `UPDATE kubernetes_clusters SET has_network = true WHERE id = $1`, id)
	return err
}

func (p *Postgres) DeleteKubernetesCluster(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM kubernetes_clusters WHERE id = $1`, id)
	return err
}
