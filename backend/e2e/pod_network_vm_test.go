//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	gvrSecret  = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	gvrService = schema.GroupVersionResource{Version: "v1", Resource: "services"}
)

// TestVMWithoutSubnet is about a VM on the cluster's own network: what it reaches, and how it gets its password.
// It takes Ubuntu, as CirrOS lets anybody in with its own password.
func TestVMWithoutSubnet(t *testing.T) {
	e := newEnv(t)
	const project, image = "data", "data-ubuntu-22"
	name := fmt.Sprintf("e2e-nosubnet-%d", time.Now().Unix()%100000)
	id, vmPath := project+"-"+name, "/projects/"+project+"/vms/"+project+"-"+name
	password := fmt.Sprintf("e2e-%d", time.Now().UnixNano())
	t.Cleanup(func() { e.deleteVM(t, project, id) })
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": name, "imageId": image, "machineTypeId": "medium", "cloudInit": map[string]string{"username": "ops", "password": password},
	}, http.StatusCreated, nil)

	secrets := func() []unstructured.Unstructured {
		t.Helper()
		all, err := e.kube.Resource(gvrSecret).Namespace(vmNamespace).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var found []unstructured.Unstructured
		for _, s := range all.Items {
			if strings.HasPrefix(s.GetName(), id+"-first-boot-") {
				found = append(found, s)
			}
		}
		return found
	}
	if found := secrets(); len(found) != 1 || len(found[0].GetOwnerReferences()) != 1 || found[0].GetOwnerReferences()[0].Name != id {
		t.Errorf("%d first boot secrets of the VM, want one that goes with it", len(found))
	}
	vm, err := e.get(t, gvrVM, vmNamespace, id)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := vm.MarshalJSON(); strings.Contains(string(raw), password) {
		t.Error("the VM object holds the password")
	}

	e.waitRunning(t, project, id)
	c := e.openConsole(t, project, id)
	c.loginAs("ops", password)

	reaches := func(address string, port int) bool {
		rc, _ := c.run(fmt.Sprintf("timeout 5 bash -c '</dev/tcp/%s/%d' 2>/dev/null", address, port), 20*time.Second)
		return rc == 0
	}
	if !reaches("example.com", 443) {
		t.Error("the VM does not reach a public name")
	}
	for service, port := range map[string]int{"fjord-api": 8080, "fjord-postgres": 5432, "fjord-web": 80} {
		s, err := e.get(t, gvrService, "fjord-system", service)
		if err != nil {
			t.Fatal(err)
		}
		address, _, _ := unstructured.NestedString(s.Object, "spec", "clusterIP")
		if reaches(address, port) {
			t.Errorf("the VM reaches %s", service)
		}
	}
	if api, err := url.Parse(e.api); err == nil {
		if address, err := netip.ParseAddr(api.Hostname()); err == nil && address.IsPrivate() && reaches(address.String(), 80) {
			t.Errorf("the VM reaches %s", address)
		}
	}
	_ = c.conn.Close()

	before, err := e.get(t, gvrVMI, vmNamespace, id)
	if err != nil {
		t.Fatal(err)
	}
	e.mustCall(t, http.MethodPost, vmPath+"/restart", nil, http.StatusAccepted, nil)
	eventually(t, 5*time.Minute, "a new VM instance after restart", func() (bool, string) {
		after, err := e.get(t, gvrVMI, vmNamespace, id)
		if err != nil {
			return false, err.Error()
		}
		phase, _, _ := unstructured.NestedString(after.Object, "status", "phase")
		return after.GetUID() != before.GetUID() && phase == "Running", phase
	})
	e.openConsole(t, project, id).loginAs("ops", password)

	e.deleteVM(t, project, id)
	eventually(t, time.Minute, "the first boot secret to go", func() (bool, string) { return len(secrets()) == 0, "still there" })
}
