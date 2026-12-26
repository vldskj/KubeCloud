package kubevirt

import (
	"context"
	"errors"
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestProjectLeftovers(t *testing.T) {
	object := func(apiVersion, kind, namespace, name, project string, change func(*unstructured.Unstructured)) runtime.Object {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name}}}
		u.SetNamespace(namespace)
		u.SetLabels(map[string]string{"fjord-cloud.io/project": project})
		if change != nil {
			change(u)
		}
		return u
	}
	const cdi = "cdi.kubevirt.io/v1beta1"
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}: "VirtualMachineList",
		dataVolumeGVR: "DataVolumeList", pvcGVR: "PersistentVolumeClaimList", volumeSnapshotGVR: "VolumeSnapshotList",
		deployments: "DeploymentList", ovnVPCs: "VpcList", ovnSubnets: "SubnetList", tenantControlPlanes: "TenantControlPlaneList",
	},
		object("kubevirt.io/v1", "VirtualMachine", "vms", "web-v", "web", nil),
		object("kubevirt.io/v1", "VirtualMachine", "vms", "data-v", "data", nil),
		object(cdi, "DataVolume", "vms", "web-d", "web", nil),
		object(cdi, "DataVolume", "vms", "web-going", "web", func(u *unstructured.Unstructured) { now := metav1.Now(); u.SetDeletionTimestamp(&now) }),
		object("v1", "PersistentVolumeClaim", "vms", "web-d", "web", func(u *unstructured.Unstructured) {
			u.SetOwnerReferences([]metav1.OwnerReference{{Kind: "DataVolume", Name: "web-d"}})
		}),
		object("v1", "PersistentVolumeClaim", "vms", "web-alone", "web", nil),
		object("kamaji.clastix.io/v1alpha1", "TenantControlPlane", "k8s", "k8s-1", "web", nil),
		object("kubeovn.io/v1", "Vpc", "", "fjord-vpc-web-n", "web", nil),
		object("kubeovn.io/v1", "Subnet", "", "fjord-subnet-web-n-a", "web", nil),
	)
	client.PrependReactor("list", "volumesnapshots", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "volumesnapshots"}, "")
	})
	r := NewStatusReader("vms", "", client)
	got, err := r.ProjectLeftovers(context.Background(), "k8s", "web")
	want := []string{"VirtualMachine web-v", "DataVolume web-d", "PersistentVolumeClaim web-alone", "TenantControlPlane k8s-1", "Vpc fjord-vpc-web-n", "Subnet fjord-subnet-web-n-a"}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("%v %v, want %v", got, err, want)
	}
	if got, err := r.ProjectLeftovers(context.Background(), "k8s", "empty"); err != nil || len(got) != 0 {
		t.Errorf("another project: %v %v", got, err)
	}
	client.PrependReactor("list", "vpcs", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no answer") })
	if _, err := r.ProjectLeftovers(context.Background(), "k8s", "web"); err == nil {
		t.Error("a cluster that does not answer counts as empty")
	}
	if _, err := (*StatusReader)(nil).ProjectLeftovers(context.Background(), "k8s", "web"); err == nil {
		t.Error("no client counts as empty")
	}
}
