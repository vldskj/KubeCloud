package httpapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
)

func (f *fakeKubernetes) worker(id string) *domain.KubernetesWorker {
	for i := range f.clusters {
		for j := range f.clusters[i].Workers {
			if w := &f.clusters[i].Workers[j]; w.ID == id {
				return w
			}
		}
	}
	return &domain.KubernetesWorker{}
}

func (f *fakeKubernetes) CreateKubernetesWorker(_ context.Context, clusterID, version string) error {
	f.made++
	for i := range f.clusters {
		if f.clusters[i].ID == clusterID {
			f.clusters[i].Workers = append(slices.Clone(f.clusters[i].Workers),
				domain.KubernetesWorker{ID: fmt.Sprintf("w%d", f.made), Version: version, CreatedAt: time.Now()})
		}
	}
	return nil
}
func (f *fakeKubernetes) SetKubernetesWorkerNode(_ context.Context, id string, joined, ready bool) error {
	w := f.worker(id)
	w.Joined, w.Ready = w.Joined || joined, ready
	return nil
}
func (f *fakeKubernetes) MarkKubernetesWorkerDeleting(_ context.Context, id string) error {
	f.worker(id).DeletingAt = time.Now()
	return nil
}
func (f *fakeKubernetes) DeleteKubernetesWorker(_ context.Context, id string) error {
	for i := range f.clusters {
		f.clusters[i].Workers = slices.DeleteFunc(slices.Clone(f.clusters[i].Workers), func(w domain.KubernetesWorker) bool { return w.ID == id })
	}
	return f.call("forget " + id)
}

func (f *fakeKubernetes) SetKubernetesNetwork(_ context.Context, id string) error {
	for i := range f.clusters {
		f.clusters[i].HasNetwork = f.clusters[i].HasNetwork || f.clusters[i].ID == id
	}
	return nil
}

func (f *fakeKubernetes) InstallNetwork(context.Context, string) error {
	return errors.Join(f.networkErr, f.call("network"))
}
func (f *fakeKubernetes) Nodes(_ context.Context, _ string, names []string) (map[string]bool, error) {
	found := map[string]bool{}
	for _, name := range names {
		if ready, ok := f.nodes[name]; ok {
			found[name] = ready
		}
	}
	return found, f.nodesErr
}
func (f *fakeKubernetes) NewJoinToken(_ context.Context, _, worker string) (string, string, error) {
	return "abcdef.0123456789abcdef", "sha256:0", f.call("token " + worker)
}
func (f *fakeKubernetes) DeleteJoinTokens(_ context.Context, _, worker string) error {
	return errors.Join(f.tenantErr, f.call("untoken "+worker))
}
func (f *fakeKubernetes) Drain(_ context.Context, _, node string) (int, error) {
	return f.podsLeft, errors.Join(f.tenantErr, f.call("drain "+node))
}
func (f *fakeKubernetes) DeleteNode(_ context.Context, _, node string) error {
	if f.tenantErr == nil {
		delete(f.nodes, node)
	}
	return errors.Join(f.tenantErr, f.call("unnode "+node))
}

// fakeWorkers has the methods whose names the store or the control planes have too.
type fakeWorkers struct{ *fakeKubernetes }

func (f fakeWorkers) ImageReady(context.Context) (bool, error) { return !f.noImage, nil }
func (f fakeWorkers) Create(_ context.Context, w kubevirt.KubernetesWorker, join kubevirt.KubernetesWorkerJoin) error {
	if w.ID != join.NodeName || join.PrivateIP == "" || w.Subnet.ID == "" {
		return errors.New("incomplete worker")
	}
	f.vms[w.ID] = join.Version
	if f.createErr != nil {
		f.unfinished[w.ID] = true
		return f.createErr
	}
	return f.call("vm " + w.ID + " " + join.Version)
}
func (f fakeWorkers) Exists(_ context.Context, id string) (vm, disk, finished bool, err error) {
	_, ok := f.vms[id]
	return ok, ok || f.diskStays, ok && !f.unfinished[id], nil
}
func (f fakeWorkers) Delete(_ context.Context, id string) error {
	delete(f.vms, id)
	delete(f.unfinished, id)
	return f.call("unvm " + id)
}

