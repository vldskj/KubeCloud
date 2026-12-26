package store

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var (
	// ErrSubnetCIDRInvalid is returned when a subnet CIDR cannot be parsed.
	ErrSubnetCIDRInvalid = errors.New("subnet cidr is invalid")
	// ErrSubnetCIDROutsideNetwork is returned when a subnet CIDR is not inside its VPC's CIDR.
	ErrSubnetCIDROutsideNetwork = errors.New("subnet cidr is outside the vpc cidr")
	// ErrNetworkCIDRInvalid is returned when a VPC CIDR is malformed, not private, or not a /16 to /28.
	ErrNetworkCIDRInvalid = errors.New("vpc cidr must be a private ipv4 range from /16 to /28")
	// ErrSubnetCIDROverlap is returned when a subnet CIDR overlaps another subnet in the same VPC.
	ErrSubnetCIDROverlap = errors.New("subnet cidr overlaps an existing subnet in the same vpc")
	// ErrSubnetInUse is returned when deleting a subnet that still has VMs or other resources.
	ErrSubnetInUse = errors.New("subnet is still in use")
	// ErrSubnetHostsNATGateway is returned when deleting the public subnet that hosts the VPC NAT gateway while other public subnets still depend on it.
	ErrSubnetHostsNATGateway = errors.New("subnet hosts the vpc nat gateway used by other public subnets")
	// ErrNetworkInUse is returned when deleting a VPC that still has subnets.
	ErrNetworkInUse = errors.New("network still has subnets")
	// ErrSubnetNameInvalid is returned when a subnet name has no letter or digit to make an ID from.
	ErrSubnetNameInvalid = errors.New("subnet name needs a letter or digit")
	// ErrNetworkNameTaken is returned when the project already has a VPC with the same name (compared as an ID).
	ErrNetworkNameTaken = errors.New("a vpc with this name already exists")
	// ErrSubnetNameTaken is returned when the VPC already has a subnet with the same name (compared as an ID).
	ErrSubnetNameTaken = errors.New("a subnet with this name already exists in the vpc")
	// ErrNotFound is returned when a network or subnet does not exist.
	ErrNotFound = errors.New("not found")
)

// normalizeCIDR validates a CIDR and returns its canonical masked form (e.g. 10.0.5.7/24 -> 10.0.5.0/24).
func normalizeCIDR(cidr string) (string, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() {
		return "", ErrSubnetCIDRInvalid
	}
	return prefix.Masked().String(), nil
}

// privateRanges are the RFC 1918 blocks a VPC CIDR must fall in.
var privateRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

// VPC CIDR size limits, as in AWS VPCs.
const (
	minNetworkPrefixBits = 16
	maxNetworkPrefixBits = 28
)

// NormalizeNetworkCIDR validates a VPC CIDR and returns its canonical masked form.
func NormalizeNetworkCIDR(cidr string) (string, error) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr))
	if err != nil || !prefix.Addr().Is4() {
		return "", ErrNetworkCIDRInvalid
	}
	if prefix.Bits() < minNetworkPrefixBits || prefix.Bits() > maxNetworkPrefixBits {
		return "", ErrNetworkCIDRInvalid
	}
	prefix = prefix.Masked()
	for _, private := range privateRanges {
		if cidrContains(private.String(), prefix.String()) {
			return prefix.String(), nil
		}
	}
	return "", ErrNetworkCIDRInvalid
}

// cidrContains reports whether inner lies entirely inside outer. Invalid inputs are treated as not contained.
func cidrContains(outer, inner string) bool {
	po, err := netip.ParsePrefix(outer)
	if err != nil {
		return false
	}
	pi, err := netip.ParsePrefix(inner)
	if err != nil {
		return false
	}
	return po.Bits() <= pi.Bits() && po.Masked().Contains(pi.Masked().Addr())
}

// defaultGateway returns the first usable host address of a CIDR (network address + 1).
func defaultGateway(cidr string) (string, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() {
		return "", ErrSubnetCIDRInvalid
	}
	return prefix.Masked().Addr().Next().String(), nil
}

