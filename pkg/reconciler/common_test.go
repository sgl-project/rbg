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

package reconciler

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	lwsv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

func TestConstructRoleStatue(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg",
			Namespace: "default",
		},
		Status: workloadsv1alpha2.RoleBasedGroupStatus{
			RoleStatuses: []workloadsv1alpha2.RoleStatus{
				{
					Name:            "test-role",
					Replicas:        3,
					ReadyReplicas:   2,
					UpdatedReplicas: 1,
				},
			},
		},
	}

	role := &workloadsv1alpha2.RoleSpec{
		Name:     "test-role",
		Replicas: ptr.To(int32(3)),
	}

	tests := []struct {
		name             string
		currentReplicas  int32
		currentReady     int32
		updatedReplicas  int32
		expectedReplicas int32
		expectedReady    int32
		expectedUpdated  int32
	}{
		{
			name:             "status unchanged",
			currentReplicas:  3,
			currentReady:     2,
			updatedReplicas:  1,
			expectedReplicas: 3,
			expectedReady:    2,
			expectedUpdated:  1,
		},
		{
			name:             "status changed",
			currentReplicas:  5,
			currentReady:     4,
			updatedReplicas:  3,
			expectedReplicas: 5,
			expectedReady:    4,
			expectedUpdated:  3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := ConstructRoleStatue(rbg, role, tt.currentReplicas, tt.currentReady, tt.updatedReplicas)

			assert.Equal(t, role.Name, status.Name)
			assert.Equal(t, tt.expectedReplicas, status.Replicas)
			assert.Equal(t, tt.expectedReady, status.ReadyReplicas)
			assert.Equal(t, tt.expectedUpdated, status.UpdatedReplicas)
		})
	}
}

func TestCleanupOrphanedObjs(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg",
			Namespace: "default",
			UID:       "rbg-uid",
		},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name: "valid-role",
					Annotations: map[string]string{
						constants.RoleWorkloadTypeAnnotationKey: "workloads.x-k8s.io/v1alpha1/InstanceSet",
					},
				},
			},
		},
	}

	// Create valid object (should not be deleted)
	validObj := &unstructured.Unstructured{}
	validObj.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "workloads.x-k8s.io",
		Version: "v1alpha1",
		Kind:    "InstanceSet",
	})
	validObj.SetName("test-rbg-valid-role")
	validObj.SetNamespace("default")
	validObj.SetOwnerReferences([]metav1.OwnerReference{
		{
			APIVersion: "workloads.x-k8s.io/v1alpha1",
			Kind:       "RoleBasedGroup",
			Name:       "test-rbg",
			UID:        "rbg-uid",
			Controller: ptr.To(true),
		},
	})
	validObj.SetLabels(map[string]string{
		constants.GroupNameLabelKey: "test-rbg",
	})

	orphanedObj := &unstructured.Unstructured{}
	orphanedObj.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "workloads.x-k8s.io",
		Version: "v1alpha1",
		Kind:    "InstanceSet",
	})
	orphanedObj.SetName("test-rbg-orphaned-role")
	orphanedObj.SetNamespace("default")
	orphanedObj.SetOwnerReferences([]metav1.OwnerReference{
		{
			APIVersion: "workloads.x-k8s.io/v1alpha1",
			Kind:       "RoleBasedGroup",
			Name:       "test-rbg",
			UID:        "rbg-uid",
			Controller: ptr.To(true),
		},
	})
	orphanedObj.SetLabels(map[string]string{
		constants.GroupNameLabelKey: "test-rbg",
	})

	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(validObj, orphanedObj).
		Build()

	gvk := schema.GroupVersionKind{
		Group:   "workloads.x-k8s.io",
		Version: "v1alpha1",
		Kind:    "InstanceSet",
	}

	// Execute cleanup
	err := CleanupOrphanedObjs(context.Background(), fakeClient, nil, rbg, gvk)
	assert.NoError(t, err)

	// Verify valid object still exists
	existingValidObj := &unstructured.Unstructured{}
	existingValidObj.SetGroupVersionKind(gvk)
	err = fakeClient.Get(context.Background(),
		client.ObjectKey{Name: "test-rbg-valid-role", Namespace: "default"},
		existingValidObj)
	assert.NoError(t, err)

	// Verify orphaned object was deleted
	deletedObj := &unstructured.Unstructured{}
	deletedObj.SetGroupVersionKind(gvk)
	err = fakeClient.Get(context.Background(),
		client.ObjectKey{Name: "test-rbg-orphaned-role", Namespace: "default"},
		deletedObj)
	assert.Error(t, err)
	assert.True(t, apierrors.IsNotFound(err))
}

const (
	claimTestPreviousUID = types.UID("previous-rbg-uid")
	claimTestCurrentUID  = types.UID("current-rbg-uid")
)

// claimTestWorkload builds one workload kind at the name its role maps to, already fully ready.
type claimTestWorkload struct {
	kind       string
	role       workloadsv1alpha2.RoleSpec
	object     func(meta metav1.ObjectMeta) client.Object
	empty      func() client.Object
	reconciler func(s *runtime.Scheme, c client.Client) WorkloadReconciler
	// equalOrphan builds the workload exactly as the reconciler's apply would persist it, except
	// with a UID and no controller reference: the shape left by kubectl delete --cascade=orphan
	// followed by a re-apply of the same manifest. Nil for kinds whose reconcile always patches.
	equalOrphan func(t *testing.T, s *runtime.Scheme, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec) client.Object
}