// calls leaves out what every round does.
func (f kubernetesFixture) wantWorkerCalls(what string, want ...string) {
	f.t.Helper()
	f.loop.round(context.Background())
	f.k.calls = slices.DeleteFunc(f.k.calls, func(c string) bool { return strings.HasPrefix(c, "apply ") || strings.HasPrefix(c, "link ") })
	f.wantCalls(what, want...)
}

func TestKubernetesWorkersJoinAndLeave(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.noImage = true
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":2}`, 202, "")
	f.wantWorkerCalls("without the image", "network")
	f.k.noImage = false
	f.wantWorkerCalls("both", "token w1", "vm w1 v1.36.0", "token w2", "vm w2 v1.36.0")
	f.wantWorkerCalls("while they start", []string{}...)
	f.k.nodes["w1"] = false
	f.wantWorkerCalls("one joined", "untoken w1")
	f.k.nodes["w1"], f.k.nodes["w2"] = true, true
	f.wantWorkerCalls("the other too", "untoken w2")
	if w := f.k.worker("w1"); !w.Joined || !w.Ready {
		t.Errorf("worker %+v", w)
	}

	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.wantWorkerCalls("marked", []string{}...)
	f.k.podsLeft = 3
	f.wantWorkerCalls("pods leave", "drain w2")
	f.k.podsLeft = 0
	f.wantWorkerCalls("empty", "drain w2", "untoken w2", "unnode w2", "unvm w2", "forget w2")
	f.wantWorkerCalls("settled", []string{}...)
}

// withWorker adds a worker that is ready, and forgets the calls for it.
func (f kubernetesFixture) withWorker() kubernetesFixture {
	f.t.Helper()
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.loop.round(context.Background())
	f.k.nodes["w1"] = true
	f.loop.round(context.Background())
	f.k.calls = nil
	return f
}

func TestKubernetesUsersCannotKeepAWorker(t *testing.T) {
	no := errors.New("a webhook says no")
	for name, refuse := range map[string]func(f *fakeKubernetes){
		"changes are refused":       func(f *fakeKubernetes) { f.tenantErr = no },
		"nodes cannot be read":      func(f *fakeKubernetes) { f.nodesErr = no },
		"the api server is stopped": func(f *fakeKubernetes) { f.states["k8s-prod"].Ready = false },
	} {
		f := newKubernetesFixture(t).up().withWorker()
		f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":0}`, 202, "")
		f.loop.round(context.Background())
		refuse(f.k)
		f.loop.round(context.Background())
		if len(f.k.vms) != 1 {
			t.Errorf("%s: the pods got no time to leave", name)
		}
		f.k.worker("w1").DeletingAt = time.Now().Add(-domain.KubernetesDrainTimeout)
		f.k.diskStays = true
		f.loop.round(context.Background())
		if len(f.k.vms) != 0 || len(f.k.clusters[0].Workers) != 1 {
			t.Errorf("%s: the vm stays, or its record went before the disk", name)
		}
		f.k.diskStays = false
		if f.k.tenantErr != nil {
			f.loop.round(context.Background())
			if len(f.k.clusters[0].Workers) != 1 {
				t.Errorf("%s: gives up on the node at once", name)
			}
			f.k.worker("w1").DeletingAt = time.Now().Add(-2 * domain.KubernetesDrainTimeout)
		}
		f.loop.round(context.Background())
		if len(f.k.clusters[0].Workers) != 0 {
			t.Errorf("%s: the record stays", name)
		}
	}
}

