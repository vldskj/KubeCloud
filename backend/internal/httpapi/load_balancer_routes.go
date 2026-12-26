package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

var (
	errLoadBalancerProvision = &apiError{http.StatusBadGateway, "LOAD_BALANCER_PROVISION_FAILED", "failed to apply the load balancer to the cluster"}
	errLoadBalancerDelete    = &apiError{http.StatusBadGateway, "LOAD_BALANCER_PROVISION_FAILED", "the cluster did not finish deleting the load balancer; try again"}
	errSubnetNotFound        = &apiError{http.StatusNotFound, "SUBNET_NOT_FOUND", "subnet was not found"}
)

// loadBalancerError translates a store error; action says what failed, for the log.
func loadBalancerError(action string, err error) *apiError {
	switch {
	case errors.Is(err, storepkg.ErrNotFound):
		return &apiError{http.StatusNotFound, "LOAD_BALANCER_NOT_FOUND", "load balancer was not found"}
	case errors.Is(err, storepkg.ErrInvalidLoadBalancerName), errors.Is(err, domain.ErrInvalidListeners):
		return &apiError{http.StatusBadRequest, "INVALID_LOAD_BALANCER_REQUEST", err.Error()}
	case errors.Is(err, storepkg.ErrLoadBalancerTarget):
		return &apiError{http.StatusBadRequest, "INVALID_LOAD_BALANCER_TARGET", err.Error()}
	case errors.Is(err, storepkg.ErrLoadBalancerNameTaken):
		return &apiError{http.StatusConflict, "LOAD_BALANCER_NAME_TAKEN", err.Error()}
	case errors.Is(err, storepkg.ErrLoadBalancerDeleting):
		return &apiError{http.StatusConflict, "LOAD_BALANCER_DELETING", err.Error()}
	case errors.Is(err, kubevirt.ErrNoSubnetAddress):
		return &apiError{http.StatusConflict, "SUBNET_FULL", err.Error()}
	default:
		log.Printf("%s: %v", action, err)
		return &apiError{http.StatusInternalServerError, "LOAD_BALANCER_FAILED", "the load balancer request failed"}
	}
}

// loadBalancerRoutes serves load balancers. Each change holds the lock of the VPC, as the cluster is given a
// whole load balancer and a subnet's whole list of reserved addresses.
type loadBalancerRoutes struct {
	deps        Dependencies
	store       Store
	provisioner NetworkProvisioner
	locks       *vpcLocks
	// applied holds an appliedState for each load balancer ID written since the API started.
	applied *sync.Map
}

// appliedState is what was last written to the cluster for a load balancer.
type appliedState struct {
	// form is empty when the write failed, which leaves the cluster in an unknown state.
	form string
	// addresses are the targets' by VM ID, empty for a target that was left out.
	addresses map[string]string
}

func (s loadBalancerRoutes) register(router chi.Router) {
	const lbs = "/api/v1/projects/{projectID}/load-balancers"
	router.Get(lbs, s.list)
	router.Post(lbs, s.create)
	router.Get(lbs+"/{loadBalancerID}", s.get)
	router.Put(lbs+"/{loadBalancerID}/listeners", s.replaceListeners)
	router.Delete(lbs+"/{loadBalancerID}", s.delete)
}

// appliedForm is everything about a load balancer in the cluster that can change.
func appliedForm(lb domain.LoadBalancer) string {
	form, _ := json.Marshal(lb.Listeners) // plain values only, which always marshal
	return string(form)
}

// vmAddresses returns the addresses of a project's running VMs by VM ID.
func (s loadBalancerRoutes) vmAddresses(ctx context.Context, projectID string) (map[string]string, error) {
	if s.deps.NetworkStatusReader == nil {
		return nil, nil
	}
	return s.deps.NetworkStatusReader.VirtualMachineIPs(ctx, projectID)
}

func (s loadBalancerRoutes) lastApplied(id string) appliedState {
	last, _ := s.applied.Load(id)
	state, _ := last.(appliedState)
	return state
}

