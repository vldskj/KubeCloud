package kubevirt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
)

type DynamicApplier struct {
	client dynamic.Interface
	// rest calls KubeVirt subresources; it normalizes the API server host the way client-go does.
	rest rest.Interface
}

func NewDynamicApplier(kubeconfigPath string) (*DynamicApplier, error) {
	cfg, err := buildRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	return newDynamicApplierForConfig(cfg)
}

func newDynamicApplierForConfig(cfg *rest.Config) (*DynamicApplier, error) {
	// client-go allows 5 requests a second by default. Writing every security group when the API starts takes
	// three each, so a few hundred groups would not finish in time.
	cfg = rest.CopyConfig(cfg)
	cfg.QPS, cfg.Burst = 50, 100
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &DynamicApplier{client: client, rest: clientset.CoreV1().RESTClient()}, nil
}

func (a *DynamicApplier) Apply(ctx context.Context, resource map[string]any) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	gvr, namespaced, err := resourceMapping(resource)
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{Object: resource}
	name := obj.GetName()
	if name == "" {
		return fmt.Errorf("resource %s requires metadata.name", gvr.Resource)
	}
	var resourceClient dynamic.ResourceInterface = a.client.Resource(gvr)
	if namespaced {
		namespace := obj.GetNamespace()
		if namespace == "" {
			return fmt.Errorf("resource %s requires metadata.namespace", gvr.Resource)
		}
		resourceClient = a.client.Resource(gvr).Namespace(namespace)
	}
	created, err := resourceClient.Create(ctx, obj, v1.CreateOptions{})
	if err == nil {
		obj.SetResourceVersion(created.GetResourceVersion())
		obj.SetUID(created.GetUID())
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	// A controller can change the object between the read and the update (a new Deployment's status, say), so
	// retry on a conflict with the latest version.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := resourceClient.Get(ctx, name, v1.GetOptions{})
		if err != nil {
			return err
		}
		// One being deleted takes the update and then goes, and its pods with it.
		if gvr == deployments && current.GetDeletionTimestamp() != nil {
			return fmt.Errorf("%s %s is still being deleted", gvr.Resource, name)
		}
		obj.SetResourceVersion(current.GetResourceVersion())
		obj.SetUID(current.GetUID())
		_, err = resourceClient.Update(ctx, obj, v1.UpdateOptions{})
		return err
	})
}

// errLeftover is in the error of Ensure when an object of the same name is in the way.
var errLeftover = errors.New("left from earlier")

func (a *DynamicApplier) Ensure(ctx context.Context, resource map[string]any) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	gvr, namespaced, err := resourceMapping(resource)
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{Object: resource}
	var resourceClient dynamic.ResourceInterface = a.client.Resource(gvr)
	if namespaced {
		resourceClient = a.client.Resource(gvr).Namespace(obj.GetNamespace())
	}
	_, err = resourceClient.Create(ctx, obj, v1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	current, err := resourceClient.Get(ctx, obj.GetName(), v1.GetOptions{})
	if err != nil {
		return err
	}
	if current.GetDeletionTimestamp() != nil {
		return fmt.Errorf("%s %s is still being deleted: %w", gvr.Resource, obj.GetName(), errLeftover)
	}
	// An EIP or rule left from an earlier attachment has the same name but leads elsewhere.
	if gvr == ovnIptablesEIPs || gvr == ovnIptablesFIPRules {
		spec, _, _ := unstructured.NestedMap(current.Object, "spec")
		wanted, _ := resource["spec"].(map[string]any)
		for key, value := range wanted {
			if spec[key] != value {
				return fmt.Errorf("%s %s exists with %s %v, not %v: %w", gvr.Resource, obj.GetName(), key, spec[key], value, errLeftover)
			}
		}
	}
	return nil
}

const (
	deletePollInterval = 500 * time.Millisecond
	// deleteNudgeInterval is how often DeleteAndWait touches an object that will not go.
	deleteNudgeInterval = 5 * time.Second
)

