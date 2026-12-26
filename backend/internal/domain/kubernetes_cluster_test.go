package domain

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestNormalizeKubernetesClusterInput(t *testing.T) {
	versions := []string{"v1.37.0", "v1.36.0"}
	good := KubernetesClusterInput{Name: " prod-1 ", Version: "v1.37.0", SubnetID: "s", MachineTypeID: "small", WorkerCount: 1}
	got, err := NormalizeKubernetesClusterInput(good, versions)
	if err != nil || got.Name != "prod-1" {
		t.Fatalf("got %+v, %v", got, err)
	}
	for name, change := range map[string]func(*KubernetesClusterInput){
		"empty name":       func(in *KubernetesClusterInput) { in.Name = " " },
		"upper case":       func(in *KubernetesClusterInput) { in.Name = "Prod" },
		"digit first":      func(in *KubernetesClusterInput) { in.Name = "1prod" },
		"hyphen last":      func(in *KubernetesClusterInput) { in.Name = "prod-" },
		"line break":       func(in *KubernetesClusterInput) { in.Name = "prod\nx" },
		"long name":        func(in *KubernetesClusterInput) { in.Name = strings.Repeat("a", 41) },
		"unknown version":  func(in *KubernetesClusterInput) { in.Version = "v1.35.0" },
		"no subnet":        func(in *KubernetesClusterInput) { in.SubnetID = "" },
		"no machine type":  func(in *KubernetesClusterInput) { in.MachineTypeID = "" },
		"negative workers": func(in *KubernetesClusterInput) { in.WorkerCount = -1 },
		"too many workers": func(in *KubernetesClusterInput) { in.WorkerCount = MaxKubernetesWorkers + 1 },
	} {
		in := good
		change(&in)
		if _, err := NormalizeKubernetesClusterInput(in, versions); !errors.Is(err, ErrInvalidKubernetesCluster) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckKubernetesUpgrade(t *testing.T) {
	versions := []string{"v1.38.0", "v1.37.2", "v1.37.0", "v1.36.0"}
	for _, c := range []struct {
		from, to string
		ok       bool
	}{
		{"v1.36.0", "v1.37.0", true},
		{"v1.36.0", "v1.37.2", true},
		{"v1.37.0", "v1.37.2", true},
		{"v1.37.2", "v1.38.0", true},
		{"v1.36.0", "v1.38.0", false},
		{"v1.37.0", "v1.37.0", false},
		{"v1.37.2", "v1.37.0", false},
		{"v1.37.0", "v1.36.0", false},
		{"v1.36.0", "v1.37.9", false},
		{"", "v1.37.0", false},
	} {
		if err := CheckKubernetesUpgrade(c.from, c.to, versions); (err == nil) != c.ok {
			t.Errorf("%q to %q: %v", c.from, c.to, err)
		}
	}
}

func TestParseKubernetesVersions(t *testing.T) {
	got, err := ParseKubernetesVersions("v1.9.1, v1.37.0,v1.36.10,,v1.36.9,v1.37.0")
	if want := []string{"v1.37.0", "v1.36.10", "v1.36.9", "v1.9.1"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
	for _, bad := range []string{"1.37.0", "v1.37", "v2.0.0", "v1.037.0", "v1.37.0-rc.1"} {
		if _, err := ParseKubernetesVersions(bad); err == nil {
			t.Errorf("took %q", bad)
		}
	}
}

func TestKubernetesClusterState(t *testing.T) {
	up := KubernetesControlPlaneState{Ready: true, Version: "v1.36.0"}
	down := KubernetesControlPlaneState{Version: "v1.36.0", Message: "why"}
	for name, c := range map[string]struct {
		cluster KubernetesCluster
		state   *KubernetesControlPlaneState
		want    string
	}{
		"no control plane yet": {KubernetesCluster{Version: "v1.36.0"}, nil, KubernetesCreating},
		"first start":          {KubernetesCluster{Version: "v1.36.0"}, &KubernetesControlPlaneState{Message: "wait"}, KubernetesCreating},
		"up":                   {KubernetesCluster{Version: "v1.36.0"}, &up, KubernetesRunning},
		"newer wanted":         {KubernetesCluster{Version: "v1.37.0"}, &up, KubernetesUpgrading},
		"went down":            {KubernetesCluster{Version: "v1.36.0"}, &down, KubernetesError},
		"deleting":             {KubernetesCluster{Version: "v1.36.0", Deleting: true}, &up, KubernetesDeleting},
	} {
		c.cluster.SetState(c.state)
		if c.cluster.Status != c.want || (c.cluster.Message != "") != (c.want == KubernetesError) {
			t.Errorf("%s: %s %q", name, c.cluster.Status, c.cluster.Message)
		}
	}
}
