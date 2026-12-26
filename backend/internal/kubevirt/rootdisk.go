package kubevirt

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// RootDiskName is the DataVolume and PVC of one of a VM's root disks: generation 0 is the disk the VM was
// created with, and each revert to a snapshot makes the next one. The disk inside the VM is always
// "rootdisk", so the guest sees no difference.
func RootDiskName(vmID string, generation int) string {
	if generation == 0 {
		return vmID + "-rootdisk"
	}
	return vmID + "-rootdisk-r" + strconv.Itoa(generation)
}

// rootDiskGeneration reads the generation back from a name RootDiskName made for this VM.
func rootDiskGeneration(vmID string, name string) (int, bool) {
	if name == RootDiskName(vmID, 0) {
		return 0, true
	}
	rest, ok := strings.CutPrefix(name, vmID+"-rootdisk-r")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 || RootDiskName(vmID, n) != name {
		return 0, false
	}
	return n, true
}

// BuildRootRevertDataVolume builds the root disk a revert makes, copied from the snapshot it reverts to, with
// the access mode root disks are made with (empty is ReadWriteOnce).
func BuildRootRevertDataVolume(namespace string, storageClassName string, accessMode string, vm domain.VirtualMachine) map[string]any {
	if accessMode == "" {
		accessMode = "ReadWriteOnce"
	}
	return map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1",
		"kind":       "DataVolume",
		"metadata": map[string]any{
			"name":      RootDiskName(vm.ID, vm.RevertDisk),
			"namespace": namespace,
			"labels": map[string]any{
				"app.kubernetes.io/name":       "fjord",
				"app.kubernetes.io/managed-by": "fjord",
				"fjord-cloud.io/project":       vm.ProjectID,
			},
			"annotations": map[string]any{"fjord-cloud.io/vm-id": vm.ID},
		},
		"spec": map[string]any{
			"source": map[string]any{"snapshot": map[string]any{"namespace": namespace, "name": SnapshotName(vm.RevertingTo)}},
			"pvc": map[string]any{
				"accessModes":      []any{accessMode},
				"resources":        map[string]any{"requests": map[string]any{"storage": formatBytes(vm.RootDiskBytes)}},
				"storageClassName": storageClassName,
			},
		},
	}
}

// CreateRootRevertDisk makes the root disk a VM's revert moves it onto.
func (p *Provisioner) CreateRootRevertDisk(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.applier.Apply(ctx, BuildRootRevertDataVolume(p.namespace, p.storageClassName, p.diskAccessMode, vm))
}

// DeleteRootDisk deletes one of a VM's root disks: its DataVolume and its PVC, since CDI may have removed a
// finished DataVolume and left the PVC without an owner. Ones already gone count as deleted.
func (p *Provisioner) DeleteRootDisk(ctx context.Context, vm domain.VirtualMachine, generation int) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.deleteDisk(ctx, RootDiskName(vm.ID, generation))
}

// deleteDisk deletes a DataVolume and its claim, which outlives a DataVolume CDI has already let go of.
func (p *Provisioner) deleteDisk(ctx context.Context, name string) error {
	return errors.Join(
		p.applier.Delete(ctx, map[string]any{"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume",
			"metadata": map[string]any{"name": name, "namespace": p.namespace}}),
		p.applier.Delete(ctx, map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"metadata": map[string]any{"name": name, "namespace": p.namespace}}),
	)
}

// UseRootDisk points the VM's root disk at the disk of this generation. Doing it again changes nothing.
func (p *Provisioner) UseRootDisk(ctx context.Context, vm domain.VirtualMachine, generation int) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	name := RootDiskName(vm.ID, generation)
	found := false
	err := p.applier.MutateVirtualMachine(ctx, p.namespace, vm.ID, func(obj map[string]any) bool {
		volumes, _ := templateSpec(obj)["volumes"].([]any)
		for _, item := range volumes {
			m, ok := item.(map[string]any)
			if !ok || m["name"] != "rootdisk" {
				continue
			}
			found = true
			dv, _ := m["dataVolume"].(map[string]any)
			if dv != nil && dv["name"] == name {
				return false
			}
			m["dataVolume"] = map[string]any{"name": name}
			return true
		}
		return false
	})
	if err == nil && !found {
		return errors.New("virtual machine " + vm.ID + " has no root disk volume")
	}
	return err
}

// VirtualMachineExists says whether the VM's object is in the cluster.
func (r *StatusReader) VirtualMachineExists(ctx context.Context, vmID string) (bool, error) {
	_, err := r.get(ctx, schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}, vmID)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// RootDiskState is what the cluster says about a VM's root disks.
type RootDiskState struct {
	// Ready says the root disk in use has finished being made.
	Ready bool
	// Revert and Message say how the disk a revert is making turned out, as for volumes: Revert is empty
	// while it is still being made, and Message is CDI's reason when it failed or waits.
	Revert  string
	Message string
	// StaleDisks are the generations of root disks the VM has in the cluster but neither uses nor is making.
	StaleDisks []int
}

// RootDiskStates reads the root disks of these VMs, keyed by VM ID, listing the namespace's DataVolumes once.
func (r *StatusReader) RootDiskStates(ctx context.Context, vms []domain.VirtualMachine) (map[string]RootDiskState, error) {
	states := make(map[string]RootDiskState, len(vms))
	if r == nil || r.client == nil || len(vms) == 0 {
		return states, nil
	}
	dvs, err := r.client.Resource(schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}).
		Namespace(r.namespace).List(ctx, v1.ListOptions{})
	if err != nil {
		return nil, err
	}
	byName := map[string]*unstructured.Unstructured{}
	for i := range dvs.Items {
		byName[dvs.Items[i].GetName()] = &dvs.Items[i]
	}
	for _, vm := range vms {
		var st RootDiskState
		if dv := byName[RootDiskName(vm.ID, vm.RootDiskGeneration)]; dv != nil && statusField(dv, "phase") == "Succeeded" {
			st.Ready = true
		}
		if vm.RevertingTo != "" {
			rs := revertState(byName[RootDiskName(vm.ID, vm.RevertDisk)])
			st.Revert, st.Message = rs.Revert, rs.Message
		}
		for name := range byName {
			generation, ok := rootDiskGeneration(vm.ID, name)
			if !ok || generation == vm.RootDiskGeneration || (vm.RevertingTo != "" && generation == vm.RevertDisk) {
				continue
			}
			st.StaleDisks = append(st.StaleDisks, generation)
		}
		sort.Ints(st.StaleDisks)
		states[vm.ID] = st
	}
	return states, nil
}
