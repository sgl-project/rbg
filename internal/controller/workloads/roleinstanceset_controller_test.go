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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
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

			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
			r := &RoleInstanceSetReconciler{
				client:   c,
				recorder: record.NewFakeRecorder(0),
			}

			requeue, err := r.cleanupStaleInstances(context.Background(), set)
			if err != nil {
				t.Fatalf("cleanupStaleInstances() error = %v", err)
			}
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

// A conflict that persists across retries is reported once; a changed conflict is
// reported again, and a conflict that returns after it cleared is a new transition.
func TestReconcileHeadlessService_ConflictEventsOnTransition(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Name: "set", Namespace: "default", UID: "ris-uid",
		Annotations: map[string]string{
			constants.HeadlessServiceAnnotationKey: `{"name":"svc","selector":{"app":"x"}}`,
		},
	}}
	foreignOwnedBy := func(uid types.UID) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{
			Name: "svc", Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "StatefulSet", Name: "sts", UID: uid, Controller: ptr.To(true),
			}},
		}}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, foreignOwnedBy("sts-1")).Build()
	recorder := record.NewFakeRecorder(10)
	r := &RoleInstanceSetReconciler{client: c, apiReader: c, recorder: recorder}

	events := func() int {
		n := 0
		for {
			select {
			case <-recorder.Events:
				n++
			default:
				return n
			}
		}
	}

	for range 3 {
		require.Error(t, r.reconcileHeadlessService(ctx, set))
	}
	require.Equal(t, 1, events(), "a persistent conflict is reported once")

	svc := &corev1.Service{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "svc", Namespace: "default"}, svc))
	svc.OwnerReferences = foreignOwnedBy("sts-2").OwnerReferences
	require.NoError(t, c.Update(ctx, svc))
	require.Error(t, r.reconcileHeadlessService(ctx, set))
	require.Equal(t, 1, events(), "a changed conflict is reported again")

	require.NoError(t, c.Delete(ctx, svc))
	require.NoError(t, r.reconcileHeadlessService(ctx, set))
	require.Equal(t, 0, events())

	own := &corev1.Service{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "svc", Namespace: "default"}, own))
	require.NoError(t, c.Delete(ctx, own))
	require.NoError(t, c.Create(ctx, foreignOwnedBy("sts-1")))
	require.Error(t, r.reconcileHeadlessService(ctx, set))
	require.Equal(t, 1, events(), "a conflict that returns after clearing is a new transition")
}

// A headless Service conflict is polled at a fixed interval rather than returned
// as an error: nothing watches the conflicting Service, and the error backoff
// would grow to its cap while the conflict persists. While it lasts, a valid set
// with replicas creates no RoleInstance and its status records the blocker. Once
// the conflicting Service is gone, the next reconcile creates the set's own
// Service and dispatches to the pattern reconciler.
func TestReconcile_HeadlessServiceConflictRequeuesAfterInterval(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "set", Namespace: "default", UID: "ris-uid", Generation: 3,
			Annotations: map[string]string{
				constants.HeadlessServiceAnnotationKey: `{"name":"svc","selector":{"app":"x"}}`,
				constants.RoleInstancePatternKey:       string(constants.StatefulPattern),
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Replicas: ptr.To[int32](2),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}},
		},
	}
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "svc", Namespace: "default",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "StatefulSet", Name: "sts", UID: "sts-1", Controller: ptr.To(true),
		}},
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, foreign).WithStatusSubresource(set).Build()
	dispatched := 0
	stateful := reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
		dispatched++
		return reconcile.Result{}, nil
	})
	r := &RoleInstanceSetReconciler{client: c, apiReader: c, recorder: record.NewFakeRecorder(10), statefulMode: stateful}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)}

	var firstTransition metav1.Time
	for i := range 2 {
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, headlessServiceConflictRequeueAfter, res.RequeueAfter)

		instances := &workloadsv1alpha2.RoleInstanceList{}
		require.NoError(t, c.List(ctx, instances, client.InNamespace("default")))
		require.Empty(t, instances.Items, "a conflict defers RoleInstance creation")
		require.Zero(t, dispatched, "a conflict stops the reconcile before pattern dispatch")

		got := &workloadsv1alpha2.RoleInstanceSet{}
		require.NoError(t, c.Get(ctx, req.NamespacedName, got))
		var progressing *workloadsv1alpha2.RoleInstanceSetCondition
		for k := range got.Status.Conditions {
			if got.Status.Conditions[k].Type == workloadsv1alpha2.RoleInstanceSetProgressing {
				require.Nil(t, progressing, "one Progressing condition")
				progressing = &got.Status.Conditions[k]
			}
		}
		require.NotNil(t, progressing, "the conflict is recorded in the set status")
		require.Equal(t, corev1.ConditionTrue, progressing.Status)
		require.Equal(t, constants.ProgressingReasonUnclassifiedBlocker, progressing.Reason)
		require.Contains(t, progressing.Message, "controlled by StatefulSet sts")
		require.Equal(t, int64(3), progressing.ObservedGeneration)
		require.Equal(t, int64(3), got.Status.ObservedGeneration)
		if i == 0 {
			firstTransition = progressing.LastTransitionTime
		} else {
			require.Equal(t, firstTransition, progressing.LastTransitionTime, "a persistent conflict does not rewrite the condition")
		}
	}

	require.NoError(t, c.Delete(ctx, foreign))
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.Equal(t, 1, dispatched, "the cleared conflict lets the pattern reconciler run")
	own := &corev1.Service{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "svc", Namespace: "default"}, own))
	require.Equal(t, types.UID("ris-uid"), metav1.GetControllerOf(own).UID)
}

