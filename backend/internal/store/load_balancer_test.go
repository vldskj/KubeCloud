package store

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func lbTestVM(t *testing.T, db *Postgres, id, name, subnetID string) {
	t.Helper()
	if _, err := db.pool.Exec(context.Background(), `
INSERT INTO virtual_machines (id, project_id, name, image_id, machine_type_id, status, subnet_id, cpu, memory_bytes, root_disk_bytes)
SELECT $1, 'platform', $2, 'platform-cirros', id, 'Running', $3, cpu, memory_bytes, root_disk_bytes FROM machine_types LIMIT 1`, id, name, subnetID); err != nil {
		t.Fatal(err)
	}
}

func listener(port, targetPort int, vms ...string) domain.LoadBalancerListenerInput {
	return domain.LoadBalancerListenerInput{Port: port, TargetPort: targetPort, VMIDs: vms}
}

func TestLoadBalancerLifecycle(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "lb", 51)
	other, err := db.CreateSubnet(ctx, "platform", network.ID, "b", "10.51.2.0/24", "private", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.pool.Exec(ctx, `DELETE FROM virtual_machines WHERE subnet_id = $1`, other.ID)
		_, _ = db.DeleteSubnet(ctx, "platform", other.ID, nil)
	})
	vm1, vm2 := network.ID+"-vm1", network.ID+"-vm2"
	lbTestVM(t, db, vm1, "web-1", subnet.ID)
	lbTestVM(t, db, vm2, "web-2", other.ID) // another subnet of the same VPC is fine

	lb, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "Web", "10.51.1.10",
		[]domain.LoadBalancerListenerInput{listener(80, 8080, vm1, vm2, vm1), {Port: 443, TargetPort: 8443, Algorithm: "source_ip", AllowedCIDRs: []string{"10.0.0.5/8"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM load_balancers WHERE id = $1`, lb.ID) })
	if !strings.HasPrefix(lb.ID, "lb-") || lb.OVNName != "fjord-"+lb.ID || lb.Status != "Provisioning" || lb.PrivateIP != "10.51.1.10" ||
		lb.NetworkID != network.ID || lb.NetworkName != network.Name || lb.SubnetName != "a" || lb.FloatingIP != nil {
		t.Fatalf("created %+v", lb)
	}
	if len(lb.Listeners) != 2 {
		t.Fatalf("listeners %+v", lb.Listeners)
	}
	web, tls := lb.Listeners[0], lb.Listeners[1]
	if web.Port != 80 || web.TargetPort != 8080 || web.Algorithm != "round_robin" || web.AllowedCIDRs[0] != "0.0.0.0/0" || len(web.Targets) != 2 ||
		web.Targets[0].VMID != vm1 || web.Targets[0].VMName != "web-1" || web.Targets[0].Status != "unknown" || web.Targets[1].VMName != "web-2" {
		t.Errorf("web listener %+v", web)
	}
	// What the reported address of a target is checked against.
	if a, b := web.Targets[0], web.Targets[1]; a.Subnet.CIDR != subnet.CIDR || a.Subnet.Gateway != subnet.Gateway || a.Subnet.Type != subnet.Type ||
		!slices.Equal(a.ReservedIPs, []string{"10.51.1.10"}) || b.Subnet.CIDR != "10.51.2.0/24" || len(b.ReservedIPs) != 0 {
		t.Errorf("subnets of the targets %+v, %+v", a, b)
	}
	if tls.Algorithm != "source_ip" || tls.AllowedCIDRs[0] != "10.0.0.0/8" || tls.Targets == nil || len(tls.Targets) != 0 {
		t.Errorf("tls listener %+v", tls)
	}

	if _, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "WEB", "10.51.1.11", []domain.LoadBalancerListenerInput{listener(80, 80)}); !errors.Is(err, ErrLoadBalancerNameTaken) {
		t.Errorf("same name ignoring case: %v", err)
	}
	if _, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "api", "10.51.1.10", []domain.LoadBalancerListenerInput{listener(80, 80)}); !errors.Is(err, ErrLoadBalancerIPTaken) {
		t.Errorf("same address: %v", err)
	}
	if _, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "api", "10.51.1.11", nil); !errors.Is(err, ErrInvalidListeners) {
		t.Errorf("no listeners: %v", err)
	}
	if _, err := db.CreateLoadBalancer(ctx, "data", subnet.ID, "api", "10.51.1.11", []domain.LoadBalancerListenerInput{listener(80, 80)}); !errors.Is(err, ErrNotFound) {
		t.Errorf("subnet of another project: %v", err)
	}
	if lbs, _ := db.ListLoadBalancers(ctx, "platform", network.ID); len(lbs) != 1 {
		t.Errorf("failed creates left %+v", lbs)
	}

	if got, err := db.GetLoadBalancer(ctx, "platform", lb.ID); err != nil || got.Name != "Web" || len(got.Listeners[0].Targets) != 2 {
		t.Errorf("get %+v %v", got, err)
	}
	if _, err := db.GetLoadBalancer(ctx, "data", lb.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("get of another project: %v", err)
	}
	if lbs, err := db.ListLoadBalancers(ctx, "platform", ""); err != nil || len(lbs) == 0 {
		t.Errorf("list of the project: %v %v", lbs, err)
	}
	if lbs, err := db.ListLoadBalancers(ctx, "data", network.ID); err != nil || len(lbs) != 0 {
		t.Errorf("list of another project: %v %v", lbs, err)
	}
	if lbs, err := db.ListLoadBalancersOfVM(ctx, "platform", vm2); err != nil || len(lbs) != 1 || lbs[0].ID != lb.ID {
		t.Errorf("of vm: %v %v", lbs, err)
	}
	if ips, err := db.ListSubnetReservedIPs(ctx, subnet.ID); err != nil || len(ips) != 1 || ips[0] != "10.51.1.10" {
		t.Errorf("ips %v %v", ips, err)
	}
	all, err := db.ListAllLoadBalancers(ctx)
	found := false
	for _, a := range all {
		found = found || a.ID == lb.ID && len(a.Listeners) == 2
	}
	if err != nil || !found {
		t.Errorf("all: %v", err)
	}

	// The listeners are replaced as a whole.
	replaced, err := db.ReplaceLoadBalancerListeners(ctx, "platform", lb.ID, []domain.LoadBalancerListenerInput{listener(80, 9090, vm2)})
	if err != nil {
		t.Fatal(err)
	}
	if len(replaced.Listeners) != 1 || replaced.Listeners[0].TargetPort != 9090 || len(replaced.Listeners[0].Targets) != 1 || replaced.Listeners[0].Targets[0].VMID != vm2 {
		t.Errorf("replaced %+v", replaced.Listeners)
	}
	if _, err := db.ReplaceLoadBalancerListeners(ctx, "platform", lb.ID, []domain.LoadBalancerListenerInput{listener(80, 80), listener(80, 81)}); !errors.Is(err, ErrInvalidListeners) {
		t.Errorf("replace with a repeated port: %v", err)
	}
	if _, err := db.ReplaceLoadBalancerListeners(ctx, "data", lb.ID, []domain.LoadBalancerListenerInput{listener(80, 80)}); !errors.Is(err, ErrNotFound) {
		t.Errorf("replace in another project: %v", err)
	}
	if got, _ := db.GetLoadBalancer(ctx, "platform", lb.ID); len(got.Listeners) != 1 || got.Listeners[0].TargetPort != 9090 {
		t.Errorf("a refused replace changed %+v", got.Listeners)
	}

	if err := db.RemoveLoadBalancerTarget(ctx, "platform", vm2); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetLoadBalancer(ctx, "platform", lb.ID); len(got.Listeners[0].Targets) != 0 {
		t.Errorf("target left %+v", got.Listeners[0].Targets)
	}

	if err := db.DeleteLoadBalancer(ctx, "data", lb.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete in another project: %v", err)
	}
	if err := db.DeleteLoadBalancer(ctx, "platform", lb.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteLoadBalancer(ctx, "platform", lb.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete twice: %v", err)
	}
	var left int
	if err := db.pool.QueryRow(ctx, `SELECT count(*) FROM load_balancer_listeners WHERE load_balancer_id = $1`, lb.ID).Scan(&left); err != nil || left != 0 {
		t.Errorf("listeners left: %d %v", left, err)
	}
}

func TestLoadBalancerRefusesVMOfAnotherVPC(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	_, subnet := sgTestVPC(t, db, "lbvpc-a", 52)
	foreign, foreignSubnet := sgTestVPC(t, db, "lbvpc-b", 53)
	mine := subnet.ID + "-vm"
	lbTestVM(t, db, mine, "mine", subnet.ID)
	lbTestVM(t, db, foreign.ID+"-vm", "foreign", foreignSubnet.ID)

	for name, vms := range map[string][]string{"another vpc": {foreign.ID + "-vm"}, "missing": {"nope"}, "mixed": {mine, foreign.ID + "-vm"}} {
		_, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "web", "10.52.1.10", []domain.LoadBalancerListenerInput{listener(80, 80, vms...)})
		if !errors.Is(err, ErrLoadBalancerTarget) {
			t.Errorf("%s: %v", name, err)
		}
	}
	lb, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "web", "10.52.1.10", []domain.LoadBalancerListenerInput{listener(80, 80, mine)})
	if err != nil {
		t.Fatalf("a refused create must leave nothing behind: %v", err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM load_balancers WHERE id = $1`, lb.ID) })
	if _, err := db.ReplaceLoadBalancerListeners(ctx, "platform", lb.ID, []domain.LoadBalancerListenerInput{listener(80, 80, foreign.ID+"-vm")}); !errors.Is(err, ErrLoadBalancerTarget) {
		t.Errorf("replace with another vpc's vm: %v", err)
	}
	if got, _ := db.GetLoadBalancer(ctx, "platform", lb.ID); len(got.Listeners[0].Targets) != 1 {
		t.Errorf("a refused replace changed %+v", got.Listeners)
	}
}