// claimTestAppliedObject converts an apply configuration into the object the apiserver would have
// persisted, stripped of owner references so it stands in for an orphaned workload.
func claimTestAppliedObject[T client.Object](t *testing.T, applyConfig any, obj T) T {
	t.Helper()
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(applyConfig)
	require.NoError(t, err)
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(raw, obj))
	obj.SetUID("pre-existing-uid")
	obj.SetGeneration(1)
	obj.SetOwnerReferences(nil)
	return obj
}

func claimTestWorkloads() []claimTestWorkload {
	return []claimTestWorkload{
		{
			kind: "RoleInstanceSet",
			role: wrappersv2.BuildStandaloneRole("worker").Obj(),
			object: func(meta metav1.ObjectMeta) client.Object {
				return &workloadsv1alpha2.RoleInstanceSet{
					ObjectMeta: meta,
					Spec:       workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To(int32(1))},
					Status: workloadsv1alpha2.RoleInstanceSetStatus{
						ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1,
					},
				}
			},
			empty: func() client.Object { return &workloadsv1alpha2.RoleInstanceSet{} },
			reconciler: func(s *runtime.Scheme, c client.Client) WorkloadReconciler {
				return NewRoleInstanceSetReconciler(s, c)
			},
		},
		{
			kind: "Deployment",
			role: wrappersv2.BuildStandaloneRole("worker").WithWorkload("apps/v1", "Deployment").Obj(),
			object: func(meta metav1.ObjectMeta) client.Object {
				return &appsv1.Deployment{
					ObjectMeta: meta,
					Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(1))},
					Status: appsv1.DeploymentStatus{
						ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1,
					},
				}
			},
			empty: func() client.Object { return &appsv1.Deployment{} },
			reconciler: func(s *runtime.Scheme, c client.Client) WorkloadReconciler {
				return NewDeploymentReconciler(s, c)
			},
			equalOrphan: func(t *testing.T, s *runtime.Scheme, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec) client.Object {
				c := fake.NewClientBuilder().WithScheme(s).Build()
				cfg, err := NewDeploymentReconciler(s, c).constructDeployApplyConfiguration(
					context.Background(), rbg, role, &appsv1.Deployment{}, nil, expectedRevisionHash)
				require.NoError(t, err)
				return claimTestAppliedObject(t, cfg, &appsv1.Deployment{})
			},
		},
		{
			kind: "StatefulSet",
			role: wrappersv2.BuildStandaloneRole("worker").WithWorkload("apps/v1", "StatefulSet").Obj(),
			object: func(meta metav1.ObjectMeta) client.Object {
				return &appsv1.StatefulSet{
					ObjectMeta: meta,
					Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1))},
					Status: appsv1.StatefulSetStatus{
						ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1,
					},
				}
			},
			empty: func() client.Object { return &appsv1.StatefulSet{} },
			reconciler: func(s *runtime.Scheme, c client.Client) WorkloadReconciler {
				return NewStatefulSetReconciler(s, c)
			},
			equalOrphan: func(t *testing.T, s *runtime.Scheme, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec) client.Object {
				c := fake.NewClientBuilder().WithScheme(s).Build()
				cfg, err := NewStatefulSetReconciler(s, c).constructStatefulSetApplyConfiguration(
					context.Background(), rbg, role, &appsv1.StatefulSet{}, expectedRevisionHash)
				require.NoError(t, err)
				sts := claimTestAppliedObject(t, cfg, &appsv1.StatefulSet{})
				// the apiserver defaults updateStrategy, and the reconcile path reads it
				sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
					Type:          appsv1.RollingUpdateStatefulSetStrategyType,
					RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(0))},
				}
				return sts
			},
		},
		{
			kind: "LeaderWorkerSet",
			role: wrappersv2.BuildLeaderWorkerRole("worker").Obj(),
			object: func(meta metav1.ObjectMeta) client.Object {
				return &lwsv1.LeaderWorkerSet{
					ObjectMeta: meta,
					Spec:       lwsv1.LeaderWorkerSetSpec{Replicas: ptr.To(int32(1))},
					Status:     lwsv1.LeaderWorkerSetStatus{Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1},
				}
			},
			empty: func() client.Object { return &lwsv1.LeaderWorkerSet{} },
			reconciler: func(s *runtime.Scheme, c client.Client) WorkloadReconciler {
				return NewLeaderWorkerSetReconciler(s, c)
			},
			equalOrphan: func(t *testing.T, s *runtime.Scheme, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec) client.Object {
				c := fake.NewClientBuilder().WithScheme(s).Build()
				cfg, err := NewLeaderWorkerSetReconciler(s, c).constructLWSApplyConfiguration(
					context.Background(), rbg, role, nil, expectedRevisionHash)
				require.NoError(t, err)
				return claimTestAppliedObject(t, cfg, &lwsv1.LeaderWorkerSet{})
			},
		},
	}
}

func claimTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, lwsv1.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	return scheme
}

