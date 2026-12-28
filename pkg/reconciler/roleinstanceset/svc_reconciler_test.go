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

package roleinstanceset

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	"sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
)

func delegatedSet(name string) *v1alpha2.RoleInstanceSet {
	group := &v1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "group", Namespace: "default", UID: "group-uid"}}
	role := &v1alpha2.RoleSpec{Name: "worker", Replicas: ptr.To[int32](2)}
	service := &v1alpha2.SharedHeadlessServiceSpec{
		Name: name, Selector: map[string]string{constants.GroupNameLabelKey: group.Name, constants.RoleNameLabelKey: role.Name},
	}
	set := &v1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: group.Namespace, Name: group.GetWorkloadName(role), UID: "set-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(group, v1alpha2.GroupVersion.WithKind("RoleBasedGroup"))},
		Labels:          group.GetCommonLabelsFromRole(role),
		Annotations:     map[string]string{"set-only": "annotation"},
	}}
	set.Labels["set-only"] = "label"
	set.Labels[constants.RoleTypeLabelKey] = string(constants.PodTemplateTemplateType)
	set.Spec.Selector = &metav1.LabelSelector{MatchLabels: group.GetCommonLabelsFromRole(role)}
	set.Spec.Replicas = role.Replicas
	set.Spec.SharedHeadlessService = service
	set.Spec.RoleInstanceTemplate.Components = []v1alpha2.RoleInstanceComponent{{Name: role.Name, ServiceName: name}}
	return set
}

func serviceClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, v1alpha2.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
}

func TestReconcileSharedServiceRequiresLiveDelegation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		wantConflict bool
		change       func(*v1alpha2.RoleInstanceSet)
	}{
		{"component only", false, func(s *v1alpha2.RoleInstanceSet) { s.Spec.SharedHeadlessService = nil }},
		{"orphaned set", false, func(s *v1alpha2.RoleInstanceSet) { s.OwnerReferences = nil }},
		{"deleting set", false, func(s *v1alpha2.RoleInstanceSet) { s.DeletionTimestamp = ptr.To(metav1.Now()) }},
		{"stale set UID", true, func(s *v1alpha2.RoleInstanceSet) { s.UID = "previous-uid" }},
		{"stale parent UID", true, func(s *v1alpha2.RoleInstanceSet) { s.OwnerReferences[0].UID = "previous-parent" }},
		{"stale spec", true, func(s *v1alpha2.RoleInstanceSet) { s.Generation++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := delegatedSet("s-group-worker")
			c := serviceClient(t, set)
			tc.change(set)
			err := NewServiceReconciler(c, c).Reconcile(t.Context(), set)
			if tc.wantConflict {
				require.True(t, apierrors.IsConflict(err))
			} else {
				require.NoError(t, err)
			}
			list := &corev1.ServiceList{}
			require.NoError(t, c.List(t.Context(), list))
			require.Empty(t, list.Items)
		})
	}
}

func TestReconcileSharedServiceIgnoresStaleEvents(t *testing.T) {
	for _, state := range []string{"deleted", "terminating", "orphan"} {
		t.Run(state, func(t *testing.T) {
			set := delegatedSet("s-group-worker")
			live := set.DeepCopy()
			var objects []client.Object
			switch state {
			case "terminating":
				live.DeletionTimestamp = ptr.To(metav1.Now())
				live.Finalizers = []string{"example.org/hold"}
				objects = append(objects, live)
			case "orphan":
				live.OwnerReferences = nil
				objects = append(objects, live)
			}
			c := serviceClient(t, objects...)
			require.NoError(t, NewServiceReconciler(c, c).Reconcile(t.Context(), set))
			list := &corev1.ServiceList{}
			require.NoError(t, c.List(t.Context(), list))
			require.Empty(t, list.Items)
		})
	}
}

