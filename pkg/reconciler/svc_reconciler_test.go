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

// svc_reconciler_test.go
package reconciler

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

func svcTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))
	return s
}

// setWithHeadlessService returns a RoleInstanceSet carrying the headless Service
// template the RBG controller renders for role.
func setWithHeadlessService(
	t *testing.T, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec, svcName string,
) *workloadsv1alpha2.RoleInstanceSet {
	t.Helper()
	raw, err := utils.EncodeHeadlessServiceTemplate(headlessServiceTemplate(rbg, role, svcName))
	require.NoError(t, err)
	return &workloadsv1alpha2.RoleInstanceSet{
		TypeMeta: metav1.TypeMeta{APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        rbg.GetWorkloadName(role),
			Namespace:   rbg.Namespace,
			UID:         "ris-uid",
			Annotations: map[string]string{constants.HeadlessServiceAnnotationKey: raw},
		},
	}
}

func TestHeadlessServiceTemplate(t *testing.T) {
	leaderOnly := wrappersv2.BuildLeaderWorkerRole("lwp-leader").Obj()
	leaderOnly.LeaderWorkerPattern.SharedServiceSelection = ptr.To(workloadsv1alpha2.SharedServiceSelectionLeaderOnly)
	all := wrappersv2.BuildLeaderWorkerRole("lwp-all").Obj()
	all.LeaderWorkerPattern.SharedServiceSelection = ptr.To(workloadsv1alpha2.SharedServiceSelectionAll)
	standalone := wrappersv2.BuildStandaloneRole("worker").Obj()
	standalone.Annotations = map[string]string{"example.com/team": "infra"}

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{standalone, leaderOnly, all}).Obj()

	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		t.Run(role.Name, func(t *testing.T) {
			tpl := headlessServiceTemplate(rbg, role, "svc")
			want := map[string]string{
				constants.GroupNameLabelKey: rbg.Name,
				constants.RoleNameLabelKey:  role.Name,
			}
			if role.Name == "lwp-leader" {
				want[constants.ComponentNameLabelKey] = string(constants.LeaderComponentType)
			}
			assert.Equal(t, "svc", tpl.Name)
			assert.Equal(t, want, tpl.Selector)
			assert.Equal(t, rbg.GetCommonLabelsFromRole(role), tpl.Labels)
			assert.Equal(t, rbg.GetCommonAnnotationsFromRole(role), tpl.Annotations)
		})
	}

	raw, err := utils.EncodeHeadlessServiceTemplate(headlessServiceTemplate(rbg, &rbg.Spec.Roles[0], "svc"))
	require.NoError(t, err)
	decoded, ok, err := utils.HeadlessServiceTemplateOf(&workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{constants.HeadlessServiceAnnotationKey: raw}},
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, headlessServiceTemplate(rbg, &rbg.Spec.Roles[0], "svc"), decoded)
	assert.Equal(t, "infra", decoded.Annotations["example.com/team"])
}

func TestReconcileRoleInstanceSetHeadlessService_CreatesControlledService(t *testing.T) {
	ctx := context.Background()
	role := wrappersv2.BuildLeaderWorkerRole("lwp").Obj()
	role.LeaderWorkerPattern.SharedServiceSelection = ptr.To(workloadsv1alpha2.SharedServiceSelectionLeaderOnly)
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
	set := setWithHeadlessService(t, rbg, &rbg.Spec.Roles[0], "s-test-rbg-lwp")
	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set).Build()

	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))

	svc := &corev1.Service{}
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: "s-test-rbg-lwp", Namespace: "default"}, svc))
	assert.Equal(t, corev1.ClusterIPNone, svc.Spec.ClusterIP)
	assert.True(t, svc.Spec.PublishNotReadyAddresses)
	assert.Equal(t, "leader", svc.Spec.Selector[constants.ComponentNameLabelKey])
	assert.Equal(t, rbg.GetCommonLabelsFromRole(&rbg.Spec.Roles[0]), svc.Labels)
	require.Len(t, svc.OwnerReferences, 1)
	owner := svc.OwnerReferences[0]
	assert.Equal(t, types.UID("ris-uid"), owner.UID)
	assert.Equal(t, "RoleInstanceSet", owner.Kind)
	assert.Equal(t, "workloads.x-k8s.io/v1alpha2", owner.APIVersion)
	assert.Equal(t, set.Name, owner.Name)
	assert.True(t, ptr.Deref(owner.Controller, false), "the set must be the Service's controller")
	assert.True(t, ptr.Deref(owner.BlockOwnerDeletion, false))
	assert.True(t, metav1.IsControlledBy(svc, set))
}

