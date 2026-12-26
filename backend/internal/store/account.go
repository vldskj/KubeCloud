package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var (
	// ErrLastAdmin is returned for a change that would leave nobody to manage users.
	ErrLastAdmin      = errors.New("the last active admin cannot be disabled or made a user")
	ErrUserIDTaken    = errors.New("a user with this id already exists")
	ErrProjectIDTaken = errors.New("a project with this id already exists")
	ErrUserIDRetired  = errors.New("a deleted user had this id, which is not given out again")
	// ErrProjectIDRetired is for the ID of a deleted project, for the same reason as a deleted user's.
	ErrProjectIDRetired = errors.New("a deleted project had this id, which is not given out again")
	ErrUserActive       = errors.New("disable the user first")
	ErrProjectInUse     = errors.New("the project still has resources")
)

const accountSchema = `
CREATE TABLE IF NOT EXISTS users (
  id text PRIMARY KEY,
  display_name text NOT NULL,
  password_hash text NOT NULL,
  role text NOT NULL CHECK (role IN ('admin', 'user')),
  disabled boolean NOT NULL DEFAULT false,
  must_change_password boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  last_login_at timestamptz
);

-- id_hash is the SHA-256 of the token in the browser's cookie.
CREATE TABLE IF NOT EXISTS sessions (
  id_hash text PRIMARY KEY,
  user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  expires_at timestamptz NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

-- A deleted user keeps the row, disabled and without a password, so that nobody else gets the ID and records of what
-- they did still say who it was.
ALTER TABLE users ADD COLUMN IF NOT EXISTS deleted_at timestamptz;
-- An older version knows no deleted users and could enable one. The constraint refuses that.
UPDATE users SET disabled = true WHERE deleted_at IS NOT NULL AND NOT disabled;
ALTER TABLE users DROP CONSTRAINT IF EXISTS users_deleted_disabled;
ALTER TABLE users ADD CONSTRAINT users_deleted_disabled CHECK (deleted_at IS NULL OR disabled);

CREATE INDEX IF NOT EXISTS sessions_user ON sessions (user_id);

-- Admins use every project without being in here. A user made an admin keeps the rows for when they are a user again.
CREATE TABLE IF NOT EXISTS project_members (
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  added_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (project_id, user_id)
);
CREATE INDEX IF NOT EXISTS project_members_user ON project_members (user_id);
`

const userColumns = "u.id, u.display_name, u.role, u.disabled, u.must_change_password, u.created_at, u.last_login_at"

func userFields(u *domain.User) []any {
	return []any{&u.ID, &u.DisplayName, &u.Role, &u.Disabled, &u.MustChangePassword, &u.CreatedAt, &u.LastLoginAt}
}

// queryer is a pool or a transaction.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// isForeignKeyViolation says whether a row refers to something that does not exist.
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

func (p *Postgres) HasUsers(ctx context.Context) (bool, error) {
	var has bool
	err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users)`).Scan(&has)
	return has, err
}

// CreateFirstAdmin makes the account "admin" while there is no user at all, and says whether it did.
func (p *Postgres) CreateFirstAdmin(ctx context.Context, passwordHash string, mustChange bool) (bool, error) {
	tag, err := p.pool.Exec(ctx, `
INSERT INTO users (id, display_name, password_hash, role, must_change_password)
SELECT 'admin', '관리자', $1, 'admin', $2 WHERE NOT EXISTS (SELECT 1 FROM users)
ON CONFLICT (id) DO NOTHING`, passwordHash, mustChange)
	return tag.RowsAffected() == 1, err
}

// GetLogin returns a user, disabled or not but not a deleted one, with the hash of their password.
func (p *Postgres) GetLogin(ctx context.Context, id string) (domain.User, string, error) {
	var u domain.User
	var hash string
	err := p.pool.QueryRow(ctx, `SELECT `+userColumns+`, u.password_hash FROM users u WHERE u.id = $1 AND u.deleted_at IS NULL`, id).Scan(append(userFields(&u), &hash)...)
	return u, hash, notFound(err)
}

// CreateSession logs a user in. passwordHash is what the password was checked against: when the password was
// changed or the user disabled since, there is no session and the answer is ErrNotFound.
func (p *Postgres) CreateSession(ctx context.Context, userID, passwordHash, tokenHash string, expiresAt time.Time) error {
	// On its own and past what others hold: in the transaction below it would lock sessions before the user, the other
	// way round than SetPassword.
	if _, err := p.pool.Exec(ctx, `
