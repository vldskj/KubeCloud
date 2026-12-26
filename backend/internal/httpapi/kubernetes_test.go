package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// fakeKubernetes is the store, the control planes and the links of a test. The loop does not run by itself.
type fakeKubernetes struct {
	clusters []domain.KubernetesCluster
	states   map[string]*domain.KubernetesControlPlaneState
	missing  bool
	askErr   error
	calls    []string
	fail     string // calls that begin so fail
	// beforeUpgrade stands for what another request does just before an upgrade is saved.
	beforeUpgrade                   func(k *domain.KubernetesCluster)
	unlinkFor                       time.Duration // how long deleting a link may take, when it was last asked
	unlinkErr                       error
	applyErr                        error
	applyFor                        time.Duration // how long writing a control plane may take, when it was last asked
	nodes                           map[string]bool
	vms                             map[string]string // worker to the version it was made with
	podsLeft                        int
	made                            int // workers so far
	noImage                         bool
	tenantErr                       error // of what changes the user's cluster
	nodesErr, networkErr, createErr error
	unfinished                      map[string]bool
	diskStays                       bool
	keepPlane                       bool // a deleted control plane stays, terminating
}

func (f *fakeKubernetes) call(call string) error {
	if f.fail != "" && strings.HasPrefix(call, f.fail) {
		return errors.New("no")
	}
	f.calls = append(f.calls, call)
	return nil
}

func (f *fakeKubernetes) index(projectID, id string) int {
	return slices.IndexFunc(f.clusters, func(k domain.KubernetesCluster) bool { return k.ProjectID == projectID && k.ID == id })
}

func (f *fakeKubernetes) change(projectID, id string, change func(k *domain.KubernetesCluster) error) (domain.KubernetesCluster, error) {
	i := f.index(projectID, id)
	if i < 0 {
		return domain.KubernetesCluster{}, storepkg.ErrNotFound
	}
	err := change(&f.clusters[i])
	return f.clusters[i], err
}

func (f *fakeKubernetes) ListKubernetesClusters(_ context.Context, projectID string) ([]domain.KubernetesCluster, error) {
	return slices.DeleteFunc(slices.Clone(f.clusters), func(k domain.KubernetesCluster) bool { return k.ProjectID != projectID }), nil
}
func (f *fakeKubernetes) ListAllKubernetesClusters(context.Context) ([]domain.KubernetesCluster, error) {
	return slices.Clone(f.clusters), nil
}
func (f *fakeKubernetes) GetKubernetesCluster(_ context.Context, projectID, id string) (domain.KubernetesCluster, error) {
	return f.change(projectID, id, func(*domain.KubernetesCluster) error { return nil })
}
func (f *fakeKubernetes) CreateKubernetesCluster(_ context.Context, projectID, privateIP string, limit int, in domain.KubernetesClusterInput) (domain.KubernetesCluster, error) {
	if len(f.clusters) >= limit {
		return domain.KubernetesCluster{}, storepkg.ErrKubernetesLimit
	}
	k := domain.KubernetesCluster{ID: "k8s-" + in.Name, ProjectID: projectID, NetworkID: "platform-app", SubnetID: in.SubnetID, Name: in.Name,
		Version: in.Version, PrivateIP: privateIP, WorkerCount: in.WorkerCount}
	f.clusters = append(f.clusters, k)
	return k, nil
}
func (f *fakeKubernetes) UpgradeKubernetesCluster(_ context.Context, projectID, id, from, version string, versions []string) (domain.KubernetesCluster, error) {
	return f.change(projectID, id, func(k *domain.KubernetesCluster) error {
		if f.beforeUpgrade != nil {
			f.beforeUpgrade(k)
		}
		if k.Version != from {
			return storepkg.ErrKubernetesChanged
		}
		if err := domain.CheckKubernetesUpgrade(k.Version, version, versions); err != nil {
			return err
		}
		k.Version = version
		return nil
	})
}
func (f *fakeKubernetes) SetKubernetesWorkerCount(_ context.Context, projectID, id string, count int) (domain.KubernetesCluster, error) {
	return f.change(projectID, id, func(k *domain.KubernetesCluster) error { k.WorkerCount = count; return nil })
}
func (f *fakeKubernetes) MarkKubernetesClusterDeleting(_ context.Context, projectID, id string) (domain.KubernetesCluster, error) {
	return f.change(projectID, id, func(k *domain.KubernetesCluster) error { k.Deleting = true; return nil })
}
func (f *fakeKubernetes) DeleteKubernetesCluster(_ context.Context, id string) error {
	f.clusters = slices.DeleteFunc(f.clusters, func(k domain.KubernetesCluster) bool { return k.ID == id })
	return f.call("forget " + id)
}