// A RoleInstanceSet not created by a RoleBasedGroup carries no template and
// manages no Service, even when its components name one.
func TestReconcileRoleInstanceSetHeadlessService_NoTemplateNoService(t *testing.T) {
	ctx := context.Background()
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "default", UID: "ris-uid"}}
	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set).Build()

	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))
	svcs := &corev1.ServiceList{}
	require.NoError(t, cl.List(ctx, svcs))
	assert.Empty(t, svcs.Items)
}

func TestReconcileRoleInstanceSetHeadlessService_InvalidTemplate(t *testing.T) {
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Name: "bad", Namespace: "default", UID: "ris-uid",
		Annotations: map[string]string{constants.HeadlessServiceAnnotationKey: "{not json"},
	}}
	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set).Build()
	err := ReconcileRoleInstanceSetHeadlessService(context.Background(), cl, cl, set)
	require.Error(t, err)
	assert.Contains(t, err.Error(), constants.HeadlessServiceAnnotationKey)
}

func TestReconcileRoleInstanceSetHeadlessService_UpdatesSelectorInPlace(t *testing.T) {
	ctx := context.Background()
	role := wrappersv2.BuildLeaderWorkerRole("lwp").Obj()
	role.LeaderWorkerPattern.SharedServiceSelection = ptr.To(workloadsv1alpha2.SharedServiceSelectionAll)
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
	set := setWithHeadlessService(t, rbg, &rbg.Spec.Roles[0], "s-test-rbg-lwp")
	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set).Build()
	key := types.NamespacedName{Name: "s-test-rbg-lwp", Namespace: "default"}

	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))
	svc := &corev1.Service{}
	require.NoError(t, cl.Get(ctx, key, svc))
	assert.NotContains(t, svc.Spec.Selector, constants.ComponentNameLabelKey)

	rbg.Spec.Roles[0].LeaderWorkerPattern.SharedServiceSelection = ptr.To(workloadsv1alpha2.SharedServiceSelectionLeaderOnly)
	set = setWithHeadlessService(t, rbg, &rbg.Spec.Roles[0], "s-test-rbg-lwp")
	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))
	require.NoError(t, cl.Get(ctx, key, svc))
	assert.Equal(t, "leader", svc.Spec.Selector[constants.ComponentNameLabelKey])

	rbg.Spec.Roles[0].LeaderWorkerPattern.SharedServiceSelection = ptr.To(workloadsv1alpha2.SharedServiceSelectionAll)
	set = setWithHeadlessService(t, rbg, &rbg.Spec.Roles[0], "s-test-rbg-lwp")
	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))
	require.NoError(t, cl.Get(ctx, key, svc))
	assert.NotContains(t, svc.Spec.Selector, constants.ComponentNameLabelKey)
}

// Before the RoleInstanceSet controller took the Service over, the RBG controller
// applied it with the set as a non-controller owner. Such a Service is the set's
// own: it gets the controller flag instead of failing every existing role.
func TestReconcileRoleInstanceSetHeadlessService_UpgradesLegacyNonControllerOwner(t *testing.T) {
	ctx := context.Background()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	role := &rbg.Spec.Roles[0]
	set := setWithHeadlessService(t, rbg, role, rbg.GetServiceName(role))
	legacy := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: rbg.GetServiceName(role), Namespace: "default",
			Labels: rbg.GetCommonLabelsFromRole(role), Annotations: rbg.GetCommonAnnotationsFromRole(role),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet",
				Name: set.Name, UID: set.UID, BlockOwnerDeletion: ptr.To(true),
			}},
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone,
			Selector:  map[string]string{constants.GroupNameLabelKey: rbg.Name, constants.RoleNameLabelKey: role.Name},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set, legacy).Build()

	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))

	svc := &corev1.Service{}
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(legacy), svc))
	assert.True(t, metav1.IsControlledBy(svc, set), "legacy non-controller owner must be upgraded to controller")
}

