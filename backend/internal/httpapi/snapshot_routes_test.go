package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// The fake store's snapshot methods follow the Postgres store's rules.

func (s *fakeCatalogStore) CreateSnapshot(_ context.Context, projectID string, name string, v domain.Volume) (domain.Snapshot, error) {
	name = strings.TrimSpace(name)
	if storepkg.ValidateVolumeInput(domain.CreateVolumeInput{Name: name, SizeGiB: 1}) != nil {
		return domain.Snapshot{}, storepkg.ErrSnapshotNameInvalid
	}
	for _, sn := range s.snapshots {
		if sn.ProjectID == projectID && sn.Name == name {
			return domain.Snapshot{}, storepkg.ErrSnapshotNameTaken
		}
	}
	sn := domain.Snapshot{ID: projectID + "-" + name + "-s", ProjectID: projectID, Name: name, VolumeID: v.ID, VolumeName: v.Name, SizeBytes: v.SizeBytes, CreatedAt: time.Now()}
	s.snapshots = append(s.snapshots, sn)
	return sn, nil
}

func (s *fakeCatalogStore) listSnapshots(keep func(domain.Snapshot) bool) []domain.Snapshot {
	out := []domain.Snapshot{}
	for _, sn := range s.snapshots {
		if keep(sn) {
			out = append(out, sn)
		}
	}
	return out
}

func (s *fakeCatalogStore) ListSnapshots(_ context.Context, projectID string) ([]domain.Snapshot, error) {
	return s.listSnapshots(func(sn domain.Snapshot) bool { return sn.ProjectID == projectID }), nil
}

func (s *fakeCatalogStore) ListSnapshotsOfVolume(_ context.Context, projectID string, volumeID string) ([]domain.Snapshot, error) {
	return s.listSnapshots(func(sn domain.Snapshot) bool { return sn.ProjectID == projectID && sn.VolumeID == volumeID }), nil
}

func (s *fakeCatalogStore) ListUnreadySnapshotsOfVolumes(_ context.Context, projectID string, volumeIDs []string) ([]domain.Snapshot, error) {
	want := map[string]bool{}
	for _, id := range volumeIDs {
		want[id] = true
	}
	return s.listSnapshots(func(sn domain.Snapshot) bool {
		return sn.ProjectID == projectID && want[sn.VolumeID] && sn.ReadyAt == nil
	}), nil
}

func (s *fakeCatalogStore) GetSnapshot(_ context.Context, projectID string, id string) (domain.Snapshot, error) {
	for _, sn := range s.snapshots {
		if sn.ProjectID == projectID && sn.ID == id {
			return sn, nil
		}
	}
	return domain.Snapshot{}, storepkg.ErrSnapshotNotFound
}

func (s *fakeCatalogStore) MarkSnapshotReady(_ context.Context, id string) error {
	for i := range s.snapshots {
		if s.snapshots[i].ID == id && s.snapshots[i].ReadyAt == nil {
			now := time.Now()
			s.snapshots[i].ReadyAt = &now
		}
	}
	return nil
}

func (s *fakeCatalogStore) DeleteSnapshot(_ context.Context, projectID string, id string, clusterDelete func(domain.Snapshot) error) error {
	for i, sn := range s.snapshots {
		if sn.ProjectID == projectID && sn.ID == id {
			if err := clusterDelete(sn); err != nil {
				return err
			}
			s.snapshots = append(s.snapshots[:i], s.snapshots[i+1:]...)
			return nil
		}
	}
	return storepkg.ErrSnapshotNotFound
}

func (s *fakeCatalogStore) CreateVolumeFromSnapshot(ctx context.Context, projectID string, name string, sn domain.Snapshot) (domain.Volume, error) {
	v, err := s.CreateVolume(ctx, projectID, domain.CreateVolumeInput{Name: name, SizeGiB: 1})
	if err != nil {
		return v, err
	}
	i := s.findVolume(projectID, v.ID)
	s.volumes[i].SizeBytes, s.volumes[i].SourceSnapshotID = sn.SizeBytes, sn.ID
	return s.volumes[i], nil
}

