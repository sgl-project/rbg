# Installation

Installing RBG to a Kubernetes Cluster  

## Prerequisites

- A Kubernetes cluster with version >= 1.28 is Required, or it will behave unexpected.
- Kubernetes cluster has at least 1 node with 1+ CPUs and 1G of memory available for the RoleBasedGroup controller manager Deployment to run on.
- The kubectl command-line tool has communication with your cluster.  Learn how to [install the Kubernetes tools](https://kubernetes.io/docs/tasks/tools/).

## Install a released version

### Install by kubectl

This one-file path is for a fresh cluster. For an existing v0.9 cluster,
complete the migration guide first; the controller only reconciles the
v0.10 API surface.

If you manage CRDs manually or disabled the CRD Upgrader, also delete the
v1alpha1-only CRDs once they contain no objects:

```bash
kubectl delete --ignore-not-found crd instances.workloads.x-k8s.io instancesets.workloads.x-k8s.io
```

```bash
kubectl apply --server-side -f ./deploy/kubectl/manifests.yaml
```

To wait for RoleBasedGroup controller to be fully available, run:

```bash
kubectl wait deploy/rbgs-controller-manager -n rbgs-system --for=condition=available --timeout=5m
```

The manifests include a PodDisruptionBudget for the controller (`maxUnavailable: 1`). On a single-node cluster, a drain therefore evicts one of the two controller pods and then waits, because its replacement cannot schedule on the cordoned node. To take that node down, delete the budget first with `kubectl -n rbgs-system delete pdb rbgs-controller-manager` (applying the manifests again recreates it), or delete the controller pod left on that node and run the drain again: `kubectl -n rbgs-system delete pod -l control-plane=rbgs-controller --field-selector spec.nodeName=<node>`.

### Install by Helm

The Helm chart includes a CRD Upgrader Job that automatically installs/upgrades CRDs during installation and upgrade. This is enabled by default.

```bash
helm upgrade --install rbgs deploy/helm/rbgs \
    --create-namespace \
    --namespace rbgs-system \
    --wait
```

Or use the Makefile shortcut:

```bash
make helm-deploy
```

#### CRD Upgrader Configuration

| Parameter | Description | Default |
|-----------|-------------|------|
| `crdUpgrade.enabled` | Enable CRD Upgrader Job | `true` |
| `crdUpgrade.image.repository` | CRD Upgrader image repository | `rolebasedgroup/rbgs-upgrade-crd` |
| `crdUpgrade.image.tag` | CRD Upgrader image tag | Same as `controller.image.tag` |
| `crdUpgrade.ttlSecondsAfterFinished` | Job TTL after completion | `259200` (3 days) |
| `crdUpgrade.tolerations` | Pod tolerations | `[{operator: Exists}]` |
| `crdUpgrade.nodeSelector` | Pod node selector | `{}` |

#### Manual CRD Installation (Alternative)

If you prefer to manage CRDs manually:

1. Install CRDs:

```bash
for crd in config/crd/bases/*.yaml; do
  case "$(basename "$crd")" in
    workloads.x-k8s.io_instances.yaml|workloads.x-k8s.io_instancesets.yaml) continue ;;
  esac
  kubectl apply --server-side -f "$crd"
done
```

1. Install Controller via Helm with CRD Upgrader disabled:

```bash
helm upgrade --install rbgs deploy/helm/rbgs \
    --create-namespace \
    --namespace rbgs-system \
    --set crdUpgrade.enabled=false \
    --wait
```

### Uninstall

To uninstall RoleBasedGroup installed via kubectl:

```bash
kubectl delete -f ./deploy/kubectl/manifests.yaml
```

To uninstall RoleBasedGroup installed via Helm:

```bash
# Uninstall controller (CRDs are preserved)
helm uninstall rbgs --namespace rbgs-system

# Optional: Delete CRDs (WARNING: this will delete all RoleBasedGroup/InstanceSet resources)
kubectl delete -f config/crd/bases/
```

Or use the Makefile shortcuts:

```bash
make helm-undeploy    # Uninstall controller only
make uninstall-crds   # Delete CRDs (use with caution)
```
