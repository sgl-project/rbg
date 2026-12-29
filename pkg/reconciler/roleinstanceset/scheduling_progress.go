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

package roleinstanceset

import (
	"crypto/sha256"
	"fmt"
	"math"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/inplace/instance/lifecycle"
	instanceutils "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

// SchedulingBatchID includes membership annotations because changing them does
// not advance the RoleInstanceSet generation.
func SchedulingBatchID(set *workloadsv1alpha2.RoleInstanceSet) string {
	batch := fmt.Sprintf("%s/%d/%d/%q/%q", set.UID, set.Generation, ptr.Deref(set.Spec.Replicas, 1),
		set.Annotations[constants.RoleInstancePatternKey], set.Annotations[constants.CommittedSkipOrdinalsAnnotationKey])
	return fmt.Sprintf("%x", sha256.Sum256([]byte(batch)))
}

// SchedulingProgress counts Pod slots in the current batch, independent of readiness.
// A partition can keep older RoleInstances with a different component layout.
func SchedulingProgress(
	set *workloadsv1alpha2.RoleInstanceSet,
	instances []*workloadsv1alpha2.RoleInstance,
	inBatch func(int, *workloadsv1alpha2.RoleInstance) bool,
) *workloadsv1alpha2.RoleInstanceSetSchedulingProgress {
	if set.Spec.Replicas == nil || *set.Spec.Replicas < 0 || set.UID == "" {
		return nil
	}
	missing := int64(*set.Spec.Replicas)
	result := &workloadsv1alpha2.RoleInstanceSetSchedulingProgress{BatchID: SchedulingBatchID(set)}
	for i, ri := range instances {
		if ri == nil || ri.DeletionTimestamp != nil || !metav1.IsControlledBy(ri, set) ||
			lifecycle.GetRoleInstanceLifecycleState(ri) == constants.RoleInstanceLifecycleStatePreparingDelete || !inBatch(i, ri) {
			continue
		}
		// Stateless surge has no stable ordinal. Wait until its survivors are known.
		if missing == 0 {
			return nil
		}
		missing--
		expected := instanceutils.ExpectedPods(ri.Spec.Components)
		if expected > math.MaxInt64-result.ExpectedPods {
			return nil
		}
		result.ExpectedPods += expected
		result.ScheduledPods += scheduledPods(ri, expected)
	}
	if missing > 0 {
		size := instanceutils.ExpectedPods(set.Spec.RoleInstanceTemplate.Components)
		if size > (math.MaxInt64-result.ExpectedPods)/missing {
			return nil
		}
		result.ExpectedPods += missing * size
	}
	return result
}

func scheduledPods(ri *workloadsv1alpha2.RoleInstance, expected int64) int64 {
	p := ri.Status.SchedulingProgress
	if p == nil || ri.Status.ObservedGeneration != ri.Generation ||
		p.ExpectedPods != expected || p.ScheduledPods < 0 || p.ScheduledPods > expected {
		return 0
	}
	return p.ScheduledPods
}
