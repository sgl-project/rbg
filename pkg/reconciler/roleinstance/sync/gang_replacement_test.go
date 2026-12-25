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

package sync

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

func gangPlanOf(t *testing.T, helper *realControl, instance *workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.GangReplacementStatus {
	t.Helper()
	return liveBudgetInstance(t, helper, instance).Status.GangReplacement
}

// TestGangReplacementDeletionPhase drives a committed gang replacement through
// its delete and create phases: the plan is persisted in status first, DELETE
// failures retry, creation waits until every selected Pod is gone, and the
// replacement group is created at the target revision without spending the
// zero restart budget.
func TestGangReplacementDeletionPhase(t *testing.T) {
	for _, failAt := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("delete-%d", failAt), func(t *testing.T) {
			ctx := context.Background()
			instance, pods := restartScaleFixture()
			instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			instance.Spec.RestartPolicyConfig.MaxGroupRestarts = ptr.To[int32](0)
			instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
			target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
			instance.Status.CurrentRevision = old.Name
			instance.Status.UpdateRevision = target.Name
			instance.Status.LastReadyGeneration = instance.Generation
			for _, pod := range pods {
				pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
				pod.Labels[apps.ControllerRevisionHashLabelKey] = "0"
			}
			injected := errors.New("injected DELETE failure")
			deletes, creates := 0, 0
			c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					options := (&client.DeleteOptions{}).ApplyOptions(opts)
					require.NotNil(t, options.Preconditions)
					require.Equal(t, obj.GetUID(), *options.Preconditions.UID)
					deletes++
					if failAt > 0 && deletes == failAt {
						return injected
					}
					return cl.Delete(ctx, obj, opts...)
				},
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*v1.Pod); !ok {
						return cl.Create(ctx, obj, opts...)
					}
					if obj.GetUID() == "" {
						obj.SetUID(types.UID("new-" + obj.GetName()))
					}
					creates++
					return cl.Create(ctx, obj, opts...)
				},
			})
			livePods := func() []*v1.Pod {
				current, err := helper.listBudgetPods(ctx, instance)
				require.NoError(t, err)
				return current
			}
			step := func(wantErr error) bool {
				control := New(c, c, record.NewFakeRecorder(32), nil)
				live := liveBudgetInstance(t, helper, instance)
				current, err := helper.listBudgetPods(ctx, live)
				require.NoError(t, err)
				handled, _, err := control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, current, nil)
				require.ErrorIs(t, err, wantErr)
				return handled
			}

			// Trigger: the selected identities are committed to status before
			// any DELETE.
			require.True(t, step(nil))
			require.Zero(t, deletes, "persist selection before issuing DELETE")
			plan := gangPlanOf(t, helper, instance)
			require.NotNil(t, plan)
			require.Equal(t, workloadsv1alpha2.GangReplacementPhaseDeleting, plan.Phase)
			require.Equal(t, map[string]string{
				pods[0].Name: string(pods[0].UID),
				pods[1].Name: string(pods[1].UID),
			}, plan.Members)

			if failAt > 0 {
				step(injected)
			}
			// Drain the remaining selected Pods, then transition to Creating and
			// create the replacements in the same reconcile.
			step(nil)
			require.Empty(t, livePods(), "all selected Pods drained")
			if creates == 0 {
				// The delete pass that made remaining empty may have already
				// transitioned and created replacements.
				step(nil)
			}
			require.EqualValues(t, 2, creates, "replacements created after the drain")
			require.NotNil(t, gangPlanOf(t, helper, instance), "plan remains while replacements are verified")
			step(nil) // replacement group observed at the target revision: clear plan
			require.Nil(t, gangPlanOf(t, helper, instance))

			current := livePods()
			require.Len(t, current, 2)
			for _, pod := range current {
				require.Equal(t, types.UID("new-"+pod.Name), pod.UID)
				require.Equal(t, "1", pod.Labels[apps.ControllerRevisionHashLabelKey])
			}
			live := liveBudgetInstance(t, helper, instance)
			require.Zero(t, live.Status.RestartCount)
			require.Zero(t, live.Status.GroupRestartCount)
			require.False(t, live.Status.RestartBudgetExhausted)

			// Once the update converged, a real loss still exhausts the zero budget.
			live = liveBudgetInstance(t, helper, instance)
			live.Status.CurrentRevision = target.Name
			live.Status.UpdateRevision = target.Name
			live.Status.ObservedGeneration = instance.Generation
			live.Status.LastReadyGeneration = instance.Generation
			require.NoError(t, c.Status().Update(ctx, live))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(current[0]), current[0]))
			current[0].Status.Phase = v1.PodFailed
			require.NoError(t, c.Status().Update(ctx, current[0]))
			step(nil)
			require.True(t, liveBudgetInstance(t, helper, instance).Status.RestartBudgetExhausted)
		})
	}
}

