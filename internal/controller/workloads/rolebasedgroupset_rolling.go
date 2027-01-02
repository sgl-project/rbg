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
	"sort"
	"strconv"
	"strings"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
)

const groupSetLifecycleGenerationAnnotation = constants.RBGPrefix + "groupset-lifecycle-generation"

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

// groupSetChildServing reports that the child has observed its generation and
// reports Ready, regardless of whether a downstream rollout condition has
// settled.
func groupSetChildServing(child *workloadsv1alpha2.RoleBasedGroup) bool {
	if !child.DeletionTimestamp.IsZero() || child.Status.ObservedGeneration < child.Generation ||
		!meta.IsStatusConditionTrue(child.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady)) {
		return false
	}
	// Metadata-only writes keep the old generation, so only the echoed request proves the child
	// rolled out the object the set last wrote.
	if request, ok := child.Annotations[constants.RolloutRequestAnnotationKey]; ok && child.Status.ObservedRolloutRequest != request {
		return false
	}
	return true
}

func groupSetChildReady(child *workloadsv1alpha2.RoleBasedGroup) bool {
	if !groupSetChildServing(child) {
		return false
	}
	rolling := meta.FindStatusCondition(child.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))
	return rolling == nil || (rolling.ObservedGeneration >= child.Generation && rolling.Status == metav1.ConditionFalse)
}

// A stable group can cover another disruption. A lifecycle change or a transient
// blocker may leave a group serving without providing that guarantee.
type groupSetCapacity struct {
	available int
	serving   int
}

func (c *groupSetCapacity) add(other groupSetCapacity) {
	c.available += other.available
	c.serving += other.serving
}

type groupSetBudget struct {
	current groupSetCapacity
	floor   int
}

// shortfall applies the same rule to a batch of base targets (surge sizing)
// and a single operation (admission). One ready surge covers both deficits.
func (b groupSetBudget) shortfall(cost groupSetCapacity) int {
	deficit := func(current, spend int) int {
		// A deficit must not block repairs that consume none of this capacity.
		if spend == 0 {
			return 0
		}
		return max(0, b.floor+spend-current)
	}
	return max(deficit(b.current.available, cost.available), deficit(b.current.serving, cost.serving))
}

func (b *groupSetBudget) tryReserve(c groupSetChild) bool {
	// A group with uncertain readiness still needs other groups to cover the floor.
	if c.hold || (c.needsCover && b.current.serving < b.floor) || b.shortfall(c.cost) > 0 {
		return false
	}
	b.current.available -= c.cost.available
	b.current.serving -= c.cost.serving
	return true
}

type groupSetChild struct {
	group      *workloadsv1alpha2.RoleBasedGroup
	index      int
	valid      bool
	matches    bool
	ready      bool
	cost       groupSetCapacity
	hold       bool
	liveHooks  bool
	needsCover bool
	recreate   bool
	resume     bool
}

func (r *RoleBasedGroupSetReconciler) observeGroupSetChild(
	set *workloadsv1alpha2.RoleBasedGroupSet, child *workloadsv1alpha2.RoleBasedGroup, update *groupSetRevision, limits groupSetRolloutLimits,
) groupSetChild {
	index, valid := groupSetOrdinal(set, child)
	c := groupSetChild{group: child, index: index, valid: valid}
	if !child.DeletionTimestamp.IsZero() {
		c.hold = true
		return c
	}
	c.matches = r.groupSetMatchesRevision(child, update)
	c.liveHooks = c.matches || (valid && index < limits.partition)
	c.recreate = !c.matches && !limits.inPlaceUpdate && !groupSetOnlyReplicasChanged(child, update.template)
	c.ready = groupSetChildReady(child)
	if c.ready {
		c.cost = groupSetCapacity{available: 1, serving: 1}
	} else if child.Annotations[groupSetLifecycleGenerationAnnotation] == strconv.FormatInt(child.Generation, 10) {
		// Before observation this write is neither a repair slot nor proven capacity.
		c.hold = child.Status.ObservedGeneration < child.Generation
		// Even with a pending rollout request a hook removal must reach a waiting group.
		c.liveHooks = c.liveHooks || c.hold || meta.IsStatusConditionTrue(child.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))
		if groupSetChildServing(child) {
			c.cost.serving = 1
		}
	}
	if !c.hold && c.cost.serving == 0 && !c.failed() {
		if valid && !c.matches {
			c.cost = c.resumeCapacity(update.template)
			c.resume = c.cost.serving > 0
		}
		c.needsCover = !c.resume
	}
	return c
}

