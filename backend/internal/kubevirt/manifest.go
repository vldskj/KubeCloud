package kubevirt

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type Resources struct {
	DataVolume     map[string]any
	VirtualMachine map[string]any
	// FirstBoot is the Secret with what cloud-init sets up in the VM, its password included; nil without any.
	FirstBoot map[string]any
}

func BuildResources(namespace string, storageClassName string, plan domain.VirtualMachineProvisioningPlan) Resources {
	vmName := plan.VirtualMachine.ID
	dataVolumeName := RootDiskName(vmName, plan.VirtualMachine.RootDiskGeneration)

	dataVolume := map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1",
		"kind":       "DataVolume",
		"metadata": map[string]any{
			"name":      dataVolumeName,
			"namespace": namespace,
			"labels":    labels(plan),
		},
		"spec": map[string]any{
			"source": rootDiskSource(namespace, plan.Image),
			"pvc": map[string]any{
				"accessModes": []any{"ReadWriteOnce"},
				"resources": map[string]any{
					"requests": map[string]any{
						"storage": formatBytes(plan.VirtualMachine.RootDiskBytes),
					},
				},
				"storageClassName": storageClassName,
			},
		},
	}

	vm := map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachine",
		"metadata": map[string]any{
			"name":      vmName,
			"namespace": namespace,
			"labels":    labels(plan),
		},
		"spec": map[string]any{
			"runStrategy": "Always",
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": labels(plan),
				},
				"spec": map[string]any{
					"domain": map[string]any{
						"cpu": map[string]any{
							"cores": int64(plan.VirtualMachine.CPU),
						},
						"devices": map[string]any{
							"disks": []any{
								map[string]any{
									"name": "rootdisk",
									"disk": map[string]any{"bus": "virtio"},
								},
							},
						},
						"resources": map[string]any{
							"requests": map[string]any{
								"memory": formatBytes(plan.VirtualMachine.MemoryBytes),
							},
						},
					},
					"volumes": []any{
						map[string]any{
							"name":       "rootdisk",
							"dataVolume": map[string]any{"name": dataVolumeName},
						},
					},
				},
			},
		},
	}

	if plan.Subnet != nil {
		applyMultusNetwork(vm, namespace, *plan.Subnet)
		annotations := map[string]any{}
		if len(plan.SecurityGroups) > 0 {
			maps.Copy(annotations, securityGroupAnnotations(namespace, *plan.Subnet, plan.SecurityGroups)["annotations"].(map[string]any))
		}
		if plan.PrivateIP != "" {
			maps.Copy(annotations, chosenIPAnnotations(namespace, *plan.Subnet, plan.PrivateIP))
		}
		if len(annotations) > 0 {
			vm["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["annotations"] = annotations
		}
	}
	var firstBoot map[string]any
	if plan.CloudInit != nil {
		firstBoot = map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]any{
				// A deleted VM's Secret goes a moment later than the VM, so one of the same name needs another.
				"name":      vmName + "-first-boot-" + strings.ToLower(rand.Text()[:8]),
				"namespace": namespace,
				"labels":    labels(plan),
			},
			"immutable":  true,
			"stringData": map[string]any{"userdata": buildCloudInitUserData(*plan.CloudInit)},
		}
		applyCloudInit(vm, firstBoot)
	}
	for _, v := range plan.Volumes {
		AttachVolumeToSpec(vm, v)
	}

	return Resources{
		DataVolume:     dataVolume,
		VirtualMachine: vm,
		FirstBoot:      firstBoot,
	}
}

// applyCloudInit gives the VM a disk with the user data of a Secret. In the VM itself everybody who may read VMs
// would see the password.
func applyCloudInit(vm map[string]any, firstBoot map[string]any) {
	templateSpec := vm["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	devices := templateSpec["domain"].(map[string]any)["devices"].(map[string]any)
	disks := devices["disks"].([]any)
	devices["disks"] = append(disks, map[string]any{
		"name": "cloudinitdisk",
		"disk": map[string]any{"bus": "virtio"},
	})
	volumes := templateSpec["volumes"].([]any)
	templateSpec["volumes"] = append(volumes, map[string]any{
		"name": "cloudinitdisk",
		"cloudInitNoCloud": map[string]any{
			"secretRef": map[string]any{"name": firstBoot["metadata"].(map[string]any)["name"]},
		},
	})
}

func buildCloudInitUserData(cloudInit domain.CloudInitConfig) string {
	username := sanitizeCloudInitLine(cloudInit.Username)
	if username == "" {
		username = "cirros"
	}
	password := sanitizeCloudInitLine(cloudInit.Password)
	sshPublicKey := sanitizeCloudInitLine(cloudInit.SSHPublicKey)
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	b.WriteString("users:\n")
	b.WriteString("  - default\n")
	if username != "cirros" {
		fmt.Fprintf(&b, "  - name: %s\n", username)
		b.WriteString("    sudo: ALL=(ALL) NOPASSWD:ALL\n")
		b.WriteString("    shell: /bin/sh\n")
		if password != "" {
			b.WriteString("    lock_passwd: false\n")
		}
		if sshPublicKey != "" {
			b.WriteString("    ssh_authorized_keys:\n")
			fmt.Fprintf(&b, "      - %s\n", sshPublicKey)
		}
	}
	fmt.Fprintf(&b, "ssh_pwauth: %t\n", password != "")
	if password != "" {
		b.WriteString("chpasswd:\n")
		b.WriteString("  expire: false\n")
		b.WriteString("  list: |\n")
		fmt.Fprintf(&b, "    %s:%s\n", username, password)
	}
	if username != "cirros" {
		// useradd falls back to /bin/sh, which is dash on Ubuntu and Debian: no line editing, so the console's
		// arrow keys print escape codes. Use bash where the image has it. The name reaches the script only as $1
		// (cloud-init quotes each list element); JSON strings are valid YAML flow scalars.
		args := []string{"sh", "-c", `if [ -x /bin/bash ]; then usermod -s /bin/bash -- "$1"; fi`, "sh", username}
		quoted := make([]string, len(args))
		for i, arg := range args {
			q, _ := json.Marshal(arg)
			quoted[i] = string(q)
		}
		b.WriteString("runcmd:\n")
		fmt.Fprintf(&b, "  - [%s]\n", strings.Join(quoted, ", "))
	}
	return b.String()
}

func sanitizeCloudInitLine(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "\r", "")
	value = strings.ReplaceAll(value, "\n", "")
	return value
}

