package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// KubernetesControlPlanes runs the control planes of users' clusters.
type KubernetesControlPlanes interface {
	// Available says whether the cluster can run control planes.
	Available(ctx context.Context) (bool, error)
	Apply(ctx context.Context, cp domain.KubernetesControlPlane) error
	// State returns nil when there is no control plane, also once a deleted one has gone.
	State(ctx context.Context, id string) (*domain.KubernetesControlPlaneState, error)
	Delete(ctx context.Context, id string) error
	Kubeconfig(ctx context.Context, id string) ([]byte, error)
}

// KubernetesTenants work inside users' clusters. Workers' IDs are the names of their nodes.
type KubernetesTenants interface {
	InstallNetwork(ctx context.Context, id string) error
	// Nodes says for those of names that are nodes whether they are ready.
	Nodes(ctx context.Context, id string, names []string) (map[string]bool, error)
	// NewJoinToken returns a secret and the hash of the cluster's CA. The token replaces earlier ones of the worker.
	NewJoinToken(ctx context.Context, id, worker string) (token, caHash string, err error)
	DeleteJoinTokens(ctx context.Context, id, worker string) error
	// Drain asks the pods of a node to leave and returns how many are still there.
	Drain(ctx context.Context, id, node string) (int, error)
	DeleteNode(ctx context.Context, id, node string) error
}

// KubernetesWorkers are the VMs of users' clusters.
type KubernetesWorkers interface {
	// ImageReady says whether VMs can be made; the first time it starts the download of their image.
	ImageReady(ctx context.Context) (bool, error)
	Create(ctx context.Context, w kubevirt.KubernetesWorker, join kubevirt.KubernetesWorkerJoin) error
	// Exists also says whether the making of the VM was finished. One that was not will never join.
	Exists(ctx context.Context, id string) (vm, disk, finished bool, err error)
	// Delete asks for a VM and its disk to go. Exists says when they have.
	Delete(ctx context.Context, id string) error
}

// KubernetesLinks lead from an address in a VPC to a control plane.
type KubernetesLinks interface {
	ReserveSubnetIP(ctx context.Context, ovnVPCName string, subnet domain.Subnet, ip string) error
	ApplyKubernetesLink(ctx context.Context, link kubevirt.KubernetesLink) error
	// DeleteKubernetesLink returns once the pod is gone and the address free. It can be repeated.
	DeleteKubernetesLink(ctx context.Context, link kubevirt.KubernetesLink) error
}

type KubernetesStore interface {
	ListKubernetesClusters(ctx context.Context, projectID string) ([]domain.KubernetesCluster, error)
	ListAllKubernetesClusters(ctx context.Context) ([]domain.KubernetesCluster, error)
	GetKubernetesCluster(ctx context.Context, projectID, id string) (domain.KubernetesCluster, error)
	CreateKubernetesCluster(ctx context.Context, projectID, privateIP string, limit int, in domain.KubernetesClusterInput) (domain.KubernetesCluster, error)
	UpgradeKubernetesCluster(ctx context.Context, projectID, id, from, version string, versions []string) (domain.KubernetesCluster, error)
	SetKubernetesWorkerCount(ctx context.Context, projectID, id string, count int) (domain.KubernetesCluster, error)
	// MarkKubernetesClusterDeleting comes before DeleteKubernetesCluster, which only removes the record.
	MarkKubernetesClusterDeleting(ctx context.Context, projectID, id string) (domain.KubernetesCluster, error)
	DeleteKubernetesCluster(ctx context.Context, id string) error

	// SetKubernetesNetwork records that the pod network was made in a cluster.
	SetKubernetesNetwork(ctx context.Context, id string) error
	CreateKubernetesWorker(ctx context.Context, clusterID, version string) error
	SetKubernetesWorkerNode(ctx context.Context, id string, joined, ready bool) error
	// MarkKubernetesWorkerDeleting comes before DeleteKubernetesWorker, which only removes the record.
	MarkKubernetesWorkerDeleting(ctx context.Context, id string) error
	DeleteKubernetesWorker(ctx context.Context, id string) error
}

