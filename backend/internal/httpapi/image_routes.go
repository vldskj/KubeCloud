package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/imageprobe"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// imageSourceVM asks for an image of a VM as it is now: its root disk is snapshotted first.
const imageSourceVM = "vm"

type imageRequest struct {
	Name       string `json:"name"`
	OSType     string `json:"osType"`
	Source     string `json:"source"`
	SourceURL  string `json:"sourceUrl"`
	SnapshotID string `json:"snapshotId"`
	VMID       string `json:"vmId"`
	Format     string `json:"format"`
	// An upload's file: its name, size and first bytes (base64), read by the browser before sending it.
	FileName  string `json:"fileName"`
	FileBytes int64  `json:"fileBytes"`
	Header    string `json:"header"`
}

// createImage handles an image registration request for either scope: it validates the body, reads the
// image's virtual size when a prober is configured, and stores the image through create.
// cache asks for the image to be imported into the cluster before use.
// fromSnapshot, when set, makes an image from a snapshot or a VM; upload registers an image whose file
// comes next.
func createImage(w http.ResponseWriter, r *http.Request, prober ImageProber, cache bool, create func(context.Context, domain.CreateImageInput) (domain.Image, error), fromSnapshot, upload func(imageRequest)) {
	var request imageRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
		return
	}
	switch request.Source {
	case domain.ImageSourceUpload:
		if request.SnapshotID != "" || request.VMID != "" || request.SourceURL != "" {
			writeError(w, http.StatusBadRequest, "INVALID_IMAGE_SOURCE", "an uploaded image names no url, snapshot or virtual machine")
			return
		}
		upload(request)
		return
	case "", domain.ImageSourceURL:
		if request.SnapshotID != "" || request.VMID != "" {
			writeError(w, http.StatusBadRequest, "INVALID_IMAGE_SOURCE", "a url image names no snapshot or virtual machine")
			return
		}
	case domain.ImageSourceSnapshot, imageSourceVM:
		if fromSnapshot == nil {
			writeError(w, http.StatusBadRequest, "INVALID_IMAGE_SOURCE", "public images come only from a url")
			return
		}
		if (request.Source == domain.ImageSourceSnapshot) != (request.SnapshotID != "") || (request.Source == imageSourceVM) != (request.VMID != "") {
			writeError(w, http.StatusBadRequest, "INVALID_IMAGE_SOURCE", "source snapshot needs snapshotId, source vm needs vmId, and not both")
			return
		}
		if strings.TrimSpace(request.Name) == "" {
			writeError(w, http.StatusBadRequest, "INVALID_IMAGE_REQUEST", "name is required")
			return
		}
		fromSnapshot(request)
		return
	default:
		writeError(w, http.StatusBadRequest, "INVALID_IMAGE_SOURCE", "source must be url, upload, snapshot or vm")
		return
	}
	input := domain.CreateImageInput{Name: request.Name, OSType: request.OSType, SourceURL: request.SourceURL, Cache: cache, Format: request.Format}
	if strings.TrimSpace(input.Name) == "" || strings.TrimSpace(input.SourceURL) == "" {
		writeError(w, http.StatusBadRequest, "INVALID_IMAGE_REQUEST", "name and sourceUrl are required")
		return
	}
	if input.OSType == "" {
		input.OSType = "linux"
	}
	input, err := storepkg.ValidateImageInput(input)
	switch {
	case errors.Is(err, storepkg.ErrImageSourceURLInvalid):
		writeError(w, http.StatusBadRequest, "IMAGE_SOURCE_URL_INVALID", "sourceUrl must be an http or https url")
		return
	case errors.Is(err, storepkg.ErrImageOSTypeInvalid):
		writeError(w, http.StatusBadRequest, "IMAGE_OS_TYPE_INVALID", "osType must be linux or windows")
		return
	case errors.Is(err, storepkg.ErrImageFormatInvalid):
		writeError(w, http.StatusBadRequest, "IMAGE_FORMAT_INVALID", "format must be disk or iso")
		return
	}
	if prober != nil {
		// An image that is not qcow2 still registers with an unknown size (no disk size check, no cache). A URL
		// that cannot be fetched is refused now rather than failing every VM later.
		size, err := prober.VirtualSize(r.Context(), input.SourceURL)
		switch {
		case err == nil:
			input.VirtualSizeBytes = &size
		case errors.Is(err, imageprobe.ErrBlocked):
			// Without the address, which would tell what a name inside resolves to.
			log.Printf("image %q: %v", input.Name, err)
			writeError(w, http.StatusBadRequest, "IMAGE_SOURCE_BLOCKED", "the image url leads to an internal address")
			return
		case errors.Is(err, imageprobe.ErrUnreachable):
			writeError(w, http.StatusBadRequest, "IMAGE_SOURCE_UNREACHABLE", "the image url cannot be fetched: "+err.Error())
			return
		default:
			log.Printf("image %q: virtual size unknown: %v", input.Name, err)
		}
	}
	image, err := create(r.Context(), input)
	if err != nil {
		if errors.Is(err, storepkg.ErrImageNameTaken) {
			writeError(w, http.StatusConflict, "IMAGE_NAME_TAKEN", "an image with this name already exists")
			return
		}
		log.Printf("create image %q: %v", input.Name, err)
		writeError(w, http.StatusInternalServerError, "IMAGE_CREATE_FAILED", "failed to create image")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": image})
}

