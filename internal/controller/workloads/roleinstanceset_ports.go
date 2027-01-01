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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	"sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	apply "sigs.k8s.io/rbgs/client-go/applyconfiguration/workloads/v1alpha2"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statefulmode"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode"
	"sigs.k8s.io/rbgs/pkg/utils"
)

// Reconcile the set before either backend can create instances or drain a
// serving member. Only value changes need to wait for an informer event.
func (r *RoleInstanceSetReconciler) reconcileRolePorts(ctx context.Context, set *v1alpha2.RoleInstanceSet, instances []*v1alpha2.RoleInstance) (bool, error) {
	if !portallocator.IsEnabled() || set.DeletionTimestamp != nil {
		return false, nil
	}
	requests, err := portallocator.RequestedRolePorts(set.Spec.RoleInstanceTemplate.Components)
	if err != nil {
		return false, err
	}
	fallback, err := r.includeCurrentRevisionPorts(ctx, set, requests)
	if err != nil {
		return false, err
	}
	if len(requests) == 0 {
		// A paused replica may still use a port removed from the target.
		return r.repairInstancePorts(ctx, set, instances, requests)
	}
	changes, planErr := requests.PlanWithFallback(set.Annotations, instances, fallback)
	// Preserve a legacy same-value handoff even when allocation is blocked:
	// RBG must still be able to remove or correct the offending declaration.
	if err := r.persistRolePorts(ctx, set, requests, changes); err != nil {
		return false, err
	}
	if planErr != nil || len(changes) > 0 {
		return len(changes) > 0, planErr
	}
	return r.repairInstancePorts(ctx, set, instances, requests)
}

