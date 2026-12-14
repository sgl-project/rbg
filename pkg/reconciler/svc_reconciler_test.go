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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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

func TestServiceReconciler_reconcileHeadlessService(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(s))
	require.NoError(t, appsv1.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))

	leaderOnlyRole := wrappersv2.BuildLeaderWorkerRole("test-role-leaderonly").Obj()
	leaderOnlyRole.LeaderWorkerPattern.SharedServiceSelection = ptr.To(
		workloadsv1alpha2.SharedServiceSelectionLeaderOnly,
	)

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").WithRoles(
		[]workloadsv1alpha2.RoleSpec{
			wrappersv2.BuildStandaloneRole("test-role-statefulset").WithWorkload("apps/v1", "StatefulSet").Obj(),
			wrappersv2.BuildStandaloneRole("test-role-roleinstanceset").WithWorkload("workloads.x-k8s.io/v1alpha2", "RoleInstanceSet").Obj(),
			leaderOnlyRole,
		},
	).Obj()

	statefulset := &appsv1.StatefulSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       "StatefulSet",
			APIVersion: "apps/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			Namespace: rbg.Namespace,
			UID:       "test-sts",
		},
	}

	roleInstanceSet := &workloadsv1alpha2.RoleInstanceSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       "RoleInstanceSet",
			APIVersion: "workloads.x-k8s.io/v1alpha2",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      rbg.GetWorkloadName(&rbg.Spec.Roles[1]),
			Namespace: rbg.Namespace,
			UID:       "test-roleinstanceset",
		},
	}

	leaderOnlyRoleInstanceSet := &workloadsv1alpha2.RoleInstanceSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       "RoleInstanceSet",
			APIVersion: "workloads.x-k8s.io/v1alpha2",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      rbg.GetWorkloadName(&rbg.Spec.Roles[2]),
			Namespace: rbg.Namespace,
			UID:       "test-leaderonly-roleinstanceset",
		},
	}

	rbg.Labels = map[string]string{"app": "test"}

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(
		rbg, statefulset, roleInstanceSet, leaderOnlyRoleInstanceSet,
	).Build()

	reconciler := NewServiceReconciler(cl)
	workloads := []client.Object{statefulset, roleInstanceSet, leaderOnlyRoleInstanceSet}

	t.Run("successful reconciliation", func(t *testing.T) {
		for i := 0; i < len(rbg.Spec.Roles); i++ {
			err := reconciler.reconcileHeadlessService(context.TODO(), rbg, &rbg.Spec.Roles[i], workloads[i])
			assert.NoError(t, err)

			// Check that service was created
			svcName, _ := utils.GetCompatibleHeadlessServiceName(context.TODO(), cl, rbg, &rbg.Spec.Roles[i])
			svc := &corev1.Service{}
			err = cl.Get(context.TODO(), types.NamespacedName{Name: svcName, Namespace: rbg.Namespace}, svc)
			assert.NoError(t, err)
			assert.Equal(t, "None", svc.Spec.ClusterIP)
			assert.True(t, svc.Spec.PublishNotReadyAddresses)

			expectedSelector := map[string]string{
				constants.GroupNameLabelKey: rbg.Name,
				constants.RoleNameLabelKey:  rbg.Spec.Roles[i].Name,
			}
			if rbg.Spec.Roles[i].GetSharedServiceSelection() == workloadsv1alpha2.SharedServiceSelectionLeaderOnly {
				expectedSelector[constants.ComponentNameLabelKey] = "leader"
			}
			assert.Equal(t, expectedSelector, svc.Spec.Selector)

			// Verify owner reference
			assert.Len(t, svc.OwnerReferences, 1)
			assert.Equal(t, rbg.GetWorkloadName(&rbg.Spec.Roles[i]), svc.OwnerReferences[0].Name)
		}
	})
}