// TestGangReplacementDeletesTargetRevisionPodsToo covers a mixed-revision
// state: a live trigger revalidation selects every desired member, including
// one already at the target revision, and all of them drain before creation.
func TestGangReplacementDeletesTargetRevisionPodsToo(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = nil
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision = old.Name
	instance.Status.UpdateRevision = target.Name
	pods[0].Labels[constants.RoleInstanceNameLabelKey] = instance.Name
	pods[1].Labels[constants.RoleInstanceNameLabelKey] = instance.Name
	pods[0].Labels[apps.ControllerRevisionHashLabelKey] = "1"
	pods[1].Labels[apps.ControllerRevisionHashLabelKey] = "0"
	var creates int
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return cl.Create(ctx, obj, opts...)
			}
			obj.SetUID(types.UID("new-" + obj.GetName()))
			creates++
			return cl.Create(ctx, obj, opts...)
		},
	})
	livePods := func() []*v1.Pod {
		current, err := helper.listBudgetPods(ctx, instance)
		require.NoError(t, err)
		return current
	}
	step := func() {
		control := New(c, c, record.NewFakeRecorder(32), nil)
		live := liveBudgetInstance(t, helper, instance)
		current, err := helper.listBudgetPods(ctx, live)
		require.NoError(t, err)
		_, _, err = control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, current, nil)
		require.NoError(t, err)
	}

	step() // commit selection of both members
	plan := gangPlanOf(t, helper, instance)
	require.NotNil(t, plan)
	require.Len(t, plan.Members, 2)
	step() // drain both
	require.Empty(t, livePods())
	require.Zero(t, creates)
	if gangPlanOf(t, helper, instance) != nil && gangPlanOf(t, helper, instance).Phase == workloadsv1alpha2.GangReplacementPhaseDeleting {
		step()
	}
	require.Equal(t, 2, creates)
	step()
	require.Nil(t, gangPlanOf(t, helper, instance))
	for _, pod := range livePods() {
		require.Equal(t, "1", pod.Labels[apps.ControllerRevisionHashLabelKey])
	}
}

// TestGangReplacementRetryKeepsNewSameNamePod covers N1: a retry of the delete
// phase must drain only the selected UIDs. A same-name Pod that appeared with
// a new UID is never deleted.
func TestGangReplacementRetryKeepsNewSameNamePod(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = nil
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision = old.Name
	instance.Status.UpdateRevision = target.Name
	for _, pod := range pods {
		pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "0"
	}
	injected := errors.New("second DELETE failed")
	failName := pods[1].Name
	fail := true
	var creates int
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*v1.Pod); ok && fail && obj.GetName() == failName {
				fail = false
				return injected
			}
			return cl.Delete(ctx, obj, opts...)
		},
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return cl.Create(ctx, obj, opts...)
			}
			if obj.GetUID() == "" {
				obj.SetUID(types.UID("new-" + obj.GetName()))
			}
			creates++
			return cl.Create(ctx, obj, opts...)
		},
	})
	livePods := func() []*v1.Pod {
		current, err := helper.listBudgetPods(ctx, instance)
		require.NoError(t, err)
		return current
	}
	step := func(wantErr error) {
		control := New(c, c, record.NewFakeRecorder(32), nil)
		live := liveBudgetInstance(t, helper, instance)
		current, err := helper.listBudgetPods(ctx, live)
		require.NoError(t, err)
		_, _, err = control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, current, nil)
		require.ErrorIs(t, err, wantErr)
	}

	step(nil) // commit selection
	require.NoError(t, c.Delete(ctx, pods[0]))
	step(injected) // deleting the remaining selected pod fails

	// A new same-name Pod at the target revision appears for the drained slot.
	replacement := pods[0].DeepCopy()
	replacement.Name = pods[0].Name
	replacement.UID = "new-pod-0"
	replacement.ResourceVersion = ""
	replacement.Labels[apps.ControllerRevisionHashLabelKey] = "1"
	require.NoError(t, c.Create(ctx, replacement))
	creates = 0 // the test-created Pod is not a controller replacement

	step(nil) // only the still-selected pod[1] is deleted
	current := livePods()
	require.Len(t, current, 1)
	require.Equal(t, types.UID("new-pod-0"), current[0].UID)
	require.Equal(t, pods[0].Name, current[0].Name)

	for i := 0; i < 3; i++ {
		step(nil)
		if gangPlanOf(t, helper, instance) == nil {
			break
		}
	}
	require.Nil(t, gangPlanOf(t, helper, instance))
	require.Equal(t, 1, creates, "only the missing slot was created")
	current = livePods()
	require.Len(t, current, 2)
	for _, pod := range current {
		require.Equal(t, "1", pod.Labels[apps.ControllerRevisionHashLabelKey])
		if pod.Name == pods[0].Name {
			require.Equal(t, types.UID("new-pod-0"), pod.UID, "the new same-name Pod was left untouched")
		}
	}
}

