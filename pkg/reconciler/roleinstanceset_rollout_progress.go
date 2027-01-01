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

package reconciler

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
)

// RolloutProgressState says how far a role's counts can be trusted as progress towards the
// template the RoleBasedGroup wants.
type RolloutProgressState uint8

const (
	// RolloutProgressUnknown is the zero value, so a role without a result can never be read
	// as zero progress. The rules that contain the role hold, and its own write is deferred.
	RolloutProgressUnknown RolloutProgressState = iota
	// RolloutProgressPending means the desired template is not on the child yet, so the role
	// has made no progress towards it. A missing child and one the group may not manage are
	// pending too.
	RolloutProgressPending
	// RolloutProgressWaiting means the desired template is on the child, but its controller
	// has not observed that generation, so the counts still describe the previous one.
	RolloutProgressWaiting
	// RolloutProgressObserved means the counts describe the desired template.
	RolloutProgressObserved
)

// RolloutPlanBasis names the child a coordinated rollout plan was derived from. The plan is a
// statement about that child's counts, so it may only be written back to the same child: a
// child that was replaced, that appeared after the plan, or whose spec changed since, carries
// counts the plan never saw.
//
// A status-only update leaves metadata.generation alone, so it never invalidates a plan.
type RolloutPlanBasis struct {
	// UID is the child the plan was derived from. It is empty when the role had no child
	// when the plan was made.
	UID types.UID
	// Generation is the child's metadata.generation when its counts were read.
	Generation int64
}

// RolloutProgress is what coordinated pacing needs to know about one role. It holds values
// only: no object, no error and nothing to write.
type RolloutProgress struct {
	State RolloutProgressState
	// Updated and Ready are replica counts. Updated is meaningful when State is observed.
	Updated, Ready int32
	// Partition is the number of replicas the applied strategy keeps on the previous
	// revision. A rule that has to hold keeps this limit instead of computing a new one.
	Partition int32
	// Basis is the child Updated and Ready describe. A plan that changes Partition is only
	// safe to write while the child is still that one.
	Basis RolloutPlanBasis
}

// RolloutProgressInput is one role's child as the caller read it.
type RolloutProgressInput struct {
	// Set is the live RoleInstanceSet, or nil when there is none.
	Set *workloadsv1alpha2.RoleInstanceSet
	// ExpectedRevision is the role revision the RoleBasedGroup is about to apply.
	ExpectedRevision string
	// DesiredReplicas is the role's desired replica count.
	DesiredReplicas int32
	// CapacityReady is the ready count of the role's capacity status. A child that still has
	// the previous template reports nothing about the new one, but its ready replicas still
	// count as capacity.
	CapacityReady int32
}

// RolloutProgressResult is the progress of one role and what the caller has to do about it.
type RolloutProgressResult struct {
	Progress RolloutProgress
	// HoldUpdates asks the caller to pause the child's updates now, before anything else can
	// delay it. See ClassifyRolloutProgress.
	HoldUpdates bool
	// DeferErr is set when no safe strategy can be written for the role in this reconcile.
	DeferErr error
}

// ClassifyRolloutProgress derives a role's progress towards its desired template from the
// child the caller read. It reads the objects the template renders from and writes nothing.
//
//   - No child, or a child this group may not manage: pending. Ownership is still enforced
//     by the writer; here it only decides whose counts are believed.
//   - The applied template differs from the desired one: pending, with zero updated.
//   - The template is applied but the generation is not observed: waiting, with the
//     partition already applied.
//   - The template is applied and observed: the child's own counts.
//   - The template cannot be compared: unknown, and the role's write is deferred. A failed
//     comparison is not a template change.
//
// The role revision also covers fields outside the template, such as rolloutStrategy, so a
// different revision alone does not mean the updated instances are out of date. Counting
// them as zero would raise the partition and could move them back to the previous revision.
// A template change that leaves the role revision unchanged, such as an edit to a referenced
// engine runtime profile, is not detected here.
func (r *RoleInstanceSetReconciler) ClassifyRolloutProgress(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	in RolloutProgressInput,
) RolloutProgressResult {
	result := r.classifyRolloutProgress(ctx, rbg, role, in)
	if in.Set != nil {
		// Every value below was read from this child, so a plan built from them may only be
		// written back to it.
		result.Progress.Basis = RolloutPlanBasis{UID: in.Set.UID, Generation: in.Set.Generation}
	}
	return result
}

