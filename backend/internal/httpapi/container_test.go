package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// containerMu guards the containers of the fake store: changes are followed in the background.
var containerMu sync.Mutex

func (s *fakeCatalogStore) containersWhere(match func(domain.Container) bool) []domain.Container {
	containerMu.Lock()
	defer containerMu.Unlock()
	out := []domain.Container{}
	for _, c := range s.containers {
		if match(c) {
			out = append(out, c)
		}
	}
	return out
}

func (s *fakeCatalogStore) changeContainer(id string, change func(c *domain.Container) error) (domain.Container, error) {
	containerMu.Lock()
	defer containerMu.Unlock()
	for i := range s.containers {
		if c := &s.containers[i]; c.ID == id {
			if c.Deleting {
				return domain.Container{}, storepkg.ErrContainerDeleting
			}
			err := change(c)
			return *c, err
		}
	}
	return domain.Container{}, storepkg.ErrNotFound
}

func (s *fakeCatalogStore) refs(projectID string, ids []string) ([]domain.SecurityGroupRef, error) {
	var refs []domain.SecurityGroupRef
	for _, id := range ids {
		i := s.groupIndex(projectID, id)
		if i < 0 {
			return nil, storepkg.ErrSecurityGroupUnknown
		}
		refs = append(refs, domain.SecurityGroupRef{ID: id, Name: s.groups[i].Name, OVNName: s.groups[i].OVNName})
	}
	return refs, nil
}

func (s *fakeCatalogStore) CreateContainer(ctx context.Context, projectID, privateIP string, in domain.ContainerInput) (domain.Container, error) {
	in, err := domain.NormalizeContainerInput(in)
	if err != nil {
		return domain.Container{}, err
	}
	subnet, err := s.GetSubnet(ctx, projectID, in.SubnetID)
	if err != nil {
		return domain.Container{}, err
	}
	if len(in.SecurityGroupIDs) == 0 {
		in.SecurityGroupIDs = []string{"sg-default"}
	}
	groups, err := s.refs(projectID, in.SecurityGroupIDs)
	if err != nil {
		return domain.Container{}, err
	}
	if len(s.containersWhere(func(c domain.Container) bool { return c.Name == in.Name })) > 0 {
		return domain.Container{}, storepkg.ErrContainerNameTaken
	}
	c := domain.Container{ID: "ctr-" + in.Name, ProjectID: projectID, NetworkID: subnet.NetworkID, SubnetID: subnet.ID, Name: in.Name, Image: in.Image,
		PrivateIP: privateIP, RestartPolicy: in.RestartPolicy, SecurityGroups: groups, Generation: 1}
	containerMu.Lock()
	defer containerMu.Unlock()
	s.containers = append(s.containers, c)
	return c, nil
}

func (s *fakeCatalogStore) ListContainers(_ context.Context, projectID, networkID string) ([]domain.Container, error) {
	return s.containersWhere(func(c domain.Container) bool {
		return c.ProjectID == projectID && (networkID == "" || c.NetworkID == networkID)
	}), nil
}

func (s *fakeCatalogStore) ListAllContainers(context.Context) ([]domain.Container, error) {
	return s.containersWhere(func(domain.Container) bool { return true }), nil
}

func (s *fakeCatalogStore) GetContainer(_ context.Context, projectID, id string) (domain.Container, error) {
	found := s.containersWhere(func(c domain.Container) bool { return c.ProjectID == projectID && c.ID == id })
	if len(found) == 0 {
		return domain.Container{}, storepkg.ErrNotFound
	}
	return found[0], nil
}

func afresh(c *domain.Container) { c.Generation, c.Launched, c.Ended = c.Generation+1, false, nil }

func (s *fakeCatalogStore) StartContainer(_ context.Context, _, id string) (domain.Container, error) {
	return s.changeContainer(id, func(c *domain.Container) error { c.Stopped = false; afresh(c); return nil })
}

func (s *fakeCatalogStore) RestartContainer(_ context.Context, _, id string) (domain.Container, error) {
	return s.changeContainer(id, func(c *domain.Container) error {
		if c.Stopped {
			return storepkg.ErrContainerStopped
		}
		afresh(c)
		return nil
	})
}

func (s *fakeCatalogStore) StopContainer(_ context.Context, _, id string) (domain.Container, error) {
	return s.changeContainer(id, func(c *domain.Container) error { c.Stopped = true; return nil })
}

