//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const kubernetesNamespace = "fjord-kubernetes"

var gvrControlPlane = schema.GroupVersionResource{Group: "kamaji.clastix.io", Version: "v1alpha1", Resource: "tenantcontrolplanes"}

type kubernetesView struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	Message        string `json:"message"`
	Version        string `json:"version"`
	RunningVersion string `json:"runningVersion"`
	PrivateIP      string `json:"privateIp"`
	WorkerCount    int    `json:"workerCount"`
	Workers        []struct {
		ID      string `json:"id"`
		Version string `json:"version"`
		Status  string `json:"status"`
	} `json:"workers"`
}

// settled reports whether a cluster has exactly count workers, all ready and of its version.
func (k kubernetesView) settled(count int) bool {
	for _, w := range k.Workers {
		if w.Status != "Ready" || w.Version != k.Version {
			return false
		}
	}
	return k.Status == "Running" && len(k.Workers) == count
}

// kubernetesTraces names what our cluster holds of a user's cluster.
func (c lbCluster) kubernetesTraces(t *testing.T, id string) []string {
	t.Helper()
	ctx, found := context.Background(), []string{}
	for _, o := range []struct {
		namespace string
		gvr       schema.GroupVersionResource
	}{
		{kubernetesNamespace, gvrControlPlane}, {kubernetesNamespace, gvrDeployment}, {vmNamespace, gvrDeployment}, {vmNamespace, gvrConfigMap},
		{vmNamespace, gvrVM}, {vmNamespace, gvrVMI}, {vmNamespace, gvrDV},
	} {
		list, err := c.kube.Resource(o.gvr).Namespace(o.namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("list %s: %v", o.gvr.Resource, err)
		}
		for _, item := range list.Items {
			if strings.Contains(item.GetName(), id) {
				found = append(found, o.gvr.Resource+"/"+item.GetName())
			}
		}
	}
	for _, namespace := range []string{kubernetesNamespace, vmNamespace} {
		held, err := c.core.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("list secrets: %v", err)
		}
		for _, secret := range held.Items {
			if strings.Contains(secret.Name, id) {
				found = append(found, "secret/"+secret.Name)
			}
		}
		claims, err := c.core.CoreV1().PersistentVolumeClaims(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("list volume claims: %v", err)
		}
		for _, claim := range claims.Items {
			if strings.Contains(claim.Name, id) {
				found = append(found, "pvc/"+claim.Name)
			}
		}
	}
	return found
}

