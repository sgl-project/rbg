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

// TestGangReplacementDeletionPhase drives the delete-then-create phases of an
// update-triggered gang replacement through Scale: marking intent, retrying a
// failed DELETE, holding creation until every old Pod is gone, then creating
// the replacements at the target revision without spending the restart budget.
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
			// Construct a new controller and reload the RI on every pass.
			step := func(wantErr error) {
				control := New(c, c, record.NewFakeRecorder(32), nil)
				live := liveBudgetInstance(t, helper, instance)
				current, err := helper.listBudgetPods(ctx, live)
				require.NoError(t, err)
				handled, _, err := control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, current, nil)
				require.True(t, handled)
				require.ErrorIs(t, err, wantErr)
			}

			step(nil)
			require.Zero(t, deletes, "persist intent before issuing DELETE")
			for _, pod := range livePods() {
				require.True(t, HasPendingGangDelete(pod), "all desired Pods carry the pending-delete label")
			}

			if failAt > 0 {
				step(injected)
			}
			step(nil)
			require.Empty(t, livePods())
			require.Zero(t, creates, "no replacement until every old Pod is gone")

			step(nil)
			current := livePods()
			require.Len(t, current, 2)
			for _, pod := range current {
				require.Equal(t, types.UID("new-"+pod.Name), pod.UID)
				require.Equal(t, "1", pod.Labels[apps.ControllerRevisionHashLabelKey])
				require.False(t, HasPendingGangDelete(pod))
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

// TestGangReplacementDeletesTargetRevisionPodsToo covers a mixed-revision state:
// one member is already at the target revision, the other still old. Once the
// replacement is committed, every member is marked and deleted before creation.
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
		handled, _, err := control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, current, nil)
		require.True(t, handled)
		require.NoError(t, err)
	}

	step() // mark every desired member, including the target-revision one
	require.Len(t, livePods(), 2)
	for _, pod := range livePods() {
		require.True(t, HasPendingGangDelete(pod))
	}
	step() // delete both
	require.Empty(t, livePods())
	require.Zero(t, creates)
	step() // create both at target revision
	require.Equal(t, 2, creates)
	for _, pod := range livePods() {
		require.Equal(t, "1", pod.Labels[apps.ControllerRevisionHashLabelKey])
		require.False(t, HasPendingGangDelete(pod))
	}
}

// TestGangReplacementRollbackKeepsDeleting verifies that rolling the target back
// to the old revision does not cancel a committed deletion: a remaining marked
// Pod matches the rollback target revision but must still be deleted before
// the group is recreated.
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
		handled, _, err := control.Scale(ctx, live, target, revision, []*apps.ControllerRevision{old, target}, current, nil)
		require.True(t, handled)
		require.ErrorIs(t, err, wantErr)
	}

	step(target, nil) // mark
	step(target, injected)
	remaining := livePods()
	require.Len(t, remaining, 1)
	require.Equal(t, "0", remaining[0].Labels[apps.ControllerRevisionHashLabelKey])
	require.True(t, HasPendingGangDelete(remaining[0]))

	// Roll back to "revision-0": the remaining Pod matches that target revision
	// but is still marked for deletion, so it must drain before any creation.
	step(old, nil)
	require.Empty(t, livePods())
	require.Zero(t, creates)
	step(old, nil)
	require.Equal(t, 2, creates)
	for _, pod := range livePods() {
		require.Equal(t, types.UID("new-"+pod.Name), pod.UID)
		require.Equal(t, "0", pod.Labels[apps.ControllerRevisionHashLabelKey])
		require.False(t, HasPendingGangDelete(pod))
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
		handled, _, err := control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, current, nil)
		require.True(t, handled)
		require.NoError(t, err)
	}

	step(NewNodeBindingStore()) // mark
	store := NewNodeBindingStore()
	step(store) // delete pass, with a fresh binding store
	require.True(t, store.Load(buildKey(resolveGranularity(instance), instance, pods[0])).Has("node-a"))
}

// TestGangReplacementScaleInDuringDelete verifies that shrinking the desired
// topology during the delete phase still drains desired members and lets
// normal scale-in remove the excess Pod before replacements are created.
func TestGangReplacementScaleInDuringDelete(t *testing.T) {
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
		handled, _, err := control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, active, inactive)
		require.True(t, handled)
		require.NoError(t, err)
	}

	step() // mark both desired Pods
	live := liveBudgetInstance(t, helper, instance)
	live.Spec.Components[0].Size = ptr.To[int32](1)
	require.NoError(t, c.Update(ctx, live))
	step() // drain the desired member still marked for deletion
	step() // scale-in removes the excess member
	step() // create the replacement at the target revision
	current := livePods()
	require.Len(t, current, 1)
	require.Equal(t, types.UID("new-"+current[0].Name), current[0].UID)
	require.Equal(t, "1", current[0].Labels[apps.ControllerRevisionHashLabelKey])
	require.False(t, HasPendingGangDelete(current[0]))
}

// TestGangReplacementStaleSnapshotUsesLiveLabels verifies the delete phase is
// driven by the live API labels rather than a stale Pod snapshot.
func TestGangReplacementStaleSnapshotUsesLiveLabels(t *testing.T) {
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
	step := func(snapshot []*v1.Pod) {
		control := New(c, c, record.NewFakeRecorder(32), nil)
		live := liveBudgetInstance(t, helper, instance)
		if snapshot == nil {
			var err error
			snapshot, err = helper.listBudgetPods(ctx, live)
			require.NoError(t, err)
		}
		handled, _, err := control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, snapshot, nil)
		require.True(t, handled)
		require.NoError(t, err)
	}

	step(nil) // mark
	stale := make([]*v1.Pod, 0, len(pods))
	for _, pod := range pods {
		copied := pod.DeepCopy()
		delete(copied.Labels, constants.PodGangDeleteLabelKey)
		stale = append(stale, copied)
	}
	step(stale) // stale snapshot without labels; live API still has the marks
	require.Zero(t, creates)
	current, err := helper.listBudgetPods(ctx, instance)
	require.NoError(t, err)
	require.Empty(t, current)
	step(nil)
	require.Equal(t, 2, creates)
}

// TestGangReplacementPartialCreateRetries verifies a failed CREATE during the
// create phase leaves the replacement in progress: the next pass fills the
// remaining slot without spending the restart budget or reviving the delete
// mark.
func TestGangReplacementPartialCreateRetries(t *testing.T) {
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
	injected := errors.New("second CREATE failed")
	attempts, created := 0, 0
	c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return cl.Create(ctx, obj, opts...)
			}
			attempts++
			if attempts == 2 {
				return injected
			}
			obj.SetUID(types.UID("new-" + obj.GetName()))
			created++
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
		handled, _, err := control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, current, nil)
		require.True(t, handled)
		require.ErrorIs(t, err, wantErr)
	}

	step(nil) // mark
	step(nil) // delete both
	step(injected)
	require.Equal(t, 1, created)
	require.Len(t, livePods(), 1)
	require.True(t, liveBudgetInstance(t, helper, instance).Status.GroupRestartCount == 0)
	step(nil) // fill the remaining slot
	require.Equal(t, 2, created)
	current := livePods()
	require.Len(t, current, 2)
	for _, pod := range current {
		require.Equal(t, "1", pod.Labels[apps.ControllerRevisionHashLabelKey])
		require.False(t, HasPendingGangDelete(pod))
	}
	live := liveBudgetInstance(t, helper, instance)
	require.Zero(t, live.Status.RestartCount)
	require.Zero(t, live.Status.GroupRestartCount)
	require.False(t, live.Status.RestartBudgetExhausted)
}
