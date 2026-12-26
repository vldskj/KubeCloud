package domain

import "time"

type Project struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"createdAt"`
}

type MachineType struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	CPU           int    `json:"cpu"`
	MemoryBytes   int64  `json:"memoryBytes"`
	RootDiskBytes int64  `json:"rootDiskBytes"`
	Enabled       bool   `json:"enabled"`
	// VMCount is the number of VMs using the machine type; only the admin machine type list sets it.
	VMCount *int `json:"vmCount,omitempty"`
}

// MachineTypeInput defines a new machine type.
type MachineTypeInput struct {
	Name          string `json:"name"`
	CPU           int    `json:"cpu"`
	MemoryBytes   int64  `json:"memoryBytes"`
	RootDiskBytes int64  `json:"rootDiskBytes"`
}

// MachineTypeUpdate changes the fields that are set. CPU, memory and disk can only change while no VM uses the
// machine type; the name and whether new VMs may use it can always change.
type MachineTypeUpdate struct {
	Name          *string `json:"name"`
	CPU           *int    `json:"cpu"`
	MemoryBytes   *int64  `json:"memoryBytes"`
	RootDiskBytes *int64  `json:"rootDiskBytes"`
	Enabled       *bool   `json:"enabled"`
}

type Image struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"projectId"`
	Name      string    `json:"name"`
	OSType    string    `json:"osType"`
	SourceURL string    `json:"sourceUrl"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
	// VirtualSizeBytes is the disk size the image expands to; nil when it could not be read (non-qcow2).
	VirtualSizeBytes *int64 `json:"virtualSizeBytes,omitempty"`
	// MinRootDiskBytes is the smallest machine type root disk that holds the image; nil when the size is unknown.
	MinRootDiskBytes *int64 `json:"minRootDiskBytes,omitempty"`
	// Scope is "public" (registered by an admin, readable by every project; ProjectID is empty) or "project".
	Scope string `json:"scope"`
	// VMCount is the number of VMs using the image across all projects; only the admin image list sets it.
	VMCount *int `json:"vmCount,omitempty"`
	// CacheVolume is the DataVolume holding a copy of the image in the cluster, and CacheStatus its state:
	// "" (no cache: VMs download the URL), Pending, Importing, Ready or Failed. VMs clone a Ready cache.
	CacheVolume string `json:"cacheVolume,omitempty"`
	CacheStatus string `json:"cacheStatus"`
	// StatusMessage explains a Failed status, or why the cache of a Ready image failed (VMs then download it).
	StatusMessage string `json:"statusMessage,omitempty"`
	// SourceKind says where the image comes from: ImageSourceURL, ImageSourceUpload or ImageSourceSnapshot.
	SourceKind string `json:"sourceKind"`
	// SourceSnapshotID is the root disk snapshot a snapshot image is filled from; SourceName names the
	// uploaded file, or the snapshot and its VM, and stays when they are deleted.
	SourceSnapshotID string `json:"sourceSnapshotId,omitempty"`
	SourceName       string `json:"sourceName,omitempty"`
	// Format is ImageFormatDisk or ImageFormatISO (an installer attached as a CD-ROM).
	Format string `json:"format"`
	// Firmware is what VMs made from the image boot with: FirmwareBIOS or FirmwareEFI.
	Firmware string `json:"firmware"`
	// Progress is the percentage of an image being filled, while the cluster reports one.
	Progress *int `json:"progress,omitempty"`
}

// Image cache states.
const (
	ImageCachePending   = "Pending"
	ImageCacheImporting = "Importing"
	ImageCacheReady     = "Ready"
	ImageCacheFailed    = "Failed"
)

// CreateImageInput registers a cloud image by URL. CDI downloads it when a VM using the image is created.
type CreateImageInput struct {
	Name             string
	OSType           string
	SourceURL        string
	VirtualSizeBytes *int64
	// Cache asks for the image to be imported into the cluster before use. It applies only when the
	// virtual size is known; the image is then Importing until its cache is Ready.
	Cache bool
	// Format and Firmware default to ImageFormatDisk and FirmwareBIOS.
	Format   string
	Firmware string
}

// CreateUploadImageInput registers an image whose file the browser uploads next. VirtualSizeBytes is read from
// a qcow2 header, or is the file's size.
type CreateUploadImageInput struct {
	Name             string
	OSType           string
	Format           string // ImageFormatDisk (default) or ImageFormatISO
	FileName         string
	VirtualSizeBytes int64
}

// CreateSnapshotImageInput makes a project image from a root disk snapshot.
type CreateSnapshotImageInput struct {
	Name     string
	OSType   string
	Firmware string
	Snapshot Snapshot
}

type Network struct {
	ID         string `json:"id"`
	ProjectID  string `json:"projectId"`
	Name       string `json:"name"`
	CIDR       string `json:"cidr"` // empty for VPCs created before VPC CIDRs existed
	OVNVPCName string `json:"-"`
	Status     string `json:"status"`
	// StatusMessage says why a VPC is not ready, when the cluster says.
	StatusMessage string    `json:"statusMessage,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

