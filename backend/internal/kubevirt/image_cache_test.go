package kubevirt

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestImageCacheVolumeName(t *testing.T) {
	if got := domain.ImageCacheVolumeName("public-debian-12"); got != "image-public-debian-12" {
		t.Fatalf("short id: got %q", got)
	}
	long := strings.Repeat("a", 80)
	name := domain.ImageCacheVolumeName(long)
	if len(name) > 63 || !strings.HasPrefix(name, "image-") || name == domain.ImageCacheVolumeName(long+"b") {
		t.Fatalf("long ids must give distinct DNS-1123 names of at most 63 characters, got %q", name)
	}
}

func TestBuildImageCacheDataVolume(t *testing.T) {
	size := int64(3758096384) // Ubuntu 24.04: 3.5GiB
	min := domain.MinRootDiskBytes(size)
	image := domain.Image{ID: "public-noble", SourceURL: "https://example.com/noble.img", VirtualSizeBytes: &size, MinRootDiskBytes: &min}

	dv := BuildImageCacheDataVolume("fjord-vms", "kv", "ReadWriteMany", image)

	meta := dv["metadata"].(map[string]any)
	if meta["name"] != "image-public-noble" || meta["namespace"] != "fjord-vms" {
		t.Fatalf("unexpected metadata: %#v", meta)
	}
	labels := meta["labels"].(map[string]any)
	annotations := meta["annotations"].(map[string]any)
	if labels["fjord-cloud.io/role"] != "image-cache" || annotations["fjord-cloud.io/image-id"] != "public-noble" ||
		annotations["fjord-cloud.io/source-url"] != image.SourceURL || annotations["cdi.kubevirt.io/storage.bind.immediate.requested"] != "true" {
		t.Fatalf("unexpected labels %#v / annotations %#v", labels, annotations)
	}
	spec := dv["spec"].(map[string]any)
	if spec["source"].(map[string]any)["http"].(map[string]any)["url"] != image.SourceURL {
		t.Fatalf("unexpected source: %#v", spec["source"])
	}
	pvc := spec["pvc"].(map[string]any)
	if got := pvc["resources"].(map[string]any)["requests"].(map[string]any)["storage"]; got != "4Gi" {
		t.Fatalf("the cache must hold the image (3.5GiB + overhead) rounded up to whole GiB, got %v", got)
	}
	if pvc["storageClassName"] != "kv" || pvc["accessModes"].([]any)[0] != "ReadWriteMany" {
		t.Fatalf("unexpected pvc: %#v", pvc)
	}
}

func TestBuildResourcesClonesAReadyImageCache(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", CPU: 2, MemoryBytes: 2 << 30, RootDiskBytes: 10 << 30},
		Image:          domain.Image{ID: "public-noble", SourceURL: "https://example.com/noble.img", CacheVolume: "image-public-noble", CacheStatus: domain.ImageCacheReady},
	}
	source := BuildResources("fjord-vms", "kv", plan).DataVolume["spec"].(map[string]any)["source"].(map[string]any)
	pvc, ok := source["pvc"].(map[string]any)
	if !ok || pvc["name"] != "image-public-noble" || pvc["namespace"] != "fjord-vms" {
		t.Fatalf("expected a clone of the image cache, got %#v", source)
	}

	plan.Image.CacheStatus = domain.ImageCacheImporting
	source = BuildResources("fjord-vms", "kv", plan).DataVolume["spec"].(map[string]any)["source"].(map[string]any)
	if _, ok := source["http"]; !ok {
		t.Fatalf("without a ready cache the VM downloads the image, got %#v", source)
	}
}

type fakeImageCacheStore struct {
	images   []domain.Image
	states   map[string]domain.ImageCacheState
	deleted  map[string]bool // images deleted while the reconciler worked
	progress map[string]*int
	// failedUploads holds FailImageUpload's message by image.
	failedUploads map[string]string
}

func (s *fakeImageCacheStore) SetImageProgress(_ context.Context, id string, progress *int) error {
	if s.progress == nil {
		s.progress = map[string]*int{}
	}
	s.progress[id] = progress
	return nil
}

