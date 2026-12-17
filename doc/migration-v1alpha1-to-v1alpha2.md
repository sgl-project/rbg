# Manually migrating from v1alpha1 to v1alpha2

This guide applies to the RBG `0.9.0` migration window. Complete it before upgrading to `0.10.0`. In `0.9.0`, `v1alpha1` is still served so existing objects remain readable and writable, every `v1alpha1` request returns a CRD deprecation warning, and new uses of the deprecated workload types are rejected. `v0.10.0` stops serving `v1alpha1` and removes deprecated workload reconciliation.

The storage-version rewrite below applies to the four CRDs that serve both versions: `RoleBasedGroup`, `RoleBasedGroupSet`, `RoleBasedGroupScalingAdapter`, and `ClusterEngineRuntimeProfile`. `RoleBasedGroup` and `RoleBasedGroupSet` use conversion webhooks; the other two use `None` conversion, and their v1alpha1 and v1alpha2 schemas are identical. The workload migration also covers the special v1alpha1 `InstanceSet` role selector. For other v1alpha1 kinds, use the replacement named by the CRD deprecation warning and review the v1alpha2 schema before changing manifests or clients.

## Scope and responsibility

RBG intentionally does **not** provide an executable migration command or script. A migration changes running workloads and may recreate Pods, so the operator must review each role, choose the rollout order, pause when business conditions require it, and submit changes through the organization's normal change-management process.

The Kubernetes examples in this document are limited to inspection or explicit object writes performed one object at a time. They are not an automated migration. If your organization uses GitOps, a policy engine, or another deployment workflow, use that workflow instead of the examples.

Workload-type content migration must use the `v1alpha2` representation and write path. In `v1alpha1`, `spec.roles[].workload` is authoritative and conversion recreates the compatibility annotation from it. Do not perform the annotation-only migration edit through `v1alpha1`.

## What is being migrated

There are two independent tracks:

1. **API encoding (v1alpha1 to v1alpha2).** Objects created through `v1alpha1` and never updated may still be encoded as `v1alpha1` in etcd. The storage-version step rewrites them through the `v1alpha2` endpoint. It does not change object content.
2. **Legacy workload selectors.** `Deployment`, `StatefulSet`, and `LeaderWorkerSet` roles are compatibility-gated and must move to `RoleInstanceSet`. A v1alpha1 `InstanceSet` selector is different: the v0.7.0-and-later controller has no InstanceSet reconciler, so such roles do not reconcile in either compatibility mode. Admission still gates it like the other deprecated types, so a new InstanceSet use is rejected in either mode.

Finishing one track does not imply that the other is complete. Check both before upgrading beyond `0.9.0`.

## Prerequisites

