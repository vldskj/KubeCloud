package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

func (s *fakeCatalogStore) GetVPCDNS(_ context.Context, networkID string) (domain.VPCDNS, error) {
	d, ok := s.dns[networkID]
	if !ok {
		return d, storepkg.ErrNotFound
	}
	for _, sn := range s.subnets {
		if sn.NetworkID != networkID {
			continue
		}
		for _, vm := range s.vms {
			if vm.SubnetID == sn.ID {
				d.VMs = append(d.VMs, vm)
			}
		}
	}
	return d, nil
}

func (s *fakeCatalogStore) ListVPCDNS(ctx context.Context) ([]domain.VPCDNS, error) {
	var out []domain.VPCDNS
	for _, n := range s.networks {
		if d, err := s.GetVPCDNS(ctx, n.ID); err == nil {
			out = append(out, d)
		}
	}
	return out, nil
}

func (s *fakeCatalogStore) ListNetworksWithoutDNS(ctx context.Context) ([]domain.Network, error) {
	var out []domain.Network
	for _, n := range s.networks {
		if subnets, _ := s.ListSubnets(ctx, n.ProjectID, n.ID); len(subnets) > 0 && s.dns[n.ID].PrivateIP == "" {
			out = append(out, n)
		}
	}
	return out, nil
}

func (s *fakeCatalogStore) SaveVPCDNS(_ context.Context, networkID, subnetID, privateIP string) error {
	d := domain.VPCDNS{PrivateIP: privateIP}
	for _, n := range s.networks {
		if n.ID == networkID {
			d.Network = n
		}
	}
	for _, sn := range s.subnets {
		if sn.ID == subnetID {
			d.Subnet = sn
		}
	}
	if s.dns == nil {
		s.dns = map[string]domain.VPCDNS{}
	}
	s.dns[networkID] = d
	return nil
}

func (s *fakeCatalogStore) DeleteVPCDNS(_ context.Context, networkID string) error {
	delete(s.dns, networkID)
	return nil
}

func (p *recordingNetworkProvisioner) ApplyVPCDNS(_ context.Context, d domain.VPCDNS, records []domain.DNSRecord) error {
	p.dnsCalls = append(p.dnsCalls, fmt.Sprint("apply ", d.Subnet.ID, " ", d.PrivateIP, " ", records))
	return p.dnsErr
}

func (p *recordingNetworkProvisioner) DeleteVPCDNS(_ context.Context, d domain.VPCDNS) error {
	p.dnsCalls = append(p.dnsCalls, "delete "+d.Subnet.ID)
	return p.dnsErr
}

func (p *recordingNetworkProvisioner) ReleaseVPCDNS(_ context.Context, d domain.VPCDNS) error {
	p.dnsCalls = append(p.dnsCalls, "release "+d.Subnet.ID+" "+d.PrivateIP)
	return p.releaseErr
}

func (p *recordingProvisioner) SetVirtualMachineDNS(_ context.Context, vm domain.VirtualMachine, vpcDNS bool) error {
	p.dnsCalls = append(p.dnsCalls, fmt.Sprint(vm.ID, " ", vpcDNS))
	return nil
}

type dnsStatusReader struct {
	fakeNetworkStatusReader
	ips     *map[string]string
	err     *error
	missing *string // a subnet only the store has
}

func (r dnsStatusReader) GetSubnetStatus(_ context.Context, s domain.Subnet) (string, string, error) {
	if s.ID == *r.missing {
		return "Missing", "", nil
	}
	return "Ready", "", nil
}

func (r dnsStatusReader) VirtualMachineIPs(context.Context, string) (map[string]string, error) {
	return *r.ips, *r.err
}

func (dnsStatusReader) SubnetAddresses(context.Context, domain.Subnet) (map[string]bool, error) {
	return map[string]bool{}, nil
}

type dnsFixture struct {
	store   *fakeCatalogStore
	np      *recordingNetworkProvisioner
	vms     *recordingProvisioner
	ips     map[string]string
	ipsErr  error
	missing string
	deps    Dependencies
	router  http.Handler
	sync    *VPCDNSSync
}

