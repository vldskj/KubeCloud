package kubevirt

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// What is done inside a user's cluster. Its users are administrators there: they can refuse or change any of it, so
// every answer is only as good as they are, and nothing here waits for long.

//go:embed manifests/kube-flannel.yml
var flannelManifest string

const (
	tenantTimeout = 10 * time.Second
	// tenantAnswerLimit is the most that is read of an answer. In memory it grows about twentyfold.
	tenantAnswerLimit = 4 << 20
	// Pods are read in pages that stay below tenantAnswerLimit; together they are more than a node may run.
	tenantPodPage  = 50
	tenantPodPages = 20
	// joinTokenWorkerLabel says for which worker a join token is.
	joinTokenWorkerLabel = "fjord-cloud.io/worker-id"
	kubeSystem           = "kube-system"
)

var (
	nodes = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	pods  = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	// flannelResources are the kinds in its manifest.
	flannelResources = map[string]schema.GroupVersionResource{
		"Namespace":          {Version: "v1", Resource: "namespaces"},
		"ServiceAccount":     {Version: "v1", Resource: "serviceaccounts"},
		"ConfigMap":          {Version: "v1", Resource: "configmaps"},
		"ClusterRole":        {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
		"ClusterRoleBinding": {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"},
		"DaemonSet":          {Group: "apps", Version: "v1", Resource: "daemonsets"},
	}
)

// tenantTransport takes only what a well-behaved cluster sends: no redirects, which would get the credentials too,
// and no endless answers.
type tenantTransport struct{ next http.RoundTripper }

func (t tenantTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		response.Body.Close()
		return nil, errors.New("the cluster answers with a redirect")
	}
	response.Body = &limitedBody{ReadCloser: response.Body, left: tenantAnswerLimit}
	return response, nil
}

type limitedBody struct {
	io.ReadCloser
	left int
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, errors.New("the cluster's answer is too long")
	}
	n, err := b.ReadCloser.Read(p[:min(len(p), b.left)])
	b.left -= n
	return n, err
}

// dialTenant opens a user's cluster as its administrator, and returns the hash of its CA for new workers.
func dialTenant(kubeconfig []byte) (dynamic.Interface, string, error) {
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, "", errors.New("the kubeconfig cannot be read") // the error could hold a part of it
	}
	block, _ := pem.Decode(cfg.CAData)
	if block == nil {
		return nil, "", errors.New("the kubeconfig has no ca")
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, "", fmt.Errorf("read the ca: %w", err)
	}
	cfg.Timeout = tenantTimeout
	cfg.QPS, cfg.Burst = 50, 100
	cfg.WarningHandler = rest.NoWarnings{} // the users write them, and they would go to our log
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper { return tenantTransport{next} })
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, "", errors.New("the kubeconfig cannot be used")
	}
	hash := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
	return client, "sha256:" + hex.EncodeToString(hash[:]), nil
}

func (c *ControlPlanes) tenant(ctx context.Context, id string) (dynamic.Interface, string, error) {
	// This one leads to the control plane's address in the cluster network.
	kubeconfig, err := c.kubeconfig(ctx, id, "admin.svc")
	if err != nil {
		return nil, "", err
	}
	return c.dial(kubeconfig)
}

// InstallNetwork makes the pod network in a user's cluster. What is there stays as it is: users may change it.
func (c *ControlPlanes) InstallNetwork(ctx context.Context, id string) error {
	client, _, err := c.tenant(ctx, id)
	if err != nil {
		return err
	}
	manifest := strings.ReplaceAll(flannelManifest, `"Network": "10.244.0.0/16"`, `"Network": "`+domain.KubernetesPodCIDR+`"`)
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewBufferString(manifest), 4096)
	for {
		object := &unstructured.Unstructured{}
		if err := decoder.Decode(&object.Object); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("read the pod network's manifest: %w", err)
		}
		if len(object.Object) == 0 {
			continue
		}
		gvr, known := flannelResources[object.GetKind()]
		if !known {
			return fmt.Errorf("the pod network's manifest has a %s", object.GetKind())
		}
		var resource dynamic.ResourceInterface = client.Resource(gvr)
		if object.GetNamespace() != "" {
			resource = client.Resource(gvr).Namespace(object.GetNamespace())
		}
		if _, err := resource.Create(ctx, object, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("make %s %s: %w", object.GetKind(), object.GetName(), err)
		}
	}
}

// Nodes says for those of names that are nodes of a user's cluster whether they are ready.
func (c *ControlPlanes) Nodes(ctx context.Context, id string, names []string) (map[string]bool, error) {
	client, _, err := c.tenant(ctx, id)
	if err != nil {
		return nil, err
	}
	found := make(map[string]bool, len(names))
	for _, name := range names {
		node, err := client.Resource(nodes).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read node %s: %w", name, err)
		}
		found[name] = false
		conditions, _, _ := unstructured.NestedSlice(node.Object, "status", "conditions")
		for _, item := range conditions {
			if condition, ok := item.(map[string]any); ok && condition["type"] == "Ready" {
				found[name] = condition["status"] == "True"
			}
		}
	}
	return found, nil
}

func randomText(length int) (string, error) {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, length)
	for i := range out {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			return "", err
		}
		out[i] = letters[n.Int64()]
	}
	return string(out), nil
}

