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

package workloads

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	apply "sigs.k8s.io/rbgs/client-go/applyconfiguration/workloads/v1alpha2"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/pkg/utils/fieldindex"
)

// TestValidateCommittedMembershipReplacesProgressing covers the KEP-502 condition
// write: an invalid committed-ordinals spec must replace any existing Progressing
// condition (including a stale Converged verdict) instead of appending a duplicate
// entry, and must record the current generation for freshness.
func TestValidateCommittedMembershipReplacesProgressing(t *testing.T) {
	ctx := context.Background()
	replicas := int32(3)
	newSet := func(prior workloadsv1alpha2.RoleInstanceSetCondition) *workloadsv1alpha2.RoleInstanceSet {
		return &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ris", Namespace: "default", Generation: 5,
				Annotations: map[string]string{
					constants.CommittedSkipOrdinalsAnnotationKey: "not-an-int-list",
				},
			},
			Spec: workloadsv1alpha2.RoleInstanceSetSpec{Replicas: &replicas},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{prior, {
					Type: workloadsv1alpha2.RoleInstanceSetDegraded, Status: corev1.ConditionFalse,
					Reason: constants.DegradedReasonAsExpected, ObservedGeneration: 5,
				}},
			},
		}
	}
	priorTime := metav1.NewTime(time.Now().Add(-time.Hour))
	cases := []struct {
		name             string
		prior            workloadsv1alpha2.RoleInstanceSetCondition
		wantLastTimeKept bool
	}{
		{
			name: "stale converged verdict is replaced",
			prior: workloadsv1alpha2.RoleInstanceSetCondition{
				Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionFalse,
				Reason: constants.ProgressingReasonConverged, LastTransitionTime: priorTime,
			},
		},
		{
			name: "active scaling reason is replaced and time preserved",
			prior: workloadsv1alpha2.RoleInstanceSetCondition{
				Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
				Reason: constants.ProgressingReasonScalingUp, LastTransitionTime: priorTime,
			},
			wantLastTimeKept: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set := newSet(tc.prior)
			var patched *workloadsv1alpha2.RoleInstanceSet
			scheme := runtime.NewScheme()
			if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
					patched = obj.(*workloadsv1alpha2.RoleInstanceSet).DeepCopy()
					return nil
				},
			}).Build()
			r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}
			if err := r.validateCommittedMembership(ctx, set); err == nil {
				t.Fatal("validation error expected")
			}
			if patched == nil {
				t.Fatal("status patch expected")
			}
			var progressing, degraded []workloadsv1alpha2.RoleInstanceSetCondition
			for _, condition := range patched.Status.Conditions {
				switch condition.Type {
				case workloadsv1alpha2.RoleInstanceSetProgressing:
					progressing = append(progressing, condition)
				case workloadsv1alpha2.RoleInstanceSetDegraded:
					degraded = append(degraded, condition)
				}
			}
			if len(degraded) != 1 || degraded[0].Status != corev1.ConditionUnknown ||
				degraded[0].Reason != constants.DegradedReasonObservationIncomplete || degraded[0].ObservedGeneration != set.Generation {
				t.Fatalf("invalid membership must invalidate the old healthy verdict, got %+v", degraded)
			}
			persisted := patched
			patched = nil
			if err := r.validateCommittedMembership(ctx, persisted); err == nil || patched != nil {
				t.Fatal("repeated validation must return the blocker without rewriting status")
			}
			if len(progressing) != 1 {
				t.Fatalf("exactly one Progressing condition expected, got %d", len(progressing))
			}
			if progressing[0].Reason != constants.ProgressingReasonInvalidSpec ||
				progressing[0].Status != corev1.ConditionTrue {
				t.Fatalf("got %+v", progressing[0])
			}
			if progressing[0].ObservedGeneration != set.Generation {
				t.Fatalf("observedGeneration = %d, want %d", progressing[0].ObservedGeneration, set.Generation)
			}
			// The preflight returns before the normal status path, so the
			// overall observedGeneration must advance with the blocker.
			if persisted.Status.ObservedGeneration != set.Generation {
				t.Fatalf("status observedGeneration = %d, want %d", persisted.Status.ObservedGeneration, set.Generation)
			}
			if tc.wantLastTimeKept && !progressing[0].LastTransitionTime.Equal(&priorTime) {
				t.Fatalf("lastTransitionTime must be preserved for a True→True transition, got %v", progressing[0].LastTransitionTime)
			}
		})
	}
}

func TestRoleInstanceSetCleanupListFailureReportsDegraded(t *testing.T) {
	const generation int64 = 4
	listErr := errors.New("RoleInstance list failed")
	exhausted := workloadsv1alpha2.RoleInstanceSetCondition{
		Type: workloadsv1alpha2.RoleInstanceSetDegraded, Status: corev1.ConditionTrue,
		Reason: constants.ProgressingReasonGroupRestartBudgetExceeded, ObservedGeneration: generation,
		LastTransitionTime: metav1.Unix(100, 0), Message: "automatic recovery exhausted",
	}
	stale := exhausted
	stale.ObservedGeneration--
	healthy := exhausted
	healthy.Status, healthy.Reason, healthy.Message = corev1.ConditionFalse, constants.DegradedReasonAsExpected, ""
	for _, tt := range []struct {
		name       string
		prior      workloadsv1alpha2.RoleInstanceSetCondition
		race       bool
		wantStatus corev1.ConditionStatus
	}{
		{name: "healthy", prior: healthy, wantStatus: corev1.ConditionUnknown},
		{name: "stale exhaustion", prior: stale, wantStatus: corev1.ConditionUnknown},
		{name: "confirmed exhaustion", prior: exhausted, wantStatus: corev1.ConditionTrue},
		{name: "concurrent exhaustion", prior: healthy, race: true, wantStatus: corev1.ConditionTrue},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			set := &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: metav1.ObjectMeta{Name: "ris", Namespace: "default", UID: "ris-uid", Generation: generation},
				Spec:       workloadsv1alpha2.RoleInstanceSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "worker"}}},
				Status: workloadsv1alpha2.RoleInstanceSetStatus{
					ObservedGeneration: generation, Replicas: 3, ReadyReplicas: 2, UpdateRevision: "target",
					RolloutReplacementState: &workloadsv1alpha2.RolloutReplacementState{UpdateRevision: "target", Replicas: 3, Partition: 1},
					Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{tt.prior, {
						Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
						Reason: constants.ProgressingReasonRoleInstanceUpdated, LastTransitionTime: metav1.Unix(200, 0),
					}},
				},
			}
			scheme := runtime.NewScheme()
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).WithStatusSubresource(set).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						return listErr
					},
					SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if tt.race {
							live := &workloadsv1alpha2.RoleInstanceSet{}
							require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(set), live))
							live.Status.Conditions[0] = exhausted
							require.NoError(t, c.Status().Update(ctx, live))
						}
						return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
					},
				}).Build()
			r := &RoleInstanceSetReconciler{client: c}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)}

			_, err := r.Reconcile(ctx, req)
			require.ErrorIs(t, err, listErr)
			require.Equal(t, tt.race, apierrors.IsConflict(err))
			got := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, c.Get(ctx, req.NamespacedName, got))
			require.Len(t, got.Status.Conditions, 2)
			degraded := got.Status.Conditions[0]
			require.Equal(t, tt.wantStatus, degraded.Status)
			require.EqualValues(t, generation, degraded.ObservedGeneration)
			if tt.wantStatus == corev1.ConditionTrue {
				require.Equal(t, exhausted, degraded)
			} else {
				require.Equal(t, constants.DegradedReasonObservationIncomplete, degraded.Reason)
			}
			wantStatus := *set.Status.DeepCopy()
			wantStatus.Conditions[0] = degraded
			require.Equal(t, wantStatus, got.Status)

			resourceVersion := got.ResourceVersion
			_, err = r.Reconcile(ctx, req)
			require.ErrorIs(t, err, listErr)
			require.NoError(t, c.Get(ctx, req.NamespacedName, got))
			require.Equal(t, resourceVersion, got.ResourceVersion, "the same observation failure must not rewrite status")
		})
	}
}

