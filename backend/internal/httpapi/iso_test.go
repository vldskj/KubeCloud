package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

func (s *fakeCatalogStore) EjectCDROM(_ context.Context, projectID, vmID string, index int) error {
	i := s.findVM(projectID, vmID)
	if i < 0 {
		return storepkg.ErrNotFound
	}
	switch {
	case index == 0 && s.vms[i].InstallISOAttached:
		s.vms[i].InstallISOAttached = false
	case index == 1 && s.vms[i].DriverISOImageID != "":
		s.vms[i].DriverISOImageID = ""
	default:
		return storepkg.ErrNotFound
	}
	return nil
}

func (p *recordingProvisioner) EjectCDROM(_ context.Context, vm domain.VirtualMachine, index int) error {
	p.ejected = append(p.ejected, rootRef(vm, index))
	return nil
}

func TestCreateISOVirtualMachine(t *testing.T) {
	e := newSnapEnv()
	code, body := e.do(t, http.MethodPost, "/vms", `{"name":"inst","machineTypeId":"small","boot":{"iso":"alpine-virt","driverIso":"virtio","osType":"windows"}}`)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, body)
	}
	got := e.store.createInputs[len(e.store.createInputs)-1]
	if got.ImageID != "" || got.Boot == nil || *got.Boot != (domain.BootFromISO{ISO: "alpine-virt", DriverISO: "virtio", OSType: "windows"}) {
		t.Fatalf("input %+v boot %+v", got, got.Boot)
	}
}

func TestCreateVirtualMachineISOErrors(t *testing.T) {
	e := newSnapEnv()
	for body, want := range map[string]string{
		`{"name":"a","machineTypeId":"small","boot":{"iso":"disk-image","osType":"linux"}}`:                              "IMAGE_NOT_ISO",
		`{"name":"a","machineTypeId":"small"}`:                                                                           "INVALID_VM_REQUEST",
		`{"name":"a","machineTypeId":"small","imageId":"platform-cirros","boot":{"iso":"alpine-virt","osType":"linux"}}`: "INVALID_VM_REQUEST",
		`{"name":"a","machineTypeId":"small","imageId":"platform-cirros","boot":{"iso":"","osType":"linux"}}`:            "INVALID_VM_REQUEST",
		`{"name":"a","machineTypeId":"small","boot":{"iso":"alpine-virt","driverIso":"alpine-virt","osType":"windows"}}`: "INVALID_VM_REQUEST",
		`{"name":"a","machineTypeId":"small","boot":{"iso":"alpine-virt","osType":"macos"}}`:                             "IMAGE_OS_TYPE_INVALID",
	} {
		code, got := e.do(t, http.MethodPost, "/vms", body)
		if code != http.StatusBadRequest || errCode(got) != want {
			t.Errorf("%s: %d %v, want %s", body, code, got, want)
		}
	}
}

func (e *snapEnv) isoVM() {
	i := e.store.findVM("platform", testVM)
	e.store.vms[i].InstallISOAttached = true
	e.store.vms[i].DriverISOImageID = "virtio"
}

func TestEjectCDROMRefusedWhileRunning(t *testing.T) {
	e := newSnapEnv()
	e.isoVM()
	code, body := e.do(t, http.MethodDelete, "/vms/"+testVM+"/cdroms/0", "")
	if code != http.StatusConflict || errCode(body) != "VM_RUNNING" {
		t.Fatalf("running: %d %v", code, body)
	}
	if len(e.prov.ejected) != 0 || !e.vm().InstallISOAttached {
		t.Fatalf("ejected %v vm %+v", e.prov.ejected, e.vm())
	}
}

func TestEjectCDROM(t *testing.T) {
	e := newSnapEnv()
	e.isoVM()
	e.snaps.halted[testVM] = true
	for _, index := range []string{"0", "1"} {
		if code, body := e.do(t, http.MethodDelete, "/vms/"+testVM+"/cdroms/"+index, ""); code != http.StatusNoContent {
			t.Fatalf("eject %s: %d %v", index, code, body)
		}
	}
	if vm := e.vm(); vm.InstallISOAttached || vm.DriverISOImageID != "" {
		t.Fatalf("vm %+v", vm)
	}
	if len(e.prov.ejected) != 2 || e.prov.ejected[0] != testVM+"@0" || e.prov.ejected[1] != testVM+"@1" {
		t.Fatalf("ejected %v", e.prov.ejected)
	}
	code, body := e.do(t, http.MethodDelete, "/vms/"+testVM+"/cdroms/0", "")
	if code != http.StatusNotFound || errCode(body) != "CDROM_NOT_FOUND" {
		t.Fatalf("again: %d %v", code, body)
	}
	if len(e.prov.ejected) != 2 {
		t.Fatalf("an empty CD-ROM was ejected in the cluster: %v", e.prov.ejected)
	}
}

func TestEjectCDROMIndex(t *testing.T) {
	e := newSnapEnv()
	e.isoVM()
	e.snaps.halted[testVM] = true
	for _, index := range []string{"2", "x", "-1"} {
		if code, body := e.do(t, http.MethodDelete, "/vms/"+testVM+"/cdroms/"+index, ""); code != http.StatusBadRequest || errCode(body) != "INVALID_CDROM" {
			t.Errorf("%s: %d %v", index, code, body)
		}
	}
	if code, body := e.do(t, http.MethodDelete, "/vms/missing/cdroms/0", ""); code != http.StatusNotFound || errCode(body) != "VM_NOT_FOUND" {
		t.Errorf("missing vm: %d %v", code, body)
	}
}
