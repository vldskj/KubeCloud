package kubevirt

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Everything that knows Kamaji is in this file, so that something else can run control planes later.

const (
	kubernetesAPIPort = 6443
	// kubernetesTunnelPort takes the connections workers open so that the API server reaches their pods.
	kubernetesTunnelPort = 8132

	kubernetesClusterIDLabel = "fjord-cloud.io/kubernetes-cluster-id"
)

var (
	tenantControlPlanes = schema.GroupVersionResource{Group: "kamaji.clastix.io", Version: "v1alpha1", Resource: "tenantcontrolplanes"}
	crds                = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	secrets             = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
)

// ErrNoKubeconfig is returned while a control plane has no kubeconfig yet.
var ErrNoKubeconfig = errors.New("the cluster has no kubeconfig yet")

// ControlPlanes runs the control planes of users' Kubernetes clusters, all in one namespace.
type ControlPlanes struct {
	client    dynamic.Interface
	namespace string
	// dial opens a user's cluster with its kubeconfig; see dialTenant.
	dial func(kubeconfig []byte) (dynamic.Interface, string, error)
}

func NewControlPlanes(namespace, kubeconfigPath string) (*ControlPlanes, error) {
	cfg, err := buildRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &ControlPlanes{client: client, namespace: namespace, dial: dialTenant}, nil
}

// Available says whether the cluster can run control planes. It asks every time, so installing Kamaji later needs
// no restart.
func (c *ControlPlanes) Available(ctx context.Context) (bool, error) {
	_, err := c.client.Resource(crds).Get(ctx, tenantControlPlanes.Resource+"."+tenantControlPlanes.Group, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (c *ControlPlanes) resources() dynamic.ResourceInterface {
	return c.client.Resource(tenantControlPlanes).Namespace(c.namespace)
}

// ErrControlPlaneRefused is in the error of Apply when a new or changed control plane was not taken.
var ErrControlPlaneRefused = errors.New("the control plane was not taken")

// Apply makes a control plane, or brings the version and the number of replicas of one that exists up to date.
// Nothing else of it can change. It reads first: while Kamaji is down every write is refused, also one that would
// find the object there, and clusters that need no change are fine then.
func (c *ControlPlanes) Apply(ctx context.Context, cp domain.KubernetesControlPlane) error {
	// Kamaji writes to the object too, so an update can meet a newer one.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := c.resources().Get(ctx, cp.ID, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			if _, err := c.resources().Create(ctx, &unstructured.Unstructured{Object: buildTenantControlPlane(c.namespace, cp)}, metav1.CreateOptions{}); err != nil {
				return fmt.Errorf("create control plane: %w: %w", ErrControlPlaneRefused, err)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("read control plane: %w", err)
		}
		if current.GetDeletionTimestamp() != nil {
			return fmt.Errorf("control plane %s is still being deleted", cp.ID)
		}
		version, _, _ := unstructured.NestedString(current.Object, "spec", "kubernetes", "version")
		replicas, _, _ := unstructured.NestedInt64(current.Object, "spec", "controlPlane", "deployment", "replicas")
		if version == cp.Version && replicas == int64(cp.Replicas) {
			return nil
		}
		// An update rather than a new object: Kamaji fills in fields that must stay as they are.
		if err := unstructured.SetNestedField(current.Object, cp.Version, "spec", "kubernetes", "version"); err != nil {
			return err
		}
		if err := unstructured.SetNestedField(current.Object, int64(cp.Replicas), "spec", "controlPlane", "deployment", "replicas"); err != nil {
			return err
		}
		if _, err := c.resources().Update(ctx, current, metav1.UpdateOptions{}); apierrors.IsConflict(err) {
			return fmt.Errorf("update control plane: %w", err)
		} else if err != nil {
			return fmt.Errorf("update control plane: %w: %w", ErrControlPlaneRefused, err)
		}
		return nil
	})
}

// State reads how a control plane is doing; nil when there is none.
func (c *ControlPlanes) State(ctx context.Context, id string) (*domain.KubernetesControlPlaneState, error) {
	object, err := c.resources().Get(ctx, id, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read control plane: %w", err)
	}
	state := tenantControlPlaneState(object)
	return &state, nil
}

// Delete asks for a control plane to go, with all data of its cluster. State returns nil once it has.
func (c *ControlPlanes) Delete(ctx context.Context, id string) error {
	if err := c.resources().Delete(ctx, id, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete control plane: %w", err)
	}
	return nil
}