type fakeSnapState struct{ exists, ready, failed bool }

type fakeSnapshotSource map[string]fakeSnapState

func (f fakeSnapshotSource) SnapshotState(_ context.Context, _ string, id string) (bool, bool, bool, error) {
	s := f[id]
	return s.exists, s.ready, s.failed, nil
}

func (s *fakeImageCacheStore) ListImagesWithCache(context.Context) ([]domain.Image, error) {
	return s.images, nil
}

func (s *fakeImageCacheStore) SetImageCacheState(_ context.Context, id string, _ string, state domain.ImageCacheState) (bool, error) {
	if s.deleted[id] {
		return false, nil
	}
	if s.states == nil {
		s.states = map[string]domain.ImageCacheState{}
	}
	s.states[id] = state
	return true, nil
}

func (s *fakeImageCacheStore) ImageCacheVolumes(context.Context) (map[string]bool, error) {
	owned := map[string]bool{}
	for _, img := range s.images {
		if !s.deleted[img.ID] {
			owned[domain.ImageCacheVolumeName(img.ID)] = true
		}
	}
	return owned, nil
}

func cacheObject(apiVersion, kind, name, uid, sourceURL string, status map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{
			"name": name, "namespace": "fjord-vms", "uid": uid,
			"labels":      map[string]any{"fjord-cloud.io/role": "image-cache"},
			"annotations": map[string]any{"fjord-cloud.io/source-url": sourceURL},
		},
		"status": status,
	}}
}

func dataVolumeObject(id, uid, phase string) *unstructured.Unstructured {
	return cacheObject("cdi.kubevirt.io/v1beta1", "DataVolume", "image-"+id, uid, "https://example.com/"+id, map[string]any{"phase": phase})
}

func errorEvent(name, uid string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Event",
		"metadata":       map[string]any{"name": name + "." + uid, "namespace": "fjord-vms"},
		"involvedObject": map[string]any{"kind": "DataVolume", "name": name, "uid": uid},
		"type":           "Warning", "reason": "Error", "message": "Unable to connect to http data source: 404",
		"count": int64(1), "lastTimestamp": "2026-11-07T00:00:00Z",
	}}
}

