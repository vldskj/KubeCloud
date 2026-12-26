package kubevirt

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func testControlPlanes(objects ...runtime.Object) *ControlPlanes {
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		tenantControlPlanes: "TenantControlPlaneList", crds: "CustomResourceDefinitionList", secrets: "SecretList",
	}, objects...)
	return &ControlPlanes{client: client, namespace: "fjord-kubernetes"}
}

func TestControlPlanesAvailable(t *testing.T) {
	if ok, err := testControlPlanes().Available(context.Background()); ok || err != nil {
		t.Errorf("without Kamaji: %v, %v", ok, err)
	}
	crd := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": "tenantcontrolplanes.kamaji.clastix.io"}}}
	if ok, err := testControlPlanes(crd).Available(context.Background()); !ok || err != nil {
		t.Errorf("with Kamaji: %v, %v", ok, err)
	}
}

func TestControlPlaneLife(t *testing.T) {
	ctx := context.Background()
	c := testControlPlanes()
	cp := domain.KubernetesControlPlane{ID: "k8s-1", ProjectID: "platform", Version: "v1.36.0", PrivateIP: "10.0.0.250", Replicas: 1}
	if state, err := c.State(ctx, cp.ID); state != nil || err != nil {
		t.Fatalf("before: %v, %v", state, err)
	}
	if err := c.Apply(ctx, cp); err != nil {
		t.Fatal(err)
	}
	made, err := c.resources().Get(ctx, cp.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ip, _, _ := unstructured.NestedString(made.Object, "spec", "networkProfile", "advertiseAddress"); ip != cp.PrivateIP {
		t.Errorf("advertises %q", ip)
	}
	if kind, _, _ := unstructured.NestedString(made.Object, "spec", "controlPlane", "service", "serviceType"); kind != "ClusterIP" {
		t.Errorf("service type %q: a control plane must not be reachable from outside", kind)
	}
	// What Kamaji fills in has to survive an upgrade.
	_ = unstructured.SetNestedField(made.Object, "default", "spec", "dataStore")
	if _, err := c.resources().Update(ctx, made, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	cp.Version = "v1.37.0"
	if err := c.Apply(ctx, cp); err != nil {
		t.Fatal(err)
	}
	made, _ = c.resources().Get(ctx, cp.ID, metav1.GetOptions{})
	version, _, _ := unstructured.NestedString(made.Object, "spec", "kubernetes", "version")
	store, _, _ := unstructured.NestedString(made.Object, "spec", "dataStore")
	if version != "v1.37.0" || store != "default" {
		t.Errorf("after the upgrade: version %q, data store %q", version, store)
	}
	for range 2 {
		if err := c.Delete(ctx, cp.ID); err != nil {
			t.Fatal(err)
		}
	}
	if state, err := c.State(ctx, cp.ID); state != nil || err != nil {
		t.Errorf("after: %v, %v", state, err)
	}
}

func TestApplyControlPlaneWrites(t *testing.T) {
	ctx := context.Background()
	cp := domain.KubernetesControlPlane{ID: "k8s-1", Version: "v1.36.0", PrivateIP: "10.0.0.250", Replicas: 1}
	c := testControlPlanes(&unstructured.Unstructured{Object: buildTenantControlPlane("fjord-kubernetes", cp)})
	client := c.client.(*fake.FakeDynamicClient)
	refuse := func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("webhook is down") }
	client.PrependReactor("create", "*", refuse)
	if err := c.Apply(ctx, cp); err != nil {
		t.Errorf("a cluster that needs no change fails while Kamaji is down: %v", err)
	}
	conflicts := 1
	client.PrependReactor("update", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts == 0 {
			return false, nil, nil
		}
		conflicts--
		return true, nil, apierrors.NewConflict(tenantControlPlanes.GroupResource(), cp.ID, errors.New("changed"))
	})
	cp.Version = "v1.37.0"
	if err := c.Apply(ctx, cp); err != nil {
		t.Errorf("after a conflict: %v", err)
	}
	made, _ := c.resources().Get(ctx, cp.ID, metav1.GetOptions{})
	if version, _, _ := unstructured.NestedString(made.Object, "spec", "kubernetes", "version"); version != "v1.37.0" {
		t.Errorf("version %q", version)
	}
	client.PrependReactor("update", "*", refuse)
	cp.Version = "v1.38.0"
	if err := c.Apply(ctx, cp); !errors.Is(err, ErrControlPlaneRefused) {
		t.Errorf("refused: %v", err)
	}
	client.PrependReactor("get", "*", refuse)
	if err := c.Apply(ctx, cp); err == nil || errors.Is(err, ErrControlPlaneRefused) {
		t.Errorf("a failed read counts as refused: %v", err)
	}
}