// A pattern change made while the headless Service name is in conflict must not
// delete the old-pattern instances: the conflict stops the reconcile before the
// stale-instance cleanup, so the running instances stay until the Service is
// released and their replacements can be created.
func TestReconcile_HeadlessServiceConflictKeepsOldPatternInstances(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "set", Namespace: "default", UID: "ris-uid", Generation: 2,
			Annotations: map[string]string{
				constants.HeadlessServiceAnnotationKey: `{"name":"svc","selector":{"app":"x"}}`,
				// Changed from stateful: the ordinal-named instances below are stale.
				constants.RoleInstancePatternKey: string(constants.StatelessPattern),
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Replicas: ptr.To[int32](2),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}},
		},
	}
	gvk := workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")
	objs := make([]client.Object, 0, 4)
	for _, name := range []string{"set-0", "set-1"} {
		objs = append(objs, &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default", Labels: map[string]string{"app": "x"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, gvk)},
		}})
	}
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "svc", Namespace: "default",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "StatefulSet", Name: "sts", UID: "sts-1", Controller: ptr.To(true),
		}},
	}}
	objs = append(objs, set, foreign)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(set).Build()
	dispatched := 0
	stateless := reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
		dispatched++
		return reconcile.Result{}, nil
	})
	r := &RoleInstanceSetReconciler{client: c, apiReader: c, recorder: record.NewFakeRecorder(10), statelessMode: stateless}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)}
	countInstances := func() int {
		instances := &workloadsv1alpha2.RoleInstanceList{}
		require.NoError(t, c.List(ctx, instances, client.InNamespace("default")))
		return len(instances.Items)
	}

	for range 2 {
		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Equal(t, headlessServiceConflictRequeueAfter, res.RequeueAfter)
		require.Equal(t, 2, countInstances(), "a conflict keeps the old-pattern instances")
		require.Zero(t, dispatched)
	}

	// Once the Service is released the cleanup runs, then the new pattern.
	require.NoError(t, c.Delete(ctx, foreign))
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, time.Second, res.RequeueAfter)
	require.Zero(t, countInstances(), "the stale instances are cleaned up after the conflict clears")
	require.Zero(t, dispatched)
	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.Equal(t, 1, dispatched)
}

// The conflict record of a set deleted while in conflict is dropped by the
// NotFound path of its last reconcile, so the map does not grow with deleted sets.
func TestReconcile_DeletedSetDropsHeadlessServiceConflictRecord(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Name: "set", Namespace: "default", UID: "ris-uid",
		Annotations: map[string]string{constants.HeadlessServiceAnnotationKey: `{"name":"svc","selector":{"app":"x"}}`},
	}}
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "svc", Namespace: "default",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "StatefulSet", Name: "sts", UID: "sts-1", Controller: ptr.To(true),
		}},
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, foreign).WithStatusSubresource(set).Build()
	r := &RoleInstanceSetReconciler{client: c, apiReader: c, recorder: record.NewFakeRecorder(10)}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)}

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	_, recorded := r.headlessServiceConflicts.Load(req.NamespacedName)
	require.True(t, recorded)

	require.NoError(t, c.Delete(ctx, set))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	_, recorded = r.headlessServiceConflicts.Load(req.NamespacedName)
	require.False(t, recorded, "a deleted set leaves no conflict record behind")
}