// cidrsOverlap reports whether two CIDRs share any address. Invalid inputs are treated as non-overlapping.
func cidrsOverlap(a, b string) bool {
	pa, err := netip.ParsePrefix(a)
	if err != nil {
		return false
	}
	pb, err := netip.ParsePrefix(b)
	if err != nil {
		return false
	}
	return pa.Overlaps(pb)
}

// Subnet size limits: a /28 is the smallest that leaves room for the gateway, the NAT gateway and VMs.
const maxSubnetPrefixBits = 28

// ResourceKey is the part of a resource ID that a name becomes: two names with the same key cannot both be
// used in one VPC or project. An empty key means the name has no letter or digit to make an ID from.
func ResourceKey(name string) string {
	id := strings.ToLower(strings.TrimSpace(name))
	id = vmNameSanitizer.ReplaceAllString(id, "-")
	return strings.Trim(id, "-")
}

func makeResourceID(parts ...string) string {
	id := strings.ToLower(strings.TrimSpace(strings.Join(parts, "-")))
	id = vmNameSanitizer.ReplaceAllString(id, "-")
	id = strings.Trim(id, "-")
	if id == "" {
		return "net"
	}
	return id
}

func (p *Postgres) ListNetworks(ctx context.Context, projectID string) ([]domain.Network, error) {
	rows, err := p.pool.Query(ctx, `
SELECT id, project_id, name, COALESCE(cidr, ''), ovn_vpc_name, status, created_at
FROM networks
WHERE project_id = $1
ORDER BY created_at DESC, name`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var networks []domain.Network
	for rows.Next() {
		var n domain.Network
		if err := rows.Scan(&n.ID, &n.ProjectID, &n.Name, &n.CIDR, &n.OVNVPCName, &n.Status, &n.CreatedAt); err != nil {
			return nil, err
		}
		networks = append(networks, n)
	}
	return networks, rows.Err()
}

func (p *Postgres) GetNetwork(ctx context.Context, projectID string, networkID string) (domain.Network, error) {
	var n domain.Network
	err := p.pool.QueryRow(ctx, `
SELECT id, project_id, name, COALESCE(cidr, ''), ovn_vpc_name, status, created_at
FROM networks
WHERE project_id = $1 AND id = $2`, projectID, networkID).
		Scan(&n.ID, &n.ProjectID, &n.Name, &n.CIDR, &n.OVNVPCName, &n.Status, &n.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Network{}, ErrNotFound
	}
	return n, err
}

// CreateNetwork saves a VPC and its default security group.
func (p *Postgres) CreateNetwork(ctx context.Context, projectID string, name string, cidr string) (domain.Network, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return domain.Network{}, errors.New("network name is required")
	}
	canonicalCIDR, err := NormalizeNetworkCIDR(cidr)
	if err != nil {
		return domain.Network{}, err
	}
	id := makeResourceID(projectID, name)
	ovnVPCName := "fjord-vpc-" + id
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Network{}, err
	}
	defer tx.Rollback(ctx)
	var n domain.Network
	err = tx.QueryRow(ctx, `
INSERT INTO networks (id, project_id, name, cidr, ovn_vpc_name, status)
VALUES ($1, $2, $3, $4, $5, 'Ready')
RETURNING id, project_id, name, cidr, ovn_vpc_name, status, created_at`, id, projectID, name, canonicalCIDR, ovnVPCName).
		Scan(&n.ID, &n.ProjectID, &n.Name, &n.CIDR, &n.OVNVPCName, &n.Status, &n.CreatedAt)
	if isUniqueViolation(err) {
		return domain.Network{}, ErrNetworkNameTaken
	}
	if err != nil {
		return domain.Network{}, err
	}
	if _, err := tx.Exec(ctx, seedDefaultSecurityGroups); err != nil {
		return domain.Network{}, err
	}
	return n, tx.Commit(ctx)
}