func TestTenantControlPlaneState(t *testing.T) {
	object := func(status string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
			"controlPlaneEndpoint": "10.96.3.4:6443",
			"kubernetesResources":  map[string]any{"version": map[string]any{"status": status, "version": "v1.36.0"}},
			"conditions":           []any{map[string]any{"type": "Ready", "message": "why"}},
		}}}
	}
	for status, ready := range map[string]bool{"Ready": true, "Upgrading": true, "WriteLimited": true, "Provisioning": false, "NotReady": false, "Unknown": false, "": false} {
		state := tenantControlPlaneState(object(status))
		if state.Ready != ready || state.Version != "v1.36.0" || state.Endpoint != "10.96.3.4" || (state.Message == "why") == ready {
			t.Errorf("%q: %+v", status, state)
		}
	}
	rolling := object("Unknown")
	_ = unstructured.SetNestedField(rolling.Object, int64(1), "status", "kubernetesResources", "deployment", "readyReplicas")
	if !tenantControlPlaneState(rolling).Ready {
		t.Error("a control plane with a ready pod is not ready while another pod is replaced")
	}
	if state := tenantControlPlaneState(&unstructured.Unstructured{Object: map[string]any{}}); state != (domain.KubernetesControlPlaneState{}) {
		t.Errorf("new: %+v", state)
	}
}

func TestKubeconfig(t *testing.T) {
	secret := func(value string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]any{"name": "k8s-1-admin-kubeconfig", "namespace": "fjord-kubernetes"},
			"data":     map[string]any{"admin.conf": value}}}
	}
	got, err := testControlPlanes(secret(base64.StdEncoding.EncodeToString([]byte("config")))).Kubeconfig(context.Background(), "k8s-1")
	if err != nil || string(got) != "config" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := testControlPlanes().Kubeconfig(context.Background(), "k8s-1"); !errors.Is(err, ErrNoKubeconfig) {
		t.Errorf("without a secret: %v", err)
	}
	if _, err := testControlPlanes(secret("se!cret")).Kubeconfig(context.Background(), "k8s-1"); err == nil || strings.Contains(err.Error(), "cret") {
		t.Errorf("a broken secret: %v", err)
	}
}

func TestKubernetesLink(t *testing.T) {
	ctx := context.Background()
	applier := &recordingApplier{}
	p := NewNetworkProvisioner("fjord-vms", "external", applier)
	subnet := publicSubnet("a", "10.0.0.0/24", 0)
	subnet.Gateway = "10.0.0.1"
	l := KubernetesLink{ClusterID: "k8s-1", ProjectID: "platform", OVNVPCName: "fjord-vpc-x", Subnet: subnet, PrivateIP: "10.0.0.250", Endpoint: "10.96.3.4"}
	if err := p.ApplyKubernetesLink(ctx, l); err == nil {
		t.Error("applied without images")
	}
	p.UseLoadBalancers("haproxy", func(context.Context, string) ([]string, error) { return []string{"10.0.0.9"}, nil })
	p.UseVPCDNS("coredns", "tools", "198.18.0.53", nil)
	bad := l
	bad.Endpoint = "10.96.3.4\n  server x 1.2.3.4"
	if err := p.ApplyKubernetesLink(ctx, bad); err == nil {
		t.Error("took an endpoint that is no address")
	}
	if len(applier.resources) != 0 {
		t.Errorf("wrote %v before checking", names(applier.resources))
	}
	if err := p.ApplyKubernetesLink(ctx, l); err != nil {
		t.Fatal(err)
	}
	got := names(applier.resources)
	if !slices.Contains(got, "ConfigMap/fjord-k8s-1-api") || !slices.Contains(got, "Deployment/fjord-k8s-1-api") {
		t.Errorf("applied %v", got)
	}
	config := kubernetesLinkConfig(l)
	for _, want := range []string{"bind 10.0.0.250:6443\n  server control-plane 10.96.3.4:6443", "bind 10.0.0.250:8132\n  server control-plane 10.96.3.4:8132"} {
		if !strings.Contains(config, want) {
			t.Errorf("config lacks %q:\n%s", want, config)
		}
	}
	hash := func(l KubernetesLink) any {
		d := buildKubernetesLinkDeployment("fjord-vms", "tools", "haproxy", l, kubernetesLinkConfig(l))
		meta := d["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)
		return meta["annotations"].(map[string]any)["fjord-cloud.io/config-hash"]
	}
	moved := l
	moved.Endpoint = "10.96.3.5"
	if hash(l) == hash(moved) {
		t.Error("a new endpoint does not restart the pod")
	}
}