func newInstanceSetClientBuilder(scheme *runtime.Scheme) *fake.ClientBuilder {
	return fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&workloadsv1alpha2.RoleInstance{}, fieldindex.IndexNameForOwnerRefUID, func(obj client.Object) []string {
			refs := obj.GetOwnerReferences()
			uids := make([]string, 0, len(refs))
			for _, ref := range refs {
				uids = append(uids, string(ref.UID))
			}
			return uids
		})
}

type testSetBackend func(context.Context, *workloadsv1alpha2.RoleInstanceSet) (reconcile.Result, error)

func (f testSetBackend) ReconcileSet(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet) (reconcile.Result, error) {
	return f(ctx, set)
}

func (f testSetBackend) ReconcileBlocked(context.Context, *workloadsv1alpha2.RoleInstanceSet, []*workloadsv1alpha2.RoleInstance, int) error {
	panic("unexpected blocked reconciliation")
}

func TestRoleInstanceSetRetriesUnwatchedServiceConflict(t *testing.T) {
	ctx := t.Context()
	scheme := newTestScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	group := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "group", Namespace: "default", UID: "parent"}}
	role := &workloadsv1alpha2.RoleSpec{Name: "worker"}
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Name: group.GetWorkloadName(role), Namespace: group.Namespace, UID: "set-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(group, workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))},
		Labels:          group.GetCommonLabelsFromRole(role),
	}}
	set.Spec.Replicas = ptr.To(int32(0))
	set.Spec.Selector = &metav1.LabelSelector{MatchLabels: group.GetCommonLabelsFromRole(role)}
	set.Spec.SharedHeadlessService = &workloadsv1alpha2.SharedHeadlessServiceSpec{
		Name: group.GetServiceName(role), Selector: group.GetCommonLabelsFromRole(role),
	}
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: group.GetServiceName(role), Namespace: group.Namespace}}
	cache := newInstanceSetClientBuilder(scheme).WithObjects(set).Build()
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, foreign).Build()
	r := &RoleInstanceSetReconciler{client: cache, apiReader: live,
		statefulMode: testSetBackend(func(context.Context, *workloadsv1alpha2.RoleInstanceSet) (reconcile.Result, error) {
			return reconcile.Result{}, nil
		}),
	}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)}
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, result.RequeueAfter)
	require.NoError(t, live.Delete(ctx, foreign))
	result, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.True(t, result.IsZero())
	got := &corev1.Service{}
	require.NoError(t, cache.Get(ctx, client.ObjectKeyFromObject(foreign), got))
	require.True(t, metav1.IsControlledBy(got, set))
}

func TestRoleInstanceSetSharedServiceErrorPreservesInstanceRetries(t *testing.T) {
	mode := func(err error) testSetBackend {
		return func(context.Context, *workloadsv1alpha2.RoleInstanceSet) (reconcile.Result, error) {
			return reconcile.Result{}, err
		}
	}
	statefulErr, statelessErr := errors.New("stateful failure"), errors.New("stateless failure")
	for _, tc := range []struct {
		pattern constants.InstancePatternType
		wantErr error
	}{
		{constants.StatefulPattern, statefulErr},
		{constants.StatelessPattern, statelessErr},
	} {
		t.Run(string(tc.pattern), func(t *testing.T) {
			set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
				Name: "group-worker", Namespace: "default", UID: "set-uid",
				OwnerReferences: []metav1.OwnerReference{{Name: "group", UID: "parent", Controller: ptr.To(true)}},
				Annotations: map[string]string{
					constants.RoleInstancePatternKey: string(tc.pattern),
				},
			}}
			set.Spec.SharedHeadlessService = &workloadsv1alpha2.SharedHeadlessServiceSpec{Name: "invalid"}
			c := newInstanceSetClientBuilder(newTestScheme()).WithObjects(set).Build()
			r := &RoleInstanceSetReconciler{
				client: c, apiReader: c, statefulMode: mode(statefulErr), statelessMode: mode(statelessErr),
			}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)}
			_, err := r.Reconcile(t.Context(), req)
			require.ErrorContains(t, err, "invalid shared Service")
			require.ErrorIs(t, err, tc.wantErr)

			var delayed reconcile.Result
			var retry testSetBackend = func(context.Context, *workloadsv1alpha2.RoleInstanceSet) (reconcile.Result, error) {
				return delayed, nil
			}
			r.statefulMode, r.statelessMode = retry, retry
			_, err = r.Reconcile(t.Context(), req)
			require.ErrorContains(t, err, "invalid shared Service")

			delayed.RequeueAfter = time.Second
			got, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, delayed, got)

			delayed.RequeueAfter = 5 * time.Minute
			got, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, 5*time.Second, got.RequeueAfter)

			set.Spec.SharedHeadlessService = nil
			require.NoError(t, c.Update(t.Context(), set))
			got, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, delayed, got)
		})
	}
}

func TestRoleInstanceSetOwnStatusPredicate(t *testing.T) {
	base := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "set", Generation: 3, Namespace: "default"},
	}
	predicates := roleInstanceSetOwnStatusPredicate()

	// The controller's own status write: only the status changed, so the
	// update must not re-enqueue the set and skip error backoff.
	ownStatusWrite := base.DeepCopy()
	ownStatusWrite.Status.ReadyReplicas = 2
	ownStatusWrite.Status.Conditions = append(ownStatusWrite.Status.Conditions, workloadsv1alpha2.RoleInstanceSetCondition{
		Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
		Reason: "WaitingForQuota", Message: `roleinstances "quota-w-abcde" is forbidden: exceeded quota`,
	})
	if predicates.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: ownStatusWrite}) {
		t.Fatal("an own status-only update must not enqueue")
	}
	adopted := base.DeepCopy()
	adopted.OwnerReferences = []metav1.OwnerReference{{Name: "group", UID: "new-parent", Controller: ptr.To(true)}}
	require.True(t, predicates.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: adopted}))

	// Spec changes bump the generation and must enqueue.
	specChange := base.DeepCopy()
	specChange.Generation = 4
	if !predicates.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: specChange}) {
		t.Fatal("a spec change must enqueue")
	}

	// Deletion must enqueue.
	deleting := base.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	if !predicates.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: deleting}) {
		t.Fatal("a deletion update must enqueue")
	}

	// Creates and deletes always enqueue.
	if !predicates.Create(event.CreateEvent{Object: base}) {
		t.Fatal("a create must enqueue")
	}
	if !predicates.Delete(event.DeleteEvent{Object: base}) {
		t.Fatal("a delete must enqueue")
	}
}

func newTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	return scheme
}

func TestInstanceBelongsToPattern(t *testing.T) {
	setUID := types.UID("test-set-uid-1234")
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-prefill",
			UID:  setUID,
		},
	}

	tests := []struct {
		name     string
		instance *workloadsv1alpha2.RoleInstance
		pattern  constants.InstancePatternType
		want     bool
	}{
		{
			name: "stateless instance matches StatelessPattern",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-prefill-7jj4f",
					Labels: map[string]string{
						constants.RoleInstanceOwnerLabelKey: string(setUID),
					},
				},
			},
			pattern: constants.StatelessPattern,
			want:    true,
		},
		{
			name: "stateless instance missing owner label does not match StatelessPattern",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-prefill-7jj4f",
					Labels: map[string]string{},
				},
			},
			pattern: constants.StatelessPattern,
			want:    false,
		},
		{
			name: "stateless instance with wrong UID does not match StatelessPattern",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-prefill-7jj4f",
					Labels: map[string]string{
						constants.RoleInstanceOwnerLabelKey: "wrong-uid",
					},
				},
			},
			pattern: constants.StatelessPattern,
			want:    false,
		},
		{
			name: "stateful instance with ordinal matches StatefulPattern",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-prefill-0",
					Labels: map[string]string{},
				},
			},
			pattern: constants.StatefulPattern,
			want:    true,
		},
		{
			name: "stateful instance with ordinal matches empty pattern (default stateful)",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-prefill-1",
					Labels: map[string]string{},
				},
			},
			pattern: "",
			want:    true,
		},
		{
			name: "random-ID instance does not match StatefulPattern",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-prefill-7jj4f",
					Labels: map[string]string{},
				},
			},
			pattern: constants.StatefulPattern,
			want:    false,
		},
		{
			name: "stateful instance with wrong parent name does not match StatefulPattern",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "other-set-0",
					Labels: map[string]string{},
				},
			},
			pattern: constants.StatefulPattern,
			want:    false,
		},
		{
			name: "unknown pattern always matches",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "anything",
					Labels: map[string]string{},
				},
			},
			pattern: "Unknown",
			want:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := instanceBelongsToPattern(tt.instance, set, tt.pattern)
			if got != tt.want {
				t.Errorf("instanceBelongsToPattern() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCleanupStaleInstances(t *testing.T) {
	setUID := types.UID("test-set-uid-1234")
	matchLabels := map[string]string{
		"app": "test-prefill",
	}

	newTestSet := func(pattern string) *workloadsv1alpha2.RoleInstanceSet {
		return &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-prefill",
				Namespace:   "default",
				UID:         setUID,
				Annotations: map[string]string{constants.RoleInstancePatternKey: pattern},
			},
			Spec: workloadsv1alpha2.RoleInstanceSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: matchLabels},
				Replicas: ptr.To(int32(2)),
			},
		}
	}

	// stateful instance: ordinal name, no RoleInstanceOwnerLabelKey
	newStatefulInstance := func(name string) *workloadsv1alpha2.RoleInstance {
		return &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels:    matchLabels,
				OwnerReferences: []metav1.OwnerReference{
					*metav1.NewControllerRef(newTestSet("Stateful"), workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
				},
			},
		}
	}

	// stateless instance: random-ID name, has RoleInstanceOwnerLabelKey
	newStatelessInstance := func(name string) *workloadsv1alpha2.RoleInstance {
		return &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: func() map[string]string {
					l := map[string]string{
						constants.RoleInstanceOwnerLabelKey: string(setUID),
					}
					for k, v := range matchLabels {
						l[k] = v
					}
					return l
				}(),
				OwnerReferences: []metav1.OwnerReference{
					*metav1.NewControllerRef(newTestSet("Stateless"), workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
				},
			},
		}
	}

	// instance owned by another set (not controlled by our set)
	newForeignInstance := func(name string) *workloadsv1alpha2.RoleInstance {
		return &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels:    matchLabels,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "workloads.x-k8s.io/v1alpha2",
						Kind:       "RoleInstanceSet",
						Name:       "other-set",
						UID:        "other-uid",
						Controller: ptr.To(true),
					},
				},
			},
		}
	}

	tests := []struct {
		name             string
		setPattern       string
		initialInstances []*workloadsv1alpha2.RoleInstance
		wantRequeue      bool
		wantRemaining    int // expected number of instances remaining after cleanup
		wantDeletedNames []string
	}{
		{
			name:       "stateful set with matching instances: no cleanup needed",
			setPattern: string(constants.StatefulPattern),
			initialInstances: []*workloadsv1alpha2.RoleInstance{
				newStatefulInstance("test-prefill-0"),
				newStatefulInstance("test-prefill-1"),
			},
			wantRequeue:   false,
			wantRemaining: 2,
		},
		{
			name:       "stateless set with matching instances: no cleanup needed",
			setPattern: string(constants.StatelessPattern),
			initialInstances: []*workloadsv1alpha2.RoleInstance{
				newStatelessInstance("test-prefill-7jj4f"),
				newStatelessInstance("test-prefill-jdggk"),
			},
			wantRequeue:   false,
			wantRemaining: 2,
		},
		{
			name:       "switch from stateful to stateless: stale stateful instances deleted",
			setPattern: string(constants.StatelessPattern),
			initialInstances: []*workloadsv1alpha2.RoleInstance{
				newStatefulInstance("test-prefill-0"),
				newStatefulInstance("test-prefill-1"),
			},
			wantRequeue:      true,
			wantRemaining:    0,
			wantDeletedNames: []string{"test-prefill-0", "test-prefill-1"},
		},
		{
			name:       "switch from stateless to stateful: stale stateless instances deleted",
			setPattern: string(constants.StatefulPattern),
			initialInstances: []*workloadsv1alpha2.RoleInstance{
				newStatelessInstance("test-prefill-7jj4f"),
				newStatelessInstance("test-prefill-jdggk"),
			},
			wantRequeue:      true,
			wantRemaining:    0,
			wantDeletedNames: []string{"test-prefill-7jj4f", "test-prefill-jdggk"},
		},
		{
			name:       "mixed instances with stateless pattern: only stale stateful instances deleted",
			setPattern: string(constants.StatelessPattern),
			initialInstances: []*workloadsv1alpha2.RoleInstance{
				newStatelessInstance("test-prefill-7jj4f"),
				newStatefulInstance("test-prefill-0"),
			},
			wantRequeue:      true,
			wantRemaining:    1,
			wantDeletedNames: []string{"test-prefill-0"},
		},
		{
			name:       "mixed instances with stateful pattern: only stale stateless instances deleted",
			setPattern: string(constants.StatefulPattern),
			initialInstances: []*workloadsv1alpha2.RoleInstance{
				newStatefulInstance("test-prefill-0"),
				newStatelessInstance("test-prefill-7jj4f"),
			},
			wantRequeue:      true,
			wantRemaining:    1,
			wantDeletedNames: []string{"test-prefill-7jj4f"},
		},
		{
			name:       "foreign instances are not deleted",
			setPattern: string(constants.StatefulPattern),
			initialInstances: []*workloadsv1alpha2.RoleInstance{
				newStatefulInstance("test-prefill-0"),
				newForeignInstance("test-prefill-abc"),
			},
			wantRequeue:   false,
			wantRemaining: 2,
		},
		{
			name:             "no instances: no cleanup needed",
			setPattern:       string(constants.StatefulPattern),
			initialInstances: nil,
			wantRequeue:      false,
			wantRemaining:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newTestScheme()
			set := newTestSet(tt.setPattern)

			objs := []runtime.Object{set}
			for _, inst := range tt.initialInstances {
				objs = append(objs, inst)
			}

			lists := 0
			c := newInstanceSetClientBuilder(scheme).WithRuntimeObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					lists++
					return c.List(ctx, list, opts...)
				},
			}).Build()
			r := &RoleInstanceSetReconciler{
				client:   c,
				recorder: record.NewFakeRecorder(0),
			}

			instances, err := r.listAndSyncRoleInstances(context.Background(), set)
			require.NoError(t, err)
			requeue, err := r.cleanupStaleInstances(context.Background(), set, instances)
			if err != nil {
				t.Fatalf("cleanupStaleInstances() error = %v", err)
			}
			require.Equal(t, 1, lists)
			if requeue != tt.wantRequeue {
				t.Errorf("cleanupStaleInstances() requeue = %v, want %v", requeue, tt.wantRequeue)
			}

			// Verify remaining instances
			instanceList := &workloadsv1alpha2.RoleInstanceList{}
			if err := c.List(context.Background(), instanceList); err != nil {
				t.Fatalf("List instances error = %v", err)
			}
			if len(instanceList.Items) != tt.wantRemaining {
				t.Errorf("remaining instances = %d, want %d", len(instanceList.Items), tt.wantRemaining)
			}

			// Verify specific deletions
			if len(tt.wantDeletedNames) > 0 {
				remainingNames := map[string]bool{}
				for _, inst := range instanceList.Items {
					remainingNames[inst.Name] = true
				}
				for _, name := range tt.wantDeletedNames {
					if remainingNames[name] {
						t.Errorf("instance %s should have been deleted but still exists", name)
					}
				}
			}
		})
	}
}

