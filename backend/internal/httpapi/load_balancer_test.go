package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// copyLB gives the caller its own listeners and targets, as the database does.
func copyLB(lb domain.LoadBalancer) domain.LoadBalancer {
	lb.Listeners = slices.Clone(lb.Listeners)
	for i := range lb.Listeners {
		lb.Listeners[i].Targets = slices.Clone(lb.Listeners[i].Targets)
	}
	return lb
}

// read is copyLB with what a read adds to the targets.
func (s *fakeCatalogStore) read(lb domain.LoadBalancer) domain.LoadBalancer {
	lb = copyLB(lb)
	for _, l := range lb.Listeners {
		for i := range l.Targets {
			t := &l.Targets[i]
			for _, vm := range s.vms {
				for _, subnet := range s.subnets {
					if vm.ID == t.VMID && subnet.ID == vm.SubnetID {
						t.Subnet = subnet
						t.ReservedIPs, _ = s.ListSubnetReservedIPs(context.Background(), subnet.ID)
					}
				}
			}
		}
	}
	return lb
}

func (s *fakeCatalogStore) loadBalancersWhere(match func(domain.LoadBalancer) bool) []domain.LoadBalancer {
	out := []domain.LoadBalancer{}
	for _, lb := range s.loadBalancers {
		if match(lb) {
			lb = s.read(lb)
			if f := s.floatingIP(func(f domain.FloatingIP) bool { return f.Target != nil && f.Target.ID == lb.ID }); f != nil {
				lb.FloatingIP = &domain.FloatingIPRef{ID: f.ID, Address: f.Address}
			}
			out = append(out, lb)
		}
	}
	return out
}

func (s *fakeCatalogStore) ListLoadBalancers(_ context.Context, projectID, networkID string) ([]domain.LoadBalancer, error) {
	return s.loadBalancersWhere(func(lb domain.LoadBalancer) bool {
		return lb.ProjectID == projectID && (networkID == "" || lb.NetworkID == networkID)
	}), nil
}

func (s *fakeCatalogStore) GetLoadBalancer(_ context.Context, projectID, id string) (domain.LoadBalancer, error) {
	found := s.loadBalancersWhere(func(lb domain.LoadBalancer) bool { return lb.ProjectID == projectID && lb.ID == id })
	if len(found) == 0 {
		return domain.LoadBalancer{}, storepkg.ErrNotFound
	}
	return found[0], nil
}

func hasTarget(lb domain.LoadBalancer, vmID string) bool {
	return slices.ContainsFunc(lb.Listeners, func(l domain.LoadBalancerListener) bool {
		return slices.ContainsFunc(l.Targets, func(t domain.LoadBalancerTarget) bool { return t.ID() == vmID })
	})
}

func (s *fakeCatalogStore) ListLoadBalancersOfVM(_ context.Context, projectID, vmID string) ([]domain.LoadBalancer, error) {
	return s.loadBalancersWhere(func(lb domain.LoadBalancer) bool { return lb.ProjectID == projectID && hasTarget(lb, vmID) }), nil
}

func (s *fakeCatalogStore) ListAllLoadBalancers(context.Context) ([]domain.LoadBalancer, error) {
	all := s.loadBalancersWhere(func(domain.LoadBalancer) bool { return true })
	if s.onListAll != nil {
		s.onListAll()
	}
	return all, nil
}

func (s *fakeCatalogStore) ListSubnetReservedIPs(_ context.Context, subnetID string) ([]string, error) {
	var ips []string
	for _, lb := range s.loadBalancers {
		if lb.SubnetID == subnetID {
			ips = append(ips, lb.PrivateIP)
		}
	}
	containerMu.Lock()
	defer containerMu.Unlock()
	for _, c := range s.containers {
		if c.SubnetID == subnetID {
			ips = append(ips, c.PrivateIP)
		}
	}
	for _, d := range s.dns {
		if d.Subnet.ID == subnetID {
			ips = append(ips, d.PrivateIP)
		}
	}
	return ips, nil
}

func (s *fakeCatalogStore) listeners(in []domain.LoadBalancerListenerInput) ([]domain.LoadBalancerListener, error) {
	in, err := domain.NormalizeListeners(in)
	if err != nil {
		return nil, err
	}
	var out []domain.LoadBalancerListener
	for _, l := range in {
		targets := []domain.LoadBalancerTarget{}
		for _, id := range l.VMIDs {
			if !slices.ContainsFunc(s.vms, func(vm domain.VirtualMachine) bool { return vm.ID == id && vm.SubnetID != "" }) {
				return nil, storepkg.ErrLoadBalancerTarget
			}
			targets = append(targets, domain.LoadBalancerTarget{VMID: id, VMName: id, Status: "unknown"})
		}
		for _, id := range l.ContainerIDs {
			c, err := s.GetContainer(context.Background(), "platform", id)
			if err != nil {
				return nil, storepkg.ErrLoadBalancerTarget
			}
			targets = append(targets, domain.LoadBalancerTarget{ContainerID: id, ContainerName: c.Name, PrivateIP: c.PrivateIP, Status: "unknown"})
		}
		out = append(out, domain.LoadBalancerListener{Port: l.Port, TargetPort: l.TargetPort, Algorithm: l.Algorithm, AllowedCIDRs: l.AllowedCIDRs, Targets: targets})
	}
	return out, nil
}

