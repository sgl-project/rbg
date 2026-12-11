# Autoscaling

RoleBasedGroup provides a `scalingAdapter` that integrates with HPA, KEDA, or KPA to dynamically adjust the number of replicas for individual roles.

The RoleBasedGroupScalingAdapter (RBGSA) exposes `status.readyReplicas` mirrored from the parent RoleBasedGroup's `status.roleStatuses[].readyReplicas`, allowing HPA to read readiness directly without cross-resource lookup.

![autoscaler](../img/autoscaler.jpg)

## Overview

In v1alpha2, each role can enable `scalingAdapter` to allow external autoscaling:

```yaml
roles:
  - name: prefill
    replicas: 2
    scalingAdapter:
      enable: true
    standalonePattern:
      template:
        spec:
          containers:
            - name: prefill
              image: inference:latest
              resources:
                requests:
                  cpu: "2"
                  memory: "8Gi"
```

When `scalingAdapter.enable` is set to `true`:
- A RoleBasedGroupScalingAdapter CR is automatically created by the controller
- The adapter's lifecycle is bound to the RoleBasedGroup
- HPA can target the adapter's scale subresource

## Discovering autoscaling-enabled groups

The controller maintains the reserved RBG label `rbg.workloads.x-k8s.io/has-scaling-adapter=true` when **any** role has `spec.roles[].scalingAdapter.enable: true`. It removes the key when no role enables the adapter and repairs missing or incorrect values. The label describes configuration, not adapter existence, binding, readiness, ownership, or authorization; consumers must still inspect each role and the adapter's status.

Use a server-side label selector to narrow List/Watch requests:

```bash
kubectl get rolebasedgroups -A -l rbg.workloads.x-k8s.io/has-scaling-adapter=true
```

For rbg-planner, the existing flag can use the same selector:

```text
--rbg-watch-label-selector=rbg.workloads.x-k8s.io/has-scaling-adapter=true
```

The marker is controller-maintained, not admission-defaulted. Directly created RBGs and historical objects become visible after reconciliation, including when webhooks are disabled. RoleBasedGroupSet admission rejects a template that newly enables a scaling adapter, so create an autoscaling group as a direct RoleBasedGroup. Children of a RoleBasedGroupSet whose stored template already enables it, for example one stored before admission rejected it or written while webhooks were disabled, derive the marker from their own role specs, including older revisions held by a rollout partition; the parent RBGS has no corresponding marker. The label is excluded from RBGS template/revision comparisons and is not propagated to workload or Pod templates.

### Upgrade and rollback considerations

- After a controller upgrade, verify convergence before enabling filtered consumers: compare all RBGs with enabled roles against the selector results. Do not assume every historical object has already been labeled.
- A metadata-only patch can invoke the existing mutating webhook and normalize a historical spec. If current defaulting would change the stored spec, automatic label repair is skipped, with a `ScalingAdapterLabelBackfillSkipped` warning event on the RoleBasedGroup. This guard also applies with webhooks disabled. Workload reconciliation continues, but the label may remain absent or stale. Explicitly review and migrate such specs before relying on filtered discovery; a metadata edit alone is not guaranteed to be rollout-free.
- Older RBGS controllers do not recognize this reserved label. If an older controller becomes active during upgrade overlap, failback, or downgrade, it can remove the label or treat it as template drift, potentially triggering child updates or rollouts. Avoid old/new controller overlap and old-controller reacquisition after labeling, and account for label removal and consumer discovery before rollback.
- For already compatible specs, label maintenance uses an optimistic metadata-only patch: it does not intentionally rewrite the spec, templates, Services, or revisions. Third-party admission mutations are outside this guarantee.
- If the label patch keeps failing, for example because the controller's RBAC for RoleBasedGroups was narrowed, the controller emits a `ScalingAdapterLabelBackfillFailed` warning event on the RoleBasedGroup after three failed attempts on the same object spec and keeps retrying. The label is retried on the next reconcile; when the workload schedules its own retry, for example the five-minute gang configuration requeue, that retry also retries the label. Workload reconciliation continues without the label, so label-filtered discovery misses the object until the write succeeds. An optimistic-lock conflict is not counted as a failed attempt: the reconcile is requeued and retries the patch on the changed object.
- When the controller removes the label because no role enables the adapter any more, a watch filtered by this selector receives a `DELETED` event that carries the object as it was before the update, so a filtered informer drops the object at once. That event does not mean the RoleBasedGroup was deleted: read the object live before acting on its absence.

## RoleBasedGroupScalingAdapter CRD

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroupScalingAdapter
metadata:
  name: prefill-scaling-adapter
  namespace: default
spec:
  scaleTargetRef:
    name: inference-cluster  # RoleBasedGroup name
    role: prefill             # Role name to scale