func TestRolePortMembersOutsideSelectorSkipLifecycleAndCleanup(t *testing.T) {
	ctx := t.Context()
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "default", UID: "set-id"}}
	set.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "current"}}
	set.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/recover": "yes"}},
	}
	owned := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
		Name: "set-old", Namespace: set.Namespace, Labels: map[string]string{"app": "previous"},
		OwnerReferences: []metav1.OwnerReference{
			*metav1.NewControllerRef(set, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
		},
	}}
	referenced := owned.DeepCopy()
	referenced.Name = "other"
	referenced.Labels = set.Spec.Selector.MatchLabels
	referenced.OwnerReferences[0].Controller = ptr.To(false)
	c := newInstanceSetClientBuilder(newTestScheme()).WithObjects(set, owned, referenced).Build()
	r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}

	members, err := r.listAndSyncRoleInstances(ctx, set)
	require.NoError(t, err)
	require.Len(t, members.owned, 1)
	require.Equal(t, owned.Name, members.owned[0].Name)
	requeue, err := r.cleanupStaleInstances(ctx, set, members)
	require.NoError(t, err)
	require.False(t, requeue)
	for _, instance := range []*workloadsv1alpha2.RoleInstance{owned, referenced} {
		live := &workloadsv1alpha2.RoleInstance{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
		require.Nil(t, live.Spec.Lifecycle)
	}
}

// A stale-pattern instance whose set configures preDelete waits until the
// reserved finalizer is installed: deleting first would skip the hook.
func TestCleanupStaleInstancesWaitsForPreDeleteFinalizer(t *testing.T) {
	setUID := types.UID("gate-set-uid")
	matchLabels := map[string]string{"app": "gate-app"}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "gate-set",
			Namespace:   "default",
			UID:         setUID,
			Annotations: map[string]string{constants.RoleInstancePatternKey: string(constants.StatefulPattern)},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: matchLabels},
			Replicas: ptr.To(int32(1)),
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Lifecycle: &workloadsv1alpha2.RoleInstanceLifecycle{
						PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{
							SignalLabels: map[string]string{"consumer.example/drain": "true"},
						},
					},
				},
			},
		},
	}
	stale := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gate-set-random",
			Namespace: "default",
			Labels:    matchLabels,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(set, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
			},
		},
	}
	ready := stale.DeepCopy()
	ready.Name = "gate-set-other"
	ready.UID = types.UID("gate-set-other-uid")
	ready.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer}

	scheme := newTestScheme()
	c := newInstanceSetClientBuilder(scheme).WithRuntimeObjects(set, stale).Build()
	r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}

	instances, err := r.listAndSyncRoleInstances(context.Background(), set)
	require.NoError(t, err)
	requeue, err := r.cleanupStaleInstances(context.Background(), set, instances)
	if err != nil || !requeue {
		t.Fatalf("must wait for the guard before dispatch, got requeue=%v, err=%v", requeue, err)
	}
	if err := c.Create(context.Background(), ready); err != nil {
		t.Fatal(err)
	}
	instances, err = r.listAndSyncRoleInstances(context.Background(), set)
	require.NoError(t, err)
	requeue, err = r.cleanupStaleInstances(context.Background(), set, instances)
	if err != nil {
		t.Fatalf("cleanupStaleInstances() error = %v", err)
	}
	if !requeue {
		t.Fatal("deleting the finalizer-bearing instance must report a requeue")
	}

	live := &workloadsv1alpha2.RoleInstance{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(stale), live); err != nil {
		t.Fatalf("the instance without the finalizer must survive: %v", err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(ready), live); err != nil {
		t.Fatalf("the finalizer-bearing instance must still be visible: %v", err)
	}
	if live.DeletionTimestamp == nil {
		t.Fatal("the instance with the finalizer must start deleting")
	}
}