func (s *fakeCatalogStore) SetContainerImage(_ context.Context, _, id, image string) (domain.Container, error) {
	image, err := domain.NormalizeContainerImage(image)
	if err != nil {
		return domain.Container{}, err
	}
	return s.changeContainer(id, func(c *domain.Container) error { c.Image = image; afresh(c); return nil })
}

func (s *fakeCatalogStore) SetContainerSecurityGroups(_ context.Context, projectID, id string, ids []string) (domain.Container, error) {
	refs, err := s.refs(projectID, ids)
	if err != nil {
		return domain.Container{}, err
	}
	return s.changeContainer(id, func(c *domain.Container) error { c.SecurityGroups = refs; return nil })
}

func (s *fakeCatalogStore) MarkContainerLaunched(_ context.Context, id string, generation int) error {
	_, err := s.changeContainer(id, func(c *domain.Container) error { c.Launched = c.Launched || c.Generation == generation; return nil })
	return err
}

func (s *fakeCatalogStore) MarkContainerEnded(_ context.Context, id string, generation, code int) error {
	_, err := s.changeContainer(id, func(c *domain.Container) error {
		if c.Generation == generation {
			c.Launched, c.Ended = true, &code
		}
		return nil
	})
	return err
}

func (s *fakeCatalogStore) MarkContainerDeleting(_ context.Context, _, id string) error {
	_, err := s.changeContainer(id, func(c *domain.Container) error { c.Deleting = true; return nil })
	if errors.Is(err, storepkg.ErrContainerDeleting) {
		return nil
	}
	return err
}

func (s *fakeCatalogStore) DeleteContainer(_ context.Context, _, id string) error {
	containerMu.Lock()
	defer containerMu.Unlock()
	s.containers = slices.DeleteFunc(s.containers, func(c domain.Container) bool { return c.ID == id })
	return nil
}

func (s *fakeCatalogStore) ListSecurityGroupContainers(_ context.Context, _, groupID string) ([]domain.SecurityGroupVM, error) {
	out := []domain.SecurityGroupVM{}
	for _, c := range s.containersWhere(func(c domain.Container) bool {
		return slices.ContainsFunc(c.SecurityGroups, func(g domain.SecurityGroupRef) bool { return g.ID == groupID })
	}) {
		out = append(out, domain.SecurityGroupVM{ID: c.ID, Name: c.Name, PrivateIP: c.PrivateIP})
	}
	return out, nil
}

func (s *fakeCatalogStore) ListLoadBalancersOfContainer(ctx context.Context, projectID, id string) ([]domain.LoadBalancer, error) {
	return s.ListLoadBalancersOfVM(ctx, projectID, id)
}

func (s *fakeCatalogStore) RemoveLoadBalancerContainer(ctx context.Context, projectID, id string) error {
	return s.RemoveLoadBalancerTarget(ctx, projectID, id)
}

func (p *recordingNetworkProvisioner) addressCall(call string) error {
	if p.onAddress == nil {
		return nil
	}
	return p.onAddress(call)
}

func (p *recordingNetworkProvisioner) ReserveSubnetIP(_ context.Context, _ string, _ domain.Subnet, ip string) error {
	return p.addressCall("reserve " + ip)
}

func (p *recordingNetworkProvisioner) ReleaseSubnetIP(_ context.Context, _ string, _ domain.Subnet, ip string) error {
	return p.addressCall("release " + ip)
}

// fakeContainerCluster keeps pods. One that is deleted goes on terminating until the test calls gone.
type fakeContainerCluster struct {
	failWith    error // what a failNext call returns; nil is a plain error
	mu          sync.Mutex
	pods        map[string]*domain.ContainerPod
	calls       []string       // changes of pods and addresses, in order
	fail        map[string]int // how many more calls that begin so fail; negative for all
	unsupported bool
	vpcDNS      bool // of the last pod
	doublePod   bool
	logs        string
}

func (f *fakeContainerCluster) call(call string) error {
	for prefix, n := range f.fail {
		if n != 0 && strings.HasPrefix(call, prefix) {
			f.fail[prefix]--
			if f.failWith != nil {
				return f.failWith
			}
			return errors.New("no")
		}
	}
	if !strings.HasPrefix(call, "read") {
		f.calls = append(f.calls, call)
	}
	return nil
}

