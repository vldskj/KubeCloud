package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

var (
	// ErrLoadBalancerNameTaken is returned when the VPC already has a load balancer with this name, ignoring case.
	ErrLoadBalancerNameTaken = errors.New("a load balancer with this name already exists in the vpc")
	// ErrInvalidLoadBalancerName is returned for a blank name or one over 63 characters.
	ErrInvalidLoadBalancerName = errors.New("load balancer name must be 1 to 63 characters")
	// ErrLoadBalancerTarget is returned for a target that is not a VM or container of the project on a subnet of
	// the load balancer's VPC, or that is being deleted.
	ErrLoadBalancerTarget = errors.New("a target must be a virtual machine or container in the vpc of the load balancer")
	// ErrInvalidListeners is returned for a malformed listener list; the wrapping error says what is wrong.
	ErrInvalidListeners = domain.ErrInvalidListeners
	// ErrSubnetHasLoadBalancers is returned when deleting a subnet that holds a load balancer.
	ErrSubnetHasLoadBalancers = errors.New("subnet still has load balancers")
	// ErrLoadBalancerIPTaken is returned when another load balancer of the subnet has this private IP.
	ErrLoadBalancerIPTaken = errors.New("the subnet already has a load balancer with this private ip")
)

// ErrLoadBalancerDeleting is returned when changing a load balancer that is being deleted.
var ErrLoadBalancerDeleting = errors.New("the load balancer is being deleted")

const maxLoadBalancerName = 63

const loadBalancerSchema = `
CREATE TABLE IF NOT EXISTS load_balancers (
  id text PRIMARY KEY,
  project_id text NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  network_id text NOT NULL REFERENCES networks(id) ON DELETE CASCADE,
  -- No cascade: a subnet with a load balancer cannot be deleted.
  subnet_id text NOT NULL CONSTRAINT load_balancers_subnet REFERENCES subnets(id),
  name text NOT NULL,
  private_ip text NOT NULL,
  status text NOT NULL DEFAULT 'Provisioning' CHECK (status IN ('Provisioning', 'Ready')),
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT load_balancers_address UNIQUE (subnet_id, private_ip)
);
-- Set when deleting was requested; the row goes once the cluster is done.
ALTER TABLE load_balancers ADD COLUMN IF NOT EXISTS deleting boolean NOT NULL DEFAULT false;
CREATE UNIQUE INDEX IF NOT EXISTS load_balancers_name_lower ON load_balancers (network_id, lower(name));

CREATE TABLE IF NOT EXISTS load_balancer_listeners (
  load_balancer_id text NOT NULL REFERENCES load_balancers(id) ON DELETE CASCADE,
  port integer NOT NULL CHECK (port BETWEEN 1 AND 65535),
  target_port integer NOT NULL CHECK (target_port BETWEEN 1 AND 65535),
  algorithm text NOT NULL CHECK (algorithm IN ('round_robin', 'least_connections', 'source_ip')),
  allowed_cidrs text[] NOT NULL,
  PRIMARY KEY (load_balancer_id, port)
);

CREATE TABLE IF NOT EXISTS load_balancer_targets (
  load_balancer_id text NOT NULL,
  port integer NOT NULL,
  vm_id text NOT NULL REFERENCES virtual_machines(id) ON DELETE CASCADE,
  PRIMARY KEY (load_balancer_id, port, vm_id),
  FOREIGN KEY (load_balancer_id, port) REFERENCES load_balancer_listeners(load_balancer_id, port) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS load_balancer_targets_by_vm ON load_balancer_targets (vm_id);
`

const loadBalancerSelect = `
SELECT lb.id, lb.project_id, lb.network_id, n.name, lb.subnet_id, s.name, lb.name, lb.private_ip,
  CASE WHEN lb.deleting THEN 'Deleting' ELSE lb.status END, lb.created_at, f.id, host(f.address)
FROM load_balancers lb
JOIN networks n ON n.id = lb.network_id
JOIN subnets s ON s.id = lb.subnet_id
LEFT JOIN floating_ips f ON f.target_type = 'load_balancer' AND f.target_id = lb.id
`

