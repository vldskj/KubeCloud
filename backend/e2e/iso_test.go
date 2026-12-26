//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	gvrPVC      = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	gvrKubeVirt = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "kubevirts"}
)

// alpineISO is a small public Linux install ISO (66,060,288 bytes); commercial OS ISOs are never used in tests.
const alpineISO = "https://dl-cdn.alpinelinux.org/alpine/v3.21/releases/x86_64/alpine-virt-3.21.3-x86_64.iso"

// claimsNamed names the claims in the VM namespace whose name starts with prefix.
func (e *env) claimsNamed(t *testing.T, prefix string) []string {
	t.Helper()
	list, err := e.kube.Resource(gvrPVC).Namespace(vmNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list claims: %v", err)
	}
	var names []string
	for _, item := range list.Items {
		if strings.HasPrefix(item.GetName(), prefix) {
			names = append(names, item.GetName())
		}
	}
	return names
}

// TestISOInstallWithUEFIState installs from the Alpine ISO as a Windows VM, so it boots with UEFI, Secure Boot
// and a TPM: KubeVirt keeps their state in a volume of the VM. Deleting the VM takes that volume and the CD-ROMs
// with it. It needs KubeVirt's vmStateStorageClass. Windows itself is not installed here (not verified).
func TestISOInstallWithUEFIState(t *testing.T) {
	e := newEnv(t)
	const project = "platform"
	suffix := fmt.Sprintf("%d", time.Now().Unix()%100000)

	kv, err := e.get(t, gvrKubeVirt, "kubevirt", "kubevirt")
	if err != nil {
		t.Fatalf("read KubeVirt: %v", err)
	}
	if class, _, _ := unstructured.NestedString(kv.Object, "spec", "configuration", "vmStateStorageClass"); class == "" {
		t.Fatal("KubeVirt has no vmStateStorageClass; set it with KUBEVIRT_VM_STATE_STORAGE_CLASS=kvirt ./scripts/install-kubevirt.sh")
	}

	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/images", map[string]string{
		"name": "e2e-alpine-" + suffix, "osType": "linux", "sourceUrl": alpineISO, "format": "iso",
	}, http.StatusCreated, &created)
	isoID := created.Data.ID
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+project+"/images/"+isoID) })
	eventually(t, 10*time.Minute, "the ISO to be imported", func() (bool, string) {
		var resp struct {
			Data []struct {
				ID, Status, CacheStatus, StatusMessage string
			} `json:"data"`
		}
		e.mustCall(t, http.MethodGet, "/projects/"+project+"/images", nil, http.StatusOK, &resp)
		for _, img := range resp.Data {
			if img.ID == isoID {
				if img.Status == "Failed" {
					t.Fatalf("ISO import failed: %s", img.StatusMessage)
				}
				return img.Status == "Ready" && img.CacheStatus == "Ready", img.Status + "/" + img.CacheStatus
			}
		}
		return false, "image not listed"
	})

	var vm struct {
		Data struct {
			ID                 string `json:"id"`
			Firmware           string `json:"firmware"`
			InstallISOAttached bool   `json:"installIsoAttached"`
		} `json:"data"`
	}
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": "uefi-" + suffix, "machineTypeId": "small", "boot": map[string]string{"iso": isoID, "osType": "windows"},
	}, http.StatusCreated, &vm)
	vmID := vm.Data.ID
	deleted := false
	t.Cleanup(func() {
		if !deleted {
			e.deleteUntilGone(t, "/projects/"+project+"/vms/"+vmID)
			e.endLauncher(t, vmID)
		}
	})
	if vm.Data.Firmware != "efi" || !vm.Data.InstallISOAttached {
		t.Fatalf("vm %+v", vm.Data)
	}
	e.waitRunning(t, project, vmID)

	statePrefix := "persistent-state-for-" + vmID + "-"
	eventually(t, 2*time.Minute, "the UEFI state volume", func() (bool, string) {
		names := e.claimsNamed(t, statePrefix)
		return len(names) == 1, fmt.Sprint(names)
	})
	if _, err := e.get(t, gvrDV, vmNamespace, vmID+"-cdrom-0"); err != nil {
		t.Fatalf("install ISO CD-ROM: %v", err)
	}

	// A Windows VM gets an hour to shut down, and the Alpine installer does not answer the ACPI power button.
	// KubeVirt keeps that hour even for an instance deleted at once, so its pod is ended here instead.
	e.deleteUntilGone(t, "/projects/"+project+"/vms/"+vmID)
	deleted = true
	e.endLauncher(t, vmID)
	eventually(t, 3*time.Minute, "the VM's state volume and CD-ROM to go", func() (bool, string) {
		left := append(e.claimsNamed(t, statePrefix), e.claimsNamed(t, vmID+"-cdrom-")...)
		return len(left) == 0, fmt.Sprint(left)
	})
}

// endLauncher deletes the pod a VM runs in without waiting for its guest to shut down.
func (e *env) endLauncher(t *testing.T, vmID string) {
	t.Helper()
	pods := e.kube.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace(vmNamespace)
	list, err := pods.List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list pods: %v", err)
	}
	zero := int64(0)
	for _, pod := range list.Items {
		if strings.HasPrefix(pod.GetName(), "virt-launcher-"+vmID+"-") {
			if err := pods.Delete(context.Background(), pod.GetName(), metav1.DeleteOptions{GracePeriodSeconds: &zero}); err != nil && !apierrors.IsNotFound(err) {
				t.Fatalf("end %s: %v", pod.GetName(), err)
			}
		}
	}
}