func (c groupSetChild) failed() bool {
	ready := currentGroupSetChildCondition(c.group, workloadsv1alpha2.RoleBasedGroupReady)
	return c.group.Status.ObservedGeneration == c.group.Generation && ready != nil && ready.Status == metav1.ConditionFalse
}

// A stable pause can cover cleanup without acknowledging a rollout request.
func (c groupSetChild) resumeCapacity(target *workloadsv1alpha2.RoleBasedGroupTemplateSpec) groupSetCapacity {
	child := c.group
	ready := currentGroupSetChildCondition(child, workloadsv1alpha2.RoleBasedGroupReady)
	rolling := currentGroupSetChildCondition(child, workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress)
	progress := currentGroupSetChildCondition(child, workloadsv1alpha2.RoleBasedGroupProgressing)
	if child.Status.ObservedGeneration != child.Generation || ready == nil || ready.Status != metav1.ConditionTrue ||
		rolling == nil || rolling.Status != metav1.ConditionTrue || progress == nil {
		return groupSetCapacity{}
	}
	var cost groupSetCapacity
	switch {
	case progress.Status == metav1.ConditionFalse && progress.Reason == constants.ProgressingReasonPaused,
		progress.Status == metav1.ConditionTrue && progress.Reason == constants.ProgressingReasonRoleInstanceSetUpdated && rolling.Reason == rolesAtPartition:
		cost = groupSetCapacity{available: 1, serving: 1}
	case progress.Status == metav1.ConditionTrue && isRBGBlockerFamily(progress.Reason),
		progress.Status == metav1.ConditionFalse && progress.Reason == constants.ProgressingReasonConverged:
		// A blocker can clear, and a converged coordination step can advance.
		cost = groupSetCapacity{serving: 1}
	default:
		return groupSetCapacity{}
	}
	if !c.canResume(target, progress.Reason) {
		return groupSetCapacity{}
	}
	return cost
}

func (c groupSetChild) canResume(target *workloadsv1alpha2.RoleBasedGroupTemplateSpec, reason string) bool {
	child := c.group
	paused := reason == constants.ProgressingReasonPaused
	partitioned := reason == constants.ProgressingReasonRoleInstanceSetUpdated
	next := workloadsv1alpha2.RoleBasedGroup{Spec: target.Spec}
	var held, released bool
	for i := range child.Spec.Roles {
		role := &child.Spec.Roles[i]
		status, found := child.GetRoleStatus(role.Name)
		if !found || role.Replicas == nil || status.Replicas != *role.Replicas || status.ReadyReplicas != status.Replicas ||
			status.UpdatedReplicas < 0 || status.UpdatedReplicas > status.Replicas {
			return false
		}
		remaining := int(status.Replicas - status.UpdatedReplicas)
		if remaining == 0 {
			continue
		}
		if !roleHoldsReplicas(role, remaining) {
			// Only the group knows the effective partition of a coordinated peer.
			if !paused && !partitioned {
				return false
			}
			continue
		}
		held = true
		if paused && !role.RolloutStrategy.RollingUpdate.Paused {
			continue
		}
		nextRole, err := next.GetRole(role.Name)
		if err != nil || !roleHoldsReplicas(nextRole, remaining) {
			released = true
		} else if partitioned {
			// Releasing a different role must not leave the peer stuck.
			return false
		}
	}
	if isRBGBlockerFamily(reason) {
		return !apiequality.Semantic.DeepEqual(groupSetChildTemplate(child).Spec, target.Spec)
	}
	return released || (held && c.recreate)
}

