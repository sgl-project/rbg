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
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/lifecycle"
)

const lifecycleHookRequeue = 30 * time.Second

type lifecycleOperationResult struct {
	blocked   bool
	operation bool
}

func (r *reconciler) lifecycleEnabled(instance *workloadsv1alpha2.RoleInstance) bool {
	if instance == nil || !workloadsv1alpha2.HasRoleInstanceLifecycleHooks(instance.Spec.Lifecycle) {
		return false
	}
	// The controller must fail safely when admission is bypassed: validate
	// the effective snapshot before executing any part of the protocol.
	if err := workloadsv1alpha2.ValidateRoleInstanceLifecycle(
		"spec.lifecycle", instance.Spec.Lifecycle, nil); err != nil {
		return false
	}
	return true
}

// staleHookStates lists states whose owning hook is no longer configured but
// whose state label would still block other operations.
func staleHookStates(instance *workloadsv1alpha2.RoleInstance) []constants.RoleInstanceLifecycleHookStateType {
	if instance == nil || instance.Spec.Lifecycle == nil {
		return nil
	}
	state := lifecycle.HookState(instance)
	switch state {
	case constants.RoleInstanceHookStatePreUpdate, constants.RoleInstanceHookStateUpdating:
		if instance.Spec.Lifecycle.PreUpdate == nil {
			return []constants.RoleInstanceLifecycleHookStateType{state}
		}
	case constants.RoleInstanceHookStatePreRecover, constants.RoleInstanceHookStateRecovering:
		if instance.Spec.Lifecycle.PreRecover == nil {
			return []constants.RoleInstanceLifecycleHookStateType{state}
		}
	case constants.RoleInstanceHookStatePostReady:
		if instance.Spec.Lifecycle.PostReady == nil {
			return []constants.RoleInstanceLifecycleHookStateType{state}
		}
	case constants.RoleInstanceHookStatePreDelete, constants.RoleInstanceHookStateTerminating:
		if instance.Spec.Lifecycle.PreDelete == nil {
			return []constants.RoleInstanceLifecycleHookStateType{state}
		}
	}
	return nil
}

func (r *reconciler) reconcileLifecycleDeletion(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
) (bool, error) {
	if !r.lifecycleEnabled(instance) || instance.Spec.Lifecycle.PreDelete == nil {
		// The preDelete hook will not run here: it is unconfigured, no hooks
		// remain, or the feature gate is disabled. The reserved finalizer must
		// not outlive the hook that installed it, or deletion hangs forever.
		if removed, err := r.hookControl.RemovePreDeleteFinalizer(ctx, instance); err != nil {
			return false, err
		} else if removed {
			return false, nil
		}
		return false, nil
	}

	if !containsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) {
		// Kubernetes forbids adding a finalizer after deletion has begun. This is
		// the documented Alpha enablement window; the deletion continues without
		// exposing the hook.
		r.recorder.Eventf(instance, v1.EventTypeWarning, "PreDeleteFinalizerMissing",
			"RoleInstance has preDelete configuration but deletion began before the reserved finalizer was added")
		return false, nil
	}

	state := lifecycle.HookState(instance)
	// Terminating is durable authorization: preDelete has already been
	// acknowledged, so a retry after a partial cleanup failure must resume
	// deletion instead of replaying the hook and asking for a second
	// acknowledgement.
	if state != constants.RoleInstanceHookStatePreDelete &&
		state != constants.RoleInstanceHookStateTerminating {
		pods, _, err := r.getOwnedPods(ctx, instance)
		if err != nil {
			return true, err
		}
		if err := r.hookControl.EnterHook(
			ctx, instance, constants.RoleInstanceHookStatePreDelete, instance.Spec.Lifecycle.PreDelete, pods); err != nil {
			return true, err
		}
		r.recorder.Eventf(instance, v1.EventTypeNormal, "LifecycleHookEntered",
			"preDelete lifecycle hook entered; waiting for signal labels to be removed")
		r.setTerminatingPhase(ctx, instance)
		return true, nil
	}

	if state == constants.RoleInstanceHookStatePreDelete &&
		!lifecycle.HookReleased(instance, instance.Spec.Lifecycle.PreDelete) {
		pods, _, err := r.getOwnedPods(ctx, instance)
		if err != nil {
			return true, err
		}
		if err := r.hookControl.SyncRuntimeLabels(ctx, instance, instance.Spec.Lifecycle, pods); err != nil {
			return true, err
		}
		r.setTerminatingPhase(ctx, instance)
		return true, nil
	}

	pods, inactivePods, err := r.getOwnedPods(ctx, instance)
	if err != nil {
		return true, err
	}
	if err := r.hookControl.SetHookState(ctx, instance, constants.RoleInstanceHookStateTerminating, pods); err != nil {
		return true, err
	}
	r.setTerminatingPhase(ctx, instance)
	for _, pod := range append(pods, inactivePods...) {
		if pod == nil {
			continue
		}
		// A cached Pod can be stale: deleting by name alone would remove a
		// same-name replacement, so pin the observed UID.
		deleteOptions := &client.DeleteOptions{}
		if pod.UID != "" {
			deleteOptions.Preconditions = &metav1.Preconditions{UID: &pod.UID}
		}
		if err := r.Delete(ctx, pod, deleteOptions); err != nil && !apierrors.IsNotFound(err) {
			return true, err
		}
	}
	if _, err := r.hookControl.RemovePreDeleteFinalizer(ctx, instance); err != nil {
		return true, err
	}
	return false, nil
}