// TestGangReplacementRollbackKeepsDeleting verifies a committed deletion keeps
// draining selected UIDs even after the target rolls back to the old revision
// (where the selected Pod's revision matches the new target).
func TestGangReplacementRollbackKeepsDeleting(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = nil
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision = old.Name
	instance.Status.UpdateRevision = target.Name
	for _, pod := range pods {
		pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "0"
	}
	injected := errors.New("second DELETE failed")
	failName := pods[1].Name
	fail := true
	var creates int
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*v1.Pod); ok && fail && obj.GetName() == failName {
				fail = false
				return injected
			}
			return cl.Delete(ctx, obj, opts...)
		},
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return cl.Create(ctx, obj, opts...)
			}
			obj.SetUID(types.UID("new-" + obj.GetName()))
			creates++
			return cl.Create(ctx, obj, opts...)
		},
	})
	livePods := func() []*v1.Pod {
		current, err := helper.listBudgetPods(ctx, instance)
		require.NoError(t, err)
		return current
	}
	step := func(revision *apps.ControllerRevision, wantErr error) {
		control := New(c, c, record.NewFakeRecorder(32), nil)
		live := liveBudgetInstance(t, helper, instance)
		current, err := helper.listBudgetPods(ctx, live)
		require.NoError(t, err)
		_, _, err = control.Scale(ctx, live, target, revision, []*apps.ControllerRevision{old, target}, current, nil)
		require.ErrorIs(t, err, wantErr)
	}

	step(target, nil) // commit
	require.NoError(t, c.Delete(ctx, pods[0]))
	step(target, injected) // deleting pod[1] fails; its member entry is retained
	remaining := livePods()
	require.Len(t, remaining, 1)
	require.Equal(t, pods[1].UID, remaining[0].UID)
	require.Equal(t, "0", remaining[0].Labels[apps.ControllerRevisionHashLabelKey])

	// Roll back to the old revision: the remaining selected Pod matches the
	// target revision but must still drain before replacement creation.
	step(old, nil)
	require.Empty(t, livePods())
	require.Zero(t, creates)
	for i := 0; i < 2; i++ {
		step(old, nil)
	}
	require.Equal(t, 2, creates)
	step(old, nil)
	require.Nil(t, gangPlanOf(t, helper, instance))
	for _, pod := range livePods() {
		require.Equal(t, types.UID("new-"+pod.Name), pod.UID)
		require.Equal(t, "0", pod.Labels[apps.ControllerRevisionHashLabelKey])
	}
}