func (s *fakeCatalogStore) CreateLoadBalancer(ctx context.Context, projectID, subnetID, name, privateIP string, in []domain.LoadBalancerListenerInput) (domain.LoadBalancer, error) {
	if len(name) > 63 {
		return domain.LoadBalancer{}, storepkg.ErrInvalidLoadBalancerName
	}
	subnet, err := s.GetSubnet(ctx, projectID, subnetID)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	for _, lb := range s.loadBalancers {
		if lb.Name == name {
			return domain.LoadBalancer{}, storepkg.ErrLoadBalancerNameTaken
		}
	}
	listeners, err := s.listeners(in)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	lb := domain.LoadBalancer{ID: "lb-" + name, ProjectID: projectID, NetworkID: subnet.NetworkID, SubnetID: subnetID, Name: name, PrivateIP: privateIP, Status: "Provisioning", Listeners: listeners, OVNName: "fjord-lb-" + name}
	s.loadBalancers = append(s.loadBalancers, lb)
	return s.read(lb), nil
}

func (s *fakeCatalogStore) ReplaceLoadBalancerListeners(_ context.Context, projectID, id string, in []domain.LoadBalancerListenerInput) (domain.LoadBalancer, error) {
	listeners, err := s.listeners(in)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	for i := range s.loadBalancers {
		if s.loadBalancers[i].ProjectID == projectID && s.loadBalancers[i].ID == id {
			if s.loadBalancers[i].Status == domain.LoadBalancerDeleting {
				return domain.LoadBalancer{}, storepkg.ErrLoadBalancerDeleting
			}
			s.loadBalancers[i].Listeners = listeners
			return s.read(s.loadBalancers[i]), nil
		}
	}
	return domain.LoadBalancer{}, storepkg.ErrNotFound
}

func (s *fakeCatalogStore) MarkLoadBalancerDeleting(_ context.Context, projectID, id string) error {
	for i, lb := range s.loadBalancers {
		if lb.ProjectID == projectID && lb.ID == id {
			s.loadBalancers[i].Status = domain.LoadBalancerDeleting
			return nil
		}
	}
	return storepkg.ErrNotFound
}

func (s *fakeCatalogStore) ListTargetSecurityGroups(_ context.Context, projectID string, vmIDs []string) (map[string][]domain.SecurityGroupDetail, error) {
	if s.vmGroupsErr != nil {
		return nil, s.vmGroupsErr
	}
	out := map[string][]domain.SecurityGroupDetail{}
	for _, id := range vmIDs {
		for _, ref := range s.vmGroups[id] {
			out[id] = append(out[id], s.groups[s.groupIndex(projectID, ref.ID)])
		}
	}
	return out, nil
}

func (s *fakeCatalogStore) DeleteLoadBalancer(_ context.Context, projectID, id string) error {
	n := len(s.loadBalancers)
	s.loadBalancers = slices.DeleteFunc(s.loadBalancers, func(lb domain.LoadBalancer) bool { return lb.ProjectID == projectID && lb.ID == id })
	if len(s.loadBalancers) == n {
		return storepkg.ErrNotFound
	}
	return s.deleteLBErr
}

func (s *fakeCatalogStore) RemoveLoadBalancerTarget(_ context.Context, projectID, vmID string) error {
	for _, lb := range s.loadBalancers {
		if lb.ProjectID != projectID {
			continue
		}
		for i := range lb.Listeners {
			lb.Listeners[i].Targets = slices.DeleteFunc(lb.Listeners[i].Targets, func(t domain.LoadBalancerTarget) bool { return t.ID() == vmID })
		}
	}
	return s.removeTargetErr
}

func (p *recordingNetworkProvisioner) loadBalancerCall(ctx context.Context, call string) error {
	if _, ok := ctx.Deadline(); !ok {
		call += " without a deadline"
	}
	p.loadBalancerDeadline, _ = ctx.Deadline()
	p.loadBalancerCalls = append(p.loadBalancerCalls, call)
	if p.onLoadBalancer != nil {
		return p.onLoadBalancer(call)
	}
	return nil
}

// ApplyLoadBalancer records "apply web 80:vm-1=10.0.0.5,vm-2= 443:".
func (p *recordingNetworkProvisioner) ApplyLoadBalancer(ctx context.Context, lb domain.LoadBalancer, subnet domain.Subnet, vpc string) error {
	call := "apply " + lb.Name
	for _, l := range lb.Listeners {
		var targets []string
		for _, t := range l.Targets {
			targets = append(targets, strings.TrimPrefix(t.ID(), "platform-")+"="+t.PrivateIP)
		}
		call += fmt.Sprintf(" %d:%s", l.Port, strings.Join(targets, ","))
	}
	if subnet.ID != lb.SubnetID || vpc != "fjord-vpc-app" {
		call += " in the wrong place"
	}
	return p.loadBalancerCall(ctx, call)
}

func (p *recordingNetworkProvisioner) DeleteLoadBalancer(ctx context.Context, lb domain.LoadBalancer, _ domain.Subnet, _ string) error {
	return p.loadBalancerCall(ctx, "delete "+lb.Name)
}

func (fakeNetworkStatusReader) SubnetAddresses(context.Context, domain.Subnet) (map[string]bool, error) {
	return nil, nil
}

func (fakeNetworkStatusReader) LoadBalancerState(context.Context, domain.LoadBalancer) (bool, map[string]string, error) {
	return false, nil, nil
}

type lbReader struct {
	floatingIPReader
	ips                        map[string]string
	used                       map[string]bool
	states                     map[string]string
	ipsErr, usedErr, statesErr error
}

func (r *lbReader) VirtualMachineIPs(context.Context, string) (map[string]string, error) {
	return r.ips, r.ipsErr
}

func (r *lbReader) SubnetAddresses(context.Context, domain.Subnet) (map[string]bool, error) {
	return r.used, r.usedErr
}

func (r *lbReader) LoadBalancerState(context.Context, domain.LoadBalancer) (bool, map[string]string, error) {
	return r.statesErr == nil, r.states, r.statesErr
}