func (f *fakeKubernetes) Available(context.Context) (bool, error) { return !f.missing, f.askErr }
func (f *fakeKubernetes) Apply(ctx context.Context, cp domain.KubernetesControlPlane) error {
	if end, ok := ctx.Deadline(); ok {
		f.applyFor = time.Until(end)
	}
	if f.applyErr != nil {
		return f.applyErr
	}
	if err := f.call("apply " + cp.ID + " " + cp.Version + " " + cp.PrivateIP); err != nil {
		return err
	}
	if f.states[cp.ID] == nil {
		f.states[cp.ID] = &domain.KubernetesControlPlaneState{Message: "starting"}
	}
	return nil
}
func (f *fakeKubernetes) State(_ context.Context, id string) (*domain.KubernetesControlPlaneState, error) {
	return f.states[id], nil
}
func (f *fakeKubernetes) Delete(_ context.Context, id string) error {
	if !f.keepPlane {
		delete(f.states, id)
	}
	return f.call("delete " + id)
}
func (f *fakeKubernetes) Kubeconfig(_ context.Context, id string) ([]byte, error) {
	if s := f.states[id]; s == nil || s.Version == "" {
		return nil, kubevirt.ErrNoKubeconfig
	}
	return []byte("client-key-data: hush"), nil
}

func (f *fakeKubernetes) ReserveSubnetIP(_ context.Context, _ string, _ domain.Subnet, ip string) error {
	return f.call("reserve " + ip)
}
func (f *fakeKubernetes) ApplyKubernetesLink(_ context.Context, l kubevirt.KubernetesLink) error {
	return f.call("link " + l.PrivateIP + " " + l.Endpoint)
}
func (f *fakeKubernetes) DeleteKubernetesLink(ctx context.Context, l kubevirt.KubernetesLink) error {
	if end, ok := ctx.Deadline(); ok {
		f.unlinkFor = time.Until(end)
	}
	if f.unlinkErr != nil {
		f.calls = append(f.calls, "unlink fails")
		return f.unlinkErr
	}
	return f.call("unlink " + l.PrivateIP)
}

type kubernetesFixture struct {
	lbFixture
	k    *fakeKubernetes
	loop *KubernetesSync
}

const (
	clusterBody = `{"name":"prod","version":"v1.36.0","subnetId":"platform-app-a","machineTypeId":"small","workerCount":0}`
	clusterPath = "/kubernetes-clusters/k8s-prod"
)

func newKubernetesFixture(t *testing.T) kubernetesFixture {
	k := &fakeKubernetes{states: map[string]*domain.KubernetesControlPlaneState{}, nodes: map[string]bool{}, vms: map[string]string{}, unfinished: map[string]bool{}}
	f := newLBFixture(t, func(d *Dependencies) {
		d.Kubernetes = &Kubernetes{Store: k, ControlPlanes: k, Tenants: k, Workers: fakeWorkers{k}, Links: k, Versions: []string{"v1.37.0", "v1.36.0"}, MaxClusters: 2}
	})
	var loop *KubernetesSync
	f.router, _, _, _, loop = NewRouterWithSyncs(f.deps)
	return kubernetesFixture{f, k, loop}
}

// answers expects a success with this in its data.
func (f kubernetesFixture) answers(method, path, body string, status int, want string) {
	f.t.Helper()
	data, err := json.Marshal(f.expect(method, path, body, status, ""))
	if err != nil || !strings.Contains(string(data), want) {
		f.t.Errorf("%s %s: got %s, want %s", method, path, data, want)
	}
}

func (f kubernetesFixture) wantCalls(what string, want ...string) {
	f.t.Helper()
	if !slices.Equal(f.k.calls, want) {
		f.t.Errorf("%s: calls %q, want %q", what, f.k.calls, want)
	}
	f.k.calls = nil
}

// up makes a running cluster and forgets the calls for it.
func (f kubernetesFixture) up() kubernetesFixture {
	f.t.Helper()
	f.expect("POST", "/kubernetes-clusters", clusterBody, 201, "")
	f.loop.round(context.Background())
	*f.k.states["k8s-prod"] = domain.KubernetesControlPlaneState{Ready: true, Version: "v1.36.0", Endpoint: "10.96.3.4"}
	f.loop.round(context.Background())
	f.k.calls = nil
	return f
}

