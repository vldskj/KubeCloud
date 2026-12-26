package kubevirt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// kubernetesWorkerScript turns a plain Ubuntu into a worker and joins it, at the first boot. It takes the version
// without the v, such as 1.36.0. Flannel needs br_netfilter, as pods are on a bridge.
const kubernetesWorkerScript = `#!/bin/bash
set -euo pipefail
version=$1
minor=${version%.*}
export DEBIAN_FRONTEND=noninteractive
retry() {
  for i in $(seq 1 20); do
    "$@" && return 0
    sleep 15
  done
  echo "fjord-worker: gave up: $1" >&2
  return 1
}
swapoff -a
modprobe br_netfilter
sysctl --system >/dev/null
get_key() {
  curl -fsSL --max-time 30 "https://pkgs.k8s.io/core:/stable:/v$minor/deb/Release.key" -o /run/kubernetes.key
}
install -d -m 755 /etc/apt/keyrings
retry get_key
gpg --batch --yes --dearmor -o /etc/apt/keyrings/kubernetes.gpg /run/kubernetes.key
echo "deb [signed-by=/etc/apt/keyrings/kubernetes.gpg] https://pkgs.k8s.io/core:/stable:/v$minor/deb/ /" > /etc/apt/sources.list.d/kubernetes.list
retry apt-get -q update
retry apt-get -q install -y --no-install-recommends containerd conntrack "kubelet=$version-*" "kubeadm=$version-*"
apt-mark hold containerd kubelet kubeadm
install -d /etc/containerd
containerd config default | sed 's/SystemdCgroup = false/SystemdCgroup = true/' > /etc/containerd/config.toml
grep -q 'SystemdCgroup = true' /etc/containerd/config.toml
systemctl enable containerd kubelet
systemctl restart containerd
join() {
  kubeadm join --config /etc/fjord/join.yaml && return 0
  kubeadm reset --force >/dev/null 2>&1
  return 1
}
retry join
rm -f /etc/fjord/join.yaml
echo "fjord-worker: joined"
`

var (
	kubernetesNodeName   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	kubernetesFullNumber = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	kubernetesJoinToken  = regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}$`)
	kubernetesCAHash     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// KubernetesWorkerJoin is what a new worker needs to join its cluster.
type KubernetesWorkerJoin struct {
	// NodeName is also the host name.
	NodeName string
	Version  string // with the v, such as v1.36.0
	// PrivateIP is the address of the API in the VPC.
	PrivateIP string
	// Token is a secret: whoever has it can join the cluster until it expires.
	Token  string
	CAHash string
}

// buildKubernetesWorkerUserData builds a worker's cloud-init. It holds the token, so it belongs in a Secret and not
// in a log. Nobody can log in to a worker: there is no password and no key.
func buildKubernetesWorkerUserData(j KubernetesWorkerJoin) (string, error) {
	addr, err := netip.ParseAddr(j.PrivateIP)
	switch {
	case !kubernetesNodeName.MatchString(j.NodeName):
		return "", fmt.Errorf("invalid worker name %q", j.NodeName)
	case !kubernetesFullNumber.MatchString(j.Version):
		return "", fmt.Errorf("invalid kubernetes version %q", j.Version)
	case err != nil || !addr.Is4():
		return "", fmt.Errorf("invalid api address %q", j.PrivateIP)
	case !kubernetesJoinToken.MatchString(j.Token):
		return "", errors.New("invalid join token") // not which: it is a secret
	case !kubernetesCAHash.MatchString(j.CAHash):
		return "", fmt.Errorf("invalid ca hash %q", j.CAHash)
	}
	join := fmt.Sprintf(`apiVersion: kubeadm.k8s.io/v1beta4
kind: JoinConfiguration
discovery:
  bootstrapToken:
    apiServerEndpoint: "%s:%d"
    token: "%s"
    caCertHashes: ["%s"]
nodeRegistration:
  name: "%s"
  criSocket: unix:///run/containerd/containerd.sock
