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
	stderrors "errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	workloadconstants "sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
)

func TestRoleInstanceSetOwnershipChangeEnqueuesRBG(t *testing.T) {
	group := newProgressingRBG()
	group.UID = "group"
	orphan := &workloadsv1alpha2.RoleInstanceSet{}
	owned := orphan.DeepCopy()
	owned.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(group, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleBasedGroup"))}
	predicate := WorkloadPredicate()
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: orphan, ObjectNew: owned}))
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: owned, ObjectNew: orphan}))
	require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: owned, ObjectNew: owned.DeepCopy()}))
}

func newProgressingRBG() *workloadsv1alpha2.RoleBasedGroup {
	replicas := int32(2)
	return &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "inference", Generation: 6},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: &replicas},
				{Name: "decode", Replicas: &replicas},
			},
		},
	}
}

func readyRoleStatuses() []workloadsv1alpha2.RoleStatus {
	return []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
		{Name: "decode", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
	}
}

func observation(reason string, status corev1.ConditionStatus, revision string) risObservation {
	return risObservation{
		exists:        true,
		revisionLabel: revision,
		progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
			Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: status, Reason: reason,
		},
	}
}

// observationWithGeneration builds an observation with explicit set and condition
// generations, for staleness checks. A condition whose observedGeneration does not
// match the observed RoleInstanceSet generation must not be treated as current.
func observationWithGeneration(reason string, status corev1.ConditionStatus, revision string, setGeneration, conditionGeneration int64) risObservation {
	obs := observation(reason, status, revision)
	obs.generation = setGeneration
	obs.progressing.ObservedGeneration = conditionGeneration
	return obs
}

func convergedObservations() map[string]risObservation {
	return map[string]risObservation{
		"prefill": observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
		"decode":  observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
	}
}

func expectedRevisions() map[string]string {
	return map[string]string{"prefill": "hash", "decode": "hash"}
}

// degradedObservation builds the observation of a role whose RoleInstanceSet
// publishes the Degraded condition. setGeneration is the child's generation
// and conditionGeneration the generation the condition was written for.
func degradedObservation(status corev1.ConditionStatus, setGeneration, conditionGeneration int64) risObservation {
	return risObservation{
		exists:     true,
		generation: setGeneration,
		degraded: &workloadsv1alpha2.RoleInstanceSetCondition{
			Type:               workloadsv1alpha2.RoleInstanceSetDegraded,
			Status:             status,
			Reason:             workloadconstants.ProgressingReasonGroupRestartBudgetExceeded,
			ObservedGeneration: conditionGeneration,
		},
	}
}

func TestUpdateRBGDegradedCondition(t *testing.T) {
	cases := []struct {
		name         string
		observations map[string]risObservation
		facts        rbgRuntimeFacts
		wantStatus   metav1.ConditionStatus
		wantReason   string
		wantRoles    []string
	}{
		{
			name: "a confirmed exhaustion is reported as degraded",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionTrue, 1, 1),
				"decode":  degradedObservation(corev1.ConditionFalse, 1, 1),
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: workloadconstants.ProgressingReasonGroupRestartBudgetExceeded,
			wantRoles:  []string{"prefill"},
		},
		{
			name: "an exhaustion from an older child generation is unconfirmed",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionTrue, 2, 1),
				"decode":  degradedObservation(corev1.ConditionFalse, 1, 1),
			},
			wantStatus: metav1.ConditionUnknown,
			wantReason: workloadconstants.DegradedReasonObservationIncomplete,
			wantRoles:  []string{"prefill"},
		},
		{
			name: "a confirmed exhaustion outranks an unconfirmed role",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionTrue, 1, 1),
				"decode":  {},
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: workloadconstants.ProgressingReasonGroupRestartBudgetExceeded,
			wantRoles:  []string{"prefill"},
		},
		{
			name: "all children confirm that no budget is exhausted",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionFalse, 1, 1),
				"decode":  degradedObservation(corev1.ConditionFalse, 1, 1),
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: workloadconstants.DegradedReasonAsExpected,
		},
		{
			name: "a child that has not confirmed its generation is not reported as available",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionFalse, 2, 1),
				"decode":  degradedObservation(corev1.ConditionFalse, 1, 1),
			},
			wantStatus: metav1.ConditionUnknown,
			wantReason: workloadconstants.DegradedReasonObservationIncomplete,
			wantRoles:  []string{"prefill"},
		},
		{
			name: "a missing child leaves the state unknown",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionFalse, 1, 1),
			},
			wantStatus: metav1.ConditionUnknown,
			wantReason: workloadconstants.DegradedReasonObservationIncomplete,
			wantRoles:  []string{"decode"},
		},
		{
			name: "a dependency-gated role not yet created does not make degraded unknown",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionFalse, 1, 1),
				"decode":  {},
			},
			facts:      rbgRuntimeFacts{depsNotReady: []string{"decode"}},
			wantStatus: metav1.ConditionFalse,
			wantReason: workloadconstants.DegradedReasonAsExpected,
		},
		{
			name: "a dependency-gated role that failed observation remains unknown",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionFalse, 1, 1),
			},
			facts:      rbgRuntimeFacts{depsNotReady: []string{"decode"}},
			wantStatus: metav1.ConditionUnknown,
			wantReason: workloadconstants.DegradedReasonObservationIncomplete,
			wantRoles:  []string{"decode"},
		},
		{
			name: "a dependency-gated role with an existing stale child remains unknown",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionFalse, 1, 1),
				"decode":  degradedObservation(corev1.ConditionFalse, 2, 1),
			},
			facts:      rbgRuntimeFacts{depsNotReady: []string{"decode"}},
			wantStatus: metav1.ConditionUnknown,
			wantReason: workloadconstants.DegradedReasonObservationIncomplete,
			wantRoles:  []string{"decode"},
		},
		{
			name: "all roles dependency-gated and absent remain unknown without a confirmed set",
			observations: map[string]risObservation{
				"prefill": {},
				"decode":  {},
			},
			facts:      rbgRuntimeFacts{depsNotReady: []string{"prefill", "decode"}},
			wantStatus: metav1.ConditionUnknown,
			wantReason: workloadconstants.DegradedReasonObservationIncomplete,
			wantRoles:  []string{"prefill", "decode"},
		},
		{
			name: "a child without the condition leaves the state unknown",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionFalse, 1, 1),
				"decode":  {exists: true, generation: 1},
			},
			wantStatus: metav1.ConditionUnknown,
			wantReason: workloadconstants.DegradedReasonObservationIncomplete,
			wantRoles:  []string{"decode"},
		},
		{
			name: "a child with an unknown condition leaves the state unknown",
			observations: map[string]risObservation{
				"prefill": degradedObservation(corev1.ConditionUnknown, 1, 1),
				"decode":  degradedObservation(corev1.ConditionFalse, 1, 1),
			},
			wantStatus: metav1.ConditionUnknown,
			wantReason: workloadconstants.DegradedReasonObservationIncomplete,
			wantRoles:  []string{"prefill"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rbg := newProgressingRBG()
			r := &RoleBasedGroupReconciler{}
			r.updateRBGDegradedCondition(rbg, tc.observations, tc.facts)
			condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
			if condition == nil {
				t.Fatal("no degraded condition")
			}
			if condition.Status != tc.wantStatus || condition.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want %s/%s", condition.Status, condition.Reason, tc.wantStatus, tc.wantReason)
			}
			for _, role := range tc.wantRoles {
				if !strings.Contains(condition.Message, role) {
					t.Fatalf("message %q does not name role %s", condition.Message, role)
				}
			}
		})
	}
}

// TestUpdateRBGDegradedConditionOnReadFailure proves that a child that could
// not be read leaves the degradation state unknown instead of claiming that
// automatic recovery is available.
func TestUpdateRBGDegradedConditionOnReadFailure(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
					return apierrors.NewForbidden(
						schema.GroupResource{Group: "workloads.x-k8s.io", Resource: "roleinstancesets"},
						key.Name, stderrors.New("roleinstancesets is forbidden"))
				}
				return cc.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}
	r.updateRBGWorkloadConditions(ctx, rbg, readyRoleStatuses(), expectedRevisions(), rbgRuntimeFacts{}, nil)
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
	if condition == nil || condition.Status != metav1.ConditionUnknown || condition.Reason != workloadconstants.DegradedReasonObservationIncomplete {
		t.Fatalf("a failed child read must report Unknown/ObservationIncomplete, got %+v", condition)
	}
}

func exhaustedRoleSet(rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec) *workloadsv1alpha2.RoleInstanceSet {
	return &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: 1,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rbg, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleBasedGroup"))},
		},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
			Type: workloadsv1alpha2.RoleInstanceSetDegraded, Status: corev1.ConditionTrue,
			Reason: workloadconstants.ProgressingReasonGroupRestartBudgetExceeded, ObservedGeneration: 1,
		}}},
	}
}

func TestDegradedUsesOnlyControlledRoleSets(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	group := newProgressingRBG()
	group.Name, group.Namespace, group.UID = "a", "default", "a-uid"
	group.Spec.Roles = group.Spec.Roles[:1]
	group.Spec.Roles[0].Name = "b-c"
	set := exhaustedRoleSet(group, &group.Spec.Roles[0])
	owner := set.OwnerReferences[0]
	foreign := owner
	foreign.Name, foreign.UID = "a-b", "a-b-uid"
	set.OwnerReferences = []metav1.OwnerReference{foreign}
	set.Labels = map[string]string{workloadconstants.GroupNameLabelKey: group.Name}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).Build()
	r := &RoleBasedGroupReconciler{client: c}
	check := func(want metav1.ConditionStatus) {
		t.Helper()
		r.updateRBGWorkloadConditions(ctx, group, nil, nil, rbgRuntimeFacts{}, nil)
		cond := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
		require.NotNil(t, cond)
		require.Equal(t, want, cond.Status)
	}
	check(metav1.ConditionUnknown)
	set.OwnerReferences = nil
	// An unlabeled orphan is not claimable; a labeled orphan would be adopted.
	set.Labels = nil
	require.NoError(t, c.Update(ctx, set))
	check(metav1.ConditionUnknown)
	set.OwnerReferences = []metav1.OwnerReference{owner}
	set.Labels = map[string]string{workloadconstants.GroupNameLabelKey: group.Name}
	require.NoError(t, c.Update(ctx, set))
	check(metav1.ConditionTrue)
}