type lbFixture struct {
	sgFixture
	reader *lbReader
	sync   *LoadBalancerSync
	deps   Dependencies
}

const (
	webBody  = `{"name":"web","subnetId":"platform-app-a","listeners":[{"port":80,"targetPort":8080,"vmIds":["platform-vm","platform-off"]}]}`
	webApply = "apply web 80:off=,vm=10.20.1.5"
)

func newLBFixture(t *testing.T, change func(*Dependencies)) lbFixture {
	reader := &lbReader{ips: map[string]string{"platform-vm": "10.20.1.5", "platform-private": "10.20.2.7"}}
	var deps *Dependencies
	f := newFloatingIPFixture(t, func(d *Dependencies) {
		d.NetworkStatusReader = reader
		if change != nil {
			change(d)
		}
		deps = d
	})
	f.store.subnets[1].CIDR = "10.20.2.0/24"
	router, sync, _, _, _ := NewRouterWithSyncs(*deps)
	f.router = router
	return lbFixture{f, reader, sync, *deps}
}

// withWeb adds a load balancer "web" on the public subnet and forgets the calls that made it.
func (f lbFixture) withWeb() lbFixture {
	f.t.Helper()
	f.expect("POST", "/load-balancers", strings.Replace(webBody, `"platform-vm","platform-off"`, `"platform-off","platform-vm"`, 1), 201, "")
	f.provisioner.loadBalancerCalls = nil
	return f
}

func (f lbFixture) wantCalls(want ...string) {
	f.t.Helper()
	if got := f.provisioner.loadBalancerCalls; !slices.Equal(got, want) {
		f.t.Errorf("cluster calls\n got %q\nwant %q", got, want)
	}
	f.provisioner.loadBalancerCalls = nil
}

// failCalls makes the numbered load balancer calls from now on fail, counting from 1.
// timeOutCalls is failCalls with the error of a change that used up its time.
func (f lbFixture) timeOutCalls(numbers ...int) {
	n := 0
	f.provisioner.onLoadBalancer = func(string) error {
		if n++; slices.Contains(numbers, n) {
			return fmt.Errorf("apply: %w", context.DeadlineExceeded)
		}
		return nil
	}
}

func (f lbFixture) failCalls(numbers ...int) {
	n := 0
	f.provisioner.onLoadBalancer = func(string) error {
		if n++; slices.Contains(numbers, n) {
			return errors.New("no")
		}
		return nil
	}
}

func targetsOf(lb any) []any {
	return lb.(map[string]any)["listeners"].([]any)[0].(map[string]any)["targets"].([]any)
}

func TestLoadBalancerRoutes(t *testing.T) {
	f := newLBFixture(t, nil)
	f.reader.used = map[string]bool{"10.20.1.252": true}
	f.reader.states = map[string]string{"80/platform-vm": "healthy", "80/platform-off": "healthy"}
	created := f.expect("POST", "/load-balancers", webBody, 201, "").(map[string]any)
	// .254 and .253 are kept for gateways and .252 is in use.
	if created["privateIp"] != "10.20.1.251" || created["floatingIp"] != nil {
		t.Errorf("created %v", created)
	}
	f.wantCalls("apply web 80:vm=10.20.1.5,off=")
	// The first one's address is taken even while the cluster does not know it.
	if second := f.expect("POST", "/load-balancers", strings.Replace(webBody, "web", "api", 1), 201, "").(map[string]any); second["privateIp"] != "10.20.1.250" {
		t.Errorf("second %v", second)
	}

	one := f.expect("GET", "/load-balancers/lb-web", "", 200, "")
	list := f.expect("GET", "/load-balancers?networkId=platform-app", "", 200, "").([]any)
	if len(list) != 2 || !reflect.DeepEqual(list[0], one) || one.(map[string]any)["status"] != "Ready" {
		t.Errorf("list %v\none %v", list, one)
	}
	targets := targetsOf(one)
	if vm := targets[0].(map[string]any); vm["status"] != "healthy" || vm["privateIp"] != "10.20.1.5" {
		t.Errorf("target %v", vm)
	}
	// The log may still hold the last state of a VM that is off.
	if off := targets[1].(map[string]any); off["status"] != "unknown" || off["privateIp"] != "" {
		t.Errorf("target that is off %v", off)
	}
	if other := f.expect("GET", "/load-balancers?networkId=other", "", 200, "").([]any); len(other) != 0 {
		t.Errorf("list of another vpc %v", other)
	}

	f.provisioner.loadBalancerCalls = nil
	const listeners = "/load-balancers/lb-web/listeners"
	replaced := f.expect("PUT", listeners, `{"listeners":[{"port":443,"targetPort":8443,"vmIds":[]}]}`, 200, "").(map[string]any)
	if l := replaced["listeners"].([]any); len(l) != 1 || l[0].(map[string]any)["port"] != 443.0 {
		t.Errorf("replaced %v", replaced)
	}
	f.wantCalls("apply web 443:")

	with := func(old, new string) string { return strings.Replace(webBody, old, new, 1) }
	for _, c := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"POST", "/load-balancers", `{`, 400, "INVALID_JSON"},
		{"POST", "/load-balancers", with(`"web"`, `" "`), 400, "INVALID_LOAD_BALANCER_REQUEST"},
		{"POST", "/load-balancers", with("web", strings.Repeat("w", 64)), 400, "INVALID_LOAD_BALANCER_REQUEST"},
		{"POST", "/load-balancers", with("platform-app-a", ""), 400, "INVALID_LOAD_BALANCER_REQUEST"},
		{"POST", "/load-balancers", with("8080", "0"), 400, "INVALID_LOAD_BALANCER_REQUEST"},
		{"POST", "/load-balancers", with("platform-app-a", "none"), 404, "SUBNET_NOT_FOUND"},
		{"POST", "/load-balancers", webBody, 409, "LOAD_BALANCER_NAME_TAKEN"},
		{"POST", "/load-balancers", strings.Replace(with("web", "new"), "platform-vm", "platform-pod", 1), 400, "INVALID_LOAD_BALANCER_TARGET"},
		{"PUT", listeners, `{`, 400, "INVALID_JSON"},
		{"PUT", listeners, `{"listeners":[]}`, 400, "INVALID_LOAD_BALANCER_REQUEST"},
		{"PUT", listeners, `{"listeners":[{"port":80,"targetPort":80,"vmIds":["none"]}]}`, 400, "INVALID_LOAD_BALANCER_TARGET"},
		{"PUT", "/load-balancers/none/listeners", `{"listeners":[{"port":80,"targetPort":80}]}`, 404, "LOAD_BALANCER_NOT_FOUND"},
		{"GET", "/load-balancers/none", "", 404, "LOAD_BALANCER_NOT_FOUND"},
		{"DELETE", "/load-balancers/none", "", 404, "LOAD_BALANCER_NOT_FOUND"},
	} {
		f.expect(c.method, c.path, c.body, c.status, c.code)
	}
	f.wantCalls()

	f.expect("DELETE", "/load-balancers/lb-web", "", 204, "")
	f.wantCalls("delete web")
	f.expect("GET", "/load-balancers/lb-web", "", 404, "LOAD_BALANCER_NOT_FOUND")

	f.store.deleteSubnetErr = storepkg.ErrSubnetHasLoadBalancers
	f.expect("DELETE", "/networks/platform-app/subnets/platform-app-a", "", 409, "SUBNET_HAS_LOAD_BALANCERS")
}