func TestImageCacheReconcile(t *testing.T) {
	size := int64(117440512)
	min := domain.MinRootDiskBytes(size)
	image := func(id, status, cacheStatus string) domain.Image {
		img := domain.Image{ID: id, Status: status, CacheStatus: cacheStatus, SourceURL: "https://example.com/" + id, VirtualSizeBytes: &size, MinRootDiskBytes: &min}
		if cacheStatus != "" {
			img.CacheVolume = domain.ImageCacheVolumeName(id)
		}
		return img
	}
	store := &fakeImageCacheStore{
		images: []domain.Image{
			image("old-ready", "Ready", ""),                                // registered before caching: start a cache, stay Ready
			image("new-pending", "Importing", domain.ImageCachePending),    // just registered: start the import
			image("done", "Importing", domain.ImageCacheImporting),         // import finished
			image("broken", "Importing", domain.ImageCacheImporting),       // import keeps failing
			image("vanished", "Importing", domain.ImageCacheImporting),     // its DataVolume was deleted
			image("reregistered", "Importing", domain.ImageCacheImporting), // only old events of an earlier image
			image("stale", "Importing", domain.ImageCachePending),          // a DataVolume of an earlier image is in the way
			image("lost", "Ready", domain.ImageCacheReady),                 // its ready volume disappeared
			image("gone", "Importing", domain.ImageCachePending),           // deleted while its cache was created
		},
		deleted: map[string]bool{"gone": true},
	}
	stale := dataVolumeObject("stale", "uid-stale", "Succeeded")
	stale.SetAnnotations(map[string]string{"fjord-cloud.io/source-url": "https://example.com/an-earlier-image"})
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: "events"}:                                     "EventList",
			{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}: "DataVolumeList",
			{Version: "v1", Resource: "persistentvolumeclaims"}:                     "PersistentVolumeClaimList",
		},
		dataVolumeObject("done", "uid-done", "Succeeded"),
		dataVolumeObject("broken", "uid-broken", "ImportInProgress"),
		errorEvent("image-broken", "uid-broken"),
		dataVolumeObject("reregistered", "uid-new", "ImportInProgress"),
		errorEvent("image-reregistered", "uid-old"),
		stale,
		cacheObject("cdi.kubevirt.io/v1beta1", "DataVolume", "image-orphan", "uid-orphan", "https://example.com/orphan", nil),
	)
	applier := &recordingApplier{}
	cache := NewImageCache("fjord-vms", "kv", "ReadWriteMany", applier, NewStatusReader("fjord-vms", "kv", client), store, fakeSnapshotSource{})

	if err := cache.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	want := map[string]domain.ImageCacheState{
		"old-ready":   {CacheVolume: "image-old-ready", CacheStatus: domain.ImageCacheImporting, Status: "Ready"},
		"new-pending": {CacheVolume: "image-new-pending", CacheStatus: domain.ImageCacheImporting, Status: "Importing"},
		"done":        {CacheVolume: "image-done", CacheStatus: domain.ImageCacheReady, Status: "Ready"},
		"broken":      {CacheVolume: "image-broken", CacheStatus: domain.ImageCacheFailed, Status: "Failed", StatusMessage: "Unable to connect to http data source: 404"},
		"lost":        {CacheVolume: "image-lost", CacheStatus: domain.ImageCacheImporting, Status: "Ready"},
	}
	for id, w := range want {
		if got := store.states[id]; got != w {
			t.Errorf("%s: got %#v, want %#v", id, got, w)
		}
	}
	// Nothing to record: re-imported (vanished), still importing (reregistered: the error event belongs to
	// an earlier DataVolume), or waiting for the old DataVolume to go (stale).
	for _, id := range []string{"vanished", "reregistered", "stale"} {
		if got, written := store.states[id]; written {
			t.Errorf("%s: expected no state change, got %#v", id, got)
		}
	}

	applied := map[string]bool{}
	for _, r := range applier.resources {
		applied[r["metadata"].(map[string]any)["name"].(string)] = true
	}
	for _, name := range []string{"image-old-ready", "image-new-pending", "image-vanished", "image-lost", "image-gone"} {
		if !applied[name] {
			t.Errorf("expected %s to be imported, applied %v", name, applied)
		}
	}
	if applied["image-stale"] {
		t.Error("a stale DataVolume must be removed before importing again")
	}
	deleted := map[string]bool{}
	for _, r := range applier.deletedResources {
		deleted[r["kind"].(string)+"/"+r["metadata"].(map[string]any)["name"].(string)] = true
	}
	for _, name := range []string{"image-broken", "image-stale", "image-gone", "image-orphan"} {
		if !deleted["DataVolume/"+name] || !deleted["PersistentVolumeClaim/"+name] {
			t.Errorf("expected %s's DataVolume and volume to be deleted, deleted %v", name, deleted)
		}
	}
	if deleted["DataVolume/image-done"] || deleted["DataVolume/image-reregistered"] {
		t.Errorf("caches in use must stay, deleted %v", deleted)
	}
}

func snapshotImage(id, snapshotID, status, cacheStatus string) domain.Image {
	size := int64(10) << 30
	return domain.Image{ID: id, ProjectID: "platform", Status: status, CacheStatus: cacheStatus, CacheVolume: domain.ImageCacheVolumeName(id),
		SourceKind: domain.ImageSourceSnapshot, SourceSnapshotID: snapshotID, VirtualSizeBytes: &size, MinRootDiskBytes: &size}
}

