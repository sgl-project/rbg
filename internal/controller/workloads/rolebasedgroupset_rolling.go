/*
Copyright 2026 The RBG Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package workloads

import (
	"context"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

const groupSetReplicasAnnotation = constants.RBGPrefix + "groupset-observed-replicas"

type groupSetRolloutLimits struct {
	partition      int
	maxSurge       int
	maxUnavailable int
	inPlaceUpdate  bool
}

func resolveGroupSetRollout(set *workloadsv1alpha2.RoleBasedGroupSet) (groupSetRolloutLimits, error) {
	var limits groupSetRolloutLimits
	strategy := set.Spec.RolloutStrategy
	switch strategy.Type {
	case workloadsv1alpha2.RecreateStrategyType:
	case "", workloadsv1alpha2.InPlaceUpdateStrategyType:
		limits.inPlaceUpdate = true
	default:
		return limits, fmt.Errorf("unsupported RoleBasedGroupSet rollout strategy %q", strategy.Type)
	}
	replicas := int(*set.Spec.Replicas)
	resolve := func(value *intstr.IntOrString, defaultValue int, roundUp bool) (int, error) {
		if value == nil {
			return defaultValue, nil
		}
		result, err := intstr.GetScaledValueFromIntOrPercent(value, replicas, roundUp)
		if err != nil {
			return 0, err
		}
		if result < 0 {
			return 0, fmt.Errorf("rollout limits must not be negative")
		}
		return result, nil
	}
	var err error
	if limits.partition, err = resolve(strategy.Partition, 0, false); err != nil {
		return limits, err
	}
	if !limits.inPlaceUpdate {
		if limits.maxSurge, err = resolve(strategy.MaxSurge, 0, true); err != nil {
			return limits, err
		}
	}
	if limits.maxUnavailable, err = resolve(strategy.MaxUnavailable, 1, false); err != nil {
		return limits, err
	}
	limits.partition = min(limits.partition, replicas)
	limits.maxUnavailable = min(limits.maxUnavailable, replicas)
	if limits.maxSurge == 0 && limits.maxUnavailable == 0 {
		limits.maxUnavailable = 1
	}
	return limits, nil
}

func groupSetOrdinal(set *workloadsv1alpha2.RoleBasedGroupSet, child *workloadsv1alpha2.RoleBasedGroup) (int, bool) {
	index, err := strconv.Atoi(child.Labels[constants.GroupSetIndexLabelKey])
	return index, err == nil && index >= 0 && child.Name == fmt.Sprintf("%s-%d", set.Name, index)
}

// groupSetNameOrdinal returns the ordinal a child's name was built from, whatever its labels say.
func groupSetNameOrdinal(set *workloadsv1alpha2.RoleBasedGroupSet, child *workloadsv1alpha2.RoleBasedGroup) (int, bool) {
	suffix, found := strings.CutPrefix(child.Name, set.Name+"-")
	if !found {
		return 0, false
	}
	index, err := strconv.Atoi(suffix)
	return index, err == nil && index >= 0 && strconv.Itoa(index) == suffix
}

// provablyOutOfRange reports whether the child's name or index label places it outside the limit.
// A child neither can place is not proven out of range, which matters where the delete is permanent.
func provablyOutOfRange(
	set *workloadsv1alpha2.RoleBasedGroupSet, child *workloadsv1alpha2.RoleBasedGroup, limit int,
) bool {
	if index, named := groupSetNameOrdinal(set, child); named {
		return index >= limit
	}
	if index, err := strconv.Atoi(child.Labels[constants.GroupSetIndexLabelKey]); err == nil {
		return index >= limit || index < 0
	}
	return false
}

func groupSetChildReady(child *workloadsv1alpha2.RoleBasedGroup) bool {
	if !child.DeletionTimestamp.IsZero() || child.Status.ObservedGeneration < child.Generation ||
		!meta.IsStatusConditionTrue(child.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady)) {
		return false
	}
	// Metadata-only writes keep the old generation, so only the echoed request proves the child
	// rolled out the object the set last wrote.
	if request, ok := child.Annotations[constants.RolloutRequestAnnotationKey]; ok && child.Status.ObservedRolloutRequest != request {
		return false
	}
	rolling := meta.FindStatusCondition(child.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))
	return rolling == nil || (rolling.ObservedGeneration >= child.Generation && rolling.Status == metav1.ConditionFalse)
}

// requestGroupSetChildRollout must be applied to every budgeted write of an existing child, so the
// child keeps consuming budget until its controller acknowledges that write. The counter also moves
// past the last acknowledgement: the annotation can be removed or reset while the acknowledgement
// stays in status, and a request equal to it would count as acknowledged at once. A counter that
// cannot be incremented is an error and leaves the child untouched.
func requestGroupSetChildRollout(child *workloadsv1alpha2.RoleBasedGroup) error {
	next := 1
	for _, value := range []string{child.Annotations[constants.RolloutRequestAnnotationKey], child.Status.ObservedRolloutRequest} {
		previous, err := strconv.Atoi(value)
		if err != nil || previous < 0 {
			continue
		}
		if previous == math.MaxInt {
			return fmt.Errorf("rollout request counter of RoleBasedGroup %s is exhausted", client.ObjectKeyFromObject(child))
		}
		next = max(next, previous+1)
	}
	if child.Annotations == nil {
		child.Annotations = make(map[string]string)
	}
	child.Annotations[constants.RolloutRequestAnnotationKey] = strconv.Itoa(next)
	return nil
}

func (r *RoleBasedGroupSetReconciler) listRollingGroupSetChildren(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet,
) (*workloadsv1alpha2.RoleBasedGroupList, error) {
	children := &workloadsv1alpha2.RoleBasedGroupList{}
	// Availability decisions must see previous writes even when the informer cache is behind.
	if err := r.apiReader.List(ctx, children, client.InNamespace(set.Namespace),
		client.MatchingLabels{constants.GroupSetNameLabelKey: set.Name}); err != nil {
		return nil, err
	}
	managed := children.Items[:0]
	for i := range children.Items {
		// Orphans left behind by a cascade=orphan deletion still carry the set label. Hiding them
		// here would make every create for their ordinal collide with a child this set must adopt.
		if r.isOwnedOrAdoptable(set, &children.Items[i]) {
			managed = append(managed, children.Items[i])
		}
	}
	children.Items = managed
	return children, nil
}

// adoptGroupSetOrphans claims the listed orphans so the rolling path manages the same children the
// legacy path does. Adoption happens before any budgeted write, which must not touch a child this
// set does not own yet. A terminating orphan is never claimed, and the set is re-read right before
// the first claim, so a listing without a claimable orphan costs no extra read.
func (r *RoleBasedGroupSetReconciler) adoptGroupSetOrphans(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, children *workloadsv1alpha2.RoleBasedGroupList,
) (bool, error) {
	adopted := false
	for i := range children.Items {
		child := &children.Items[i]
		if metav1.GetControllerOfNoCopy(child) != nil || !child.DeletionTimestamp.IsZero() {
			continue
		}
		if !adopted {
			if err := r.recheckGroupSetForAdoption(ctx, set, "RoleBasedGroups"); err != nil {
				return false, err
			}
		}
		if err := r.adoptGroupSetChild(ctx, set, child); err != nil {
			return adopted, err
		}
		adopted = true
	}
	return adopted, nil
}

// claimGroupSetOrphan makes the set the controller of an orphan in memory; the
// caller writes it.
//
// The claim also stamps the template-owned discovery-config-version, so ownership
// and the value that selects ConfigMap content land in one write. An owner
// reference alone is not enough to enqueue the RoleBasedGroup controller, which
// would leave a matching orphan's discovery ConfigMap stale (#603).
func (r *RoleBasedGroupSetReconciler) claimGroupSetOrphan(
	set *workloadsv1alpha2.RoleBasedGroupSet, child *workloadsv1alpha2.RoleBasedGroup,
) error {
	if err := controllerutil.SetControllerReference(set, child, r.scheme); err != nil {
		return err
	}
	child.Annotations = withChildDiscoveryConfigVersion(
		child.Annotations, set.Spec.GroupTemplate.Annotations)
	return nil
}

func (r *RoleBasedGroupSetReconciler) adoptGroupSetChild(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, child *workloadsv1alpha2.RoleBasedGroup,
) error {
	if err := r.claimGroupSetOrphan(set, child); err != nil {
		return err
	}
	// A child that vanished mid-reconcile is simply absent on the next listing.
	return client.IgnoreNotFound(r.client.Update(ctx, child))
}

// recheckGroupSetForAdoption re-reads the set from the API server before it adopts anything it
// listed. A cascade=orphan delete marks the set deleting before the owner references are stripped,
// so an orphan in the listing can be one the set's own deletion just released while the copy read
// before the listing still looks live. Adopting it would leave it controlled by a UID that is about
// to disappear: a same-named replacement then refuses to claim it, and once the old set is gone the
// garbage collector deletes it.
func (r *RoleBasedGroupSetReconciler) recheckGroupSetForAdoption(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, kind string,
) error {
	fresh := &workloadsv1alpha2.RoleBasedGroupSet{}
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(set), fresh); err != nil {
		return err
	}
	if fresh.UID != set.UID || !fresh.DeletionTimestamp.IsZero() || !set.DeletionTimestamp.IsZero() {
		return fmt.Errorf("cannot adopt %s for RoleBasedGroupSet %s/%s: parent was replaced or is deleting",
			kind, set.Namespace, set.Name)
	}
	return nil
}

func (r *RoleBasedGroupSetReconciler) reconcileRollingGroupSet(ctx context.Context, key types.NamespacedName) (ctrl.Result, error) {
	set := &workloadsv1alpha2.RoleBasedGroupSet{}
	if err := r.apiReader.Get(ctx, key, set); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !set.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	if set.Spec.RolloutStrategy == nil {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	// Whether the stored checkpoint can predate a frozen scale-down is decided here, before any
	// writer in this reconcile can replace the condition that records it.
	checkpointStale := groupSetCheckpointPredatesFrozenShrink(set)
	// Use the live set for the freeze decision, just as for rollout writes. A cached
	// valid template must not bypass the guard after the live set has changed.
	frozen, err := r.freezeOnDeprecatedTemplate(ctx, set)
	if err != nil {
		return ctrl.Result{}, err
	}
	limits, err := resolveGroupSetRollout(set)
	if err != nil {
		// A frozen set whose stored strategy cannot be resolved (webhooks off) still must not keep
		// Rolling=True next to Ready=False/InvalidSpec, so the frozen condition is written before
		// the error is returned.
		if frozen {
			if markErr := r.markFrozenRollingCondition(ctx, set); markErr != nil {
				return ctrl.Result{}, markErr
			}
		} else {
			// The template is repaired but the strategy still cannot be resolved, so the freeze is
			// over. Record the checkpoint clamp while the FrozenInvalidSpec marker is still the
			// evidence for it: the write below replaces that marker, and every later reconcile
			// would then read the stale annotation as a real one and rebuild the ordinals the
			// freeze removed at the current revision.
			if checkpointStale {
				children, listErr := r.listOwnedGroupSetChildren(ctx, set)
				if listErr != nil {
					return ctrl.Result{}, listErr
				}
				if recordErr := r.recordFrozenGroupSetCheckpoint(ctx, set, children); recordErr != nil {
					return ctrl.Result{}, recordErr
				}
			}
			// The template is repaired, so the blocker the freeze wrote now describes something that
			// no longer blocks anything; the strategy is what does.
			if markErr := r.markUnresolvableStrategyCondition(ctx, set, err); markErr != nil {
				return ctrl.Result{}, markErr
			}
		}
		// This reconcile is the only writer that runs while the strategy stays unresolvable, so the
		// counts and the observed generation have to be published here rather than left stale under
		// a condition that claims the current generation. The partition is nil because the strategy
		// never resolved: a fabricated one would publish an expected batch the set does not have.
		if countErr := r.refreshFrozenSetCounts(ctx, set, nil); countErr != nil {
			return ctrl.Result{}, countErr
		}
		return ctrl.Result{}, err
	}
	children, err := r.listRollingGroupSetChildren(ctx, set)
	if err != nil {
		return ctrl.Result{}, err
	}
	if frozen {
		// A released orphan in this listing means the parent may have been replaced or deleted
		// with cascade=orphan while this reconcile held a cached copy. The deletes below are
		// permanent while frozen, so the live re-read happens before them, on the unfiltered list.
		if err := r.recheckGroupSetForListedOrphans(ctx, set, children.Items); err != nil {
			// Same treatment as the non-rolling recheck: a set deleted since the entry read is not
			// requeued. A replaced or deleting parent still fails.
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		// Preserve normal rolling scale-down limits, but do not adopt orphans,
		// repair labels, build revisions or overwrite the InvalidSpec status.
		children.Items = slices.DeleteFunc(children.Items, func(child workloadsv1alpha2.RoleBasedGroup) bool {
			return !metav1.IsControlledBy(&child, set)
		})
		// A set frozen mid-rollout must not keep Rolling=True/RolloutInProgress with stale
		// revisions: that contradicts Ready=False/InvalidSpec and reads as progress. The marker is
		// written before the deletes below, because it is also the only evidence that the stored
		// checkpoint can predate a frozen shrink: the deletes are irreversible, so a crash between
		// them and this write would leave the shrink unrecorded and the clamp lost for good.
		if err := r.markFrozenRollingCondition(ctx, set); err != nil {
			return ctrl.Result{}, err
		}
		_, _, _, err := r.deleteOutOfRangeGroupSetChildren(ctx, set, children, int(*set.Spec.Replicas), limits, false,
			func() error { return r.recheckGroupSetBeforeFrozenDelete(ctx, set) })
		if err != nil {
			return ctrl.Result{}, err
		}
		partition := int32(limits.partition)
		return ctrl.Result{}, r.refreshFrozenSetCounts(ctx, set, &partition)
	}
	adopted, err := r.adoptGroupSetOrphans(ctx, set, children)
	if err != nil {
		return ctrl.Result{}, err
	}
	current, update, err := r.groupSetRevisions(ctx, set, children)
	if err != nil {
		return ctrl.Result{}, err
	}
	if set.Status.CurrentRevision == "" {
		delete(set.Annotations, groupSetReplicasAnnotation)
	}
	// The freeze could not rewrite the checkpoint, because admission rejects a patch of the set's
	// main resource while the template names a removed workload type. Record it here, on the first
	// reconcile that can write, before anything in this reconcile can return early: an early return
	// in the sync defers the fill to a reconcile where nothing remembers the freeze.
	if checkpointStale {
		if err := r.recordFrozenGroupSetCheckpoint(ctx, set, children.Items); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Persist the old template reference before deleting the last child that carries it.
	if err := r.updateRollingGroupSetStatus(ctx, set, children, current, update, limits); err != nil {
		return ctrl.Result{}, err
	}
	changed, reconcileErr := r.syncRollingGroupSet(ctx, set, children, current, update, limits)
	children, err = r.listRollingGroupSetChildren(ctx, set)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.updateRollingGroupSetStatus(ctx, set, children, current, update, limits); err != nil {
		return ctrl.Result{}, err
	}
	if reconcileErr != nil {
		return ctrl.Result{}, reconcileErr
	}
	if err := r.pruneGroupSetRevisions(ctx, set, children); err != nil {
		return ctrl.Result{}, err
	}
	if changed || adopted {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{}, nil
}

func (r *RoleBasedGroupSetReconciler) syncRollingGroupSet(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, children *workloadsv1alpha2.RoleBasedGroupList,
	current, update *groupSetRevision, limits groupSetRolloutLimits,
) (bool, error) {
	replicas := int(*set.Spec.Replicas)
	existing, ready, changed, err := r.deleteOutOfRangeGroupSetChildren(ctx, set, children, replicas, limits, true, nil)
	if err != nil || changed {
		return changed, err
	}

	capacity := replicas + limits.maxSurge - len(children.Items)
	changed, err = r.fillMissingGroupSetBaseOrdinals(ctx, set, existing, replicas, limits, current, update, capacity)
	if err != nil || changed {
		return changed, err
	}

	// Unversioned and template-owned annotations must converge even on settled
	// or partition-held groups.
	for i := range children.Items {
		child := &children.Items[i]
		if !child.DeletionTimestamp.IsZero() {
			continue
		}
		updated := child.DeepCopy()
		annotationChanged := false
		for key, value := range set.Spec.GroupTemplate.Annotations {
			if !liveTemplateAnnotation(key) {
				continue
			}
			if old, exists := child.Annotations[key]; exists && old == value {
				continue
			}
			if updated.Annotations == nil {
				updated.Annotations = make(map[string]string)
			}
			updated.Annotations[key] = value
			annotationChanged = true
		}
		if convergeTemplateOwnedAnnotations(set, updated) {
			annotationChanged = true
		}
		if r.groupSetMatchesRevision(child, update) {
			policyChanged, err := r.syncGroupSetPodGroupPolicy(ctx, set, updated, update.template)
			if err != nil {
				return changed, err
			}
			annotationChanged = annotationChanged || policyChanged
		}
		if annotationChanged {
			// This write is outside the budget and reaches every child at once, so it must not
			// make them count as unavailable; that would let the next pass update all of them.
			if err := r.client.Update(ctx, updated); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	if changed {
		return true, nil
	}

	outdated, accounting := r.classifyGroupSetChildrenForRollout(existing, replicas, limits, update)

	if !limits.inPlaceUpdate {
		changed, err = r.warmUpGroupSetSurge(ctx, set, existing, replicas, limits, update, accounting, capacity)
		if err != nil {
			return changed, err
		}
	}

	updated, err := r.rolloutGroupSetChildren(ctx, set, children, existing, outdated, ready, replicas, limits, update)
	return changed || updated, err
}

// convergeTemplateOwnedAnnotations converges revision-independent,
// template-owned annotations (currently discovery-config-version) on one
// child: the live template value wins, and a template without the key keeps
// the historical v1alpha1 content.
func convergeTemplateOwnedAnnotations(
	set *workloadsv1alpha2.RoleBasedGroupSet,
	child *workloadsv1alpha2.RoleBasedGroup,
) bool {
	changed := false
	for key := range templateOwnedAnnotationKeys {
		_, templatePresent := set.Spec.GroupTemplate.Annotations[key]
		_, childPresent := child.Annotations[key]
		// Legacy children without the annotation and a template without the
		// key already agree on the implicit v1alpha1 content; do not stamp it.
		if !templatePresent && !childPresent {
			continue
		}
		desired := desiredDiscoveryConfigVersion(set.Spec.GroupTemplate.Annotations)
		old, present := child.Annotations[key]
		if present && old == desired {
			continue
		}
		if child.Annotations == nil {
			child.Annotations = make(map[string]string, 1)
		}
		child.Annotations[key] = desired
		changed = true
	}
	return changed
}

// deleteOutOfRangeGroupSetChildren repairs the ordinal label of a child whose name still maps to an
// ordinal below replicas+maxSurge, removes the other children with a broken ordinal label or an
// ordinal at or above replicas+maxSurge, and returns the remaining children by ordinal plus the
// ready count the delete budget below is measured against.
//
// repairIdentity is false when the set is frozen: a frozen set must not write a child, so a broken
// label is left alone rather than repaired, and a child whose name still maps to an in-range
// ordinal is preserved even though its label is unusable. Only a child the name cannot place in
// range becomes eligible for deletion under the normal readiness budget, because admission would
// refuse to recreate it and the set still has to be able to shrink; the budget can keep it in place
// when nothing else is ready.
func (r *RoleBasedGroupSetReconciler) deleteOutOfRangeGroupSetChildren(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, children *workloadsv1alpha2.RoleBasedGroupList,
	replicas int, limits groupSetRolloutLimits, repairIdentity bool, beforeDelete func() error,
) (map[int]*workloadsv1alpha2.RoleBasedGroup, int, bool, error) {
	minimumReady := max(0, replicas-limits.maxUnavailable)
	existing := make(map[int]*workloadsv1alpha2.RoleBasedGroup, len(children.Items))
	ready := 0
	for i := range children.Items {
		if groupSetChildReady(&children.Items[i]) {
			ready++
		}
	}
	changed := false
	for i := range children.Items {
		child := &children.Items[i]
		index, valid := groupSetOrdinal(set, child)
		if !valid && child.DeletionTimestamp.IsZero() && metav1.IsControlledBy(child, set) {
			// The name is derived from the ordinal, so it still says which group this is. Restoring
			// the label keeps a serving group, where a delete would rebuild it and spend budget.
			// One rule, the one indexChildren applies, with the rolling budget as the limit: the
			// name decides, the label is the fallback for a name that yields no ordinal, and a name
			// that maps out of range is not rescued by its label.
			if _, inBudget := childOrdinalInBudget(set, child, replicas+limits.maxSurge); inBudget {
				if !repairIdentity {
					// The child is inside the budget. Preserve it as-is while frozen.
					continue
				}
				// A converging set repairs only what the name can place: the label alone gives no
				// ordinal to repair the identity to.
				if namedIndex, named := groupSetNameOrdinal(set, child); named && namedIndex < replicas+limits.maxSurge {
					repaired, err := r.restoreGroupSetChildIdentity(ctx, child, set.Name, strconv.Itoa(namedIndex))
					if err != nil {
						return existing, ready, changed, err
					}
					changed = changed || repaired
					continue
				}
			}
		}
		if !valid || index >= replicas+limits.maxSurge {
			// A frozen delete cannot be undone, because admission rejects the Create that would
			// rebuild the child, so only a child the name or the label provably places out of range
			// is removed. One nothing can place is preserved until the set is unfrozen, the same
			// rule childOrdinalInBudget applies to the children this path keeps.
			if !repairIdentity && !provablyOutOfRange(set, child, replicas+limits.maxSurge) {
				continue
			}
			isReady := groupSetChildReady(child)
			if child.DeletionTimestamp.IsZero() && (!isReady || ready > minimumReady) {
				// Only a delete that is really about to run pays for the caller's guard.
				if beforeDelete != nil {
					if err := beforeDelete(); err != nil {
						return existing, ready, changed, err
					}
				}
				if err := r.deleteRollingGroupSetChild(ctx, child); err != nil {
					// A failed precondition means the child changed after the listing. A frozen set
					// must not remove it, and one such child must not stall the rest of the shrink
					// or the status writes that follow, which is how the non-rolling scale-down
					// treats the same conflict.
					if !repairIdentity && apierrors.IsConflict(err) {
						continue
					}
					return existing, ready, changed, err
				}
				if isReady {
					ready--
				}
				changed = true
			}
			continue
		}
		existing[index] = child
	}
	return existing, ready, changed, nil
}

// groupSetCheckpointPredatesFrozenShrink reports whether the stored observed-replicas checkpoint can
// count ordinals that a frozen scale-down removed. The frozen path cannot rewrite the checkpoint,
// because admission rejects a patch of the set's main resource while the template names a removed
// workload type, so the annotation keeps counting those ordinals until the first non-frozen
// reconcile records it again. The FrozenInvalidSpec condition the freeze wrote marks exactly that
// window, and the caller reads it before the normal status writer replaces it. A set that carries no
// such condition is reconciled exactly as it was before the freeze existed, so a child missing for
// any other reason stays a replacement at the current revision.
func groupSetCheckpointPredatesFrozenShrink(set *workloadsv1alpha2.RoleBasedGroupSet) bool {
	frozen := meta.FindStatusCondition(set.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))
	return frozen != nil && frozen.Status == metav1.ConditionFalse &&
		frozen.Reason == constants.RollingFrozenInvalidSpec
}

// fillMissingGroupSetBaseOrdinals creates the base groups whose ordinals are not currently
// occupied. An ordinal below the partition that already existed is rebuilt at the current
// revision; anything new — scale-out, or a gap above the partition — is built at the update
// revision. The observed-replicas checkpoint is what tells the two apart.
func (r *RoleBasedGroupSetReconciler) fillMissingGroupSetBaseOrdinals(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet,
	existing map[int]*workloadsv1alpha2.RoleBasedGroup, replicas int, limits groupSetRolloutLimits,
	current, update *groupSetRevision, capacity int,
) (bool, error) {
	observedReplicas, err := strconv.Atoi(set.Annotations[groupSetReplicasAnnotation])
	if err != nil {
		observedReplicas = 0
		for index := range existing {
			if index < replicas {
				observedReplicas = max(observedReplicas, index+1)
			}
		}
		if err := r.recordGroupSetReplicas(ctx, set, observedReplicas); err != nil {
			return false, err
		}
	}
	changed := false
	baseCreated := true
	for index := 0; index < replicas; index++ {
		if existing[index] != nil {
			continue
		}
		if capacity <= 0 {
			baseCreated = false
			continue
		}
		revision := update
		if index < limits.partition && index < observedReplicas {
			revision = current
		}
		if err := r.createRollingGroupSetChild(ctx, set, newRBGForSetRevision(set, index, revision)); err != nil {
			return changed, err
		}
		capacity--
		changed = true
	}
	if baseCreated {
		if err := r.recordGroupSetReplicas(ctx, set, replicas); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

// groupSetSurgeAccounting is the live base-group state that surge creation is sized from.
type groupSetSurgeAccounting struct {
	// servingOutdated counts the in-scope base groups that are outdated and still ready. Each one
	// needs a surge slot to be replaced without downtime.
	servingOutdated int
	// readyBase counts the base groups ready now. Every other replica has already spent part of the
	// unavailable budget, whether it is a failure, a termination or an update in flight.
	readyBase int
}

func (r *RoleBasedGroupSetReconciler) classifyGroupSetChildrenForRollout(
	existing map[int]*workloadsv1alpha2.RoleBasedGroup, replicas int,
	limits groupSetRolloutLimits, update *groupSetRevision,
) ([]*workloadsv1alpha2.RoleBasedGroup, groupSetSurgeAccounting) {
	var outdated []*workloadsv1alpha2.RoleBasedGroup
	accounting := groupSetSurgeAccounting{}
	for index, child := range existing {
		isBase := index < replicas
		if isBase && groupSetChildReady(child) {
			accounting.readyBase++
		}
		if index < limits.partition || !child.DeletionTimestamp.IsZero() || r.groupSetMatchesRevision(child, update) {
			continue
		}
		outdated = append(outdated, child)
		// A group that is already down frees its own slot, so only a serving group needs surge.
		if isBase && groupSetChildReady(child) {
			accounting.servingOutdated++
		}
	}
	return outdated, accounting
}

func (r *RoleBasedGroupSetReconciler) warmUpGroupSetSurge(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet,
	existing map[int]*workloadsv1alpha2.RoleBasedGroup, replicas int, limits groupSetRolloutLimits,
	update *groupSetRevision, accounting groupSetSurgeAccounting, capacity int,
) (bool, error) {
	// Surge must cover both the serving batch and any existing deficit below the availability floor.
	floor := max(0, replicas-limits.maxUnavailable)
	needed := 0
	if accounting.servingOutdated > 0 {
		needed = min(limits.maxSurge, max(0, accounting.servingOutdated+floor-accounting.readyBase))
	}
	for index := range existing {
		if index >= replicas {
			needed--
		}
	}
	capacity = min(capacity, needed)
	changed := false
	for index := replicas; index < replicas+limits.maxSurge && capacity > 0; index++ {
		if existing[index] != nil {
			continue
		}
		if err := r.createRollingGroupSetChild(ctx, set, newRBGForSetRevision(set, index, update)); err != nil {
			return changed, err
		}
		capacity--
		changed = true
	}
	return changed, nil
}

func (r *RoleBasedGroupSetReconciler) rolloutGroupSetChildren(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, children *workloadsv1alpha2.RoleBasedGroupList,
	existing map[int]*workloadsv1alpha2.RoleBasedGroup, outdated []*workloadsv1alpha2.RoleBasedGroup,
	ready, replicas int, limits groupSetRolloutLimits, update *groupSetRevision,
) (bool, error) {
	minimumReady := max(0, replicas-limits.maxUnavailable)
	reclaimSurge := r.groupSetPartitionReady(set, children, update, limits.partition)
	if reclaimSurge {
		outdated = nil
		for index, child := range existing {
			if index >= replicas && child.DeletionTimestamp.IsZero() {
				outdated = append(outdated, child)
			}
		}
	}
	sort.Slice(outdated, func(i, j int) bool {
		left, _ := groupSetOrdinal(set, outdated[i])
		right, _ := groupSetOrdinal(set, outdated[j])
		return left > right
	})
	changed := false
	for _, child := range outdated {
		isReady := groupSetChildReady(child)
		if isReady && ready <= minimumReady {
			continue
		}
		if !reclaimSurge && (limits.inPlaceUpdate || groupSetOnlyReplicasChanged(child, update.template)) {
			if err := r.updateRollingGroupSetChild(ctx, set, child, update); err != nil {
				return changed, err
			}
		} else if err := r.deleteRollingGroupSetChild(ctx, child); err != nil {
			return changed, err
		}
		if isReady {
			ready--
		}
		changed = true
	}
	return changed, nil
}

func (r *RoleBasedGroupSetReconciler) updateRollingGroupSetChild(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet,
	child *workloadsv1alpha2.RoleBasedGroup, update *groupSetRevision,
) error {
	updated := child.DeepCopy()
	updated.Spec = *update.template.Spec.DeepCopy()
	if _, err := r.syncGroupSetPodGroupPolicy(ctx, set, updated, update.template); err != nil {
		return err
	}
	r.syncRBGMetadata(set, updated)
	updated.Labels[constants.GroupSetRevisionLabelKey] = update.name
	if err := requestGroupSetChildRollout(updated); err != nil {
		return err
	}
	return r.client.Update(ctx, updated)
}

func (r *RoleBasedGroupSetReconciler) createRollingGroupSetChild(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, child *workloadsv1alpha2.RoleBasedGroup,
) error {
	if err := controllerutil.SetControllerReference(set, child, r.scheme); err != nil {
		return err
	}
	if err := r.client.Create(ctx, child); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		existing := &workloadsv1alpha2.RoleBasedGroup{}
		if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(child), existing); err != nil {
			return err
		}
		// The re-read, not the possibly stale cache, decides whether this child is ours to claim.
		if !r.isOwnedOrAdoptable(set, existing) {
			return fmt.Errorf("RoleBasedGroup %s already exists and is not owned by RoleBasedGroupSet %s", child.Name, set.Name)
		}
		if metav1.GetControllerOfNoCopy(existing) == nil {
			if err := r.recheckGroupSetForAdoption(ctx, set, "RoleBasedGroups"); err != nil {
				return err
			}
			return r.adoptGroupSetChild(ctx, set, existing)
		}
		// The name is derived from the ordinal, so a child of this set that holds it is the one
		// being created here. The listing skipped it because its set-name label is missing or
		// wrong (a listed child's ordinal label is repaired by deleteOutOfRangeGroupSetChildren).
		// Restore both identity labels, or every pass would retry this create and report progress.
		if existing.DeletionTimestamp.IsZero() {
			_, err := r.restoreGroupSetChildIdentity(ctx, existing,
				child.Labels[constants.GroupSetNameLabelKey], child.Labels[constants.GroupSetIndexLabelKey])
			return err
		}
	}
	return nil
}

// restoreGroupSetChildIdentity sets the set-name and ordinal labels of a child this set controls,
// and reports whether it wrote. The revision label is left alone: it records what the child runs.
// The patch carries an optimistic lock, so a conflict comes back as an error.
func (r *RoleBasedGroupSetReconciler) restoreGroupSetChildIdentity(
	ctx context.Context, child *workloadsv1alpha2.RoleBasedGroup, setName, ordinal string,
) (bool, error) {
	repaired := child.DeepCopy()
	if repaired.Labels == nil {
		repaired.Labels = make(map[string]string)
	}
	repaired.Labels[constants.GroupSetNameLabelKey] = setName
	repaired.Labels[constants.GroupSetIndexLabelKey] = ordinal
	if maps.Equal(child.Labels, repaired.Labels) {
		return false, nil
	}
	return true, r.client.Patch(ctx, repaired, client.MergeFromWithOptions(child, client.MergeFromWithOptimisticLock{}))
}

func (r *RoleBasedGroupSetReconciler) deleteRollingGroupSetChild(ctx context.Context, child *workloadsv1alpha2.RoleBasedGroup) error {
	return client.IgnoreNotFound(r.client.Delete(ctx, child,
		client.PropagationPolicy(metav1.DeletePropagationForeground),
		client.Preconditions{UID: &child.UID, ResourceVersion: &child.ResourceVersion}))
}

// listOwnedGroupSetChildren lists the set's children live, keeping only the ones it controls.
//
// A live list, not the cache: on the rolling path the cached list still holds the children this
// reconcile just deleted. Only owned children count, because the frozen paths refuse to adopt
// orphans, so counting an adoptable one would report a child the set does not manage.
func (r *RoleBasedGroupSetReconciler) listOwnedGroupSetChildren(
	ctx context.Context, rbgset *workloadsv1alpha2.RoleBasedGroupSet,
) ([]workloadsv1alpha2.RoleBasedGroup, error) {
	selector, _ := labels.Parse(fmt.Sprintf("%s=%s", constants.GroupSetNameLabelKey, rbgset.Name))
	var rbglist workloadsv1alpha2.RoleBasedGroupList
	if err := r.apiReader.List(
		ctx, &rbglist, client.InNamespace(rbgset.Namespace), client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return nil, err
	}
	var owned []workloadsv1alpha2.RoleBasedGroup
	for i := range rbglist.Items {
		if metav1.IsControlledBy(&rbglist.Items[i], rbgset) {
			owned = append(owned, rbglist.Items[i])
		}
	}
	return owned, nil
}

// recordFrozenGroupSetCheckpoint persists the checkpoint a frozen scale-down could not write: it
// lowers the stored count to the base ordinals that are still present, so the ordinals the freeze
// removed read as new scale-out on the next fill. It only ever lowers the count, and it does nothing
// when no checkpoint is stored (the fill derives the count from the children then) or when no
// in-range child is present (the checkpoint is the only record of the ordinals about to be rebuilt).
func (r *RoleBasedGroupSetReconciler) recordFrozenGroupSetCheckpoint(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, children []workloadsv1alpha2.RoleBasedGroup,
) error {
	stored, err := strconv.Atoi(set.Annotations[groupSetReplicasAnnotation])
	if err != nil {
		return nil
	}
	present := 0
	limit := int(*set.Spec.Replicas)
	for i := range children {
		child := &children[i]
		if !metav1.IsControlledBy(child, set) || !child.DeletionTimestamp.IsZero() {
			continue
		}
		// The survivors are the children the frozen deletes keep, so they are placed by the same
		// rule: a preserved child with a broken index label is still a base ordinal that exists,
		// and counting it by groupSetOrdinal instead would drop it and leave the checkpoint
		// counting the ordinals the shrink removed.
		if index, ok := childOrdinalInBudget(set, child, limit); ok {
			present = max(present, index+1)
		}
	}
	// The marker proves the set was frozen, not that it shrank: it is written before the deletes, so
	// a child deleted or garbage-collected while the template was invalid would otherwise lower the
	// checkpoint and let the partition rebuild that ordinal at the update revision. A stored count
	// above the replica count is the evidence that this controller shrank the set.
	if stored <= limit {
		return nil
	}
	if present == 0 || present >= stored {
		return nil
	}
	return r.recordGroupSetReplicas(ctx, set, present)
}

func (r *RoleBasedGroupSetReconciler) recordGroupSetReplicas(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, replicas int,
) error {
	value := strconv.Itoa(replicas)
	if set.Annotations[groupSetReplicasAnnotation] == value {
		return nil
	}
	// This checkpoint distinguishes scale-out from replacement below a newly increased partition.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &workloadsv1alpha2.RoleBasedGroupSet{}
		if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(set), latest); err != nil {
			return err
		}
		if latest.UID != set.UID || latest.Generation != set.Generation {
			return fmt.Errorf("RoleBasedGroupSet %s changed during reconciliation", set.Name)
		}
		base := latest.DeepCopy()
		if latest.Annotations == nil {
			latest.Annotations = make(map[string]string)
		}
		latest.Annotations[groupSetReplicasAnnotation] = value
		if err := r.client.Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		set.Annotations = latest.Annotations
		return nil
	})
}

func (r *RoleBasedGroupSetReconciler) groupSetPartitionReady(
	set *workloadsv1alpha2.RoleBasedGroupSet, children *workloadsv1alpha2.RoleBasedGroupList,
	update *groupSetRevision, partition int,
) bool {
	ready := 0
	for i := range children.Items {
		child := &children.Items[i]
		index, valid := groupSetOrdinal(set, child)
		if valid && index >= partition && index < int(*set.Spec.Replicas) &&
			r.groupSetMatchesRevision(child, update) && groupSetChildReady(child) {
			ready++
		}
	}
	return ready == int(*set.Spec.Replicas)-partition
}

// markUnresolvableStrategyCondition replaces the blocker that described a frozen template once the
// template is repaired but the stored rollout strategy still cannot be resolved. The set is no
// longer frozen, so keeping the frozen wording would claim a template that names a removed workload
// type when it no longer does, and the stale Rolling condition would keep describing a freeze that
// was lifted. What blocks the rollout now is the strategy itself.
func (r *RoleBasedGroupSetReconciler) markUnresolvableStrategyCondition(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, strategyErr error,
) error {
	conditions := []metav1.Condition{
		{
			Type: string(workloadsv1alpha2.RoleBasedGroupSetReady), Status: metav1.ConditionFalse,
			Reason: constants.ProgressingReasonInvalidSpec, Message: strategyErr.Error(),
			ObservedGeneration: set.Generation,
		},
		{
			Type: string(workloadsv1alpha2.RoleBasedGroupSetRolling), Status: metav1.ConditionFalse,
			Reason:             constants.ProgressingReasonInvalidSpec,
			Message:            "Rollout cannot proceed: the stored rollout strategy cannot be resolved.",
			ObservedGeneration: set.Generation,
		},
	}
	// Compare the semantic fields, not the whole condition: the stored ones carry a
	// LastTransitionTime the local copy does not, so a DeepEqual gate never matches.
	changed := false
	for _, condition := range conditions {
		existing := meta.FindStatusCondition(set.Status.Conditions, condition.Type)
		if existing == nil || existing.Status != condition.Status || existing.Reason != condition.Reason ||
			existing.Message != condition.Message || existing.ObservedGeneration != condition.ObservedGeneration {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return r.writeFrozenStatus(ctx, set, func(latest *workloadsv1alpha2.RoleBasedGroupSet) bool {
		written := false
		for i := range conditions {
			written = meta.SetStatusCondition(&latest.Status.Conditions, conditions[i]) || written
		}
		return written
	})
}

// markFrozenRollingCondition reports that the rollout is frozen rather than in progress. The
// revisions are left as they were: the set cannot advance them while the template is invalid, and
// rewriting them would claim a revision the children never received.
func (r *RoleBasedGroupSetReconciler) markFrozenRollingCondition(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet,
) error {
	frozen := metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupSetRolling), ObservedGeneration: set.Generation,
		Status: metav1.ConditionFalse, Reason: constants.RollingFrozenInvalidSpec,
		Message: "Rollout is frozen: the group template names a workload type v0.10.0 cannot " +
			"reconcile. The Ready condition carries the validation error.",
	}
	// Compare the semantic fields, not the whole condition: the stored one carries a
	// LastTransitionTime the local copy does not, so a DeepEqual gate never matches.
	if existing := meta.FindStatusCondition(set.Status.Conditions, frozen.Type); existing != nil &&
		existing.Status == frozen.Status && existing.Reason == frozen.Reason &&
		existing.Message == frozen.Message && existing.ObservedGeneration == frozen.ObservedGeneration {
		return nil
	}
	// The frozen scale-down deletes children before this write, so the set can be replaced or have
	// its generation advanced in between; writeFrozenStatus refuses to stamp the condition onto
	// the newer object.
	return r.writeFrozenStatus(ctx, set, func(latest *workloadsv1alpha2.RoleBasedGroupSet) bool {
		return meta.SetStatusCondition(&latest.Status.Conditions, frozen)
	})
}

func (r *RoleBasedGroupSetReconciler) updateRollingGroupSetStatus(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, children *workloadsv1alpha2.RoleBasedGroupList,
	current, update *groupSetRevision, limits groupSetRolloutLimits,
) error {
	status := *set.Status.DeepCopy()
	status.ObservedGeneration = set.Generation
	status.CurrentRevision = current.name
	status.UpdateRevision = update.name
	status.Replicas = int32(len(children.Items))
	status.ReadyReplicas = 0
	status.CurrentReplicas = 0
	status.UpdatedReplicas = 0
	status.UpdatedReadyReplicas = 0
	status.ExpectedUpdatedReplicas = *set.Spec.Replicas - int32(limits.partition)
	for i := range children.Items {
		child := &children.Items[i]
		ready := groupSetChildReady(child)
		if ready {
			status.ReadyReplicas++
		}
		index, valid := groupSetOrdinal(set, child)
		if !valid || index >= int(*set.Spec.Replicas) || !child.DeletionTimestamp.IsZero() {
			continue
		}
		if r.groupSetMatchesRevision(child, update) {
			status.UpdatedReplicas++
			if ready {
				status.UpdatedReadyReplicas++
			}
		} else {
			status.CurrentReplicas++
		}
	}
	readyCondition := metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupSetReady), ObservedGeneration: set.Generation,
		Status: metav1.ConditionFalse, Reason: "ReplicasNotReady",
		Message: fmt.Sprintf("Waiting for replicas to be ready (%d/%d)", status.ReadyReplicas, *set.Spec.Replicas),
	}
	if status.ReadyReplicas >= *set.Spec.Replicas {
		readyCondition.Status = metav1.ConditionTrue
		readyCondition.Reason = "AllReplicasReady"
		readyCondition.Message = "All RoleBasedGroup replicas are ready."
	}
	meta.SetStatusCondition(&status.Conditions, readyCondition)

	complete := status.UpdatedReplicas == *set.Spec.Replicas && status.ReadyReplicas == *set.Spec.Replicas &&
		status.Replicas == *set.Spec.Replicas
	rolling := metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupSetRolling), ObservedGeneration: set.Generation,
		Status: metav1.ConditionTrue, Reason: "RolloutInProgress",
		Message: fmt.Sprintf("Updating RoleBasedGroups to revision %s", update.name),
	}
	previous := meta.FindStatusCondition(set.Status.Conditions, rolling.Type)
	sameTemplate := set.Status.UpdateRevision == update.name
	switch {
	case complete:
		status.CurrentRevision = update.name
		rolling.Status = metav1.ConditionFalse
		rolling.Reason = "RolloutComplete"
		rolling.Message = "All RoleBasedGroups have completed the rollout."
	case sameTemplate && previous != nil && previous.Status == metav1.ConditionFalse &&
		(previous.Reason == "RolloutComplete" ||
			(previous.Reason == "PartitionComplete" && set.Status.ExpectedUpdatedReplicas >= status.ExpectedUpdatedReplicas)):
		// Readiness loss alone must not reopen a completed rollout.
		rolling.Status = previous.Status
		rolling.Reason = previous.Reason
		rolling.Message = previous.Message
	case limits.partition > 0 && status.Replicas == *set.Spec.Replicas &&
		r.groupSetPartitionReady(set, children, update, limits.partition):
		rolling.Status = metav1.ConditionFalse
		rolling.Reason = "PartitionComplete"
		rolling.Message = "All RoleBasedGroups at or above the partition have completed the rollout."
	}
	meta.SetStatusCondition(&status.Conditions, rolling)
	if reflect.DeepEqual(set.Status, status) {
		return nil
	}
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &workloadsv1alpha2.RoleBasedGroupSet{}
		if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(set), latest); err != nil {
			return err
		}
		if latest.UID != set.UID || latest.Generation != set.Generation {
			return fmt.Errorf("RoleBasedGroupSet %s changed during reconciliation", set.Name)
		}
		latest.Status = status
		return r.client.Status().Update(ctx, latest)
	}); err != nil {
		return err
	}
	set.Status = status
	current.name = status.CurrentRevision
	if current.name == update.name {
		current.template = update.template
	}
	return nil
}