DELETE FROM sessions WHERE id_hash IN (SELECT id_hash FROM sessions WHERE expires_at <= now() FOR UPDATE SKIP LOCKED)`); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		// The update locks the user, so a reset under way either comes first and changes the hash, or comes after and
		// deletes this session.
		tag, err := tx.Exec(ctx, `UPDATE users SET last_login_at = now() WHERE id = $1 AND password_hash = $2 AND NOT disabled AND deleted_at IS NULL`, userID, passwordHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		_, err = tx.Exec(ctx, `INSERT INTO sessions (id_hash, user_id, expires_at) VALUES ($1, $2, $3)`, tokenHash, userID, expiresAt)
		return err
	})
}

func (p *Postgres) SessionUser(ctx context.Context, tokenHash string) (domain.User, error) {
	var u domain.User
	err := p.pool.QueryRow(ctx, `
SELECT `+userColumns+` FROM sessions s JOIN users u ON u.id = s.user_id
WHERE s.id_hash = $1 AND s.expires_at > now() AND NOT u.disabled AND u.deleted_at IS NULL`, tokenHash).Scan(userFields(&u)...)
	return u, notFound(err)
}

func (p *Postgres) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM sessions WHERE id_hash = $1`, tokenHash)
	return err
}

// ResetPassword gives a user a password they have to change, and ends their sessions.
func (p *Postgres) ResetPassword(ctx context.Context, userID, passwordHash string) error {
	return p.setPassword(ctx, userID, nil, passwordHash, true, "")
}

// ChangePassword is for a user who knows the current password, whose hash is currentHash. When that was changed
// since, as by a reset, the answer is ErrNotFound. Of the user's sessions only keepSession stays.
func (p *Postgres) ChangePassword(ctx context.Context, userID, currentHash, passwordHash, keepSession string) error {
	return p.setPassword(ctx, userID, &currentHash, passwordHash, false, keepSession)
}

func (p *Postgres) setPassword(ctx context.Context, userID string, currentHash *string, passwordHash string, mustChange bool, keepSession string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2, must_change_password = $3
WHERE id = $1 AND deleted_at IS NULL AND ($4::text IS NULL OR password_hash = $4)`, userID, passwordHash, mustChange, currentHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		_, err = tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND id_hash <> $2`, userID, keepSession)
		return err
	})
}

func (p *Postgres) ListUsers(ctx context.Context) ([]domain.User, error) {
	return listUsers(ctx, p.pool, "")
}

// listUsers returns one user, or all of them when id is empty.
func listUsers(ctx context.Context, q queryer, id string) ([]domain.User, error) {
	rows, err := q.Query(ctx, `
SELECT `+userColumns+`,
  COALESCE((SELECT json_agg(json_build_object('id', p.id, 'name', p.name) ORDER BY p.name, p.id)
            FROM project_members m JOIN projects p ON p.id = m.project_id WHERE m.user_id = u.id), '[]')
FROM users u WHERE u.deleted_at IS NULL AND ($1 = '' OR u.id = $1)
ORDER BY u.display_name, u.id`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.User, error) {
		var u domain.User
		err := row.Scan(append(userFields(&u), &u.Projects)...)
		return u, err
	})
}

func getUser(ctx context.Context, q queryer, id string) (domain.User, error) {
	users, err := listUsers(ctx, q, id)
	if err != nil {
		return domain.User{}, err
	}
	if len(users) == 0 {
		return domain.User{}, ErrNotFound
	}
	return users[0], nil
}