func TestSnapshotImageCacheClonesTheSnapshot(t *testing.T) {
	dv := BuildImageCacheDataVolume("fjord-vms", "kvirt", "ReadWriteMany", snapshotImage("platform-web", "snap-1", "Importing", domain.ImageCachePending))
	spec := dv["spec"].(map[string]any)
	source := spec["source"].(map[string]any)
	snap, ok := source["snapshot"].(map[string]any)
	if !ok || snap["namespace"] != "fjord-vms" || snap["name"] != SnapshotName("snap-1") || len(source) != 1 {
		t.Fatalf("source %#v", source)
	}
	if got := spec["pvc"].(map[string]any)["resources"].(map[string]any)["requests"].(map[string]any)["storage"]; got != "10Gi" {
		t.Fatalf("a 10 GiB root disk's image cache must be 10 GiB, got %v", got)
	}
	if got := dv["metadata"].(map[string]any)["annotations"].(map[string]any)["fjord-cloud.io/source-url"]; got != "snapshot:snap-1" {
		t.Fatalf("source annotation %v", got)
	}
}

func reconcileSnapshotImages(t *testing.T, snapshots fakeSnapshotSource, images []domain.Image, objects ...runtime.Object) (*fakeImageCacheStore, *recordingApplier) {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: "events"}:                                     "EventList",
			{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}: "DataVolumeList",
			{Version: "v1", Resource: "persistentvolumeclaims"}:                     "PersistentVolumeClaimList",
		}, objects...)
	store := &fakeImageCacheStore{images: images}
	applier := &recordingApplier{}
	cache := NewImageCache("fjord-vms", "kv", "ReadWriteMany", applier, NewStatusReader("fjord-vms", "kv", client), store, snapshots)
	if err := cache.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return store, applier
}

func TestSnapshotImageWaitsForItsSnapshot(t *testing.T) {
	store, applier := reconcileSnapshotImages(t, fakeSnapshotSource{"snap-1": {exists: true}},
		[]domain.Image{snapshotImage("platform-wait", "snap-1", "Importing", domain.ImageCachePending)})
	if len(applier.resources) != 0 || len(store.states) != 0 {
		t.Fatalf("applied %v, states %v", applier.resources, store.states)
	}
}

func TestSnapshotImageFailsWhenItsSnapshotFailed(t *testing.T) {
	store, applier := reconcileSnapshotImages(t, fakeSnapshotSource{"snap-1": {exists: true, failed: true}, "snap-2": {}},
		[]domain.Image{
			snapshotImage("platform-failed", "snap-1", "Importing", domain.ImageCachePending),
			snapshotImage("platform-nosnap", "snap-2", "Importing", domain.ImageCachePending),
		})
	for _, id := range []string{"platform-failed", "platform-nosnap"} {
		if got := store.states[id]; got.Status != "Failed" || got.CacheStatus != domain.ImageCacheFailed || got.StatusMessage == "" {
			t.Errorf("%s: %#v", id, got)
		}
	}
	if len(applier.resources) != 0 {
		t.Fatalf("applied %v", applier.resources)
	}
}

func TestSnapshotImageStartsWhenItsSnapshotIsReady(t *testing.T) {
	store, applier := reconcileSnapshotImages(t, fakeSnapshotSource{"snap-1": {exists: true, ready: true}},
		[]domain.Image{snapshotImage("platform-go", "snap-1", "Importing", domain.ImageCachePending)})
	if got := store.states["platform-go"]; got.CacheStatus != domain.ImageCacheImporting || got.Status != "Importing" {
		t.Fatalf("%#v", got)
	}
	if len(applier.resources) != 1 {
		t.Fatalf("applied %v", applier.resources)
	}
}

func TestLostSnapshotImageCacheRefillsFromTheSnapshot(t *testing.T) {
	store, applier := reconcileSnapshotImages(t, fakeSnapshotSource{"snap-1": {exists: true, ready: true}},
		[]domain.Image{snapshotImage("platform-lost", "snap-1", "Ready", domain.ImageCacheReady)})
	// Importing again: VMs cannot be made from it meanwhile, as it has no URL to download instead.
	if got := store.states["platform-lost"]; got.CacheStatus != domain.ImageCacheImporting || got.Status != "Importing" {
		t.Fatalf("%#v", got)
	}
	if len(applier.resources) != 1 {
		t.Fatalf("applied %v", applier.resources)
	}
}