// TestGangReplacementDeletingRecordsBindings verifies node bindings are rebuilt
// from live members before the delete phase removes them.
func TestGangReplacementDeletingRecordsBindings(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{
		constants.RoleInstanceGangSchedulingAnnotationKey: "true",
		constants.RoleInplaceSchedulingAnnotationKey:      constants.InplaceSchedulingRequired,
	}
	instance.Labels = map[string]string{
		constants.RBGOwnerUIDLabelKey: "group",
		constants.RoleNameLabelKey:    "worker",
	}
	instance.Spec.RestartPolicyConfig = nil
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision = old.Name
	instance.Status.UpdateRevision = target.Name
	for _, pod := range pods {
		pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "0"
	}
	pods[0].Spec.NodeName = "node-a"
	pods[0].Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{})
	step := func(store *NodeBindingStore) {
		control := New(c, c, record.NewFakeRecorder(32), store)
		live := liveBudgetInstance(t, helper, instance)
		current, err := helper.listBudgetPods(ctx, live)
		require.NoError(t, err)
		_, _, err = control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, current, nil)
		require.NoError(t, err)
	}

	step(NewNodeBindingStore()) // commit
	store := NewNodeBindingStore()
	step(store) // delete pass with fresh store
	require.True(t, store.Load(buildKey(resolveGranularity(instance), instance, pods[0])).Has("node-a"))
}

// TestGangReplacementScaleInBudget covers N3: a scaled-in excess Pod that is
// held Terminating must not suppress restart budget checks for a desired member.
func TestGangReplacementScaleInBudget(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		ActivateAfter:    workloadsv1alpha2.RestartPolicyActivateAfterCreated,
		MaxGroupRestarts: ptr.To[int32](0),
	}
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision = old.Name
	instance.Status.UpdateRevision = target.Name
	for _, pod := range pods {
		pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "0"
	}
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return cl.Create(ctx, obj, opts...)
			}
			obj.SetUID(types.UID("new-" + obj.GetName()))
			return cl.Create(ctx, obj, opts...)
		},
	})
	livePods := func() []*v1.Pod {
		current, err := helper.listBudgetPods(ctx, instance)
		require.NoError(t, err)
		return current
	}
	step := func() {
		control := New(c, c, record.NewFakeRecorder(32), nil)
		live := liveBudgetInstance(t, helper, instance)
		current, err := helper.listBudgetPods(ctx, live)
		require.NoError(t, err)
		var active, inactive []*v1.Pod
		for _, pod := range current {
			if pod.DeletionTimestamp != nil {
				inactive = append(inactive, pod)
			} else {
				active = append(active, pod)
			}
		}
		_, _, err = control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, active, inactive)
		require.NoError(t, err)
	}

	step() // commit plan for both members
	// Hold the excess ordinal 1 before shrinking the topology to one.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[1]), pods[1]))
	pods[1].Finalizers = []string{"test.rbg.io/hold"}
	require.NoError(t, c.Update(ctx, pods[1]))
	require.NoError(t, c.Delete(ctx, pods[1]))
	live := liveBudgetInstance(t, helper, instance)
	live.Spec.Components[0].Size = ptr.To[int32](1)
	require.NoError(t, c.Update(ctx, live))

	for i := 0; i < 6; i++ {
		step()
	}
	// The desired replacement is ready at the target revision while ordinal 1
	// is still held Terminating.
	pod0 := &v1.Pod{}
	for _, pod := range livePods() {
		if pod.Name == pods[0].Name {
			pod0 = pod
		}
	}
	require.NotEmpty(t, pod0.Name)
	require.Equal(t, types.UID("new-"+pods[0].Name), pod0.UID)
	require.Nil(t, gangPlanOf(t, helper, instance))
	require.False(t, liveBudgetInstance(t, helper, instance).Status.RestartBudgetExhausted)

	// Failure of the desired replacement must now exhaust the zero budget even
	// though the marked excess Pod is still held.
	live = liveBudgetInstance(t, helper, instance)
	live.Status.CurrentRevision = target.Name
	live.Status.UpdateRevision = target.Name
	live.Status.ObservedGeneration = instance.Generation
	live.Status.LastReadyGeneration = instance.Generation
	require.NoError(t, c.Status().Update(ctx, live))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod0), pod0))
	pod0.Status.Phase = v1.PodFailed
	require.NoError(t, c.Status().Update(ctx, pod0))
	step()
	require.True(t, liveBudgetInstance(t, helper, instance).Status.RestartBudgetExhausted)
}