func (s *fakeCatalogStore) ListVolumesFromSnapshot(_ context.Context, projectID string, snapshotID string) ([]domain.Volume, error) {
	out := []domain.Volume{}
	for _, v := range s.volumes {
		if v.ProjectID == projectID && v.SourceSnapshotID == snapshotID {
			out = append(out, v)
		}
	}
	return out, nil
}

func (s *fakeCatalogStore) ListVolumesOfVM(_ context.Context, projectID string, vmID string) ([]domain.Volume, error) {
	out := []domain.Volume{}
	for _, v := range s.volumes {
		if v.ProjectID == projectID && v.VMID == vmID {
			out = append(out, v)
		}
	}
	return out, nil
}

type snapshotCalls struct {
	created, deleted []string
	createErr        error
	deleteCtxErrs    []error // the state of each DeleteSnapshot's context
}

func (p *recordingProvisioner) CreateSnapshot(_ context.Context, s domain.Snapshot) error {
	p.creating()
	p.snaps.created = append(p.snaps.created, s.ID)
	return p.snaps.createErr
}

func (p *recordingProvisioner) DeleteSnapshot(ctx context.Context, s domain.Snapshot) error {
	p.snaps.deleted = append(p.snaps.deleted, s.ID)
	p.snaps.deleteCtxErrs = append(p.snaps.deleteCtxErrs, ctx.Err())
	return p.deleteErr
}

// fakeSnapshotReader answers snapshot states from a map, unknown ones as Creating.
type fakeSnapshotReader struct {
	states   map[string]kubevirt.SnapshotState
	halted   map[string]bool
	roots    map[string]kubevirt.RootDiskState // missing VMs read as a ready root disk
	missing  map[string]bool                   // VMs gone from the cluster
	err      error                             // SnapshotStates fails with it
	reads    int
	unserved bool
}

func (f *fakeSnapshotReader) SnapshotStates(_ context.Context, snapshots []domain.Snapshot) (map[string]kubevirt.SnapshotState, error) {
	f.reads++
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]kubevirt.SnapshotState{}
	for _, s := range snapshots {
		if st, ok := f.states[s.ID]; ok {
			out[s.ID] = st
		} else {
			out[s.ID] = kubevirt.SnapshotState{Status: kubevirt.SnapshotCreating}
		}
	}
	return out, nil
}

func (f *fakeSnapshotReader) VirtualMachineHalted(_ context.Context, vmID string) (bool, error) {
	return f.halted[vmID], nil
}

func (f *fakeSnapshotReader) SnapshotsSupported(context.Context) (bool, error) {
	return !f.unserved, nil
}

type snapEnv struct {
	*volumeEnv
	snaps *fakeSnapshotReader
}

func newSnapEnv() *snapEnv {
	e := &snapEnv{
		volumeEnv: &volumeEnv{
			store:  &fakeCatalogStore{vms: []domain.VirtualMachine{{ID: "platform-web-01", ProjectID: "platform", Name: "web-01"}}},
			prov:   &recordingProvisioner{},
			states: fakeVolumeStates{},
		},
		snaps: &fakeSnapshotReader{states: map[string]kubevirt.SnapshotState{}, halted: map[string]bool{}},
	}
	e.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: e.store, Provisioner: e.prov,
		VolumeStateReader: e.states, SnapshotStateReader: e.snaps})
	return e
}

// volume makes a detached volume of 1 GiB that the cluster reports available.
func (e *snapEnv) volume(t *testing.T, name string) string {
	t.Helper()
	code, body := e.do(t, http.MethodPost, "/volumes", `{"name":"`+name+`","sizeGiB":1}`)
	if code != http.StatusCreated {
		t.Fatalf("create volume: %d %v", code, body)
	}
	id := body["data"].(map[string]any)["id"].(string)
	e.states[id] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	return id
}