// TestKubernetes takes a user's cluster through its life: a first worker while the API restarts, kubectl from a
// container in the VPC, a second worker and traffic between the two, one worker less, an upgrade, and deletion.
// It has at most two worker VMs at a time and takes about 20 minutes.
func TestKubernetes(t *testing.T) {
	e := newEnv(t)
	var health struct {
		Kubernetes bool     `json:"kubernetes"`
		Versions   []string `json:"kubernetesVersions"`
	}
	e.call(t, http.MethodGet, "/health", nil, &health)
	if !health.Kubernetes || len(health.Versions) < 2 {
		t.Skipf("the cluster offers no Kubernetes with two versions: %+v", health)
	}
	slices.Sort(health.Versions)
	first, next := health.Versions[0], health.Versions[1]

	const project, base = "platform", "/projects/platform"
	c := containers{newLBCluster(t, e), t, base}
	name := fmt.Sprintf("k8s%d", time.Now().Unix()%100000)
	var machine struct {
		Data struct{ ID string } `json:"data"`
	}
	e.mustCall(t, http.MethodPost, "/admin/machine-types", map[string]any{ // the smallest that a worker may have
		"name": name, "cpu": 2, "memoryBytes": 2 << 30, "rootDiskBytes": 20 << 30,
	}, http.StatusCreated, &machine)
	machineType := machine.Data.ID
	t.Cleanup(func() { e.tryDelete("/admin/machine-types/" + machineType) })
	octet := 200 + 2*rand.Intn(20)
	network := project + "-" + name
	subnet := network + "-a"
	clusters := base + "/kubernetes-clusters"
	t.Cleanup(func() { e.deleteNetwork(t, base+"/networks/"+network) })
	t.Cleanup(func() { e.deleteSubnets(t, base+"/networks/"+network+"/subnets") })
	t.Cleanup(func() { c.deleteAll(network) })
	e.mustCall(t, http.MethodPost, base+"/networks", map[string]any{
		"name": name, "cidr": fmt.Sprintf("10.%d.0.0/16", octet),
		"subnets": []map[string]string{
			{"name": "a", "cidr": fmt.Sprintf("10.%d.1.0/24", octet), "type": "public"},
			{"name": "p", "cidr": fmt.Sprintf("10.%d.2.0/24", octet), "type": "private"},
		},
	}, http.StatusCreated, nil)

	request := map[string]any{"name": name, "version": first, "subnetId": network + "-p", "machineTypeId": machineType, "workerCount": 1}
	if status := e.call(t, http.MethodPost, clusters, request, nil); status < 400 || status >= 500 {
		t.Errorf("a cluster in a private subnet: %d", status)
	}
	request["subnetId"] = subnet
	var made struct {
		Data kubernetesView `json:"data"`
	}
	e.mustCall(t, http.MethodPost, clusters, request, http.StatusCreated, &made)
	id, path := made.Data.ID, clusters+"/"+made.Data.ID
	t.Cleanup(func() { e.deleteUntilGoneIn(t, path, 10*time.Minute) })
	read := func() kubernetesView {
		var out struct {
			Data kubernetesView `json:"data"`
		}
		// While the API restarts there is no answer.
		_, _ = e.request(http.MethodGet, path, nil, &out)
		return out.Data
	}
	settle := func(what string, count, atMost int) kubernetesView {
		t.Helper()
		var now kubernetesView
		took := within(t, 15*time.Minute, what, func() (bool, string) {
			now = read()
			if len(now.Workers) > atMost {
				t.Fatalf("%s: %d workers at once: %+v", what, len(now.Workers), now)
			}
			return now.settled(count), fmt.Sprintf("%+v", now)
		})
		t.Logf("%s: %s", what, took)
		return now
	}

	within(t, 5*time.Minute, "the first worker's VM", func() (bool, string) {
		traces := c.kubernetesTraces(t, id)
		return slices.ContainsFunc(traces, func(s string) bool { return strings.HasPrefix(s, "virtualmachines/") }), fmt.Sprint(traces)
	})
	pods, err := c.core.CoreV1().Pods("fjord-system").List(context.Background(), metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=fjord-api"})
	if err != nil || len(pods.Items) == 0 {
		t.Fatalf("the API's pods: %v", err)
	}
	for _, pod := range pods.Items {
		if err := c.core.CoreV1().Pods("fjord-system").Delete(context.Background(), pod.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	now := settle("a cluster with one worker, the API restarted meanwhile", 1, 1)

	nobody := &env{api: e.api, session: &http.Cookie{Name: "fjord_session", Value: "made-up"}}
	nobody.mustCall(t, http.MethodGet, path+"/kubeconfig", nil, http.StatusUnauthorized, nil)
	e.mustCall(t, http.MethodGet, "/projects/data/kubernetes-clusters/"+id+"/kubeconfig", nil, http.StatusNotFound, nil)
	theirs := e.member(t, "e2e-k8s-member", "data")
	theirs.mustCall(t, http.MethodGet, path, nil, http.StatusNotFound, nil)
	theirs.mustCall(t, http.MethodGet, path+"/kubeconfig", nil, http.StatusNotFound, nil)
	theirs.mustCall(t, http.MethodDelete, path, nil, http.StatusNotFound, nil)

	// The way a user takes: the downloaded kubeconfig, used from within the VPC.
	box := c.wait(c.create(name, subnet, nil).ID, "Running")
	shell := c.shell(box.ID)
	run := func(what, command string, timeout time.Duration) string {
		t.Helper()
		rc, out := shell.run(command, timeout)
		if rc != 0 {
			t.Fatalf("%s: %d: %s", what, rc, out)
		}
		return out
	}
	run("get kubectl", "wget -qO /usr/local/bin/kubectl https://dl.k8s.io/release/"+first+"/bin/linux/amd64/kubectl && chmod +x /usr/local/bin/kubectl", 3*time.Minute)
	config := base64.StdEncoding.EncodeToString(e.download(t, path+"/kubeconfig"))
	shell.run("stty -echo; mkdir -p /root/.kube", 10*time.Second) // so that a failing test does not print it
	for part := range slices.Chunk([]byte(config), 1000) {
		if rc, _ := shell.run("printf %s "+string(part)+" >> /tmp/c", 10*time.Second); rc != 0 {
			t.Fatal("could not write the kubeconfig")
		}
	}
	run("write the kubeconfig", "base64 -d /tmp/c > /root/.kube/config", 10*time.Second)
	kubectl := func(what, args string) string {
		t.Helper()
		return run(what, "kubectl --request-timeout=30s "+args, 2*time.Minute)
	}
	kubectl("a pod and its service", "run web --image="+webImage+" --port=80 --expose && kubectl wait --for=condition=Ready pod/web --timeout=90s")
	if out := kubectl("exec", "exec web -- wget -T5 -qO- http://web.default.svc.cluster.local"); !strings.Contains(out, "nginx") {
		t.Errorf("a service by its name: %s", out)
	}
	if out := kubectl("logs", "logs web"); !strings.Contains(out, "GET / ") {
		t.Errorf("logs: %s", out)
	}
	run("the token of a joined worker is gone", `test "$(kubectl -n kube-system get secret -l fjord-cloud.io/worker-id -o name | wc -l)" = 0`, time.Minute)

	e.mustCall(t, http.MethodPut, path+"/worker-count", map[string]any{"workerCount": 2}, http.StatusAccepted, nil)
	now = settle("a second worker", 2, 2)
	kubectl("a pod on each worker", "create deployment pair --image="+webImage+" --replicas=2 --dry-run=client -o yaml | sed 's/^      containers:/      topologySpreadConstraints: [{maxSkew: 1, topologyKey: kubernetes.io\\/hostname, whenUnsatisfiable: DoNotSchedule, labelSelector: {matchLabels: {app: pair}}}]\\n      containers:/' | kubectl apply -f - && kubectl rollout status deployment/pair --timeout=90s")
	kubectl("from each of them to the other", `get pods -l app=pair -o jsonpath='{range .items[*]}{.metadata.name} {.status.podIP}{"\n"}{end}' > /tmp/p; for from in $(cut -d" " -f1 /tmp/p); do for to in $(cut -d" " -f2 /tmp/p); do kubectl exec $from -- wget -T5 -qO /dev/null http://$to || exit 1; done; done; test $(wc -l < /tmp/p) = 2`)

	e.mustCall(t, http.MethodPut, path+"/worker-count", map[string]any{"workerCount": 1}, http.StatusAccepted, nil)
	settle("one worker less", 1, 2)
	run("one node is left", `test "$(kubectl get nodes --no-headers | wc -l)" = 1`, time.Minute)

	e.mustCall(t, http.MethodPut, path+"/version", map[string]any{"version": next}, http.StatusAccepted, nil)
	now = settle("an upgrade", 1, 2)
	if now.RunningVersion != next {
		t.Errorf("runs %s, want %s", now.RunningVersion, next)
	}
	kubectl("the pods moved", "rollout status deployment/pair --timeout=10s; kubectl get nodes --no-headers | grep "+next)
	if status := e.call(t, http.MethodPut, path+"/version", map[string]any{"version": first}, nil); status < 400 || status >= 500 {
		t.Errorf("an older version: %d", status)
	}

	started := time.Now()
	if !e.deleteUntilGoneIn(t, path, 10*time.Minute) {
		return
	}
	t.Logf("deleted: %s", time.Since(started).Round(time.Second))
	within(t, 2*time.Minute, "nothing left of the cluster", func() (bool, string) {
		traces := append(c.kubernetesTraces(t, id), c.addressTraces(t, now.PrivateIP, subnet)...)
		return len(traces) == 0, fmt.Sprint(traces)
	})
}

// deleteUntilGoneIn deletes something that takes longer than other things to go.
func (e *env) deleteUntilGoneIn(t *testing.T, path string, timeout time.Duration) bool {
	t.Helper()
	state := ""
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		var gone bool
		if gone, state = e.tryDelete(path); gone {
			return true
		}
	}
	t.Errorf("%s is still there after %s: %s", path, timeout, state)
	return false
}

// download returns the body of an answer that is not JSON.
func (e *env) download(t *testing.T, path string) []byte {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, e.api+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(e.session)
	response, err := apiClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("download %s: %d %v", path, response.StatusCode, err)
	}
	return body
}

// member returns the session of a user who is only a member of a project.
func (e *env) member(t *testing.T, id, project string) *env {
	t.Helper()
	var made struct {
		Data struct{ TemporaryPassword string }
	}
	status := e.call(t, http.MethodPost, "/admin/users", map[string]any{"id": id, "displayName": id, "role": "user"}, &made)
	if status == http.StatusConflict {
		e.mustCall(t, http.MethodPatch, "/admin/users/"+id, map[string]any{"disabled": false}, http.StatusOK, nil)
		e.mustCall(t, http.MethodPost, "/admin/users/"+id+"/reset-password", nil, http.StatusOK, &made)
	} else if status != http.StatusCreated {
		t.Fatalf("create user: %d", status)
	}
	membership := "/admin/projects/" + project + "/members/" + id
	t.Cleanup(func() {
		e.tryDelete(membership)
		e.mustCall(t, http.MethodPatch, "/admin/users/"+id, map[string]any{"disabled": true}, http.StatusOK, nil)
	})
	e.mustCall(t, http.MethodPost, "/admin/projects/"+project+"/members", map[string]any{"userIds": []string{id}}, http.StatusNoContent, nil)
	session, err := e.login(id, made.Data.TemporaryPassword)
	if err != nil {
		t.Fatal(err)
	}
	theirs := &env{api: e.api, kube: e.kube, session: session}
	theirs.mustCall(t, http.MethodPut, "/auth/password", map[string]string{"current": made.Data.TemporaryPassword, "new": fmt.Sprintf("e2e-%d", time.Now().UnixNano())}, http.StatusNoContent, nil)
	return theirs
}