// TestGangReplacementGangDisabledRollback covers N5: a committed plan keeps
// draining and recreating even if the gang scheduling annotation is removed.
func TestGangReplacementGangDisabledRollback(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = nil
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision = old.Name
	instance.Status.UpdateRevision = target.Name
	for _, pod := range pods {
		pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "0"
	}
	var creates int
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return cl.Create(ctx, obj, opts...)
			}
			obj.SetUID(types.UID("new-" + obj.GetName()))
			creates++
			return cl.Create(ctx, obj, opts...)
		},
	})
	livePods := func() []*v1.Pod {
		current, err := helper.listBudgetPods(ctx, instance)
		require.NoError(t, err)
		return current
	}
	step := func(revision *apps.ControllerRevision) {
		control := New(c, c, record.NewFakeRecorder(32), nil)
		live := liveBudgetInstance(t, helper, instance)
		current, err := helper.listBudgetPods(ctx, live)
		require.NoError(t, err)
		_, _, err = control.Scale(ctx, live, target, revision, []*apps.ControllerRevision{old, target}, current, nil)
		require.NoError(t, err)
	}

	step(target) // commit
	require.NotNil(t, gangPlanOf(t, helper, instance))
	// Remove the gang annotation and roll back to the old revision while the
	// plan is committed.
	live := liveBudgetInstance(t, helper, instance)
	delete(live.Annotations, constants.RoleInstanceGangSchedulingAnnotationKey)
	require.NoError(t, c.Update(ctx, live))
	for i := 0; i < 3; i++ {
		step(old)
	}
	require.Equal(t, 2, creates)
	for _, pod := range livePods() {
		require.Equal(t, types.UID("new-"+pod.Name), pod.UID)
		require.Equal(t, "0", pod.Labels[apps.ControllerRevisionHashLabelKey])
	}
	step(old)
	require.Nil(t, gangPlanOf(t, helper, instance))
}

// TestGangReplacementStaleTriggerNotCommitted covers N1's stale-trigger path:
// the cached trigger Pod has already been replaced with a Pod at the target
// revision, so the live revalidation refuses to commit a batch.
func TestGangReplacementStaleTriggerNotCommitted(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = nil
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision = old.Name
	instance.Status.UpdateRevision = target.Name
	// Live Pods are already at the target revision.
	for _, pod := range pods {
		pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "1"
	}
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{})
	// The cached snapshot still shows the old-revision trigger Pods.
	stale := make([]*v1.Pod, 0, len(pods))
	for _, pod := range pods {
		copied := pod.DeepCopy()
		copied.Labels[apps.ControllerRevisionHashLabelKey] = "0"
		stale = append(stale, copied)
	}
	control := New(c, c, record.NewFakeRecorder(32), nil)
	live := liveBudgetInstance(t, helper, instance)
	_, _, err := control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, stale, nil)
	require.NoError(t, err)
	require.Nil(t, gangPlanOf(t, helper, instance), "stale trigger must not commit a batch")
	require.Len(t, livePodsForTest(t, ctx, helper, instance), 2)
}

func livePodsForTest(t *testing.T, ctx context.Context, helper *realControl, instance *workloadsv1alpha2.RoleInstance) []*v1.Pod {
	t.Helper()
	current, err := helper.listBudgetPods(ctx, instance)
	require.NoError(t, err)
	return current
}

// TestGangReplacementTemplateLabelIgnored covers N6: a component template can
// carry the old controller-owned label without triggering any replacement,
// because the replacement decision no longer reads Pod labels.
func TestGangReplacementTemplateLabelIgnored(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = nil
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision, instance.Status.UpdateRevision = target.Name, target.Name
	for _, pod := range pods {
		pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "1"
		pod.Labels["rbg.workloads.x-k8s.io/pod-gang-delete"] = "true"
	}
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{})
	control := New(c, c, record.NewFakeRecorder(32), nil)
	live := liveBudgetInstance(t, helper, instance)
	handled, _, err := control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, pods, nil)
	require.NoError(t, err)
	require.False(t, handled)
	require.Nil(t, liveBudgetInstance(t, helper, instance).Status.GangReplacement)
	current := livePodsForTest(t, ctx, helper, instance)
	require.Len(t, current, 2)
	for i := range current {
		require.Equal(t, pods[i].UID, current[i].UID)
	}
}