// A partition can recreate a current-revision instance even after the last
// such instance is gone. Both backends store the complete template in the patch.
func (r *RoleInstanceSetReconciler) includeCurrentRevisionPorts(ctx context.Context, set *v1alpha2.RoleInstanceSet, requests portallocator.RolePortRequests) (map[string]string, error) {
	status := &set.Status
	if status.CurrentRevision == "" || (status.ObservedGeneration == set.Generation && status.CurrentRevision == status.UpdateRevision) {
		return nil, nil
	}
	partition, err := utils.CalculatePartitionReplicas(set.Spec.UpdateStrategy.Partition, set.Spec.Replicas)
	if !set.Spec.UpdateStrategy.Paused && (err != nil || partition == 0) {
		return nil, nil
	}
	var revision appsv1.ControllerRevision
	key := client.ObjectKey{Namespace: set.Namespace, Name: status.CurrentRevision}
	if err := r.client.Get(ctx, key, &revision); err != nil {
		// The backends fall back to the target if the current revision is gone.
		return nil, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(&revision, set) {
		return nil, nil
	}
	var current v1alpha2.RoleInstanceSet
	if err := json.Unmarshal(revision.Data.Raw, &current); err != nil {
		return nil, fmt.Errorf("read port declarations from revision %s: %w", revision.Name, err)
	}
	return requests.IncludeRevision(current.Spec.RoleInstanceTemplate.Components, revision.Annotations)
}

func (r *RoleInstanceSetReconciler) persistRolePorts(ctx context.Context, set *v1alpha2.RoleInstanceSet, requests portallocator.RolePortRequests, changes map[string]string) error {
	managed, err := portallocator.ManagedPortKeys(set, portallocator.RolePortFieldManager)
	if err != nil {
		return err
	}
	legacy, err := unclaimedLegacyPorts(set, requests, managed)
	if err != nil {
		return err
	}
	force, ownershipErr := checkRolePortChanges(set, changes)
	if ownershipErr != nil {
		// A blocked repair must not prevent the same-value handoff of other ports.
		changes = nil
	}
	if len(changes) == 0 && len(legacy) == 0 {
		return ownershipErr
	}

	// Apply owns a complete field set. Retain keys from older revisions
	// for partitioned rollouts and rollback.
	ports := make(map[string]string, len(managed)+len(legacy)+len(changes))
	for key := range managed.Union(legacy) {
		if value, ok := set.Annotations[key]; ok {
			ports[key] = value
		}
	}
	maps.Copy(ports, changes)
	opts := []client.ApplyOption{client.FieldOwner(portallocator.RolePortFieldManager)}
	if force {
		opts = append(opts, client.ForceOwnership)
	}
	config := apply.RoleInstanceSet(set.Name, set.Namespace).WithUID(set.UID).WithResourceVersion(set.ResourceVersion).WithAnnotations(ports)
	if err := r.client.Apply(ctx, config, opts...); err != nil {
		return fmt.Errorf("save RoleScoped ports on %s: %w", set.Name, err)
	}
	return ownershipErr
}

func unclaimedLegacyPorts(set *v1alpha2.RoleInstanceSet, requests portallocator.RolePortRequests, managed sets.Set[string]) (sets.Set[string], error) {
	candidates := sets.New[string]()
	for _, keys := range requests {
		for _, key := range keys {
			if _, ok := set.Annotations[key]; ok && !managed.Has(key) {
				candidates.Insert(key)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	legacy, err := portallocator.ManagedPortKeys(set, utils.FieldManager)
	if err != nil {
		return nil, err
	}
	return candidates.Intersection(legacy), nil
}

// Only invalid values of explicitly requested keys may be overwritten.
func checkRolePortChanges(set *v1alpha2.RoleInstanceSet, changes map[string]string) (bool, error) {
	force := false
	for _, key := range slices.Sorted(maps.Keys(changes)) {
		if _, exists := set.Annotations[key]; !exists {
			continue
		}
		if err := portallocator.CheckPortRepairOwnership(set, key, utils.FieldManager); err != nil {
			return false, err
		}
		force = true
	}
	return force, nil
}

func (r *RoleInstanceSetReconciler) repairInstancePorts(ctx context.Context, set *v1alpha2.RoleInstanceSet, instances []*v1alpha2.RoleInstance, requests portallocator.RolePortRequests) (bool, error) {
	changed := false
	pattern := constants.InstancePatternType(set.Annotations[constants.RoleInstancePatternKey])
	for _, instance := range instances {
		if instance.DeletionTimestamp != nil || requests.MatchesInstance(set, instance) || !instanceBelongsToPattern(instance, set, pattern) {
			continue
		}
		// Retain only the original metadata for the optimistic merge patch.
		before := *instance
		if !portallocator.FillRoleScopedPortsForInstance(instance, set) {
			continue
		}
		patch := client.MergeFromWithOptions(&before, client.MergeFromWithOptimisticLock{})
		if err := r.client.Patch(ctx, instance, patch); err != nil {
			return false, fmt.Errorf("repair RoleScoped ports on %s: %w", instance.Name, err)
		}
		changed = true
	}
	return changed, nil
}

func (members *roleInstanceSetMembers) activeInstances(set *v1alpha2.RoleInstanceSet, pattern constants.InstancePatternType) []*v1alpha2.RoleInstance {
	instances := make([]*v1alpha2.RoleInstance, 0, len(members.owned))
	for _, ri := range members.owned {
		if ri.DeletionTimestamp != nil || !instanceBelongsToPattern(ri, set, pattern) {
			continue
		}
		// Stateless uses the owner UID label as its selector.
		if pattern != constants.StatelessPattern && !members.selector.Matches(labels.Set(ri.Labels)) {
			continue
		}
		instances = append(instances, ri)
	}
	return instances
}

func (r *RoleInstanceSetReconciler) reconcileBlockedPorts(ctx context.Context, set *v1alpha2.RoleInstanceSet, members *roleInstanceSetMembers, backend instanceSetBackend, cause error) error {
	if apierrors.IsConflict(cause) || apierrors.IsNotFound(cause) {
		return cause
	}
	active := members.activeInstances(set, constants.InstancePatternType(set.Annotations[constants.RoleInstancePatternKey]))
	// Never count a pending deletion, pattern switch or rollout replacement as spare capacity.
	surplus := 0
	if len(active) == len(members.owned) && set.Status.CurrentRevision != "" && set.Status.RolloutReplacementState == nil &&
		set.Spec.Replicas != nil && *set.Spec.Replicas > 0 {
		surplus = max(0, len(active)-int(*set.Spec.Replicas))
	}
	progressErr := backend.ReconcileBlocked(ctx, set, active, surplus)
	return errors.Join(r.reportPortError(ctx, set, active, cause), progressErr)
}

func (r *RoleInstanceSetReconciler) reportPortError(ctx context.Context, set *v1alpha2.RoleInstanceSet, instances []*v1alpha2.RoleInstance, cause error) error {
	pattern := constants.InstancePatternType(set.Annotations[constants.RoleInstancePatternKey])
	updated := set.DeepCopy()
	updated.Status.ObservedGeneration = set.Generation
	// Port planning runs before revision selection. The previous target cannot
	// establish that any replica has applied the blocked template.
	updated.Status.UpdateRevision = ""
	updated.Status.ExpectedUpdatedReplicas = ptr.Deref(set.Spec.Replicas, 1)
	if partition, err := utils.CalculatePartitionReplicas(set.Spec.UpdateStrategy.Partition, set.Spec.Replicas); err == nil {
		updated.Status.ExpectedUpdatedReplicas -= int32(partition)
	}
	if pattern == constants.StatelessPattern {
		statelessmode.CountReplicas(set, &updated.Status, instances)
	} else {
		statefulmode.CountReplicas(&updated.Status, set.Spec.MinReadySeconds, instances)
	}
	updated.Status.Conditions = slices.DeleteFunc(updated.Status.Conditions, func(c v1alpha2.RoleInstanceSetCondition) bool { return c.Type == v1alpha2.RoleInstanceSetProgressing })
	updated.Status.Conditions = append(updated.Status.Conditions, v1alpha2.RoleInstanceSetCondition{
		Type: v1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
		Reason: roleinstanceset.ClassifySetOperationError(cause), Message: cause.Error(),
	})
	roleinstanceset.ApplySetProgressingCondition(set, &updated.Status, instances)
	progressionChanged := roleinstanceset.InconsistentConditions(set.Status.Conditions, updated.Status.Conditions)
	roleinstanceset.ApplySetDegradedCondition(set, &updated.Status, instances)
	if !roleinstanceset.InconsistentConditions(set.Status.Conditions, updated.Status.Conditions) {
		updated.Status.Conditions = set.Status.Conditions
	}
	if equality.Semantic.DeepEqual(set.Status, updated.Status) {
		return cause
	}
	if err := r.patchBlockedPortStatus(ctx, updated); err != nil {
		return errors.Join(cause, err)
	}
	roleinstanceset.EmitSetDegradedEvent(r.recorder, updated, set.Status.Conditions, &updated.Status)
	if progressionChanged && r.recorder != nil {
		r.recorder.Event(updated, corev1.EventTypeWarning, "RoleScopedPortAllocationFailed", cause.Error())
	}
	return cause
}

// Include required zero counters even on the first write, without replacing
// unrelated status fields or accepting observations of a newer generation.
func (r *RoleInstanceSetReconciler) patchBlockedPortStatus(ctx context.Context, set *v1alpha2.RoleInstanceSet) error {
	status := &set.Status
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"uid": set.UID, "resourceVersion": set.ResourceVersion},
		"status": map[string]any{
			"observedGeneration":      status.ObservedGeneration,
			"replicas":                status.Replicas,
			"readyReplicas":           status.ReadyReplicas,
			"availableReplicas":       status.AvailableReplicas,
			"currentReplicas":         status.CurrentReplicas,
			"updatedReplicas":         status.UpdatedReplicas,
			"updatedReadyReplicas":    status.UpdatedReadyReplicas,
			"expectedUpdatedReplicas": status.ExpectedUpdatedReplicas,
			"updateRevision":          status.UpdateRevision,
			"conditions":              status.Conditions,
		},
	})
	if err != nil {
		return err
	}
	return r.client.Status().Patch(ctx, set, client.RawPatch(types.MergePatchType, patch))
}