func (f *fakeContainerCluster) Available(context.Context) (bool, error) { return !f.unsupported, nil }

func copyPod(p *domain.ContainerPod) *domain.ContainerPod {
	if p == nil {
		return nil
	}
	out := *p
	return &out
}

func (f *fakeContainerCluster) Pod(_ context.Context, id string) (*domain.ContainerPod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return copyPod(f.pods[id]), f.call("read")
}

func (f *fakeContainerCluster) Pods(context.Context, string) (map[string]*domain.ContainerPod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]*domain.ContainerPod{}
	for id, p := range f.pods {
		out[id] = copyPod(p)
	}
	return out, f.call("read")
}

func (f *fakeContainerCluster) CreatePod(_ context.Context, c domain.Container, _ domain.Subnet, vpcDNS bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pods[c.ID] != nil {
		f.doublePod = true
	}
	if err := f.call(fmt.Sprintf("create %s %s #%d", c.Name, c.Image, c.Generation)); err != nil {
		return err
	}
	f.vpcDNS = vpcDNS
	f.pods[c.ID] = &domain.ContainerPod{Generation: c.Generation, Running: true}
	return nil
}

func (f *fakeContainerCluster) DeletePod(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("delete " + id); err != nil {
		return err
	}
	if f.pods[id] != nil {
		f.pods[id].Terminating = true
	}
	return nil
}

func (f *fakeContainerCluster) SetSecurityGroups(_ context.Context, id string, _ domain.Subnet, groups []domain.SecurityGroupRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := make([]string, len(groups))
	for i, g := range groups {
		names[i] = g.Name
	}
	return f.call("groups " + id + " " + strings.Join(names, ","))
}

func (f *fakeContainerCluster) Logs(_ context.Context, _ string, follow bool) (io.ReadCloser, error) {
	if f.logs == "" {
		return nil, kubevirt.ErrContainerNotRunning
	}
	return io.NopCloser(strings.NewReader(fmt.Sprint(f.logs, " follow=", follow))), nil
}

func (f *fakeContainerCluster) StreamConsole(w http.ResponseWriter, _ *http.Request, id string) error {
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// gone lets the pod of a container end. set changes it.
func (f *fakeContainerCluster) gone(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pods, id)
}

func (f *fakeContainerCluster) set(id string, pod domain.ContainerPod) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pods[id] = &pod
}

func (f *fakeContainerCluster) failNext(call string, times int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[call] = times
}

type containerFixture struct {
	lbFixture
	cluster *fakeContainerCluster
	loop    *ContainerSync
}

const (
	apiBody = `{"name":"api","image":"nginx:1.27","cpuMillis":500,"memoryBytes":536870912,"subnetId":"platform-app-a"}`
	apiPath = "/containers/ctr-api"
)

func newContainerFixture(t *testing.T) containerFixture {
	cluster := &fakeContainerCluster{pods: map[string]*domain.ContainerPod{}, fail: map[string]int{}}
	f := newLBFixture(t, func(d *Dependencies) { d.Containers = cluster })
	f.provisioner.onAddress = func(call string) error {
		cluster.mu.Lock()
		defer cluster.mu.Unlock()
		return cluster.call(call)
	}
	var loop *ContainerSync
	f.router, f.sync, _, loop, _ = NewRouterWithSyncs(f.deps)
	loop.interval = time.Millisecond
	t.Cleanup(func() {
		cluster.mu.Lock()
		defer cluster.mu.Unlock()
		if cluster.doublePod {
			t.Error("a container had two pods at once")
		}
	})
	return containerFixture{f, cluster, loop}
}

// withAPI adds a running container "api" and forgets the calls that made it.
func (f containerFixture) withAPI() containerFixture {
	f.t.Helper()
	f.expect("POST", "/containers", apiBody, 201, "")
	f.takeCalls()
	return f
}

func (f containerFixture) takeCalls() []string {
	f.cluster.mu.Lock()
	defer f.cluster.mu.Unlock()
	calls := f.cluster.calls
	f.cluster.calls = nil
	return calls
}

