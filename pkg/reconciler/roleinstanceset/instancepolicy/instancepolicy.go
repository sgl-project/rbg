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

// Package instancepolicy carries the controller-owned RoleInstance state that
// RoleInstanceSet backends propagate from the set to each managed instance:
// the update-policy snapshot rendered from the set-level update strategy and
// the set-owned annotations refreshed on every propagated spec move. It is
// shared by the stateful and stateless backends so both render the fields
// identically. Only the stateful backend stamps the snapshot on creation; the
// stateless backend strips it from newly created instances and re-stamps it on
// the first propagated spec move.
package instancepolicy

import (
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// StripTemplateUpdatePolicy removes the controller-owned updatePolicy
// snapshot from a raw roleInstanceTemplate map before it is recorded in a
// RoleInstanceSet ControllerRevision. The field is rendered from the set-level
// update strategy: the stateful backend stamps it when instances are created,
// while the stateless backend strips it on creation and stamps it on every
// propagated spec move. A template-provided value therefore has no effect, and
// keeping it out of the revision patch prevents a no-op template edit from
// cutting a new revision and rolling member Pods.
func StripTemplateUpdatePolicy(template map[string]interface{}) {
	delete(template, "updatePolicy")
}

// RenderUpdatePolicy renders the RoleInstance update-policy snapshot from the
// RoleInstanceSet update strategy. It returns nil when the strategy is the
// default and carries no grace period, so existing objects are not rewritten
// on upgrade.
func RenderUpdatePolicy(strategy *workloadsv1alpha2.RoleInstanceSetUpdateStrategy) *workloadsv1alpha2.RoleInstanceUpdatePolicy {
	if strategy == nil {
		return nil
	}
	policy := &workloadsv1alpha2.RoleInstanceUpdatePolicy{
		Type: workloadsv1alpha2.RoleInstanceUpdatePolicyInPlaceIfPossible,
	}
	stamp := false
	if strategy.Type == workloadsv1alpha2.RecreatePodUpdateStrategyType {
		policy.Type = workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod
		stamp = true
	}
	if strategy.InPlaceUpdateStrategy != nil && strategy.InPlaceUpdateStrategy.GracePeriodSeconds > 0 {
		policy.InPlaceUpdatePolicy = &workloadsv1alpha2.RoleInstanceInPlaceUpdatePolicy{
			GracePeriodSeconds: strategy.InPlaceUpdateStrategy.GracePeriodSeconds,
		}
		stamp = true
	}
	if !stamp {
		return nil
	}
	return policy
}

// PropagateControllerState returns a post-patch callback for propagated
// spec moves. Refresh set-owned metadata without changing assigned ports.
func PropagateControllerState(set *workloadsv1alpha2.RoleInstanceSet) func(*workloadsv1alpha2.RoleInstance) {
	policy := RenderUpdatePolicy(&set.Spec.UpdateStrategy)
	return func(updated *workloadsv1alpha2.RoleInstance) {
		updated.Spec.UpdatePolicy = policy.DeepCopy()
		SyncSetOwnedAnnotations(updated, set)
		SyncOwnerUIDLabel(updated, set)
	}
}

// SyncOwnerUIDLabel copies the RBG owner-UID label from the set to the
// instance and removes a stale copy when the set no longer carries it. The
// node-binding store keys recorded bindings by that UID; an instance created
// before in-place scheduling was enabled never received the label at creation
// time, so the node affinity for Required-mode replacement Pods is injected
// only after this re-sync.
func SyncOwnerUIDLabel(instance *workloadsv1alpha2.RoleInstance, set *workloadsv1alpha2.RoleInstanceSet) {
	if instance.Labels == nil {
		instance.Labels = make(map[string]string)
	}
	if v, ok := set.Labels[constants.RBGOwnerUIDLabelKey]; ok {
		instance.Labels[constants.RBGOwnerUIDLabelKey] = v
		return
	}
	delete(instance.Labels, constants.RBGOwnerUIDLabelKey)
}

// setOwnedAnnotations are the annotations the RoleInstanceSet controller
// propagates from the set to each RoleInstance. They are synced on every
// propagated spec move so an instance that keeps its identity no longer
// carries controller configuration the set has removed.
var setOwnedAnnotations = []string{
	constants.RoleInstanceGangSchedulingAnnotationKey,
	constants.RoleInplaceSchedulingAnnotationKey,
	constants.RoleInplaceSchedulingGranularityAnnotationKey,
	constants.RoleInplaceSchedulingAvoidAnnotationKey,
	constants.RoleInplaceUpdateGracePeriodSecondsKey,
}

// SyncSetOwnedAnnotations copies the current values of the set-owned
// annotations onto the instance and removes keys the set no longer carries.
func SyncSetOwnedAnnotations(instance *workloadsv1alpha2.RoleInstance, set *workloadsv1alpha2.RoleInstanceSet) {
	if instance.Annotations == nil {
		instance.Annotations = make(map[string]string)
	}
	for _, key := range setOwnedAnnotations {
		if v, ok := set.Annotations[key]; ok {
			instance.Annotations[key] = v
		} else {
			delete(instance.Annotations, key)
		}
	}
}

// CanReuseForUpdate rejects role type changes because Pod names and leader
// addresses depend on the instance's role type, which a spec move preserves.
// The revision comparison separately checks component shape and port config.
func CanReuseForUpdate(set *workloadsv1alpha2.RoleInstanceSet, instance *workloadsv1alpha2.RoleInstance) bool {
	if set.Spec.UpdateStrategy.Type == workloadsv1alpha2.RecreatePodUpdateStrategyType && set.Spec.Lifecycle != nil {
		return false
	}
	desired := &workloadsv1alpha2.RoleInstance{}
	desired.Labels = set.Labels
	return instance.GetRoleTemplateType() == desired.GetRoleTemplateType()
}