func claimTestControllerRef(rbg *workloadsv1alpha2.RoleBasedGroup, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion:         workloadsv1alpha2.GroupVersion.String(),
		Kind:               "RoleBasedGroup",
		Name:               rbg.Name,
		UID:                uid,
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
}

// claimTestOwnedBy places a pre-created workload under rbg's control, for fixtures that stand in
// for a workload the RBG already manages.
func claimTestOwnedBy(rbg *workloadsv1alpha2.RoleBasedGroup) []metav1.OwnerReference {
	return []metav1.OwnerReference{claimTestControllerRef(rbg, rbg.UID)}
}

// TestWorkloadReconcilers_DoNotClaimWorkloadTheyDoNotControl covers a workload that exists under
// the name a role maps to but must not be managed: one left behind by a same-named RBG deleted in
// the background (foreign controller uid), or one that no controller owns and that does not carry
// this group's label.
func TestWorkloadReconcilers_DoNotClaimWorkloadTheyDoNotControl(t *testing.T) {
	scheme := claimTestScheme(t)

	for _, wl := range claimTestWorkloads() {
		cases := []struct {
			name   string
			owners func(rbg *workloadsv1alpha2.RoleBasedGroup) []metav1.OwnerReference
		}{
			{
				name: "left behind by a previous RBG of the same name",
				owners: func(rbg *workloadsv1alpha2.RoleBasedGroup) []metav1.OwnerReference {
					return []metav1.OwnerReference{claimTestControllerRef(rbg, claimTestPreviousUID)}
				},
			},
			{
				name:   "orphaned, without the group label",
				owners: func(*workloadsv1alpha2.RoleBasedGroup) []metav1.OwnerReference { return nil },
			},
		}

		for _, tc := range cases {
			t.Run(wl.kind+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				role := wl.role
				rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
					WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
				rbg.UID = claimTestCurrentUID

				meta := metav1.ObjectMeta{
					Name:            rbg.GetWorkloadName(&role),
					Namespace:       rbg.Namespace,
					Generation:      1,
					OwnerReferences: tc.owners(rbg),
				}
				c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wl.object(meta)).Build()
				rec := wl.reconciler(scheme, c)

				status, err := rec.ConstructRoleStatus(ctx, rbg, &role)
				require.NoError(t, err)
				assert.Zero(t, status.ReadyReplicas, "readiness must not be read from a workload the RBG does not control")
				assert.Zero(t, status.Replicas)

				ready, err := rec.CheckWorkloadReady(ctx, rbg, &role)
				require.NoError(t, err)
				assert.False(t, ready, "dependents must not start on a workload the RBG does not control")

				assert.Error(t, rec.Reconciler(ctx, rbg, &role, nil, expectedRevisionHash),
					"the role must wait for the workload to be released instead of taking it over")

				got := wl.empty()
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(wl.object(meta)), got))
				assert.Equal(t, tc.owners(rbg), got.GetOwnerReferences(), "the workload must not be adopted")
			})
		}
	}
}

// TestWorkloadReconcilers_AdoptOrphanedWorkloadCarryingGroupLabel covers the orphan hand-off:
// kubectl delete rbg --cascade=orphan strips the controller reference but leaves the group label,
// and a same-named RBG must adopt such a workload instead of wedging on it.
func TestWorkloadReconcilers_AdoptOrphanedWorkloadCarryingGroupLabel(t *testing.T) {
	scheme := claimTestScheme(t)

	for _, wl := range claimTestWorkloads() {
		t.Run(wl.kind, func(t *testing.T) {
			ctx := context.Background()
			role := wl.role
			rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
				WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
			rbg.UID = claimTestCurrentUID

			meta := metav1.ObjectMeta{
				Name:       rbg.GetWorkloadName(&role),
				Namespace:  rbg.Namespace,
				Generation: 1,
				Labels:     map[string]string{constants.GroupNameLabelKey: rbg.Name},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wl.object(meta)).Build()
			rec := wl.reconciler(scheme, c)

			status, err := rec.ConstructRoleStatus(ctx, rbg, &role)
			require.NoError(t, err)
			assert.Equal(t, int32(1), status.ReadyReplicas)

			ready, err := rec.CheckWorkloadReady(ctx, rbg, &role)
			require.NoError(t, err)
			assert.True(t, ready)

			require.NoError(t, rec.Reconciler(ctx, rbg, &role, nil, expectedRevisionHash))

			got := wl.empty()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(wl.object(meta)), got))
			controller := metav1.GetControllerOf(got)
			require.NotNil(t, controller, "the orphaned workload must be adopted")
			assert.Equal(t, claimTestCurrentUID, controller.UID)
		})
	}
}