func TestConfirmedExhaustionSurvivesOtherObservationErrors(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	for _, failedRole := range []string{"prefill", "decode"} {
		t.Run(failedRole, func(t *testing.T) {
			group := newProgressingRBG()
			group.Namespace, group.UID = "default", "group-uid"
			failedName := group.GetWorkloadName(&workloadsv1alpha2.RoleSpec{Name: failedRole})
			var observedRole string
			builder := fake.NewClientBuilder().WithScheme(scheme)
			for i := range group.Spec.Roles {
				role := &group.Spec.Roles[i]
				if role.Name != failedRole {
					observedRole = role.Name
					builder.WithObjects(exhaustedRoleSet(group, role))
				}
			}
			c := builder.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == failedName {
						return stderrors.New("child read failed")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			r := &RoleBasedGroupReconciler{client: c}
			r.updateRBGWorkloadConditions(ctx, group, nil, nil, rbgRuntimeFacts{}, nil)
			degraded := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
			require.NotNil(t, degraded)
			require.Equal(t, metav1.ConditionTrue, degraded.Status)
			require.Contains(t, degraded.Message, observedRole)
			require.NotContains(t, degraded.Message, failedRole)
			progress := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
			require.NotNil(t, progress)
			require.Equal(t, metav1.ConditionUnknown, progress.Status)
			require.Contains(t, progress.Message, failedRole)
		})
	}
}

func TestComputeRBGProgressingCondition(t *testing.T) {
	cases := []struct {
		name         string
		rbg          *workloadsv1alpha2.RoleBasedGroup
		roleStatuses []workloadsv1alpha2.RoleStatus
		observations map[string]risObservation
		expected     map[string]string
		gangWaiting  bool
		depsNotReady []string
		wantReason   string
		wantStatus   metav1.ConditionStatus
	}{
		{
			name:         "converged from own target",
			rbg:          newProgressingRBG(),
			roleStatuses: readyRoleStatuses(),
			observations: convergedObservations(),
			expected:     expectedRevisions(),
			wantReason:   workloadconstants.ProgressingReasonConverged,
			wantStatus:   metav1.ConditionFalse,
		},
		{
			name: "gang waiting outranks activity",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonRoleInstanceUpdated, corev1.ConditionTrue, "hash"),
			},
			gangWaiting: true,
			wantReason:  workloadconstants.ProgressingReasonWaitingForGang,
			wantStatus:  metav1.ConditionTrue,
		},
		{
			name:         "dependencies not ready",
			rbg:          newProgressingRBG(),
			depsNotReady: []string{"decode"},
			wantReason:   workloadconstants.ProgressingReasonWaitingForDependencies,
			wantStatus:   metav1.ConditionTrue,
		},
		{
			name: "ris family blocker aggregates",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"decode": observation(workloadconstants.ProgressingReasonWaitingForQuota, corev1.ConditionTrue, "hash"),
			},
			wantReason: workloadconstants.ProgressingReasonWaitingForQuota,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "family blocker outranks gang waiting",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"decode": observation(workloadconstants.ProgressingReasonWaitingForQuota, corev1.ConditionTrue, "hash"),
			},
			gangWaiting: true,
			wantReason:  workloadconstants.ProgressingReasonWaitingForQuota,
			wantStatus:  metav1.ConditionTrue,
		},
		{
			name: "ris resources blocker aggregates at rbg",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonWaitingForResources, corev1.ConditionTrue, "hash"),
			},
			wantReason: workloadconstants.ProgressingReasonWaitingForResources,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "ris invalid spec aggregates as the highest-priority blocker",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonInvalidSpec, corev1.ConditionTrue, "hash"),
				"decode":  observation(workloadconstants.ProgressingReasonWaitingForQuota, corev1.ConditionTrue, "hash"),
			},
			wantReason: workloadconstants.ProgressingReasonInvalidSpec,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "operation blockers outrank restart budget exhaustion",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonRestartBudgetExceeded, corev1.ConditionTrue, "hash"),
				"decode":  observation(workloadconstants.ProgressingReasonWaitingForQuota, corev1.ConditionTrue, "hash"),
			},
			wantReason: workloadconstants.ProgressingReasonWaitingForQuota,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "configuration blockers outrank restart budget exhaustion",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonInvalidSpec, corev1.ConditionTrue, "hash"),
				"decode":  observation(workloadconstants.ProgressingReasonRestartBudgetExceeded, corev1.ConditionTrue, "hash"),
			},
			wantReason: workloadconstants.ProgressingReasonInvalidSpec,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "family blocker outranks dependencies",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"decode": observation(workloadconstants.ProgressingReasonPermissionDenied, corev1.ConditionTrue, "hash"),
			},
			depsNotReady: []string{"decode"},
			wantReason:   workloadconstants.ProgressingReasonPermissionDenied,
			wantStatus:   metav1.ConditionTrue,
		},
		{
			name:         "stale child condition does not confirm completion",
			rbg:          newProgressingRBG(),
			roleStatuses: readyRoleStatuses(),
			observations: map[string]risObservation{
				"prefill": observationWithGeneration(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash", 5, 4),
				"decode":  observationWithGeneration(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash", 5, 5),
			},
			expected:   expectedRevisions(),
			wantReason: workloadconstants.ProgressingReasonRoleInstanceSetUpdated,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "creating from ris outranks role instance set updated",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonRoleInstanceSetUpdated, corev1.ConditionTrue, "hash"),
				"decode":  observation(workloadconstants.ProgressingReasonCreating, corev1.ConditionTrue, "hash"),
			},
			wantReason: workloadconstants.ProgressingReasonCreating,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "missing child without evidence maps to creating",
			rbg:  newProgressingRBG(),
			roleStatuses: []workloadsv1alpha2.RoleStatus{
				{Name: "prefill", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
				{Name: "decode", Replicas: 0, ReadyReplicas: 0, UpdatedReplicas: 0},
			},
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
				"decode":  {exists: false},
			},
			wantReason: workloadconstants.ProgressingReasonCreating,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "missing child with evidence maps to recovering",
			rbg: func() *workloadsv1alpha2.RoleBasedGroup {
				// ConstructRoleStatus returns a zero-valued entry when the RIS is
				// NotFound; only the persisted counters prove prior establishment.
				rbg := newProgressingRBG()
				rbg.Status.RoleStatuses = []workloadsv1alpha2.RoleStatus{
					{Name: "decode", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
				}
				return rbg
			}(),
			roleStatuses: []workloadsv1alpha2.RoleStatus{
				{Name: "prefill", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
				{Name: "decode", Replicas: 0, ReadyReplicas: 0, UpdatedReplicas: 0},
			},
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
				"decode":  {exists: false},
			},
			wantReason: workloadconstants.ProgressingReasonRecovering,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name:         "revision mismatch keeps progressing",
			rbg:          newProgressingRBG(),
			roleStatuses: readyRoleStatuses(),
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "old"),
				"decode":  observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
			},
			expected:   expectedRevisions(),
			wantReason: workloadconstants.ProgressingReasonRoleInstanceSetUpdated,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "coordinated gap stays progressing despite child converged",
			rbg:  newProgressingRBG(),
			roleStatuses: []workloadsv1alpha2.RoleStatus{
				{Name: "prefill", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 1},
				{Name: "decode", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
			},
			observations: convergedObservations(),
			expected:     expectedRevisions(),
			wantReason:   workloadconstants.ProgressingReasonRoleInstanceSetUpdated,
			wantStatus:   metav1.ConditionTrue,
		},
		{
			name: "role partition respected for completion",
			rbg:  newProgressingRBG(),
			roleStatuses: []workloadsv1alpha2.RoleStatus{
				{Name: "prefill", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
				{Name: "decode", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 1},
			},
			observations: convergedObservations(),
			expected:     expectedRevisions(),
			wantReason:   workloadconstants.ProgressingReasonRoleInstanceSetUpdated,
			wantStatus:   metav1.ConditionTrue,
		},
		{
			name: "roles not ready when no workflow remains",
			rbg:  newProgressingRBG(),
			roleStatuses: []workloadsv1alpha2.RoleStatus{
				{Name: "prefill", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
				{Name: "decode", Replicas: 2, ReadyReplicas: 1, UpdatedReplicas: 2},
			},
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
				"decode":  observation(workloadconstants.ProgressingReasonInstancesNotReady, corev1.ConditionTrue, "hash"),
			},
			wantReason: workloadconstants.ProgressingReasonRolesNotReady,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "all roles paused reports paused",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonPaused, corev1.ConditionFalse, "hash"),
				"decode":  observation(workloadconstants.ProgressingReasonPaused, corev1.ConditionFalse, "hash"),
			},
			wantReason: workloadconstants.ProgressingReasonPaused,
			wantStatus: metav1.ConditionFalse,
		},
		{
			name:         "stale paused condition does not report paused",
			rbg:          newProgressingRBG(),
			roleStatuses: readyRoleStatuses(),
			observations: map[string]risObservation{
				"prefill": observationWithGeneration(workloadconstants.ProgressingReasonPaused, corev1.ConditionFalse, "hash", 5, 4),
				"decode":  observationWithGeneration(workloadconstants.ProgressingReasonPaused, corev1.ConditionFalse, "hash", 5, 5),
			},
			expected:   expectedRevisions(),
			wantReason: workloadconstants.ProgressingReasonRoleInstanceSetUpdated,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name: "paused and converged roles report paused",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
				"decode":  observation(workloadconstants.ProgressingReasonPaused, corev1.ConditionFalse, "hash"),
			},
			wantReason: workloadconstants.ProgressingReasonPaused,
			wantStatus: metav1.ConditionFalse,
		},
		{
			name: "active role outranks paused role",
			rbg:  newProgressingRBG(),
			observations: map[string]risObservation{
				"prefill": observation(workloadconstants.ProgressingReasonScalingUp, corev1.ConditionTrue, "hash"),
				"decode":  observation(workloadconstants.ProgressingReasonPaused, corev1.ConditionFalse, "hash"),
			},
			wantReason: workloadconstants.ProgressingReasonRoleInstanceSetUpdated,
			wantStatus: metav1.ConditionTrue,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := computeRBGProgressingCondition(tc.rbg, tc.roleStatuses, tc.observations, tc.expected, rbgRuntimeFacts{gangWaiting: tc.gangWaiting, depsNotReady: tc.depsNotReady}, nil, nil)
			if got.Reason != tc.wantReason || got.Status != tc.wantStatus {
				t.Fatalf("got status=%s reason=%s message=%s, want status=%s reason=%s", got.Status, got.Reason, got.Message, tc.wantStatus, tc.wantReason)
			}
			if got.ObservedGeneration != 6 {
				t.Fatalf("observedGeneration = %d", got.ObservedGeneration)
			}
		})
	}
}

func TestEntryBlockerCarryAndSnapshot(t *testing.T) {
	entry := metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonPermissionDenied,
		Message:            "rbac denied",
		ObservedGeneration: 6,
	}

	t.Run("entry blocker is carried when children report no family", func(t *testing.T) {
		rbg := newProgressingRBG()
		// Children are healthy: without the carry, the aggregation would publish an
		// unconfirmed clearing before the role operation is retried.
		observations := map[string]risObservation{
			"prefill": observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
			"decode":  observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
		}
		got := computeRBGProgressingCondition(rbg, readyRoleStatuses(), observations, expectedRevisions(), rbgRuntimeFacts{}, &entry, nil)
		if got.Status != metav1.ConditionTrue || got.Reason != workloadconstants.ProgressingReasonPermissionDenied {
			t.Fatalf("got status=%s reason=%s", got.Status, got.Reason)
		}
		if got.Message != "rbac denied" {
			t.Fatalf("entry message must be preserved, got %q", got.Message)
		}
	})

	t.Run("rbgEntryOwnBlocker snapshots current-generation blockers only", func(t *testing.T) {
		rbg := newProgressingRBG()
		rbg.Status.Conditions = []metav1.Condition{entry}
		if got := rbgEntryOwnBlocker(rbg); got == nil || got.Reason != workloadconstants.ProgressingReasonPermissionDenied {
			t.Fatalf("got %+v", got)
		}
		stale := entry
		stale.ObservedGeneration = rbg.Generation - 1
		rbg.Status.Conditions = []metav1.Condition{stale}
		if got := rbgEntryOwnBlocker(rbg); got != nil {
			t.Fatalf("stale blocker must not be carried, got %+v", got)
		}
		activity := entry
		activity.Reason = workloadconstants.ProgressingReasonRoleInstanceSetUpdated
		rbg.Status.Conditions = []metav1.Condition{activity}
		if got := rbgEntryOwnBlocker(rbg); got != nil {
			t.Fatalf("activity reason must not be carried, got %+v", got)
		}
	})

	t.Run("entry snapshot is preferred over the overwritten current condition", func(t *testing.T) {
		rbg := newProgressingRBG()
		// The normal status path already overwrote the persisted condition with the
		// child aggregation; retention must still find the entry blocker.
		rbg.Status.Conditions = []metav1.Condition{{
			Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
			Status:             metav1.ConditionTrue,
			Reason:             workloadconstants.ProgressingReasonRoleInstanceSetUpdated,
			ObservedGeneration: rbg.Generation,
		}}
		reason, message := retainRBGBlockerFamily(rbg, &entry, workloadconstants.ProgressingReasonUnclassifiedBlocker, "server timeout")
		if reason != workloadconstants.ProgressingReasonPermissionDenied {
			t.Fatalf("got %s", reason)
		}
		if !strings.Contains(message, "rbac denied") || !strings.Contains(message, "server timeout") {
			t.Fatalf("message must record both facts, got %s", message)
		}
	})

	t.Run("retention does not grow the message across retries", func(t *testing.T) {
		rbg := newProgressingRBG()
		// The persisted entry already carries the suffix from the previous retry;
		// appending again would grow the message until the API limit rejects it.
		alreadySuffixed := entry
		alreadySuffixed.Message = "rbac denied" + unclassifiedSuffixSeparator + "older timeout"
		reason, message := retainRBGBlockerFamily(rbg, &alreadySuffixed, workloadconstants.ProgressingReasonUnclassifiedBlocker, "new timeout")
		if reason != workloadconstants.ProgressingReasonPermissionDenied {
			t.Fatalf("got %s", reason)
		}
		want := "rbac denied" + unclassifiedSuffixSeparator + "new timeout"
		if message != want {
			t.Fatalf("message must not grow across retries, got %q, want %q", message, want)
		}
	})
}

func TestReportBlockerWithIncompleteChildObservation(t *testing.T) {
	ctx := context.Background()
	group := newProgressingRBG()
	group.UID = "group"
	set := exhaustedRoleSet(group, &group.Spec.Roles[1])
	set.Status.Conditions = append(set.Status.Conditions, workloadsv1alpha2.RoleInstanceSetCondition{
		Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
		Reason: workloadconstants.ProgressingReasonPermissionDenied, ObservedGeneration: set.Generation,
	})
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name != set.Name {
				return stderrors.New("child unreadable")
			}
			return c.Get(ctx, key, obj, opts...)
		},
		SubResourcePatch: func(_ context.Context, _ client.Client, subresource string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			require.Equal(t, "status", subresource)
			return nil
		},
	}).Build()
	r := &RoleBasedGroupReconciler{client: c, recorder: record.NewFakeRecorder(2)}
	require.NoError(t, r.reportRBGProgressingBlocker(ctx, group, nil, workloadconstants.ProgressingReasonWaitingForQuota, "own quota error"))
	got := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	// A partial child read is not evidence about current child blockers, so the
	// own blocker is retained instead of aggregating the readable role's fact.
	require.Equal(t, workloadconstants.ProgressingReasonWaitingForQuota, got.Reason)
	require.NoError(t, r.reportRBGProgressingBlocker(ctx, group, nil, workloadconstants.ProgressingReasonInvalidSpec, "invalid spec"))
	got = apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, got.Reason)
	require.Equal(t, "invalid spec", got.Message)
	require.Nil(t, apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady)))
	degraded := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
	require.NotNil(t, degraded)
	require.Equal(t, metav1.ConditionTrue, degraded.Status)
	require.Equal(t, workloadconstants.ProgressingReasonGroupRestartBudgetExceeded, degraded.Reason)
}

func TestReportBlockerAggregatesReadableChildObservation(t *testing.T) {
	ctx := context.Background()
	group := newProgressingRBG()
	group.UID = "group"
	set := exhaustedRoleSet(group, &group.Spec.Roles[1])
	set.Status.Conditions = append(set.Status.Conditions, workloadsv1alpha2.RoleInstanceSetCondition{
		Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
		Reason: workloadconstants.ProgressingReasonPermissionDenied, ObservedGeneration: set.Generation,
	})
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).Build()
	r := &RoleBasedGroupReconciler{client: c, recorder: record.NewFakeRecorder(2)}
	require.NoError(t, r.reportRBGProgressingBlocker(ctx, group, nil, workloadconstants.ProgressingReasonWaitingForQuota, "own quota error"))
	got := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.Equal(t, workloadconstants.ProgressingReasonPermissionDenied, got.Reason)
	require.NoError(t, r.reportRBGProgressingBlocker(ctx, group, nil, workloadconstants.ProgressingReasonInvalidSpec, "invalid spec"))
	got = apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, got.Reason)
	require.Equal(t, "invalid spec", got.Message)

	// all-RoleInstanceSet RBGs keep the KEP-502 compatibility contract: Ready is
	// owned by updateRBGStatus and must not be rewritten by the blocker path.
	require.Nil(t, apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady)))
	degraded := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
	require.NotNil(t, degraded)
	require.Equal(t, metav1.ConditionTrue, degraded.Status)
	require.Equal(t, workloadconstants.ProgressingReasonGroupRestartBudgetExceeded, degraded.Reason)
}