func newDNSFixture(subnets ...string) *dnsFixture {
	f := &dnsFixture{
		store: &fakeCatalogStore{networks: []domain.Network{{ID: "platform-app", ProjectID: "platform", Name: "app", CIDR: "10.0.0.0/16", OVNVPCName: "fjord-vpc-platform-app"}}},
		np:    &recordingNetworkProvisioner{},
		vms:   &recordingProvisioner{},
		ips:   map[string]string{},
	}
	for i, id := range subnets {
		f.store.subnets = append(f.store.subnets, domain.Subnet{ID: id, ProjectID: "platform", NetworkID: "platform-app", Name: id,
			Type: "private", CIDR: fmt.Sprintf("10.0.%d.0/24", i), Gateway: fmt.Sprintf("10.0.%d.1", i)})
	}
	f.deps = Dependencies{Store: f.store, NetworkProvisioner: f.np, Provisioner: f.vms, VPCDNS: true,
		NetworkStatusReader: dnsStatusReader{ips: &f.ips, err: &f.ipsErr, missing: &f.missing}}
	f.restart()
	return f
}

func (f *dnsFixture) restart() { f.router, _, f.sync, _, _ = NewRouterWithSyncs(f.deps) }

// calls returns the DNS calls since the last time.
func (f *dnsFixture) calls() []string {
	calls := append(f.np.dnsCalls, f.vms.dnsCalls...)
	f.np.dnsCalls, f.vms.dnsCalls = nil, nil
	return calls
}

func (f *dnsFixture) do(method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, httptest.NewRequest(method, "/api/v1/projects/platform"+path, strings.NewReader(body)))
	return rec
}

func wantCalls(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: calls\n %s\nwant\n %s", what, strings.Join(got, "\n "), strings.Join(want, "\n "))
	}
}

func TestFirstSubnetGetsDNSServer(t *testing.T) {
	f := newDNSFixture()
	if rec := f.do("POST", "/networks/platform-app/subnets", `{"name":"a","cidr":"10.0.9.0/24"}`); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	calls := f.calls()
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "apply ") || len(f.store.dns) != 1 {
		t.Errorf("calls %v, saved %v", calls, f.store.dns)
	}
	f.do("POST", "/networks/platform-app/subnets", `{"name":"b","cidr":"10.0.8.0/24"}`)
	wantCalls(t, "second subnet", f.calls())
}

// The subnet is made even when its VPC's server is not; the loop tries again.
func TestSubnetSurvivesDNSFailure(t *testing.T) {
	f := newDNSFixture()
	f.np.dnsErr = errors.New("no cluster")
	if rec := f.do("POST", "/networks/platform-app/subnets", `{"name":"a","cidr":"10.0.9.0/24"}`); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	f.np.dnsErr = nil
	f.calls()
	f.sync.round(context.Background())
	if calls := f.calls(); len(calls) != 1 || !strings.HasPrefix(calls[0], "apply ") {
		t.Errorf("calls %v", calls)
	}
}