`, j.PrivateIP, kubernetesAPIPort, j.Token, j.CAHash, j.NodeName)
	file := func(path, mode, content string) map[string]any {
		return map[string]any{"path": path, "permissions": mode, "owner": "root:root", "content": content}
	}
	// JSON is YAML too, and needs no care with quotes and indents.
	config, err := json.MarshalIndent(map[string]any{
		"hostname":          j.NodeName,
		"preserve_hostname": false,
		"ssh_pwauth":        false,
		"disable_root":      true,
		"write_files": []any{
			file("/etc/modules-load.d/fjord.conf", "0644", "br_netfilter\n"),
			file("/etc/sysctl.d/90-fjord.conf", "0644", "net.ipv4.ip_forward = 1\nnet.bridge.bridge-nf-call-iptables = 1\n"),
			file("/etc/fjord/join.yaml", "0600", join),
			file("/usr/local/sbin/fjord-worker", "0700", kubernetesWorkerScript),
		},
		"runcmd": []any{[]any{"/usr/local/sbin/fjord-worker", strings.TrimPrefix(j.Version, "v")}},
	}, "", "  ")
	if err != nil {
		return "", errors.New("the worker's cloud-init cannot be written")
	}
	return "#cloud-config\n" + string(config) + "\n", nil
}

// KubernetesWorker is a VM that runs a cluster's pods. The console's list of VMs does not have it.
type KubernetesWorker struct {
	ID        string
	ClusterID string
	ProjectID string
	Size      domain.MachineSize
	Subnet    domain.Subnet
	// VPCDNS is set when the VPC has a DNS server for the VM to ask.
	VPCDNS bool
}

func kubernetesWorkerLabels(w KubernetesWorker) map[string]any {
	return map[string]any{
		"app.kubernetes.io/managed-by": "fjord",
		"app.kubernetes.io/component":  "kubernetes-worker",
		"fjord-cloud.io/project":       w.ProjectID,
		kubernetesClusterIDLabel:       w.ClusterID,
		"fjord-cloud.io/worker-id":     w.ID,
	}
}

// buildKubernetesWorker builds a worker like any other VM, with labels of its own: those of a VM would show it to
// the code that looks after users' VMs. It has no security group, as rules a user changes could cut off its pods.
func buildKubernetesWorker(namespace, storageClass, imageVolume string, w KubernetesWorker, userData string) Resources {
	built := BuildResources(namespace, storageClass, domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: w.ID, ProjectID: w.ProjectID, CPU: w.Size.CPU, MemoryBytes: w.Size.MemoryBytes, RootDiskBytes: w.Size.RootDiskBytes},
		Image:          domain.Image{CacheStatus: domain.ImageCacheReady, CacheVolume: imageVolume},
		Subnet:         &w.Subnet,
		VPCDNS:         w.VPCDNS,
		CloudInit:      &domain.CloudInitConfig{},
	})
	for _, object := range []map[string]any{built.DataVolume, built.VirtualMachine, built.FirstBoot,
		built.VirtualMachine["spec"].(map[string]any)["template"].(map[string]any)} {
		object["metadata"].(map[string]any)["labels"] = kubernetesWorkerLabels(w)
	}
	built.FirstBoot["stringData"] = map[string]any{"userdata": userData}
	return built
}

var kubernetesWorkerVMs = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}

// KubernetesWorkers runs the workers' VMs.
type KubernetesWorkers struct {
	provisioner *Provisioner
	reader      *StatusReader
	imageURL    string
}

func NewKubernetesWorkers(provisioner *Provisioner, reader *StatusReader, imageURL string) *KubernetesWorkers {
	return &KubernetesWorkers{provisioner: provisioner, reader: reader, imageURL: imageURL}
}

// imageVolume is named after the URL, so another image gets another volume.
func (k *KubernetesWorkers) imageVolume() string {
	hash := sha256.Sum256([]byte(k.imageURL))
	return "fjord-kubernetes-worker-" + hex.EncodeToString(hash[:5])
}

// workerImageTimeout is how long the download may take before it is reported. It goes on after that.
const workerImageTimeout = 20 * time.Minute

// ImageReady downloads the workers' image into the cluster the first time it is asked, and says whether it is there.
func (k *KubernetesWorkers) ImageReady(ctx context.Context) (bool, error) {
	name := k.imageVolume()
	dv, err := k.reader.get(ctx, dataVolumeGVR, name)
	if err == nil {
		if statusField(dv, "phase") == "Succeeded" {
			return true, nil
		}
		if time.Since(dv.GetCreationTimestamp().Time) > workerImageTimeout {
			return false, fmt.Errorf("the worker image %s is still not downloaded: %s", name, statusField(dv, "phase"))
		}
		return false, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("read worker image: %w", err)
	}
	// CDI may remove a finished DataVolume and keep its volume.
	pvc, err := k.reader.get(ctx, pvcGVR, name)
	if err == nil {
		return statusField(pvc, "phase") == "Bound", nil
	}
	if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("read worker image: %w", err)
	}
	size := int64(domain.MinKubernetesWorkerDiskBytes)
	volume := BuildImageCacheDataVolume(k.provisioner.namespace, k.provisioner.storageClassName, k.provisioner.diskAccessMode, domain.Image{SourceURL: k.imageURL, MinRootDiskBytes: &size})
	// Not an image cache: that code removes the ones no image owns.
	volume["metadata"] = map[string]any{
		"name":        name,
		"namespace":   k.provisioner.namespace,
		"labels":      map[string]any{"app.kubernetes.io/managed-by": "fjord", "app.kubernetes.io/component": "kubernetes-worker-image"},
		"annotations": map[string]any{bindImmediateAnnotation: "true"},
	}
	volume["spec"].(map[string]any)["source"] = map[string]any{"http": map[string]any{"url": k.imageURL}}
	if err := k.provisioner.applier.Apply(ctx, volume); err != nil {
		return false, fmt.Errorf("download worker image: %w", err)
	}
	return false, nil
}

// Create makes a worker's VM, which joins its cluster at its first boot. ImageReady must have said yes.
func (k *KubernetesWorkers) Create(ctx context.Context, w KubernetesWorker, join KubernetesWorkerJoin) error {
	userData, err := buildKubernetesWorkerUserData(join)
	if err != nil {
		return err
	}
	r := buildKubernetesWorker(k.provisioner.namespace, k.provisioner.storageClassName, k.imageVolume(), w, userData)
	if err := k.provisioner.create(ctx, r, true, w.VPCDNS); err != nil {
		return err
	}
	return k.provisioner.applier.Patch(ctx, map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachine",
		"metadata":   map[string]any{"name": w.ID, "namespace": k.provisioner.namespace, "annotations": map[string]any{workerMadeAnnotation: "true"}},
	})
}

// workerMadeAnnotation is put on a worker's VM once everything it needs is there. Its Secret is made after it and
// cannot be read, so without this a VM that waits for one in vain would look like one that starts.
const workerMadeAnnotation = "fjord-cloud.io/worker-made"

// Exists says whether a worker's VM and its disk are there, and whether the making of the VM was finished.
func (k *KubernetesWorkers) Exists(ctx context.Context, id string) (vm, disk, finished bool, err error) {
	object, err := k.reader.get(ctx, kubernetesWorkerVMs, id)
	switch {
	case err == nil:
		vm, finished = true, object.GetAnnotations()[workerMadeAnnotation] != ""
	case !apierrors.IsNotFound(err):
		return false, false, false, fmt.Errorf("read worker %s: %w", id, err)
	}
	_, err = k.reader.get(ctx, dataVolumeGVR, RootDiskName(id, 0))
	if err != nil && !apierrors.IsNotFound(err) {
		return false, false, false, fmt.Errorf("read the disk of worker %s: %w", id, err)
	}
	return vm, err == nil, finished, nil
}

// Delete asks for a worker's VM and disk to go. Exists says when they have.
func (k *KubernetesWorkers) Delete(ctx context.Context, id string) error {
	return k.provisioner.DeleteVirtualMachine(ctx, domain.VirtualMachine{ID: id})
}