func TestReportBlockerReadyBehaviorByBackend(t *testing.T) {
	ctx := context.Background()

	mixedBackend := func() *workloadsv1alpha2.RoleBasedGroup {
		group := newProgressingRBG()
		group.Name, group.Namespace, group.UID = "frozen", "default", "group-uid"
		group.Generation = 7
		group.Status.ObservedGeneration = 7
		// The role persisted before the v0.10 cutoff still names a StatefulSet.
		group.Spec.Roles[0].Annotations = map[string]string{
			workloadconstants.RoleWorkloadTypeAnnotationKey: workloadconstants.StatefulSetWorkloadType,
		}
		// preCheck freezes this object before updateRBGStatus, so Ready=True is
		// the stale verdict the blocker path must replace.
		apimeta.SetStatusCondition(&group.Status.Conditions, metav1.Condition{
			Type:               string(workloadsv1alpha2.RoleBasedGroupReady),
			Status:             metav1.ConditionTrue,
			Reason:             "AllRolesReady",
			Message:            "All roles are ready",
			ObservedGeneration: 6,
		})
		return group
	}

	build := func(group *workloadsv1alpha2.RoleBasedGroup) *RoleBasedGroupReconciler {
		scheme := runtime.NewScheme()
		require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(group).
			WithObjects(group).
			Build()
		return &RoleBasedGroupReconciler{client: c, scheme: scheme, recorder: record.NewFakeRecorder(2)}
	}

	t.Run("all-RoleInstanceSet keeps updateRBGStatus-owned Ready untouched", func(t *testing.T) {
		group := newProgressingRBG()
		group.Name, group.Namespace, group.UID = "invalid", "default", "group-uid"
		group.Generation = 7
		group.Status.ObservedGeneration = 7
		apimeta.SetStatusCondition(&group.Status.Conditions, metav1.Condition{
			Type:               string(workloadsv1alpha2.RoleBasedGroupReady),
			Status:             metav1.ConditionFalse,
			Reason:             readyReasonInvalidExcludedOrdinals,
			Message:            "reversed ordinal range",
			ObservedGeneration: group.Generation,
		})

		r := build(group)
		require.NoError(t, r.reportRBGProgressingBlocker(
			ctx, group, nil, workloadconstants.ProgressingReasonInvalidSpec, "invalid role spec",
		))
		ready := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))
		require.NotNil(t, ready)
		require.Equal(t, metav1.ConditionFalse, ready.Status)
		require.Equal(t, readyReasonInvalidExcludedOrdinals, ready.Reason)
		require.Equal(t, "reversed ordinal range", ready.Message)
		require.Equal(t, group.Generation, ready.ObservedGeneration)
	})

	t.Run("all-RoleInstanceSet keeps RoleNotReady untouched", func(t *testing.T) {
		group := newProgressingRBG()
		group.Name, group.Namespace, group.UID = "scaling", "default", "group-uid"
		group.Generation = 7
		group.Status.ObservedGeneration = 7
		apimeta.SetStatusCondition(&group.Status.Conditions, metav1.Condition{
			Type:               string(workloadsv1alpha2.RoleBasedGroupReady),
			Status:             metav1.ConditionFalse,
			Reason:             "RoleNotReady",
			Message:            "Not all role ready",
			ObservedGeneration: group.Generation,
		})

		r := build(group)
		require.NoError(t, r.reportRBGProgressingBlocker(
			ctx, group, nil, workloadconstants.ProgressingReasonWaitingForQuota, "quota exceeded",
		))
		ready := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))
		require.NotNil(t, ready)
		require.Equal(t, "RoleNotReady", ready.Reason)
		require.Equal(t, "Not all role ready", ready.Message)
	})

	t.Run("mixed backend replaces a stale Ready=True", func(t *testing.T) {
		group := mixedBackend()
		r := build(group)
		require.NoError(t, r.reportRBGProgressingBlocker(
			ctx, group, nil, workloadconstants.ProgressingReasonInvalidSpec, "deprecated workload type",
		))
		ready := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))
		require.NotNil(t, ready)
		require.Equal(t, metav1.ConditionFalse, ready.Status)
		require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, ready.Reason)
		require.Equal(t, "reconciliation is blocked: deprecated workload type", ready.Message)
		require.Equal(t, group.Generation, ready.ObservedGeneration)
	})
}

func TestOwnBlockerCompetesWithFreshChildBlockers(t *testing.T) {
	// A fresh child blocker with a higher-priority family must not be replaced
	// by this controller's own lower-priority operation failure.
	rbg := newProgressingRBG()
	observations := map[string]risObservation{
		"prefill": observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
		"decode":  observation(workloadconstants.ProgressingReasonPermissionDenied, corev1.ConditionTrue, "hash"),
	}
	got := computeRBGProgressingCondition(rbg, readyRoleStatuses(), observations, expectedRevisions(), rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonWaitingForQuota, message: "exceeded quota"})
	if got.Status != metav1.ConditionTrue || got.Reason != workloadconstants.ProgressingReasonPermissionDenied {
		t.Fatalf("got status=%s reason=%s", got.Status, got.Reason)
	}

	// The own blocker wins when its family has the higher precedence, and its
	// message stays visible.
	got = computeRBGProgressingCondition(rbg, readyRoleStatuses(), observations, expectedRevisions(), rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: "invalid excluded ordinals"})
	if got.Status != metav1.ConditionTrue || got.Reason != workloadconstants.ProgressingReasonInvalidSpec ||
		got.Message != "invalid excluded ordinals" {
		t.Fatalf("got status=%s reason=%s message=%s", got.Status, got.Reason, got.Message)
	}

	// Same family: the child roles and the own message are both reported.
	quotaChild := map[string]risObservation{
		"prefill": observation(workloadconstants.ProgressingReasonConverged, corev1.ConditionFalse, "hash"),
		"decode":  observation(workloadconstants.ProgressingReasonWaitingForQuota, corev1.ConditionTrue, "hash"),
	}
	got = computeRBGProgressingCondition(rbg, readyRoleStatuses(), quotaChild, expectedRevisions(), rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonWaitingForQuota, message: "exceeded quota"})
	if got.Status != metav1.ConditionTrue || got.Reason != workloadconstants.ProgressingReasonWaitingForQuota {
		t.Fatalf("got status=%s reason=%s", got.Status, got.Reason)
	}
	if !strings.Contains(got.Message, "exceeded quota") || !strings.Contains(got.Message, "decode") {
		t.Fatalf("message must describe child roles and the own failure, got %q", got.Message)
	}
}

func TestRecomputedBlockerFamiliesAreNotCarried(t *testing.T) {
	// Restart budgets, gang waiting, and dependencies are re-observed on every
	// reconcile. A persisted entry copy must not outlive the fresh observation.
	entry := metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonWaitingForDependencies,
		Message:            "dependencies for roles b are not ready",
		ObservedGeneration: 6,
	}

	t.Run("fresh observation clears the family", func(t *testing.T) {
		rbg := newProgressingRBG()
		got := computeRBGProgressingCondition(rbg, readyRoleStatuses(), convergedObservations(), expectedRevisions(), rbgRuntimeFacts{}, &entry, nil)
		if got.Status != metav1.ConditionFalse || got.Reason != workloadconstants.ProgressingReasonConverged {
			t.Fatalf("got status=%s reason=%s", got.Status, got.Reason)
		}
	})

	t.Run("entry snapshot is not captured for recomputed families", func(t *testing.T) {
		rbg := newProgressingRBG()
		rbg.Status.Conditions = []metav1.Condition{entry}
		if got := rbgEntryOwnBlocker(rbg); got != nil {
			t.Fatalf("recomputed blocker families must not be carried, got %+v", got)
		}
	})

	t.Run("unclassified errors do not retain recomputed families", func(t *testing.T) {
		rbg := newProgressingRBG()
		rbg.Status.Conditions = []metav1.Condition{entry}
		reason, _ := retainRBGBlockerFamily(rbg, &entry, workloadconstants.ProgressingReasonUnclassifiedBlocker, "operation failed")
		if reason != workloadconstants.ProgressingReasonUnclassifiedBlocker {
			t.Fatalf("recomputed blocker families must not be retained, got %s", reason)
		}
	})

	t.Run("child-derived restart budgets are not carried", func(t *testing.T) {
		rbg := newProgressingRBG()
		restartBudget := entry
		restartBudget.Reason = workloadconstants.ProgressingReasonRestartBudgetExceeded
		restartBudget.Message = "restart budget affects roles prefill"
		rbg.Status.Conditions = []metav1.Condition{restartBudget}
		if got := rbgEntryOwnBlocker(rbg); got != nil {
			t.Fatalf("child-derived restart-budget blocker must not be captured, got %+v", got)
		}
		reason, _ := retainRBGBlockerFamily(rbg, &restartBudget, workloadconstants.ProgressingReasonUnclassifiedBlocker, "operation failed")
		if reason != workloadconstants.ProgressingReasonUnclassifiedBlocker {
			t.Fatalf("child-derived restart-budget blocker must not be retained, got %s", reason)
		}
	})
}

func TestReportRBGProgressingBlockerKeepsRestartBudgetOnObservationError(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace,
			},
		}
		objects = append(objects, set)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
					return stderrors.New("observe RoleInstanceSet failed")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	if err := c.Get(ctx, client.ObjectKey{Name: objects[1].GetName(), Namespace: objects[1].GetNamespace()}, &workloadsv1alpha2.RoleInstanceSet{}); err == nil {
		t.Fatal("expected interceptor to fail RoleInstanceSet Get")
	}
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme}
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, newRBGEntryBlockers(rbg), workloadconstants.ProgressingReasonUnclassifiedBlocker, "operation failed",
	); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded {
		t.Fatalf("observation failure must not downgrade restart budget, got %+v", condition)
	}
	if !strings.Contains(condition.Message, "observation incomplete") {
		t.Fatalf("retained restart budget must record incomplete observation, got %q", condition.Message)
	}
}

func TestObservationIncompleteSuffixDoesNotGrow(t *testing.T) {
	rbg := newProgressingRBG()
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}}
	entryChildBlocker := rbgEntryChildBlocker(rbg)
	first := childDerivedBlockerForObservationFailure(entryChildBlocker, stderrors.New("first timeout"))
	if first == nil {
		t.Fatal("first retention failed")
	}
	entryChildBlocker.Message = first.Message
	second := childDerivedBlockerForObservationFailure(entryChildBlocker, stderrors.New("second timeout"))
	if second == nil {
		t.Fatal("second retention failed")
	}
	if got := strings.Count(second.Message, observationIncompleteSuffixSeparator); got != 1 {
		t.Fatalf("suffix count = %d, want 1; message=%q", got, second.Message)
	}
	if !strings.HasSuffix(second.Message, "second timeout") {
		t.Fatalf("latest observation error must replace the previous one, got %q", second.Message)
	}
}

func TestGangObservationFailureDoesNotRetainClearedRestartBudget(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: rbg.Generation,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rbg, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleBasedGroup"))},
				Labels:          map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
			},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: rbg.Generation,
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
					Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
					Status:             corev1.ConditionFalse,
					Reason:             workloadconstants.ProgressingReasonConverged,
					ObservedGeneration: rbg.Generation,
				}},
			},
		}
		objects = append(objects, set)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.CoordinatedPolicy); ok {
					return stderrors.New("coordinated policy read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, newRBGEntryBlockers(rbg), workloadconstants.ProgressingReasonPermissionDenied, "rbac denied",
	); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonPermissionDenied {
		t.Fatalf("gang observation failure must not retain a cleared restart budget, got %+v", condition)
	}
}

func TestForeignRoleInstanceSetDoesNotSupplyRestartBudget(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	role := &rbg.Spec.Roles[0]
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleBasedGroup",
				Name:       rbg.Name,
				UID:        "foreign-uid",
				Controller: ptr.To(true),
			}},
		},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{
			Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
				Type:   workloadsv1alpha2.RoleInstanceSetProgressing,
				Status: corev1.ConditionTrue,
				Reason: workloadconstants.ProgressingReasonRestartBudgetExceeded,
			}},
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg, set).
		Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme}
	_, err := r.collectRISObservations(ctx, rbg)
	if err == nil || !strings.Contains(err.Error(), "not claimable") {
		t.Fatalf("foreign RoleInstanceSet must not supply restart budget, got err=%v", err)
	}
	if reportErr := r.reportRBGProgressingBlocker(
		ctx, rbg, newRBGEntryBlockers(rbg), workloadconstants.ProgressingReasonUnclassifiedBlocker, "server timeout",
	); reportErr != nil {
		t.Fatal(reportErr)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonUnclassifiedBlocker {
		t.Fatalf("foreign RoleInstanceSet must not preserve a stale restart-budget blocker, got %+v", condition)
	}
}

func TestEntryChildBlockerSurvivesObservationIncompleteAndOwnFailure(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: rbg.Generation,
				Labels: map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
			},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: rbg.Generation,
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
					Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
					Status:             corev1.ConditionTrue,
					Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
					ObservedGeneration: rbg.Generation,
				}},
			},
		}
		objects = append(objects, set)
	}
	failRISReads := false
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if failRISReads {
					if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
						return stderrors.New("observe RoleInstanceSet failed")
					}
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	entryBlockers := newRBGEntryBlockers(rbg)
	r.updateRBGWorkloadConditions(ctx, rbg, readyRoleStatuses(), expectedRevisions(), r.observeRuntimeFacts(ctx, rbg), entryBlockers)
	if entryBlockers.child == nil {
		t.Fatal("successful RoleInstanceSet observation must capture the child restart-budget blocker")
	}
	failRISReads = true
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, entryBlockers, workloadconstants.ProgressingReasonUnclassifiedBlocker, "operation failed",
	); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded {
		t.Fatalf("entry child blocker must survive ObservationIncomplete and a lower-priority own failure, got %+v", condition)
	}
}

func TestHigherPriorityOwnBlockerOutranksEntryChildBlocker(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: rbg.Generation,
				Labels: map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
			},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: rbg.Generation,
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
					Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
					Status:             corev1.ConditionTrue,
					Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
					ObservedGeneration: rbg.Generation,
				}},
			},
		}
		objects = append(objects, set)
	}
	failRISReads := false
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if failRISReads {
					if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
						return stderrors.New("observe RoleInstanceSet failed")
					}
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	entryBlockers := newRBGEntryBlockers(rbg)
	r.updateRBGWorkloadConditions(ctx, rbg, readyRoleStatuses(), expectedRevisions(), r.observeRuntimeFacts(ctx, rbg), entryBlockers)
	failRISReads = true
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, entryBlockers, workloadconstants.ProgressingReasonInvalidSpec, "invalid role spec",
	); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonInvalidSpec {
		t.Fatalf("configuration-family blocker must outrank a retained restart-budget blocker, got %+v", condition)
	}
	if strings.Contains(condition.Message, observationIncompleteSuffixSeparator) {
		t.Fatalf("own blocker message must not inherit the observation-incomplete suffix, got %q", condition.Message)
	}
}

func TestHigherPriorityChildBlockerKeepsButOutranksRestartBudgetEvidence(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		reason := workloadconstants.ProgressingReasonRestartBudgetExceeded
		if i == 0 {
			reason = workloadconstants.ProgressingReasonInvalidSpec
		}
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: rbg.Generation,
				Labels: map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
			},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: rbg.Generation,
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
					Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
					Status:             corev1.ConditionTrue,
					Reason:             reason,
					ObservedGeneration: rbg.Generation,
				}},
			},
		}
		objects = append(objects, set)
	}
	failRISReads := false
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if failRISReads {
					if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
						return stderrors.New("observe RoleInstanceSet failed")
					}
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	entryBlockers := newRBGEntryBlockers(rbg)
	r.updateRBGWorkloadConditions(ctx, rbg, readyRoleStatuses(), expectedRevisions(), r.observeRuntimeFacts(ctx, rbg), entryBlockers)
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonInvalidSpec {
		t.Fatalf("higher-priority child blocker must win the aggregate condition, got %+v", condition)
	}
	if entryBlockers.child == nil {
		t.Fatal("restart-budget evidence must be captured independently of the winning child blocker")
	}
	failRISReads = true
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, entryBlockers, workloadconstants.ProgressingReasonUnclassifiedBlocker, "operation failed",
	); err != nil {
		t.Fatal(err)
	}
	condition = apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonInvalidSpec {
		t.Fatalf("the higher-priority child blocker must outrank retained restart-budget evidence, got %+v", condition)
	}
	if entryBlockers.child == nil || entryBlockers.child.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded {
		t.Fatalf("restart-budget evidence must survive a later observation failure, got %+v", entryBlockers.child)
	}
}

