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
	return r.targetRoleInstanceSetWith(ctx, r.apiReader, rbg, role, expectedHash)
}

// targetRoleInstanceSetWith is the same lookup against a caller-chosen reader, so a path that
// holds no uncached reader can still ask which revision a role's child carries.
func (r *RoleBasedGroupReconciler) targetRoleInstanceSetWith(
	ctx context.Context, reader client.Reader, rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec, expectedHash string,
) (*workloadsv1alpha2.RoleInstanceSet, error) {
	if role.GetWorkloadSpec().Kind != "RoleInstanceSet" {
		return nil, fmt.Errorf("unsupported rollout workload kind %q", role.GetWorkloadSpec().Kind)
	}
	ris := &workloadsv1alpha2.RoleInstanceSet{}
	key := client.ObjectKey{Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(role)}
	if err := reader.Get(ctx, key, ris); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(ris, rbg) || !ris.GetDeletionTimestamp().IsZero() ||
		expectedHash == "" || ris.GetLabels()[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)] != expectedHash {
		return nil, nil
	}
	return ris, nil
}

// roleInstanceSetFor reads the child a role owns without looking at its revision label. A caller
// that compares revisions itself needs the child even when the label does not match: the label is
// the whole role hash, which a strategy-only edit moves without changing the child template.
func (r *RoleBasedGroupReconciler) roleInstanceSetFor(
	ctx context.Context, reader client.Reader, rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
) (*workloadsv1alpha2.RoleInstanceSet, error) {
	if role.GetWorkloadSpec().Kind != "RoleInstanceSet" {
		return nil, fmt.Errorf("unsupported rollout workload kind %q", role.GetWorkloadSpec().Kind)
	}
	ris := &workloadsv1alpha2.RoleInstanceSet{}
	key := client.ObjectKey{Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(role)}
	if err := reader.Get(ctx, key, ris); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !ris.GetDeletionTimestamp().IsZero() {
		return nil, nil
	}
	if !metav1.IsControlledBy(ris, rbg) {
		// A child this RBG will adopt later in the same reconcile is not a missing child: its
		// counts are the progress the role has made. Reading it as absent reset that progress to
		// zero and wrote partitions that reversed a partially updated rollout during adoption.
		// Only a child the reconciler would refuse to claim is treated as absent here; the
		// rollout-completion barrier keeps its strict ownership check.
		if err := reconciler.CheckWorkloadClaimable(ris, rbg); err != nil {
			return nil, nil
		}
	}
	return ris, nil
}

func (r *RoleBasedGroupReconciler) roleWorkloadRolloutComplete(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec, expectedHash string,
) (bool, error) {
	ris, err := r.targetRoleInstanceSet(ctx, rbg, role, expectedHash)
	if err != nil || ris == nil || role.Replicas == nil {
		return false, err
	}
	return r.roleInstanceSetRolloutComplete(ctx, ris, *role.Replicas)
}

// roleWorkloadRolloutCompleteWithChild reports rollout completion for a child the caller has
// already read. The coordinated rolling-update calculation needs the same child, so reading it
// once here keeps a reconcile with a CoordinatedPolicy from issuing a second uncached read per
// role, and both decisions then come from one snapshot of the same object.
func (r *RoleBasedGroupReconciler) roleWorkloadRolloutCompleteWithChild(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	child *workloadsv1alpha2.RoleInstanceSet, expectedHash string,
) (bool, error) {
	if child == nil || role.Replicas == nil || expectedHash == "" {
		return false, nil
	}
	// Completion is decided only for a child this RBG owns. The coordination read accepts a
	// claimable orphan so its counts can be used as progress, but a ready orphan must not clear the
	// rollout barrier before it has been adopted: if adoption then fails, the group would report a
	// completed rollout it never performed.
	if !metav1.IsControlledBy(child, rbg) {
		return false, nil
	}
	if child.GetLabels()[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)] != expectedHash {
		return false, nil
	}
	return r.roleInstanceSetRolloutComplete(ctx, child, *role.Replicas)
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