// setTargetAddresses fills in the addresses of the targets that run. One without a known, valid address keeps
// the last one written; known is false when there is a target for which that is not known either.
func (s loadBalancerRoutes) setTargetAddresses(lb domain.LoadBalancer, reported map[string]string) (known bool) {
	last := s.lastApplied(lb.ID).addresses
	known = true
	for _, l := range lb.Listeners {
		for i := range l.Targets {
			t := &l.Targets[i]
			if t.ContainerID != "" { // it keeps its address, which the database knows
				continue
			}
			address, running := reported[t.VMID]
			if running && !kubevirt.ValidTargetAddress(*t, address) {
				var ok bool
				address, ok = last[t.VMID]
				known = known && ok
				// A load balancer may have got that address since.
				if !kubevirt.ValidTargetAddress(*t, address) {
					address = ""
				}
			}
			t.PrivateIP = address
		}
	}
	return known
}

var errTargetAddressUnknown = errors.New("the address of a running target is not known")

// apply writes a load balancer, as just read from the database, to the cluster with its targets' current
// addresses. When those cannot be read it changes nothing: without them all targets would be cut off. A single
// running target whose address is not known is left out, or with needAll nothing is changed. The caller holds
// the lock of the VPC.
func (s loadBalancerRoutes) apply(ctx context.Context, lb domain.LoadBalancer, needAll bool) error {
	reported, err := s.vmAddresses(ctx, lb.ProjectID)
	if err != nil {
		return err
	}
	if known := s.setTargetAddresses(lb, reported); needAll && !known {
		return errTargetAddressUnknown
	}
	subnet, ovnVPCName, err := s.place(ctx, lb)
	if err != nil {
		return err
	}
	state := appliedState{addresses: map[string]string{}}
	for _, l := range lb.Listeners {
		for _, t := range l.Targets {
			state.addresses[t.ID()] = t.PrivateIP
		}
	}
	s.applied.Store(lb.ID, state)
	if err := s.provisioner.ApplyLoadBalancer(ctx, lb, subnet, ovnVPCName); err != nil {
		return err
	}
	state.form = appliedForm(lb)
	s.applied.Store(lb.ID, state)
	return nil
}

// place returns the subnet of a load balancer and the cluster name of its VPC.
func (s loadBalancerRoutes) place(ctx context.Context, lb domain.LoadBalancer) (domain.Subnet, string, error) {
	subnet, err := s.store.GetSubnet(ctx, lb.ProjectID, lb.SubnetID)
	if err != nil {
		return subnet, "", err
	}
	network, err := s.store.GetNetwork(ctx, lb.ProjectID, lb.NetworkID)
	return subnet, network.OVNVPCName, err
}

// remove deletes a load balancer whose floating IP is detached: first it is marked, so that the sync loop
// finishes what fails here, then it goes from the cluster and last its record. The caller holds the lock of the
// VPC.
func (s loadBalancerRoutes) remove(ctx context.Context, lb domain.LoadBalancer) error {
	if lb.Status != domain.LoadBalancerDeleting {
		if err := s.store.MarkLoadBalancerDeleting(ctx, lb.ProjectID, lb.ID); err != nil {
			return err
		}
		lb.Status = domain.LoadBalancerDeleting
	}
	s.applied.Delete(lb.ID)
	if err := s.cutOff(ctx, lb); err != nil {
		return err
	}
	subnet, ovnVPCName, err := s.place(ctx, lb)
	if err != nil {
		return err
	}
	if err := s.provisioner.DeleteLoadBalancer(ctx, lb, subnet, ovnVPCName); err != nil {
		return err
	}
	return s.store.DeleteLoadBalancer(ctx, lb.ProjectID, lb.ID)
}

// markedDeleting says whether a load balancer's record says it is being deleted, or is gone already, reading it on a
// context of its own.
func (s loadBalancerRoutes) markedDeleting(lb domain.LoadBalancer) bool {
	ctx, cancel := context.WithTimeout(context.Background(), changeTimeout)
	defer cancel()
	current, err := s.store.GetLoadBalancer(ctx, lb.ProjectID, lb.ID)
	if errors.Is(err, storepkg.ErrNotFound) {
		return true
	}
	return err == nil && current.Status == domain.LoadBalancerDeleting
}

