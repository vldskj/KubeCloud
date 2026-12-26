package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type recordingApplier struct {
	resources        []map[string]any
	deletedResources []map[string]any
	patchedResources []map[string]any
	patchErr         error
	patchErrs        map[string]error // by kind
	reservedIPs      []string         // of ReserveSubnetIPs, as "subnet address"
	patchedPods      []podPatch
	ensured          []map[string]any
	deleteErr        error    // fails DeleteAndWait
	subnetInUse      bool     // makes WaitSubnetUnused wait until its context ends
	unusedWaitCtxErr error    // the state of WaitSubnetUnused's context when it was called
	floatingIPs      []string // what ListFloatingIPs returns
	securityGroups   []string // what ListSecurityGroups returns
	runStrategies    []string
	restarted        []string
	stoppedNow       []string
	stopNowErr       error    // fails StopVirtualMachineNow
	calls            []string // every Apply, Patch, PatchPods, Delete and DeleteAndWait, in order
	// vm is the VirtualMachine MutateVirtualMachine edits; nil means the VM does not exist.
	vm map[string]any
}

func (a *recordingApplier) MutateVirtualMachine(_ context.Context, _ string, _ string, mutate func(map[string]any) bool) error {
	if a.vm == nil {
		return ErrVirtualMachineNotFound
	}
	mutate(a.vm)
	return nil
}

func (a *recordingApplier) called(verb string, resource map[string]any) {
	a.calls = append(a.calls, verb+" "+names([]map[string]any{resource})[0])
}

func (a *recordingApplier) Apply(_ context.Context, resource map[string]any) error {
	a.called("apply", resource)
	a.resources = append(a.resources, resource)
	if resource["kind"] == "VirtualMachine" {
		resource["metadata"].(map[string]any)["uid"] = "vm-uid" // as the cluster does
	}
	return nil
}

func (a *recordingApplier) Ensure(_ context.Context, resource map[string]any) error {
	a.ensured = append(a.ensured, resource)
	return nil
}

func (a *recordingApplier) DeleteAndWait(_ context.Context, resource map[string]any, _ time.Duration) error {
	if a.deleteErr != nil {
		return a.deleteErr
	}
	a.called("delete and wait", resource)
	a.deletedResources = append(a.deletedResources, resource)
	return nil
}

func (a *recordingApplier) WaitSubnetUnused(ctx context.Context, name string) error {
	a.calls = append(a.calls, "wait unused "+name)
	a.unusedWaitCtxErr = ctx.Err()
	if a.subnetInUse {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (a *recordingApplier) ListFloatingIPs(context.Context) ([]string, error) {
	return a.floatingIPs, nil
}

func (a *recordingApplier) Delete(_ context.Context, resource map[string]any) error {
	a.called("delete", resource)
	a.deletedResources = append(a.deletedResources, resource)
	return nil
}

func (a *recordingApplier) Patch(_ context.Context, resource map[string]any) error {
	a.called("patch", resource)
	a.patchedResources = append(a.patchedResources, resource)
	if err := a.patchErrs[resource["kind"].(string)]; err != nil {
		return err
	}
	return a.patchErr
}

func (a *recordingApplier) PatchVPCRoutes(ctx context.Context, patch map[string]any) error {
	return a.Patch(ctx, patch)
}

func (a *recordingApplier) ReserveSubnetIPs(_ context.Context, name string, ips []string) error {
	for _, ip := range ips {
		a.reservedIPs = append(a.reservedIPs, name+" "+ip)
	}
	return nil
}

func (a *recordingApplier) ReleaseSubnetIP(_ context.Context, name string, ip string) error {
	a.reservedIPs = slices.DeleteFunc(a.reservedIPs, func(r string) bool { return r == name+" "+ip })
	return nil
}

func (a *recordingApplier) SubnetIPState(context.Context, string, string) (available, used bool, err error) {
	return false, false, nil
}

type podPatch struct {
	selector string
	patch    map[string]any
}

func (a *recordingApplier) PatchPods(_ context.Context, _ string, selector string, patch map[string]any) error {
	a.calls = append(a.calls, "patch pods "+selector)
	a.patchedPods = append(a.patchedPods, podPatch{selector, patch})
	return nil
}

func (a *recordingApplier) ListSecurityGroups(context.Context) ([]string, error) {
	return a.securityGroups, nil
}

func (a *recordingApplier) SetVirtualMachineRunStrategy(_ context.Context, _ string, _ string, runStrategy string) error {
	a.runStrategies = append(a.runStrategies, runStrategy)
	a.calls = append(a.calls, "run strategy "+runStrategy)
	return nil
}

func TestProvisionerAppliesDataVolumeThenVirtualMachine(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{
			ID:            "platform-web-01",
			ProjectID:     "platform",
			Name:          "web-01",
			ImageID:       "platform-cirros",
			MachineTypeID: "small",
			CPU:           2,
			MemoryBytes:   4 * 1024 * 1024 * 1024,
			RootDiskBytes: 20 * 1024 * 1024 * 1024,
		},
		Image: domain.Image{
			SourceURL: "https://example.invalid/cirros.img",
		},
	}

	if err := provisioner.CreateVirtualMachine(context.Background(), plan); err != nil {
		t.Fatalf("create virtual machine: %v", err)
	}

	if len(applier.resources) != 2 {
		t.Fatalf("expected two applied resources, got %d", len(applier.resources))
	}
	if applier.resources[0]["kind"] != "DataVolume" {
		t.Fatalf("expected DataVolume first, got %#v", applier.resources[0]["kind"])
	}
	if applier.resources[1]["kind"] != "VirtualMachine" {
		t.Fatalf("expected VirtualMachine second, got %#v", applier.resources[1]["kind"])
	}
}

func TestProvisionerDeletesVirtualMachineThenDataVolume(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	vm := domain.VirtualMachine{
		ID:            "platform-portal-02",
		ProjectID:     "platform",
		Name:          "portal-02",
		ImageID:       "platform-cirros",
		MachineTypeID: "small",
	}

	if err := provisioner.DeleteVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("delete virtual machine: %v", err)
	}

	if len(applier.deletedResources) != 3 {
		t.Fatalf("expected the VM and its root disk's DataVolume and PVC, got %d", len(applier.deletedResources))
	}
	if applier.deletedResources[0]["kind"] != "VirtualMachine" {
		t.Fatalf("expected VirtualMachine deleted first, got %#v", applier.deletedResources[0]["kind"])
	}
	if applier.deletedResources[1]["kind"] != "DataVolume" {
		t.Fatalf("expected DataVolume deleted second, got %#v", applier.deletedResources[1]["kind"])
	}
	if applier.deletedResources[2]["kind"] != "PersistentVolumeClaim" {
		t.Fatalf("expected the root disk's PVC deleted last, got %#v", applier.deletedResources[2]["kind"])
	}
}

