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
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	inplaceinstance "sigs.k8s.io/rbgs/pkg/inplace/instance"
	"sigs.k8s.io/rbgs/pkg/inplace/instance/inplaceupdate"
	risutils "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
	"sigs.k8s.io/rbgs/pkg/utils"
)

// Metadata-only workload updates may emit no event to clear the pre-application rollout barrier.
func (r *RoleBasedGroupReconciler) finalizeRolloutStatus(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, expectedHashes map[string]string,
) error {
	request := rbg.Annotations[constants.RolloutRequestAnnotationKey]
	if (request == "" || request == rbg.Status.ObservedRolloutRequest) &&
		!apimeta.IsStatusConditionTrue(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress)) {
		return nil
	}
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		complete, err := r.roleWorkloadRolloutComplete(ctx, rbg, role, expectedHashes[role.Name])
		if err != nil || !complete {
			return err
		}
	}
	apimeta.SetStatusCondition(&rbg.Status.Conditions, metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress),
		Status:             metav1.ConditionFalse,
		ObservedGeneration: rbg.Generation,
		Reason:             "AllRolesUpdated",
		Message:            "All target role workloads are updated and ready",
	})
	if request != "" {
		rbg.Status.ObservedRolloutRequest = request
	}
	return r.applyGroupStatus(ctx, rbg, false)
}

// liveRoleInstanceSet is the RoleInstanceSet of one role, read once before any write of a
// reconcile. The rollout completion check and coordinated pacing both start from it, so they
// judge the same child: each applies its own filter and neither reads the child again.
type liveRoleInstanceSet struct {
	// current is nil when the role has no RoleInstanceSet.
	current *workloadsv1alpha2.RoleInstanceSet
	// err is set when the child or its instances could not be read. Nothing is known about
	// the child then.
	err error
}

// readLiveRoleInstanceSet reads a role's RoleInstanceSet uncached and unfiltered: cached
// capacity counts may describe the previous revision even after the RBG has observed a new
// generation.
//
// v0.10.0 reconciles only RoleInstanceSet; preCheck rejects every other workload
// kind before the status path runs. The kind guard below stays as a fail-safe for
// a hypothetical caller that skips preCheck, rather than silently reporting an
// unknown workload as complete.
func (r *RoleBasedGroupReconciler) readLiveRoleInstanceSet(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
) liveRoleInstanceSet {
	if role.GetWorkloadSpec().Kind != "RoleInstanceSet" {
		return liveRoleInstanceSet{err: fmt.Errorf("unsupported rollout workload kind %q", role.GetWorkloadSpec().Kind)}
	}
	ris := &workloadsv1alpha2.RoleInstanceSet{}
	key := client.ObjectKey{Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(role)}
	if err := r.apiReader.Get(ctx, key, ris); err != nil {
		if apierrors.IsNotFound(err) {
			return liveRoleInstanceSet{}
		}
		return liveRoleInstanceSet{err: err}
	}
	return liveRoleInstanceSet{current: ris}
}

// rolloutTarget returns the observed RoleInstanceSet when it is the one the rollout
// completion check may judge: owned by this group, not being deleted, and carrying the
// expected role revision. Pacing reads the same observation without this filter, because it
// has to look at exactly the children this one discards.
func (o liveRoleInstanceSet) rolloutTarget(
	rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec, expectedHash string,
) *workloadsv1alpha2.RoleInstanceSet {
	ris := o.current
	if ris == nil || !metav1.IsControlledBy(ris, rbg) || !ris.GetDeletionTimestamp().IsZero() ||
		expectedHash == "" || ris.GetLabels()[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)] != expectedHash {
		return nil
	}
	return ris
}

func rolloutConfirmed(rbg *workloadsv1alpha2.RoleBasedGroup) bool {
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))
	return condition != nil && condition.Status == metav1.ConditionFalse && condition.ObservedGeneration >= rbg.Generation
}

// targetRoleInstanceSet uses uncached reads: cached capacity counts may describe the
// previous revision even after the RBG has observed a new generation.
//
// v0.10.0 reconciles only RoleInstanceSet; preCheck rejects every other workload
// kind before the status path runs. The kind guard below stays as a fail-safe for
// a hypothetical caller that skips preCheck, rather than silently reporting an
// unknown workload as complete.
func (r *RoleBasedGroupReconciler) targetRoleInstanceSet(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec, expectedHash string,
) (*workloadsv1alpha2.RoleInstanceSet, error) {
	if role.GetWorkloadSpec().Kind != "RoleInstanceSet" {
		return nil, fmt.Errorf("unsupported rollout workload kind %q", role.GetWorkloadSpec().Kind)
	}
	ris := &workloadsv1alpha2.RoleInstanceSet{}
	key := client.ObjectKey{Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(role)}
	if err := r.apiReader.Get(ctx, key, ris); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(ris, rbg) || !ris.GetDeletionTimestamp().IsZero() ||
		expectedHash == "" || ris.GetLabels()[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)] != expectedHash {
		return nil, nil
	}
	return ris, nil
}

func (r *RoleBasedGroupReconciler) roleWorkloadRolloutComplete(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec, expectedHash string,
) (bool, error) {
	ris, err := r.targetRoleInstanceSet(ctx, rbg, role, expectedHash)
	if err != nil {
		// A failed read is a deferral, not an operation failure: name the role it belongs to.
		return false, &roleObservationError{role: role.Name, err: err}
	}
	return r.roleInstanceSetRolloutComplete(ctx, ris, role.Replicas)
}