// The VM is in the load balancer's own VPC here, which does not happen, so that only its project can be the reason.
func TestVMOfAnotherProjectIsNoTarget(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "crossvpc", 54)
	vm := subnet.ID + "-vm"
	lbTestVM(t, db, vm, "theirs", subnet.ID)
	if _, err := db.pool.Exec(ctx, `UPDATE virtual_machines SET project_id = 'data' WHERE id = $1`, vm); err != nil {
		t.Fatal(err)
	}

	if _, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "web", "10.54.1.10", []domain.LoadBalancerListenerInput{listener(80, 80, vm)}); !errors.Is(err, ErrLoadBalancerTarget) {
		t.Errorf("load balancer: %v", err)
	}

	address := netip.MustParseAddr("203.0.113.77")
	f, err := db.AllocateFloatingIP(ctx, "platform", []domain.IPRange{{First: address, Last: address}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM floating_ips WHERE id = $1`, f.ID) })
	target := domain.FloatingIPTarget{Type: domain.FloatingIPTargetVM, ID: vm, NetworkID: network.ID, PrivateIP: "10.54.1.5"}
	if _, err := db.AttachFloatingIP(ctx, "platform", f.ID, target); !errors.Is(err, ErrFloatingIPTargetGone) {
		t.Errorf("floating ip: %v", err)
	}
}

func TestDeleteSubnetRefusedWithLoadBalancer(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	_, subnet := sgTestVPC(t, db, "lbsubnet", 54)
	lb, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "web", "10.54.1.10", []domain.LoadBalancerListenerInput{listener(80, 80)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeleteSubnet(ctx, "platform", subnet.ID, nil); !errors.Is(err, ErrSubnetHasLoadBalancers) {
		t.Fatalf("delete subnet: %v", err)
	}
	if err := db.DeleteLoadBalancer(ctx, "platform", lb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeleteSubnet(ctx, "platform", subnet.ID, nil); err != nil {
		t.Errorf("delete subnet after the load balancer: %v", err)
	}
}

func TestDeletingVMRemovesItsTargets(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "lbvm", 55)
	vm1, vm2 := network.ID+"-vm1", network.ID+"-vm2"
	lbTestVM(t, db, vm1, "one", subnet.ID)
	lbTestVM(t, db, vm2, "two", subnet.ID)
	lb, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "web", "10.55.1.10", []domain.LoadBalancerListenerInput{listener(80, 80, vm1, vm2)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM load_balancers WHERE id = $1`, lb.ID) })
	if err := db.DeleteVirtualMachine(ctx, "platform", vm1); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetLoadBalancer(ctx, "platform", lb.ID)
	if err != nil || len(got.Listeners[0].Targets) != 1 || got.Listeners[0].Targets[0].VMID != vm2 {
		t.Errorf("targets after the delete: %+v %v", got.Listeners, err)
	}
}