func scanLoadBalancer(row pgx.CollectableRow) (domain.LoadBalancer, error) {
	lb := domain.LoadBalancer{Listeners: []domain.LoadBalancerListener{}}
	var fipID, fipAddress *string
	err := row.Scan(&lb.ID, &lb.ProjectID, &lb.NetworkID, &lb.NetworkName, &lb.SubnetID, &lb.SubnetName, &lb.Name, &lb.PrivateIP, &lb.Status, &lb.CreatedAt, &fipID, &fipAddress)
	if fipID != nil {
		lb.FloatingIP = &domain.FloatingIPRef{ID: *fipID, Address: *fipAddress}
	}
	lb.OVNName = "fjord-" + lb.ID
	return lb, err
}

type loadBalancerListenerRow struct {
	loadBalancerID string
	listener       domain.LoadBalancerListener
}

func scanLoadBalancerListener(row pgx.CollectableRow) (loadBalancerListenerRow, error) {
	var r loadBalancerListenerRow
	l := &r.listener
	err := row.Scan(&r.loadBalancerID, &l.Port, &l.TargetPort, &l.Algorithm, &l.AllowedCIDRs)
	l.Targets = []domain.LoadBalancerTarget{}
	return r, err
}

type loadBalancerTargetRow struct {
	loadBalancerID string
	port           int
	target         domain.LoadBalancerTarget
}

func scanLoadBalancerTarget(row pgx.CollectableRow) (loadBalancerTargetRow, error) {
	// The cluster fills in the rest of a target.
	r := loadBalancerTargetRow{target: domain.LoadBalancerTarget{Status: "unknown"}}
	subnet := &r.target.Subnet
	err := row.Scan(&r.loadBalancerID, &r.port, &r.target.VMID, &r.target.VMName, &r.target.ContainerID, &r.target.ContainerName, &r.target.PrivateIP, &subnet.ID, &subnet.CIDR, &subnet.Gateway, &subnet.Type, &r.target.ReservedIPs)
	return r, err
}

// queryLoadBalancers returns the load balancers matching where, with their listeners and targets.
func queryLoadBalancers(ctx context.Context, q querier, where string, args ...any) ([]domain.LoadBalancer, error) {
	lbs, err := queryAll(ctx, q, scanLoadBalancer, loadBalancerSelect+where, args...)
	if err != nil || len(lbs) == 0 {
		return lbs, err
	}
	ids := make([]string, len(lbs))
	byID := make(map[string]*domain.LoadBalancer, len(lbs))
	for i := range lbs {
		ids[i] = lbs[i].ID
		byID[lbs[i].ID] = &lbs[i]
	}
	listeners, err := queryAll(ctx, q, scanLoadBalancerListener, `
SELECT load_balancer_id, port, target_port, algorithm, allowed_cidrs FROM load_balancer_listeners
WHERE load_balancer_id = ANY($1) ORDER BY load_balancer_id, port`, ids)
	if err != nil {
		return nil, err
	}
	for _, r := range listeners {
		lb := byID[r.loadBalancerID]
		lb.Listeners = append(lb.Listeners, r.listener)
	}
	targets, err := queryAll(ctx, q, scanLoadBalancerTarget, `
SELECT t.load_balancer_id, t.port, t.vm_id, t.vm_name, t.container_id, t.container_name, t.private_ip, s.id, s.cidr, s.gateway, s.type,
  ARRAY(SELECT private_ip FROM load_balancers WHERE subnet_id = s.id UNION ALL SELECT private_ip FROM containers WHERE subnet_id = s.id
    UNION ALL SELECT private_ip FROM vpc_dns WHERE subnet_id = s.id
    UNION ALL SELECT private_ip FROM kubernetes_clusters WHERE subnet_id = s.id)
FROM (
  SELECT t.load_balancer_id, t.port, v.id AS vm_id, v.name AS vm_name, '' AS container_id, '' AS container_name, '' AS private_ip, v.subnet_id
  FROM load_balancer_targets t JOIN virtual_machines v ON v.id = t.vm_id
  UNION ALL
  SELECT t.load_balancer_id, t.port, '', '', c.id, c.name, c.private_ip, c.subnet_id
  FROM load_balancer_container_targets t JOIN containers c ON c.id = t.container_id
) t
JOIN subnets s ON s.id = t.subnet_id
WHERE t.load_balancer_id = ANY($1) ORDER BY t.container_id <> '', t.vm_name, t.container_name, t.vm_id, t.container_id`, ids)
	if err != nil {
		return nil, err
	}
	for _, r := range targets {
		lb := byID[r.loadBalancerID]
		for i := range lb.Listeners {
			if lb.Listeners[i].Port == r.port {
				lb.Listeners[i].Targets = append(lb.Listeners[i].Targets, r.target)
			}
		}
	}
	return lbs, nil
}