func TestServiceReconciler_reconcileHeadlessService_UsesProvidedWorkload(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(s))
	require.NoError(t, appsv1.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))

	tests := []struct {
		name     string
		role     workloadsv1alpha2.RoleSpec
		workload client.Object
	}{
		{
			name: "role instance set",
			role: wrappersv2.BuildStandaloneRole("ris-role").
				WithWorkload("workloads.x-k8s.io/v1alpha2", "RoleInstanceSet").Obj(),
			workload: &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-rbg-ris-role", Namespace: "default", UID: "ris-uid",
				},
			},
		},
		{
			name: "stateful set",
			role: wrappersv2.BuildStandaloneRole("sts-role").
				WithWorkload("apps/v1", "StatefulSet").Obj(),
			workload: &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-rbg-sts-role", Namespace: "default", UID: "sts-uid",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
				WithRoles([]workloadsv1alpha2.RoleSpec{tt.role}).Obj()
			backend := fake.NewClientBuilder().WithScheme(s).WithObjects(rbg).Build()
			reconciler := NewServiceReconciler(backend)

			require.NoError(t, reconciler.reconcileHeadlessService(
				context.Background(), rbg, &rbg.Spec.Roles[0], tt.workload,
			))

			svcName, err := utils.GetCompatibleHeadlessServiceName(
				context.Background(), backend, rbg, &rbg.Spec.Roles[0],
			)
			require.NoError(t, err)
			svc := &corev1.Service{}
			require.NoError(t, backend.Get(context.Background(), client.ObjectKey{
				Name: svcName, Namespace: rbg.Namespace,
			}, svc))
			require.Len(t, svc.OwnerReferences, 1)
			assert.Equal(t, tt.workload.GetUID(), svc.OwnerReferences[0].UID)
			assert.Equal(t, tt.role.GetWorkloadSpec().APIVersion, svc.OwnerReferences[0].APIVersion)
			assert.Equal(t, tt.role.GetWorkloadSpec().Kind, svc.OwnerReferences[0].Kind)
		})
	}
}

func TestServiceReconciler_reconcileHeadlessService_UpdatesSelectorInPlace(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))

	role := wrappersv2.BuildLeaderWorkerRole("test-role").Obj()
	role.LeaderWorkerPattern.SharedServiceSelection = ptr.To(
		workloadsv1alpha2.SharedServiceSelectionAll,
	)

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").WithRoles(
		[]workloadsv1alpha2.RoleSpec{role},
	).Obj()

	roleInstanceSet := &workloadsv1alpha2.RoleInstanceSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       "RoleInstanceSet",
			APIVersion: "workloads.x-k8s.io/v1alpha2",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			Namespace: rbg.Namespace,
			UID:       "test-roleinstanceset",
		},
	}

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(rbg, roleInstanceSet).Build()
	reconciler := NewServiceReconciler(cl)

	roleRef := &rbg.Spec.Roles[0]
	require.NoError(t, reconciler.reconcileHeadlessService(context.Background(), rbg, roleRef, roleInstanceSet))

	svcName, err := utils.GetCompatibleHeadlessServiceName(context.Background(), cl, rbg, roleRef)
	require.NoError(t, err)

	svc := &corev1.Service{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: svcName, Namespace: rbg.Namespace}, svc))
	assert.NotContains(t, svc.Spec.Selector, constants.ComponentNameLabelKey)

	roleRef.LeaderWorkerPattern.SharedServiceSelection = ptr.To(
		workloadsv1alpha2.SharedServiceSelectionLeaderOnly,
	)
	require.NoError(t, reconciler.reconcileHeadlessService(context.Background(), rbg, roleRef, roleInstanceSet))

	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: svcName, Namespace: rbg.Namespace}, svc))
	assert.Equal(t, "leader", svc.Spec.Selector[constants.ComponentNameLabelKey])
}