func TestAttachFloatingIPToLoadBalancer(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "lbfip", 56)
	_, _ = db.pool.Exec(ctx, `DELETE FROM floating_ips WHERE address << '203.0.113.0/24'`)
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM floating_ips WHERE address << '203.0.113.0/24'`) })
	lb, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "edge", "10.56.1.10", []domain.LoadBalancerListenerInput{listener(80, 80)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM load_balancers WHERE id = $1`, lb.ID) })
	fip, err := db.AllocateFloatingIP(ctx, "platform", []domain.IPRange{{First: netip.MustParseAddr("203.0.113.40"), Last: netip.MustParseAddr("203.0.113.40")}})
	if err != nil {
		t.Fatal(err)
	}
	target := domain.FloatingIPTarget{Type: domain.FloatingIPTargetLoadBalancer, ID: lb.ID, NetworkID: network.ID, PrivateIP: lb.PrivateIP}
	gone := target
	gone.ID = "lb-none"
	if _, err := db.AttachFloatingIP(ctx, "platform", fip.ID, gone); !errors.Is(err, ErrFloatingIPTargetGone) {
		t.Errorf("attach to a missing load balancer: %v", err)
	}
	attached, err := db.AttachFloatingIP(ctx, "platform", fip.ID, target)
	if err != nil {
		t.Fatal(err)
	}
	if attached.Target == nil || attached.Target.Name != "edge" || attached.Target.Type != "load_balancer" {
		t.Errorf("attached %+v", attached.Target)
	}
	got, err := db.GetLoadBalancer(ctx, "platform", lb.ID)
	if err != nil || got.FloatingIP == nil || got.FloatingIP.ID != fip.ID || got.FloatingIP.Address != "203.0.113.40" {
		t.Errorf("load balancer %+v %v", got.FloatingIP, err)
	}
}