status:
  readyReplicas: 2
  replicas: 2
```

### Key Fields

| Field | Description |
|-------|-------------|
| `scaleTargetRef.name` | Name of the RoleBasedGroup |
| `scaleTargetRef.role` | Name of the role to scale |
| `status.readyReplicas` | Mirrored from RBG role status |
| `status.replicas` | Current desired replicas |

## HPA Integration

### Step 1: Enable scalingAdapter on the Role

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: inference-cluster
spec:
  roles:
    - name: prefill
      replicas: 2
      scalingAdapter:
        enable: true
      standalonePattern:
        template:
          spec:
            containers:
              - name: prefill
                image: inference:latest
                ports:
                  - containerPort: 8080
                resources:
                  requests:
                    cpu: "1"
                    memory: "2Gi"

    - name: decode
      replicas: 4
      scalingAdapter:
        enable: true
      standalonePattern:
        template:
          spec:
            containers:
              - name: decode
                image: inference:latest
                ports:
                  - containerPort: 8081
                resources:
                  requests:
                    cpu: "2"
                    memory: "4Gi"
```

### Step 2: Create HPA targeting the scaling adapter

**Note**: When `scalingAdapter.enable` is true, the controller automatically creates the RoleBasedGroupScalingAdapter. You only need to create the HPA.

```yaml
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: prefill-hpa
spec:
  scaleTargetRef:
    apiVersion: workloads.x-k8s.io/v1alpha2
    kind: RoleBasedGroupScalingAdapter
    name: inference-cluster-prefill  # Auto-generated name: <rbg-name>-<role-name>
  minReplicas: 1
  maxReplicas: 10
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: 80
```

### Scaling Adapter Naming Convention

The auto-created scaling adapter follows this naming pattern:
- `<rbg-name>-<role-name>`
- Example: `inference-cluster-prefill` for role "prefill" in RBG "inference-cluster"

## Custom Metrics

HPA can use custom metrics from Prometheus:

```yaml
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: decode-hpa
spec:
  scaleTargetRef:
    apiVersion: workloads.x-k8s.io/v1alpha2
    kind: RoleBasedGroupScalingAdapter
    name: inference-cluster-decode
  minReplicas: 1
  maxReplicas: 20
  metrics:
    - type: Pods
      pods:
        metric:
          name: inference_tokens_per_second
        target:
          type: AverageValue
          averageValue: "100"
```

## Multiple Roles Scaling

For PD-disaggregated inference, you can scale both prefill and decode independently:

```yaml
# HPA for prefill
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: prefill-hpa
spec:
  scaleTargetRef:
    apiVersion: workloads.x-k8s.io/v1alpha2
    kind: RoleBasedGroupScalingAdapter
    name: inference-cluster-prefill
  minReplicas: 2
  maxReplicas: 10
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          averageUtilization: 70

---
# HPA for decode
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: decode-hpa
spec:
  scaleTargetRef:
    apiVersion: workloads.x-k8s.io/v1alpha2
    kind: RoleBasedGroupScalingAdapter
    name: inference-cluster-decode
  minReplicas: 4
  maxReplicas: 20
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          averageUtilization: 80
```

## Coordinated Scaling

For roles that need to scale together (like prefill/decode), use CoordinatedPolicy:

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: CoordinatedPolicy
metadata:
  name: coordinated-scaling
spec:
  policies:
    - name: prefill-decode-sync
      roles:
        - prefill
        - decode
      strategy:
        scaling:
          maxSkew: "10%"
          progression: OrderScheduled
```

See [Coordinated Policy](coordinated-policy.md) for details.

## scalingAdapter Configuration Options

```yaml
scalingAdapter:
  enable: true          # Enable autoscaling for this role
  labels:               # Additional labels on the scaling adapter (optional)
    custom-label: value
```

The controller adds these labels automatically:
- `rbg.workloads.x-k8s.io/group-name`: RoleBasedGroup name
- `rbg.workloads.x-k8s.io/role-name`: Role name

## KEDA Integration

KEDA can scale based on external metrics (queue length, etc.):

```yaml
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: inference-scaler
spec:
  scaleTargetRef:
    apiVersion: workloads.x-k8s.io/v1alpha2
    kind: RoleBasedGroupScalingAdapter
    name: inference-cluster-prefill
  minReplicaCount: 1
  maxReplicaCount: 10
  triggers:
    - type: prometheus
      metadata:
        serverAddress: http://prometheus:9090
        metricName: inference_queue_length
        threshold: "100"
```

## Examples

- [Scaling Adapter with HPA](../../examples/basic/rbg/scaling/scaling-adapter-with-hpa.yaml)
- [Coordinated Scaling](../../examples/basic/coordinated-policy/coordinated-scaling.yaml)