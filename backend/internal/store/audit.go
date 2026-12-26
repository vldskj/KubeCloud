package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// auditSchema refers to no user or project, so that the log outlives them.
const auditSchema = `
CREATE TABLE IF NOT EXISTS audit_logs (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  at timestamptz NOT NULL DEFAULT now(),
  user_id text NOT NULL DEFAULT '',
  project_id text NOT NULL DEFAULT '',
  project_name text NOT NULL DEFAULT '', -- as it was then
  action text NOT NULL,
  target_id text NOT NULL DEFAULT '',
  status int NOT NULL DEFAULT 0,
  error_code text NOT NULL DEFAULT '',
  count int NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS audit_logs_at ON audit_logs (at);
CREATE INDEX IF NOT EXISTS audit_logs_project ON audit_logs (project_id, id);
CREATE INDEX IF NOT EXISTS audit_logs_user ON audit_logs (user_id, id);
`

// auditProjectName is the name of the project in $2 now.
const auditProjectName = `COALESCE((SELECT name FROM projects WHERE id = $2), '')`

func (p *Postgres) StartAudit(ctx context.Context, e domain.AuditEntry) (int64, error) {
	var id int64
	err := p.pool.QueryRow(ctx, `INSERT INTO audit_logs (user_id, project_id, project_name, action, target_id) VALUES ($1, $2, `+auditProjectName+`, $3, $4) RETURNING id`,
		e.UserID, e.ProjectID, e.Action, e.TargetID).Scan(&id)
	return id, err
}

func (p *Postgres) FinishAudit(ctx context.Context, id int64, targetID string, status int, errorCode string) error {
	_, err := p.pool.Exec(ctx, `UPDATE audit_logs SET target_id = $2, status = $3, error_code = $4 WHERE id = $1`, id, targetID, status, errorCode)
	return err
}

// CountAudit writes an entry, or raises the count of the same one less than a minute old. Two at the same moment may
// become two lines.
func (p *Postgres) CountAudit(ctx context.Context, e domain.AuditEntry) error {
	_, err := p.pool.Exec(ctx, `
WITH same AS (
  UPDATE audit_logs SET count = count + 1 WHERE id = (
    SELECT id FROM audit_logs
    WHERE at > now() - interval '1 minute' AND user_id = $1 AND project_id = $2 AND action = $3 AND target_id = $4 AND status = $5 AND error_code = $6
    ORDER BY id DESC LIMIT 1)
  RETURNING id)
INSERT INTO audit_logs (user_id, project_id, project_name, action, target_id, status, error_code)
SELECT $1, $2, `+auditProjectName+`, $3, $4, $5, $6 WHERE NOT EXISTS (SELECT 1 FROM same)`,
		e.UserID, e.ProjectID, e.Action, e.TargetID, e.Status, e.ErrorCode)
	return err
}

// ListAudit lists the newest entries first.
func (p *Postgres) ListAudit(ctx context.Context, limit int) ([]domain.AuditEntry, error) {
	return queryAll(ctx, p.pool, func(row pgx.CollectableRow) (domain.AuditEntry, error) {
		var e domain.AuditEntry
		err := row.Scan(&e.ID, &e.At, &e.UserID, &e.ProjectID, &e.ProjectName, &e.Action, &e.TargetID, &e.Status, &e.ErrorCode, &e.Count)
		return e, err
	}, `SELECT id, at, user_id, project_id, project_name, action, target_id, status, error_code, count FROM audit_logs ORDER BY id DESC LIMIT $1`, limit)
}

func (p *Postgres) DeleteOldAudit(ctx context.Context, before time.Time) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM audit_logs WHERE at < $1`, before)
	return err
}