func TestLoadBalancersNeedVPCNetworking(t *testing.T) {
	f := newLBFixture(t, func(d *Dependencies) { d.VPCNetworkingUnavailable = true })
	f.expect("POST", "/load-balancers", webBody, 409, "VPC_NETWORKING_UNAVAILABLE")
	f.expect("GET", "/load-balancers", "", 200, "")
}

func TestLoadBalancerAddressIsNotGuessed(t *testing.T) {
	f := newLBFixture(t, nil)
	f.store.subnets[0].CIDR = "10.20.1.0/29"
	f.reader.used = map[string]bool{"10.20.1.1": true, "10.20.1.2": true, "10.20.1.3": true, "10.20.1.4": true}
	f.expect("POST", "/load-balancers", webBody, 409, "SUBNET_FULL")
	f.reader.used, f.reader.usedErr = nil, errors.New("no")
	f.expect("POST", "/load-balancers", webBody, 502, "LOAD_BALANCER_PROVISION_FAILED")
	f.wantCalls()
	if len(f.store.loadBalancers) != 0 {
		t.Errorf("stored %v", f.store.loadBalancers)
	}
}

func TestLoadBalancerCreateFailureLeavesNothing(t *testing.T) {
	f := newLBFixture(t, nil)
	f.failCalls(1)
	f.expect("POST", "/load-balancers", webBody, 502, "LOAD_BALANCER_PROVISION_FAILED")
	f.wantCalls("apply web 80:vm=10.20.1.5,off=", "delete web")
	if len(f.store.loadBalancers) != 0 {
		t.Errorf("stored %v", f.store.loadBalancers)
	}
}

// What is left in the cluster keeps its record, so the user can delete it.
func TestLoadBalancerCreateFailureKeepsWhatCannotBeRemoved(t *testing.T) {
	f := newLBFixture(t, nil)
	f.failCalls(1, 2)
	f.expect("POST", "/load-balancers", webBody, 502, "LOAD_BALANCER_PROVISION_FAILED")
	if lb := f.expect("GET", "/load-balancers/lb-web", "", 200, "").(map[string]any); lb["status"] != "Deleting" {
		t.Errorf("status %v", lb["status"])
	}
	f.wantCalls("apply web 80:vm=10.20.1.5,off=", "delete web")
	// The loop cleans it up and does not bring it to life.
	f.sync.round(context.Background())
	f.wantCalls("delete web")
	f.expect("GET", "/load-balancers/lb-web", "", 404, "LOAD_BALANCER_NOT_FOUND")
}

// A cluster that is only slow does not fail the create or the delete: the sync loop finishes either.
func TestLoadBalancerLeavesASlowClusterToTheLoop(t *testing.T) {
	f := newLBFixture(t, nil)
	f.timeOutCalls(1)
	f.expect("POST", "/load-balancers", webBody, 201, "")
	f.wantCalls("apply web 80:vm=10.20.1.5,off=")
	if lb := f.expect("GET", "/load-balancers/lb-web", "", 200, "").(map[string]any); lb["status"] == "Deleting" {
		t.Fatalf("status %v", lb["status"])
	}
	f.sync.round(context.Background())
	f.wantCalls("apply web 80:vm=10.20.1.5,off=")

	f.timeOutCalls(1)
	f.expect("DELETE", "/load-balancers/lb-web", "", 202, "")
	f.wantCalls("delete web")
	f.sync.round(context.Background())
	f.wantCalls("delete web")
	f.expect("GET", "/load-balancers/lb-web", "", 404, "LOAD_BALANCER_NOT_FOUND")
}

// A delete whose last step was done but answered too late is not an error.
func TestLoadBalancerDeleteAnsweredTooLate(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.store.deleteLBErr = fmt.Errorf("delete: %w", context.DeadlineExceeded)
	f.expect("DELETE", "/load-balancers/lb-web", "", 202, "")
	f.expect("GET", "/load-balancers/lb-web", "", 404, "LOAD_BALANCER_NOT_FOUND")
}