// A lifecycle snapshot patch records the generation it creates in the same
// write, so the phase machine can treat the bump as lifecycle-only instead of
// a spec-driven workload update, in any phase.
func TestSyncRoleInstanceLifecycleSnapshotsRecordsGenerationMarker(t *testing.T) {
	setUID := types.UID("latch-set-uid")
	matchLabels := map[string]string{"app": "latch-app"}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "latch-set",
			Namespace: "default",
			UID:       setUID,
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: matchLabels},
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Lifecycle: &workloadsv1alpha2.RoleInstanceLifecycle{
						PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{
							SignalLabels: map[string]string{"consumer.example/recover": "true"},
						},
					},
				},
			},
		},
	}
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "recovering-0",
			Namespace:  "default",
			UID:        types.UID("recovering-0-uid"),
			Generation: 2,
			Labels:     matchLabels,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(set, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			Phase:                       workloadsv1alpha2.RoleInstancePhaseRecovering,
			ObservedGeneration:          1,
			LastPhaseCompleteGeneration: 1,
		},
	}

	scheme := newTestScheme()
	c := newInstanceSetClientBuilder(scheme).
		WithStatusSubresource(&workloadsv1alpha2.RoleInstance{}).
		WithRuntimeObjects(set, instance).
		Build()
	r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}

	// Schemaless templates written before KEP-527 can contain unknown keys.
	// They must not trigger a spec or metadata patch on existing instances.
	legacy := set.DeepCopy()
	legacy.Spec.RoleInstanceTemplate.Lifecycle = nil
	require.NoError(t, json.Unmarshal([]byte(`{"lifecycle":{"legacyKey":true}}`), &legacy.Spec.RoleInstanceTemplate))
	require.NotNil(t, legacy.Spec.RoleInstanceTemplate.Lifecycle)
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(instance), live))
	before := live.ResourceVersion
	_, err := r.listAndSyncRoleInstances(context.Background(), legacy)
	require.NoError(t, err)
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(instance), live))
	require.Equal(t, before, live.ResourceVersion)
	require.Nil(t, live.Spec.Lifecycle)

	members, err := r.listAndSyncRoleInstances(context.Background(), set)
	require.NoError(t, err)
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(instance), live))
	require.Len(t, members.owned, 1)
	require.Equal(t, live.ResourceVersion, members.owned[0].ResourceVersion)
	if got := live.Annotations[constants.RoleInstanceLifecycleSnapshotGenerationAnnotationKey]; got != "2:3" {
		t.Fatalf("lifecycle snapshot generation marker = %q, want 2:3 (base generation 2 + one spec write)",
			got)
	}
}

// An active set propagates snapshot changes to deleting instances while
// the reserved finalizer still holds them.
func TestSyncRoleInstanceLifecycleSnapshotsUpdatesDeletingInstances(t *testing.T) {
	setUID := types.UID("escape-set-uid")
	matchLabels := map[string]string{"app": "escape-app"}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "escape-set",
			Namespace: "default",
			UID:       setUID,
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: matchLabels},
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Lifecycle: nil,
				},
			},
		},
	}
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "stuck-0",
			Namespace:         "default",
			UID:               types.UID("stuck-0-uid"),
			Generation:        2,
			Labels:            matchLabels,
			DeletionTimestamp: ptr.To(metav1.Now()),
			Finalizers:        []string{constants.RoleInstancePreDeleteFinalizer, "test.rbg.io/hold"},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(set, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Lifecycle: &workloadsv1alpha2.RoleInstanceLifecycle{
				PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{
					SignalLabels: map[string]string{"consumer.example/drain": "true"},
				},
			},
		},
	}

	scheme := newTestScheme()
	c := newInstanceSetClientBuilder(scheme).
		WithStatusSubresource(&workloadsv1alpha2.RoleInstance{}).
		WithRuntimeObjects(set, instance).
		Build()
	r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}

	if _, err := r.listAndSyncRoleInstances(context.Background(), set); err != nil {
		t.Fatalf("listAndSyncRoleInstances() error = %v", err)
	}
	live := &workloadsv1alpha2.RoleInstance{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
		t.Fatal(err)
	}
	if live.Spec.Lifecycle != nil {
		t.Fatal("removing the preDelete hook must reach the deleting instance so its deletion can continue")
	}
}

// The controller must fail safely when admission is bypassed: lifecycle
// configuration on a Stateless set is rejected and never propagated to its
// instances.
func TestSyncRoleInstanceLifecycleSnapshotsRejectsStatelessPattern(t *testing.T) {
	setUID := types.UID("stateless-set-uid")
	matchLabels := map[string]string{"app": "stateless-app"}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "stateless-set",
			Namespace:   "default",
			UID:         setUID,
			Annotations: map[string]string{constants.RoleInstancePatternKey: string(constants.StatelessPattern)},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: matchLabels},
			Replicas: ptr.To(int32(1)),
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Lifecycle: &workloadsv1alpha2.RoleInstanceLifecycle{
						PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{
							SignalLabels: map[string]string{"consumer.example/recover": "true"},
						},
					},
				},
			},
		},
	}
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stateless-0",
			Namespace: "default",
			Labels:    matchLabels,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(set, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
			},
		},
	}

	scheme := newTestScheme()
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&workloadsv1alpha2.RoleInstance{}).
		WithRuntimeObjects(set, instance).
		Build()
	r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}

	_, err := r.listAndSyncRoleInstances(context.Background(), set)
	if err == nil {
		t.Fatal("listAndSyncRoleInstances() must reject lifecycle hooks on a Stateless set")
	}

	live := &workloadsv1alpha2.RoleInstance{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
		t.Fatal(err)
	}
	if live.Spec.Lifecycle != nil {
		t.Fatalf("the Stateless instance must not receive lifecycle configuration, got %+v", live.Spec.Lifecycle)
	}
}

// A Foreground-deleted set must hand its preDelete-protected RoleInstances
// to the drain path: the controller deletes finalizer-held RIs with
// Background propagation, so the Foreground cascade above the set cannot be
// rejected by the RI guard and wedge the owner in foregroundDeletion.
func TestForegroundDeletedSetDrainsPreDeleteInstances(t *testing.T) {
	setUID := types.UID("drain-set-uid")
	matchLabels := map[string]string{"app": "drain-app"}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "drain-set",
			Namespace:         "default",
			UID:               setUID,
			DeletionTimestamp: ptr.To(metav1.Now()),
			Finalizers:        []string{metav1.FinalizerDeleteDependents},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: matchLabels},
			Replicas: ptr.To(int32(2)),
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Lifecycle: &workloadsv1alpha2.RoleInstanceLifecycle{
						PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{
							SignalLabels: map[string]string{"consumer.example/drain": "true"},
						},
					},
				},
			},
		},
	}
	owned := func(name string) *workloadsv1alpha2.RoleInstance {
		return &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  "default",
				Labels:     matchLabels,
				Finalizers: []string{constants.RoleInstancePreDeleteFinalizer},
				OwnerReferences: []metav1.OwnerReference{
					*metav1.NewControllerRef(set, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
				},
			},
		}
	}
	draining := owned("drain-0")
	draining.UID = types.UID("drain-0-uid")
	pending := owned("drain-1")
	pending.UID = types.UID("drain-1-uid")
	pending.Labels = map[string]string{"app": "previous-selector"}
	alreadyDeleting := owned("drain-2")
	alreadyDeleting.UID = types.UID("drain-2-uid")
	alreadyDeleting.DeletionTimestamp = ptr.To(metav1.Now())
	unprotected := owned("drain-3")
	unprotected.UID = types.UID("drain-3-uid")
	unprotected.Finalizers = nil
	foreign := owned("drain-4")
	foreign.UID = types.UID("drain-4-uid")
	foreign.OwnerReferences = nil

	scheme := newTestScheme()
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(set, draining, pending, alreadyDeleting, unprotected, foreign).
		Build()
	r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}

	if err := r.drainPreDeleteInstances(context.Background(), set); err != nil {
		t.Fatalf("drainPreDeleteInstances() error = %v", err)
	}

	for name, deleting := range map[string]bool{
		draining.Name:        true,
		pending.Name:         true,
		alreadyDeleting.Name: true,
		unprotected.Name:     false,
		foreign.Name:         false,
	} {
		live := &workloadsv1alpha2.RoleInstance{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, live); err != nil {
			t.Fatalf("get instance %s: %v", name, err)
		}
		if (live.DeletionTimestamp != nil) != deleting {
			t.Fatalf("instance %s deleting = %v, want %v", name, live.DeletionTimestamp != nil, deleting)
		}
	}
}