func TestRISReadFailureSkipsRuntimeFactReads(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	coordinatedPolicyReads := 0
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				switch obj.(type) {
				case *workloadsv1alpha2.RoleInstanceSet:
					return stderrors.New("observe RoleInstanceSet failed")
				case *workloadsv1alpha2.CoordinatedPolicy:
					coordinatedPolicyReads++
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, newRBGEntryBlockers(rbg), workloadconstants.ProgressingReasonPermissionDenied, "rbac denied",
	); err != nil {
		t.Fatal(err)
	}
	if coordinatedPolicyReads != 0 {
		t.Fatalf("RoleInstanceSet read failure must skip runtime fact reads, got %d CoordinatedPolicy reads", coordinatedPolicyReads)
	}
}

func TestRuntimeFactFailureDoesNotMaskOwnOperationBlocker(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: rbg.Generation,
				Labels: map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
			},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: rbg.Generation,
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
					Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
					Status:             corev1.ConditionTrue,
					Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
					ObservedGeneration: rbg.Generation,
				}},
			},
		}
		objects = append(objects, set)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.CoordinatedPolicy); ok {
					return stderrors.New("coordinated policy read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, newRBGEntryBlockers(rbg), workloadconstants.ProgressingReasonPermissionDenied, "rbac denied",
	); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonPermissionDenied {
		t.Fatalf("runtime fact read failure must not let restart budget mask a confirmed operation blocker, got %+v", condition)
	}
}

func TestUpdateRuntimeFactFailureKeepsFreshRestartBudget(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: rbg.Generation,
				Labels: map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
			},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: rbg.Generation,
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
					Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
					Status:             corev1.ConditionTrue,
					Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
					ObservedGeneration: rbg.Generation,
				}},
			},
		}
		objects = append(objects, set)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.CoordinatedPolicy); ok {
					return stderrors.New("coordinated policy read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	entryBlockers := newRBGEntryBlockers(rbg)
	r.updateRBGWorkloadConditions(ctx, rbg, readyRoleStatuses(), expectedRevisions(), r.observeRuntimeFacts(ctx, rbg), entryBlockers)
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded {
		t.Fatalf("normal status path must keep a fresh restart budget on runtime fact failure, got %+v", condition)
	}
}

// mixedChildBlockerObjects builds the child facts used by the blocker
// precedence regression tests: prefill reports a current PermissionDenied
// blocker while decode reports restart-budget exhaustion.
func mixedChildBlockerObjects(rbg *workloadsv1alpha2.RoleBasedGroup) []client.Object {
	reasons := map[string]string{
		"prefill": workloadconstants.ProgressingReasonPermissionDenied,
		"decode":  workloadconstants.ProgressingReasonRestartBudgetExceeded,
	}
	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:            rbg.GetWorkloadName(role),
				Namespace:       rbg.Namespace,
				Generation:      rbg.Generation,
				Labels:          map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rbg, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleBasedGroup"))},
			},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: rbg.Generation,
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
					Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
					Status:             corev1.ConditionTrue,
					Reason:             reasons[role.Name],
					ObservedGeneration: rbg.Generation,
				}},
			},
		}
		objects = append(objects, set)
	}
	return objects
}

func TestUpdateRuntimeFactFailureDoesNotMaskHigherPriorityChildBlocker(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	objects := mixedChildBlockerObjects(rbg)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.CoordinatedPolicy); ok {
					return stderrors.New("coordinated policy read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}

	r.updateRBGWorkloadConditions(ctx, rbg, readyRoleStatuses(), expectedRevisions(), r.observeRuntimeFacts(ctx, rbg), newRBGEntryBlockers(rbg))

	progressing := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.NotNil(t, progressing)
	require.Equal(t, workloadconstants.ProgressingReasonPermissionDenied, progressing.Reason,
		"a runtime-fact read failure must not let the budget fact mask a confirmed child blocker")
}

func TestUnclassifiedOwnFailureDoesNotMaskHigherPriorityChildBlocker(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	objects := mixedChildBlockerObjects(rbg)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}

	require.NoError(t, r.reportRBGProgressingBlocker(
		ctx, rbg, newRBGEntryBlockers(rbg), workloadconstants.ProgressingReasonUnclassifiedBlocker, "operation failed",
	))

	progressing := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.NotNil(t, progressing)
	require.Equal(t, workloadconstants.ProgressingReasonPermissionDenied, progressing.Reason,
		"an unclassified own failure must not let the budget fact mask a confirmed child blocker")
}

func TestForeignRoleInstanceSetDoesNotHideClaimableSiblingRestartBudget(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: rbg.Generation,
			},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: rbg.Generation,
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
					Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
					Status:             corev1.ConditionTrue,
					Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
					ObservedGeneration: rbg.Generation,
				}},
			},
		}
		if i == 0 {
			set.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleBasedGroup",
				Name:       rbg.Name,
				UID:        "foreign-uid",
				Controller: ptr.To(true),
			}}
		} else {
			set.Labels = map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name}
		}
		objects = append(objects, set)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme}
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, newRBGEntryBlockers(rbg), workloadconstants.ProgressingReasonUnclassifiedBlocker, "operation failed",
	); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded {
		t.Fatalf("claimable sibling restart budget must survive a foreign RoleInstanceSet, got %+v", condition)
	}
}

func TestMixedClaimabilityAndReadFailureKeepsRestartBudget(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	role := &rbg.Spec.Roles[0]
	foreign := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleBasedGroup",
				Name:       rbg.Name,
				UID:        "foreign-uid",
				Controller: ptr.To(true),
			}},
		},
	}
	otherRole := &rbg.Spec.Roles[1]
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg, foreign).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok && key.Name == rbg.GetWorkloadName(otherRole) {
					return stderrors.New("read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme}
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, newRBGEntryBlockers(rbg), workloadconstants.ProgressingReasonUnclassifiedBlocker, "operation failed",
	); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded {
		t.Fatalf("mixed claimability and read failure must retain the child blocker, got %+v", condition)
	}
}

func TestPartialObservationPreservesMissingChildEvidence(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Status.RoleStatuses = []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
		{Name: "decode", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
	}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	role := &rbg.Spec.Roles[1]
	foreign := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleBasedGroup",
				Name:       rbg.Name,
				UID:        "foreign-uid",
				Controller: ptr.To(true),
			}},
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg, foreign).
		Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "prefill"},
		{Name: "decode"},
	}
	if err := r.updateRBGStatus(ctx, rbg, roleStatuses, false, expectedRevisions(), newRBGEntryBlockers(rbg)); err != nil {
		t.Fatal(err)
	}
	var prefill *workloadsv1alpha2.RoleStatus
	for i := range rbg.Status.RoleStatuses {
		if rbg.Status.RoleStatuses[i].Name == "prefill" {
			prefill = &rbg.Status.RoleStatuses[i]
		}
	}
	if prefill == nil || prefill.Replicas != 2 || prefill.ReadyReplicas != 0 || prefill.UpdatedReplicas != 2 {
		t.Fatalf("partial observation must preserve missing-child evidence, got %+v", prefill)
	}
	var decode *workloadsv1alpha2.RoleStatus
	for i := range rbg.Status.RoleStatuses {
		if rbg.Status.RoleStatuses[i].Name == "decode" {
			decode = &rbg.Status.RoleStatuses[i]
		}
	}
	if decode == nil || decode.Replicas != 2 || decode.ReadyReplicas != 0 || decode.UpdatedReplicas != 2 {
		t.Fatalf("partial observation must preserve unclaimable-child evidence, got %+v", decode)
	}
}

func TestUnclaimableOrphanPreservesMissingChildEvidence(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Status.RoleStatuses = []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 2, ReadyReplicas: 1, UpdatedReplicas: 2},
		{Name: "decode", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
	}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	role := &rbg.Spec.Roles[0]
	orphan := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rbg.GetWorkloadName(role),
			Namespace: rbg.Namespace,
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg, orphan).
		Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "prefill"},
		{Name: "decode"},
	}
	if err := r.updateRBGStatus(ctx, rbg, roleStatuses, false, expectedRevisions(), newRBGEntryBlockers(rbg)); err != nil {
		t.Fatal(err)
	}
	var prefill *workloadsv1alpha2.RoleStatus
	for i := range rbg.Status.RoleStatuses {
		if rbg.Status.RoleStatuses[i].Name == "prefill" {
			prefill = &rbg.Status.RoleStatuses[i]
		}
	}
	if prefill == nil || prefill.Replicas != 2 || prefill.ReadyReplicas != 0 || prefill.UpdatedReplicas != 2 {
		t.Fatalf("unclaimable orphan must preserve missing-child evidence, got %+v", prefill)
	}
}

func TestPartialSuccessWithReadFailureRetainsRestartBudget(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill, decode",
		ObservedGeneration: rbg.Generation,
	}}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	role := &rbg.Spec.Roles[0]
	converged := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: rbg.Generation,
			Labels: map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
		},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{
			ObservedGeneration: rbg.Generation,
			Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
				Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
				Status:             corev1.ConditionFalse,
				Reason:             workloadconstants.ProgressingReasonConverged,
				ObservedGeneration: rbg.Generation,
			}},
		},
	}
	otherRole := &rbg.Spec.Roles[1]
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg, converged).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok && key.Name == rbg.GetWorkloadName(otherRole) {
					return stderrors.New("read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme}
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, newRBGEntryBlockers(rbg), workloadconstants.ProgressingReasonUnclassifiedBlocker, "operation failed",
	); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded ||
		!strings.Contains(condition.Message, observationIncompleteSuffixSeparator) {
		t.Fatalf("partial success with a sibling read failure must retain the restart-budget blocker, got %+v", condition)
	}
}

func TestStaleRestartBudgetObservationDoesNotCreateChildBlocker(t *testing.T) {
	rbg := newProgressingRBG()
	observations := map[string]risObservation{
		"prefill": {
			generation: rbg.Generation,
			exists:     true,
			progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
				Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
				Status:             corev1.ConditionTrue,
				Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
				ObservedGeneration: rbg.Generation - 1,
			},
		},
	}
	if blocker := restartBudgetBlockerFromObservations(rbg, observations); blocker != nil {
		t.Fatalf("stale restart-budget observation must not create a child blocker, got %+v", blocker)
	}
	condition := computeRBGProgressingCondition(
		rbg, readyRoleStatuses(), observations, expectedRevisions(), rbgRuntimeFacts{},
		nil, &rbgOwnBlocker{reason: workloadconstants.ProgressingReasonPermissionDenied, message: "rbac denied"},
	)
	if condition.Reason != workloadconstants.ProgressingReasonPermissionDenied {
		t.Fatalf("own permission blocker must win after stale restart-budget evidence is ignored, got %+v", condition)
	}
}

func TestStaleRestartBudgetConditionDoesNotBecomeEntryChildBlocker(t *testing.T) {
	rbg := newProgressingRBG()
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		ObservedGeneration: rbg.Generation - 1,
	}}
	if blocker := rbgEntryChildBlocker(rbg); blocker != nil {
		t.Fatalf("stale restart-budget condition must not become an entry child blocker, got %+v", blocker)
	}
}

func TestFinalizationKeepsPartialRestartBudgetWithSiblingReadFailure(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill, decode",
		ObservedGeneration: rbg.Generation,
	}}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	role := &rbg.Spec.Roles[0]
	exhausted := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: rbg.Generation,
			Labels: map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
		},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{
			ObservedGeneration: rbg.Generation,
			Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
				Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
				Status:             corev1.ConditionTrue,
				Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
				ObservedGeneration: rbg.Generation,
			}},
		},
	}
	otherRole := &rbg.Spec.Roles[1]
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg, exhausted).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok && key.Name == rbg.GetWorkloadName(otherRole) {
					return stderrors.New("read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	entryBlockers := newRBGEntryBlockers(rbg)
	if err := r.reportRoleReconcileOutcome(ctx, rbg, nil, readyRoleStatuses(), expectedRevisions(), entryBlockers); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded ||
		!strings.Contains(condition.Message, observationIncompleteSuffixSeparator) {
		t.Fatalf("partial restart budget must survive a sibling read failure, got %+v", condition)
	}
	if !strings.Contains(condition.Message, "prefill") || strings.Contains(condition.Message, "restart budget affects roles prefill, decode") {
		t.Fatalf("partial restart budget must report the observed role set, got %q", condition.Message)
	}
}

func TestPartialObservationDoesNotInferUnaffectedRole(t *testing.T) {
	rbg := newProgressingRBG()
	router := workloadsv1alpha2.RoleSpec{Name: "router", Replicas: ptr.To[int32](1)}
	rbg.Spec.Roles = append(rbg.Spec.Roles, router)
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}}
	entryBlockers := newRBGEntryBlockers(rbg)
	if entryBlockers.child == nil {
		t.Fatal("persisted restart budget expected")
	}
	observations := map[string]risObservation{}
	refreshEntryChildBlocker(rbg, observations, stderrors.New("router read timed out"), entryBlockers)
	if entryBlockers.child == nil ||
		strings.Contains(entryBlockers.child.Message, "router") ||
		strings.Contains(entryBlockers.child.Message, "decode") {
		t.Fatalf("unknown prior role set must be preserved without inferring affected roles, got %+v", entryBlockers.child)
	}
}

func TestFinalizationKeepsChildBlockerOnFailedFinalRead(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
					return stderrors.New("read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	entryChildBlocker := &metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}
	entryBlockers := &rbgEntryBlockers{child: entryChildBlocker}
	if err := r.finalizeRBGProgressingCondition(ctx, rbg, readyRoleStatuses(), expectedRevisions(), entryBlockers); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded {
		t.Fatalf("finalization must retain the captured child blocker, got %+v", condition)
	}
}

func TestReportRoleReconcileOutcomeKeepsChildBlockerOnFailedFinalRead(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
					return stderrors.New("read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	entryBlockers := &rbgEntryBlockers{child: &metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}}
	if err := r.reportRoleReconcileOutcome(ctx, rbg, nil, readyRoleStatuses(), expectedRevisions(), entryBlockers); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded {
		t.Fatalf("production finalization must retain the captured child blocker, got %+v", condition)
	}
}

func TestReportRoleReconcileOutcomeClearsChildBlockerAfterSuccessfulFinalRead(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, Generation: rbg.Generation,
				Labels: map[string]string{
					workloadconstants.GroupNameLabelKey:                               rbg.Name,
					fmt.Sprintf(workloadconstants.RoleRevisionLabelKeyFmt, role.Name): "hash",
				},
			},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: rbg.Generation,
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
					Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
					Status:             corev1.ConditionFalse,
					Reason:             workloadconstants.ProgressingReasonConverged,
					ObservedGeneration: rbg.Generation,
				}},
			},
		}
		objects = append(objects, set)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	entryBlockers := &rbgEntryBlockers{child: &metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}}
	if err := r.reportRoleReconcileOutcome(ctx, rbg, nil, readyRoleStatuses(), expectedRevisions(), entryBlockers); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason == workloadconstants.ProgressingReasonRestartBudgetExceeded {
		t.Fatalf("successful final observation must clear the captured child blocker, got %+v", condition)
	}
}

