# KEP-173: Inactive Pod Handling Enhancement

<!-- toc -->
- [Background and Motivation](#background-and-motivation)
- [Goals](#goals)
- [Non-Goals](#non-goals)
- [Design Proposal](#design-proposal)
  - [User Stories](#user-stories)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Design Details](#design-details)
  - [New Detection Functions](#new-detection-functions)
  - [RoleInstance Controller Changes](#roleinstance-controller-changes)
  - [RestartPolicy Handling Matrix](#restartpolicy-handling-matrix)
  - [Test Plan](#test-plan)
<!-- /toc -->

## Two Levels of Failed Pod Handling

This KEP addresses two distinct levels of handling when a Pod enters Failed state (Evicted, UnexpectedAdmissionError, etc.). Understanding this separation is critical for correct implementation.

### Level 1: Delete Failed Pod (All RestartPolicies)

| Aspect | Description |
|--------|-------------|
| **Trigger** | Pod enters Failed state (Phase=Failed) |
| **Handler** | RoleInstance Controller (`instance_scale.go`) |
| **Behavior** | Delete Failed pod, then create replacement on next reconcile |
| **Why delete first** | `hasOrphanPod` blocks creation when same-name pod still exists |
| **Key point** | This follows native K8s StatefulSet behavior - Failed Pods with fixed names must be deleted before replacement |

### Level 2: Recreate Entire Instance (RecreateRoleInstanceOnPodRestart only)

| Aspect | Description |
|--------|-------------|
| **Trigger** | An armed `RecreateRoleInstanceOnPodRestart` policy detects Failed phase, a desired member observed deleting, or an unexpected ordinary-container restart |
| **Handler** | RoleInstance Controller (`instance_scale.go` → `shouldRecreateInstance`) |
| **Behavior** | Delete ALL pods (active + inactive) → recreate entire Instance |
| **Key point** | Maintains Instance-level consistency; only the affected Instance is recreated |

### Container Restart Handling

| Aspect | Description |
|--------|-------------|
| **Trigger** | Container inside Pod restarts (RestartCount increases) |
| **Handler** | Native RoleInstance controller; LWS controller for LeaderWorkerSet-backed roles |
| **restartPolicy involved** | `RecreateRoleInstanceOnPodRestart`: recreate the affected native instance or LWS group |
| **Key point** | Native RoleInstance handles ordinary-container restarts with the activation, generation/revision and in-place-update guards below. The LWS backend delegates to LWS v0.7's ungated `RecreateGroupOnPodRestart`; it does not use the native Ready gate or `activateAfter`. |

### Why Two Levels

The RoleInstance Controller handles Failed pods in a two-level approach:

1. **Level 1 (pod-level replacement)**: For `RestartPolicy=None`, a Failed pod is deleted, then normal reconciliation detects the missing pod and creates a replacement. This is analogous to how StatefulSet handles Failed pods with ordinal identity.

2. **Level 2 (Instance-level recreation)**: For an armed `RestartPolicy=RecreateRoleInstanceOnPodRestart`, a Failed pod can trigger recreation of the entire RoleInstance (all pods deleted and recreated together), subject to the guards below. This ensures Instance-level consistency for tightly-coupled multi-pod workloads.

## Policy Compatibility

There is one recreate policy, `RecreateRoleInstanceOnPodRestart`, and two orthogonal
settings describe it:

- `type` says *what* recreates the instance.
- `restartPolicyConfig.activateAfter` says *when* those triggers are armed.

The triggers are unexpected container restarts, Failed Pods, and loss of a desired member
Pod, either observed while Terminating or missing from a group latched Ready at its current
generation (see below). Member loss is part of the default policy: it is not a
separate opt-in, because a lost member that is silently replaced on its own is the failure
mode #542 reports, and LeaderWorkerSet already behaves this way under the same policy name.

`activateAfter` default is `Ready`:

- `Ready` — triggers are armed once the instance has been Ready at its current generation.
  Creation and scale-up therefore keep the protection from #348/#349, and any spec change
  (which bumps the generation) re-arms that protection by construction.
- `Created` — triggers are armed as soon as the instance exists, which also covers
  failures that happen before the instance first becomes Ready. The `Restarting`
  guard is scoped to one recreation wave: it releases once the pre-restart Pods are
  gone, so repeated pre-Ready recreations are bounded by the exponential backoff
  ([#563](https://github.com/sgl-project/rbg/issues/563)).

The stability fact is persisted as `status.lastReadyGeneration`, the `metadata.generation`
at which the instance was last Ready. Gating on the live `RoleInstanceReady` condition
instead would be unsound: status is written after scaling, so a fault flips the condition
to False before the restart signal becomes visible, and the policy would never fire again.

A desired member that disappears without ever being observed as Terminating counts as lost
once the instance is known to have had every member in its current group: `readyPolicy:
AllPodReady` (an unset or unknown policy resolves to `AllPodReady`; only `None` is excluded),
`status.lastReadyGeneration` equal to the generation, and no `Restarting`
condition, which a recreation wave keeps until the replacement group is Ready
([#562](https://github.com/sgl-project/rbg/issues/562),
[#566](https://github.com/sgl-project/rbg/issues/566)). NotReady alone is not a trigger and a
NotReady timeout is deferred to [#380](https://github.com/sgl-project/rbg/issues/380).

Compatibility notes:

- The default policy intentionally gains the readiness latch and the Terminating-member and
  missing-member triggers; existing workloads do **not** retain identical runtime behavior.
  `lastReadyGeneration` starts at 0 and is populated on the next observed Ready. A Ready
  instance with an already Terminating desired member at upgrade can be rebuilt on the first
  reconcile, and so can an instance latched Ready at its generation, without a `Restarting`
  condition, that is missing a desired member. An existing
  instance stuck NotReady without a latch still needs manual deletion of the **RoleInstance**,
  not just one Pod.
- `activateAfter` has no CRD default and uses `omitempty`. Its getter resolves `Ready`, and
  the adapter writes it to the RoleInstance template only when explicitly set. The latch
  is status-only and not hashed. This avoids upgrade-only template/default materialization
  and rollout; it does not promise unchanged runtime behavior.
- Explicitly setting or changing `activateAfter` changes the serialized RoleInstance
  template and can roll the role, even when setting `Ready` where previously omitted.
  `RecreatePod` moves the RoleInstance spec in place; member Pods restart only
  when the revision changes a Pod-affecting field (`components`), so a
  policy-only change takes effect without Pod restarts. Sets that still use
  the legacy RoleInstanceSet lifecycle protocol and topology revisions also
  replace the RoleInstance objects themselves, while other stateless and
  stateful sets keep the RoleInstance identities. `InPlaceIfPossible`
  updates RoleInstance specs in place without Pod restarts for a policy-only change.
- Both served APIs accept the existing policy, but only v1alpha2 can express `activateAfter`.
  A v1alpha1 GET omits it from the response without changing persisted configuration or
  running behavior. A v1alpha1 read-modify-write drops it and resolves to `Ready`, just as it
  already drops backoff delays. An older writer, including a rolled-back controller, may
  drop the field when writing an object/template; the rollback alone does not rewrite stored
  objects. Losing the serialized field on a write can roll the role again: the spec moves
  and member Pods restart only if the same write also changes a Pod-affecting field, so this
  rollback-loss path typically restarts nothing by itself. See the [upgrade review](https://github.com/sgl-project/rbg/pull/559#issuecomment-6769631451).
- LeaderWorkerSet-backed roles keep the policy they had. They are not offered
  `activateAfter` because their behavior is already ungated (LWS's
  `RecreateGroupOnPodRestart` fires on `ContainerRestarted(pod) || PodDeleted(pod)`
  without a start or Ready gate), and the vendored LWS v0.7 adapter exposes no field to
  express the distinction.

## Bounded RoleInstance Recovery (phase 2)

This extends the whole-instance recovery path using the circuit-breaker contract of
[LWS KEP-820](https://github.com/kubernetes-sigs/lws/blob/cc5462087f10c3bef95e20dc452fc01c76513484/keps/820-distributed-preflight-check/README.md),
adapted to native RoleInstanceSet/RoleInstance ownership rather than LWS ordinals
and retained leader Pods. It does not add support to the backing LWS adapter.

### API and lifetime

`RestartPolicyConfig.maxGroupRestarts` is optional `*int32` with minimum zero. It
requires an explicit `RecreateRoleInstanceOnPodRestart` policy; `activateAfter`
selects its arming rule independently. `None` is rejected through schema validation.
CRD CEL on `RoleSpec` and the existing v1alpha2 admission webhooks reject newly
configured budgets on Deployment, StatefulSet and LeaderWorkerSet backends, for
both `leaderWorkerPattern` and `customComponentsPattern` in RoleBasedGroup and
RoleBasedGroupSet. Upgrade the CRDs, controller and webhook together before
configuring a budget. Role configuration is propagated to the native RI template.
The Kubernetes 1.28 baseline has no CRD validation ratcheting, so the backend
rule also rejects updates of stored roles that a webhook-less earlier build
admitted with an unsupported backend; such ignored budgets must be removed before
the CRD upgrade (see the failure-handling guide).

The budget is v1alpha2-only, following `activateAfter`: v1alpha1 GET omits it but
does not mutate persisted state; a v1alpha1 spec read-modify-write drops it and
therefore configures unlimited recovery. No new v1alpha1 API field, conversion
round-trip promise, or admission webhook is introduced. Users must manage
budgeted workloads through v1alpha2; conversion and API-server tests pin that
lossy-write boundary, including explicit zero.

RI status is the source of truth: `groupRestartCount`, `groupRestartRevision`, and
`restartBudgetExhausted`. RI UID is the per-replica identity. The opaque budget
revision combines the existing RI reconciler's selected ControllerRevision name
with a component-name-sorted size digest, because normal RI revisions exclude
component size. Budget processing receives the selected name directly, not
potentially lagging `status.updateRevision`; it never re-hashes typed Pod-template
JSON. Existing semantic revision matching preserves that name for serializer-only
drift, whereas real template changes select a new name and size changes alter the
digest. Policy, backoff, budget and RI metadata are excluded. A bare-digest
revision persisted by v0.9.0-alpha.5 and earlier builds is re-stamped in place
with the current identity, keeping count, exhaustion and recovery state; the
format change is not a topology change. An accepted group
rebuild consumes exactly one durable attempt only on a successful status
compare-and-swap (CAS). Conflicted or otherwise uncommitted attempts,
repeated/suppressed attempts and exhaustion termination consume none. A lost API
response does not undo a committed increment; retries use persisted accounting.
Persist accounting and restart tracking with optimistic locking before deleting any Pod,
after uncached RI UID/generation and owned failure-evidence revalidation. Keep the
budget mutation composable with additional durable bookkeeping in a single status CAS.

The durable budget is independent of backoff `restartCount`, which may reset after
a quiet period. Ready/quiet transitions and limit/backoff edits/removal on the
same RI do not reset budget accounting. For directly edited RIs, policy edits
also retain the topology budget. Configuration changes through RBG/RIS follow
the existing rollout strategy and may replace the RI. Unsetting the limit allows
unbounded recovery before
exhaustion without discarding an existing count. Zero stops at the first eligible
fault, not initial creation. Exhaustion is evaluated before backoff.

### Recovery configuration follows normal revisions

Budget and backoff fields remain part of the RIS template and participate in
its existing revision/update flow. Both RIS controllers apply the configuration
stored in the selected revision; there is no separate live synchronization,
revision overlay, or bypass of rollout constraints. A replacement RI starts its
own budget; an in-place policy/budget/backoff change alone does not reset the
existing RI's topology budget or clear exhaustion.

### LWS-compatible topology revisions

Component size is included in the budget revision, as it is in LWS's
`leaderWorkerTemplate` revision. Changing size therefore rolls the group using
the existing RIS update strategy and gives the new revision a fresh budget.
This applies to both healthy and exhausted old groups. The rollout is a planned
configuration change, not an accepted failure-recovery attempt. Do not add a
special RI-identity preservation path, Pod resize stamps or stateless surge
protocol for budget inheritance.

Replica count is outside the component topology/template identity. Scaling
`replicas` preserves the budget of surviving groups and starts new groups at zero.
Existing pause, partition, availability and lifecycle constraints remain unchanged.

For a non-exhausted RI, a topology revision change immediately resets only
`groupRestartRevision`, `groupRestartCount` (to zero), `restartBudgetExhausted`
(to false), and `Degraded`. Preserve `Restarting`, `restartCount`,
`lastRestartTime`, and the in-memory recreation wave. Do not wait for an old wave
to complete before resetting the budget; the existing #573 guard absorbs that
wave's own Terminating triggers until its original Pod UIDs disappear.

### Exhaustion, resource release, and status

Acquire the RI's `rbg.workloads.x-k8s.io/group-restart-budget-cleanup` finalizer
before persisting exhaustion and before any Pod retention/deletion. Healthy
budgeted RIs do not acquire it. Then persist `restartBudgetExhausted=true`, set RI
`Degraded=True` and `Progressing=True` with reason `GroupRestartBudgetExceeded`, and
force `RoleInstanceReady=False`. Suppress all replacement creation and updates. Add
the same finalizer to the COMPLETE owned group's Pods that can still receive it,
before requesting deletion of any of them. Already terminating Pods cannot gain
finalizers. Use owner-UID validation, optimistic
metadata patches and UID-only deletion preconditions so concurrent kubelet status
updates do not prevent deletion or accidentally target a same-name replacement.
Cleanup lists Pods matching the RI member selector and filters by controller UID.
Pods whose identifying labels or owner reference were manually changed are
outside RBG management and require operator cleanup. No cleanup claims or
independent Pod-finalizer controller are introduced. On an already-exhausted RI,
ensure the RI cleanup owner before retrying Pod retention/deletion, preserving
post-exhaustion recovery intent rather than treating it as a stale preannotation.

Accepted budgeted recovery emits `ReCreateInstance` only after the optimistic
status transaction succeeds, with its live triggering Pod/reason. Rejected,
backoff-delayed or duplicate budget attempts never emit a successful
accepted-rebuild event. Existing unbudgeted event behavior is unchanged.

Emit Warning `GroupRestartBudgetExceeded` after the successful exhausted status
CAS, including the live triggering Pod, reason, count and limit. Emit Normal
`GroupRestartBudgetRecovered` after a successful exhausted-to-false reset for
explicit recovery or a new topology revision. Retry polls do not repeat these
transition events. Events are best effort, with no exactly-once guarantee across
crashes or lost API responses.

Retained Pod API objects preserve status and coordinate recovery, not running
containers or resource reservations. Kubernetes 1.27+ kubelet deletion transitions
Pods to a terminal phase; only then are scheduled CPU/memory/GPU resources released.
Never synthesize Pod phases. Native kubelet/CRI logs are best effort, NOT guaranteed;
external log export is required for durable diagnostics. Healthy RI replicas remain
independent. Suppression survives process restarts and missing retained Pod objects.

### Recovery and teardown

Recovery is requested on the RI by the exact annotation
`rbg.workloads.x-k8s.io/recover=true`. On a non-exhausted budget-managed RI,
remove it on the next reconcile. Also defensively remove any pre-existing
annotation before the optimistic exhaustion status patch, so stale intent cannot
automatically recover a newly exhausted group. Post-exhaustion recovery first
retries termination of the old group, then releases only its Pod budget finalizers.
Do not clear exhausted status, counters or recovery intent until an authoritative
API list contains no old owned Pod objects. External finalizers and grace periods
may hold this barrier; neither a successful Delete nor Ready authorizes completion.

While explicit recovery or an exhausted topology-revision change waits, keep
`Degraded=True` with reason `GroupRestartBudgetExceeded` and a message reporting
the remaining old owned Pod-object count from the authoritative list after drain
attempts. Update that message only when the count changes; do not include elapsed
time or refresh it on retry polls. Preserve the waiting message through the
generic status reader/computation/writer path. `RoleInstanceReady=False` and
`Progressing=True` keep reason `GroupRestartBudgetExceeded`. No new API field is needed.

Only then commit the status reset, clearing suppression/count and backoff tracking,
then remove the RI budget finalizer and consume the annotation. A changed
topology/Pod template, including size, uses the same old-group barrier and cleanup
ordering when updating an exhausted RI directly. Failures or crashes are retried
through the leftover RI finalizer and/or recovery annotation; if the status reset
already committed, resume cleanup without resetting the budget again. RIS rollout
replacement follows teardown cleanup. Budget/backoff edits do not change the
budget revision on the same RI; changes through a RoleInstanceSet follow the
normal workload rollout behavior.

The RI cleanup finalizer acquired at exhaustion ensures background deletion cannot
remove the only cleanup owner before Pod finalizers are released. On RI deletion
(including scale-down/rollout replacement), remove only budget finalizers from Pods
still controlled by that RI UID, then remove its RI cleanup finalizer. Legacy
healthy cleanup owners from earlier implementations release owned Pod budget
finalizers before releasing the RI finalizer. Preserve all external RI and Pod
finalizers. Pods whose labels or owner reference were manually changed are outside
RBG cleanup and require operator intervention. Do not reset/charge counters,
interpret teardown as recovery, or create a replacement. The generic status writer
must preserve persisted budget fields and Degraded across stale cached writes
and enforce Ready=False while exhausted. Non-budget status handling is unchanged.

### Reconcile-scoped API observations

The normal Scale-to-Update call chain shares a budget preflight result and fresh
restart tracking only within that reconcile, keyed by RI UID, generation and
selected ControllerRevision. Nothing is stored on the shared control or reused
across reconciles. Independent Update calls still perform their own preflight,
since they do not receive a complete active-plus-inactive Pod snapshot.

At-limit healthy groups avoid uncached Pod LISTs when the complete informer
snapshot has no eligible trigger. Suspected faults still require live owned-Pod
evidence before exhaustion or an accepted-restart CAS. A snapshot that lags a new
fault only delays exhaustion until that Pod's watch event; it cannot overspend.
Exhausted steady-state polls skip per-Pod finalizer GETs for live-listed members
already retained or terminating; recovery drain and finalizer release skip them
for Terminating or never-retained members. Failed finalizer patches and
unfinished DELETEs remain retryable.
Keep the final status writer's read, restart-acceptance validation and post-drain
empty-list barrier. This optimization does not remove the safety requeue.

### State transition contract

The state labels below are **conceptual**, not new phases, conditions or API
fields. "Healthy" means non-exhausted, not necessarily Ready; "spent" means the
durable count has reached the configured limit but no subsequent eligible fault
has yet exhausted it. A wave is the existing #573 recreation guard, not a new
persisted Pod ledger. All actions retain the RI UID/generation, owned-Pod and
optimistic-lock checks described above.

| State | Guard | Action | Result |
| --- | --- | --- | --- |
| Healthy / spent | No eligible fault, including initial creation with limit zero | Continue normal reconciliation; preserve durable accounting through Ready and quiet periods | Non-exhausted; spent alone does not stop healthy creation |
| Healthy / spent | Trigger is unarmed or rollout/generation guard blocks it; backoff defers a rebuild only while budget remains | Do not accept a rebuild or emit an accepted-rebuild event | Count unchanged; exhaustion takes precedence over backoff on an eligible spent-budget fault |
| Healthy | Eligible live-validated fault, no active wave, backoff permits, count below limit | CAS the count increment and restart bookkeeping before deleting any Pod; emit `ReCreateInstance` only after success | Accepted wave; exactly one durable attempt, possibly now spent |
| Accepted wave | Original pre-restart Pod UIDs remain | Retry unfinished deletion for the existing wave; absorb its own Terminating triggers | Same wave and count; no duplicate charge or accepted-rebuild event |
| Accepted wave | Original Pod UIDs have disappeared | Complete the wave and release `Restarting` without requiring replacement Ready | Healthy / spent; next eligible fault is subject to backoff and budget |
| Healthy / spent | `recover=true` exists before exhaustion | Remove the stale annotation on reconciliation and defensively before the exhaustion CAS | No reset or future recovery entitlement; post-exhaustion intent is required |
| Spent | A new eligible fault is live-validated | Acquire RI cleanup owner and clear stale intent; CAS exhaustion before retaining/deleting the complete owned group | Exhausted and suppressed; count unchanged; best-effort `GroupRestartBudgetExceeded` transition event |
| Exhausted | Same revision, no explicit recovery; includes limit/policy/backoff edits | Ensure RI cleanup owner without clearing recovery intent; retry retention/deletion and preserve suppression | Exhausted; no count increment or repeat transition event |
| Exhausted | Exact post-exhaustion `recover=true` | Retry old-group termination, release only Pod budget finalizers, then authoritatively list remaining owned Pods | Recovery drain; suppression, accounting, RI cleanup owner and annotation retained |
| Exhausted | New component topology / Pod-template revision on the same RI | Use the same old-group drain barrier before changing budget revision or accounting | Revision drain; exhausted old revision remains suppressed until empty |
| Recovery / revision drain | Authoritative remaining list is nonempty | Keep `Degraded=True` and report remaining Pod-object count; change message only when count changes | Still waiting; Ready remains False with `GroupRestartBudgetExceeded`; external finalizers remain untouched |
| Recovery / revision drain | Authoritative remaining list is empty | CAS reset of revision/count/exhaustion, Degraded and wave/backoff tracking; only then release RI budget finalizer and consume explicit recovery annotation | Fresh budget after metadata cleanup; best-effort `GroupRestartBudgetRecovered` transition event |
| Reset committed / cleanup pending | RI budget finalizer or recovery annotation remains after a failure/crash | Idempotently finish owned Pod-budget-finalizer release, RI-owner release and annotation cleanup | Cleanup completes without another reset, charge or recovery event |
| Healthy / spent, including accepted wave | New component topology / Pod-template revision on the same RI | Immediately reset only budget revision/count/exhaustion and Degraded; preserve `Restarting`, `restartCount`, `lastRestartTime` and in-memory wave | Fresh topology budget without waiting for or resurrecting the old wave; its guard/backoff remain intact |
| Any budget-managed RI | Persisted `groupRestartRevision` is a bare legacy digest (no `/`) | Re-stamp it in place with the current identity via an optimistic status CAS | Same count, exhaustion, recovery intent and retained Pods; no reset or transition event |
| Any budget-managed RI | RI deletion, including rollout replacement or scale-down | Teardown: release only budget finalizers on Pods still owned by its UID, then the RI cleanup owner | Deletion can proceed; no recovery reset, restart charge or replacement creation |

An uncommitted/conflicted CAS does not authorize its corresponding Pod action or
emit its transition event. A lost API response may hide a committed CAS; retries
observe persisted state rather than charging or resetting again. Events are best
effort and transition-only, not a durable ledger or an exactly-once contract
across crashes or lost API responses. Once an accounting/reset CAS has committed,
retries finish that transition's remaining actions instead of committing it again.

### Downgrade prerequisites

A controller without budget support cannot release the budget cleanup finalizer
on RIs or Pods. Do not downgrade while cleanup is outstanding. Only RIs and Pods
still carrying the finalizer require pre-downgrade cleanup/teardown; healthy
never-exhausted and fully recovered RIs need no forced teardown. Let normal
reconciliation release legacy healthy cleanup owners. Keep the budget-aware
controller and current CRDs running, prevent affected parents from recreating
budgeted RIs, and let normal deletion/scale-down finish any required teardown.
Verify that no affected RI or Pod retains the finalizer before switching
controllers; unsetting the limit is not a substitute for cleanup. Remove budget
settings from source configuration before restoring replicas under the older
controller. Required teardown is disruptive, not workload-preserving. See the
[operational procedure](../../doc/features/failure-handling.md#controller-downgrade-prerequisites).
Rolling back to v0.9.0-alpha.5 after budget revisions were re-stamped makes
alpha.5 treat every budgeted RI as a topology change: spent budgets reset and
exhausted groups are released without `recover=true`, deleting retained Pods.
Collect diagnostics from retained Pods first. Upgrading again re-stamps the
alpha.5 value without a further reset.

### Verification

Unit coverage includes nil/zero/positive limits, exact counts, no quiet reset,
idempotent retention, complete-group termination including ignored/obsolete members,
foreign owner safety, already-deleting Pods, recovery, stale preannotations, limit
and policy edits, revision change, teardown, optimistic-lock failures and stale
status preservation.

Missing-member detection (#562/#566) also applies to budgeted restarts and is
re-checked against the live Pod list. Budgeted restarts reuse the existing wave guard and deletion
retry helpers from #573; the guard completes when the original Pod UIDs are gone,
not when replacements become Ready. No additional Pod ledger is introduced.
A NotReady timeout remains in issue #380 or a separate RFC.

## Background and Motivation

The RBG project has deficiencies in handling Pod abnormal states (e.g., Evicted, UnexpectedAdmissionError, Failed).

**Original root cause**: Native Kubernetes controllers treat Failed/Succeeded Pods as inactive and create replacements to maintain replica count. RBG's original implementation lacked handling for Pods that directly entered Failed state; same-name inactive Pods blocked replacement. The design below adds Failed-Pod cleanup and extends whole-instance recovery.

**Specific Issues**:

1. **Failed/Evicted Pod does not trigger replacement**
   - RoleInstance Controller treats Failed pods as inactive (correct) but doesn't delete them
   - `hasOrphanPod` detects same-name pod still exists, blocking replacement creation
   - Failed Pods stay indefinitely, causing reduced replica count

2. **Comparison with Native K8s Controllers**:
   - **Deployment (ReplicaSet)**: Ignores Failed pods (random names), creates new pod with different name
   - **StatefulSet**: Deletes Failed pod (ordinal names), then creates replacement with same name
   - **RoleInstance**: Must delete Failed pod (fixed names like StatefulSet), then create replacement

3. **DisruptionTarget handling limited to terminal pods**
   - Kubernetes 1.22+ introduced `DisruptionTarget` condition
   - RBG handles DisruptionTarget condition on terminal pods (Phase=Failed) but does not preemptively act before eviction completes
   - This matches K8s native controller behavior - controllers react after pod becomes terminal

**Example**: Suppose a Pod is Evicted due to node resource shortage, its Phase becomes Failed. Without this fix, the Failed Pod stays indefinitely because `hasOrphanPod` blocks replacement creation. The service operates with reduced replicas until manual intervention.

## Goals

- Correctly detect and handle Failed/Evicted/UnexpectedAdmissionError Pod states
- Delete Failed pods immediately so replacements can be created, without waiting for GC
- Follow Kubernetes native StatefulSet pattern for fixed-name pod replacement
- Retain the existing policy enum and creation/scale-up protection with `activateAfter: Ready`
- Add the desired-member Terminating trigger and persisted readiness latch to `RecreateRoleInstanceOnPodRestart` to recover from #542 when member termination is observed
- Offer `restartPolicyConfig.activateAfter: Ready | Created` so pre-Ready recovery is opt-in without adding a second policy type
- Support DisruptionTarget condition detection (K8s 1.22+)

## Non-Goals

- Succeeded phase alone does not trigger recreation (normal completion). A desired member observed deleting can still trigger recreation regardless of phase, including Succeeded.
- Do not add Unschedulable (PodScheduled=False) as a trigger; these Pods rely on K8s scheduler retry
- Do not introduce new `RestartPolicy` types. New behavior is expressed as a field on
  `RestartPolicyConfig` (`activateAfter`), so the policy enum stays two-valued and a role
  can be described on independent axes instead of by growing the enum
- Keep pre-Ready arming opt-in through `activateAfter: Created`; the default `Ready` keeps
  today's protection for creation and scale-up

## Design Proposal

### User Stories

#### Story 1: Evicted Pod Automatic Replacement

> As an operator, when a Pod is evicted due to node resource shortage, I want RBG to immediately detect it and create a replacement Pod, without waiting for GC cleanup.

**Expected Behavior**:

- After Pod is evicted, Phase becomes Failed, status.reason="Evicted"
- RoleInstance Controller detects Pod entering inactive state
- Failed pod is deleted, replacement pod created on next reconcile
- Active replica count restored automatically

#### Story 2: Failed Pod Triggers Instance Recreation

> As an operator with `RecreateRoleInstanceOnPodRestart` policy, when a Pod enters Failed state, I want the entire RoleInstance to be recreated for consistency.

**Expected Behavior**:

- Pod enters Failed state (e.g., Evicted, Error)
- `shouldRecreateInstance` detects Failed pod with RecreateRoleInstanceOnPodRestart policy
- All pods in the affected Instance are deleted and recreated together
- Only the affected Instance is recreated; other Instances remain untouched

#### Story 3: RestartPolicy=None Creates Replacement Pod

> As an operator with explicit RestartPolicy `None`, when a Pod enters Failed state, I want a replacement Pod created to maintain the desired replica count.

**Expected Behavior**:

- Pod enters Failed state
- Failed pod is deleted on next reconcile
- Replacement pod with same name created on subsequent reconcile
- Active replica count returns to desired count

### Risks and Mitigations

| Risk | Mitigation |
|------|------------|
| Extended trigger conditions may cause unexpected recreation loops | Default `Ready` activation uses current Ready, the generation-scoped readiness latch, or the existing recent-restart bypass; retain generation/revision guards and the `Restarting` guard |
| Frequent Failed Pod state transitions may increase controller load | Trigger on Failed phase or observed desired-member deletion, not NotReady or other intermediate conditions alone |
| DisruptionTarget condition depends on K8s 1.22+ | Also support traditional detection method (status.reason) to ensure backward compatibility |

## Design Details

### New Detection Functions

**Principle**: Prioritize reusing native Kubernetes functions, avoid redefining.

Native K8s functions available (can be used directly):

| Native Function | Location | Purpose |
|----------------|----------|---------|
| `kubecontroller.IsPodActive(pod)` | `vendor/k8s.io/kubernetes/pkg/controller/controller_utils.go` | Phase != Succeeded/Failed && DeletionTimestamp == nil |
| `podutil.IsPodTerminal(pod)` | `vendor/k8s.io/kubernetes/pkg/api/v1/pod/util.go` | Phase == Failed \|\| Phase == Succeeded |
| `kubecontroller.IsPodTerminating(pod)` | `vendor/k8s.io/kubernetes/pkg/controller/controller_utils.go` | !IsPodTerminal && DeletionTimestamp != nil |

**Note**: The project already uses `kubecontroller.IsPodActive` in `pkg/reconciler/roleinstance/utils/instance_utils.go`.

Add the following **helper functions** in `pkg/utils/pod_utils.go` (based on native functions and constants):

#### PodBecameInactive (State Transition Detection)

```go
import (
    kubecontroller "k8s.io/kubernetes/pkg/controller"
    podutil "k8s.io/kubernetes/pkg/api/v1/pod"
)

// PodBecameInactive checks if a Pod transitioned from active to inactive state.
// Used in predicates to capture state transition events.
func PodBecameInactive(oldPod, newPod *corev1.Pod) bool {
    if oldPod == nil || newPod == nil {
        return false
    }
    wasActive := kubecontroller.IsPodActive(oldPod)
    nowInactive := !kubecontroller.IsPodActive(newPod)
    return wasActive && nowInactive
}
```

#### IsPodEvicted

```go
// IsPodEvicted checks if a Pod was evicted due to resource shortage.
// Evicted Pod has Phase=Failed, status.reason="Evicted".
// Also supports DisruptionTarget condition (K8s 1.22+).
func IsPodEvicted(pod *corev1.Pod) bool {
    if pod == nil || !podutil.IsPodTerminal(pod) {
        return false
    }
    if pod.Status.Phase != corev1.PodFailed {
        return false
    }
    // Check DisruptionTarget condition (K8s 1.22+)
    // Native reasons: PreemptionByScheduler, TerminationByKubelet
    for _, cond := range pod.Status.Conditions {
        if cond.Type == corev1.DisruptionTarget {
            return true
        }
    }
    // Traditional detection: status.reason = "Evicted"
    return pod.Status.Reason == "Evicted"
}
```

#### IsPodUnexpectedAdmissionError

```go
// IsPodUnexpectedAdmissionError checks if a Pod failed due to admission issues.
func IsPodUnexpectedAdmissionError(pod *corev1.Pod) bool {
    if pod == nil || pod.Status.Phase != corev1.PodFailed {
        return false
    }
    return pod.Status.Reason == "UnexpectedAdmissionError"
}
```

#### GetPodInactiveReason

```go
// GetPodInactiveReason returns the specific reason for Pod being inactive.
// Based on podutil.IsPodTerminal and native constants.
func GetPodInactiveReason(pod *corev1.Pod) string {
    if pod == nil {
        return "PodNotFound"
    }
    if pod.DeletionTimestamp != nil {
        if podutil.IsPodTerminal(pod) {
            return "PodTerminatingTerminal"
        }
        return "PodTerminating"
    }
    if pod.Status.Phase == corev1.PodSucceeded {
        return "PodSucceeded"
    }
    if pod.Status.Phase == corev1.PodFailed {
        if IsPodEvicted(pod) {
            return "PodEvicted"
        }
        if IsPodUnexpectedAdmissionError(pod) {
            return "UnexpectedAdmissionError"
        }
        return "PodFailed"
    }
    return "Unknown"
}
```

### RoleInstance Controller Changes

**File**: `pkg/reconciler/roleinstance/sync/instance_scale.go`

**Scope**: Native RoleInstance Controller handles Pod Failed → replacement and the restart-policy triggers described below. LeaderWorkerSet-backed roles delegate their Pod lifecycle to LWS.

#### Understanding shouldRecreateInstance

The `shouldRecreateInstance` function exists to handle a special case:

**When an armed `RecreateRoleInstanceOnPodRestart` policy detects a failure**:

- Instead of just replacing one Pod, recreate the entire Instance
- Triggers include Failed phase, desired-member deletion and unexpected ordinary-container restarts
- This maintains Instance-level consistency on Pod failures

**When restartPolicy is `None`**:

- Pod Failed → delete Failed pod → next reconcile creates replacement Pod
- This pod-level replacement follows StatefulSet behavior

#### Conceptual Outline of shouldRecreateInstance

This is an outline, not replacement source code. The current implementation lives in
[`instance_scale.go`](../../pkg/reconciler/roleinstance/sync/instance_scale.go)
(`restartTriggersArmed`, `shouldRecreateInstance` and `shouldRecreateInstanceGuarded`):

1. Require the recreate policy, observed generation and converged current/update revisions.
2. For default `Ready`, arm on current Ready, `lastReadyGeneration == generation`, or the
   existing recent-restart bypass. `Created` bypasses the readiness gate, not the generation
   or rollout guards.
3. Skip initiation from Pods whose restart-trigger-policy annotation is exactly `Ignore`.
   A sibling's trigger still rebuilds all Pods, including ignored ones.
4. Check desired-member deletion (`deletionTimestamp`, irrespective of phase) and Failed
   phase before any in-place-update exemption. Scale-in ordinals are not desired members.
   Succeeded phase alone is not a trigger.
5. Skip container-restart detection for a Pod with `InPlaceUpdateReady=False`. For other
   Pods, check ordinary-container restarts against recorded in-place-update baselines.
   Init-container and native-sidecar restarts do not count.
6. The `Restarting` guard is scoped to one recreation wave: it blocks only while the
   pre-restart Pods are still being deleted, including with `Created`. Once they are all
   gone the wave is complete, the guard is released and a new failure may start another
   recreation, bounded by the existing backoff
   ([#563](https://github.com/sgl-project/rbg/issues/563)).

#### How Pod Failed → Replacement Pod Works (Two Levels)

The `calculateDiffsWithExpectation` function handles Pod Failed in two levels:

##### Level 1: Delete Failed Pods (applies to ALL RestartPolicies)

Failed pods must be deleted first because they block replacement creation (`hasOrphanPod` detects the same-name pod still exists):

```go
// Delete inactive (Failed) pods so that replacements can be created on next reconcile.
for _, p := range inactivePods {
    if p.Status.Phase == v1.PodFailed && p.DeletionTimestamp == nil {
        toDeletePods = append(toDeletePods, p)
    }
}
```

##### Level 2: Instance Recreation (only RecreateRoleInstanceOnPodRestart)

When `shouldRecreateInstance` returns true, ALL pods (active + inactive) are deleted and recreated:

```go
allPods := make([]*v1.Pod, 0, len(pods)+len(inactivePods))
allPods = append(allPods, pods...)
allPods = append(allPods, inactivePods...)
if shouldRecreateInstance(updateInstance, allPods) {
    return &expectationDiff{toDeleteNum: len(allPods), toDeletePod: allPods}, nil
}
```

**Scale Function Ordering**: Delete is checked before Create to ensure Failed pods are removed before attempting replacement (which would be blocked by `hasOrphanPod`). The snippets in this subsection illustrate ordering only; consult the current source for signatures, backoff and guards. Already-Terminating Pods and `NotFound` delete responses count as **handled**, blocking the Update path and preserving restart bookkeeping, but do not emit a false `SuccessfulDelete` event.

```go
func (c *realControl) Scale(...) (bool, error) {
    diffRes, err := c.calculateDiffsWithExpectation(...)
    if diffRes.toDeleteNum > 0 { return c.deletePods(...) }  // Delete first
    if diffRes.toScaleNum > 0 { return c.createPods(...) }   // Then create
    return false, nil
}
```

### RestartPolicy Handling Matrix

These rows describe native RoleInstance workloads. Whole-instance actions are subject to
activation, generation/revision, backoff and `Restarting` guards described above.

| Scenario | `None` | `RecreateRoleInstanceOnPodRestart` |
|----------|--------|----------------------------------|
| Failed Pod | Delete Failed Pod, then replace individually | Recreate the affected whole Instance when armed |
| Desired member observed Terminating (any phase) | Normal individual Pod reconciliation | Recreate the affected whole Instance when armed |
| Unexpected ordinary-container restart | Let the container restart naturally | Recreate the affected whole Instance when armed; apply the Pod-level in-place-update exemption and baselines |
| Before first Ready | Normal Pod reconciliation | Default `Ready` is not armed; `Created` permits repeated whole-instance recreations, bounded by backoff once the prior wave's pre-restart Pods are gone |
| Succeeded phase alone, Pending or NotReady alone | No restart-policy action | No whole-instance trigger |
| Pod annotated with exact `Ignore` | Normal Pod reconciliation | Cannot initiate recreation, but is rebuilt if a sibling triggers it |

LeaderWorkerSet-backed roles instead use LWS v0.7's ungated `RecreateGroupOnPodRestart`
(`ContainerRestarted` or `PodDeleted`); `activateAfter` does not change that backend.

### Test Plan

[X] I/we understand that owners of the involved components may require updates to existing tests before implementing this enhancement.

#### Unit Tests

| Test Name | File | Test Content |
|-----------|------|--------------|
| `TestShouldRecreateInstance` | `pkg/reconciler/roleinstance/sync/instance_scale_test.go` | Verify Instance recreation logic: RecreateRoleInstanceOnPodRestart triggers on PodFailed, None does not, guards for Ready/Generation/DeletionTimestamp |
| `TestWasInstanceReady` | `pkg/reconciler/roleinstance/sync/instance_scale_test.go` | Verify wasInstanceReady helper checks condition correctly |
| `TestFailedPodDeletion` | `pkg/reconciler/roleinstance/sync/instance_scale_test.go` | Verify Failed pods without DeletionTimestamp are deleted, Succeeded pods and terminating pods are skipped |
| `TestPodRunningAndReady` | `pkg/utils/pod_utils_test.go` | Verify pod running and ready detection |
| `TestPodDeleted` | `pkg/utils/pod_utils_test.go` | Verify pod deletion detection |

#### E2E Tests

**Test File Location**: `test/e2e/testcase/v1alpha2/inactive_pod.go`

**Test Environment**: Kind cluster (existing CI workflow)

**Method to Simulate Pod Abnormal State**:

In a real K8s cluster, triggering real Pod Eviction is difficult, so use **manually modifying Pod status subresource** to simulate:

```go
// Simulate Evicted Pod
func SetPodEvicted(ctx context.Context, client client.Client, pod *corev1.Pod) error {
    pod.Status.Phase = corev1.PodFailed
    pod.Status.Reason = "Evicted"
    pod.Status.Message = "The node was low on resource: ephemeral-storage."
    return client.Status().Update(ctx, pod)
}
```

**Test Cases**:

##### Case 1: Evicted Pod Triggers Replacement Pod Creation

- Create RBG with standalone role (Deployment, Replicas=2)
- Wait for pods ready
- Simulate one pod Evicted (Phase=Failed, Reason="Evicted")
- Verify active pod count returns to 2 (replacement created)

##### Case 2: Failed Pod Triggers RoleInstance Recreation (RecreateRoleInstanceOnPodRestart)

- Create RBG with LeaderWorker role and `RestartPolicy=RecreateRoleInstanceOnPodRestart` (Replicas=2)
- Wait for pods ready, record initial UIDs
- Simulate one pod Failed
- Verify affected Instance's pods are all recreated (new UIDs, correct count)
- Verify other Instances are unaffected

##### Case 3: RestartPolicy=None Creates Replacement Pod

- Create RBG with standalone role (Deployment, Replicas=3)
- Wait for pods ready, record initial UIDs
- Simulate one pod Evicted
- Verify active pod count returns to 3
- Verify at least one pod has a new UID (replacement created)

#### Test Helper Functions

Located in `test/utils/utils.go`:

```go
// SetPodEvicted simulates Pod Evicted state
func SetPodEvicted(ctx context.Context, rclient client.Client, pod *corev1.Pod) error

// SetPodFailed simulates Pod Failed state
func SetPodFailed(ctx context.Context, rclient client.Client, pod *corev1.Pod) error

// GetActivePodCount gets active Pod count (using native IsPodActive)
func GetActivePodCount(ctx context.Context, rclient client.Client, namespace, rbgName string) (int, error)
```

---

## Implementation History

- 2026-05-08: Initial implementation completed
  - Added pod inactive detection functions in `pkg/utils/pod_utils.go`
  - Fixed RoleInstance Controller in `pkg/reconciler/roleinstance/sync/instance_scale.go`
  - Added unit tests
  - Added E2E test cases in `test/e2e/testcase/v1alpha2/inactive_pod.go`

- 2026-05-09: Refactored to properly separate controller responsibilities
  - Updated KEP documentation with two-level handling approach
  - RoleInstance Controller handles both Level 1 (delete Failed pod) and Level 2 (recreate Instance)
  - Historically removed `ContainerRestarted` from `shouldRecreateInstance` in favor of LWS delegation; native RoleInstance now handles ordinary-container restarts itself as described above.

- 2026-05-18: Updated after upstream #340 removed Pod Controller
  - Removed Pod Controller references (deprecated by upstream #340)
  - Removed `RecreateRBGOnPodRestart` references (deprecated by upstream #340)
  - Simplified handling matrix to two policies: None and RecreateRoleInstanceOnPodRestart
  - Updated test plan to reference actual existing tests

## Key Files Changed

| File | Change Type |
|------|-------------|
| `pkg/utils/pod_utils.go` | Added/modified functions |
| `pkg/utils/pod_utils_test.go` | Added tests |
| `pkg/reconciler/roleinstance/sync/instance_scale.go` | Modified: two-level Failed pod handling |
| `pkg/reconciler/roleinstance/sync/instance_scale_test.go` | Added: TestShouldRecreateInstance, TestFailedPodDeletion |
| `pkg/reconciler/roleinstance/instance_reconciler.go` | Modified: pass inactivePods to Scale |
| `pkg/reconciler/roleinstance/sync/api.go` | Modified: Scale interface accepts inactivePods |
| `test/e2e/testcase/v1alpha2/inactive_pod.go` | Added E2E tests |
| `test/utils/utils.go` | Added helper functions |
