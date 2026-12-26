# Kamaji for a dev cluster

Managed Kubernetes needs [Kamaji](https://github.com/clastix/kamaji), which runs the control planes of user
clusters, and cert-manager, which Kamaji needs. Both are installed by hand, and Flux does not manage them: the
data of every user cluster is in Kamaji's etcd, so a merge or a rollback must not touch it.

The API needs no restart when Kamaji is installed later: it looks for the TenantControlPlane CRD each time.

The feature is off until the API has `FJORD_KUBERNETES_VERSIONS`, such as `v1.37.0,v1.36.0`; changing it needs a
restart. This Kamaji runs versions up to v1.37. `FJORD_KUBERNETES_MAX_CLUSTERS` (default 5) is for all projects
together.

The first worker of any cluster downloads `FJORD_KUBERNETES_WORKER_IMAGE` (the Ubuntu 24.04 cloud image, about 580 MiB)
into a volume in `fjord-vms`; the disks of all workers are copies of it. Another URL gets another volume, and the
old one can be deleted by hand.

```bash
helm repo add jetstack https://charts.jetstack.io
helm repo add clastix https://clastix.github.io/charts
helm install cert-manager jetstack/cert-manager --version v1.22.0 \
  -n cert-manager --create-namespace --set crds.enabled=true --wait
helm install kamaji clastix/kamaji --version 0.0.0-26.12.4 \
  -n kamaji-system --create-namespace -f values.yaml --wait
kubectl get datastore default   # READY must be true
```

Set `kamaji-etcd.persistentVolumeClaim.storageClassName` in `values.yaml` to a class of the cluster.

These are the versions installed on the kvirt cluster (`helm get values` on 2026-12-26 gave `values.yaml` except
`quotaBackendBytes`, which was added later and is not applied there yet):

| Image | Digest |
|---|---|
| `quay.io/jetstack/cert-manager-controller:v1.22.0` | `sha256:cf1702d844d598bb53e8a4dd4effe4f841b3794859283f82fb8f450dd0e46802` |
| `quay.io/jetstack/cert-manager-cainjector:v1.22.0` | `sha256:bdadc8b553f396f148ad62586b573f8faf47a1e4fc4891114374e1ac387aa7ca` |
| `quay.io/jetstack/cert-manager-webhook:v1.22.0` | `sha256:22153db422d5069ee492b77d62891e4b8b9ab9dd11f18eaee0ff24d4af89ee5b` |
| `docker.io/clastix/kamaji:26.12.4-edge` | `sha256:c9dca98417c0c780d37df03d0e904712241bb621c04945f03a4dc62589ee7063` |
| `quay.io/coreos/etcd:v3.6.12` | `sha256:702d7b4881c6da8e66ae010cb9fb11b20076d4842da63fa2259425e5a351f5b6` |

Before opening it to users:

- Kamaji's free releases are `edge` ones, meant for testing and evaluation.
- There is no backup of etcd yet.
- All clusters share one etcd. One that fills it up stops writes for all of them, and nothing limits a single
  cluster yet.
- `helm uninstall kamaji` deletes etcd's volume with these values, and with it every user cluster.