func TestReconcileRoleInstanceSetHeadlessService_ConflictLeavesServiceAlone(t *testing.T) {
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	role := &rbg.Spec.Roles[0]
	name := rbg.GetWorkloadName(role)

	tests := []struct {
		name   string
		owners []metav1.OwnerReference
	}{
		{name: "no owner"},
		{
			name: "controlled by the old StatefulSet",
			owners: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "StatefulSet", Name: name, UID: "sts-uid",
				Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true),
			}},
		},
		{
			name: "non-controller owner other than the set",
			owners: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "StatefulSet", Name: name, UID: "sts-uid", BlockOwnerDeletion: ptr.To(true),
			}},
		},
		{
			name: "controlled by an earlier set of the same name",
			owners: []metav1.OwnerReference{{
				APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet", Name: name, UID: "old-ris-uid",
				Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true),
			}},
		},
		{
			name: "lists the set but another object is the controller",
			owners: []metav1.OwnerReference{
				{APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet", Name: name, UID: "ris-uid"},
				{APIVersion: "apps/v1", Kind: "StatefulSet", Name: name, UID: "sts-uid", Controller: ptr.To(true)},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			set := setWithHeadlessService(t, rbg, role, name)
			foreign := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", OwnerReferences: tt.owners},
				Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "someone-else"}},
			}
			writes := 0
			cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set, foreign).
				WithInterceptorFuncs(countServiceWrites(&writes)).Build()
			before := &corev1.Service{}
			require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(foreign), before))

			err := ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set)
			require.ErrorIs(t, err, ErrHeadlessServiceConflict)
			assert.Zero(t, writes)

			after := &corev1.Service{}
			require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(foreign), after))
			assert.Equal(t, before.ResourceVersion, after.ResourceVersion)
			assert.Equal(t, map[string]string{"app": "someone-else"}, after.Spec.Selector)
		})
	}
}

// Once the conflicting Service is gone (its owner was deleted and garbage
// collection removed it), the next reconcile creates the set's own Service under
// the same name.
func TestReconcileRoleInstanceSetHeadlessService_CreatesAfterConflictClears(t *testing.T) {
	ctx := context.Background()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	role := &rbg.Spec.Roles[0]
	legacyName := rbg.GetWorkloadName(role)
	set := setWithHeadlessService(t, rbg, role, legacyName)
	old := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: legacyName, Namespace: "default",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "StatefulSet", Name: legacyName, UID: "sts-uid", BlockOwnerDeletion: ptr.To(true),
		}},
	}}
	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set, old).Build()

	require.ErrorIs(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set), ErrHeadlessServiceConflict)
	require.NoError(t, cl.Delete(ctx, old))
	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))

	svc := &corev1.Service{}
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: legacyName, Namespace: "default"}, svc))
	assert.True(t, metav1.IsControlledBy(svc, set))
}

func TestReconcileRoleInstanceSetHeadlessService_NoWriteWhenUpToDate(t *testing.T) {
	ctx := context.Background()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	set := setWithHeadlessService(t, rbg, &rbg.Spec.Roles[0], "s-test-rbg-worker")
	writes := 0
	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set).
		WithInterceptorFuncs(countServiceWrites(&writes)).Build()

	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))
	require.Equal(t, 1, writes)
	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))
	assert.Equal(t, 1, writes, "reconcile rewrote a Service that is already up to date")
}

