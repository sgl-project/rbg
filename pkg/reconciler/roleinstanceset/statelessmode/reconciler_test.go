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

package statelessmode

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/revision"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
	"sigs.k8s.io/rbgs/pkg/utils/expectations"
	historyutil "sigs.k8s.io/rbgs/pkg/utils/history"
)

func TestReconcileListFailureReportsDegraded(t *testing.T) {
	ctx := context.Background()
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ris", Namespace: "default", UID: "ris-uid", Generation: 3},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
			Type: workloadsv1alpha2.RoleInstanceSetDegraded, Status: v1.ConditionFalse,
			Reason: constants.DegradedReasonAsExpected, ObservedGeneration: 3,
		}}},
	}
	listErr := errors.New("RoleInstance list failed")
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return listErr
			},
		}).Build()
	r := &ReconcileInstanceSet{Client: c, scheme: scheme}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)}
	_, err := r.Reconcile(ctx, req)
	require.ErrorIs(t, err, listErr)

	got := &workloadsv1alpha2.RoleInstanceSet{}
	require.NoError(t, c.Get(ctx, req.NamespacedName, got))
	require.Len(t, got.Status.Conditions, 1)
	require.Equal(t, v1.ConditionUnknown, got.Status.Conditions[0].Status)
	require.Equal(t, constants.DegradedReasonObservationIncomplete, got.Status.Conditions[0].Reason)
	require.Equal(t, got.Generation, got.Status.Conditions[0].ObservedGeneration)
}

func newObservationReconciler(t *testing.T, revisionHooks interceptor.Funcs) (*ReconcileInstanceSet, *workloadsv1alpha2.RoleInstanceSet, *workloadsv1alpha2.RoleInstance) {
	t.Helper()
	require.NoError(t, workloadsv1alpha2.AddToScheme(clientgoscheme.Scheme))
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ris", Namespace: "default", UID: "ris-uid", Generation: 3, ResourceVersion: "1"},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{
			ObservedGeneration: 2, CurrentRevision: "current", UpdateRevision: "target", Replicas: 2, ReadyReplicas: 1,
			Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{
				{Type: workloadsv1alpha2.RoleInstanceSetProgressing, Status: v1.ConditionTrue, Reason: constants.ProgressingReasonScalingUp, ObservedGeneration: 2},
				{Type: workloadsv1alpha2.RoleInstanceSetDegraded, Status: v1.ConditionFalse, Reason: constants.DegradedReasonAsExpected, ObservedGeneration: 3},
			},
		},
	}
	ri := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ri", Namespace: set.Namespace, UID: "ri-uid", ResourceVersion: "10",
			Labels:          utils.GenSelectorLabel(set),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, utils.ControllerKind)},
		},
	}
	ri.Status.RestartBudgetExhausted = true
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(set, ri).
		WithStatusSubresource(set, ri).Build()
	return &ReconcileInstanceSet{
		Client: c, scheme: c.Scheme(), recorder: record.NewFakeRecorder(10),
		controllerHistory: historyutil.NewHistory(interceptor.NewClient(c, revisionHooks)),
		revisionControl:   revision.NewRevisionControl(),
	}, set, ri
}

func TestRevisionFailureRefreshesOnlyDegraded(t *testing.T) {
	for _, stage := range []string{"list", "create"} {
		t.Run(stage, func(t *testing.T) {
			ctx := context.Background()
			revisionErr := errors.New("revision failed")
			r, set, ri := newObservationReconciler(t, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if stage == "list" {
						return revisionErr
					}
					return c.List(ctx, list, opts...)
				},
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					return revisionErr
				},
			})
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)}
			check := func(want v1.ConditionStatus, reason string) string {
				t.Helper()
				_, err := r.Reconcile(ctx, req)
				require.ErrorIs(t, err, revisionErr)
				got := &workloadsv1alpha2.RoleInstanceSet{}
				require.NoError(t, r.Get(ctx, req.NamespacedName, got))
				require.Len(t, got.Status.Conditions, 2)
				cond := got.Status.Conditions[1]
				require.Equal(t, workloadsv1alpha2.RoleInstanceSetDegraded, cond.Type)
				require.Equal(t, want, cond.Status)
				require.Equal(t, reason, cond.Reason)
				require.Equal(t, set.Generation, cond.ObservedGeneration)
				got.Status.Conditions[1] = set.Status.Conditions[1]
				require.Equal(t, set.Status, got.Status)
				return got.ResourceVersion
			}
			rv := check(v1.ConditionTrue, constants.ProgressingReasonGroupRestartBudgetExceeded)
			require.Equal(t, rv, check(v1.ConditionTrue, constants.ProgressingReasonGroupRestartBudgetExceeded))
			ri.Status.RestartBudgetExhausted = false
			require.NoError(t, r.Status().Update(ctx, ri))
			check(v1.ConditionFalse, constants.DegradedReasonAsExpected)
			require.Len(t, r.recorder.(*record.FakeRecorder).Events, 1)
		})
	}
}