// TestGangReplacementDiscoversLivePlanWithStaleInstance covers a cached
// RoleInstance that predates a committed Deleting plan while its Pod list
// matches the API: the live plan must be discovered before ordinary scaling
// can partially refill around a selected member.
func TestGangReplacementDiscoversLivePlanWithStaleInstance(t *testing.T) {
	for _, freshInstance := range []bool{false, true} {
		t.Run(fmt.Sprintf("fresh=%t", freshInstance), func(t *testing.T) {
			ctx := context.Background()
			instance, pods := restartScaleFixture()
			instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			instance.Spec.RestartPolicyConfig = nil
			instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
			target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
			instance.Status.CurrentRevision, instance.Status.UpdateRevision = target.Name, target.Name
			selected := pods[1]
			selected.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
			selected.Labels[apps.ControllerRevisionHashLabelKey] = "1"
			instance.Status.GangReplacement = &workloadsv1alpha2.GangReplacementStatus{
				Phase: workloadsv1alpha2.GangReplacementPhaseDeleting,
				Members: map[string]string{
					pods[0].Name:  string(pods[0].UID), // already gone
					selected.Name: string(selected.UID),
				},
			}
			cached := instance.DeepCopy()
			if !freshInstance {
				cached.Status.GangReplacement = nil
			}
			var deletes []types.UID
			creates := 0
			c, helper := restartScaleClient(t, instance, []*v1.Pod{selected}, interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*v1.Pod); ok {
						options := (&client.DeleteOptions{}).ApplyOptions(opts)
						require.NotNil(t, options.Preconditions)
						deletes = append(deletes, *options.Preconditions.UID)
					}
					return cl.Delete(ctx, obj, opts...)
				},
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*v1.Pod); ok {
						creates++
						obj.SetUID(types.UID("new-" + obj.GetName()))
					}
					return cl.Create(ctx, obj, opts...)
				},
			})
			control := New(c, c, record.NewFakeRecorder(32), nil)
			handled, delay, err := control.Scale(ctx, cached, target, target, []*apps.ControllerRevision{old, target}, []*v1.Pod{selected}, nil)
			require.NoError(t, err)
			require.True(t, handled)
			require.Positive(t, delay)
			require.Equal(t, []types.UID{selected.UID}, deletes)
			require.Zero(t, creates, "the selected sibling must drain before any refill")
			require.Empty(t, livePodsForTest(t, ctx, helper, instance))
			plan := gangPlanOf(t, helper, instance)
			require.NotNil(t, plan)
			require.Equal(t, workloadsv1alpha2.GangReplacementPhaseDeleting, plan.Phase)
		})
	}
}

// TestGangReplacementStaleGenerationDuringCommit covers A -> B -> A between
// the cached decision and each live RI read in the commit path: the stale
// decision must be rejected and the rolled-back A Pods must keep their UIDs.
func TestGangReplacementStaleGenerationDuringCommit(t *testing.T) {
	for _, staleAt := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("get-%d", staleAt), func(t *testing.T) {
			ctx := context.Background()
			instance, pods := restartScaleFixture()
			instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			instance.Spec.RestartPolicyConfig = nil
			instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			instance.Generation = 2
			old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
			target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
			instance.Status.CurrentRevision = old.Name
			instance.Status.UpdateRevision = target.Name
			for _, pod := range pods {
				pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
				pod.Labels[apps.ControllerRevisionHashLabelKey] = "0"
			}
			cached := instance.DeepCopy()
			rolledBack := instance.DeepCopy()
			rolledBack.Generation = 3
			rolledBack.Status.CurrentRevision, rolledBack.Status.UpdateRevision = old.Name, old.Name
			gets, deletes := 0, 0
			c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*workloadsv1alpha2.RoleInstance); ok {
						gets++
						if gets == staleAt {
							rolledBack.DeepCopyInto(obj.(*workloadsv1alpha2.RoleInstance))
							return nil
						}
					}
					return cl.Get(ctx, key, obj, opts...)
				},
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*v1.Pod); ok {
						deletes++
					}
					return cl.Delete(ctx, obj, opts...)
				},
			})
			control := New(c, c, record.NewFakeRecorder(32), nil)
			handled, delay, err := control.Scale(ctx, cached, old, target, []*apps.ControllerRevision{old, target}, pods, nil)
			require.NoError(t, err)
			require.True(t, handled)
			require.Positive(t, delay)
			require.Zero(t, deletes)
			require.Nil(t, liveBudgetInstance(t, helper, instance).Status.GangReplacement)
			current := livePodsForTest(t, ctx, helper, instance)
			require.Len(t, current, 2)
			uids := map[string]types.UID{}
			for _, pod := range current {
				uids[pod.Name] = pod.UID
			}
			for _, pod := range pods {
				require.Equal(t, pod.UID, uids[pod.Name], "rolled-back A Pods keep their UIDs")
			}
		})
	}
}