func (a *DynamicApplier) DeleteAndWait(ctx context.Context, resource map[string]any, settle time.Duration) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	gvr, namespaced, err := resourceMapping(resource)
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{Object: resource}
	name := obj.GetName()
	var resourceClient dynamic.ResourceInterface = a.client.Resource(gvr)
	if namespaced {
		resourceClient = a.client.Resource(gvr).Namespace(obj.GetNamespace())
	}
	pause := func() error {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for %s %s to be deleted: %w", gvr.Resource, name, ctx.Err())
		case <-time.After(deletePollInterval):
			return nil
		}
	}
	for start := time.Now(); time.Since(start) < settle; {
		current, err := resourceClient.Get(ctx, name, v1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(current.GetFinalizers()) > 0 || current.GetDeletionTimestamp() != nil {
			break
		}
		if err := pause(); err != nil {
			return err
		}
	}
	options := v1.DeleteOptions{}
	if gvr == deployments {
		// By default a Deployment goes at once and its pods later.
		foreground := v1.DeletePropagationForeground
		options.PropagationPolicy = &foreground
	}
	if err := resourceClient.Delete(ctx, name, options); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	nudged := time.Now()
	for {
		_, err := resourceClient.Get(ctx, name, v1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		// A kube-ovn controller that was down when the object was deleted takes it for a finished one when it
		// starts, and cleans it up only on its next change.
		if time.Since(nudged) >= deleteNudgeInterval {
			nudged = time.Now()
			patch := fmt.Sprintf(`{"metadata":{"annotations":{"fjord-cloud.io/delete-retry":"%d"}}}`, nudged.UnixNano())
			if _, err := resourceClient.Patch(ctx, name, types.MergePatchType, []byte(patch), v1.PatchOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		if err := pause(); err != nil {
			return err
		}
	}
}

func (a *DynamicApplier) WaitSubnetUnused(ctx context.Context, name string) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	for {
		list, err := a.client.Resource(ovnIPs).List(ctx, v1.ListOptions{})
		if err != nil {
			return err
		}
		var left []string
		for i := range list.Items {
			if subnet, _, _ := unstructured.NestedString(list.Items[i].Object, "spec", "subnet"); subnet == name {
				left = append(left, list.Items[i].GetName())
			}
		}
		if len(left) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("addresses still in use: %s: %w", strings.Join(left, ", "), ctx.Err())
		case <-time.After(deletePollInterval):
		}
	}
}

func (a *DynamicApplier) ListFloatingIPs(ctx context.Context) ([]string, error) {
	if a == nil || a.client == nil {
		return nil, fmt.Errorf("dynamic client is not configured")
	}
	var names []string
	seen := map[string]bool{}
	for _, gvr := range []schema.GroupVersionResource{ovnIptablesEIPs, ovnIptablesFIPRules} {
		list, err := a.client.Resource(gvr).List(ctx, v1.ListOptions{})
		if err != nil {
			return nil, err
		}
		for i := range list.Items {
			// By name, not label: kube-ovn writes its own labels on these.
			if name := list.Items[i].GetName(); strings.HasPrefix(name, floatingIPPrefix) && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names, nil
}

func (a *DynamicApplier) Delete(ctx context.Context, resource map[string]any) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	gvr, namespaced, err := resourceMapping(resource)
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{Object: resource}
	name := obj.GetName()
	if name == "" {
		return fmt.Errorf("resource %s requires metadata.name", gvr.Resource)
	}
	var resourceClient dynamic.ResourceInterface = a.client.Resource(gvr)
	if namespaced {
		namespace := obj.GetNamespace()
		if namespace == "" {
			return fmt.Errorf("resource %s requires metadata.namespace", gvr.Resource)
		}
		resourceClient = a.client.Resource(gvr).Namespace(namespace)
	}
	err = resourceClient.Delete(ctx, name, v1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (a *DynamicApplier) Patch(ctx context.Context, resource map[string]any) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	gvr, namespaced, err := resourceMapping(resource)
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{Object: resource}
	name := obj.GetName()
	if name == "" {
		return fmt.Errorf("resource %s requires metadata.name", gvr.Resource)
	}
	var resourceClient dynamic.ResourceInterface = a.client.Resource(gvr)
	if namespaced {
		namespace := obj.GetNamespace()
		if namespace == "" {
			return fmt.Errorf("resource %s requires metadata.namespace", gvr.Resource)
		}
		resourceClient = a.client.Resource(gvr).Namespace(namespace)
	}
	patch, err := json.Marshal(resource)
	if err != nil {
		return err
	}
	_, err = resourceClient.Patch(ctx, name, types.MergePatchType, patch, v1.PatchOptions{})
	return err
}

func (a *DynamicApplier) PatchVPCRoutes(ctx context.Context, patch map[string]any) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	name := (&unstructured.Unstructured{Object: patch}).GetName()
	spec, _ := patch["spec"].(map[string]any)
	routes, _ := spec["policyRoutes"].([]any)
	client := a.client.Resource(ovnVPCs)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vpc, err := client.Get(ctx, name, v1.GetOptions{})
		if err != nil {
			return err
		}
		existing, _, err := unstructured.NestedSlice(vpc.Object, "spec", "policyRoutes")
		if err != nil {
			return err
		}
		all := slices.Clone(routes)
		for _, route := range existing {
			r, _ := route.(map[string]any)
			if priority, ok := r["priority"].(int64); ok && !slices.Contains(policyRoutePriorities, priority) {
				all = append(all, route)
			}
		}
		// The version makes this fail, and start over, when someone else wrote the Vpc in between. No routes
		// gives a null, which removes the field.
		raw, err := json.Marshal(map[string]any{
			"metadata": map[string]any{"resourceVersion": vpc.GetResourceVersion()},
			"spec":     map[string]any{"policyRoutes": all},
		})
		if err != nil {
			return err
		}
		_, err = client.Patch(ctx, name, types.MergePatchType, raw, v1.PatchOptions{})
		return err
	})
}