func TestUnknownToRetainedChildTransitionTimeIsCurrent(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	unknownTime := metav1.NewTime(metav1.Now().Add(-time.Hour))
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionUnknown,
		LastTransitionTime: unknownTime,
		Reason:             "ObservationIncomplete",
		ObservedGeneration: rbg.Generation,
	}}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
					return stderrors.New("read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	entryBlockers := &rbgEntryBlockers{child: &metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(metav1.Now().Add(-2 * time.Hour)),
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}}
	r.updateRBGWorkloadConditions(ctx, rbg, readyRoleStatuses(), expectedRevisions(), rbgRuntimeFacts{}, entryBlockers)
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Status != metav1.ConditionTrue ||
		condition.Reason != workloadconstants.ProgressingReasonRestartBudgetExceeded ||
		!condition.LastTransitionTime.After(unknownTime.Time) {
		t.Fatalf("Unknown to retained-child transition must use a current timestamp, got %+v", condition)
	}
}

func TestRetainedChildBlockerPreservesTrueTransitionTime(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(metav1.Now().Add(-time.Hour)),
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: rbg.Generation,
	}}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
					return stderrors.New("read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	entryBlockers := newRBGEntryBlockers(rbg)
	r.updateRBGWorkloadConditions(ctx, rbg, readyRoleStatuses(), expectedRevisions(), rbgRuntimeFacts{}, entryBlockers)
	first := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if first == nil || first.Status != metav1.ConditionTrue {
		t.Fatalf("retained child blocker expected, got %+v", first)
	}
	r.updateRBGWorkloadConditions(ctx, rbg, readyRoleStatuses(), expectedRevisions(), rbgRuntimeFacts{}, entryBlockers)
	second := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if second == nil || !second.LastTransitionTime.Equal(&first.LastTransitionTime) {
		t.Fatalf("repeated True observation failure must preserve transition time, first=%+v second=%+v", first, second)
	}
}

func TestRetainedChildBlockerUsesCurrentTransitionTime(t *testing.T) {
	old := metav1.NewTime(metav1.Now().Add(-time.Hour))
	entryChildBlocker := &metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		LastTransitionTime: old,
		Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message:            "restart budget affects roles prefill",
		ObservedGeneration: 6,
	}
	retained := childDerivedBlockerForObservationFailure(entryChildBlocker, stderrors.New("read failed"))
	if retained == nil || !retained.LastTransitionTime.After(old.Time) {
		t.Fatalf("retained child blocker must use a new transition time, got %+v", retained)
	}
}

func TestRBGRestartBudgetMessageIsBounded(t *testing.T) {
	rbg := newProgressingRBG()
	roleCount := 101
	observations := make(map[string]risObservation, roleCount)
	name := strings.Repeat("r", 400)
	for i := 0; i < roleCount; i++ {
		observations[fmt.Sprintf("%s-%d", name, i)] = risObservation{
			progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
				Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
				Status:             corev1.ConditionTrue,
				Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
				ObservedGeneration: rbg.Generation,
			},
			generation: rbg.Generation,
			exists:     true,
		}
	}
	blocker := restartBudgetBlockerFromObservations(rbg, observations)
	if blocker == nil {
		t.Fatal("restart budget blocker expected")
	}
	if len(blocker.Message) >= 32768 {
		t.Fatalf("RBG restart budget message must be bounded, got length %d", len(blocker.Message))
	}
	if !strings.Contains(blocker.Message, fmt.Sprintf("affects %d roles", len(observations))) {
		t.Fatalf("message must retain the total role count, got %q", blocker.Message)
	}
	if !strings.Contains(blocker.Message, "and ") || !strings.Contains(blocker.Message, " more") {
		t.Fatalf("message must report omitted roles, got %q", blocker.Message)
	}
	retained := childDerivedBlockerForObservationFailure(blocker, stderrors.New(strings.Repeat("e", 40000)))
	if retained == nil || len(retained.Message) >= 32768 {
		t.Fatalf("retained restart budget message must remain bounded, got length %d", len(retained.Message))
	}
}

func TestRBGMessageFormattingIsDeterministicAndUTF8Safe(t *testing.T) {
	message := rbgBlockerMessage("Blocker", []string{"zulu", "alpha", "mike"}, 0)
	if message != "Blocker affects 3 roles alpha, mike, zulu" {
		t.Fatalf("message must sort roles deterministically, got %q", message)
	}

	longRoles := []string{strings.Repeat("r", 40000), strings.Repeat("r", 40000)}
	message = rbgBlockerMessage("Blocker", longRoles, 0)
	if !strings.Contains(message, "affects 2 roles") || !strings.Contains(message, "; and 2 more") {
		t.Fatalf("message must retain the exact total and omitted counts, got %q", message)
	}

	multibyte := strings.Repeat("中", 20000)
	message = boundConditionMessage(multibyte)
	if len(message) > rbgMessageByteLimit || !utf8.ValidString(message) || !strings.HasSuffix(message, "...") {
		t.Fatalf("message must be byte-bounded, UTF-8 safe, and marked truncated, got length=%d valid=%v", len(message), utf8.ValidString(message))
	}
}

func TestRBGProgressingMessagesAreByteBounded(t *testing.T) {
	ctx := context.Background()
	replicas := int32(1)
	longName := strings.Repeat("r", 40000)
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "inference", Generation: 6},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{{Name: longName, Replicas: &replicas}},
		},
	}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
					return stderrors.New("read timed out")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	r.updateRBGWorkloadConditions(ctx, rbg, nil, nil, rbgRuntimeFacts{}, newRBGEntryBlockers(rbg))
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != "ObservationIncomplete" || len(condition.Message) >= 32768 {
		t.Fatalf("observation error message must be byte bounded, got %+v", condition)
	}

	operationError := strings.Repeat("e", 40000)
	if err := r.reportRBGProgressingBlocker(
		ctx, rbg, newRBGEntryBlockers(rbg), workloadconstants.ProgressingReasonPermissionDenied, operationError,
	); err != nil {
		t.Fatal(err)
	}
	condition = apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonPermissionDenied || len(condition.Message) >= 32768 {
		t.Fatalf("own blocker message must be byte bounded, got %+v", condition)
	}
}

func TestComputedRBGProgressingMessageIsByteBounded(t *testing.T) {
	ctx := context.Background()
	replicas := int32(1)
	longName := strings.Repeat("d", 400)
	roles := make([]workloadsv1alpha2.RoleSpec, 101)
	for i := range roles {
		roles[i] = workloadsv1alpha2.RoleSpec{Name: fmt.Sprintf("%s-%d", longName, i), Replicas: &replicas}
	}
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "inference", Generation: 6},
		Spec:       workloadsv1alpha2.RoleBasedGroupSpec{Roles: roles},
	}
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(rbg).
		Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme}
	facts := rbgRuntimeFacts{depsNotReady: make([]string, len(roles))}
	for i := range roles {
		facts.depsNotReady[i] = roles[i].Name
	}
	r.updateRBGWorkloadConditions(ctx, rbg, nil, nil, facts, newRBGEntryBlockers(rbg))
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil || condition.Reason != workloadconstants.ProgressingReasonWaitingForDependencies || len(condition.Message) >= 32768 {
		t.Fatalf("computed dependency message must be byte bounded, got %+v", condition)
	}
}

func TestPodGroupWaitingPhase(t *testing.T) {
	podGroup := func(phase string, unschedulable bool) *unstructured.Unstructured {
		object := map[string]interface{}{
			"status": map[string]interface{}{"phase": phase},
		}
		if unschedulable {
			object["status"].(map[string]interface{})["conditions"] = []interface{}{
				map[string]interface{}{
					"type":   "Unschedulable",
					"status": "True",
					"reason": "NotEnoughResources",
				},
			}
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"status": object["status"],
		}}
	}
	// The Unschedulable condition is the reliable waiting signal: Volcano can
	// hold the group in Inqueue with an Unschedulable condition while the gang
	// cannot be filled.
	if !podGroupWaiting(podGroup("Inqueue", true)) {
		t.Fatal("Inqueue with an Unschedulable condition must be a waiting fact")
	}
	// Pending waits for admission and resources; Unknown means the gang is
	// partially placed and the rest cannot be scheduled.
	for _, phase := range []string{"Pending", "Unknown"} {
		if !podGroupWaiting(podGroup(phase, false)) {
			t.Fatalf("phase %s must be a waiting fact", phase)
		}
	}
	// Inqueue without the condition already allows pod creation, Scheduling
	// already placed more than minMember pods, and the terminal phases are not
	// gang waiting.
	for _, phase := range []string{"", "Inqueue", "Scheduling", "Running", "Completed", "Finished", "Failed"} {
		if podGroupWaiting(podGroup(phase, false)) {
			t.Fatalf("phase %q must not be a waiting fact", phase)
		}
	}

	// Volcano never clears a written Unschedulable condition: once the gang fits,
	// the plugin writes Scheduled=True instead and its own jobStatus only trusts
	// Unschedulable while the transitionID matches the current session. A
	// Running group is therefore not waiting, whatever conditions it carries.
	running := &unstructured.Unstructured{Object: map[string]interface{}{
		"status": map[string]interface{}{
			"phase": "Running",
			"conditions": []interface{}{
				map[string]interface{}{"type": "Unschedulable", "status": "True", "reason": "NotEnoughResources"},
				map[string]interface{}{"type": "Scheduled", "status": "True"},
			},
		},
	}}
	if podGroupWaiting(running) {
		t.Fatal("a Running PodGroup with a leftover Unschedulable condition must not be a waiting fact")
	}
}

func TestPodGroupControlledByRBG(t *testing.T) {
	rbg := newProgressingRBG()
	rbg.UID = "rbg-uid"
	podGroup := func(controller bool, uid string) *unstructured.Unstructured {
		reference := map[string]interface{}{
			"controller": controller,
			"uid":        uid,
			"kind":       "RoleBasedGroup",
		}
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"ownerReferences": []interface{}{reference},
			},
		}}
	}
	if !podGroupControlledByRBG(podGroup(true, string(rbg.UID)), rbg) {
		t.Fatal("controller reference matching the RBG UID must be owned")
	}
	if podGroupControlledByRBG(podGroup(true, "other-uid"), rbg) {
		t.Fatal("a controller reference for another owner must not be owned")
	}
	if podGroupControlledByRBG(podGroup(false, string(rbg.UID)), rbg) {
		t.Fatal("a non-controller reference must not be owned")
	}
	orphan := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{},
	}}
	if podGroupControlledByRBG(orphan, rbg) {
		t.Fatal("a PodGroup without references must not be owned")
	}
}

func TestUnreadyDependencies(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Spec.Roles[1].Dependencies = []string{"prefill"}

	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	seedRIS := func(specReplicas, readyReplicas int32) client.Client {
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
				Namespace: rbg.Namespace,
				Labels:    map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
			},
			Spec:   workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To(specReplicas)},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{ReadyReplicas: readyReplicas},
		}
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).Build()
	}
	newReconciler := func(c client.Client) *RoleBasedGroupReconciler {
		return &RoleBasedGroupReconciler{client: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}
	}

	// The dependency gate observes the dispatched child replicas, not the RBG's
	// final target: a coordinated step of 1/1 must not report the dependency as
	// blocked while the final target is three.
	ready, readyErr := newReconciler(seedRIS(1, 1)).unreadyDependencies(ctx, rbg)
	if len(ready) != 0 {
		t.Fatalf("dispatched dependency replicas must satisfy the gate, got %v", ready)
	}
	if readyErr != nil {
		t.Fatalf("unexpected observation error: %v", readyErr)
	}

	notReady, notReadyErr := newReconciler(seedRIS(1, 0)).unreadyDependencies(ctx, rbg)
	if len(notReady) != 1 || notReady[0] != "decode" {
		t.Fatalf("got %v", notReady)
	}
	if notReadyErr != nil {
		t.Fatalf("unexpected observation error: %v", notReadyErr)
	}

	// A missing dependency child is a fact: the dependency is not ready.
	missing, missingErr := newReconciler(fake.NewClientBuilder().WithScheme(scheme).Build()).unreadyDependencies(ctx, rbg)
	if len(missing) != 1 || missing[0] != "decode" {
		t.Fatalf("missing dependency child must be not ready, got %v", missing)
	}
	if missingErr != nil {
		t.Fatalf("unexpected observation error: %v", missingErr)
	}

	// A rolling dependency covered by a CoordinatedPolicy maxSkew rule must not
	// report dependents as blocked (matching the execution gate).
	rollingRIS := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			Namespace: rbg.Namespace,
			Labels:    map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To(int32(2))},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{
			Replicas:                2,
			ReadyReplicas:           1,
			UpdatedReplicas:         1,
			UpdatedReadyReplicas:    0,
			ExpectedUpdatedReplicas: 2,
			CurrentRevision:         "rev-1",
			UpdateRevision:          "rev-2",
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: rbg.Name, Namespace: rbg.Namespace},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
				Name:  "skew",
				Roles: []string{"prefill", "decode"},
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
						MaxSkew: ptr.To(intstr.FromString("10%")),
					},
				},
			}},
		},
	}
	coordinated, coordinatedErr := newReconciler(fake.NewClientBuilder().WithScheme(scheme).WithObjects(rollingRIS, policy).Build()).unreadyDependencies(ctx, rbg)
	if len(coordinated) != 0 || coordinatedErr != nil {
		t.Fatalf("coordinated rolling dependency must satisfy the gate, got blocked=%v err=%v", coordinated, coordinatedErr)
	}

	// A coordinated rolling dependency with zero ready replicas must still report
	// dependents as blocked so KEP-502 matches CheckDependencyReady's readiness floor.
	zeroReadyRIS := rollingRIS.DeepCopy()
	zeroReadyRIS.Status.ReadyReplicas = 0
	blocked, blockedErr := newReconciler(fake.NewClientBuilder().WithScheme(scheme).WithObjects(zeroReadyRIS, policy).Build()).unreadyDependencies(ctx, rbg)
	if len(blocked) != 1 || blocked[0] != "decode" || blockedErr != nil {
		t.Fatalf("coordinated rolling dependency with readyReplicas=0 must stay blocked, got blocked=%v err=%v", blocked, blockedErr)
	}

	// A dependency converged at a non-zero partition with later partial
	// unavailability must still report dependents as blocked.
	completedPartitionRIS := rollingRIS.DeepCopy()
	completedPartitionRIS.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(1))
	completedPartitionRIS.Status.ExpectedUpdatedReplicas = 1
	completedPartitionRIS.Status.UpdatedReplicas = 1
	completedPartitionRIS.Status.UpdatedReadyReplicas = 1
	completedPartitionRIS.Status.ReadyReplicas = 1
	partBlocked, partErr := newReconciler(fake.NewClientBuilder().WithScheme(scheme).WithObjects(completedPartitionRIS, policy).Build()).unreadyDependencies(ctx, rbg)
	if len(partBlocked) != 1 || partBlocked[0] != "decode" || partErr != nil {
		t.Fatalf("converged partition dependency with partial unavailability must stay blocked, got blocked=%v err=%v", partBlocked, partErr)
	}

	// A paused RIS rollout must not use the coordinated exception.
	pausedRIS := rollingRIS.DeepCopy()
	pausedRIS.Spec.UpdateStrategy.Paused = true
	pausedBlocked, pausedErr := newReconciler(fake.NewClientBuilder().WithScheme(scheme).WithObjects(pausedRIS, policy).Build()).unreadyDependencies(ctx, rbg)
	if len(pausedBlocked) != 1 || pausedBlocked[0] != "decode" || pausedErr != nil {
		t.Fatalf("paused rolling dependency must stay blocked, got blocked=%v err=%v", pausedBlocked, pausedErr)
	}
}