// cutOff stops all traffic of a load balancer that is being deleted by taking the rules out of its security
// group. The network enforces that, so it also holds for a pod whose kubelet no longer answers.
func (s loadBalancerRoutes) cutOff(ctx context.Context, lb domain.LoadBalancer) error {
	return s.provisioner.ApplySecurityGroup(ctx, lb.SecurityGroup())
}

// restoreListeners puts back the listeners of load balancers in the database, and then in the cluster as far as
// that works; the sync loop tries again later. It takes its own time, as the failed change may have used up
// its own. The caller holds the lock of the VPC.
func (s loadBalancerRoutes) restoreListeners(ctx context.Context, before ...domain.LoadBalancer) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
	defer cancel()
	var restored []domain.LoadBalancer
	for _, old := range before {
		listeners := make([]domain.LoadBalancerListenerInput, len(old.Listeners))
		for i, l := range old.Listeners {
			listeners[i] = domain.LoadBalancerListenerInput{Port: l.Port, TargetPort: l.TargetPort, Algorithm: l.Algorithm, AllowedCIDRs: l.AllowedCIDRs}
			for _, t := range l.Targets {
				if t.ContainerID != "" {
					listeners[i].ContainerIDs = append(listeners[i].ContainerIDs, t.ContainerID)
				} else {
					listeners[i].VMIDs = append(listeners[i].VMIDs, t.VMID)
				}
			}
		}
		lb, err := s.store.ReplaceLoadBalancerListeners(ctx, old.ProjectID, old.ID, listeners)
		if err != nil {
			log.Printf("undo change to load balancer %s: %v", old.ID, err)
			continue
		}
		restored = append(restored, lb)
	}
	for _, lb := range restored {
		if err := s.apply(ctx, lb, false); err != nil {
			log.Printf("apply load balancer %s after undoing a change: %v", lb.ID, err)
		}
	}
}

// loadBalancerReads is how many load balancers' states are read at the same time.
const loadBalancerReads = 8

// addState fills in what the database does not know: the status, the targets' addresses and states, and
// whether their security groups let the load balancer in. What cannot be read is left out.
func (s loadBalancerRoutes) addState(ctx context.Context, projectID string, lbs []domain.LoadBalancer) {
	if len(lbs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, statusReadTimeout)
	defer cancel()
	var addresses map[string]string
	var addressErr error
	states := make([]map[string]string, len(lbs))
	vmIDs := targetIDs(lbs)
	var groups map[string][]domain.SecurityGroupDetail
	var groupErr error
	var wg sync.WaitGroup
	wg.Go(func() { groups, groupErr = s.store.ListTargetSecurityGroups(ctx, projectID, vmIDs) })
	wg.Go(func() { addresses, addressErr = s.vmAddresses(ctx, projectID) })
	slots := make(chan struct{}, loadBalancerReads)
	reader := s.deps.NetworkStatusReader
	for i := range lbs {
		if reader == nil {
			break
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			ready, targets, err := reader.LoadBalancerState(ctx, lbs[i])
			if err != nil {
				log.Printf("read state of load balancer %s: %v", lbs[i].ID, err)
			}
			if ready && lbs[i].Status != domain.LoadBalancerDeleting {
				lbs[i].Status = "Ready"
			}
			states[i] = targets
		})
	}
	wg.Wait()
	if addressErr != nil {
		log.Printf("read VM addresses of %s: %v", projectID, addressErr)
	}
	if groupErr != nil {
		log.Printf("read security groups of load balancer targets in %s: %v", projectID, groupErr)
	} else {
		markBlocked(lbs, groups)
	}
	for i, lb := range lbs {
		s.setTargetAddresses(lb, addresses)
		for _, l := range lb.Listeners {
			for j := range l.Targets {
				t := &l.Targets[j]
				state := states[i][strconv.Itoa(l.Port)+"/"+t.ID()]
				// The state may be from before the VM went off.
				if _, running := addresses[t.VMID]; state != "" && (running || addressErr != nil || t.ContainerID != "") {
					t.Status = state
				}
			}
		}
	}
}