func (a *DynamicApplier) ReserveSubnetIPs(ctx context.Context, name string, ips []string) error {
	return a.editExcludedIPs(ctx, name, func(reserved []string) []string {
		for _, ip := range ips {
			if !slices.Contains(reserved, ip) {
				reserved = append(reserved, ip)
			}
		}
		return reserved
	})
}

func (a *DynamicApplier) ReleaseSubnetIP(ctx context.Context, name string, ip string) error {
	return a.editExcludedIPs(ctx, name, func(reserved []string) []string {
		return slices.DeleteFunc(reserved, func(r string) bool { return r == ip })
	})
}

func (a *DynamicApplier) SubnetIPState(ctx context.Context, name string, ip string) (available, used bool, err error) {
	if a == nil || a.client == nil {
		return false, false, fmt.Errorf("dynamic client is not configured")
	}
	subnet, err := a.client.Resource(ovnSubnets).Get(ctx, name, v1.GetOptions{})
	if err != nil {
		return false, false, err
	}
	return inIPRanges(statusField(subnet, "v4availableIPrange"), ip), inIPRanges(statusField(subnet, "v4usingIPrange"), ip), nil
}

// editExcludedIPs changes the addresses kube-ovn does not hand out in a Subnet, starting over when someone else
// writes the Subnet in between. edit only adds or only removes.
func (a *DynamicApplier) editExcludedIPs(ctx context.Context, name string, edit func([]string) []string) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	client := a.client.Resource(ovnSubnets)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		subnet, err := client.Get(ctx, name, v1.GetOptions{})
		if err != nil {
			return err
		}
		reserved, _, err := unstructured.NestedStringSlice(subnet.Object, "spec", "excludeIps")
		if err != nil {
			return err
		}
		before := len(reserved)
		if reserved = edit(reserved); len(reserved) == before {
			return nil
		}
		if err := unstructured.SetNestedStringSlice(subnet.Object, reserved, "spec", "excludeIps"); err != nil {
			return err
		}
		_, err = client.Update(ctx, subnet, v1.UpdateOptions{})
		return err
	})
}

func (a *DynamicApplier) PatchPods(ctx context.Context, namespace string, selector string, patch map[string]any) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	pods := a.client.Resource(corePods).Namespace(namespace)
	list, err := pods.List(ctx, v1.ListOptions{LabelSelector: selector})
	if err != nil {
		return err
	}
	for i := range list.Items {
		if phase := statusField(&list.Items[i], "phase"); phase == "Succeeded" || phase == "Failed" {
			continue
		}
		if _, err := pods.Patch(ctx, list.Items[i].GetName(), types.MergePatchType, raw, v1.PatchOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (a *DynamicApplier) ListSecurityGroups(ctx context.Context) ([]string, error) {
	if a == nil || a.client == nil {
		return nil, fmt.Errorf("dynamic client is not configured")
	}
	list, err := a.client.Resource(ovnSecurityGroups).List(ctx, v1.ListOptions{LabelSelector: securityGroupSelector})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].GetName())
	}
	return names, nil
}

func (a *DynamicApplier) SetVirtualMachineRunStrategy(ctx context.Context, namespace string, name string, runStrategy string) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	patch := []byte(fmt.Sprintf(`{"spec":{"runStrategy":%q}}`, runStrategy))
	_, err := a.client.Resource(schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}).
		Namespace(namespace).
		Patch(ctx, name, types.MergePatchType, patch, v1.PatchOptions{})
	return err
}

func (a *DynamicApplier) MutateVirtualMachine(ctx context.Context, namespace string, name string, mutate func(vm map[string]any) bool) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("dynamic client is not configured")
	}
	client := a.client.Resource(schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}).Namespace(namespace)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		vm, err := client.Get(ctx, name, v1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%s/%s: %w", namespace, name, ErrVirtualMachineNotFound)
		}
		if err != nil {
			return err
		}
		if !mutate(vm.Object) {
			return nil
		}
		_, err = client.Update(ctx, vm, v1.UpdateOptions{})
		return err
	})
}

