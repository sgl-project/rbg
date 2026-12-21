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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	api "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	discovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/inplaceupdate"
)

func TestReplacementOrdering(t *testing.T) {
	ctx := context.Background()
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new"}}
	revisions := []*apps.ControllerRevision{old, target}
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	fixture := func(t *testing.T, dependency string, gang bool) (*api.RoleInstance, *v1.Pod, *v1.Pod, *realControl) {
		ri := &api.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "ordered", Namespace: "default", UID: "ri"},
			Spec: api.RoleInstanceSpec{Components: []api.RoleInstanceComponent{
				{Name: "leader", Size: ptr.To[int32](1), Annotations: map[string]string{discovery.ComponentDependsOnAnnotationKey: dependency}},
				{Name: "router", Size: ptr.To[int32](1)},
			}},
		}
		if gang {
			ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		}
		member := func(name, rev string) *v1.Pod {
			return &v1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: name, UID: types.UID(name), Namespace: ri.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ri, api.SchemeGroupVersion.WithKind("RoleInstance"))},
				Labels:          map[string]string{apps.ControllerRevisionHashLabelKey: rev},
			}}
		}
		leader, router := member("ordered-leader-0", "new"), member("ordered-router-0", "missing")
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ri, leader, router).Build()
		ctrl := &realControl{Client: c, apiReader: c, recorder: record.NewFakeRecorder(30), inplaceControl: &fakeInplaceControl{canUpdateInPlace: true}}
		t.Cleanup(func() { ctrl.ClearGangBatchEvents(ri) })
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), ri))
		return ri, leader, router, ctrl
	}
	const ordered = `{"deleteAfter":["router"]}`
	t.Run("invalid dependencies preserve the group", func(t *testing.T) {
		ri, a, b, c := fixture(t, "{", true)
		_, _, err := c.Scale(ctx, ri, old, target, revisions, []*v1.Pod{a, b}, nil, nil)
		require.Error(t, err)
		for _, p := range []*v1.Pod{a, b} {
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(p), &v1.Pod{}))
		}
	})
	t.Run("ordered gang survives controller restart", func(t *testing.T) {
		ri, a, b, c := fixture(t, ordered, true)
		b.Finalizers = []string{"example.com/hold"}
		require.NoError(t, c.Client.Update(ctx, b))
		for i := 0; i < 2; i++ {
			_, _, err := c.Scale(ctx, ri, old, target, revisions, []*v1.Pod{a, b}, nil, nil)
			require.NoError(t, err)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), ri))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(b), b))
			if b.DeletionTimestamp != nil {
				break
			}
		}
		require.NotNil(t, b.DeletionTimestamp)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(a), &v1.Pod{}))
		c.ClearGangBatchEvents(ri)
		restarted := &realControl{Client: c.Client, apiReader: c.apiReader, recorder: record.NewFakeRecorder(10), inplaceControl: &fakeInplaceControl{}}
		_, wait, err := restarted.Scale(ctx, ri, old, target, revisions, []*v1.Pod{a}, []*v1.Pod{b}, nil)
		require.NoError(t, err)
		require.Equal(t, DeletionGateRequeueAfter, wait)
		b.Finalizers = nil
		require.NoError(t, c.Client.Update(ctx, b))
		_, _, err = restarted.Scale(ctx, ri, old, target, revisions, []*v1.Pod{a}, nil, nil)
		require.NoError(t, err)
		list := &v1.PodList{}
		require.NoError(t, c.List(ctx, list))
		require.Empty(t, list.Items)
	})
	t.Run("ordered drain excludes a replacement with a new UID", func(t *testing.T) {
		ri, a, b, c := fixture(t, ordered, true)
		_, _, err := c.Scale(ctx, ri, old, target, revisions, []*v1.Pod{a, b}, nil, nil)
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), ri))
		require.NotEmpty(t, ri.Annotations[gangDrainAnnotation])
		require.NoError(t, c.Delete(ctx, a))
		a.UID, a.ResourceVersion = "replacement", ""
		require.NoError(t, c.Create(ctx, a))
		_, _, err = c.Scale(ctx, ri, old, target, revisions, []*v1.Pod{a, b}, nil, nil)
		require.NoError(t, err)
		_, _, err = c.Scale(ctx, ri, old, target, revisions, []*v1.Pod{a}, nil, nil)
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(a), &v1.Pod{}))
		live := &api.RoleInstance{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), live))
		require.NotContains(t, live.Annotations, gangDrainAnnotation)
	})
	t.Run("failed trigger after partial deletion", func(t *testing.T) {
		ri, a, b, c := fixture(t, "", true)
		other := a.DeepCopy()
		other.Name, other.UID, other.ResourceVersion = "ordered-leader-1", "other", ""
		ri.Spec.Components[0].Size = ptr.To[int32](2)
		require.NoError(t, c.Create(ctx, other))
		base := c.Client.(client.WithWatch)
		c.Client = interceptor.NewClient(base, interceptor.Funcs{Delete: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == a.Name {
				return errors.New("transient")
			}
			return inner.Delete(ctx, obj, opts...)
		}})
		_, _, err := c.Scale(ctx, ri, old, target, revisions, []*v1.Pod{b, other, a}, nil, nil)
		require.Error(t, err)
		c.Client = base
		b.Status.Phase = v1.PodFailed
		_, _, err = c.Scale(ctx, ri, old, target, revisions, []*v1.Pod{a}, []*v1.Pod{b}, nil)
		require.NoError(t, err)
		list := &v1.PodList{}
		require.NoError(t, c.List(ctx, list))
		require.Empty(t, list.Items)
	})
	t.Run("terminating excess blocks deletion but not unrelated gang updates", func(t *testing.T) {
		ri, a, b, c := fixture(t, ordered, false)
		a.Labels[apps.ControllerRevisionHashLabelKey] = "old"
		b.Labels[apps.ControllerRevisionHashLabelKey] = "new"
		excess := b.DeepCopy()
		excess.Name, excess.UID = "ordered-router-1", "excess"
		excess.Finalizers = []string{"example.com/hold"}
		excess.DeletionTimestamp = ptr.To(metav1.Now())
		active, inactive := []*v1.Pod{a, b}, []*v1.Pod{excess}
		ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		handled, wait, err := c.Scale(ctx, ri, old, target, revisions, active, inactive, nil)
		require.NoError(t, err)
		require.False(t, handled)
		require.Zero(t, wait)
		ri.Annotations = nil
		wait, err = c.Update(ctx, ri, &ri.Status, old, target, revisions, active, inactive)
		require.NoError(t, err)
		require.Equal(t, DeletionGateRequeueAfter, wait)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(a), &v1.Pod{}))
		ri.Spec.Components[0].Size = ptr.To[int32](0)
		a.Labels[apps.ControllerRevisionHashLabelKey] = "new"
		_, wait, err = c.Scale(ctx, ri, old, target, revisions, active, inactive, nil)
		require.NoError(t, err)
		require.Equal(t, DeletionGateRequeueAfter, wait)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(a), &v1.Pod{}))
	})
	t.Run("completed router does not block fallback", func(t *testing.T) {
		ri, a, b, c := fixture(t, ordered, false)
		a.Labels[apps.ControllerRevisionHashLabelKey] = "old"
		b.Status.Phase = v1.PodSucceeded
		wait, err := c.Update(ctx, ri, &ri.Status, old, target, revisions, []*v1.Pod{a}, []*v1.Pod{b})
		require.NoError(t, err)
		require.Zero(t, wait)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(a), &v1.Pod{})))
	})
	t.Run("missing prerequisite ordinal overrides stale readiness", func(t *testing.T) {
		ri, a, b, c := fixture(t, "", false)
		ri.Spec.Components[0].Size = ptr.To[int32](2)
		ri.Spec.Components[1].Annotations = map[string]string{discovery.ComponentDependsOnAnnotationKey: `{"startAfter":["leader"]}`}
		ri.Status.ComponentStatuses = []api.RoleInstanceComponentStatus{{Name: "leader", Size: 2, ReadyReplicas: 2}}
		a.Status.Phase = v1.PodRunning
		a.Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
		require.NoError(t, c.Delete(ctx, b))
		_, _, err := c.Scale(ctx, ri, old, target, revisions, []*v1.Pod{a}, nil, nil)
		require.NoError(t, err)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(b), &v1.Pod{})))
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: ri.Namespace, Name: "ordered-leader-1"}, &v1.Pod{}))
	})
	t.Run("new component does not invalidate its unchanged prerequisite", func(t *testing.T) {
		_, _, _, c := fixture(t, "", false)
		control := inplaceupdate.New(c.Client)
		prev, next := old.DeepCopy(), target.DeepCopy()
		prev.Data.Raw = []byte(`{"spec":{"components":[{"name":"leader","template":{}}]}}`)
		next.Data.Raw = []byte(`{"spec":{"components":[{"name":"leader","template":{}},{"name":"router","template":{}}]}}`)
		require.True(t, control.CanUpdateComponentInPlace(ctx, "leader", prev, next, nil))
		require.False(t, control.CanUpdateComponentInPlace(ctx, "router", prev, next, nil))
		require.False(t, control.CanUpdateInPlace(ctx, prev, next, nil))
	})
	t.Run("no successful event for denied deletes", func(t *testing.T) {
		ri, a, _, c := fixture(t, "", false)
		a.Labels[apps.ControllerRevisionHashLabelKey] = "old"
		c.Client = interceptor.NewClient(c.Client.(client.WithWatch), interceptor.Funcs{Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return errors.New("denied")
		}})
		for i := 0; i < 2; i++ {
			_, err := c.Update(ctx, ri, &ri.Status, old, target, revisions, []*v1.Pod{a}, nil)
			require.Error(t, err)
		}
		events := c.recorder.(*record.FakeRecorder).Events
		require.Len(t, events, 2)
		for len(events) > 0 {
			require.True(t, strings.HasPrefix(<-events, "Warning FailedUpdatePodReCreate "))
		}
	})
}