func TestServiceReconciler_reconcileHeadlessService_UpdatesSelectorInPlace_Reverse(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))

	role := wrappersv2.BuildLeaderWorkerRole("test-role").Obj()
	role.LeaderWorkerPattern.SharedServiceSelection = ptr.To(
		workloadsv1alpha2.SharedServiceSelectionLeaderOnly,
	)

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").WithRoles(
		[]workloadsv1alpha2.RoleSpec{role},
	).Obj()

	roleInstanceSet := &workloadsv1alpha2.RoleInstanceSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       "RoleInstanceSet",
			APIVersion: "workloads.x-k8s.io/v1alpha2",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			Namespace: rbg.Namespace,
			UID:       "test-roleinstanceset",
		},
	}

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(rbg, roleInstanceSet).Build()
	reconciler := NewServiceReconciler(cl)

	roleRef := &rbg.Spec.Roles[0]

	// Start with LeaderOnly — should have component label in selector
	require.NoError(t, reconciler.reconcileHeadlessService(context.Background(), rbg, roleRef, roleInstanceSet))

	svcName, err := utils.GetCompatibleHeadlessServiceName(context.Background(), cl, rbg, roleRef)
	require.NoError(t, err)

	svc := &corev1.Service{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: svcName, Namespace: rbg.Namespace}, svc))
	assert.Equal(t, "leader", svc.Spec.Selector[constants.ComponentNameLabelKey])

	// Switch to All — component label should be removed from selector
	roleRef.LeaderWorkerPattern.SharedServiceSelection = ptr.To(
		workloadsv1alpha2.SharedServiceSelectionAll,
	)
	require.NoError(t, reconciler.reconcileHeadlessService(context.Background(), rbg, roleRef, roleInstanceSet))

	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: svcName, Namespace: rbg.Namespace}, svc))
	assert.NotContains(t, svc.Spec.Selector, constants.ComponentNameLabelKey)
}

// A StatefulSet role may also declare a leaderWorkerPattern, but its pods never receive the
// component-name label, so the implicit LeaderOnly default must not narrow the selector there.
func TestServiceReconciler_reconcileHeadlessService_StatefulSetLeaderWorkerKeepsAllSelector(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(s))
	require.NoError(t, appsv1.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))

	role := wrappersv2.BuildLeaderWorkerRole("test-role").WithWorkload("apps/v1", "StatefulSet").Obj()
	require.Nil(t, role.LeaderWorkerPattern.SharedServiceSelection)

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").WithRoles(
		[]workloadsv1alpha2.RoleSpec{role},
	).Obj()

	statefulset := &appsv1.StatefulSet{
		TypeMeta: metav1.TypeMeta{
			Kind:       "StatefulSet",
			APIVersion: "apps/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			Namespace: rbg.Namespace,
			UID:       "test-sts",
		},
	}

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(rbg, statefulset).Build()
	reconciler := NewServiceReconciler(cl)

	roleRef := &rbg.Spec.Roles[0]
	require.NoError(t, reconciler.reconcileHeadlessService(context.Background(), rbg, roleRef, statefulset))

	svcName, err := utils.GetCompatibleHeadlessServiceName(context.Background(), cl, rbg, roleRef)
	require.NoError(t, err)

	svc := &corev1.Service{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: svcName, Namespace: rbg.Namespace}, svc))
	assert.Equal(t, map[string]string{
		constants.GroupNameLabelKey: rbg.Name,
		constants.RoleNameLabelKey:  roleRef.Name,
	}, svc.Spec.Selector)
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

// A role that moves from a StatefulSet to a RoleInstanceSet keeps its headless
// Service, and the orphan cleanup deletes the StatefulSet. When the RoleInstanceSet
// reconcile succeeds, the Service reconcile re-points the Service at it; while the
// StatefulSet is its only owner, the garbage collector would delete it together with
// the StatefulSet. A pass where the RoleInstanceSet reconcile fails never reaches the
// Service reconcile; TestCleanupOrphanedObjs_DefersOldKindWorkloadUntilServiceHandoff
// covers the cleanup side of that pass.
func TestServiceReconciler_reconcileHeadlessService_FollowsWorkloadKindChange(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(s))
	require.NoError(t, appsv1.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").WithRoles(
		[]workloadsv1alpha2.RoleSpec{
			wrappersv2.BuildStandaloneRole("worker").WithWorkload("apps/v1", "StatefulSet").Obj(),
		},
	).Obj()
	workloadName := rbg.GetWorkloadName(&rbg.Spec.Roles[0])
	statefulSet := &appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "StatefulSet"},
		ObjectMeta: metav1.ObjectMeta{Name: workloadName, Namespace: rbg.Namespace, UID: "sts-uid"},
	}
	roleInstanceSet := &workloadsv1alpha2.RoleInstanceSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet"},
		ObjectMeta: metav1.ObjectMeta{Name: workloadName, Namespace: rbg.Namespace, UID: "ris-uid"},
	}

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(rbg).Build()
	reconciler := NewServiceReconciler(cl)
	require.NoError(t, reconciler.reconcileHeadlessService(context.Background(), rbg, &rbg.Spec.Roles[0], statefulSet))

	svcName, err := utils.GetCompatibleHeadlessServiceName(context.Background(), cl, rbg, &rbg.Spec.Roles[0])
	require.NoError(t, err)
	svcKey := types.NamespacedName{Name: svcName, Namespace: rbg.Namespace}
	svc := &corev1.Service{}
	require.NoError(t, cl.Get(context.Background(), svcKey, svc))
	require.Len(t, svc.OwnerReferences, 1)
	require.Equal(t, statefulSet.UID, svc.OwnerReferences[0].UID)

	// Migrate the role as documented: remove the workload type annotation, so the
	// role renders as a RoleInstanceSet under the same name.
	delete(rbg.Spec.Roles[0].Annotations, constants.RoleWorkloadTypeAnnotationKey)
	require.Equal(t, "RoleInstanceSet", rbg.Spec.Roles[0].GetWorkloadSpec().Kind)
	require.NoError(t, reconciler.reconcileHeadlessService(context.Background(), rbg, &rbg.Spec.Roles[0], roleInstanceSet))

	require.NoError(t, cl.Get(context.Background(), svcKey, svc))
	require.Len(t, svc.OwnerReferences, 1)
	assert.Equal(t, roleInstanceSet.UID, svc.OwnerReferences[0].UID)
	assert.Equal(t, "RoleInstanceSet", svc.OwnerReferences[0].Kind)
	assert.Equal(t, "workloads.x-k8s.io/v1alpha2", svc.OwnerReferences[0].APIVersion)
}