func TestFailedDeleteIsFinishedByTheLoop(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.provisioner.appliedGroups = nil
	f.failCalls(1, 2, 3)
	f.expect("DELETE", "/load-balancers/lb-web", "", 502, "LOAD_BALANCER_PROVISION_FAILED")
	// The pod may run on, so it is cut off from the network.
	if groups := f.provisioner.appliedGroups; len(groups) != 1 || groups[0].OVNName != "fjord-lb-web" || len(groups[0].Rules) != 0 {
		t.Errorf("groups %+v", groups)
	}
	if lb := f.expect("GET", "/load-balancers", "", 200, "").([]any)[0].(map[string]any); lb["status"] != "Deleting" {
		t.Errorf("status %v", lb["status"])
	}
	f.expect("PUT", "/load-balancers/lb-web/listeners", `{"listeners":[{"port":443,"targetPort":8443}]}`, 409, "LOAD_BALANCER_DELETING")
	f.expect("PUT", "/floating-ips/fip-1/target", `{"type":"load_balancer","id":"lb-web"}`, 409, "LOAD_BALANCER_DELETING")
	f.expect("DELETE", "/load-balancers/lb-web", "", 502, "LOAD_BALANCER_PROVISION_FAILED")
	f.wantCalls("delete web", "delete web")

	// VM addresses do not matter to a delete. A pod on a dead node must not keep the vpc locked for long.
	f.reader.ipsErr = errors.New("no")
	f.sync.round(context.Background())
	if left := time.Until(f.provisioner.loadBalancerDeadline); left > 5*time.Second {
		t.Errorf("the loop waits %v for a pod", left)
	}
	f.reader.ipsErr = nil
	f.wantCalls("delete web")
	f.provisioner.onLoadBalancer = func(string) error { return errors.New("no") }
	// Its address is not given to another one.
	f.expect("POST", "/load-balancers", strings.Replace(webBody, "web", "api", 1), 502, "LOAD_BALANCER_PROVISION_FAILED")
	if ip := f.store.loadBalancers[1].PrivateIP; ip != "10.20.1.251" {
		t.Errorf("the other one got %s", ip)
	}
	f.provisioner.onLoadBalancer = nil
	f.sync.round(context.Background())
	if len(f.store.loadBalancers) != 0 {
		t.Errorf("stored %+v", f.store.loadBalancers)
	}
}

// A load balancer whose pod cannot be removed must not keep its targets from being deleted, nor lead to an
// address that another VM may get.
func TestDeletingVMOfADeletingLoadBalancer(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.expect("POST", "/load-balancers", strings.Replace(webBody, "web", "api", 1), 201, "")
	f.failCalls(1)
	f.expect("DELETE", "/load-balancers/lb-web", "", 502, "LOAD_BALANCER_PROVISION_FAILED")
	f.provisioner.loadBalancerCalls = nil

	f.provisioner.appliedGroups, f.provisioner.groupErr = nil, errors.New("no")
	f.expect("DELETE", "/vms/platform-vm", "", 502, "LOAD_BALANCER_PROVISION_FAILED")
	if !hasTarget(f.store.loadBalancers[0], "platform-vm") || !hasTarget(f.store.loadBalancers[1], "platform-vm") {
		t.Error("the vm was taken out although the old pod could not be cut off")
	}
	f.wantCalls()
	f.expect("DELETE", "/vms/platform-vm", "", 204, "")
	f.wantCalls("apply api 80:off=")
	if groups := f.provisioner.appliedGroups; len(groups) != 2 || len(groups[1].Rules) != 0 {
		t.Errorf("groups %+v", groups)
	}
}

func TestDeleteStepsHaveTheirOwnTime(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.expect("PUT", "/floating-ips/fip-1/target", `{"type":"load_balancer","id":"lb-web"}`, 200, "")
	f.expect("DELETE", "/load-balancers/lb-web", "", 204, "")
	if !f.provisioner.loadBalancerDeadline.After(f.provisioner.detachDeadline) {
		t.Error("the pod gets only the time detaching the floating ip left over")
	}
}

func TestLoadBalancerOfAnotherProject(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.store.loadBalancers[0].ProjectID = "data"
	f.expect("GET", "/load-balancers/lb-web", "", 404, "LOAD_BALANCER_NOT_FOUND")
	f.expect("PUT", "/load-balancers/lb-web/listeners", `{"listeners":[{"port":80,"targetPort":80}]}`, 404, "LOAD_BALANCER_NOT_FOUND")
	f.expect("DELETE", "/load-balancers/lb-web", "", 404, "LOAD_BALANCER_NOT_FOUND")
	if list := f.expect("GET", "/load-balancers", "", 200, "").([]any); len(list) != 0 || len(f.store.loadBalancers) != 1 {
		t.Errorf("list %v, stored %v", list, f.store.loadBalancers)
	}
	f.wantCalls()
}

type hangingUpProvisioner struct {
	recordingProvisioner
	hangUp context.CancelFunc
}

func (p *hangingUpProvisioner) DeleteVirtualMachine(ctx context.Context, _ domain.VirtualMachine) error {
	p.hangUp()
	return ctx.Err()
}

func TestVMDeleteOutlivesItsClient(t *testing.T) {
	ctx, hangUp := context.WithCancel(context.Background())
	f := newLBFixture(t, func(d *Dependencies) { d.Provisioner = &hangingUpProvisioner{hangUp: hangUp} })
	f.router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("DELETE", "/api/v1/projects/platform/vms/platform-vm", nil).WithContext(ctx))
	if slices.ContainsFunc(f.store.vms, func(vm domain.VirtualMachine) bool { return vm.ID == "platform-vm" }) {
		t.Error("the vm record is left behind")
	}
}

