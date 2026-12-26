package kubevirt

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
)

// testTenant is a user's cluster with these objects, behind control planes that lead to it.
func testTenant(objects ...runtime.Object) (*ControlPlanes, *fake.FakeDynamicClient) {
	kinds := map[schema.GroupVersionResource]string{nodes: "NodeList", pods: "PodList", secrets: "SecretList"}
	for kind, gvr := range flannelResources {
		kinds[gvr] = kind + "List"
	}
	tenant := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, objects...)
	c := testControlPlanes(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": "k8s-1-admin-kubeconfig", "namespace": "fjord-kubernetes"},
		"data":     map[string]any{"admin.svc": base64.StdEncoding.EncodeToString([]byte("inside"))},
	}})
	c.dial = func(kubeconfig []byte) (dynamic.Interface, string, error) {
		if string(kubeconfig) != "inside" {
			return nil, "", errors.New("not the address in the cluster network")
		}
		return tenant, "sha256:ca", nil
	}
	return c, tenant
}

func object(apiVersion, kind, namespace, name string, more map[string]any) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind}}
	for key, value := range more {
		o.Object[key] = value
	}
	o.SetName(name)
	o.SetNamespace(namespace)
	return o
}

func TestInstallNetwork(t *testing.T) {
	ctx := context.Background()
	c, tenant := testTenant(object("v1", "ServiceAccount", "kube-flannel", "flannel", nil))
	for range 2 {
		if err := c.InstallNetwork(ctx, "k8s-1"); err != nil {
			t.Fatal(err)
		}
	}
	config, err := tenant.Resource(flannelResources["ConfigMap"]).Namespace("kube-flannel").Get(ctx, "kube-flannel-cfg", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if conf, _, _ := unstructured.NestedString(config.Object, "data", "net-conf.json"); !strings.Contains(conf, `"`+domain.KubernetesPodCIDR+`"`) || strings.Contains(conf, "10.244.") {
		t.Errorf("pod range: %s", conf)
	}
	if _, err := tenant.Resource(flannelResources["DaemonSet"]).Namespace("kube-flannel").Get(ctx, "kube-flannel-ds", metav1.GetOptions{}); err != nil {
		t.Error(err)
	}
}

func TestNodes(t *testing.T) {
	ready := func(status string) map[string]any {
		return map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "DiskPressure", "status": "False"}, map[string]any{"type": "Ready", "status": status}}}}
	}
	c, _ := testTenant(object("v1", "Node", "", "a", ready("True")), object("v1", "Node", "", "b", ready("Unknown")), object("v1", "Node", "", "c", nil))
	got, err := c.Nodes(context.Background(), "k8s-1", []string{"a", "b", "c", "gone"})
	if err != nil || len(got) != 3 || !got["a"] || got["b"] || got["c"] {
		t.Errorf("%v %v", got, err)
	}
}

func TestJoinTokens(t *testing.T) {
	ctx := context.Background()
	c, tenant := testTenant(object("v1", "Secret", "kube-system", "bootstrap-token-users1", nil))
	// The fake client does not know how to delete a collection.
	tenant.PrependReactor("delete-collection", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		selector := action.(k8stesting.DeleteCollectionAction).GetListRestrictions().Labels
		found, _ := tenant.Tracker().List(secrets, secrets.GroupVersion().WithKind("Secret"), "kube-system")
		items, _ := meta.ExtractList(found)
		for _, item := range items {
			if o := item.(*unstructured.Unstructured); selector.Matches(k8slabels.Set(o.GetLabels())) {
				_ = tenant.Tracker().Delete(secrets, "kube-system", o.GetName())
			}
		}
		return true, nil, nil
	})
	list := func() []unstructured.Unstructured {
		found, err := tenant.Resource(secrets).Namespace("kube-system").List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return found.Items
	}
	for range 2 {
		token, hash, err := c.NewJoinToken(ctx, "k8s-1", "w1")
		if err != nil || !kubernetesJoinToken.MatchString(token) || hash != "sha256:ca" {
			t.Fatalf("%v %q", err, hash)
		}
		if _, err := tenant.Resource(secrets).Namespace("kube-system").Get(ctx, "bootstrap-token-"+token[:6], metav1.GetOptions{}); err != nil {
			t.Error(err)
		}
	}
	if len(list()) != 2 {
		t.Errorf("an earlier token stays: %d", len(list()))
	}
	if err := c.DeleteJoinTokens(ctx, "k8s-1", "w1"); err != nil {
		t.Fatal(err)
	}
	if left := list(); len(left) != 1 || left[0].GetName() != "bootstrap-token-users1" {
		t.Errorf("the users' own token: %d left", len(left))
	}
}

