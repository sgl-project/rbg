# Update Strategy

Rolling update is important for online services with zero downtime. For LLM inference services, this is particularly critical. RoleBasedGroup supports multiple update strategies with fine-grained control.

## Overview

In v1alpha2, each role can configure its own `rolloutStrategy`:

```yaml
roles:
  - name: inference
    replicas: 4
    rolloutStrategy:
      type: RollingUpdate
      rollingUpdate:
        type: RecreatePod  # or InPlaceIfPossible
        maxUnavailable: 1
        maxSurge: 1
```

## Update Types

| Type | Description | Use Case |
|------|-------------|----------|
| `RecreatePod` | Delete old pods before creating new ones | Stateful workloads, GPU pods |
| `InPlaceIfPossible` | Update pod spec without recreation if possible | Image updates, pod metadata changes |
| `InPlaceOnly` | **Deprecated.** Not separately implemented; behaves identically to `InPlaceIfPossible` | Use `InPlaceIfPossible` instead |

### RecreatePod Strategy

Deletes old pods and creates new ones. Safer for GPU workloads:

```yaml
rolloutStrategy:
  type: RollingUpdate
  rollingUpdate:
    type: RecreatePod
    maxUnavailable: 1
```

For RoleInstanceSets without the legacy `spec.lifecycle` protocol — both the
stateful and the stateless backend — a `RecreatePod` rollout keeps each
**RoleInstance** object and replaces its member Pods: the RoleInstanceSet
moves the instance spec to the update revision and the RoleInstance controller
deletes and recreates the member Pods. The RoleInstance UID and its
controller-owned annotations survive; only the Pod identities change.

For revisions that keep the component names and sizes unchanged, the rebuild
covers any Pod-affecting field inside `components`, such as an image or command. A revision that
changes only controller-side fields (`restartPolicyConfig`, `readinessGates` —
neither renders into a Pod spec) still moves the RoleInstance spec, and the
new policy governs subsequent reconciles immediately. The move leaves the
instance’s Pods running. With stateless surge, scale-in can still remove
original instances and their Pods even on a policy-only revision. To request a rollout
without changing the image, change an annotation on the component's Pod
template. Manually deleting Pods can trigger group recovery and exhaust
the [restart budget](failure-handling.md), preventing replacement Pods
from being created.

Three paths still replace the RoleInstance object itself:

- Sets that use the legacy `spec.lifecycle` protocol keep the established
  delete-and-recreate behavior so the deletion hooks keep their original
  semantics: the pre-delete hook is the only lifecycle hook stateful mode
  historically honored, and stateless RecreatePod users otherwise have no
  hook that fires during an update.
- Topology revisions replace the instance when component names or sizes
  change, giving the new group fresh restart budgets. A change in role template
  type also requires replacement because it can change Pod names even if
  the component names and sizes stay the same.
- Changes to a component’s port allocator annotation replace the instance.
  With port allocation enabled, the RoleInstanceSet saves any new `RoleScoped`
  assignments before replacement. Adding RPC to a component that already
  has HTTP preserves the HTTP port. If the controller cannot allocate a port
  or finds conflicting values, it keeps the old instance and reports the
  blocker in the set’s `Progressing` condition. An in-place update already
  underway can still finish. A stable set can also scale down if the retained
  instances are available and no replacement is needed.
  For unchanged configurations, the controller checks existing assignments
  before committing a Pod-affecting update. Missing or invalid assignments
  block the update until corrected. Policy-only changes skip this check.

When an instance moves to a new revision, state follows these rules.

| State | Lifetime across an update |
| --- | --- |
| Instance UID | Preserved on a spec update. Restart budgets still reset when the budget revision changes. |
| Update policy and set-owned annotations | Refreshed from the set when the spec moves. |
| In-place restart baselines | Apply only to the observed Pod UID. |

The instance-level behavior is carried by `spec.updatePolicy` on each
RoleInstance. It is a controller-owned snapshot rendered from the set-level
update strategy, not part of the revision template, so changing the strategy
does not create a new RoleInstanceSet ControllerRevision. Both backends refresh the snapshot
when moving an existing instance to a new spec. Stateful sets also write it
at creation, while stateless sets leave it unset until the first spec move.
The snapshot is populated for `RecreatePod` or a configured grace period. For a default
strategy the field remains unset — unset means the default `InPlaceIfPossible`
behavior — and any stale directly written value is cleared by the next
propagated spec move.