func targetIDs(lbs []domain.LoadBalancer) []string {
	ids := []string{}
	for _, lb := range lbs {
		for _, l := range lb.Listeners {
			for _, t := range l.Targets {
				ids = append(ids, t.ID())
			}
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// markBlocked marks the targets whose security groups refuse the load balancer.
func markBlocked(lbs []domain.LoadBalancer, groups map[string][]domain.SecurityGroupDetail) {
	for _, lb := range lbs {
		source, err := netip.ParseAddr(lb.PrivateIP)
		if err != nil {
			log.Printf("load balancer %s: %v", lb.ID, err)
			continue
		}
		for _, l := range lb.Listeners {
			for i := range l.Targets {
				l.Targets[i].BlockedBySecurityGroup = !domain.InboundAllowed(groups[l.Targets[i].ID()], source, l.TargetPort)
			}
		}
	}
}

// write answers with one load balancer and its state.
func (s loadBalancerRoutes) write(w http.ResponseWriter, r *http.Request, status int, lb domain.LoadBalancer) {
	lbs := []domain.LoadBalancer{lb}
	s.addState(r.Context(), lb.ProjectID, lbs)
	writeJSON(w, status, map[string]any{"data": lbs[0]})
}

func (s loadBalancerRoutes) list(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	lbs, err := s.store.ListLoadBalancers(r.Context(), projectID, r.URL.Query().Get("networkId"))
	if err != nil {
		loadBalancerError("list load balancers", err).write(w)
		return
	}
	s.addState(r.Context(), projectID, lbs)
	writeJSON(w, http.StatusOK, map[string]any{"data": lbs})
}

func (s loadBalancerRoutes) get(w http.ResponseWriter, r *http.Request) {
	lb, err := s.store.GetLoadBalancer(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "loadBalancerID"))
	if err != nil {
		loadBalancerError("read load balancer", err).write(w)
		return
	}
	s.write(w, r, http.StatusOK, lb)
}

type createLoadBalancerRequest struct {
	Name      string                             `json:"name"`
	SubnetID  string                             `json:"subnetId"`
	Listeners []domain.LoadBalancerListenerInput `json:"listeners"`
}

func (s loadBalancerRoutes) create(w http.ResponseWriter, r *http.Request) {
	if refuseWithoutVPCNetworking(w, s.deps) {
		return
	}
	var request createLoadBalancerRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
		return
	}
	if strings.TrimSpace(request.Name) == "" || request.SubnetID == "" {
		writeError(w, http.StatusBadRequest, "INVALID_LOAD_BALANCER_REQUEST", "name and subnetId are required")
		return
	}
	if _, err := domain.NormalizeListeners(request.Listeners); err != nil {
		loadBalancerError("check listeners", err).write(w)
		return
	}
	lb, apiErr := s.createLocked(r, request)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.write(w, r, http.StatusCreated, lb)
}

// createLocked makes a load balancer under the lock of its VPC, which it releases before returning.
func (s loadBalancerRoutes) createLocked(r *http.Request, request createLoadBalancerRequest) (domain.LoadBalancer, *apiError) {
	none := domain.LoadBalancer{}
	projectID := chi.URLParam(r, "projectID")
	subnet, err := s.store.GetSubnet(r.Context(), projectID, request.SubnetID)
	if errors.Is(err, storepkg.ErrNotFound) {
		return none, errSubnetNotFound
	}
	if err != nil {
		return none, loadBalancerError("read subnet "+request.SubnetID, err)
	}
	unlock, err := s.locks.lock(r.Context(), subnet.NetworkID)
	if err != nil {
		return none, errNetworkBusy
	}
	defer unlock()
	ctx, cancel := changeContext(r)
	defer cancel()
	// Read again under the lock: the subnet may have been deleted, or made again with another range.
	subnet, err = s.store.GetSubnet(ctx, projectID, request.SubnetID)
	if errors.Is(err, storepkg.ErrNotFound) {
		return none, errSubnetNotFound
	}
	if err != nil {
		return none, loadBalancerError("read subnet "+request.SubnetID, err)
	}
	privateIP, apiErr := s.pickAddress(ctx, subnet)
	if apiErr != nil {
		return none, apiErr
	}
	lb, err := s.store.CreateLoadBalancer(ctx, projectID, subnet.ID, request.Name, privateIP, request.Listeners)
	if err != nil {
		return none, loadBalancerError("create load balancer", err)
	}
	if err := s.apply(ctx, lb, false); errors.Is(err, context.DeadlineExceeded) {
		// Only slow: the sync loop writes a load balancer that differs from what was last written.
		log.Printf("apply new load balancer %s: %v; the sync loop goes on", lb.ID, err)
		return lb, nil
	} else if err != nil {
		log.Printf("apply new load balancer %s: %v", lb.ID, err)
		// The change may have used up its time.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
		defer cancel()
		if err := s.remove(ctx, lb); err != nil {
			log.Printf("roll back load balancer %s: %v", lb.ID, err)
		}
		return none, errLoadBalancerProvision
	}
	return lb, nil
}

func (s loadBalancerRoutes) pickAddress(ctx context.Context, subnet domain.Subnet) (string, *apiError) {
	ip, err := pickSubnetAddress(ctx, s.deps, s.store, subnet)
	if errors.Is(err, errSubnetAddresses) {
		log.Print(err)
		return "", errLoadBalancerProvision
	}
	if err != nil {
		return "", loadBalancerError("pick an address in "+subnet.ID, err)
	}
	return ip, nil
}

// errSubnetAddresses is returned when the cluster does not say which addresses are in use.
var errSubnetAddresses = errors.New("read addresses in use")

// pickSubnetAddress picks a free private IP.
func pickSubnetAddress(ctx context.Context, deps Dependencies, store Store, subnet domain.Subnet) (string, error) {
	used, err := usedAddresses(ctx, deps, store, subnet)
	if err != nil {
		return "", err
	}
	return kubevirt.PickSubnetIP(subnet, used)
}

// usedAddresses returns the private IPs of a subnet that are taken. What load balancers, DNS
// servers and containers hold is known only to the database while their pods are not up, as is the chosen address
// of a VM that never started.
func usedAddresses(ctx context.Context, deps Dependencies, store Store, subnet domain.Subnet) (map[string]bool, error) {
	used := map[string]bool{}
	if deps.NetworkStatusReader != nil {
		inCluster, err := deps.NetworkStatusReader.SubnetAddresses(ctx, subnet)
		if err != nil {
			return nil, fmt.Errorf("%w in subnet %s: %v", errSubnetAddresses, subnet.ID, err)
		}
		for ip := range inCluster {
			used[ip] = true
		}
	}
	saved, err := store.ListSubnetReservedIPs(ctx, subnet.ID)
	if err != nil {
		return nil, err
	}
	for _, ip := range saved {
		used[ip] = true
	}
	return used, nil
}

// lock takes the lock of the VPC of the request's load balancer and returns the load balancer as it is then.
func (s loadBalancerRoutes) lock(r *http.Request) (domain.LoadBalancer, func(), *apiError) {
	projectID, id := chi.URLParam(r, "projectID"), chi.URLParam(r, "loadBalancerID")
	lb, err := s.store.GetLoadBalancer(r.Context(), projectID, id)
	if err != nil {
		return lb, nil, loadBalancerError("read load balancer", err)
	}
	unlock, err := s.locks.lock(r.Context(), lb.NetworkID)
	if err != nil {
		return lb, nil, errNetworkBusy
	}
	if lb, err = s.store.GetLoadBalancer(r.Context(), projectID, id); err != nil {
		unlock()
		return lb, nil, loadBalancerError("read load balancer", err)
	}
	return lb, unlock, nil
}

func (s loadBalancerRoutes) replaceListeners(w http.ResponseWriter, r *http.Request) {
	if refuseWithoutVPCNetworking(w, s.deps) {
		return
	}
	var request struct {
		Listeners []domain.LoadBalancerListenerInput `json:"listeners"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", "request body must be valid JSON")
		return
	}
	lb, apiErr := s.replaceLocked(r, request.Listeners)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.write(w, r, http.StatusOK, lb)
}

// replaceLocked replaces listeners under the lock of the VPC, which it releases before returning.
func (s loadBalancerRoutes) replaceLocked(r *http.Request, listeners []domain.LoadBalancerListenerInput) (domain.LoadBalancer, *apiError) {
	before, unlock, apiErr := s.lock(r)
	if apiErr != nil {
		return before, apiErr
	}
	defer unlock()
	ctx, cancel := changeContext(r)
	defer cancel()
	lb, err := s.store.ReplaceLoadBalancerListeners(ctx, before.ProjectID, before.ID, listeners)
	if err != nil {
		return lb, loadBalancerError("replace listeners of "+before.ID, err)
	}
	if err := s.apply(ctx, lb, false); err != nil {
		log.Printf("apply load balancer %s: %v", lb.ID, err)
		s.restoreListeners(ctx, before)
		return lb, errLoadBalancerProvision
	}
	return lb, nil
}

// delete detaches the floating IP first: once the address is free, the floating IP would lead to whatever
// gets it next. Every step can be repeated, so after a failure deleting again finishes the job. So does the sync
// loop, unless the floating IP is what failed.
func (s loadBalancerRoutes) delete(w http.ResponseWriter, r *http.Request) {
	lb, unlock, apiErr := s.lock(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	defer unlock()
	detachCtx, cancelDetach := changeContext(r)
	defer cancelDetach()
	if apiErr := detachFloatingIPOf(detachCtx, s.store, s.provisioner, lb.ProjectID, domain.FloatingIPTargetLoadBalancer, lb.ID); apiErr != nil {
		apiErr.write(w)
		return
	}
	ctx, cancel := changeContext(r)
	defer cancel()
	if err := s.remove(ctx, lb); errors.Is(err, context.DeadlineExceeded) && s.markedDeleting(lb) {
		// Only slow: the sync loop finishes deleting one that is marked for it.
		log.Printf("delete load balancer %s: %v; the sync loop goes on", lb.ID, err)
		w.WriteHeader(http.StatusAccepted)
		return
	} else if err != nil {
		log.Printf("delete load balancer %s: %v", lb.ID, err)
		errLoadBalancerDelete.write(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// removeTarget takes a VM or container that is about to be deleted out of the load balancers, which list finds and
// remove takes it out of: its address may be given to another one, which would then get their traffic. If that
// fails, everything is as before. Otherwise the caller runs restore when the target stays after all. The caller
// holds the lock of the VPC throughout.
func (s loadBalancerRoutes) removeTarget(
	ctx context.Context, projectID, id string,
	list func(ctx context.Context, projectID, id string) ([]domain.LoadBalancer, error),
	remove func(ctx context.Context, projectID, id string) error,
) (restore func(), apiErr *apiError) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
	defer cancel()
	all, err := list(ctx, projectID, id)
	if err != nil {
		return nil, loadBalancerError("list load balancers of "+id, err)
	}
	// One that is being deleted takes no new config. Cutting it off comes before its targets are removed, as
	// deleting the target again after a failure would not find it any more.
	var before []domain.LoadBalancer
	for _, lb := range all {
		if lb.Status != domain.LoadBalancerDeleting {
			before = append(before, lb)
		} else if err := s.cutOff(ctx, lb); err != nil {
			log.Printf("cut off load balancer %s from %s: %v", lb.ID, id, err)
			return nil, errLoadBalancerProvision
		}
	}
	if len(before) == 0 {
		return func() {}, nil
	}
	restore = func() { s.restoreListeners(ctx, before...) }
	if err := remove(ctx, projectID, id); err != nil {
		restore() // the error may have come after the commit
		return nil, loadBalancerError("remove "+id+" from load balancers", err)
	}
	for _, old := range before {
		lb, err := s.store.GetLoadBalancer(ctx, old.ProjectID, old.ID)
		if err == nil {
			err = s.apply(ctx, lb, false)
		}
		if err != nil {
			log.Printf("remove %s from load balancer %s: %v", id, old.ID, err)
			restore()
			return nil, errLoadBalancerProvision
		}
	}
	return restore, nil
}