func oneLoadBalancer(ctx context.Context, q querier, where string, args ...any) (domain.LoadBalancer, error) {
	found, err := queryLoadBalancers(ctx, q, where, args...)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	if len(found) == 0 {
		return domain.LoadBalancer{}, ErrNotFound
	}
	return found[0], nil
}

// readLoadBalancers reads in one snapshot, so a load balancer is never paired with listeners or targets
// from a different moment.
func (p *Postgres) readLoadBalancers(ctx context.Context, where string, args ...any) ([]domain.LoadBalancer, error) {
	tx, err := p.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	return queryLoadBalancers(ctx, tx, where, args...)
}

// ListLoadBalancers lists a project's load balancers, of one VPC when networkID is set.
func (p *Postgres) ListLoadBalancers(ctx context.Context, projectID, networkID string) ([]domain.LoadBalancer, error) {
	return p.readLoadBalancers(ctx, `
WHERE lb.project_id = $1 AND ($2 = '' OR lb.network_id = $2) ORDER BY n.name, lb.name, lb.id`, projectID, networkID)
}

func (p *Postgres) GetLoadBalancer(ctx context.Context, projectID, id string) (domain.LoadBalancer, error) {
	found, err := p.readLoadBalancers(ctx, `WHERE lb.project_id = $1 AND lb.id = $2`, projectID, id)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	if len(found) == 0 {
		return domain.LoadBalancer{}, ErrNotFound
	}
	return found[0], nil
}

// ListLoadBalancersOfVM lists the load balancers that have the VM as a target.
func (p *Postgres) ListLoadBalancersOfVM(ctx context.Context, projectID, vmID string) ([]domain.LoadBalancer, error) {
	return p.readLoadBalancers(ctx, `
WHERE lb.project_id = $1 AND lb.id IN (SELECT load_balancer_id FROM load_balancer_targets WHERE vm_id = $2)
ORDER BY n.name, lb.name, lb.id`, projectID, vmID)
}

// ListAllLoadBalancers lists every project's load balancers, to write them all to the cluster.
func (p *Postgres) ListAllLoadBalancers(ctx context.Context) ([]domain.LoadBalancer, error) {
	return p.readLoadBalancers(ctx, `ORDER BY lb.id`)
}

// CreateLoadBalancer saves a load balancer with the private IP the caller picked.
func (p *Postgres) CreateLoadBalancer(ctx context.Context, projectID, subnetID, name, privateIP string, listeners []domain.LoadBalancerListenerInput) (domain.LoadBalancer, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxLoadBalancerName {
		return domain.LoadBalancer{}, ErrInvalidLoadBalancerName
	}
	listeners, err := domain.NormalizeListeners(listeners)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	suffix, err := randomID()
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	id := "lb-" + suffix
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	defer tx.Rollback(ctx)
	// Subnet first, then network, the order DeleteSubnet takes them in; the insert would take the same locks
	// in the other order.
	tag, err := tx.Exec(ctx, `SELECT 1 FROM subnets WHERE project_id = $1 AND id = $2 FOR KEY SHARE`, projectID, subnetID)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	if tag.RowsAffected() == 0 {
		return domain.LoadBalancer{}, ErrNotFound
	}
	// CreateContainer and CreateKubernetesCluster lock the subnet too, so neither takes the address after this.
	var taken bool
	if err := tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM containers WHERE subnet_id = $1 AND private_ip = $2)
  OR EXISTS (SELECT 1 FROM kubernetes_clusters WHERE subnet_id = $1 AND private_ip = $2)`, subnetID, privateIP).Scan(&taken); err != nil {
		return domain.LoadBalancer{}, err
	}
	if taken {
		return domain.LoadBalancer{}, ErrLoadBalancerIPTaken
	}
	tag, err = tx.Exec(ctx, `
