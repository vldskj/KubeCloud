package store

import (
	"context"
	"errors"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// registerReadyISO registers an install ISO in the project with a ready cache.
func registerReadyISO(t *testing.T, db *Postgres, ctx context.Context, name string) domain.Image {
	t.Helper()
	size := int64(64 << 20)
	image, err := db.CreateImage(ctx, "platform", domain.CreateImageInput{Name: name, OSType: "linux", SourceURL: "https://example.com/" + name + ".iso",
		Format: domain.ImageFormatISO, VirtualSizeBytes: &size})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := db.SetImageCacheState(ctx, image.ID, image.CacheStatus, domain.ImageCacheState{CacheVolume: domain.ImageCacheVolumeName(image.ID),
		CacheStatus: domain.ImageCacheReady, Status: "Ready"}); err != nil || !ok {
		t.Fatalf("cache ready: %v %v", ok, err)
	}
	image.Status, image.CacheStatus, image.CacheVolume = "Ready", domain.ImageCacheReady, domain.ImageCacheVolumeName(image.ID)
	return image
}

func isoVM(t *testing.T, db *Postgres, ctx context.Context, name string, boot domain.BootFromISO) domain.VirtualMachineProvisioningPlan {
	t.Helper()
	plan, err := db.CreateVirtualMachine(ctx, "platform", domain.CreateVirtualMachineInput{Name: name, MachineTypeID: "small", Boot: &boot,
		CloudInit: &domain.CloudInitConfig{Username: "ignored", Password: "ignored"}})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	t.Cleanup(func() { _ = db.DeleteVirtualMachine(context.Background(), "platform", plan.VirtualMachine.ID) })
	return plan
}

func TestCreateVirtualMachineFromISO(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "alpine-"+sfx)
	plan := isoVM(t, db, ctx, "inst-"+sfx, domain.BootFromISO{ISO: iso.ID, OSType: "linux"})
	vm := plan.VirtualMachine
	if vm.ImageID != iso.ID || vm.OSType != "linux" || vm.Firmware != domain.FirmwareBIOS || !vm.InstallISOAttached || vm.DriverISOImageID != "" {
		t.Fatalf("vm %+v", vm)
	}
	if plan.InstallISO == nil || plan.InstallISO.ID != iso.ID || plan.DriverISO != nil || plan.CloudInit != nil {
		t.Fatalf("plan iso %v driver %v cloud-init %v", plan.InstallISO, plan.DriverISO, plan.CloudInit)
	}
	got, err := db.GetVirtualMachine(ctx, "platform", vm.ID)
	if err != nil || got.OSType != "linux" || !got.InstallISOAttached {
		t.Fatalf("read back %+v %v", got, err)
	}
}

func TestWindowsISOVirtualMachineIsEFI(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "win-"+sfx)
	drivers := registerReadyISO(t, db, ctx, "virtio-"+sfx)
	plan := isoVM(t, db, ctx, "wininst-"+sfx, domain.BootFromISO{ISO: iso.ID, DriverISO: drivers.ID, OSType: "windows"})
	vm := plan.VirtualMachine
	if vm.OSType != "windows" || vm.Firmware != domain.FirmwareEFI || vm.DriverISOImageID != drivers.ID || plan.DriverISO == nil || plan.DriverISO.ID != drivers.ID {
		t.Fatalf("vm %+v driver %v", vm, plan.DriverISO)
	}
	osType, firmware, err := db.ImageFirmwareOfVM(ctx, "platform", vm.ID)
	if err != nil || osType != "windows" || firmware != domain.FirmwareEFI {
		t.Fatalf("firmware of vm: %s %s %v", osType, firmware, err)
	}
}