func TestReplaceListenersFailureRestores(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	before := copyLB(f.store.loadBalancers[0])
	f.failCalls(1)
	f.expect("PUT", "/load-balancers/lb-web/listeners", `{"listeners":[{"port":443,"targetPort":8443}]}`, 502, "LOAD_BALANCER_PROVISION_FAILED")
	f.wantCalls("apply web 443:", webApply)
	if !reflect.DeepEqual(f.store.loadBalancers[0], before) {
		t.Errorf("stored %+v, want %+v", f.store.loadBalancers[0], before)
	}
}

func TestDeletingVMRemovesItFromLoadBalancersFirst(t *testing.T) {
	provisioner := &orderedProvisioner{}
	f := newLBFixture(t, func(d *Dependencies) { d.Provisioner = provisioner }).withWeb()
	deleted := false
	provisioner.onDelete = func() {
		deleted = true
		f.wantCalls("apply web 80:off=")
	}
	f.expect("DELETE", "/vms/platform-vm", "", 204, "")
	if !deleted || hasTarget(f.store.loadBalancers[0], "platform-vm") {
		t.Errorf("deleted %v, stored %+v", deleted, f.store.loadBalancers)
	}
	f.wantCalls()
}

type failingVMProvisioner struct{ recordingProvisioner }

func (*failingVMProvisioner) DeleteVirtualMachine(context.Context, domain.VirtualMachine) error {
	return errors.New("no")
}

// Whatever stops the delete, the VM stays and so does its place in the load balancers.
func TestDeletingVMStopsWhenLoadBalancerUpdateFails(t *testing.T) {
	const body = `{"name":"api","subnetId":"platform-app-a","listeners":[{"port":81,"targetPort":81,"vmIds":["platform-vm"]}]}`
	for name, c := range map[string]struct {
		provisioner Provisioner
		prepare     func(lbFixture)
		code        string
		calls       []string
	}{
		"second load balancer fails": {nil, func(f lbFixture) { f.failCalls(2) }, "LOAD_BALANCER_PROVISION_FAILED",
			[]string{"apply web 80:off=", "apply api 81:", webApply, "apply api 81:vm=10.20.1.5"}},
		"addresses cannot be read": {nil, func(f lbFixture) { f.reader.ipsErr = errors.New("no") }, "LOAD_BALANCER_PROVISION_FAILED", nil},
		"database fails after its commit": {nil, func(f lbFixture) { f.store.removeTargetErr = errors.New("no") }, "LOAD_BALANCER_FAILED",
			[]string{webApply, "apply api 81:vm=10.20.1.5"}},
		"floating ip stays attached": {nil, func(f lbFixture) { f.provisioner.floatingIPErr = errors.New("no") }, "FLOATING_IP_DETACH_FAILED",
			[]string{"apply web 80:off=", "apply api 81:", webApply, "apply api 81:vm=10.20.1.5"}},
		"vm cannot be deleted": {&failingVMProvisioner{}, func(lbFixture) {}, "VM_DELETE_FAILED",
			[]string{"apply web 80:off=", "apply api 81:", webApply, "apply api 81:vm=10.20.1.5"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLBFixture(t, func(d *Dependencies) { d.Provisioner = c.provisioner }).withWeb()
			f.expect("POST", "/load-balancers", body, 201, "")
			f.expect("PUT", "/floating-ips/fip-1/target", `{"type":"vm","id":"platform-vm"}`, 200, "")
			f.provisioner.loadBalancerCalls = nil
			c.prepare(f)
			if status, code, _ := f.send("DELETE", "/vms/platform-vm", ""); status < 500 || code != c.code {
				t.Errorf("got %d %s, want %s", status, code, c.code)
			}
			f.expect("GET", "/vms/platform-vm", "", 200, "")
			f.wantCalls(c.calls...)
			for _, lb := range f.store.loadBalancers {
				if !hasTarget(lb, "platform-vm") {
					t.Errorf("%s lost the vm", lb.Name)
				}
			}
		})
	}
}

func TestDeletingLoadBalancerDetachesFloatingIPFirst(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.expect("PUT", "/floating-ips/fip-1/target", `{"type":"load_balancer","id":"lb-web"}`, 200, "")

	f.provisioner.floatingIPErr = errors.New("no")
	f.expect("DELETE", "/load-balancers/lb-web", "", 502, "FLOATING_IP_DETACH_FAILED")
	f.wantCalls()
	if f.store.loadBalancers[0].Status == domain.LoadBalancerDeleting {
		t.Error("marked before its floating ip was detached")
	}

	f.provisioner.onLoadBalancer = func(string) error {
		if f.store.floatingIPs[0].Target != nil {
			t.Error("the load balancer went before its floating ip was detached")
		}
		return errors.New("no")
	}
	f.expect("DELETE", "/load-balancers/lb-web", "", 502, "LOAD_BALANCER_PROVISION_FAILED")
	f.expect("GET", "/load-balancers/lb-web", "", 200, "")
	f.provisioner.onLoadBalancer = nil
	f.expect("DELETE", "/load-balancers/lb-web", "", 204, "")
	f.wantCalls("delete web", "delete web")
	if len(f.store.floatingIPs) != 1 || f.store.floatingIPs[0].Status != "Available" {
		t.Errorf("floating ips %+v", f.store.floatingIPs)
	}
}

