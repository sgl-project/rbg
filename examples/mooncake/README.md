# Deploy Mooncake Store with RBG

English | [简体中文](README-zh_CN.md)

This example deploys one Mooncake Master and three Mooncake Store replicas in a single `RoleBasedGroup`. It shows how to inject a sidecar that verifies Store segments after readiness and drains Store instances before updates or scale-down. Store uses TCP, with a `2gb` global segment per replica. No GPU or RDMA device is required. This example does not deploy an inference service.

## Prerequisites

- [Install RBG](../../doc/install.md) with a controller and CRDs that support `workloads.x-k8s.io/v1alpha2`, `engineRuntimes[].targetContainers`, and the role-level lifecycle hooks defined in [KEP-527](../../keps/527-roleinstance-lifecycle/README.md). Support for `v1alpha2` alone is not enough: the base CRD in this checkout does not yet include `spec.roles[].lifecycle`.
- Point your `kubectl` context at the target cluster and make sure you can create the sample's namespaced resources and its cluster-scoped `ClusterEngineRuntimeProfile`.
- Make sure the cluster can pull `kvcacheai/mooncake:0.3.14` and the `mooncake-runtime` image in the [runtime profile](03-runtime-profile.yaml). If you use a different registry, set the image references to compatible images the cluster can pull before deploying.

Before deploying, check that the installed CRD declares the field. If it does not, use a controller that implements it and install the matching CRDs first.

```bash
kubectl explain rolebasedgroup.spec.roles.lifecycle --api-version=workloads.x-k8s.io/v1alpha2
```

## Manifests

| File | Purpose |
| --- | --- |
| [01-rbac.yaml](01-rbac.yaml) | Creates the `mooncake-runtime` ServiceAccount and grants it permission to get and patch RoleInstances in the same namespace. |
| [02-events.yaml](02-events.yaml) | Configures runtime callbacks to wait for Master readiness at startup and to verify segments or drain Store when lifecycle signals arrive. |
| [03-runtime-profile.yaml](03-runtime-profile.yaml) | Creates the cluster-scoped runtime profile that defines the `mooncake-runtime` sidecar and mounts the event configuration. |
| [04-mooncake-service.yaml](04-mooncake-service.yaml) | Deploys Master and Store. Store starts after Master is ready, and only Store Pods get the runtime sidecar. |

## What ClusterEngineRuntimeProfile injects

