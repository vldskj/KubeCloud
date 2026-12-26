package kubevirt

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func isoPlan(osType, firmware string, withDrivers bool) domain.VirtualMachineProvisioningPlan {
	size := int64(66060288)
	min := domain.MinRootDiskBytes(size)
	iso := domain.Image{ID: "platform-alpine", Format: domain.ImageFormatISO, Status: "Ready", CacheStatus: domain.ImageCacheReady,
		CacheVolume: domain.ImageCacheVolumeName("platform-alpine"), VirtualSizeBytes: &size, MinRootDiskBytes: &min}
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-inst", CPU: 2, MemoryBytes: 2 << 30, RootDiskBytes: 20 << 30,
			OSType: osType, Firmware: firmware, ImageID: iso.ID, InstallISOAttached: true},
		Image:      iso,
		InstallISO: &iso,
	}
	if withDrivers {
		drivers := iso
		drivers.ID, drivers.CacheVolume = "platform-virtio", domain.ImageCacheVolumeName("platform-virtio")
		plan.DriverISO = &drivers
		plan.VirtualMachine.DriverISOImageID = drivers.ID
	}
	return plan
}

// at walks a decoded manifest along map keys.
func at(t *testing.T, v any, keys ...string) any {
	t.Helper()
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("no map at %q in path %v", k, keys)
		}
		v = m[k]
	}
	return v
}

func decoded(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestISOVirtualMachineManifest(t *testing.T) {
	resources := BuildResources("fjord-vms", "kvirt", isoPlan("linux", domain.FirmwareBIOS, true))
	root := decoded(t, resources.DataVolume)
	if !reflect.DeepEqual(at(t, root, "spec", "source"), map[string]any{"blank": map[string]any{}}) {
		t.Fatalf("root disk source %v", at(t, root, "spec", "source"))
	}
	vm := decoded(t, resources.VirtualMachine)
	spec := at(t, vm, "spec", "template", "spec").(map[string]any)
	disks := at(t, spec, "domain", "devices", "disks").([]any)
	want := []any{
		map[string]any{"name": "rootdisk", "disk": map[string]any{"bus": "virtio"}, "bootOrder": float64(1)},
		map[string]any{"name": "cdrom-0", "cdrom": map[string]any{"bus": "sata"}, "bootOrder": float64(2)},
		map[string]any{"name": "cdrom-1", "cdrom": map[string]any{"bus": "sata"}},
	}
	if !reflect.DeepEqual(disks, want) {
		t.Fatalf("disks %v", disks)
	}
	volumes := at(t, spec, "volumes").([]any)
	if !reflect.DeepEqual(volumes[1:], []any{
		map[string]any{"name": "cdrom-0", "dataVolume": map[string]any{"name": "platform-inst-cdrom-0"}},
		map[string]any{"name": "cdrom-1", "dataVolume": map[string]any{"name": "platform-inst-cdrom-1"}},
	}) {
		t.Fatalf("volumes %v", volumes)
	}
	for _, v := range volumes {
		if _, ok := v.(map[string]any)["cloudInitNoCloud"]; ok {
			t.Fatal("an ISO install has no cloud-init")
		}
	}
	if len(resources.CDROMs) != 2 {
		t.Fatalf("cdroms %d", len(resources.CDROMs))
	}
	cdrom := decoded(t, resources.CDROMs[0])
	if at(t, cdrom, "metadata", "name") != "platform-inst-cdrom-0" ||
		!reflect.DeepEqual(at(t, cdrom, "spec", "source"), map[string]any{"pvc": map[string]any{"namespace": "fjord-vms", "name": "image-platform-alpine"}}) ||
		at(t, cdrom, "spec", "pvc", "resources", "requests", "storage") != "1Gi" ||
		at(t, cdrom, "spec", "pvc", "storageClassName") != "kvirt" {
		t.Fatalf("cdrom 0 %v", cdrom)
	}
	if at(t, decoded(t, resources.CDROMs[1]), "spec", "source", "pvc", "name") != "image-platform-virtio" {
		t.Fatalf("cdrom 1 %v", resources.CDROMs[1])
	}
}

func TestWindowsEFIManifest(t *testing.T) {
	vm := decoded(t, BuildResources("fjord-vms", "kvirt", isoPlan("windows", domain.FirmwareEFI, true)).VirtualMachine)
	spec := at(t, vm, "spec", "template", "spec").(map[string]any)
	d := spec["domain"]
	checks := map[string][2]any{
		"efi": {at(t, d, "firmware", "bootloader", "efi"), map[string]any{"secureBoot": true, "persistent": true}},
		"smm": {at(t, d, "features", "smm"), map[string]any{"enabled": true}},
		"tpm": {at(t, d, "devices", "tpm"), map[string]any{"persistent": true}},
		// common-instancetypes@acc0bf2 preferences/components/hyperv/hyperv.yaml:18-35
		"hyperv": {at(t, d, "features", "hyperv"), map[string]any{"relaxed": map[string]any{}, "vapic": map[string]any{}, "vpindex": map[string]any{},
			"spinlocks": map[string]any{"spinlocks": float64(8191)}, "synic": map[string]any{}, "synictimer": map[string]any{"direct": map[string]any{}},
			"tlbflush": map[string]any{}, "frequencies": map[string]any{}, "reenlightenment": map[string]any{}, "ipi": map[string]any{},
			"runtime": map[string]any{}, "reset": map[string]any{}}},
		"acpi":   {at(t, d, "features", "acpi"), map[string]any{}},
		"apic":   {at(t, d, "features", "apic"), map[string]any{}},
		"clock":  {at(t, d, "clock"), map[string]any{"utc": map[string]any{}, "timer": map[string]any{"hpet": map[string]any{"present": false}, "pit": map[string]any{"tickPolicy": "delay"}, "rtc": map[string]any{"tickPolicy": "catchup"}, "hyperv": map[string]any{}}}},
		"inputs": {at(t, d, "devices", "inputs"), []any{map[string]any{"name": "tablet", "type": "tablet", "bus": "usb"}}},
		"grace":  {spec["terminationGracePeriodSeconds"], float64(3600)},
	}
	for name, c := range checks {
		if !reflect.DeepEqual(c[0], c[1]) {
			t.Errorf("%s: got %v want %v", name, c[0], c[1])
		}
	}
}

func TestLinuxEFIManifestHasNoWindowsDevices(t *testing.T) {
	d := at(t, decoded(t, BuildResources("fjord-vms", "kvirt", isoPlan("linux", domain.FirmwareEFI, false)).VirtualMachine), "spec", "template", "spec", "domain").(map[string]any)
	if at(t, d, "firmware", "bootloader", "efi") == nil || at(t, d, "features", "smm") == nil {
		t.Fatal("EFI without its firmware or SMM")
	}
	if at(t, d, "features", "hyperv") != nil || d["clock"] != nil || at(t, d, "devices", "inputs") != nil {
		t.Fatalf("windows devices on linux: %v", d)
	}
}

func TestDiskImageManifestUnchanged(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", CPU: 1, MemoryBytes: 512 << 20, RootDiskBytes: 2 << 30, OSType: "linux", Firmware: domain.FirmwareBIOS},
		Image:          domain.Image{ID: "platform-cirros", SourceURL: "https://example.com/cirros.img"},
		CloudInit:      &domain.CloudInitConfig{Username: "cloudia"},
	}
	resources := BuildResources("fjord-vms", "kvirt", plan)
	spec := at(t, decoded(t, resources.VirtualMachine), "spec", "template", "spec").(map[string]any)
	d := spec["domain"].(map[string]any)
	for _, key := range []string{"firmware", "features", "clock"} {
		if d[key] != nil {
			t.Errorf("%s on a BIOS disk image VM", key)
		}
	}
	if spec["terminationGracePeriodSeconds"] != nil || at(t, d, "devices", "tpm") != nil || len(resources.CDROMs) != 0 {
		t.Fatalf("spec %v cdroms %d", spec, len(resources.CDROMs))
	}
	if _, ok := at(t, d, "devices", "disks").([]any)[0].(map[string]any)["bootOrder"]; ok {
		t.Fatal("boot order on a disk image VM")
	}
}

