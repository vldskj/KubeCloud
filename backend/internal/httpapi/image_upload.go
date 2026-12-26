package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/imageprobe"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// ImageUploader sends an uploaded image's file into its cache DataVolume.
type ImageUploader interface {
	// WaitUploadReady waits until the DataVolume takes a file.
	WaitUploadReady(ctx context.Context, dataVolume string) error
	// Send streams size bytes of body into the DataVolume.
	Send(ctx context.Context, dataVolume string, body io.Reader, size int64) error
}

const (
	uploadBroken   = "업로드가 끊겼습니다"
	uploadMismatch = "올린 파일이 등록한 파일과 다릅니다"
	// progressEvery is how often an upload's progress is written to the database.
	progressEvery = 2 * time.Second
)

// expectedUpload is what a registration told about the file that follows: its first bytes and its size.
type expectedUpload struct {
	header []byte
	size   int64
	seq    uint64 // which registration, when an image is registered again under the same ID
	at     time.Time
}

// UploadTable remembers the uploads this process registered and which of them are being streamed. The API
// runs as a single replica, so an upload registered elsewhere, or before a restart, is not in it.
type UploadTable struct {
	mu       sync.Mutex
	expected map[string]expectedUpload
	active   map[string]bool
	seq      uint64
	now      func() time.Time
}

func NewUploadTable() *UploadTable {
	return &UploadTable{expected: map[string]expectedUpload{}, active: map[string]bool{}, now: time.Now}
}

// Expect records a registered upload's file.
func (t *UploadTable) Expect(imageID string, header []byte, size int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	// A file that has not come by the end of the start window never will: the image cache has failed it, or the
	// image was deleted.
	for id, want := range t.expected {
		if !t.active[id] && now.Sub(want.at) > kubevirt.UploadStartWindow {
			delete(t.expected, id)
		}
	}
	t.seq++
	t.expected[imageID] = expectedUpload{header: header, size: size, seq: t.seq, at: now}
}

// Begin starts streaming an upload. ok is false when this process did not register it, busy when it is
// already being streamed.
func (t *UploadTable) Begin(imageID string) (want expectedUpload, ok bool, busy bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active[imageID] {
		return expectedUpload{}, false, true
	}
	want, ok = t.expected[imageID]
	if ok {
		t.active[imageID] = true
	}
	return want, ok, false
}

// End forgets the upload began as want once its stream is over, whether it succeeded or not: it is never
// streamed again. A registration made meanwhile under the same ID stays.
func (t *UploadTable) End(imageID string, want expectedUpload) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.active, imageID)
	if t.expected[imageID].seq == want.seq {
		delete(t.expected, imageID)
	}
}

// Active reports whether an upload is being streamed now.
func (t *UploadTable) Active(imageID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[imageID]
}

// registerUpload stores an image whose file the browser sends next. projectID nil registers a public image.
func registerUpload(w http.ResponseWriter, r *http.Request, deps Dependencies, store Store, projectID *string, request imageRequest) {
	if deps.ImageUploader == nil || deps.ImageUploads == nil {
		writeError(w, http.StatusServiceUnavailable, "IMAGE_UPLOAD_UNAVAILABLE", "image uploads need the cluster")
		return
	}
	header, err := base64.StdEncoding.DecodeString(request.Header)
	if strings.TrimSpace(request.Name) == "" || strings.TrimSpace(request.FileName) == "" || request.FileBytes <= 0 || err != nil ||
		len(header) == 0 || int64(len(header)) != min(request.FileBytes, imageprobe.HeaderLen) {
		writeError(w, http.StatusBadRequest, "INVALID_IMAGE_REQUEST", "name, fileName, fileBytes and the file's first bytes (header) are required")
		return
	}
	if deps.ImageUploadMaxBytes > 0 && request.FileBytes > deps.ImageUploadMaxBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "IMAGE_TOO_LARGE", "the file is larger than uploads may be")
		return
	}
	size, err := imageprobe.ReadHeader(header, request.FileBytes)
	if err != nil {
		writeError(w, http.StatusBadRequest, "IMAGE_FORMAT_UNSUPPORTED", "upload qcow2, raw or iso files")
		return
	}
	// The disk a qcow2 claims becomes the size of the image's volume, whatever the file's own size: it may be
	// no larger than a VM's root disk may be, since no VM could be made from it otherwise.
	largest, err := largestRootDiskBytes(r.Context(), store)
	if err != nil {
		log.Printf("register upload %q: root disk sizes: %v", request.Name, err)
		writeError(w, http.StatusInternalServerError, "IMAGE_CREATE_FAILED", "failed to create image")
		return
	}
	if domain.ImageCacheBytes(domain.MinRootDiskBytes(size)) > largest {
		writeError(w, http.StatusRequestEntityTooLarge, "IMAGE_DISK_TOO_LARGE", "the image's disk is larger than a VM's root disk may be")
		return
	}
	if request.OSType == "" {
		request.OSType = "linux"
	}
	image, err := store.CreateUploadImage(r.Context(), projectID, domain.CreateUploadImageInput{
		Name: request.Name, OSType: request.OSType, Format: request.Format, FileName: request.FileName, VirtualSizeBytes: size})
	switch {
	case err == nil:
	case errors.Is(err, storepkg.ErrImageNameTaken):
		writeError(w, http.StatusConflict, "IMAGE_NAME_TAKEN", "an image with this name already exists")
		return
	case errors.Is(err, storepkg.ErrImageOSTypeInvalid):
		writeError(w, http.StatusBadRequest, "IMAGE_OS_TYPE_INVALID", "osType must be linux or windows")
		return
	case errors.Is(err, storepkg.ErrImageFormatInvalid):
		writeError(w, http.StatusBadRequest, "IMAGE_FORMAT_INVALID", "format must be disk or iso")
		return
	default:
		log.Printf("register upload %q: %v", request.Name, err)
		writeError(w, http.StatusInternalServerError, "IMAGE_CREATE_FAILED", "failed to create image")
		return
	}
	deps.ImageUploads.Expect(image.ID, header, request.FileBytes)
	writeJSON(w, http.StatusCreated, map[string]any{"data": image})
}