func TestFloatingIPAttachesToLoadBalancer(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	const target = "/floating-ips/fip-1/target"
	f.expect("PUT", target, `{"type":"load_balancer","id":"none"}`, 404, "LOAD_BALANCER_NOT_FOUND")
	got := f.expect("PUT", target, `{"type":"load_balancer","id":"lb-web"}`, 200, "").(map[string]any)["target"].(map[string]any)
	if got["type"] != "load_balancer" || got["id"] != "lb-web" || got["privateIp"] != "10.20.1.252" {
		t.Errorf("target %v", got)
	}
	if want := []string{"attach 10.20.1.252 fjord-vpc-app platform-app-a"}; !slices.Equal(f.provisioner.floatingIPCalls, want) {
		t.Errorf("cluster calls %v, want %v", f.provisioner.floatingIPCalls, want)
	}
	if lb := f.expect("GET", "/load-balancers/lb-web", "", 200, "").(map[string]any); !reflect.DeepEqual(lb["floatingIp"], map[string]any{"id": "fip-1", "address": "172.31.50.248"}) {
		t.Errorf("floating ip of the load balancer %v", lb["floatingIp"])
	}
	f.expect("DELETE", target, "", 200, "")
}

func TestFloatingIPRefusesPrivateLoadBalancer(t *testing.T) {
	f := newLBFixture(t, nil)
	f.expect("POST", "/load-balancers", strings.Replace(webBody, "platform-app-a", "platform-app-b", 1), 201, "")
	f.expect("PUT", "/floating-ips/fip-1/target", `{"type":"load_balancer","id":"lb-web"}`, 409, "TARGET_NOT_PUBLIC")
}

func TestLoadBalancerAnswersWhenClusterCannotBeRead(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.reader.states = map[string]string{"80/platform-off": "unknown", "80/platform-vm": "unknown"}
	f.reader.ipsErr, f.reader.statesErr = errors.New("no"), errors.New("no")
	for _, lb := range []any{f.expect("GET", "/load-balancers/lb-web", "", 200, ""), f.expect("GET", "/load-balancers", "", 200, "").([]any)[0]} {
		for _, target := range targetsOf(lb) {
			if target.(map[string]any)["status"] != "unknown" {
				t.Errorf("target %v", target)
			}
		}
	}
}

func TestBlockedBySecurityGroup(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.store.vmGroups = map[string][]domain.SecurityGroupRef{"platform-vm": {{ID: "sg-web"}}}
	blocked := func() []bool {
		t.Helper()
		var out []bool
		for _, target := range targetsOf(f.expect("GET", "/load-balancers/lb-web", "", 200, "")) {
			out = append(out, target.(map[string]any)["blockedBySecurityGroup"].(bool))
		}
		return out
	}
	// off has no groups, which leaves it open; vm is second.
	if got := blocked(); !slices.Equal(got, []bool{false, true}) {
		t.Errorf("without an inbound rule: %v", got)
	}
	port, listenerPort, source := 8080, 80, "10.20.1.252/32"
	rule := domain.SecurityGroupRule{Direction: "inbound", Protocol: "tcp", PortMin: &listenerPort, PortMax: &listenerPort, RemoteCIDR: &source}
	f.store.groups[1].Rules = append(f.store.groups[1].Rules, rule)
	if got := blocked(); !slices.Equal(got, []bool{false, true}) {
		t.Errorf("with only the listener port open: %v", got)
	}
	rule.PortMin, rule.PortMax = &port, &port
	f.store.groups[1].Rules = append(f.store.groups[1].Rules, rule)
	if got := blocked(); !slices.Equal(got, []bool{false, false}) {
		t.Errorf("with the target port open to the load balancer: %v", got)
	}
	f.store.groups[1].Rules, f.store.vmGroupsErr = nil, errors.New("no")
	if got := blocked(); !slices.Equal(got, []bool{false, false}) {
		t.Errorf("groups that cannot be read: %v", got)
	}
}

func TestReconcileFollowsAddresses(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	ctx := context.Background()
	f.sync.round(ctx)
	f.wantCalls() // a request has just written it
	f.reader.ips["platform-vm"] = "10.20.1.9"
	f.sync.round(ctx)
	f.sync.round(ctx)
	f.wantCalls("apply web 80:off=,vm=10.20.1.9")
}

// KubeVirt can report a running VM without an address for a while. That is not a VM that is off.
func TestReconcileKeepsTheAddressOfARunningVM(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.reader.ips["platform-vm"] = ""
	f.reader.states = map[string]string{"80/platform-vm": "healthy"}
	f.sync.round(context.Background())
	f.wantCalls()
	if vm := targetsOf(f.expect("GET", "/load-balancers/lb-web", "", 200, ""))[1].(map[string]any); vm["privateIp"] != "10.20.1.5" || vm["status"] != "healthy" {
		t.Errorf("target %v", vm)
	}
	delete(f.reader.ips, "platform-vm")
	f.sync.round(context.Background())
	f.wantCalls("apply web 80:off=,vm=")
}

func TestReconcileWaitsForAnUnknownAddress(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.reader.ips["platform-vm"] = ""
	_, f.sync, _, _, _ = NewRouterWithSyncs(f.deps) // the API restarts
	for range 3 {
		f.sync.round(context.Background())
	}
	f.wantCalls()
	f.sync.round(context.Background())
	f.sync.round(context.Background())
	f.wantCalls("apply web 80:off=,vm=")
}

