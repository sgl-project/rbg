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

package roleinstance

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/lifecycle"
	synccontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/sync"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

const lifecycleHookRequeue = 30 * time.Second

type lifecycleOperationResult struct {
	blocked   bool
	operation bool
}

// Validate before dispatching ordinary or deleting instances. Only a valid
// snapshot can authorize cleanup of a removed hook and its signals.
func (r *reconciler) validateLifecycle(instance *workloadsv1alpha2.RoleInstance) error {
	if err := r.validateHookState(instance); err != nil {
		return err
	}
	if err := workloadsv1alpha2.ValidateRoleInstanceLifecycle(
		"spec.lifecycle", instance.Spec.Lifecycle, nil); err != nil {
		r.lifecycleWarnings.Observe(r.recorder, instance, "InvalidLifecycle", err.Error())
		return err
	}
	r.lifecycleWarnings.Observe(r.recorder, instance, "InvalidLifecycle", "")
	return nil
}

// An unknown state cannot establish authorization. Preserve it for diagnosis
// even on the deletion path until an operator corrects the object.
func (r *reconciler) validateHookState(instance *workloadsv1alpha2.RoleInstance) error {
	state := lifecycle.HookState(instance)
	valid := true
	switch state {
	case "":
		_, present := instance.Labels[constants.RoleInstanceLifecycleHookStateKey]
		valid = !present
	case constants.RoleInstanceHookStatePreUpdate, constants.RoleInstanceHookStateUpdating,
		constants.RoleInstanceHookStatePreRecover, constants.RoleInstanceHookStateRecovering,
		constants.RoleInstanceHookStatePreDelete, constants.RoleInstanceHookStateTerminating,
		constants.RoleInstanceHookStatePostReady:
	default:
		valid = false
	}
	if valid {
		r.lifecycleWarnings.Observe(r.recorder, instance, "InvalidLifecycleState", "")
		return nil
	}
	err := fmt.Errorf("invalid RoleInstance hook-state %q", state)
	r.lifecycleWarnings.Observe(r.recorder, instance, "InvalidLifecycleState", err.Error())
	return err
}

