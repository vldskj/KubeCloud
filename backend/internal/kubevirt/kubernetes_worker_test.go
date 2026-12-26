package kubevirt

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

func testWorkerJoin() KubernetesWorkerJoin {
	return KubernetesWorkerJoin{NodeName: "prod-w1", Version: "v1.36.0", PrivateIP: "10.20.1.5",
		Token: "abcdef.0123456789abcdef", CAHash: "sha256:" + strings.Repeat("0a", 32)}
}

func TestKubernetesWorkerUserData(t *testing.T) {
	data, err := buildKubernetesWorkerUserData(testWorkerJoin())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(data, "#cloud-config\n") {
		t.Error("cloud-init would not take it")
	}
	var config struct {
		Hostname   string `json:"hostname"`
		WriteFiles []struct{ Path, Permissions, Content string }
		Runcmd     [][]string
	}
	// write_files is matched by its own name.
	var raw map[string]any
	if err := yaml.Unmarshal([]byte(data), &raw); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(strings.Replace(data, `"write_files"`, `"WriteFiles"`, 1)), &config); err != nil {
		t.Fatal(err)
	}
	if config.Hostname != "prod-w1" || len(config.Runcmd) != 1 || strings.Join(config.Runcmd[0], " ") != "/usr/local/sbin/fjord-worker 1.36.0" {
		t.Errorf("%+v", config)
	}
	files := map[string]string{}
	for _, f := range config.WriteFiles {
		files[f.Path] = f.Content
		if strings.Contains(f.Content, "abcdef.") && f.Permissions != "0600" {
			t.Errorf("%s holds the token with mode %s", f.Path, f.Permissions)
		}
	}
	var join struct {
		Discovery struct {
			BootstrapToken struct {
				APIServerEndpoint string   `json:"apiServerEndpoint"`
				Token             string   `json:"token"`
				CACertHashes      []string `json:"caCertHashes"`
			} `json:"bootstrapToken"`
		} `json:"discovery"`
	}
	if err := yaml.UnmarshalStrict([]byte(files["/etc/fjord/join.yaml"]), &map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(files["/etc/fjord/join.yaml"]), &join); err != nil {
		t.Fatal(err)
	}
	if b := join.Discovery.BootstrapToken; b.APIServerEndpoint != "10.20.1.5:6443" || b.Token != "abcdef.0123456789abcdef" || len(b.CACertHashes) != 1 {
		t.Errorf("join %+v", b)
	}
	check := exec.Command("bash", "-n")
	check.Stdin = strings.NewReader(files["/usr/local/sbin/fjord-worker"])
	if out, err := check.CombinedOutput(); err != nil {
		t.Errorf("script: %v %s", err, out)
	}
}

func TestKubernetesWorkerUserDataRefusesOddValues(t *testing.T) {
	for name, change := range map[string]func(j *KubernetesWorkerJoin){
		"name":    func(j *KubernetesWorkerJoin) { j.NodeName = "a\"\nb" },
		"version": func(j *KubernetesWorkerJoin) { j.Version = "v1.36.0; reboot" },
		"address": func(j *KubernetesWorkerJoin) { j.PrivateIP = "example.com" },
		"token":   func(j *KubernetesWorkerJoin) { j.Token = "ABCDEF.hush" },
		"hash":    func(j *KubernetesWorkerJoin) { j.CAHash = "sha256:00" },
	} {
		j := testWorkerJoin()
		change(&j)
		data, err := buildKubernetesWorkerUserData(j)
		if err == nil || data != "" {
			t.Errorf("%s: taken", name)
		} else if strings.Contains(err.Error(), "hush") {
			t.Errorf("the error shows the token: %v", err)
		}
	}
}

