package domain

import (
	"slices"
	"time"
)

const (
	KubernetesWorkerCreating = "Creating"
	KubernetesWorkerReady    = "Ready"
	KubernetesWorkerNotReady = "NotReady"
	KubernetesWorkerDeleting = "Deleting"
)

const (
	// KubernetesJoinTimeout is how long a new worker has to join, and how long its token is good for. One that has
	// not joined by then is replaced.
	KubernetesJoinTimeout = 30 * time.Minute
	// KubernetesDrainTimeout is how long pods get to leave a worker that goes.
	KubernetesDrainTimeout = 5 * time.Minute
	// KubernetesRepairTimeout is how long a worker may be not ready before another takes its place.
	KubernetesRepairTimeout = 10 * time.Minute
)

// KubernetesWorker is a VM that runs a cluster's pods. Its ID is also the name of its node.
type KubernetesWorker struct {
	ID        string    `json:"id"`
	Version   string    `json:"version"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`

	// Joined says that its node has been in the cluster, Ready that it was fine when last seen.
	Joined bool `json:"-"`
	Ready  bool `json:"-"`
	// NotReadySince is when it was first seen not ready; zero for one that is.
	NotReadySince time.Time `json:"-"`
	// DeletingAt is when it was asked to go; zero for one that stays.
	DeletingAt time.Time `json:"-"`
}

// SetStatus works out the status from what the database knows.
func (w *KubernetesWorker) SetStatus() {
	switch {
	case !w.DeletingAt.IsZero():
		w.Status = KubernetesWorkerDeleting
	case !w.Joined:
		w.Status = KubernetesWorkerCreating
	case w.Ready:
		w.Status = KubernetesWorkerReady
	default:
		w.Status = KubernetesWorkerNotReady
	}
}

// healthy says whether a worker runs pods, as far as is known.
func (w KubernetesWorker) healthy() bool { return w.Joined && w.Ready }

// PlanKubernetesWorkers says how many workers to add and which ones to remove next. An upgrade adds one worker of the
// new version, waits until it is ready, and only then removes an old one, so a version that does not work stops there
// with the old workers in place.
func PlanKubernetesWorkers(c KubernetesCluster, now time.Time) (add int, remove []string) {
	var stay []KubernetesWorker
	leaving := false
	for _, w := range c.Workers {
		switch {
		case !w.DeletingAt.IsZero():
			leaving = true
		case !w.Joined && now.Sub(w.CreatedAt) > KubernetesJoinTimeout:
			remove = append(remove, w.ID)
		default:
			stay = append(stay, w)
		}
	}
	// One that broke is replaced, one at a time, and only while another is fine: when all are lost the way to the
	// API is the likelier reason, and new workers would not help.
	if !leaving && len(remove) == 0 && slices.ContainsFunc(stay, KubernetesWorker.healthy) {
		if i := slices.IndexFunc(stay, func(w KubernetesWorker) bool {
			return w.Joined && !w.Ready && !w.NotReadySince.IsZero() && now.Sub(w.NotReadySince) > KubernetesRepairTimeout
		}); i >= 0 {
			remove = append(remove, stay[i].ID)
			stay = slices.Delete(stay, i, i+1)
		}
	}

	hasOld := slices.ContainsFunc(stay, func(w KubernetesWorker) bool { return w.Version != c.Version })
	// The new worker an upgrade waits for.
	pending := slices.IndexFunc(stay, func(w KubernetesWorker) bool { return w.Version == c.Version && !w.healthy() })
	excess := len(stay) - c.WorkerCount
	if excess <= 0 {
		add = -excess
		if excess == 0 && hasOld && pending < 0 && !leaving && len(remove) == 0 {
			add = 1
		}
		// Those that go still take their room.
		return max(0, min(add, MaxKubernetesWorkers+1-len(c.Workers))), remove
	}
	if hasOld && pending >= 0 {
		stay = slices.Delete(stay, pending, pending+1)
		excess--
	}
	// The least useful first: not ready, then of the old version, then the newest.
	slices.SortStableFunc(stay, func(a, b KubernetesWorker) int {
		rank := func(w KubernetesWorker) int {
			r := 0
			if w.healthy() {
				r += 2
			}
			if w.Version == c.Version {
				r++
			}
			return r
		}
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return b.CreatedAt.Compare(a.CreatedAt)
	})
	for _, w := range stay[:excess] {
		remove = append(remove, w.ID)
	}
	return 0, remove
}
