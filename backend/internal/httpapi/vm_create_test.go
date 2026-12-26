package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type recordingProvisioner struct {
	plans           []domain.VirtualMachineProvisioningPlan
	deletedVMs      []domain.VirtualMachine
	startedVMs      []domain.VirtualMachine
	forceStoppedVMs []domain.VirtualMachine
	forceStopErr    error
	stoppedVMs      []domain.VirtualMachine
	restartedVMs    []domain.VirtualMachine
	createErr       error
	onCreate        func() // runs before a VM, volume or snapshot is made
	deleteErr       error  // of volumes and snapshots
	volumes         volumeCalls
	snaps           snapshotCalls
	reverts         revertCalls
	dnsCalls        []string
	roots           rootCalls
	ejected         []string // vmID@cdrom index
	createCtxErr    error    // the state of CreateVirtualMachine's context
}

func (p *recordingProvisioner) creating() {
	if p.onCreate != nil {
		p.onCreate()
	}
}

func (p *recordingProvisioner) CreateVirtualMachine(ctx context.Context, plan domain.VirtualMachineProvisioningPlan) error {
	p.creating()
	p.plans = append(p.plans, plan)
	p.createCtxErr = ctx.Err()
	return p.createErr
}

func (p *recordingProvisioner) DeleteVirtualMachine(_ context.Context, vm domain.VirtualMachine) error {
	p.deletedVMs = append(p.deletedVMs, vm)
	return nil
}

func (p *recordingProvisioner) StartVirtualMachine(_ context.Context, vm domain.VirtualMachine) error {
	p.startedVMs = append(p.startedVMs, vm)
	return nil
}

func (p *recordingProvisioner) StopVirtualMachine(_ context.Context, vm domain.VirtualMachine) error {
	p.stoppedVMs = append(p.stoppedVMs, vm)
	return nil
}

func TestCreateVirtualMachinePersistsProvisioningRecordAndCallsProvisioner(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{
			ID:            "platform-web-01",
			ProjectID:     "platform",
			Name:          "web-01",
			ImageID:       "platform-cirros",
			MachineTypeID: "small",
			Status:        "Provisioning",
			CPU:           2,
			MemoryBytes:   4 * 1024 * 1024 * 1024,
			RootDiskBytes: 20 * 1024 * 1024 * 1024,
		},
		Image: domain.Image{
			ID:        "platform-cirros",
			ProjectID: "platform",
			Name:      "CirrOS",
			SourceURL: "https://download.cirros-cloud.net/0.6.2/cirros-0.6.2-x86_64-disk.img",
			Status:    "Ready",
		},
	}
	store := &fakeCatalogStore{createdPlan: plan}
	provisioner := &recordingProvisioner{}
	router := NewRouterWithProvisioner("test", store, provisioner)
	body := bytes.NewBufferString(`{"name":"web-01","imageId":"platform-cirros","machineTypeId":"small"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms", body)
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected status 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Data domain.VirtualMachine `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Data.Status != "Provisioning" {
		t.Fatalf("expected Provisioning status, got %q", response.Data.Status)
	}
	if len(provisioner.plans) != 1 {
		t.Fatalf("expected provisioner to be called once, got %d", len(provisioner.plans))
	}
	if provisioner.plans[0].VirtualMachine.Name != "web-01" {
		t.Fatalf("expected provisioned VM web-01, got %q", provisioner.plans[0].VirtualMachine.Name)
	}
}

func TestCreateVirtualMachineRejectsMissingFields(t *testing.T) {
	router := NewRouterWithProvisioner("test", &fakeCatalogStore{}, &recordingProvisioner{})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms", bytes.NewBufferString(`{"name":""}`))
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", rec.Code)
	}
}

func TestDeleteVirtualMachineDeletesRuntimeResourcesThenStoreRecord(t *testing.T) {
	store := &fakeCatalogStore{
		vms: []domain.VirtualMachine{{
			ID:            "platform-portal-01",
			ProjectID:     "platform",
			Name:          "portal-01",
			ImageID:       "platform-cirros",
			MachineTypeID: "small",
			Status:        "Missing",
		}},
	}
	provisioner := &recordingProvisioner{}
	router := NewRouterWithProvisioner("test", store, provisioner)
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/projects/platform/vms/platform-portal-01", nil)
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status 204, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(provisioner.deletedVMs) != 1 {
		t.Fatalf("expected provisioner delete once, got %d", len(provisioner.deletedVMs))
	}
	if provisioner.deletedVMs[0].ID != "platform-portal-01" {
		t.Fatalf("expected deleted vm platform-portal-01, got %q", provisioner.deletedVMs[0].ID)
	}
	if len(store.vms) != 0 {
		t.Fatalf("expected store VM record deleted, got %#v", store.vms)
	}
}

