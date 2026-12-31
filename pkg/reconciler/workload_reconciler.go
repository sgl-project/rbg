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

// RolloutPlanGuard is implemented by the workload reconcilers that can refuse a strategy
// planned from a child that changed before the write. The caller reads the children, plans
// from them and then writes the plan; between the read and the write another writer can
// change a child, and the plan would then describe counts the child no longer has.
//
// A reconciler that implements it accepts a plan together with the child it was derived
// from (see RolloutPlanBasis), and must not write the plan when that child has changed.
//
// The guard is deliberately narrow. The basis is the observation of the child being written,
// so a peer role that changed since the plan can still leave that plan stale for the role
// that did not change. Holds and scaling targets on a role whose partition no plan produced
// are outside it. The sparse path validates the basis again against the second live read,
// which also supplies the selective patch's optimistic lock.
type RolloutPlanGuard interface {
	ReconcilerFromPlan(
		ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
		rollingUpdateStrategy *workloadsv1alpha2.RollingUpdate, revisionKey string,
		basis RolloutPlanBasis) error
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
			if o1.Generation == o2.Generation && reflect.DeepEqual(o1.Status, o2.Status) {
				return true, nil
			}
			return false, fmt.Errorf("roleInstanceSet generation or status not equal")
		}
	}

	return false, fmt.Errorf("not support workload: %v", reflect.TypeOf(obj1))
}
