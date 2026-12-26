package httpapi

import (
	"errors"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"

	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// registerCDROMRoutes serves taking an ISO out of a stopped VM's CD-ROM: 0 holds the install ISO, 1 the driver
// ISO. The cluster goes first, so a failure leaves the CD-ROM recorded and deleting the VM still removes it.
func registerCDROMRoutes(router chi.Router, store Store, provisioner Provisioner, snapshots SnapshotStateReader, vmLocks *vpcLocks) {
	router.Delete("/api/v1/projects/{projectID}/vms/{vmID}/cdroms/{index}", func(w http.ResponseWriter, r *http.Request) {
		index := map[string]int{"0": 0, "1": 1}
		n, ok := index[chi.URLParam(r, "index")]
		if !ok {
			writeError(w, http.StatusBadRequest, "INVALID_CDROM", "the CD-ROM is 0 (install ISO) or 1 (driver ISO)")
			return
		}
		projectID, vmID := chi.URLParam(r, "projectID"), chi.URLParam(r, "vmID")
		unlock, ok := lockVM(w, r, vmLocks, vmID)
		if !ok {
			return
		}
		defer unlock()
		vm, err := store.GetVirtualMachine(r.Context(), projectID, vmID)
		if err != nil {
			writeError(w, http.StatusNotFound, "VM_NOT_FOUND", "virtual machine was not found")
			return
		}
		if (n == 0 && !vm.InstallISOAttached) || (n == 1 && vm.DriverISOImageID == "") {
			writeError(w, http.StatusNotFound, "CDROM_NOT_FOUND", "the CD-ROM is empty")
			return
		}
		if snapshots == nil {
			writeError(w, http.StatusServiceUnavailable, "VM_STATUS_UNAVAILABLE", "could not tell whether the virtual machine is stopped; try again")
			return
		}
		// The VM reads the ISO while it runs.
		if !refuseUnlessHalted(w, r, snapshots, vm) {
			return
		}
		if provisioner != nil {
			if err := provisioner.EjectCDROM(r.Context(), vm, n); err != nil {
				log.Printf("eject cd-rom %d of %s: %v", n, vm.ID, err)
				writeError(w, http.StatusBadGateway, "CDROM_EJECT_FAILED", "failed to take the ISO out of the virtual machine")
				return
			}
		}
		if err := store.EjectCDROM(r.Context(), projectID, vmID, n); err != nil && !errors.Is(err, storepkg.ErrNotFound) {
			log.Printf("record eject of cd-rom %d of %s: %v", n, vm.ID, err)
			writeError(w, http.StatusInternalServerError, "CDROM_EJECT_FAILED", "failed to record the ejected ISO")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
