package store

import (
	"context"
	"errors"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func findImage(t *testing.T, db *Postgres, ctx context.Context, projectID, id string) domain.Image {
	t.Helper()
	images, err := db.ListImages(ctx, projectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range images {
		if image.ID == id {
			return image
		}
	}
	t.Fatalf("image %s not listed", id)
	return domain.Image{}
}

func rootSnapshotOf(t *testing.T, db *Postgres, ctx context.Context, sfx string) domain.Snapshot {
	t.Helper()
	vm := createTestVM(t, db, ctx, "platform", "img-src-"+sfx)
	s, err := db.CreateRootDiskSnapshot(ctx, "platform", "img-snap-"+sfx, vm)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// An image made from a 10 GiB root disk must fit a 10 GiB root disk again: its cache and its minimum root
// disk are the snapshot's size, not the size plus filesystem overhead.
func TestCreateSnapshotImageNeedsExactlyTheSnapshotSize(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	s := rootSnapshotOf(t, db, ctx, sfx)
	s.SizeBytes = 10 << 30
	image, err := db.CreateSnapshotImage(ctx, "platform", domain.CreateSnapshotImageInput{Name: "img-" + sfx, OSType: "linux", Firmware: domain.FirmwareBIOS, Snapshot: s})
	if err != nil {
		t.Fatal(err)
	}
	if image.MinRootDiskBytes == nil || *image.MinRootDiskBytes != 10<<30 || domain.ImageCacheBytes(*image.MinRootDiskBytes) != 10<<30 {
		t.Fatalf("min root disk %v", image.MinRootDiskBytes)
	}
	if image.Status != "Importing" || image.CacheStatus != domain.ImageCachePending || image.CacheVolume == "" {
		t.Fatalf("state %s/%s/%q", image.Status, image.CacheStatus, image.CacheVolume)
	}
	want := s.Name + " (" + s.VMName + ")"
	if image.SourceKind != domain.ImageSourceSnapshot || image.SourceSnapshotID != s.ID || image.SourceName != want || image.SourceURL != "" ||
		image.Format != domain.ImageFormatDisk || image.Firmware != domain.FirmwareBIOS || image.Scope != "project" {
		t.Fatalf("%+v", image)
	}
	listed := findImage(t, db, ctx, "platform", image.ID)
	if listed.MinRootDiskBytes == nil || *listed.MinRootDiskBytes != 10<<30 || listed.SourceName != want {
		t.Fatalf("listed %+v", listed)
	}
	if _, err := db.CreateSnapshotImage(ctx, "platform", domain.CreateSnapshotImageInput{Name: "IMG-" + sfx, OSType: "linux", Snapshot: s}); err != ErrImageNameTaken {
		t.Fatalf("same name: %v", err)
	}
}

func TestImageSourceNameOutlivesTheSnapshot(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	s := rootSnapshotOf(t, db, ctx, sfx)
	image, err := db.CreateSnapshotImage(ctx, "platform", domain.CreateSnapshotImageInput{Name: "imgo-" + sfx, OSType: "linux", Snapshot: s})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, `DELETE FROM snapshots WHERE id = $1`, s.ID); err != nil {
		t.Fatal(err)
	}
	if got := findImage(t, db, ctx, "platform", image.ID); got.SourceName != s.Name+" ("+s.VMName+")" {
		t.Fatalf("source name after the snapshot is gone: %q", got.SourceName)
	}
}

func TestExistingImagesKeepURLDiskBIOS(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	id := "platform-old-" + sfx
	if _, err := db.pool.Exec(ctx, `INSERT INTO images (id, project_id, name, os_type, source_url, status, scope) VALUES ($1, 'platform', $2, 'linux', 'https://example.com/a.qcow2', 'Ready', 'project')`, id, "old-"+sfx); err != nil {
		t.Fatal(err)
	}
	got := findImage(t, db, ctx, "platform", id)
	if got.SourceKind != domain.ImageSourceURL || got.Format != domain.ImageFormatDisk || got.Firmware != domain.FirmwareBIOS || got.Progress != nil {
		t.Fatalf("%+v", got)
	}
	// A URL image registered now gets the same defaults.
	url, err := db.CreateImage(ctx, "platform", domain.CreateImageInput{Name: "url-" + sfx, OSType: "linux", SourceURL: "https://example.com/b.qcow2"})
	if err != nil || url.SourceKind != domain.ImageSourceURL || url.Format != domain.ImageFormatDisk || url.Firmware != domain.FirmwareBIOS {
		t.Fatalf("%v %+v", err, url)
	}
}

func TestListImagesFillingFromOnlyCountsUnfinished(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	s := rootSnapshotOf(t, db, ctx, sfx)
	make := func(name, status, cache string) domain.Image {
		t.Helper()
		image, err := db.CreateSnapshotImage(ctx, "platform", domain.CreateSnapshotImageInput{Name: name + "-" + sfx, OSType: "linux", Snapshot: s})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.pool.Exec(ctx, `UPDATE images SET status = $2, cache_status = $3 WHERE id = $1`, image.ID, status, cache); err != nil {
			t.Fatal(err)
		}
		return image
	}
	pending := make("fp", "Importing", domain.ImageCachePending)
	importing := make("fi", "Importing", domain.ImageCacheImporting)
	make("fr", "Ready", domain.ImageCacheReady)
	make("ff", "Failed", domain.ImageCacheFailed)
	other := rootSnapshotOf(t, db, ctx, "o"+sfx)
	if _, err := db.CreateSnapshotImage(ctx, "platform", domain.CreateSnapshotImageInput{Name: "fo-" + sfx, OSType: "linux", Snapshot: other}); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListImagesFillingFrom(ctx, "platform", s.ID)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, image := range got {
		ids[image.ID] = true
	}
	if len(got) != 2 || !ids[pending.ID] || !ids[importing.ID] {
		t.Fatalf("filling: %+v", got)
	}
}

func TestSetImageProgress(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	s := rootSnapshotOf(t, db, ctx, sfx)
	image, err := db.CreateSnapshotImage(ctx, "platform", domain.CreateSnapshotImageInput{Name: "pg-" + sfx, OSType: "linux", Snapshot: s})
	if err != nil {
		t.Fatal(err)
	}
	p := 42
	if err := db.SetImageProgress(ctx, image.ID, &p); err != nil {
		t.Fatal(err)
	}
	if got := findImage(t, db, ctx, "platform", image.ID); got.Progress == nil || *got.Progress != 42 {
		t.Fatalf("progress %v", got.Progress)
	}
	if err := db.SetImageProgress(ctx, image.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got := findImage(t, db, ctx, "platform", image.ID); got.Progress != nil {
		t.Fatalf("progress %v", got.Progress)
	}
}

func TestImageFirmwareOfVM(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	vm := createTestVM(t, db, ctx, "platform", "fw-"+sfx)
	osType, firmware, err := db.ImageFirmwareOfVM(context.Background(), "platform", vm.ID)
	if err != nil || osType != "linux" || firmware != domain.FirmwareBIOS {
		t.Fatalf("%v %q %q", err, osType, firmware)
	}
}

// A snapshot image has no URL to download, so VMs are made from it only while its cache is ready.
func TestVMFromSnapshotImageNeedsItsCache(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	s := rootSnapshotOf(t, db, ctx, sfx)
	image, err := db.CreateSnapshotImage(ctx, "platform", domain.CreateSnapshotImageInput{Name: "cache-" + sfx, OSType: "linux", Snapshot: s})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetImageCacheState(ctx, image.ID, domain.ImageCachePending, domain.ImageCacheState{
		CacheVolume: image.CacheVolume, CacheStatus: domain.ImageCacheImporting, Status: "Ready"}); err != nil {
		t.Fatal(err)
	}
	_, err = db.CreateVirtualMachine(ctx, "platform", domain.CreateVirtualMachineInput{Name: "fromimg-" + sfx, ImageID: image.ID, MachineTypeID: "small"})
	if !errors.Is(err, ErrImageNotReady) {
		t.Fatalf("expected ErrImageNotReady, got %v", err)
	}
}

func TestCreateUploadImageIsUploading(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	project := "platform"
	image, err := db.CreateUploadImage(ctx, &project, domain.CreateUploadImageInput{
		Name: "up-" + sfx, OSType: "linux", Format: domain.ImageFormatISO, FileName: "alpine-virt.iso", VirtualSizeBytes: 60 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if image.Status != "Uploading" || image.CacheStatus != domain.ImageCachePending || image.CacheVolume != domain.ImageCacheVolumeName(image.ID) {
		t.Fatalf("state %s/%s/%q", image.Status, image.CacheStatus, image.CacheVolume)
	}
	if image.SourceKind != domain.ImageSourceUpload || image.SourceName != "alpine-virt.iso" || image.SourceURL != "" ||
		image.Format != domain.ImageFormatISO || image.Firmware != domain.FirmwareBIOS || image.Scope != "project" {
		t.Fatalf("%+v", image)
	}
	if image.VirtualSizeBytes == nil || *image.VirtualSizeBytes != 60<<20 || image.MinRootDiskBytes == nil {
		t.Fatalf("size %v / %v", image.VirtualSizeBytes, image.MinRootDiskBytes)
	}
	if _, err := db.CreateUploadImage(ctx, &project, domain.CreateUploadImageInput{Name: "UP-" + sfx, OSType: "linux", FileName: "x.img", VirtualSizeBytes: 1}); err != ErrImageNameTaken {
		t.Fatalf("same name: %v", err)
	}
	if _, err := db.CreateUploadImage(ctx, &project, domain.CreateUploadImageInput{Name: "upf-" + sfx, OSType: "linux", Format: "vmdk", FileName: "x.img", VirtualSizeBytes: 1}); err != ErrImageFormatInvalid {
		t.Fatalf("bad format: %v", err)
	}
	public, err := db.CreateUploadImage(ctx, nil, domain.CreateUploadImageInput{Name: "pup-" + sfx, OSType: "linux", FileName: "c.qcow2", VirtualSizeBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeletePublicImage(context.Background(), public.ID) })
	if public.Scope != "public" || public.Format != domain.ImageFormatDisk {
		t.Fatalf("public %+v", public)
	}
}

func TestFinishAndFailImageUpload(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	project := "platform"
	done, err := db.CreateUploadImage(ctx, &project, domain.CreateUploadImageInput{Name: "upd-" + sfx, OSType: "linux", FileName: "a.img", VirtualSizeBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	pct := 40
	if err := db.SetImageProgress(ctx, done.ID, &pct); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.FinishImageUpload(ctx, done.ID); err != nil || !ok {
		t.Fatalf("finish: %v %v", ok, err)
	}
	if got := findImage(t, db, ctx, project, done.ID); got.Status != "Importing" || got.Progress != nil {
		t.Fatalf("after finish %s %v", got.Status, got.Progress)
	}
	if ok, _ := db.FinishImageUpload(ctx, done.ID); ok {
		t.Fatal("finished twice")
	}
	if ok, _ := db.FailImageUpload(ctx, done.ID, "업로드가 끊겼습니다"); ok {
		t.Fatal("failed an upload that had finished")
	}

	broken, err := db.CreateUploadImage(ctx, &project, domain.CreateUploadImageInput{Name: "upb-" + sfx, OSType: "linux", FileName: "b.img", VirtualSizeBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := db.FailImageUpload(ctx, broken.ID, "업로드가 끊겼습니다"); err != nil || !ok {
		t.Fatalf("fail: %v %v", ok, err)
	}
	got := findImage(t, db, ctx, project, broken.ID)
	if got.Status != "Failed" || got.CacheStatus != domain.ImageCacheFailed || got.StatusMessage != "업로드가 끊겼습니다" || got.Progress != nil {
		t.Fatalf("after fail %+v", got)
	}
}

func TestVMFromISOImageIsRefused(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	size := int64(60 << 20)
	image, err := db.CreateImage(ctx, "platform", domain.CreateImageInput{Name: "iso-" + sfx, OSType: "linux", SourceURL: "https://example.com/a.iso", Format: domain.ImageFormatISO, VirtualSizeBytes: &size})
	if err != nil {
		t.Fatal(err)
	}
	if image.Format != domain.ImageFormatISO {
		t.Fatalf("format %q", image.Format)
	}
	_, err = db.CreateVirtualMachine(ctx, "platform", domain.CreateVirtualMachineInput{Name: "fromiso-" + sfx, ImageID: image.ID, MachineTypeID: "small"})
	if !errors.Is(err, ErrImageIsISO) {
		t.Fatalf("expected ErrImageIsISO, got %v", err)
	}
}

func TestImageFirmwareOfMissingVMIsNotFound(t *testing.T) {
	db, ctx, sfx := openVolumeTestDB(t)
	if _, _, err := db.ImageFirmwareOfVM(ctx, "platform", "no-such-vm-"+sfx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}