func (r *reconciler) reconcileLifecycleDeletion(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
) (bool, error) {
	if cfg := instance.Spec.Lifecycle.Effective(); cfg == nil || cfg.PreDelete == nil {
		// Removing the hook while deletion is held must retire its signals
		// even if another finalizer keeps this instance around.
		var members []*v1.Pod
		if lifecycle.HookState(instance) != "" || instance.Annotations[constants.RoleInstanceLifecycleHookSignalLabelKeys] != "" ||
			containsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) ||
			containsFinalizer(instance, constants.GroupRestartBudgetCleanupFinalizer) {
			pods, inactive, err := r.getOwnedPods(ctx, instance)
			if err != nil {
				return true, err
			}
			members = append(pods, inactive...)
		}
		retryMirrors, err := r.cleanupStaleLifecycle(ctx, instance, members)
		if err != nil {
			return true, err
		}
		return retryMirrors, r.syncControl.CleanupRestartBudget(ctx, instance, members...)
	}

	if !containsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) {
		// Kubernetes forbids adding a finalizer after deletion has begun. This is
		// the documented Alpha enablement window; the deletion continues without
		// exposing the hook.
		if lifecycle.HookState(instance) != constants.RoleInstanceHookStateTerminating {
			r.lifecycleWarnings.Observe(r.recorder, instance, "PreDeleteFinalizerMissing",
				"RoleInstance has preDelete configuration but deletion began before the reserved finalizer was added")
		}
		// The label-based restart-budget discovery misses members that lost their
		// identity label. Pass the owner-indexed members so a held Pod cannot
		// outlive the RoleInstance's last budget finalizer.
		var members []*v1.Pod
		if synccontrol.HasRestartBudgetLifecycle(instance) {
			pods, inactive, err := r.getOwnedPods(ctx, instance)
			if err != nil {
				return true, err
			}
			members = append(pods, inactive...)
		}
		return false, r.syncControl.CleanupRestartBudget(ctx, instance, members...)
	}

	// Inactive Pods may still be held by a finalizer and carry old signals.
	active, inactive, err := r.getOwnedPods(ctx, instance)
	if err != nil {
		return true, err
	}
	pods := append(active, inactive...)
	state := lifecycle.HookState(instance)
	// Terminating is durable authorization: preDelete has already been
	// acknowledged, so a retry after a partial cleanup failure must resume
	// deletion instead of replaying the hook and asking for a second
	// acknowledgement.
	if state != constants.RoleInstanceHookStatePreDelete &&
		state != constants.RoleInstanceHookStateTerminating {
		if err := r.hookControl.PublishHook(ctx, instance, constants.RoleInstanceHookStatePreDelete, instance.Spec.Lifecycle.PreDelete); err != nil {
			return true, err
		}
		r.recorder.Eventf(instance, v1.EventTypeNormal, "LifecycleHookEntered",
			"preDelete lifecycle hook entered; waiting for signal labels to be removed")
	}
	// Executors inspect both RI phase and signal. Publish both before a
	// denied Pod mirror can interrupt this pass or a subsequent retry.
	if state != constants.RoleInstanceHookStateTerminating && !lifecycle.HookReleased(instance, instance.Spec.Lifecycle.PreDelete) {
		r.setTerminatingPhase(ctx, instance)
		return true, r.hookControl.SyncRuntimeLabels(ctx, instance, instance.Spec.Lifecycle, pods)
	}

	if state != constants.RoleInstanceHookStateTerminating {
		if err := r.hookControl.SetHookState(ctx, instance, constants.RoleInstanceHookStateTerminating); err != nil {
			return true, err
		}
	}
	r.setTerminatingPhase(ctx, instance)
	r.clearDeletingPodSignals(ctx, instance, pods)
	// Authorization is durable. A failed DELETE must not strand peers
	// waiting for their restart-budget finalizers to be removed.
	blocked, deleteErr := r.deleteLifecycleMembers(ctx, instance, pods)
	budgetErr := r.syncControl.CleanupRestartBudget(ctx, instance, pods...)
	return blocked, errors.Join(deleteErr, budgetErr)
}

// Once the RI signal is retired, a denied Pod mirror cannot veto deletion.
// The signal record remains available for retries while the RI exists.
func (r *reconciler) clearDeletingPodSignals(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) bool {
	if err := r.hookControl.SyncRuntimeLabels(ctx, instance, instance.Spec.Lifecycle, pods); err != nil {
		klog.FromContext(ctx).Error(err, "Failed to clear terminating Pod signals", "instance", klog.KObj(instance))
		return true
	}
	return false
}

func (r *reconciler) deleteLifecycleMembers(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) (bool, error) {
	var failures []error
	for _, pod := range pods {
		if pod == nil || pod.DeletionTimestamp != nil {
			continue
		}
		// A cached Pod can be stale: deleting by name alone would remove a
		// same-name replacement, so pin the observed UID.
		deleteOptions := &client.DeleteOptions{}
		if pod.UID != "" {
			deleteOptions.Preconditions = &metav1.Preconditions{UID: &pod.UID}
		}
		if err := r.Delete(ctx, pod, deleteOptions); err != nil && !apierrors.IsNotFound(err) {
			failures = append(failures, err)
		}
	}
	if err := errors.Join(failures...); err != nil {
		return true, err
	}
	// A successful DELETE can leave a terminating Pod behind. Check the
	// apiserver before releasing the RI, including when its cache is empty.
	members := &v1.PodList{}
	if err := r.apiReader.List(ctx, members, client.InNamespace(instance.Namespace),
		client.MatchingLabels(instanceutil.GetSelectorMatchLabels(instance.Name))); err != nil {
		return true, err
	}
	for i := range members.Items {
		if metav1.IsControlledBy(&members.Items[i], instance) {
			return true, nil
		}
	}
	// A member can lose its identity label after the cache read, including
	// while DELETE is in flight. Once the selector finds no members, verify
	// every known name before releasing the owner.
	for _, pod := range pods {
		if pod == nil {
			continue
		}
		var live v1.Pod
		if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(pod), &live); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return true, err
		}
		if metav1.IsControlledBy(&live, instance) {
			return true, nil
		}
	}
	// No members remain, so retire any outstanding mirror record.
	if err := r.hookControl.SyncRuntimeLabels(ctx, instance, instance.Spec.Lifecycle, nil); err != nil {
		return true, err
	}
	if _, err := r.hookControl.RemovePreDeleteFinalizer(ctx, instance); err != nil {
		return true, err
	}
	return false, nil
}