// NewJoinToken makes a token with which one worker can join a user's cluster, in place of earlier ones of that
// worker, and returns it with the hash of the cluster's CA. The token is a secret.
func (c *ControlPlanes) NewJoinToken(ctx context.Context, id, worker string) (token, caHash string, err error) {
	client, caHash, err := c.tenant(ctx, id)
	if err != nil {
		return "", "", err
	}
	if err := deleteJoinTokens(ctx, client, worker); err != nil {
		return "", "", err
	}
	tokenID, err := randomText(6)
	if err != nil {
		return "", "", err
	}
	secret, err := randomText(16)
	if err != nil {
		return "", "", err
	}
	_, err = client.Resource(secrets).Namespace(kubeSystem).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      "bootstrap-token-" + tokenID,
			"namespace": kubeSystem,
			"labels":    map[string]any{joinTokenWorkerLabel: worker},
		},
		"type": "bootstrap.kubernetes.io/token",
		"stringData": map[string]any{
			"token-id":                       tokenID,
			"token-secret":                   secret,
			"expiration":                     time.Now().Add(domain.KubernetesJoinTimeout).UTC().Format(time.RFC3339),
			"usage-bootstrap-authentication": "true",
			"usage-bootstrap-signing":        "true",
			"auth-extra-groups":              "system:bootstrappers:kubeadm:default-node-token",
		},
	}}, metav1.CreateOptions{})
	if err != nil {
		return "", "", fmt.Errorf("make a join token for %s: %w", worker, err)
	}
	return tokenID + "." + secret, caHash, nil
}

// DeleteJoinTokens takes back the tokens of a worker that has joined or goes.
func (c *ControlPlanes) DeleteJoinTokens(ctx context.Context, id, worker string) error {
	client, _, err := c.tenant(ctx, id)
	if err != nil {
		return err
	}
	return deleteJoinTokens(ctx, client, worker)
}

func deleteJoinTokens(ctx context.Context, client dynamic.Interface, worker string) error {
	// In one request, as the users can add as many of these as they like.
	err := client.Resource(secrets).Namespace(kubeSystem).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: joinTokenWorkerLabel + "=" + worker})
	if err != nil {
		return fmt.Errorf("delete join tokens of %s: %w", worker, err)
	}
	return nil
}

// Drain keeps new pods off a node and asks those there to leave. It returns how many are still there; those of
// DaemonSets do not count. It does not wait, so it is to be repeated.
func (c *ControlPlanes) Drain(ctx context.Context, id, node string) (int, error) {
	client, _, err := c.tenant(ctx, id)
	if err != nil {
		return 0, err
	}
	if _, err := client.Resource(nodes).Patch(ctx, node, types.MergePatchType, []byte(`{"spec":{"unschedulable":true}}`), metav1.PatchOptions{}); apierrors.IsNotFound(err) {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("close node %s: %w", node, err)
	}
	// Finished pods stay in the list for long and can be many.
	options := metav1.ListOptions{FieldSelector: "spec.nodeName=" + node + ",status.phase!=Succeeded,status.phase!=Failed", Limit: tenantPodPage}
	var found []unstructured.Unstructured
	for page := 0; ; page++ {
		if page == tenantPodPages {
			return 0, fmt.Errorf("too many pods on %s", node)
		}
		list, err := client.Resource(pods).List(ctx, options)
		if err != nil {
			return 0, fmt.Errorf("list pods on %s: %w", node, err)
		}
		for _, pod := range list.Items {
			// Only this much of a pod is needed, and a page of them can be megabytes.
			if leavesNode(pod) {
				short := unstructured.Unstructured{Object: map[string]any{}}
				short.SetNamespace(pod.GetNamespace())
				short.SetName(pod.GetName())
				short.SetDeletionTimestamp(pod.GetDeletionTimestamp())
				found = append(found, short)
			}
		}
		if options.Continue = list.GetContinue(); options.Continue == "" {
			break
		}
	}
	var errs []error
	for _, pod := range found {
		if pod.GetDeletionTimestamp() != nil {
			continue
		}
		_, err := client.Resource(pods).Namespace(pod.GetNamespace()).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "policy/v1",
			"kind":       "Eviction",
			"metadata":   map[string]any{"name": pod.GetName(), "namespace": pod.GetNamespace()},
		}}, metav1.CreateOptions{}, "eviction")
		// Too many requests: a disruption budget holds it for now.
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsTooManyRequests(err) {
			errs = append(errs, fmt.Errorf("evict a pod from %s: %w", node, err))
		}
	}
	return len(found), errors.Join(errs...)
}

// leavesNode says whether a pod has to go before its node does.
func leavesNode(pod unstructured.Unstructured) bool {
	if phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase"); phase == "Succeeded" || phase == "Failed" {
		return false
	}
	if _, static := pod.GetAnnotations()["kubernetes.io/config.mirror"]; static {
		return false
	}
	owner := metav1.GetControllerOfNoCopy(&pod)
	return owner == nil || owner.Kind != "DaemonSet"
}

// DeleteNode forgets a node of a user's cluster.
func (c *ControlPlanes) DeleteNode(ctx context.Context, id, node string) error {
	client, _, err := c.tenant(ctx, id)
	if err != nil {
		return err
	}
	if err := client.Resource(nodes).Delete(ctx, node, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete node %s: %w", node, err)
	}
	return nil
}
