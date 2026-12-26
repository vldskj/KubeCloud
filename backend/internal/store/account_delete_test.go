package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func exec(t *testing.T, db *Postgres, sql string, args ...any) {
	t.Helper()
	if _, err := db.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestDeleteUser(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	mustUser(t, db, "root", "admin")
	mustUser(t, db, "minji", "user", "platform")
	if err := db.CreateSession(ctx, "minji", "hash-minji", "s", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]error{"minji": ErrUserActive, "root": ErrUserActive, "nobody": ErrNotFound} {
		if err := db.DeleteUser(ctx, id); !errors.Is(err, want) {
			t.Errorf("delete %s: %v", id, err)
		}
	}
	if _, err := db.SessionUser(ctx, "s"); err != nil {
		t.Errorf("a refused delete ended the session: %v", err)
	}
	if _, err := db.UpdateUser(ctx, "minji", domain.UserUpdate{Disabled: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO sessions (id_hash, user_id, expires_at) VALUES ('late', 'minji', now() + interval '1 hour')`)
	if err := db.DeleteUser(ctx, "minji"); err != nil {
		t.Fatal(err)
	}
	var sessions int
	if err := db.pool.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE user_id = 'minji'`).Scan(&sessions); err != nil || sessions != 0 {
		t.Errorf("sessions left: %d %v", sessions, err)
	}

	// From here on they are like nobody, except that the ID stays theirs.
	if users, err := db.ListUsers(ctx); err != nil || len(users) != 1 || users[0].ID != "root" {
		t.Errorf("users: %+v %v", users, err)
	}
	if _, _, err := db.GetLogin(ctx, "minji"); !errors.Is(err, ErrNotFound) {
		t.Errorf("login: %v", err)
	}
	if err := db.ResetPassword(ctx, "minji", "h"); !errors.Is(err, ErrNotFound) {
		t.Errorf("reset: %v", err)
	}
	if _, err := db.UpdateUser(ctx, "minji", domain.UserUpdate{Disabled: ptr(false)}); !errors.Is(err, ErrNotFound) {
		t.Errorf("enable: %v", err)
	}
	if err := db.AddProjectMembers(ctx, "platform", []string{"minji"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("add to a project: %v", err)
	}
	if err := db.DeleteUser(ctx, "minji"); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete twice: %v", err)
	}
	if _, err := db.CreateUser(ctx, domain.User{ID: "minji", DisplayName: "x", Role: "user"}, "h", nil); !errors.Is(err, ErrUserIDRetired) {
		t.Errorf("the id for somebody else: %v", err)
	}
	if _, err := db.CreateUser(ctx, domain.User{ID: "root", DisplayName: "x", Role: "user"}, "h", nil); !errors.Is(err, ErrUserIDTaken) {
		t.Errorf("an id in use: %v", err)
	}
	var name, hash string
	var disabled bool
	var members int
	if err := db.pool.QueryRow(ctx, `SELECT display_name, password_hash, disabled, (SELECT count(*) FROM project_members WHERE user_id = 'minji') FROM users WHERE id = 'minji'`).
		Scan(&name, &hash, &disabled, &members); err != nil || name != "Name minji" || hash != "" || !disabled || members != 0 {
		t.Errorf("what is kept: %q %q %v %d %v", name, hash, disabled, members, err)
	}
}

// contents makes one of everything in a project, and in the order given each can be deleted again.
var contents = []struct{ table, insert string }{
	{"snapshots", `INSERT INTO snapshots (id, project_id, name, volume_id, volume_name, size_bytes) VALUES ('web-s', 'web', 's', 'gone', 'gone', 1)`},
	{"volumes", `INSERT INTO volumes (id, project_id, name, size_bytes) VALUES ('web-d', 'web', 'd', 5000)`},
	{"floating_ips", `INSERT INTO floating_ips (id, project_id, address) VALUES ('web-f', 'web', '10.9.9.9')`},
	{"virtual_machines", `INSERT INTO virtual_machines (id, project_id, name, image_id, status, cpu, memory_bytes, root_disk_bytes)
VALUES ('web-v', 'web', 'v', 'platform-cirros', 'Stopped', 2, 100, 1000)`},
	{"images", `INSERT INTO images (id, project_id, name, os_type, source_url, status, scope) VALUES ('web-i', 'web', 'i', 'linux', 'http://x/', 'Ready', 'project')`},
	{"networks", `INSERT INTO networks (id, project_id, name, ovn_vpc_name, status) VALUES ('web-n', 'web', 'n', 'web-n', 'Ready')`},
}

func TestDeleteProject(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	mustUser(t, db, "minji", "user")
	if _, err := db.CreateProject(ctx, "web", "Web", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.AddProjectMembers(ctx, "web", []string{"minji"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range contents {
		exec(t, db, c.insert)
		left, err := db.DeleteProject(ctx, "web", inNoCluster)
		counts := []int{left.VMs, left.Containers, left.Volumes, left.Snapshots, left.Images, left.Networks, left.LoadBalancers, left.FloatingIPs, left.KubernetesClusters}
		slices.Sort(counts)
		if !errors.Is(err, ErrProjectInUse) || counts[len(counts)-1] != 1 || counts[len(counts)-2] != 0 {
			t.Errorf("with one of %s: %+v %v", c.table, left, err)
		}
		exec(t, db, `DELETE FROM `+c.table+` WHERE project_id = 'web'`)
	}
	// These need a VPC, so its count hides whether they are counted.
	for _, c := range contents[len(contents)-1:] {
		exec(t, db, c.insert)
	}
	exec(t, db, subnetOfWeb)
	exec(t, db, containerOfWeb)
	exec(t, db, `INSERT INTO load_balancers (id, project_id, network_id, subnet_id, name, private_ip) VALUES ('web-lb', 'web', 'web-n', 'web-n-a', 'lb', '10.0.0.9')`)
	exec(t, db, kubernetesOfWeb)
	if left, err := db.DeleteProject(ctx, "web", inNoCluster); !errors.Is(err, ErrProjectInUse) || left != (domain.ProjectContents{Containers: 1, Networks: 1, LoadBalancers: 1, KubernetesClusters: 1}) {
		t.Errorf("%+v %v", left, err)
	}
	exec(t, db, `DELETE FROM kubernetes_workers WHERE cluster_id = 'k8s-web'`)
	for _, table := range []string{"kubernetes_clusters", "load_balancers", "containers", "subnets", "networks"} {
		exec(t, db, `DELETE FROM `+table+` WHERE project_id = 'web'`)
	}
	inUse := errors.New("the cluster still has a disk")
	if _, err := db.DeleteProject(ctx, "web", func() error { return inUse }); !errors.Is(err, inUse) {
		t.Errorf("with something left in the cluster: %v", err)
	}
	if _, err := db.DeleteProject(ctx, "web", inNoCluster); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateProject(ctx, "web", "Another", ""); !errors.Is(err, ErrProjectIDRetired) {
		t.Errorf("the id for another project: %v", err)
	}
	if _, err := db.DeleteProject(ctx, "web", inNoCluster); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete twice: %v", err)
	}
	if projects, err := db.ListUserProjects(ctx, "minji"); err != nil || len(projects) != 0 {
		t.Errorf("still a member: %+v %v", projects, err)
	}
}

// A new table of projects has to be counted in DeleteProject, or its rows would go without a word.
func TestDeleteProjectKnowsEveryTable(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	rows, err := db.pool.Query(ctx, `
SELECT DISTINCT conrelid::regclass::text FROM pg_constraint
WHERE contype = 'f' AND confrelid = 'projects'::regclass ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	want := []string{"containers", "floating_ips", "images", "kubernetes_clusters", "load_balancers", "networks", "project_members", "security_groups", "snapshots", "subnets", "virtual_machines", "volumes"}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("tables of a project are %v, %v; count new ones in DeleteProject and then add them here", got, err)
	}
}

func TestDeleteProjectWhileSomethingIsMade(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	for i := range 20 {
		id := fmt.Sprintf("web%d", i)
		if _, err := db.CreateProject(ctx, id, "Web", ""); err != nil {
			t.Fatal(err)
		}
		made := make(chan error, 1)
		go func() {
			_, err := db.pool.Exec(ctx, `INSERT INTO volumes (id, project_id, name, size_bytes) VALUES ($1 || '-d', $1, 'd', 1)`, id)
			made <- err
		}()
		_, deleted := db.DeleteProject(ctx, id, inNoCluster)
		if err := <-made; (err == nil) == (deleted == nil) {
			t.Fatalf("volume: %v, delete: %v", err, deleted)
		}
	}
}

func TestDeletedDefaultsStayDeleted(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	if left, err := db.DeleteProject(ctx, "data", inNoCluster); !errors.Is(err, ErrProjectInUse) || left.Images != 1 {
		t.Fatalf("with its image: %+v %v", left, err)
	}
	if err := db.DeleteImage(ctx, "data", "data-ubuntu-22"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeleteProject(ctx, "data", inNoCluster); err != nil {
		t.Fatal(err)
	}
	if err := db.ApplySchema(ctx); err != nil {
		t.Fatalf("the API would not start again: %v", err)
	}
	if projects, err := db.ListProjects(ctx); err != nil || len(projects) != 1 || projects[0].ID != "platform" {
		t.Errorf("%+v %v", projects, err)
	}
	if _, err := db.DeleteProject(ctx, "platform", inNoCluster); err != nil {
		t.Fatal(err)
	}
	if err := db.ApplySchema(ctx); err != nil {
		t.Fatal(err)
	}
	if projects, err := db.ListProjects(ctx); err != nil || len(projects) != 0 {
		t.Errorf("after the last one was deleted: %+v %v", projects, err)
	}
}

func TestProjectUsage(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	if p, err := db.CreateProject(ctx, "web", "Web", ""); err != nil || p.CPUMillis != 0 || p.MemoryBytes != 0 || p.DiskBytes != 0 {
		t.Fatalf("an empty project: %+v %v", p, err)
	}
	for _, c := range contents {
		exec(t, db, c.insert)
	}
	exec(t, db, subnetOfWeb)
	exec(t, db, containerOfWeb)
	exec(t, db, kubernetesOfWeb)
	p, err := db.GetProjectSummary(ctx, "web")
	if err != nil || p.CPUMillis != 6250 || p.MemoryBytes != 144 || p.DiskBytes != 6022 || p.SnapshotCount != 1 || p.FloatingIPCount != 1 || p.VMCount != 1 || p.ContainerCount != 1 || p.KubernetesClusterCount != 1 {
		t.Errorf("%+v %v", p, err)
	}
	if left, err := db.DeleteProject(ctx, "web", inNoCluster); !errors.Is(err, ErrProjectInUse) || left.Containers != 1 {
		t.Errorf("%+v %v", left, err)
	}
	if other, err := db.GetProjectSummary(ctx, "platform"); err != nil || other.CPUMillis != 0 || other.DiskBytes != 0 {
		t.Errorf("another project: %+v %v", other, err)
	}
}

func inNoCluster() error { return nil }

const subnetOfWeb = `INSERT INTO subnets (id, network_id, project_id, name, cidr, gateway, type, ovn_subnet_name, nad_name, status)
VALUES ('web-n-a', 'web-n', 'web', 'a', '10.0.0.0/24', '10.0.0.1', 'private', 'a', 'a', 'Ready')`

const containerOfWeb = `INSERT INTO containers (id, project_id, subnet_id, name, image, cpu_millis, memory_bytes, private_ip, restart_policy, command, env)
VALUES ('web-c', 'web', 'web-n-a', 'c', 'x', 250, 30, '10.0.0.5', 'always', '{}', '{}')`

// Two workers of 2 vCPU, 7 bytes of memory and 11 of disk each.
const kubernetesOfWeb = `INSERT INTO kubernetes_clusters (id, project_id, subnet_id, name, version, private_ip, machine_type_id, cpu, memory_bytes, root_disk_bytes, worker_count)
VALUES ('k8s-web', 'web', 'web-n-a', 'k', 'v1', '10.0.0.7', 'small', 2, 7, 11, 2);
INSERT INTO kubernetes_workers (id, cluster_id, version) VALUES ('k8s-web-1', 'k8s-web', 'v1'), ('k8s-web-2', 'k8s-web', 'v1')`

// The version before this one does not know deleted users: it could reset the password of one and enable them.
func TestDeletedUserAfterARollback(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	mustUser(t, db, "root", "admin")
	mustUser(t, db, "old", "admin")
	if _, err := db.UpdateUser(ctx, "old", domain.UserUpdate{Disabled: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteUser(ctx, "old"); err != nil {
		t.Fatal(err)
	}
	const enable = `UPDATE users SET disabled = false, password_hash = 'h' WHERE id = 'old'`
	if _, err := db.pool.Exec(ctx, enable); err == nil {
		t.Error("the database lets a deleted user be enabled")
	}

	// Should it have happened all the same, they count for nothing, and the API still starts.
	exec(t, db, `ALTER TABLE users DROP CONSTRAINT users_deleted_disabled`)
	exec(t, db, enable)
	exec(t, db, `INSERT INTO sessions (id_hash, user_id, expires_at) VALUES ('s', 'old', now() + interval '1 hour')`)
	if u, err := db.SessionUser(ctx, "s"); !errors.Is(err, ErrNotFound) {
		t.Errorf("their session works: %+v %v", u, err)
	}
	if err := db.CreateSession(ctx, "old", "h", "s2", time.Now().Add(time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Errorf("a new session: %v", err)
	}
	if _, err := db.UpdateUser(ctx, "root", domain.UserUpdate{Disabled: ptr(true)}); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("they count as an admin: %v", err)
	}
	if err := db.ApplySchema(ctx); err != nil {
		t.Fatalf("the API would not start: %v", err)
	}
	var disabled bool
	if err := db.pool.QueryRow(ctx, `SELECT disabled FROM users WHERE id = 'old'`).Scan(&disabled); err != nil || !disabled {
		t.Errorf("still enabled: %v", err)
	}
}

// What the cluster does not delete keeps its row, so that it can be deleted again.
func TestNetworkStaysWhenTheClusterRefuses(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	network, err := db.CreateNetwork(ctx, "platform", "app", "10.7.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	subnet, err := db.CreateSubnet(ctx, "platform", network.ID, "a", "10.7.1.0/24", "private", "")
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("refused")
	calls := 0
	refuse := func() error { calls++; return refused }
	if _, err := db.DeleteNetwork(ctx, "platform", network.ID, refuse); !errors.Is(err, ErrNetworkInUse) || calls != 0 {
		t.Errorf("a vpc in use got to the cluster: %v, %d calls", err, calls)
	}
	if _, err := db.DeleteSubnet(ctx, "platform", subnet.ID, refuse); !errors.Is(err, refused) {
		t.Errorf("subnet: %v", err)
	}
	if _, err := db.DeleteSubnet(ctx, "platform", subnet.ID, inNoCluster); err != nil {
		t.Errorf("subnet again: %v", err)
	}
	if _, err := db.DeleteNetwork(ctx, "platform", network.ID, refuse); !errors.Is(err, refused) {
		t.Errorf("vpc: %v", err)
	}
	if groups, err := db.ListSecurityGroups(ctx, "platform", network.ID); err != nil || len(groups) != 1 {
		t.Errorf("security groups of the vpc that stays: %v %v", groups, err)
	}
	if _, err := db.DeleteNetwork(ctx, "platform", network.ID, inNoCluster); err != nil {
		t.Errorf("vpc again: %v", err)
	}
}

// Deleting in the cluster takes long and reads the database: it must not hold one of the few connections meanwhile, and
// the row goes even when the request ran out of time.
func TestNetworkDeleteHoldsNoConnection(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	network, err := db.CreateNetwork(ctx, "platform", "app", "10.7.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	subnet, err := db.CreateSubnet(ctx, "platform", network.ID, "a", "10.7.1.0/24", "public", "")
	if err != nil {
		t.Fatal(err)
	}
	slowly := func(what string, remove func(ctx context.Context, clusterDelete func() error) error) {
		request, expire := context.WithCancel(ctx)
		defer expire()
		if err := remove(request, func() error {
			if n := db.pool.Stat().AcquiredConns(); n != 0 {
				t.Errorf("%s: %d connections held", what, n)
			}
			expire()
			return nil
		}); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	slowly("subnet", func(ctx context.Context, clusterDelete func() error) error {
		_, err := db.DeleteSubnet(ctx, "platform", subnet.ID, clusterDelete)
		return err
	})
	slowly("vpc", func(ctx context.Context, clusterDelete func() error) error {
		_, err := db.DeleteNetwork(ctx, "platform", network.ID, clusterDelete)
		return err
	})
	if _, err := db.GetNetwork(ctx, "platform", network.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("the row stays: %v", err)
	}
}

// A project made while the one with its ID is being deleted does not get the ID either.
func TestProjectIDRetiredWhileWaiting(t *testing.T) {
	db, ctx := accountDB(t), context.Background()
	if _, err := db.CreateProject(ctx, "web", "Web", ""); err != nil {
		t.Fatal(err)
	}
	created := make(chan error, 1)
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for _, q := range []string{`INSERT INTO deleted_projects (id, name) VALUES ('web', 'Web')`, `DELETE FROM projects WHERE id = 'web'`} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	go func() {
		_, err := db.CreateProject(ctx, "web", "Another", "")
		created <- err
	}()
	time.Sleep(200 * time.Millisecond) // it waits for the deletion now
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-created; !errors.Is(err, ErrProjectIDRetired) {
		t.Errorf("%v", err)
	}
}