func TestGangObservationReadErrorReportsIncomplete(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Annotations = map[string]string{workloadconstants.GangSchedulingAnnotationKey: "true"}

	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	podGroupReadErr := apierrors.NewForbidden(
		schema.GroupResource{Group: "scheduling.volcano.sh", Resource: "podgroups"},
		rbg.Name, stderrors.New("podgroups is forbidden"))
	readErrClient := func(t *testing.T, podGroupErr error) client.Client {
		t.Helper()
		return fake.NewClientBuilder().WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if unstructuredObj, ok := obj.(*unstructured.Unstructured); ok && unstructuredObj.GetKind() == "PodGroup" {
						return podGroupErr
					}
					return cc.Get(ctx, key, obj, opts...)
				},
			}).Build()
	}

	t.Run("read failure reports observation incomplete", func(t *testing.T) {
		c := readErrClient(t, podGroupReadErr)
		r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}
		r.updateRBGWorkloadConditions(ctx, rbg, readyRoleStatuses(), expectedRevisions(), r.observeRuntimeFacts(ctx, rbg), nil)
		condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
		if condition == nil || condition.Status != metav1.ConditionUnknown || condition.Reason != "ObservationIncomplete" {
			t.Fatalf("a failed PodGroup read must report Unknown/ObservationIncomplete, got %+v", condition)
		}
		if !strings.Contains(condition.Message, "podgroups is forbidden") {
			t.Fatalf("message must describe the observation error, got %q", condition.Message)
		}
	})

	t.Run("missing pod group is a fact, not an error", func(t *testing.T) {
		c := readErrClient(t, apierrors.NewNotFound(schema.GroupResource{Group: "scheduling.volcano.sh", Resource: "podgroups"}, rbg.Name))
		r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}
		gangWaiting, err := r.observeGangWaiting(ctx, rbg)
		if err != nil {
			t.Fatalf("an absent PodGroup must not be an observation error: %v", err)
		}
		if gangWaiting {
			t.Fatal("an absent PodGroup must not be a waiting fact")
		}
	})

	t.Run("gang strategy read failure is an observation error", func(t *testing.T) {
		// The gang strategy resolves through CoordinatedPolicy; a read failure
		// cannot determine whether gang scheduling applies at all and must not
		// become a definite not-waiting fact while the reconcile later aborts.
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*workloadsv1alpha2.CoordinatedPolicy); ok {
						return apierrors.NewForbidden(
							schema.GroupResource{Group: "workloads.x-k8s.io", Resource: "coordinatedpolicies"},
							key.Name, stderrors.New("coordinatedpolicies is forbidden"))
					}
					return cc.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}
		if _, err := r.observeGangWaiting(ctx, rbg); err == nil {
			t.Fatal("a CoordinatedPolicy read failure must be reported as an observation error")
		}
	})
}

func TestRetainRBGBlockerFamily(t *testing.T) {
	progressing := func(reason string, observedGeneration int64) metav1.Condition {
		return metav1.Condition{
			Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
			Status:             metav1.ConditionTrue,
			Reason:             reason,
			ObservedGeneration: observedGeneration,
			Message:            "rbac denied",
		}
	}

	t.Run("unclassified error retains current-generation family", func(t *testing.T) {
		rbg := newProgressingRBG()
		rbg.Status.Conditions = []metav1.Condition{
			progressing(workloadconstants.ProgressingReasonPermissionDenied, rbg.Generation),
		}
		reason, message := retainRBGBlockerFamily(rbg, nil, workloadconstants.ProgressingReasonUnclassifiedBlocker, "server timeout")
		if reason != workloadconstants.ProgressingReasonPermissionDenied {
			t.Fatalf("got %s", reason)
		}
		if !strings.Contains(message, "rbac denied") || !strings.Contains(message, "server timeout") {
			t.Fatalf("message must record both facts, got %s", message)
		}
	})

	t.Run("stale generation and activity reasons are not retained", func(t *testing.T) {
		rbg := newProgressingRBG()
		rbg.Status.Conditions = []metav1.Condition{
			progressing(workloadconstants.ProgressingReasonPermissionDenied, rbg.Generation-1),
		}
		if reason, _ := retainRBGBlockerFamily(rbg, nil, workloadconstants.ProgressingReasonUnclassifiedBlocker, "timeout"); reason != workloadconstants.ProgressingReasonUnclassifiedBlocker {
			t.Fatalf("stale blocker must not be retained, got %s", reason)
		}
		rbg.Status.Conditions = []metav1.Condition{
			progressing(workloadconstants.ProgressingReasonRoleInstanceSetUpdated, rbg.Generation),
		}
		if reason, _ := retainRBGBlockerFamily(rbg, nil, workloadconstants.ProgressingReasonUnclassifiedBlocker, "timeout"); reason != workloadconstants.ProgressingReasonUnclassifiedBlocker {
			t.Fatalf("activity reason must not be retained, got %s", reason)
		}
	})

	t.Run("specific error replaces prior family", func(t *testing.T) {
		rbg := newProgressingRBG()
		rbg.Status.Conditions = []metav1.Condition{
			progressing(workloadconstants.ProgressingReasonPermissionDenied, rbg.Generation),
		}
		if reason, _ := retainRBGBlockerFamily(rbg, nil, workloadconstants.ProgressingReasonWaitingForQuota, "exceeded quota"); reason != workloadconstants.ProgressingReasonWaitingForQuota {
			t.Fatalf("specific error must win, got %s", reason)
		}
	})
}

func TestAllRolesUseRoleInstanceSet(t *testing.T) {
	if !allRolesUseRoleInstanceSet(newProgressingRBG()) {
		t.Fatal("default roles must use RoleInstanceSet")
	}
	rbg := newProgressingRBG()
	rbg.Spec.Roles[0].Annotations = map[string]string{
		"rbg.workloads.x-k8s.io/role-workload-type": "apps/v1/StatefulSet",
	}
	if allRolesUseRoleInstanceSet(rbg) {
		t.Fatal("mixed backend must not enable the new condition model")
	}
}

func TestClassifyGangIncompatibility(t *testing.T) {
	cases := []struct {
		message string
		want    string
	}{
		{"the installed Volcano version does not support this feature", workloadconstants.ProgressingReasonSchedulerUnsupported},
		{"unsupported subGroupPolicy", workloadconstants.ProgressingReasonSchedulerUnsupported},
		{"gang minReplicas above replicas", workloadconstants.ProgressingReasonIncompatibleGangConfig},
	}
	for _, tc := range cases {
		if got := classifyGangIncompatibility(stderrors.New(tc.message)); got != tc.want {
			t.Fatalf("classifyGangIncompatibility(%q) = %s, want %s", tc.message, got, tc.want)
		}
	}
}

func TestDependencyGatedRoleDoesNotReportDegradedUnknown(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"
	rbg.Spec.Roles[1].Dependencies = []string{"prefill"}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	prefillSet := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			Namespace:       rbg.Namespace,
			Generation:      1,
			Labels:          map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rbg, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleBasedGroup"))},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To[int32](1)},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{
			Replicas:      1,
			ReadyReplicas: 0,
			Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
				Type:               workloadsv1alpha2.RoleInstanceSetDegraded,
				Status:             corev1.ConditionFalse,
				Reason:             workloadconstants.DegradedReasonAsExpected,
				ObservedGeneration: 1,
			}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(prefillSet).Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}
	facts := r.observeRuntimeFacts(ctx, rbg)
	r.updateRBGWorkloadConditions(ctx, rbg, []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 1, ReadyReplicas: 0},
		{Name: "decode"},
	}, expectedRevisions(), facts, nil)

	degraded := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
	require.NotNil(t, degraded)
	require.Equal(t, metav1.ConditionFalse, degraded.Status)
	require.Equal(t, workloadconstants.DegradedReasonAsExpected, degraded.Reason)

	progressing := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.NotNil(t, progressing)
	require.Equal(t, metav1.ConditionTrue, progressing.Status)
	require.Equal(t, workloadconstants.ProgressingReasonWaitingForDependencies, progressing.Reason)
}

func TestReportRoleObservationErrorKeepsDependencyGatedDegradedFalse(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"
	rbg.Spec.Roles[1].Dependencies = []string{"prefill"}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	prefillSet := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			Namespace:       rbg.Namespace,
			Generation:      1,
			Labels:          map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rbg, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleBasedGroup"))},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To[int32](1)},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{
			Replicas:      1,
			ReadyReplicas: 0,
			Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
				Type:               workloadsv1alpha2.RoleInstanceSetDegraded,
				Status:             corev1.ConditionFalse,
				Reason:             workloadconstants.DegradedReasonAsExpected,
				ObservedGeneration: 1,
			}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(prefillSet).Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}

	err := r.reportRoleObservationError(ctx, rbg, nil, stderrors.New("rollout status read failed"))
	require.Error(t, err)

	degraded := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
	require.NotNil(t, degraded)
	require.Equal(t, metav1.ConditionFalse, degraded.Status)
	require.Equal(t, workloadconstants.DegradedReasonAsExpected, degraded.Reason)

	progressing := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.NotNil(t, progressing)
	require.Equal(t, metav1.ConditionUnknown, progressing.Status)
	require.Equal(t, workloadconstants.DegradedReasonObservationIncomplete, progressing.Reason)
}

func TestReportRoleObservationErrorRetainsRestartBudget(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	objects := make([]client.Object, 0, 1+len(rbg.Spec.Roles))
	objects = append(objects, rbg)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:            rbg.GetWorkloadName(role),
				Namespace:       rbg.Namespace,
				Generation:      rbg.Generation,
				Labels:          map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rbg, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleBasedGroup"))},
			},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: rbg.Generation,
				Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
					Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
					Status:             corev1.ConditionTrue,
					Reason:             workloadconstants.ProgressingReasonRestartBudgetExceeded,
					ObservedGeneration: rbg.Generation,
				}},
			},
		}
		objects = append(objects, set)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}

	cause := stderrors.New("rollout status read timed out")
	err := r.reportRoleObservationError(ctx, rbg, newRBGEntryBlockers(rbg), cause)
	require.ErrorIs(t, err, cause)

	progressing := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.NotNil(t, progressing)
	require.Equal(t, metav1.ConditionTrue, progressing.Status)
	require.Equal(t, workloadconstants.ProgressingReasonRestartBudgetExceeded, progressing.Reason)
	require.Contains(t, progressing.Message, cause.Error())
}

func TestReportRoleObservationErrorKeepsConfirmedBlockerOverRestartBudget(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"
	blocker := metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonPermissionDenied,
		Message:            "rbac denied",
		ObservedGeneration: rbg.Generation,
	}
	rbg.Status.Conditions = []metav1.Condition{blocker}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg).Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}

	err := r.reportRoleObservationError(ctx, rbg, &rbgEntryBlockers{own: &blocker}, stderrors.New("rollout read failed"))
	require.Error(t, err)

	progressing := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.NotNil(t, progressing)
	require.Equal(t, metav1.ConditionTrue, progressing.Status)
	require.Equal(t, workloadconstants.ProgressingReasonPermissionDenied, progressing.Reason)
}

func TestReportRoleObservationErrorDoesNotMaskHigherPriorityChildBlocker(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	objects := mixedChildBlockerObjects(rbg)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(objects...).
		WithObjects(objects...).
		Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}

	cause := stderrors.New("rollout status read timed out")
	err := r.reportRoleObservationError(ctx, rbg, newRBGEntryBlockers(rbg), cause)
	require.ErrorIs(t, err, cause)

	progressing := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.NotNil(t, progressing)
	require.Equal(t, workloadconstants.ProgressingReasonPermissionDenied, progressing.Reason,
		"a failed rollout read must not let the budget fact mask a confirmed child blocker")
}

func TestUpdateRBGWorkloadConditionsPreservesEvidenceOnPartialRead(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"
	rbg.Status.RoleStatuses = []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1},
		{Name: "decode", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	// prefill is an unclaimable orphan (a deterministic readErr); decode is NotFound.
	foreignPrefill := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			Namespace: rbg.Namespace,
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(foreignPrefill).Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}

	preserved := r.updateRBGWorkloadConditions(ctx, rbg, nil, nil, rbgRuntimeFacts{}, nil)
	require.True(t, preserved["decode"], "missing role with prior counters must stay preserved despite another role's read error")
	require.True(t, preserved["prefill"], "unclaimable orphan must be classified as missing for prior evidence")

	progressing := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.NotNil(t, progressing)
	require.Equal(t, metav1.ConditionUnknown, progressing.Status)
	require.Equal(t, workloadconstants.DegradedReasonObservationIncomplete, progressing.Reason)
}

func TestReportRoleObservationErrorRetainsConfirmedBlocker(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"
	rbg.Status.ObservedGeneration = rbg.Generation
	blocker := metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonWaitingForQuota,
		Message:            "quota exceeded",
		ObservedGeneration: rbg.Generation,
	}
	rbg.Status.Conditions = []metav1.Condition{blocker}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}

	err := r.reportRoleObservationError(ctx, rbg, &rbgEntryBlockers{own: &blocker}, stderrors.New("transient rollout read error"))
	require.Error(t, err)

	progressing := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.NotNil(t, progressing)
	require.Equal(t, metav1.ConditionTrue, progressing.Status)
	require.Equal(t, workloadconstants.ProgressingReasonWaitingForQuota, progressing.Reason)
	require.Equal(t, "quota exceeded", progressing.Message)
}

func TestUpdateRBGWorkloadConditionsRetainsConfirmedBlockerOnObservationError(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"
	blocker := metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		Reason:             workloadconstants.ProgressingReasonWaitingForQuota,
		Message:            "quota exceeded",
		ObservedGeneration: rbg.Generation,
	}
	rbg.Status.Conditions = []metav1.Condition{blocker}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	// prefill is a foreign RoleInstanceSet, causing a read error.
	foreignPrefill := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			Namespace: rbg.Namespace,
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(foreignPrefill).Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}

	r.updateRBGWorkloadConditions(ctx, rbg, nil, nil, rbgRuntimeFacts{}, &rbgEntryBlockers{own: &blocker})

	progressing := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	require.NotNil(t, progressing)
	require.Equal(t, metav1.ConditionTrue, progressing.Status)
	require.Equal(t, workloadconstants.ProgressingReasonWaitingForQuota, progressing.Reason)
	require.Equal(t, "quota exceeded", progressing.Message)
}

