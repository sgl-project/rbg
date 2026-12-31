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

package statelessmode

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
)

func TestStatelessSchedulingProgress(t *testing.T) {
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "set", UID: "uid", Namespace: "default", Generation: 2,
			Annotations: map[string]string{constants.RoleInstancePatternKey: string(constants.StatelessPattern)}},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To[int32](2)},
	}
	set.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{
		{Name: "leader"}, {Name: "worker", Size: ptr.To[int32](3)},
	}
	instance := func(name string, scheduled int64) *workloadsv1alpha2.RoleInstance {
		return &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, UID: types.UID(name), Namespace: set.Namespace, Generation: 1,
				Labels:          map[string]string{constants.RoleInstanceOwnerLabelKey: string(set.UID)},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, utils.ControllerKind)},
			},
			Spec: set.Spec.RoleInstanceTemplate.RoleInstanceSpec,
			Status: workloadsv1alpha2.RoleInstanceStatus{
				ObservedGeneration: 1,
				SchedulingProgress: &workloadsv1alpha2.PodSchedulingProgress{ExpectedPods: 4, ScheduledPods: scheduled},
			},
		}
	}
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(set).WithObjects(set).Build()
	updater := newStatusUpdater(c, record.NewFakeRecorder(10))
	check := func(scheduled int64, instances ...*workloadsv1alpha2.RoleInstance) {
		t.Helper()
		status := &workloadsv1alpha2.RoleInstanceSetStatus{ObservedGeneration: set.Generation}
		require.NoError(t, updater.UpdateInstanceSetStatus(set, status, instances))
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(set), set))
		if scheduled < 0 {
			require.Nil(t, set.Status.SchedulingProgress)
			return
		}
		require.Equal(t, &workloadsv1alpha2.RoleInstanceSetSchedulingProgress{
			BatchID: roleinstanceset.SchedulingBatchID(set), ExpectedPods: 8, ScheduledPods: scheduled,
		}, set.Status.SchedulingProgress)
	}
	first, second := instance("first", 4), instance("second", 3)
	check(0)
	check(7, first, second)
	second.Status.SchedulingProgress.ScheduledPods++
	check(8, first, second) // Only the binding count changed.
	version := set.ResourceVersion
	check(8, first, second)
	require.Equal(t, version, set.ResourceVersion, "unchanged progress must not trigger another write")
	extra := instance("extra", 4)
	check(-1, first, second, extra) // No way to identify which member will leave.
	for _, mutate := range []func(*workloadsv1alpha2.RoleInstance){
		func(i *workloadsv1alpha2.RoleInstance) { i.OwnerReferences[0].UID = "foreign" },
		func(i *workloadsv1alpha2.RoleInstance) { delete(i.Labels, constants.RoleInstanceOwnerLabelKey) },
		func(i *workloadsv1alpha2.RoleInstance) { i.DeletionTimestamp = ptr.To(metav1.Now()) },
		func(i *workloadsv1alpha2.RoleInstance) { i.Labels[constants.RoleInstanceDeleteLabelKey] = "true" },
		func(i *workloadsv1alpha2.RoleInstance) {
			i.Labels[constants.RoleInstanceSetLifecycleStateKey] = string(constants.RoleInstanceLifecycleStatePreparingDelete)
		},
	} {
		leaving := extra.DeepCopy()
		mutate(leaving)
		check(4, first, leaving)
		check(8, first, second, leaving)
	}
	second.Status.SchedulingProgress.ScheduledPods++
	check(4, first, second)
	second.Status.SchedulingProgress.ExpectedPods++
	check(4, first, second)
	second.Status.SchedulingProgress = nil
	check(4, first, second)

	// A missing partition member can use a different template from the live set.
	set.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(1))
	first.Labels[apps.ControllerRevisionHashLabelKey] = "new"
	status := &workloadsv1alpha2.RoleInstanceSetStatus{CurrentRevision: "old", UpdateRevision: "new"}
	(&realStatusUpdater{}).calculateStatus(set, status, []*workloadsv1alpha2.RoleInstance{first})
	require.Nil(t, status.SchedulingProgress, "do not guess the old revision's Pod count")
	second.Labels[apps.ControllerRevisionHashLabelKey] = "old"
	second.Spec.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "leader"}}
	second.Status.SchedulingProgress = &workloadsv1alpha2.PodSchedulingProgress{ExpectedPods: 1, ScheduledPods: 1}
	status = &workloadsv1alpha2.RoleInstanceSetStatus{CurrentRevision: "old", UpdateRevision: "new"}
	(&realStatusUpdater{}).calculateStatus(set, status, []*workloadsv1alpha2.RoleInstance{first, second})
	require.Equal(t, &workloadsv1alpha2.RoleInstanceSetSchedulingProgress{
		BatchID: roleinstanceset.SchedulingBatchID(set), ExpectedPods: 5, ScheduledPods: 5,
	}, status.SchedulingProgress)
}