func TestReconcileSharedServiceRejectsInvalidDelegation(t *testing.T) {
	for _, mutate := range []func(*v1alpha2.RoleInstanceSet){
		func(s *v1alpha2.RoleInstanceSet) { s.Spec.Selector = nil },
		func(s *v1alpha2.RoleInstanceSet) { s.Labels[constants.RoleNameLabelKey] = "other" },
		func(s *v1alpha2.RoleInstanceSet) { s.Labels[constants.GroupNameLabelKey] = "other" },
		func(s *v1alpha2.RoleInstanceSet) { s.Labels[constants.GroupNameLabelKey] = "" },
		func(s *v1alpha2.RoleInstanceSet) { delete(s.Spec.Selector.MatchLabels, constants.GroupUIDLabelKey) },
		func(s *v1alpha2.RoleInstanceSet) { s.Spec.SharedHeadlessService.Selector = nil },
		func(s *v1alpha2.RoleInstanceSet) { s.Spec.SharedHeadlessService.Name = "bad/name" },
		func(s *v1alpha2.RoleInstanceSet) {
			s.Spec.SharedHeadlessService.Selector[constants.RoleNameLabelKey] = "other"
		},
	} {
		set := delegatedSet("s-group-worker")
		mutate(set)
		c := serviceClient(t, set)
		require.Error(t, NewServiceReconciler(c, c).Reconcile(t.Context(), set))
		list := &corev1.ServiceList{}
		require.NoError(t, c.List(t.Context(), list))
		require.Empty(t, list.Items)
	}
}

func TestSharedServiceMissingGroupLabel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*v1alpha2.RoleInstanceSet)
	}{
		{"matching owner and selectors", nil},
		{"different group", func(s *v1alpha2.RoleInstanceSet) { s.OwnerReferences[0].Name = "other" }},
		{"different kind", func(s *v1alpha2.RoleInstanceSet) { s.OwnerReferences[0].Kind = "Workload" }},
		{"different API", func(s *v1alpha2.RoleInstanceSet) { s.OwnerReferences[0].APIVersion = "example.org/v1" }},
		{"conflicting selector", func(s *v1alpha2.RoleInstanceSet) {
			s.Spec.SharedHeadlessService.Selector[constants.GroupNameLabelKey] = "other"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := delegatedSet("s-group-worker")
			delete(set.Labels, constants.GroupNameLabelKey)
			if tc.mutate != nil {
				tc.mutate(set)
			}
			c := serviceClient(t, set)
			err := NewServiceReconciler(c, c).Reconcile(t.Context(), set)
			svc := &corev1.Service{}
			key := client.ObjectKey{Namespace: set.Namespace, Name: set.Spec.SharedHeadlessService.Name}
			if tc.mutate != nil {
				require.Error(t, err)
				require.True(t, apierrors.IsNotFound(c.Get(t.Context(), key, svc)))
				return
			}
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), key, svc))
			require.True(t, metav1.IsControlledBy(svc, set))
			require.Equal(t, set.Spec.Selector.MatchLabels, svc.Labels)
		})
	}
}

func TestSharedServiceUsesOnlyDelegatedSpec(t *testing.T) {
	set := delegatedSet("custom-dns")
	set.Name = "independent-set"
	set.OwnerReferences[0].APIVersion = "example.org/v1"
	set.OwnerReferences[0].Kind = "Workload"
	set.OwnerReferences[0].Name = "independent-parent"
	set.Spec.RoleInstanceTemplate.Components[0].ServiceName = "user-managed"
	set.Spec.SharedHeadlessService.Selector["example.org/zone"] = "west"
	set.Annotations["team"] = "inference"
	set.Annotations[constants.RoleInstancePatternKey] = string(constants.StatefulPattern)
	set.Spec.SharedHeadlessService.AnnotationKeys = []string{"team"}
	set.Spec.SharedHeadlessService.Annotations = map[string]string{constants.RoleInstancePatternKey: "", constants.RoleSizeAnnotationKey: "99"}
	c := serviceClient(t, set)
	ctx := t.Context()
	require.NoError(t, NewServiceReconciler(c, c).Reconcile(ctx, set))
	got := &corev1.Service{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: set.Namespace, Name: "custom-dns"}, got))
	require.True(t, metav1.IsControlledBy(got, set))
	require.Equal(t, set.Spec.SharedHeadlessService.Selector, got.Spec.Selector)
	require.Equal(t, map[string]string{"team": "inference", constants.RoleInstancePatternKey: "", constants.RoleSizeAnnotationKey: "2"}, got.Annotations)
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: set.Namespace, Name: "user-managed"}, got)))
}