// TestWorkloadReconcilers_ClaimTerminatingWorkloadTheyOwn pins the cleanup invariant: a workload
// that is terminating but still controlled by this rbg must stay claimable. Rejecting it would make
// the role reconcile return an error, which propagates out of reconcileRoles and skips the cleanup
// step, so a role removed from the spec would keep its leftover workload and dependents running.
func TestWorkloadReconcilers_ClaimTerminatingWorkloadTheyOwn(t *testing.T) {
	scheme := claimTestScheme(t)

	for _, wl := range claimTestWorkloads() {
		t.Run(wl.kind, func(t *testing.T) {
			ctx := context.Background()
			role := wl.role
			rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
				WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
			rbg.UID = claimTestCurrentUID

			now := metav1.Now()
			meta := metav1.ObjectMeta{
				Name:              rbg.GetWorkloadName(&role),
				Namespace:         rbg.Namespace,
				Generation:        1,
				OwnerReferences:   claimTestOwnedBy(rbg),
				DeletionTimestamp: &now,
				Finalizers:        []string{"test.finalizer/rbg"},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wl.object(meta)).Build()
			rec := wl.reconciler(scheme, c)

			require.NoError(t, rec.Reconciler(ctx, rbg, &role, nil, expectedRevisionHash),
				"a terminating workload the RBG owns must not abort the reconcile before cleanup")
		})
	}
}

// TestWorkloadReconcilers_AdoptEqualOrphan pins the skip path: an orphaned workload whose spec
// already matches the desired one must still be applied so the controller reference comes back.
// Kinds whose reconcile always patches are covered by the adoption test above.
func TestWorkloadReconcilers_AdoptEqualOrphan(t *testing.T) {
	scheme := claimTestScheme(t)

	for _, wl := range claimTestWorkloads() {
		if wl.equalOrphan == nil {
			continue
		}
		t.Run(wl.kind, func(t *testing.T) {
			ctx := context.Background()
			role := wl.role
			rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
				WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
			rbg.UID = claimTestCurrentUID

			orphan := wl.equalOrphan(t, scheme, rbg, &role)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(orphan).Build()
			rec := wl.reconciler(scheme, c)

			require.NoError(t, rec.Reconciler(ctx, rbg, &role, nil, expectedRevisionHash))

			got := wl.empty()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(orphan), got))
			controller := metav1.GetControllerOf(got)
			require.NotNil(t, controller, "an orphaned workload must be re-adopted even when its spec is already equal")
			assert.Equal(t, claimTestCurrentUID, controller.UID)
		})
	}
}

// TestWorkloadReconcilers_ManageTheirOwnWorkload is the counterpart guard: a workload the RBG does
// control is read and applied as usual, so the ownership check cannot degrade into refusing
// everything.
func TestWorkloadReconcilers_ManageTheirOwnWorkload(t *testing.T) {
	scheme := claimTestScheme(t)

	for _, wl := range claimTestWorkloads() {
		t.Run(wl.kind, func(t *testing.T) {
			ctx := context.Background()
			role := wl.role
			rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
				WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
			rbg.UID = claimTestCurrentUID

			owned := wl.object(metav1.ObjectMeta{
				Name:            rbg.GetWorkloadName(&role),
				Namespace:       rbg.Namespace,
				Generation:      1,
				OwnerReferences: []metav1.OwnerReference{claimTestControllerRef(rbg, claimTestCurrentUID)},
			})
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owned).Build()
			rec := wl.reconciler(scheme, c)

			status, err := rec.ConstructRoleStatus(ctx, rbg, &role)
			require.NoError(t, err)
			assert.Equal(t, int32(1), status.ReadyReplicas)

			ready, err := rec.CheckWorkloadReady(ctx, rbg, &role)
			require.NoError(t, err)
			assert.True(t, ready)

			require.NoError(t, rec.Reconciler(ctx, rbg, &role, nil, expectedRevisionHash))

			got := wl.empty()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(owned), got))
			controller := metav1.GetControllerOf(got)
			require.NotNil(t, controller)
			assert.Equal(t, claimTestCurrentUID, controller.UID)
		})
	}
}

// TestDeprecatedWorkloadBuildersDropRecoverAnnotation keeps the deprecated
// workload builders on the same rule as the RoleInstanceSet builder.
func TestDeprecatedWorkloadBuildersDropRecoverAnnotation(t *testing.T) {
	ctx := context.Background()
	scheme := claimTestScheme(t)
	annotations := map[string]string{
		constants.RoleInstanceRecoverAnnotationKey: "true",
		"team": "a",
	}
	newGroup := func(role workloadsv1alpha2.RoleSpec) *workloadsv1alpha2.RoleBasedGroup {
		return wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
			WithRoles([]workloadsv1alpha2.RoleSpec{role}).
			Obj()
	}

	tests := []struct {
		name  string
		build func(t *testing.T, c client.Client) client.Object
	}{
		{
			name: "Deployment",
			build: func(t *testing.T, c client.Client) client.Object {
				role := wrappersv2.BuildStandaloneRole("worker").WithWorkload("apps/v1", "Deployment").
					WithAnnotations(maps.Clone(annotations)).Obj()
				cfg, err := NewDeploymentReconciler(scheme, c).constructDeployApplyConfiguration(
					ctx, newGroup(role), &role, &appsv1.Deployment{}, nil, expectedRevisionHash)
				require.NoError(t, err)
				return claimTestAppliedObject(t, cfg, &appsv1.Deployment{})
			},
		},
		{
			name: "StatefulSet",
			build: func(t *testing.T, c client.Client) client.Object {
				role := wrappersv2.BuildStandaloneRole("worker").WithWorkload("apps/v1", "StatefulSet").
					WithAnnotations(maps.Clone(annotations)).Obj()
				cfg, err := NewStatefulSetReconciler(scheme, c).constructStatefulSetApplyConfiguration(
					ctx, newGroup(role), &role, &appsv1.StatefulSet{}, expectedRevisionHash)
				require.NoError(t, err)
				return claimTestAppliedObject(t, cfg, &appsv1.StatefulSet{})
			},
		},
		{
			name: "LeaderWorkerSet",
			build: func(t *testing.T, c client.Client) client.Object {
				role := wrappersv2.BuildLeaderWorkerRole("worker").Obj()
				role.Annotations = maps.Clone(annotations)
				cfg, err := NewLeaderWorkerSetReconciler(scheme, c).constructLWSApplyConfiguration(
					ctx, newGroup(role), &role, nil, expectedRevisionHash)
				require.NoError(t, err)
				return claimTestAppliedObject(t, cfg, &lwsv1.LeaderWorkerSet{})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workload := tt.build(t, fake.NewClientBuilder().WithScheme(scheme).Build())
			assert.NotContains(t, workload.GetAnnotations(), constants.RoleInstanceRecoverAnnotationKey)
			assert.Equal(t, "a", workload.GetAnnotations()["team"], "user annotations on the role must still reach the workload")
		})
	}
}