// ErrVirtualMachineNotRunning is returned when KubeVirt refuses a restart because the VM is not running.
var ErrVirtualMachineNotRunning = errors.New("virtual machine is not running")

// RestartVirtualMachine calls PUT .../virtualmachines/{name}/restart on KubeVirt's subresource API, which
// the dynamic client cannot reach.
func (a *DynamicApplier) RestartVirtualMachine(ctx context.Context, namespace string, name string) error {
	if a == nil || a.rest == nil {
		return fmt.Errorf("kubernetes client is not configured")
	}
	err := a.rest.Put().
		AbsPath("/apis/subresources.kubevirt.io/v1/namespaces", namespace, "virtualmachines", name, "restart").
		SetHeader("Content-Type", "application/json").
		Body([]byte("{}")).
		Do(ctx).
		Error()
	if apierrors.IsConflict(err) {
		return fmt.Errorf("restart %s/%s: %w", namespace, name, ErrVirtualMachineNotRunning)
	}
	return err
}

// StopVirtualMachineNow calls PUT .../virtualmachines/{name}/stop with no grace period. KubeVirt sets the
// instance's terminationGracePeriodSeconds to 0, and virt-handler, which reads it again while the guest shuts down,
// then ends the domain without waiting for the guest.
func (a *DynamicApplier) StopVirtualMachineNow(ctx context.Context, namespace string, name string) error {
	if a == nil || a.rest == nil {
		return fmt.Errorf("kubernetes client is not configured")
	}
	err := a.rest.Put().
		AbsPath("/apis/subresources.kubevirt.io/v1/namespaces", namespace, "virtualmachines", name, "stop").
		SetHeader("Content-Type", "application/json").
		Body([]byte(`{"gracePeriod":0}`)).
		Do(ctx).
		Error()
	if apierrors.IsConflict(err) {
		return fmt.Errorf("stop %s/%s now: %w", namespace, name, ErrVirtualMachineNotRunning)
	}
	return err
}

func buildRESTConfig(kubeconfigPath string) (*rest.Config, error) {
	if kubeconfigPath != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	}
	cfg, err := rest.InClusterConfig()
	if err == nil {
		return cfg, nil
	}
	return clientcmd.BuildConfigFromFlags("", clientcmd.RecommendedHomeFile)
}

func resourceMapping(resource map[string]any) (schema.GroupVersionResource, bool, error) {
	apiVersion, _ := resource["apiVersion"].(string)
	kind, _ := resource["kind"].(string)
	switch {
	case apiVersion == "cdi.kubevirt.io/v1beta1" && kind == "DataVolume":
		return schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}, true, nil
	case apiVersion == "snapshot.storage.k8s.io/v1" && kind == "VolumeSnapshot":
		return schema.GroupVersionResource{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"}, true, nil
	case apiVersion == "v1" && kind == "PersistentVolumeClaim":
		return schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}, true, nil
	case apiVersion == "v1" && kind == "Secret":
		return schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, true, nil
	case apiVersion == "v1" && kind == "ConfigMap":
		return schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, true, nil
	case apiVersion == "kubevirt.io/v1" && kind == "VirtualMachine":
		return schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}, true, nil
	case apiVersion == "kubevirt.io/v1" && kind == "VirtualMachineInstance":
		return vmInstances, true, nil
	case apiVersion == "kubeovn.io/v1" && kind == "SecurityGroup":
		return ovnSecurityGroups, false, nil
	case apiVersion == "kubeovn.io/v1" && kind == "Vpc":
		return schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "vpcs"}, false, nil
	case apiVersion == "kubeovn.io/v1" && kind == "Subnet":
		return ovnSubnets, false, nil
	case apiVersion == "k8s.cni.cncf.io/v1" && kind == "NetworkAttachmentDefinition":
		return schema.GroupVersionResource{Group: "k8s.cni.cncf.io", Version: "v1", Resource: "network-attachment-definitions"}, true, nil
	case apiVersion == "kubeovn.io/v1" && kind == "VpcNatGateway":
		return schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "vpc-nat-gateways"}, false, nil
	case apiVersion == "kubeovn.io/v1" && kind == "IptablesEIP":
		return ovnIptablesEIPs, false, nil
	case apiVersion == "kubeovn.io/v1" && kind == "IptablesFIPRule":
		return ovnIptablesFIPRules, false, nil
	case apiVersion == "apps/v1" && kind == "Deployment":
		return schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, true, nil
	case apiVersion == "kubeovn.io/v1" && kind == "IptablesSnatRule":
		return schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "iptables-snat-rules"}, false, nil
	default:
		return schema.GroupVersionResource{}, false, fmt.Errorf("unsupported resource %s %s", apiVersion, kind)
	}
}