// A conflict must reselect the member before writing again. A concurrent
// apply could otherwise cause an annotation-only write predicting a future
// spec generation, and a same-name replacement may have another owner.
func TestPatchLifecycleSnapshotReselectsAfterConflict(t *testing.T) {
	matchLabels := map[string]string{"app": "conflict-app"}
	desired := &workloadsv1alpha2.RoleInstanceLifecycle{
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/recover": "true"},
		},
	}
	// The stored object already carries the desired lifecycle with a newer
	// resourceVersion; the caller's copy is stale.
	stored := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "instance-0",
			Namespace:       "default",
			Generation:      2,
			ResourceVersion: "2",
			Labels:          matchLabels,
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{Lifecycle: desired.DeepCopy()},
	}
	stale := stored.DeepCopy()
	stale.ResourceVersion = "1"
	stale.Spec.Lifecycle = nil

	scheme := newTestScheme()
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&workloadsv1alpha2.RoleInstance{}).
		WithObjects(stored).
		Build()
	r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}

	if err := r.patchLifecycleSnapshot(context.Background(), stale, desired); !apierrors.IsConflict(err) {
		t.Fatalf("expected conflict to reselect members, got %v", err)
	}

	live := &workloadsv1alpha2.RoleInstance{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(stored), live); err != nil {
		t.Fatal(err)
	}
	if _, exists := live.Annotations[constants.RoleInstanceLifecycleSnapshotGenerationAnnotationKey]; exists {
		t.Fatal("no generation marker must be written when the concurrent write already applied the lifecycle")
	}
	if !equality.Semantic.DeepEqual(live.Spec.Lifecycle, desired) {
		t.Fatalf("stored lifecycle = %+v, want the concurrently applied snapshot", live.Spec.Lifecycle)
	}
}

// The RoleInstanceSet webhook routing label tracks the lifecycle
// configuration: it is added for lifecycle-configured sets (standalone ones
// included) and removed when the last hook is removed.
func TestSyncRoleInstanceLifecycleSnapshotsSyncsRoutingLabel(t *testing.T) {
	buildSet := func(lifecycle *workloadsv1alpha2.RoleInstanceLifecycle) *workloadsv1alpha2.RoleInstanceSet {
		return &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "routing-set",
				Namespace: "default",
				UID:       types.UID("routing-set-uid"),
				Labels:    map[string]string{},
			},
			Spec: workloadsv1alpha2.RoleInstanceSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "routing"}},
				RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
					RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{Lifecycle: lifecycle},
				},
			},
		}
	}
	hooks := &workloadsv1alpha2.RoleInstanceLifecycle{
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/recover": "true"},
		},
	}
	set := buildSet(hooks)
	scheme := newTestScheme()
	c := newInstanceSetClientBuilder(scheme).
		WithStatusSubresource(&workloadsv1alpha2.RoleInstance{}).
		WithRuntimeObjects(set).
		Build()
	r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}

	if _, err := r.listAndSyncRoleInstances(context.Background(), set); err != nil {
		t.Fatalf("listAndSyncRoleInstances() error = %v", err)
	}
	live := &workloadsv1alpha2.RoleInstanceSet{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(set), live); err != nil {
		t.Fatal(err)
	}
	if got := live.Labels[constants.RoleInstanceLifecycleConfiguredLabelKey]; got != "true" {
		t.Fatalf("routing label = %q, want true", got)
	}

	// Removing the last hook removes the label: the webhook stops routing
	// this set even if the label was written by an older controller.
	live.Spec.RoleInstanceTemplate.Lifecycle = nil
	if err := c.Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	if _, err := r.listAndSyncRoleInstances(context.Background(), live); err != nil {
		t.Fatalf("listAndSyncRoleInstances() error = %v", err)
	}
	updated := &workloadsv1alpha2.RoleInstanceSet{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(set), updated); err != nil {
		t.Fatal(err)
	}
	if _, exists := updated.Labels[constants.RoleInstanceLifecycleConfiguredLabelKey]; exists {
		t.Fatal("the routing label must be removed when the last hook is removed")
	}
}

// An Orphan (or Background) delete of the set must not start deleting the
// finalizer-held RoleInstances: an Orphan delete is an explicit request to
// keep the children, and a Background cascade is accepted by the RI guard and
// drains on its own. Only the Foreground cascade can wedge.
func TestOrphanDeletedSetKeepsPreDeleteInstances(t *testing.T) {
	setUID := types.UID("orphan-set-uid")
	matchLabels := map[string]string{"app": "orphan-app"}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "orphan-set",
			Namespace:         "default",
			UID:               setUID,
			DeletionTimestamp: ptr.To(metav1.Now()),
			// An Orphan delete adds the GC orphan finalizer, not
			// foregroundDeletion: the children are meant to be kept.
			Finalizers: []string{metav1.FinalizerOrphanDependents},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: matchLabels},
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Lifecycle: &workloadsv1alpha2.RoleInstanceLifecycle{
						PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{
							SignalLabels: map[string]string{"consumer.example/drain": "true"},
						},
					},
				},
			},
		},
	}
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "orphan-0",
			Namespace:  "default",
			UID:        types.UID("orphan-0-uid"),
			Labels:     matchLabels,
			Finalizers: []string{constants.RoleInstancePreDeleteFinalizer},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(set, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
			},
		},
	}

	scheme := newTestScheme()
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(set, instance).
		Build()
	r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}

	if err := r.drainPreDeleteInstances(context.Background(), set); err != nil {
		t.Fatalf("drainPreDeleteInstances() error = %v", err)
	}
	live := &workloadsv1alpha2.RoleInstance{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
		t.Fatal(err)
	}
	if live.DeletionTimestamp != nil {
		t.Fatal("an Orphan delete of the set must not start deleting finalizer-held RoleInstances")
	}
}

