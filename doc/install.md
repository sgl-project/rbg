# Installation

Installing RBG to a Kubernetes Cluster  

## Prerequisites

- A Kubernetes cluster with version >= 1.28 is Required, or it will behave unexpected.
- Kubernetes cluster has at least 1 node with 1+ CPUs and 1G of memory available for the RoleBasedGroup controller manager Deployment to run on.
- The kubectl command-line tool has communication with your cluster.  Learn how to [install the Kubernetes tools](https://kubernetes.io/docs/tasks/tools/).

## Install a released version

### Install by kubectl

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

#### Webhook Certificate Secret

The install creates an empty `rbgs-webhook-cert` Secret in the release namespace. The
controller fills it with a self-signed certificate on startup, and renews it in place when it
expires, which is also checked at startup. Its Role grants `get` and `update` on that one
Secret, so the controller cannot create a Secret under any other name, and an upgrade leaves
the certificate data alone.

Because the controller no longer holds `create`, a `rbgs-webhook-cert` deleted by hand is not
recreated by the controller, and nothing watches the Secret: the fill happens at controller
startup, so a running controller will not notice a recreated Secret. To recover, run
`helm upgrade` again for the same release, or recreate the empty Secret and restart the
controller so it fills it:

```bash
kubectl create secret generic rbgs-webhook-cert -n rbgs-system
kubectl rollout restart deployment/rbgs-controller-manager -n rbgs-system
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
kubectl apply --server-side -f config/crd/bases/
```

1. Install Controller via Helm with CRD Upgrader disabled:

```bash
helm upgrade --install rbgs deploy/helm/rbgs \
    --create-namespace \
    --namespace rbgs-system \
    --set crdUpgrade.enabled=false \
    --wait
```

#### Webhook Certificate Secret (kubectl install)

The kubectl install creates the same empty `rbgs-webhook-cert` Secret, and the controller's
Role grants `get` and `update` on it only. A deleted Secret is recovered the same way as the
Helm path above: recreate it, or re-apply the manifests.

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