// A guest agent names its VM's address, so a guest could send the traffic anywhere. An address that is refused
// counts as one that is not reported.
func TestTargetAddressFromTheGuestIsChecked(t *testing.T) {
	ctx := context.Background()
	for name, address := range map[string]string{
		"internet":               "8.8.8.8",
		"another subnet":         "10.20.2.9",
		"the load balancer":      "10.20.1.252",
		"another load balancer":  "10.20.1.251",
		"the subnet's gateway":   "10.20.1.1",
		"the egress gateway":     "10.20.1.254",
		"floating ips' gateway":  "10.20.1.253",
		"not an address":         "10.20.1.9:80",
		"an ipv6 way to say one": "::ffff:10.20.1.9",
	} {
		t.Run(name, func(t *testing.T) {
			f := newLBFixture(t, nil)
			f.store.subnets[0].Gateway = "10.20.1.1"
			f = f.withWeb()
			f.expect("POST", "/load-balancers", `{"name":"api","subnetId":"platform-app-a","listeners":[{"port":81,"targetPort":81}]}`, 201, "")
			f.provisioner.loadBalancerCalls = nil

			f.reader.ips["platform-vm"] = address
			f.sync.round(ctx)
			f.wantCalls()
			if vm := targetsOf(f.expect("GET", "/load-balancers/lb-web", "", 200, ""))[1].(map[string]any); vm["privateIp"] != "10.20.1.5" {
				t.Errorf("target %v", vm)
			}
			f.reader.ips["platform-vm"] = "10.20.1.9"
			f.sync.round(ctx)
			f.wantCalls("apply web 80:off=,vm=10.20.1.9")

			f.reader.ips["platform-vm"] = address
			_, f.sync, _, _, _ = NewRouterWithSyncs(f.deps) // the API restarts and knows no last address
			for range 3 {
				f.sync.round(ctx)
			}
			f.wantCalls("apply api 81:")
			f.sync.round(ctx)
			f.wantCalls("apply web 80:off=,vm=")
		})
	}
}

// An address the guest made up can go to a load balancer later. It must not live on as the last known one.
func TestLastKnownAddressIsCheckedAgain(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.reader.ips["platform-vm"] = "10.20.1.251"
	f.sync.round(context.Background())
	f.wantCalls("apply web 80:off=,vm=10.20.1.251")
	f.expect("POST", "/load-balancers", `{"name":"api","subnetId":"platform-app-a","listeners":[{"port":81,"targetPort":81}]}`, 201, "")
	f.provisioner.loadBalancerCalls = nil
	f.sync.round(context.Background())
	f.wantCalls("apply web 80:off=,vm=")
}

func TestReconcileSkipsWhenAddressesUnreadable(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.reader.ips, f.reader.ipsErr = nil, errors.New("no")
	f.sync.round(context.Background())
	f.wantCalls()
}

// A failed write leaves the cluster in an unknown state, also when the database is back to what was applied before.
func TestReconcileRepairsAFailedChange(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.failCalls(1, 2)
	f.expect("PUT", "/load-balancers/lb-web/listeners", `{"listeners":[{"port":443,"targetPort":8443}]}`, 502, "LOAD_BALANCER_PROVISION_FAILED")
	f.wantCalls("apply web 443:", webApply)
	f.sync.round(context.Background())
	f.wantCalls(webApply)
}

// The loop lists load balancers without a lock, so what it read may be old once it has one.
func TestReconcileDoesNotOverwriteAConcurrentChange(t *testing.T) {
	f := newLBFixture(t, nil).withWeb()
	f.reader.ips["platform-vm"] = "10.20.1.9"
	f.store.onListAll = func() {
		f.expect("PUT", "/load-balancers/lb-web/listeners", `{"listeners":[{"port":443,"targetPort":8443}]}`, 200, "")
	}
	f.sync.round(context.Background())
	for _, call := range f.provisioner.loadBalancerCalls {
		if call != "apply web 443:" {
			t.Errorf("the loop wrote back the old listeners: %q", call)
		}
	}
	f.provisioner.loadBalancerCalls = nil

	f.reader.ips["platform-vm"] = "10.20.1.10"
	f.store.onListAll = nil
	f.expect("PUT", "/load-balancers/lb-web/listeners", `{"listeners":[{"port":80,"targetPort":80,"vmIds":["platform-vm"]}]}`, 200, "")
	f.reader.ips["platform-vm"] = "10.20.1.11"
	f.provisioner.loadBalancerCalls = nil
	f.store.onListAll = func() { f.expect("DELETE", "/load-balancers/lb-web", "", 204, "") }
	f.sync.round(context.Background())
	f.wantCalls("delete web")
}

func TestReconcileWaitsForRequests(t *testing.T) {
	f := newLBFixture(t, nil)
	var running, overlapped atomic.Int32
	done := make(chan struct{})
	first := true
	f.provisioner.onLoadBalancer = func(string) error {
		if running.Add(1) > 1 {
			overlapped.Add(1)
		}
		defer running.Add(-1)
		if first {
			first = false
			go func() {
				defer close(done)
				f.sync.round(context.Background())
			}()
			time.Sleep(50 * time.Millisecond) // the loop now waits for the lock
		}
		return nil
	}
	f.expect("POST", "/load-balancers", webBody, 201, "")
	<-done
	if overlapped.Load() != 0 {
		t.Error("the loop changed the vpc during a request")
	}
}

func TestReconcileGoesOnAfterAFailure(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	f := newLBFixture(t, nil).withWeb()
	f.expect("POST", "/load-balancers", strings.Replace(webBody, "web", "api", 1), 201, "")
	f.provisioner.loadBalancerCalls = nil
	f.reader.ips["platform-vm"] = "10.20.1.9"
	f.provisioner.onLoadBalancer = func(call string) error {
		if strings.HasPrefix(call, "apply web") {
			return errors.New("broken")
		}
		return nil
	}
	for range 3 {
		f.sync.round(context.Background())
	}
	const web = "apply web 80:off=,vm=10.20.1.9"
	f.wantCalls(web, "apply api 80:vm=10.20.1.9,off=", web, web)
	if n := strings.Count(logged.String(), "broken"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, logged.String())
	}
}