func TestStatusUpdateDropsStaleObservation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*workloadsv1alpha2.RoleInstanceSet)
	}{
		{"replacement", func(set *workloadsv1alpha2.RoleInstanceSet) {
			set.UID = "replacement"
			set.Generation = 1
		}},
		{"spec changed", func(set *workloadsv1alpha2.RoleInstanceSet) { set.Generation++ }},
		{"same target", func(*workloadsv1alpha2.RoleInstanceSet) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
			old := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
				Name: "set", Namespace: "default", UID: "original", Generation: 4,
			}}
			live := old.DeepCopy()
			tc.change(live)
			base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(old).WithObjects(live).Build()
			gets, updates := 0, 0
			// Mimic a stale read followed by a conflict and cache catch-up.
			c := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					gets++
					if gets == 1 {
						old.DeepCopyInto(obj.(*workloadsv1alpha2.RoleInstanceSet))
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					updates++
					if updates == 1 {
						return apierrors.NewConflict(workloadsv1alpha2.SchemeGroupVersion.WithResource("roleinstancesets").GroupResource(), obj.GetName(), errors.New("stale resource version"))
					}
					return c.SubResource(subresource).Update(ctx, obj, opts...)
				},
			})
			recorder := record.NewFakeRecorder(2)
			u := &realStatusUpdater{Client: c, recorder: recorder}
			status := &workloadsv1alpha2.RoleInstanceSetStatus{ObservedGeneration: old.Generation, Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
				Type: workloadsv1alpha2.RoleInstanceSetDegraded, Status: v1.ConditionTrue,
				Reason: "GroupRestartBudgetExceeded", ObservedGeneration: old.Generation,
			}}}
			require.NoError(t, u.updateStatus(old, status))
			require.Equal(t, 2, gets)
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(live), live))
			if tc.name == "same target" {
				require.Equal(t, *status, live.Status)
				require.Len(t, recorder.Events, 1)
				return
			}
			require.Equal(t, 1, updates, "do not retry a write against a different target")
			require.Empty(t, live.Status.Conditions)
			require.Empty(t, recorder.Events)
		})
	}
}

func TestStatusUpdatePreservesTransitionTimeOnConflict(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	earlier := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))
	later := metav1.NewTime(time.Now().Truncate(time.Second))

	old := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "default", UID: "original", Generation: 4},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{
			Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
				Type: workloadsv1alpha2.RoleInstanceSetDegraded, Status: v1.ConditionFalse,
				Reason: "AsExpected", LastTransitionTime: metav1.NewTime(earlier.Add(-time.Minute)),
			}},
		},
	}
	live := old.DeepCopy()
	live.Status.Conditions = []workloadsv1alpha2.RoleInstanceSetCondition{{
		Type: workloadsv1alpha2.RoleInstanceSetDegraded, Status: v1.ConditionTrue,
		Reason: "GroupRestartBudgetExceeded", Message: "ri-0",
		ObservedGeneration: live.Generation, LastTransitionTime: earlier,
	}}
	base := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(old).WithObjects(live).Build()
	gets, updates := 0, 0
	c := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			gets++
			if gets == 1 {
				old.DeepCopyInto(obj.(*workloadsv1alpha2.RoleInstanceSet))
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			updates++
			if updates == 1 {
				return apierrors.NewConflict(workloadsv1alpha2.SchemeGroupVersion.WithResource("roleinstancesets").GroupResource(), obj.GetName(), errors.New("stale resource version"))
			}
			return c.SubResource(subresource).Update(ctx, obj, opts...)
		},
	})
	recorder := record.NewFakeRecorder(2)
	u := &realStatusUpdater{Client: c, recorder: recorder}
	status := &workloadsv1alpha2.RoleInstanceSetStatus{
		ObservedGeneration: old.Generation,
		Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
			Type: workloadsv1alpha2.RoleInstanceSetDegraded, Status: v1.ConditionTrue,
			Reason: "GroupRestartBudgetExceeded", Message: "ri-0, ri-1",
			ObservedGeneration: old.Generation, LastTransitionTime: later,
		}},
	}
	require.NoError(t, u.updateStatus(old, status))
	require.Equal(t, 2, gets)
	require.Equal(t, 2, updates)
	require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(live), live))
	require.Len(t, live.Status.Conditions, 1)
	require.True(t, live.Status.Conditions[0].LastTransitionTime.Equal(&earlier), "expected persisted LastTransitionTime %v, got %v", earlier, live.Status.Conditions[0].LastTransitionTime)
	require.Equal(t, "ri-0, ri-1", live.Status.Conditions[0].Message)
	require.True(t, status.Conditions[0].LastTransitionTime.Equal(&later), "caller status must not be mutated in place")
	require.Empty(t, recorder.Events)
}