func TestKubernetesClusterLife(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t)
	f.answers("POST", "/kubernetes-clusters", clusterBody, 201, `"status":"Creating"`)
	ip := f.k.clusters[0].PrivateIP
	f.wantCalls("create", "reserve "+ip)
	f.loop.round(ctx)
	f.wantCalls("without an endpoint", "apply k8s-prod v1.36.0 "+ip)
	state := f.k.states["k8s-prod"]
	*state = domain.KubernetesControlPlaneState{Ready: true, Version: "v1.36.0", Endpoint: "10.96.3.4"}
	f.loop.round(ctx)
	f.wantCalls("with an endpoint", "apply k8s-prod v1.36.0 "+ip, "link "+ip+" 10.96.3.4")
	f.loop.round(ctx)
	f.wantCalls("settled", "apply k8s-prod v1.36.0 "+ip)
	f.answers("GET", clusterPath, "", 200, `"status":"Running"`)

	f.answers("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, `"status":"Upgrading"`)
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 409, "KUBERNETES_NOT_RUNNING")
	f.loop.round(ctx)
	f.wantCalls("upgrade", "apply k8s-prod v1.37.0 "+ip)

	f.k.keepPlane = true
	f.answers("DELETE", clusterPath, "", 202, `"status":"Deleting"`)
	f.expect("GET", clusterPath+"/kubeconfig", "", 409, "KUBERNETES_DELETING")
	f.loop.round(ctx)
	f.wantCalls("delete", "unlink "+ip, "delete k8s-prod")
	f.k.keepPlane = false
	f.loop.round(ctx)
	f.wantCalls("gone", "unlink "+ip, "delete k8s-prod", "forget k8s-prod")
	f.expect("GET", clusterPath, "", 404, "KUBERNETES_CLUSTER_NOT_FOUND")
}

func TestKubernetesClusterFailures(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t)
	f.k.fail = "reserve"
	f.expect("POST", "/kubernetes-clusters", clusterBody, 502, "KUBERNETES_PROVISION_FAILED")
	if !f.k.clusters[0].Deleting {
		t.Error("a cluster without its address stays")
	}
	f.k.fail = ""
	f.loop.round(ctx)
	if len(f.k.clusters) != 0 {
		t.Error("not cleaned up")
	}

	f.up()
	f.k.fail = "unlink"
	f.expect("DELETE", clusterPath, "", 202, "")
	f.loop.round(ctx)
	if f.k.unlinkFor <= 0 || f.k.unlinkFor > syncDeleteTimeout {
		t.Errorf("a pod that stays holds the VPC for %s", f.k.unlinkFor)
	}
	f.wantCalls("the link stays, so all else must", []string{}...)
	f.k.fail = ""
	f.loop.round(ctx)
	if len(f.k.clusters) != 0 {
		t.Error("not tried again")
	}
}

func TestKubernetesClusterRequests(t *testing.T) {
	f := newKubernetesFixture(t).up()
	for _, c := range []struct {
		method, path, body string
		status             int
		want               string
	}{
		{"POST", "/kubernetes-clusters", `{`, 400, "INVALID_JSON"},
		{"POST", "/kubernetes-clusters", strings.Replace(clusterBody, "v1.36.0", "v1.20.0", 1), 400, "INVALID_KUBERNETES_REQUEST"},
		{"POST", "/kubernetes-clusters", strings.Replace(clusterBody, "platform-app-a", "none", 1), 404, "SUBNET_NOT_FOUND"},
		{"POST", "/kubernetes-clusters", strings.Replace(clusterBody, "workerCount", "workers", 1), 400, "INVALID_KUBERNETES_REQUEST"},
		{"PUT", clusterPath + "/version", `{"version":"v1.36.0"}`, 400, "INVALID_KUBERNETES_REQUEST"},
		{"PUT", clusterPath + "/worker-count", `{}`, 400, "INVALID_KUBERNETES_REQUEST"},
		{"DELETE", "/kubernetes-clusters/none", "", 404, "KUBERNETES_CLUSTER_NOT_FOUND"},
	} {
		f.expect(c.method, c.path, c.body, c.status, c.want)
	}
	f.answers("PUT", clusterPath+"/worker-count", `{"workerCount":0}`, 202, `"workerCount":0`)
	f.answers("GET", "/kubernetes-clusters", "", 200, `"runningVersion":"v1.36.0"`)
}

func TestKubernetesUpgradesAtOnce(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.beforeUpgrade = func(k *domain.KubernetesCluster) { k.Version = "v1.37.0" }
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 409, "KUBERNETES_NOT_RUNNING")
}