- Upgrade the RBG controller to `0.9.0` or later and confirm that the controller, conversion webhook, and admission webhook are healthy.
- Confirm the roles being migrated are currently ready and have no unrelated rollout in progress. An `InstanceSet` role is an exception: it has not reconciled since v0.7.0, and its unsupported workload type prevents the whole RoleBasedGroup from passing preflight reconciliation.
- Complete the discovery ConfigMap prerequisite for every stateful role before submitting its migration. The legacy mode selector was removed with KEP-576; see [Discovery ConfigMap prerequisite](#discovery-configmap-prerequisite).
- Coordinate with autoscaling, traffic management, scheduling, and any business process that can change the role while it is being migrated.
- Freeze external writes to the object during the change window.
- Save the current object and record its revision before editing it.

`controller.deprecatedWorkloadTypes.enabled` defaults to `true` during the migration window. Existing `Deployment`, `StatefulSet`, and `LeaderWorkerSet` roles continue to reconcile, while new uses are rejected. RBAC, watches, and orphan cleanup remain active so operators can migrate roles and remove old workloads. Set the value to `false` only after the inventory is empty, reconciliation has completed, and the old RBG-owned workloads are gone.

Compatibility is type-exact. An existing role keeps its own deprecated workload type; renaming the role, adding a role, or switching a role from one deprecated type to another is a new use and is rejected. Migrate the role to `RoleInstanceSet` instead. The v1alpha1 schema also defaults an absent `spec.roles[].workload` to `apps/v1 StatefulSet`, so a new v1alpha1 role that appears not to name a workload is still a new StatefulSet use.

## 1. Inventory the affected roles

Run an inventory that handles both API shapes. The command must exit successfully; only then does empty output mean that no role still selects a legacy workload:

```bash
inventory="$(kubectl get rbg,rbgs -A -o json)" &&
printf '%s' "$inventory" | jq -r '.items[] | . as $o
  | (.spec.roles // .spec.groupTemplate.spec.roles // .spec.template.roles // [])[]
  | (if .workload.kind then "\(.workload.apiVersion)/\(.workload.kind)"
     else ((.annotations // {})["rbg.workloads.x-k8s.io/role-workload-type"] // "")
     end) as $wt
  | select($wt != "" and $wt != "workloads.x-k8s.io/v1alpha2/RoleInstanceSet")
  | "\($o.kind) \($o.metadata.namespace)/\($o.metadata.name) role=\(.name) \($wt)"'
```

The command lists every role whose selector is not the v1alpha2 default, including unknown or misspelled values. Treat any value that does not match a row in the table below as an unknown selector, even though the command prints it the same way as a known type.

`kubectl get rbg,rbgs` returns the preferred `v1alpha2` representation, so the command normally reads `rbg.workloads.x-k8s.io/role-workload-type`. The `workload`-field and `spec.template.roles` fallbacks only run for output explicitly pinned to `v1alpha1`. Role locations are:

- `RoleBasedGroup`: `spec.roles`
- `RoleBasedGroupSet`: `spec.groupTemplate.spec.roles`

Interpret the inventory as follows:

| Workload selector | Meaning | Action |
| --- | --- | --- |
| Missing or `workloads.x-k8s.io/v1alpha2/RoleInstanceSet` | The role uses the v1alpha2 default. | No workload migration is required. |
| `apps/v1/Deployment` | The role still depends on a Deployment. | Migrate to `RoleInstanceSet`. |
| `apps/v1/StatefulSet` | The role still depends on a StatefulSet. | Migrate to `RoleInstanceSet`. |
| `leaderworkerset.x-k8s.io/v1/LeaderWorkerSet` | The role still depends on a LeaderWorkerSet. | Migrate to `RoleInstanceSet`. |
| `workloads.x-k8s.io/v1alpha1/InstanceSet` | The selector has not been reconciled since v0.7.0 and blocks the whole RBG. | Migrate to `RoleInstanceSet`; then delete the old InstanceSet manually. |
| A value with no `/` after its first character, such as `RoleInstanceSet` or `StatefulSet` | Not an `apiVersion/kind` selector. v0.10.0 rejects it on every create and update, including a role that already stores it. | Review the object with its owner. Remove the annotation, or set it to `workloads.x-k8s.io/v1alpha2/RoleInstanceSet`. |
| Any other value | No reconciler supports it, so it blocks the whole RBG. v0.10.0 rejects it on every create and update, including a role that already stores it. | Stop and review the object with its owner; do not guess. |

General role validity, including pattern multiplicity, is not part of the version migration: a role without `standalonePattern`, `leaderWorkerPattern`, or `customComponentsPattern` failed to reconcile on v0.9.0 as well. In v0.10.0 admission rejects a write that newly introduces such a role (stored objects keep the old-vs-new ratchet for this check), and the stored object still fails later, when the RoleInstanceSet constructor reports "no valid pattern found"; the failure is scoped to that RoleBasedGroup and no longer blocks the whole controller. RoleBasedGroupSet children follow the same rule: v0.10.0 no longer admits a child re-created from a template that still stores a pattern-less role. This does not merely pause set operations: a Recreate rollout or child healing deletes the child first and then fails to re-create it, so the child -- including its healthy, independently reconciled roles -- stays deleted until the template is repaired. Repair the template first -- the ratchet keeps that repair write accepted -- and then let the set re-create its children. If a role carries two or more patterns, older releases reconciled them by silent precedence (standalone, then leader-worker, then custom-components); keep the pattern the controller actually used and remove the others.

The inventory is an impact report, not a rollout decision. The operator decides which role to migrate first and when to pause.

## 2. Migrate one role at a time

### Discovery ConfigMap prerequisite

The discovery ConfigMap is the Pod discovery information (`config.yaml`) the controller creates and mounts into the Pods of stateful roles. Since v0.7.0 the controller maintains one ConfigMap per RoleBasedGroup, named after the RBG. The legacy `discovery-config-mode` selector was removed with KEP-576: the controller now maintains `<rbg>` for every RBG with a stateful role. Existing RBGs previously pinned to `legacy` receive `<rbg>` at their next reconcile; Pod templates are unchanged because v0.7.0 and later already mount `<rbg>`.

The serialized content is selected by the annotation `rbg.workloads.x-k8s.io/discovery-config-version`:

| Annotation value | ConfigMap content |
| --- | --- |
| missing or `v1alpha1` | the historical full per-instance enumeration |
| `v1` | the compact KEP-576 format |

The mutating webhook defaults new RBGs to `v1`; existing RBGs without the annotation keep `v1alpha1`. To opt out on creation, set the annotation to `v1alpha1`. New RBGs and RoleBasedGroupSet templates that still contain deprecated stateful roles (StatefulSet, LeaderWorkerSet, or InstanceSet) default to `v1alpha1`, because the compact format supports RoleInstanceSet only; admission also rejects `v1` for such RBGs. If an object carrying `v1` and a deprecated stateful role was written while admission was bypassed, the controller keeps publishing v1alpha1 content. An update that rebuilds the object and omits the annotation preserves the stored version; set `v1alpha1` explicitly to roll back.

For a RoleBasedGroupSet, put the annotation in `spec.groupTemplate.annotations`: child RBGs inherit it, direct edits to a child annotation are overwritten, and a template update that omits the key preserves the stored version. Set the template annotation to `v1alpha1` explicitly to roll the set and its children back.

Rolling the annotation back to `v1alpha1` is allowed only when the serialized enumeration still fits the API server's 1 MiB ConfigMap limit. The controller rejects an oversized rollback before writing, retains the current compact content, and keeps reconciling roles only while each stateful role's target ordinals stay within the retained content and nothing else in it changes. Reduce the topology to make a retry fit, or stay on `v1`; other changes made together with the rollback must be reverted first.

Before migrating a stateful role, confirm the RBG-level ConfigMap exists:

```bash
kubectl get configmap RBG_NAME -n NAMESPACE
```

Annotation-only changes enqueue a reconcile: the RBG controller watches the discovery-config-version annotation. This prerequisite does not apply to a Deployment role switched to `Stateless` in step 3 below: stateless roles do not mount the ConfigMap.

### Migration steps

#### Deployment, StatefulSet, and LeaderWorkerSet roles

With the prerequisite above completed, migrate each `Deployment`, `StatefulSet`, or `LeaderWorkerSet` role:

1. Save the current `v1alpha2` representation for audit and review:

   ```bash
   kubectl get rolebasedgroups.v1alpha2.workloads.x-k8s.io RBG_NAME -o yaml > RBG_NAME.pre-migration.yaml
   ```

2. Identify the Pods owned by the current downstream workload in the RoleBasedGroup's namespace. They will be recreated when the workload Kind changes:

   ```bash
   kubectl get pods -n NAMESPACE \
     -l rbg.workloads.x-k8s.io/group-name=RBG_NAME,rbg.workloads.x-k8s.io/role-name=ROLE_NAME \
     -o wide
   ```

3. Review the role's existing Pattern:
   - Deployment and StatefulSet roles use `standalonePattern`, and LeaderWorkerSet roles use `leaderWorkerPattern`; keep them unchanged after migration.
   - Preserve the existing template source, replicas, size, patches, rollout strategy, and restart-policy configuration.
   - A missing Pattern, or a Pattern without a resolvable template source, is a pre-existing object-health problem. Stop and repair or remove the role through a separate change.
   - If the existing Pattern conflicts with the old workload type, stop and design the change with the workload owner. Do not remove the workload selector merely to make the object pass validation.
   - Decide the RoleInstanceSet instance pattern. A migrated role with no `rbg.workloads.x-k8s.io/role-instance-pattern` annotation defaults to `Stateful`. If the role comes from a Deployment and needs no per-instance identity — no stable ordinal names, no excluded ordinals, no stateful membership — set the annotation to `Stateless` on that role. The stateless organization matches Deployment semantics and does not mount the discovery ConfigMap. The value is case-sensitive: `Stateless` or `Stateful`.

4. Edit only the selected role in the `v1alpha2` representation:
   - Remove `rbg.workloads.x-k8s.io/role-workload-type` from that role's annotations.
   - Leave the annotations and specs of all other roles unchanged.
   - Preserve the correct Pattern.
   - For a redundant `RoleInstanceSet` annotation, remove only the annotation and leave the Pattern unchanged.

5. Submit the single-role `v1alpha2` change through your normal deployment workflow. If the source of truth is still a v1alpha1 manifest, first review and convert that source to v1alpha2. Do not batch multiple roles in one change.

6. Observe the replacement:
   - The controller creates a `RoleInstanceSet` and treats the old Deployment, StatefulSet, or LeaderWorkerSet as an orphan, deleting it in the same reconcile pass. The deletion happens even if creating the replacement failed.
   - The role runs with zero Pods until the `RoleInstanceSet` is Ready. There is no overlap or surge period.
   - If the new Pods stay in `ContainerCreating` with `configmap "RBG_NAME" not found`, the discovery ConfigMap prerequisite above was not completed. Complete it before retrying the migration.
   - All Pods for that role are recreated.

7. Verify the role before continuing:

   ```bash
   kubectl get rolebasedgroup RBG_NAME -n NAMESPACE -o wide
   kubectl describe rolebasedgroup RBG_NAME -n NAMESPACE
   kubectl get events -n NAMESPACE --field-selector involvedObject.name=RBG_NAME
   ```

   Confirm that the old workload is gone, not merely that the replacement is ready. Also inspect the Pods and any traffic, readiness, cache-warmup, or business-specific health signal that matters to the service.

8. Stop, pause, or adjust the rollout whenever business conditions require it. Do not continue to the next role merely because the object is writable.

#### v1alpha1 InstanceSet roles

v0.6.0 and earlier have no `RoleInstanceSet` (introduced in v0.7.0): clusters upgraded from those versions must upgrade to `0.9.0` first, then migrate.

A v1alpha1 `InstanceSet` selector does not reconcile in either compatibility mode: it has had no reconciler since v0.7.0, and an unsupported workload type makes the whole RoleBasedGroup fail preflight reconciliation rather than isolating the failure to one role.

The compatibility toggle still gates its admission like the other deprecated types. While the value is `true`, an existing InstanceSet role stays writable, but a new use is rejected, including restoring a saved InstanceSet selector into a role that has already been migrated; such a selector would not reconcile anyway, so do not plan recovery around it. While the value is `false`, every create or update whose roles still include an InstanceSet selector is rejected.

Migrate the role to `RoleInstanceSet`. Orphan cleanup does not cover InstanceSet: after the replacement `RoleInstanceSet` is ready, the old InstanceSet and its Pods run alongside the replacement until the old object is explicitly deleted. Review the deletion with the workload owner and include it in the recovery plan.

### RoleBasedGroupSet rollout order

A `RoleBasedGroupSet` is not an independent per-child staging mechanism. Its controller compares generated children with `groupTemplate` and copies the template roles back into them. Migrating a child while the set template still carries a legacy workload type is unstable:

- If the set controller updates a migrated child, restoring the legacy role is a new deprecated use and the admission guard rejects it.
- If the set controller deletes and re-creates the child from the unmigrated template, the re-created child inherits the legacy type through the create-time exemption for set-owned children, and the role must be migrated again.

Migrate the set template first. Each child deletes its old workload in the same reconcile pass, so the propagated change takes every child's role to zero Pods at the same time. Plan it as a full outage of that role across the set, not as a staged rollout. Set the discovery-config-version annotation on the template as described in the Discovery ConfigMap prerequisite above before migrating. If per-child staging is required, use an explicitly reviewed plan that coordinates or isolates the child from set reconciliation. Do not assume that a child can be permanently migrated while its parent template remains unchanged.

## 3. Rewrite objects in the v1alpha2 storage encoding

Only begin this track after every identified legacy workload selector has been migrated, verified ready, and cleaned up.

The rewrite applies to the four CRDs that serve both versions: `rolebasedgroups`, `rolebasedgroupsets`, `rolebasedgroupscalingadapters`, and `clusterengineruntimeprofiles`. The first two use the conversion webhook. The last two use `None` conversion with identical v1alpha1 and v1alpha2 schemas, so the API server only rewrites the `apiVersion` field, and the same read-and-write-back procedure applies.

First check which CRDs still record `v1alpha1`. Clusters first installed at v0.7.0 or later never stored these kinds as v1alpha1, so their entries are already `[v1alpha2]` and the steps below are no-ops for them:

```bash
kubectl get customresourcedefinition \
  rolebasedgroups.workloads.x-k8s.io \
  rolebasedgroupsets.workloads.x-k8s.io \
  rolebasedgroupscalingadapters.workloads.x-k8s.io \
  clusterengineruntimeprofiles.workloads.x-k8s.io \
  -o custom-columns=CRD:.metadata.name,STORED_VERSIONS:.status.storedVersions
```

For each CRD that still lists `v1alpha1`, rewrite **every** object of that kind. The API cannot report an object's etcd encoding, so you cannot select which objects still need a rewrite; skipping one leaves it unreadable after `0.10.0` removes v1alpha1:

1. Read the object (the CR, not the CRD) through the `v1alpha2` endpoint.
2. Save and review the returned object.
3. Write the same object back through the `v1alpha2` endpoint. A normal update with the current resourceVersion is sufficient; the spec and status should not change.
4. Confirm that the write succeeded, then continue to the next object.

One explicit, non-batched Kubernetes workflow is:

```bash
kubectl get rolebasedgroups.v1alpha2.workloads.x-k8s.io RBG_NAME -n NAMESPACE -o yaml > RBG_NAME.storage-rewrite.yaml
# Review RBG_NAME.storage-rewrite.yaml, then write it back:
kubectl replace -f RBG_NAME.storage-rewrite.yaml
```

Use the equivalent fully qualified `v1alpha2` resource for RoleBasedGroupSets, RoleBasedGroupScalingAdapters, and ClusterEngineRuntimeProfiles; the last one is cluster-scoped, so its commands take no namespace. If the write conflicts because the object changed, fetch a fresh copy, review it, and decide whether to retry.

Do not round-trip the object through `v1alpha1`: that path can reintroduce the `role-workload-type` compatibility annotation and create noise in later checks.

After every object has been rewritten, independently confirm from the migration inventory that the rewrite set was complete. `status.storedVersions` is a CRD-level historical record, not a per-object inventory, and it does not automatically discard `v1alpha1` after objects are rewritten. Repeating object writes cannot remove an old entry from this list.

After every object has been rewritten, replace each CRD's `status.storedVersions` with `["v1alpha2"]` using `kubectl patch --subresource=status` (kubectl 1.24 or newer is required). Rewriting objects does not remove `v1alpha1` from the list: it is a CRD-level historical record and must be replaced manually:

```bash
kubectl patch customresourcedefinition rolebasedgroups.workloads.x-k8s.io \
  --subresource=status --type=merge \
  -p '{"status":{"storedVersions":["v1alpha2"]}}'

kubectl patch customresourcedefinition rolebasedgroupsets.workloads.x-k8s.io \
  --subresource=status --type=merge \
  -p '{"status":{"storedVersions":["v1alpha2"]}}'

kubectl patch customresourcedefinition rolebasedgroupscalingadapters.workloads.x-k8s.io \
  --subresource=status --type=merge \
  -p '{"status":{"storedVersions":["v1alpha2"]}}'

kubectl patch customresourcedefinition clusterengineruntimeprofiles.workloads.x-k8s.io \
  --subresource=status --type=merge \
  -p '{"status":{"storedVersions":["v1alpha2"]}}'
```

Then verify all four dual-version CRDs:

```bash
kubectl get customresourcedefinition \
  rolebasedgroups.workloads.x-k8s.io \
  rolebasedgroupsets.workloads.x-k8s.io \
  rolebasedgroupscalingadapters.workloads.x-k8s.io \
  clusterengineruntimeprofiles.workloads.x-k8s.io \
  -o custom-columns=CRD:.metadata.name,STORED_VERSIONS:.status.storedVersions
```

Each value must contain only `v1alpha2`. If `v1alpha1` remains before the status update, do not infer which objects are still old from that list; reconfirm the rewrite inventory first. Never remove the historical entry while objects encoded as `v1alpha1` remain.

## 4. Complete the migration window

1. Repeat the role inventory. It must run successfully and produce no output.
2. Confirm that reconciliation is complete and that no RBG-owned Deployment, StatefulSet, or LeaderWorkerSet remains. Confirm that every old v1alpha1 `InstanceSet` has also been deleted.
3. Delete the two v1alpha1-only CRDs, now that they hold no objects. This applies to every upgrade path, including the Helm CRD Upgrader: the upgrader only creates or replaces CRDs and never deletes them, so without this step the two CRDs keep serving v1alpha1 indefinitely. Deleting them earlier is destructive -- removing a CRD removes every object of that kind, including the old `InstanceSet`s the per-role migration still has to inspect and hand off:

   ```bash
   kubectl delete --ignore-not-found crd instances.workloads.x-k8s.io instancesets.workloads.x-k8s.io
   ```

4. For every RBG whose stored object still carries `conversion.workloads.x-k8s.io/v1alpha1-coordination`, verify the matching `CoordinatedPolicy` with the same name and namespace exists and holds the converted coordination rules:

   ```bash
   for rbg in $(kubectl get rolebasedgroups -A -o json | jq -r '.items[] | select(.metadata.annotations["conversion.workloads.x-k8s.io/v1alpha1-coordination"] // "" | . != "") | "\(.metadata.namespace)/\(.metadata.name)"'); do
     ns=${rbg%/*}; name=${rbg#*/}
     kubectl get coordinatedpolicy -n "$ns" "$name" || echo "missing CoordinatedPolicy for $rbg"
   done
   ```

   v0.10.0 no longer re-applies the policy from the annotation on every reconcile. A missing or deleted policy silently disables coordination such as rolling `maxSkew`.

   To restore a missing policy, refresh it while v0.9.0 is still running: the v0.9 controller re-applies the policy from the annotation on every reconcile, so an annotation change enqueues a reconcile that re-creates it. Do not gate the recovery on `wait --for=condition=ready`: that command returns immediately when the RBG is already Ready, and an annotation-only change does not bump the generation, so the following `get coordinatedpolicy` can race the re-apply and falsely conclude the policy is still missing. Poll for the policy itself, then verify its content with the final `get`:

   ```bash
   kubectl -n NAMESPACE annotate rolebasedgroup NAME upgrade-recovery/refresh="$(date +%s)" --overwrite
   timeout 300 sh -c 'until kubectl -n NAMESPACE get coordinatedpolicy NAME >/dev/null 2>&1; do sleep 2; done'
   kubectl -n NAMESPACE get coordinatedpolicy NAME
   ```

   RoleBasedGroupSet templates carry the same annotation on `spec.groupTemplate.annotations`, and the set controller copies it onto every child created after the upgrade — children that have no materializer. Check the sets too:

   ```bash
   kubectl get rolebasedgroupsets -A -o json | jq -r '.items[] | select(.spec.groupTemplate.annotations["conversion.workloads.x-k8s.io/v1alpha1-coordination"] // "" | . != "") | "\(.metadata.namespace)/\(.metadata.name)"'
   ```

   A non-empty result must be fixed before upgrading: migrate the template's coordination intent into CoordinatedPolicies for its children, then remove the annotation from the template.

   A stored deprecated or unsupported workload type also blocks the writes that
   reference the object rather than its spec: a set controller that tries to
   adopt an orphaned child carrying such a role fails admission for the adoption
   update, which aborts that set's reconcile loop (including its healthy
   children) until the orphan is repaired or removed, and garbage collection
   cannot remove a stale owner reference from such a dependent. Repair the
   object -- a v1alpha2 write that removes the deprecated workload type passes
   admission -- and both paths resume on their next retry.

