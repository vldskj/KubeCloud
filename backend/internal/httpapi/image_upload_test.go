package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/imageprobe"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

func (s *fakeCatalogStore) CreateUploadImage(_ context.Context, projectID *string, input domain.CreateUploadImageInput) (domain.Image, error) {
	if input.Format == "" {
		input.Format = domain.ImageFormatDisk
	}
	if input.Format != domain.ImageFormatDisk && input.Format != domain.ImageFormatISO {
		return domain.Image{}, storepkg.ErrImageFormatInvalid
	}
	image := domain.Image{ID: "public-" + input.Name, Name: input.Name, OSType: input.OSType, Status: "Uploading", Scope: "public",
		SourceKind: domain.ImageSourceUpload, SourceName: input.FileName, Format: input.Format, VirtualSizeBytes: &input.VirtualSizeBytes,
		CacheStatus: domain.ImageCachePending}
	if projectID != nil {
		image.ID, image.ProjectID, image.Scope = *projectID+"-"+input.Name, *projectID, "project"
	}
	image.CacheVolume = domain.ImageCacheVolumeName(image.ID)
	s.images = append(s.images, image)
	return image, nil
}

// fakeImageMu guards fakeCatalogStore.images while an upload runs.
var fakeImageMu sync.Mutex

func (s *fakeCatalogStore) setImageStatus(id, from, to, message string) bool {
	fakeImageMu.Lock()
	defer fakeImageMu.Unlock()
	for i := range s.images {
		if s.images[i].ID == id && s.images[i].Status == from {
			s.images[i].Status, s.images[i].StatusMessage = to, message
			return true
		}
	}
	return false
}

func (s *fakeCatalogStore) FinishImageUpload(_ context.Context, id string) (bool, error) {
	return s.setImageStatus(id, "Uploading", "Importing", ""), nil
}

func (s *fakeCatalogStore) FailImageUpload(_ context.Context, id, message string) (bool, error) {
	return s.setImageStatus(id, "Uploading", "Failed", message), nil
}

func (s *fakeCatalogStore) SetImageProgress(_ context.Context, id string, progress *int) error {
	fakeImageMu.Lock()
	defer fakeImageMu.Unlock()
	if progress != nil {
		s.progressSeen = append(s.progressSeen, *progress)
	}
	return nil
}

// fakeUploader takes what the handler streams to CDI.
type fakeUploader struct {
	mu       sync.Mutex
	received []byte
	sendErr  error
	notReady bool
	// during runs while the body is being sent, for checks in the middle of an upload.
	during func()
}

func (u *fakeUploader) WaitUploadReady(context.Context, string) error {
	if u.notReady {
		return errors.New("upload server not ready")
	}
	return nil
}

func (u *fakeUploader) Send(_ context.Context, _ string, body io.Reader, _ int64) error {
	data, err := io.ReadAll(body)
	u.mu.Lock()
	u.received = data
	u.mu.Unlock()
	if u.during != nil {
		u.during()
	}
	if err != nil {
		return err
	}
	return u.sendErr
}

func qcow2File(virtualSize uint64, length int) []byte {
	file := make([]byte, length)
	copy(file, []byte{'Q', 'F', 'I', 0xfb})
	binary.BigEndian.PutUint64(file[24:32], virtualSize)
	for i := 32; i < length; i++ {
		file[i] = byte(i)
	}
	return file
}

type uploadFixture struct {
	store    *fakeCatalogStore
	uploader *fakeUploader
	cache    *recordingImageCache
	router   http.Handler
}

func newUploadFixture(maxBytes int64) *uploadFixture {
	// A machine type with a disk any test image fits.
	store := &fakeCatalogStore{machineTypes: []domain.MachineType{{ID: "huge", Name: "Huge", CPU: 2, MemoryBytes: 4 << 30,
		RootDiskBytes: 4 << 40, Enabled: true}}}
	f := &uploadFixture{store: store, uploader: &fakeUploader{}, cache: &recordingImageCache{}}
	f.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: f.store, ImageCache: f.cache,
		ImageUploader: f.uploader, ImageUploads: NewUploadTable(), ImageUploadMaxBytes: maxBytes})
	return f
}

