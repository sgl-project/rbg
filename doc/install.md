# Installation

Installing RBG to a Kubernetes Cluster  

## Prerequisites

- A Kubernetes cluster with version >= 1.28 is Required, or it will behave unexpected.
- Kubernetes cluster has at least 1 node with 1+ CPUs and 1G of memory available for the RoleBasedGroup controller manager Deployment to run on.
- The kubectl command-line tool has communication with your cluster.  Learn how to [install the Kubernetes tools](https://kubernetes.io/docs/tasks/tools/).

## Shared headless Service upgrade

Upgrade the RoleInstanceSet CRD before the controller. The default Helm CRD Upgrader runs first.
If you manage CRDs manually, [install the new CRDs](#manual-crd-installation-alternative) before
starting the new controller. Writes to an old schema can fail with an unknown `spec.sharedHeadlessService` field.

`s-<group>-<role>` is now the only default for RoleBasedGroup-managed shared Services.
Before upgrading, check `spec.sharedHeadlessService.name`, component `serviceName` values,
Pod subdomains and clients for unprefixed names, even if the Service is missing. Explicit
custom component overrides are unaffected.

If a role uses the old default, plan a maintenance window to recreate the workload and update
clients. Without a saved binding, reconciliation changes the component template and can roll
Pods while discovery already advertises the new suffix. If a set has an unprefixed immutable
binding, discovery still advertises the new suffix, but the API server rejects the set update.
The controller does not delete the old Service as part of the name change.

For roles already using the prefixed name, RoleBasedGroup writes [`spec.sharedHeadlessService`](features/patterns.md#shared-headless-service)
when it next reconciles each role. With an unchanged role, this increases the RoleInstanceSet
generation once and preserves the Service name, instance template and revision. A dependency
can delay this first write. Until then, the new controller leaves the existing Service untouched
and cannot recreate it if deleted. Once the field is present, Service repair continues even
when a dependency blocks a later role update.

For a canary, compare the Service UID and selector, Pod UIDs and revision labels before and after
the upgrade. Check that the set has the new field and that `status.observedGeneration` has caught
up with `metadata.generation`.

## Upgrade note for existing RecreatePod users

Upgrade CRDs before the controller. Installing both alone does not trigger a rollout. During a
same-topology rollout without legacy `spec.lifecycle`, an instance updated in
place keeps its UID when the port configuration and role type are unchanged.
An image change rebuilds its member Pods. Changing only restart limits or
readiness gates leaves those Pods running. With stateless `maxSurge > 0`,
scale-in can remove an original instance and its Pods even for a policy-only
revision. Restart budgets follow revision changes. Check any automation that
relies on instance deletion or a fresh restart budget before upgrading.

For a canary, record the instance and Pod UIDs and restart counts before the
upgrade. Verify that the upgrade leaves the revision unchanged, then roll out
a new image and compare the UIDs after readiness recovers. Use zero surge for
a stateless canary so scale-in cannot remove original instances. See the
[rollout exceptions and state lifetimes](features/update-strategy.md#recreatepod-strategy).

## Install a released version

### Install by kubectl

This one-file path is for a fresh cluster. For an existing v0.9 cluster,
complete [the migration guide](migration-v1alpha1-to-v1alpha2.md) first; the controller only reconciles the
v0.10 API surface.

The v1alpha1-only CRDs outlive every install path: the CRD Upgrader only
creates or replaces CRDs and never deletes them. After the migration guide
confirms that `instances` and `instancesets` hold no objects, delete the two
CRDs yourself:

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

Starting with v0.10.0, newly created controller Pods no longer sleep before shutdown. When
these Pods terminate, the API server may briefly reject writes while webhook routing updates
propagate. Retry affected requests. To restore the 5-second `preStop` sleep and 35-second
grace period with a Kustomize patch, see the [upgrade guide](../deploy/helm/rbgs/README.md#upgrading).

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

### Uninstall

To uninstall RoleBasedGroup installed via kubectl:

```bash
kubectl delete -f ./deploy/kubectl/manifests.yaml
```

To uninstall RoleBasedGroup installed via Helm:

```bash
# Uninstall controller (CRDs are preserved)
helm uninstall rbgs --namespace rbgs-system

# Optional: Delete the shipped CRDs (WARNING: this deletes all resources of every
# shipped RBG kind, including RoleBasedGroup and RoleInstanceSet)
kubectl delete -f config/crd/bases/

# The two v1alpha1-only CRDs left by pre-v0.10 installs are not in config/crd/bases.
# After confirming they hold no objects, remove them manually (see the migration guide):
kubectl delete --ignore-not-found crd instances.workloads.x-k8s.io instancesets.workloads.x-k8s.io
```

Or use the Makefile shortcuts:

```bash
make helm-undeploy    # Uninstall controller only
make uninstall-crds   # Delete CRDs (use with caution)
```