INSERT INTO load_balancers (id, project_id, network_id, subnet_id, name, private_ip)
SELECT $1, project_id, network_id, id, $4, $5 FROM subnets WHERE project_id = $2 AND id = $3`, id, projectID, subnetID, name, privateIP)
	switch {
	case violatesUnique(err, "load_balancers_name_lower"):
		return domain.LoadBalancer{}, ErrLoadBalancerNameTaken
	case violatesUnique(err, "load_balancers_address"):
		return domain.LoadBalancer{}, ErrLoadBalancerIPTaken
	case err != nil:
		return domain.LoadBalancer{}, err
	case tag.RowsAffected() == 0:
		return domain.LoadBalancer{}, ErrNotFound
	}
	if err := lockTargets(ctx, tx, projectID, id, listeners); err != nil {
		return domain.LoadBalancer{}, err
	}
	if err := saveListeners(ctx, tx, id, listeners); err != nil {
		return domain.LoadBalancer{}, err
	}
	lb, err := oneLoadBalancer(ctx, tx, `WHERE lb.id = $1`, id)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	return lb, tx.Commit(ctx)
}

// ReplaceLoadBalancerListeners replaces all listeners and their targets.
func (p *Postgres) ReplaceLoadBalancerListeners(ctx context.Context, projectID, id string, listeners []domain.LoadBalancerListenerInput) (domain.LoadBalancer, error) {
	listeners, err := domain.NormalizeListeners(listeners)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	defer tx.Rollback(ctx)
	var deleting bool
	err = tx.QueryRow(ctx, `SELECT deleting FROM load_balancers WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, id).Scan(&deleting)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return domain.LoadBalancer{}, ErrNotFound
	case err != nil:
		return domain.LoadBalancer{}, err
	case deleting:
		return domain.LoadBalancer{}, ErrLoadBalancerDeleting
	}
	// The VMs are locked before the old targets are deleted: DeleteVirtualMachine takes a VM and then its
	// targets, and the other order can wait in a circle.
	if err := lockTargets(ctx, tx, projectID, id, listeners); err != nil {
		return domain.LoadBalancer{}, err
	}
	// The targets go with their listeners.
	if _, err := tx.Exec(ctx, `DELETE FROM load_balancer_listeners WHERE load_balancer_id = $1`, id); err != nil {
		return domain.LoadBalancer{}, err
	}
	if err := saveListeners(ctx, tx, id, listeners); err != nil {
		return domain.LoadBalancer{}, err
	}
	lb, err := oneLoadBalancer(ctx, tx, `WHERE lb.id = $1`, id)
	if err != nil {
		return domain.LoadBalancer{}, err
	}
	return lb, tx.Commit(ctx)
}

// lockTargets locks the VMs and containers the listeners name, so none can be deleted before its target row
// exists, and checks that each is one of the load balancer's VPC.
func lockTargets(ctx context.Context, tx pgx.Tx, projectID, id string, listeners []domain.LoadBalancerListenerInput) error {
	var vms, containers []string
	for _, l := range listeners {
		vms = append(vms, l.VMIDs...)
		containers = append(containers, l.ContainerIDs...)
	}
	for _, kind := range []struct {
		ids   []string
		query string
	}{
		{vms, `
SELECT t.id FROM virtual_machines t
JOIN subnets s ON s.id = t.subnet_id
JOIN load_balancers lb ON lb.network_id = s.network_id
WHERE lb.id = $1 AND t.project_id = $2 AND t.id = ANY($3)
ORDER BY t.id FOR SHARE OF t`},
		{containers, `
SELECT t.id FROM containers t
JOIN subnets s ON s.id = t.subnet_id
JOIN load_balancers lb ON lb.network_id = s.network_id
WHERE lb.id = $1 AND t.project_id = $2 AND t.id = ANY($3) AND NOT t.deleting
ORDER BY t.id FOR SHARE OF t`},
	} {
		slices.Sort(kind.ids)
		wanted := slices.Compact(kind.ids)
		if len(wanted) == 0 {
			continue
		}
		locked, err := queryAll(ctx, tx, pgx.RowTo[string], kind.query, id, projectID, wanted)
		if err != nil {
			return err
		}
		if len(locked) != len(wanted) {
			return ErrLoadBalancerTarget
		}
	}
	return nil
}