func TestCreateISOVirtualMachineAppliesCDROMs(t *testing.T) {
	applier := &recordingApplier{}
	if err := NewProvisioner("fjord-vms", "kvirt", applier).CreateVirtualMachine(context.Background(), isoPlan("linux", domain.FirmwareBIOS, false)); err != nil {
		t.Fatal(err)
	}
	got := names(applier.resources)
	want := []string{"DataVolume/platform-inst-rootdisk", "DataVolume/platform-inst-cdrom-0", "VirtualMachine/platform-inst"}
	if !slices.Equal(got, want) {
		t.Fatalf("applied %v", got)
	}
}

func TestDeleteRemovesCDROMs(t *testing.T) {
	applier := &recordingApplier{}
	vm := isoPlan("linux", domain.FirmwareBIOS, true).VirtualMachine
	if err := NewProvisioner("fjord-vms", "kvirt", applier).DeleteVirtualMachine(context.Background(), vm); err != nil {
		t.Fatal(err)
	}
	deleted := names(applier.deletedResources)
	for _, name := range []string{"DataVolume/platform-inst-cdrom-0", "PersistentVolumeClaim/platform-inst-cdrom-0", "DataVolume/platform-inst-cdrom-1"} {
		if !slices.Contains(deleted, name) {
			t.Errorf("%s not deleted: %v", name, deleted)
		}
	}
}

func TestEjectCDROM(t *testing.T) {
	applier := &recordingApplier{vm: decoded(t, BuildResources("fjord-vms", "kvirt", isoPlan("windows", domain.FirmwareEFI, true)).VirtualMachine)}
	vm := isoPlan("windows", domain.FirmwareEFI, true).VirtualMachine
	if err := NewProvisioner("fjord-vms", "kvirt", applier).EjectCDROM(context.Background(), vm, 1); err != nil {
		t.Fatal(err)
	}
	spec := at(t, applier.vm, "spec", "template", "spec").(map[string]any)
	if hasNamed(at(t, spec, "domain", "devices", "disks").([]any), "cdrom-1") || hasNamed(spec["volumes"].([]any), "cdrom-1") {
		t.Fatal("cdrom-1 still in the VM")
	}
	if !hasNamed(at(t, spec, "domain", "devices", "disks").([]any), "cdrom-0") {
		t.Fatal("cdrom-0 went too")
	}
	if !slices.Contains(names(applier.deletedResources), "DataVolume/platform-inst-cdrom-1") {
		t.Fatalf("deleted %v", names(applier.deletedResources))
	}
}