func (p *Postgres) ListSubnets(ctx context.Context, projectID string, networkID string) ([]domain.Subnet, error) {
	rows, err := p.pool.Query(ctx, `
SELECT id, network_id, project_id, name, cidr, gateway, type, ovn_subnet_name, nad_name, status, created_at
FROM subnets
WHERE project_id = $1 AND network_id = $2
ORDER BY created_at DESC, name`, projectID, networkID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var subnets []domain.Subnet
	for rows.Next() {
		var s domain.Subnet
		if err := rows.Scan(&s.ID, &s.NetworkID, &s.ProjectID, &s.Name, &s.CIDR, &s.Gateway, &s.Type, &s.OVNSubnetName, &s.NADName, &s.Status, &s.CreatedAt); err != nil {
			return nil, err
		}
		subnets = append(subnets, s)
	}
	return subnets, rows.Err()
}

func (p *Postgres) GetSubnet(ctx context.Context, projectID string, subnetID string) (domain.Subnet, error) {
	var s domain.Subnet
	err := p.pool.QueryRow(ctx, `
SELECT id, network_id, project_id, name, cidr, gateway, type, ovn_subnet_name, nad_name, status, created_at
FROM subnets
WHERE project_id = $1 AND id = $2`, projectID, subnetID).
		Scan(&s.ID, &s.NetworkID, &s.ProjectID, &s.Name, &s.CIDR, &s.Gateway, &s.Type, &s.OVNSubnetName, &s.NADName, &s.Status, &s.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Subnet{}, ErrNotFound
	}
	return s, err
}

func (p *Postgres) CreateSubnet(ctx context.Context, projectID string, networkID string, name string, cidr string, subnetType string, gateway string) (domain.Subnet, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return domain.Subnet{}, errors.New("subnet name is required")
	}
	canonicalCIDR, err := normalizeCIDR(cidr)
	if err != nil {
		return domain.Subnet{}, err
	}
	if netip.MustParsePrefix(canonicalCIDR).Bits() > maxSubnetPrefixBits {
		return domain.Subnet{}, ErrSubnetCIDRInvalid
	}
	if ResourceKey(name) == "" {
		return domain.Subnet{}, ErrSubnetNameInvalid
	}
	if strings.TrimSpace(gateway) == "" {
		gateway, err = defaultGateway(canonicalCIDR)
		if err != nil {
			return domain.Subnet{}, err
		}
	} else if !isUsableHostGateway(canonicalCIDR, gateway) {
		return domain.Subnet{}, ErrSubnetCIDRInvalid
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Subnet{}, err
	}
	defer tx.Rollback(ctx)

	// Lock the parent network row to serialize concurrent subnet creation within the same VPC.
	var networkCIDR string
	if err := tx.QueryRow(ctx, `
SELECT COALESCE(cidr, '') FROM networks WHERE project_id = $1 AND id = $2
FOR UPDATE`, projectID, networkID).Scan(&networkCIDR); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Subnet{}, ErrNotFound
		}
		return domain.Subnet{}, err
	}
	if networkCIDR != "" && !cidrContains(networkCIDR, canonicalCIDR) {
		return domain.Subnet{}, ErrSubnetCIDROutsideNetwork
	}

	// Reject overlap with existing subnets in the same VPC.
	rows, err := tx.Query(ctx, `SELECT cidr FROM subnets WHERE network_id = $1`, networkID)
	if err != nil {
		return domain.Subnet{}, err
	}
	var existingCIDRs []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return domain.Subnet{}, err
		}
		existingCIDRs = append(existingCIDRs, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return domain.Subnet{}, err
	}
	for _, c := range existingCIDRs {
		if cidrsOverlap(canonicalCIDR, c) {
			return domain.Subnet{}, ErrSubnetCIDROverlap
		}
	}

	id := makeResourceID(networkID, name)
	ovnSubnetName := "fjord-subnet-" + id
	nadName := "fjord-net-" + id
	var s domain.Subnet
	err = tx.QueryRow(ctx, `
INSERT INTO subnets (id, network_id, project_id, name, cidr, gateway, type, ovn_subnet_name, nad_name, status)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'Ready')
RETURNING id, network_id, project_id, name, cidr, gateway, type, ovn_subnet_name, nad_name, status, created_at`,
		id, networkID, projectID, name, canonicalCIDR, gateway, subnetType, ovnSubnetName, nadName).
		Scan(&s.ID, &s.NetworkID, &s.ProjectID, &s.Name, &s.CIDR, &s.Gateway, &s.Type, &s.OVNSubnetName, &s.NADName, &s.Status, &s.CreatedAt)
	if isUniqueViolation(err) {
		return domain.Subnet{}, ErrSubnetNameTaken
	}
	if err != nil {
		return domain.Subnet{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return domain.Subnet{}, err
	}
	return s, nil
}