func (r *RoleBasedGroupReconciler) roleInstanceSetRolloutComplete(
	ctx context.Context, ris *workloadsv1alpha2.RoleInstanceSet, replicas *int32,
) (bool, error) {
	if ris == nil || replicas == nil {
		return false, nil
	}
	desired := *replicas
	status := ris.Status
	if ptr.Deref(ris.Spec.Replicas, -1) != desired || status.ObservedGeneration < ris.Generation ||
		status.Replicas != desired || status.ReadyReplicas != desired ||
		status.UpdatedReplicas != desired || status.UpdatedReadyReplicas != desired {
		return false, nil
	}

	// Aggregate counts can lag an instance update; verify live instances without filtering by revision.
	selector, err := metav1.LabelSelectorAsSelector(ris.Spec.Selector)
	if err != nil {
		return false, err
	}
	instances := &workloadsv1alpha2.RoleInstanceList{}
	if err := r.apiReader.List(ctx, instances, client.InNamespace(ris.Namespace),
		client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return false, err
	}
	var count int32
	for i := range instances.Items {
		instance := &instances.Items[i]
		if !metav1.IsControlledBy(instance, ris) {
			continue
		}
		count++
		if !instance.DeletionTimestamp.IsZero() || status.UpdateRevision == "" ||
			!risutils.EqualToRevisionHash("", instance, status.UpdateRevision) ||
			!inplaceinstance.IsRoleInstanceReady(instance) ||
			inplaceupdate.DefaultCheckInPlaceUpdateCompleted(instance) != nil {
			return false, nil
		}
	}
	return count == desired, nil
}

const rolesAtPartition = "RolesAtPartition"

// Capacity can come from a previous generation. Only trust a matching live set
// that has finished its current step, even if not all replicas are updated.
func roleSettledAtTarget(ris *workloadsv1alpha2.RoleInstanceSet, role *workloadsv1alpha2.RoleSpec, status workloadsv1alpha2.RoleStatus, complete bool) bool {
	if ris == nil || role.Replicas == nil || status.Replicas != *role.Replicas || status.ReadyReplicas != status.Replicas ||
		status.UpdatedReplicas != ris.Status.UpdatedReplicas {
		return false
	}
	if status.UpdatedReplicas == status.Replicas {
		return complete
	}
	live := &ris.Status
	partition, err := utils.CalculatePartitionReplicas(ris.Spec.UpdateStrategy.Partition, role.Replicas)
	if err != nil || int(status.Replicas-status.UpdatedReplicas) > partition || ris.Spec.UpdateStrategy.Paused ||
		live.ObservedGeneration != ris.Generation || ptr.Deref(ris.Spec.Replicas, -1) != status.Replicas ||
		live.Replicas != status.Replicas || live.ReadyReplicas != status.Replicas || live.UpdateRevision == "" ||
		live.UpdatedReadyReplicas != live.UpdatedReplicas || live.UpdatedReplicas < live.ExpectedUpdatedReplicas {
		return false
	}
	for _, condition := range ris.Status.Conditions {
		if condition.Type == workloadsv1alpha2.RoleInstanceSetProgressing {
			return condition.ObservedGeneration == ris.Generation && condition.Status == corev1.ConditionFalse &&
				condition.Reason == constants.ProgressingReasonConverged
		}
	}
	return false
}

// A peer converged at the previous maxSkew step may already be free to advance.
func (plan *roleReconcilePlan) heldAtPartition(rbg *workloadsv1alpha2.RoleBasedGroup, policy *workloadsv1alpha2.CoordinatedPolicy) bool {
	var coordinated bool
	for i, status := range plan.statuses {
		role := &rbg.Spec.Roles[i]
		if target, ok := plan.scalingTargets[role.Name]; ok && target != status.Replicas {
			return false
		}
		remaining := int(status.Replicas - status.UpdatedReplicas)
		if remaining == 0 {
			continue
		}
		// A partition imposed by any overlapping policy survives a role edit.
		for _, rule := range policy.Spec.Policies {
			update := rule.Strategy.RollingUpdate
			if update != nil && update.Partition != nil && slices.Contains(rule.Roles, role.Name) {
				if n, err := utils.CalculatePartitionReplicas(update.Partition, role.Replicas); err != nil || n > 0 {
					return false
				}
			}
		}
		ownHold := roleHoldsReplicas(role, remaining)
		if strategy, ok := plan.rollingUpdates[role.Name]; ok {
			partition, err := utils.CalculatePartitionReplicas(strategy.Partition, role.Replicas)
			if err != nil || remaining > partition {
				return false
			}
		} else if !ownHold {
			return false
		}
		if !ownHold {
			if !plan.waitsForPartition(rbg, policy, status) {
				return false
			}
			coordinated = true
		}
	}
	return coordinated
}

// Equal peers can trade places on the next maxSkew calculation.
func (plan *roleReconcilePlan) waitsForPartition(rbg *workloadsv1alpha2.RoleBasedGroup, policy *workloadsv1alpha2.CoordinatedPolicy, peer workloadsv1alpha2.RoleStatus) bool {
	for _, rule := range policy.Spec.Policies {
		update := rule.Strategy.RollingUpdate
		if update == nil || update.MaxSkew == nil || update.Partition != nil || !slices.Contains(rule.Roles, peer.Name) {
			continue
		}
		for i, role := range plan.statuses {
			if !slices.Contains(rule.Roles, role.Name) || role.UpdatedReplicas >= role.Replicas ||
				!roleHoldsReplicas(&rbg.Spec.Roles[i], int(role.Replicas-role.UpdatedReplicas)) {
				continue
			}
			if rollsSlower(role.UpdatedReplicas, role.Replicas, peer.UpdatedReplicas, peer.Replicas) {
				return true
			}
		}
	}
	return false
}
