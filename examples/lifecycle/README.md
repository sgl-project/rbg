# Manage SGLang workers with RoleInstance lifecycle hooks

English | [简体中文](README-zh_CN.md)

One `RoleBasedGroup` runs an SGLang router and a single engine serving Qwen2.5-0.5B-Instruct. During an update, the Patio sidecar asks the router to remove the old worker and requests registration of its replacement after the new Pod becomes ready. With only one worker, serving stops during the update.

## Prerequisites

- [Install RBG](../../doc/install.md) with a controller and CRDs supporting [KEP-527](../../keps/527-roleinstance-lifecycle/README.md). You need permission to create a namespace and a cluster-scoped runtime profile.
- Provide one NVIDIA GPU, access to the container images and connectivity to Hugging Face for the model download.
- Replace `registry.example.com/patio:a12ef92` in [03-runtime-profile.yaml](03-runtime-profile.yaml) with a pullable [Patio image](https://github.com/rolebasedgroup/inference-engine-runtime/tree/a12ef925f6b34d40eee1df55a005a7de8dd9ddde) supporting file signals and SGLang callbacks. To build it from the linked revision, set `REGISTRY` to your registry path and run these commands from the Patio source root.

```bash
docker build -t "${REGISTRY:?}/patio:a12ef92" .
docker push "${REGISTRY:?}/patio:a12ef92"
```

## Manifests and signal flow

| File | Purpose |
| --- | --- |
| [01-rbac.yaml](01-rbac.yaml) | Grants the engine Pod's ServiceAccount permission to get and patch RoleInstances in this namespace. |
| [02-events.yaml](02-events.yaml) | Maps signals to Patio callbacks. |
| [03-runtime-profile.yaml](03-runtime-profile.yaml) | Defines the Patio sidecar and mounts the event configuration and Downward API label file. |
| [04-rbg.yaml](04-rbg.yaml) | Starts the router first. Only the engine references the profile and declares hooks. |

The controller sets `patio.workloads.x-k8s.io/router` on the RoleInstance and mirrors it to the Pod. Patio reads `/etc/patio-labels/pod-labels`, finds its RoleInstance via `LIFECYCLE_RI_NAME` and checks the label there. After a successful callback, Patio clears the RoleInstance signal through the Kubernetes API.

| Hook | Signal and callback | Controller behavior |
| --- | --- | --- |
| `postReady` | `onboard` → `router_onboard` | Runs asynchronously after engine readiness. Ready does not guarantee registration. |
| `preUpdate` | `offboard` → `router_offboard` | Waits for signal removal before replacing the old Pod. |
| `preDelete` | `offboard` → `router_offboard` | Waits for signal removal before deleting the Pod during scale-down. |

The router processes registration and removal asynchronously. Patio can clear a signal before the worker list changes. Check `/workers` to confirm the result.

## Deploy and verify

Run from the RBG repository root. Check that the cluster profile name `lifecycle-demo-runtime` is unused.

```bash
kubectl explain rolebasedgroup.spec.roles.lifecycle --api-version=workloads.x-k8s.io/v1alpha2
kubectl create namespace lifecycle-demo
kubectl -n lifecycle-demo apply -f examples/lifecycle/01-rbac.yaml -f examples/lifecycle/02-events.yaml
kubectl apply -f examples/lifecycle/03-runtime-profile.yaml
kubectl -n lifecycle-demo apply -f examples/lifecycle/04-rbg.yaml
kubectl -n lifecycle-demo get roleinstances,pods -o wide
```

Expect `1/1` for the router and `2/2` for the engine. Keep port forwarding running in a separate terminal.

```bash
kubectl -n lifecycle-demo port-forward pod/lifecycle-demo-router-0 8000:8000
```

Repeat the query until one healthy worker appears at `http://<engine Pod IP>:30000`. Then leave the watch running.

```bash
curl -fsS http://localhost:8000/workers
kubectl -n lifecycle-demo get roleinstances -w -L patio.workloads.x-k8s.io/router
```

### Trigger a rolling update

In another terminal, add an environment variable to the engine container to trigger a `RecreatePod` update.

```bash
kubectl -n lifecycle-demo patch rolebasedgroup lifecycle-demo --type=json -p='[
  {"op":"test","path":"/spec/roles/1/name","value":"engine"},
  {"op":"add","path":"/spec/roles/1/standalonePattern/template/spec/containers/0/env","value":[{"name":"DEMO_REVISION","value":"2"}]}
]'
kubectl -n lifecycle-demo get pods -o wide
curl -fsS http://localhost:8000/workers
```

Repeat the last two commands during rollout. The worker list briefly empties after offboarding and returns to one worker after the replacement becomes ready and registers. If a signal persists, inspect Patio logs and the label file. Kubelet can take tens of seconds to refresh the file.

```bash
kubectl -n lifecycle-demo logs lifecycle-demo-engine-0 -c patio-runtime --tail=50
kubectl -n lifecycle-demo exec lifecycle-demo-engine-0 -c patio-runtime -- cat /etc/patio-labels/pod-labels
```

## Scale down and clean up

Wait until `/workers` shows the replacement as healthy. Then scale the engine to zero while the router and RBAC are still available for `preDelete`.

```bash
kubectl -n lifecycle-demo patch rolebasedgroup lifecycle-demo --type=json -p='[
  {"op":"test","path":"/spec/roles/1/name","value":"engine"},
  {"op":"replace","path":"/spec/roles/1/replicas","value":0}
]'
kubectl -n lifecycle-demo get roleinstances,pods
curl -fsS http://localhost:8000/workers
```

Once only the router remains and the worker list is empty, delete the dedicated namespace. Remove the cluster profile only if no other workloads reference it.

```bash
kubectl delete namespace lifecycle-demo
kubectl delete -f examples/lifecycle/03-runtime-profile.yaml
```
