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
	"reflect"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/scheduler"
)

type WorkloadReconciler interface {
	Validate(ctx context.Context, role *workloadsv1alpha2.RoleSpec) error
	Reconciler(
		ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
		rollingUpdateStrategy *workloadsv1alpha2.RollingUpdate, revisionKey string) error
	ConstructRoleStatus(
		ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	) (workloadsv1alpha2.RoleStatus, error)
	CheckWorkloadReady(
		ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	) (bool, error)
	CleanupOrphanedWorkloads(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) error
}

// GangSchedulerSetter is an optional interface implemented by WorkloadReconcilers
// that support injecting a GangScheduler for gang-scheduling label injection.
type GangSchedulerSetter interface {
	SetGangScheduler(m scheduler.GangScheduler)
}

// RecorderSetter is an optional interface implemented by WorkloadReconcilers
// that support wiring an event recorder for render-time warning events.
type RecorderSetter interface {
	SetRecorder(record.EventRecorder)
}

func NewWorkloadReconciler(
	workload workloadsv1alpha2.WorkloadSpec, scheme *runtime.Scheme, client client.Client,
) (WorkloadReconciler, error) {
	switch workload.String() {
	case constants.RoleInstanceSetWorkloadType:
		return NewRoleInstanceSetReconciler(scheme, client), nil
	default:
		return nil, fmt.Errorf("unsupported workload type: %s", workload.String())
	}
}

// WorkloadEqual determines whether the workload needs reconciliation
func WorkloadEqual(obj1, obj2 interface{}) (bool, error) {
	switch o1 := obj1.(type) {
	case *workloadsv1alpha2.RoleInstanceSet:
		if o2, ok := obj2.(*workloadsv1alpha2.RoleInstanceSet); ok {
			oldStatus, newStatus := o1.Status, o2.Status
			if sameIncompleteBatch(oldStatus.SchedulingProgress, newStatus.SchedulingProgress) {
				oldStatus.SchedulingProgress = newStatus.SchedulingProgress
			}
			if o1.Generation == o2.Generation && reflect.DeepEqual(oldStatus, newStatus) {
				return true, nil
			}
			return false, fmt.Errorf("roleInstanceSet generation or status not equal")
		}
	}

	return false, fmt.Errorf("not support workload: %v", reflect.TypeOf(obj1))
}

func sameIncompleteBatch(before, after *workloadsv1alpha2.RoleInstanceSetSchedulingProgress) bool {
	if before == nil || after == nil {
		return false
	}
	if before.BatchID != after.BatchID || before.ExpectedPods != after.ExpectedPods {
		return false
	}
	return before.ScheduledPods < before.ExpectedPods && after.ScheduledPods < after.ExpectedPods
}