func (e *snapEnv) snapshot(t *testing.T, name, volumeID string) string {
	t.Helper()
	code, body := e.do(t, http.MethodPost, "/snapshots", `{"name":"`+name+`","volumeId":"`+volumeID+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create snapshot: %d %v", code, body)
	}
	return body["data"].(map[string]any)["id"].(string)
}

func (e *snapEnv) ready(id string) {
	e.snaps.states[id] = kubevirt.SnapshotState{Status: kubevirt.SnapshotReady, StoredBytes: 123}
}

func TestSnapshotRoutesHappyPath(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	code, body := e.do(t, http.MethodPost, "/snapshots", `{"name":"snap-01","volumeId":"`+vol+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, body)
	}
	snap := body["data"].(map[string]any)
	id := snap["id"].(string)
	if snap["status"] != "Creating" || snap["volumeId"] != vol || snap["volumeName"] != "data-01" || snap["sizeBytes"] != float64(1<<30) {
		t.Fatalf("created %v", snap)
	}
	if len(e.prov.snaps.created) != 1 || e.prov.snaps.created[0] != id {
		t.Fatalf("cluster calls %+v", e.prov.snaps)
	}
	e.ready(id)
	code, body = e.do(t, http.MethodGet, "/snapshots", "")
	list := body["data"].([]any)
	if code != http.StatusOK || len(list) != 1 || list[0].(map[string]any)["status"] != "Ready" || list[0].(map[string]any)["storedBytes"] != float64(123) {
		t.Fatalf("list: %d %v", code, body)
	}
	if got, _ := e.store.GetSnapshot(context.Background(), "platform", id); got.ReadyAt == nil {
		t.Fatal("seeing it ready should record ready_at")
	}
	if code, body = e.do(t, http.MethodGet, "/snapshots/"+id, ""); code != http.StatusOK || body["data"].(map[string]any)["name"] != "snap-01" {
		t.Fatalf("get: %d %v", code, body)
	}
	if code, body = e.do(t, http.MethodGet, "/snapshots/nope", ""); code != http.StatusNotFound || errCode(body) != "SNAPSHOT_NOT_FOUND" {
		t.Fatalf("get missing: %d %v", code, body)
	}
	if code, body = e.do(t, http.MethodDelete, "/snapshots/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d %v", code, body)
	}
	if len(e.prov.snaps.deleted) != 1 || len(e.store.snapshots) != 0 {
		t.Fatalf("after delete: %+v %+v", e.prov.snaps, e.store.snapshots)
	}
}