func (r *reconciler) setTerminatingPhase(ctx context.Context, instance *workloadsv1alpha2.RoleInstance) {
	if instance.Status.Phase == workloadsv1alpha2.RoleInstancePhaseTerminating {
		return
	}
	base := instance.DeepCopy()
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseTerminating
	// A stale deletion retry must not adopt a same-name replacement from
	// the patch response and release its finalizer under the old grant.
	if err := r.Status().Patch(ctx, instance, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		// A failed status write must not bypass the deletion barrier. The hook
		// label remains authoritative, and the next reconcile retries the write.
		*instance = *base
	}
}

func (r *reconciler) prepareLifecycleOperation(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	newStatus *workloadsv1alpha2.RoleInstanceStatus,
	facts roleInstancePhaseFacts,
	pods []*v1.Pod,
) (lifecycleOperationResult, error) {
	lifecycleConfig := instance.Spec.Lifecycle.Effective()
	if lifecycleConfig == nil {
		if _, err := r.cleanupStaleLifecycle(ctx, instance, pods); err != nil {
			return lifecycleOperationResult{}, err
		}
		return lifecycleOperationResult{}, nil
	}
	// Retire removed barriers, but keep an operation that has already
	// started until the workload converges.
	state := lifecycle.HookState(instance)
	if (state == constants.RoleInstanceHookStatePreUpdate && lifecycleConfig.PreUpdate == nil) ||
		(state == constants.RoleInstanceHookStatePreRecover && lifecycleConfig.PreRecover == nil) ||
		(state == constants.RoleInstanceHookStatePostReady && lifecycleConfig.PostReady == nil) {
		if err := r.hookControl.SetHookState(ctx, instance, ""); err != nil {
			return lifecycleOperationResult{}, err
		}
	}
	if lifecycleConfig.PreDelete == nil {
		if _, err := r.hookControl.RemovePreDeleteFinalizer(ctx, instance); err != nil {
			return lifecycleOperationResult{}, err
		}
	} else {
		if _, err := r.hookControl.EnsurePreDeleteFinalizer(ctx, instance); err != nil {
			return lifecycleOperationResult{}, err
		}
	}

	// A previously published operation (including postReady) proves that
	// creation completed even when the subsequent status write was lost.
	if state == "" && (facts.newInstance || instance.Status.Phase == workloadsv1alpha2.RoleInstancePhaseCreating) {
		return lifecycleOperationResult{operation: true}, nil
	}

	state = lifecycle.HookState(instance)
	// RIS publishes the target under its rollout budget. Only RI may start
	// the Pod work. A policy-only change or a revert to the serving revision
	// needs no drain, even when the generation has advanced. During rollback
	// the status calculator may temporarily leave newStatus.CurrentRevision empty.
	update := facts.updateActive && newStatus.UpdateRevision != newStatus.CurrentRevision &&
		newStatus.UpdateRevision != instance.Status.CurrentRevision
	if state == constants.RoleInstanceHookStatePreUpdate && !update {
		if err := r.hookControl.SetHookState(ctx, instance, ""); err != nil {
			return lifecycleOperationResult{}, err
		}
	} else if state == constants.RoleInstanceHookStateUpdating {
		// Acknowledgement survives retries. Subsequent targets and missing
		// members belong to this update until it reaches workload readiness.
		return lifecycleOperationResult{operation: true}, nil
	} else if state == "" && !update && lateUnconfirmedUpdate(instance, newStatus) {
		// The update started before hooks were configured, so there is no
		// hook-state label for it. A missing member is still part of that
		// update and must not start a new preRecover barrier.
		return lifecycleOperationResult{operation: true}, nil
	}

	if update {
		return r.preparePodOperation(ctx, instance, lifecycleConfig.PreUpdate,
			constants.RoleInstanceHookStatePreUpdate, constants.RoleInstanceHookStateUpdating)
	}
	if facts.needsRecovery() {
		return r.preparePodOperation(ctx, instance, lifecycleConfig.PreRecover,
			constants.RoleInstanceHookStatePreRecover, constants.RoleInstanceHookStateRecovering)
	}
	if state == constants.RoleInstanceHookStatePreRecover {
		// The trigger disappeared before release. A later independent
		// failure must receive a new barrier.
		return lifecycleOperationResult{}, r.hookControl.SetHookState(ctx, instance, "")
	}
	return lifecycleOperationResult{operation: instance.Status.Phase == workloadsv1alpha2.RoleInstancePhaseRecovering}, nil
}