func TestKubernetesWorkerIsNotAUsersVM(t *testing.T) {
	w := KubernetesWorker{ID: "k8s-1-w1", ClusterID: "k8s-1", ProjectID: "platform", Size: domain.MachineSize{CPU: 2, MemoryBytes: 2 << 30, RootDiskBytes: 20 << 30},
		Subnet: domain.Subnet{NADName: "net-a"}}
	r := buildKubernetesWorker("fjord-vms", "fast", "image", w, "#cloud-config\nhush")
	if r.FirstBoot["stringData"].(map[string]any)["userdata"] != "#cloud-config\nhush" {
		t.Errorf("secret %v", r.FirstBoot["metadata"])
	}
	for what, object := range map[string]map[string]any{"disk": r.DataVolume, "vm": r.VirtualMachine} {
		data, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		if text := string(data); strings.Contains(text, "hush") || strings.Contains(text, "vm-id") || !strings.Contains(text, `"fjord-cloud.io/worker-id":"k8s-1-w1"`) {
			t.Errorf("%s: %s", what, text)
		}
	}
	name := r.FirstBoot["metadata"].(map[string]any)["name"].(string)
	if data, _ := json.Marshal(r.VirtualMachine); !strings.Contains(string(data), `{"secretRef":{"name":"`+name+`"}}`) {
		t.Errorf("vm does not read the secret: %s", data)
	}
}

func TestKubernetesWorkerImageAndVM(t *testing.T) {
	ctx := context.Background()
	w := KubernetesWorker{ID: "k8s-1-w1", ClusterID: "k8s-1", ProjectID: "platform", VPCDNS: true,
		Size: domain.MachineSize{CPU: 2, MemoryBytes: 2 << 30, RootDiskBytes: 20 << 30}, Subnet: domain.Subnet{NADName: "net-a"}}
	client := fake.NewSimpleDynamicClient(runtime.NewScheme())
	provisioner := NewProvisioner("fjord-vms", "fast", &DynamicApplier{client: client})
	provisioner.SetVPCDNSAddress("198.18.0.53")
	k := NewKubernetesWorkers(provisioner, NewStatusReader("fjord-vms", "fast", client), "https://example.com/a.img")
	if ready, err := k.ImageReady(ctx); err != nil || ready {
		t.Fatalf("at once: %v %v", ready, err)
	}
	if ready, err := k.ImageReady(ctx); err == nil || ready { // the fake client sets no creation time, so it looks old
		t.Errorf("a download that takes too long: %v %v", ready, err)
	}
	image, err := client.Resource(dataVolumeGVR).Namespace("fjord-vms").Get(ctx, k.imageVolume(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if url, _, _ := unstructured.NestedString(image.Object, "spec", "source", "http", "url"); url != "https://example.com/a.img" || image.GetLabels()[imageCacheRoleLabel] != "" {
		t.Errorf("image %v", image.Object)
	}
	_ = unstructured.SetNestedField(image.Object, "Succeeded", "status", "phase")
	if _, err := client.Resource(dataVolumeGVR).Namespace("fjord-vms").Update(ctx, image, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if ready, err := k.ImageReady(ctx); err != nil || !ready {
		t.Errorf("downloaded: %v %v", ready, err)
	}

	if err := k.Create(ctx, w, testWorkerJoin()); err != nil {
		t.Fatal(err)
	}
	vm, err := client.Resource(kubernetesWorkerVMs).Namespace("fjord-vms").Get(ctx, w.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := vm.MarshalJSON(); !strings.Contains(string(data), "198.18.0.53") || strings.Contains(string(data), testWorkerJoin().Token) {
		t.Errorf("vm %s", data)
	}
	disk, err := client.Resource(dataVolumeGVR).Namespace("fjord-vms").Get(ctx, RootDiskName(w.ID, 0), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if source, _, _ := unstructured.NestedString(disk.Object, "spec", "source", "pvc", "name"); source != k.imageVolume() {
		t.Errorf("the disk is a copy of %q", source)
	}
	if vm, disk, finished, err := k.Exists(ctx, w.ID); err != nil || !vm || !disk || !finished {
		t.Errorf("exists %v %v %v %v", vm, disk, finished, err)
	}
	client.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no") })
	half := w
	half.ID = "k8s-1-w2"
	if err := k.Create(ctx, half, testWorkerJoin()); err == nil {
		t.Error("made without a secret")
	}
	if vm, _, finished, err := k.Exists(ctx, half.ID); err != nil || !vm || finished {
		t.Errorf("a vm without its secret: %v %v %v", vm, finished, err)
	}
	if err := k.Delete(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if vm, disk, _, err := k.Exists(ctx, w.ID); err != nil || vm || disk {
		t.Errorf("after deleting: %v %v %v", vm, disk, err)
	}
}