func TestWorkloadReconcilers_CheckWorkloadReady_MaxSkewCoordination(t *testing.T) {
	scheme := claimTestScheme(t)
	maxSkewPolicy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rbg", Namespace: "default"},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
				Name:  "skew-rule",
				Roles: []string{"worker", "peer"},
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
						MaxSkew: ptr.To(intstr.FromString("10%")),
					},
				},
			}},
		},
	}

	type state struct {
		specReplicas            *int32
		partition               *int32
		paused                  bool
		replicas                int32
		readyReplicas           int32
		updatedReplicas         int32
		updatedReadyReplicas    int32
		expectedUpdatedReplicas int32
		currentRev              string
		updateRev               string
	}
	buildObj := func(kind string, meta metav1.ObjectMeta, st state) client.Object {
		switch kind {
		case "RoleInstanceSet":
			ris := &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: meta,
				Spec: workloadsv1alpha2.RoleInstanceSetSpec{
					Replicas:       st.specReplicas,
					UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{Paused: st.paused},
				},
				Status: workloadsv1alpha2.RoleInstanceSetStatus{
					Replicas: st.replicas, ReadyReplicas: st.readyReplicas,
					UpdatedReplicas: st.updatedReplicas, UpdatedReadyReplicas: st.updatedReadyReplicas,
					ExpectedUpdatedReplicas: st.expectedUpdatedReplicas,
					CurrentRevision:         st.currentRev, UpdateRevision: st.updateRev,
				},
			}
			if st.partition != nil {
				ris.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(*st.partition))
			}
			return ris
		case "StatefulSet":
			sts := &appsv1.StatefulSet{
				ObjectMeta: meta,
				Spec:       appsv1.StatefulSetSpec{Replicas: st.specReplicas},
				Status: appsv1.StatefulSetStatus{
					Replicas: st.replicas, ReadyReplicas: st.readyReplicas,
					UpdatedReplicas: st.updatedReplicas, CurrentRevision: st.currentRev, UpdateRevision: st.updateRev,
				},
			}
			if st.partition != nil {
				sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
					Type:          appsv1.RollingUpdateStatefulSetStrategyType,
					RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: st.partition},
				}
			}
			return sts
		case "Deployment":
			return &appsv1.Deployment{
				ObjectMeta: meta,
				Spec:       appsv1.DeploymentSpec{Replicas: st.specReplicas},
				Status: appsv1.DeploymentStatus{
					Replicas: st.replicas, ReadyReplicas: st.readyReplicas, UpdatedReplicas: st.updatedReplicas,
				},
			}
		case "LeaderWorkerSet":
			lws := &lwsv1.LeaderWorkerSet{
				ObjectMeta: meta,
				Spec:       lwsv1.LeaderWorkerSetSpec{Replicas: st.specReplicas},
				Status: lwsv1.LeaderWorkerSetStatus{
					Replicas: st.replicas, ReadyReplicas: st.readyReplicas, UpdatedReplicas: st.updatedReplicas,
				},
			}
			if st.partition != nil {
				lws.Spec.RolloutStrategy.RollingUpdateConfiguration = &lwsv1.RollingUpdateConfiguration{Partition: st.partition}
			}
			return lws
		default:
			t.Fatalf("unexpected kind %q", kind)
			return nil
		}
	}

	cases := []struct {
		name           string
		st             state
		withPolicy     bool
		failPolicyRead bool
		wantReady      bool
		wantErr        bool
	}{
		{
			name:       "day-0 creation stays not ready even with maxSkew policy",
			st:         state{specReplicas: ptr.To(int32(3)), replicas: 0, readyReplicas: 0, updatedReplicas: 0, expectedUpdatedReplicas: 3},
			withPolicy: true,
			wantReady:  false,
		},
		{
			name:       "scale-up stays not ready even with maxSkew policy",
			st:         state{specReplicas: ptr.To(int32(5)), replicas: 3, readyReplicas: 3, updatedReplicas: 3, updatedReadyReplicas: 3, expectedUpdatedReplicas: 5, currentRev: "r1", updateRev: "r1"},
			withPolicy: true,
			wantReady:  false,
		},
		{
			name:       "rolling update without maxSkew policy stays not ready",
			st:         state{specReplicas: ptr.To(int32(3)), replicas: 3, readyReplicas: 2, updatedReplicas: 1, expectedUpdatedReplicas: 3, currentRev: "r1", updateRev: "r2"},
			withPolicy: false,
			wantReady:  false,
		},
		{
			name:       "rolling update with maxSkew policy and readyReplicas 0 stays not ready",
			st:         state{specReplicas: ptr.To(int32(3)), replicas: 3, readyReplicas: 0, updatedReplicas: 1, expectedUpdatedReplicas: 3, currentRev: "r1", updateRev: "r2"},
			withPolicy: true,
			wantReady:  false,
		},
		{
			name:       "rolling update with maxSkew policy and readyReplicas > 0 unblocks dependents",
			st:         state{specReplicas: ptr.To(int32(3)), replicas: 3, readyReplicas: 1, updatedReplicas: 1, expectedUpdatedReplicas: 3, currentRev: "r1", updateRev: "r2"},
			withPolicy: true,
			wantReady:  true,
		},
		{
			name:       "active non-zero partition with outstanding update work unblocks dependents",
			st:         state{specReplicas: ptr.To(int32(3)), partition: ptr.To(int32(2)), replicas: 3, readyReplicas: 2, updatedReplicas: 0, expectedUpdatedReplicas: 1, currentRev: "r1", updateRev: "r2"},
			withPolicy: true,
			wantReady:  true,
		},
		{
			name:       "completed non-zero partition with partial unavailability stays not ready",
			st:         state{specReplicas: ptr.To(int32(3)), partition: ptr.To(int32(2)), replicas: 3, readyReplicas: 2, updatedReplicas: 1, updatedReadyReplicas: 1, expectedUpdatedReplicas: 1, currentRev: "r1", updateRev: "r2"},
			withPolicy: true,
			wantReady:  false,
		},
		{
			name:           "rolling update propagates CoordinatedPolicy read error",
			st:             state{specReplicas: ptr.To(int32(3)), replicas: 3, readyReplicas: 1, updatedReplicas: 1, expectedUpdatedReplicas: 3, currentRev: "r1", updateRev: "r2"},
			failPolicyRead: true,
			wantErr:        true,
		},
		{
			name:      "nil spec replicas defaults to 1",
			st:        state{specReplicas: nil, replicas: 1, readyReplicas: 1, updatedReplicas: 1, updatedReadyReplicas: 1, expectedUpdatedReplicas: 1, currentRev: "r1", updateRev: "r1"},
			wantReady: true,
		},
		{
			name:           "steady state skips CoordinatedPolicy read",
			st:             state{specReplicas: ptr.To(int32(2)), replicas: 2, readyReplicas: 2, updatedReplicas: 2, updatedReadyReplicas: 2, expectedUpdatedReplicas: 2, currentRev: "r1", updateRev: "r1"},
			failPolicyRead: true,
			wantReady:      true,
		},
	}

	peerRole := wrappersv2.BuildStandaloneRole("peer").WithReplicas(1).Obj()
	policyReadInterceptor := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*workloadsv1alpha2.CoordinatedPolicy); ok {
				return errors.New("CoordinatedPolicy read failed")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}

	for _, wl := range claimTestWorkloads() {
		if wl.kind == "Deployment" {
			// Deployment cannot enforce partition-based skew pacing, so it never
			// uses the maxSkew readiness exception or reads CoordinatedPolicy.
			t.Run("Deployment/rolling update with maxSkew policy stays not ready", func(t *testing.T) {
				role := wl.role
				rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
					WithRoles([]workloadsv1alpha2.RoleSpec{role, peerRole}).Obj()
				meta := metav1.ObjectMeta{
					Name:            rbg.GetWorkloadName(&role),
					Namespace:       rbg.Namespace,
					OwnerReferences: claimTestOwnedBy(rbg),
				}
				deploy := buildObj("Deployment", meta, state{
					specReplicas: ptr.To(int32(3)), replicas: 3, readyReplicas: 1, updatedReplicas: 1,
				})
				c := fake.NewClientBuilder().WithScheme(scheme).
					WithObjects(deploy, maxSkewPolicy).
					WithInterceptorFuncs(policyReadInterceptor).
					Build()
				ready, err := wl.reconciler(scheme, c).CheckWorkloadReady(context.Background(), rbg, &role)
				require.NoError(t, err)
				assert.False(t, ready)
			})
			continue
		}

		for _, tc := range cases {
			t.Run(wl.kind+"/"+tc.name, func(t *testing.T) {
				role := wl.role
				rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
					WithRoles([]workloadsv1alpha2.RoleSpec{role, peerRole}).Obj()
				meta := metav1.ObjectMeta{
					Name:            rbg.GetWorkloadName(&role),
					Namespace:       rbg.Namespace,
					OwnerReferences: claimTestOwnedBy(rbg),
				}
				builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(buildObj(wl.kind, meta, tc.st))
				if tc.withPolicy {
					builder = builder.WithObjects(maxSkewPolicy)
				}
				if tc.failPolicyRead {
					builder = builder.WithInterceptorFuncs(policyReadInterceptor)
				}
				ready, err := wl.reconciler(scheme, builder.Build()).CheckWorkloadReady(context.Background(), rbg, &role)
				if tc.wantErr {
					require.Error(t, err)
					assert.False(t, ready)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.wantReady, ready)
			})
		}

		if wl.kind == "RoleInstanceSet" {
			t.Run("RoleInstanceSet/paused rolling update with maxSkew policy stays not ready", func(t *testing.T) {
				role := wl.role
				rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
					WithRoles([]workloadsv1alpha2.RoleSpec{role, peerRole}).Obj()
				meta := metav1.ObjectMeta{
					Name:            rbg.GetWorkloadName(&role),
					Namespace:       rbg.Namespace,
					OwnerReferences: claimTestOwnedBy(rbg),
				}
				ris := buildObj("RoleInstanceSet", meta, state{
					specReplicas: ptr.To(int32(3)), paused: true, replicas: 3, readyReplicas: 2,
					updatedReplicas: 1, expectedUpdatedReplicas: 3, currentRev: "r1", updateRev: "r2",
				})
				c := fake.NewClientBuilder().WithScheme(scheme).
					WithObjects(ris, maxSkewPolicy).
					WithInterceptorFuncs(policyReadInterceptor).
					Build()
				ready, err := wl.reconciler(scheme, c).CheckWorkloadReady(context.Background(), rbg, &role)
				require.NoError(t, err)
				assert.False(t, ready)
			})
		}
	}
}