5. Confirm from your rewrite records that every object of the kinds whose CRDs listed `v1alpha1` was rewritten; the API cannot report an object's encoding, so completeness comes from the records, not from a later read. Then update and verify all four `status.storedVersions` values as described above.
6. Verify that a normal v1alpha2 update is not rejected by the deprecation gate.
7. Move manifests, clients, and automation to `v1alpha2`.
8. Retire the saved migration artifacts only after the recovery window agreed with the business owner has elapsed.

Only then upgrade to `0.10.0`. v0.10.0 stops serving v1alpha1 and only reconciles the
RoleInstanceSet workload type; the migration is the operator's responsibility, and the
controller does not gate on how the cluster arrived at its current state.

The v0.10.0 Helm chart enforces the readiness conditions it can observe before the CRD upgrader runs: its
`cutoffCheck` hook (enabled by default, and independent of `crdUpgrade.enabled`) fails the
release while any RoleBasedGroup or RoleBasedGroupSet template role still declares a workload
type other than RoleInstanceSet, while the removed v1alpha1-only Instance/InstanceSet CRDs
still exist, or while any dual-version CRD still records `v1alpha1` in
`status.storedVersions`. Run the identical check manually with `kubectl rbg check cutoff` when
installing with `--no-hooks`, or when piping `helm template` to
`kubectl apply` (pass `--no-hooks` there too: the rendered cutoff Job would
otherwise run as an ordinary resource, without the hook semantics that gate
the release).