func TestRevisionFailureRejectsStaleObservation(t *testing.T) {
	ctx := context.Background()
	revisionErr := errors.New("revision list failed")
	var set *workloadsv1alpha2.RoleInstanceSet
	r, set, _ := newObservationReconciler(t, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			newer := set.DeepCopy()
			newer.Status.ReadyReplicas = 2
			require.NoError(t, c.Status().Update(ctx, newer))
			return revisionErr
		},
	})
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)}
	_, err := r.Reconcile(ctx, req)
	require.ErrorIs(t, err, revisionErr)
	require.True(t, apierrors.IsConflict(err))
	got := &workloadsv1alpha2.RoleInstanceSet{}
	require.NoError(t, r.Get(ctx, req.NamespacedName, got))
	require.Equal(t, int32(2), got.Status.ReadyReplicas)
	require.Equal(t, v1.ConditionFalse, got.Status.Conditions[1].Status)
	require.Empty(t, r.recorder.(*record.FakeRecorder).Events)
}

func TestInstanceVersionWaitAndTimeout(t *testing.T) {
	ctx := context.Background()
	revisionErr := errors.New("revision list failed")
	r, set, ri := newObservationReconciler(t, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return revisionErr
		},
	})
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)}
	written := ri.DeepCopy()
	written.ResourceVersion = "11"
	utils.ResourceVersionExpectations.Expect(written)
	timeout := expectations.ExpectationTimeout
	t.Cleanup(func() {
		utils.ResourceVersionExpectations.Delete(ri)
		expectations.ExpectationTimeout = timeout
	})
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	got := &workloadsv1alpha2.RoleInstanceSet{}
	require.NoError(t, r.Get(ctx, req.NamespacedName, got))
	require.Equal(t, set.ResourceVersion, got.ResourceVersion)

	expectations.ExpectationTimeout = 0
	_, err = r.Reconcile(ctx, req)
	require.Error(t, err, "timeout must trigger a rate-limited retry")
	require.NotErrorIs(t, err, revisionErr)
	require.NoError(t, r.Get(ctx, req.NamespacedName, got))
	require.Len(t, got.Status.Conditions, 2)
	require.Equal(t, v1.ConditionUnknown, got.Status.Conditions[1].Status)
	require.Equal(t, constants.DegradedReasonObservationIncomplete, got.Status.Conditions[1].Reason)
	require.Equal(t, set.Status.ObservedGeneration, got.Status.ObservedGeneration)
	got.Status.Conditions[1].Status = v1.ConditionTrue
	got.Status.Conditions[1].Reason = constants.ProgressingReasonGroupRestartBudgetExceeded
	require.NoError(t, r.Status().Update(ctx, got))
	rv := got.ResourceVersion
	_, err = r.Reconcile(ctx, req)
	require.Error(t, err)
	require.NoError(t, r.Get(ctx, req.NamespacedName, got))
	require.Equal(t, rv, got.ResourceVersion, "timeout must preserve confirmed exhaustion")
	satisfied, _ := utils.ResourceVersionExpectations.IsSatisfied(ri)
	require.False(t, satisfied)

	ri.Status.RestartBudgetExhausted = false
	require.NoError(t, r.Status().Update(ctx, ri))
	require.Equal(t, written.ResourceVersion, ri.ResourceVersion)
	_, err = r.Reconcile(ctx, req)
	require.ErrorIs(t, err, revisionErr)
	require.NoError(t, r.Get(ctx, req.NamespacedName, got))
	require.Equal(t, v1.ConditionFalse, got.Status.Conditions[1].Status)
	require.Empty(t, r.recorder.(*record.FakeRecorder).Events)
}