func TestSharedServiceRechecksSetAfterLookup(t *testing.T) {
	for _, tc := range []string{"replaced", "orphaned", "identity changed", "missing group label set to empty", "annotation changed"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			set := delegatedSet("custom-dns")
			set.Spec.SharedHeadlessService.AnnotationKeys = []string{"team"}
			set.Annotations["team"] = "inference"
			if tc == "missing group label set to empty" {
				delete(set.Labels, constants.GroupNameLabelKey)
			}
			c := serviceClient(t, set)
			reader := interceptor.NewClient(c, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1alpha2.RoleInstanceSet); !ok {
						return c.Get(ctx, key, obj, opts...)
					}
					live := set.DeepCopy()
					switch tc {
					case "replaced":
						require.NoError(t, c.Delete(ctx, live))
						live.UID = "replacement"
						live.ResourceVersion = ""
						require.NoError(t, c.Create(ctx, live))
					case "orphaned":
						live.OwnerReferences = nil
						require.NoError(t, c.Update(ctx, live))
					case "identity changed":
						live.Labels[constants.GroupNameLabelKey] = "other"
						require.NoError(t, c.Update(ctx, live))
					case "missing group label set to empty":
						live.Labels[constants.GroupNameLabelKey] = ""
						require.NoError(t, c.Update(ctx, live))
					case "annotation changed":
						live.Annotations["team"] = "training"
						require.NoError(t, c.Update(ctx, live))
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			err := NewServiceReconciler(c, reader).Reconcile(ctx, set)
			if tc == "orphaned" {
				require.NoError(t, err)
			} else {
				require.True(t, apierrors.IsConflict(err), "%v", err)
			}
			key := client.ObjectKey{Namespace: set.Namespace, Name: "custom-dns"}
			require.True(t, apierrors.IsNotFound(c.Get(ctx, key, &corev1.Service{})))
		})
	}
}

func TestSharedServiceIgnoresOtherNamesWithoutListing(t *testing.T) {
	for _, other := range []string{"group-worker", "user-dns"} {
		t.Run(other, func(t *testing.T) {
			ctx := t.Context()
			set := delegatedSet("s-group-worker")
			owner := metav1.NewControllerRef(set, utils.GetRoleInstanceSetGVK())
			if other == "group-worker" {
				owner.Controller = nil
			}
			old := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: set.Namespace, Name: other, OwnerReferences: []metav1.OwnerReference{*owner}},
				Spec:       corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
			}
			c := serviceClient(t, set, old)
			reader := interceptor.NewClient(c, interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					t.Fatal("a delegated Service must not require a namespace-wide list")
					return nil
				},
			})
			key := client.ObjectKey{Namespace: set.Namespace, Name: set.Spec.SharedHeadlessService.Name}
			for range 2 {
				require.NoError(t, NewServiceReconciler(reader, reader).Reconcile(ctx, set))
				got := &corev1.Service{}
				require.NoError(t, c.Get(ctx, key, got))
				require.True(t, metav1.IsControlledBy(got, set))
				require.NoError(t, NewServiceReconciler(c, nil).Reconcile(ctx, set), "a healthy cached Service needs no live reads")
				require.NoError(t, c.Delete(ctx, got))
			}
			got := &corev1.Service{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(old), got))
			require.Equal(t, old, got)
		})
	}
}