## Risks and failure modes

- **Pod recreation:** changing the workload Kind is destructive for the selected role. All Pods for that role can be recreated during migration.
- **Zero capacity during cutover:** the old workload is deleted in the same reconcile pass that creates the `RoleInstanceSet`, even if that creation fails. The role has zero Pods until the replacement is Ready; there is no surge or overlap period.
- **Partial readiness:** migrate one role at a time. Do not automate the full set of roles.
- **Business state:** readiness alone may not be sufficient. Databases, caches, session state, traffic draining, and scheduler behavior must be reviewed by the service owner.
- **Stale old workloads:** in `0.9.0`, compatibility-mode orphan cleanup removes an old Deployment, StatefulSet, or LeaderWorkerSet after its role moves to `RoleInstanceSet`. Verify that cleanup completed before upgrading: `0.10.0` no longer reconciles or cleans up those workloads.
- **InstanceSet residue:** orphan cleanup does not remove old v1alpha1 InstanceSets. Their Pods continue running until the operator deletes the old object after the replacement is ready.
- **Storage ghosts:** `status.storedVersions` records storage versions that have been used. Confirm a complete object rewrite before removing `v1alpha1` from that list; if old-encoded objects remain when the API version is removed, they can become unreadable.
- **Silent type fallback:** deleting the workload-type annotation without completing the content migration changes the role to `RoleInstanceSet`. Make that change only after the Pattern and business impact have been reviewed.
- **Set-wide propagation:** updating a RoleBasedGroupSet template can migrate all generated children, and their old workloads are deleted in the same reconcile pass. Treat it as a full outage of that role across the set, not a way to stage one child indefinitely.