func TestCreateVirtualMachinePassesSubnetID(t *testing.T) {
	store := &fakeCatalogStore{subnets: []domain.Subnet{{ID: "platform-app-web", ProjectID: "platform", NetworkID: "platform-app"}}}
	provisioner := &recordingProvisioner{}
	router := NewRouterWithProvisioner("test", store, provisioner)
	body := bytes.NewBufferString(`{"name":"web-09","imageId":"platform-cirros","machineTypeId":"small","subnetId":"platform-app-web"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms", body)
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(store.createInputs) != 1 || store.createInputs[0].SubnetID != "platform-app-web" {
		t.Fatalf("expected subnetId to reach the store, got %#v", store.createInputs)
	}
}

func TestCreateVirtualMachinePassesCloudInit(t *testing.T) {
	store := &fakeCatalogStore{}
	provisioner := &recordingProvisioner{}
	router := NewRouterWithProvisioner("test", store, provisioner)
	body := bytes.NewBufferString(`{"name":"web-10","imageId":"platform-cirros","machineTypeId":"small","cloudInit":{"username":"cloudia","password":"cloudia","sshPublicKey":"ssh-ed25519 AAAA test"}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms", body)
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(store.createInputs) != 1 || store.createInputs[0].CloudInit == nil {
		t.Fatalf("expected cloudInit to reach the store, got %#v", store.createInputs)
	}
	if store.createInputs[0].CloudInit.Username != "cloudia" || store.createInputs[0].CloudInit.Password != "cloudia" {
		t.Fatalf("unexpected cloudInit input: %#v", store.createInputs[0].CloudInit)
	}
	if len(provisioner.plans) != 1 || provisioner.plans[0].CloudInit == nil {
		t.Fatalf("expected cloudInit to reach provisioner, got %#v", provisioner.plans)
	}
}

func TestStartAndStopVirtualMachineCallsProvisioner(t *testing.T) {
	store := &fakeCatalogStore{
		vms: []domain.VirtualMachine{{
			ID:            "platform-portal-02",
			ProjectID:     "platform",
			Name:          "portal-02",
			ImageID:       "platform-cirros",
			MachineTypeID: "small",
			Status:        "Stopped",
		}},
	}
	provisioner := &recordingProvisioner{}
	router := NewRouterWithProvisioner("test", store, provisioner)

	for _, item := range []struct {
		path string
		want string
	}{
		{path: "/api/v1/projects/platform/vms/platform-portal-02/start", want: "start"},
		{path: "/api/v1/projects/platform/vms/platform-portal-02/stop", want: "stop"},
	} {
		req := httptest.NewRequest(http.MethodPost, item.path, nil)
		rec := httptest.NewRecorder()

		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s: expected status 202, got %d: %s", item.want, rec.Code, rec.Body.String())
		}
	}

	if len(provisioner.startedVMs) != 1 || provisioner.startedVMs[0].ID != "platform-portal-02" {
		t.Fatalf("expected start provisioner call, got %#v", provisioner.startedVMs)
	}
	if len(provisioner.stoppedVMs) != 1 || provisioner.stoppedVMs[0].ID != "platform-portal-02" {
		t.Fatalf("expected stop provisioner call, got %#v", provisioner.stoppedVMs)
	}
}

func TestCreateVirtualMachineUnknownSubnetReturns400(t *testing.T) {
	store := &fakeCatalogStore{}
	provisioner := &recordingProvisioner{}
	router := NewRouterWithProvisioner("test", store, provisioner)
	body := bytes.NewBufferString(`{"name":"web-99","imageId":"platform-cirros","machineTypeId":"small","subnetId":"missing"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms", body)
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	var respBody struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &respBody); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if respBody.Error.Code != "INVALID_SUBNET" {
		t.Fatalf("expected INVALID_SUBNET, got %q", respBody.Error.Code)
	}
}

func TestCreateVirtualMachineMapsCatalogErrors(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string
	}{
		{"unknown image", `{"name":"web-1","imageId":"missing","machineTypeId":"small"}`, http.StatusBadRequest, "INVALID_IMAGE"},
		{"install iso", `{"name":"web-1","imageId":"alpine-iso","machineTypeId":"small"}`, http.StatusBadRequest, "IMAGE_IS_ISO"},
		{"image not ready", `{"name":"web-1","imageId":"importing","machineTypeId":"small"}`, http.StatusConflict, "IMAGE_NOT_READY"},
		{"unknown machine type", `{"name":"web-1","imageId":"platform-cirros","machineTypeId":"missing"}`, http.StatusBadRequest, "INVALID_MACHINE_TYPE"},
		{"machine type disk too small", `{"name":"web-1","imageId":"platform-cirros","machineTypeId":"tiny"}`, http.StatusBadRequest, "MACHINE_TYPE_DISK_TOO_SMALL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provisioner := &recordingProvisioner{}
			router := NewRouterWithProvisioner("test", &fakeCatalogStore{}, provisioner)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms", bytes.NewBufferString(tc.body))
			rec := httptest.NewRecorder()

			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("expected %d, got %d: %s", tc.wantStatus, rec.Code, rec.Body.String())
			}
			var respBody struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &respBody); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if respBody.Error.Code != tc.wantCode {
				t.Fatalf("expected %s, got %q", tc.wantCode, respBody.Error.Code)
			}
			if len(provisioner.plans) != 0 {
				t.Fatalf("provisioner must not be called, got %#v", provisioner.plans)
			}
		})
	}
}

func TestCreateVirtualMachineRejectsSubnetWithoutVPCNetworking(t *testing.T) {
	store := &fakeCatalogStore{}
	provisioner := &recordingProvisioner{}
	router := NewRouterWithDependencies(Dependencies{Version: "test", Store: store, Provisioner: provisioner, VPCNetworkingUnavailable: true})
	body := bytes.NewBufferString(`{"name":"web-1","imageId":"platform-cirros","machineTypeId":"small","subnetId":"platform-app-web"}`)
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms", body))

	if rec.Code != http.StatusConflict || errorCode(t, rec) != "VPC_NETWORKING_UNAVAILABLE" {
		t.Fatalf("expected 409 VPC_NETWORKING_UNAVAILABLE, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(store.createInputs) != 0 || len(provisioner.plans) != 0 {
		t.Fatalf("nothing may be stored or provisioned, got inputs=%#v plans=%#v", store.createInputs, provisioner.plans)
	}

	// A VM on the pod network is still allowed.
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms", bytes.NewBufferString(`{"name":"web-2","imageId":"platform-cirros","machineTypeId":"small"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 without a subnet, got %d: %s", rec.Code, rec.Body.String())
	}
}

// The user name goes into cloud-init user data, useradd and chpasswd, so only a plain Linux user name is taken.
func TestCreateVirtualMachineRejectsInvalidUsername(t *testing.T) {
	for _, name := range []string{"-oops", "a:b", "#x", "Admin", "a b", "x'y", "abcdefghijklmnopqrstuvwxyzabcdefg"} {
		router := NewRouterWithProvisioner("test", &fakeCatalogStore{}, &recordingProvisioner{})
		body, _ := json.Marshal(map[string]any{"name": "web", "imageId": "platform-cirros", "machineTypeId": "small", "cloudInit": map[string]string{"username": name}})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms", bytes.NewReader(body)))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_USERNAME") {
			t.Fatalf("username %q: got %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// The browser may leave while a VM is being made, as when its page goes elsewhere. The VM is recorded by then, so
// it is made in the cluster all the same, not left Provisioning with half its disks.
func TestCreateVirtualMachineFinishesAfterTheClientLeaves(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := &leavingStore{leave: cancel, fakeCatalogStore: &fakeCatalogStore{createdPlan: domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", Status: "Provisioning"},
	}}}
	provisioner := &recordingProvisioner{}
	router := NewRouterWithProvisioner("test", store, provisioner)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/platform/vms",
		bytes.NewBufferString(`{"name":"web-01","imageId":"platform-cirros","machineTypeId":"small"}`)).WithContext(ctx)
	router.ServeHTTP(httptest.NewRecorder(), req)
	if len(provisioner.plans) != 1 || provisioner.createCtxErr != nil {
		t.Fatalf("provisioned %d times, context %v", len(provisioner.plans), provisioner.createCtxErr)
	}
}

// leavingStore is there when the client leaves: as the VM is recorded.
type leavingStore struct {
	*fakeCatalogStore
	leave func()
}

func (s *leavingStore) CreateVirtualMachine(ctx context.Context, projectID string, input domain.CreateVirtualMachineInput) (domain.VirtualMachineProvisioningPlan, error) {
	s.leave()
	if ctx.Err() != nil {
		return domain.VirtualMachineProvisioningPlan{}, ctx.Err()
	}
	return s.fakeCatalogStore.CreateVirtualMachine(ctx, projectID, input)
}
