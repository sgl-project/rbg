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
	t.Run("excess failed member cannot trigger a gang replacement", func(t *testing.T) {
		ri, a, b, c := fixture(t, "", true)
		b.Labels[apps.ControllerRevisionHashLabelKey] = target.Name
		extra := b.DeepCopy()
		extra.Name, extra.UID, extra.ResourceVersion = "ordered-router-1", "extra", ""
		extra.Labels[apps.ControllerRevisionHashLabelKey] = "missing"
		extra.Status.Phase = v1.PodFailed
		require.NoError(t, c.Create(ctx, extra))
		_, _, err := c.Scale(ctx, ri, old, target, revisions, []*v1.Pod{a, b}, []*v1.Pod{extra}, nil)
		require.NoError(t, err)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(extra), &v1.Pod{})))
		for _, p := range []*v1.Pod{a, b} {
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(p), &v1.Pod{}))
		}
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
	t.Run("failed prerequisite waits for the old dependent", func(t *testing.T) {
		ri, a, b, c := fixture(t, ordered, false)
		a.Labels[apps.ControllerRevisionHashLabelKey] = old.Name
		a.Status.Phase = v1.PodFailed
		scaled, _, err := c.Scale(ctx, ri, old, target, revisions, []*v1.Pod{b}, []*v1.Pod{a}, nil)
		require.NoError(t, err)
		require.False(t, scaled)
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(a), &v1.Pod{}))
		wait, err := c.Update(ctx, ri, &ri.Status, old, target, revisions, []*v1.Pod{b}, []*v1.Pod{a})
		require.NoError(t, err)
		require.Equal(t, DeletionGateRequeueAfter, wait)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(b), &v1.Pod{})))
		scaled, _, err = c.Scale(ctx, ri, old, target, revisions, nil, []*v1.Pod{a}, nil)
		require.NoError(t, err)
		require.True(t, scaled)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(a), &v1.Pod{})))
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