// Kubernetes is what users' clusters need. Without versions none can be made, and those there are stay.
type Kubernetes struct {
	Store         KubernetesStore
	ControlPlanes KubernetesControlPlanes
	Tenants       KubernetesTenants
	Workers       KubernetesWorkers
	Links         KubernetesLinks
	Versions      []string
	MaxClusters   int
}

var (
	errKubernetesUnavailable = &apiError{http.StatusConflict, "KUBERNETES_UNAVAILABLE", "this cluster does not run kubernetes clusters"}
	errKubernetesStatus      = &apiError{http.StatusBadGateway, "KUBERNETES_STATUS_UNAVAILABLE", "failed to read kubernetes clusters from the cluster"}
	errNoWorkerCount         = &apiError{http.StatusBadRequest, "INVALID_KUBERNETES_REQUEST", "workerCount is required"}
	errKubernetesProvision   = &apiError{http.StatusBadGateway, "KUBERNETES_PROVISION_FAILED", "failed to start the kubernetes cluster"}
)

func kubernetesError(action string, err error) *apiError {
	switch {
	case errors.Is(err, storepkg.ErrNotFound):
		return &apiError{http.StatusNotFound, "KUBERNETES_CLUSTER_NOT_FOUND", "kubernetes cluster was not found"}
	case errors.Is(err, domain.ErrInvalidKubernetesCluster):
		return &apiError{http.StatusBadRequest, "INVALID_KUBERNETES_REQUEST", err.Error()}
	case errors.Is(err, storepkg.ErrMachineTypeNotFound):
		return &apiError{http.StatusBadRequest, "MACHINE_TYPE_NOT_FOUND", "machine type was not found"}
	case errors.Is(err, storepkg.ErrKubernetesSubnetPrivate):
		return &apiError{http.StatusBadRequest, "KUBERNETES_SUBNET_PRIVATE", err.Error()}
	case errors.Is(err, storepkg.ErrKubernetesNameTaken):
		return &apiError{http.StatusConflict, "KUBERNETES_NAME_TAKEN", err.Error()}
	case errors.Is(err, storepkg.ErrKubernetesDeleting):
		return &apiError{http.StatusConflict, "KUBERNETES_DELETING", err.Error()}
	case errors.Is(err, storepkg.ErrKubernetesChanged):
		return &apiError{http.StatusConflict, "KUBERNETES_NOT_RUNNING", err.Error()}
	case errors.Is(err, errSubnetAddresses):
		log.Print(err)
		return errKubernetesProvision
	case errors.Is(err, storepkg.ErrKubernetesLimit):
		return &apiError{http.StatusConflict, "KUBERNETES_LIMIT_REACHED", err.Error()}
	case errors.Is(err, kubevirt.ErrNoSubnetAddress):
		return &apiError{http.StatusConflict, "SUBNET_FULL", err.Error()}
	default:
		log.Printf("%s: %v", action, err)
		return &apiError{http.StatusInternalServerError, "KUBERNETES_FAILED", "the kubernetes request failed"}
	}
}

// kubernetesAvailable says whether clusters can be made. When the cluster cannot be asked it says no.
func kubernetesAvailable(ctx context.Context, deps Dependencies) bool {
	if deps.VPCNetworkingUnavailable || deps.Kubernetes == nil || len(deps.Kubernetes.Versions) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, statusReadTimeout)
	defer cancel()
	ok, err := deps.Kubernetes.ControlPlanes.Available(ctx)
	if err != nil {
		log.Printf("look up kubernetes support: %v", err)
		return false
	}
	return ok
}

// kubernetesVersions are the versions the console offers, newest first.
func kubernetesVersions(deps Dependencies) []string {
	if deps.Kubernetes == nil || deps.Kubernetes.Versions == nil {
		return []string{}
	}
	return deps.Kubernetes.Versions
}

// kubernetesRoutes serve users' clusters. They save what the user wants, and sync does the rest.
type kubernetesRoutes struct {
	deps  Dependencies
	store Store
	locks *vpcLocks
	k     *Kubernetes // nil when there are none
	sync  *KubernetesSync
}