// On a migration pass where the new workload's reconcile fails, the Service is not
// re-pointed, but the cleanup still runs. Deleting the StatefulSet then would let the
// garbage collector delete the Service it solely owns, so the cleanup keeps it until the
// Service carries another owner, and keeps its existing behavior otherwise. The same holds in
// the reverse direction, a role pinned back to a StatefulSet while the orphaned RoleInstanceSet
// still solely owns the Service.
func TestCleanupOrphanedObjs_DefersOldKindWorkloadUntilServiceHandoff(t *testing.T) {
	stsGVK := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"}
	risGVK := schema.GroupVersionKind{Group: "workloads.x-k8s.io", Version: "v1alpha2", Kind: "RoleInstanceSet"}
	rbgOwner := metav1.OwnerReference{
		APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleBasedGroup",
		Name: "test-rbg", UID: "rbg-uid", Controller: ptr.To(true),
	}
	stsOwner := metav1.OwnerReference{
		APIVersion: "apps/v1", Kind: "StatefulSet", Name: "test-rbg-worker", UID: "sts-uid",
	}
	risOwner := metav1.OwnerReference{
		APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet", Name: "test-rbg-worker", UID: "ris-uid",
	}

	tests := []struct {
		name         string
		workloadType string
		svcName      string
		svcOwners    []metav1.OwnerReference
		// oldIsRIS makes the orphaned workload a RoleInstanceSet (role pinned back to a
		// StatefulSet) instead of a StatefulSet.
		oldIsRIS bool
		wantKept bool
	}{
		{
			name:         "legacy service owned only by the old statefulset keeps it",
			workloadType: constants.RoleInstanceSetWorkloadType,
			svcName:      "test-rbg-worker",
			svcOwners:    []metav1.OwnerReference{stsOwner},
			wantKept:     true,
		},
		{
			name:         "s-prefixed service owned only by the old statefulset keeps it",
			workloadType: constants.RoleInstanceSetWorkloadType,
			svcName:      "s-test-rbg-worker",
			svcOwners:    []metav1.OwnerReference{stsOwner},
			wantKept:     true,
		},
		{
			name:         "service already handed over to the roleinstanceset deletes it",
			workloadType: constants.RoleInstanceSetWorkloadType,
			svcName:      "test-rbg-worker",
			svcOwners:    []metav1.OwnerReference{stsOwner, risOwner},
			wantKept:     false,
		},
		{
			name:         "no service deletes it",
			workloadType: constants.RoleInstanceSetWorkloadType,
			wantKept:     false,
		},
		{
			name:         "new kind without a headless service deletes it",
			workloadType: "apps/v1/Deployment",
			svcName:      "test-rbg-worker",
			svcOwners:    []metav1.OwnerReference{stsOwner},
			wantKept:     false,
		},
		{
			name:         "legacy service owned only by the old roleinstanceset keeps it",
			workloadType: constants.StatefulSetWorkloadType,
			svcName:      "test-rbg-worker",
			svcOwners:    []metav1.OwnerReference{risOwner},
			oldIsRIS:     true,
			wantKept:     true,
		},
		{
			name:         "s-prefixed service owned only by the old roleinstanceset keeps it",
			workloadType: constants.StatefulSetWorkloadType,
			svcName:      "s-test-rbg-worker",
			svcOwners:    []metav1.OwnerReference{risOwner},
			oldIsRIS:     true,
			wantKept:     true,
		},
		{
			name:         "service already handed over to the statefulset deletes the roleinstanceset",
			workloadType: constants.StatefulSetWorkloadType,
			svcName:      "s-test-rbg-worker",
			svcOwners:    []metav1.OwnerReference{risOwner, stsOwner},
			oldIsRIS:     true,
			wantKept:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rbg := &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbg", Namespace: "default", UID: "rbg-uid"},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{{
						Name:        "worker",
						Annotations: map[string]string{constants.RoleWorkloadTypeAnnotationKey: tt.workloadType},
					}},
				},
			}
			require.Equal(t, "s-test-rbg-worker", rbg.GetServiceName(&rbg.Spec.Roles[0]))

			oldGVK, oldUID := stsGVK, types.UID("sts-uid")
			if tt.oldIsRIS {
				oldGVK, oldUID = risGVK, types.UID("ris-uid")
			}
			old := &unstructured.Unstructured{}
			old.SetGroupVersionKind(oldGVK)
			old.SetName("test-rbg-worker")
			old.SetNamespace("default")
			old.SetUID(oldUID)
			old.SetOwnerReferences([]metav1.OwnerReference{rbgOwner})
			old.SetLabels(map[string]string{constants.GroupNameLabelKey: "test-rbg"})
			objs := []client.Object{old}
			if tt.svcName != "" {
				objs = append(objs, &corev1.Service{ObjectMeta: metav1.ObjectMeta{
					Name: tt.svcName, Namespace: "default", OwnerReferences: tt.svcOwners,
				}})
			}

			s := runtime.NewScheme()
			require.NoError(t, workloadsv1alpha2.AddToScheme(s))
			require.NoError(t, appsv1.AddToScheme(s))
			require.NoError(t, corev1.AddToScheme(s))
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()

			require.NoError(t, CleanupOrphanedObjs(context.Background(), c, nil, rbg, oldGVK))

			got := &unstructured.Unstructured{}
			got.SetGroupVersionKind(oldGVK)
			err := c.Get(context.Background(), client.ObjectKey{Name: "test-rbg-worker", Namespace: "default"}, got)
			if tt.wantKept {
				assert.NoError(t, err)
			} else {
				assert.True(t, apierrors.IsNotFound(err), "expected the old %s to be deleted, got %v", oldGVK.Kind, err)
			}
		})
	}
}