// preparePodOperation runs before both Scale (including Pod replacement) and
// Update. Persist the grant before either path can mutate the workload.
func (r *reconciler) preparePodOperation(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	hook *workloadsv1alpha2.RoleInstanceLifecycleHook,
	pending, granted constants.RoleInstanceLifecycleHookStateType,
) (lifecycleOperationResult, error) {
	result := lifecycleOperationResult{operation: true}
	state := lifecycle.HookState(instance)
	switch {
	case state == granted:
		return result, nil
	case hook == nil:
		// Record the actual operation before mutating Pods even without a
		// barrier. A phase write can fail after the Pod has been recreated.
		return result, r.hookControl.SetHookState(ctx, instance, granted)
	case state != pending:
		if err := r.hookControl.PublishHook(ctx, instance, pending, hook); err != nil {
			return lifecycleOperationResult{}, err
		}
		r.recorder.Eventf(instance, v1.EventTypeNormal, "LifecycleHookEntered",
			"Entered %s lifecycle hook, waiting for signal labels to be removed", pending)
		result.blocked = true
	case !lifecycle.HookReleased(instance, hook):
		result.blocked = true
	default:
		return result, r.hookControl.SetHookState(ctx, instance, granted)
	}
	return result, nil
}

// cleanupStaleLifecycle removes protocol state that the current
// configuration no longer owns: every runtime signal label, the hook-state
// label, and the reserved preDelete finalizer. Every operation here is a
// no-op when no protocol state is present, so instances that never used the
// feature stay untouched.
// The boolean requests another attempt at Pod cleanup without holding deletion.
func (r *reconciler) cleanupStaleLifecycle(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	pods []*v1.Pod,
) (bool, error) {
	if instance == nil {
		return false, nil
	}
	if lifecycle.HookState(instance) != "" {
		if err := r.hookControl.SetHookState(ctx, instance, ""); err != nil {
			return false, err
		}
	}
	retryMirrors := instance.DeletionTimestamp != nil && r.clearDeletingPodSignals(ctx, instance, pods)
	_, err := r.hookControl.RemovePreDeleteFinalizer(ctx, instance)
	return retryMirrors, err
}

