# Coordinated Policy

CoordinatedPolicy is a separate CRD introduced in v1alpha2 that enables coordinated operations across multiple roles in a RoleBasedGroup. This ensures that roles don't diverge too much during updates or scaling operations.

## Overview

In complex multi-role deployments like PD-disaggregated inference, different roles (prefill, decode) need to stay synchronized during:

- **Rolling Updates**: Prevent one role from updating too far ahead of others
- **Scaling**: Ensure roles scale together to maintain balanced capacity

CoordinatedPolicy provides `maxSkew` and `progression` controls to manage this coordination.
Give the CoordinatedPolicy the same name and namespace as its RoleBasedGroup.

## CoordinatedPolicy CRD

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: CoordinatedPolicy
metadata:
  name: pd-inference
  namespace: default
spec:
  policies:
    - name: prefill-decode-rollout
      roles:
        - prefill
        - decode
      strategy:
        rollingUpdate:
          maxSkew: "1%"
          maxUnavailable: "10%"
```

### Key Fields

| Field | Description |
| --- | --- |
| `policies` | List of coordination policies to apply |
| `policies[].name` | Name identifier for the policy |
| `policies[].roles` | List of role names to coordinate |
| `policies[].strategy` | Coordination strategy configuration |

## Coordinated Rolling Update

### maxSkew

Controls the maximum allowed difference in update progress between coordinated roles:

- `"1%"`: At most 1% difference in progress
- `"10%"`: Allows more divergence for faster updates
- `1`: Absolute number of pods difference

### Example: Coordinated Rolling Update

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: pd-inference
spec:
  roles:
    - name: prefill
      replicas: 7
      minReadySeconds: 10
      rolloutStrategy:
        type: RollingUpdate
        rollingUpdate:
          type: InPlaceIfPossible
      standalonePattern:
        template:
          spec:
            containers:
              - name: prefill
                image: prefill-engine:v1

    - name: decode
      replicas: 3
      minReadySeconds: 10
      rolloutStrategy:
        type: RollingUpdate
        rollingUpdate:
          type: InPlaceIfPossible
      standalonePattern:
        template:
          spec:
            containers:
              - name: decode
                image: decode-engine:v1

---
apiVersion: workloads.x-k8s.io/v1alpha2
kind: CoordinatedPolicy
metadata:
  name: pd-inference
spec:
  policies:
    - name: prefill-decode-rollout
      roles:
        - prefill
        - decode
      strategy:
        rollingUpdate:
          maxSkew: "1%"
          maxUnavailable: "10%"
```

When the RoleBasedGroup is updated, the CoordinatedPolicy ensures:

- Prefill and decode roles update in lockstep
- The update progress difference stays within `maxSkew` bounds
- At most `maxUnavailable` pods can be unavailable during update

## Coordinated Scaling

Coordinated scaling ensures roles scale together during scale-out operations.

### Progression Types

| Type | Description |
| --- | --- |
| `OrderScheduled` (default) | Wait for every expected Pod in the current batch to have a node assignment. |
| `OrderReady` | Wait for the current replicas to be ready. |

For each role still scaling out, check `status.schedulingProgress` on its RoleInstanceSet.
Each RoleInstance counts a component and ordinal once, using its own non-terminating Pods
with `spec.nodeName` set. A Pod with the same labels and a different controller UID cannot
fill a missing slot. The RoleInstanceSet aggregates those counts for the current batch.
In Stateful mode, the controller uses the committed base ordinals and excludes surge
replicas. In Stateless mode, it waits if surplus instances make membership ambiguous or
a missing instance in the old partition might have a different number of Pods.

The RoleBasedGroup controller checks the RoleInstanceSet's `observedGeneration` and
`schedulingProgress.batchID` before using the counts. When an instance is replaced, its
previous bindings cannot satisfy the new batch. The controller waits for fresh progress.

For example, with four desired replicas, four Pods per replica and `maxSkew: "50%"`,
the first batch needs eight Pods. At `scheduledPods: 7` and `expectedPods: 8`, the role stays
at two replicas. Binding the eighth Pod allows the next batch even if no Pod is Ready,
provided the other roles in the policy can advance. Missing or stale progress holds
the current batch. Scale-down and gang minimums still apply.

### Example: Simple Coordinated Scaling

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: simple-inference
spec:
  roles:
    - name: prefill
      replicas: 10
      scalingAdapter:
        enable: true
      standalonePattern:
        template:
          spec:
            containers:
              - name: prefill
                image: prefill-engine:latest

    - name: decode
      replicas: 10
      scalingAdapter:
        enable: true
      standalonePattern:
        template:
          spec:
            containers:
              - name: decode
                image: decode-engine:latest

---
apiVersion: workloads.x-k8s.io/v1alpha2
kind: CoordinatedPolicy
metadata:
  name: simple-inference
spec:
  policies:
    - name: prefill-decode-scaling
      roles:
        - prefill
        - decode
      strategy:
        scaling:
          maxSkew: "10%"
          progression: OrderScheduled
```

### Example: Safe Coordinated Scaling

For critical deployments where you want to ensure pods are fully ready before proceeding:

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: safe-progressive-deployment
spec:
  roles:
    - name: prefill
      replicas: 50
      standalonePattern:
        template:
          spec:
            containers:
              - name: prefill
                image: prefill-engine:latest
            readinessProbe:
              exec:
                command: ["/bin/sh", "-c", "echo 1"]
              successThreshold: 3
              periodSeconds: 3
              initialDelaySeconds: 10

    - name: decode
      replicas: 30
      standalonePattern:
        template:
          spec:
            containers:
              - name: decode
                image: decode-engine:latest
            readinessProbe:
              exec:
                command: ["/bin/sh", "-c", "echo 1"]
              successThreshold: 3
              periodSeconds: 3
              initialDelaySeconds: 10

---
apiVersion: workloads.x-k8s.io/v1alpha2
kind: CoordinatedPolicy
metadata:
  name: safe-progressive-deployment
spec:
  policies:
    - name: prefill-decode-scaling
      roles:
        - prefill
        - decode
      strategy:
        scaling:
          maxSkew: "5%"
          progression: OrderReady
```

With `OrderReady`:

- All pods in a batch must be fully ready before the next batch starts
- Safer for critical workloads but slower scale-out
- `maxSkew: "5%"` ensures minimal divergence

When the same policy also configures `scheduling.gang`, a paced role is never held below its
gang minimum: the batch would wait for readiness that the gang is withholding, while the gang
waits for replicas the batch will not create. The gang minimum therefore overrides `maxSkew`
for one step. See [Gang Scheduling](gang-scheduling.md#interaction-with-scaling).

## Use Cases

CoordinatedPolicy is essential for:

- **PD-Disaggregated Inference**: Prefill and decode must stay balanced
- **Multi-Role Training**: Coordinator and workers need synchronized updates
- **Production Deployments**: Minimize risk of capacity imbalance during updates

## Examples

- [Coordinated Rolling Update](../../examples/basic/coordinated-policy/coordinated-rolling-update.yaml)
- [Coordinated Scaling](../../examples/basic/coordinated-policy/coordinated-scaling.yaml)
