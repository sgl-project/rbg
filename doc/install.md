# Installation

Installing RBG to a Kubernetes Cluster  

## Prerequisites

- A Kubernetes cluster with version >= 1.28 is Required, or it will behave unexpected.
- Kubernetes cluster has at least 1 node with 1+ CPUs and 1G of memory available for the RoleBasedGroup controller manager Deployment to run on.
- The kubectl command-line tool has communication with your cluster.  Learn how to [install the Kubernetes tools](https://kubernetes.io/docs/tasks/tools/).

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
startup, so a running controller will not notice a recreated Secret. Recreate it one of these
two ways, then restart, because an upgrade that changes nothing else does not roll the
Deployment and would leave the new Secret empty:

```bash
# Path 1: let the chart recreate the empty Secret.
helm upgrade rbgs deploy/helm/rbgs --namespace rbgs-system --reuse-values
kubectl rollout restart deployment/rbgs-controller-manager -n rbgs-system
```

```bash
# Path 2: create the Secret yourself, with the annotation the chart puts on it.
kubectl create secret generic rbgs-webhook-cert -n rbgs-system
kubectl annotate secret rbgs-webhook-cert -n rbgs-system helm.sh/resource-policy=keep
kubectl rollout restart deployment/rbgs-controller-manager -n rbgs-system
```

The Secret the chart creates carries `helm.sh/resource-policy: keep`, so it survives a `helm rollback` or a
downgrade to a chart that did not track it, which would otherwise delete the CA and the serving
certificate. A hand-created Secret only has that annotation if the path above set it: the next
chart-managed upgrade restores the Helm ownership metadata, but the keep annotation is unchanged
between the old and the new manifest, so the merge does not put it back on an object that lacks
it. The same policy means `helm uninstall` leaves the Secret behind: delete it by hand
if the namespace is reused.

During the controller rollout, an old Pod that restarts and regenerates an invalid or expiring
certificate can still overwrite the Secret without carrying its labels and annotations over.
Only the new controller preserves them. The adoption hook can restore Helm ownership, but it
cannot restore `helm.sh/resource-policy: keep`; check that annotation after such a restart.

The chart adopts a Secret an earlier release left untracked through a pre-install,pre-upgrade hook that adds
the Helm ownership metadata. `helm upgrade --no-hooks` and `helm install --no-hooks` skip that
hook. If an untracked Secret already exists, adopt it by hand before upgrading.

Check the Secret's release name, release namespace, and `app.kubernetes.io/managed-by` label
before making any changes. The output shows the three fields in that order, separated by `|`:

```bash
kubectl get secret rbgs-webhook-cert -n rbgs-system \
  -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}{"|"}{.metadata.annotations.meta\.helm\.sh/release-namespace}{"|"}{.metadata.labels.app\.kubernetes\.io/managed-by}{"\n"}'
```

For release `rbgs` in namespace `rbgs-system`:

| Output | What to do |
| ------ | ---------- |
| `\|\|` | The Secret has none of the Helm marks. Run both commands below. |
| `\|\|Helm` | The label is already correct. Run only `kubectl annotate`. |
| `rbgs\|rbgs-system\|` | Both release annotations already match. Run only `kubectl label`. |
| `rbgs\|rbgs-system\|Helm` | All three marks already match. Skip manual adoption. |

For any other output, stop and check ownership before proceeding. A partial or foreign release
annotation, or a different `managed-by` label, is not a reason to overwrite existing metadata.
The commands below deliberately omit `--overwrite`.

```bash
kubectl label secret rbgs-webhook-cert -n rbgs-system app.kubernetes.io/managed-by=Helm
kubectl annotate secret rbgs-webhook-cert -n rbgs-system \
  meta.helm.sh/release-name=rbgs meta.helm.sh/release-namespace=rbgs-system
```

If the hook fails after the container starts, check its log. It includes the reason when the
hook refuses to adopt a Secret:

```bash
kubectl -n rbgs-system logs job/rbgs-webhook-cert-adopt
```

If there is no container log, describe the Job and check its events. If the Job created a Pod,
replace `POD_NAME` with its name to check its events for scheduling or image-pull errors:

```bash
kubectl -n rbgs-system describe job/rbgs-webhook-cert-adopt
kubectl -n rbgs-system get pods -l job-name=rbgs-webhook-cert-adopt
kubectl -n rbgs-system describe pod POD_NAME
```

#### CRD Upgrader Configuration

| Parameter | Description | Default |
|-----------|-------------|------|
| `webhookCertAdoption.enabled` | Enable the pre-install,pre-upgrade hook that adopts a Secret left by an earlier release. It runs from the CRD Upgrader image, so with `crdUpgrade.enabled=false` and no mirror of that image set this to `false` and adopt the Secret by hand as described above | `true` |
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

The adoption hook runs from the CRD Upgrader image even with `crdUpgrade.enabled=false`. If that
image cannot be pulled, add `--set webhookCertAdoption.enabled=false` so the install does not wait
on a Job it cannot run. Disabling the hook is only about the image: a fresh install has no Secret
to adopt, and the chart creates the empty one itself.

Adopt by hand only when an untracked Secret is actually there, which is the case when an earlier
release left `rbgs-webhook-cert` behind. Follow the adoption steps above; there is nothing to adopt
on a fresh install.

#### Webhook Certificate Secret (kubectl install)

The kubectl install creates the same empty `rbgs-webhook-cert` Secret, and the controller's
Role grants `get` and `update` on it only. A deleted Secret is recovered the same way as the
Helm path above: recreate it and restart the controller, or re-apply the manifests and restart
it, since the fill only happens at controller startup.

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