func countServiceWrites(writes *int) interceptor.Funcs {
	return interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			*writes++
			return c.Apply(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			*writes++
			return c.Patch(ctx, obj, patch, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			*writes++
			return c.Update(ctx, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			*writes++
			return c.Create(ctx, obj, opts...)
		},
	}
}

// The name recorded on the live RoleInstanceSet wins over the Service lookup, so a
// role on the legacy <rbg>-<role> name keeps it while its Service is recreated.
func TestGetCompatibleHeadlessServiceName_PrefersLiveSet(t *testing.T) {
	ctx := context.Background()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	role := &rbg.Spec.Roles[0]

	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).Build()
	name, err := utils.GetCompatibleHeadlessServiceName(ctx, cl, rbg, role)
	require.NoError(t, err)
	assert.Equal(t, rbg.GetServiceName(role), name, "no set and no legacy Service selects the s- name")

	legacySvc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: rbg.GetWorkloadName(role), Namespace: "default"}}
	cl = fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(legacySvc).Build()
	name, err = utils.GetCompatibleHeadlessServiceName(ctx, cl, rbg, role)
	require.NoError(t, err)
	assert.Equal(t, rbg.GetWorkloadName(role), name, "an existing legacy Service selects the legacy name")

	set := setWithHeadlessService(t, rbg, role, rbg.GetWorkloadName(role))
	cl = fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set).Build()
	name, err = utils.GetCompatibleHeadlessServiceName(ctx, cl, rbg, role)
	require.NoError(t, err)
	assert.Equal(t, rbg.GetWorkloadName(role), name, "the set's recorded legacy name survives the Service being gone")
}

func TestSemanticallyEqualService(t *testing.T) {
	baseSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-svc",
			Namespace: "default",
			Labels:    map[string]string{"app": "test"},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{
				"app": "test",
			},
		},
	}

	t.Run("services are equal", func(t *testing.T) {
		svc1 := baseSvc.DeepCopy()
		svc2 := baseSvc.DeepCopy()

		equal, err := semanticallyEqualService(svc1, svc2)
		assert.True(t, equal)
		assert.NoError(t, err)
	})

	t.Run("services differ in selector", func(t *testing.T) {
		svc1 := baseSvc.DeepCopy()
		svc2 := baseSvc.DeepCopy()
		svc2.Spec.Selector["version"] = "v2"

		equal, err := semanticallyEqualService(svc1, svc2)
		assert.False(t, equal)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "selector not equal")
	})

	t.Run("one service is nil", func(t *testing.T) {
		equal, err := semanticallyEqualService(nil, baseSvc)
		assert.False(t, equal)
		assert.Error(t, err)
	})
}

// hideUnlabeledServices mimics the production manager cache, which only holds
// Services carrying the group-name label: any other Service reads as NotFound.
func hideUnlabeledServices() interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if svc, ok := obj.(*corev1.Service); ok {
				if _, labeled := svc.Labels[constants.GroupNameLabelKey]; !labeled {
					*svc = corev1.Service{}
					return apierrors.NewNotFound(corev1.Resource("services"), key.Name)
				}
			}
			return nil
		},
	}
}

// A foreign same-name Service without the group-name label never reaches the
// manager's cache. The miss is confirmed against the apiserver, so the Service is
// reported as a conflict instead of being force-applied.
func TestReconcileRoleInstanceSetHeadlessService_UnlabeledForeignServiceOutsideCache(t *testing.T) {
	ctx := context.Background()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	role := &rbg.Spec.Roles[0]
	set := setWithHeadlessService(t, rbg, role, rbg.GetServiceName(role))
	foreign := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: rbg.GetServiceName(role), Namespace: "default"},
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "someone-else"}},
	}
	writes := 0
	live := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set, foreign).
		WithInterceptorFuncs(countServiceWrites(&writes)).Build()
	cached := interceptor.NewClient(live, hideUnlabeledServices())

	probe := &corev1.Service{}
	require.True(t, apierrors.IsNotFound(cached.Get(ctx, client.ObjectKeyFromObject(foreign), probe)),
		"the cache stand-in must hide the unlabeled Service")

	err := ReconcileRoleInstanceSetHeadlessService(ctx, cached, live, set)
	require.ErrorIs(t, err, ErrHeadlessServiceConflict)
	assert.Zero(t, writes)

	after := &corev1.Service{}
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(foreign), after))
	assert.Empty(t, after.OwnerReferences)
	assert.Equal(t, map[string]string{"app": "someone-else"}, after.Spec.Selector)
}