func TestUpdateRBGStatusClearsKEP502ConditionsForLegacyBackend(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"
	rbg.Spec.Roles[0].Annotations = map[string]string{
		workloadconstants.RoleWorkloadTypeAnnotationKey: workloadconstants.StatefulSetWorkloadType,
	}
	rbg.Status.ObservedGeneration = rbg.Generation
	rbg.Status.Conditions = []metav1.Condition{
		{
			Type:               string(workloadsv1alpha2.RoleBasedGroupReady),
			Status:             metav1.ConditionFalse,
			Reason:             "RoleNotReady",
			Message:            "Not all roles are ready",
			ObservedGeneration: rbg.Generation,
		},
		{
			Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
			Status:             metav1.ConditionFalse,
			Reason:             workloadconstants.ProgressingReasonConverged,
			ObservedGeneration: rbg.Generation,
		},
		{
			Type:               string(workloadsv1alpha2.RoleBasedGroupDegraded),
			Status:             metav1.ConditionFalse,
			Reason:             workloadconstants.DegradedReasonAsExpected,
			ObservedGeneration: rbg.Generation,
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	var statusWrites int
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(rbg).WithObjects(rbg).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName == "status" {
					statusWrites++
				}
				return client.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, recorder: record.NewFakeRecorder(2)}

	require.NoError(t, r.updateRBGStatus(ctx, rbg, nil, false, nil, nil))
	require.Equal(t, 1, statusWrites, "removing stale KEP-502 conditions must persist a status patch")
	require.Nil(t, apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded)))
	require.Nil(t, apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing)))
}

func TestCollectRISObservationsJoinsAllReadErrors(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	// Both roles have foreign sets, so both reads fail.
	foreignPrefill := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: rbg.GetWorkloadName(&rbg.Spec.Roles[0]), Namespace: rbg.Namespace},
	}
	foreignDecode := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: rbg.GetWorkloadName(&rbg.Spec.Roles[1]), Namespace: rbg.Namespace},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(foreignPrefill, foreignDecode).Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme}

	_, err := r.collectRISObservations(ctx, rbg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "role prefill")
	require.Contains(t, err.Error(), "role decode")
}

func TestUpdateRBGStatusEmitsWarningOnUnknownToTrue(t *testing.T) {
	ctx := context.Background()
	rbg := newProgressingRBG()
	rbg.Namespace = "default"
	rbg.UID = "rbg-uid"
	rbg.Status.ObservedGeneration = rbg.Generation
	rbg.Status.Conditions = []metav1.Condition{{
		Type:               string(workloadsv1alpha2.RoleBasedGroupDegraded),
		Status:             metav1.ConditionUnknown,
		Reason:             workloadconstants.DegradedReasonObservationIncomplete,
		Message:            "automatic group recovery state of roles decode, prefill is not confirmed",
		ObservedGeneration: rbg.Generation,
	}}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	exhaustedSet := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			Namespace:       rbg.Namespace,
			Generation:      1,
			Labels:          map[string]string{workloadconstants.GroupNameLabelKey: rbg.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rbg, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleBasedGroup"))},
		},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{
			ObservedGeneration: 1,
			Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
				Type:               workloadsv1alpha2.RoleInstanceSetDegraded,
				Status:             corev1.ConditionTrue,
				Reason:             workloadconstants.ProgressingReasonGroupRestartBudgetExceeded,
				ObservedGeneration: 1,
			}},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(rbg).WithObjects(rbg, exhaustedSet).Build()
	recorder := record.NewFakeRecorder(4)
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, recorder: recorder}

	roleStatuses := []workloadsv1alpha2.RoleStatus{{Name: "prefill"}, {Name: "decode"}}
	require.NoError(t, r.updateRBGStatus(ctx, rbg, roleStatuses, false, nil, nil))

	degraded := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
	require.NotNil(t, degraded)
	require.Equal(t, metav1.ConditionTrue, degraded.Status)
	require.Equal(t, workloadconstants.ProgressingReasonGroupRestartBudgetExceeded, degraded.Reason)
	require.Len(t, recorder.Events, 1)
	require.Contains(t, <-recorder.Events, "Warning GroupRestartBudgetExceeded")

	// Subsequent status update while already Degraded=True must not emit another warning.
	roleStatuses[0].Replicas = 1
	require.NoError(t, r.updateRBGStatus(ctx, rbg, roleStatuses, false, nil, nil))
	require.Empty(t, recorder.Events)
}

func TestRBGBlockerJoinedMessageKeepsTheOwnMessageWhole(t *testing.T) {
	// A role list large enough to spend the whole message budget on the summary, which ends with
	// "; and N more" of its own.
	roles := make([]string, 0, 4000)
	for i := 0; i < 4000; i++ {
		roles = append(roles, fmt.Sprintf("role-%04d-with-a-long-name", i))
	}
	own := "spec.groupTemplate.spec.roles[0]: workload type is not supported"

	summary := rbgBlockerMessage(workloadconstants.ProgressingReasonInvalidSpec, roles, rbgBlockerOwnReserve(own))
	require.Greater(t, len(summary), 1000, "the fixture has to push the summary against the budget")
	require.Contains(t, summary, "; and ", "the summary is the truncated shape with its own separator")

	joined := summary + rbgBlockerOwnMessageSeparator + boundConditionMessage(own)
	require.LessOrEqual(t, len(joined), rbgMessageByteLimit)
	require.True(t, strings.HasSuffix(joined, own), "the own message survives whole")
}

func TestRBGCurrentBlockerKeepsTheOwnMessageUnderAHugeRoleList(t *testing.T) {
	// Many children report the same family, so the summary is the truncated shape that ends with
	// "; and N more". The own message has to survive that: it is the actionable diagnostic a user
	// reads in the condition, and cutting it would leave only the role list.
	observations := make(map[string]risObservation, 4000)
	for i := 0; i < 4000; i++ {
		role := fmt.Sprintf("role-%04d-with-a-long-name", i)
		observations[role] = risObservation{
			generation: 3,
			progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
				Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
				Reason: workloadconstants.ProgressingReasonInvalidSpec, ObservedGeneration: 3,
			},
		}
	}
	const own = "spec.groupTemplate.spec.roles[0]: workload type is not supported"

	family, message := rbgCurrentBlocker(observations, rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: own})
	require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, family)
	require.LessOrEqual(t, len(message), rbgMessageByteLimit)
	require.Contains(t, message, "; and ", "the fixture has to push the summary against the budget")
	require.True(t, strings.HasSuffix(message, own), "the own message survives whole")

	require.True(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(message, 5)), storedBlocker(message, 5), own),
		"the second reconcile stores the same blocker, so its warning is not repeated")
}

func TestRBGBlockerJoinedMessageKeepsTheOwnMessageWhenItFits(t *testing.T) {
	// A 200-byte family summary next to a 20,000-byte controller error fits the 32,000-byte
	// budget, so the own message has to survive whole: cutting it would drop diagnostic text the
	// budget has room for.
	own := "spec.groupTemplate.spec.roles[0]: " + strings.Repeat("own-detail ", 2000)
	require.Greater(t, len(own), 20000)
	require.Less(t, len(own), rbgMessageByteLimit, "the fixture has to fit the budget on its own")

	observations := make(map[string]risObservation, 3)
	for _, role := range []string{"prefill", "decode", "encoder"} {
		observations[role] = risObservation{
			generation: 3,
			progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
				Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
				Reason: workloadconstants.ProgressingReasonInvalidSpec, ObservedGeneration: 3,
			},
		}
	}

	family, message := rbgCurrentBlocker(observations, rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: own})
	require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, family)
	require.LessOrEqual(t, len(message), rbgMessageByteLimit)
	require.Contains(t, message, "affects 3 roles", "the summary still describes the family")
	require.True(t, strings.HasSuffix(message, rbgBlockerOwnMessageSeparator+own),
		"the own message survives whole when the combined text fits")

	require.True(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(message, 4)), storedBlocker(message, 4), own),
		"an unchanged blocker does not re-fire its warning")
}

// TestRBGBlockerJoinedMessageKeepsTheOwnMessageNearTheLimit covers the case where the whole role
// list still fits beside the diagnostic, but only just. Reserving room for an omission clause
// before checking would drop the one role name and spend the bytes on "; and 1 more", cutting a
// diagnostic the budget has room for.
func TestRBGBlockerJoinedMessageKeepsTheOwnMessageNearTheLimit(t *testing.T) {
	own := strings.Repeat("d", rbgMessageByteLimit-32)
	observations := map[string]risObservation{"a": {
		generation: 3,
		progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
			Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
			Reason: workloadconstants.ProgressingReasonInvalidSpec, ObservedGeneration: 3,
		},
	}}

	family, message := rbgCurrentBlocker(observations, rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: own})
	require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, family)
	require.LessOrEqual(t, len(message), rbgMessageByteLimit)
	require.NotContains(t, message, "; and ", "the role name fits, so no role is omitted")
	require.True(t, strings.HasSuffix(message, rbgBlockerOwnMessageSeparator+own),
		"a diagnostic the budget has room for must not be truncated to make space for a clause")
}

// TestRBGBlockerObservationIncompleteSurvivesANearLimitSummary covers a standalone summary that
// fills the budget. The full-list shortcut must not apply to it: when a child read then fails the
// caller appends "; observation incomplete", and a summary at exactly the limit loses that
// diagnostic, which KEP-502 requires.
func TestRBGBlockerObservationIncompleteSurvivesANearLimitSummary(t *testing.T) {
	roles := make([]string, 761)
	for i := range roles {
		roles[i] = fmt.Sprintf("%040d", i)
	}
	summary := rbgBlockerMessage(workloadconstants.ProgressingReasonRestartBudgetExceeded, roles, 0)
	require.Less(t, len(summary), rbgMessageByteLimit,
		"a standalone summary keeps headroom for the suffix that follows it")

	entry := &metav1.Condition{
		Status:  metav1.ConditionTrue,
		Reason:  workloadconstants.ProgressingReasonRestartBudgetExceeded,
		Message: summary,
	}
	retained := childDerivedBlockerForObservationFailure(entry, stderrors.New("roleinstancesets.workloads.x-k8s.io is unavailable"))
	require.NotNil(t, retained)
	require.LessOrEqual(t, len(retained.Message), rbgMessageByteLimit)
	require.Contains(t, retained.Message, observationIncompleteSuffixSeparator,
		"the incomplete-observation diagnostic has to survive a near-limit summary")
}

// TestRBGBlockerRoleNameSeparatorDoesNotMimicTheJoin covers the reachable way a separator gets
// into a role summary. A role name only has to be non-empty, so admission accepts one carrying
// "; ", but a short name like that cannot produce a valid child name; what reaches this is a long
// role name whose generated child name is truncated before the separator, while the summary still
// renders the full role name. The summary is composed from the observed RoleInstanceSets, so the
// name arrives whole and the separator would be read as the join once the child blocker cleared.
func TestRBGBlockerRoleNameSeparatorDoesNotMimicTheJoin(t *testing.T) {
	// A 59-character group name leaves three characters for the role in the generated child name,
	// so the truncation lands inside the role name, before the separator, and the child name stays
	// a valid label. The names cover a single space and longer runs after the semicolon, including
	// one long enough that a byte-at-a-time rewrite would cost a pass per space.
	const groupName = "rbg-multirole-serving-preflight-canary-rollout-tenant-00001"
	for _, tc := range []struct{ name, roleName string }{
		{"single space", "preflight; canary"},
		{"two spaces", "preflight;  canary"},
		{"three spaces", "preflight;   canary"},
		{"long run", "preflight;" + strings.Repeat(" ", 100000) + "canary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roleName := tc.roleName
			role := &workloadsv1alpha2.RoleSpec{Name: roleName}
			rbg := &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{Name: groupName},
				Spec:       workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{*role}},
			}
			childName := rbg.GetWorkloadName(role)
			require.NotContains(t, childName, ";", "the generated child name has to be a valid label")
			truncatedRole := strings.TrimPrefix(childName, groupName+"-")
			require.True(t,
				len(truncatedRole) < len(roleName) && strings.HasPrefix(roleName, truncatedRole),
				"the fixture has to truncate inside the role name, before the separator: %s", childName)

			const own = "spec.groupTemplate.spec.roles[0]: workload type is not supported"
			observations := map[string]risObservation{roleName: {
				generation: 3,
				progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
					Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
					Reason: workloadconstants.ProgressingReasonInvalidSpec, ObservedGeneration: 3,
				},
			}}

			family, joined := rbgCurrentBlocker(observations, rbgRuntimeFacts{}, nil,
				&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: own})
			require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, family)

			// The child blocker clears, so the stored message is the bare own message. That is the
			// behaviour under test; the shape below only explains why the previous code broke it.
			require.True(t, preCheckBlockerUnchanged(
				rbgCarryingCondition(storedBlocker(boundConditionMessage(own), 4)),
				storedBlocker(joined, 4), own),
				"clearing the child blocker must not replay the unchanged warning")

			require.NotContains(t, strings.TrimSuffix(joined, rbgBlockerOwnMessageSeparator+own),
				rbgBlockerOwnMessageSeparator, "the summary must not carry the separator itself")
		})
	}
}

// TestRBGBlockerOtherFamiliesKeepTheRoleNameExactly covers a family whose summary is never parsed
// back. Other families are joined to controller messages too, but the preCheck warning gate only
// reads InvalidSpec messages, so only those role names are rewritten and the rest report the name
// as stored.
func TestRBGBlockerOtherFamiliesKeepTheRoleNameExactly(t *testing.T) {
	message := rbgBlockerMessage(workloadconstants.ProgressingReasonRestartBudgetExceeded,
		[]string{"preflight; canary"}, 0)
	require.Contains(t, message, "preflight; canary")
}

// TestPreCheckBlockerCompleteJoinComparesTheWholeOwnSegment covers a previous aggregate whose
// own segment ends with text that a later failure produces exactly. A suffix match would read
// that as the join and suppress the new warning.
func TestPreCheckBlockerCompleteJoinComparesTheWholeOwnSegment(t *testing.T) {
	const gang = `annotations "rbg.workloads.x-k8s.io/group-gang-scheduling" and ` +
		`"rbg.workloads.x-k8s.io/role-instance-gang-scheduling" cannot be set simultaneously`
	// Both blockers come from the writer, so the gate sees the conditions production would store:
	// the previous aggregate is what rbgCurrentBlocker returns for the earlier failure, and the
	// stored one is the bare message for the new failure.
	observations := map[string]risObservation{"prefill": {
		generation: 3,
		progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
			Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
			Reason: workloadconstants.ProgressingReasonInvalidSpec, ObservedGeneration: 3,
		},
	}}
	earlier := "spec.groupTemplate.spec.roles[0]: unsupported workload annotation; " + gang
	family, previous := rbgCurrentBlocker(observations, rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: earlier})
	require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, family)
	require.True(t, strings.HasSuffix(previous, gang),
		"the previous own segment ends with the new failure, which is the case under test")

	require.False(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(gang, 4)), storedBlocker(previous, 4), gang),
		"the previous own segment only ends with the new failure, it is not the failure")

	recorder := record.NewFakeRecorder(4)
	r := &RoleBasedGroupReconciler{recorder: recorder}
	r.emitPreCheckEvents(rbgCarryingCondition(storedBlocker(gang, 4)), storedBlocker(previous, 4), gang,
		[]preCheckEvent{{reason: InvalidGangSchedulingAnnotations, message: gang}})
	require.Len(t, recorder.Events, 1, "the new warning has to be emitted")
}

