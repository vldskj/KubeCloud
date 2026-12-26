package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// The fake store's snapshot image methods follow the Postgres store's rules.

func (s *fakeCatalogStore) CreateSnapshotImage(_ context.Context, projectID string, input domain.CreateSnapshotImageInput) (domain.Image, error) {
	if s.beforeSnapshotImage != nil {
		if err := s.beforeSnapshotImage(); err != nil {
			return domain.Image{}, err
		}
	}
	for _, image := range s.images {
		if image.ProjectID == projectID && image.Scope == "project" && strings.EqualFold(image.Name, input.Name) {
			return domain.Image{}, storepkg.ErrImageNameTaken
		}
	}
	if input.Firmware == "" {
		input.Firmware = domain.FirmwareBIOS
	}
	size := input.Snapshot.SizeBytes
	image := domain.Image{ID: projectID + "-" + input.Name, ProjectID: projectID, Name: input.Name, OSType: input.OSType, Status: "Importing",
		Scope: "project", CacheStatus: domain.ImageCachePending, SourceKind: domain.ImageSourceSnapshot, SourceSnapshotID: input.Snapshot.ID,
		SourceName: input.Snapshot.Name + " (" + input.Snapshot.VMName + ")", Format: domain.ImageFormatDisk, Firmware: input.Firmware,
		VirtualSizeBytes: &size, MinRootDiskBytes: &size}
	s.images = append(s.images, image)
	return image, nil
}

func (s *fakeCatalogStore) ListImagesFillingFrom(_ context.Context, projectID, snapshotID string) ([]domain.Image, error) {
	out := []domain.Image{}
	for _, image := range s.images {
		if image.ProjectID == projectID && image.SourceSnapshotID == snapshotID &&
			(image.CacheStatus == domain.ImageCachePending || image.CacheStatus == domain.ImageCacheImporting) {
			out = append(out, image)
		}
	}
	return out, nil
}

func (s *fakeCatalogStore) ImageFirmwareOfVM(_ context.Context, projectID, vmID string) (string, string, error) {
	if s.vmFirmwareErr != nil {
		return "", "", s.vmFirmwareErr
	}
	return s.vmImageOS, s.vmImageFirmware, nil
}

func (e *snapEnv) makeImage(t *testing.T, body string) (int, map[string]any) {
	t.Helper()
	return e.do(t, http.MethodPost, "/images", body)
}

func TestCreateImageFromRootSnapshot(t *testing.T) {
	e := newSnapEnv()
	e.stoppedVM()
	e.store.vmImageOS, e.store.vmImageFirmware = "windows", domain.FirmwareEFI
	snap := e.rootSnapshot(t, "root-1")
	e.ready(snap)
	code, body := e.makeImage(t, `{"name":"web-base","osType":"windows","source":"snapshot","snapshotId":"`+snap+`"}`)
	img, _ := body["data"].(map[string]any)
	if code != http.StatusCreated || img["sourceKind"] != "snapshot" || img["sourceSnapshotId"] != snap || img["firmware"] != "efi" || img["status"] != "Importing" {
		t.Fatalf("%d %v", code, body)
	}
}

func TestCreateImageFromVolumeSnapshotIsRefused(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	snap := e.snapshot(t, "data-01-s", vol)
	e.ready(snap)
	if code, body := e.makeImage(t, `{"name":"x","source":"snapshot","snapshotId":"`+snap+`"}`); code != http.StatusBadRequest || errCode(body) != "SNAPSHOT_NOT_ROOT_DISK" {
		t.Fatalf("%d %v", code, body)
	}
}

func TestCreateImageFromUnreadySnapshotIsRefused(t *testing.T) {
	e := newSnapEnv()
	e.stoppedVM()
	snap := e.rootSnapshot(t, "root-1")
	if code, body := e.makeImage(t, `{"name":"x","source":"snapshot","snapshotId":"`+snap+`"}`); code != http.StatusConflict || errCode(body) != "SNAPSHOT_NOT_READY" {
		t.Fatalf("%d %v", code, body)
	}
	if code, body := e.makeImage(t, `{"name":"x","source":"snapshot","snapshotId":"nope"}`); code != http.StatusNotFound || errCode(body) != "SNAPSHOT_NOT_FOUND" {
		t.Fatalf("missing: %d %v", code, body)
	}
	if code, body := e.makeImage(t, `{"name":"x","source":"disk","snapshotId":"`+snap+`"}`); code != http.StatusBadRequest || errCode(body) != "INVALID_IMAGE_SOURCE" {
		t.Fatalf("bad source: %d %v", code, body)
	}
	if code, body := e.makeImage(t, `{"name":"x","source":"vm"}`); code != http.StatusBadRequest || errCode(body) != "INVALID_IMAGE_SOURCE" {
		t.Fatalf("no vm: %d %v", code, body)
	}
}