func TestLostSnapshotImageCacheFailsWithoutTheSnapshot(t *testing.T) {
	store, applier := reconcileSnapshotImages(t, fakeSnapshotSource{},
		[]domain.Image{snapshotImage("platform-gone", "snap-1", "Ready", domain.ImageCacheReady)})
	if got := store.states["platform-gone"]; got.Status != "Failed" || got.CacheStatus != domain.ImageCacheFailed || got.StatusMessage != "이미지 데이터가 사라졌습니다" {
		t.Fatalf("%#v", got)
	}
	if len(applier.resources) != 0 {
		t.Fatalf("applied %v", applier.resources)
	}
}

func TestImageCacheRecordsProgress(t *testing.T) {
	image := snapshotImage("platform-prog", "snap-1", "Importing", domain.ImageCacheImporting)
	dv := cacheObject("cdi.kubevirt.io/v1beta1", "DataVolume", image.CacheVolume, "uid-prog", "snapshot:snap-1",
		map[string]any{"phase": "CloneInProgress", "progress": "42.5%"})
	store, _ := reconcileSnapshotImages(t, fakeSnapshotSource{"snap-1": {exists: true, ready: true}}, []domain.Image{image}, dv)
	if p := store.progress["platform-prog"]; p == nil || *p != 42 {
		t.Fatalf("progress %v", p)
	}
	// Done: the progress is cleared.
	forty := 42
	image.Progress = &forty
	done := cacheObject("cdi.kubevirt.io/v1beta1", "DataVolume", image.CacheVolume, "uid-prog", "snapshot:snap-1", map[string]any{"phase": "Succeeded", "progress": "100.0%"})
	store, _ = reconcileSnapshotImages(t, fakeSnapshotSource{"snap-1": {exists: true, ready: true}}, []domain.Image{image}, done)
	if p, written := store.progress["platform-prog"]; !written || p != nil {
		t.Fatalf("progress after done %v (written %v)", p, written)
	}
}

func TestFailedRefillFailsASnapshotImage(t *testing.T) {
	image := snapshotImage("platform-refill", "snap-1", "Importing", domain.ImageCacheImporting)
	dv := cacheObject("cdi.kubevirt.io/v1beta1", "DataVolume", image.CacheVolume, "uid-refill", "snapshot:snap-1", map[string]any{"phase": "Failed"})
	store, _ := reconcileSnapshotImages(t, fakeSnapshotSource{"snap-1": {exists: true, ready: true}}, []domain.Image{image}, dv)
	if got := store.states["platform-refill"]; got.Status != "Failed" || got.CacheStatus != domain.ImageCacheFailed {
		t.Fatalf("%#v", got)
	}
}

// A snapshot image Ready before its cache was lost fails, not stays Ready, when the refill cannot start.
func TestSnapshotImageFailsWhenItsSnapshotFailsDuringARefill(t *testing.T) {
	image := snapshotImage("platform-refail", "snap-1", "Ready", domain.ImageCachePending)
	store, _ := reconcileSnapshotImages(t, fakeSnapshotSource{"snap-1": {exists: true, failed: true}}, []domain.Image{image})
	if got := store.states["platform-refail"]; got.Status != "Failed" || got.CacheStatus != domain.ImageCacheFailed {
		t.Fatalf("%#v", got)
	}
}

// CDI copies the target's labels and annotations to the temporary volumes of a snapshot clone
// (tmp-pvc-<uid>, tmp-source-pvc-<uid>). They are not orphan caches: deleting them restarts the clone forever.
func TestOrphanSweepLeavesCDITemporaryCloneVolumes(t *testing.T) {
	image := snapshotImage("platform-web", "snap-1", "Importing", domain.ImageCacheImporting)
	dv := cacheObject("cdi.kubevirt.io/v1beta1", "DataVolume", image.CacheVolume, "uid-dv", "snapshot:snap-1", map[string]any{"phase": "CloneInProgress"})
	tmp := cacheObject("v1", "PersistentVolumeClaim", "tmp-pvc-0f05f62f", "uid-tmp", "snapshot:snap-1", nil)
	tmpSource := cacheObject("v1", "PersistentVolumeClaim", "tmp-source-pvc-0f05f62f", "uid-tmp-source", "snapshot:snap-1", nil)
	_, applier := reconcileSnapshotImages(t, fakeSnapshotSource{"snap-1": {exists: true, ready: true}}, []domain.Image{image}, dv, tmp, tmpSource)
	if len(applier.deletedResources) != 0 {
		t.Fatalf("deleted %v", applier.deletedResources)
	}
}