// TestRBGBlockerOmissionClauseIsNotUsedWhenItCostsMore covers a joined message that misses the
// budget by a byte. The omission clause is longer than the short role name it replaces, so
// omitting the name costs the diagnostic more bytes than it saves.
func TestRBGBlockerOmissionClauseIsNotUsedWhenItCostsMore(t *testing.T) {
	own := strings.Repeat("d", rbgMessageByteLimit-29)
	observations := map[string]risObservation{"a": {
		generation: 3,
		progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
			Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
			Reason: workloadconstants.ProgressingReasonInvalidSpec, ObservedGeneration: 3,
		},
	}}

	family, message := rbgCurrentBlocker(observations, rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: own})
	require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, family)
	require.LessOrEqual(t, len(message), rbgMessageByteLimit)
	require.NotContains(t, message, "; and ", "the clause costs more than the name it replaces")
	require.Contains(t, message, "affects 1 role a", "the short role name is kept")
}

// TestRBGBlockerOmissionClauseTieKeepsTheName covers a role name and the omission clause of the
// same length. Dropping the name saves nothing and costs the reader it, so the name is kept.
func TestRBGBlockerOmissionClauseTieKeepsTheName(t *testing.T) {
	own := strings.Repeat("d", rbgMessageByteLimit-37)
	observations := map[string]risObservation{"worker-east": {
		generation: 3,
		progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
			Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
			Reason: workloadconstants.ProgressingReasonInvalidSpec, ObservedGeneration: 3,
		},
	}}

	family, message := rbgCurrentBlocker(observations, rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: own})
	require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, family)
	require.LessOrEqual(t, len(message), rbgMessageByteLimit)
	require.NotContains(t, message, "; and ", "a tie saves no bytes, so the name stays")
	require.Contains(t, message, "worker-east")
}

// TestPreCheckBlockerNewFailureIsNotSuppressedByASeparatorInTheStoredError covers a bare
// validation error that was cut right after a separator of its own. The fragment behind that
// separator is a single "a", which is also how the next failure starts, so reading it as the
// child-summary join suppresses the warning for a genuinely new blocker.
func TestPreCheckBlockerNewFailureIsNotSuppressedByASeparatorInTheStoredError(t *testing.T) {
	// The stored blocker is a bare error, cut so that only "a" follows its last separator.
	previous := strings.Repeat("x", rbgMessageByteLimit-6) + rbgBlockerOwnMessageSeparator + "a" +
		rbgConditionMessageEllipsis
	require.Len(t, previous, rbgMessageByteLimit)

	// The new failure starts with that fragment.
	own := `annotations "rbg.workloads.x-k8s.io/group-gang-scheduling" and ` +
		`"rbg.workloads.x-k8s.io/role-instance-gang-scheduling" cannot be set simultaneously`

	require.False(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(own, 4)), storedBlocker(previous, 4), own),
		"a different failure is a new warning even when its text starts like the extracted fragment")

	recorder := record.NewFakeRecorder(4)
	r := &RoleBasedGroupReconciler{recorder: recorder}
	r.emitPreCheckEvents(rbgCarryingCondition(storedBlocker(own, 4)), storedBlocker(previous, 4), own,
		[]preCheckEvent{{reason: InvalidGangSchedulingAnnotations, message: own}})
	require.Len(t, recorder.Events, 1, "the new warning has to be emitted")
}

func TestRBGBlockerJoinedMessageDoesNotRepeatTheWarningWhenTruncated(t *testing.T) {
	// An own message larger than the whole budget cannot be carried at the tail of a bounded
	// message: the composed text is cut, so the stored blocker no longer ends with the own
	// message. The gate compares the stored condition with the previous one rather than
	// matching the own message inside it, so the warning still does not repeat. Matching the
	// suffix here is what used to re-fire it on every retry of an oversized aggregate.
	own := "spec.groupTemplate.spec.roles[0]: " + strings.Repeat("own-detail ", rbgMessageByteLimit/11+64)
	require.Greater(t, len(own), rbgMessageByteLimit, "the fixture has to exceed the whole budget")

	observations := make(map[string]risObservation, 200)
	for i := 0; i < 200; i++ {
		observations[fmt.Sprintf("role-%03d", i)] = risObservation{
			generation: 3,
			progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
				Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
				Reason: workloadconstants.ProgressingReasonInvalidSpec, ObservedGeneration: 3,
			},
		}
	}

	family, message := rbgCurrentBlocker(observations, rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: own})
	require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, family)
	require.LessOrEqual(t, len(message), rbgMessageByteLimit, "the composed message has to fit the budget")
	require.Contains(t, message, "affects 200 roles", "the summary still describes the family")

	require.NotContains(t, message, own,
		"the fixture has to be truncated inside the own message for the old suffix match to fail")

	// The retry persists the same blocker, so nothing is emitted: the truncation no longer
	// decides whether the warning repeats.
	previous := storedBlocker(message, 4)
	rbg := rbgCarryingCondition(previous)
	recorder := record.NewFakeRecorder(4)
	r := &RoleBasedGroupReconciler{recorder: recorder}
	r.emitPreCheckEvents(rbg, previous.DeepCopy(), own, []preCheckEvent{
		{reason: FailedReconcileWorkload, message: "Failed to validate role role-000 declaration, err: oversized"},
	})
	require.Empty(t, recorder.Events,
		"an unchanged truncated blocker must not re-fire the buffered warning")

	// Control: a different failure in the same generation is a new blocker and still warns. Both
	// sides are built by the real builder from the error that produced them; they are different
	// texts in the same blocker family, not the same text reused.
	const other = "spec.groupTemplate.spec.roles[1]: workload type is not supported"
	_, changedMessage := rbgCurrentBlocker(observations, rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: other})
	changed := storedBlocker(changedMessage, 4)
	r.emitPreCheckEvents(rbgCarryingCondition(changed), previous.DeepCopy(), other, []preCheckEvent{
		{reason: FailedReconcileWorkload, message: other},
	})
	require.Len(t, recorder.Events, 1, "a changed blocker still emits its warning")
}

// storedBlocker builds the Progressing condition the status writer persists for a
// configuration-family blocker, which is the shape the warning gate compares.
func storedBlocker(message string, generation int64) *metav1.Condition {
	return &metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupProgressing), Status: metav1.ConditionTrue,
		Reason: workloadconstants.ProgressingReasonInvalidSpec, Message: message,
		ObservedGeneration: generation,
	}
}

// rbgCarryingCondition is the object a status write left carrying cond.
func rbgCarryingCondition(cond *metav1.Condition) *workloadsv1alpha2.RoleBasedGroup {
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rbg", Namespace: "default", Generation: cond.ObservedGeneration},
	}
	apimeta.SetStatusCondition(&rbg.Status.Conditions, *cond)
	return rbg
}

// TestPreCheckBlockerUnchangedWithTheOmittedRoleClause covers the stored blocker the writer
// actually produces when the controller's own message fills the budget. The summary gives up its
// room first, so it keeps no role names and states them as "; and N more" instead -- a clause
// that carries the separator the gate uses to find the boundary. Reading the first separator
// there takes the clause for the join, extracts "and N more; <error>" as the start of the own
// message, and replays every buffered warning when the child part flips between the aggregate and
// the bare error.
func TestPreCheckBlockerUnchangedWithTheOmittedRoleClause(t *testing.T) {
	observations := map[string]risObservation{}
	for _, role := range []string{"prefill", "decode"} {
		observations[role] = risObservation{
			generation: 3,
			progressing: &workloadsv1alpha2.RoleInstanceSetCondition{
				Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
				Reason: workloadconstants.ProgressingReasonInvalidSpec, ObservedGeneration: 3,
			},
		}
	}
	// Long enough to take the whole budget, and carrying a separator of its own, so the case
	// covers both boundaries the gate has to tell apart.
	own := `annotations "rbg.workloads.x-k8s.io/workload-type" is unsupported: ` +
		`apps/v1/StatefulSet; detail ` + strings.Repeat("e", rbgMessageByteLimit)

	family, joined := rbgCurrentBlocker(observations, rbgRuntimeFacts{}, nil,
		&rbgOwnBlocker{reason: workloadconstants.ProgressingReasonInvalidSpec, message: own})
	require.Equal(t, workloadconstants.ProgressingReasonInvalidSpec, family)
	require.Contains(t, joined, "; and ", "the fixture has to keep the omitted-role clause")
	require.True(t, strings.HasSuffix(joined, rbgConditionMessageEllipsis),
		"the fixture has to be cut, or it does not exercise the truncated form")

	bare := boundConditionMessage(own)
	require.True(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(bare, 4)), storedBlocker(joined, 4), own),
		"the child blocker clearing must not replay the warning")
	require.True(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(joined, 4)), storedBlocker(bare, 4), own),
		"the child blocker appearing must not replay the warning either")

	recorder := record.NewFakeRecorder(4)
	r := &RoleBasedGroupReconciler{recorder: recorder}
	r.emitPreCheckEvents(rbgCarryingCondition(storedBlocker(bare, 4)), storedBlocker(joined, 4), own,
		[]preCheckEvent{{reason: InvalidGangSchedulingAnnotations, message: own}})
	require.Empty(t, recorder.Events, "the flap must not replay the buffered warning")
}

// TestPreCheckBlockerUnchangedAcrossAChildReadFlap pins the gate against the child part of
// the message moving underneath an unchanged preCheck failure. The writer stores the
// child-aggregated "<family> affects roles ...; <own>" form when the RoleInstanceSet read
// succeeds and the bare own message when it fails, and a role list that shrinks changes the
// aggregate; none of those flips is a new failure, so none of them may replay the warning.
func TestPreCheckBlockerUnchangedAcrossAChildReadFlap(t *testing.T) {
	const own = `annotations "rbg.workloads.x-k8s.io/group-gang-scheduling" and ` +
		`"rbg.workloads.x-k8s.io/role-instance-gang-scheduling" cannot be set simultaneously`
	aggregated := workloadconstants.ProgressingReasonInvalidSpec +
		" affects 2 roles prefill, decode; " + own
	shrunk := workloadconstants.ProgressingReasonInvalidSpec +
		" affects 1 role prefill; " + own

	// The retry's read failed, so it stored the bare own message over the aggregate.
	bare := rbgCarryingCondition(storedBlocker(own, 4))
	require.True(t, preCheckBlockerUnchanged(bare, storedBlocker(aggregated, 4), own),
		"a read failure that drops the child aggregate must not replay the warning")

	// A role list that shrank changed the aggregate but not the failure.
	require.True(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(shrunk, 4)), storedBlocker(aggregated, 4), own),
		"a changed child role list must not replay the warning")

	// The buffer itself stays quiet on the flap.
	recorder := record.NewFakeRecorder(4)
	r := &RoleBasedGroupReconciler{recorder: recorder}
	r.emitPreCheckEvents(bare, storedBlocker(aggregated, 4), own, []preCheckEvent{
		{reason: InvalidGangSchedulingAnnotations, message: own},
	})
	require.Empty(t, recorder.Events, "the flap must not replay the buffered warning")

	// An own message long enough that the joined form is cut inside it. The child part still
	// moves underneath, so the same failure may not replay the warning: the stored text carries
	// the start of the own message, as many bytes as the summary prefix left.
	long := strings.Repeat("e", rbgMessageByteLimit+1000)
	oversized := long + " and the tail the budget cuts"
	oversizedJoined := boundConditionMessage(
		workloadconstants.ProgressingReasonInvalidSpec + " affects 1 role prefill; " + oversized)
	require.True(t, strings.HasSuffix(oversizedJoined, rbgConditionMessageEllipsis),
		"the fixture has to be cut short, or it does not exercise the truncated form")
	require.True(t, len(oversizedJoined) > rbgMessageByteLimit-utf8.UTFMax,
		"the cut has to land at the budget")
	oversizedBare := boundConditionMessage(oversized)
	require.True(t, strings.HasSuffix(oversizedBare, rbgConditionMessageEllipsis))

	require.True(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(oversizedBare, 4)), storedBlocker(oversizedJoined, 4), oversized),
		"an oversized joined message cut inside the own text must still match the bare form")
	require.True(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(oversizedJoined, 4)), storedBlocker(oversizedBare, 4), oversized),
		"the same flap in the other direction must match too")

	oversizedRecorder := record.NewFakeRecorder(4)
	oversizedReconciler := &RoleBasedGroupReconciler{recorder: oversizedRecorder}
	oversizedReconciler.emitPreCheckEvents(
		rbgCarryingCondition(storedBlocker(oversizedBare, 4)), storedBlocker(oversizedJoined, 4), oversized,
		[]preCheckEvent{{reason: InvalidGangSchedulingAnnotations, message: oversized}},
	)
	require.Empty(t, oversizedRecorder.Events, "the oversized flap must not replay the buffered warning")

	// The own message can carry the separator itself: a validation error echoes an annotation
	// value verbatim, so "apps/v1/StatefulSet; detail" puts one inside the failure. The join is
	// still the first separator in the stored text, and reading the last one would take that
	// echoed value for the boundary and replay the warning on every flap.
	withSeparator := `annotations "rbg.workloads.x-k8s.io/workload-type" is unsupported: ` +
		`apps/v1/StatefulSet; detail ` + long
	withSeparatorJoined := boundConditionMessage(
		workloadconstants.ProgressingReasonInvalidSpec + " affects 1 role prefill; " + withSeparator)
	require.True(t, strings.HasSuffix(withSeparatorJoined, rbgConditionMessageEllipsis))
	require.Greater(t, strings.Count(withSeparatorJoined, rbgBlockerOwnMessageSeparator), 1,
		"the fixture has to carry a separator inside the own text, or it does not exercise the boundary")
	require.True(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(boundConditionMessage(withSeparator), 4)),
		storedBlocker(withSeparatorJoined, 4), withSeparator),
		"a separator inside the own text must not be read as the boundary with the child summary")

	// Control: a different oversized failure that diverges before the cut is a new failure.
	diverged := "d" + long[1:] + " and the tail the budget cuts"
	require.False(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(boundConditionMessage(diverged), 4)),
		storedBlocker(oversizedJoined, 4), diverged),
		"a different oversized failure is a new warning")

	// Control: a different preCheck failure in the same generation is still reported.
	other := own + "; a second, different failure"
	require.False(t, preCheckBlockerUnchanged(
		rbgCarryingCondition(storedBlocker(other, 4)), storedBlocker(aggregated, 4), other),
		"a new failure is a new warning")
	r.emitPreCheckEvents(rbgCarryingCondition(storedBlocker(other, 4)), storedBlocker(aggregated, 4), other,
		[]preCheckEvent{{reason: InvalidGangSchedulingAnnotations, message: other}})
	require.Len(t, recorder.Events, 1, "a new failure must still emit")
}