func TestDNSSyncFollowsVMs(t *testing.T) {
	f := newDNSFixture("a", "b")
	ctx := context.Background()
	f.store.vms = []domain.VirtualMachine{
		{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"},
		{ID: "platform-db", ProjectID: "platform", Name: "DB", SubnetID: "b"},
	}
	f.ips["platform-web"] = "10.0.0.5"
	f.ips["platform-elsewhere"] = "10.0.0.9"

	f.sync.round(ctx) // a VPC from before DNS
	wantCalls(t, "first round", f.calls(), "apply a 10.0.0.252 [{web 10.0.0.5}]", "platform-web true", "platform-db true")
	f.sync.round(ctx)
	wantCalls(t, "nothing new", f.calls())

	f.ips["platform-db"] = "10.0.1.7"
	f.sync.round(ctx)
	wantCalls(t, "db starts", f.calls(), "apply a 10.0.0.252 [{web 10.0.0.5} {db 10.0.1.7}]")

	f.ips["platform-db"] = "" // runs, but nobody knows where
	f.sync.round(ctx)
	wantCalls(t, "db's address unknown", f.calls())

	f.ipsErr = errors.New("cluster away")
	f.ips = map[string]string{}
	f.sync.round(ctx)
	wantCalls(t, "addresses unknown", f.calls())

	f.ipsErr = nil
	f.np.dnsErr = errors.New("no")
	f.sync.round(ctx)
	f.np.dnsErr = nil
	f.calls()
	f.sync.round(ctx)
	wantCalls(t, "both off, after a failure", f.calls(), "apply a 10.0.0.252 []")
}

func TestDeleteSubnetMovesDNSServer(t *testing.T) {
	f := newDNSFixture("a", "b")
	f.sync.round(context.Background())
	f.calls()
	if rec := f.do("DELETE", "/networks/platform-app/subnets/a", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	wantCalls(t, "move", f.calls(), "delete a", "apply b 10.0.1.252 []")

	f.np.dnsErr = errors.New("pod stays")
	if rec := f.do("DELETE", "/networks/platform-app/subnets/b", ""); rec.Code != http.StatusBadGateway || len(f.store.subnets) != 1 || len(f.store.dns) != 1 {
		t.Fatalf("failed delete: %d %s", rec.Code, rec.Body)
	}
	f.np.dnsErr = nil
	f.calls()
	if rec := f.do("DELETE", "/networks/platform-app/subnets/b", ""); rec.Code != http.StatusNoContent || len(f.store.dns) != 0 {
		t.Fatalf("last: %d %s", rec.Code, rec.Body)
	}
	wantCalls(t, "last subnet", f.calls(), "delete b", "release b 10.0.1.252")
}

// A failure after the pod is gone leaves the record, so the loop brings the server back.
func TestDeleteLastSubnetFailsHalfWay(t *testing.T) {
	f := newDNSFixture("a")
	f.sync.round(context.Background())
	f.calls()
	f.np.releaseErr = errors.New("cluster away")
	if rec := f.do("DELETE", "/networks/platform-app/subnets/a", ""); rec.Code != http.StatusBadGateway || len(f.store.dns) != 1 || len(f.store.subnets) != 1 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	f.calls()
	f.sync.round(context.Background())
	wantCalls(t, "next round", f.calls(), "apply a 10.0.0.252 []")
}

func TestDNSServerSkipsSubnetMissingInCluster(t *testing.T) {
	f := newDNSFixture("a", "b")
	f.missing = "a"
	f.sync.round(context.Background())
	wantCalls(t, "first round", f.calls(), "apply b 10.0.1.252 []")
}

func TestTurningDNSOffRemovesServers(t *testing.T) {
	f := newDNSFixture("a")
	f.store.vms = []domain.VirtualMachine{{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}}
	f.sync.round(context.Background())
	f.calls()
	f.deps.VPCDNS = false
	f.restart()
	f.np.releaseErr = errors.New("cluster away")
	f.sync.round(context.Background())
	if len(f.store.dns) != 1 {
		t.Error("record gone before the cluster is clean")
	}
	f.np.releaseErr = nil
	f.calls()
	f.sync.round(context.Background())
	wantCalls(t, "off", f.calls(), "delete a", "release a 10.0.0.252", "platform-web false")
	if len(f.store.dns) != 0 {
		t.Error("record stays")
	}
	f.sync.round(context.Background())
	wantCalls(t, "still off", f.calls())
}

func TestVMAsksDNSServerOfItsVPC(t *testing.T) {
	f := newDNSFixture("a")
	f.store.createdPlan = domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web", ProjectID: "platform", Name: "web", SubnetID: "a"}, Subnet: &f.store.subnets[0]}
	create := func() bool {
		t.Helper()
		f.vms.plans = nil
		rec := f.do("POST", "/vms", `{"name":"web","imageId":"i","machineTypeId":"small","subnetId":"a"}`)
		if rec.Code != http.StatusCreated || len(f.vms.plans) != 1 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return f.vms.plans[0].VPCDNS
	}
	if create() {
		t.Error("asks a server that is not there")
	}
	f.sync.round(context.Background())
	if !create() {
		t.Error("does not ask the server")
	}
}

func TestDNSLabels(t *testing.T) {
	vm := func(id, name string) domain.VirtualMachine { return domain.VirtualMachine{ID: id, Name: name} }
	got := domain.DNSLabels([]domain.VirtualMachine{
		vm("p--web", "-web"), vm("p-web", "web"), vm("p-db_1", "DB_1"), vm("p", "서버"), vm("p-long", strings.Repeat("a", 64)),
	})
	if want := map[string]string{"p-web": "web", "p-db_1": "db-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("labels %v, want %v", got, want)
	}
}
