package domain

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestPlanKubernetesWorkers(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	// o and n are ready workers of the old and the new version, O and N ones that are not, c one that has yet to
	// join, x one that never did, b one of the new version that broke, and d one that goes. Later ones are newer.
	cluster := func(count int, workers string) KubernetesCluster {
		c := KubernetesCluster{Version: "v2", WorkerCount: count}
		for i, kind := range workers {
			w := KubernetesWorker{ID: fmt.Sprintf("%c%d", kind, i), Version: "v2", Joined: true, Ready: true, CreatedAt: now.Add(time.Duration(i-20) * time.Minute)}
			switch kind {
			case 'o':
				w.Version = "v1"
			case 'O':
				w.Version, w.Ready = "v1", false
			case 'N':
				w.Ready, w.NotReadySince = false, now
			case 'b':
				w.Ready, w.NotReadySince = false, now.Add(-time.Hour)
			case 'c':
				w.Joined, w.Ready = false, false
			case 'x':
				w.Joined, w.Ready, w.CreatedAt = false, false, now.Add(-time.Hour)
			case 'd':
				w.DeletingAt = now
			}
			c.Workers = append(c.Workers, w)
		}
		return c
	}
	for _, c := range []struct {
		name, workers string
		count, add    int
		remove        []string
	}{
		{"nothing to do", "nn", 2, 0, nil},
		{"none wanted", "", 0, 0, nil},
		{"first ones", "", 2, 2, nil},
		{"more", "nc", 3, 1, nil},
		{"one goes, one comes", "nd", 2, 1, nil},
		{"fewer: the newest", "nnn", 1, 0, []string{"n2", "n1"}},
		{"fewer: one that is not ready first", "Nnn", 2, 0, []string{"N0"}},
		{"none left", "no", 0, 0, []string{"o1", "n0"}},
		{"never joined: another in its place", "nx", 2, 1, []string{"x1"}},
		{"replaced after that", "nd", 2, 1, nil},
		{"upgrade: one more first", "oo", 2, 1, nil},
		{"upgrade: the new one is not ready", "ooc", 2, 0, nil},
		{"upgrade: an old one goes", "oon", 2, 0, []string{"o1"}},
		{"upgrade: wait until it has gone", "odn", 2, 0, nil},
		{"upgrade: the last", "on", 2, 1, nil},
		{"upgrade: done", "nn", 2, 0, nil},
		{"upgrade: the new one broke", "oN", 2, 0, nil},
		{"upgrade: the new one never joined", "oox", 2, 0, []string{"x2"}},
		{"upgrade: the old one that is not ready first", "Oon", 2, 0, []string{"O0"}},
		{"upgrade and fewer at once", "oooc", 1, 0, []string{"o2", "o1"}},
		{"upgrade and fewer: the only ready one stays", "occ", 1, 0, []string{"c2"}},
		{"upgrade and fewer: enough ready ones stay", "ooocc", 3, 0, []string{"c4"}},
		{"upgrade: a new one broke, more are wanted", "obn", 3, 1, []string{"b1"}},
		{"upgrade: a new one broke, enough without it", "obn", 2, 0, []string{"b1"}},
		{"one broke", "nb", 2, 1, []string{"b1"}},
		{"one broke while another goes", "nbd", 2, 0, nil},
		{"all broke", "bb", 2, 0, nil},
		{"no more than fit with those that go", "dddddddddd", 10, 1, nil},
		{"upgrade of a single worker", "o", 1, 1, nil},
	} {
		add, remove := PlanKubernetesWorkers(cluster(c.count, c.workers), now)
		if add != c.add || !slices.Equal(remove, c.remove) {
			t.Errorf("%s: add %d remove %v, want %d %v", c.name, add, remove, c.add, c.remove)
		}
	}
}

func TestPlanKubernetesUpgradeEnds(t *testing.T) {
	now := time.Now()
	c := KubernetesCluster{Version: "v2", WorkerCount: 3}
	for i := range 3 {
		c.Workers = append(c.Workers, KubernetesWorker{ID: fmt.Sprint("old", i), Version: "v1", Joined: true, Ready: true, CreatedAt: now})
	}
	for round := range 20 {
		add, remove := PlanKubernetesWorkers(c, now)
		if add == 0 && len(remove) == 0 {
			if len(c.Workers) != 3 || slices.ContainsFunc(c.Workers, func(w KubernetesWorker) bool { return w.Version != "v2" }) {
				t.Errorf("stops with %+v", c.Workers)
			}
			return
		}
		c.Workers = slices.DeleteFunc(c.Workers, func(w KubernetesWorker) bool { return slices.Contains(remove, w.ID) })
		for range add {
			c.Workers = append(c.Workers, KubernetesWorker{ID: fmt.Sprint("new", round), Version: "v2", Joined: true, Ready: true, CreatedAt: now})
		}
		if len(c.Workers) < 3 || len(c.Workers) > 4 {
			t.Fatalf("round %d has %d workers", round, len(c.Workers))
		}
	}
	t.Error("does not end")
}