type Subnet struct {
	ID            string `json:"id"`
	NetworkID     string `json:"networkId"`
	ProjectID     string `json:"projectId"`
	Name          string `json:"name"`
	CIDR          string `json:"cidr"`
	Gateway       string `json:"gateway"`
	Type          string `json:"type"` // private | public
	OVNSubnetName string `json:"-"`
	NADName       string `json:"-"`
	Status        string `json:"status"`
	// StatusMessage says why a subnet is not ready, when the cluster says.
	StatusMessage string    `json:"statusMessage,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

// NATGatewayAnchor returns the public subnet that hosts its VPC's shared NAT gateway: the earliest
// created public subnet, ties broken by ID. The anchor cannot be deleted while other public subnets
// remain, so it stays the earliest one for the gateway's whole lifetime.
func NATGatewayAnchor(subnets []Subnet) (Subnet, bool) {
	var anchor Subnet
	found := false
	for _, s := range subnets {
		if s.Type != "public" {
			continue
		}
		if !found || s.CreatedAt.Before(anchor.CreatedAt) || (s.CreatedAt.Equal(anchor.CreatedAt) && s.ID < anchor.ID) {
			anchor = s
			found = true
		}
	}
	return anchor, found
}

type VirtualMachine struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	ImageID   string `json:"imageId"`
	// MachineTypeID is the machine type the VM was created from; empty when the user entered its size.
	MachineTypeID string    `json:"machineTypeId,omitempty"`
	SubnetID      string    `json:"subnetId"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"createdAt"`
	// The VM's size, saved at creation so it stays right after its machine type is resized or deleted.
	CPU           int   `json:"cpu"`
	MemoryBytes   int64 `json:"memoryBytes"`
	RootDiskBytes int64 `json:"rootDiskBytes"`
	// PrivateIP is filled in by the VM list only, for VMs that run.
	PrivateIP string `json:"privateIp,omitempty"`
	// RootDiskGeneration is the root disk in use: 0 is the disk the VM was created with, and each revert to a
	// snapshot moves the VM onto a new one.
	RootDiskGeneration int `json:"-"`
	// RevertDisk is the newest root disk number any revert used; every attempt gets a new one.
	RevertDisk int `json:"-"`
	// RevertingTo is the snapshot the root disk is being reverted to; RevertError is why the last revert failed.
	RevertingTo string `json:"revertingTo,omitempty"`
	RevertError string `json:"revertError,omitempty"`
	// OSType and Firmware are what the VM runs and boots with: copied from its image, or chosen for an ISO install.
	OSType   string `json:"osType"`
	Firmware string `json:"firmware"`
	// For a VM installed from an ISO (ImageID is the install ISO): whether the install ISO is still in its
	// CD-ROM, and the driver ISO in the second CD-ROM, if any.
	InstallISOAttached bool   `json:"installIsoAttached"`
	DriverISOImageID   string `json:"driverIsoImageId,omitempty"`
}

type CreateVirtualMachineInput struct {
	Name          string
	ImageID       string
	MachineTypeID string
	// Custom is the size the user entered instead of a machine type; set exactly one of the two.
	Custom   *MachineSize
	SubnetID string
	// PrivateIP is the address in the subnet the VM is to have; empty leaves it to the network.
	PrivateIP string
	// SecurityGroupIDs are groups in the subnet's VPC; empty attaches the VPC's default group.
	SecurityGroupIDs []string
	CloudInit        *CloudInitConfig
	// Boot installs from an ISO onto a blank root disk, in place of ImageID; CloudInit is not used then.
	Boot *BootFromISO
}

// BootFromISO is an ISO install: the install ISO, an optional driver ISO (Windows' virtio drivers) and the OS.
type BootFromISO struct {
	ISO       string
	DriverISO string
	OSType    string
}

// MachineSize is a VM size entered by the user (직접 입력) instead of picked from the machine types.
type MachineSize struct {
	CPU           int   `json:"cpu"`
	MemoryBytes   int64 `json:"memoryBytes"`
	RootDiskBytes int64 `json:"rootDiskBytes"`
}

// CustomMachineTypeSettings says whether users may enter a VM size themselves and up to which size.
type CustomMachineTypeSettings struct {
	Enabled          bool  `json:"enabled"`
	MaxCPU           int   `json:"maxCpu"`
	MaxMemoryBytes   int64 `json:"maxMemoryBytes"`
	MaxRootDiskBytes int64 `json:"maxRootDiskBytes"`
}

type CloudInitConfig struct {
	Username     string `json:"username"`
	Password     string `json:"password"`
	SSHPublicKey string `json:"sshPublicKey"`
}

type VirtualMachineProvisioningPlan struct {
	VirtualMachine VirtualMachine
	Image          Image
	Subnet         *Subnet
	// PrivateIP is the address the user chose; empty leaves it to the network.
	PrivateIP string
	// VPCDNS is set when the VPC has a DNS server for the VM to ask.
	VPCDNS         bool
	SecurityGroups []SecurityGroupRef
	CloudInit      *CloudInitConfig
	// Volumes are attached from the start.
	Volumes []Volume
	// InstallISO and DriverISO are set for an ISO install: the root disk is blank and they go in CD-ROMs.
	InstallISO *Image
	DriverISO  *Image
}

type VirtualMachineDetail struct {
	VirtualMachine   VirtualMachine `json:"virtualMachine"`
	RuntimeStatus    string         `json:"runtimeStatus"`
	FailureReason    string         `json:"failureReason"`
	FailureMessage   string         `json:"failureMessage"`
	VMIPhase         string         `json:"vmiPhase"`
	VMIIP            string         `json:"vmiIp"`
	NodeName         string         `json:"nodeName"`
	DataVolumePhase  string         `json:"dataVolumePhase"`
	DataVolumeStatus string         `json:"dataVolumeStatus"`
	PVCPhase         string         `json:"pvcPhase"`
	PVCCapacity      string         `json:"pvcCapacity"`
	ConsoleAvailable bool           `json:"consoleAvailable"`
	Events           []RuntimeEvent `json:"events"`
	// Subnet and Network describe where the VM is attached; both are nil for a VM on the pod network.
	Subnet  *Subnet  `json:"subnet,omitempty"`
	Network *Network `json:"network,omitempty"`
	// InternalName is the VM's name inside its VPC; empty when the VPC has no DNS server yet.
	InternalName string `json:"internalName,omitempty"`
	// SecurityGroups is empty for a VM on the pod network and for one created before security groups existed.
	SecurityGroups []SecurityGroupRef `json:"securityGroups"`
	FloatingIP     *FloatingIPRef     `json:"floatingIp,omitempty"`
}

type RuntimeEvent struct {
	Type    string `json:"type"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type PreflightCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type PreflightResult struct {
	Status string           `json:"status"`
	Checks []PreflightCheck `json:"checks"`
}