func TestSharedServiceIncompleteAnnotations(t *testing.T) {
	ctx := t.Context()
	set := delegatedSet("s-group-worker")
	set.Spec.SharedHeadlessService.AnnotationKeys = []string{"missing", "empty", "overridden"}
	set.Spec.SharedHeadlessService.Annotations = map[string]string{"overridden": "literal"}
	set.Annotations["empty"] = ""
	c := serviceClient(t, set)
	r := NewServiceReconciler(c, c)
	key := client.ObjectKey{Namespace: set.Namespace, Name: set.Spec.SharedHeadlessService.Name}
	svc := &corev1.Service{}
	require.NoError(t, r.Reconcile(ctx, set))
	require.NoError(t, c.Get(ctx, key, svc))
	require.Equal(t, map[string]string{"empty": "", "overridden": "literal", constants.RoleSizeAnnotationKey: "2"}, svc.Annotations)

	set.Annotations["missing"] = "restored"
	require.NoError(t, c.Update(ctx, set))
	require.NoError(t, r.Reconcile(ctx, set))
	require.NoError(t, c.Get(ctx, key, svc))
	require.Equal(t, "restored", svc.Annotations["missing"])
	delete(set.Annotations, "missing")
	require.NoError(t, c.Update(ctx, set))
	version := svc.ResourceVersion
	require.NoError(t, r.Reconcile(ctx, set))
	require.NoError(t, c.Get(ctx, key, svc))
	require.Equal(t, version, svc.ResourceVersion)
	require.Equal(t, "restored", svc.Annotations["missing"])
}

func TestReconcileSharedServiceCreatesSavedName(t *testing.T) {
	for _, name := range []string{"s-group-worker", "group-worker"} {
		t.Run(name, func(t *testing.T) {
			set := delegatedSet(name)
			c := serviceClient(t, set)
			require.NoError(t, NewServiceReconciler(c, c).Reconcile(t.Context(), set))
			svc := &corev1.Service{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: set.Namespace, Name: name}, svc))
			require.Equal(t, []metav1.OwnerReference{*metav1.NewControllerRef(set, utils.GetRoleInstanceSetGVK())}, svc.OwnerReferences)
			require.Equal(t, set.Spec.Selector.MatchLabels, svc.Labels)
			require.Equal(t, map[string]string{constants.RoleSizeAnnotationKey: "2"}, svc.Annotations)
			require.Equal(t, corev1.ServiceTypeClusterIP, svc.Spec.Type)
			require.Equal(t, corev1.ClusterIPNone, svc.Spec.ClusterIP)
			require.True(t, svc.Spec.PublishNotReadyAddresses)
			require.Equal(t, map[string]string{constants.GroupNameLabelKey: "group", constants.RoleNameLabelKey: "worker"}, svc.Spec.Selector)
		})
	}
}

func TestReconcileSharedServiceLegacyOwnerAndPolicyChanges(t *testing.T) {
	ctx := t.Context()
	set := delegatedSet("group-worker")
	svc, err := sharedServiceForSet(set, metav1.GetControllerOfNoCopy(set))
	require.NoError(t, err)
	svc.UID = "service-uid"
	svc.OwnerReferences[0].Controller = nil
	c := serviceClient(t, set, svc)
	key := client.ObjectKeyFromObject(svc)
	version := svc.ResourceVersion
	require.NoError(t, NewServiceReconciler(c, c).Reconcile(ctx, set))
	require.NoError(t, c.Get(ctx, key, svc))
	require.Equal(t, version, svc.ResourceVersion, "leave a healthy legacy Service untouched")
	require.Nil(t, svc.OwnerReferences[0].Controller)

	for _, policy := range []v1alpha2.SharedServiceSelectionPolicy{v1alpha2.SharedServiceSelectionLeaderOnly, v1alpha2.SharedServiceSelectionAll} {
		if policy == v1alpha2.SharedServiceSelectionLeaderOnly {
			set.Spec.SharedHeadlessService.Selector[constants.ComponentNameLabelKey] = "leader"
		} else {
			delete(set.Spec.SharedHeadlessService.Selector, constants.ComponentNameLabelKey)
		}
		require.NoError(t, c.Update(ctx, set))
		require.NoError(t, NewServiceReconciler(c, c).Reconcile(ctx, set))
		require.NoError(t, c.Get(ctx, key, svc))
		require.Equal(t, "service-uid", string(svc.UID))
		expected := map[string]string{constants.GroupNameLabelKey: "group", constants.RoleNameLabelKey: "worker"}
		if policy == v1alpha2.SharedServiceSelectionLeaderOnly {
			expected[constants.ComponentNameLabelKey] = "leader"
		}
		require.Equal(t, expected, svc.Spec.Selector)
	}
}