func (s *fakeImageCacheStore) FailImageUpload(_ context.Context, id, message string) (bool, error) {
	if s.failedUploads == nil {
		s.failedUploads = map[string]string{}
	}
	s.failedUploads[id] = message
	return true, nil
}

type fakeUploads map[string]bool

func (f fakeUploads) Active(id string) bool { return f[id] }

func uploadImage(id, status, cacheStatus string, created time.Time) domain.Image {
	size := int64(60 << 20)
	return domain.Image{ID: id, ProjectID: "platform", Status: status, CacheStatus: cacheStatus, CacheVolume: domain.ImageCacheVolumeName(id),
		SourceKind: domain.ImageSourceUpload, SourceName: id + ".iso", VirtualSizeBytes: &size, CreatedAt: created}
}

func reconcileUploadImages(t *testing.T, uploads fakeUploads, started time.Time, images []domain.Image, objects ...runtime.Object) (*fakeImageCacheStore, *recordingApplier) {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: "events"}:                                     "EventList",
			{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}: "DataVolumeList",
			{Version: "v1", Resource: "persistentvolumeclaims"}:                     "PersistentVolumeClaimList",
		}, objects...)
	store := &fakeImageCacheStore{images: images}
	applier := &recordingApplier{}
	cache := NewImageCache("fjord-vms", "kv", "ReadWriteMany", applier, NewStatusReader("fjord-vms", "kv", client), store, fakeSnapshotSource{}).
		WithUploads(uploads, started)
	if err := cache.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return store, applier
}

func TestUploadImageCacheIsAnUploadDataVolume(t *testing.T) {
	dv := BuildImageCacheDataVolume("fjord-vms", "kvirt", "ReadWriteMany", uploadImage("platform-alpine", "Uploading", domain.ImageCachePending, time.Unix(100, 0)))
	source := dv["spec"].(map[string]any)["source"].(map[string]any)
	if upload, ok := source["upload"].(map[string]any); !ok || len(upload) != 0 || len(source) != 1 {
		t.Fatalf("source %#v", source)
	}
	if got := dv["metadata"].(map[string]any)["annotations"].(map[string]any)["fjord-cloud.io/source-url"]; got != "upload:platform-alpine:100000000000" {
		t.Fatalf("source annotation %v", got)
	}
}

func TestUploadingImageGetsItsUploadDataVolume(t *testing.T) {
	now := time.Now()
	store, applier := reconcileUploadImages(t, fakeUploads{}, now.Add(-time.Hour), []domain.Image{uploadImage("platform-new", "Uploading", domain.ImageCachePending, now)})
	if len(applier.resources) != 1 || store.states["platform-new"].CacheStatus != domain.ImageCacheImporting || store.states["platform-new"].Status != "Uploading" {
		t.Fatalf("applied %d, state %+v", len(applier.resources), store.states["platform-new"])
	}
}

func TestUploadingImageKeepsItsUploadProgress(t *testing.T) {
	now := time.Now()
	image := uploadImage("platform-up", "Uploading", domain.ImageCacheImporting, now)
	pct := 63
	image.Progress = &pct
	dv := cacheObject("cdi.kubevirt.io/v1beta1", "DataVolume", image.CacheVolume, "uid-up", imageSourceKey(image), map[string]any{"phase": "UploadReady", "progress": "N/A"})
	store, applier := reconcileUploadImages(t, fakeUploads{"platform-up": true}, now.Add(-time.Hour), []domain.Image{image}, dv)
	if _, set := store.progress["platform-up"]; set || len(store.states) != 0 || len(applier.deletedResources) != 0 || len(store.failedUploads) != 0 {
		t.Fatalf("progress %v, states %v, deleted %v, failed %v", store.progress, store.states, applier.deletedResources, store.failedUploads)
	}
}