// Kubeconfig reads the administrator's kubeconfig, which leads to the address in the VPC. It is a secret: it must
// not be logged or saved.
func (c *ControlPlanes) Kubeconfig(ctx context.Context, id string) ([]byte, error) {
	return c.kubeconfig(ctx, id, "admin.conf")
}

func (c *ControlPlanes) kubeconfig(ctx context.Context, id, key string) ([]byte, error) {
	secret, err := c.client.Resource(secrets).Namespace(c.namespace).Get(ctx, id+"-admin-kubeconfig", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, ErrNoKubeconfig
	}
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig: %w", err)
	}
	data, found, err := unstructured.NestedString(secret.Object, "data", key)
	if err != nil || !found || data == "" {
		return nil, ErrNoKubeconfig
	}
	config, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		// The error would hold a part of the value.
		return nil, errors.New("the kubeconfig cannot be decoded")
	}
	return config, nil
}

func buildTenantControlPlane(namespace string, cp domain.KubernetesControlPlane) map[string]any {
	resources := func(cpu, memory, limit string) map[string]any {
		return map[string]any{
			"requests": map[string]any{"cpu": cpu, "memory": memory},
			"limits":   map[string]any{"memory": limit},
		}
	}
	return map[string]any{
		"apiVersion": tenantControlPlanes.Group + "/" + tenantControlPlanes.Version,
		"kind":       "TenantControlPlane",
		"metadata": map[string]any{
			"name":      cp.ID,
			"namespace": namespace,
			"labels": map[string]any{
				"app.kubernetes.io/managed-by": "fjord",
				"app.kubernetes.io/component":  "kubernetes-control-plane",
				"fjord-cloud.io/project":       cp.ProjectID,
				kubernetesClusterIDLabel:       cp.ID,
			},
		},
		"spec": map[string]any{
			"controlPlane": map[string]any{
				"deployment": map[string]any{
					"replicas": int64(cp.Replicas),
					"resources": map[string]any{
						"apiServer":         resources("50m", "256Mi", "1Gi"),
						"controllerManager": resources("20m", "48Mi", "256Mi"),
						"scheduler":         resources("10m", "24Mi", "128Mi"),
					},
				},
				"service": map[string]any{"serviceType": "ClusterIP"},
			},
			"kubernetes": map[string]any{
				"version": cp.Version,
				"kubelet": map[string]any{"cgroupfs": "systemd"},
			},
			"networkProfile": map[string]any{
				"port": int64(kubernetesAPIPort),
				// Workers and kubeconfigs get this address, and it is in the API server's certificate.
				"advertiseAddress": cp.PrivateIP,
				"podCidrs":         []any{domain.KubernetesPodCIDR},
				"serviceCidrs":     []any{domain.KubernetesServiceCIDR},
			},
			"addons": map[string]any{
				"coreDNS":   map[string]any{},
				"kubeProxy": map[string]any{},
				"konnectivity": map[string]any{
					"server": map[string]any{
						"port":      int64(kubernetesTunnelPort),
						"resources": resources("10m", "16Mi", "128Mi"),
					},
				},
			},
		},
	}
}

func tenantControlPlaneState(object *unstructured.Unstructured) domain.KubernetesControlPlaneState {
	state := domain.KubernetesControlPlaneState{Terminating: object.GetDeletionTimestamp() != nil}
	state.Version, _, _ = unstructured.NestedString(object.Object, "status", "kubernetesResources", "version", "version")
	status, _, _ := unstructured.NestedString(object.Object, "status", "kubernetesResources", "version", "status")
	switch status {
	case "Ready", "Upgrading", "WriteLimited":
		state.Ready = true
	case "Unknown":
		// Kamaji says this while pods are replaced for any reason but a new version, such as a renewed
		// certificate. The API still answers if one of them is ready.
		ready, _, _ := unstructured.NestedInt64(object.Object, "status", "kubernetesResources", "deployment", "readyReplicas")
		state.Ready = ready > 0
	}
	endpoint, _, _ := unstructured.NestedString(object.Object, "status", "controlPlaneEndpoint")
	if host, _, err := net.SplitHostPort(endpoint); err == nil {
		state.Endpoint = host
	}
	if state.Ready {
		return state
	}
	conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")
	for _, c := range conditions {
		if condition, ok := c.(map[string]any); ok && condition["type"] == "Ready" {
			state.Message, _ = condition["message"].(string)
		}
	}
	return state
}