func TestProvisionerStartsAndStopsVirtualMachine(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	vm := domain.VirtualMachine{ID: "platform-portal-02", ProjectID: "platform"}

	if err := provisioner.StopVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("stop virtual machine: %v", err)
	}
	if err := provisioner.StartVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("start virtual machine: %v", err)
	}
	if len(applier.runStrategies) != 2 || applier.runStrategies[0] != "Halted" || applier.runStrategies[1] != "Always" {
		t.Fatalf("unexpected run strategies: %#v", applier.runStrategies)
	}
}

func TestProvisionerSetsDNSOnlyForSubnetVMs(t *testing.T) {
	base := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", CPU: 1, MemoryBytes: 512 * 1024 * 1024, RootDiskBytes: 2 * 1024 * 1024 * 1024},
		Image:          domain.Image{SourceURL: "https://example.invalid/cirros.img"},
	}
	templateSpecOf := func(t *testing.T, plan domain.VirtualMachineProvisioningPlan) map[string]any {
		t.Helper()
		applier := &recordingApplier{}
		provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
		provisioner.SetSubnetDNSServers([]string{"10.0.0.2", "8.8.8.8"})
		if err := provisioner.CreateVirtualMachine(context.Background(), plan); err != nil {
			t.Fatalf("create virtual machine: %v", err)
		}
		return applier.resources[1]["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	}

	withSubnet := base
	withSubnet.Subnet = &domain.Subnet{ID: "platform-app-web", NADName: "fjord-net-platform-app-web"}
	spec := templateSpecOf(t, withSubnet)
	if spec["dnsPolicy"] != "None" {
		t.Fatalf("expected dnsPolicy None for a subnet VM, got %#v", spec["dnsPolicy"])
	}
	nameservers := spec["dnsConfig"].(map[string]any)["nameservers"].([]any)
	if len(nameservers) != 2 || nameservers[0] != "10.0.0.2" || nameservers[1] != "8.8.8.8" {
		t.Fatalf("unexpected nameservers: %#v", nameservers)
	}

	spec = templateSpecOf(t, base)
	if _, ok := spec["dnsPolicy"]; ok {
		t.Fatalf("pod-network VM must keep cluster DNS, got dnsPolicy %#v", spec["dnsPolicy"])
	}
}

func TestProvisionerKeepsClusterDNSWhenNoServersConfigured(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", CPU: 1, MemoryBytes: 512 * 1024 * 1024, RootDiskBytes: 2 * 1024 * 1024 * 1024},
		Image:          domain.Image{SourceURL: "https://example.invalid/cirros.img"},
		Subnet:         &domain.Subnet{ID: "platform-app-web", NADName: "fjord-net-platform-app-web"},
	}
	if err := provisioner.CreateVirtualMachine(context.Background(), plan); err != nil {
		t.Fatalf("create virtual machine: %v", err)
	}
	spec := applier.resources[1]["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	if _, ok := spec["dnsConfig"]; ok {
		t.Fatalf("expected no dnsConfig without configured servers, got %#v", spec["dnsConfig"])
	}
}

