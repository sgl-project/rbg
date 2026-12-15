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

Controls how far apart the coordinated roles' update progress may get:

- `"1%"`: a share of each role's own desired replicas
- `"10%"`: allows more divergence for faster updates
- `1`: a replica count

A percentage scales with the size of the roles. An absolute number does not: it is a
replica count, so `5` means five replicas on a role with ten replicas and on a role with a
thousand, and it equals a pod count only when each replica owns one Pod.
Rolling update progress therefore uses ratios for percentages and counts for integers. The
scaling path is separate and still rejects a non-percentage `maxSkew`, so the two do not
share one reading of the field.

An integer `maxSkew` is an allowance relative to the slowest role's observed progress, not
a global cap on how far apart the roles' updated counts may be, and the two sides of the
coordination are bounded differently. A follower role's next target is bounded against the
slowest role's observed count. The slowest role's own step is bounded against the fastest
role instead, and it never moves that role's target below what it already reached, though a
partition the user raises mid-rollout can still cap that role below its observed count. When a
rule sets `parallelAdvance: true`, the followers advance in the same round, so the spread
between two roles can exceed `maxSkew`; without it only the slowest role moves in a round and
the spread cannot grow faster than one role's step.
With roles at 1000, 1 and 100 desired replicas, observed at 50, 1 and 45, and a skew of 50
pods, the next targets are 51, 1 and 100, and the spread between the widest pair goes from
49 pods to 99. That is a consequence of advancing the roles in parallel, so it applies to
the percentage form too; it is not something the integer reading introduced. Those numbers
describe a rule that opts into parallel advance.

The skew is enforced in whole replicas, and the two readings carry different allowances.
For a percentage, the slowest role's own target takes one replica beyond its computed upper
bound and the bound is a share of that role's own desired count, so the enforced bound
carries up to one replica of rounding: one replica is 10,000/N basis points for a role with
N replicas, and the test allowance is that plus the skew itself. At 7/5/3 replicas with
`1%` the allowance is 3,434 basis points, one replica of the 3 replica role plus 100, and
the implementation reaches 2,858 in the worst round. An integer `maxSkew` is an exact updated-replica
count, so the slowest role takes no extra replica and no rounding allowance. The percentage
allowance is what the test pins; it is not a guarantee of the API.

A count band can be unreachable from the current state, for example a 1000 replica role
against a 10 replica role with a skew of 50 replicas: once the 10 replica role is at its
desired count, the larger role can only finish by running past the band. The skew step
never moves a target backwards, but raising a role's partition can lower its target. The
controller releases the hold once no other coordinated role advances in that round, which counts a role already at its desired replicas and a role held
by its own ceiling as not advancing. With three roles that distinction matters: prefill at
100 of 1000, encoder at 200 of 400 and decode at 9 of 10 leaves prefill held by its band
from decode and encoder held by its ceiling from prefill's observed count, and once decode
finishes neither of them can move. Release can take a target past the band from inside it
as well: from zero, the same pair goes to 60 and 10 and then to 85 and 10, and the spread
grows from 50 replicas to 75. Release is what keeps such a
rollout converging, so the band is not enforced once no other role can advance in a round.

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

When the RoleBasedGroup is updated, the CoordinatedPolicy ensures:
- Without `parallelAdvance` on the rule, as in this example, the roles do not advance together: only the slowest role moves per round
- A follower role's next target is bounded against the slowest role's observed progress, inside the `maxSkew` bound plus whole-replica rounding; the slowest role's own step is bounded against the fastest role and never moves below what that role already reached, though a partition the user raises mid-rollout can still cap that role below its observed count. The bound applies per role and is not a cap on the spread between roles
- By default only the slowest role advances in a round, which is the pacing every earlier release had. Setting `parallelAdvance: true` on the rule lets the followers advance in the same round as the slowest role holds, so the spread can exceed `maxSkew`, and it can exceed it further once no other role can advance in a round and the release lets the last role finish
- `maxUnavailable` sets a budget in instances for each role. When `parallelAdvance: true`, each role can roll in the same round, so the aggregate Pod budget adds each role's resolved `maxUnavailable` multiplied by the Pods each replica renders. A stateful role with no surge allowance counts at least one instance, because its child floors the budget to one so the rollout can progress. For single-Pod replicas, roles with 100, 10 and 1 replicas at `10%` contribute 10, 1 and 1 Pods, for 12 total. Without the opt-in, only one role advances per round.