// saveListeners writes listeners and targets of a load balancer that has none.
func saveListeners(ctx context.Context, tx pgx.Tx, id string, listeners []domain.LoadBalancerListenerInput) error {
	for _, l := range listeners {
		if _, err := tx.Exec(ctx, `
INSERT INTO load_balancer_listeners (load_balancer_id, port, target_port, algorithm, allowed_cidrs) VALUES ($1, $2, $3, $4, $5)`,
			id, l.Port, l.TargetPort, l.Algorithm, l.AllowedCIDRs); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO load_balancer_targets (load_balancer_id, port, vm_id) SELECT $1, $2, unnest($3::text[])`, id, l.Port, l.VMIDs); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO load_balancer_container_targets (load_balancer_id, port, container_id) SELECT $1, $2, unnest($3::text[])`, id, l.Port, l.ContainerIDs); err != nil {
			return err
		}
	}
	return nil
}

// DeleteLoadBalancer deletes a load balancer with its listeners and targets.
func (p *Postgres) DeleteLoadBalancer(ctx context.Context, projectID, id string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM load_balancers WHERE project_id = $1 AND id = $2`, projectID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RemoveLoadBalancerTarget takes a VM out of every load balancer, before the VM is deleted in the cluster.
func (p *Postgres) RemoveLoadBalancerTarget(ctx context.Context, projectID, vmID string) error {
	_, err := p.pool.Exec(ctx, `
DELETE FROM load_balancer_targets t USING load_balancers lb
WHERE t.load_balancer_id = lb.id AND lb.project_id = $1 AND t.vm_id = $2`, projectID, vmID)
	return err
}

// MarkLoadBalancerDeleting records that deleting a load balancer was requested. Its record, and with it its
// address, stays until the cluster is done.
func (p *Postgres) MarkLoadBalancerDeleting(ctx context.Context, projectID, id string) error {
	tag, err := p.pool.Exec(ctx, `UPDATE load_balancers SET deleting = true WHERE project_id = $1 AND id = $2`, projectID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListTargetSecurityGroups returns the security groups of VMs and containers by their ID, holding only the rules
// that domain.InboundAllowed looks at. One without groups is left out.
func (p *Postgres) ListTargetSecurityGroups(ctx context.Context, projectID string, targetIDs []string) (map[string][]domain.SecurityGroupDetail, error) {
	type row struct {
		targetID, groupID string
		protocol          *string // nil for a group without such rules
		rule              domain.SecurityGroupRule
	}
	rows, err := queryAll(ctx, p.pool, func(r pgx.CollectableRow) (row, error) {
		var out row
		err := r.Scan(&out.targetID, &out.groupID, &out.protocol, &out.rule.PortMin, &out.rule.PortMax, &out.rule.RemoteCIDR)
		return out, err
	}, `
SELECT a.target_id, a.security_group_id, r.protocol, r.port_min, r.port_max, r.remote_cidr
FROM (
  SELECT a.vm_id AS target_id, a.security_group_id FROM virtual_machine_security_groups a
  JOIN virtual_machines v ON v.id = a.vm_id WHERE v.project_id = $1 AND a.vm_id = ANY($2)
  UNION ALL
  SELECT a.container_id, a.security_group_id FROM container_security_groups a
  JOIN containers c ON c.id = a.container_id WHERE c.project_id = $1 AND a.container_id = ANY($2)
) a
LEFT JOIN security_group_rules r ON r.security_group_id = a.security_group_id AND r.direction = 'inbound' AND r.remote_cidr IS NOT NULL
ORDER BY a.target_id, a.security_group_id`, projectID, targetIDs)
	if err != nil {
		return nil, err
	}
	out := map[string][]domain.SecurityGroupDetail{}
	for _, r := range rows {
		groups := out[r.targetID]
		if len(groups) == 0 || groups[len(groups)-1].ID != r.groupID {
			groups = append(groups, domain.SecurityGroupDetail{SecurityGroup: domain.SecurityGroup{ID: r.groupID}})
		}
		if r.protocol != nil {
			r.rule.Direction, r.rule.Protocol = "inbound", *r.protocol
			last := &groups[len(groups)-1]
			last.Rules = append(last.Rules, r.rule)
		}
		out[r.targetID] = groups
	}
	return out, nil
}