func setOperationPhase(instance *workloadsv1alpha2.RoleInstance, status *workloadsv1alpha2.RoleInstanceStatus, facts roleInstancePhaseFacts) {
	// A hook transition can persist before the corresponding status write.
	// Prefer that operation over a stale phase or generation latch.
	state := lifecycle.HookState(instance)
	switch state {
	case constants.RoleInstanceHookStatePreUpdate, constants.RoleInstanceHookStateUpdating:
		status.Phase = workloadsv1alpha2.RoleInstancePhaseUpdating
	case constants.RoleInstanceHookStatePreRecover, constants.RoleInstanceHookStateRecovering:
		status.Phase = workloadsv1alpha2.RoleInstancePhaseRecovering
		// A canceled update can leave a missing Pod. Retain the serving
		// revision during recovery so the next pass cannot re-arm preUpdate.
		if instance.Status.CurrentRevision == status.UpdateRevision && facts.needsRecovery() {
			status.CurrentRevision = instance.Status.CurrentRevision
		}
	case constants.RoleInstanceHookStatePostReady:
		status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
	default:
		// Even a real target change before the first observation is part
		// of initial creation. Keep rollback safety checks enabled for it.
		if facts.newInstance && facts.updateActive && workloadsv1alpha2.HasRoleInstanceLifecycleHooks(instance.Spec.Lifecycle) {
			status.Phase = workloadsv1alpha2.RoleInstancePhaseCreating
			return
		}
		status.Phase = nextRoleInstancePhase(instance.Status.Phase, facts)
		return
	}
	if (state == constants.RoleInstanceHookStateUpdating || state == constants.RoleInstanceHookStateRecovering) &&
		phaseCompletionSatisfied(facts, status) {
		status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
	}
}

// lateUnconfirmedUpdate reports an update that started before lifecycle hooks
// were configured and never latched phase completion: a lifecycle-only
// snapshot was applied over the unfinished workload generation, the persisted
// phase is still Updating, and the current and target revisions agree.
// There is no Updating hook-state label for it, so missing-member handling and
// postReady publication must recognize it from this generation and target
// evidence instead.
func lateUnconfirmedUpdate(instance *workloadsv1alpha2.RoleInstance, status *workloadsv1alpha2.RoleInstanceStatus) bool {
	workloadGeneration := instanceutil.WorkloadGeneration(instance)
	return instance.Status.Phase == workloadsv1alpha2.RoleInstancePhaseUpdating &&
		workloadGeneration < instance.Generation &&
		lastConfirmedPhaseGeneration(instance) < workloadGeneration &&
		instance.Status.CurrentRevision == status.UpdateRevision &&
		instance.Status.UpdateRevision == status.UpdateRevision
}

func (r *reconciler) finishLifecycleOperation(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	newStatus *workloadsv1alpha2.RoleInstanceStatus,
	facts roleInstancePhaseFacts,
	operation bool,
) error {
	if instance.Spec.Lifecycle.Effective() == nil || !phaseCompletionSatisfied(facts, newStatus) {
		return nil
	}
	state := lifecycle.HookState(instance)
	if instance.Spec.Lifecycle.PostReady != nil {
		switch state {
		case constants.RoleInstanceHookStatePreUpdate, constants.RoleInstanceHookStatePreRecover,
			constants.RoleInstanceHookStatePreDelete, constants.RoleInstanceHookStateTerminating,
			constants.RoleInstanceHookStatePostReady:
			// Never overwrite a pending barrier or replay a published postReady.
			return nil
		case constants.RoleInstanceHookStateUpdating, constants.RoleInstanceHookStateRecovering:
			operation = true
		}
		// Hooks can be enabled after the new Pods have adopted the target
		// revision but before they become ready. Require a lifecycle snapshot
		// over unfinished work. A canceled update can leave Updating in status
		// for one more pass even after the serving generation was confirmed.
		if !operation && !lateUnconfirmedUpdate(instance, newStatus) {
			return nil
		}
		if err := r.hookControl.PublishHook(
			ctx, instance, constants.RoleInstanceHookStatePostReady, instance.Spec.Lifecycle.PostReady); err != nil {
			return err
		}
		newStatus.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
		return nil
	}

	if state == constants.RoleInstanceHookStateUpdating ||
		state == constants.RoleInstanceHookStateRecovering ||
		state == constants.RoleInstanceHookStatePostReady {
		return r.hookControl.SetHookState(ctx, instance, "")
	}
	return nil
}

func containsFinalizer(instance *workloadsv1alpha2.RoleInstance, finalizer string) bool {
	return instance != nil && controllerutil.ContainsFinalizer(instance, finalizer)
}