func applyMultusNetwork(vm map[string]any, namespace string, subnet domain.Subnet) {
	templateSpec := vm["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	// default: the subnet replaces the cluster pod network as the launcher pod's eth0. KubeVirt's DHCP only
	// hands the guest a gateway for the default network; as a secondary network the VM would get no route
	// out of its own subnet.
	templateSpec["networks"] = []any{
		map[string]any{
			"name": "net1",
			"multus": map[string]any{
				"networkName": namespace + "/" + subnet.NADName,
				"default":     true,
			},
		},
	}
	devices := templateSpec["domain"].(map[string]any)["devices"].(map[string]any)
	devices["interfaces"] = []any{
		map[string]any{
			"name":   "net1",
			"bridge": map[string]any{},
		},
	}
}

// applyDNSServers replaces the launcher pod's resolv.conf, which KubeVirt passes to the guest over DHCP.
// Names without a dot are also looked up in the search domains.
func applyDNSServers(vm map[string]any, servers []string, search ...string) {
	templateSpec := vm["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	nameservers := make([]any, 0, len(servers))
	for _, server := range servers {
		nameservers = append(nameservers, server)
	}
	templateSpec["dnsPolicy"] = "None"
	config := map[string]any{"nameservers": nameservers}
	if len(search) > 0 {
		domains := make([]any, 0, len(search))
		for _, d := range search {
			domains = append(domains, d)
		}
		config["searches"] = domains
	}
	templateSpec["dnsConfig"] = config
}

// rootDiskSource clones the image's cache when it is ready and downloads the image URL otherwise.
func rootDiskSource(namespace string, image domain.Image) map[string]any {
	if image.CacheStatus == domain.ImageCacheReady && image.CacheVolume != "" {
		return map[string]any{"pvc": map[string]any{"namespace": namespace, "name": image.CacheVolume}}
	}
	return map[string]any{"http": map[string]any{"url": image.SourceURL}}
}

func BuildDeleteResources(namespace string, vm domain.VirtualMachine) Resources {
	return Resources{
		VirtualMachine: map[string]any{
			"apiVersion": "kubevirt.io/v1",
			"kind":       "VirtualMachine",
			"metadata": map[string]any{
				"name":      vm.ID,
				"namespace": namespace,
			},
		},
		DataVolume: map[string]any{
			"apiVersion": "cdi.kubevirt.io/v1beta1",
			"kind":       "DataVolume",
			"metadata": map[string]any{
				"name":      RootDiskName(vm.ID, vm.RootDiskGeneration),
				"namespace": namespace,
			},
		},
	}
}

func labels(plan domain.VirtualMachineProvisioningPlan) map[string]any {
	return map[string]any{
		"app.kubernetes.io/name":       "fjord",
		"app.kubernetes.io/managed-by": "fjord",
		"fjord-cloud.io/project":       plan.VirtualMachine.ProjectID,
		"fjord-cloud.io/vm-id":         plan.VirtualMachine.ID,
	}
}

// formatBytes writes a size as a Kubernetes quantity, never smaller than the size: whole GiB as Gi, anything
// else rounded up to the next MiB. A VM must get at least the memory and disk it was created with, and a disk
// cloned from an image cache cannot be smaller than the cache.
func formatBytes(bytes int64) string {
	const mib, gib = int64(1) << 20, int64(1) << 30
	if bytes > 0 && bytes%gib == 0 {
		return fmt.Sprintf("%dGi", bytes/gib)
	}
	n := (bytes + mib - 1) / mib
	if n < 1 {
		n = 1
	}
	return fmt.Sprintf("%dMi", n)
}