// CreateUser makes a user who has to change the password. An unknown project is ErrNotFound.
func (p *Postgres) CreateUser(ctx context.Context, user domain.User, passwordHash string, projectIDs []string) (domain.User, error) {
	var created domain.User
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO users (id, display_name, password_hash, role) VALUES ($1, $2, $3, $4)`,
			user.ID, user.DisplayName, passwordHash, user.Role); err != nil {
			if isUniqueViolation(err) {
				return ErrUserIDTaken
			}
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO project_members (project_id, user_id) SELECT DISTINCT unnest($1::text[]), $2`, projectIDs, user.ID); err != nil {
			if isForeignKeyViolation(err) {
				return ErrNotFound
			}
			return err
		}
		var err error
		created, err = getUser(ctx, tx, user.ID)
		return err
	})
	if errors.Is(err, ErrUserIDTaken) {
		var retired bool
		if e := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND deleted_at IS NOT NULL)`, user.ID).Scan(&retired); e == nil && retired {
			err = ErrUserIDRetired
		}
	}
	return created, err
}

// DeleteUser deletes a disabled user. The last active admin cannot be disabled, so one is always left.
func (p *Postgres) DeleteUser(ctx context.Context, id string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
UPDATE users SET deleted_at = now(), password_hash = '' WHERE id = $1 AND disabled AND deleted_at IS NULL`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			if _, err := getUser(ctx, tx, id); err != nil {
				return err
			}
			return ErrUserActive
		}
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM project_members WHERE user_id = $1`, id)
		return err
	})
}

func (p *Postgres) UpdateUser(ctx context.Context, id string, update domain.UserUpdate) (domain.User, error) {
	var updated domain.User
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		// Every change that could take an admin away locks all of them in the same order, so of two at once the second
		// sees what the first left.
		rows, err := tx.Query(ctx, `SELECT id FROM users WHERE role = 'admin' AND NOT disabled AND deleted_at IS NULL ORDER BY id FOR UPDATE`)
		if err != nil {
			return err
		}
		admins, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		loses := (update.Role != nil && *update.Role != domain.RoleAdmin) || (update.Disabled != nil && *update.Disabled)
		if loses && len(admins) == 1 && admins[0] == id {
			return ErrLastAdmin
		}
		if _, err := tx.Exec(ctx, `
UPDATE users SET display_name = COALESCE($2, display_name), role = COALESCE($3, role), disabled = COALESCE($4, disabled)
WHERE id = $1 AND deleted_at IS NULL`, id, update.DisplayName, update.Role, update.Disabled); err != nil {
			return err
		}
		if update.Disabled != nil && *update.Disabled {
			if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, id); err != nil {
				return err
			}
		}
		updated, err = getUser(ctx, tx, id)
		return err
	})
	return updated, err
}

// ListUserProjects returns the projects a user is a member of.
func (p *Postgres) ListUserProjects(ctx context.Context, userID string) ([]domain.Project, error) {
	rows, err := p.pool.Query(ctx, `
SELECT p.id, p.name, p.description, p.created_at
FROM projects p JOIN project_members m ON m.project_id = p.id
WHERE m.user_id = $1 ORDER BY p.name`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Project, error) {
		var project domain.Project
		err := row.Scan(&project.ID, &project.Name, &project.Description, &project.CreatedAt)
		return project, err
	})
}

// CanUseProject says whether the project exists and the user is an admin or a member of it.
func (p *Postgres) CanUseProject(ctx context.Context, projectID, userID string, admin bool) (bool, error) {
	var can bool
	err := p.pool.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM projects p WHERE p.id = $1
  AND ($3 OR EXISTS (SELECT 1 FROM project_members m WHERE m.project_id = p.id AND m.user_id = $2)))`, projectID, userID, admin).Scan(&can)
	return can, err
}

func (p *Postgres) ListProjectSummaries(ctx context.Context) ([]domain.ProjectSummary, error) {
	return listProjectSummaries(ctx, p.pool, "")
}