Upgrade the RoleInstance CRD before the controller. Running a new controller
with an outdated schema is unsupported. Existing instances without a policy
retain the default behavior. Installing the new CRD alone does not start a rollout.

With gang scheduling and `RecreatePod`, the RoleInstance controller waits
to create Pods while any member in the desired topology is terminating.
This prevents a replacement worker from starting while an old sibling is
still draining. The same wait applies during same-revision recovery. A
finalizer can therefore delay the whole group. Pods removed by scale-in
do not block creation. Once the wait ends, normal startup dependencies
and scheduler constraints still apply.

For a stateless rollout, `maxSurge` limits how many extra instances may run
at once. The number of original identities retained depends on the rollout.
For example, with four replicas, `partition: 3` and `maxSurge: 2`, only one
instance needs updating. A single surge instance can take its place, leaving
three original identities. With zero surge, eligible spec moves preserve all
original identities. Stateful rollouts preserve all base identities and recycle the
surge.

RoleInstanceSet object-replacement paths — legacy-lifecycle recreate rollouts,
topology revisions and scale-down — honor `spec.lifecycle.preDelete`. The
identity-preserving `RecreatePod` path deletes member Pods directly and does
not invoke the set-level pre-delete hook. To hold deletion, the consumer must add a label
matching `labelsHandler` or a finalizer listed in `finalizersHandler` to the
RoleInstance before it enters `PreparingDelete`. The controller waits until
the matching markers are removed before requesting deletion.

### InPlaceIfPossible Strategy

Updates pods in-place when only certain fields change (container images and pod metadata). Faster updates with less disruption:

```yaml
rolloutStrategy:
  type: RollingUpdate
  rollingUpdate:
    type: InPlaceIfPossible
    maxUnavailable: 1
    inPlaceUpdateStrategy:
      gracePeriodSeconds: 30  # Wait before forcing update
```

**Supported in-place updates**:
- Container image changes
- Pod metadata changes (labels and annotations)

**Not supported for in-place**:
- Resource requests/limits changes
- Environment variable changes
- Pod spec changes (volumes, ports, etc.)
- New containers added
- Requires pod recreation

## Configuration Parameters

| Parameter | Description | Default |
|-----------|-------------|---------|
| `maxUnavailable` | Maximum pods unavailable during update | 1 |
| `maxSurge` | Maximum extra pods during update | 0 |
| `partition` | Update pods with ordinal >= partition only | 0 |

### maxUnavailable

Can be absolute number or percentage:

```yaml
rollingUpdate:
  maxUnavailable: 2        # Absolute number
  # or
  maxUnavailable: "10%"    # Percentage of replicas
```

With `maxSurge: 0` the percentage is rounded up, so `"10%"` of 3 replicas allows one
unavailable instance.

### maxSurge

Extra pods created during update for faster rollout:

```yaml
rollingUpdate:
  maxSurge: 2              # Absolute number
  # or
  maxSurge: "20%"          # Percentage of replicas
```

For stateful RoleInstanceSets, an early rollback (A → B → A before B has
finished rolling out) retains existing surge while base instances are being
moved to the rollback revision or replaced. The controller records the
affected scope in `status.rolloutReplacementState` before moving or replacing
an instance when `maxSurge` is greater than zero. This protects the surge
across controller restarts.

Surge is released once every base instance in the current update range is
Ready at the rollback revision, is not terminating, and has observed its current
generation. A missing member also keeps protection active.

The saved positional bounds cannot identify the original members after sparse
membership changes. For example, filling a gap changes position 2 from member 4
in `[0,2,4]` to member 2 in `[0,1,2,4]`. The controller therefore checks the
whole current update range rather than reinterpreting the saved bounds against
the new layout. This uses the existing status fields and also applies after all
gaps have been filled.

Changing `partition` or `replicas` can consequently retain surge while newly
eligible or unrelated members are missing or unhealthy, even after the original
transition recovers. Members outside the current update range do not delay
completion. During scale-down, a healthy former base instance can serve as the
remaining surge. Pausing retains unfinished protection; an empty current update
range or a different target revision ends it.

### partition

Control which pods get updated (StatefulSet-style):

```yaml
rollingUpdate:
  partition: 2  # Pods with ordinal >= 2 get updated
```

Useful for:
- Canary updates
- Gradual rollouts
- Testing on specific instances