// TestGangReplacementStaleGenerationNotCommitted covers a cached RoleInstance
// whose generation was superseded while the reconcile computed its target
// revisions: no plan may be committed against the old intent.
func TestGangReplacementStaleGenerationNotCommitted(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = nil
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision = old.Name
	instance.Status.UpdateRevision = target.Name
	for _, pod := range pods {
		pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "0"
	}
	stale := instance.DeepCopy()
	deletes := 0
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := cl.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if ri, ok := obj.(*workloadsv1alpha2.RoleInstance); ok {
				ri.Generation = stale.Generation + 1
			}
			return nil
		},
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deletes++
			return cl.Delete(ctx, obj, opts...)
		},
	})
	control := New(c, c, record.NewFakeRecorder(32), nil)
	handled, delay, err := control.Scale(ctx, stale, target, target, []*apps.ControllerRevision{old, target}, pods, nil)
	require.NoError(t, err)
	require.True(t, handled, "a superseded generation must requeue instead of acting")
	require.Positive(t, delay)
	require.Zero(t, deletes)
	require.Nil(t, liveBudgetInstance(t, helper, instance).Status.GangReplacement)
}

// TestGangReplacementWaitsForCacheAfterUIDChange covers a retry where a
// selected Pod is replaced by a same-name Pod with a new UID at the target
// revision while the Pod cache still holds the old incarnation: the transition
// must wait for the cache instead of falling through to the ordinary update
// path with stale Pod identities.
func TestGangReplacementWaitsForCacheAfterUIDChange(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = nil
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision = old.Name
	instance.Status.UpdateRevision = target.Name
	for _, pod := range pods {
		pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "0"
	}
	var creates int
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return cl.Create(ctx, obj, opts...)
			}
			if obj.GetUID() == "" {
				obj.SetUID(types.UID("new-" + obj.GetName()))
			}
			creates++
			return cl.Create(ctx, obj, opts...)
		},
	})
	livePods := func() []*v1.Pod {
		current, err := helper.listBudgetPods(ctx, instance)
		require.NoError(t, err)
		return current
	}
	step := func(cached []*v1.Pod) (bool, time.Duration, error) {
		control := New(c, c, record.NewFakeRecorder(32), nil)
		live := liveBudgetInstance(t, helper, instance)
		var active, inactive []*v1.Pod
		for _, pod := range cached {
			if pod.DeletionTimestamp != nil {
				inactive = append(inactive, pod)
			} else {
				active = append(active, pod)
			}
		}
		return control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, active, inactive)
	}

	handled, _, err := step(livePods())
	require.NoError(t, err)
	require.True(t, handled)
	require.NotNil(t, gangPlanOf(t, helper, instance))

	// Delete the first selected Pod and recreate the same name with a new UID
	// at the target revision; the cache passed to Scale still has the old one.
	stale := []*v1.Pod{pods[0].DeepCopy(), pods[1].DeepCopy()}
	require.NoError(t, c.Delete(ctx, pods[0]))
	replacement := pods[0].DeepCopy()
	replacement.UID = "replacement-0"
	replacement.ResourceVersion = ""
	replacement.Labels[apps.ControllerRevisionHashLabelKey] = "1"
	require.NoError(t, c.Create(ctx, replacement))
	creates = 0

	handled, _, err = step(stale)
	require.NoError(t, err)
	require.True(t, handled)
	remaining := livePods()
	require.Len(t, remaining, 1)
	require.Equal(t, types.UID("replacement-0"), remaining[0].UID)
	require.Equal(t, workloadsv1alpha2.GangReplacementPhaseDeleting, gangPlanOf(t, helper, instance).Phase)

	handled, delay, err := step(stale)
	require.NoError(t, err)
	require.True(t, handled, "a stale cached Pod incarnation must hold the reconcile")
	require.Positive(t, delay)
	require.Equal(t, workloadsv1alpha2.GangReplacementPhaseCreating, gangPlanOf(t, helper, instance).Phase)
	require.Zero(t, creates)

	_, _, err = step(livePods())
	require.NoError(t, err)
	if creates == 0 {
		_, _, err = step(livePods())
		require.NoError(t, err)
	}
	require.Equal(t, 1, creates)
	var kept *v1.Pod
	for _, pod := range livePods() {
		if pod.Name == pods[0].Name {
			kept = pod
		}
	}
	require.NotNil(t, kept)
	require.Equal(t, types.UID("replacement-0"), kept.UID)
	if gangPlanOf(t, helper, instance) != nil {
		_, _, err = step(livePods())
		require.NoError(t, err)
	}
	require.Nil(t, gangPlanOf(t, helper, instance))
	require.Len(t, livePods(), 2)
	for _, pod := range livePods() {
		require.Equal(t, "1", pod.Labels[apps.ControllerRevisionHashLabelKey])
	}
}