func listProjectSummaries(ctx context.Context, q queryer, id string) ([]domain.ProjectSummary, error) {
	rows, err := q.Query(ctx, `
SELECT p.id, p.name, p.description, p.created_at,
  (SELECT count(*) FROM project_members m JOIN users u ON u.id = m.user_id WHERE m.project_id = p.id AND u.role = 'user' AND u.deleted_at IS NULL),
  (SELECT count(*) FROM virtual_machines v WHERE v.project_id = p.id),
  (SELECT count(*) FROM containers c WHERE c.project_id = p.id),
  (SELECT COALESCE(sum(v.cpu), 0) * 1000 FROM virtual_machines v WHERE v.project_id = p.id)
    + (SELECT COALESCE(sum(c.cpu_millis), 0) FROM containers c WHERE c.project_id = p.id)
    + (SELECT COALESCE(sum(k.cpu), 0) * 1000 FROM kubernetes_workers w JOIN kubernetes_clusters k ON k.id = w.cluster_id WHERE k.project_id = p.id)::bigint,
  ((SELECT COALESCE(sum(v.memory_bytes), 0) FROM virtual_machines v WHERE v.project_id = p.id)
    + (SELECT COALESCE(sum(c.memory_bytes), 0) FROM containers c WHERE c.project_id = p.id)
    + (SELECT COALESCE(sum(k.memory_bytes), 0) FROM kubernetes_workers w JOIN kubernetes_clusters k ON k.id = w.cluster_id WHERE k.project_id = p.id))::bigint,
  ((SELECT COALESCE(sum(v.root_disk_bytes), 0) FROM virtual_machines v WHERE v.project_id = p.id)
    + (SELECT COALESCE(sum(d.size_bytes), 0) FROM volumes d WHERE d.project_id = p.id)
    + (SELECT COALESCE(sum(k.root_disk_bytes), 0) FROM kubernetes_workers w JOIN kubernetes_clusters k ON k.id = w.cluster_id WHERE k.project_id = p.id))::bigint,
  (SELECT count(*) FROM snapshots s WHERE s.project_id = p.id),
  (SELECT count(*) FROM floating_ips f WHERE f.project_id = p.id),
  (SELECT count(*) FROM kubernetes_clusters k WHERE k.project_id = p.id)
FROM projects p WHERE $1 = '' OR p.id = $1
ORDER BY p.name, p.id`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.ProjectSummary, error) {
		var s domain.ProjectSummary
		err := row.Scan(&s.ID, &s.Name, &s.Description, &s.CreatedAt, &s.MemberCount, &s.VMCount, &s.ContainerCount,
			&s.CPUMillis, &s.MemoryBytes, &s.DiskBytes, &s.SnapshotCount, &s.FloatingIPCount, &s.KubernetesClusterCount)
		return s, err
	})
}

func (p *Postgres) GetProjectSummary(ctx context.Context, id string) (domain.ProjectSummary, error) {
	projects, err := listProjectSummaries(ctx, p.pool, id)
	if err != nil {
		return domain.ProjectSummary{}, err
	}
	if id == "" || len(projects) == 0 {
		return domain.ProjectSummary{}, ErrNotFound
	}
	return projects[0], nil
}

func (p *Postgres) CreateProject(ctx context.Context, id, name, description string) (domain.ProjectSummary, error) {
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO projects (id, name, description) VALUES ($1, $2, $3)`, id, name, description); err != nil {
			return err
		}
		// After the insert, which waits for a deletion of this ID that is under way.
		var retired bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM deleted_projects WHERE id = $1)`, id).Scan(&retired); err != nil {
			return err
		}
		if retired {
			return ErrProjectIDRetired
		}
		return nil
	})
	if err != nil {
		if isUniqueViolation(err) {
			return domain.ProjectSummary{}, ErrProjectIDTaken
		}
		return domain.ProjectSummary{}, err
	}
	return p.GetProjectSummary(ctx, id)
}

// UpdateProject changes what is not nil.
func (p *Postgres) UpdateProject(ctx context.Context, id string, name, description *string) (domain.ProjectSummary, error) {
	if _, err := p.pool.Exec(ctx, `UPDATE projects SET name = COALESCE($2, name), description = COALESCE($3, description) WHERE id = $1`, id, name, description); err != nil {
		return domain.ProjectSummary{}, err
	}
	return p.GetProjectSummary(ctx, id)
}