// DeleteSubnet deletes an unused subnet. clusterDelete, when given, removes it from the cluster once the database would
// let it go; when that fails the row stays, so that the subnet can be deleted again. The caller holds the VPC's lock.
func (p *Postgres) DeleteSubnet(ctx context.Context, projectID string, subnetID string, clusterDelete func() error) (domain.Subnet, error) {
	return clusterFirst(ctx, clusterDelete, func(ctx context.Context, commit bool) (domain.Subnet, error) {
		return p.deleteSubnet(ctx, projectID, subnetID, commit)
	})
}

// clusterFirst deletes a row after what it stands for in the cluster. It tries deleting the row before that, to learn
// whether it may go. No transaction is open during clusterDelete, which takes long and reads the database too: enough
// of those at once would each wait for a connection the others hold.
func clusterFirst[T any](ctx context.Context, clusterDelete func() error, remove func(ctx context.Context, commit bool) (T, error)) (T, error) {
	if clusterDelete != nil {
		if row, err := remove(ctx, false); err != nil {
			return row, err
		}
		if err := clusterDelete(); err != nil {
			var none T
			return none, err
		}
		// It is gone from the cluster, so the row must go, however long that took.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
	}
	return remove(ctx, true)
}

func (p *Postgres) deleteSubnet(ctx context.Context, projectID string, subnetID string, commit bool) (domain.Subnet, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Subnet{}, err
	}
	defer tx.Rollback(ctx)

	var s domain.Subnet
	err = tx.QueryRow(ctx, `
SELECT id, network_id, project_id, name, cidr, gateway, type, ovn_subnet_name, nad_name, status, created_at
FROM subnets
WHERE project_id = $1 AND id = $2
FOR UPDATE`, projectID, subnetID).
		Scan(&s.ID, &s.NetworkID, &s.ProjectID, &s.Name, &s.CIDR, &s.Gateway, &s.Type, &s.OVNSubnetName, &s.NADName, &s.Status, &s.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Subnet{}, ErrNotFound
	}
	if err != nil {
		return domain.Subnet{}, err
	}

	var vmCount int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM virtual_machines WHERE subnet_id = $1`, subnetID).Scan(&vmCount); err != nil {
		return domain.Subnet{}, err
	}
	if vmCount > 0 {
		return domain.Subnet{}, ErrSubnetInUse
	}

	// Before the foreign keys, which may name the DNS server first: it need not move for a subnet that stays.
	var hasContainers bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM containers WHERE subnet_id = $1)`, subnetID).Scan(&hasContainers); err != nil {
		return domain.Subnet{}, err
	}
	if hasContainers {
		return domain.Subnet{}, ErrSubnetHasContainers
	}
	var hasKubernetes bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM kubernetes_clusters WHERE subnet_id = $1)`, subnetID).Scan(&hasKubernetes); err != nil {
		return domain.Subnet{}, err
	}
	if hasKubernetes {
		return domain.Subnet{}, ErrSubnetHasKubernetes
	}

	if s.Type == "public" {
		// Lock the parent network row so a concurrent public subnet creation cannot slip past this check.
		if _, err := tx.Exec(ctx, `SELECT id FROM networks WHERE id = $1 FOR UPDATE`, s.NetworkID); err != nil {
			return domain.Subnet{}, err
		}
		publicSubnets, err := listPublicSubnets(ctx, tx, s.NetworkID)
		if err != nil {
			return domain.Subnet{}, err
		}
		if anchor, ok := domain.NATGatewayAnchor(publicSubnets); ok && anchor.ID == s.ID && len(publicSubnets) > 1 {
			return domain.Subnet{}, ErrSubnetHostsNATGateway
		}
	}

	// The foreign keys decide, so what is made in the subnet at the same moment cannot lose it.
	_, err = tx.Exec(ctx, `DELETE FROM subnets WHERE id = $1`, subnetID)
	if violatesForeignKey(err, "load_balancers_subnet") {
		return domain.Subnet{}, ErrSubnetHasLoadBalancers
	}
	if violatesForeignKey(err, "containers_subnet") {
		return domain.Subnet{}, ErrSubnetHasContainers
	}
	if violatesForeignKey(err, "kubernetes_clusters_subnet") {
		return domain.Subnet{}, ErrSubnetHasKubernetes
	}
	if violatesForeignKey(err, "vpc_dns_subnet") {
		return domain.Subnet{}, ErrSubnetHostsDNS
	}
	// Something else refers to it: a VM added at this moment, or what a newer version that was rolled back keeps
	// in subnets.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return domain.Subnet{}, ErrSubnetInUse
	}
	if err != nil {
		return domain.Subnet{}, err
	}

	if !commit {
		return s, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Subnet{}, err
	}
	return s, nil
}

func listPublicSubnets(ctx context.Context, tx pgx.Tx, networkID string) ([]domain.Subnet, error) {
	rows, err := tx.Query(ctx, `