// TestGangReplacementCreatingWaitsForTerminatingReplacement covers a
// replacement Pod that receives a deletion timestamp before the plan clears:
// the Creating phase must persist until a live replacement exists in the slot.
func TestGangReplacementCreatingWaitsForTerminatingReplacement(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = nil
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance.Status.CurrentRevision = old.Name
	instance.Status.UpdateRevision = target.Name
	for _, pod := range pods {
		pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "0"
	}
	var creates int
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return cl.Create(ctx, obj, opts...)
			}
			obj.SetUID(types.UID("new-" + obj.GetName() + fmt.Sprintf("-%d", creates)))
			creates++
			return cl.Create(ctx, obj, opts...)
		},
	})
	livePods := func() []*v1.Pod {
		current, err := helper.listBudgetPods(ctx, instance)
		require.NoError(t, err)
		return current
	}
	step := func() (bool, time.Duration, error) {
		control := New(c, c, record.NewFakeRecorder(32), nil)
		live := liveBudgetInstance(t, helper, instance)
		var active, inactive []*v1.Pod
		for _, pod := range livePods() {
			if pod.DeletionTimestamp != nil {
				inactive = append(inactive, pod)
			} else {
				active = append(active, pod)
			}
		}
		return control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, active, inactive)
	}

	_, _, err := step()
	require.NoError(t, err) // commit plan
	_, _, err = step()
	require.NoError(t, err) // drain selected Pods
	require.Empty(t, livePods())
	if _, _, err = step(); creates == 0 && err == nil {
		_, _, err = step()
	}
	require.NoError(t, err)
	require.Len(t, livePods(), 2)
	require.Equal(t, workloadsv1alpha2.GangReplacementPhaseCreating, gangPlanOf(t, helper, instance).Phase)

	// Hold one replacement Terminating: it still occupies the slot name at the
	// target revision but must not satisfy creation.
	held := livePods()[0]
	liveHeld := &v1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(held), liveHeld))
	liveHeld.Finalizers = []string{"test.rbg.io/hold"}
	require.NoError(t, c.Update(ctx, liveHeld))
	require.NoError(t, c.Delete(ctx, liveHeld))
	_, delay, err := step()
	require.NoError(t, err)
	require.Positive(t, delay)
	require.NotNil(t, gangPlanOf(t, helper, instance))
	require.Equal(t, workloadsv1alpha2.GangReplacementPhaseCreating, gangPlanOf(t, helper, instance).Phase)

	// Release the finalizer and let the slot refill before the plan clears.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(held), liveHeld))
	liveHeld.Finalizers = nil
	require.NoError(t, c.Update(ctx, liveHeld))
	for i := 0; i < 3 && creates < 3; i++ {
		_, _, err = step()
		require.NoError(t, err)
	}
	require.Equal(t, 3, creates)
	if gangPlanOf(t, helper, instance) != nil {
		_, _, err = step()
		require.NoError(t, err)
	}
	require.Nil(t, gangPlanOf(t, helper, instance))
	require.Len(t, livePods(), 2)
	for _, pod := range livePods() {
		require.Equal(t, "1", pod.Labels[apps.ControllerRevisionHashLabelKey])
	}
}