func TestKubernetesSilentClusterIsAskedOncePerRound(t *testing.T) {
	f := newKubernetesFixture(t).up()
	late := time.Now().Add(-domain.KubernetesDrainTimeout)
	for _, id := range []string{"w1", "w2", "w3"} {
		f.k.vms[id] = "v1.36.0"
		f.k.clusters[0].Workers = append(f.k.clusters[0].Workers, domain.KubernetesWorker{ID: id, Joined: true, DeletingAt: late})
	}
	f.k.states["k8s-prod"].Ready = false
	f.k.tenantErr = errors.New("timeout")
	f.wantWorkerCalls("all vms go", "unvm w1", "unnode w1", "unvm w2", "unvm w3")
	if len(f.k.clusters[0].Workers) != 3 {
		t.Error("the nodes are given up at once")
	}
	f.k.tenantErr = nil
	f.wantWorkerCalls("it answers again", "unvm w1", "unnode w1", "forget w1", "unvm w2", "unnode w2", "forget w2", "unvm w3", "unnode w3", "forget w3")
}

func TestKubernetesPodNetworkIsMadeOnce(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.networkErr = errors.New("a webhook says no")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.wantWorkerCalls("workers come without it", "network", "token w1", "vm w1 v1.36.0")
	f.k.networkErr = nil
	f.wantWorkerCalls("tried again", "network")
	_, _, _, _, f.loop = NewRouterWithSyncs(f.deps)
	f.wantWorkerCalls("not again after a restart: the users may have removed it", []string{}...)
}

func TestKubernetesUnfinishedWorkerIsMadeAnew(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.createErr = errors.New("no secret")
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.wantWorkerCalls("the vm is made, its secret is not", "network", "token w1")
	f.k.createErr = nil
	f.k.diskStays = true
	f.wantWorkerCalls("it goes", "unvm w1")
	f.wantWorkerCalls("its disk is still there", "unvm w1")
	f.k.diskStays = false
	f.wantWorkerCalls("and comes", "token w1", "vm w1 v1.36.0")
}

func TestTenantErrorIsOneShortLine(t *testing.T) {
	got := tenantError(errors.New("denied\n2026/12/26 kubeconfig was handed out" + strings.Repeat("x", 1<<20))).Error()
	if strings.Contains(got, "\n") || len(got) > 400 || !strings.Contains(got, "denied") {
		t.Errorf("%d %.100s", len(got), got)
	}
}

func TestKubernetesWorkersUpgrade(t *testing.T) {
	ctx := context.Background()
	f := newKubernetesFixture(t).up()
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.loop.round(ctx)
	f.k.nodes["w1"] = true
	f.loop.round(ctx)
	f.k.calls = nil
	f.expect("PUT", clusterPath+"/version", `{"version":"v1.37.0"}`, 202, "")
	f.wantWorkerCalls("the control plane is still old", []string{}...)
	f.k.states["k8s-prod"].Version = "v1.37.0"
	f.answers("GET", clusterPath, "", 200, `"status":"Upgrading"`)
	f.wantWorkerCalls("a new worker", "token w2", "vm w2 v1.37.0")
	f.wantWorkerCalls("the old one waits", []string{}...)
	f.k.nodes["w2"] = true
	f.wantWorkerCalls("the new one is ready", "untoken w2")
	f.wantWorkerCalls("the old one goes", "drain w1", "untoken w1", "unnode w1", "unvm w1", "forget w1")
	f.answers("GET", clusterPath, "", 200, `"status":"Running"`)
}

func TestKubernetesClusterGoesAfterItsWorkers(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.expect("PUT", clusterPath+"/worker-count", `{"workerCount":1}`, 202, "")
	f.loop.round(context.Background())
	f.expect("DELETE", clusterPath, "", 202, "")
	f.k.calls = nil
	f.k.fail = "unvm"
	f.wantWorkerCalls("the vm stays, so all else must", []string{}...)
	f.k.fail = ""
	f.k.vms["w1"] = "v1.36.0"
	ip := f.k.clusters[0].PrivateIP
	f.wantWorkerCalls("all", "unvm w1", "forget w1", "unlink "+ip, "delete k8s-prod", "forget k8s-prod")
}