func TestIdleUploadFails(t *testing.T) {
	started := time.Now().Add(-time.Hour)
	images := []domain.Image{
		uploadImage("platform-before-restart", "Uploading", domain.ImageCacheImporting, started.Add(-time.Minute)),
		uploadImage("platform-never-sent", "Uploading", domain.ImageCacheImporting, time.Now().Add(-11*time.Minute)),
		uploadImage("platform-just-registered", "Uploading", domain.ImageCacheImporting, time.Now().Add(-time.Minute)),
	}
	store, applier := reconcileUploadImages(t, fakeUploads{}, started, images)
	for _, id := range []string{"platform-before-restart", "platform-never-sent"} {
		if store.failedUploads[id] != "업로드가 끊겼습니다" {
			t.Fatalf("%s: failed %v", id, store.failedUploads)
		}
	}
	if _, failed := store.failedUploads["platform-just-registered"]; failed {
		t.Fatal("an upload registered a minute ago may still start")
	}
	deleted := map[string]bool{}
	for _, r := range applier.deletedResources {
		deleted[r["metadata"].(map[string]any)["name"].(string)] = true
	}
	if !deleted["image-platform-before-restart"] || !deleted["image-platform-never-sent"] || deleted["image-platform-just-registered"] {
		t.Fatalf("deleted %v", deleted)
	}
}

func TestLostUploadImageCacheFails(t *testing.T) {
	store, _ := reconcileUploadImages(t, fakeUploads{}, time.Now(), []domain.Image{uploadImage("platform-lost", "Ready", domain.ImageCacheReady, time.Now())})
	if got := store.states["platform-lost"]; got.Status != "Failed" || got.StatusMessage != "이미지 데이터가 사라졌습니다" {
		t.Fatalf("state %+v", got)
	}
}

// finishedUploadStore is a store where the upload finished after the reconciler listed the image.
type finishedUploadStore struct{ *fakeImageCacheStore }

func (finishedUploadStore) FailImageUpload(context.Context, string, string) (bool, error) {
	return false, nil
}

func TestAbandonmentLeavesAnUploadThatFinishedMeanwhile(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: "events"}:                                     "EventList",
			{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}: "DataVolumeList",
			{Version: "v1", Resource: "persistentvolumeclaims"}:                     "PersistentVolumeClaimList",
		})
	store := &fakeImageCacheStore{images: []domain.Image{uploadImage("platform-done", "Uploading", domain.ImageCacheImporting, time.Now().Add(-time.Hour))}}
	applier := &recordingApplier{}
	cache := NewImageCache("fjord-vms", "kv", "ReadWriteMany", applier, NewStatusReader("fjord-vms", "kv", client), finishedUploadStore{store}, fakeSnapshotSource{}).
		WithUploads(fakeUploads{}, time.Now())
	if err := cache.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	for _, r := range applier.deletedResources {
		if r["metadata"].(map[string]any)["name"] == "image-platform-done" {
			t.Fatal("deleted the volume of a finished upload")
		}
	}
}

func TestUploadCacheKeyIsTheRegistrations(t *testing.T) {
	first := uploadImage("platform-alpine", "Uploading", domain.ImageCachePending, time.Unix(100, 0))
	again := uploadImage("platform-alpine", "Uploading", domain.ImageCachePending, time.Unix(200, 0))
	if imageSourceKey(first) == imageSourceKey(again) {
		t.Fatal("an image registered again under the same name takes the old file's cache")
	}
}

func TestUploaderWaitsForTheVolumeToBeMade(t *testing.T) {
	// The reconciler makes the volume on its next pass, and CDI then starts an upload pod.
	if u := NewUploader("fjord-vms", nil, "https://proxy"); u.readyTimeout < 5*time.Minute {
		t.Fatalf("waits %v", u.readyTimeout)
	}
}
