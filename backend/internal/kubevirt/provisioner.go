package kubevirt

import (
	"context"
	"errors"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type Applier interface {
	// Apply creates resource or updates the one with its name. It sets the object's UID in resource.
	Apply(ctx context.Context, resource map[string]any) error
	Delete(ctx context.Context, resource map[string]any) error
	// Ensure creates resource unless one with its name exists, which it leaves as it is. One that is being
	// deleted is an error.
	Ensure(ctx context.Context, resource map[string]any) error
	// DeleteAndWait deletes resource and returns once it is gone, or fails when ctx ends first. With settle it
	// first gives the controller that long to put its finalizer on the object: one deleted earlier goes at
	// once, whatever the controller is still doing with it. A Deployment is gone only after its pods.
	DeleteAndWait(ctx context.Context, resource map[string]any, settle time.Duration) error
	// Patch merge-patches resource onto the existing object with the same name.
	Patch(ctx context.Context, resource map[string]any) error
	// PatchVPCRoutes merge-patches a Vpc's policy routes, keeping the ones there whose priority this version
	// does not use: a newer one that was rolled back may have put them there.
	PatchVPCRoutes(ctx context.Context, patch map[string]any) error
	// ReserveSubnetIPs adds addresses to those kube-ovn does not hand out in a Subnet, keeping the ones there.
	ReserveSubnetIPs(ctx context.Context, name string, ips []string) error
	// ReleaseSubnetIP takes one of them away.
	ReleaseSubnetIP(ctx context.Context, name string, ip string) error
	// SubnetIPState says whether kube-ovn may still hand out an address of a Subnet, and whether it has.
	SubnetIPState(ctx context.Context, name string, ip string) (available, used bool, err error)
	// WaitSubnetUnused returns once no pod or VM has an address in a Subnet any more, or fails when ctx ends first.
	WaitSubnetUnused(ctx context.Context, name string) error
	// PatchPods merge-patches every unfinished pod that matches selector; matching none is not an error.
	PatchPods(ctx context.Context, namespace string, selector string, patch map[string]any) error
	// ListSecurityGroups names the kube-ovn SecurityGroups Fjord Cloud manages, load balancers' included.
	ListSecurityGroups(ctx context.Context) ([]string, error)
	// ListFloatingIPs names the floating IP attachments that have an EIP or a rule in the cluster.
	ListFloatingIPs(ctx context.Context) ([]string, error)
	SetVirtualMachineRunStrategy(ctx context.Context, namespace string, name string, runStrategy string) error
	// RestartVirtualMachine reboots a running VM through KubeVirt's restart subresource.
	RestartVirtualMachine(ctx context.Context, namespace string, name string) error
	// StopVirtualMachineNow ends a VM's instance without waiting for its guest to shut down, through KubeVirt's
	// stop subresource. It returns ErrVirtualMachineNotRunning when there is no instance to end.
	StopVirtualMachineNow(ctx context.Context, namespace string, name string) error
	// MutateVirtualMachine reads a VirtualMachine, lets mutate edit it, and writes it back when mutate reports
	// a change, retrying from a fresh read when another writer got there first. It returns
	// ErrVirtualMachineNotFound when the VM does not exist.
	MutateVirtualMachine(ctx context.Context, namespace string, name string, mutate func(vm map[string]any) bool) error
}

type Provisioner struct {
	namespace        string
	storageClassName string
	applier          Applier
	subnetDNSServers []string
	vpcDNSAddress    string
	diskAccessMode   string
	snapshotClass    string
}

// SetDiskAccessMode sets the access mode of VM root disks. ReadWriteMany lets KubeVirt live-migrate a VM
// when its storage class supports it; empty keeps ReadWriteOnce.
func (p *Provisioner) SetDiskAccessMode(mode string) {
	p.diskAccessMode = mode
}

// SetSubnetDNSServers sets the DNS servers handed to VMs attached to a VPC subnet. A VPC is isolated from the
// cluster DNS service, so without them such VMs get an unreachable resolver. Empty keeps the cluster DNS.
func (p *Provisioner) SetSubnetDNSServers(servers []string) {
	p.subnetDNSServers = servers
}

func NewProvisioner(namespace string, storageClassName string, applier Applier) *Provisioner {
	return &Provisioner{
		namespace:        namespace,
		storageClassName: storageClassName,
		applier:          applier,
	}
}

func (p *Provisioner) CreateVirtualMachine(ctx context.Context, plan domain.VirtualMachineProvisioningPlan) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.create(ctx, BuildResources(p.namespace, p.storageClassName, plan), plan.Subnet != nil, plan.VPCDNS)
}