func TestLoadBalancerNameIsValidated(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	_, subnet := sgTestVPC(t, db, "lbname", 57)
	for name, bad := range map[string]string{"blank": "  ", "empty": "", "64 characters": strings.Repeat("a", 64)} {
		if _, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, bad, "10.57.1.10", []domain.LoadBalancerListenerInput{listener(80, 80)}); !errors.Is(err, ErrInvalidLoadBalancerName) {
			t.Errorf("%s: %v", name, err)
		}
	}
	lb, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "  "+strings.Repeat("a", 63)+" ", "10.57.1.10", []domain.LoadBalancerListenerInput{listener(80, 80)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM load_balancers WHERE id = $1`, lb.ID) })
	if lb.Name != strings.Repeat("a", 63) {
		t.Errorf("name %q was not trimmed", lb.Name)
	}
}

// holdLocks opens a transaction for a test to take locks in, standing in for another request, and returns it
// with its backend's pid.
func holdLocks(t *testing.T, db *Postgres) (pgx.Tx, int32) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return tx, pid
}

// waitBlockedBy waits until some query waits on a lock held by the backend pid.
func waitBlockedBy(t *testing.T, db *Postgres, pid int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		err := db.pool.QueryRow(context.Background(), `
SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND $1 = ANY (pg_blocking_pids(pid)))`, pid).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no query is waiting for the lock")
}

// Deleting a VM takes the VM and then its targets. Replacing listeners must take the same rows in the same
// order: with the old targets deleted first it waits for the VM while the delete waits for the targets.
func TestReplacingListenersWhileDeletingVMDoesNotDeadlock(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "lbrace", 58)
	vm := network.ID + "-vm"
	lbTestVM(t, db, vm, "doomed", subnet.ID)
	lb, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "web", "10.58.1.10", []domain.LoadBalancerListenerInput{listener(80, 80, vm)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM load_balancers WHERE id = $1`, lb.ID) })

	// The delete of the VM has started: it holds the VM.
	deleting, pid := holdLocks(t, db)
	if _, err := deleting.Exec(ctx, `SELECT 1 FROM virtual_machines WHERE id = $1 FOR UPDATE`, vm); err != nil {
		t.Fatal(err)
	}
	replaced := make(chan error, 1)
	go func() {
		_, err := db.ReplaceLoadBalancerListeners(ctx, "platform", lb.ID, []domain.LoadBalancerListenerInput{listener(80, 80, vm)})
		replaced <- err
	}()
	waitBlockedBy(t, db, pid)
	// The delete goes on to the targets and finishes.
	if _, err := deleting.Exec(ctx, `DELETE FROM virtual_machines WHERE id = $1`, vm); err != nil {
		t.Fatalf("delete of the vm: %v", err)
	}
	if err := deleting.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-replaced; !errors.Is(err, ErrLoadBalancerTarget) {
		t.Errorf("replace with the deleted vm: %v", err)
	}
	if got, err := db.GetLoadBalancer(ctx, "platform", lb.ID); err != nil || len(got.Listeners) != 1 || len(got.Listeners[0].Targets) != 0 {
		t.Errorf("load balancer after the delete: %+v %v", got.Listeners, err)
	}
}

