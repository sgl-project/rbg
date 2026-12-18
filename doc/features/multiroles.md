# Multi Roles

RoleBasedGroup allows configuring any number of roles with any workload types, and defining the startup order among roles using dependencies.

![rbg](../img/rbg.jpg)

## Overview

In v1alpha2, a RoleBasedGroup can have multiple roles, each with:
- Independent replica counts
- Different workload patterns (standalone, leader-worker, custom components)
- Dependencies on other roles for startup ordering
- Individual rollout strategies and restart policies

## Role Dependencies

Roles can specify `dependencies` to control startup order. A role with dependencies is created only after all its dependent roles are ready.

```yaml
spec:
  roles:
    - name: frontend
      replicas: 1
      standalonePattern:
        template:
          spec:
            containers:
              - name: frontend
                image: nginx:latest

    - name: backend
      replicas: 3
      dependencies: ["frontend"]  # backend starts after frontend is ready
      standalonePattern:
        template:
          spec:
            containers:
              - name: backend
                image: nginx:latest
```

See [Role Dependencies](role-dependencies.md) for detailed documentation.

## Workload Patterns

Each role can use one of three workload patterns:

| Pattern | Description |
|---------|-------------|
| `standalonePattern` | Single pod per instance |
| `leaderWorkerPattern` | Leader + workers per instance (for TP) |
| `customComponentsPattern` | Heterogeneous pod groups |

See [Workload Patterns](patterns.md) for detailed documentation.

## Example: Multi-Role with Different Patterns

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: multi-role-demo
spec:
  roles:
    # Role with standalone pattern
    - name: gateway
      replicas: 1
      standalonePattern:
        template:
          spec:
            containers:
              - name: gateway
                image: gateway:latest

    # Role with leader-worker pattern (TP=4)
    - name: inference
      replicas: 2
      dependencies: ["gateway"]
      leaderWorkerPattern:
        size: 4
        template:
          spec:
            containers:
              - name: sglang
                image: sglang:latest
                resources:
                  limits:
                    nvidia.com/gpu: "1"

    # Role with custom components pattern
    - name: disaggregated
      replicas: 1
      customComponentsPattern:
        components:
          - name: prefill
            size: 1
            template:
              spec:
                containers:
                  - name: prefill
                    image: prefill:latest
          - name: decode
            size: 4
            template:
              spec:
                containers:
                  - name: decode
                    image: decode:latest
```

## Role-Based Scaling

Each role can independently configure scaling:

```yaml
roles:
  - name: prefill
    replicas: 2
    scalingAdapter:
      enable: true
    standalonePattern:
      template:
        ...

  - name: decode
    replicas: 4
    scalingAdapter:
      enable: true
    standalonePattern:
      template:
        ...
```

HPA can target individual roles via RoleBasedGroupScalingAdapter. See [Autoscaling](autoscaler.md) for details.

## Updating Roles with `kubectl patch`

A JSON merge patch (`kubectl patch --type=merge`) replaces arrays wholesale. Patching
`spec.roles` therefore replaces the whole roles array, so the patch has to carry every role the
RBG keeps: **a role you leave out is deleted, together with its workloads**, not left as it was.
A field you leave out of a replacement role is not carried over from the stored role either:
it falls back to its CRD schema default if it has one, and is unset otherwise. `replicas`
defaults to `1`, so a patch that updates one field of a role silently scales that role down. Fields without a schema default
are dropped outright: omitting `dependencies` silently changes the order roles start in, and
dropping a role annotation such as `rbg.workloads.x-k8s.io/role-workload-type` changes which
workload type renders the role, if the annotation named a legacy selector. That key is deprecated
and conversion-managed: the `v1alpha1` to `v1alpha2` conversion writes it, and it is not a role
annotation to maintain by hand.

An absent annotation and an explicit `workloads.x-k8s.io/v1alpha2/RoleInstanceSet` render the same
supported workload, so dropping a stored legacy selector is a migration to the supported default
rather than something to warn about. The annotation is not propagated to the child template, but
removing it still changes the role revision hash, which can affect rollout status; that effect was
traced through the hash computation and has not been tested in a live rollout. In the
v0.10.0-alpha.1 build this was checked against, admission rejects every value other than an empty
one or `workloads.x-k8s.io/v1alpha2/RoleInstanceSet`. See the
[v1alpha1 migration guide](../migration-v1alpha1-to-v1alpha2.md).

```bash
# The RBG has only this one role, and it currently has replicas: 5. This patch does not
# mention replicas, so the replacement role takes the schema default and the role scales to 1.
kubectl patch rbg my-rbg --type=merge -p '{"spec":{"roles":[{
  "name": "worker",
  "rolloutStrategy": {"type": "RollingUpdate"},
  "standalonePattern": {"template": {"spec": {"containers": [{"name": "nginx", "image": "nginx:alpine"}]}}}
}]}}'
```

For a role with no scaling adapter, admission cannot reject this: the resulting object is valid,
and the API server cannot tell "the user wants 1 replica" from "the user left the field out". Pod
counts change with no warning event, so nothing flags the unintended scale-down.

For a role that has one, the outcome depends on the adapter's state rather than on the patch alone.
These are the cases a patch can put a bound role in, not an exhaustive rule:

- The replacement role omits `scalingAdapter.enable` or sets it to false. The controller deletes
  the adapter once reconciliation reaches that role and the earlier steps succeed, which need not
  be the next attempt, and an adapter write-back can race with the removal. Neither a silent
  scale-down nor an observed pod count follows from the patch alone.
- The replacement keeps `scalingAdapter.enable: true` and its new `replicas` disagrees with the
  adapter's `spec.replicas`. Admission rejects the update, but only when that role's desired count
  changes and an existing enabled adapter holds a different, non-nil count. A missing adapter, an
  adapter with no count, and a renamed role are separate cases this patch does not determine.
- Drift is already stored. `ReplicasOverriddenByAdapter` is emitted when a differing desired count
  reaches reconciliation with an enabled, RBG-owned adapter in the Bound phase that holds a count.
  The override applies in memory; the persisted write-back is a separate step.

Read the stored roles before composing the patch (`kubectl get rbg my-rbg -o yaml`), so the
replacement array is built from what each role actually carries. Reading them afterwards only
shows the result of the patch, and the fields it dropped are already gone.

Two ways to avoid it:

- Send every role in `spec.roles`, and every field each role uses, in the replacement array.
- Change a single field in place with a JSON patch, which does not replace the array:

  ```bash
  kubectl patch rbg my-rbg --type=json \
    -p '[{"op": "test", "path": "/spec/roles/0/name", "value": "worker"},
         {"op": "replace", "path": "/spec/roles/0/replicas", "value": 3}]'
  ```

  The `test` operation makes the patch fail instead of modifying the wrong role when the
  stored order differs from what you expected. Use `add` rather than `replace` for a field the
  stored role may not have at all, such as `/spec/roles/0/rolloutStrategy`: `replace` fails
  when the path does not exist.

## Examples

- [Multirole with Standalone Pattern](../../examples/basic/rbg/patterns/standalone-pattern.yaml)
- [Multirole with Leader-Worker Pattern](../../examples/basic/rbg/patterns/leader-worker-pattern.yaml)
- [Multirole with Dependencies](../../examples/basic/rbg/dependency/role-dependencies.yaml)