func TestReconcileSharedServiceCacheMiss(t *testing.T) {
	set := delegatedSet("s-group-worker")
	svc, err := sharedServiceForSet(set, metav1.GetControllerOfNoCopy(set))
	require.NoError(t, err)
	svc.UID = "service-uid"
	delete(svc.Labels, constants.GroupNameLabelKey)
	c := serviceClient(t, set, svc)
	cache := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Service); ok {
				return apierrors.NewNotFound(corev1.Resource("services"), key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	require.NoError(t, NewServiceReconciler(cache, c).Reconcile(t.Context(), set))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(svc), svc))
	require.Equal(t, "service-uid", string(svc.UID))
	require.Equal(t, set.Spec.Selector.MatchLabels, svc.Labels)
}

func TestReconcileSharedServiceStaleCacheHit(t *testing.T) {
	set := delegatedSet("s-group-worker")
	svc, err := sharedServiceForSet(set, metav1.GetControllerOfNoCopy(set))
	require.NoError(t, err)
	svc.UID = "service-uid"
	set.Spec.SharedHeadlessService.AnnotationKeys = []string{"team"}
	svc.Annotations["team"] = "live"
	live := serviceClient(t, set, svc)
	stale := svc.DeepCopy()
	stale.ResourceVersion = "1"
	stale.Annotations["team"] = "stale"
	stale.Spec.PublishNotReadyAddresses = false
	cache := interceptor.NewClient(live, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			stale.DeepCopyInto(obj.(*corev1.Service))
			return nil
		},
		Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
			t.Fatal("a live, healthy Service must not be rewritten")
			return nil
		},
	})
	r := NewServiceReconciler(cache, live)
	require.NoError(t, r.Reconcile(t.Context(), set))

	require.NoError(t, live.Delete(t.Context(), svc))
	require.NoError(t, r.Reconcile(t.Context(), set))
	recreated := &corev1.Service{}
	require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(svc), recreated))
	require.NotContains(t, recreated.Annotations, "team", "a stale cached annotation must not be copied to a new Service")
}

func TestReconcileSharedServiceRejectsForeignOwners(t *testing.T) {
	set := delegatedSet("s-group-worker")
	legacy := *metav1.NewControllerRef(set, utils.GetRoleInstanceSetGVK())
	legacy.Controller = nil
	foreign := *metav1.NewControllerRef(set, utils.GetRoleInstanceSetGVK())
	foreign.UID = "different-set-uid"
	for name, owners := range map[string][]metav1.OwnerReference{
		"unowned":      nil,
		"replaced set": {foreign},
		"another controller with a legacy reference": {foreign, legacy},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Namespace: set.Namespace, Name: "s-group-worker", UID: "other-service", OwnerReferences: owners,
			}}
			c := serviceClient(t, set, svc)
			require.ErrorIs(t, NewServiceReconciler(c, c).Reconcile(t.Context(), set), ErrSharedServiceConflict)
			got := &corev1.Service{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(svc), got))
			require.Equal(t, svc, got)
		})
	}
}
