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
	"encoding/json"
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

func TestPlannedGangRecovery(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("delete-%d", failAt), func(t *testing.T) {
			ctx := context.Background()
			instance, pods := restartScaleFixture()
			instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			instance.Spec.RestartPolicyConfig.MaxGroupRestarts = ptr.To[int32](0)
			instance.Status.LastReadyGeneration = instance.Generation
			instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
			target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
			for i, pod := range pods {
				pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
				pod.Labels[apps.ControllerRevisionHashLabelKey] = fmt.Sprint(i)
			}
			injected := errors.New("injected DELETE failure")
			deletes := 0
			c, helper := restartScaleClient(t, instance, pods, interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					options := (&client.DeleteOptions{}).ApplyOptions(opts)
					require.NotNil(t, options.Preconditions)
					require.Equal(t, obj.GetUID(), *options.Preconditions.UID)
					if deletes == failAt {
						return injected
					}
					return cl.Delete(ctx, obj, opts...)
				},
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					obj.SetUID(types.UID("new-" + obj.GetName()))
					return cl.Create(ctx, obj, opts...)
				},
			})
			// Construct a new controller and reload the RI on every pass.
			step := func() error {
				control := New(c, c, record.NewFakeRecorder(32), nil)
				live := liveBudgetInstance(t, helper, instance)
				current, err := helper.listBudgetPods(ctx, live)
				require.NoError(t, err)
				handled, _, err := control.Scale(ctx, live, target, target, []*apps.ControllerRevision{old, target}, current, nil)
				require.True(t, handled)
				return err
			}
			require.NoError(t, step())
			require.Zero(t, deletes, "persist intent before issuing DELETE")
			require.ErrorIs(t, step(), injected)
			current, err := helper.listBudgetPods(ctx, instance)
			require.NoError(t, err)
			require.Len(t, current, 3-failAt)
			for _, p := range current {
				// Remove the original trigger before retrying.
				p.Labels[apps.ControllerRevisionHashLabelKey] = "1"
				if failAt == 1 && p.Name == pods[0].Name {
					p.Finalizers = []string{"test.rbg.io/hold"}
				}
				require.NoError(t, c.Update(ctx, p))
			}
			if failAt == 2 {
				replacement := pods[0].DeepCopy()
				if current[0].Name == replacement.Name {
					replacement = pods[1].DeepCopy()
				}
				replacement.ResourceVersion = ""
				replacement.Labels[apps.ControllerRevisionHashLabelKey] = "1"
				require.NoError(t, c.Create(ctx, replacement))
			}
			require.NoError(t, step())
			require.Equal(t, 3, deletes)
			if failAt == 1 {
				require.NoError(t, step())
				held, err := helper.listBudgetPods(ctx, instance)
				require.NoError(t, err)
				require.Len(t, held, 1, "no replacement until the last old UID disappears")
				require.NotNil(t, held[0].DeletionTimestamp)
				held[0].Finalizers = nil
				require.NoError(t, c.Update(ctx, held[0]))
			}
			require.NoError(t, step())
			require.NoError(t, step())
			current, err = helper.listBudgetPods(ctx, instance)
			require.NoError(t, err)
			require.Len(t, current, 2)
			for _, p := range current {
				require.Equal(t, types.UID("new-"+p.Name), p.UID)
			}
			live := liveBudgetInstance(t, helper, instance)
			require.Equal(t, instance.Annotations, live.Annotations)
			require.Zero(t, live.Status.RestartCount)
			require.Zero(t, live.Status.GroupRestartCount)
			require.False(t, live.Status.RestartBudgetExhausted)
			require.Equal(t, 3, deletes)
			current[0].Status.Phase = v1.PodFailed
			require.NoError(t, c.Status().Update(ctx, current[0]))
			require.NoError(t, step())
			require.True(t, liveBudgetInstance(t, helper, instance).Status.RestartBudgetExhausted)
		})
	}
}