func (s kubernetesRoutes) register(router chi.Router) {
	router.Route("/api/v1/projects/{projectID}/kubernetes-clusters", func(router chi.Router) {
		router.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if s.k == nil {
					errKubernetesUnavailable.write(w)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		router.Get("/", s.list)
		router.Post("/", s.create)
		router.Get("/{clusterID}", s.get)
		router.Delete("/{clusterID}", s.delete)
		router.Put("/{clusterID}/version", s.setVersion)
		router.Put("/{clusterID}/worker-count", s.setWorkerCount)
		router.Get("/{clusterID}/kubeconfig", s.kubeconfig)
	})
}

// write answers with a cluster and its state.
func (s kubernetesRoutes) write(w http.ResponseWriter, r *http.Request, status int, k domain.KubernetesCluster) {
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	state, err := s.k.ControlPlanes.State(ctx, k.ID)
	if err != nil {
		log.Printf("read control plane of %s: %v", k.ID, err)
		if r.Method == http.MethodGet {
			errKubernetesStatus.write(w)
			return
		}
		// The change is saved; its answer should not look like a failure.
	}
	s.setState(&k, state)
	writeJSON(w, status, map[string]any{"data": k})
}

// setState works out the status. A change that the control plane does not take would otherwise look as if it went on.
func (s kubernetesRoutes) setState(k *domain.KubernetesCluster, state *domain.KubernetesControlPlaneState) {
	k.SetState(state)
	if (k.Status == domain.KubernetesCreating || k.Status == domain.KubernetesUpgrading) && s.sync.isRefused(k.ID) {
		k.Status, k.Message = domain.KubernetesError, "the control plane could not be created or upgraded; it is tried again"
	}
}

func (s kubernetesRoutes) list(w http.ResponseWriter, r *http.Request) {
	clusters, err := s.k.Store.ListKubernetesClusters(r.Context(), chi.URLParam(r, "projectID"))
	if err != nil {
		kubernetesError("list kubernetes clusters", err).write(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	for i := range clusters {
		state, err := s.k.ControlPlanes.State(ctx, clusters[i].ID)
		if err != nil {
			log.Printf("read control plane of %s: %v", clusters[i].ID, err)
			errKubernetesStatus.write(w)
			return
		}
		s.setState(&clusters[i], state)
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": clusters})
}

func (s kubernetesRoutes) read(r *http.Request) (domain.KubernetesCluster, *apiError) {
	id := chi.URLParam(r, "clusterID")
	k, err := s.k.Store.GetKubernetesCluster(r.Context(), chi.URLParam(r, "projectID"), id)
	if err != nil {
		return k, kubernetesError("read kubernetes cluster "+id, err)
	}
	return k, nil
}

func (s kubernetesRoutes) get(w http.ResponseWriter, r *http.Request) {
	k, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.write(w, r, http.StatusOK, k)
}

func (s kubernetesRoutes) create(w http.ResponseWriter, r *http.Request) {
	if !kubernetesAvailable(r.Context(), s.deps) {
		errKubernetesUnavailable.write(w)
		return
	}
	var body struct {
		domain.KubernetesClusterInput
		WorkerCount *int `json:"workerCount"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", errInvalidJSON.Error())
		return
	}
	// Left out, it must not mean none.
	if body.WorkerCount == nil {
		errNoWorkerCount.write(w)
		return
	}
	body.KubernetesClusterInput.WorkerCount = *body.WorkerCount
	request, err := domain.NormalizeKubernetesClusterInput(body.KubernetesClusterInput, s.k.Versions)
	if err != nil {
		kubernetesError("check kubernetes cluster", err).write(w)
		return
	}
	k, apiErr := s.createLocked(r, request)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.sync.wake()
	s.write(w, r, http.StatusCreated, k)
}

// createLocked saves a cluster and reserves its address under the lock of its VPC.
func (s kubernetesRoutes) createLocked(r *http.Request, request domain.KubernetesClusterInput) (domain.KubernetesCluster, *apiError) {
	none := domain.KubernetesCluster{}
	projectID := chi.URLParam(r, "projectID")
	readSubnet := func(ctx context.Context) (domain.Subnet, *apiError) {
		subnet, err := s.store.GetSubnet(ctx, projectID, request.SubnetID)
		if errors.Is(err, storepkg.ErrNotFound) {
			return subnet, errSubnetNotFound
		}
		if err != nil {
			return subnet, kubernetesError("read subnet "+request.SubnetID, err)
		}
		return subnet, nil
	}
	subnet, apiErr := readSubnet(r.Context())
	if apiErr != nil {
		return none, apiErr
	}
	unlock, err := s.locks.lock(r.Context(), subnet.NetworkID)
	if err != nil {
		return none, errNetworkBusy
	}
	defer unlock()
	ctx, cancel := changeContext(r)
	defer cancel()
	// Read again under the lock: the subnet may have been deleted, or made again with another range.
	if subnet, apiErr = readSubnet(ctx); apiErr != nil {
		return none, apiErr
	}
	network, err := s.store.GetNetwork(ctx, projectID, subnet.NetworkID)
	if err != nil {
		return none, kubernetesError("read network", fmt.Errorf("%s: %v", subnet.NetworkID, err))
	}
	privateIP, err := pickSubnetAddress(ctx, s.deps, s.store, subnet)
	if err != nil {
		return none, kubernetesError("pick an address in "+subnet.ID, err)
	}
	k, err := s.k.Store.CreateKubernetesCluster(ctx, projectID, privateIP, s.k.MaxClusters, request)
	if errors.Is(err, storepkg.ErrNotFound) {
		return none, errSubnetNotFound
	}
	if err != nil {
		return none, kubernetesError("create kubernetes cluster", err)
	}
	if err := s.k.Links.ReserveSubnetIP(ctx, network.OVNVPCName, subnet, privateIP); err != nil {
		log.Printf("reserve the address of kubernetes cluster %s: %v", k.ID, err)
		// The change may have used up its time.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
		defer cancel()
		if _, err := s.k.Store.MarkKubernetesClusterDeleting(ctx, projectID, k.ID); err != nil {
			log.Printf("roll back kubernetes cluster %s: %v", k.ID, err)
		}
		s.sync.wake()
		return none, errKubernetesProvision
	}
	return k, nil
}

func (s kubernetesRoutes) setVersion(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", errInvalidJSON.Error())
		return
	}
	k, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	// One step at a time: the control plane must have the version from before.
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	state, err := s.k.ControlPlanes.State(ctx, k.ID)
	if err != nil {
		log.Printf("read control plane of %s: %v", k.ID, err)
		errKubernetesStatus.write(w)
		return
	}
	if k.SetState(state); !k.Deleting && k.Status != domain.KubernetesRunning {
		writeError(w, http.StatusConflict, "KUBERNETES_NOT_RUNNING", "the kubernetes cluster must be running to be upgraded")
		return
	}
	k, err = s.k.Store.UpgradeKubernetesCluster(r.Context(), k.ProjectID, k.ID, k.Version, request.Version, s.k.Versions)
	if err == nil {
		s.sync.setRefused(k.ID, false) // that was about the version before
	}
	s.changed(w, r, "upgrade", k, err)
}

func (s kubernetesRoutes) setWorkerCount(w http.ResponseWriter, r *http.Request) {
	var request struct {
		WorkerCount *int `json:"workerCount"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", errInvalidJSON.Error())
		return
	}
	// Left out, it must not mean none.
	if request.WorkerCount == nil {
		errNoWorkerCount.write(w)
		return
	}
	k, err := s.k.Store.SetKubernetesWorkerCount(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "clusterID"), *request.WorkerCount)
	s.changed(w, r, "change the workers of", k, err)
}

func (s kubernetesRoutes) delete(w http.ResponseWriter, r *http.Request) {
	k, err := s.k.Store.MarkKubernetesClusterDeleting(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "clusterID"))
	s.changed(w, r, "delete", k, err)
}

func (s kubernetesRoutes) changed(w http.ResponseWriter, r *http.Request, what string, k domain.KubernetesCluster, err error) {
	if err != nil {
		kubernetesError(what+" kubernetes cluster "+chi.URLParam(r, "clusterID"), err).write(w)
		return
	}
	s.sync.wake()
	s.write(w, r, http.StatusAccepted, k)
}

// kubeconfig hands out the administrator's kubeconfig. The log says that, and never what is in it.
func (s kubernetesRoutes) kubeconfig(w http.ResponseWriter, r *http.Request) {
	k, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	if k.Deleting {
		kubernetesError("", storepkg.ErrKubernetesDeleting).write(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	config, err := s.k.ControlPlanes.Kubeconfig(ctx, k.ID)
	if errors.Is(err, kubevirt.ErrNoKubeconfig) {
		writeError(w, http.StatusConflict, "KUBERNETES_NOT_RUNNING", err.Error())
		return
	}
	if err != nil {
		log.Printf("read kubeconfig of %s: %v", k.ID, err)
		errKubernetesStatus.write(w)
		return
	}
	log.Printf("kubeconfig of kubernetes cluster %s was handed out", k.ID)
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.yaml"`, k.Name))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(config)
}

// KubernetesSync brings users' clusters to what the database says.
type KubernetesSync struct {
	store    Store
	k        *Kubernetes
	locks    *vpcLocks
	failures failureLog
	woken    chan struct{}

	mu sync.Mutex
	// linked has the endpoint each cluster's link was last made for. It is empty after a start, so that every link
	// is written once then.
	linked map[string]string
	// refused has the clusters whose control plane could not be written the last time.
	refused map[string]bool
	// stuck says until when a deleted cluster is left alone, as its pod did not go in time. Only the loop uses it.
	stuck      map[string]time.Time
	stuckPause time.Duration
}

// kubernetesStuckPause leaves the VPC to others between two waits for a pod on a dead node.
const kubernetesStuckPause = 30 * time.Second

func newKubernetesSync(store Store, k *Kubernetes, locks *vpcLocks) *KubernetesSync {
	return &KubernetesSync{store: store, k: k, locks: locks, failures: failureLog{"kubernetes sync", map[string]time.Time{}},
		woken: make(chan struct{}, 1), linked: map[string]string{}, refused: map[string]bool{},
		stuck: map[string]time.Time{}, stuckPause: kubernetesStuckPause}
}

// wake starts a round soon.
func (s *KubernetesSync) wake() {
	select {
	case s.woken <- struct{}{}:
	default:
	}
}

// Run looks at all clusters at every interval, and when woken, until ctx ends.
func (s *KubernetesSync) Run(ctx context.Context, every time.Duration) {
	if s.k == nil {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		s.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.woken:
		}
	}
}

// round takes a step for every cluster. One that fails does not stop the others.
func (s *KubernetesSync) round(ctx context.Context) {
	failures := map[string]error{}
	listCtx, cancel := context.WithTimeout(ctx, changeTimeout)
	clusters, err := s.k.Store.ListAllKubernetesClusters(listCtx)
	cancel()
	if err != nil {
		failures["read clusters"] = err
	}
	for _, k := range clusters {
		if err := s.step(ctx, k); err != nil {
			failures["cluster "+k.ID] = err
		}
	}
	s.failures.log(failures)
}

// step does what a cluster needs next: first its control plane, then its workers.
func (s *KubernetesSync) step(ctx context.Context, listed domain.KubernetesCluster) error {
	lateErr := s.removeLateWorkers(ctx, listed)
	k, state, err := s.controlPlane(ctx, listed)
	if err == nil && state != nil && state.Ready {
		err = s.workers(ctx, k, state.Version)
	}
	return errors.Join(lateErr, err)
}

// controlPlane brings a cluster's control plane and the way to it up to date, reading the cluster again under the
// lock of its VPC first. It returns no state for a cluster that goes.
func (s *KubernetesSync) controlPlane(ctx context.Context, listed domain.KubernetesCluster) (domain.KubernetesCluster, *domain.KubernetesControlPlaneState, error) {
	none := domain.KubernetesCluster{}
	if time.Now().Before(s.stuck[listed.ID]) {
		return none, nil, nil
	}
	delete(s.stuck, listed.ID)
	waitCtx, cancelWait := context.WithTimeout(ctx, changeTimeout)
	defer cancelWait()
	unlock, err := s.locks.lock(waitCtx, listed.NetworkID)
	if err != nil {
		return none, nil, fmt.Errorf("wait for the vpc: %w", err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	k, err := s.k.Store.GetKubernetesCluster(ctx, listed.ProjectID, listed.ID)
	if errors.Is(err, storepkg.ErrNotFound) {
		return none, nil, nil
	}
	if err != nil {
		return none, nil, err
	}
	if k.Deleting {
		ctx, cancel := context.WithTimeout(ctx, syncDeleteTimeout)
		defer cancel()
		err := s.remove(ctx, k)
		if errors.Is(err, context.DeadlineExceeded) {
			s.stuck[k.ID] = time.Now().Add(s.stuckPause)
		}
		return none, nil, err
	}
	err = s.k.ControlPlanes.Apply(ctx, domain.KubernetesControlPlane{
		ID: k.ID, ProjectID: k.ProjectID, Version: k.Version, PrivateIP: k.PrivateIP, Replicas: 1,
	})
	// Not being able to read it says nothing about the change.
	if err == nil || errors.Is(err, kubevirt.ErrControlPlaneRefused) {
		s.setRefused(k.ID, err != nil)
	}
	if err != nil {
		return none, nil, err
	}
	state, err := s.k.ControlPlanes.State(ctx, k.ID)
	if err != nil {
		return none, nil, err
	}
	if state == nil || state.Endpoint == "" || s.linkedTo(k.ID) == state.Endpoint {
		return k, state, nil
	}
	link, err := s.link(ctx, k)
	if err != nil {
		return none, nil, err
	}
	link.Endpoint = state.Endpoint
	if err := s.k.Links.ApplyKubernetesLink(ctx, link); err != nil {
		return none, nil, fmt.Errorf("link: %w", err)
	}
	s.setLinked(k.ID, state.Endpoint)
	return k, state, nil
}

func (s *KubernetesSync) isRefused(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused[id]
}

func (s *KubernetesSync) setRefused(id string, refused bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if refused {
		s.refused[id] = true
	} else {
		delete(s.refused, id)
	}
}

func (s *KubernetesSync) linkedTo(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.linked[id]
}

func (s *KubernetesSync) setLinked(id, endpoint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if endpoint == "" {
		delete(s.linked, id)
		return
	}
	s.linked[id] = endpoint
}

func (s *KubernetesSync) link(ctx context.Context, k domain.KubernetesCluster) (kubevirt.KubernetesLink, error) {
	subnet, err := s.store.GetSubnet(ctx, k.ProjectID, k.SubnetID)
	if err != nil {
		return kubevirt.KubernetesLink{}, fmt.Errorf("read subnet: %w", err)
	}
	network, err := s.store.GetNetwork(ctx, k.ProjectID, k.NetworkID)
	if err != nil {
		return kubevirt.KubernetesLink{}, fmt.Errorf("read network: %w", err)
	}
	return kubevirt.KubernetesLink{ClusterID: k.ID, ProjectID: k.ProjectID, OVNVPCName: network.OVNVPCName, Subnet: subnet, PrivateIP: k.PrivateIP}, nil
}

// remove takes a cluster out of the VPC and then away, with its data. The record goes in the same step as the
// address, so that nothing reserves the address again in between.
func (s *KubernetesSync) remove(ctx context.Context, k domain.KubernetesCluster) error {
	link, err := s.link(ctx, k)
	if err != nil {
		return err
	}
	s.setLinked(k.ID, "")
	s.setRefused(k.ID, false)
	if gone, err := s.removeWorkers(ctx, k); err != nil || !gone {
		return err
	}
	if err := s.k.Links.DeleteKubernetesLink(ctx, link); err != nil {
		return fmt.Errorf("delete link: %w", err)
	}
	if err := s.k.ControlPlanes.Delete(ctx, k.ID); err != nil {
		return err
	}
	state, err := s.k.ControlPlanes.State(ctx, k.ID)
	if err != nil {
		return err
	}
	if state != nil {
		return nil // the next round looks again
	}
	if err := s.k.Store.DeleteKubernetesCluster(ctx, k.ID); err != nil {
		return fmt.Errorf("delete record: %w", err)
	}
	return nil
}