## Example: Rolling Update with InPlaceIfPossible

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: inference-cluster
spec:
  roles:
    - name: prefill
      replicas: 4
      minReadySeconds: 10
      rolloutStrategy:
        type: RollingUpdate
        rollingUpdate:
          type: InPlaceIfPossible
          maxUnavailable: 1
          inPlaceUpdateStrategy:
            gracePeriodSeconds: 30
      standalonePattern:
        template:
          spec:
            containers:
              - name: inference
                image: inference:v1
                resources:
                  limits:
                    nvidia.com/gpu: "1"
```

### Updating the Image

```bash
kubectl patch rolebasedgroup inference-cluster --type='json' -p='[
  {
    "op": "replace",
    "path": "/spec/roles/0/standalonePattern/template/spec/containers/0/image",
    "value": "inference:v2"
  }
]'
```

With `InPlaceIfPossible`, pods will be updated in-place (container restart) rather than full pod recreation.

## Example: Partition Configuration

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: inference-cluster
spec:
  roles:
    - name: inference
      replicas: 4
      rolloutStrategy:
        type: RollingUpdate
        rollingUpdate:
          type: RecreatePod
          maxUnavailable: 1
          partition: 2  # Only update pods 2, 3
      standalonePattern:
        template:
          spec:
            containers:
              - name: inference
                image: inference:v1
```

With partition=2:
- Pods with ordinal < 2 (0, 1) stay on old version
- Pods with ordinal >= 2 (2, 3) get updated to new version

Useful for testing new version on subset of pods before full rollout.

## Coordinated Rolling Update

For multi-role updates, use CoordinatedPolicy to keep roles synchronized:

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: CoordinatedPolicy
metadata:
  name: coordinated-rollout
spec:
  policies:
    - name: prefill-decode-sync
      roles:
        - prefill
        - decode
      strategy:
        rollingUpdate:
          maxSkew: "1%"
          maxUnavailable: "10%"
```

See [Coordinated Policy](coordinated-policy.md) for details.

## Examples: Rolling Update Operations

### Rolling Update Example

1. Create a RoleBasedGroup with multiple roles:

   ```bash
   kubectl apply -f examples/basic/rbg/update-strategy/rolling-update.yaml
   ```

1. Update a role and observe the rollout:

   ```bash
   kubectl patch rolebasedgroup rolling-update-demo --type='json' -p='[
     {
       "op": "replace",
       "path": "/spec/roles/0/standalonePattern/template/metadata/labels/appVersion",
       "value": "v2"
     }
   ]'
   ```

1. Check the rollout status:

   ```bash
   kubectl get rolebasedgroup rolling-update-demo -ojsonpath='{.status}'
   ```

### Partition Update Example

1. Create a RoleBasedGroup with partition:

   ```bash
   kubectl apply -f examples/basic/rbg/update-strategy/rolling-update-with-partition.yaml
   ```

1. Update and verify partition behavior:

   ```bash
   kubectl patch rolebasedgroup rolling-update-with-partition --type='json' -p='[
     {
       "op": "replace",
       "path": "/spec/roles/0/standalonePattern/template/metadata/labels/appVersion",
       "value": "v2"
     }
   ]'
   ```

1. Check that only pods >= partition are updated:

   ```bash
   kubectl get pods -l rbg.workloads.x-k8s.io/group-name=rolling-update-with-partition
   ```

## Supported Workloads

v0.10.0 and later render every role the controller still reconciles as a
RoleInstanceSet; the deprecated StatefulSet, Deployment, and LeaderWorkerSet backends
were removed. The rollout strategy parameters below apply to the RoleInstanceSet
workload. A role that still stores a non-RoleInstanceSet selector is frozen by preCheck
before any rendering; migrate it before these parameters can apply to it again.

| Workload | maxUnavailable | maxSurge | partition | InPlaceIfPossible |
|----------|---------------|----------|-----------|-------------------|
| RoleInstanceSet | ✓ | ✓ | ✓ | ✓ |

For pre-v0.10.0 backends, see [v1alpha1 to v1alpha2 migration](../migration-v1alpha1-to-v1alpha2.md).

## Examples

- [Rolling Update](../../examples/basic/rbg/update-strategy/rolling-update.yaml)
- [Rolling Update with Partition](../../examples/basic/rbg/update-strategy/rolling-update-with-partition.yaml)
- [Coordinated Rolling Update](../../examples/basic/coordinated-policy/coordinated-rolling-update.yaml)