func TestGangReplacementResume(t *testing.T) {
	ctx := context.Background()
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-0"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	for _, scenario := range []string{"rollback", "loss during drain", "failed sibling read", "scale-in", "bindings", "stale snapshot"} {
		t.Run(scenario, func(t *testing.T) {
			instance, pods := restartScaleFixture()
			instance.Spec.RestartPolicyConfig.MaxGroupRestarts = ptr.To[int32](0)
			instance.Status.LastReadyGeneration = instance.Generation
			instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			instance.Labels = map[string]string{constants.RBGOwnerUIDLabelKey: "group", constants.RoleNameLabelKey: "worker"}
			plan := make(map[string]types.UID)
			for _, p := range pods {
				plan[p.Name] = p.UID
				p.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
				p.Labels[apps.ControllerRevisionHashLabelKey] = "1"
			}
			raw, err := json.Marshal(plan)
			require.NoError(t, err)
			instance.Annotations = map[string]string{
				constants.RoleInstanceGangSchedulingAnnotationKey: "true",
				gangReplacementKey: string(raw),
			}
			first, second := pods[0], pods[1]
			var initial []*v1.Pod
			switch scenario {
			case "rollback":
				first.UID = "partial-refill"
				initial = pods[:1]
			case "scale-in":
				instance.Spec.Components[0].Size = ptr.To[int32](1)
				instance.Spec.RestartPolicyConfig = nil
				second.Finalizers = []string{"test.rbg.io/hold"}
				initial = pods
			case "loss during drain", "failed sibling read":
				first.UID = "replacement"
				second.Finalizers = []string{"test.rbg.io/hold"}
				initial = pods
			case "bindings":
				instance.Annotations[constants.RoleInplaceSchedulingAnnotationKey] = constants.InplaceSchedulingRequired
				first.Spec.NodeName = "node-a"
				first.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
				initial = pods[:1]
			}
			failRead := scenario == "failed sibling read"
			injected := errors.New("sibling GET failed")
			c, helper := restartScaleClient(t, instance, initial, interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if failRead && key.Name == second.Name {
						return injected
					}
					return cl.Get(ctx, key, obj, opts...)
				},
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					obj.SetUID(types.UID("new-" + obj.GetName()))
					return cl.Create(ctx, obj, opts...)
				},
			})
			list := func() []*v1.Pod {
				current, err := helper.listBudgetPods(ctx, instance)
				require.NoError(t, err)
				return current
			}
			step := func(rev *apps.ControllerRevision, snapshot []*v1.Pod) *NodeBindingStore {
				store := NewNodeBindingStore()
				control := New(c, c, record.NewFakeRecorder(32), store)
				live := liveBudgetInstance(t, helper, instance)
				var active, inactive []*v1.Pod
				for _, p := range snapshot {
					if p.DeletionTimestamp != nil {
						inactive = append(inactive, p)
					} else {
						active = append(active, p)
					}
				}
				_, _, err := control.Scale(ctx, live, target, rev, []*apps.ControllerRevision{old, target}, active, inactive)
				if failRead {
					require.ErrorIs(t, err, injected)
					failRead = false
				} else {
					require.NoError(t, err)
				}
				return store
			}
			switch scenario {
			case "rollback":
				step(target, list())
				step(old, list())
				members, err := GangReplacementMembers(liveBudgetInstance(t, helper, instance))
				require.NoError(t, err)
				require.Equal(t, map[string]types.UID{first.Name: first.UID, second.Name: second.UID}, members)
				step(old, list())
				require.Empty(t, list())
				step(old, list())
				require.Len(t, list(), 2)
				for _, p := range list() {
					require.Equal(t, "0", p.Labels[apps.ControllerRevisionHashLabelKey])
				}
			case "scale-in":
				step(target, list())
				held := list()
				require.Len(t, held, 1)
				require.Equal(t, second.UID, held[0].UID)
				require.NotNil(t, held[0].DeletionTimestamp)
				for i := 0; i < 3; i++ {
					step(target, list())
				}
				replacement := &v1.Pod{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(first), replacement))
				require.NotEqual(t, first.UID, replacement.UID)
				require.Empty(t, liveBudgetInstance(t, helper, instance).Annotations[gangReplacementKey])
			case "loss during drain", "failed sibling read":
				step(target, list())
				require.NoError(t, c.Delete(ctx, first))
				if scenario == "failed sibling read" {
					step(target, list())
				}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(second), second))
				require.NotNil(t, second.DeletionTimestamp)
				second.Finalizers = nil
				require.NoError(t, c.Update(ctx, second))
				step(target, list())
				require.True(t, liveBudgetInstance(t, helper, instance).Status.RestartBudgetExhausted)
			case "bindings":
				store := step(target, list())
				require.Empty(t, list())
				require.True(t, store.Load(buildKey(resolveGranularity(instance), instance, first)).Has("node-a"))
			case "stale snapshot":
				step(target, pods[:1])
				require.Empty(t, list())
				live := liveBudgetInstance(t, helper, instance)
				require.Equal(t, string(raw), live.Annotations[gangReplacementKey])
				require.False(t, live.Status.RestartBudgetExhausted)
				step(target, list())
				require.Len(t, list(), 2)
			}
		})
	}
}