func (r *reconciler) setTerminatingPhase(ctx context.Context, instance *workloadsv1alpha2.RoleInstance) {
	base := instance.DeepCopy()
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseTerminating
	if err := r.Status().Patch(ctx, instance, client.MergeFrom(base)); err != nil {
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
	if !r.lifecycleEnabled(instance) {
		if err := r.cleanupStaleLifecycle(ctx, instance, pods); err != nil {
			return lifecycleOperationResult{}, err
		}
		return lifecycleOperationResult{}, nil
	}
	// Clear states whose owning hook was removed while other hooks remain.
	if len(staleHookStates(instance)) > 0 {
		if err := r.hookControl.SetHookState(ctx, instance, "", pods); err != nil {
			return lifecycleOperationResult{}, err
		}
	}
	lifecycleConfig := instance.Spec.Lifecycle
	if err := r.hookControl.SyncRuntimeLabels(ctx, instance, lifecycleConfig, pods); err != nil {
		return lifecycleOperationResult{}, err
	}
	// Acknowledge postReady cleanup only once the phase write succeeded.
	// Until then its state proves that the transition was already published.
	if instance.Status.Phase == workloadsv1alpha2.RoleInstancePhaseRunning {
		if err := r.hookControl.CleanupPostReady(ctx, instance, lifecycleConfig, pods); err != nil {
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

	// Initial target changes and missing members converge as part of Create.
	if facts.newInstance || instance.Status.Phase == workloadsv1alpha2.RoleInstancePhaseCreating {
		return lifecycleOperationResult{operation: true}, nil
	}

	state := lifecycle.HookState(instance)
	// RIS publishes the target under its rollout budget. Only RI may start
	// the Pod work. A policy-only change or a revert to the serving revision
	// needs no drain, even when the generation has advanced. During rollback
	// the status calculator may temporarily leave newStatus.CurrentRevision empty.
	update := facts.updateActive && newStatus.UpdateRevision != newStatus.CurrentRevision &&
		newStatus.UpdateRevision != instance.Status.CurrentRevision
	if state == constants.RoleInstanceHookStatePreUpdate && !update {
		if err := r.hookControl.SetHookState(ctx, instance, "", pods); err != nil {
			return lifecycleOperationResult{}, err
		}
	} else if state == constants.RoleInstanceHookStateUpdating ||
		(instance.Status.Phase == workloadsv1alpha2.RoleInstancePhaseUpdating && state == "" &&
			lastConfirmedPhaseGeneration(instance) < instance.Status.ObservedGeneration) {
		// Acknowledgement survives retries. Subsequent targets and missing
		// members belong to this update until it reaches workload readiness.
		return lifecycleOperationResult{operation: true}, nil
	}

	if update {
		return r.preparePodOperation(ctx, instance, pods, lifecycleConfig.PreUpdate,
			constants.RoleInstanceHookStatePreUpdate, constants.RoleInstanceHookStateUpdating)
	}
	if facts.needsRecovery() {
		return r.preparePodOperation(ctx, instance, pods, lifecycleConfig.PreRecover,
			constants.RoleInstanceHookStatePreRecover, constants.RoleInstanceHookStateRecovering)
	}
	return lifecycleOperationResult{operation: instance.Status.Phase == workloadsv1alpha2.RoleInstancePhaseRecovering}, nil
}

// preparePodOperation runs before both Scale (including Pod replacement) and
// Update. Persist the grant before either path can mutate the workload.
func (r *reconciler) preparePodOperation(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	pods []*v1.Pod,
	hook *workloadsv1alpha2.RoleInstanceLifecycleHook,
	pending, granted constants.RoleInstanceLifecycleHookStateType,
) (lifecycleOperationResult, error) {
	result := lifecycleOperationResult{operation: true}
	state := lifecycle.HookState(instance)
	switch {
	case state == granted:
		return result, nil
	case hook == nil:
		// An operation without a hook can still interrupt preRecover or
		// background postReady. Retire the superseded signals immediately.
		return result, r.hookControl.SetHookState(ctx, instance, "", pods)
	case state != pending:
		if err := r.hookControl.EnterHook(ctx, instance, pending, hook, pods); err != nil {
			return lifecycleOperationResult{}, err
		}
		r.recorder.Eventf(instance, v1.EventTypeNormal, "LifecycleHookEntered",
			"Entered %s lifecycle hook, waiting for signal labels to be removed", pending)
		result.blocked = true
	case !lifecycle.HookReleased(instance, hook):
		result.blocked = true
	default:
		return result, r.hookControl.SetHookState(ctx, instance, granted, pods)
	}
	return result, nil
}

// cleanupStaleLifecycle removes protocol state that the current
// configuration no longer owns: every runtime signal label, the hook-state
// label, and the reserved preDelete finalizer. Every operation here is a
// no-op when no protocol state is present, so instances that never used the
// feature stay untouched.
func (r *reconciler) cleanupStaleLifecycle(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	pods []*v1.Pod,
) error {
	if instance == nil {
		return nil
	}
	if lifecycle.HookState(instance) != "" {
		if err := r.hookControl.SetHookState(ctx, instance, "", pods); err != nil {
			return err
		}
	}
	if err := r.hookControl.SyncRuntimeLabels(ctx, instance, instance.Spec.Lifecycle, pods); err != nil {
		return err
	}
	_, err := r.hookControl.RemovePreDeleteFinalizer(ctx, instance)
	return err
}

func (r *reconciler) finishLifecycleOperation(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
	newStatus *workloadsv1alpha2.RoleInstanceStatus,
	facts roleInstancePhaseFacts,
	operation bool,
	pods []*v1.Pod,
) error {
	if !r.lifecycleEnabled(instance) || !phaseCompletionSatisfied(facts, newStatus) {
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
		if !operation {
			return nil
		}
		return r.hookControl.EnterHook(
			ctx, instance, constants.RoleInstanceHookStatePostReady, instance.Spec.Lifecycle.PostReady, pods)
	}

	if state == constants.RoleInstanceHookStateUpdating ||
		state == constants.RoleInstanceHookStateRecovering ||
		state == constants.RoleInstanceHookStatePostReady {
		return r.hookControl.SetHookState(ctx, instance, "", pods)
	}
	return nil
}

func containsFinalizer(instance *workloadsv1alpha2.RoleInstance, finalizer string) bool {
	return instance != nil && controllerutil.ContainsFinalizer(instance, finalizer)
}
