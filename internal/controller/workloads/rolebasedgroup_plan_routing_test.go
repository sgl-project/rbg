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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoschemePkg "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/dependency"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// plannedWrite is one call the controller made to the guarded writer.
type plannedWrite struct {
	role  string
	basis reconciler.RolloutPlanBasis
}

// spyWorkloadReconciler records which write path the controller takes for a role.
type spyWorkloadReconciler struct {
	plain []string
	plans []plannedWrite
}

var _ reconciler.RolloutPlanGuard = &spyWorkloadReconciler{}

func (s *spyWorkloadReconciler) Validate(context.Context, *workloadsv1alpha2.RoleSpec) error {
	return nil
}

func (s *spyWorkloadReconciler) Reconciler(
	_ context.Context, _ *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	_ *workloadsv1alpha2.RollingUpdate, _ string,
) error {
	s.plain = append(s.plain, role.Name)
	return nil
}

func (s *spyWorkloadReconciler) ReconcilerFromPlan(
	_ context.Context, _ *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	_ *workloadsv1alpha2.RollingUpdate, _ string, basis reconciler.RolloutPlanBasis,
) error {
	s.plans = append(s.plans, plannedWrite{role: role.Name, basis: basis})
	return nil
}

func (s *spyWorkloadReconciler) ConstructRoleStatus(
	context.Context, *workloadsv1alpha2.RoleBasedGroup, *workloadsv1alpha2.RoleSpec,
) (workloadsv1alpha2.RoleStatus, error) {
	return workloadsv1alpha2.RoleStatus{}, nil
}

func (s *spyWorkloadReconciler) CheckWorkloadReady(
	context.Context, *workloadsv1alpha2.RoleBasedGroup, *workloadsv1alpha2.RoleSpec,
) (bool, error) {
	return true, nil
}

func (s *spyWorkloadReconciler) CleanupOrphanedWorkloads(
	context.Context, *workloadsv1alpha2.RoleBasedGroup,
) error {
	return nil
}

// plainOnlyWorkloadReconciler is a workload reconciler that cannot guard a plan: it has no
// ReconcilerFromPlan, so it does not implement reconciler.RolloutPlanGuard.
type plainOnlyWorkloadReconciler struct{ plain []string }

var _ reconciler.WorkloadReconciler = &plainOnlyWorkloadReconciler{}

func (p *plainOnlyWorkloadReconciler) Validate(context.Context, *workloadsv1alpha2.RoleSpec) error {
	return nil
}

func (p *plainOnlyWorkloadReconciler) Reconciler(
	_ context.Context, _ *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	_ *workloadsv1alpha2.RollingUpdate, _ string,
) error {
	p.plain = append(p.plain, role.Name)
	return nil
}

func (p *plainOnlyWorkloadReconciler) ConstructRoleStatus(
	context.Context, *workloadsv1alpha2.RoleBasedGroup, *workloadsv1alpha2.RoleSpec,
) (workloadsv1alpha2.RoleStatus, error) {
	return workloadsv1alpha2.RoleStatus{}, nil
}

func (p *plainOnlyWorkloadReconciler) CheckWorkloadReady(
	context.Context, *workloadsv1alpha2.RoleBasedGroup, *workloadsv1alpha2.RoleSpec,
) (bool, error) {
	return true, nil
}

func (p *plainOnlyWorkloadReconciler) CleanupOrphanedWorkloads(
	context.Context, *workloadsv1alpha2.RoleBasedGroup,
) error {
	return nil
}

// TestPlannedRolesTakeTheGuardedWrite covers the routing the guard depends on. A strategy
// planned from a child is only safe when the write goes through the guarded writer, so the
// controller has to take that path for exactly the roles a plan produced, and refuse to write
// a planned role through a reconciler that cannot check the child.
func TestPlannedRolesTakeTheGuardedWrite(t *testing.T) {
	ctx := context.Background()
	role := wrappersv2.BuildStandaloneRole("decode").WithReplicas(2).Obj()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("group", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
	rbg.UID = "group-uid"

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoschemePkg.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	spec := role.GetWorkloadSpec()
	newReconciler := func(rec reconciler.WorkloadReconciler) *RoleBasedGroupReconciler {
		store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg).Build()
		return &RoleBasedGroupReconciler{
			client:             store,
			apiReader:          store,
			scheme:             scheme,
			recorder:           record.NewFakeRecorder(100),
			workloadReconciler: map[string]reconciler.WorkloadReconciler{spec.String(): rec},
		}
	}
	strategies := map[string]workloadsv1alpha2.RollingUpdate{
		"decode": {Partition: ptr.To(intstr.FromInt32(0))},
	}
	hashes := map[string]string{"decode": "revision"}

	t.Run("a role with a plan basis is written through the guarded writer", func(t *testing.T) {
		spy := &spyWorkloadReconciler{}
		r := newReconciler(spy)
		basis := reconciler.RolloutPlanBasis{UID: "decode-child", Generation: 4}

		_ = r.reconcileSingleRole(ctx, rbg, &rbg.Spec.Roles[0], dependency.NewDefaultDependencyManager(r.scheme, r.client), hashes, nil, strategies,
			map[string]reconciler.RolloutPlanBasis{"decode": basis}, nil)

		require.Len(t, spy.plans, 1, "the planned role must be written through the guarded writer")
		assert.Empty(t, spy.plain, "the unguarded writer must not be used for a planned role")
		assert.Equal(t, plannedWrite{role: "decode", basis: basis}, spy.plans[0],
			"the write must carry the child the plan was derived from")
	})

	t.Run("a role without a plan basis is written the ordinary way", func(t *testing.T) {
		spy := &spyWorkloadReconciler{}
		r := newReconciler(spy)

		_ = r.reconcileSingleRole(ctx, rbg, &rbg.Spec.Roles[0], dependency.NewDefaultDependencyManager(r.scheme, r.client), hashes, nil, strategies,
			map[string]reconciler.RolloutPlanBasis{}, nil)

		assert.Equal(t, []string{"decode"}, spy.plain)
		assert.Empty(t, spy.plans, "a strategy no plan produced must not take the guarded path")
	})

	t.Run("a planned role is refused when the reconciler cannot guard it", func(t *testing.T) {
		plain := &plainOnlyWorkloadReconciler{}
		r := newReconciler(plain)

		err := r.reconcileSingleRole(ctx, rbg, &rbg.Spec.Roles[0], dependency.NewDefaultDependencyManager(r.scheme, r.client), hashes, nil, strategies,
			map[string]reconciler.RolloutPlanBasis{"decode": {UID: "decode-child", Generation: 4}}, nil)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot apply a coordinated rollout plan safely")
		assert.Empty(t, plain.plain, "an unguarded write of a planned role must not happen")
	})
}
