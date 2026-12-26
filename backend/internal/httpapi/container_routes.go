package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// ContainerCluster runs containers. Its calls do not wait for a pod to start or to go.
type ContainerCluster interface {
	// Available says whether the cluster can run containers.
	Available(ctx context.Context) (bool, error)
	// Pod returns nil when the container has none. Pods goes by container ID, for all projects when projectID is empty.
	Pod(ctx context.Context, id string) (*domain.ContainerPod, error)
	Pods(ctx context.Context, projectID string) (map[string]*domain.ContainerPod, error)
	CreatePod(ctx context.Context, c domain.Container, subnet domain.Subnet, vpcDNS bool) error
	DeletePod(ctx context.Context, id string) error
	SetSecurityGroups(ctx context.Context, id string, subnet domain.Subnet, groups []domain.SecurityGroupRef) error
	Logs(ctx context.Context, id string, follow bool) (io.ReadCloser, error)
	StreamConsole(w http.ResponseWriter, r *http.Request, id string) error
}

var (
	errContainerProvision   = &apiError{http.StatusBadGateway, "CONTAINER_PROVISION_FAILED", "failed to start the container in the cluster"}
	errContainerUnavailable = &apiError{http.StatusBadGateway, "CONTAINER_STATUS_UNAVAILABLE", "failed to read containers from the cluster"}
	errContainerNotRunning  = &apiError{http.StatusConflict, "CONTAINER_NOT_RUNNING", "the container is not running"}
	errNetworkBusy          = &apiError{http.StatusServiceUnavailable, "NETWORK_BUSY", "the vpc is busy; try again"}
)

// containerError translates a store error; action says what failed, for the log.
func containerError(action string, err error) *apiError {
	switch {
	case errors.Is(err, storepkg.ErrNotFound):
		return &apiError{http.StatusNotFound, "CONTAINER_NOT_FOUND", "container was not found"}
	case errors.Is(err, domain.ErrInvalidContainer):
		return &apiError{http.StatusBadRequest, "INVALID_CONTAINER_REQUEST", err.Error()}
	case errors.Is(err, storepkg.ErrSecurityGroupUnknown):
		return &apiError{http.StatusBadRequest, "INVALID_SECURITY_GROUP", "securityGroupIds must be security groups in the vpc of the container"}
	case errors.Is(err, storepkg.ErrContainerNameTaken):
		return &apiError{http.StatusConflict, "CONTAINER_NAME_TAKEN", err.Error()}
	case errors.Is(err, storepkg.ErrContainerDeleting):
		return &apiError{http.StatusConflict, "CONTAINER_DELETING", err.Error()}
	case errors.Is(err, storepkg.ErrContainerStopped):
		return &apiError{http.StatusConflict, "CONTAINER_STOPPED", err.Error()}
	case errors.Is(err, kubevirt.ErrNoSubnetAddress):
		return &apiError{http.StatusConflict, "SUBNET_FULL", err.Error()}
	default:
		log.Printf("%s: %v", action, err)
		return &apiError{http.StatusInternalServerError, "CONTAINER_FAILED", "the container request failed"}
	}
}

// containersAvailable says whether the cluster can run containers. When it cannot be asked, it says yes and
// leaves the failure to creating one.
func containersAvailable(ctx context.Context, deps Dependencies) bool {
	if deps.VPCNetworkingUnavailable || deps.Containers == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, statusReadTimeout)
	defer cancel()
	ok, err := deps.Containers.Available(ctx)
	if err != nil {
		log.Printf("look up container support: %v", err)
		return true
	}
	return ok
}

// containerRoutes serves containers. Creating, deleting and changing security groups hold the lock of the VPC. The
// other changes only save what the user wants, and sync does the rest.
type containerRoutes struct {
	deps          Dependencies
	store         Store
	provisioner   NetworkProvisioner
	locks         *vpcLocks
	loadBalancers loadBalancerRoutes
	sync          *ContainerSync
}

