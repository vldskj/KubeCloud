package kubevirt

import (
	"context"
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ProjectLeftovers names what a project has in the cluster, as "kind name". What is being deleted already, or goes
// with its owner, is left out. So are security groups, which the API sweeps when it starts. kubernetesNamespace has
// the control planes of Kubernetes clusters.
func (r *StatusReader) ProjectLeftovers(ctx context.Context, kubernetesNamespace, projectID string) ([]string, error) {
	if r == nil || r.client == nil {
		return nil, errors.New("there is no cluster client")
	}
	var found []string
	for _, kind := range []struct {
		name      string
		gvr       schema.GroupVersionResource
		namespace string
	}{
		{"VirtualMachine", schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}, r.namespace},
		{"DataVolume", dataVolumeGVR, r.namespace},
		{"PersistentVolumeClaim", pvcGVR, r.namespace},
		{"VolumeSnapshot", volumeSnapshotGVR, r.namespace},
		{"Deployment", deployments, r.namespace},
		{"TenantControlPlane", tenantControlPlanes, kubernetesNamespace},
		{"Vpc", ovnVPCs, ""},
		{"Subnet", ovnSubnets, ""},
	} {
		list, err := r.client.Resource(kind.gvr).Namespace(kind.namespace).List(ctx, metav1.ListOptions{LabelSelector: "fjord-cloud.io/project=" + projectID})
		if apierrors.IsNotFound(err) {
			continue // the cluster does not have this kind, as without kube-ovn, snapshots or Kamaji
		}
		if err != nil {
			return nil, err
		}
		for _, item := range list.Items {
			if item.GetDeletionTimestamp() == nil && len(item.GetOwnerReferences()) == 0 {
				found = append(found, kind.name+" "+item.GetName())
			}
		}
	}
	return found, nil
}