func (f *uploadFixture) register(t *testing.T, path string, file []byte, extra map[string]any) (*httptest.ResponseRecorder, domain.Image) {
	t.Helper()
	header := file
	if len(header) > imageprobe.HeaderLen {
		header = header[:imageprobe.HeaderLen]
	}
	body := map[string]any{"name": "alpine", "osType": "linux", "source": "upload", "fileName": "alpine.qcow2",
		"fileBytes": len(file), "header": base64.StdEncoding.EncodeToString(header)}
	for k, v := range extra {
		body[k] = v
	}
	data, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data)))
	var resp struct {
		Data domain.Image `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec, resp.Data
}

func (f *uploadFixture) put(path string, body io.Reader, length int64) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, path, body)
	req.ContentLength = length
	req.Header.Set("Content-Type", "application/octet-stream")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

func (f *uploadFixture) image(id string) domain.Image {
	for _, image := range f.store.images {
		if image.ID == id {
			return image
		}
	}
	return domain.Image{}
}

func TestCreateUploadImage(t *testing.T) {
	f := newUploadFixture(1 << 40)
	rec, image := f.register(t, "/api/v1/projects/platform/images", qcow2File(117440512, 4096), map[string]any{"format": "disk"})
	if rec.Code != http.StatusCreated || image.Status != "Uploading" || image.SourceName != "alpine.qcow2" {
		t.Fatalf("%d %s %+v", rec.Code, rec.Body.String(), image)
	}
	if image.VirtualSizeBytes == nil || *image.VirtualSizeBytes != 117440512 {
		t.Fatalf("a qcow2 upload's size is the header's virtual size, got %v", image.VirtualSizeBytes)
	}

	iso := append([]byte{0x33, 0xc0}, make([]byte, 5000)...)
	rec, image = f.register(t, "/api/v1/admin/images", iso, map[string]any{"name": "alpine-iso", "fileName": "alpine.iso", "format": "iso"})
	if rec.Code != http.StatusCreated || image.Scope != "public" || image.Format != domain.ImageFormatISO || *image.VirtualSizeBytes != int64(len(iso)) {
		t.Fatalf("%d %s %+v", rec.Code, rec.Body.String(), image)
	}
}

func TestCreateUploadImageRefusals(t *testing.T) {
	gzip := append([]byte{0x1f, 0x8b}, make([]byte, 100)...)
	cases := []struct {
		name   string
		file   []byte
		extra  map[string]any
		status int
		code   string
	}{
		{"too large", qcow2File(1<<30, 4096), map[string]any{"fileBytes": 1 << 41}, http.StatusRequestEntityTooLarge, "IMAGE_TOO_LARGE"},
		{"compressed", gzip, nil, http.StatusBadRequest, "IMAGE_FORMAT_UNSUPPORTED"},
		{"no header", qcow2File(1<<30, 4096), map[string]any{"header": ""}, http.StatusBadRequest, "INVALID_IMAGE_REQUEST"},
		{"header not base64", qcow2File(1<<30, 4096), map[string]any{"header": "%%%"}, http.StatusBadRequest, "INVALID_IMAGE_REQUEST"},
		{"empty file", qcow2File(1<<30, 4096), map[string]any{"fileBytes": 0}, http.StatusBadRequest, "INVALID_IMAGE_REQUEST"},
		{"bad format", qcow2File(1<<30, 4096), map[string]any{"format": "vmdk"}, http.StatusBadRequest, "IMAGE_FORMAT_INVALID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUploadFixture(1 << 40)
			rec, _ := f.register(t, "/api/v1/projects/platform/images", tc.file, tc.extra)
			if rec.Code != tc.status || errorCode(t, rec) != tc.code {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestUploadStreamsTheBody(t *testing.T) {
	f := newUploadFixture(1 << 40)
	file := qcow2File(117440512, 300000)
	_, image := f.register(t, "/api/v1/projects/platform/images", file, nil)
	rec := f.put("/api/v1/projects/platform/images/"+image.ID+"/upload", bytes.NewReader(file), int64(len(file)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(f.uploader.received, file) {
		t.Fatalf("sent %d bytes, want the whole %d-byte file", len(f.uploader.received), len(file))
	}
	if got := f.image(image.ID).Status; got != "Importing" {
		t.Fatalf("after the upload: %s", got)
	}
	if len(f.store.progressSeen) == 0 {
		t.Fatal("no progress recorded")
	}
	for _, p := range f.store.progressSeen {
		if p < 0 || p > 99 {
			t.Fatalf("progress %d while uploading", p)
		}
	}
}

func TestPublicImageUpload(t *testing.T) {
	f := newUploadFixture(1 << 40)
	file := qcow2File(1<<30, 1000)
	_, image := f.register(t, "/api/v1/admin/images", file, nil)
	if rec := f.put("/api/v1/projects/platform/images/"+image.ID+"/upload", bytes.NewReader(file), int64(len(file))); rec.Code != http.StatusNotFound {
		t.Fatalf("a project route uploaded a public image: %d", rec.Code)
	}
	if rec := f.put("/api/v1/admin/images/"+image.ID+"/upload", bytes.NewReader(file), int64(len(file))); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadRefusesASecondStream(t *testing.T) {
	f := newUploadFixture(1 << 40)
	file := qcow2File(1<<30, 1000)
	_, image := f.register(t, "/api/v1/projects/platform/images", file, nil)
	path := "/api/v1/projects/platform/images/" + image.ID + "/upload"
	var second *httptest.ResponseRecorder
	f.uploader.during = func() {
		f.uploader.during = nil
		second = f.put(path, bytes.NewReader(file), int64(len(file)))
	}
	if rec := f.put(path, bytes.NewReader(file), int64(len(file))); rec.Code != http.StatusNoContent {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	if second == nil || second.Code != http.StatusConflict || errorCode(t, second) != "IMAGE_UPLOAD_BUSY" {
		t.Fatalf("second while the first ran: %v", second)
	}
	rec := f.put(path, bytes.NewReader(file), int64(len(file)))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "IMAGE_NOT_UPLOADING" {
		t.Fatalf("after it finished: %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadHeaderMismatchFails(t *testing.T) {
	f := newUploadFixture(1 << 40)
	file := qcow2File(1<<30, 1000)
	_, image := f.register(t, "/api/v1/projects/platform/images", file, nil)
	other := qcow2File(2<<30, 1000)
	rec := f.put("/api/v1/projects/platform/images/"+image.ID+"/upload", bytes.NewReader(other), int64(len(other)))
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "IMAGE_UPLOAD_MISMATCH" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if f.uploader.received != nil {
		t.Fatal("sent a file other than the one registered")
	}
	if got := f.image(image.ID); got.Status != "Failed" {
		t.Fatalf("status %s", got.Status)
	}
	if len(f.cache.deleted) != 1 || f.cache.deleted[0] != image.ID {
		t.Fatalf("cache deleted %v", f.cache.deleted)
	}
}

func TestUploadOfAnotherLengthFails(t *testing.T) {
	f := newUploadFixture(1 << 40)
	file := qcow2File(1<<30, 1000)
	_, image := f.register(t, "/api/v1/projects/platform/images", file, nil)
	rec := f.put("/api/v1/projects/platform/images/"+image.ID+"/upload", bytes.NewReader(file[:900]), 900)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "IMAGE_UPLOAD_MISMATCH" || f.image(image.ID).Status != "Failed" {
		t.Fatalf("%d %s %s", rec.Code, rec.Body.String(), f.image(image.ID).Status)
	}
}

// brokenReader stops in the middle, like a browser tab that was closed.
type brokenReader struct{ data []byte }

func (b *brokenReader) Read(p []byte) (int, error) {
	if len(b.data) == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

func TestBrokenUploadFails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    func(file []byte) io.Reader
		sendErr error
	}{
		{"browser went away", func(file []byte) io.Reader { return &brokenReader{data: file[:500]} }, nil},
		{"proxy refused", func(file []byte) io.Reader { return bytes.NewReader(file) }, errors.New("upload to image-x: 500: no space left")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUploadFixture(1 << 40)
			f.uploader.sendErr = tc.sendErr
			file := qcow2File(1<<30, 1000)
			_, image := f.register(t, "/api/v1/projects/platform/images", file, nil)
			rec := f.put("/api/v1/projects/platform/images/"+image.ID+"/upload", tc.body(file), int64(len(file)))
			if rec.Code < 400 {
				t.Fatalf("%d", rec.Code)
			}
			got := f.image(image.ID)
			if got.Status != "Failed" || got.StatusMessage != "업로드가 끊겼습니다" {
				t.Fatalf("%s %q", got.Status, got.StatusMessage)
			}
			if len(f.cache.deleted) != 1 {
				t.Fatalf("cache deleted %v", f.cache.deleted)
			}
		})
	}
}

func TestUploadWithoutRegistrationInThisProcessFails(t *testing.T) {
	f := newUploadFixture(1 << 40)
	size := int64(1000)
	// Registered before the API restarted: this process never saw its header.
	f.store.images = append(f.store.images, domain.Image{ID: "platform-old", ProjectID: "platform", Scope: "project", Status: "Uploading",
		SourceKind: domain.ImageSourceUpload, VirtualSizeBytes: &size, CacheVolume: "image-platform-old"})
	rec := f.put("/api/v1/projects/platform/images/platform-old/upload", strings.NewReader(strings.Repeat("x", 1000)), 1000)
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "IMAGE_NOT_UPLOADING" || f.image("platform-old").Status != "Failed" {
		t.Fatalf("%d %s %s", rec.Code, rec.Body.String(), f.image("platform-old").Status)
	}
}

func TestUploadTableReportsActiveStreams(t *testing.T) {
	table := NewUploadTable()
	table.Expect("a", []byte("head"), 10)
	if table.Active("a") {
		t.Fatal("registered but not streaming")
	}
	began, ok, busy := table.Begin("a")
	if !ok || busy || !table.Active("a") {
		t.Fatalf("begin: %v %v", ok, busy)
	}
	if _, _, busy := table.Begin("a"); !busy {
		t.Fatal("began twice")
	}
	table.End("a", began)
	if table.Active("a") {
		t.Fatal("still active after the end")
	}
	if _, ok, _ := table.Begin("a"); ok {
		t.Fatal("an ended upload began again")
	}
}

// finishedMeanwhileStore is a store where the upload finished between reading the image and failing it.
type finishedMeanwhileStore struct{ *fakeCatalogStore }

func (finishedMeanwhileStore) FailImageUpload(context.Context, string, string) (bool, error) {
	return false, nil
}

func TestUploadKeepsTheCacheOfAnUploadThatFinishedMeanwhile(t *testing.T) {
	f := newUploadFixture(1 << 40)
	f.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: finishedMeanwhileStore{f.store}, ImageCache: f.cache,
		ImageUploader: f.uploader, ImageUploads: NewUploadTable(), ImageUploadMaxBytes: 1 << 40})
	size := int64(1000)
	f.store.images = append(f.store.images, domain.Image{ID: "platform-done", ProjectID: "platform", Scope: "project", Status: "Uploading",
		SourceKind: domain.ImageSourceUpload, VirtualSizeBytes: &size, CacheVolume: "image-platform-done"})
	f.put("/api/v1/projects/platform/images/platform-done/upload", strings.NewReader(strings.Repeat("x", 1000)), 1000)
	if len(f.cache.deleted) != 0 {
		t.Fatalf("deleted the cache of a finished upload: %v", f.cache.deleted)
	}
}

func TestUploadTableEndKeepsANewerRegistration(t *testing.T) {
	table := NewUploadTable()
	table.Expect("a", []byte("old"), 10)
	old, _, _ := table.Begin("a")
	// The image is deleted and registered again under the same name while the old stream still runs.
	table.Expect("a", []byte("new"), 20)
	table.End("a", old)
	want, ok, busy := table.Begin("a")
	if !ok || busy || string(want.header) != "new" {
		t.Fatalf("the new registration was lost: %v %v %q", ok, busy, want.header)
	}
}

// A registration whose file never came, or whose image was deleted, is forgotten once the upload could no longer
// start: by then the image cache has failed it.
func TestUploadTableForgetsRegistrationsPastTheStartWindow(t *testing.T) {
	table := NewUploadTable()
	now := time.Now()
	table.now = func() time.Time { return now }
	table.Expect("never-sent", []byte("head"), 10)
	table.Expect("streaming", []byte("head"), 10)
	if _, ok, _ := table.Begin("streaming"); !ok {
		t.Fatal("begin")
	}
	now = now.Add(kubevirt.UploadStartWindow + time.Second)
	table.Expect("fresh", []byte("head"), 10)
	if _, left := table.expected["never-sent"]; left {
		t.Fatal("a registration past the start window is still kept")
	}
	if _, kept := table.expected["streaming"]; !kept {
		t.Fatal("the registration of a running stream was dropped")
	}
	if _, ok, _ := table.Begin("fresh"); !ok {
		t.Fatal("the new registration was dropped")
	}
}

// A small qcow2 can claim any disk size, and the claim becomes the size of the image's volume. The file limit
// does not apply to it (a 40 GB Windows disk is often a few GB of file); the largest root disk a VM may have does.
func TestRegisterUploadLimitsTheClaimedDiskToTheLargestRootDisk(t *testing.T) {
	qcow2 := func(virtualSize uint64) []byte {
		file := make([]byte, 4096)
		copy(file, []byte{'Q', 'F', 'I', 0xfb})
		binary.BigEndian.PutUint32(file[4:8], 3)
		binary.BigEndian.PutUint64(file[24:32], virtualSize)
		return file
	}
	f := newUploadFixture(1 << 30)
	f.store.machineTypes = []domain.MachineType{{ID: "large", Name: "Large", CPU: 4, MemoryBytes: 8 << 30, RootDiskBytes: 80 << 30, Enabled: true}}
	if rec, _ := f.register(t, "/api/v1/projects/platform/images", qcow2(40<<30), map[string]any{"name": "win"}); rec.Code != http.StatusCreated {
		t.Fatalf("40 GiB disk in a small file: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ := f.register(t, "/api/v1/projects/platform/images", qcow2(1<<40), map[string]any{"name": "huge"})
	if rec.Code != http.StatusRequestEntityTooLarge || errorCode(t, rec) != "IMAGE_DISK_TOO_LARGE" {
		t.Fatalf("1 TiB disk: %d %s", rec.Code, rec.Body.String())
	}
	f.store.customSettings = domain.CustomMachineTypeSettings{Enabled: true, MaxCPU: 8, MaxMemoryBytes: 16 << 30, MaxRootDiskBytes: 2 << 40}
	if rec, _ := f.register(t, "/api/v1/projects/platform/images", qcow2(1<<40), map[string]any{"name": "custom"}); rec.Code != http.StatusCreated {
		t.Fatalf("1 TiB disk with custom sizes up to 2 TiB: %d %s", rec.Code, rec.Body.String())
	}
}