// create makes the objects of a VM; inSubnet and vpcDNS say where it is and what it asks for names.
func (p *Provisioner) create(ctx context.Context, resources Resources, inSubnet, vpcDNS bool) error {
	if inSubnet {
		p.applySubnetDNS(resources.VirtualMachine, vpcDNS)
	}
	for _, dv := range append([]map[string]any{resources.DataVolume}, resources.CDROMs...) {
		if p.diskAccessMode != "" {
			dv["spec"].(map[string]any)["pvc"].(map[string]any)["accessModes"] = []any{p.diskAccessMode}
		}
		if err := p.applier.Apply(ctx, dv); err != nil {
			return err
		}
	}
	if err := p.applier.Apply(ctx, resources.VirtualMachine); err != nil || resources.FirstBoot == nil {
		return err
	}
	// Made after the VM, whose pod waits for it, so the cluster deletes it with the VM and the API needs no right
	// to read or delete Secrets.
	vm := resources.VirtualMachine["metadata"].(map[string]any)
	resources.FirstBoot["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{
		"apiVersion": resources.VirtualMachine["apiVersion"],
		"kind":       resources.VirtualMachine["kind"],
		"name":       vm["name"],
		"uid":        vm["uid"],
	}}
	return p.applier.Apply(ctx, resources.FirstBoot)
}

func (p *Provisioner) DeleteVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	resources := BuildDeleteResources(p.namespace, vm)
	if err := p.applier.Delete(ctx, resources.VirtualMachine); err != nil {
		return err
	}
	// Every root disk the VM has had, so none outlives it: older ones whose removal failed, and any a revert made.
	var errs []error
	for generation := 0; generation <= max(vm.RootDiskGeneration, vm.RevertDisk); generation++ {
		errs = append(errs, p.DeleteRootDisk(ctx, vm, generation))
	}
	// The CD-ROMs still recorded: an eject records itself only after its disk is deleted.
	if vm.InstallISOAttached {
		errs = append(errs, p.deleteDisk(ctx, CDROMName(vm.ID, 0)))
	}
	if vm.DriverISOImageID != "" {
		errs = append(errs, p.deleteDisk(ctx, CDROMName(vm.ID, 1)))
	}
	return errors.Join(errs...)
}

// EjectCDROM takes a CD-ROM out of a stopped VM and deletes the copy of the ISO in it. Doing it again changes
// nothing.
func (p *Provisioner) EjectCDROM(ctx context.Context, vm domain.VirtualMachine, index int) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	err := p.applier.MutateVirtualMachine(ctx, p.namespace, vm.ID, func(obj map[string]any) bool {
		spec := templateSpec(obj)
		devices := spec["domain"].(map[string]any)["devices"].(map[string]any)
		disks, diskGone := withoutNamed(devices["disks"].([]any), cdromDiskName(index))
		volumes, volumeGone := withoutNamed(spec["volumes"].([]any), cdromDiskName(index))
		devices["disks"], spec["volumes"] = disks, volumes
		return diskGone || volumeGone
	})
	if err != nil && !errors.Is(err, ErrVirtualMachineNotFound) {
		return err
	}
	return p.deleteDisk(ctx, CDROMName(vm.ID, index))
}

func (p *Provisioner) StartVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.applier.SetVirtualMachineRunStrategy(ctx, p.namespace, vm.ID, "Always")
}

func (p *Provisioner) RestartVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.applier.RestartVirtualMachine(ctx, p.namespace, vm.ID)
}

// ForceStopVirtualMachine stops a VM without waiting for its guest, as pulling the power: a guest that does not
// answer the ACPI power button would otherwise keep it Stopping for its whole grace period, an hour for Windows.
func (p *Provisioner) ForceStopVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	if err := p.applier.SetVirtualMachineRunStrategy(ctx, p.namespace, vm.ID, "Halted"); err != nil {
		return err
	}
	if err := p.applier.StopVirtualMachineNow(ctx, p.namespace, vm.ID); err != nil && !errors.Is(err, ErrVirtualMachineNotRunning) {
		return err
	}
	return nil
}

func (p *Provisioner) StopVirtualMachine(ctx context.Context, vm domain.VirtualMachine) error {
	if p == nil || p.applier == nil {
		return errors.New("kubevirt applier is not configured")
	}
	return p.applier.SetVirtualMachineRunStrategy(ctx, p.namespace, vm.ID, "Halted")
}