// The set's own Service being deleted is not a conflict: the reconcile waits for
// the delete event and recreates it then, without writing to the old object.
func TestReconcileRoleInstanceSetHeadlessService_OwnTerminatingServiceIsNotAConflict(t *testing.T) {
	ctx := context.Background()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	role := &rbg.Spec.Roles[0]
	set := setWithHeadlessService(t, rbg, role, rbg.GetServiceName(role))
	now := metav1.Now()
	terminating := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: rbg.GetServiceName(role), Namespace: "default",
		Labels:            rbg.GetCommonLabelsFromRole(role),
		DeletionTimestamp: &now, Finalizers: []string{"example.com/hold"},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet", Name: set.Name, UID: set.UID,
			Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true),
		}},
	}}
	writes := 0
	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set, terminating).
		WithInterceptorFuncs(countServiceWrites(&writes)).Build()

	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))
	assert.Zero(t, writes)
}

// A terminating Service that lists the set as a non-controller owner, the shape
// a Service written before the upgrade has, is the set's own Service going away:
// not a conflict, and nothing is written to it.
func TestReconcileRoleInstanceSetHeadlessService_OwnTerminatingLegacyServiceIsNotAConflict(t *testing.T) {
	ctx := context.Background()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	role := &rbg.Spec.Roles[0]
	set := setWithHeadlessService(t, rbg, role, rbg.GetServiceName(role))
	now := metav1.Now()
	terminating := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: rbg.GetServiceName(role), Namespace: "default",
		Labels:            rbg.GetCommonLabelsFromRole(role),
		DeletionTimestamp: &now, Finalizers: []string{"example.com/hold"},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet", Name: set.Name, UID: set.UID,
		}},
	}}
	writes := 0
	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set, terminating).
		WithInterceptorFuncs(countServiceWrites(&writes)).Build()

	require.NoError(t, ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set))
	assert.Zero(t, writes)
}

// A terminating Service another object controls is still a conflict, even when
// it also lists the set as a non-controller owner.
func TestReconcileRoleInstanceSetHeadlessService_TerminatingForeignServiceIsAConflict(t *testing.T) {
	ctx := context.Background()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	role := &rbg.Spec.Roles[0]
	set := setWithHeadlessService(t, rbg, role, rbg.GetServiceName(role))
	now := metav1.Now()
	terminating := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: rbg.GetServiceName(role), Namespace: "default",
		DeletionTimestamp: &now, Finalizers: []string{"example.com/hold"},
		OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "sts", UID: "sts-uid", Controller: ptr.To(true)},
			{APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet", Name: set.Name, UID: set.UID},
		},
	}}
	cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(set, terminating).Build()

	err := ReconcileRoleInstanceSetHeadlessService(ctx, cl, cl, set)
	require.ErrorIs(t, err, ErrHeadlessServiceConflict)
}

// Values the apiserver would reject are rejected when the template is read, so an
// out-of-band annotation write is handled like an unparseable one.
func TestHeadlessServiceTemplateOf_RejectsInvalidValues(t *testing.T) {
	for _, tt := range []struct{ raw, want string }{
		{raw: `{"name":"Not_DNS","selector":{"app":"x"}}`, want: "service name"},
		{raw: `{"name":"1svc","selector":{"app":"x"}}`, want: "service name"},
		{raw: `{"name":"svc","selector":{"bad key!":"x"}}`, want: "selector"},
		{raw: `{"name":"svc","selector":{"app":"bad value!"}}`, want: "selector"},
		{raw: `{"name":"svc","selector":{"app":"x"},"labels":{"app":"-x"}}`, want: "labels"},
		{raw: `{"name":"svc","selector":{"app":"x"},"annotations":{"a/b/c":"x"}}`, want: "annotations"},
	} {
		set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
			Name: "set", Namespace: "default",
			Annotations: map[string]string{constants.HeadlessServiceAnnotationKey: tt.raw},
		}}
		_, ok, err := utils.HeadlessServiceTemplateOf(set)
		require.Error(t, err, tt.raw)
		assert.False(t, ok, tt.raw)
		assert.Contains(t, err.Error(), tt.want, tt.raw)
	}
	valid := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Name: "set", Namespace: "default",
		Annotations: map[string]string{constants.HeadlessServiceAnnotationKey: `{"name":"s-rbg-worker","selector":{"rbg.workloads.x-k8s.io/name":"rbg"},"labels":{"app":"x"},"annotations":{"example.com/a":"anything goes"}}`},
	}}
	_, ok, err := utils.HeadlessServiceTemplateOf(valid)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestHeadlessServiceTemplateOf_RejectsEmptySelector(t *testing.T) {
	for _, raw := range []string{`{"name":"x"}`, `{"name":"x","selector":{}}`} {
		set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
			Name: "set", Namespace: "default",
			Annotations: map[string]string{constants.HeadlessServiceAnnotationKey: raw},
		}}
		_, ok, err := utils.HeadlessServiceTemplateOf(set)
		require.Error(t, err, raw)
		assert.False(t, ok, raw)
		assert.Contains(t, err.Error(), "empty selector", raw)
	}
}