func currentGroupSetChildCondition(child *workloadsv1alpha2.RoleBasedGroup, kind workloadsv1alpha2.RoleBasedGroupConditionType) *metav1.Condition {
	condition := meta.FindStatusCondition(child.Status.Conditions, string(kind))
	if condition == nil || condition.ObservedGeneration != child.Generation {
		return nil
	}
	return condition
}

func roleHoldsReplicas(role *workloadsv1alpha2.RoleSpec, remaining int) bool {
	if role.RolloutStrategy == nil || role.RolloutStrategy.RollingUpdate == nil {
		return false
	}
	strategy := role.RolloutStrategy.RollingUpdate
	partition, err := utils.CalculatePartitionReplicas(strategy.Partition, role.Replicas)
	return err == nil && (strategy.Paused || remaining <= partition)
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
	limits, err := resolveGroupSetRollout(set)
	if err != nil {
		return ctrl.Result{}, err
	}
	children, err := r.listRollingGroupSetChildren(ctx, set)
	if err != nil {
		return ctrl.Result{}, err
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

	snapshot := r.observeGroupSet(set, children, limits, update)
	// Persist the old template reference before deleting the last child that carries it.
	if err := r.updateRollingGroupSetStatus(ctx, set, snapshot, current, update, limits); err != nil {
		return ctrl.Result{}, err
	}
	changed, reconcileErr := r.syncRollingGroupSet(ctx, set, snapshot, current, update, limits)
	children, err = r.listRollingGroupSetChildren(ctx, set)
	if err != nil {
		return ctrl.Result{}, err
	}
	snapshot = r.observeGroupSet(set, children, limits, update)
	if err := r.updateRollingGroupSetStatus(ctx, set, snapshot, current, update, limits); err != nil {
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
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, snapshot *groupSetSnapshot,
	current, update *groupSetRevision, limits groupSetRolloutLimits,
) (bool, error) {
	replicas := int(*set.Spec.Replicas)
	changed, err := r.deleteOutOfRangeGroupSetChildren(ctx, set, snapshot)
	if err != nil || changed {
		return changed, err
	}

	capacity := snapshot.limit - len(snapshot.children)
	changed, err = r.fillMissingGroupSetBaseOrdinals(ctx, set, snapshot.existing, replicas, limits, current, update, capacity)
	if err != nil || changed {
		return changed, err
	}

	changed, err = r.syncGroupSetLiveSettings(ctx, set, snapshot.children, update)
	if err != nil || changed {
		return changed, err
	}

	if !limits.inPlaceUpdate {
		changed, err = r.warmUpGroupSetSurge(ctx, set, snapshot, replicas, limits, update, capacity)
		if err != nil {
			return changed, err
		}
	}

	updated, err := r.rolloutGroupSetChildren(ctx, set, snapshot, update)
	return changed || updated, err
}

func (r *RoleBasedGroupSetReconciler) syncGroupSetLiveSettings(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, children []groupSetChild, update *groupSetRevision,
) (bool, error) {
	// Live settings must converge even on settled or partition-held groups.
	changed := false
	for _, c := range children {
		child := c.group
		if !child.DeletionTimestamp.IsZero() {
			continue
		}
		updated := child.DeepCopy()
		childChanged := false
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
			childChanged = true
		}
		if convergeTemplateOwnedAnnotations(set, updated) {
			childChanged = true
		}
		if c.liveHooks {
			if syncGroupSetLifecycles(set, updated) {
				// A second template edit can arrive before the child observes
				// this write. Its stale generation is not a free repair slot.
				if updated.Annotations == nil {
					updated.Annotations = make(map[string]string)
				}
				updated.Annotations[groupSetLifecycleGenerationAnnotation] = strconv.FormatInt(child.Generation+1, 10)
				childChanged = true
			}
		}
		if c.matches {
			policyChanged, err := r.syncGroupSetPodGroupPolicy(ctx, set, updated, update.template)
			if err != nil {
				return changed, err
			}
			childChanged = childChanged || policyChanged
		}
		if childChanged {
			if err := r.client.Update(ctx, updated); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	return changed, nil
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

// Repair recoverable labels before considering removal of an out-of-range group.
func (r *RoleBasedGroupSetReconciler) deleteOutOfRangeGroupSetChildren(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, s *groupSetSnapshot,
) (bool, error) {
	// Keep one extra serving group through a resume unless a base needs its slot to rebuild.
	cleanup := s.budget
	missing := len(s.existing)-len(s.surge) < int(*set.Spec.Replicas)
	if s.resuming && s.failedBases == 0 && (!missing || !s.rebuilding) {
		cleanup.current.serving--
	}
	changed := false
	for _, c := range s.children {
		child := c.group
		if c.valid && c.index < s.limit {
			continue
		}
		if !c.valid && child.DeletionTimestamp.IsZero() && metav1.IsControlledBy(child, set) {
			// The name is derived from the ordinal, so it still says which group this is. Restoring
			// the label keeps a serving group, where a delete would rebuild it and spend budget.
			if nameIndex, ok := groupSetNameOrdinal(set, child); ok && nameIndex < s.limit {
				repaired, err := r.restoreGroupSetChildIdentity(ctx, child, set.Name, strconv.Itoa(nameIndex))
				if err != nil {
					return changed, err
				}
				changed = changed || repaired
				continue
			}
		}
		if cleanup.tryReserve(c) {
			if err := r.deleteRollingGroupSetChild(ctx, child); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	return changed, nil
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

type groupSetSnapshot struct {
	limit          int
	children       []groupSetChild
	existing       map[int]*workloadsv1alpha2.RoleBasedGroup
	budget         groupSetBudget
	base           groupSetCapacity
	targets        groupSetCapacity
	outdated       []groupSetChild
	surge          []groupSetChild
	partitionReady bool
	needsCover     bool
	rebuilding     bool
	failedBases    int
	resuming       bool
}

func (r *RoleBasedGroupSetReconciler) observeGroupSet(
	set *workloadsv1alpha2.RoleBasedGroupSet, children *workloadsv1alpha2.RoleBasedGroupList,
	limits groupSetRolloutLimits, update *groupSetRevision,
) *groupSetSnapshot {
	replicas := int(*set.Spec.Replicas)
	s := &groupSetSnapshot{
		children: make([]groupSetChild, 0, len(children.Items)),
		limit:    replicas + limits.maxSurge,
		existing: make(map[int]*workloadsv1alpha2.RoleBasedGroup, len(children.Items)),
		budget:   groupSetBudget{floor: max(0, replicas-limits.maxUnavailable)},
	}
	updatedReady := 0
	for i := range children.Items {
		c := r.observeGroupSetChild(set, &children.Items[i], update, limits)
		s.children = append(s.children, c)
		// An out-of-range group still contributes until its deletion is reserved.
		s.budget.current.add(c.cost)
		if !c.valid || c.index >= s.limit {
			continue
		}
		s.existing[c.index] = c.group
		if c.index < replicas {
			s.base.add(c.cost)
			if c.index >= limits.partition && c.matches && c.ready {
				updatedReady++
			}
		} else {
			s.surge = append(s.surge, c)
		}
		if c.index < limits.partition || c.hold || c.matches {
			continue
		}
		s.outdated = append(s.outdated, c)
		if c.index < replicas {
			s.targets.add(c.cost)
			s.resuming = s.resuming || c.resume
			if c.recreate {
				s.rebuilding = true
				if c.failed() {
					s.failedBases++
				}
			}
			s.needsCover = s.needsCover || c.needsCover
		}
	}
	s.partitionReady = updatedReady == replicas-limits.partition
	return s
}

func (r *RoleBasedGroupSetReconciler) warmUpGroupSetSurge(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, s *groupSetSnapshot, replicas int,
	limits groupSetRolloutLimits, update *groupSetRevision, capacity int,
) (bool, error) {
	base := groupSetBudget{current: s.base, floor: s.budget.floor}
	shortfall := base.shortfall(s.targets)
	if s.needsCover {
		shortfall = max(shortfall, base.floor-base.current.serving)
	}
	needed := min(limits.maxSurge, shortfall) - len(s.surge)
	capacity = min(capacity, needed)
	changed := false
	for index := replicas; index < replicas+limits.maxSurge && capacity > 0; index++ {
		if s.existing[index] != nil {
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
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, s *groupSetSnapshot, update *groupSetRevision,
) (bool, error) {
	candidates := s.outdated
	if s.partitionReady {
		candidates = s.surge
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].index > candidates[j].index
	})
	overLimit := len(s.children) - s.limit
	changed := false
	for _, c := range candidates {
		child := c.group
		// While an excess group is needed for cover, only delete failed bases
		// if doing so will actually open a slot for a replacement.
		if overLimit > 0 && c.recreate && c.index < int(*set.Spec.Replicas) && (!c.failed() || s.failedBases <= overLimit) {
			continue
		}
		if !s.budget.tryReserve(c) {
			continue
		}
		if !s.partitionReady && !c.recreate {
			if err := r.updateRollingGroupSetChild(ctx, set, child, update); err != nil {
				return changed, err
			}
		} else if err := r.deleteRollingGroupSetChild(ctx, child); err != nil {
			return changed, err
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
	syncGroupSetLifecycles(set, updated)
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
// The patch also rewrites a stored legacy update-strategy type: without validation ratcheting, the API
// server rejects any write that leaves one in place, even a label-only one.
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
	healLegacyUpdateStrategyTypes(repaired.Spec.Roles)
	return true, r.client.Patch(ctx, repaired, client.MergeFromWithOptions(child, client.MergeFromWithOptimisticLock{}))
}

func (r *RoleBasedGroupSetReconciler) deleteRollingGroupSetChild(ctx context.Context, child *workloadsv1alpha2.RoleBasedGroup) error {
	return client.IgnoreNotFound(r.client.Delete(ctx, child,
		client.PropagationPolicy(metav1.DeletePropagationForeground),
		client.Preconditions{UID: &child.UID, ResourceVersion: &child.ResourceVersion}))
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

func (r *RoleBasedGroupSetReconciler) updateRollingGroupSetStatus(
	ctx context.Context, set *workloadsv1alpha2.RoleBasedGroupSet, snapshot *groupSetSnapshot,
	current, update *groupSetRevision, limits groupSetRolloutLimits,
) error {
	status := *set.Status.DeepCopy()
	status.ObservedGeneration = set.Generation
	status.CurrentRevision = current.name
	status.UpdateRevision = update.name
	status.Replicas = int32(len(snapshot.children))
	status.ReadyReplicas = 0
	status.CurrentReplicas = 0
	status.UpdatedReplicas = 0
	status.UpdatedReadyReplicas = 0
	status.ExpectedUpdatedReplicas = *set.Spec.Replicas - int32(limits.partition)
	for _, c := range snapshot.children {
		if c.ready {
			status.ReadyReplicas++
		}
		if !c.valid || c.index >= int(*set.Spec.Replicas) || !c.group.DeletionTimestamp.IsZero() {
			continue
		}
		if c.matches {
			status.UpdatedReplicas++
			if c.ready {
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
		snapshot.partitionReady:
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