func TestDrain(t *testing.T) {
	ctx := context.Background()
	owned := func(kind string) map[string]any {
		return map[string]any{"metadata": map[string]any{"ownerReferences": []any{map[string]any{"apiVersion": "apps/v1", "kind": kind, "name": "x", "uid": "1", "controller": true}}}}
	}
	c, tenant := testTenant(object("v1", "Node", "", "w1", nil),
		object("v1", "Pod", "a", "web", owned("ReplicaSet")),
		object("v1", "Pod", "a", "held", nil),
		object("v1", "Pod", "a", "leaving", map[string]any{"metadata": map[string]any{"deletionTimestamp": "2026-12-26T10:00:00Z"}}),
		object("v1", "Pod", "a", "agent", owned("DaemonSet")),
		object("v1", "Pod", "a", "done", map[string]any{"status": map[string]any{"phase": "Succeeded"}}),
		object("v1", "Pod", "a", "static", map[string]any{"metadata": map[string]any{"annotations": map[string]any{"kubernetes.io/config.mirror": "x"}}}))
	var evicted []string
	tenant.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create := action.(k8stesting.CreateAction)
		if create.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		name := create.GetObject().(*unstructured.Unstructured).GetName()
		evicted = append(evicted, name)
		if name == "held" {
			return true, nil, apierrors.NewTooManyRequests("budget", 1)
		}
		return true, create.GetObject(), nil
	})
	left, err := c.Drain(ctx, "k8s-1", "w1")
	slices.Sort(evicted)
	if err != nil || left != 3 || !slices.Equal(evicted, []string{"held", "web"}) {
		t.Errorf("left %d, evicted %v, %v", left, evicted, err)
	}
	node, _ := tenant.Resource(nodes).Get(ctx, "w1", metav1.GetOptions{})
	if closed, _, _ := unstructured.NestedBool(node.Object, "spec", "unschedulable"); !closed {
		t.Error("new pods still come")
	}
	for _, action := range tenant.Actions() {
		if list, ok := action.(k8stesting.ListAction); ok && action.GetResource() == pods && list.GetListRestrictions().Fields.String() != "spec.nodeName=w1,status.phase!=Failed,status.phase!=Succeeded" {
			t.Errorf("asks for the pods of %q", list.GetListRestrictions().Fields)
		}
	}
	if left, err := c.Drain(ctx, "k8s-1", "gone"); err != nil || left != 0 {
		t.Errorf("a node that is not there: %d %v", left, err)
	}
	for range 2 {
		if err := c.DeleteNode(ctx, "k8s-1", "w1"); err != nil {
			t.Error(err)
		}
	}
}

func TestDrainReadsAllPages(t *testing.T) {
	c, tenant := testTenant(object("v1", "Node", "", "w1", nil))
	endless, page := false, 0
	tenant.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		page++
		list := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "PodList"}}
		list.Items = []unstructured.Unstructured{*object("v1", "Pod", "a", fmt.Sprint("p", page), nil)}
		if endless || page < 3 {
			list.SetContinue("more")
		}
		return true, list, nil
	})
	tenant.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, action.(k8stesting.CreateAction).GetObject(), nil
	})
	if left, err := c.Drain(context.Background(), "k8s-1", "w1"); err != nil || left != 3 {
		t.Errorf("three pages: %d %v", left, err)
	}
	endless = true
	if _, err := c.Drain(context.Background(), "k8s-1", "w1"); err == nil {
		t.Error("reads for ever")
	}
}

func TestDialTenantHidesTheKubeconfig(t *testing.T) {
	if _, _, err := dialTenant([]byte("client-key-data: hush\n\tbroken")); err == nil || strings.Contains(err.Error(), "hush") {
		t.Errorf("%v", err)
	}
}

func TestDialTenantTakesNoFloodAndNoRedirect(t *testing.T) {
	var body string
	redirect := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redirect {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Warning", `299 - "written by a user"`)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, hash, err := dialTenant([]byte(`{"apiVersion":"v1","kind":"Config","current-context":"c","contexts":[{"name":"c","context":{"cluster":"c","user":"u"}}],
"users":[{"name":"u","user":{"token":"t"}}],"clusters":[{"name":"c","cluster":{"server":"` + server.URL + `","certificate-authority-data":"` + base64.StdEncoding.EncodeToString(ca) + `"}}]}`))
	if err != nil || !kubernetesCAHash.MatchString(hash) {
		t.Fatalf("%q %v", hash, err)
	}
	get := func() error {
		_, err := client.Resource(nodes).Get(context.Background(), "a", metav1.GetOptions{})
		return err
	}
	var logged bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&logged)
	defer klog.LogToStderr(true)
	body = `{"apiVersion":"v1","kind":"Node","metadata":{"name":"a"}}`
	if err := get(); err != nil {
		t.Errorf("a small answer: %v", err)
	}
	if klog.Flush(); logged.Len() > 0 {
		t.Errorf("in our log: %s", &logged)
	}
	body = `{"apiVersion":"v1","kind":"Node","metadata":{"name":"a","annotations":{"a":"` + strings.Repeat("x", tenantAnswerLimit) + `"}}}`
	if err := get(); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("a flood: %v", err)
	}
	redirect = true
	if err := get(); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Errorf("a redirect: %v", err)
	}
}