// receiveUpload streams a registered upload's file to CDI. list returns the images of the route's scope.
func receiveUpload(w http.ResponseWriter, r *http.Request, deps Dependencies, store Store, list func(context.Context) ([]domain.Image, error), scope string) {
	if deps.ImageUploader == nil || deps.ImageUploads == nil {
		writeError(w, http.StatusServiceUnavailable, "IMAGE_UPLOAD_UNAVAILABLE", "image uploads need the cluster")
		return
	}
	imageID := chi.URLParam(r, "imageID")
	images, err := list(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "IMAGES_UNAVAILABLE", "failed to list images")
		return
	}
	var image *domain.Image
	for i := range images {
		if images[i].ID == imageID && images[i].Scope == scope {
			image = &images[i]
		}
	}
	if image == nil {
		writeError(w, http.StatusNotFound, "IMAGE_NOT_FOUND", "image was not found")
		return
	}
	if image.Status != "Uploading" || image.SourceKind != domain.ImageSourceUpload {
		writeError(w, http.StatusConflict, "IMAGE_NOT_UPLOADING", "this image takes no upload; delete it and register it again")
		return
	}
	want, ok, busy := deps.ImageUploads.Begin(imageID)
	if busy {
		writeError(w, http.StatusConflict, "IMAGE_UPLOAD_BUSY", "this image is already being uploaded")
		return
	}
	// Recording the outcome must not depend on the browser staying connected.
	ctx := context.WithoutCancel(r.Context())
	fail := func(message string) {
		failed, err := store.FailImageUpload(ctx, imageID, message)
		if err != nil {
			log.Printf("upload %s: record failure: %v", imageID, err)
		}
		if failed {
			// Otherwise the upload is no longer Uploading: another stream finished it meanwhile.
			deleteImageCache(ctx, deps.ImageCache, imageID, nil)
		}
	}
	if !ok {
		// Registered before this process started: its header is gone and so is its stream.
		fail(uploadBroken)
		writeError(w, http.StatusConflict, "IMAGE_NOT_UPLOADING", "this upload was cut off; delete the image and register it again")
		return
	}
	defer deps.ImageUploads.End(imageID, want)

	if r.ContentLength >= 0 && r.ContentLength != want.size {
		fail(uploadMismatch)
		writeError(w, http.StatusBadRequest, "IMAGE_UPLOAD_MISMATCH", "the file is not the one registered")
		return
	}
	head := make([]byte, len(want.header))
	if _, err := io.ReadFull(r.Body, head); err != nil {
		fail(uploadBroken)
		writeError(w, http.StatusBadRequest, "IMAGE_UPLOAD_BROKEN", "the upload broke off")
		return
	}
	if !bytes.Equal(head, want.header) {
		fail(uploadMismatch)
		writeError(w, http.StatusBadRequest, "IMAGE_UPLOAD_MISMATCH", "the file is not the one registered")
		return
	}
	if err := deps.ImageUploader.WaitUploadReady(r.Context(), image.CacheVolume); err != nil {
		log.Printf("upload %s: %v", imageID, err)
		fail(uploadBroken)
		writeError(w, http.StatusServiceUnavailable, "IMAGE_UPLOAD_FAILED", "the cluster did not get ready for the file")
		return
	}
	counter := &progressReader{reader: io.MultiReader(bytes.NewReader(head), r.Body), size: want.size, report: func(percent int) {
		if err := store.SetImageProgress(ctx, imageID, &percent); err != nil {
			log.Printf("upload %s: progress: %v", imageID, err)
		}
	}}
	if err := deps.ImageUploader.Send(r.Context(), image.CacheVolume, counter, want.size); err != nil || counter.sent != want.size {
		log.Printf("upload %s: sent %d of %d bytes: %v", imageID, counter.sent, want.size, err)
		fail(uploadBroken)
		writeError(w, http.StatusBadGateway, "IMAGE_UPLOAD_FAILED", "the upload broke off")
		return
	}
	if _, err := store.FinishImageUpload(ctx, imageID); err != nil {
		log.Printf("upload %s: record finish: %v", imageID, err)
	}
	w.WriteHeader(http.StatusNoContent)
}

// progressReader counts what passes through it and reports the share sent, at most every progressEvery.
// It stays below 100 until the cluster has the whole file.
type progressReader struct {
	reader   io.Reader
	size     int64
	sent     int64
	reported time.Time
	report   func(percent int)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.reader.Read(b)
	p.sent += int64(n)
	if n > 0 && time.Since(p.reported) >= progressEvery {
		p.reported = time.Now()
		p.report(int(min(p.sent*100/p.size, 99)))
	}
	return n, err
}

// largestRootDiskBytes is the largest root disk a VM may get: that of the largest machine type users may pick,
// or the custom size limit when custom sizes are on.
func largestRootDiskBytes(ctx context.Context, store Store) (int64, error) {
	types, err := store.ListMachineTypes(ctx)
	if err != nil {
		return 0, err
	}
	var largest int64
	for _, machineType := range types {
		largest = max(largest, machineType.RootDiskBytes)
	}
	custom, err := store.GetCustomMachineTypeSettings(ctx)
	if err != nil {
		return 0, err
	}
	if custom.Enabled {
		largest = max(largest, custom.MaxRootDiskBytes)
	}
	return largest, nil
}
