package store

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func containerInput(name, subnetID string) domain.ContainerInput {
	return domain.ContainerInput{Name: name, Image: "nginx:1.27", CPUMillis: 500, MemoryBytes: 1 << 30, SubnetID: subnetID}
}

func testContainer(t *testing.T, db *Postgres, name, subnetID, ip string) domain.Container {
	t.Helper()
	c, err := db.CreateContainer(context.Background(), "platform", ip, containerInput(name, subnetID))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(context.Background(), `DELETE FROM containers WHERE id = $1`, c.ID) })
	return c
}

func testFloatingIP(t *testing.T, db *Postgres) domain.FloatingIP {
	t.Helper()
	address := netip.MustParseAddr("198.51.100.7")
	f, err := db.AllocateFloatingIP(context.Background(), "platform", []domain.IPRange{{First: address, Last: address}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(context.Background(), `DELETE FROM floating_ips WHERE id = $1`, f.ID) })
	return f
}

func TestContainerLifecycle(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "ctr", 61)
	name := "Web-" + network.ID
	in := containerInput(name, subnet.ID)
	in.Command, in.Env = []string{"sh", "-c", "echo $HOME"}, []domain.EnvVar{{Name: "A", Value: "pa$$ \"x\"\n한글"}}
	c, err := db.CreateContainer(ctx, "platform", "10.61.1.250", in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM containers WHERE id = $1`, c.ID) })
	if !strings.HasPrefix(c.ID, "ctr-") || c.NetworkID != network.ID || c.NetworkName != network.Name || c.SubnetName != "a" || c.SubnetType != "private" ||
		c.RestartPolicy != "always" || c.Generation != 1 || c.Launched || c.Stopped || c.Deleting || c.DiskBytes != 10<<30 || c.FloatingIP != nil {
		t.Fatalf("created %+v", c)
	}
	if !slices.Equal(c.Command, in.Command) || !slices.Equal(c.Env, in.Env) {
		t.Errorf("command and env came back as %q %q", c.Command, c.Env)
	}
	if len(c.SecurityGroups) != 1 || c.SecurityGroups[0].Name != "default" {
		t.Errorf("no default group: %+v", c.SecurityGroups)
	}

	if _, err := db.CreateContainer(ctx, "platform", "10.61.1.249", containerInput(strings.ToLower(name), subnet.ID)); !errors.Is(err, ErrContainerNameTaken) {
		t.Errorf("same name ignoring case: %v", err)
	}
	if _, err := db.CreateContainer(ctx, "platform", "10.61.1.250", containerInput(name+"2", subnet.ID)); !errors.Is(err, ErrPrivateIPTaken) {
		t.Errorf("same address: %v", err)
	}
	if _, err := db.CreateContainer(ctx, "data", "10.61.1.249", containerInput(name+"2", subnet.ID)); !errors.Is(err, ErrNotFound) {
		t.Errorf("subnet of another project: %v", err)
	}
	if _, err := db.CreateContainer(ctx, "platform", "10.61.1.249", domain.ContainerInput{}); !errors.Is(err, domain.ErrInvalidContainer) {
		t.Errorf("empty input: %v", err)
	}

	// A late report about an older generation does not count for the new one.
	if err := db.MarkContainerLaunched(ctx, c.ID, 1); err != nil {
		t.Fatal(err)
	}
	if c, _ = db.GetContainer(ctx, "platform", c.ID); !c.Launched {
		t.Error("not launched")
	}
	if c, err = db.RestartContainer(ctx, "platform", c.ID); err != nil || c.Generation != 2 || c.Launched {
		t.Errorf("restart: %+v %v", c, err)
	}
	if err := errors.Join(db.MarkContainerLaunched(ctx, c.ID, 1), db.MarkContainerEnded(ctx, c.ID, 1, 3)); err != nil {
		t.Fatal(err)
	}
	if c, _ = db.GetContainer(ctx, "platform", c.ID); c.Launched || c.Ended != nil {
		t.Errorf("an old generation counts: %+v", c)
	}
	if err := db.MarkContainerEnded(ctx, c.ID, 2, 3); err != nil {
		t.Fatal(err)
	}
	if c, _ = db.GetContainer(ctx, "platform", c.ID); !c.Launched || c.Ended == nil || *c.Ended != 3 {
		t.Errorf("not ended: %+v", c)
	}
	if c, err = db.SetContainerImage(ctx, "platform", c.ID, " nginx:1.28 "); err != nil || c.Image != "nginx:1.28" || c.Generation != 3 || c.Launched || c.Ended != nil {
		t.Errorf("image: %+v %v", c, err)
	}
	if _, err := db.SetContainerImage(ctx, "platform", c.ID, "a b"); !errors.Is(err, domain.ErrInvalidContainer) {
		t.Errorf("bad image: %v", err)
	}
	if c, err = db.StopContainer(ctx, "platform", c.ID); err != nil || !c.Stopped {
		t.Errorf("stop: %+v %v", c, err)
	}
	if _, err := db.RestartContainer(ctx, "platform", c.ID); !errors.Is(err, ErrContainerStopped) {
		t.Errorf("restart while stopped: %v", err)
	}
	if c, err = db.SetContainerImage(ctx, "platform", c.ID, "nginx:1.29"); err != nil || !c.Stopped {
		t.Errorf("image while stopped: %+v %v", c, err)
	}
	if c, err = db.StartContainer(ctx, "platform", c.ID); err != nil || c.Stopped || c.Generation != 5 {
		t.Errorf("start: %+v %v", c, err)
	}
	if _, err := db.StopContainer(ctx, "data", c.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("container of another project: %v", err)
	}

	if err := db.SaveVPCDNS(ctx, subnet.NetworkID, subnet.ID, "10.61.1.252"); err != nil {
		t.Fatal(err)
	}
	if ips, _ := db.ListSubnetReservedIPs(ctx, subnet.ID); !slices.Equal(ips, []string{"10.61.1.250", "10.61.1.252"}) {
		t.Errorf("reserved %v", ips)
	}
	_, err = db.DeleteSubnet(ctx, "platform", subnet.ID, nil)
	if dnsErr := db.DeleteVPCDNS(ctx, subnet.NetworkID); dnsErr != nil {
		t.Fatal(dnsErr)
	}
	if !errors.Is(err, ErrSubnetHasContainers) {
		t.Errorf("delete the subnet of a container: %v", err)
	}
	if err := db.MarkContainerDeleting(ctx, "platform", c.ID); err != nil {
		t.Fatal(err)
	}
	for what, change := range map[string]func() error{
		"start": func() error { _, err := db.StartContainer(ctx, "platform", c.ID); return err },
		"stop":  func() error { _, err := db.StopContainer(ctx, "platform", c.ID); return err },
		"image": func() error { _, err := db.SetContainerImage(ctx, "platform", c.ID, "a"); return err },
		"groups": func() error {
			_, err := db.SetContainerSecurityGroups(ctx, "platform", c.ID, []string{"x"})
			return err
		},
	} {
		if err := change(); !errors.Is(err, ErrContainerDeleting) {
			t.Errorf("%s while deleting: %v", what, err)
		}
	}
	if ips, _ := db.ListSubnetReservedIPs(ctx, subnet.ID); !slices.Equal(ips, []string{"10.61.1.250"}) {
		t.Errorf("a container being deleted gave up its address: %v", ips)
	}
	if err := db.DeleteContainer(ctx, "platform", c.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteContainer(ctx, "platform", c.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete twice: %v", err)
	}
}

func TestContainerSecurityGroups(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "ctrsg", 62)
	other, _ := sgTestVPC(t, db, "ctrsg-other", 63)
	c := testContainer(t, db, "sg-"+network.ID, subnet.ID, "10.62.1.250")
	web, err := db.CreateSecurityGroup(ctx, "platform", network.ID, "web", "")
	if err != nil {
		t.Fatal(err)
	}
	port, all := 80, "0.0.0.0/0"
	if _, err := db.AddSecurityGroupRules(ctx, "platform", web.ID, []domain.SecurityGroupRuleInput{{Direction: "inbound", Protocol: "tcp", PortMin: &port, PortMax: &port, RemoteCIDR: &all}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetContainerSecurityGroups(ctx, "platform", c.ID, []string{web.ID, defaultGroup(t, db, other.ID).ID}); !errors.Is(err, ErrSecurityGroupUnknown) {
		t.Errorf("group of another vpc: %v", err)
	}
	if _, err := db.SetContainerSecurityGroups(ctx, "platform", c.ID, nil); !errors.Is(err, ErrSecurityGroupUnknown) {
		t.Errorf("no groups: %v", err)
	}
	if got, _ := db.GetContainer(ctx, "platform", c.ID); len(got.SecurityGroups) != 1 || got.SecurityGroups[0].Name != "default" {
		t.Errorf("a refused change left %+v", got.SecurityGroups)
	}
	got, err := db.SetContainerSecurityGroups(ctx, "platform", c.ID, []string{web.ID, web.ID})
	if err != nil || len(got.SecurityGroups) != 1 || got.SecurityGroups[0].ID != web.ID || got.Generation != c.Generation {
		t.Errorf("set groups: %+v %v", got, err)
	}
	if g, _ := db.GetSecurityGroup(ctx, "platform", web.ID); g.ContainerCount != 1 || g.VMCount != 0 {
		t.Errorf("counts %d containers, %d vms", g.ContainerCount, g.VMCount)
	}
	users, err := db.ListSecurityGroupContainers(ctx, "platform", web.ID)
	if err != nil || len(users) != 1 || users[0].ID != c.ID || users[0].PrivateIP != "10.62.1.250" || len(users[0].SecurityGroups) != 1 {
		t.Errorf("containers of the group: %+v %v", users, err)
	}
	if err := db.DeleteSecurityGroup(ctx, "platform", web.ID); !errors.Is(err, ErrSecurityGroupInUse) {
		t.Errorf("delete a group in use: %v", err)
	}
	groups, err := db.ListTargetSecurityGroups(ctx, "platform", []string{c.ID})
	if err != nil || len(groups[c.ID]) != 1 || len(groups[c.ID][0].Rules) != 1 {
		t.Errorf("groups as a target: %+v %v", groups, err)
	}
}

func TestContainerAsTarget(t *testing.T) {
	db := sgTestDB(t)
	ctx := context.Background()
	network, subnet := sgTestVPC(t, db, "ctrlb", 64)
	c := testContainer(t, db, "lb-"+network.ID, subnet.ID, "10.64.1.250")
	vm := network.ID + "-vm"
	lbTestVM(t, db, vm, "vm", subnet.ID)
	if _, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "taken", "10.64.1.250", []domain.LoadBalancerListenerInput{listener(80, 80)}); !errors.Is(err, ErrLoadBalancerIPTaken) {
		t.Errorf("a load balancer took a container's address: %v", err)
	}
	if _, err := db.pool.Exec(ctx, `
INSERT INTO kubernetes_clusters (id, project_id, subnet_id, name, version, private_ip, machine_type_id, cpu, memory_bytes, root_disk_bytes, worker_count)
VALUES ($1, 'platform', $2, $1, 'v1.36.0', '10.64.1.249', 'small', 2, 1, 1, 0)`, "k8s-"+network.ID, subnet.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeleteKubernetesCluster(ctx, "k8s-"+network.ID) })
	both := domain.LoadBalancerListenerInput{Port: 80, TargetPort: 8080, VMIDs: []string{vm}, ContainerIDs: []string{c.ID, c.ID}}
	lb, err := db.CreateLoadBalancer(ctx, "platform", subnet.ID, "lb", "10.64.1.251", []domain.LoadBalancerListenerInput{both, {Port: 81, TargetPort: 80, ContainerIDs: []string{c.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.pool.Exec(ctx, `DELETE FROM load_balancers WHERE id = $1`, lb.ID) })
	if _, err := db.CreateContainer(ctx, "platform", "10.64.1.251", containerInput("x-"+network.ID, subnet.ID)); !errors.Is(err, ErrPrivateIPTaken) {
		t.Errorf("a container took a load balancer's address: %v", err)
	}
	targets := lb.Listeners[0].Targets
	if len(targets) != 2 || targets[0].VMID != vm || targets[0].ContainerID != "" || targets[0].PrivateIP != "" ||
		targets[1].ContainerID != c.ID || targets[1].ContainerName != c.Name || targets[1].PrivateIP != "10.64.1.250" || targets[1].ID() != c.ID || targets[1].Subnet.ID != subnet.ID {
		t.Fatalf("targets %+v", targets)
	}
	slices.Sort(targets[0].ReservedIPs)
	if !slices.Equal(targets[0].ReservedIPs, []string{"10.64.1.249", "10.64.1.250", "10.64.1.251"}) {
		t.Errorf("a vm may have %v", targets[0].ReservedIPs)
	}
	if lbs, err := db.ListLoadBalancersOfContainer(ctx, "platform", c.ID); err != nil || len(lbs) != 1 || lbs[0].ID != lb.ID {
		t.Errorf("load balancers of the container: %+v %v", lbs, err)
	}
	if err := db.RemoveLoadBalancerContainer(ctx, "platform", c.ID); err != nil {
		t.Fatal(err)
	}
	if lb, _ = db.GetLoadBalancer(ctx, "platform", lb.ID); len(lb.Listeners[0].Targets) != 1 || len(lb.Listeners[1].Targets) != 0 {
		t.Errorf("after removing the container: %+v", lb.Listeners)
	}
	if lb, err = db.ReplaceLoadBalancerListeners(ctx, "platform", lb.ID, []domain.LoadBalancerListenerInput{both}); err != nil || len(lb.Listeners[0].Targets) != 2 {
		t.Errorf("replace: %+v %v", lb, err)
	}

	f := domain.FloatingIPTarget{Type: domain.FloatingIPTargetContainer, ID: c.ID, NetworkID: network.ID, PrivateIP: c.PrivateIP}
	ip := testFloatingIP(t, db)
	if got, err := db.AttachFloatingIP(ctx, "platform", ip.ID, f); err != nil || got.Target.Name != c.Name {
		t.Errorf("attach: %+v %v", got, err)
	}
	if got, _ := db.GetContainer(ctx, "platform", c.ID); got.FloatingIP == nil || got.FloatingIP.Address != ip.Address {
		t.Errorf("floating ip of the container: %+v", got.FloatingIP)
	}
	_ = db.DetachFloatingIP(ctx, "platform", ip.ID)

	if err := db.MarkContainerDeleting(ctx, "platform", c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReplaceLoadBalancerListeners(ctx, "platform", lb.ID, []domain.LoadBalancerListenerInput{both}); !errors.Is(err, ErrLoadBalancerTarget) {
		t.Errorf("target being deleted: %v", err)
	}
	if _, err := db.AttachFloatingIP(ctx, "platform", ip.ID, f); !errors.Is(err, ErrFloatingIPTargetGone) {
		t.Errorf("floating ip for a container being deleted: %v", err)
	}
}