func (s containerRoutes) register(router chi.Router) {
	const containers = "/api/v1/projects/{projectID}/containers"
	router.Get(containers, s.list)
	router.Post(containers, s.create)
	router.Route(containers+"/{containerID}", func(router chi.Router) {
		router.Use(s.refuseWithoutCluster)
		router.Get("/", s.get)
		router.Delete("/", s.delete)
		router.Post("/start", s.start)
		router.Post("/stop", s.change("stop", func(ctx context.Context, projectID, id string, _ *http.Request) (domain.Container, error) {
			return s.store.StopContainer(ctx, projectID, id)
		}))
		router.Post("/restart", s.change("restart", func(ctx context.Context, projectID, id string, _ *http.Request) (domain.Container, error) {
			return s.store.RestartContainer(ctx, projectID, id)
		}))
		router.Put("/image", s.change("change image of", func(ctx context.Context, projectID, id string, r *http.Request) (domain.Container, error) {
			var request struct {
				Image string `json:"image"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				return domain.Container{}, errInvalidJSON
			}
			return s.store.SetContainerImage(ctx, projectID, id, request.Image)
		}))
		router.Put("/security-groups", s.setSecurityGroups)
		router.Get("/logs", s.logs)
		router.With(ownPages).Get("/console/stream", s.console)
	})
}

var errInvalidJSON = errors.New("request body must be valid JSON")

func writeContainersUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "CONTAINERS_UNAVAILABLE", "this cluster does not run containers")
}

// refuseWithoutCluster keeps the handlers of one container from an API that is not connected to a cluster.
func (s containerRoutes) refuseWithoutCluster(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.deps.Containers == nil {
			writeContainersUnavailable(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// write answers with a container and its state.
func (s containerRoutes) write(w http.ResponseWriter, r *http.Request, status int, c domain.Container) {
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	pod, err := s.deps.Containers.Pod(ctx, c.ID)
	if err != nil {
		log.Printf("read pod of container %s: %v", c.ID, err)
		if r.Method == http.MethodGet {
			errContainerUnavailable.write(w)
			return
		}
		// The change is saved; its answer should not look like a failure.
	}
	c.SetState(pod)
	writeJSON(w, status, map[string]any{"data": c})
}

func (s containerRoutes) list(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "projectID")
	containers, err := s.store.ListContainers(r.Context(), projectID, r.URL.Query().Get("networkId"))
	if err != nil {
		containerError("list containers", err).write(w)
		return
	}
	if len(containers) > 0 && s.deps.Containers != nil {
		ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
		defer cancel()
		pods, err := s.deps.Containers.Pods(ctx, projectID)
		if err != nil {
			log.Printf("read pods of containers in %s: %v", projectID, err)
			errContainerUnavailable.write(w)
			return
		}
		for i := range containers {
			containers[i].SetState(pods[containers[i].ID])
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": containers})
}

func (s containerRoutes) read(r *http.Request) (domain.Container, *apiError) {
	c, err := s.store.GetContainer(r.Context(), chi.URLParam(r, "projectID"), chi.URLParam(r, "containerID"))
	if err != nil {
		return c, containerError("read container", err)
	}
	return c, nil
}

func (s containerRoutes) get(w http.ResponseWriter, r *http.Request) {
	c, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.write(w, r, http.StatusOK, c)
}

func (s containerRoutes) create(w http.ResponseWriter, r *http.Request) {
	if refuseWithoutVPCNetworking(w, s.deps) {
		return
	}
	if !containersAvailable(r.Context(), s.deps) {
		writeContainersUnavailable(w)
		return
	}
	var request domain.ContainerInput
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", errInvalidJSON.Error())
		return
	}
	if _, err := domain.NormalizeContainerInput(request); err != nil {
		containerError("check container", err).write(w)
		return
	}
	c, apiErr := s.createLocked(r, request)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.write(w, r, http.StatusCreated, c)
}

// createLocked makes a container under the lock of its VPC, which it releases before returning.
func (s containerRoutes) createLocked(r *http.Request, request domain.ContainerInput) (domain.Container, *apiError) {
	none := domain.Container{}
	projectID := chi.URLParam(r, "projectID")
	subnet, err := s.store.GetSubnet(r.Context(), projectID, request.SubnetID)
	if errors.Is(err, storepkg.ErrNotFound) {
		return none, errSubnetNotFound
	}
	if err != nil {
		return none, containerError("read subnet "+request.SubnetID, err)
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
		return none, containerError("read subnet "+request.SubnetID, err)
	}
	network, err := s.store.GetNetwork(ctx, projectID, subnet.NetworkID)
	if err != nil {
		return none, containerError("read network "+subnet.NetworkID, errors.New(err.Error()))
	}
	privateIP, err := pickSubnetAddress(ctx, s.deps, s.store, subnet)
	if errors.Is(err, kubevirt.ErrNoSubnetAddress) {
		return none, containerError("pick an address in "+subnet.ID, err)
	}
	if err != nil {
		log.Printf("pick an address in subnet %s: %v", subnet.ID, err)
		return none, errContainerProvision
	}
	c, err := s.store.CreateContainer(ctx, projectID, privateIP, request)
	if errors.Is(err, storepkg.ErrNotFound) {
		return none, errSubnetNotFound
	}
	if err != nil {
		return none, containerError("create container", err)
	}
	err = s.provisioner.ReserveSubnetIP(ctx, network.OVNVPCName, subnet, c.PrivateIP)
	if err == nil {
		_, err = s.sync.advance(ctx, c)
		if errors.Is(err, context.DeadlineExceeded) {
			// Only slow: the address is reserved, and the sync loop makes the pod of a container recorded without one.
			log.Printf("start new container %s: %v; the sync loop goes on", c.ID, err)
			s.sync.follow(c)
			return c, nil
		}
	}
	if err != nil {
		log.Printf("start new container %s: %v", c.ID, err)
		// The change may have used up its time.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
		defer cancel()
		if err := s.store.MarkContainerDeleting(ctx, projectID, c.ID); err != nil {
			log.Printf("roll back container %s: %v", c.ID, err)
		}
		s.sync.follow(c)
		return none, errContainerProvision
	}
	return c, nil
}

// change is a handler that saves something about a container and leaves the rest to sync.
func (s containerRoutes) change(what string, save func(ctx context.Context, projectID, id string, r *http.Request) (domain.Container, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "containerID")
		c, err := save(r.Context(), chi.URLParam(r, "projectID"), id, r)
		if errors.Is(err, errInvalidJSON) {
			writeError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
			return
		}
		if err != nil {
			containerError(what+" container "+id, err).write(w)
			return
		}
		s.sync.follow(c)
		s.write(w, r, http.StatusAccepted, c)
	}
}

// start starts a container that is stopped, has ended or failed. One that runs or is on its way is left alone.
func (s containerRoutes) start(w http.ResponseWriter, r *http.Request) {
	c, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	if !c.Stopped && !c.Deleting {
		pod, err := s.deps.Containers.Pod(r.Context(), c.ID)
		if err != nil {
			log.Printf("read pod of container %s: %v", c.ID, err)
			errContainerUnavailable.write(w)
			return
		}
		if c.SetState(pod); c.Status != domain.ContainerExited && c.Status != domain.ContainerError {
			writeJSON(w, http.StatusAccepted, map[string]any{"data": c})
			return
		}
	}
	s.change("start", func(ctx context.Context, projectID, id string, _ *http.Request) (domain.Container, error) {
		return s.store.StartContainer(ctx, projectID, id)
	})(w, r)
}

// lock takes the lock of the VPC of the request's container and returns the container as it is then. A container
// never moves to another VPC.
func (s containerRoutes) lock(r *http.Request) (domain.Container, func(), *apiError) {
	c, apiErr := s.read(r)
	if apiErr != nil {
		return c, nil, apiErr
	}
	unlock, err := s.locks.lock(r.Context(), c.NetworkID)
	if err != nil {
		return c, nil, errNetworkBusy
	}
	if c, apiErr = s.read(r); apiErr != nil {
		unlock()
		return c, nil, apiErr
	}
	return c, unlock, nil
}

// delete takes a container off its floating IP and load balancers first: once its address is free, they would lead
// to whatever gets it next. Every step can be repeated, so after a failure deleting again finishes the job.
func (s containerRoutes) delete(w http.ResponseWriter, r *http.Request) {
	c, unlock, apiErr := s.lock(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	defer unlock()
	restore, apiErr := s.loadBalancers.removeTarget(r.Context(), c.ProjectID, c.ID, s.store.ListLoadBalancersOfContainer, s.store.RemoveLoadBalancerContainer)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	ctx, cancel := changeContext(r)
	defer cancel()
	if apiErr := detachFloatingIPOf(ctx, s.store, s.provisioner, c.ProjectID, domain.FloatingIPTargetContainer, c.ID); apiErr != nil {
		restore()
		apiErr.write(w)
		return
	}
	if err := s.store.MarkContainerDeleting(ctx, c.ProjectID, c.ID); err != nil {
		restore()
		containerError("delete container "+c.ID, err).write(w)
		return
	}
	s.sync.follow(c)
	w.WriteHeader(http.StatusAccepted)
}

func (s containerRoutes) setSecurityGroups(w http.ResponseWriter, r *http.Request) {
	var request struct {
		SecurityGroupIDs []string `json:"securityGroupIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", errInvalidJSON.Error())
		return
	}
	if len(request.SecurityGroupIDs) == 0 {
		writeError(w, http.StatusBadRequest, "SECURITY_GROUP_REQUIRED", "a container needs at least one security group")
		return
	}
	c, apiErr := s.setGroupsLocked(r, request.SecurityGroupIDs)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	s.write(w, r, http.StatusOK, c)
}

// setGroupsLocked changes groups under the lock of the VPC, which it releases before returning.
func (s containerRoutes) setGroupsLocked(r *http.Request, groupIDs []string) (domain.Container, *apiError) {
	before, unlock, apiErr := s.lock(r)
	if apiErr != nil {
		return before, apiErr
	}
	defer unlock()
	ctx, cancel := changeContext(r)
	defer cancel()
	subnet, err := s.store.GetSubnet(ctx, before.ProjectID, before.SubnetID)
	if err != nil {
		return before, containerError("read subnet "+before.SubnetID, errors.New(err.Error()))
	}
	c, err := s.store.SetContainerSecurityGroups(ctx, before.ProjectID, before.ID, groupIDs)
	if err != nil {
		return before, containerError("set security groups of container "+before.ID, err)
	}
	if err := s.deps.Containers.SetSecurityGroups(ctx, c.ID, subnet, c.SecurityGroups); err != nil {
		log.Printf("apply security groups of container %s: %v", c.ID, err)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
		defer cancel()
		ids := make([]string, len(before.SecurityGroups))
		for i, g := range before.SecurityGroups {
			ids[i] = g.ID
		}
		if _, err := s.store.SetContainerSecurityGroups(ctx, before.ProjectID, before.ID, ids); err != nil {
			log.Printf("undo security groups of container %s: %v", c.ID, err)
		} else if err := s.deps.Containers.SetSecurityGroups(ctx, c.ID, subnet, before.SecurityGroups); err != nil {
			log.Printf("apply security groups of container %s after undoing a change: %v", c.ID, err)
		}
		return before, errSecurityGroupProvision
	}
	return c, nil
}

// logs answers with the last lines of the current run as plain text, and with follow=1 goes on until it ends.
func (s containerRoutes) logs(w http.ResponseWriter, r *http.Request) {
	c, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	if c.Stopped || c.Deleting {
		errContainerNotRunning.write(w)
		return
	}
	stream, err := s.deps.Containers.Logs(r.Context(), c.ID, r.URL.Query().Get("follow") == "1")
	if errors.Is(err, kubevirt.ErrContainerNotRunning) {
		errContainerNotRunning.write(w)
		return
	}
	if err != nil {
		log.Printf("read logs of container %s: %v", c.ID, err)
		writeError(w, http.StatusBadGateway, "CONTAINER_LOGS_UNAVAILABLE", "failed to read the logs of the container")
		return
	}
	defer stream.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// The web console's nginx would hold lines back otherwise.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher := http.NewResponseController(w)
	_ = flusher.Flush()
	buffer := make([]byte, 32<<10)
	for {
		n, err := stream.Read(buffer)
		if n > 0 {
			if _, err := w.Write(buffer[:n]); err != nil {
				return
			}
			_ = flusher.Flush()
		}
		if err != nil {
			return
		}
	}
}

func (s containerRoutes) console(w http.ResponseWriter, r *http.Request) {
	c, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	pod, err := s.deps.Containers.Pod(r.Context(), c.ID)
	if err != nil {
		log.Printf("read pod of container %s: %v", c.ID, err)
		errContainerUnavailable.write(w)
		return
	}
	if c.SetState(pod); c.Status != domain.ContainerRunning {
		errContainerNotRunning.write(w)
		return
	}
	if err := s.deps.Containers.StreamConsole(w, r, c.ID); err != nil {
		writeError(w, http.StatusBadGateway, "CONTAINER_CONSOLE_FAILED", "failed to open the console of the container")
	}
}