// wantPodCalls waits for exactly these calls.
func (f containerFixture) wantPodCalls(want ...string) {
	f.t.Helper()
	var got []string
	for range 1000 {
		if got = append(got, f.takeCalls()...); len(got) >= len(want) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !slices.Equal(got, want) {
		f.t.Fatalf("pod calls\n got %q\nwant %q", got, want)
	}
}

// settle waits until no change is followed any more.
func (f containerFixture) settle() {
	f.t.Helper()
	for range 1000 {
		f.loop.mu.Lock()
		n := len(f.loop.followed)
		f.loop.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	f.t.Fatal("a change is still followed")
}

func (f containerFixture) wantStatus(status, reason string) map[string]any {
	f.t.Helper()
	c := f.expect("GET", apiPath, "", 200, "").(map[string]any)
	if c["status"] != status || c["reason"] != reason {
		f.t.Errorf("status %v %v, want %s %s", c["status"], c["reason"], status, reason)
	}
	return c
}

func TestCreateContainer(t *testing.T) {
	f := newContainerFixture(t)
	f.reader.used = map[string]bool{"10.20.1.253": true}
	f.withWeb() // holds an address that only the database knows
	taken := f.store.loadBalancers[0].PrivateIP
	c := f.expect("POST", "/containers", apiBody, 201, "").(map[string]any)
	ip := c["privateIp"].(string)
	if ip == "10.20.1.253" || ip == taken || ip == "" || c["status"] != "Running" {
		t.Errorf("created %v; %s is the load balancer's", c, taken)
	}
	f.wantPodCalls("reserve "+ip, "create api nginx:1.27 #1")
	if list := f.expect("GET", "/containers?networkId=platform-app", "", 200, "").([]any); len(list) != 1 || list[0].(map[string]any)["status"] != "Running" {
		t.Errorf("list %v", list)
	}

	for _, test := range []struct {
		from, to string
		status   int
		code     string
	}{
		{"", "", 409, "CONTAINER_NAME_TAKEN"},
		{`"nginx:1.27"`, `""`, 400, "INVALID_CONTAINER_REQUEST"},
		{`"cpuMillis":500`, `"cpuMillis":1`, 400, "INVALID_CONTAINER_REQUEST"},
		{`platform-app-a`, `none`, 404, "SUBNET_NOT_FOUND"},
		{`"name":"api"`, `"name":"b","securityGroupIds":["none"]`, 400, "INVALID_SECURITY_GROUP"},
		{apiBody, `{`, 400, "INVALID_JSON"},
	} {
		body := apiBody
		if test.from != "" {
			body = strings.Replace(apiBody, test.from, test.to, 1)
		}
		f.expect("POST", "/containers", body, test.status, test.code)
	}
	f.wantPodCalls()
	f.expect("GET", "/containers/none", "", 404, "CONTAINER_NOT_FOUND")
}

func TestCreateContainerRollsBack(t *testing.T) {
	for _, call := range []string{"reserve", "create"} {
		f := newContainerFixture(t)
		f.cluster.failNext(call, 1)
		f.expect("POST", "/containers", apiBody, 502, "CONTAINER_PROVISION_FAILED")
		f.settle()
		if left := f.store.containersWhere(func(domain.Container) bool { return true }); len(left) != 0 {
			t.Errorf("%s failed: left %+v", call, left)
		}
		if calls := f.takeCalls(); !strings.HasPrefix(calls[len(calls)-1], "release ") {
			t.Errorf("%s failed: calls %q", call, calls)
		}
		f.expect("POST", "/containers", apiBody, 201, "")
	}
	f := newContainerFixture(t)
	f.reader.usedErr = errors.New("no")
	f.expect("POST", "/containers", apiBody, 502, "CONTAINER_PROVISION_FAILED")
}

// A cluster that is only slow does not fail the create: the container is recorded and its address reserved, and the
// sync loop makes its pod.
func TestCreateContainerLeavesASlowClusterToTheLoop(t *testing.T) {
	f := newContainerFixture(t)
	f.cluster.failWith = fmt.Errorf("create pod: %w", context.DeadlineExceeded)
	f.cluster.failNext("create", 1)
	f.expect("POST", "/containers", apiBody, 201, "")
	f.settle()
	if left := f.store.containersWhere(func(c domain.Container) bool { return !c.Deleting }); len(left) != 1 {
		t.Fatalf("expected the container to stay, got %+v", left)
	}
	if calls := strings.Join(f.takeCalls(), ","); !strings.Contains(calls, "create api nginx:1.27") || strings.Contains(calls, "release ") {
		t.Fatalf("expected the loop to make the pod and keep the address, got %s", calls)
	}
}

func TestContainerStopAndStart(t *testing.T) {
	f := newContainerFixture(t).withAPI()
	f.expect("POST", apiPath+"/start", "", 202, "") // it runs already
	f.wantPodCalls()
	if c := f.expect("POST", apiPath+"/stop", "", 202, "").(map[string]any); c["status"] != "Stopping" {
		t.Errorf("stopping: %v", c["status"])
	}
	f.wantPodCalls("delete ctr-api")
	f.wantStatus("Stopping", "")
	// Started again before the old pod is gone.
	f.expect("POST", apiPath+"/start", "", 202, "")
	f.wantStatus("Restarting", "")
	time.Sleep(20 * time.Millisecond)
	f.wantPodCalls()
	f.cluster.gone("ctr-api")
	f.wantPodCalls("create api nginx:1.27 #2")
	f.settle()
	f.wantStatus("Running", "")

	f.expect("POST", apiPath+"/stop", "", 202, "")
	f.wantPodCalls("delete ctr-api")
	f.cluster.gone("ctr-api")
	f.settle()
	f.wantStatus("Stopped", "")
	f.expect("POST", apiPath+"/restart", "", 409, "CONTAINER_STOPPED")
	f.expect("GET", apiPath+"/logs", "", 409, "CONTAINER_NOT_RUNNING")
	f.expect("GET", apiPath+"/console/stream", "", 409, "CONTAINER_NOT_RUNNING")
	f.expect("PUT", apiPath+"/image", `{"image":"nginx:1.28"}`, 202, "") // stays off
	f.settle()
	f.wantPodCalls()
	f.expect("POST", apiPath+"/start", "", 202, "")
	f.wantPodCalls("create api nginx:1.28 #4")
}

func TestContainerRestartAndImage(t *testing.T) {
	f := newContainerFixture(t).withAPI()
	f.expect("POST", apiPath+"/restart", "", 202, "")
	f.wantPodCalls("delete ctr-api")
	// A new image while the old pod is stopping: only the newest is started.
	f.expect("PUT", apiPath+"/image", `{"image":" nginx:1.28 "}`, 202, "")
	f.cluster.gone("ctr-api")
	f.wantPodCalls("create api nginx:1.28 #3")
	f.settle()
	f.expect("PUT", apiPath+"/image", `{"image":"a b"}`, 400, "INVALID_CONTAINER_REQUEST")
	f.expect("PUT", apiPath+"/image", `{`, 400, "INVALID_JSON")

	// One that ended, or could not start, is started again by start.
	f.cluster.set("ctr-api", domain.ContainerPod{Generation: 3, Finished: true, Exit: &domain.ContainerExit{Code: 0}})
	f.wantStatus("Exited", "")
	f.expect("POST", apiPath+"/start", "", 202, "")
	f.wantPodCalls("delete ctr-api")
	f.cluster.gone("ctr-api")
	f.wantPodCalls("create api nginx:1.28 #4")
}

func TestDeleteContainer(t *testing.T) {
	f := newContainerFixture(t).withAPI()
	ip := f.wantStatus("Running", "")["privateIp"].(string)
	f.expect("PUT", "/floating-ips/fip-1/target", `{"type":"container","id":"ctr-api"}`, 200, "")
	f.expect("POST", "/load-balancers", `{"name":"web","subnetId":"platform-app-a","listeners":[{"port":80,"targetPort":8080,"vmIds":["platform-vm"],"containerIds":["ctr-api"]}]}`, 201, "")
	f.wantCalls("apply web 80:vm=10.20.1.5,ctr-api=" + ip)

	// While the floating IP cannot be detached, the container stays and so do its load balancers.
	f.provisioner.floatingIPErr = errors.New("no")
	f.expect("DELETE", apiPath, "", 502, "FLOATING_IP_DETACH_FAILED")
	f.wantCalls("apply web 80:vm=10.20.1.5", "apply web 80:vm=10.20.1.5,ctr-api="+ip)
	f.wantStatus("Running", "")
	f.wantPodCalls()

	f.expect("DELETE", apiPath, "", 202, "")
	f.wantCalls("apply web 80:vm=10.20.1.5")
	if f.store.floatingIPs[0].Target != nil {
		t.Error("the floating ip is still attached")
	}
	f.wantPodCalls("delete ctr-api")
	f.wantStatus("Deleting", "")
	f.expect("DELETE", apiPath, "", 202, "") // again
	f.expect("POST", apiPath+"/start", "", 409, "CONTAINER_DELETING")
	f.expect("PUT", apiPath+"/image", `{"image":"x"}`, 409, "CONTAINER_DELETING")
	f.expect("PUT", apiPath+"/security-groups", `{"securityGroupIds":["sg-web"]}`, 409, "CONTAINER_DELETING")
	f.expect("PUT", "/floating-ips/fip-1/target", `{"type":"container","id":"ctr-api"}`, 409, "CONTAINER_DELETING")
	// Its address is kept until the pod is gone and the network gave it back.
	f.cluster.failNext("release", 2)
	f.cluster.gone("ctr-api")
	f.wantPodCalls("release " + ip)
	f.settle()
	f.expect("GET", apiPath, "", 404, "CONTAINER_NOT_FOUND")
}

func TestContainerAsTarget(t *testing.T) {
	f := newContainerFixture(t).withAPI()
	f.store.vmGroups = map[string][]domain.SecurityGroupRef{"ctr-api": {{ID: "sg-default"}}}
	f.reader.states = map[string]string{"80/ctr-api": "healthy"}
	lb := f.expect("POST", "/load-balancers", `{"name":"web","subnetId":"platform-app-a","listeners":[{"port":80,"targetPort":8080,"containerIds":["ctr-api"]}]}`, 201, "").(map[string]any)
	target := targetsOf(f.expect("GET", "/load-balancers/"+lb["id"].(string), "", 200, ""))[0].(map[string]any)
	if target["containerId"] != "ctr-api" || target["vmId"] != "" || target["status"] != "healthy" || target["privateIp"] == "" || target["blockedBySecurityGroup"] != true {
		t.Errorf("target %v", target)
	}
	// A failed change by a client that knows only VMs brings the container back.
	f.takeLBCalls()
	f.failCalls(1)
	f.expect("PUT", "/load-balancers/"+lb["id"].(string)+"/listeners", `{"listeners":[{"port":80,"targetPort":8080,"vmIds":["platform-vm"]}]}`, 502, "LOAD_BALANCER_PROVISION_FAILED")
	if got := f.store.loadBalancers[0].Listeners[0].Targets; len(got) != 1 || got[0].ContainerID != "ctr-api" {
		t.Errorf("after undoing: %+v", got)
	}

	f.store.subnets[0].Type = "private"
	f.expect("PUT", "/floating-ips/fip-1/target", `{"type":"container","id":"ctr-api"}`, 409, "TARGET_NOT_PUBLIC")
	f.expect("PUT", "/floating-ips/fip-1/target", `{"type":"container","id":"none"}`, 404, "CONTAINER_NOT_FOUND")
	f.store.deleteSubnetErr = storepkg.ErrSubnetHasContainers
	f.expect("DELETE", "/networks/platform-app/subnets/platform-app-a", "", 409, "SUBNET_HAS_CONTAINERS")
}

func (f lbFixture) takeLBCalls() { f.provisioner.loadBalancerCalls = nil }

func TestContainerSecurityGroups(t *testing.T) {
	f := newContainerFixture(t).withAPI()
	const path = apiPath + "/security-groups"
	c := f.expect("PUT", path, `{"securityGroupIds":["sg-web"]}`, 200, "").(map[string]any)
	if groups := c["securityGroups"].([]any); len(groups) != 1 || groups[0].(map[string]any)["id"] != "sg-web" || c["status"] != "Running" {
		t.Errorf("container %v", c)
	}
	f.wantPodCalls("groups ctr-api web")
	detail := f.expect("GET", "/security-groups/sg-web", "", 200, "").(map[string]any)
	if list := detail["containers"].([]any); len(list) != 1 || list[0].(map[string]any)["id"] != "ctr-api" {
		t.Errorf("group %v", detail["containers"])
	}
	f.expect("PUT", path, `{"securityGroupIds":[]}`, 400, "SECURITY_GROUP_REQUIRED")
	f.expect("PUT", path, `{"securityGroupIds":["none"]}`, 400, "INVALID_SECURITY_GROUP")
	f.cluster.failNext("groups", 1)
	f.expect("PUT", path, `{"securityGroupIds":["sg-default"]}`, 502, "SECURITY_GROUP_PROVISION_FAILED")
	f.wantPodCalls("groups ctr-api web")
	if c, _ := f.store.GetContainer(context.Background(), "platform", "ctr-api"); c.SecurityGroups[0].ID != "sg-web" {
		t.Errorf("after undoing: %v", c.SecurityGroups)
	}
}

func TestContainerLogsAndConsole(t *testing.T) {
	f := newContainerFixture(t).withAPI()
	f.expect("GET", apiPath+"/logs", "", 409, "CONTAINER_NOT_RUNNING") // no run yet
	f.cluster.logs = "hello"
	for query, want := range map[string]string{"": "hello follow=false", "?follow=1": "hello follow=true"} {
		rec := httptest.NewRecorder()
		f.router.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/projects/platform"+apiPath+"/logs"+query, nil))
		if rec.Code != 200 || rec.Body.String() != want || !rec.Flushed || rec.Header().Get("X-Accel-Buffering") != "no" || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("logs%s: %d %q %v", query, rec.Code, rec.Body, rec.Header())
		}
	}
	f.expect("GET", apiPath+"/console/stream", "", 204, "")
	f.cluster.set("ctr-api", domain.ContainerPod{Generation: 1, Waiting: "CrashLoopBackOff"})
	f.expect("GET", apiPath+"/console/stream", "", 409, "CONTAINER_NOT_RUNNING")
}

func TestContainersUnavailable(t *testing.T) {
	f := newContainerFixture(t)
	health := func() any {
		rec := httptest.NewRecorder()
		f.router.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/health", nil))
		return strings.Contains(rec.Body.String(), `"containers":true`)
	}
	if health() != true {
		t.Error("health says there are no containers")
	}
	f.cluster.unsupported = true
	if health() != false {
		t.Error("health says there are containers")
	}
	f.expect("POST", "/containers", apiBody, 409, "CONTAINERS_UNAVAILABLE")

	none := newSGFixture(t, nil) // no cluster at all
	none.expect("GET", "/containers", "", 200, "")
	none.expect("POST", "/containers", apiBody, 409, "CONTAINERS_UNAVAILABLE")
	none.expect("GET", apiPath, "", 409, "CONTAINERS_UNAVAILABLE")
}

func TestContainerStateUnreadable(t *testing.T) {
	f := newContainerFixture(t).withAPI()
	f.cluster.failNext("read", -1)
	f.expect("GET", apiPath, "", 502, "CONTAINER_STATUS_UNAVAILABLE")
	f.expect("GET", "/containers", "", 502, "CONTAINER_STATUS_UNAVAILABLE")
	f.expect("POST", apiPath+"/start", "", 502, "CONTAINER_STATUS_UNAVAILABLE")
	f.cluster.failNext("read", 0)
}

func TestContainerLoop(t *testing.T) {
	f := newContainerFixture(t).withAPI()
	now := time.Now()
	f.loop.now = func() time.Time { return now }
	ctx := context.Background()
	round := func(want ...string) {
		t.Helper()
		f.loop.round(ctx)
		f.wantPodCalls(want...)
	}
	evicted := domain.ContainerPod{Generation: 1, Failed: true, FailureReason: "Evicted", Message: "Pod ephemeral local storage usage exceeds"}
	round()
	// The wait between pods doubles from 10 seconds to 5 minutes.
	for _, wait := range []time.Duration{10, 20, 40, 80, 160, 300, 300} {
		f.cluster.set("ctr-api", evicted)
		round()
		f.wantStatus("Error", "DISK_LIMIT")
		now = now.Add(wait*time.Second - time.Millisecond)
		round()
		now = now.Add(time.Millisecond)
		round("delete ctr-api")
		round() // still going
		f.cluster.gone("ctr-api")
		round("create api nginx:1.27 #1")
	}
	// After ten quiet minutes it is short again.
	now = now.Add(containerSteady)
	f.cluster.set("ctr-api", evicted)
	round()
	now = now.Add(10 * time.Second)
	round("delete ctr-api")
	f.cluster.gone("ctr-api")
	round("create api nginx:1.27 #1")
	// A user does not wait.
	f.cluster.set("ctr-api", evicted)
	round()
	f.expect("POST", apiPath+"/start", "", 202, "")
	f.wantPodCalls("delete ctr-api")
	f.cluster.gone("ctr-api")
	f.wantPodCalls("create api nginx:1.27 #2")
	f.settle()
	// A pod that is simply missing comes back as well.
	f.cluster.gone("ctr-api")
	round()
	f.wantStatus("Creating", "")
	now = now.Add(10 * time.Second)
	round("create api nginx:1.27 #2")
}

func TestContainerLoopNeverRunsTwice(t *testing.T) {
	f := newContainerFixture(t)
	f.expect("POST", "/containers", strings.Replace(apiBody, `"name"`, `"restartPolicy":"never","name"`, 1), 201, "")
	f.takeCalls()
	now := time.Now()
	f.loop.now = func() time.Time { return now }
	round := func() {
		t.Helper()
		f.loop.round(context.Background())
		now = now.Add(time.Hour)
		f.loop.round(context.Background())
		f.wantPodCalls()
	}
	f.cluster.set("ctr-api", domain.ContainerPod{Generation: 1, Failed: true, FailureReason: "Evicted"})
	round()
	f.wantStatus("Error", "EVICTED")
	f.cluster.gone("ctr-api")
	round()
	f.wantStatus("Error", "LOST")
	f.expect("POST", apiPath+"/start", "", 202, "")
	f.wantPodCalls("create api nginx:1.27 #2")
}

// A container asks the DNS server of its VPC only when there is one.
func TestContainerDNS(t *testing.T) {
	f := newContainerFixture(t).withAPI()
	if f.cluster.vpcDNS {
		t.Error("asks a server that is not there")
	}
	f.loop.vpcDNS = true
	restart := func(want bool) {
		t.Helper()
		if _, err := f.store.RestartContainer(context.Background(), "platform", "ctr-api"); err != nil {
			t.Fatal(err)
		}
		f.cluster.gone("ctr-api")
		f.loop.round(context.Background())
		if f.cluster.vpcDNS != want {
			t.Errorf("vpc dns %v, want %v", f.cluster.vpcDNS, want)
		}
	}
	restart(false) // the VPC has none, as when its subnets are full
	c, _ := f.store.GetContainer(context.Background(), "platform", "ctr-api")
	_ = f.store.SaveVPCDNS(context.Background(), c.NetworkID, c.SubnetID, "10.20.2.99")
	restart(true)
}

// A job that is done stays done when its pod is removed, by hand or with its node.
func TestContainerLoopKeepsFinishedJobs(t *testing.T) {
	f := newContainerFixture(t)
	f.expect("POST", "/containers", strings.Replace(apiBody, `"name"`, `"restartPolicy":"on_failure","name"`, 1), 201, "")
	f.takeCalls()
	now := time.Now()
	f.loop.now = func() time.Time { return now }
	f.cluster.set("ctr-api", domain.ContainerPod{Generation: 1, Finished: true, Exit: &domain.ContainerExit{Code: 0, FinishedAt: now}})
	f.loop.round(context.Background())
	f.cluster.gone("ctr-api")
	f.loop.round(context.Background())
	now = now.Add(time.Hour)
	f.loop.round(context.Background())
	f.wantPodCalls()
	f.wantStatus("Exited", "")
	f.expect("POST", apiPath+"/start", "", 202, "")
	f.wantPodCalls("create api nginx:1.27 #2")
	f.wantStatus("Running", "")
}

// The API stopped in the middle of a change: the loop of the next one finishes it.
func TestContainerLoopFinishesChanges(t *testing.T) {
	f := newContainerFixture(t).withAPI()
	f.expect("POST", "/containers", strings.Replace(apiBody, `"api"`, `"other"`, 1), 201, "")
	f.takeCalls()
	ctx := context.Background()
	if _, err := f.store.SetContainerImage(ctx, "platform", "ctr-api", "nginx:1.28"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.MarkContainerDeleting(ctx, "platform", "ctr-other"); err != nil {
		t.Fatal(err)
	}
	f.cluster.failNext("delete ctr-api", 1) // does not stop the other
	f.loop.round(ctx)
	f.wantPodCalls("delete ctr-other")
	f.cluster.gone("ctr-other")
	f.loop.round(ctx)
	other, _ := f.store.GetContainer(ctx, "platform", "ctr-other")
	if other.ID != "" {
		t.Error("not deleted")
	}
	calls := f.takeCalls()
	if len(calls) != 2 || calls[0] != "delete ctr-api" || !strings.HasPrefix(calls[1], "release ") {
		t.Errorf("calls %q", calls)
	}
	f.cluster.gone("ctr-api")
	f.loop.round(ctx)
	f.wantPodCalls("create api nginx:1.28 #2")
}