// writeImageDeleteResult maps the result of deleting an image of either scope to a response.
func writeImageDeleteResult(w http.ResponseWriter, imageID string, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, storepkg.ErrImageNotFound):
		writeError(w, http.StatusNotFound, "IMAGE_NOT_FOUND", "image was not found")
	case errors.Is(err, storepkg.ErrImageInUse):
		writeError(w, http.StatusConflict, "IMAGE_IN_USE", "delete the virtual machines using this image first")
	default:
		log.Printf("delete image %s: %v", imageID, err)
		writeError(w, http.StatusInternalServerError, "IMAGE_DELETE_FAILED", "failed to delete image")
	}
}

// deleteImageCache removes a deleted image's cache. A failure is logged: the image record is already gone,
// and the cache volume only takes space.
func deleteImageCache(ctx context.Context, cache ImageCache, imageID string, deleteErr error) {
	if deleteErr != nil || cache == nil {
		return
	}
	// Not tied to the request: a client hanging up must not leave the cache behind. The reconciler also
	// sweeps caches whose image is gone.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := cache.Delete(ctx, imageID); err != nil {
		log.Printf("delete cache of image %s: %v", imageID, err)
	}
}

// createImageFromSnapshot makes a project image from a ready root disk snapshot, or from a stopped VM by first
// snapshotting its root disk. The image keeps the firmware of the image the VM was made from, since the disk
// boots only that way.
func createImageFromSnapshot(w http.ResponseWriter, r *http.Request, store Store, provisioner Provisioner, reader SnapshotStateReader, locks *vpcLocks, projectID string, request imageRequest) {
	if reader == nil {
		writeError(w, http.StatusServiceUnavailable, "SNAPSHOTS_UNAVAILABLE", "this cluster does not support snapshots")
		return
	}
	ctx := r.Context()
	// Refused before a snapshot is taken for nothing; the insert checks again.
	if taken, err := imageNameTaken(ctx, store, projectID, request.Name); err != nil {
		log.Printf("image %q: list images: %v", request.Name, err)
		writeError(w, http.StatusInternalServerError, "IMAGE_CREATE_FAILED", "failed to create image")
		return
	} else if taken {
		writeError(w, http.StatusConflict, "IMAGE_NAME_TAKEN", "an image with this name already exists")
		return
	}
	var snapshot domain.Snapshot
	fresh := request.Source == imageSourceVM
	if fresh {
		unlock, ok := lockKey(w, r, locks, "vm/"+request.VMID)
		if !ok {
			return
		}
		defer unlock()
		snapshot, ok = takeRootDiskSnapshot(w, r, store, provisioner, reader, locks, projectID, imageSnapshotName(request.Name, time.Now()), request.VMID)
		if !ok {
			return
		}
	} else {
		// The snapshot's lock keeps it from being deleted before the image is recorded as filling from it.
		unlock, ok := lockKey(w, r, locks, "snapshot/"+request.SnapshotID)
		if !ok {
			return
		}
		defer unlock()
		s, err := store.GetSnapshot(ctx, projectID, request.SnapshotID)
		if err != nil {
			writeSnapshotError(w, err)
			return
		}
		if s.Source != domain.SnapshotSourceRootDisk {
			writeError(w, http.StatusBadRequest, "SNAPSHOT_NOT_ROOT_DISK", "only a snapshot of a root disk makes an image")
			return
		}
		ready, err := snapshotReady(ctx, store, reader, s)
		if err != nil {
			log.Printf("image from snapshot %s: %v", s.ID, err)
			writeError(w, http.StatusServiceUnavailable, "SNAPSHOT_STATE_UNKNOWN", "could not tell whether the snapshot is ready; try again")
			return
		}
		if !ready {
			writeError(w, http.StatusConflict, "SNAPSHOT_NOT_READY", "the snapshot is not ready yet")
			return
		}
		snapshot = s
	}
	// The snapshot taken for this image goes again when no image is made, also when the client has left.
	rollBack := func() {
		if !fresh {
			return
		}
		cleanup := context.WithoutCancel(ctx)
		if derr := store.DeleteSnapshot(cleanup, projectID, snapshot.ID, func(s domain.Snapshot) error { return provisioner.DeleteSnapshot(cleanup, s) }); derr != nil {
			log.Printf("roll back snapshot %s: %v", snapshot.ID, derr)
		}
	}
	osType, firmware, err := store.ImageFirmwareOfVM(ctx, projectID, snapshot.VMID)
	switch {
	case errors.Is(err, storepkg.ErrNotFound):
		// The VM, or the image it was made from, is gone: nothing booted with UEFI exists without it yet.
		osType, firmware = "linux", domain.FirmwareBIOS
	case err != nil:
		log.Printf("image from snapshot %s: firmware of vm %s: %v", snapshot.ID, snapshot.VMID, err)
		rollBack()
		writeError(w, http.StatusInternalServerError, "IMAGE_CREATE_FAILED", "failed to create image")
		return
	}
	if request.OSType != "" {
		osType = request.OSType
	}
	image, err := store.CreateSnapshotImage(ctx, projectID, domain.CreateSnapshotImageInput{Name: request.Name, OSType: osType, Firmware: firmware, Snapshot: snapshot})
	if err != nil {
		rollBack()
		switch {
		case errors.Is(err, storepkg.ErrImageNameTaken):
			writeError(w, http.StatusConflict, "IMAGE_NAME_TAKEN", "an image with this name already exists")
		case errors.Is(err, storepkg.ErrImageOSTypeInvalid):
			writeError(w, http.StatusBadRequest, "IMAGE_OS_TYPE_INVALID", "osType must be linux or windows")
		default:
			log.Printf("create image %q from snapshot %s: %v", request.Name, snapshot.ID, err)
			writeError(w, http.StatusInternalServerError, "IMAGE_CREATE_FAILED", "failed to create image")
		}
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"data": image})
}

func imageNameTaken(ctx context.Context, store Store, projectID, name string) (bool, error) {
	images, err := store.ListImages(ctx, projectID)
	if err != nil {
		return false, err
	}
	name = strings.TrimSpace(name)
	for _, image := range images {
		if image.Scope == "project" && strings.EqualFold(image.Name, name) {
			return true, nil
		}
	}
	return false, nil
}

// imageSnapshotName names the snapshot taken to make an image: the image name as a snapshot name, then the
// minute it was taken, as in web-base-20261224-1530.
func imageSnapshotName(imageName string, at time.Time) string {
	var b strings.Builder
	dash := false
	for _, c := range strings.ToLower(imageName) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	base := strings.TrimRight(b.String(), "-")
	const stamp = len("-20060102-1504")
	if len(base) > 63-stamp {
		base = strings.TrimRight(base[:63-stamp], "-")
	}
	if base == "" {
		base = "image"
	}
	return base + at.Format("-20060102-1504")
}