// The set-side fail-safe must validate the lifecycle configuration itself,
// not only the pattern: a standalone set created before the routing label
// lands (or with webhooks disabled) otherwise arms preUpdate with a
// reserved-prefix signal key that overwrites controller-owned labels.
func TestSyncRoleInstanceLifecycleSnapshotsRejectsInvalidLifecycle(t *testing.T) {
	setUID := types.UID("invalid-set-uid")
	matchLabels := map[string]string{"app": "invalid-app"}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "invalid-set",
			Namespace: "default",
			UID:       setUID,
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: matchLabels},
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Lifecycle: &workloadsv1alpha2.RoleInstanceLifecycle{
						PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{
							SignalLabels: map[string]string{
								constants.RoleInstanceLifecycleHookStateKey: "Terminating",
							},
						},
					},
				},
			},
		},
	}
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "invalid-0",
			Namespace: "default",
			Labels:    matchLabels,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(set, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
			},
		},
	}

	scheme := newTestScheme()
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&workloadsv1alpha2.RoleInstance{}).
		WithRuntimeObjects(set, instance).
		Build()
	r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}

	_, err := r.listAndSyncRoleInstances(context.Background(), set)
	if err == nil || !strings.Contains(err.Error(), "role-instance-hook-state") {
		t.Fatalf("listAndSyncRoleInstances() error = %v, want a rejection naming the reserved key", err)
	}
	_, err = r.listAndSyncRoleInstances(context.Background(), set)
	require.Error(t, err)
	require.Len(t, r.recorder.(*record.FakeRecorder).Events, 1)

	live := &workloadsv1alpha2.RoleInstance{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
		t.Fatal(err)
	}
	if live.Spec.Lifecycle != nil {
		t.Fatalf("an invalid lifecycle must not propagate to RoleInstances, got %+v", live.Spec.Lifecycle)
	}
}

func TestLifecycleInstanceFailureIsolation(t *testing.T) {
	for _, operation := range []string{"snapshot", "drain"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			selector := map[string]string{"app": "test"}
			set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "default", UID: "set-id"}}
			set.Spec.Selector = &metav1.LabelSelector{MatchLabels: selector}
			set.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
				PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/drain": "yes"}},
			}
			if operation == "drain" {
				set.DeletionTimestamp = ptr.To(metav1.Now())
				set.Finalizers = []string{metav1.FinalizerDeleteDependents}
			}
			attempts := 0
			failure := errors.New("denied first member")
			builder := newInstanceSetClientBuilder(newTestScheme()).WithObjects(set)
			for _, name := range []string{"set-0", "set-1"} {
				builder.WithObjects(&workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
					Name: name, Namespace: set.Namespace, UID: types.UID(name),
					Labels:     selector,
					Finalizers: []string{constants.RoleInstancePreDeleteFinalizer},
					OwnerReferences: []metav1.OwnerReference{
						*metav1.NewControllerRef(set, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
					},
				}})
			}
			c := builder.WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*workloadsv1alpha2.RoleInstance); ok {
						attempts++
						if attempts == 1 {
							return failure
						}
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					attempts++
					if attempts == 1 {
						return failure
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).Build()
			r := &RoleInstanceSetReconciler{client: c, recorder: record.NewFakeRecorder(10)}
			reconcileMembers := func() error {
				if operation == "drain" {
					return r.drainPreDeleteInstances(ctx, set)
				}
				_, err := r.listAndSyncRoleInstances(ctx, set)
				return err
			}
			require.ErrorIs(t, reconcileMembers(), failure)
			require.Equal(t, 2, attempts)
			require.NoError(t, reconcileMembers())
			require.Equal(t, 3, attempts, "retry only the failed member")
		})
	}
}