func TestTruncateHistoryKeepsLiveShortHashRevision(t *testing.T) {
	limit := int32(0)
	set := &workloadsv1alpha2.RoleInstanceSet{
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			RevisionHistoryLimit: &limit,
		},
	}
	revisions := []*apps.ControllerRevision{
		newStatelessRevision("instanceset-aaa111", 1),
		newStatelessRevision("instanceset-bbb222", 2),
		newStatelessRevision("instanceset-ccc333", 3),
	}
	instances := []*workloadsv1alpha2.RoleInstance{
		{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: "aaa111",
				},
			},
		},
	}
	reconciler := &ReconcileInstanceSet{
		controllerHistory: &fakeStatelessHistory{},
	}

	err := reconciler.truncateHistory(set, instances, revisions, revisions[1], revisions[2])
	if err != nil {
		t.Fatalf("truncateHistory() error = %v", err)
	}

	history := reconciler.controllerHistory.(*fakeStatelessHistory)
	if len(history.deleted) != 0 {
		t.Fatalf("deleted revisions = %v, want none", history.deleted)
	}
}

func TestTruncateHistoryUsesDefaultLimitWhenRevisionHistoryLimitIsNil(t *testing.T) {
	set := &workloadsv1alpha2.RoleInstanceSet{}
	revisions := make([]*apps.ControllerRevision, 0, 13)
	for i := 1; i <= 13; i++ {
		revisions = append(revisions, newStatelessRevision(fmt.Sprintf("instanceset-rev-%d", i), int64(i)))
	}

	reconciler := &ReconcileInstanceSet{
		controllerHistory: &fakeStatelessHistory{},
	}

	err := reconciler.truncateHistory(set, nil, revisions, revisions[11], revisions[12])
	if err != nil {
		t.Fatalf("truncateHistory() error = %v", err)
	}

	history := reconciler.controllerHistory.(*fakeStatelessHistory)
	want := []string{"instanceset-rev-1"}
	if len(history.deleted) != len(want) {
		t.Fatalf("deleted revisions = %v, want %v", history.deleted, want)
	}
	for i := range want {
		if history.deleted[i] != want[i] {
			t.Fatalf("deleted[%d] = %q, want %q", i, history.deleted[i], want[i])
		}
	}
}

func newStatelessRevision(name string, revision int64) *apps.ControllerRevision {
	return &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Revision:   revision,
	}
}

type fakeStatelessHistory struct {
	deleted []string
}

func (f *fakeStatelessHistory) ListControllerRevisions(metav1.Object, labels.Selector) ([]*apps.ControllerRevision, error) {
	return nil, nil
}

func (f *fakeStatelessHistory) CreateControllerRevision(metav1.Object, *apps.ControllerRevision, *int32) (*apps.ControllerRevision, error) {
	return nil, nil
}

func (f *fakeStatelessHistory) DeleteControllerRevision(revision *apps.ControllerRevision) error {
	f.deleted = append(f.deleted, revision.Name)
	return nil
}

func (f *fakeStatelessHistory) UpdateControllerRevision(*apps.ControllerRevision, int64) (*apps.ControllerRevision, error) {
	return nil, nil
}

func (f *fakeStatelessHistory) AdoptControllerRevision(metav1.Object, schema.GroupVersionKind, *apps.ControllerRevision) (*apps.ControllerRevision, error) {
	return nil, nil
}

func (f *fakeStatelessHistory) ReleaseControllerRevision(metav1.Object, *apps.ControllerRevision) (*apps.ControllerRevision, error) {
	return nil, nil
}

func TestLifecycleModeSwitchRequiresRedispatch(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Name: "switched", Namespace: "default"}}
	set.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/drain": "yes"}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).Build()
	r := &ReconcileInstanceSet{Client: c, scheme: scheme}
	result, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(set)})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
}