func TestSnapshotRefusesVolumeOnRunningVM(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	if code, body := e.do(t, http.MethodPost, "/volumes/"+vol+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusNoContent {
		t.Fatalf("attach: %d %v", code, body)
	}
	e.states[vol] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	code, body := e.do(t, http.MethodPost, "/snapshots", `{"name":"snap-01","volumeId":"`+vol+`"}`)
	if code != http.StatusConflict || errCode(body) != "VOLUME_IN_USE" {
		t.Fatalf("running VM: %d %v", code, body)
	}
	e.snaps.halted["platform-web-01"] = true
	if code, body = e.do(t, http.MethodPost, "/snapshots", `{"name":"snap-01","volumeId":"`+vol+`"}`); code != http.StatusCreated {
		t.Fatalf("stopped VM: %d %v", code, body)
	}
	if code, body = e.do(t, http.MethodPost, "/snapshots", `{"name":"snap-01","volumeId":"`+vol+`"}`); code != http.StatusConflict || errCode(body) != "SNAPSHOT_NAME_TAKEN" {
		t.Fatalf("same name: %d %v", code, body)
	}
	if code, body = e.do(t, http.MethodPost, "/snapshots", `{"name":"Bad_Name","volumeId":"`+vol+`"}`); code != http.StatusBadRequest || errCode(body) != "INVALID_SNAPSHOT_NAME" {
		t.Fatalf("bad name: %d %v", code, body)
	}
	busy := e.volume(t, "busy-01")
	e.states[busy] = kubevirt.VolumeState{Status: kubevirt.VolumeCreating}
	if code, body = e.do(t, http.MethodPost, "/snapshots", `{"name":"snap-02","volumeId":"`+busy+`"}`); code != http.StatusConflict || errCode(body) != "VOLUME_IN_USE" {
		t.Fatalf("creating volume: %d %v", code, body)
	}
	if code, body = e.do(t, http.MethodPost, "/snapshots", `{"name":"snap-03","volumeId":"nope"}`); code != http.StatusNotFound || errCode(body) != "VOLUME_NOT_FOUND" {
		t.Fatalf("unknown volume: %d %v", code, body)
	}
}

func TestCreateSnapshotRollsBackOnClusterFailure(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	e.prov.snaps.createErr = errors.New("no snapshot class")
	code, body := e.do(t, http.MethodPost, "/snapshots", `{"name":"snap-01","volumeId":"`+vol+`"}`)
	if code != http.StatusBadGateway || errCode(body) != "SNAPSHOT_PROVISION_FAILED" {
		t.Fatalf("got %d %v", code, body)
	}
	if len(e.store.snapshots) != 0 {
		t.Fatalf("row left behind: %+v", e.store.snapshots)
	}
}

func TestStartGuardedBySnapshot(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	if code, _ := e.do(t, http.MethodPost, "/volumes/"+vol+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusNoContent {
		t.Fatal("attach")
	}
	e.states[vol] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	e.snaps.halted["platform-web-01"] = true
	id := e.snapshot(t, "snap-01", vol)

	code, body := e.do(t, http.MethodPost, "/vms/platform-web-01/start", "")
	if code != http.StatusConflict || errCode(body) != "SNAPSHOT_IN_PROGRESS" || len(e.prov.startedVMs) != 0 {
		t.Fatalf("start while copying: %d %v", code, body)
	}
	e.snaps.err = errors.New("api server down")
	if code, body = e.do(t, http.MethodPost, "/vms/platform-web-01/start", ""); code != http.StatusServiceUnavailable || errCode(body) != "SNAPSHOT_STATE_UNKNOWN" {
		t.Fatalf("start with unknown state: %d %v", code, body)
	}
	e.snaps.err = nil
	e.ready(id)
	if code, body = e.do(t, http.MethodPost, "/vms/platform-web-01/start", ""); code != http.StatusAccepted {
		t.Fatalf("start after ready: %d %v", code, body)
	}
	// Once seen ready, the snapshot is no longer asked about: a cluster read failure does not block the VM.
	e.snaps.err = errors.New("api server down")
	if code, body = e.do(t, http.MethodPost, "/vms/platform-web-01/start", ""); code != http.StatusAccepted {
		t.Fatalf("start with a done snapshot and cluster down: %d %v", code, body)
	}
}

func TestAttachAndDeleteGuardedBySnapshot(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	id := e.snapshot(t, "snap-01", vol)
	code, body := e.do(t, http.MethodPost, "/volumes/"+vol+"/attach", `{"vmId":"platform-web-01"}`)
	if code != http.StatusConflict || errCode(body) != "SNAPSHOT_IN_PROGRESS" || len(e.prov.volumes.attached) != 0 {
		t.Fatalf("attach while copying: %d %v", code, body)
	}
	if code, body = e.do(t, http.MethodDelete, "/volumes/"+vol, ""); code != http.StatusConflict || errCode(body) != "SNAPSHOT_IN_PROGRESS" {
		t.Fatalf("delete while copying: %d %v", code, body)
	}
	e.ready(id)
	if code, body = e.do(t, http.MethodPost, "/volumes/"+vol+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusNoContent {
		t.Fatalf("attach after ready: %d %v", code, body)
	}
}

func TestCreateVolumeFromSnapshotRules(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	id := e.snapshot(t, "snap-01", vol)
	code, body := e.do(t, http.MethodPost, "/volumes", `{"name":"restored","snapshotId":"`+id+`"}`)
	if code != http.StatusConflict || errCode(body) != "SNAPSHOT_NOT_READY" {
		t.Fatalf("not ready: %d %v", code, body)
	}
	e.ready(id)
	if code, body = e.do(t, http.MethodPost, "/volumes", `{"name":"restored","sizeGiB":2,"snapshotId":"`+id+`"}`); code != http.StatusBadRequest || errCode(body) != "SNAPSHOT_SIZE_FIXED" {
		t.Fatalf("other size: %d %v", code, body)
	}
	if code, body = e.do(t, http.MethodPost, "/volumes", `{"name":"restored","snapshotId":"nope"}`); code != http.StatusNotFound || errCode(body) != "SNAPSHOT_NOT_FOUND" {
		t.Fatalf("unknown snapshot: %d %v", code, body)
	}
	code, body = e.do(t, http.MethodPost, "/volumes", `{"name":"restored","sizeGiB":1,"snapshotId":"`+id+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("same size: %d %v", code, body)
	}
	made := body["data"].(map[string]any)
	if made["sourceSnapshotId"] != id || made["sizeBytes"] != float64(1<<30) {
		t.Fatalf("made %v", made)
	}
	if code, body = e.do(t, http.MethodPost, "/volumes", `{"name":"restored-2","snapshotId":"`+id+`"}`); code != http.StatusCreated {
		t.Fatalf("no size: %d %v", code, body)
	}
	last := e.prov.volumes.created[len(e.prov.volumes.created)-1]
	if v, _ := e.store.GetVolume(context.Background(), "platform", last); v.SourceSnapshotID != id {
		t.Fatalf("cluster got a volume without its snapshot: %+v", v)
	}
}

func TestCreateVolumeFromSnapshotOfDeletedVolume(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	id := e.snapshot(t, "snap-01", vol)
	e.ready(id)
	if code, body := e.do(t, http.MethodDelete, "/volumes/"+vol, ""); code != http.StatusNoContent {
		t.Fatalf("delete source: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodGet, "/snapshots/"+id, ""); code != http.StatusOK || body["data"].(map[string]any)["volumeName"] != "data-01" {
		t.Fatalf("snapshot after source deleted: %d %v", code, body)
	}
	if code, body := e.do(t, http.MethodPost, "/volumes", `{"name":"restored","snapshotId":"`+id+`"}`); code != http.StatusCreated {
		t.Fatalf("restore: %d %v", code, body)
	}
}

func TestDeleteSnapshotRefusedWhileVolumeCreating(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	id := e.snapshot(t, "snap-01", vol)
	e.ready(id)
	_, body := e.do(t, http.MethodPost, "/volumes", `{"name":"restored","snapshotId":"`+id+`"}`)
	restored := body["data"].(map[string]any)["id"].(string)
	e.states[restored] = kubevirt.VolumeState{Status: kubevirt.VolumeCreating}
	code, body := e.do(t, http.MethodDelete, "/snapshots/"+id, "")
	if code != http.StatusConflict || errCode(body) != "SNAPSHOT_IN_USE" || len(e.prov.snaps.deleted) != 0 {
		t.Fatalf("delete while restoring: %d %v", code, body)
	}
	e.states[restored] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	if code, body = e.do(t, http.MethodDelete, "/snapshots/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("delete after restore: %d %v", code, body)
	}
}

func TestDeleteMissingSnapshot(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	id := e.snapshot(t, "snap-01", vol)
	e.snaps.states[id] = kubevirt.SnapshotState{Status: kubevirt.SnapshotMissing}
	if code, body := e.do(t, http.MethodDelete, "/snapshots/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("delete missing: %d %v", code, body)
	}
}

func TestSnapshotsUnavailableWithoutReader(t *testing.T) {
	e := newVolumeEnv()
	if code, body := e.do(t, http.MethodGet, "/snapshots", ""); code != http.StatusServiceUnavailable || errCode(body) != "SNAPSHOTS_UNAVAILABLE" {
		t.Fatalf("list without reader: %d %v", code, body)
	}
	_, health := e.get(t, "/api/v1/health")
	if health["snapshots"] != false {
		t.Fatalf("health without reader: %v", health)
	}
	s := newSnapEnv()
	if _, health = s.get(t, "/api/v1/health"); health["snapshots"] != true {
		t.Fatalf("health with reader: %v", health)
	}
	s.snaps.unserved = true
	if _, health = s.get(t, "/api/v1/health"); health["snapshots"] != false {
		t.Fatalf("health on a cluster without snapshots: %v", health)
	}
	vol := s.volume(t, "data-01")
	if code, body := s.do(t, http.MethodPost, "/snapshots", `{"name":"snap-01","volumeId":"`+vol+`"}`); code != http.StatusServiceUnavailable || errCode(body) != "SNAPSHOTS_UNAVAILABLE" {
		t.Fatalf("create on a cluster without snapshots: %d %v", code, body)
	}
}

// get requests a path outside the project, such as the health check.
func (e *volumeEnv) get(t *testing.T, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// A failed snapshot may still have its archive running in the driver, which a retry can turn Ready: the VM
// stays held until the user deletes the failed snapshot.
func TestFailedSnapshotHoldsVMUntilDeleted(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	if code, _ := e.do(t, http.MethodPost, "/volumes/"+vol+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusNoContent {
		t.Fatal("attach")
	}
	e.states[vol] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	e.snaps.halted["platform-web-01"] = true
	id := e.snapshot(t, "snap-01", vol)
	e.snaps.states[id] = kubevirt.SnapshotState{Status: kubevirt.SnapshotFailed, Message: "timed out"}
	code, body := e.do(t, http.MethodPost, "/vms/platform-web-01/start", "")
	if code != http.StatusConflict || errCode(body) != "SNAPSHOT_FAILED" || len(e.prov.startedVMs) != 0 {
		t.Fatalf("start with a failed snapshot: %d %v", code, body)
	}
	if code, body = e.do(t, http.MethodDelete, "/snapshots/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("delete failed snapshot: %d %v", code, body)
	}
	if code, body = e.do(t, http.MethodPost, "/vms/platform-web-01/start", ""); code != http.StatusAccepted {
		t.Fatalf("start after deleting it: %d %v", code, body)
	}
}

// A missing snapshot holds nothing: there is no archive left to finish.
func TestMissingSnapshotDoesNotHoldVolume(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	id := e.snapshot(t, "snap-01", vol)
	e.snaps.states[id] = kubevirt.SnapshotState{Status: kubevirt.SnapshotMissing}
	if code, body := e.do(t, http.MethodPost, "/volumes/"+vol+"/attach", `{"vmId":"platform-web-01"}`); code != http.StatusNoContent {
		t.Fatalf("attach with a missing snapshot: %d %v", code, body)
	}
}

// Restoring reads the cluster even for a snapshot once seen ready: one deleted behind Fjord Cloud's back would
// leave a volume stuck creating that neither it nor the snapshot could be deleted past.
func TestRestoreRechecksSnapshotInCluster(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	id := e.snapshot(t, "snap-01", vol)
	e.ready(id)
	if code, _ := e.do(t, http.MethodGet, "/snapshots/"+id, ""); code != http.StatusOK {
		t.Fatal("get")
	}
	if got, _ := e.store.GetSnapshot(context.Background(), "platform", id); got.ReadyAt == nil {
		t.Fatal("expected ready_at")
	}
	e.snaps.states[id] = kubevirt.SnapshotState{Status: kubevirt.SnapshotMissing}
	code, body := e.do(t, http.MethodPost, "/volumes", `{"name":"restored","snapshotId":"`+id+`"}`)
	if code != http.StatusConflict || errCode(body) != "SNAPSHOT_NOT_READY" || len(e.prov.volumes.created) != 1 {
		t.Fatalf("restore from a missing snapshot: %d %v (created %v)", code, body, e.prov.volumes.created)
	}
	e.snaps.err = errors.New("api server down")
	if code, body = e.do(t, http.MethodPost, "/volumes", `{"name":"restored","snapshotId":"`+id+`"}`); code != http.StatusServiceUnavailable || errCode(body) != "SNAPSHOT_STATE_UNKNOWN" {
		t.Fatalf("restore with the cluster down: %d %v", code, body)
	}
}
