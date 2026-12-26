package config

import (
	"strings"
	"testing"
)

func TestLoadDisablesNetworkProvisioningByDefault(t *testing.T) {
	t.Setenv("FJORD_NETWORK_PROVISIONING_ENABLED", "")

	cfg := Load()

	if cfg.NetworkProvisioningEnabled {
		t.Fatalf("expected network provisioning to be disabled by default")
	}
}

func TestLoadBalancerImage(t *testing.T) {
	t.Setenv("FJORD_LOAD_BALANCER_IMAGE", "")
	if got := Load().LoadBalancerImage; got != "docker.io/library/haproxy:3.4.10-alpine" {
		t.Errorf("default image %q", got)
	}
	t.Setenv("FJORD_LOAD_BALANCER_IMAGE", "registry.local/haproxy:1")
	if got := Load().LoadBalancerImage; got != "registry.local/haproxy:1" {
		t.Errorf("image from env %q", got)
	}
}

func TestLoadEnablesNetworkProvisioningFromEnv(t *testing.T) {
	t.Setenv("FJORD_NETWORK_PROVISIONING_ENABLED", "true")

	cfg := Load()

	if !cfg.NetworkProvisioningEnabled {
		t.Fatalf("expected network provisioning to be enabled from env")
	}
}

func TestReservedPrefixesDefaultsToClusterRanges(t *testing.T) {
	t.Setenv("FJORD_RESERVED_CIDRS", "")

	prefixes, err := Load().ReservedPrefixes()

	if err != nil || len(prefixes) != 4 || prefixes[0].String() != "10.244.0.0/16" {
		t.Fatalf("unexpected default reserved prefixes %v (err %v)", prefixes, err)
	}
}

func TestReservedPrefixesParsesEnvAndRejectsGarbage(t *testing.T) {
	t.Setenv("FJORD_RESERVED_CIDRS", " 10.0.1.5/24 , 172.31.0.0/16,")
	prefixes, err := Load().ReservedPrefixes()
	if err != nil || len(prefixes) != 2 || prefixes[0].String() != "10.0.1.0/24" {
		t.Fatalf("unexpected reserved prefixes %v (err %v)", prefixes, err)
	}

	t.Setenv("FJORD_RESERVED_CIDRS", "10.0.0.0/8,nope")
	if _, err := Load().ReservedPrefixes(); err == nil {
		t.Fatal("expected an error for an invalid reserved cidr")
	}
}

func TestLoadParsesVMDNSServers(t *testing.T) {
	t.Setenv("FJORD_VM_DNS_SERVERS", " 10.0.0.2 , 8.8.8.8,")
	cfg := Load()
	servers, err := cfg.VMDNSServerList()
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(servers) != 2 || servers[0] != "10.0.0.2" || servers[1] != "8.8.8.8" {
		t.Fatalf("unexpected servers: %#v", servers)
	}
	t.Setenv("FJORD_VM_DNS_SERVERS", "dns.example.com")
	if _, err := Load().VMDNSServerList(); err == nil {
		t.Fatalf("expected error for a non-IP DNS server")
	}
}

func TestLoadValidatesDiskAccessMode(t *testing.T) {
	if mode, err := Load().DiskAccessMode(); err != nil || mode != "ReadWriteOnce" {
		t.Fatalf("expected the ReadWriteOnce default, got %q (%v)", mode, err)
	}
	t.Setenv("FJORD_KUBEVIRT_DISK_ACCESS_MODE", "ReadWriteMany")
	if mode, err := Load().DiskAccessMode(); err != nil || mode != "ReadWriteMany" {
		t.Fatalf("expected ReadWriteMany, got %q (%v)", mode, err)
	}
	t.Setenv("FJORD_KUBEVIRT_DISK_ACCESS_MODE", "ReadOnlyMany")
	if _, err := Load().DiskAccessMode(); err == nil {
		t.Fatal("a VM root disk cannot be ReadOnlyMany")
	}
}

func TestEgressModeDefaultsToEIP(t *testing.T) {
	cfg := Load()
	if cfg.EgressMode != "eip" || cfg.CheckEgressMode() != nil {
		t.Fatalf("default egress mode = %q", cfg.EgressMode)
	}
	t.Setenv("FJORD_EGRESS_MODE", "nat")
	if Load().CheckEgressMode() == nil {
		t.Fatal("expected an unknown egress mode to be refused")
	}
}

func TestEgressBlockedListJoinsReservedExtraAndLinkLocal(t *testing.T) {
	t.Setenv("FJORD_RESERVED_CIDRS", "10.96.0.0/12")
	t.Setenv("FJORD_EGRESS_BLOCKED_CIDRS", " 172.31.50.7/24")
	got, err := Load().EgressBlockedList()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"10.96.0.0/12", "172.31.50.0/24", "169.254.0.0/16"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
	t.Setenv("FJORD_EGRESS_BLOCKED_CIDRS", "nope")
	if _, err := Load().EgressBlockedList(); err == nil {
		t.Fatal("expected an invalid blocked cidr to be refused")
	}
}