func (r *RoleInstanceSetReconciler) classifyRolloutProgress(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	in RolloutProgressInput,
) RolloutProgressResult {
	set := in.Set
	if set == nil || checkWorkloadClaimable(set, rbg) != nil {
		return RolloutProgressResult{Progress: RolloutProgress{
			State: RolloutProgressPending, Partition: in.DesiredReplicas,
		}}
	}

	applied := set.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)] == in.ExpectedRevision
	if !applied {
		var err error
		if applied, err = r.templateMatches(ctx, rbg, role, set); err != nil {
			return RolloutProgressResult{
				DeferErr: fmt.Errorf("compare the applied template of role %s: %w", role.Name, err),
			}
		}
	}
	if !applied {
		return RolloutProgressResult{Progress: RolloutProgress{
			State: RolloutProgressPending, Partition: in.DesiredReplicas, Ready: in.CapacityReady,
		}}
	}

	observed := set.Status.ObservedGeneration >= set.Generation
	partition, err := utils.CalculatePartitionReplicas(set.Spec.UpdateStrategy.Partition, set.Spec.Replicas)
	if err != nil {
		return classifyInvalidPartition(role, in, observed)
	}
	if !observed {
		return RolloutProgressResult{Progress: RolloutProgress{
			State: RolloutProgressWaiting, Partition: int32(partition),
		}}
	}
	return RolloutProgressResult{Progress: RolloutProgress{
		State:     RolloutProgressObserved,
		Updated:   set.Status.UpdatedReplicas,
		Ready:     set.Status.ReadyReplicas,
		Partition: int32(partition),
	}}
}

// classifyInvalidPartition covers a child whose desired template is applied but whose stored
// partition cannot be parsed. The group never writes such a partition, so it comes from
// another writer.
func classifyInvalidPartition(
	role *workloadsv1alpha2.RoleSpec, in RolloutProgressInput, observed bool,
) RolloutProgressResult {
	set := in.Set
	switch {
	case observed:
		// The counts are current, so the limit to keep is the one they imply.
		return RolloutProgressResult{Progress: RolloutProgress{
			State:     RolloutProgressObserved,
			Updated:   set.Status.UpdatedReplicas,
			Ready:     set.Status.ReadyReplicas,
			Partition: max(in.DesiredReplicas-set.Status.UpdatedReplicas, 0),
		}}
	case isStatelessRoleInstanceSet(set):
		// A stateless set reads the partition as zero and keeps moving members to the new
		// revision, which nobody has counted yet. Repairing the partition from a stale count
		// would then move those members back. So the set's updates are held and its write
		// waits until the set has observed the generation and reports a count to repair from.
		return RolloutProgressResult{
			HoldUpdates: true,
			DeferErr: fmt.Errorf(
				"role %s: stored partition %s is not parsable and the RoleInstanceSet is not observed yet",
				role.Name, formatStoredPartition(set.Spec.UpdateStrategy.Partition)),
		}
	default:
		// The stateful controller never observes a partition it cannot parse, so waiting
		// would block forever. Allow no updates, which writes a valid partition over it.
		return RolloutProgressResult{Progress: RolloutProgress{
			State: RolloutProgressWaiting, Partition: in.DesiredReplicas,
		}}
	}
}

// isStatelessRoleInstanceSet reports whether the RoleInstanceSet runs the stateless instance
// pattern. An empty pattern is the stateful default.
func isStatelessRoleInstanceSet(set *workloadsv1alpha2.RoleInstanceSet) bool {
	return set.Annotations[constants.RoleInstancePatternKey] == string(constants.StatelessPattern)
}

// formatStoredPartition renders a stored partition for an error message.
func formatStoredPartition(partition *intstr.IntOrString) string {
	if partition == nil {
		return "<unset>"
	}
	return partition.String()
}
