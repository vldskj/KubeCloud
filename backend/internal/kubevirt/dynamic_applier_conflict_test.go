package kubevirt

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// A controller updating the object between Apply's read and its update must not fail the apply.
func TestApplyRetriesUpdateOnConflict(t *testing.T) {
	existing := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "gw", "namespace": "fjord-vms"},
	}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{{Group: "apps", Version: "v1", Resource: "deployments"}: "DeploymentList"}, existing)
	conflicts := 1
	updates := 0
	client.PrependReactor("update", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		updates++
		if conflicts > 0 {
			conflicts--
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "gw", nil)
		}
		return false, nil, nil
	})
	applier := &DynamicApplier{client: client}

	err := applier.Apply(context.Background(), map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "gw", "namespace": "fjord-vms"},
		"spec":     map[string]any{"replicas": int64(1)},
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if updates != 2 {
		t.Fatalf("updates = %d, want 2", updates)
	}
}

// What belongs to a new object is made with its UID.
func TestApplyTellsTheUIDOfANewObject(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	client.PrependReactor("create", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		created := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		created.SetUID("new-uid")
		return true, created, nil
	})
	secret := map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": "s", "namespace": "fjord-vms"}}
	if err := (&DynamicApplier{client: client}).Apply(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	if uid := secret["metadata"].(map[string]any)["uid"]; uid != "new-uid" {
		t.Errorf("uid %v", uid)
	}
}