func TestCreateImageFromRunningVMIsRefused(t *testing.T) {
	e := newSnapEnv()
	e.store.vms[0].RootDiskBytes = 10 << 30
	if code, body := e.makeImage(t, `{"name":"web-base","source":"vm","vmId":"`+testVM+`"}`); code != http.StatusConflict || errCode(body) != "VM_RUNNING" {
		t.Fatalf("%d %v", code, body)
	}
	if len(e.store.snapshots) != 0 || len(e.store.images) != 0 || len(e.prov.snaps.created) != 0 {
		t.Fatalf("left behind: %v %v", e.store.snapshots, e.store.images)
	}
}

func TestCreateImageFromVMTakesASnapshotFirst(t *testing.T) {
	e := newSnapEnv()
	e.stoppedVM()
	code, body := e.makeImage(t, `{"name":"Web Base","osType":"linux","source":"vm","vmId":"`+testVM+`"}`)
	if code != http.StatusCreated || len(e.store.snapshots) != 1 || len(e.prov.snaps.created) != 1 {
		t.Fatalf("%d %v snapshots %v", code, body, e.store.snapshots)
	}
	s := e.store.snapshots[0]
	if s.Source != domain.SnapshotSourceRootDisk || !strings.HasPrefix(s.Name, "web-base-") || len(s.Name) != len("web-base-20261224-1530") {
		t.Fatalf("snapshot %+v", s)
	}
	if body["data"].(map[string]any)["sourceSnapshotId"] != s.ID {
		t.Fatalf("image %v", body)
	}
}

func TestCreateImageFromVMRollsBackWhenImageNameTaken(t *testing.T) {
	e := newSnapEnv()
	e.stoppedVM()
	e.store.images = append(e.store.images, domain.Image{ID: "platform-web-base", ProjectID: "platform", Name: "web-base", Scope: "project"})
	if code, body := e.makeImage(t, `{"name":"WEB-BASE","source":"vm","vmId":"`+testVM+`"}`); code != http.StatusConflict || errCode(body) != "IMAGE_NAME_TAKEN" {
		t.Fatalf("%d %v", code, body)
	}
	if len(e.prov.snaps.created) != 0 || len(e.store.snapshots) != 0 {
		t.Fatalf("a snapshot was taken: %v", e.store.snapshots)
	}
}

func TestDeleteSnapshotRefusedWhileAnImageFillsFromIt(t *testing.T) {
	e := newSnapEnv()
	e.stoppedVM()
	snap := e.rootSnapshot(t, "root-1")
	e.ready(snap)
	if code, body := e.makeImage(t, `{"name":"web-base","source":"snapshot","snapshotId":"`+snap+`"}`); code != http.StatusCreated {
		t.Fatalf("%d %v", code, body)
	}
	code, body := e.do(t, http.MethodDelete, "/snapshots/"+snap, "")
	if code != http.StatusConflict || errCode(body) != "SNAPSHOT_IN_USE" || !strings.Contains(body["error"].(map[string]any)["message"].(string), "web-base") {
		t.Fatalf("%d %v", code, body)
	}
	// Filled: the snapshot can go.
	e.store.images[len(e.store.images)-1].CacheStatus = domain.ImageCacheReady
	if code, body := e.do(t, http.MethodDelete, "/snapshots/"+snap, ""); code != http.StatusNoContent && code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("after filled: %d %v", code, body)
	}
	_ = kubevirt.SnapshotReady
}

// The client gives up while the image is recorded: the snapshot taken for it is still deleted, with a context the
// request's end does not cancel.
func TestFreshSnapshotRolledBackAfterTheClientLeaves(t *testing.T) {
	e := newSnapEnv()
	e.stoppedVM()
	ctx, cancel := context.WithCancel(context.Background())
	e.store.beforeSnapshotImage = func() error {
		cancel()
		return errors.New("database went away")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/images",
		strings.NewReader(`{"name":"web-base","source":"vm","vmId":"`+testVM+`"}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code %d %s", rec.Code, rec.Body)
	}
	if len(e.prov.snaps.deleted) != 1 || e.prov.snaps.deleteCtxErrs[0] != nil {
		t.Fatalf("snapshot rollback: deleted %v, context %v", e.prov.snaps.deleted, e.prov.snaps.deleteCtxErrs)
	}
}

// Only a VM that is gone makes a BIOS image by default; a database that cannot say must not turn a UEFI disk into
// an image that boots with BIOS.
func TestImageFirmwareReadFailureIsAnError(t *testing.T) {
	e := newSnapEnv()
	e.stoppedVM()
	e.store.vmFirmwareErr = errors.New("connection reset")
	if code, body := e.makeImage(t, `{"name":"web-base","source":"vm","vmId":"`+testVM+`"}`); code != http.StatusInternalServerError {
		t.Fatalf("firmware unknown: %d %v", code, body)
	}
	if len(e.store.images) != 0 || len(e.prov.snaps.deleted) != 1 {
		t.Fatalf("images %d, snapshots deleted %v", len(e.store.images), e.prov.snaps.deleted)
	}

	e = newSnapEnv()
	e.stoppedVM()
	e.store.vmFirmwareErr = storepkg.ErrNotFound
	if code, body := e.makeImage(t, `{"name":"web-base","source":"vm","vmId":"`+testVM+`"}`); code != http.StatusCreated {
		t.Fatalf("vm gone: %d %v", code, body)
	}
}