func TestISOBootRefusals(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "ref-"+sfx)
	size := int64(64 << 20)
	importing, err := db.CreateImage(ctx, "platform", domain.CreateImageInput{Name: "imp-" + sfx, OSType: "linux", SourceURL: "https://example.com/i.iso",
		Format: domain.ImageFormatISO, VirtualSizeBytes: &size})
	if err != nil {
		t.Fatal(err)
	}
	for name, input := range map[string]domain.CreateVirtualMachineInput{
		"disk as iso": {Name: "r1-" + sfx, MachineTypeID: "small", Boot: &domain.BootFromISO{ISO: "platform-cirros", OSType: "linux"}},
		"same driver": {Name: "r2-" + sfx, MachineTypeID: "small", Boot: &domain.BootFromISO{ISO: iso.ID, DriverISO: iso.ID, OSType: "windows"}},
		"both":        {Name: "r3-" + sfx, MachineTypeID: "small", ImageID: "platform-cirros", Boot: &domain.BootFromISO{ISO: iso.ID, OSType: "linux"}},
		"bad os":      {Name: "r4-" + sfx, MachineTypeID: "small", Boot: &domain.BootFromISO{ISO: iso.ID, OSType: "macos"}},
		"not ready":   {Name: "r5-" + sfx, MachineTypeID: "small", Boot: &domain.BootFromISO{ISO: importing.ID, OSType: "linux"}},
	} {
		if _, err := db.CreateVirtualMachine(ctx, "platform", input); err == nil {
			t.Errorf("%s: accepted", name)
		} else if name == "disk as iso" && !errors.Is(err, ErrImageNotISO) {
			t.Errorf("%s: %v", name, err)
		} else if name == "not ready" && !errors.Is(err, ErrImageNotReady) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestImageVirtualMachineCopiesOSAndFirmware(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "copy-"+sfx)
	if vm.OSType != "linux" || vm.Firmware != domain.FirmwareBIOS || vm.InstallISOAttached {
		t.Fatalf("vm %+v", vm)
	}
}

func TestISOImageInUseByInstalledVM(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "use-"+sfx)
	drivers := registerReadyISO(t, db, ctx, "usedrv-"+sfx)
	vm := isoVM(t, db, ctx, "user-"+sfx, domain.BootFromISO{ISO: iso.ID, DriverISO: drivers.ID, OSType: "windows"}).VirtualMachine
	if err := db.DeleteImage(ctx, "platform", drivers.ID); !errors.Is(err, ErrImageInUse) {
		t.Fatalf("driver iso while attached: %v", err)
	}
	for _, index := range []int{0, 1} {
		if err := db.EjectCDROM(ctx, "platform", vm.ID, index); err != nil {
			t.Fatalf("eject %d: %v", index, err)
		}
	}
	if err := db.DeleteImage(ctx, "platform", iso.ID); !errors.Is(err, ErrImageInUse) {
		t.Fatalf("install iso after eject: %v", err)
	}
	if err := db.DeleteImage(ctx, "platform", drivers.ID); err != nil {
		t.Fatalf("driver iso after eject: %v", err)
	}
}

func TestEjectCDROM(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	iso := registerReadyISO(t, db, ctx, "ej-"+sfx)
	vm := isoVM(t, db, ctx, "ej-"+sfx, domain.BootFromISO{ISO: iso.ID, OSType: "linux"}).VirtualMachine
	if err := db.EjectCDROM(ctx, "platform", vm.ID, 0); err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetVirtualMachine(ctx, "platform", vm.ID)
	if got.InstallISOAttached || got.ImageID != iso.ID {
		t.Fatalf("after eject %+v", got)
	}
	for _, index := range []int{0, 1} {
		if err := db.EjectCDROM(ctx, "platform", vm.ID, index); !errors.Is(err, ErrNotFound) {
			t.Errorf("eject %d again: %v", index, err)
		}
	}
}

func TestDriverISOColumnReferencesImages(t *testing.T) {
	db, ctx, _ := openVolumeTestDB(t)
	var refs int
	if err := db.pool.QueryRow(ctx, `
SELECT count(*) FROM information_schema.referential_constraints rc
JOIN information_schema.key_column_usage k ON k.constraint_name = rc.constraint_name
WHERE k.table_name = 'virtual_machines' AND k.column_name = 'driver_iso_image_id'`).Scan(&refs); err != nil {
		t.Fatal(err)
	}
	if refs != 1 {
		t.Fatalf("driver_iso_image_id has %d foreign keys, want 1", refs)
	}
}
