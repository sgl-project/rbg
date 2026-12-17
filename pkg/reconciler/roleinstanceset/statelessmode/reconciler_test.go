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
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	revisioncontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/revision"
	synccontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/sync"
	statelessutils "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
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

// newPortFailureReconciler returns a one-replica set whose only component
// declares alloc, with a reconciler and revision for it. Port allocation is
// disabled in unit tests, so a PodScoped alloc always fails, and a RoleScoped
// one fails because the set annotations never got its port.
func newPortFailureReconciler(t *testing.T, alloc portallocator.PortAllocation) (
	*ReconcileInstanceSet, *workloadsv1alpha2.RoleInstanceSet, *apps.ControllerRevision, *record.FakeRecorder, client.Client) {
	t.Helper()
	raw, err := json.Marshal(&portallocator.PortAllocatorConfig{Allocations: []portallocator.PortAllocation{alloc}})
	require.NoError(t, err)
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ris-ports", Namespace: "default", UID: "ris-ports-uid", Generation: 1},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Replicas: ptr.To[int32](1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ris-ports"}},
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Components: []workloadsv1alpha2.RoleInstanceComponent{{
						Name: "worker",
						Template: v1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
								portallocator.PortAllocatorAnnotationKey: string(raw),
							}},
							Spec: v1.PodSpec{Containers: []v1.Container{{Name: "app", Image: "nginx:1.0"}}},
						},
					}},
				},
			},
		},
	}
	// The revision codec encodes the set through client-go's scheme.
	require.NoError(t, workloadsv1alpha2.AddToScheme(clientgoscheme.Scheme))
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).Build()
	recorder := record.NewFakeRecorder(16)
	r := &ReconcileInstanceSet{
		Client: c, scheme: scheme, recorder: recorder,
		revisionControl: revisioncontrol.NewRevisionControl(),
		syncControl:     synccontrol.New(c, recorder),
	}
	t.Cleanup(func() { statelessutils.ScaleExpectations.DeleteExpectations(statelessutils.GetControllerKey(set)) })
	var collisionCount int32
	revision, err := r.revisionControl.NewRevision(set, 1, &collisionCount)
	require.NoError(t, err)
	return r, set, revision, recorder, c
}

func progressingCondition(status *workloadsv1alpha2.RoleInstanceSetStatus) *workloadsv1alpha2.RoleInstanceSetCondition {
	var progressing *workloadsv1alpha2.RoleInstanceSetCondition
	for i := range status.Conditions {
		if status.Conditions[i].Type == workloadsv1alpha2.RoleInstanceSetProgressing {
			progressing = &status.Conditions[i]
		}
	}
	return progressing
}

// A port allocation failure during a stateless scale-up must reach operators
// like any other scale error: syncInstanceSet returns it, sets a Progressing
// condition carrying the cause, and emits a Warning event; nothing is created.
func TestSyncInstanceSetSurfacesPortAllocationFailure(t *testing.T) {
	r, set, revision, recorder, c := newPortFailureReconciler(t,
		portallocator.PortAllocation{Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped})
	newStatus := &workloadsv1alpha2.RoleInstanceSetStatus{}

	err := r.syncInstanceSet(set, newStatus, revision, revision, []*apps.ControllerRevision{revision}, nil)

	require.ErrorIs(t, err, portallocator.ErrRoleScopedPortNotFound)
	progressing := progressingCondition(newStatus)
	require.NotNil(t, progressing)
	require.Equal(t, v1.ConditionTrue, progressing.Status)
	require.Contains(t, progressing.Message, portallocator.ErrRoleScopedPortNotFound.Error())
	require.NotEmpty(t, recorder.Events)
	require.Contains(t, <-recorder.Events, v1.EventTypeWarning)
	list := &workloadsv1alpha2.RoleInstanceList{}
	require.NoError(t, c.List(context.Background(), list))
	require.Empty(t, list.Items)
}

// The candidate that failed allocation is never created, so its random ID is
// regenerated on every retry. A persistent failure must still give the same
// Progressing message on each reconcile, so the Warning event fires once.
func TestSyncInstanceSetPortAllocationFailureMessageIsStableAcrossRetries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alloc portallocator.PortAllocation
		cause error
	}{
		{name: "missing role-scoped port", cause: portallocator.ErrRoleScopedPortNotFound,
			alloc: portallocator.PortAllocation{Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped}},
		{name: "pod-scoped allocator disabled", cause: portallocator.ErrPortAllocatorDisabled,
			alloc: portallocator.PortAllocation{Name: "http-port", Env: "HTTP_PORT", Scope: portallocator.PodScoped}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, portallocator.IsEnabled())
			r, set, revision, recorder, _ := newPortFailureReconciler(t, tc.alloc)
			var messages []string
			for pass := 0; pass < 2; pass++ {
				newStatus := &workloadsv1alpha2.RoleInstanceSetStatus{}
				err := r.syncInstanceSet(set, newStatus, revision, revision, []*apps.ControllerRevision{revision}, nil)
				require.ErrorIs(t, err, tc.cause)
				progressing := progressingCondition(newStatus)
				require.NotNil(t, progressing)
				messages = append(messages, progressing.Message)
				// The next reconcile sees the status this one wrote.
				set.Status.Conditions = newStatus.Conditions
			}

			require.Equal(t, messages[0], messages[1])
			require.Contains(t, messages[0], "revision "+revision.Name)
			require.Len(t, recorder.Events, 1)
		})
	}
}

// updateRecordingSync delegates to the real sync control and records whether
// the update pass ran.
type updateRecordingSync struct {
	synccontrol.Interface
	updates int
}

func (s *updateRecordingSync) Update(set *workloadsv1alpha2.RoleInstanceSet, currentRevision, updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision, instances []*workloadsv1alpha2.RoleInstance) error {
	s.updates++
	return s.Interface.Update(set, currentRevision, updateRevision, revisions, instances)
}

// A scale-out whose every candidate fails port allocation must not fall
// through to the update pass in the same reconcile: with an old-revision
// instance waiting for update, Update could specified-delete it while its
// update-revision replacement cannot be built.
func TestSyncInstanceSetSkipsUpdateWhenScaleOutAllocationFails(t *testing.T) {
	r, set, revision, _, _ := newPortFailureReconciler(t,
		portallocator.PortAllocation{Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped})
	set.Spec.Replicas = ptr.To[int32](2)
	recording := &updateRecordingSync{Interface: r.syncControl}
	r.syncControl = recording
	old := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
		Name: "ris-ports-old", Namespace: set.Namespace, Labels: map[string]string{"app": "ris-ports"},
	}}
	statelessutils.WriteRevisionHash(old, "old-rev")
	currentRevision := revision.DeepCopy()
	currentRevision.Name = "old-rev"
	newStatus := &workloadsv1alpha2.RoleInstanceSetStatus{}

	err := r.syncInstanceSet(set, newStatus, currentRevision, revision,
		[]*apps.ControllerRevision{currentRevision, revision}, []*workloadsv1alpha2.RoleInstance{old})

	require.ErrorIs(t, err, portallocator.ErrRoleScopedPortNotFound)
	require.Zero(t, recording.updates)
	require.NotNil(t, progressingCondition(newStatus))
}