// An unparseable recorded template is treated like a missing one, so the RBG
// render, which rewrites the annotation, can repair it instead of failing on it.
// The name the set's components use still wins, then an existing legacy Service.
func TestGetCompatibleHeadlessServiceName_InvalidAnnotationFallsBack(t *testing.T) {
	ctx := context.Background()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	role := &rbg.Spec.Roles[0]
	legacyService := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: rbg.GetWorkloadName(role), Namespace: "default"}}
	tests := []struct {
		name          string
		raw           string
		componentName string
		legacyExists  bool
		want          string
	}{
		{name: "bad json, component uses legacy name", raw: "{not json", componentName: rbg.GetWorkloadName(role), want: rbg.GetWorkloadName(role)},
		{name: "empty selector, component uses s- name", raw: `{"name":"x"}`, componentName: rbg.GetServiceName(role), want: rbg.GetServiceName(role)},
		{name: "bad json, legacy Service exists", raw: "{not json", legacyExists: true, want: rbg.GetWorkloadName(role)},
		{name: "bad json, nothing else", raw: "{not json", want: rbg.GetServiceName(role)},
		{name: "invalid service name, component uses legacy name", raw: `{"name":"Bad_Name","selector":{"app":"x"}}`, componentName: rbg.GetWorkloadName(role), want: rbg.GetWorkloadName(role)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
				Name: rbg.GetWorkloadName(role), Namespace: "default",
				Annotations: map[string]string{constants.HeadlessServiceAnnotationKey: tt.raw},
			}}
			set.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "worker", ServiceName: tt.componentName},
			}
			objs := []client.Object{set}
			if tt.legacyExists {
				objs = append(objs, legacyService.DeepCopy())
			}
			cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(objs...).Build()
			name, err := utils.GetCompatibleHeadlessServiceName(ctx, cl, rbg, role)
			require.NoError(t, err)
			assert.Equal(t, tt.want, name)
		})
	}
}

// A set written before the RoleInstanceSet controller owned the Service carries no
// recorded name. If its legacy Service is already gone, the name its components
// use still wins, so the first reconcile after an upgrade keeps the pods' subdomain.
// Only the two generated names are accepted from a component.
func TestGetCompatibleHeadlessServiceName_UnannotatedSetKeepsComponentName(t *testing.T) {
	ctx := context.Background()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}).Obj()
	role := &rbg.Spec.Roles[0]
	setUsing := func(serviceName string) *workloadsv1alpha2.RoleInstanceSet {
		set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
			Name: rbg.GetWorkloadName(role), Namespace: "default",
		}}
		set.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{
			{Name: "worker", ServiceName: serviceName},
		}
		return set
	}

	tests := []struct {
		name        string
		serviceName string
		want        string
	}{
		{name: "legacy name", serviceName: rbg.GetWorkloadName(role), want: rbg.GetWorkloadName(role)},
		{name: "s- name", serviceName: rbg.GetServiceName(role), want: rbg.GetServiceName(role)},
		{name: "custom name is not the role's Service", serviceName: "custom", want: rbg.GetServiceName(role)},
		{name: "no service name", serviceName: "", want: rbg.GetServiceName(role)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(svcTestScheme(t)).WithObjects(setUsing(tt.serviceName)).Build()
			name, err := utils.GetCompatibleHeadlessServiceName(ctx, cl, rbg, role)
			require.NoError(t, err)
			assert.Equal(t, tt.want, name)
		})
	}
}
