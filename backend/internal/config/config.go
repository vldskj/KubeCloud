package config

import (
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type Config struct {
	Addr        string
	Version     string
	DatabaseURL string
	CORSOrigin  string
	// BootstrapAdminPassword is the first admin's, read only while there are no users. It has to be changed at login,
	// unless BootstrapAdminKeepPassword is on, which also allows a short one. That is for development only.
	BootstrapAdminPassword     string
	BootstrapAdminKeepPassword bool
	// CookieSecure keeps browsers from sending the session over plain HTTP. Turn it off only where there is no HTTPS.
	CookieSecure               bool
	KubeVirtEnabled            bool
	KubeconfigPath             string
	KubeVirtNamespace          string
	KubeVirtStorageClassName   string
	NetworkProvisioningEnabled bool
	OVNExternalNetwork         string
	// EgressMode is how public subnets get out: "eip" through a kube-ovn VPC NAT gateway with EIPs on the
	// external network, or "node" through a gateway pod masquerading to the node address (no external network).
	EgressMode string
	// EgressGatewayImage is the node egress gateway image; it needs sh, ip, sysctl and iptables.
	EgressGatewayImage string
	// EgressBlockedCIDRs is a comma-separated list of ranges public subnets may not reach through the node
	// egress gateway, on top of ReservedCIDRs and link-local. The default is every private and shared range,
	// which covers the node network and anything else the nodes can reach privately.
	EgressBlockedCIDRs string
	// LoadBalancerImage is the HAProxy image load balancers run; it needs sh, nc and awk.
	LoadBalancerImage string
	// ContainerNamespace is where containers' pods run, apart from the VMs, as the API may open a shell in them.
	ContainerNamespace string
	// ContainerRuntimeClass is the RuntimeClass that gives each container a virtual machine of its own. Without
	// it in the cluster, containers are off.
	ContainerRuntimeClass string
	// VPCDNSImage is the CoreDNS image of the DNS server each VPC gets, with which VMs find each other by name.
	// "none" turns it off and removes the servers.
	VPCDNSImage string
	// VPCDNSAddress is what VMs ask, in every VPC. No VPC and nothing VMs need may use it.
	VPCDNSAddress string
	// FloatingIPRange is a comma-separated list of the addresses given out as floating IPs, each one address
	// or a "first-last" range. They must be on OVNExternalNetwork and in its excludeIps, so kube-ovn does not
	// hand them out itself. Empty turns floating IPs off.
	FloatingIPRange string
	// ReservedCIDRs is a comma-separated list of ranges VPC CIDRs must not overlap: the cluster's pod,
	// service and kube-ovn internal ranges, plus the node network when NAT egress uses it.
	ReservedCIDRs string
	// ImageAllowedCIDRs is a comma-separated list of internal ranges image URLs may lead to. By default they may
	// only lead to public addresses.
	ImageAllowedCIDRs string
	// VMDNSServers is a comma-separated list of DNS server IPs for VMs attached to a VPC subnet.
	VMDNSServers string
	// KubeVirtDiskAccessMode is the access mode of VM root disks: ReadWriteOnce or ReadWriteMany.
	KubeVirtDiskAccessMode string
	// KubernetesNamespace holds the control planes of users' Kubernetes clusters. KubernetesVersions lists the
	// versions they can have, separated by commas; empty turns the feature off. KubernetesMaxClusters is how many
	// there may be in all projects together: they share one etcd.
	KubernetesNamespace   string
	KubernetesVersions    string
	KubernetesMaxClusters string
	// KubernetesWorkerImage is the URL of the Ubuntu 24.04 cloud image workers start from.
	KubernetesWorkerImage string
	// SnapshotClass is the VolumeSnapshotClass volume snapshots use; empty uses the cluster's default.
	SnapshotClass string
	// ImageUploadMax is the largest image file an upload may register, in bytes; see ImageUploadMaxBytes.
	ImageUploadMax string
	// CDIUploadProxyURL is where uploaded image files go: CDI's upload proxy service.
	CDIUploadProxyURL string
}

func Load() Config {
	return Config{
		Addr:                       env("FJORD_API_ADDR", ":8080"),
		Version:                    env("FJORD_VERSION", "dev"),
		DatabaseURL:                env("DATABASE_URL", "postgres://fjord:fjord@localhost:5432/fjord?sslmode=disable"),
		CORSOrigin:                 env("FJORD_CORS_ORIGIN", "http://localhost:5173"),
		BootstrapAdminPassword:     env("FJORD_BOOTSTRAP_ADMIN_PASSWORD", ""),
		BootstrapAdminKeepPassword: env("FJORD_BOOTSTRAP_ADMIN_KEEP_PASSWORD", "false") == "true",
		CookieSecure:               env("FJORD_COOKIE_SECURE", "true") != "false",
		KubeVirtEnabled:            env("FJORD_KUBEVIRT_ENABLED", "false") == "true",
		KubeconfigPath:             env("KUBECONFIG", ""),
		KubeVirtNamespace:          env("FJORD_KUBEVIRT_NAMESPACE", "fjord-vms"),
		KubeVirtStorageClassName:   env("FJORD_KUBEVIRT_STORAGE_CLASS", "test-delete"),
		NetworkProvisioningEnabled: env("FJORD_NETWORK_PROVISIONING_ENABLED", "false") == "true",
		OVNExternalNetwork:         env("FJORD_OVN_EXTERNAL_NETWORK", "ovn-vpc-external-network"),
		EgressMode:                 env("FJORD_EGRESS_MODE", "eip"),
		EgressGatewayImage:         env("FJORD_EGRESS_GATEWAY_IMAGE", "docker.io/kubeovn/kube-ovn:v1.16.14"),
		LoadBalancerImage:          env("FJORD_LOAD_BALANCER_IMAGE", "docker.io/library/haproxy:3.4.10-alpine"),
		ContainerNamespace:         env("FJORD_CONTAINER_NAMESPACE", "fjord-containers"),
		ContainerRuntimeClass:      env("FJORD_CONTAINER_RUNTIME_CLASS", "kata-qemu"),
		KubernetesNamespace:        env("FJORD_KUBERNETES_NAMESPACE", "fjord-kubernetes"),
		KubernetesVersions:         env("FJORD_KUBERNETES_VERSIONS", ""),
		KubernetesMaxClusters:      env("FJORD_KUBERNETES_MAX_CLUSTERS", "5"),
		KubernetesWorkerImage:      env("FJORD_KUBERNETES_WORKER_IMAGE", "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img"),
		VPCDNSImage:                env("FJORD_VPC_DNS_IMAGE", "registry.k8s.io/coredns/coredns:v1.12.1"),
		VPCDNSAddress:              env("FJORD_VPC_DNS_ADDRESS", "198.18.0.53"),
		EgressBlockedCIDRs:         env("FJORD_EGRESS_BLOCKED_CIDRS", "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,100.64.0.0/10"),
		FloatingIPRange:            env("FJORD_FLOATING_IP_RANGE", ""),
		ImageAllowedCIDRs:          env("FJORD_IMAGE_ALLOWED_CIDRS", ""),
		// Defaults: Cilium pod CIDR, Kubernetes service CIDR, kube-ovn default and join subnets.
		VMDNSServers:           env("FJORD_VM_DNS_SERVERS", ""),
		KubeVirtDiskAccessMode: env("FJORD_KUBEVIRT_DISK_ACCESS_MODE", "ReadWriteOnce"),
		SnapshotClass:          env("FJORD_SNAPSHOT_CLASS", ""),
		ImageUploadMax:         env("FJORD_IMAGE_UPLOAD_MAX_BYTES", "1099511627776"),
		CDIUploadProxyURL:      env("FJORD_CDI_UPLOAD_PROXY_URL", "https://cdi-uploadproxy.cdi.svc"),
		ReservedCIDRs:          env("FJORD_RESERVED_CIDRS", "10.244.0.0/16,10.96.0.0/12,10.16.0.0/16,100.64.0.0/16"),
	}
}

// VPCDNS returns the image and address of the VPCs' DNS servers. The image is empty when they are turned off; the
// address is checked all the same, as routes to it may still have to be removed.
func (c Config) VPCDNS() (image, address string, err error) {
	addr, err := netip.ParseAddr(c.VPCDNSAddress)
	if err != nil || !addr.Is4() {
		return "", "", fmt.Errorf("FJORD_VPC_DNS_ADDRESS: invalid ipv4 address %q", c.VPCDNSAddress)
	}
	if addr.IsPrivate() || addr.IsLoopback() || addr.IsMulticast() || addr.IsUnspecified() {
		// VPC ranges are private, so a private address could be a VM's.
		return "", "", fmt.Errorf("FJORD_VPC_DNS_ADDRESS: %s cannot be used", addr)
	}
	if c.VPCDNSImage != "none" {
		image = c.VPCDNSImage
	}
	return image, addr.String(), nil
}

// Kubernetes returns the versions on offer, newest first and none when the feature is off, and the most clusters
// there may be.
func (c Config) Kubernetes() (versions []string, maxClusters int, err error) {
	if versions, err = domain.ParseKubernetesVersions(c.KubernetesVersions); err != nil {
		return nil, 0, fmt.Errorf("FJORD_KUBERNETES_VERSIONS: %w", err)
	}
	if maxClusters, err = strconv.Atoi(c.KubernetesMaxClusters); err != nil || maxClusters < 0 {
		return nil, 0, fmt.Errorf("FJORD_KUBERNETES_MAX_CLUSTERS: %q is not a number of clusters", c.KubernetesMaxClusters)
	}
	return versions, maxClusters, nil
}

// FloatingIPRanges parses FloatingIPRange.
func (c Config) FloatingIPRanges() ([]domain.IPRange, error) {
	var ranges []domain.IPRange
	for _, raw := range strings.Split(c.FloatingIPRange, ",") {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		first, last, isRange := strings.Cut(raw, "-")
		if !isRange {
			last = first
		}
		a, errA := netip.ParseAddr(strings.TrimSpace(first))
		b, errB := netip.ParseAddr(strings.TrimSpace(last))
		if errA != nil || errB != nil || !a.Is4() || !b.Is4() || b.Less(a) {
			return nil, fmt.Errorf("FJORD_FLOATING_IP_RANGE: %q must be an ipv4 address or first-last", raw)
		}
		ranges = append(ranges, domain.IPRange{First: a, Last: b})
	}
	return ranges, nil
}

// ReservedPrefixes parses ReservedCIDRs.
func (c Config) ReservedPrefixes() ([]netip.Prefix, error) {
	return parsePrefixes("FJORD_RESERVED_CIDRS", c.ReservedCIDRs)
}

// ImageAllowedPrefixes parses ImageAllowedCIDRs.
func (c Config) ImageAllowedPrefixes() ([]netip.Prefix, error) {
	return parsePrefixes("FJORD_IMAGE_ALLOWED_CIDRS", c.ImageAllowedCIDRs)
}

func parsePrefixes(name string, list string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix
	for _, raw := range strings.Split(list, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid cidr %q: %w", name, raw, err)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes, nil
}

// EgressBlockedList is the ranges the node egress gateway refuses to forward VPC traffic to: the reserved
// ranges (cluster networks), EgressBlockedCIDRs, and link-local, which holds cloud metadata services.
func (c Config) EgressBlockedList() ([]string, error) {
	reserved, err := c.ReservedPrefixes()
	if err != nil {
		return nil, err
	}
	extra, err := parsePrefixes("FJORD_EGRESS_BLOCKED_CIDRS", c.EgressBlockedCIDRs)
	if err != nil {
		return nil, err
	}
	var blocked []string
	for _, p := range append(reserved, extra...) {
		blocked = append(blocked, p.String())
	}
	return append(blocked, "169.254.0.0/16"), nil
}

// CheckEgressMode validates EgressMode.
func (c Config) CheckEgressMode() error {
	switch c.EgressMode {
	case "eip", "node":
		return nil
	default:
		return fmt.Errorf("FJORD_EGRESS_MODE: %q must be eip or node", c.EgressMode)
	}
}

// DiskAccessMode validates KubeVirtDiskAccessMode. ReadWriteMany needs a storage class that supports it,
// such as NFS, and lets KubeVirt live-migrate VMs.
func (c Config) DiskAccessMode() (string, error) {
	switch c.KubeVirtDiskAccessMode {
	case "ReadWriteOnce", "ReadWriteMany":
		return c.KubeVirtDiskAccessMode, nil
	default:
		return "", fmt.Errorf("FJORD_KUBEVIRT_DISK_ACCESS_MODE: %q must be ReadWriteOnce or ReadWriteMany", c.KubeVirtDiskAccessMode)
	}
}

// VMDNSServerList parses VMDNSServers.
func (c Config) VMDNSServerList() ([]string, error) {
	var servers []string
	for _, raw := range strings.Split(c.VMDNSServers, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			return nil, fmt.Errorf("FJORD_VM_DNS_SERVERS: invalid ip %q: %w", raw, err)
		}
		servers = append(servers, addr.String())
	}
	return servers, nil
}

func env(key string, fallback string) string {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	return value
}

// ImageUploadMaxBytes returns the largest image file an upload may register: 1 TiB unless set, as Glance.
func (c Config) ImageUploadMaxBytes() (int64, error) {
	n, err := strconv.ParseInt(c.ImageUploadMax, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("FJORD_IMAGE_UPLOAD_MAX_BYTES: a positive number of bytes, got %q", c.ImageUploadMax)
	}
	return n, nil
}
