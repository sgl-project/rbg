# RBGS Helm Chart

Helm chart for the [RoleBasedGroup](https://github.com/sgl-project/rbg) (RBG) controller. It deploys the
`rbgs-controller-manager` Deployment together with its RBAC, webhook configuration, and an optional
CRD upgrade Job into your Kubernetes cluster.

## What Gets Installed

- **Controller manager** (`rbgs-controller-manager` Deployment) reconciling RBG workloads.
- **PodDisruptionBudget** (optional, enabled by default) that limits voluntary evictions, such as
  node drains, to one controller pod at a time.
- **RBAC**: ServiceAccounts, ClusterRole/ClusterRoleBinding, and cert Role/RoleBinding.
- **Webhooks**: validating and mutating webhook configurations and the webhook Service
  (certificates are bootstrapped by the controller itself, no cert-manager required).
- **CRD Upgrader Job** (optional, enabled by default): a `pre-install,pre-upgrade` Helm hook Job
  (with its own ServiceAccount and RBAC) that applies/upgrades the RBG CRDs before the controller starts.
- **Cutoff Check Job** (optional, enabled by default): a read-only `pre-install,pre-upgrade` Helm
  hook Job (with its own ServiceAccount and RBAC, running before the CRD Upgrader) that fails the
  release when the cluster still holds pre-v0.10 state.
- **Chart version marker**: a ConfigMap deployed with the release that records the chart version and
  application version.

## Prerequisites

- Kubernetes >= 1.28
- Helm 3

## Deprecated workload types

`v0.10.0` removes the `v1alpha1` API and the deprecated workload types. Only the
`workloads.x-k8s.io/v1alpha2` API surface is served, and every role must use
`workloads.x-k8s.io/v1alpha2/RoleInstanceSet`. On clusters upgraded from v0.9 or
earlier, the stale v1alpha1-only Instance/InstanceSet CRDs may still serve
`v1alpha1` until they are removed manually (see the migration guide).

The CRD upgrade hook (a Helm `pre-install`/`pre-upgrade` Job, not a Kubernetes
admission webhook) only installs and replaces CRDs. Completing the
[migration guide](../../../doc/migration-v1alpha1-to-v1alpha2.md) before upgrading is
the operator's responsibility; the controller reconciles only the v0.10 API surface.

The cutoff-check hook makes that responsibility enforceable: it runs before the CRD
upgrader and fails the release when a RoleBasedGroup or RoleBasedGroupSet template
role still declares a workload type other than `RoleInstanceSet`, when the removed v1alpha1-only
Instance/InstanceSet CRDs still exist, or when a dual-version CRD still records
`v1alpha1` in `status.storedVersions`. A fresh install has no such state, so the
gate passes. Inspect a failed gate with the Job logs; disable it only if you
accept the no-hook paths described below.

The hook reuses the controller image and requires a `v0.10.0+` build (the
`check cutoff` subcommand). The release process bumps the chart, controller and
CRD-upgrader image tags together; if you pin an older controller tag while
enabling the hook, the Job fails with an unknown-command error.

The controller no longer reads, reconciles, or cleans up Deployment, StatefulSet,
or LeaderWorkerSet backings. The opt-in pod-label-migration hook shares the
controller ServiceAccount, scans and marks only legacy-labeled Pods, and requires no
additional RBAC. `--enable-deprecated-workload-types` is removed: the manager rejects
unknown flags, so update command lines before upgrading.

The former `controller.deprecatedWorkloadTypes` value is no longer declared by
the chart. Helm ignores unknown values, so old values files continue to render.

See the [manual v1alpha1-to-v1alpha2 migration guide](../../../doc/migration-v1alpha1-to-v1alpha2.md) for
role inventory, per-role rollout, InstanceSet cleanup, and storage-version migration.

The CRD Upgrader only creates or replaces CRDs; it never deletes them. After the
migration guide confirms that `instances` and `instancesets` hold no objects,
delete the two v1alpha1-only CRDs yourself:

```bash
kubectl delete --ignore-not-found crd instances.workloads.x-k8s.io instancesets.workloads.x-k8s.io
```

## Installing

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

If you prefer to manage CRDs manually, follow the filtered CRD install in
[doc/install.md](../../../doc/install.md) and disable the CRD Upgrader Job with
`--set crdUpgrade.enabled=false`.

Verify the deployment:

```bash
kubectl -n rbgs-system get deploy rbgs-controller-manager
kubectl -n rbgs-system get pods -l control-plane=rbgs-controller
```

## Values

### Global

| Key | Description | Default |
| --- | ----------- | ------- |
| `global.imagePullSecrets` | Image pull secrets shared by the controller Deployment and the crd-upgrade Job | `[]` |

### Controller

Before upgrading, check for an existing `controller.securityContext.runAsUser: 0`
override. The chart now defaults to `runAsNonRoot: true` and rejects this
combination during rendering. Remove the UID override to use UID 65532 or
choose another non-zero UID. If root is required and cluster policy permits
it, explicitly set `controller.securityContext.runAsNonRoot: false`.
The CRD upgrader, cutoff check and pod label migration Jobs inherit these settings.

The new container UID default also overrides `controller.podSecurityContext.runAsUser`.
If you previously set only a Pod UID such as 1000, set
`controller.securityContext.runAsUser: 1000` to keep that identity. Removing
a container field with `null` lets it inherit the corresponding Pod setting.
The chart checks the effective UID and non-root policy after inheritance.

| Key | Description | Default |
| --- | ----------- | ------- |
| `controller.replicaCount` | Number of controller replicas (leader election is enabled) | `2` |
| `controller.podCacheScope` | Pod cache retention mode (`all` \| `filtered`) — see [Pod Cache Controls (Alpha)](#pod-cache-controls-alpha) | Unset (`all` in Alpha) |
| `controller.watchListClient` | Enable client-go streaming lists for all informers when supported by the API server | Unset (`false` in Alpha) |
| `controller.image.repository` | Controller image repository | `rolebasedgroup/rbgs-controller` |
| `controller.image.tag` | Controller image tag | pinned per release in `values.yaml` (falls back to `v` + `.Chart.AppVersion` if unset) |
| `controller.image.pullPolicy` | Controller image pull policy | `IfNotPresent` |
| `controller.imagePullSecrets` | Overrides `global.imagePullSecrets` for the controller when set | `[]` |
| `controller.resources` | Controller container resources | see `values.yaml` |
| `controller.nodeSelector` | Controller pod node selector | `{}` |
| `controller.tolerations` | Controller pod tolerations | `[]` |
| `controller.affinity` | Controller pod affinity | `{}` |
| `controller.topologySpreadConstraints` | Controller pod topology spread constraints. The default prefers one replica per node (`kubernetes.io/hostname`, `ScheduleAnyway`); `[]` removes it | see `values.yaml` |
| `controller.podDisruptionBudget.enabled` | Create a PodDisruptionBudget for the controller pods (`maxUnavailable: 1`, `unhealthyPodEvictionPolicy: AlwaysAllow`). With `controller.replicaCount` above 1 on a single-node cluster, a drain evicts one pod and then waits, because its replacement cannot schedule on the cordoned node; to take that node down, set `false` before the drain, or delete the controller pod left on that node and run the drain again. With one replica, the budget allows evicting the only pod, so neither is needed | `true` |
| `controller.podAnnotations` | Controller pod annotations | `{}` |
| `controller.podSecurityContext` | Controller pod security context. The default sets `seccompProfile: RuntimeDefault`; add pod-level fields such as `fsGroup` here | `{"seccompProfile":{"type":"RuntimeDefault"}}` |
| `controller.securityContext` | Controller container security context. The default matches the Kubernetes restricted pod security standard (`runAsNonRoot`, `runAsUser: 65532`, `allowPrivilegeEscalation: false`, drop all capabilities) and additionally sets a read-only root filesystem, which is hardening beyond that standard. The chart mounts an `emptyDir` at `/tmp` for webhook certificates. The `crdUpgrade`, `cutoffCheck` and `podLabelMigration` Jobs inherit the security context | see `values.yaml` |
| `controller.tuning.maxConcurrentReconciles` | Concurrent reconcile workers per controller | `10` |
| `controller.tuning.kubeApiQPS` | Max QPS from the controller to the API server | `20` |
| `controller.tuning.kubeApiBurst` | Max burst for throttle to the API server (should be > QPS) | `30` |
| `controller.pprof.enabled` | Enable the pprof profiling server | `false` |
| `controller.pprof.bindAddress` | Address the pprof endpoint binds to | `":6060"` |
| `controller.pprof.containerPort` | Container port exposed for pprof | `6060` |
| `controller.features.gangScheduling.name` | Pod scheduler name for all roles in a gang-enabled RBG. Use `volcano` for Volcano or a scheduler-plugins profile such as `scheduler-plugins-scheduler`. Use `""` to preserve the role template. | `null` |
| `controller.features.portAllocator.enabled` | Enable dynamic port allocation to pods | `false` |
| `controller.features.portAllocator.strategy` | Port allocation strategy (`random`) | `random` |
| `controller.features.portAllocator.startPort` | Starting port of the allocatable range | `30000` |
| `controller.features.portAllocator.portRange` | Size of the allocatable port range | `5000` |
### CRD Upgrader

| Key | Description | Default |
| --- | ----------- | ------- |
| `crdUpgrade.enabled` | Enable the CRD Upgrader Job (`pre-install,pre-upgrade` hook) | `true` |
| `crdUpgrade.image.repository` | CRD Upgrader image repository | `rolebasedgroup/rbgs-upgrade-crd` |
| `crdUpgrade.image.tag` | CRD Upgrader image tag | pinned per release in `values.yaml` (falls back to `v` + `.Chart.AppVersion` if unset) |
| `crdUpgrade.image.pullPolicy` | CRD Upgrader image pull policy | `IfNotPresent` |
| `crdUpgrade.imagePullSecrets` | Overrides `global.imagePullSecrets` for the Job when set | `[]` |
| `crdUpgrade.ttlSecondsAfterFinished` | Job TTL after completion | `259200` (3 days) |
| `crdUpgrade.backoffLimit` | Job retry limit before marking failed | `3` |
| `crdUpgrade.tolerations` | Job pod tolerations | `[{operator: Exists}]` |
| `crdUpgrade.nodeSelector` | Job pod node selector | `{}` |

### Pod Label Migration

| Key | Description | Default |
| --- | ----------- | ------- |
| `podLabelMigration.enabled` | Run Pod-label migration as a pre-upgrade hook | `false` |
| `podLabelMigration.rateLimit` | Maximum API requests per second for Pod label migration | `10` |
| `podLabelMigration.timeout` | Overall timeout for each migration / check invocation | `2m` |
| `podLabelMigration.activeDeadlineSeconds` | Job deadline, including scheduling and both CLI invocations | `300` |
| `podLabelMigration.ttlSecondsAfterFinished` | Job TTL after completion | `259200` (3 days) |

## Uninstalling

```bash
# Uninstall the controller (CRDs are preserved)
helm uninstall rbgs --namespace rbgs-system

# Optional: delete CRDs (WARNING: this deletes all RoleBasedGroup resources)
kubectl delete -f config/crd/bases/
```

## Upgrading

`helm upgrade` is supported. Before upgrading to v0.10.0, complete the
[v1alpha1 migration](../../../doc/migration-v1alpha1-to-v1alpha2.md). The CRD upgrade
hook applies the CRD changes; migration completeness is the operator's responsibility.

During an upgrade from v0.9.0, existing controller Pods retain their 5 s `preStop` sleep and
35 s termination grace period (#587). Pods created from the v0.10.0 template have no sleep
and use the default 30 s grace period.

When these new Pods terminate during a rollout, eviction or node drain, the API server may
still route requests to a webhook that has stopped serving. Admission rejects those writes
before persistence. Retry the affected request and make sure automation handles these failures.

To restore the drain on clusters with slow endpoint propagation, use a Helm post-renderer or
Kustomize patch. For Kubernetes 1.28 compatibility, set the controller container's
`lifecycle.preStop.exec.command` to `["/bin/sleep", "5"]` and verify the image contains
`/bin/sleep`. Set the Pod's `terminationGracePeriodSeconds` to at least 35 s to allow
30 s for shutdown after the sleep.

With `--reuse-values`, Helm keeps the old release's values in place of the new chart's defaults, so
an upgrade from a chart without `controller.podDisruptionBudget` and
`controller.topologySpreadConstraints` leaves both off. Upgrade with `--reset-then-reuse-values`
(Helm 3.14.0 or later) instead, or set both keys explicitly.

### Engine runtime profiles (KEP-531) in chart v0.9.0

The CRD upgrader runs ahead of the controller: until the upgrade has completed, the cluster accepts
`engineRuntimes[].component`, `engineRuntimes[].targetContainers` and
`ClusterEngineRuntimeProfile.spec.containerPatches`, but the previous controller doesn't know them —
it renders a new reference across the pattern's default components, and its own updates to a
RoleBasedGroup can drop them. Write those fields only once the upgrade has completed. A
ClusterEngineRuntimeProfile update or delete can be rejected while the upgrade itself is in
progress — the new webhook entry is served only by the new controller — so retry it once the
upgrade has completed.

### Migrating gang scheduling settings

Under `controller.features.gangScheduling`, `name` replaces the deprecated
`schedulerName` and `schedulerProfileName` keys. Omit `name` or leave it null to
keep both legacy settings on upgrade. An explicit string overrides both keys,
including values inherited through `--reuse-values`.

| Previous settings | New setting |
| --- | --- |
| `schedulerName: volcano` | `name: volcano` |
| `schedulerName: scheduler-plugins` with a profile | Set `name` to the profile, e.g. `name: scheduler-plugins-scheduler` |
| `schedulerName: scheduler-plugins` without a profile | `name: ""` |

With an empty name, the role template or cluster default must select a scheduler
running Coscheduling. The literal `name: scheduler-plugins` selects a profile named
`scheduler-plugins`. The name `volcano` is reserved for Volcano.

### Breaking change: values regrouped in chart v0.8.0

**Upgrade path**: from chart **v0.8.0-alpha.2 or earlier** (all previous releases, e.g. `v0.7.0`
and the `v0.8.0-alpha.x` pre-releases, used the flat values layout) to chart **v0.8.0 or later**.

Chart values were restructured from a flat layout into three top-level groups: `global`,
`controller`, and `crdUpgrade`.

> **Warning**: Helm does **not** fail on unknown values. If your values file or `--set` flags
> still use the old top-level keys, they are **silently ignored** and the controller runs with
> chart defaults. Migrate your overrides before upgrading.

| Old key (<= v0.8.0-alpha.2) | New key (>= v0.8.0) |
| --------------------------- | ------------------- |
| `replicaCount` | `controller.replicaCount` |
| `image.*` | `controller.image.*` |
| `resources.*` | `controller.resources.*` |
| `nodeSelector` / `tolerations` | `controller.nodeSelector` / `controller.tolerations` |
| `podAnnotations` | `controller.podAnnotations` |
| `podSecurityContext` / `securityContext` | `controller.podSecurityContext` / `controller.securityContext` |
| `imagePullSecrets` | `global.imagePullSecrets` (or per-component `controller.imagePullSecrets` / `crdUpgrade.imagePullSecrets`) |
| `controllerTuning.*` | `controller.tuning.*` |
| `pprof.*` | `controller.pprof.*` |
| `schedulerName` | `controller.features.gangScheduling.schedulerName` |
| `portAllocator.*` | `controller.features.portAllocator.*` |
| `crdUpgrade.repository` | `crdUpgrade.image.repository` |
| `crdUpgrade.tag` | `crdUpgrade.image.tag` |
| `crdUpgrade.imagePullPolicy` | `crdUpgrade.image.pullPolicy` |

After upgrading, verify that your overrides took effect:

```bash
helm -n rbgs-system get values rbgs
kubectl -n rbgs-system get deploy rbgs-controller-manager -o yaml | grep -A20 'args:'
```


## Pod Cache Controls (Alpha)

`controller.podCacheScope` (`--pod-cache-scope`) accepts `all` (default) or `filtered`.
With `filtered`, RBG-managed Pods (carrying `rbg.workloads.x-k8s.io/group-name`,
`rolebasedgroup.workloads.x-k8s.io/name` (the v0.6 group label),
`rbg.workloads.x-k8s.io/role-instance-name`, `workloads.x-k8s.io/warmup-name`,
`rbg.workloads.x-k8s.io/managed=true`, or any `workloads.x-k8s.io` owner reference)
are retained in full (minus `managedFields`), while unrelated Pods are reduced to
metadata stubs. Set `controller.podCacheScope=all` to disable filtering.

`controller.watchListClient` (`--watch-list-client`) defaults to `false`; enabling it
opts all controller informers into streaming lists where supported by the API server.
When a value is unset, the chart uses the controller image's default. Set a value explicitly
to pass the corresponding flag, including `all` and `false`. Explicit settings require a
controller image that supports the flags.

Set `podLabelMigration.enabled=true` to opt in to a pre-upgrade Job using
`/kubectl-rbg` from the controller image. The Job uses `rbgs-controller-sa` from the
installed release, whose existing permissions cover the Pod list and patch operations.
The hook therefore renders only the Job and adds no extra RBAC. The controller's own
ClusterRole carries no legacy-workload permissions in v0.10.0. If either migration
command fails, the Job logs a warning and Helm continues. Helm waits for hooks
even without `--wait-for-jobs`, so a hook that cannot start or exceeds its
deadline can fail the upgrade.

The hook creates just the Job, which remains with its logs until the configured TTL. If you
increase `podLabelMigration.timeout`, allow enough time in the Job deadline and Helm's
`--timeout` for both invocations and Pod startup.

Hooks do not run with `--no-hooks`. The CLI can backfill labels independently of Helm.
When piping `helm template`
to `kubectl apply`, pass `--no-hooks` to avoid creating the rendered hooks as ordinary resources.
The migration preserves existing markers. The read-only check uses the same
candidate selector as the migration and succeeds when no legacy-labeled Pods
are missing the marker.

To inspect the result, use `kubectl logs -n rbgs-system job/<release>-pod-label-migration-<revision>`.
You can also run the migration manually:

```bash
kubectl rbg migrate pod-labels -A --dry-run
kubectl rbg migrate pod-labels -A --rate-limit=10 --timeout=2m
kubectl rbg migrate pod-labels check -A
```

See [KEP-284](../../../keps/284-pod-cache-filter/README.md) for architecture and
read-path details.

## Cutoff Check

The cutoff-check hook is enabled by default and runs read-only before the CRD
upgrader on both installs and upgrades. It fails the release while:

- any `RoleBasedGroup` or `RoleBasedGroupSet` template role still declares a
  workload type other than RoleInstanceSet (its
  `rbg.workloads.x-k8s.io/role-workload-type` annotation is set to anything
  other than `workloads.x-k8s.io/v1alpha2/RoleInstanceSet`),
- the removed v1alpha1-only `instances`/`instancesets` CRDs still exist, or
- any dual-version CRD still records `v1alpha1` in `status.storedVersions`.

| Key | Description | Default |
| --- | ----------- | ------- |
| `cutoffCheck.enabled` | Render and run the cutoff-check hook | `true` |
| `cutoffCheck.timeout` | Timeout for the `/kubectl-rbg check cutoff` command | `2m` |
| `cutoffCheck.activeDeadlineSeconds` | Deadline for the whole Job | `600` |
| `cutoffCheck.ttlSecondsAfterFinished` | TTL for finished Jobs | `259200` |
| `cutoffCheck.backoffLimit` | Job retries before failure | `3` |
| `cutoffCheck.imagePullSecrets` | Overrides `controller.imagePullSecrets` and `global.imagePullSecrets` when the key is set; an empty list renders no pull secrets | `[]` |
| `cutoffCheck.tolerations` / `cutoffCheck.nodeSelector` | Pod scheduling for the Job | `[{operator: Exists}]` / `{}` |

The Job uses its own ServiceAccount and a read-only ClusterRole (get on the six
CRDs it inspects, list on RoleBasedGroups and RoleBasedGroupSets) and is
rendered independently of `crdUpgrade.enabled`. On a fresh install the CRDs do
not exist yet, so the gate passes and CRD installation proceeds.

Like every Helm hook it does not run with `--no-hooks`. And when piping
`helm template` to `kubectl apply`, pass `--no-hooks`: the rendered cutoff Job
would otherwise be applied as an ordinary resource, so it runs without Helm's
hook semantics and cannot gate the release. In either case run the same check
manually before upgrading:

```bash
kubectl rbg check cutoff
```

The check's finding messages name each object, role and selector, and point to
[doc/migration-v1alpha1-to-v1alpha2.md](../../../doc/migration-v1alpha1-to-v1alpha2.md)
for the remediation steps.