func TestEgressBlocksPrivateRangesByDefault(t *testing.T) {
	got, err := Load().EgressBlockedList()
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(got, ",")
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16"} {
		if !strings.Contains(joined, cidr) {
			t.Fatalf("default blocked list %v lacks %s", got, cidr)
		}
	}
}

func TestFloatingIPRanges(t *testing.T) {
	if got, err := Load().FloatingIPRanges(); err != nil || len(got) != 0 {
		t.Fatalf("default: %v %v", got, err)
	}
	t.Setenv("FJORD_FLOATING_IP_RANGE", "172.31.50.243-172.31.50.249, 172.31.50.200")
	got, err := Load().FloatingIPRanges()
	if err != nil || len(got) != 2 || got[0].First.String() != "172.31.50.243" || got[0].Last.String() != "172.31.50.249" || got[1].First != got[1].Last {
		t.Fatalf("got %v %v", got, err)
	}
	for _, bad := range []string{"172.31.50.249-172.31.50.243", "172.31.50.0/24", "x", "::1"} {
		t.Setenv("FJORD_FLOATING_IP_RANGE", bad)
		if _, err := Load().FloatingIPRanges(); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestLoadReadsSnapshotClass(t *testing.T) {
	t.Setenv("FJORD_SNAPSHOT_CLASS", "")
	if cfg := Load(); cfg.SnapshotClass != "" {
		t.Fatalf("default snapshot class %q, want empty (cluster default)", cfg.SnapshotClass)
	}
	t.Setenv("FJORD_SNAPSHOT_CLASS", "csi-nfs-snapclass")
	if cfg := Load(); cfg.SnapshotClass != "csi-nfs-snapclass" {
		t.Fatalf("snapshot class %q", cfg.SnapshotClass)
	}
}

func TestVPCDNS(t *testing.T) {
	if image, address, err := Load().VPCDNS(); err != nil || image != "registry.k8s.io/coredns/coredns:v1.12.1" || address != "198.18.0.53" {
		t.Errorf("default: %q %q %v", image, address, err)
	}
	t.Setenv("FJORD_VPC_DNS_IMAGE", "none")
	if image, address, err := Load().VPCDNS(); err != nil || image != "" || address != "198.18.0.53" {
		t.Errorf("off: %q %q %v", image, address, err)
	}
	for _, bad := range []string{"dns", "10.0.0.53", "::1", "127.0.0.53"} {
		t.Setenv("FJORD_VPC_DNS_ADDRESS", bad)
		if _, address, err := Load().VPCDNS(); err == nil {
			t.Errorf("%s accepted as %s", bad, address)
		}
	}
}

func TestImageUploadMaxBytes(t *testing.T) {
	t.Setenv("FJORD_IMAGE_UPLOAD_MAX_BYTES", "")
	if got, err := Load().ImageUploadMaxBytes(); err != nil || got != 1<<40 {
		t.Fatalf("default: %d %v", got, err)
	}
	t.Setenv("FJORD_IMAGE_UPLOAD_MAX_BYTES", "53687091200")
	if got, err := Load().ImageUploadMaxBytes(); err != nil || got != 50<<30 {
		t.Fatalf("set: %d %v", got, err)
	}
	for _, bad := range []string{"0", "-1", "50G"} {
		t.Setenv("FJORD_IMAGE_UPLOAD_MAX_BYTES", bad)
		if _, err := Load().ImageUploadMaxBytes(); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if got := Load().CDIUploadProxyURL; got != "https://cdi-uploadproxy.cdi.svc" {
		t.Fatalf("proxy %q", got)
	}
}

func TestImageAllowedPrefixes(t *testing.T) {
	if prefixes, err := Load().ImageAllowedPrefixes(); err != nil || len(prefixes) != 0 {
		t.Errorf("default: %v %v, want none", prefixes, err)
	}
	t.Setenv("FJORD_IMAGE_ALLOWED_CIDRS", "10.1.2.0/24, 192.168.7.9/32")
	if prefixes, err := Load().ImageAllowedPrefixes(); err != nil || len(prefixes) != 2 || prefixes[1].String() != "192.168.7.9/32" {
		t.Errorf("got %v %v", prefixes, err)
	}
	t.Setenv("FJORD_IMAGE_ALLOWED_CIDRS", "images.example")
	if _, err := Load().ImageAllowedPrefixes(); err == nil {
		t.Error("a name was accepted")
	}
}

func TestKubernetes(t *testing.T) {
	if versions, limit, err := Load().Kubernetes(); err != nil || len(versions) != 0 || limit != 5 {
		t.Errorf("default: %v, %d, %v", versions, limit, err)
	}
	t.Setenv("FJORD_KUBERNETES_VERSIONS", "v1.36.0,v1.37.0")
	t.Setenv("FJORD_KUBERNETES_MAX_CLUSTERS", "2")
	if versions, limit, err := Load().Kubernetes(); err != nil || strings.Join(versions, " ") != "v1.37.0 v1.36.0" || limit != 2 {
		t.Errorf("set: %v, %d, %v", versions, limit, err)
	}
	t.Setenv("FJORD_KUBERNETES_MAX_CLUSTERS", "many")
	if _, _, err := Load().Kubernetes(); err == nil {
		t.Error("took a limit that is no number")
	}
}