SELECT id, type, created_at FROM subnets
WHERE network_id = $1 AND type = 'public'`, networkID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var subnets []domain.Subnet
	for rows.Next() {
		var s domain.Subnet
		if err := rows.Scan(&s.ID, &s.Type, &s.CreatedAt); err != nil {
			return nil, err
		}
		subnets = append(subnets, s)
	}
	return subnets, rows.Err()
}

// isUsableHostGateway reports whether host is a valid gateway address within cidr —
// i.e. it is inside the prefix but is neither the network address nor the broadcast address.
// Only IPv4 is supported.
func isUsableHostGateway(cidr string, host string) bool {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.Is4() || !prefix.Contains(addr) {
		return false
	}
	network := prefix.Masked().Addr()
	if addr == network {
		return false // network address is not a usable host
	}
	if addr == broadcastAddr(prefix) {
		return false // broadcast address is not a usable host
	}
	return true
}

// broadcastAddr returns the last (broadcast) address of an IPv4 prefix.
func broadcastAddr(prefix netip.Prefix) netip.Addr {
	b := prefix.Masked().Addr().As4()
	hostBits := 32 - prefix.Bits()
	for i := 0; i < hostBits; i++ {
		byteIdx := 3 - i/8
		bitIdx := uint(i % 8)
		b[byteIdx] |= 1 << bitIdx
	}
	return netip.AddrFrom4(b)
}

// DeleteNetwork deletes a VPC without subnets. clusterDelete is as for DeleteSubnet.
func (p *Postgres) DeleteNetwork(ctx context.Context, projectID string, networkID string, clusterDelete func() error) (domain.Network, error) {
	return clusterFirst(ctx, clusterDelete, func(ctx context.Context, commit bool) (domain.Network, error) {
		return p.deleteNetwork(ctx, projectID, networkID, commit)
	})
}

func (p *Postgres) deleteNetwork(ctx context.Context, projectID string, networkID string, commit bool) (domain.Network, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Network{}, err
	}
	defer tx.Rollback(ctx)

	var n domain.Network
	err = tx.QueryRow(ctx, `
SELECT id, project_id, name, COALESCE(cidr, ''), ovn_vpc_name, status, created_at
FROM networks
WHERE project_id = $1 AND id = $2
FOR UPDATE`, projectID, networkID).
		Scan(&n.ID, &n.ProjectID, &n.Name, &n.CIDR, &n.OVNVPCName, &n.Status, &n.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Network{}, ErrNotFound
	}
	if err != nil {
		return domain.Network{}, err
	}

	var subnetCount int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM subnets WHERE network_id = $1`, networkID).Scan(&subnetCount); err != nil {
		return domain.Network{}, err
	}
	if subnetCount > 0 {
		return domain.Network{}, ErrNetworkInUse
	}

	// The VPC's security groups go with it: without subnets no VM uses them. Their rules go first, because
	// groups may reference each other.
	if _, err := tx.Exec(ctx, `
DELETE FROM security_group_rules WHERE security_group_id IN (SELECT id FROM security_groups WHERE network_id = $1)`, networkID); err != nil {
		return domain.Network{}, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM networks WHERE id = $1`, networkID); err != nil {
		return domain.Network{}, err
	}

	if !commit {
		return n, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Network{}, err
	}
	return n, nil
}
