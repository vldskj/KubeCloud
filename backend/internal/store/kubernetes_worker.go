package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

const kubernetesWorkerSchema = `
CREATE TABLE IF NOT EXISTS kubernetes_workers (
  id text PRIMARY KEY,
  -- No cascade: the VMs go before the cluster.
  cluster_id text NOT NULL REFERENCES kubernetes_clusters(id),
  version text NOT NULL,
  joined boolean NOT NULL DEFAULT false,
  ready boolean NOT NULL DEFAULT false,
  not_ready_since timestamptz,
  deleting_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS kubernetes_workers_cluster ON kubernetes_workers (cluster_id);
`

type kubernetesWorkerRow struct {
	clusterID string
	worker    domain.KubernetesWorker
}

func scanKubernetesWorker(row pgx.CollectableRow) (kubernetesWorkerRow, error) {
	var r kubernetesWorkerRow
	w := &r.worker
	var notReadySince, deletingAt *time.Time
	err := row.Scan(&r.clusterID, &w.ID, &w.Version, &w.Joined, &w.Ready, &notReadySince, &deletingAt, &w.CreatedAt)
	if notReadySince != nil {
		w.NotReadySince = *notReadySince
	}
	if deletingAt != nil {
		w.DeletingAt = *deletingAt
	}
	w.SetStatus()
	return r, err
}

// addKubernetesWorkers fills in the workers of clusters, oldest first.
func addKubernetesWorkers(ctx context.Context, q querier, clusters []domain.KubernetesCluster) error {
	ids := make([]string, len(clusters))
	byID := make(map[string]*domain.KubernetesCluster, len(clusters))
	for i := range clusters {
		clusters[i].Workers = []domain.KubernetesWorker{}
		ids[i], byID[clusters[i].ID] = clusters[i].ID, &clusters[i]
	}
	rows, err := queryAll(ctx, q, scanKubernetesWorker, `
SELECT cluster_id, id, version, joined, ready, not_ready_since, deleting_at, created_at
FROM kubernetes_workers WHERE cluster_id = ANY($1) ORDER BY created_at, id`, ids)
	if err != nil {
		return err
	}
	for _, r := range rows {
		byID[r.clusterID].Workers = append(byID[r.clusterID].Workers, r.worker)
	}
	return nil
}

// CreateKubernetesWorker records a worker of a cluster. Its VM comes after.
func (p *Postgres) CreateKubernetesWorker(ctx context.Context, clusterID, version string) error {
	suffix, err := randomID()
	if err != nil {
		return err
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO kubernetes_workers (id, cluster_id, version) VALUES ($1, $2, $3)`, clusterID+"-"+suffix[:6], clusterID, version)
	return err
}

// SetKubernetesWorkerNode records what was seen of a worker's node. A worker that has joined stays so.
func (p *Postgres) SetKubernetesWorkerNode(ctx context.Context, id string, joined, ready bool) error {
	_, err := p.pool.Exec(ctx, `
UPDATE kubernetes_workers SET joined = joined OR $2, ready = $3,
  not_ready_since = CASE WHEN $3 THEN NULL ELSE COALESCE(not_ready_since, now()) END
WHERE id = $1`, id, joined, ready)
	return err
}

// MarkKubernetesWorkerDeleting comes before DeleteKubernetesWorker, which only removes the record. It can be repeated.
func (p *Postgres) MarkKubernetesWorkerDeleting(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `UPDATE kubernetes_workers SET deleting_at = COALESCE(deleting_at, now()) WHERE id = $1`, id)
	return err
}

func (p *Postgres) DeleteKubernetesWorker(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM kubernetes_workers WHERE id = $1`, id)
	return err
}