// DeleteProject deletes an empty project. Otherwise the answer is ErrProjectInUse and what is in it: deleting the
// rows with the project would leave the VMs and disks in the cluster with nobody to look after them. inCluster looks
// for what the cluster has without a row here; its error keeps the project.
func (p *Postgres) DeleteProject(ctx context.Context, id string, inCluster func() error) (domain.ProjectContents, error) {
	var c domain.ProjectContents
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		// With the project locked, a row that is being added is either counted below, or waits and then finds no project.
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id FROM projects WHERE id = $1 FOR UPDATE`, id).Scan(&locked); err != nil {
			return notFound(err)
		}
		// Subnets and security groups are in networks. A test fails when another table of a project is left out.
		if err := tx.QueryRow(ctx, `
SELECT (SELECT count(*) FROM virtual_machines WHERE project_id = $1),
  (SELECT count(*) FROM containers WHERE project_id = $1),
  (SELECT count(*) FROM volumes WHERE project_id = $1),
  (SELECT count(*) FROM snapshots WHERE project_id = $1),
  (SELECT count(*) FROM images WHERE project_id = $1),
  (SELECT count(*) FROM networks WHERE project_id = $1),
  (SELECT count(*) FROM load_balancers WHERE project_id = $1),
  (SELECT count(*) FROM floating_ips WHERE project_id = $1),
  (SELECT count(*) FROM kubernetes_clusters WHERE project_id = $1)`, id).
			Scan(&c.VMs, &c.Containers, &c.Volumes, &c.Snapshots, &c.Images, &c.Networks, &c.LoadBalancers, &c.FloatingIPs, &c.KubernetesClusters); err != nil {
			return err
		}
		if c != (domain.ProjectContents{}) {
			return ErrProjectInUse
		}
		if err := inCluster(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO deleted_projects (id, name) SELECT id, name FROM projects WHERE id = $1
ON CONFLICT (id) DO UPDATE SET name = excluded.name, deleted_at = now()`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM projects WHERE id = $1`, id)
		return err
	})
	return c, err
}

// ListProjectMembers leaves out admins, who use every project anyway.
func (p *Postgres) ListProjectMembers(ctx context.Context, projectID string) ([]domain.ProjectMember, error) {
	rows, err := p.pool.Query(ctx, `
SELECT u.id, u.display_name, u.disabled, m.added_at
FROM project_members m JOIN users u ON u.id = m.user_id
WHERE m.project_id = $1 AND u.role = 'user' AND u.deleted_at IS NULL ORDER BY u.display_name, u.id`, projectID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.ProjectMember, error) {
		var m domain.ProjectMember
		err := row.Scan(&m.ID, &m.DisplayName, &m.Disabled, &m.AddedAt)
		return m, err
	})
}

// AddProjectMembers adds all of the users or, when one does not exist or is an admin, none and returns ErrNotFound.
// Users who are members already stay.
func (p *Postgres) AddProjectMembers(ctx context.Context, projectID string, userIDs []string) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		var missing bool
		if err := tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM unnest($1::text[]) AS wanted (id)
               WHERE NOT EXISTS (SELECT 1 FROM users u WHERE u.id = wanted.id AND u.role = 'user' AND u.deleted_at IS NULL))`, userIDs).Scan(&missing); err != nil {
			return err
		}
		if missing {
			return ErrNotFound
		}
		_, err := tx.Exec(ctx, `
INSERT INTO project_members (project_id, user_id) SELECT DISTINCT $1, unnest($2::text[])
ON CONFLICT DO NOTHING`, projectID, userIDs)
		if isForeignKeyViolation(err) {
			return ErrNotFound
		}
		return err
	})
}

func (p *Postgres) RemoveProjectMember(ctx context.Context, projectID, userID string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM project_members WHERE project_id = $1 AND user_id = $2`, projectID, userID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