A `ClusterEngineRuntimeProfile` defines reusable Pod configuration; it does not run containers on its own. The [runtime manifest](03-runtime-profile.yaml) defines `mooncake-runtime-v0-1-0` with the `mooncake-runtime` sidecar and an event configuration volume. Only the `mooncake-store` role references it through `engineRuntimes` in the [RBG manifest](04-mooncake-service.yaml). Each Store Pod gets both `mooncake` and `mooncake-runtime`; Master does not get the sidecar. The main Store container still runs `mooncake_store_service`. The [mooncake-runtime project](https://github.com/rolebasedgroup/mooncake-runtime) provides the sidecar and implements callbacks such as `store_drain` and `segment_verify_ready`.

- **Callback configuration**: The profile mounts the `mooncake-runtime-events` ConfigMap from the Store namespace read-only at `/etc/mooncake`. The callbacks are configured in `/etc/mooncake/events.yaml`. The profile is cluster-scoped, but the ConfigMap is namespaced.
- **Instance identity**: The Downward API sets `POD_IP` from the Pod IP and `LIFECYCLE_RI_NAME` from the Pod's RoleInstance name label, so the sidecar can find its own RoleInstance. The Store Pod uses the `mooncake-runtime` ServiceAccount from the [RBAC manifest](01-rbac.yaml) to read the RoleInstance and clear signals after processing them.
- **Master address**: The Store role scopes `engineRuntimes` to `component: mooncake-store`. After injection, `targetContainers[].extraPatches` appends `MOONCAKE_MASTER_ADMIN_URL=http://s-mooncake-service-mooncake-master:9003` to the `mooncake-runtime` container's environment using `/env/-`. The address belongs to this RBG, not the cluster-scoped profile. The patch does not change the main Store container's RPC or metadata addresses.

See the [Engine Runtime documentation](../../doc/features/engine-runtime.md) for more on injection.

## How the Store lifecycle works

`dependencies: [mooncake-master]` controls the startup order of the two roles. `master_wait_ready` is a sidecar startup callback, not an RBG lifecycle hook. The hooks in `lifecycle` apply to the whole Store RoleInstance; they are not container-level `postStart` or `preStop` hooks.

| Hook | When it fires | RoleInstance signal and callback | Does the controller wait? |
| --- | --- | --- | --- |
| `postReady` | After creation, an update, or recovery completes and the workload is ready | `mooncake.runtime/segment=verify` → `segment_verify_ready` checks the Store segment | No. Pod Ready does not mean verification has finished. |
| `preUpdate` | Before a rolling update replaces the instance's Pod | `mooncake.runtime/store=drain` → `store_drain` drains the old Store | Yes. The controller waits for the drain signal to clear before replacing the Pod. |
| `preDelete` | Before scale-down deletes the instance | `mooncake.runtime/store=drain` → `store_drain` drains the Store being removed | Yes. The controller waits for the drain signal to clear before deleting the Pod. |

The controller sets `signalLabels` on the RoleInstance. The sidecar runs the matching Mooncake callback from the [event manifest](02-events.yaml) and removes the signal from the RoleInstance on success. The controller does not call the Mooncake Admin API or read the callback result. For `preUpdate` and `preDelete`, the controller waits while the signal still matches. If draining stalls, check the sidecar logs and the RoleInstance labels before deleting a Pod or clearing a signal manually.

Store uses `RecreatePod` with `maxUnavailable: 1` and `maxSurge: 0`. During an update, look for this sequence on each Store instance: the old Pod drains, the controller replaces it, the new Pod becomes ready, and the sidecar verifies its segment asynchronously.

## Deploy

Run these commands from the repository root. The example uses a new namespace, `mooncake-demo`. Apply the cluster-scoped runtime profile separately.

```bash
kubectl create namespace mooncake-demo
kubectl -n mooncake-demo apply -f examples/mooncake/01-rbac.yaml -f examples/mooncake/02-events.yaml
kubectl apply -f examples/mooncake/03-runtime-profile.yaml
kubectl -n mooncake-demo apply -f examples/mooncake/04-mooncake-service.yaml
```

## Verify

```bash
kubectl -n mooncake-demo get rolebasedgroup mooncake-service
kubectl -n mooncake-demo get roleinstances,pods -l rbg.workloads.x-k8s.io/group-name=mooncake-service
kubectl -n mooncake-demo get service s-mooncake-service-mooncake-master
```

The `READY` column should show `1/1` for the Master Pod and `2/2` for each of the three Store Pods. The readiness probes only check whether the ports are reachable. To verify Store registration, check the storage pool capacity in the Master logs and the segment verification results in the Store sidecar logs:

```bash
kubectl -n mooncake-demo logs -l rbg.workloads.x-k8s.io/role-name=mooncake-master -c mooncake --tail=50
kubectl -n mooncake-demo logs -l rbg.workloads.x-k8s.io/role-name=mooncake-store -c mooncake-runtime --tail=50
```

The Master Service exposes these addresses within the namespace:

| Purpose | Address |
| --- | --- |
| RPC | `s-mooncake-service-mooncake-master:50051` |
| HTTP metadata | `http://s-mooncake-service-mooncake-master:8080/metadata` |
| Admin (used by the runtime sidecar) | `http://s-mooncake-service-mooncake-master:9003` |

### Watch lifecycle signals

In a separate terminal, watch the labels on the Store RoleInstances:

```bash
kubectl -n mooncake-demo get roleinstances --watch \
  -l rbg.workloads.x-k8s.io/group-name=mooncake-service,rbg.workloads.x-k8s.io/role-name=mooncake-store \
  -L mooncake.runtime/store,mooncake.runtime/segment
```

In a dedicated demo environment, run `kubectl -n mooncake-demo edit rolebasedgroup mooncake-service` and change `standalonePattern.template.metadata.annotations` for `mooncake-store` (for example, add `example.rbg/rollout-check: "1"`). This triggers a rolling update that replaces Pods. Look for `drain` before the old Pod is replaced and `verify` after the new Pod is ready. Labels can clear quickly, so check the sidecar logs as well. Use the same watch during cleanup to see `preDelete` signal `drain` as Store scales to `0`.

## Clean up

Run `kubectl -n mooncake-demo edit rolebasedgroup mooncake-service` and set `replicas` to `0` for `mooncake-store`. This keeps Master, the event configuration, and RBAC available while Store drains through its `preDelete` hook.

```bash
kubectl -n mooncake-demo get roleinstances,pods -l rbg.workloads.x-k8s.io/role-name=mooncake-store
```

Once all Store RoleInstances and Pods are gone, delete the remaining namespaced resources:

```bash
kubectl -n mooncake-demo delete rolebasedgroup mooncake-service
kubectl -n mooncake-demo delete -f examples/mooncake/02-events.yaml -f examples/mooncake/01-rbac.yaml
```

If no other workloads in the cluster reference the runtime profile, remove it with `kubectl delete -f examples/mooncake/03-runtime-profile.yaml`. If `mooncake-demo` was created only for this example, you can also run `kubectl delete namespace mooncake-demo`.