// The role's workload reconcile re-points the headless Service earlier in the same pass,
// but the informer cache usually still shows the old owner set when the cleanup runs. The
// handoff check therefore reads the Service through the uncached reader, so the old
// StatefulSet is deleted in the pass that re-pointed the Service instead of waiting for an
// event that may never come.
func TestCleanupOrphanedObjs_HandoffCheckReadsServiceThroughReader(t *testing.T) {
	stsGVK := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"}
	rbgOwner := metav1.OwnerReference{
		APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleBasedGroup",
		Name: "test-rbg", UID: "rbg-uid", Controller: ptr.To(true),
	}
	stsOwner := metav1.OwnerReference{
		APIVersion: "apps/v1", Kind: "StatefulSet", Name: "test-rbg-worker", UID: "sts-uid",
	}
	risOwner := metav1.OwnerReference{
		APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet", Name: "test-rbg-worker", UID: "ris-uid",
	}
	svcWithOwners := func(owners ...metav1.OwnerReference) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{
			Name: "s-test-rbg-worker", Namespace: "default", OwnerReferences: owners,
		}}
	}

	tests := []struct {
		name      string
		cachedSvc *corev1.Service
		liveSvc   *corev1.Service
		wantKept  bool
	}{
		{
			name:      "cache lags the re-point, live service names the roleinstanceset: deleted",
			cachedSvc: svcWithOwners(stsOwner),
			liveSvc:   svcWithOwners(stsOwner, risOwner),
			wantKept:  false,
		},
		{
			name:      "live service still owned only by the statefulset: kept",
			cachedSvc: svcWithOwners(stsOwner, risOwner),
			liveSvc:   svcWithOwners(stsOwner),
			wantKept:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rbg := &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbg", Namespace: "default", UID: "rbg-uid"},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{{
						Name:        "worker",
						Annotations: map[string]string{constants.RoleWorkloadTypeAnnotationKey: constants.RoleInstanceSetWorkloadType},
					}},
				},
			}
			sts := &unstructured.Unstructured{}
			sts.SetGroupVersionKind(stsGVK)
			sts.SetName("test-rbg-worker")
			sts.SetNamespace("default")
			sts.SetUID("sts-uid")
			sts.SetOwnerReferences([]metav1.OwnerReference{rbgOwner})
			sts.SetLabels(map[string]string{constants.GroupNameLabelKey: "test-rbg"})

			s := runtime.NewScheme()
			require.NoError(t, workloadsv1alpha2.AddToScheme(s))
			require.NoError(t, appsv1.AddToScheme(s))
			require.NoError(t, corev1.AddToScheme(s))
			cached := fake.NewClientBuilder().WithScheme(s).WithObjects(sts, tt.cachedSvc).Build()
			live := fake.NewClientBuilder().WithScheme(s).WithObjects(tt.liveSvc).Build()

			require.NoError(t, CleanupOrphanedObjs(context.Background(), cached, live, rbg, stsGVK))

			got := &appsv1.StatefulSet{}
			err := cached.Get(context.Background(), client.ObjectKey{Name: "test-rbg-worker", Namespace: "default"}, got)
			if tt.wantKept {
				assert.NoError(t, err)
			} else {
				assert.True(t, apierrors.IsNotFound(err), "expected the statefulset to be deleted, got %v", err)
			}
		})
	}
}