Because `parallelAdvance` lets every role roll in the same round, the total disruption during
an update can rise even though each role's own limiter is unchanged. The numbers above are the
update allowances the controller computes; peak unavailability across the coordination was not
measured. The resolved sum is written to the RoleBasedGroup's
`status.coordinationMaxUnavailablePods`, so the blast radius a policy allows is readable from
the object instead of derived by hand. The number is each role's resolved `maxUnavailable` multiplied by
its Pods per replica, with the stateful no-surge floor of one instance applied first, so it
matches what the children roll with. It is `0` for a rule that keeps the default.

### Upgrade Notes

Five things an existing `CoordinatedPolicy` may already do resolve differently on this
controller. None needs an edit to the object, and all five change a rollout that is in flight
when the controller is upgraded.

- A numeric `maxSkew`, written `maxSkew: 2` or `maxSkew: "2"`, is a band of two replicas
  around the slowest role's observed count. Earlier releases passed the value to the
  percentage parser and dropped the parse error, so the band was zero width: only the slowest
  role's step was capped against the fastest role, and every follower stayed at its own
  observed count. A rollout holding such a value can move more replicas per round after the
  upgrade.
- A role's own percentage `partition`, such as `rollingUpdate.partition: "90%"` on a role
  that a coordinated rule also covers, resolves through the same helper as the
  policy-level partition. At 4 replicas `"90%"` is 3 rather than 4, so the pin leaves one
  replica of headroom where earlier releases held the whole role. `"100%"` is unchanged.
- When two rules cover the same role, the budget that survives their merge is the smaller of
  the two resolved `maxUnavailable` values, resolved against the replica count the role renders
  with, and an unset side now counts as the RoleInstanceSet default of `10%` rather than zero.
  Earlier releases compared the raw fields against `spec.replicas`, so an unset side read as
  zero and won, which kept the child's default. A role that two rules overlap on can therefore
  roll with a different budget, and a different blast radius, after the upgrade.
- A `maxUnavailable` written as a quoted count, such as `maxUnavailable: "1"`, reaches the
  RoleInstanceSet as the count `1`. Earlier releases copied the raw string into the child's
  update strategy, where the parser rejects a non-percentage string: the stateless child
  discarded the error and rolled with a budget of 0, which stalls the rollout when `maxSurge`
  is 0, and the stateful child failed its reconcile. The value is the same budget, so no
  instance is restarted, but a rollout that was stalled on the upgrade can now proceed.
- The release that lets a rollout finish is not gated on `parallelAdvance`, so it applies to
  every coordinated rollout, including one that never set the field. When no other coordinated
  role advances in a round, the slowest role is let through instead of waiting for a role that
  cannot move: a rule whose follower is pinned by its own partition used to stop there for good.
  The floor is one replica step per round, capped by the role's own partition. The skew step does not move a role backwards,
  but raising the partition can lower its target. A default-mode rollout that was stuck can therefore finish after the
  upgrade, and the instances it moves are new progress rather than a restart of what already
  rolled.

The parallel advance is not one of them: it is opt-in through `parallelAdvance: true`, so an
object that does not set it keeps moving one role per round. Setting it on a rule that is
already rolling makes every coordinated role advance in the same round instead of one role at
a time, so the aggregate that can be unavailable at once is the sum of each role's resolved `maxUnavailable` multiplied by its Pods per replica, with a stateful role that has no surge allowance counting at least one instance.
Enable it deliberately: a percentage `maxSkew` rollout that moved a
single role per round can then move all of them, which raises the peak disruption of a rollout
in flight.

A role that renders with a different replica count than its spec, because coordinated
scaling moved it, resolves both its partition and the update ceiling from the count it
actually renders with.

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