func TestKubernetesControlPlaneRefused(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t).up()
	f.k.applyErr = errors.New("cannot read")
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, "")
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"status":"Upgrading"`)

	f = newKubernetesFixture(t).up()
	f.k.applyErr = fmt.Errorf("%w: webhook", kubevirt.ErrControlPlaneRefused)
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"status":"Running"`)
	f.answers("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, `"status":"Upgrading"`)
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"status":"Error"`)
	f.k.applyErr = nil
	f.loop.round(ctx)
	f.answers("GET", clusterPath, "", 200, `"status":"Upgrading"`)
}

func TestKubernetesStuckDelete(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t).up()
	f.expect("DELETE", clusterPath, "", 202, "")
	f.k.unlinkErr = fmt.Errorf("wait: %w", context.DeadlineExceeded)
	f.loop.round(ctx)
	f.loop.round(ctx)
	f.wantCalls("the second round leaves the vpc alone", "unlink fails")
	f.k.unlinkErr = nil
	f.loop.stuck["k8s-prod"] = time.Now()
	f.loop.round(ctx)
	if len(f.k.clusters) != 0 {
		t.Error("not tried again after the pause")
	}
}

func TestKubernetesWaitForTheVPC(t *testing.T) {
	f := newKubernetesFixture(t).up()
	unlock, err := f.loop.locks.lock(context.Background(), "platform-app")
	if err != nil {
		t.Fatal(err)
	}
	const held = 300 * time.Millisecond
	time.AfterFunc(held, unlock)
	f.loop.round(context.Background())
	if f.k.applyFor < changeTimeout-held/2 {
		t.Errorf("waiting for the vpc took from the time for the work: %s left", f.k.applyFor)
	}
}

func TestKubernetesAddressesUnreadable(t *testing.T) {
	f := newKubernetesFixture(t)
	f.reader.usedErr = errors.New("away")
	f.expect("POST", "/kubernetes-clusters", clusterBody, 502, "KUBERNETES_PROVISION_FAILED")
}

func TestKubernetesRequestsWakeTheLoop(t *testing.T) {
	f := newKubernetesFixture(t)
	woken := func(what string) {
		t.Helper()
		select {
		case <-f.loop.woken:
		default:
			t.Errorf("%s does not wake the loop", what)
		}
	}
	f.expect("POST", "/kubernetes-clusters", clusterBody, 201, "")
	woken("create")
	f.k.states["k8s-prod"] = &domain.KubernetesControlPlaneState{Ready: true, Version: "v1.36.0"}
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, "")
	woken("upgrade")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":2}`, 202, "")
	woken("worker count")
	f.expect("DELETE", clusterPath, "", 202, "")
	woken("delete")
}

func TestSubnetWithKubernetesCluster(t *testing.T) {
	f := newKubernetesFixture(t)
	f.store.deleteSubnetErr = storepkg.ErrSubnetHasKubernetes
	f.expect("DELETE", "/networks/platform-app/subnets/platform-app-a", "", 409, "SUBNET_HAS_KUBERNETES_CLUSTERS")
}

func TestKubeconfigIsNotLogged(t *testing.T) {
	f := newKubernetesFixture(t).up()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/projects/platform"+clusterPath+"/kubeconfig", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hush") || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%d %v", w.Code, w.Header())
	}
	if !strings.Contains(logged.String(), "k8s-prod was handed out") || strings.Contains(logged.String(), "hush") {
		t.Errorf("logged %q", logged.String())
	}
}

func TestKubernetesUnavailable(t *testing.T) {
	health := func(f lbFixture) string {
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/health", nil))
		if w.Code != 200 {
			t.Errorf("health answers %d", w.Code)
		}
		return w.Body.String()
	}
	f := newKubernetesFixture(t)
	if got := health(f.lbFixture); !strings.Contains(got, `"kubernetes":true`) || !strings.Contains(got, `"kubernetesVersions":["v1.37.0","v1.36.0"]`) {
		t.Errorf("with Kamaji: %s", got)
	}
	f.k.missing = true
	if got := health(f.lbFixture); !strings.Contains(got, `"kubernetes":false`) {
		t.Errorf("without Kamaji: %s", got)
	}
	f.expect("POST", "/kubernetes-clusters", clusterBody, 409, "KUBERNETES_UNAVAILABLE")
	f.k.missing, f.k.askErr = false, errors.New("forbidden")
	if got := health(f.lbFixture); !strings.Contains(got, `"kubernetes":false`) {
		t.Errorf("when it cannot be asked: %s", got)
	}
	f.k.askErr = nil
	f.deps.Kubernetes.Versions = nil
	if got := health(f.lbFixture); !strings.Contains(got, `"kubernetes":false`) || !strings.Contains(got, `"kubernetesVersions":[]`) {
		t.Errorf("turned off: %s", got)
	}
	f.expect("POST", "/kubernetes-clusters", clusterBody, 409, "KUBERNETES_UNAVAILABLE")
	plain := newLBFixture(t, nil)
	if got := health(plain); !strings.Contains(got, `"kubernetes":false`) {
		t.Errorf("without a cluster: %s", got)
	}
	plain.expect("GET", "/kubernetes-clusters", "", 409, "KUBERNETES_UNAVAILABLE")
}
