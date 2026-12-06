# KEP-653: Scheduling Enhancement: Koordinator Backend and Network Topology-Aware Scheduling

English | [简体中文](README.zh-CN.md)

<!-- toc -->
- [Release Signoff Checklist](#release-signoff-checklist)
- [Summary](#summary)
- [Motivation](#motivation)
    - [Background](#background)
        - [Current Scheduling Integration](#current-scheduling-integration)
        - [Koordinator Today](#koordinator-today)
        - [Network Topology Today](#network-topology-today)
    - [Goals](#goals)
    - [Non-Goals](#non-goals)
- [Proposal](#proposal)
    - [Terms](#terms)
    - [User Stories (Optional)](#user-stories-optional)
        - [Story 1: Gang Scheduling on a Koordinator Cluster](#story-1-gang-scheduling-on-a-koordinator-cluster)
        - [Story 2: PD-Disaggregated Inference over RDMA](#story-2-pd-disaggregated-inference-over-rdma)
        - [Story 3: Best-Effort Locality](#story-3-best-effort-locality)
    - [Notes, Constraints, and Caveats (Optional)](#notes-constraints-and-caveats-optional)
    - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
    - [Overview](#overview)
    - [Part 1: Koordinator Backend](#part-1-koordinator-backend)
        - [Backend Selection](#backend-selection)
        - [PodGroup Shape](#podgroup-shape)
        - [Field Mapping](#field-mapping)
        - [Per-Role Minimums](#per-role-minimums)
        - [PodGroup Lifecycle](#podgroup-lifecycle)
        - [Go Types](#go-types)
        - [Relationship to the scheduler-plugins Backend](#relationship-to-the-scheduler-plugins-backend)
    - [Part 2: Network Topology-Aware Scheduling](#part-2-network-topology-aware-scheduling)
        - [API](#api)
        - [Admission Validation](#admission-validation)
        - [Capability Matrix](#capability-matrix)
        - [Volcano Translation](#volcano-translation)
        - [Koordinator Translation](#koordinator-translation)
    - [Controller Flow](#controller-flow)
    - [Failure Handling and Status](#failure-handling-and-status)
    - [Rendering and Upgrade Safety](#rendering-and-upgrade-safety)
    - [Chart, Manifests and RBAC](#chart-manifests-and-rbac)
    - [Items to Verify During Alpha](#items-to-verify-during-alpha)
    - [Test Plan](#test-plan)
        - [Prerequisite testing updates](#prerequisite-testing-updates)
        - [Unit tests](#unit-tests)
        - [Integration tests](#integration-tests)
        - [e2e tests](#e2e-tests)
    - [Graduation Criteria](#graduation-criteria)
        - [Alpha](#alpha)
        - [Beta](#beta)
        - [GA](#ga)
    - [Upgrade / Downgrade Strategy](#upgrade--downgrade-strategy)
    - [Version Skew Strategy](#version-skew-strategy)
- [Production Readiness Review Questionnaire](#production-readiness-review-questionnaire)
    - [Feature Enablement and Rollback](#feature-enablement-and-rollback)
    - [Rollout, Upgrade and Rollback Planning](#rollout-upgrade-and-rollback-planning)
    - [Monitoring Requirements](#monitoring-requirements)
    - [Dependencies](#dependencies)
    - [Scalability](#scalability)
    - [Troubleshooting](#troubleshooting)
- [Implementation History](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure Needed (Optional)](#infrastructure-needed-optional)
<!-- /toc -->

## Release Signoff Checklist

Items marked `(R)` must be completed before this enhancement is targeted at a
release.

- [ ] (R) The enhancement issue in the release milestone links to this KEP
      ([#653](https://github.com/sgl-project/rbg/issues/653), "Scheduling Enhancement").
- [ ] (R) KEP approvers have approved the KEP status as `implementable`.
- [ ] (R) Design details are documented.
- [ ] (R) A test plan is in place.
- [ ] (R) Graduation criteria are in place.
- [ ] (R) Production readiness review is completed.
- [ ] (R) Production readiness review is approved.
- [ ] Implementation History is up to date.
- [ ] User-facing documentation is created.
- [ ] Supporting documentation is created.

## Summary

This KEP delivers the "Scheduling Enhancement" item of the v0.10.0 roadmap
([#653](https://github.com/sgl-project/rbg/issues/653)). It has two parts:

1. **Koordinator backend.** A third `GangScheduler` implementation, selected
   with `--scheduler-name=koordinator`. It creates the PodGroups that
   koord-scheduler actually reads (`scheduling.sigs.k8s.io/v1alpha1`), one per
   gang-covered role, bundled into a Koordinator GangGroup. It supports
   all-or-nothing gangs and, for single-pod role instances, per-role minimums.
2. **Network topology-aware scheduling.** A new backend-neutral
   `scheduling.networkTopology` strategy in `CoordinatedPolicy`. It constrains
   where a gang lands in the cluster's network hierarchy (for example spine,
   block, NVLink domain), at two scopes: the whole gang (`group`) and each role
   instance (`instance`), each `Required` or `Preferred`. The controller
   translates it into Volcano PodGroup `networkTopology` fields and the
   Koordinator `gang.scheduling.koordinator.sh/network-topology-spec`
   annotation.

Both parts are opt-in. A controller upgrade changes nothing for RoleBasedGroups
that use neither: no pod template change, no revision hash change, and no
PodGroup change.

## Motivation

### Background

#### Current Scheduling Integration

| Aspect | Current state on `main` |
|---|---|
| Backend abstraction | `GangScheduler` in `pkg/scheduler/gang_scheduler.go`, with `ReconcilePodGroup` and `InjectPodSchedulingFields` |
| Backends | `scheduler-plugins` (`pkg/scheduler/k8s-scheduler-plugin/`, PodGroup `scheduling.x-k8s.io/v1alpha1`) and `volcano` (`pkg/scheduler/volcano/`, PodGroup `scheduling.volcano.sh/v1beta1`) |
| Backend selection | Process-wide `--scheduler-name` flag in `cmd/rbgs/main.go`, default `scheduler-plugins`; Helm `controller.features.gangScheduling.schedulerName` |
| API | `CoordinatedPolicy.spec.policies[].strategy.scheduling.gang` (`api/workloads/v1alpha2/coordinatedpolicy_types.go`); legacy annotation `rbg.workloads.x-k8s.io/group-gang-scheduling` |
| Strategy resolution | `common.ResolveGangStrategy` / `common.MergeGangStrategies` in `pkg/scheduler/common/gang_strategy.go` |
| Admission | `ValidateCoordinatedPolicyGang` in `api/workloads/v1alpha2/coordinatedpolicy_validation.go`, given one capability bit (`perRoleGangMinimumsSupported`, true only for Volcano) |
| Failure surface | `IncompatibleGangConfigError` → `GangConfigured=False` / reason `IncompatibleGangConfig`, edge-triggered event, `RequeueAfter: 5m` (`internal/controller/workloads/rolebasedgroup_controller.go`) |

KEP-430 describes this design. This KEP extends it and keeps its rules: the
backend is chosen per process, policies are validated by self-contained rules
at admission, and cross-object rules are checked at reconcile.

#### Koordinator Today

RBG has no Koordinator backend. The `scheduler-plugins` backend sets
`pod-group.scheduling.sigs.k8s.io/name`, which `doc/reference/variables.md`
says is read by Koordinator, but it does not give `koord-scheduler` a working
gang:

- RBG creates `podgroups.scheduling.x-k8s.io`, while `koord-scheduler` reads
  `podgroups.scheduling.sigs.k8s.io` and matches pods by the label
  `pod-group.scheduling.sigs.k8s.io`.
- On a Koordinator-only cluster, reconcile fails because
  `podgroups.scheduling.x-k8s.io` is not installed, so no pods are created.
- Even if that CRD is installed, the label RBG sets falls back to Koordinator's
  pod-annotation gang path without a minimum member count, so `koord-scheduler`
  rejects the pods in `PreEnqueue` with `gang has not init` and they stay
  Pending with no events.

Koordinator is a common scheduler for AI workloads, providing GangGroups,
job-level preemption, network topology-aware placement, GPU/RDMA joint
allocation, and ElasticQuota. RBG users on Koordinator clusters currently
cannot use RBG gang scheduling at all.

#### Network Topology Today

RBG has two placement features, and neither models a multi-level network:

| Feature | Mechanism | Limits |
|---|---|---|
| Exclusive topology (`rbg.workloads.x-k8s.io/group-exclusive-topology`) | Required pod affinity plus anti-affinity on one `topologyKey`, rendered into the pod template (`setExclusiveAffinities` in `pkg/reconciler/pod_reconciler.go`) | Single level. Always required. Always 1:1 exclusive (no other group may enter the domain). The pod-level scheduler checks each pod separately, so it cannot pick the domain that fits the whole group (bin-packing). |
| In-place scheduling (KEP-351) | Node affinity to the previous node (`pkg/reconciler/roleinstance/sync/node_binding.go`) | Node level only, about reuse, not locality |

LLM inference has two distinct locality needs:

1. **Inside a role instance.** A multi-node tensor- or pipeline-parallel
   instance (`leaderWorkerPattern`, `customComponentsPattern`) exchanges
   activations on every token. Its pods should share the tightest domain: the
   same NVLink domain, leaf switch or block.
2. **Across roles.** In PD-disaggregated serving, prefill instances send the
   KV cache to decode instances over RDMA (for example through Mooncake). Both
   roles should sit under the same spine, while each instance can still land
   in any block below it.

Getting these right needs the scheduler to see the whole gang and choose a
domain that fits all of it. That means the gang-aware scheduler's own topology
model: Volcano HyperNodes or Koordinator `ClusterNetworkTopology`. It cannot
be done by rendering per-pod affinity.

### Goals

1. Add a `koordinator` gang scheduling backend with the same PodGroup lifecycle
   guarantees as the existing ones: create, update, delete, adopt a same-spec
   orphan, refuse a foreign PodGroup.
2. Support all-or-nothing gangs on Koordinator, and per-role minimums where
   Koordinator can enforce them safely.
3. Add a backend-neutral network topology strategy to `CoordinatedPolicy`
   with `group` and `instance` scopes, each `Required` or `Preferred`.
4. Translate it to Volcano (group and instance scope) and to Koordinator
   (group scope in Alpha).
5. Reject unsupported combinations at admission and keep the runtime safety
   net for everything admission cannot see, reusing `GangConfigured`.
6. Change nothing for existing objects on upgrade.

### Non-Goals

1. Implementing schedulers, or discovering topology (labeling nodes, writing
   HyperNodes or `ClusterNetworkTopology`). Administrators do this with tools
   such as NVIDIA topograph or Volcano HyperNode discovery.
2. Changing the `scheduler-plugins` backend: its labels, its PodGroup group,
   or its behavior on any cluster.
3. Network topology for the `scheduler-plugins` backend. Its PodGroup has no
   topology API.
4. Wrapping other Koordinator features: ElasticQuota, Koord-Queue, NUMA
   (`scheduling.koordinator.sh/numa-topology-spec`), device topology
   (`scheduling.koordinator.sh/device-allocate-hint`) or reservations. Users
   set these in role templates, and RBG passes them through unchanged.
5. Placing different RoleBasedGroups in the same domain (for example all
   members of a RoleBasedGroupSet).
6. Moving pods that are already running when a topology constraint changes.
7. Choosing a backend per RoleBasedGroup. The backend stays process-wide.
8. The Kubernetes native `Workload` / `PodGroup` API. It may become another
   backend in a later KEP.
9. Any change to `v1alpha1`.

## Proposal

### Terms

| Term | Meaning |
|---|---|
| Backend | The `GangScheduler` implementation chosen by `--scheduler-name`: `scheduler-plugins`, `volcano` or `koordinator` |
| Gang-covered role | A role enrolled in the RoleBasedGroup's gang, as `common.GangStrategy.Roles` resolves it today |
| Topology level | A level of the network hierarchy, named the way the backend's topology model names it: a Volcano tier name, or a Koordinator `ClusterNetworkTopology` `topologyLayer` |
| Topology domain | One node set at a level, for example one spine |
| Group scope | All pods of all gang-covered roles must share one domain at the level |
| Instance scope | All pods of each role instance must share one domain at the level. Different instances may use different domains |

### User Stories (Optional)

#### Story 1: Gang Scheduling on a Koordinator Cluster

A platform team runs koord-scheduler and deploys RBG with
`--scheduler-name=koordinator`. An existing CoordinatedPolicy works unchanged:

```yaml
apiVersion: workloads.x-k8s.io/v1alpha2
kind: CoordinatedPolicy
metadata:
  name: inference-demo          # same name as the RoleBasedGroup
spec:
  policies:
    - name: gang
      roles: ["prefill", "decode"]
      strategy:
        scheduling:
          gang: {}
```

The controller creates `inference-demo-prefill` and `inference-demo-decode`
PodGroups in `scheduling.sigs.k8s.io`, links them as one GangGroup, and sets
`schedulerName: koord-scheduler` on every role. koord-scheduler binds the
prefill and decode pods only after both gangs are satisfied.

#### Story 2: PD-Disaggregated Inference over RDMA

Prefill and decode are both `leaderWorkerPattern` roles of size 2. Each
instance needs its two pods in one block (same leaf, NVLink domain), and the
whole deployment needs one spine so the RDMA KV-cache transfer never crosses
the core:

```yaml
spec:
  policies:
    - name: pd
      roles: ["prefill", "decode"]
      strategy:
        scheduling:
          gang: {}
          networkTopology:
            group:
              level: spine          # Required by default
            instance:
              level: block
```

On Volcano this becomes PodGroup `networkTopology` plus a `subGroupPolicy`
entry per role with its own `networkTopology` (see
[Volcano Translation](#volcano-translation)). On Koordinator, Alpha supports
the `group` part; the `instance` part is rejected at admission (see
[Capability Matrix](#capability-matrix)).

#### Story 3: Best-Effort Locality

A team wants the scheduler to pack the gang into the tightest topology domain
available when capacity allows, but would rather start across domains than wait:

```yaml
networkTopology:
  group:
    mode: Preferred
```

This maps to Volcano `mode: soft` or Koordinator `PreferGather`. On both
schedulers, `Preferred` means general best-effort compact placement from the
lowest topology layer upward (bounded by the group's `Required` domain when used
at `instance` scope on Volcano), rather than targeting a specific named tier.

### Notes, Constraints, and Caveats (Optional)

- **Level names belong to the backend.** RBG does not define a vocabulary such
  as `spine` or `block`. `level` is passed through to the backend unchanged, so
  a policy written for one cluster's topology model must use that model's
  names. Moving a workload to a cluster with another backend may need the
  level renamed.
- **Topology needs a gang.** Both backends attach topology to a PodGroup, so a
  rule with `networkTopology` must also declare `gang`.
- **Blocking role dependencies cannot cross roles in the same gang.** When role
  B declares `dependencies: [A]`, `reconcileRoles` waits for A to be Ready
  before creating B's workload, while a gang covering both A and B withholds
  scheduling of A until B's pods exist. Reconcile rejects a gang that covers
  both sides of a `dependencies` edge with `IncompatibleGangConfigError`.
- **Group scope covers the whole gang.** Every backend has one gang-wide
  topology slot. The rule that declares `group` must therefore list every
  gang-covered role, and at most one rule may declare it.
- **Initial co-placement vs. full-lifecycle domain enforcement.** Running pods
  always stay where they are when a policy is edited. For subsequent pod
  replacements (failover) and scale-ups:
  - **Volcano (`>= 1.14.4`)** records the allocated HyperNode subtree from the
    running pods (`recoverAllocatedHyperNode`) and restricts replacement and
    scale-up pods of a `Required` constraint to that domain; if the original
    domain is full, replacement pods stay Pending even when another domain has
    free capacity.
  - **Koordinator (`v1.8`)** defaults to `once-satisfied` (which bypasses the
    topology context in `BeforePreFilter` once the gang has been satisfied once)
    and its topology solver currently requires no already-bound member pods. On
    Koordinator, `Required` therefore guarantees **initial gang co-placement**
    in one domain, not that later single-pod replacements or scale-ups stay in
    that same domain.
- **Koordinator per-role minimums and topology cannot be combined in Alpha.**
  First, a Koordinator PodGroup counts pods rather than role instances, so
  Alpha accepts `minReplicas` on Koordinator only for roles with
  `subGroupSize == 1` (see [Per-Role Minimums](#per-role-minimums)). Second,
  Koordinator v1.8's topology solver sizes `DesiredOfferSlot` from all Pending
  pods (`len(allPendingPods)`) rather than `spec.minMember`, so a domain that
  fits `minReplicas` but not full `replicas` is rejected. Alpha therefore
  rejects combining `networkTopology` with an effective `minReplicas < replicas`
  on Koordinator at reconcile.
- **`Preferred` is general compact placement, not tier-specific.** Neither
  Koordinator v1.8 (`GetMustGatherLayer` ignores `PreferGather` layers) nor
  Volcano v1.14 (`convertSoftToHardTopology` replaces soft constraints with the
  cluster top HyperNode or parent hard tier) uses `level` in `Preferred` mode.
  `level` is therefore required only when `mode` is `Required`.
- **Backend prerequisites are the administrator's job.** Volcano (`>= 1.14.4`
  for `highestTierName` translation across both job and subgroup scopes) needs
  the HyperNode CRD and its `network-topology-aware` plugin enabled.
  Koordinator needs `--enable-network-topology-manager=true`, Coscheduling
  plugin arg `awareNetworkTopology: true` (which defaults to `false` in
  Koordinator v1.7 and v1.8 and **must be enabled explicitly** in the scheduler
  config), and a `ClusterNetworkTopology` CR named `default`.

### Risks and Mitigations

| Risk | Mitigation |
|---|---|
| Upgrade rolls existing workloads or wipes existing PodGroup topology | No new field is set unless the user sets it. Pod templates never carry topology. On Volcano, pre-existing `spec.networkTopology` values that RBG did not write are preserved across upgrades (see [Volcano Translation](#volcano-translation) and [Rendering and Upgrade Safety](#rendering-and-upgrade-safety)) |
| Silent weakening: a constraint that cannot be honored is dropped and pods land anywhere | Admission rejects combinations a backend cannot express. At reconcile, a missing CRD, missing schema field, or unresolvable `Required` topology `level` returns `IncompatibleGangConfigError`, which sets `GangConfigured=False` and pauses role creation before any pod is created |
| Wrong `level` name (for example `spnie` instead of `spine`) | Volcano v1.14 only logs a warning when `highestTierName` is not found in its HyperNode tier map, leaves `highestTierAllowed` nil, and falls back to `IsHardTopologyMode() == false`, which would silently bind pods across domains. To prevent this in Alpha, the controller validates `Required` `level` names against the cluster's `HyperNode` CRs (Volcano) or `ClusterNetworkTopology` `default` CR (Koordinator) during `ReconcilePodGroup` and reports `GangConfigured=False` (0 bound pods) when the level does not exist |
| Partial instances under Koordinator per-role minimums | Rejected at reconcile for roles whose instances have more than one pod (`subGroupSize > 1`) |
| `minReplicas < replicas` ignored by Koordinator topology solver | Koordinator's topology solver sizes `DesiredOfferSlot` from all Pending pods (`len(allPendingPods)`) rather than `spec.minMember`; rejected at reconcile when `networkTopology` is combined with an effective `minReplicas < replicas` on Koordinator |
| Deadlock between gang scheduling and blocking `role.dependencies`, or during live backend switch | Reconcile rejects a gang that covers both sides of a `role.dependencies` edge. Live backend migration steps that avoid rolling-update deadlocks are documented in [Rendering and Upgrade Safety](#rendering-and-upgrade-safety) |
| Update loop against CRD defaults (Volcano defaults `networkTopology.mode` to `hard`) | The controller always writes `mode` explicitly, so the stored object equals the desired one |
| Several PodGroups per RoleBasedGroup under Koordinator | Deterministic names, ownership checks, and stale cleanup by label and controller reference |
| koord-scheduler not running or misnamed | The configured `schedulerName` is the only coupling. With no scheduler of that name, pods stay Pending with no events, which [Troubleshooting](#troubleshooting) covers. The name is configurable through `--scheduler-profile-name` |

## Design Details

### Overview

```mermaid
graph TD
    CP["CoordinatedPolicy<br/>scheduling.gang<br/>scheduling.networkTopology"] --> R["ResolveGangStrategy<br/>(roles, minReplicas,<br/>group / instance topology)"]
    A["legacy annotation<br/>group-gang-scheduling"] --> R
    R --> GS{"GangScheduler<br/>--scheduler-name"}
    GS -->|scheduler-plugins| SP["PodGroup scheduling.x-k8s.io<br/>(topology rejected)"]
    GS -->|volcano| VC["PodGroup scheduling.volcano.sh<br/>spec.networkTopology<br/>subGroupPolicy[].networkTopology"]
    GS -->|koordinator| KO["PodGroup scheduling.sigs.k8s.io per role<br/>GangGroup annotation<br/>network-topology-spec annotation"]
```

The `GangScheduler` interface keeps its signature. Topology travels inside the
resolved `common.GangStrategy`:

```go
type GangStrategy struct {
    Roles       sets.Set[string]
    MinReplicas map[string]int32

    // GroupTopology is the group-scope constraint, nil when unset.
    GroupTopology *workloadsv1alpha2.NetworkTopologyConstraint
    // InstanceTopology maps a gang-covered role to its instance-scope
    // constraint. Roles without one are absent.
    InstanceTopology map[string]*workloadsv1alpha2.NetworkTopologyConstraint
}
```

`InjectPodSchedulingFields` ignores the topology fields, so topology never
reaches a pod template.

### Part 1: Koordinator Backend

#### Backend Selection

- `pkg/scheduler/gang_scheduler.go`: add
  `KoordinatorSchedulerPlugin SchedulerPluginType = "koordinator"` and a case in
  `NewGangScheduler`.
- New package `pkg/scheduler/koordinator/`, which implements `GangScheduler`.
- `--scheduler-profile-name` gains a meaning for this backend: it sets
  `pod.spec.schedulerName`, and when empty it defaults to `koord-scheduler`,
  the name the Koordinator chart deploys. As with Volcano, `schedulerName` is
  injected for every role so that one scheduler places the whole group. The
  default can be applied unconditionally only because the backend is new and
  no stored object depends on the flag's old meaning.

#### PodGroup Shape

The backend creates **one PodGroup per gang-covered role** and lists all of
them in each PodGroup's `gang.scheduling.koordinator.sh/groups` annotation.
That makes them one GangGroup: koord-scheduler binds no pod until every gang
in the group is satisfied.

It uses this shape for all-or-nothing gangs too, where every role's minimum is
its full pod count. That is equivalent to one PodGroup holding the sum.
Because the shape is the same in both modes, the pod's PodGroup label stays
the same when a user adds or removes `minReplicas`, and editing the policy
never touches a pod template.

Story 1 on Koordinator (shown for `decode` with 6 pods; `prefill` gets a
matching `inference-demo-prefill` PodGroup):

```yaml
apiVersion: scheduling.sigs.k8s.io/v1alpha1
kind: PodGroup
metadata:
  name: inference-demo-decode
  namespace: default
  labels:
    rbg.workloads.x-k8s.io/group-name: inference-demo
    rbg.workloads.x-k8s.io/role-name: decode
  annotations:
    gang.scheduling.koordinator.sh/groups: '["default/inference-demo-decode","default/inference-demo-prefill"]'
    gang.scheduling.koordinator.sh/total-number: "6"
  ownerReferences:
    - apiVersion: workloads.x-k8s.io/v1alpha2
      kind: RoleBasedGroup
      name: inference-demo
      controller: true
spec:
  minMember: 6
  scheduleTimeoutSeconds: 60
```

The pods of a covered role get:

```yaml
metadata:
  labels:
    pod-group.scheduling.sigs.k8s.io: inference-demo-decode
spec:
  schedulerName: koord-scheduler
```

`pod-group.scheduling.sigs.k8s.io` is Koordinator's `v1alpha1.PodGroupLabel`.
With it present, koord-scheduler takes the gang configuration from the
PodGroup object, not from pod annotations. Pod templates therefore carry only
the PodGroup name, and replica changes, minimum changes and topology changes
are written to PodGroups only.

**Naming.** The PodGroup name, which is also the label value, is
`<rbg>-<role>`. If that is longer than 63 characters (the label value limit),
the name is a truncated prefix plus `-` and an 8-character hash of the full
`<rbg>-<role>`, computed by one helper (`koordinator.PodGroupName`). Two RBGs
can still produce the same name (`a` + `b-c` and `a-b` + `c`). The existing
controller-UID check then refuses the foreign PodGroup and reports an error,
so the two never share a gang silently.

#### Field Mapping

| Target | Source | Notes |
|---|---|---|
| `spec.minMember` | `MinReplicas[role] × subGroupSize` if the role has a minimum, otherwise `replicas × subGroupSize` | `subGroupSize` from `ComputeSubGroupSize` |
| `spec.scheduleTimeoutSeconds` | RBG annotation `rbg.workloads.x-k8s.io/group-gang-scheduling-timeout`, default 60 | Same as the scheduler-plugins backend. koord-scheduler reads it as the gang wait time (`GetWaitTimeDuration`) |
| annotation `gang.scheduling.koordinator.sh/groups` | All covered roles' PodGroups as `<namespace>/<name>`, sorted | Controller-owned |
| annotation `gang.scheduling.koordinator.sh/total-number` | `replicas × subGroupSize` | Controller-owned. Lets Strict mode know how many children to expect |
| annotation `gang.scheduling.koordinator.sh/network-topology-spec` | Group topology, see [Koordinator Translation](#koordinator-translation) | Controller-owned, set only when configured |
| other annotations | RBG annotations with prefix `gang.scheduling.koordinator.sh/`, for example `mode` or `match-policy` | Inherited at creation, as the existing backends do (`common.InheritPodGroupAnnotations`). Controller-owned keys always win |

Controller-owned annotations and `spec` are kept in sync on every reconcile.
Inherited annotations follow the existing create-only behavior.

#### Per-Role Minimums

For a role that has a minimum, `minMember` is a pod count. Volcano partitions
pods by `rbg.workloads.x-k8s.io/role-instance-name` (`matchLabelKeys`) and
counts whole subgroups. A Koordinator PodGroup has nothing equivalent. For a
role with `subGroupSize > 1`, a pod-count minimum could therefore be met by
pieces of several instances: with size 2 and a minimum of 2 instances, two
pods from each of two instances count the same as one pod from each of four.
Those instances cannot serve, and they hold accelerators.

Alpha therefore:

- tells the webhook that per-role minimums are supported (capability bit true
  for `koordinator`), so a policy is not rejected before the RoleBasedGroup
  exists;
- checks at reconcile, where `subGroupSize` is known, that every role named in
  `minReplicas` has `subGroupSize == 1`. Otherwise it returns
  `IncompatibleGangConfigError` with a message naming the role.

All-or-nothing roles are not affected by the subgroup-fragmentation problem,
because a full pod count always means complete instances. However, when
`networkTopology` is enabled on Koordinator v1.8, the upstream topology solver
computes `DesiredOfferSlot` from all Pending pods (`len(allPendingPods)`)
rather than `spec.minMember`, so any role whose effective `minReplicas` is less
than its desired `replicas` cannot be dispatched at its minimum when the domain
only fits `minReplicas`. At reconcile, the Koordinator backend therefore also
rejects `networkTopology` combined with an effective `minReplicas < replicas`.
Supporting multi-pod roles and `minReplicas < replicas` with topology needs
either per-instance PodGroups or upstream Koordinator solver support, which is
[Beta](#beta) work.

#### PodGroup Lifecycle

- **Gang enabled.** Create or update every desired PodGroup first, then delete
  the stale ones. A stale PodGroup carries the label
  `rbg.workloads.x-k8s.io/group-name=<rbg>`, is controlled by the RBG, and is
  not desired. During the window, a GangGroup member that does not exist yet
  makes koord-scheduler hold the group (`memberGangs ... has not init`), which
  is the safe direction.
- **Gang disabled, or role no longer covered.** Delete the PodGroups the RBG
  controls. Never delete one it does not control.
- **Adoption and conflicts.** Same as the existing backends: adopt a
  same-name orphan, and refuse a PodGroup controlled by another UID.
- **Writer.** Typed `Get` and `Create`/`Update` with `RetryOnConflict`, like
  the other backends. There is no second writer for these objects.
- **Watch.** Calling `builder.Owns()` after `SetupWithManager` has called
  `Complete(r)` only appends to `blder.ownsInput` and never registers a runtime
  watch on the underlying controller (`controller-runtime/pkg/builder/controller.go`).
  Instead:
  1. `SetupWithManager` gates the initial `Owns(&PodGroup{})` registration on the
     active `--scheduler-name` (so only the selected backend's PodGroup CRD is
     probed and watched at startup, and clusters running another backend get no
     extra informer), and stores the `controller.Controller` returned by
     `runtimeController.Build(r)` on the reconciler.
  2. If the selected backend's PodGroup CRD is installed after startup,
     `ReconcilePodGroup` registers the watch on the running
     `controller.Controller` via `ctrl.Watch(source.Kind(...))` with
     `handler.EnqueueRequestForOwner(..., handler.OnlyControllerOwner())`,
     guarded by `watchedWorkload`.
- **RBG deletion.** Garbage collection through the controller owner
  reference, as today.

#### Go Types

The backend defines a minimal typed mirror of Koordinator's PodGroup in
`pkg/scheduler/koordinator/apis/v1alpha1`: `PodGroup` and `PodGroupList` with
`minMember`, `minResources`, `scheduleTimeoutSeconds` and `status`, generated
deepcopy, and registration under `scheduling.sigs.k8s.io/v1alpha1`.

- The upstream `sigs.k8s.io/scheduler-plugins` types cannot be reused: one Go
  type registered under two groups makes the controller-runtime client
  ambiguous.
- Vendoring `github.com/koordinator-sh/koordinator` is not worth it. `apis` is
  not a separate module, and the root module pulls in `k8s.io/kubernetes`.

#### Relationship to the scheduler-plugins Backend

The `scheduler-plugins` backend is not changed. Removing or renaming its
labels would change the pod template of every existing gang-scheduled role.
Only the documentation changes: `doc/reference/variables.md` stops calling
`pod-group.scheduling.sigs.k8s.io/name` a working Koordinator integration and
points to `--scheduler-name=koordinator`. ACK's scheduler is a separate
product; this KEP makes no claim about its behavior.

### Part 2: Network Topology-Aware Scheduling

#### API

The new fields are v1alpha2 only. `CoordinatedPolicy` has no v1alpha1
version.

```go
// SchedulingCoordinationStrategy defines scheduling coordination for roles.
type SchedulingCoordinationStrategy struct {
    // +optional
    Gang *GangSchedulingStrategy `json:"gang,omitempty"`

    // NetworkTopology constrains where the gang's pods may be placed in the
    // cluster's network topology. It requires gang in the same rule, and the
    // backend selected by --scheduler-name must support it.
    // +optional
    NetworkTopology *NetworkTopologyStrategy `json:"networkTopology,omitempty"`
}

// NetworkTopologyStrategy holds network topology constraints by scope.
// At least one scope must be set.
type NetworkTopologyStrategy struct {
    // Group places every pod of every gang-covered role into one domain at
    // the given level. At most one rule in a CoordinatedPolicy may set it,
    // and that rule must list every gang-covered role.
    // +optional
    Group *NetworkTopologyConstraint `json:"group,omitempty"`

    // Instance places the pods of each role instance of this rule's
    // gang-covered roles into one domain at the given level. Different
    // instances may use different domains. A role may receive an instance
    // constraint from at most one rule.
    // +optional
    Instance *NetworkTopologyConstraint `json:"instance,omitempty"`
}

// NetworkTopologyConstraint is a single topology constraint.
type NetworkTopologyConstraint struct {
    // Level names the topology level the pods must not span beyond, as the
    // backend's topology model names it: a Volcano tier name, or a
    // Koordinator ClusterNetworkTopology topologyLayer.
    // +kubebuilder:validation:MinLength=1
    // +kubebuilder:validation:MaxLength=253
    // +required
    Level string `json:"level"`

    // Mode is Required or Preferred. Unset means Required.
    // +kubebuilder:validation:Enum=Required;Preferred
    // +optional
    Mode NetworkTopologyMode `json:"mode,omitempty"`
}

type NetworkTopologyMode string

const (
    NetworkTopologyModeRequired  NetworkTopologyMode = "Required"
    NetworkTopologyModePreferred NetworkTopologyMode = "Preferred"
)

// GetMode returns the mode, defaulting to Required.
func (c *NetworkTopologyConstraint) GetMode() NetworkTopologyMode
```

Shape choices, following `.agents/skills/rbg-conventions`:

- `NetworkTopology` is a `*T` under the existing `scheduling` struct, so
  `omitempty` drops it when unset and stored policies serialize unchanged.
- `level` is `+required` because topology level names are defined by each
  cluster's topology model (`spine`, `block`, `spineLayer`,
  `volcano.sh/hypernode`, and so on) and have no sensible default. `mode` is
  `+optional` because `Required` is the common case; `mode` has no schema
  default and its default (`Required`) lives in `GetMode()`. A schema default
  would be allowed for a brand-new struct, but the getter keeps "unset" visible
  and matches `GangSchedulingStrategy`.
- `MinLength`, `MaxLength` and `Enum` are plain OpenAPI checks. There is no
  CEL: these fields sit inside the unbounded `spec.policies` array, where the
  CEL cost estimator already rejected rules for `minReplicas`.

#### Admission Validation

`ValidateCoordinatedPolicyGang` is renamed to `ValidateCoordinatedPolicyScheduling`
and gains these self-contained rules:

| Rule | Reason |
|---|---|
| `networkTopology` requires `gang` in the same rule | Topology is attached to PodGroups |
| `networkTopology` sets at least one of `group` and `instance` | An empty strategy would look effective and do nothing |
| At most one rule sets `group` | Every backend has one gang-wide topology slot |
| The rule that sets `group` lists every gang-covered role of the policy | Otherwise the constraint would apply to roles that rule does not name |
| A role gets `instance` from at most one rule | Two levels for one instance are ambiguous |
| Backend capability, see [Capability Matrix](#capability-matrix) | Reject what the backend cannot express, before anything is created |

The single `perRoleGangMinimumsSupported bool`, threaded today through
`bootstrapWebhookCerts` and `CoordinatedPolicy.SetupWebhookWithManager`,
becomes a struct:

```go
type SchedulingCapabilities struct {
    PerRoleGangMinimums     bool
    GroupNetworkTopology    bool
    InstanceNetworkTopology bool
}
```

`cmd/rbgs/main.go` fills it from `--scheduler-name`. The controller runs the
same validation again at reconcile, so a policy written with
`--enable-webhooks=none` still fails safely, as `IncompatibleGangConfig`.

All of these rules are new and only constrain new fields, so no stored object
can violate them.

#### Capability Matrix

| Capability | scheduler-plugins | volcano (`>= 1.14.4`) | koordinator (`v1.8`) |
|---|---|---|---|
| All-or-nothing gang | ✓ | ✓ | ✓ (GangGroup) |
| Per-role minimums (`minReplicas`) alone | ✗ admission | ✓ if the CRD has `subGroupPolicy` (reconcile probe) | ✓ for `subGroupSize == 1` (reconcile check) |
| `networkTopology.group` (`Required` — initial gang placement) | ✗ admission | ✓ if the CRD has `spec.networkTopology` and a `HyperNode` with `spec.tierName == level` exists (reconcile check) | ✓ if `ClusterNetworkTopology` `default` defines `topologyLayer == level` (reconcile check; requires `awareNetworkTopology: true` in `koord-scheduler`) |
| `networkTopology.group` (`Required` — pod replacement & scale-up stay in original domain) | ✗ | ✓ via `AllocatedHyperNode` recovery | ✗ not guaranteed (`once-satisfied` bypasses topology context; solver assumes no bound pods) |
| `networkTopology` combined with `minReplicas < replicas` | ✗ admission | ✓ | ✗ rejected at reconcile in Alpha (`PlacePods` sizes `DesiredOfferSlot` from all Pending pods, not `minMember`) |
| `networkTopology.group` (`Preferred`) | ✗ admission | ✓ general best-effort compact placement (`mode: soft`, tier-agnostic) | ✓ general best-effort compact placement (`PreferGather`, tier-agnostic) |
| `networkTopology.instance` | ✗ admission | ✓ if the CRD has `subGroupPolicy[].networkTopology` and `Required` `level` exists in `HyperNode` CRs (reconcile check); RoleInstanceSet roles only | ✗ admission in Alpha |
| Gang covering roles connected by `role.dependencies` | ✗ rejected at reconcile | ✗ rejected at reconcile | ✗ rejected at reconcile |

Volcano probing extends the existing TTL-cached CRD schema probe
(`supportsSubGroupPolicy`) instead of trusting a version number, and adds a
reconcile-time existence check for `Required` `level` against cluster topology
objects (`HyperNode` on Volcano, `ClusterNetworkTopology` `default` on
Koordinator). The vendored `volcano.sh/apis` v1.14.4 already has
`PodGroupSpec.NetworkTopology` and `SubGroupPolicySpec.NetworkTopology`, so no
dependency bump is needed.

#### Volcano Translation

| RBG | Volcano PodGroup |
|---|---|
| `group.level` | `spec.networkTopology.highestTierName` |
| `instance.level` | `spec.subGroupPolicy[<role>].networkTopology.highestTierName` |
| `Required` / `Preferred` | `mode: hard` / `mode: soft`, always written explicitly |

Story 2 on Volcano, with 4 prefill and 4 decode replicas of size 2:

```yaml
apiVersion: scheduling.volcano.sh/v1beta1
kind: PodGroup
metadata:
  name: pd-demo
  annotations:
    rbg.workloads.x-k8s.io/managed-network-topology: "true"
spec:
  minMember: 16
  networkTopology:
    mode: hard
    highestTierName: spine
  subGroupPolicy:
    - name: prefill
      subGroupSize: 2
      minSubGroups: 4
      labelSelector:
        matchLabels:
          rbg.workloads.x-k8s.io/group-name: pd-demo
          rbg.workloads.x-k8s.io/role-name: prefill
      matchLabelKeys: ["rbg.workloads.x-k8s.io/role-instance-name"]
      networkTopology:
        mode: hard
        highestTierName: block
    - name: decode
      # same shape
```

Today the Volcano backend builds `subGroupPolicy` only when `minReplicas` is
non-empty. With `instance` set and no minimums, it builds the same entries it
already builds for all-or-nothing roles (`minSubGroups = replicas`) via
`buildGangSpec`, and adds `networkTopology`. A PodGroup without topology is
built exactly as today.

**Upgrade-safe `spec.networkTopology` management.** The released Volcano
backend never writes `podGroup.Spec.NetworkTopology`, so an existing cluster
may have `spec.networkTopology` populated on a Volcano PodGroup by an operator
or an external webhook. Unconditionally comparing `podGroup.Spec.NetworkTopology`
against `nil` would wipe that constraint on the first reconcile after upgrade.
Instead, `createOrUpdate` tracks RBG ownership of `spec.networkTopology` with
the annotation `rbg.workloads.x-k8s.io/managed-network-topology: "true"`:

- When `GroupTopology != nil`: write `podGroup.Spec.NetworkTopology` and set
  `rbg.workloads.x-k8s.io/managed-network-topology: "true"`.
- When `GroupTopology == nil` and the PodGroup carries
  `rbg.workloads.x-k8s.io/managed-network-topology: "true"` (the user removed a
  policy that RBG previously wrote): clear `podGroup.Spec.NetworkTopology = nil`
  and delete the marker annotation.
- When `GroupTopology == nil` and the marker annotation is absent (RBG has
  never managed `spec.networkTopology` on this PodGroup): leave
  `podGroup.Spec.NetworkTopology` untouched and write no marker annotation.

#### Koordinator Translation

| RBG | Koordinator |
|---|---|
| `group.level` | `gatherStrategy[0].layer` in `gang.scheduling.koordinator.sh/network-topology-spec` |
| `Required` / `Preferred` | `MustGather` / `PreferGather` |

Story 2 (`group` part) on Koordinator, with 4 prefill and 4 decode replicas of
size 2 (every role's PodGroup in the GangGroup carries the same
`gang.scheduling.koordinator.sh/network-topology-spec` annotation):

```yaml
apiVersion: scheduling.sigs.k8s.io/v1alpha1
kind: PodGroup
metadata:
  name: pd-demo-prefill
  namespace: default
  labels:
    rbg.workloads.x-k8s.io/group-name: pd-demo
    rbg.workloads.x-k8s.io/role-name: prefill
  annotations:
    gang.scheduling.koordinator.sh/groups: '["default/pd-demo-decode","default/pd-demo-prefill"]'
    gang.scheduling.koordinator.sh/total-number: "8"
    gang.scheduling.koordinator.sh/network-topology-spec: '{"gatherStrategy":[{"layer":"spine","strategy":"MustGather"}]}'
spec:
  minMember: 8
  scheduleTimeoutSeconds: 60
---
apiVersion: scheduling.sigs.k8s.io/v1alpha1
kind: PodGroup
metadata:
  name: pd-demo-decode
  # same annotations and spec (role-name: decode)
```

The value is produced by marshaling a local struct with Koordinator's JSON
field names (`gatherStrategy`, `layer`, `strategy`, `podCountMultiple`, from
`apis/extension/network_topology.go`), so the bytes are stable across
reconciles.

`instance` is rejected in Alpha. The closest Koordinator tool is
`podCountMultiple` combined with the per-pod `network-topology-index`
annotation. That annotation would have to be stamped on each pod at creation
by the RoleInstance controller, and whether it produces whole-instance
placement must be shown first (see [Beta](#beta)).

### Controller Flow

```
RBG Reconcile
  ├─ ResolveGangStrategy(ctx, rbg)                          (existing step)
  │    ├─ merge gang rules → Roles, MinReplicas             (existing)
  │    ├─ collect networkTopology → GroupTopology,
  │    │   InstanceTopology                                  (new)
  │    ├─ re-run the admission rules for the active backend  (new; catches --enable-webhooks=none)
  │    └─ reject gang covering both ends of role.dependencies (new; prevents cold-start deadlock)
  ├─ gangScheduler.ReconcilePodGroup(ctx, rbg, strategy, …)
  │    ├─ scheduler-plugins: unchanged; topology non-nil → IncompatibleGangConfigError
  │    ├─ volcano: probe CRD features → validate Required level in HyperNodes →
  │    │   build spec (+networkTopology & managed marker) → create/update
  │    └─ koordinator: probe CRDs → validate Required level in ClusterNetworkTopology →
  │         check minReplicas sizes & reject topology + (minReplicas < replicas) →
  │         build per-role PodGroups (+groups, total-number, topology) → create/update → delete stale
  ├─ setGangConfiguredCondition / handleIncompatibleGangConfig   (existing)
  └─ reconcileRoles → InjectPodSchedulingFields                 (topology ignored)
```

### Failure Handling and Status

Every new configuration failure goes through the existing KEP-430 path:
`IncompatibleGangConfigError` sets `GangConfigured=False` with reason
`IncompatibleGangConfig` (or `SchedulerUnsupported` in `Progressing`), emits
one warning event when the condition changes, pauses role creation and update
(cleanup of removed roles still runs), and requeues after 5 minutes. New
messages:

| Situation | Message names |
|---|---|
| Topology requested on `scheduler-plugins` (webhook bypassed) | Backend and field |
| Volcano CRD lacks `networkTopology` / `subGroupPolicy[].networkTopology`, or the HyperNode CRD is missing | Missing field or CRD |
| Koordinator `ClusterNetworkTopology` CRD or `default` CR missing | CRD or `default` CR |
| `Required` topology `level` does not exist in cluster `HyperNode`s (`spec.tierName`) or `ClusterNetworkTopology` `default` (`topologyLayer`) | Backend, `level`, and available levels |
| Koordinator `minReplicas` on a role with `subGroupSize > 1` | Role and size |
| Koordinator `networkTopology` combined with an effective `minReplicas < replicas` | Role, `minReplicas`, and `replicas` |
| Gang covers roles that have a `role.dependencies` edge between them | Upstream role and dependent role |
| `instance` on a role not backed by a RoleInstanceSet (Volcano) | Role |
| Admission rule violated (webhook bypassed) | Rule |

Pausing role creation is deliberate. A pod created without its topology
constraint would be placed anywhere and hold its accelerators, which defeats
the reason the user asked for the constraint.

**Updating `observeGangWaiting` in `rolebasedgroup_progressing.go`.** Existing
`observeGangWaiting` (`internal/controller/workloads/rolebasedgroup_progressing.go:507`)
only queries `scheduling.volcano.sh/v1beta1` and `scheduling.x-k8s.io/v1alpha1`
by the single name `rbg.Name`. With per-role `<rbg>-<role>` PodGroups on
Koordinator, it would never observe Koordinator gang waiting and could read a
leftover PodGroup from a previous backend. It is updated to:

1. Query **only the active backend's GVK** (`--scheduler-name`).
2. For Volcano and `scheduler-plugins`, check `rbg.Name`; for Koordinator,
   check every expected `<rbg>-<role>` PodGroup (`koordinator.PodGroupName`)
   for gang-covered roles with desired replicas `> 0`, verifying controller
   ownership (`podGroupControlledByRBG`, matching `rbg.UID`).
3. Evaluate Koordinator's `PodGroup.status.phase` state machine accurately: in
   `koord-scheduler` (`pkg/scheduler/plugins/coscheduling/controller/podgroup.go`),
   as soon as a role's Pending pods are created (`len(pods) >= spec.minMember`),
   the phase advances from `Pending` to `PreScheduling` and then `Scheduling`
   even while `status.scheduled == 0 < spec.minMember` (before reaching
   `Scheduled` / `Running`). For `scheduling.sigs.k8s.io/v1alpha1`, a PodGroup
   is therefore waiting when `status.phase` is `""`, `"Pending"`, or
   `"PreScheduling"`, or when `status.phase == "Scheduling"` and
   `status.scheduled < spec.minMember`. The RBG reports `WaitingForGang` if any
   expected member PodGroup is waiting.

### Rendering and Upgrade Safety

| Object | RBG without the new features | RBG using them |
|---|---|---|
| RoleInstanceSet / pod templates | Unchanged | Unchanged by topology. The koordinator backend injects `schedulerName` and its PodGroup label, as other backends do today |
| Revision hashes | Unchanged | Unchanged by topology, which never enters a template |
| Volcano PodGroup | Byte-identical spec and metadata (pre-existing external `spec.networkTopology` preserved; `subGroupPolicy` as today) | Gains `networkTopology` fields and `rbg.workloads.x-k8s.io/managed-network-topology: "true"` |
| scheduler-plugins PodGroup | Unchanged | Not applicable (rejected) |
| Services, ConfigMaps | Unchanged | Unchanged |

**Switching `--scheduler-name` on a cluster with running gang workloads.**
Changing `--scheduler-name` modifies `pod.spec.schedulerName` and PodGroup
labels/annotations in the rendered `RoleInstanceSet` template. Because
`pod.spec.schedulerName` is immutable on existing Pods, `RoleInstanceSet`
rolls Pods according to `maxUnavailable`. If a 4-replica gang role rolls one
Pod at a time (`maxUnavailable: 1`) while the new PodGroup requires
`minMember: 4`, the first replacement Pod waits in the new backend's PodGroup
for 4 new members while the other 3 old Pods still carry the previous
backend's labels, and the rollout waits for the first new Pod to become Ready
— a deadlock. Operators can choose between two migration paths depending on
whether service interruption is acceptable:

1. **Zero-downtime rolling migration (for single-pod instance roles):**
   - Temporarily set `minReplicas: 1` (or `<= maxUnavailable`) for each
     gang-covered role in `CoordinatedPolicy` so the new backend's PodGroup sets
     `minMember` low enough for each replacement batch to schedule on its own.
   - Switch `--scheduler-name` (Helm
     `controller.features.gangScheduling.schedulerName`), restart the
     controller, and let `RoleInstanceSet` roll the Pods one by one without
     service interruption.
   - Once all Pods are running on the new scheduler, remove the temporary
     `minReplicas` override (or restore its target value) in
     `CoordinatedPolicy`. Because adding or removing `minReplicas` updates only
     `PodGroup.spec.minMember` and never alters the Pod template, the running
     Pods are not restarted. Finally, delete the leftover PodGroups from the
     previous backend.
2. **Whole-gang replacement in a maintenance window (brief downtime, required
   when initial full-gang topology placement or `subGroupSize > 1` on
   Koordinator must be enforced at switch time):**
   - Set `maxUnavailable: 100%` on the roles (or recreate the RBG) when
     switching `--scheduler-name` so all Pods of the gang are recreated and
     scheduled together by the new backend, then clean up the old backend's
     PodGroups once the old-revision Pods are gone.

Automatic lossless migration after changing the global `--scheduler-name` flag
is intentionally out of scope: switching the cluster-wide scheduler backend on a
live cluster is rare and would introduce unnecessary controller complexity.

### Chart, Manifests and RBAC

- RBAC markers in `internal/controller/workloads/rolebasedgroup_controller.go`:
  - `groups=scheduling.sigs.k8s.io,resources=podgroups,verbs=get;list;watch;create;update;patch;delete`
  - `groups=topology.volcano.sh,resources=hypernodes,verbs=get;list;watch`
  - `groups=scheduling.koordinator.sh,resources=clusternetworktopologies,verbs=get;list;watch`
  Regenerate `config/rbac/role.yaml`, and update
  `deploy/helm/rbgs/templates/rbac/clusterrole.yaml` and
  `deploy/kubectl/manifests.yaml`. (If a namespace-scoped cache is configured,
  `HyperNode` and `ClusterNetworkTopology` are cluster-scoped kinds and must be
  exempted from namespace field selectors, following
  `.agents/skills/rbg-conventions/references/controller-patterns.md`.)
- Helm `controller.features.gangScheduling.schedulerName` documents
  `koordinator`, and `controller.features.gangScheduling.schedulerProfileName`
  documents its `koord-scheduler` default for that backend. Chart defaults do
  not change.
- `--scheduler-name` and `--scheduler-profile-name` help text is updated.
- `make manifests generate` for the CoordinatedPolicy CRD. The chart CRDs move
  with it.

### Items to Verify During Alpha

The points below come from reading code or documentation. Each must be checked
against a real scheduler during Alpha, and the KEP updated with the result,
before Alpha is complete:

1. ~~On koord-scheduler, the current `scheduler-plugins` backend leaves pods
   Pending with `gang has not init`.~~ Verified on 2026-12-05, see
   [Koordinator Today](#koordinator-today).
2. A GangGroup whose members are all at their full counts behaves like one
   PodGroup with the summed `minMember`, including Strict-mode cycle resets.
3. A GangGroup member that does not exist yet holds the whole group.
4. koord-scheduler requires the same `network-topology-spec` on every member
   of a GangGroup (Koordinator documentation).
5. ~~Which Volcano version introduced tier names for `highestTierName`, and how
   misspelled tier names behave.~~ Verified on 2026-12-06 against Volcano
   source: `v1.14.0` fails to propagate `highestTierName` into cloned
   `SubJobInfo.networkTopology` before `buildAllocateContext`, which `v1.14.4`
   fixed via `Session.adjustNetworkTopologySpec()`. Both `v1.14.0` and `v1.14.4`
   only log a warning when `highestTierName` is missing from
   `HyperNodeTierNameMap` and fall back to `IsHardTopologyMode() == false`; the
   controller therefore checks `HyperNode` `spec.tierName` existence in Alpha.
   Verify on a live cluster that Volcano accepts updates to
   `spec.networkTopology` on an existing PodGroup.
6. The Volcano CRD defaults (`mode: hard`, `subGroupSize: 1`,
   `minSubGroups: 0`) do not cause update loops with explicitly written
   fields.

### Test Plan

#### Prerequisite testing updates

None. Existing gang tests stay as they are and must keep passing unchanged.
That is part of the upgrade proof.

#### Unit tests

- `pkg/scheduler/koordinator`: PodGroup set for all-or-nothing and per-role
  strategies, `minMember` / `total-number` / `groups` values, name truncation
  and hashing, the `subGroupSize > 1` rejection, the `networkTopology` +
  `minReplicas < replicas` rejection, `ClusterNetworkTopology` `level`
  validation, stale PodGroup deletion order, adoption, foreign-UID refusal,
  controller-owned annotations winning over inherited ones, and the
  `schedulerName` default.
- `pkg/scheduler/volcano`: `networkTopology` at PodGroup and subgroup level,
  `mode` mapping, `HyperNode` `spec.tierName` validation, the subgroup build for
  `instance` without `minReplicas`, a byte-identical PodGroup spec when no
  topology is set, preservation of pre-existing external `spec.networkTopology`
  when `rbg.workloads.x-k8s.io/managed-network-topology` is absent, and
  clearing of `spec.networkTopology` when the user removes a previously
  RBG-managed topology policy.
- `pkg/scheduler/common`: topology resolution and merging across rules, and
  rejection of a gang covering roles connected by `role.dependencies`.
- `internal/controller/workloads`: `observeGangWaiting` across active backends,
  `<rbg>-<role>` Koordinator PodGroups (including `PreScheduling` and
  `Scheduling` with `scheduled < minMember`), and ignoring leftover PodGroups
  from inactive backends.
- `api/workloads/v1alpha2`: every admission rule, the capability matrix per
  backend, and `GetMode()`.

#### Integration tests

- Envtest upgrade guard in the style of
  `TestRoleInstanceSetReconciler_RestartPolicyUpgrade`: fixtures emitted by
  the released controller for gang RBGs on each existing backend keep their
  RoleInstanceSet templates, revision hashes and PodGroup specs (including a
  Volcano PodGroup fixture that already carries an externally set
  `spec.networkTopology`).
- A CoordinatedPolicy that sets `networkTopology` is rejected per backend
  according to the matrix. Policies without it are admitted as before.
- Koordinator backend against a CRD-only envtest (Koordinator PodGroup and
  `ClusterNetworkTopology` CRDs installed, no scheduler): create, scale, add
  and remove `minReplicas`, remove a role from coverage, disable the gang,
  delete a single `<rbg>-<role>` member PodGroup and verify that the runtime
  watch triggers RBG reconciliation and recreates it.
- Missing-CRD and unknown-`level` cases produce `GangConfigured=False` (with 0
  bound pods) and one event, and recover once the CRD or topology level appears.

#### e2e tests

- New CI leg with Koordinator v1.8 in kind (with `awareNetworkTopology: true`
  enabled in `koord-scheduler` config): an all-or-nothing gang releases
  together; with insufficient capacity all pods stay Pending and RBG reports
  `WaitingForGang`; deleting one `<rbg>-<role>` PodGroup triggers immediate
  recreation; per-role minimums on standalone roles.
- Topology legs on Volcano (`>= 1.14.4`) and Koordinator (`v1.8`) with node
  labels simulating two spines and four blocks:
  - `Required` initial gang placement keeps the gang in one spine, and an
    impossible `Required` keeps all pods Pending.
  - Misspelled `level` (`spnie` when cluster topology defines `spine`): RBG
    reports `GangConfigured=False` and the number of bound pods is 0.
  - Replacement pod after initial placement (Volcano `Required(spine)`): after
    the gang is bound in `spine-0` and `spine-0` is full while `spine-1` has
    free capacity, deleting one pod leaves the replacement pod Pending rather
    than binding it in `spine-1`.
  - `minReplicas < replicas` combined with `Required(spine)` (`replicas=4`,
    `minReplicas=2`, `spine-0` has capacity for 2 pods): Volcano dispatches 2
    pods in `spine-0` and keeps the remaining 2 Pending; Koordinator rejects
    the combination with `GangConfigured=False`.
  - `Preferred` packs pods into one domain when capacity allows and spreads
    across domains when a single domain is too small.
  - Volcano `instance` keeps each instance in one block.
- Before merge, runtime changes are also verified on the remote cluster with
  the kubectl checks in `.agents/skills/rbg-conventions/scripts/`, including
  `rbg-snapshot.sh` / `rbg-compare.sh` across a binary swap.

### Graduation Criteria

#### Alpha

- Koordinator backend: all-or-nothing gangs, per-role minimums for
  single-pod instances (without topology), runtime watch registration and
  `observeGangWaiting` support, full lifecycle, chart and RBAC.
- `networkTopology` API with `group` on Volcano and Koordinator, and
  `instance` on Volcano, including Alpha reconcile-time `level` existence
  validation against `HyperNode` and `ClusterNetworkTopology`.
- Admission rules, capability matrix, runtime safety net (including rejection
  of `role.dependencies` within a gang and `minReplicas < replicas` with
  topology on Koordinator).
- Every item in [Items to Verify During Alpha](#items-to-verify-during-alpha)
  resolved and this KEP updated to match.
- Unit tests, envtest upgrade guard, Koordinator and topology e2e legs.
- User documentation in English and Chinese, and the corrected
  `doc/reference/variables.md`.

#### Beta

- Koordinator `instance` scope (by `podCountMultiple` plus a per-pod index,
  or per-instance gangs), per-role minimums for multi-pod roles, and combining
  `minReplicas < replicas` with topology on Koordinator, each backed by e2e
  evidence.
- Full-lifecycle domain enforcement for replacements and scale-ups on
  Koordinator once upstream solver support lands.
- Topology e2e legs in CI on both backends.
- At least one release of Alpha use without design changes.

#### GA

- Two releases at Beta without API changes.
- Conformance-style e2e coverage for every cell of the capability matrix.

### Upgrade / Downgrade Strategy

- **Upgrade.** Nothing changes until a user sets `networkTopology` or an
  operator selects `koordinator`. The CoordinatedPolicy CRD gains optional
  fields only. Pre-existing external `spec.networkTopology` on Volcano
  PodGroups is preserved because the controller clears `spec.networkTopology`
  only when `rbg.workloads.x-k8s.io/managed-network-topology: "true"` is
  present.
- **Downgrade with `networkTopology` in use.** An older controller drops the
  unknown fields when it decodes the policy. Its Volcano update path rewrites
  `subGroupPolicy`, which removes subgroup topology, but it never touches
  `spec.networkTopology`, so a stale group constraint stays on the PodGroup.
  Remove `networkTopology` from policies and let the new controller reconcile
  before downgrading. Otherwise, clear `spec.networkTopology` by hand.
- **Downgrade with `--scheduler-name=koordinator`.** An older controller
  refuses to start with that value (`NewGangScheduler` returns an error).
  Follow the migration steps in
  [Rendering and Upgrade Safety](#rendering-and-upgrade-safety) and switch the
  flag back first. The Koordinator PodGroups stay owned by their RBGs and are
  garbage-collected with them. Delete them by label
  (`rbg.workloads.x-k8s.io/group-name`) after old-revision pods are gone to free
  them sooner.

### Version Skew Strategy

- The webhook and controller run in one binary, so they always share the
  capability struct.
- A CRD older than the controller prunes `networkTopology` on write, so the
  user sees the field disappear instead of a silently ignored constraint. The
  chart and the CRD upgrader ship the CRD with the controller.
- Backend version skew (a Volcano or Koordinator too old for a capability) is
  detected by CRD probing at reconcile and reported as `GangConfigured=False`.

## Production Readiness Review Questionnaire

### Feature Enablement and Rollback

**How can this feature be enabled or disabled in a live cluster?**
Koordinator backend: set `--scheduler-name=koordinator` (Helm
`controller.features.gangScheduling.schedulerName`) and restart the controller.
Network topology: set or remove `scheduling.networkTopology` in a
CoordinatedPolicy. There is no feature gate. Both are opt-in, and the backend
is a startup choice like it is today.

**Does enabling the feature change any default behavior?**
No. Defaults (`scheduler-plugins`, no topology) are unchanged.

**Can the feature be disabled after it is enabled?**
Yes. Removing `networkTopology` updates PodGroups on the next reconcile.
Switching the backend away from `koordinator` follows the migration steps in
[Rendering and Upgrade Safety](#rendering-and-upgrade-safety).

**What happens if the feature is enabled again after being disabled?**
The PodGroups are rebuilt from the current spec. No state is kept between
the two.

**Are there tests for enabling and disabling the feature?**
Yes: integration tests add and remove `networkTopology` and toggle gang
coverage on the Koordinator backend.

### Rollout, Upgrade and Rollback Planning

**How can a rollout or rollback fail, and can it affect running workloads?**
Running pods are never touched by topology changes. A misconfiguration pauses
role creation and update for the affected RBG only, which is the existing
gang behavior. A downgrade can leave a stale Volcano group constraint (see
[Upgrade / Downgrade Strategy](#upgrade--downgrade-strategy)).

**Which signals should trigger rollback?**
`GangConfigured=False` with reason `IncompatibleGangConfig` on RBGs that were
healthy before, or a rise in Pending pods of gang-scheduled roles.

**Were upgrade and rollback tested?**
To be done in Alpha: envtest hash guard, binary swap with `rbg-snapshot.sh` /
`rbg-compare.sh`, and a manual downgrade on a remote cluster.

**Does the rollout deprecate or remove anything?**
No. The `doc/reference/variables.md` claim about Koordinator is corrected,
not deprecated.

### Monitoring Requirements

**How can an operator determine whether the feature is in use?**
`kubectl get coordinatedpolicies -A -o json | jq '..|.networkTopology? // empty'`,
the controller's `--scheduler-name`, and the presence of
`podgroups.scheduling.sigs.k8s.io` objects labeled
`rbg.workloads.x-k8s.io/group-name`.

**How can a user determine whether the feature is working?**
`GangConfigured=True` on the RBG; PodGroup status from the scheduler
(`kubectl get podgroups.scheduling.sigs.k8s.io` or `podgroups.scheduling.volcano.sh`);
pod placement compared with the topology labels on nodes.

**What are the reasonable SLOs and SLIs?**
Placement quality is owned by the scheduler. RBG's part is that PodGroups
match the spec within one reconcile, which is observable through
`GangConfigured` and the existing reconcile metrics.

**Are any metrics missing?**
No new metric in Alpha. A per-reason count of `GangConfigured=False` may be
added in Beta if operators ask for it.

### Dependencies

**Does this feature depend on any specific services running in the cluster?**
Yes, on the chosen scheduler: koord-scheduler (Koordinator ≥ 1.7 for
network topology, tested with 1.8, with `awareNetworkTopology: true` enabled in
the `Coscheduling` plugin args) or Volcano (≥ 1.14.4 for `highestTierName`
across job and subgroup scopes, probed by CRD schema and `HyperNode` checks),
plus the topology objects the administrator maintains (HyperNodes or
`ClusterNetworkTopology`).

### Scalability

**Does enabling this feature add API calls?**
Koordinator backend: one PodGroup per covered role instead of one per RBG.
That means N creates on first reconcile and updates only when the spec
changes, plus one label-filtered list on reconcile to find stale PodGroups,
served from the informer cache. CRD probes are cached like the existing ones.
When `networkTopology` is set, the controller reads `HyperNode` or
`ClusterNetworkTopology` from the informer cache to validate `level`.

**Does enabling this feature introduce new API types?**
No new RBG kinds. It adds fields to CoordinatedPolicy and uses Koordinator's
existing PodGroup type.

**Does enabling this feature add cloud-provider calls?**
No.

**Does enabling this feature increase the size or number of existing API objects?**
CoordinatedPolicy grows by a few fields. Volcano PodGroups grow by a few
fields. Koordinator adds one PodGroup per covered role.

**Does enabling this feature increase existing operation latency?**
No for RBG. Scheduling latency depends on the backend's topology algorithm.

**Does enabling this feature increase resource usage?**
One extra PodGroup informer (registered only for the active backend) and, when
the topology CRD is installed, one informer for `HyperNode` (Volcano) or
`ClusterNetworkTopology` (Koordinator).

**Can enabling this feature exhaust node resources?**
No.

### Troubleshooting

**How does the feature behave when the API server or etcd is unavailable?**
Like the rest of the controller: reconcile fails and retries. Nothing is
cached across restarts.

**What are the other known failure modes?**

| Symptom | Likely cause | Check |
|---|---|---|
| `GangConfigured=False`, message names a CRD, field, or topology `level` | Backend too old, topology CRD not installed, or `level` does not match any `HyperNode.spec.tierName` / `ClusterNetworkTopology` `topologyLayer` | `kubectl get crd hypernodes.topology.volcano.sh clusternetworktopologies.scheduling.koordinator.sh`, `kubectl get hypernodes`, `kubectl get clusternetworktopology default -o yaml` |
| `GangConfigured=False`, message names `minReplicas` with `networkTopology` or `dependencies` | Unsupported combination (Koordinator topology with `minReplicas < replicas`, or blocking `role.dependencies` inside one gang) | Adjust `minReplicas` / `networkTopology` or remove the intra-gang `dependencies` edge |
| Pods Pending, koord-scheduler reports `no candidate topology nodes can accommodate job` | Missing node labels, or not enough capacity in one domain | `kubectl get clusternetworktopology default -o yaml` (`status.detailStatus`) and the koord-scheduler log |
| Topology constraint ignored on Koordinator | `Coscheduling` plugin argument `awareNetworkTopology` is still at its `false` default in `koord-scheduler` config | Check the `koord-scheduler` ConfigMap / plugin args and set `awareNetworkTopology: true` |
| Pods Pending on Volcano with a network topology message | HyperNodes not covering the nodes or insufficient capacity in any single domain at that tier | `kubectl get hypernodes` |
| Pods Pending with no events | koord-scheduler rejected them in `PreEnqueue`, which emits no pod event (gang not yet complete, or not initialized); or `schedulerName` names a scheduler that is not running | `kubectl -n koordinator-system logs deploy/koord-scheduler \| grep "PreEnqueue failed"`, and `--scheduler-profile-name` against the deployed scheduler name |
| Koordinator pods annotated `gang.scheduling.koordinator.sh/timeout=true` | Gang wait time exceeded. koord-scheduler never retries such pods | Delete the pods. The RoleInstance controller recreates them |

**What should be done when SLOs are not met?**
Check the table above, then the scheduler's own diagnostics (for Koordinator,
the Coscheduling debug endpoint
`/apis/v1/plugins/Coscheduling/gang/<namespace>/<name>`).

## Implementation History

- 2026-12-05: KEP created (`provisional`) for the v0.10.0 roadmap
  ([#653](https://github.com/sgl-project/rbg/issues/653)).
- 2026-12-05: Reproduced on a cluster that the current backends do not give
  gang scheduling on koord-scheduler (see
  [Koordinator Today](#koordinator-today)).
- 2026-12-06: Updated capability matrix, Alpha `level` validation, watch and
  `observeGangWaiting` design, Volcano upgrade protection, and backend
  migration / dependency checks after source verification against Volcano
  v1.14.0/v1.14.4 and Koordinator v1.8.0.

## Drawbacks

1. Level names are backend-specific, so topology policies are less portable
   than a fixed vocabulary would make them.
2. The Koordinator backend creates several PodGroups per RBG, which is more to
   read than one.
3. Koordinator and Volcano do not offer the same capabilities. The matrix and
   admission errors make the gaps visible, but users must still learn them.

## Alternatives

1. **Make the scheduler-plugins backend work with Koordinator.** That would
   mean a second PodGroup in another group and changed labels on existing
   pods. It would alter templates for every existing gang workload and mix
   two schedulers' contracts in one backend.
2. **Koordinator gangs from pod annotations, without a PodGroup.** Then
   `min-available`, `total-number` and `groups` live in pod templates.
   Scaling a role would change every pod template, and policy edits would
   become pod updates.
3. **One Koordinator PodGroup per RBG.** Cannot express per-role minimums.
   Switching to per-role PodGroups later would change the pod label value.
4. **Vendor Koordinator's Go module.** It pulls in `k8s.io/kubernetes` and
   ties RBG to Koordinator's Kubernetes version. A few local types cost less.
5. **Topology in the RBG or role spec.** KEP-430 already placed scheduling
   coordination in CoordinatedPolicy. Splitting it would scatter one concern
   across two objects.
6. **Extend exclusive topology or render pod affinity.** That stays single
   level, cannot bin-pack the whole gang, and changes pod templates, which
   triggers rollouts.
7. **Kueue Topology Aware Scheduling.** It works at admission, through
   Kueue's own Workload objects, and needs Kueue integration that RBG does
   not have. It could be a future backend.
8. **A fixed level vocabulary (`Rack`, `Block`, `Spine`) with mapping
   configuration.** Adds a configuration surface and still needs per-cluster
   mapping. Can be layered on top later without breaking the passthrough
   form.

## Infrastructure Needed (Optional)

- A CI e2e leg that installs Koordinator v1.8 (Helm) in kind, next to the
  existing scheduler-plugins and Volcano legs in `.github/workflows/e2e-test.yml`.
  In kind, koordlet crash-loops (`inotify_add_watch /host-cgroup/kubepods.slice:
  no such file or directory`), so `helm install --wait` times out. koord-scheduler
  and koord-manager run and schedule gangs without it, so the leg must not wait
  on the koordlet DaemonSet.
- Topology e2e fixtures: node labels for a simulated spine/block layout,
  HyperNodes for Volcano, and a `ClusterNetworkTopology` for Koordinator.