func TestProvisionerUsesConfiguredDiskAccessMode(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", CPU: 1, MemoryBytes: 512 * 1024 * 1024, RootDiskBytes: 2 * 1024 * 1024 * 1024},
		Image:          domain.Image{SourceURL: "https://example.invalid/cirros.img"},
	}
	accessModes := func(t *testing.T, configure func(*Provisioner)) []any {
		t.Helper()
		applier := &recordingApplier{}
		provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
		configure(provisioner)
		if err := provisioner.CreateVirtualMachine(context.Background(), plan); err != nil {
			t.Fatalf("create virtual machine: %v", err)
		}
		return applier.resources[0]["spec"].(map[string]any)["pvc"].(map[string]any)["accessModes"].([]any)
	}

	if modes := accessModes(t, func(*Provisioner) {}); len(modes) != 1 || modes[0] != "ReadWriteOnce" {
		t.Fatalf("expected the ReadWriteOnce default, got %#v", modes)
	}
	modes := accessModes(t, func(p *Provisioner) { p.SetDiskAccessMode("ReadWriteMany") })
	if len(modes) != 1 || modes[0] != "ReadWriteMany" {
		t.Fatalf("expected ReadWriteMany, got %#v", modes)
	}
}

func (a *recordingApplier) RestartVirtualMachine(_ context.Context, _ string, name string) error {
	a.restarted = append(a.restarted, name)
	return nil
}

func TestProvisionerRestartsVirtualMachine(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	if err := provisioner.RestartVirtualMachine(context.Background(), domain.VirtualMachine{ID: "platform-web-01"}); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if len(applier.restarted) != 1 || applier.restarted[0] != "platform-web-01" {
		t.Fatalf("expected a restart of platform-web-01, got %#v", applier.restarted)
	}
}

// The Secret comes after the VM that owns it, so the cluster deletes it with the VM. The VM's pod waits for it.
func TestProvisionerGivesTheFirstBootSecretToItsVM(t *testing.T) {
	applier := &recordingApplier{}
	err := NewProvisioner("fjord-vms", "s", applier).CreateVirtualMachine(context.Background(), domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01"},
		CloudInit:      &domain.CloudInitConfig{Username: "dev", Password: "pw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(applier.resources) != 3 || applier.resources[2]["kind"] != "Secret" {
		t.Fatalf("expected DataVolume, VirtualMachine and Secret, got %v", applier.calls)
	}
	owners, _ := applier.resources[2]["metadata"].(map[string]any)["ownerReferences"].([]any)
	if len(owners) != 1 {
		t.Fatalf("owners: %v", owners)
	}
	owner := owners[0].(map[string]any)
	if owner["kind"] != "VirtualMachine" || owner["apiVersion"] != "kubevirt.io/v1" || owner["name"] != "platform-web-01" || owner["uid"] != "vm-uid" {
		t.Errorf("owner: %v", owner)
	}
}

func (a *recordingApplier) StopVirtualMachineNow(_ context.Context, _ string, name string) error {
	a.calls = append(a.calls, "stop now "+name)
	a.stoppedNow = append(a.stoppedNow, name)
	return a.stopNowErr
}

func TestProvisionerForceStopsVirtualMachine(t *testing.T) {
	applier := &recordingApplier{}
	provisioner := NewProvisioner("fjord-vms", "test-delete", applier)
	vm := domain.VirtualMachine{ID: "platform-win-01"}
	if err := provisioner.ForceStopVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("force stop: %v", err)
	}
	// Halted first, so the VM does not start again once its instance is gone.
	if want := []string{"run strategy Halted", "stop now platform-win-01"}; fmt.Sprint(applier.calls) != fmt.Sprint(want) {
		t.Fatalf("expected Halted then a stop with no grace, got %v", applier.calls)
	}

	// An instance already gone is what a force stop wants.
	applier.stopNowErr = fmt.Errorf("stop: %w", ErrVirtualMachineNotRunning)
	if err := provisioner.ForceStopVirtualMachine(context.Background(), vm); err != nil {
		t.Fatalf("a VM already off should not fail, got %v", err)
	}
	applier.stopNowErr = errors.New("boom")
	if err := provisioner.ForceStopVirtualMachine(context.Background(), vm); err == nil {
		t.Fatal("expected KubeVirt's error")
	}
}
