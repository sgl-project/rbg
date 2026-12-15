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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

const expectedRevisionHash = "revision-hash-value"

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

func TestCleanupOrphanedRoleInstanceSets(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg",
			Namespace: "default",
			UID:       "rbg-uid",
		},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				// No workload annotation: the v0.10 default is RoleInstanceSet.
				{Name: "valid-role"},
			},
		},
	}
	ownerRef := metav1.OwnerReference{
		APIVersion: workloadsv1alpha2.GroupVersion.String(),
		Kind:       "RoleBasedGroup",
		Name:       "test-rbg",
		UID:        "rbg-uid",
		Controller: ptr.To(true),
	}
	groupLabels := map[string]string{constants.GroupNameLabelKey: "test-rbg"}

	validObj := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-rbg-valid-role",
			Namespace:       "default",
			Labels:          groupLabels,
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
	}
	orphanedObj := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-rbg-orphaned-role",
			Namespace:       "default",
			Labels:          groupLabels,
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
	}
	// Carries the group label but is controlled by a different RBG: the label is
	// only a list pre-filter, the controller reference is the ownership check.
	foreignObj := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg-foreign",
			Namespace: "default",
			Labels:    groupLabels,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.GroupVersion.String(),
				Kind:       "RoleBasedGroup",
				Name:       "test-rbg",
				UID:        "other-rbg-uid",
				Controller: ptr.To(true),
			}},
		},
	}

	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(validObj, orphanedObj, foreignObj).
		Build()

	err := CleanupOrphanedRoleInstanceSets(context.Background(), fakeClient, rbg)
	assert.NoError(t, err)

	// The role's own workload survives.
	err = fakeClient.Get(context.Background(),
		client.ObjectKey{Name: "test-rbg-valid-role", Namespace: "default"},
		&workloadsv1alpha2.RoleInstanceSet{})
	assert.NoError(t, err)

	// A workload left by a role removed from the spec is deleted.
	err = fakeClient.Get(context.Background(),
		client.ObjectKey{Name: "test-rbg-orphaned-role", Namespace: "default"},
		&workloadsv1alpha2.RoleInstanceSet{})
	assert.Error(t, err)
	assert.True(t, apierrors.IsNotFound(err))

	// A foreign-owned workload that merely carries the label is untouched.
	err = fakeClient.Get(context.Background(),
		client.ObjectKey{Name: "test-rbg-foreign", Namespace: "default"},
		&workloadsv1alpha2.RoleInstanceSet{})
	assert.NoError(t, err)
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
	}
}

func claimTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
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