func TestPersistRolePorts(t *testing.T) {
	requests := portallocator.RolePortRequests{"worker": {"worker.http", "worker.rpc"}}
	newSet := func() *workloadsv1alpha2.RoleInstanceSet {
		return &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
			Name: "workers", Namespace: "default", UID: "set-uid", ResourceVersion: "23",
			Annotations: map[string]string{"worker.http": "32001", "worker.old": "32002", "team": "serve"},
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager: portallocator.RolePortFieldManager, Operation: metav1.ManagedFieldsOperationApply,
				FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{"f:worker.old":{}}}}`)},
			}},
		}}
	}
	external := metav1.ManagedFieldsEntry{Manager: "external", Operation: metav1.ManagedFieldsOperationApply,
		FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{"f:worker.rpc":{}}}}`)}}
	for _, tc := range []struct {
		name                            string
		legacy, invalid, blocked, stale bool
	}{
		{name: "retain an earlier revision without claiming a preset", stale: true},
		{name: "repair a damaged value", invalid: true},
		{name: "do not take a key from another apply manager", invalid: true, blocked: true},
		{name: "handoff survives an unrelated blocked repair", legacy: true, invalid: true, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := newSet()
			want := map[string]string{"worker.old": "32002"}
			if tc.legacy {
				set.ManagedFields = append(set.ManagedFields, metav1.ManagedFieldsEntry{Manager: "rbg", Operation: metav1.ManagedFieldsOperationUpdate,
					FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{"f:worker.http":{},"f:team":{}}}}`)}})
				want["worker.http"] = "32001"
			}
			if tc.invalid {
				set.Annotations["worker.rpc"] = "invalid"
			}
			if tc.blocked {
				set.ManagedFields = append(set.ManagedFields, external)
			} else {
				want["worker.rpc"] = "31001"
			}
			calls := 0
			c := fake.NewClientBuilder().WithScheme(newTestScheme()).WithInterceptorFuncs(interceptor.Funcs{
				Apply: func(_ context.Context, _ client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
					calls++
					options := (&client.ApplyOptions{}).ApplyOptions(opts)
					require.Equal(t, portallocator.RolePortFieldManager, options.FieldManager)
					require.Equal(t, tc.invalid && !tc.blocked, ptr.Deref(options.Force, false))
					config := obj.(*apply.RoleInstanceSetApplyConfiguration)
					require.Equal(t, set.UID, *config.UID)
					require.Equal(t, set.ResourceVersion, *config.ResourceVersion)
					require.Nil(t, config.Spec)
					require.Equal(t, want, config.Annotations)
					if tc.stale {
						return apierrors.NewConflict(workloadsv1alpha2.GroupVersion.WithResource("roleinstancesets").GroupResource(), set.Name, errors.New("stale"))
					}
					return nil
				},
			}).Build()
			r := &RoleInstanceSetReconciler{client: c}
			original := set.DeepCopy()
			err := r.persistRolePorts(t.Context(), set, requests, map[string]string{"worker.rpc": "31001"})
			switch {
			case tc.stale:
				require.True(t, apierrors.IsConflict(err))
			case tc.blocked:
				require.ErrorContains(t, err, "external")
			default:
				require.NoError(t, err)
			}
			require.Equal(t, original, set)
			if tc.legacy || !tc.blocked {
				require.Equal(t, 1, calls)
			} else {
				require.Zero(t, calls)
			}
			calls = 0
			require.NoError(t, r.persistRolePorts(t.Context(), newSet(), portallocator.RolePortRequests{"worker": {"worker.http", "worker.old"}}, nil))
			require.Zero(t, calls)
		})
	}
}

type blockedBackend struct {
	testSetBackend
	active  []*workloadsv1alpha2.RoleInstance
	surplus int
	err     error
}

func (b *blockedBackend) ReconcileBlocked(_ context.Context, _ *workloadsv1alpha2.RoleInstanceSet, active []*workloadsv1alpha2.RoleInstance, surplus int) error {
	b.active, b.surplus = active, surplus
	return b.err
}

func TestReportPortErrorRefreshesStatus(t *testing.T) {
	for _, mode := range []string{"Stateful", "Stateless"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
				Name: "worker", Namespace: "default", UID: "set", Generation: 2,
				Annotations: map[string]string{constants.RoleInstancePatternKey: mode},
			}}
			set.Spec.Replicas = ptr.To[int32](3)
			set.Spec.MinReadySeconds = 600
			set.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(1))
			set.Status = workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: 1, CurrentRevision: "worker-old", UpdateRevision: "worker-old",
				Replicas: 3, ReadyReplicas: 3, AvailableReplicas: 3, UpdatedReplicas: 3, UpdatedReadyReplicas: 3,
				CollisionCount: ptr.To[int32](9), LabelSelector: "role=worker",
				RolloutReplacementState: &workloadsv1alpha2.RolloutReplacementState{UpdateRevision: "worker-old", Replicas: 3, Partition: 1},
			}
			ri := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
				Name: "worker-0", Labels: map[string]string{appsv1.ControllerRevisionHashLabelKey: "worker-old", constants.RoleInstanceOwnerLabelKey: "set"},
			}}
			ri.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{{
				Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now(),
			}}
			if mode == string(constants.StatefulPattern) {
				ri.Labels["role"] = "worker"
			}
			terminating := ri.DeepCopy()
			terminating.Name, terminating.DeletionTimestamp = "worker-1", ptr.To(metav1.Now())
			outside := ri.DeepCopy()
			outside.Name, outside.Labels = "worker-2", nil
			members := &roleInstanceSetMembers{
				owned:    []*workloadsv1alpha2.RoleInstance{ri, terminating, outside},
				selector: labels.SelectorFromSet(labels.Set{"role": "worker"}),
			}
			c := fake.NewClientBuilder().WithScheme(newTestScheme()).WithStatusSubresource(set).WithObjects(set).Build()
			rec := record.NewFakeRecorder(10)
			r := &RoleInstanceSetReconciler{client: c, recorder: rec}
			cause := errors.New("requested 51 ports")
			read := func() *workloadsv1alpha2.RoleInstanceSet {
				live := &workloadsv1alpha2.RoleInstanceSet{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(set), live))
				return live
			}
			before := read()
			backend := &blockedBackend{err: errors.New("refresh failed")}
			conflict := apierrors.NewConflict(workloadsv1alpha2.GroupVersion.WithResource("roleinstancesets").GroupResource(), set.Name, errors.New("stale"))
			require.ErrorIs(t, r.reconcileBlockedPorts(ctx, before, members, backend, conflict), conflict)
			require.Nil(t, backend.active)
			require.Equal(t, before.ResourceVersion, read().ResourceVersion)

			err := r.reconcileBlockedPorts(ctx, before, members, backend, cause)
			require.ErrorIs(t, err, cause)
			require.ErrorIs(t, err, backend.err)
			instances := backend.active
			require.Equal(t, []*workloadsv1alpha2.RoleInstance{ri}, instances)
			require.Zero(t, backend.surplus)
			got := read()
			require.Equal(t, set.Generation, got.Status.ObservedGeneration)
			require.EqualValues(t, 1, got.Status.Replicas)
			require.EqualValues(t, 1, got.Status.ReadyReplicas)
			require.Zero(t, got.Status.AvailableReplicas)
			require.Zero(t, got.Status.UpdatedReplicas)
			require.Zero(t, got.Status.UpdatedReadyReplicas)
			require.EqualValues(t, 2, got.Status.ExpectedUpdatedReplicas)
			require.Empty(t, got.Status.UpdateRevision)
			require.Equal(t, set.Status.CurrentRevision, got.Status.CurrentRevision)
			require.Equal(t, set.Status.CollisionCount, got.Status.CollisionCount)
			require.Equal(t, set.Status.LabelSelector, got.Status.LabelSelector)
			require.Equal(t, set.Status.RolloutReplacementState, got.Status.RolloutReplacementState)
			require.Len(t, rec.Events, 1)
			require.Equal(t, cause, r.reportPortError(ctx, got, instances, cause))
			require.Equal(t, got.ResourceVersion, read().ResourceVersion)
			ri.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-11 * time.Minute))
			require.Equal(t, cause, r.reportPortError(ctx, got, instances, cause))
			got = read()
			require.EqualValues(t, 1, got.Status.AvailableReplicas)
			ri.Status.Conditions[0].Status = corev1.ConditionFalse
			require.True(t, apierrors.IsConflict(r.reportPortError(ctx, before, instances, cause)))
			require.Equal(t, got.ResourceVersion, read().ResourceVersion)
			require.Equal(t, cause, r.reportPortError(ctx, got, instances, cause))
			require.Zero(t, read().Status.ReadyReplicas)
			require.Len(t, rec.Events, 1)
		})
	}
}

func TestCurrentRevisionPortRecovery(t *testing.T) {
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "group-worker", UID: "set", Generation: 2,
	}}
	set.Spec.Replicas = ptr.To[int32](3)
	set.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromString("33%"))
	set.Status.CurrentRevision, set.Status.UpdateRevision = "worker-v1", "worker-v1"
	set.Status.ObservedGeneration = 1
	previous := &workloadsv1alpha2.RoleInstanceSet{}
	previous.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker"}}
	previous.Spec.RoleInstanceTemplate.Components[0].Template.Annotations = map[string]string{
		portallocator.PortAllocatorAnnotationKey: `{"allocations":[{"name":"rpc","env":"RPC_PORT","scope":"RoleScoped"}]}`,
	}
	raw, err := json.Marshal(previous)
	require.NoError(t, err)
	revision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: set.Status.CurrentRevision, Namespace: set.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet"))},
			Annotations:     map[string]string{"worker.rpc": "32001", "worker.other": "32002"},
		},
		Data: runtime.RawExtension{Raw: raw},
	}
	r := &RoleInstanceSetReconciler{client: fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(revision).Build()}
	check := func(want bool) {
		t.Helper()
		requests := portallocator.RolePortRequests{}
		fallback, err := r.includeCurrentRevisionPorts(context.Background(), set, requests)
		require.NoError(t, err)
		if want {
			require.Equal(t, portallocator.RolePortRequests{"worker": {"worker.rpc"}}, requests)
			require.Equal(t, map[string]string{"worker.rpc": "32001"}, fallback)
		} else {
			require.Empty(t, requests)
			require.Empty(t, fallback)
		}
	}
	check(true)
	set.Status.ObservedGeneration = set.Generation
	check(false)
	set.Status.UpdateRevision = "worker-v2"
	check(true)
	set.Spec.UpdateStrategy.Partition = nil
	check(false)
	set.Spec.UpdateStrategy.Paused = true
	check(true)
	set.UID = "replaced"
	check(false)
}
