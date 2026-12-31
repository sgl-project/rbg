# Coordinated Policy

CoordinatedPolicy is a separate CRD introduced in v1alpha2 that enables coordinated operations across multiple roles in a RoleBasedGroup. This ensures that roles don't diverge too much during updates or scaling operations.

## Overview

In complex multi-role deployments like PD-disaggregated inference, different roles (prefill, decode) need to stay synchronized during:

- **Rolling Updates**: Prevent one role from updating too far ahead of others
- **Scaling**: Ensure roles scale together to maintain balanced capacity

CoordinatedPolicy provides `maxSkew` and `progression` controls to manage this coordination.

## CoordinatedPolicy CRD

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: CoordinatedPolicy
metadata:
  name: pd-rollout-policy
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
|-------|-------------|
| `policies` | List of coordination policies to apply |
| `policies[].name` | Name identifier for the policy |
| `policies[].roles` | List of role names to coordinate |
| `policies[].strategy` | Coordination strategy configuration |

## Coordinated Rolling Update

### maxSkew

With `rollingUpdate.maxSkew`, the controller uses the lowest fraction of target
replicas that are Ready (`updatedReadyReplicas / desiredReplicas`) among roles
with a positive desired size. Older controllers used updated counts, so existing
policies may now wait longer for workers that load models slowly. Omitting
`maxSkew` leaves roles free to progress independently within their own budgets.

- A positive percentage adds that many percentage points to the lowest fraction.
  Multiply by each role's desired size and round up once.
- A positive integer adds that many instances to each role's share of the
  lowest fraction, rounded down.
- Zero lets the roles at the lowest fraction advance one instance at a time.

For example, with two replicas per role and `"10%"`, each role can update one
instance immediately. If only Encoder's new instance is Ready, the limit stays
at one. Once Prefill and Decode also have one new Ready instance each, all three
can update their second instance. A Ready, unchanged Router at 100% does not
accelerate the rollout.

Rounding can exceed the nominal percentage. A readiness drop does not revoke
work already allowed for that revision. A stalled role can hold back its peers.
Plan sufficient capacity and version-aware routing if requests require compatible
versions throughout the rollout.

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
  name: pd-rollout-policy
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

Prefill and Decode can advance in parallel within the window. Each role
enforces its own `maxUnavailable` budget.

## Coordinated Scaling

Coordinated scaling ensures roles scale together during scale-out operations.

### Progression Types

| Type | Description |
|------|-------------|
| `OrderScheduled` | Proceed when pods are scheduled (faster, less safe) |
| `OrderReady` | Proceed when pods are fully ready (slower, safer) |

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
  name: simple-scaling-policy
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
  name: safe-scaling-policy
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
