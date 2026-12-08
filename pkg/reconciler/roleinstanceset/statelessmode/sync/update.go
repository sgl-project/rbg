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

package sync

import (
	"fmt"
	"sort"
	"time"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/inplace/instance/inplaceupdate"
	"sigs.k8s.io/rbgs/pkg/inplace/instance/lifecycle"
	"sigs.k8s.io/rbgs/pkg/inplace/instance/specifieddelete"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/instancepolicy"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/core"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
)

func (rc *realControl) Update(
	set *workloadsv1alpha2.RoleInstanceSet,
	currentRevision *apps.ControllerRevision,
	updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision,
	instances []*workloadsv1alpha2.RoleInstance,
) error {
	key := utils.GetControllerKey(set)
	coreControl := core.New(set)

	// 1. refresh states for all instances
	var modified bool
	for _, instance := range instances {
		patchedState, duration, err := rc.refreshInstanceState(set, coreControl, instance)
		if err != nil {
			return err
		} else if duration > 0 {
			utils.DurationStore.Push(key, duration)
		}
		if patchedState {
			modified = true
		}
	}
	if modified {
		return nil
	}

	if set.Spec.UpdateStrategy.Paused {
		return nil
	}

	// 2. calculate update diff and the revision to update
	diffRes := calculateDiffsWithExpectation(set, instances, currentRevision.Name, updateRevision.Name)
	if diffRes.updateNum == 0 {
		return nil
	}

	// 3. find all matched instances can update
	targetRevision := updateRevision
	if diffRes.updateNum < 0 {
		targetRevision = currentRevision
	}
	var waitUpdateIndexes []int
	for i, instance := range instances {
		if coreControl.IsInstanceUpdatePaused(instance) {
			continue
		}

		var waitUpdate, canUpdate bool
		if diffRes.updateNum > 0 {
			waitUpdate = !utils.EqualToRevisionHash("", instance, updateRevision.Name)
		} else {
			waitUpdate = utils.EqualToRevisionHash("", instance, updateRevision.Name)
		}
		if waitUpdate {
			switch lifecycle.GetRoleInstanceLifecycleState(instance) {
			case constants.RoleInstanceLifecycleStatePreparingDelete:
				klog.V(3).Infof("InstanceSet %s/%s find instance %s in state %s, so skip to update it",
					set.Namespace, set.Name, instance.Name, lifecycle.GetRoleInstanceLifecycleState(instance))
			case constants.RoleInstanceLifecycleStateUpdated:
				klog.V(3).Infof("InstanceSet %s/%s find instance %s in state %s but not in updated revision",
					set.Namespace, set.Name, instance.Name, constants.RoleInstanceLifecycleStateUpdated)
				canUpdate = true
			default:
				canUpdate = true
			}
		}
		if canUpdate {
			waitUpdateIndexes = append(waitUpdateIndexes, i)
		}
	}

	// 4. sort all instances waiting to update
	waitUpdateIndexes = SortUpdateIndexes(coreControl, set.Spec.UpdateStrategy, instances, waitUpdateIndexes)

	// 5. limit max count of instances can update
	waitUpdateIndexes = limitUpdateIndexes(coreControl, set.Spec.MinReadySeconds, diffRes, waitUpdateIndexes, instances, targetRevision.Name)

	// 6. update instances
	for _, idx := range waitUpdateIndexes {
		instance := instances[idx]
		duration, err := rc.updateInstance(set, coreControl, targetRevision, revisions, instance)
		if duration > 0 {
			utils.DurationStore.Push(key, duration)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

func (rc *realControl) refreshInstanceState(gs *workloadsv1alpha2.RoleInstanceSet, coreControl core.Control, instance *workloadsv1alpha2.RoleInstance) (bool, time.Duration, error) {
	// Recover a stale PreparingUpdate state and its preUpdateHook NotReady key
	// before any short-circuit (paused sets, empty update diffs, ordinary
	// rollouts): only the lifecycle state machine clears them, and an instance
	// carrying them counts as unavailable forever. No-op for sets that still
	// own a lifecycle and for clean instances.
	rescued, err := rc.rescueStalePreparingUpdate(gs, instance)
	if err != nil {
		return false, 0, err
	}
	if rescued {
		return true, 0, nil
	}
	opts := coreControl.GetUpdateOptions()
	opts = inplaceupdate.SetOptionsDefaults(opts)

	res := rc.inplaceControl.Refresh(instance, opts)
	if res.RefreshErr != nil {
		klog.Errorf("InstanceSet %s/%s failed to update instance %s condition for inplace: %v",
			gs.Namespace, gs.Name, instance.Name, res.RefreshErr)
		return false, 0, res.RefreshErr
	}

	var state constants.RoleInstanceLifecycleStateType
	switch lifecycle.GetRoleInstanceLifecycleState(instance) {
	case constants.RoleInstanceLifecycleStateUpdating:
		if opts.CheckRoleInstanceUpdateCompleted(instance) == nil {
			if gs.Spec.Lifecycle != nil && !lifecycle.IsRoleInstanceHooked(gs.Spec.Lifecycle.InPlaceUpdate, instance) {
				state = constants.RoleInstanceLifecycleStateUpdated
			} else {
				state = constants.RoleInstanceLifecycleStateNormal
			}
		}
	case constants.RoleInstanceLifecycleStateUpdated:
		if gs.Spec.Lifecycle == nil ||
			gs.Spec.Lifecycle.InPlaceUpdate == nil ||
			lifecycle.IsRoleInstanceAllHooked(gs.Spec.Lifecycle.InPlaceUpdate, instance) {
			state = constants.RoleInstanceLifecycleStateNormal
		}
	}

	if state != "" {
		var markNotReady bool
		if gs.Spec.Lifecycle != nil && gs.Spec.Lifecycle.InPlaceUpdate != nil {
			markNotReady = gs.Spec.Lifecycle.InPlaceUpdate.MarkNotReady
		}
		if updated, gotInstance, err := rc.lifecycleControl.UpdateRoleInstanceLifecycle(instance, state, markNotReady); err != nil {
			return false, 0, err
		} else if updated {
			utils.ResourceVersionExpectations.Expect(gotInstance)
			klog.V(3).Infof("InstanceSet %s update instance %s lifecycle to %s", utils.GetControllerKey(gs), instance.Name, state)
			return true, res.DelayDuration, nil
		}
	}

	return false, res.DelayDuration, nil
}

func (rc *realControl) updateInstance(set *workloadsv1alpha2.RoleInstanceSet, coreControl core.Control,
	updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision,
	instance *workloadsv1alpha2.RoleInstance,
) (time.Duration, error) {

	if set.Spec.UpdateStrategy.Type == workloadsv1alpha2.RecreatePodUpdateStrategyType && set.Spec.Lifecycle == nil {
		// RecreatePod without the legacy lifecycle protocol keeps the instance
		// identity: move the spec to the new revision and stamp the
		// controller-owned update policy so the RoleInstance controller
		// rebuilds the member Pods. Sets with spec.lifecycle keep the
		// specified-delete replacement so their deletion hooks keep firing;
		// revisions that change the component shape cannot move in place and
		// fall back to replacement below.
		moved, err := rc.moveInstanceSpecForRecreatePod(set, coreControl, updateRevision, revisions, instance)
		if err != nil {
			return 0, err
		}
		if moved {
			return 0, nil
		}
	} else if set.Spec.UpdateStrategy.Type != workloadsv1alpha2.RecreatePodUpdateStrategyType {
		var oldRevision *apps.ControllerRevision
		for _, r := range revisions {
			if utils.EqualToRevisionHash("", instance, r.Name) {
				oldRevision = r
				break
			}
		}

		if rc.inplaceControl.CanUpdateInPlace(oldRevision, updateRevision, coreControl.GetUpdateOptions()) {
			switch state := lifecycle.GetRoleInstanceLifecycleState(instance); state {
			case "", constants.RoleInstanceLifecycleStateNormal:
				var err error
				var updated bool
				var gotInstance *workloadsv1alpha2.RoleInstance
				if set.Spec.Lifecycle != nil && lifecycle.IsRoleInstanceHooked(set.Spec.Lifecycle.InPlaceUpdate, instance) {
					markNotReady := set.Spec.Lifecycle.InPlaceUpdate.MarkNotReady
					if updated, gotInstance, err = rc.lifecycleControl.UpdateRoleInstanceLifecycle(instance, constants.RoleInstanceLifecycleStatePreparingUpdate, markNotReady); err == nil && updated {
						utils.ResourceVersionExpectations.Expect(gotInstance)
						klog.V(3).Infof("InstanceSet %s update instance %s lifecycle to PreparingUpdate",
							utils.GetControllerKey(set), instance.Name)
					}
					return 0, err
				}
			case constants.RoleInstanceLifecycleStateUpdated:
				var err error
				var updated bool
				var gotInstance *workloadsv1alpha2.RoleInstance
				var inPlaceUpdateHandler *workloadsv1alpha2.RoleInstanceSetLifecycleHook
				if set.Spec.Lifecycle != nil {
					inPlaceUpdateHandler = set.Spec.Lifecycle.InPlaceUpdate
				}
				if updated, gotInstance, err = rc.lifecycleControl.UpdateRoleInstanceLifecycleWithHandler(instance, constants.RoleInstanceLifecycleStatePreparingUpdate, inPlaceUpdateHandler); err == nil && updated {
					utils.ResourceVersionExpectations.Expect(gotInstance)
					klog.V(3).Infof("InstanceSet %s update instance %s lifecycle to PreparingUpdate",
						utils.GetControllerKey(set), instance.Name)
				}
				return 0, err
			case constants.RoleInstanceLifecycleStatePreparingUpdate:
				if set.Spec.Lifecycle != nil && lifecycle.IsRoleInstanceHooked(set.Spec.Lifecycle.InPlaceUpdate, instance) {
					return 0, nil
				}
			case constants.RoleInstanceLifecycleStateUpdating:
			default:
				return 0, fmt.Errorf("not allowed to in-place update instance %s in state %s", instance.Name, state)
			}

			opts := coreControl.GetUpdateOptions()
			opts.AdditionalFuncs = append(opts.AdditionalFuncs, lifecycle.SetRoleInstanceLifecycle(constants.RoleInstanceLifecycleStateUpdating))
			// The revision template embeds the user-editable RoleInstanceSpec,
			// so a template-provided spec.updatePolicy would be restored by the
			// spec replacement. The controller-owned snapshot is re-stamped from
			// the set-level strategy, so a template value cannot silently
			// change the rollout behavior. A default strategy still renders nil
			// (upgrading does not rewrite existing objects). The RoleInstance
			// controller consumes the snapshot for both Pod rebuilding and
			// in-place grace periods.
			policy := instancepolicy.RenderUpdatePolicy(&set.Spec.UpdateStrategy)
			opts.PostPatchSpecFuncs = append(opts.PostPatchSpecFuncs, func(updated *workloadsv1alpha2.RoleInstance) error {
				updated.Spec.UpdatePolicy = policy.DeepCopy()
				instancepolicy.SyncUpdatePolicyAnnotation(updated, policy)
				instancepolicy.SyncSetOwnedAnnotations(updated, set)
				instancepolicy.SyncStrategyGraceAnnotation(updated, &set.Spec.UpdateStrategy)
				return portallocator.EnsurePortsForInstance(updated, set)
			})
			res := rc.inplaceControl.Update(instance, oldRevision, updateRevision, opts)
			if res.InPlaceUpdate {
				if res.UpdateErr == nil {
					rc.recorder.Eventf(set, v1.EventTypeNormal, "SuccessfulUpdateInstanceInPlace", "successfully update instance %s in-place(revision %v)", instance.Name, updateRevision.Name)
					utils.ResourceVersionExpectations.Expect(&metav1.ObjectMeta{UID: instance.UID, ResourceVersion: res.NewResourceVersion})
					return res.DelayDuration, nil
				}

				rc.recorder.Eventf(set, v1.EventTypeWarning, "FailedUpdateInstanceInPlace", "failed to update instance %s in-place(revision %v): %v", instance.Name, updateRevision.Name, res.UpdateErr)
				return res.DelayDuration, res.UpdateErr
			}
		}
		klog.Warningf("InstanceSet %s/%s can not update instance %s in-place, so it will back off to ReCreate", set.Namespace, set.Name, instance.Name)
	}

	klog.V(2).Infof("InstanceSet %s/%s start to patch instance %s specified-delete for update %s", set.Namespace, set.Name, instance.Name, updateRevision.Name)

	if patched, err := specifieddelete.PatchRoleInstanceSpecifiedDelete(rc.Client, instance, "true"); err != nil {
		rc.recorder.Eventf(set, v1.EventTypeWarning, "FailedUpdateInstanceReCreate",
			"failed to patch instance specified-delete %s for update(revision %s): %v", instance.Name, updateRevision.Name, err)
		return 0, err
	} else if patched {
		utils.ResourceVersionExpectations.Expect(instance)
	}

	rc.recorder.Eventf(set, v1.EventTypeNormal, "SuccessfulUpdateInstanceReCreate",
		"successfully patch instance %s specified-delete for update(revision %s)", instance.Name, updateRevision.Name)
	return 0, nil
}

// rescueStalePreparingUpdate clears a stale PreparingUpdate state and the
// preUpdateHook NotReady key recorded before a set dropped spec.lifecycle. The
// instance can otherwise count as unavailable forever: only the lifecycle state
// machine clears that state, and a crash between the readiness write and the
// label write can leave only the key behind. A PreparingDelete label stays on
// its own rescue path: the transition would otherwise remove the preDeleteHook
// key instead.
func (rc *realControl) rescueStalePreparingUpdate(set *workloadsv1alpha2.RoleInstanceSet, instance *workloadsv1alpha2.RoleInstance) (bool, error) {
	if set.Spec.Lifecycle != nil {
		return false, nil
	}
	state := lifecycle.GetRoleInstanceLifecycleState(instance)
	// A PreparingDelete label is left to its own rescue path: the Normal
	// transition would remove the preDeleteHook key instead of the stale
	// preUpdateHook key, and would prematurely flip a hook-held deletion.
	if state == constants.RoleInstanceLifecycleStatePreparingDelete {
		return false, nil
	}
	keyPresent := lifecycle.HasPreparingUpdateNotReadyKey(instance)
	if state != constants.RoleInstanceLifecycleStatePreparingUpdate && !keyPresent {
		return false, nil
	}
	// Only report a patch when the server state will actually change. The
	// label transitions for any state other than Normal; the NotReady key is
	// removed only while the RoleInstanceCustomReady gate is still declared —
	// removeNotReadyKey is a silent no-op once the gate was dropped. Reporting
	// a no-op patch would short-circuit every Update reconcile and silently
	// stall the set's rollout.
	labelWillChange := state != constants.RoleInstanceLifecycleStateNormal
	gatePresent := false
	for _, gate := range instance.Spec.ReadinessGates {
		if gate.ConditionType == workloadsv1alpha2.RoleInstanceCustomReady {
			gatePresent = true
			break
		}
	}
	if !labelWillChange && !gatePresent {
		// The stale key no longer gates readiness (the gate was dropped), and
		// the label is already Normal: nothing changes on the server.
		return false, nil
	}
	gotInstance, err := rc.clearStalePreparingUpdate(instance)
	if err != nil {
		return false, err
	}
	if gotInstance != nil {
		utils.ResourceVersionExpectations.Expect(gotInstance)
	}
	// The transition ran even when only the NotReady key was removed with the
	// label already Normal: the instance state changed on the API server.
	return true, nil
}

// clearStalePreparingUpdate drives the normal lifecycle transition for an
// instance whose set dropped spec.lifecycle while it sat in PreparingUpdate.
// Passing markNotReady=true makes the transition remove the preUpdateHook
// NotReady key from RoleInstanceCustomReady; without it the readiness gate
// stays False forever even after the label is normalized.
func (rc *realControl) clearStalePreparingUpdate(instance *workloadsv1alpha2.RoleInstance) (*workloadsv1alpha2.RoleInstance, error) {
	updated, gotInstance, err := rc.lifecycleControl.UpdateRoleInstanceLifecycle(
		instance, constants.RoleInstanceLifecycleStateNormal, true)
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, nil
	}
	return gotInstance, nil
}

// moveInstanceSpecForRecreatePod moves a stateless instance's spec to the
// update revision without deleting the instance. It reports whether the move
// happened; a revision that changes the component shape cannot move in place
// and reports false so the caller falls back to the specified-delete
// replacement. An in-place update failure returns the error so a transient
// failure is retried instead of replacing the instance.
func (rc *realControl) moveInstanceSpecForRecreatePod(
	set *workloadsv1alpha2.RoleInstanceSet,
	coreControl core.Control,
	updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision,
	instance *workloadsv1alpha2.RoleInstance,
) (bool, error) {
	var oldRevision *apps.ControllerRevision
	for _, r := range revisions {
		if utils.EqualToRevisionHash("", instance, r.Name) {
			oldRevision = r
			break
		}
	}

	opts := coreControl.GetUpdateOptions()
	if lifecycle.GetRoleInstanceLifecycleState(instance) == constants.RoleInstanceLifecycleStatePreparingUpdate {
		// refreshInstanceState already recovered the stale state; normalize the
		// label on the moved object as well in case the informer copy still
		// reports the pre-recovery value.
		opts.AdditionalFuncs = append(opts.AdditionalFuncs,
			lifecycle.SetRoleInstanceLifecycle(constants.RoleInstanceLifecycleStateNormal))
	}
	policy := instancepolicy.RenderUpdatePolicy(&set.Spec.UpdateStrategy)
	opts.PostPatchSpecFuncs = append(opts.PostPatchSpecFuncs, func(updated *workloadsv1alpha2.RoleInstance) error {
		updated.Spec.UpdatePolicy = policy.DeepCopy()
		instancepolicy.SyncUpdatePolicyAnnotation(updated, policy)
		instancepolicy.SyncSetOwnedAnnotations(updated, set)
		instancepolicy.SyncStrategyGraceAnnotation(updated, &set.Spec.UpdateStrategy)
		return portallocator.EnsurePortsForInstance(updated, set)
	})
	if !rc.inplaceControl.CanUpdateInPlace(oldRevision, updateRevision, opts) {
		return false, nil
	}
	res := rc.inplaceControl.Update(instance, oldRevision, updateRevision, opts)
	if res.InPlaceUpdate {
		if res.UpdateErr == nil {
			// The spec moved without replacing the object; when the revision
			// changes Pod-affecting fields the stamped policy makes the
			// RoleInstance controller rebuild the member Pods. Use a distinct
			// reason so operators can distinguish the spec move from a
			// non-disruptive in-place update, without claiming a restart for
			// controller-side-only revisions.
			rc.recorder.Eventf(set, v1.EventTypeNormal, "SuccessfulMoveInstanceSpec",
				"successfully move instance %s spec to revision %v; member Pods are rebuilt when the revision changes Pod-affecting fields",
				instance.Name, updateRevision.Name)
			utils.ResourceVersionExpectations.Expect(&metav1.ObjectMeta{UID: instance.UID, ResourceVersion: res.NewResourceVersion})
			return true, nil
		}
		rc.recorder.Eventf(set, v1.EventTypeWarning, "FailedUpdateInstanceInPlace",
			"failed to update instance %s in-place(revision %v): %v", instance.Name, updateRevision.Name, res.UpdateErr)
		return false, res.UpdateErr
	}
	return false, nil
}

// SortUpdateIndexes sorts the given oldRevisionIndexes of Instances to update according to the InstanceSet strategy.
func SortUpdateIndexes(coreControl core.Control, strategy workloadsv1alpha2.RoleInstanceSetUpdateStrategy, instances []*workloadsv1alpha2.RoleInstance, waitUpdateIndexes []int) []int {
	// Sort Instances with default sequence
	sort.Slice(waitUpdateIndexes, coreControl.GetInstancesSortFunc(instances, waitUpdateIndexes))

	// PreparingUpdate first
	sort.SliceStable(waitUpdateIndexes, func(i, j int) bool {
		preparingUpdateI := lifecycle.GetRoleInstanceLifecycleState(instances[waitUpdateIndexes[i]]) == constants.RoleInstanceLifecycleStatePreparingUpdate
		preparingUpdateJ := lifecycle.GetRoleInstanceLifecycleState(instances[waitUpdateIndexes[j]]) == constants.RoleInstanceLifecycleStatePreparingUpdate
		if preparingUpdateI != preparingUpdateJ {
			return preparingUpdateI
		}
		return false
	})
	return waitUpdateIndexes
}

// limitUpdateIndexes limits all instances waiting update by the maxUnavailable policy, and returns the indexes of instances that can finally update
func limitUpdateIndexes(coreControl core.Control, minReadySeconds int32, diffRes expectationDiffs, waitUpdateIndexes []int, instances []*workloadsv1alpha2.RoleInstance, targetRevisionHash string) []int {
	updateDiff := IntAbs(diffRes.updateNum)
	if updateDiff < len(waitUpdateIndexes) {
		waitUpdateIndexes = waitUpdateIndexes[:updateDiff]
	}

	var unavailableCount, targetRevisionUnavailableCount, canUpdateCount int
	for _, p := range instances {
		if !IsInstanceAvailable(coreControl, p, minReadySeconds) {
			unavailableCount++
			if utils.EqualToRevisionHash("", p, targetRevisionHash) {
				targetRevisionUnavailableCount++
			}
		}
	}
	for _, i := range waitUpdateIndexes {
		// Make sure unavailable instances in target revision should not be more than maxUnavailable.
		if targetRevisionUnavailableCount+canUpdateCount >= diffRes.updateMaxUnavailable {
			break
		}

		// Make sure unavailable instances in all revisions should not be more than maxUnavailable.
		// Note that update an old instance that already be unavailable will not increase the unavailable number.
		if IsInstanceAvailable(coreControl, instances[i], minReadySeconds) {
			if unavailableCount >= diffRes.updateMaxUnavailable {
				break
			}
			unavailableCount++
		}
		canUpdateCount++
	}

	if canUpdateCount < len(waitUpdateIndexes) {
		waitUpdateIndexes = waitUpdateIndexes[:canUpdateCount]
	}
	return waitUpdateIndexes
}