// A Service that already names its workload as an owner must not be written again,
// even when someone else added another owner. Comparing the owner list exactly would
// turn every reconcile into a Service write after an upgrade.
func TestServiceReconciler_reconcileHeadlessService_NoWriteWhenOwnerPresent(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(s))
	require.NoError(t, appsv1.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").WithRoles(
		[]workloadsv1alpha2.RoleSpec{
			wrappersv2.BuildStandaloneRole("worker").WithWorkload("workloads.x-k8s.io/v1alpha2", "RoleInstanceSet").Obj(),
		},
	).Obj()
	roleInstanceSet := &workloadsv1alpha2.RoleInstanceSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet"},
		ObjectMeta: metav1.ObjectMeta{Name: rbg.GetWorkloadName(&rbg.Spec.Roles[0]), Namespace: rbg.Namespace, UID: "ris-uid"},
	}

	writes := 0
	countWrites := false
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(rbg).WithInterceptorFuncs(interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if countWrites {
				writes++
			}
			return c.Apply(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if countWrites {
				writes++
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if countWrites {
				writes++
			}
			return c.Update(ctx, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if countWrites {
				writes++
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	reconciler := NewServiceReconciler(cl)
	ctx := context.Background()
	require.NoError(t, reconciler.reconcileHeadlessService(ctx, rbg, &rbg.Spec.Roles[0], roleInstanceSet))

	svcName, err := utils.GetCompatibleHeadlessServiceName(ctx, cl, rbg, &rbg.Spec.Roles[0])
	require.NoError(t, err)
	svcKey := types.NamespacedName{Name: svcName, Namespace: rbg.Namespace}
	svc := &corev1.Service{}
	require.NoError(t, cl.Get(ctx, svcKey, svc))
	foreign := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "someone-else", UID: "foreign-uid"}
	svc.OwnerReferences = append([]metav1.OwnerReference{foreign}, svc.OwnerReferences...)
	require.NoError(t, cl.Update(ctx, svc))
	require.NoError(t, cl.Get(ctx, svcKey, svc))
	resourceVersion := svc.ResourceVersion

	countWrites = true
	require.NoError(t, reconciler.reconcileHeadlessService(ctx, rbg, &rbg.Spec.Roles[0], roleInstanceSet))
	assert.Zero(t, writes, "reconcile wrote a Service that already names its workload as an owner")

	require.NoError(t, cl.Get(ctx, svcKey, svc))
	assert.Equal(t, resourceVersion, svc.ResourceVersion)
	require.Len(t, svc.OwnerReferences, 2)
	assert.ElementsMatch(t, []types.UID{"foreign-uid", "ris-uid"}, []types.UID{svc.OwnerReferences[0].UID, svc.OwnerReferences[1].UID})
}
