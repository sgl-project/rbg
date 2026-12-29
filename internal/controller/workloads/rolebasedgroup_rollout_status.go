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

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	inplaceinstance "sigs.k8s.io/rbgs/pkg/inplace/instance"
	"sigs.k8s.io/rbgs/pkg/inplace/instance/inplaceupdate"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
	risutils "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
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
		_, complete, err := r.observeRoleWorkload(ctx, rbg, role, expectedHashes[role.Name])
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

type schedulingBatch struct {
	replicas int32
	progress *workloadsv1alpha2.RoleInstanceSetSchedulingProgress
}

// observeRoleWorkload shares one live read between scaling and rollout checks.
// Cached capacity can lag a scale request or include temporary surge replicas.
func (r *RoleBasedGroupReconciler) observeRoleWorkload(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec, expectedHash string,
) (schedulingBatch, bool, error) {
	if role.GetWorkloadSpec().Kind != "RoleInstanceSet" {
		return schedulingBatch{}, false, fmt.Errorf("unsupported rollout workload kind %q", role.GetWorkloadSpec().Kind)
	}
	ris := &workloadsv1alpha2.RoleInstanceSet{}
	key := client.ObjectKey{Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(role)}
	if err := r.apiReader.Get(ctx, key, ris); err != nil {
		return schedulingBatch{}, false, client.IgnoreNotFound(err)
	}
	if ris.DeletionTimestamp != nil || reconciler.CheckWorkloadClaimable(ris, rbg) != nil {
		return schedulingBatch{}, false, nil
	}
	// Preserve the requested batch during adoption or a template change. The
	// ownership or revision event will let us check progress after application.
	batch := schedulingBatch{replicas: ptr.Deref(ris.Spec.Replicas, 1)}
	if !metav1.IsControlledBy(ris, rbg) || role.Replicas == nil || expectedHash == "" ||
		ris.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)] != expectedHash {
		return batch, false, nil
	}
	if progress := ris.Status.SchedulingProgress; progress != nil && ris.Status.ObservedGeneration == ris.Generation &&
		progress.BatchID == roleinstanceset.SchedulingBatchID(ris) {
		batch.progress = progress
	}
	complete, err := r.roleInstanceSetRolloutComplete(ctx, ris, *role.Replicas)
	return batch, complete, err
}

func (r *RoleBasedGroupReconciler) roleInstanceSetRolloutComplete(
	ctx context.Context, ris *workloadsv1alpha2.RoleInstanceSet, desired int32,
) (bool, error) {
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