// Deleting a public subnet takes the subnet and then its network. Creating a load balancer must take them in
// that order too: its insert alone takes the network first and then waits for the subnet.
func TestCreatingLoadBalancerWhileDeletingSubnetDoesNotDeadlock(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "lbsub", 59)

	deleting, pid := holdLocks(t, db)
	if _, err := deleting.Exec(ctx, `SELECT 1 FROM subnets WHERE id = $1 FOR UPDATE`, subnet.ID); err != nil {
		t.Fatal(err)
	}
	created := make(chan error, 1)
	go func() {
		_, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "web", "10.59.1.10", []domain.LoadBalancerListenerInput{listener(80, 80)})
		created <- err
	}()
	waitBlockedBy(t, db, pid)
	if _, err := deleting.Exec(ctx, `SELECT 1 FROM networks WHERE id = $1 FOR UPDATE`, network.ID); err != nil {
		t.Fatalf("lock of the network: %v", err)
	}
	if _, err := deleting.Exec(ctx, `DELETE FROM subnets WHERE id = $1`, subnet.ID); err != nil {
		t.Fatal(err)
	}
	if err := deleting.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-created; !errors.Is(err, ErrNotFound) {
		t.Errorf("create in the deleted subnet: %v", err)
	}
}

func TestLoadBalancerMarkedDeleting(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	_, subnet := sgTestVPC(t, db, "lb-deleting", 58)
	lb, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "web", "10.58.1.10", []domain.LoadBalancerListenerInput{listener(80, 80)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM load_balancers WHERE id = $1`, lb.ID) })
	if err := db.MarkLoadBalancerDeleting(ctx, "data", lb.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("mark in another project: %v", err)
	}
	for range 2 {
		if err := db.MarkLoadBalancerDeleting(ctx, "platform", lb.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := db.GetLoadBalancer(ctx, "platform", lb.ID); err != nil || got.Status != domain.LoadBalancerDeleting {
		t.Errorf("marked %+v %v", got, err)
	}
	if _, err := db.ReplaceLoadBalancerListeners(ctx, "platform", lb.ID, []domain.LoadBalancerListenerInput{listener(81, 81)}); !errors.Is(err, ErrLoadBalancerDeleting) {
		t.Errorf("replace while deleting: %v", err)
	}
	if ips, err := db.ListSubnetReservedIPs(ctx, subnet.ID); err != nil || len(ips) != 1 {
		t.Errorf("reserved while deleting: %v %v", ips, err)
	}
	if err := db.ApplySchema(ctx); err != nil {
		t.Errorf("schema again: %v", err)
	}
	if err := db.DeleteLoadBalancer(ctx, "platform", lb.ID); err != nil {
		t.Error(err)
	}
}

func TestListTargetSecurityGroups(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "lb-groups", 59)
	open, noRules, bare := network.ID+"-open", network.ID+"-none", network.ID+"-bare"
	for _, id := range []string{open, noRules, bare} {
		lbTestVM(t, db, id, id, subnet.ID)
	}
	for vm, name := range map[string]string{open: "open", noRules: "none"} {
		group, err := db.CreateSecurityGroup(ctx, "platform", network.ID, name, "")
		if err != nil {
			t.Fatal(err)
		}
		if vm == open {
			port, cidr := 8080, "10.59.0.0/16"
			if _, err := db.AddSecurityGroupRules(ctx, "platform", group.ID, []domain.SecurityGroupRuleInput{{Direction: "inbound", Protocol: "tcp", PortMin: &port, PortMax: &port, RemoteCIDR: &cidr}}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.SetVirtualMachineSecurityGroups(ctx, "platform", vm, []string{group.ID}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.ListTargetSecurityGroups(ctx, "platform", []string{open, noRules, bare})
	if err != nil {
		t.Fatal(err)
	}
	source := netip.MustParseAddr("10.59.1.10")
	if !domain.InboundAllowed(got[open], source, 8080) || domain.InboundAllowed(got[open], source, 80) ||
		domain.InboundAllowed(got[noRules], source, 8080) || !domain.InboundAllowed(got[bare], source, 8080) {
		t.Errorf("groups %+v", got)
	}
	if got, err := db.ListTargetSecurityGroups(ctx, "data", []string{open}); err != nil || len(got) != 0 {
		t.Errorf("of another project: %v %v", got, err)
	}
}
