package store

import (
	"context"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestAudit(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	clean := func() { _, _ = db.pool.Exec(ctx, `DELETE FROM audit_logs`) }
	clean()
	t.Cleanup(clean)
	read := func() []domain.AuditEntry {
		t.Helper()
		entries, err := db.ListAudit(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}

	// Neither the user nor the project has to exist: the log outlives them.
	id, err := db.StartAudit(ctx, domain.AuditEntry{UserID: "minji", ProjectID: "no-more", Action: "POST /vms"})
	if err != nil {
		t.Fatal(err)
	}
	if e := read(); len(e) != 1 || e[0].ID != id || e[0].Status != 0 || e[0].Count != 1 || time.Since(e[0].At) > time.Minute {
		t.Fatalf("started: %+v", e)
	}
	if err := db.FinishAudit(ctx, id, "web", 409, "BUSY"); err != nil {
		t.Fatal(err)
	}
	if e := read()[0]; e.UserID != "minji" || e.ProjectID != "no-more" || e.Action != "POST /vms" || e.TargetID != "web" || e.Status != 409 || e.ErrorCode != "BUSY" {
		t.Errorf("finished: %+v", e)
	}
	clean()

	// The project's name is the one it had then.
	if _, err := db.pool.Exec(ctx, `INSERT INTO projects (id, name, description) VALUES ('audited', 'Before', '')`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM projects WHERE id = 'audited'`) })
	refused := domain.AuditEntry{UserID: "minji", ProjectID: "audited", Action: "GET /vms", Status: 404}
	if _, err := db.StartAudit(ctx, refused); err != nil {
		t.Fatal(err)
	}
	if err := db.CountAudit(ctx, refused); err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, `DELETE FROM projects WHERE id = 'audited'`); err != nil {
		t.Fatal(err)
	}
	if e := read(); len(e) != 2 || e[0].ProjectName != "Before" || e[1].ProjectName != "Before" {
		t.Errorf("project name: %+v", e)
	}
	clean()

	nobody := domain.AuditEntry{Action: "POST /login", Status: 401, ErrorCode: "LOGIN_FAILED"}
	minji := nobody
	minji.UserID = "minji"
	for _, e := range []domain.AuditEntry{nobody, nobody, minji, nobody} {
		if err := db.CountAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if e := read(); len(e) != 2 || e[0].UserID != "minji" || e[0].Count != 1 || e[1].UserID != "" || e[1].Count != 3 {
		t.Fatalf("counted: %+v", e)
	}
	// After a minute there is a new line, and old ones go.
	if _, err := db.pool.Exec(ctx, `UPDATE audit_logs SET at = now() - interval '2 minutes'`); err != nil {
		t.Fatal(err)
	}
	if err := db.CountAudit(ctx, nobody); err != nil {
		t.Fatal(err)
	}
	if e := read(); len(e) != 3 || e[0].Count != 1 {
		t.Errorf("a minute later: %+v", e)
	}
	if err := db.DeleteOldAudit(ctx, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if e := read(); len(e) != 1 {
		t.Errorf("after deleting old ones: %+v", e)
	}
}
