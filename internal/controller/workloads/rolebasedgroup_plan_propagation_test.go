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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// TestPlannerBasisReachesTheWriter forces the ordering the guard exists for, through the
// real planner and the real writer. The plan is made from the children as they are, the
// child is then changed the way another writer would change it, and only then does the
// writer dispatch. Nothing in between is simulated: the partition the plan would write is
// the one the controller computed, and the basis it is written with is the one the planner
// attached.
//
// One replica per role is the case that used to drop the guard: the step and the floor are
// both zero, so the partition carries no information, but the write still lands on the child
// the plan classified.
func TestPlannerBasisReachesTheWriter(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	role := func(name string) workloadsv1alpha2.RoleSpec {
		spec := wrappersv2.BuildStandaloneRole(name).WithReplicas(1).Obj()
		spec.Annotations = map[string]string{
			constants.RoleInstancePatternKey: string(constants.StatelessPattern),
		}
		spec.RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
			Type: workloadsv1alpha2.RollingUpdateStrategyType,
			RollingUpdate: &workloadsv1alpha2.RollingUpdate{
				Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
				MaxUnavailable: ptr.To(intstr.FromInt32(0)),
				MaxSurge:       ptr.To(intstr.FromInt32(1)),
			},
		}
		return spec
	}
	rbg := wrappersv2.BuildBasicRoleBasedGroup("plan", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{role("role-a"), role("role-b")}).Obj()
	rbg.UID = "group-uid"
	rbg.APIVersion, rbg.Kind = workloadsv1alpha2.GroupVersion.String(), "RoleBasedGroup"
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: rbg.Name, Namespace: rbg.Namespace},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
			Name:  "paced",
			Roles: []string{"role-a", "role-b"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
					MaxSkew: ptr.To(intstr.FromInt32(1)),
				},
			},
		}}},
	}

	// The concurrent writer: once armed, the next read of role-a's child stores an invalid
	// partition before returning the child, exactly as another writer's update would.
	inject := false
	injected := false
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg, policy).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}, &workloadsv1alpha2.RoleInstanceSet{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if inject && !injected && key.Name == rbg.GetWorkloadName(&rbg.Spec.Roles[0]) {
					if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
						injected = true
						live := &workloadsv1alpha2.RoleInstanceSet{}
						require.NoError(t, c.Get(ctx, key, live))
						live.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromString("2"))
						// The API server advances the generation on a spec change; the fake
						// client leaves it to the caller.
						live.Generation++
						require.NoError(t, c.Update(ctx, live))
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

	r := &RoleBasedGroupReconciler{
		client:             store,
		apiReader:          store,
		scheme:             scheme,
		recorder:           record.NewFakeRecorder(100),
		workloadReconciler: map[string]reconciler.WorkloadReconciler{},
	}

	hashes := map[string]string{"role-a": "revision", "role-b": "revision"}
	// The children exist as the group would have written them, carrying the revision the
	// group is about to apply and no observed generation.
	require.NoError(t, r.reconcileRoles(ctx, rbg, hashes, nil, nil, nil, nil))

	childA := &workloadsv1alpha2.RoleInstanceSet{}
	childKey := client.ObjectKey{Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(&rbg.Spec.Roles[0])}
	require.NoError(t, store.Get(ctx, childKey, childA))
	require.False(t, childA.Spec.UpdateStrategy.Paused)
	// The API server assigns the child's UID; the hold patch tests it.
	childA.UID = "role-a-child"
	require.NoError(t, store.Update(ctx, childA))

	// Step 3 and Step 4: the plan is made from the children as they are now.
	observations := map[string]liveRoleInstanceSet{}
	for i := range rbg.Spec.Roles {
		observations[rbg.Spec.Roles[i].Name] = r.liveRoleInstanceSetForTest(ctx, t, rbg, &rbg.Spec.Roles[i])
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{{Name: "role-a"}, {Name: "role-b"}}
	deferred := map[string]error{}
	plan := &roleReconcilePlan{
		statuses: roleStatuses, observations: observations, hashes: hashes, deferred: deferred,
		rollingUpdates: map[string]workloadsv1alpha2.RollingUpdate{},
		planBases:      map[string]reconciler.RolloutPlanBasis{},
	}
	_, err := r.handleCoordinationStrategies(ctx, rbg, plan)
	require.NoError(t, err)
	scalingTargets, strategies, planBases := plan.scalingTargets, plan.rollingUpdates, plan.planBases
	require.Empty(t, deferred)
	require.Equal(t, intstr.FromInt32(0), *strategies["role-a"].Partition,
		"one replica each puts the plan's partition at zero")
	require.Contains(t, planBases, "role-a",
		"the plan must carry the child it was made from even when the partition is zero")

	// The child changes after the plan and before the writer dispatches.
	inject = true
	err = r.reconcileRoles(ctx, rbg, hashes, scalingTargets, strategies, planBases, deferred)
	require.Error(t, err)
	assert.True(t, reconciler.IsStaleRolloutPlan(err), "want a stale plan, got %v", err)

	require.NoError(t, store.Get(ctx, childKey, childA))
	require.NotNil(t, childA.Spec.UpdateStrategy.Partition)
	assert.Equal(t, "2", childA.Spec.UpdateStrategy.Partition.String(),
		"the write planned from the older child must leave the injected partition intact")

	// The next reconcile observes the injected child and must hold it rather than write a
	// partition it cannot parse.
	inject = false
	observations = map[string]liveRoleInstanceSet{}
	for i := range rbg.Spec.Roles {
		observations[rbg.Spec.Roles[i].Name] = r.liveRoleInstanceSetForTest(ctx, t, rbg, &rbg.Spec.Roles[i])
	}
	deferred = map[string]error{}
	plan = &roleReconcilePlan{
		statuses: roleStatuses, observations: observations, hashes: hashes, deferred: deferred,
		rollingUpdates: map[string]workloadsv1alpha2.RollingUpdate{},
		planBases:      map[string]reconciler.RolloutPlanBasis{},
	}
	_, err = r.handleCoordinationStrategies(ctx, rbg, plan)
	require.NoError(t, err)
	require.Error(t, deferred["role-a"], "the unobserved stateless child must be deferred, not written")

	require.NoError(t, store.Get(ctx, childKey, childA))
	assert.True(t, childA.Spec.UpdateStrategy.Paused,
		"the next reconcile must hold the unobserved stateless child")
}

// liveRoleInstanceSetForTest reads a child the way Step 3 does.
func (r *RoleBasedGroupReconciler) liveRoleInstanceSetForTest(
	ctx context.Context, t *testing.T, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
) liveRoleInstanceSet {
	t.Helper()
	observation := r.readLiveRoleInstanceSet(ctx, rbg, role)
	require.NoError(t, observation.err)
	require.NotNil(t, observation.current)
	return observation
}
