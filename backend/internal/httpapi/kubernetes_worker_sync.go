package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// kubernetesWorkersTimeout is how long one round may spend on the workers of a cluster. The loop goes from one
// cluster to the next, so a user's cluster that answers slowly must not hold it up for long.
const kubernetesWorkersTimeout = 20 * time.Second

// tenantError is an error from inside a user's cluster. Its users decide what it says, so in the log it is quoted,
// which leaves it on one line, and cut.
func tenantError(err error) error {
	if err == nil {
		return nil
	}
	const most = 300
	text := err.Error()
	if len(text) > most {
		text = text[:most] + "..."
	}
	return errors.New(strconv.QuoteToASCII(text))
}

// removeLateWorkers takes away the workers whose pods had their time to leave. It asks only our own cluster, so
// nothing the users of a cluster do keeps a VM.
func (s *KubernetesSync) removeLateWorkers(ctx context.Context, k domain.KubernetesCluster) error {
	if k.Deleting {
		return nil // then all go anyway
	}
	ctx, cancel := context.WithTimeout(ctx, kubernetesWorkersTimeout)
	defer cancel()
	var errs []error
	silent := false
	for _, w := range k.Workers {
		if w.DeletingAt.IsZero() || time.Since(w.DeletingAt) < domain.KubernetesDrainTimeout {
			continue
		}
		if gone, err := s.deleteWorkerVM(ctx, w.ID); err != nil || !gone {
			errs = append(errs, err)
			continue
		}
		if w.Joined {
			// Kubernetes waits for the pods of a node without a machine until the node goes too, so this is tried
			// for a while.
			var err error
			if !silent {
				nodeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				err = s.k.Tenants.DeleteNode(nodeCtx, k.ID, w.ID)
				cancel()
			}
			if err != nil {
				silent = true // the others would only cost time in this round
				errs = append(errs, tenantError(err))
			}
			if silent && time.Since(w.DeletingAt) < 2*domain.KubernetesDrainTimeout {
				continue
			}
		}
		if err := s.k.Store.DeleteKubernetesWorker(ctx, w.ID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// workers takes the workers of a cluster with a ready control plane one step on. It does not hold the lock of the
// VPC: only this loop changes workers, and a subnet with a cluster cannot go.
func (s *KubernetesSync) workers(ctx context.Context, k domain.KubernetesCluster, running string) error {
	if k.WorkerCount == 0 && len(k.Workers) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, kubernetesWorkersTimeout)
	defer cancel()
	var errs []error
	if !k.HasNetwork {
		// Only once: users may put another in its place. Workers come also without it, not ready.
		if err := s.k.Tenants.InstallNetwork(ctx, k.ID); err != nil {
			errs = append(errs, tenantError(fmt.Errorf("pod network: %w", err)))
		} else if err := s.k.Store.SetKubernetesNetwork(ctx, k.ID); err != nil {
			errs = append(errs, err)
		}
	}
	names := make([]string, len(k.Workers))
	for i, w := range k.Workers {
		names[i] = w.ID
	}
	nodes, err := s.k.Tenants.Nodes(ctx, k.ID, names)
	if err != nil {
		return errors.Join(append(errs, tenantError(err))...)
	}
	for i := range k.Workers {
		w := &k.Workers[i]
		ready, joined := nodes[w.ID]
		if joined && !w.Joined {
			// First the token: once the worker counts as joined nobody looks for it again.
			if err := s.k.Tenants.DeleteJoinTokens(ctx, k.ID, w.ID); err != nil {
				errs = append(errs, tenantError(err))
				continue
			}
		}
		if (joined && !w.Joined) || ready != w.Ready {
			if err := s.k.Store.SetKubernetesWorkerNode(ctx, w.ID, joined, ready); err != nil {
				errs = append(errs, err)
				continue
			}
			w.Joined, w.Ready = w.Joined || joined, ready
		}
		if !w.DeletingAt.IsZero() {
			if err := s.removeWorker(ctx, k, *w, joined); err != nil {
				errs = append(errs, err)
			}
		}
	}
	// A kubelet must not be newer than its API server, so new workers wait for the upgrade of the control plane.
	if running == k.Version {
		if err := s.changeWorkers(ctx, k); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeWorker takes a worker's pods off it and then the worker away, over as many rounds as that needs. The
// cluster's users can refuse this; removeLateWorkers does not ask them.
func (s *KubernetesSync) removeWorker(ctx context.Context, k domain.KubernetesCluster, w domain.KubernetesWorker, joined bool) error {
	if joined {
		if left, err := s.k.Tenants.Drain(ctx, k.ID, w.ID); err != nil || left > 0 {
			return tenantError(err)
		}
	}
	if err := s.k.Tenants.DeleteJoinTokens(ctx, k.ID, w.ID); err != nil {
		return tenantError(err)
	}
	if joined {
		if err := s.k.Tenants.DeleteNode(ctx, k.ID, w.ID); err != nil {
			return tenantError(err)
		}
	}
	if gone, err := s.deleteWorkerVM(ctx, w.ID); err != nil || !gone {
		return err
	}
	return s.k.Store.DeleteKubernetesWorker(ctx, w.ID)
}

// deleteWorkerVM says whether a worker's VM and disk are gone.
func (s *KubernetesSync) deleteWorkerVM(ctx context.Context, id string) (bool, error) {
	if err := s.k.Workers.Delete(ctx, id); err != nil {
		return false, fmt.Errorf("delete worker %s: %w", id, err)
	}
	if vm, disk, _, err := s.k.Workers.Exists(ctx, id); err != nil || vm || disk {
		return false, err
	}
	return true, nil
}

// removeWorkers takes away all workers of a cluster that goes, and says whether they are gone. Their pods get no
// time to leave: they have nowhere to go.
func (s *KubernetesSync) removeWorkers(ctx context.Context, k domain.KubernetesCluster) (bool, error) {
	all := true
	var errs []error
	for _, w := range k.Workers {
		gone, err := s.deleteWorkerVM(ctx, w.ID)
		if gone {
			err = s.k.Store.DeleteKubernetesWorker(ctx, w.ID)
		}
		if err != nil {
			errs = append(errs, err)
		}
		all = all && gone && err == nil
	}
	return all, errors.Join(errs...)
}

// changeWorkers starts to add and remove workers, and makes the VMs that are missing.
func (s *KubernetesSync) changeWorkers(ctx context.Context, k domain.KubernetesCluster) error {
	add, remove := domain.PlanKubernetesWorkers(k, time.Now())
	leaves := map[string]bool{}
	for _, id := range remove {
		if err := s.k.Store.MarkKubernetesWorkerDeleting(ctx, id); err != nil {
			return err
		}
		leaves[id] = true
	}
	if add > 0 {
		// Before the record: the time to join runs from there.
		if ready, err := s.k.Workers.ImageReady(ctx); err != nil || !ready {
			return err
		}
		for range add {
			if err := s.k.Store.CreateKubernetesWorker(ctx, k.ID, k.Version); err != nil {
				return err
			}
		}
		var err error
		if k, err = s.k.Store.GetKubernetesCluster(ctx, k.ProjectID, k.ID); err != nil {
			return err
		}
	}
	for _, w := range k.Workers {
		if w.Joined || !w.DeletingAt.IsZero() || leaves[w.ID] {
			continue
		}
		vm, disk, finished, err := s.k.Workers.Exists(ctx, w.ID)
		if err != nil {
			return err
		}
		if vm || disk {
			if !vm || !finished {
				// The API stopped, or failed, in between. It is made anew once all of it is gone.
				if err := s.k.Workers.Delete(ctx, w.ID); err != nil {
					return fmt.Errorf("delete the unfinished worker %s: %w", w.ID, err)
				}
			}
			continue
		}
		if err := s.createWorkerVM(ctx, k, w); err != nil {
			return fmt.Errorf("create worker %s: %w", w.ID, err)
		}
	}
	return nil
}

func (s *KubernetesSync) createWorkerVM(ctx context.Context, k domain.KubernetesCluster, w domain.KubernetesWorker) error {
	subnet, err := s.store.GetSubnet(ctx, k.ProjectID, k.SubnetID)
	if err != nil {
		return fmt.Errorf("read subnet: %w", err)
	}
	_, err = s.store.GetVPCDNS(ctx, k.NetworkID)
	if err != nil && !errors.Is(err, storepkg.ErrNotFound) {
		return fmt.Errorf("read vpc dns: %w", err)
	}
	hasDNS := err == nil
	token, caHash, err := s.k.Tenants.NewJoinToken(ctx, k.ID, w.ID)
	if err != nil {
		return tenantError(err)
	}
	return s.k.Workers.Create(ctx, kubevirt.KubernetesWorker{
		ID: w.ID, ClusterID: k.ID, ProjectID: k.ProjectID, Size: k.WorkerSize, Subnet: subnet, VPCDNS: hasDNS,
	}, kubevirt.KubernetesWorkerJoin{NodeName: w.ID, Version: w.Version, PrivateIP: k.PrivateIP, Token: token, CAHash: caHash})
}
