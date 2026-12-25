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

package roleinstance

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/kubernetes/pkg/controller/history"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	revisioncontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/revision"
	synccontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/sync"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
	"sigs.k8s.io/rbgs/pkg/utils/fieldindex"
	historyutil "sigs.k8s.io/rbgs/pkg/utils/history"
	testutils "sigs.k8s.io/rbgs/test/utils"
)

func TestInconsistentBaselines(t *testing.T) {
	tests := []struct {
		name     string
		old      map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline
		new      map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline
		expected bool
	}{
		{
			name:     "both nil",
			old:      nil,
			new:      nil,
			expected: false,
		},
		{
			name: "old nil, new non-nil",
			old:  nil,
			new: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}},
			},
			expected: true,
		},
		{
			name: "old non-nil, new nil",
			old: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}},
			},
			new:      nil,
			expected: true,
		},
		{
			name: "same content",
			old: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}, "sidecar": {RestartCount: 2}},
			},
			new: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}, "sidecar": {RestartCount: 2}},
			},
			expected: false,
		},
		{
			name: "different pod names",
			old: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}},
			},
			new: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-1": {"main": {RestartCount: 0}},
			},
			expected: true,
		},
		{
			name: "different container names",
			old: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}},
			},
			new: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"sidecar": {RestartCount: 0}},
			},
			expected: true,
		},
		{
			name: "different restart counts",
			old: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}},
			},
			new: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 1}},
			},
			expected: true,
		},
		{
			name: "different ImageIDs",
			old: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0, ImageID: "img-v1"}},
			},
			new: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0, ImageID: "img-v2"}},
			},
			expected: true,
		},
		{
			name: "extra pod in new",
			old: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}},
			},
			new: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}},
				"pod-1": {"main": {RestartCount: 0}},
			},
			expected: true,
		},
		{
			name:     "both empty maps",
			old:      map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{},
			new:      map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{},
			expected: false,
		},
		{
			// A PodUID-only change must still write the status: the stale
			// incarnation UID would otherwise stay persisted and defeat the
			// foreign-baseline guard.
			name: "different PodUIDs only",
			old: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 1, ImageID: "img-v1", PodUID: "uid-old"}},
			},
			new: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 1, ImageID: "img-v1", PodUID: "uid-new"}},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := inconsistentBaselines(tt.old, tt.new)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestRestartTrackingChanged(t *testing.T) {
	now := metav1.NewTime(time.Now())
	earlier := metav1.NewTime(now.Add(-1 * time.Minute))
	later := metav1.NewTime(now.Add(1 * time.Minute))

	tests := []struct {
		name                string
		newLastRestartTime  *metav1.Time
		instanceLastRestart *metav1.Time
		liveLastRestart     *metav1.Time
		expectedChanged     bool
	}{
		{
			name:                "new is nil: not changed",
			newLastRestartTime:  nil,
			instanceLastRestart: &now,
			liveLastRestart:     &now,
			expectedChanged:     false,
		},
		{
			name:                "new differs from both informer and live: changed (updateRestartTracking ran)",
			newLastRestartTime:  &later,
			instanceLastRestart: &now,
			liveLastRestart:     &now,
			expectedChanged:     true,
		},
		{
			name:                "new equals informer but differs from live: not changed (syncRestartTrackingFromAPI pass-through)",
			newLastRestartTime:  &now,
			instanceLastRestart: &now,
			liveLastRestart:     &earlier,
			expectedChanged:     false,
		},
		{
			name:                "new equals live but differs from informer: not changed (informer stale, live matches)",
			newLastRestartTime:  &now,
			instanceLastRestart: &earlier,
			liveLastRestart:     &now,
			expectedChanged:     false,
		},
		{
			name:                "new equals both: not changed",
			newLastRestartTime:  &now,
			instanceLastRestart: &now,
			liveLastRestart:     &now,
			expectedChanged:     false,
		},
		{
			name:                "informer nil, live nil, new set: changed (first restart)",
			newLastRestartTime:  &now,
			instanceLastRestart: nil,
			liveLastRestart:     nil,
			expectedChanged:     true,
		},
		{
			name:                "informer nil, new equals live: not changed",
			newLastRestartTime:  &now,
			instanceLastRestart: nil,
			liveLastRestart:     &now,
			expectedChanged:     false,
		},
		{
			name:                "live nil, new differs from informer: changed",
			newLastRestartTime:  &later,
			instanceLastRestart: &now,
			liveLastRestart:     nil,
			expectedChanged:     true,
		},
		{
			name:                "live nil, new equals informer: not changed",
			newLastRestartTime:  &now,
			instanceLastRestart: &now,
			liveLastRestart:     nil,
			expectedChanged:     false,
		},
		{
			name:                "informer nil, live set, new differs from live: changed",
			newLastRestartTime:  &later,
			instanceLastRestart: nil,
			liveLastRestart:     &now,
			expectedChanged:     true,
		},
		{
			name:                "informer nil, live set, new equals live: not changed",
			newLastRestartTime:  &now,
			instanceLastRestart: nil,
			liveLastRestart:     &now,
			expectedChanged:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := restartTrackingChanged(tt.newLastRestartTime, tt.instanceLastRestart, tt.liveLastRestart)
			assert.Equal(t, tt.expectedChanged, result)
		})
	}
}

// TestLastReadyGenerationIsWrittenAndMonotonic pins the two write-path rules the
// readiness latch depends on: a latch-only change must trigger a status write, and a
// stale informer snapshot must never move an already persisted latch backwards.
func TestLastReadyGenerationIsWrittenAndMonotonic(t *testing.T) {
	instance := newReadinessTestInstance()
	instance.Status.LastReadyGeneration = 3
	instance.Generation = 4
	updater := &realStatusUpdater{}

	// A latch advance with nothing else changed still counts as a status change.
	assert.True(t, updater.inconsistentStatus(instance, &workloadsv1alpha2.RoleInstanceStatus{
		ObservedGeneration:  instance.Status.ObservedGeneration,
		LabelSelector:       instance.Status.LabelSelector,
		CurrentRevision:     instance.Status.CurrentRevision,
		UpdateRevision:      instance.Status.UpdateRevision,
		RestartCount:        instance.Status.RestartCount,
		LastRestartTime:     instance.Status.LastRestartTime,
		LastReadyGeneration: 4,
		ComponentStatuses:   instance.Status.ComponentStatuses,
		Conditions:          instance.Status.Conditions,
	}))

	// The write path keeps the live latch when the computed one is older.
	live := instance.DeepCopy()
	live.Status.LastReadyGeneration = 4
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(&workloadsv1alpha2.RoleInstance{}).WithObjects(live).Build()
	updater = &realStatusUpdater{Client: c}
	cached := instance.DeepCopy()
	cached.Status.LastReadyGeneration = 3
	computed := cached.Status.DeepCopy()
	computed.ObservedGeneration = cached.Generation
	computed.LastReadyGeneration = 3
	require.NoError(t, updater.updateStatus(context.Background(), cached, computed, instanceConditionInputs{}))

	current := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(live), current))
	assert.EqualValues(t, 4, current.Status.LastReadyGeneration,
		"a stale snapshot must not roll the latch back")
}

func TestRestartBookkeepingForAlreadyDeletingMembers(t *testing.T) {
	for _, state := range []string{"terminating", "not found"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			instance := newReadinessTestInstance()
			instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
				Type:          workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
				ActivateAfter: workloadsv1alpha2.RestartPolicyActivateAfterCreated,
			}
			instance.Status.ObservedGeneration = instance.Generation
			revisions := revisioncontrol.NewRevisionControl()
			revision, err := revisions.NewRevision(instance, 1, new(int32))
			require.NoError(t, err)
			instance.Status.CurrentRevision = revision.Name
			instance.Status.UpdateRevision = revision.Name
			pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
			objects := []client.Object{instance}
			for i, pod := range pods {
				pod.UID = types.UID(fmt.Sprintf("old-%d", i))
				if state == "terminating" {
					pod.DeletionTimestamp = ptr.To(metav1.Now())
					pod.Finalizers = []string{"test.rbg.io/hold"}
					objects = append(objects, pod)
				} else {
					pod.Status.Phase = v1.PodFailed
				}
			}
			c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance).WithObjects(objects...).Build()
			control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
			t.Cleanup(func() { control.ClearRestarting(instance) })
			r := &reconciler{Client: c, revisionControl: revisions, syncControl: control}
			computed := &workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: instance.Generation}
			result := r.syncInstance(ctx, instance, computed, revision, revision, []*apps.ControllerRevision{revision}, nil, pods)
			require.NoError(t, result.err)
			require.EqualValues(t, 1, computed.RestartCount, "already absent/deleting Pods must not lose the accepted restart")
			require.NotNil(t, computed.LastRestartTime)
			require.True(t, slices.ContainsFunc(computed.Conditions, func(condition workloadsv1alpha2.RoleInstanceCondition) bool {
				return condition.Type == workloadsv1alpha2.RoleInstanceRestarting && condition.Status == v1.ConditionTrue
			}))
			require.NoError(t, (&realStatusUpdater{Client: c}).updateStatus(ctx, instance, computed, instanceConditionInputs{}))
			live := &workloadsv1alpha2.RoleInstance{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
			require.EqualValues(t, 1, live.Status.RestartCount)
			require.NotNil(t, live.Status.LastRestartTime)
			require.True(t, slices.ContainsFunc(live.Status.Conditions, func(condition workloadsv1alpha2.RoleInstanceCondition) bool {
				return condition.Type == workloadsv1alpha2.RoleInstanceRestarting && condition.Status == v1.ConditionTrue
			}))
		})
	}
}

// TestRestartBookkeepingWhenFirstDeleteFails covers the wave-start accounting
// when the first DELETE of a new wave fails: the reconcile must still propagate
// RestartCount/LastRestartTime together with Restarting=True, otherwise backoff
// and the marker-less fallback key on stale tracking values.
func TestRestartBookkeepingWhenFirstDeleteFails(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type:          workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		ActivateAfter: workloadsv1alpha2.RestartPolicyActivateAfterCreated,
	}
	instance.Status.ObservedGeneration = instance.Generation
	revisions := revisioncontrol.NewRevisionControl()
	revision, err := revisions.NewRevision(instance, 1, new(int32))
	require.NoError(t, err)
	instance.Status.CurrentRevision = revision.Name
	instance.Status.UpdateRevision = revision.Name
	pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
	objects := make([]client.Object, 0, 1+len(pods))
	objects = append(objects, instance)
	for i, pod := range pods {
		pod.UID = types.UID(fmt.Sprintf("old-%d", i))
		// Container-restart trigger while the Pods are still Running/Ready.
		pod.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", RestartCount: 1}}
		objects = append(objects, pod)
	}
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(instance).WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				return apierrors.NewConflict(
					schema.GroupResource{Resource: "pods"}, obj.GetName(), fmt.Errorf("transient conflict"))
			},
		}).Build()
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(instance) })
	// The KEP-502 operation-failure path emits an edge-triggered Warning Event;
	// wire a recorder so the failed delete exercises the real code path.
	r := &reconciler{Client: c, revisionControl: revisions, syncControl: control, recorder: record.NewFakeRecorder(20)}
	computed := &workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: instance.Generation}
	result := r.syncInstance(ctx, instance, computed, revision, revision, []*apps.ControllerRevision{revision}, nil, pods)
	require.ErrorContains(t, result.err, "transient conflict")
	require.EqualValues(t, 1, computed.RestartCount,
		"the wave must be counted even when its first DELETE fails")
	require.NotNil(t, computed.LastRestartTime)
	require.True(t, slices.ContainsFunc(computed.Conditions, func(condition workloadsv1alpha2.RoleInstanceCondition) bool {
		return condition.Type == workloadsv1alpha2.RoleInstanceRestarting && condition.Status == v1.ConditionTrue
	}))
	require.NoError(t, (&realStatusUpdater{Client: c}).updateStatus(ctx, instance, computed, instanceConditionInputs{}))
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.EqualValues(t, 1, live.Status.RestartCount,
		"the API must persist the wave's restart accounting")
	require.NotNil(t, live.Status.LastRestartTime)
	require.True(t, slices.ContainsFunc(live.Status.Conditions, func(condition workloadsv1alpha2.RoleInstanceCondition) bool {
		return condition.Type == workloadsv1alpha2.RoleInstanceRestarting && condition.Status == v1.ConditionTrue
	}))
}

func TestSameNameForeignPodConflictIsNotABlocker(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.Components = instance.Spec.Components[:1]
	instance.Status.ObservedGeneration = instance.Generation
	revisions := revisioncontrol.NewRevisionControl()
	revision, err := revisions.NewRevision(instance, 1, new(int32))
	require.NoError(t, err)
	instance.Status.CurrentRevision = revision.Name
	instance.Status.UpdateRevision = revision.Name

	// A same-name Pod left behind by the previous instance UID while garbage
	// collection is still pending: this is the recreate flow racing GC, and it
	// must not flash a blocker condition at RI, RIS, or RBG.
	foreign := newReadinessTestPod(instance, "router")
	foreign.OwnerReferences[0].UID = "previous-instance-uid"
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(instance).WithObjects(instance, foreign).Build()
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(instance) })
	r := &reconciler{Client: c, revisionControl: revisions, syncControl: control, recorder: record.NewFakeRecorder(20)}

	computed := &workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: instance.Generation}
	result := r.syncInstance(ctx, instance, computed, revision, revision, []*apps.ControllerRevision{revision}, nil, nil)
	require.ErrorContains(t, result.err, "awaiting garbage collection")
	var marker *workloadsv1alpha2.RoleInstanceCondition
	for i := range computed.Conditions {
		condition := &computed.Conditions[i]
		if condition.Type == workloadsv1alpha2.RoleInstanceProgressing && condition.Status == v1.ConditionTrue {
			marker = condition
		}
	}
	// The race is not a blocker, but a durable marker is persisted: it
	// deduplicates the identical Warning Events of repeated retries.
	require.NotNil(t, marker)
	require.Equal(t, workloadsv1alpha2.ReasonPodRecreateRace, marker.Reason)
	require.Contains(t, marker.Message, "awaiting garbage collection")
}

func TestGenuinelyForeignPodConflictPublishesBlocker(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.Components = instance.Spec.Components[:1]
	instance.Status.ObservedGeneration = instance.Generation
	revisions := revisioncontrol.NewRevisionControl()
	revision, err := revisions.NewRevision(instance, 1, new(int32))
	require.NoError(t, err)
	instance.Status.CurrentRevision = revision.Name
	instance.Status.UpdateRevision = revision.Name

	// A plain Pod with the target name that is neither being deleted nor owned
	// by a previous incarnation of the instance: a genuine foreign conflict, not
	// the recreate race. It must stay visible as a current blocker.
	foreign := newReadinessTestPod(instance, "router")
	foreign.OwnerReferences = nil
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(instance).WithObjects(instance, foreign).Build()
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(instance) })
	r := &reconciler{Client: c, revisionControl: revisions, syncControl: control, recorder: record.NewFakeRecorder(20)}

	computed := &workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: instance.Generation}
	result := r.syncInstance(ctx, instance, computed, revision, revision, []*apps.ControllerRevision{revision}, nil, nil)
	require.ErrorContains(t, result.err, "is not controlled by RoleInstance")
	var blocker *workloadsv1alpha2.RoleInstanceCondition
	for i := range computed.Conditions {
		condition := &computed.Conditions[i]
		if condition.Type == workloadsv1alpha2.RoleInstanceProgressing && condition.Status == v1.ConditionTrue {
			blocker = condition
		}
	}
	require.NotNil(t, blocker, "a genuinely foreign Pod must stay a published blocker")
	require.Equal(t, workloadsv1alpha2.ReasonPodOperationUnclassified, blocker.Reason)
}

func TestRecreateRaceMarkerDeduplicatesEvents(t *testing.T) {
	race := &synccontrol.RecreatePodConflictError{Pod: "default/ri-a-0", Instance: "default/ri-a", UID: "uid"}
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "ri-a", Namespace: "default", Generation: 2},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{{
				Type: workloadsv1alpha2.RoleInstanceProgressing, Status: v1.ConditionTrue,
				Reason:  workloadsv1alpha2.ReasonPodRecreateRace,
				Message: race.Error(),
			}},
		},
	}
	recorder := record.NewFakeRecorder(1)
	r := &reconciler{recorder: recorder}

	// The persisted race marker carries the error message, so an identical
	// retry emits no second Warning Event.
	r.emitOperationFailureEvent(instance, workloadsv1alpha2.ReasonPodRecreateRace, race)
	select {
	case event := <-recorder.Events:
		t.Fatalf("identical retry must be deduplicated, got event %q", event)
	default:
	}

	// A different failure still emits.
	r.emitOperationFailureEvent(instance, workloadsv1alpha2.ReasonPodOperationUnclassified, stderrors.New("different failure"))
	select {
	case <-recorder.Events:
	default:
		t.Fatal("a different failure must emit an event")
	}
}

func TestMixedForeignConflictAndQuotaFailurePublishesBlocker(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = instance.Generation
	revisions := revisioncontrol.NewRevisionControl()
	revision, err := revisions.NewRevision(instance, 1, new(int32))
	require.NoError(t, err)
	instance.Status.CurrentRevision = revision.Name
	instance.Status.UpdateRevision = revision.Name

	// One component's target name is occupied by a Pod from the previous
	// instance UID, and creating the sibling component's Pod is rejected by
	// quota: the Scale aggregate mixes both. The quota blocker must still be
	// published, matching the classified Warning Event.
	foreign := newReadinessTestPod(instance, "router")
	foreign.OwnerReferences[0].UID = "previous-instance-uid"
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(instance).WithObjects(instance, foreign).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if pod, ok := obj.(*v1.Pod); ok && strings.Contains(pod.Name, "sidecar") {
					return apierrors.NewForbidden(
						v1.Resource("pods"), pod.Name, apierrors.NewBadRequest("pods is forbidden: exceeded quota"))
				}
				return cc.Create(ctx, obj, opts...)
			},
		}).Build()
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(instance) })
	r := &reconciler{Client: c, revisionControl: revisions, syncControl: control, recorder: record.NewFakeRecorder(20)}

	computed := &workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: instance.Generation}
	result := r.syncInstance(ctx, instance, computed, revision, revision, []*apps.ControllerRevision{revision}, nil, nil)
	require.ErrorContains(t, result.err, "exceeded quota")

	var blocker *workloadsv1alpha2.RoleInstanceCondition
	for i := range computed.Conditions {
		condition := &computed.Conditions[i]
		if condition.Type == workloadsv1alpha2.RoleInstanceProgressing && condition.Status == v1.ConditionTrue {
			blocker = condition
		}
	}
	require.NotNil(t, blocker, "a mixed aggregate must publish the classified blocker")
	require.Equal(t, workloadsv1alpha2.ReasonPodCreateQuotaExceeded, blocker.Reason)
}

func TestAuxiliaryOwnerReferencesDoNotBlockMemberRepair(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.RestartPolicy = workloadsv1alpha2.RestartPolicyNone //nolint:staticcheck // legacy policy still supported
	for i := range instance.Spec.Components {
		instance.Spec.Components[i].Template.Spec.Containers = []v1.Container{{Name: "main", Image: "nginx:1.27"}}
	}
	member := newReadinessTestPod(instance, "router")
	member.Labels = map[string]string{constants.ComponentNameLabelKey: "router", constants.ComponentIDLabelKey: "0"}
	activeAux := newReadinessTestPod(instance, "router")
	activeAux.Name = "active-auxiliary"
	activeAux.OwnerReferences[0].Controller = ptr.To(false)
	failedAux := activeAux.DeepCopy()
	failedAux.Name = "failed-auxiliary"
	failedAux.Status.Phase = v1.PodFailed
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
		WithObjects(instance, member, activeAux, failedAux).
		WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(obj client.Object) []string {
			keys := make([]string, 0, len(obj.GetOwnerReferences()))
			for _, ref := range obj.GetOwnerReferences() {
				keys = append(keys, string(ref.UID))
			}
			return keys
		}).Build()
	r := &reconciler{Client: c}
	active, inactive, err := r.getOwnedPods(ctx, instance)
	require.NoError(t, err)
	require.Len(t, active, 1)
	require.Equal(t, member.Name, active[0].Name)
	require.Empty(t, inactive)
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	handled, _, err := control.Scale(ctx, instance, revision, revision, nil, active, inactive)
	require.NoError(t, err)
	require.True(t, handled)
	replacement := &v1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(newReadinessTestPod(instance, "sidecar")), replacement))
	require.True(t, metav1.IsControlledBy(replacement, instance))
	for _, auxiliary := range []*v1.Pod{activeAux, failedAux} {
		live := &v1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(auxiliary), live))
		require.Nil(t, live.DeletionTimestamp)
	}
}

func TestReadinessLatchAcquiredAndCarriedAcrossStatusCalculations(t *testing.T) {
	instance := newReadinessTestInstance()
	pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithObjects(pods[0], pods[1]).Build()
	updater := &realStatusUpdater{Client: c}
	unselected := &workloadsv1alpha2.RoleInstanceStatus{}
	updater.setInstanceConditions(instance, unselected, nil, nil)
	require.Zero(t, unselected.LastReadyGeneration, "no selected target revision means no stability latch")
	ready := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "r1", UpdateRevision: "r1"}
	updater.setInstanceConditions(instance, ready, nil, nil)
	require.Equal(t, instance.Generation, ready.LastReadyGeneration)
	instance.Status = *ready
	require.NoError(t, c.Delete(context.Background(), pods[0]))
	notReady := &workloadsv1alpha2.RoleInstanceStatus{
		CurrentRevision: "r1", UpdateRevision: "r1", LastReadyGeneration: instance.Status.LastReadyGeneration,
	}
	updater.setInstanceConditions(instance, notReady, nil, nil)
	require.Equal(t, instance.Generation, notReady.LastReadyGeneration)
	require.True(t, slices.ContainsFunc(notReady.Conditions, func(condition workloadsv1alpha2.RoleInstanceCondition) bool {
		return condition.Type == workloadsv1alpha2.RoleInstanceReady && condition.Status == v1.ConditionFalse
	}))
	instance.Generation++
	changed := &workloadsv1alpha2.RoleInstanceStatus{
		CurrentRevision: "r1", UpdateRevision: "r1", LastReadyGeneration: notReady.LastReadyGeneration,
	}
	updater.setInstanceConditions(instance, changed, nil, nil)
	require.Less(t, changed.LastReadyGeneration, instance.Generation, "the old latch must not arm the new generation")
	require.NoError(t, c.Create(context.Background(), newReadinessTestPod(instance, "router")))
	updater.setInstanceConditions(instance, changed, nil, nil)
	require.Equal(t, instance.Generation, changed.LastReadyGeneration, "advance only after the new spec is ready")
}

func TestReadinessLatchRequiresReadyTargetRevision(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Generation = 2
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart}
	instance.Status.LastReadyGeneration = 1
	pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
	for i, pod := range pods {
		pod.Labels = map[string]string{
			apps.ControllerRevisionHashLabelKey: "old",
			constants.ComponentNameLabelKey:     instance.Spec.Components[i].Name,
			constants.ComponentIDLabelKey:       "0",
		}
	}
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(instance, &v1.Pod{}).WithObjects(instance, pods[0], pods[1]).Build()
	updater := &realStatusUpdater{Client: c}
	status := &workloadsv1alpha2.RoleInstanceStatus{
		ObservedGeneration: instance.Generation, CurrentRevision: "old", UpdateRevision: "new", LastReadyGeneration: 1,
	}
	updater.calculateStatus(instance, status, nil, pods)
	require.Equal(t, "old", status.CurrentRevision)
	require.EqualValues(t, 1, status.LastReadyGeneration, "old-revision readiness must not arm the new generation")
	instance.Status = *status.DeepCopy()

	// Target-revision labels can converge before application readiness recovers.
	for _, pod := range pods {
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "new"
		require.NoError(t, c.Update(ctx, pod))
		pod.Status.Conditions[0].Status = v1.ConditionFalse
		require.NoError(t, c.Status().Update(ctx, pod))
	}
	updater.calculateStatus(instance, status, nil, pods)
	require.Equal(t, "new", status.CurrentRevision)
	require.EqualValues(t, 1, status.LastReadyGeneration, "revision convergence alone is not readiness")
	instance.Status = *status.DeepCopy()
	require.NoError(t, c.Status().Update(ctx, instance))
	pods[0].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", RestartCount: 1}}
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(instance) })
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new"}}
	handled, _, err := control.Scale(ctx, instance, revision, revision, nil, pods, nil)
	require.NoError(t, err)
	require.False(t, handled, "the target generation has never been Ready, so its restart must not rebuild the group")
	require.Zero(t, instance.Status.RestartCount)

	for _, pod := range pods {
		pod.Status.ContainerStatuses = nil
		pod.Status.Conditions[0].Status = v1.ConditionTrue
		require.NoError(t, c.Status().Update(ctx, pod))
	}
	updater.calculateStatus(instance, status, nil, pods)
	require.Equal(t, instance.Generation, status.LastReadyGeneration, "latch once the target revision actually becomes Ready")
}

func TestRestartingConditionLifecycleWithReadiness(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithObjects(pods[0], pods[1]).Build()
	updater := &realStatusUpdater{Client: c}
	hasRestarting := func(status *workloadsv1alpha2.RoleInstanceStatus, condStatus v1.ConditionStatus) bool {
		return slices.ContainsFunc(status.Conditions, func(condition workloadsv1alpha2.RoleInstanceCondition) bool {
			return condition.Type == workloadsv1alpha2.RoleInstanceRestarting && condition.Status == condStatus
		})
	}

	// A wave that starts while the pod snapshot is still Ready (for example a
	// container-restart trigger) must keep its in-progress condition.
	inProgress := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "r1", UpdateRevision: "r1"}
	updater.setInstanceConditions(instance, inProgress, []workloadsv1alpha2.RoleInstanceCondition{
		{Type: workloadsv1alpha2.RoleInstanceRestarting, Status: v1.ConditionTrue, Reason: "RestartPolicyTriggered"},
	}, pods)
	require.True(t, hasRestarting(inProgress, v1.ConditionTrue),
		"an in-progress wave must survive a Ready pod snapshot")
	instance.Status = *inProgress

	// A completed wave is dropped once the instance is Ready.
	completed := &workloadsv1alpha2.RoleInstanceStatus{
		CurrentRevision: "r1", UpdateRevision: "r1", LastReadyGeneration: instance.Status.LastReadyGeneration,
	}
	updater.setInstanceConditions(instance, completed, []workloadsv1alpha2.RoleInstanceCondition{
		{Type: workloadsv1alpha2.RoleInstanceRestarting, Status: v1.ConditionFalse, Reason: "RestartCompleted"},
	}, pods)
	require.False(t, hasRestarting(completed, v1.ConditionFalse),
		"a completed wave must be dropped when the instance is Ready")

	// A completed wave persists while the instance is not Ready.
	instance.Status = *completed
	instance.Status.Conditions = append(instance.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{
		Type: workloadsv1alpha2.RoleInstanceRestarting, Status: v1.ConditionFalse, Reason: "RestartCompleted",
	})
	require.NoError(t, c.Delete(ctx, pods[0]))
	notReady := &workloadsv1alpha2.RoleInstanceStatus{
		CurrentRevision: "r1", UpdateRevision: "r1", LastReadyGeneration: instance.Status.LastReadyGeneration,
	}
	updater.setInstanceConditions(instance, notReady, nil, pods)
	require.True(t, hasRestarting(notReady, v1.ConditionFalse),
		"a completed wave must persist while the instance is not Ready")
}

// TestUpdateStatusPersistsRestartingCompletion verifies that a condition-only
// wave completion (Restarting True → False/RestartCompleted, with no other
// status change) still triggers an API status write.
func TestUpdateStatusPersistsRestartingCompletion(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.Conditions = append(instance.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{
		Type:   workloadsv1alpha2.RoleInstanceRestarting,
		Status: v1.ConditionTrue,
		Reason: "RestartPolicyTriggered",
	})
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(instance).WithObjects(instance).Build()
	updater := &realStatusUpdater{Client: c}

	completed := instance.Status.DeepCopy()
	completed.Conditions[len(completed.Conditions)-1] = workloadsv1alpha2.RoleInstanceCondition{
		Type:   workloadsv1alpha2.RoleInstanceRestarting,
		Status: v1.ConditionFalse,
		Reason: "RestartCompleted",
	}
	require.NoError(t, updater.updateStatus(ctx, instance, completed, instanceConditionInputs{}))

	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.True(t, slices.ContainsFunc(live.Status.Conditions, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
		return cond.Type == workloadsv1alpha2.RoleInstanceRestarting &&
			cond.Status == v1.ConditionFalse &&
			cond.Reason == "RestartCompleted"
	}), "a condition-only wave completion must be persisted")
}

func TestHealthyRestartBudgetSyncReusesObservationButStatusReadsFresh(t *testing.T) {
	for _, tc := range []struct {
		name         string
		count, limit int32
	}{
		{name: "below limit", count: 1, limit: 2},
		{name: "at limit", count: 2, limit: 2},
		{name: "zero limit", count: 0, limit: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			instance := newReadinessTestInstance()
			instance.Spec.ReadinessGates = nil
			instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
				Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
				ActivateAfter:    workloadsv1alpha2.RestartPolicyActivateAfterCreated,
				MaxGroupRestarts: ptr.To(tc.limit),
			}
			for i := range instance.Spec.Components {
				instance.Spec.Components[i].Template.Spec.Containers = []v1.Container{{Name: "main", Image: "nginx:1.27"}}
			}
			revisions := revisioncontrol.NewRevisionControl()
			revision, err := revisions.NewRevision(instance, 1, ptr.To[int32](0))
			require.NoError(t, err)
			instance.Status.ObservedGeneration = instance.Generation
			instance.Status.CurrentRevision, instance.Status.UpdateRevision = revision.Name, revision.Name
			instance.Status.LastReadyGeneration = instance.Generation
			instance.Status.GroupRestartCount = tc.count
			pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
			for i, pod := range pods {
				pod.UID = types.UID(fmt.Sprintf("healthy-%d", i))
				pod.Labels = map[string]string{
					constants.RoleInstanceNameLabelKey:  instance.Name,
					constants.ComponentNameLabelKey:     instance.Spec.Components[i].Name,
					constants.ComponentIDLabelKey:       "0",
					apps.ControllerRevisionHashLabelKey: revision.Name,
				}
				pod.Spec.Containers = instance.Spec.Components[i].Template.Spec.Containers
				// Refresh initializes this condition through a cached Pod GET,
				// proving real Update ran without an image/template revision change.
				pod.Spec.ReadinessGates = []v1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
				pod.Status.Conditions = append(pod.Status.Conditions,
					v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue},
					v1.PodCondition{Type: constants.InstancePodReadyConditionType, Status: v1.ConditionTrue, Message: "[]"})
			}
			base := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
				WithStatusSubresource(instance, &v1.Pod{}).WithObjects(instance, pods[0], pods[1]).Build()
			var riGets, podGets, podLists, cachedPodGets, patches, statusWrites atomic.Int32
			reader := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					switch obj.(type) {
					case *workloadsv1alpha2.RoleInstance:
						riGets.Add(1)
					case *v1.Pod:
						podGets.Add(1)
					}
					return cli.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, cli client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*v1.PodList); ok {
						podLists.Add(1)
					}
					return cli.List(ctx, list, opts...)
				},
			})
			cached := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1.Pod); ok {
						cachedPodGets.Add(1)
					}
					return cli.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, cli client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches.Add(1)
					return cli.Patch(ctx, obj, patch, opts...)
				},
				SubResourcePatch: func(ctx context.Context, cli client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches.Add(1)
					return cli.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, cli client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if _, ok := obj.(*workloadsv1alpha2.RoleInstance); ok && sub == "status" {
						statusWrites.Add(1)
					}
					return cli.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			control := synccontrol.New(cached, reader, record.NewFakeRecorder(20), nil)
			control.ClearRestarting(instance)
			t.Cleanup(func() { control.ClearRestarting(instance) })
			r := &reconciler{Client: cached, revisionControl: revisions, syncControl: control}
			updater := newStatusUpdater(cached, reader)
			for pass := int32(0); pass < 2; pass++ {
				computed := instance.Status.DeepCopy()
				// Even a converged second pass must exercise the real status writer.
				computed.LabelSelector = fmt.Sprintf("status-pass=%d", pass)
				cachedReadsBefore := cachedPodGets.Load()
				result := r.syncInstance(ctx, instance, computed, revision, revision, []*apps.ControllerRevision{revision}, pods, nil)
				require.NoError(t, result.err)
				require.Zero(t, result.requeue)
				require.Equal(t, cachedReadsBefore+int32(len(pods)), cachedPodGets.Load(), "real Update.Refresh must run before status calculation")
				require.Equal(t, 2*pass+1, riGets.Load(), "Scale, restart tracking and Update share exactly one fresh RI read per sync pass")
				require.Zero(t, podGets.Load())
				require.Zero(t, podLists.Load(), "healthy members require no uncached budget LIST, even at the limit")
				require.Zero(t, patches.Load(), "healthy sync must not patch budget or templates")
				require.NoError(t, updater.UpdateInstanceStatus(ctx, instance, computed, pods))
				require.Equal(t, 2*(pass+1), riGets.Load(), "the final status writer must perform its own fresh RI GET")
				require.Equal(t, pass+1, statusWrites.Load(), "LabelSelector forces a real status write, not a no-op")
				require.Zero(t, podGets.Load())
				require.Zero(t, podLists.Load())
				require.Zero(t, patches.Load())
				live := &workloadsv1alpha2.RoleInstance{}
				require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(instance), live))
				require.Equal(t, computed.LabelSelector, live.Status.LabelSelector)
				require.Equal(t, revision.Name, live.Status.CurrentRevision)
				require.Equal(t, revision.Name, live.Status.UpdateRevision)
				require.True(t, slices.ContainsFunc(live.Status.Conditions, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
					return cond.Type == workloadsv1alpha2.RoleInstanceReady && cond.Status == v1.ConditionTrue
				}))
				require.Equal(t, tc.count, live.Status.GroupRestartCount)
				require.False(t, live.Status.RestartBudgetExhausted)
				instance = live
			}
		})
	}
}

func TestBudgetDrainStaleInformerStatusKeepsLiveGuard(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		ActivateAfter:    workloadsv1alpha2.RestartPolicyActivateAfterCreated,
		MaxGroupRestarts: ptr.To[int32](2),
	}
	instance.Status.ObservedGeneration = instance.Generation
	revisionControl := revisioncontrol.NewRevisionControl()
	revision, err := revisionControl.NewRevision(instance, 1, ptr.To[int32](0))
	require.NoError(t, err)
	instance.Status.CurrentRevision = revision.Name
	instance.Status.UpdateRevision = revision.Name
	pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
	for i, pod := range pods {
		pod.UID = types.UID(fmt.Sprintf("old-pod-%d", i))
		pod.Labels = map[string]string{
			constants.RoleInstanceNameLabelKey: instance.Name,
			constants.ComponentNameLabelKey:    instance.Spec.Components[i].Name,
			constants.ComponentIDLabelKey:      "0",
		}
		pod.Finalizers = []string{"test.rbg.io/hold-drain"}
	}
	pods[0].Status.Phase = v1.PodFailed
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(instance, &v1.Pod{}).WithObjects(instance, pods[0], pods[1]).Build()
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	control.ClearRestarting(instance)
	t.Cleanup(func() { control.ClearRestarting(instance) })
	stale := instance.DeepCopy()
	accepted := instance.DeepCopy()
	handled, _, err := control.Scale(ctx, accepted, revision, revision, nil, pods[1:], pods[:1])
	require.NoError(t, err)
	require.True(t, handled)

	// Run the next status computation with the old informer snapshot while
	// retained original Pods keep the accepted restart wave in progress.
	r := &reconciler{revisionControl: revisionControl, syncControl: control}
	computed := stale.Status.DeepCopy()
	result := r.syncInstance(ctx, stale, computed, revision, revision, nil, pods[1:], pods[:1])
	require.NoError(t, result.err)
	updater := &realStatusUpdater{Client: c, apiReader: c}
	observed := updater.calculateStatus(stale, computed, computed.Conditions, pods[1:])
	require.NoError(t, updater.updateStatus(ctx, stale, computed, observed))
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.EqualValues(t, 1, live.Status.GroupRestartCount)
	require.True(t, slices.ContainsFunc(live.Status.Conditions, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
		return cond.Type == workloadsv1alpha2.RoleInstanceRestarting && cond.Status == v1.ConditionTrue
	}), "a stale status computation must not erase the active budget wave")
}

func TestRestartBudgetUsesSelectedLegacyRevision(t *testing.T) {
	for _, state := range []string{"spent", "exhausted", "template change", "size only"} {
		for _, statusRevision := range []string{"", "stale-revision"} {
			t.Run(fmt.Sprintf("%s/status=%q", state, statusRevision), func(t *testing.T) {
				ctx := context.Background()
				instance := newReadinessTestInstance()
				instance.Spec.ReadinessGates = nil
				instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
					Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
					ActivateAfter:    workloadsv1alpha2.RestartPolicyActivateAfterCreated,
					MaxGroupRestarts: ptr.To[int32](1),
					BaseDelaySeconds: ptr.To[int32](0), MaxDelaySeconds: ptr.To[int32](0),
				}
				for i := range instance.Spec.Components {
					instance.Spec.Components[i].Template.Spec.Containers = []v1.Container{{Name: "main", Image: "nginx:1.27"}}
				}
				revisions := revisioncontrol.NewRevisionControl()
				proposed, err := revisions.NewRevision(instance, 1, ptr.To[int32](0))
				require.NoError(t, err)
				legacyBytes, err := testutils.WithLegacyCreationTimestamp(proposed.Data.Raw)
				require.NoError(t, err)
				require.NotEqual(t, proposed.Data.Raw, legacyBytes, "the fixture must exercise serializer drift")
				legacy, err := history.NewControllerRevision(instance, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleInstance"),
					proposed.Labels, runtime.RawExtension{Raw: legacyBytes}, proposed.Revision, ptr.To[int32](0))
				require.NoError(t, err)
				legacy.Namespace, legacy.ResourceVersion = instance.Namespace, "200"
				require.NotEqual(t, proposed.Name, legacy.Name)
				instance.Status.CurrentRevision, instance.Status.UpdateRevision = legacy.Name, legacy.Name
				instance.Status.ObservedGeneration = instance.Generation
				wantExhausted := state != "spent"
				if wantExhausted {
					// Let Scale persist exhaustion and its identity, rather than fabricating a budget key.
					instance.Status.GroupRestartCount = 1
				}
				pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
				for i, pod := range pods {
					pod.UID = types.UID(fmt.Sprintf("original-%d", i))
					pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
					pod.Finalizers = []string{"test.rbg.io/hold-original"}
					pod.Labels = map[string]string{
						constants.RoleInstanceNameLabelKey:  instance.Name,
						constants.ComponentNameLabelKey:     instance.Spec.Components[i].Name,
						constants.ComponentIDLabelKey:       "0",
						apps.ControllerRevisionHashLabelKey: legacy.Name,
					}
				}
				pods[0].Status.Phase = v1.PodFailed
				scheme := readinessTestScheme(t)
				require.NoError(t, apps.AddToScheme(scheme))
				c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(instance, &v1.Pod{}).
					WithObjects(instance, legacy, pods[0], pods[1]).Build()
				control := synccontrol.New(c, c, record.NewFakeRecorder(30), nil)
				control.ClearRestarting(instance)
				t.Cleanup(func() { control.ClearRestarting(instance) })
				newReconciler := func() *reconciler {
					return &reconciler{Client: c, revisionControl: revisions, syncControl: control,
						controllerHistory: historyutil.NewHistory(c), revisionEqualityCache: lru.New(32)}
				}
				r := newReconciler()
				current, selected, _, err := r.getActiveRevisions(instance, []*apps.ControllerRevision{legacy})
				require.NoError(t, err)
				require.Equal(t, legacy.Name, selected.Name, "semantic equality must retain the stored legacy name")
				handled, _, err := control.Scale(ctx, instance, current, selected, []*apps.ControllerRevision{legacy}, pods[1:], pods[:1])
				require.NoError(t, err)
				require.True(t, handled)
				getLive := func() *workloadsv1alpha2.RoleInstance {
					live := &workloadsv1alpha2.RoleInstance{}
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
					return live
				}
				before := getLive()
				require.EqualValues(t, 1, before.Status.GroupRestartCount)
				require.Equal(t, wantExhausted, before.Status.RestartBudgetExhausted)
				legacyObject := instance.DeepCopy()
				require.NoError(t, json.Unmarshal(legacy.Data.Raw, &legacyObject))
				legacyComponents := make([]map[string]interface{}, len(instance.Spec.Components))
				for i, component := range legacyObject.Spec.Components {
					raw, err := json.Marshal(component)
					require.NoError(t, err)
					require.NoError(t, json.Unmarshal(raw, &legacyComponents[i]))
					metadata := legacyComponents[i]["template"].(map[string]interface{})["metadata"].(map[string]interface{})
					metadata["creationTimestamp"] = nil
				}
				legacyHashInput, err := json.Marshal(legacyComponents)
				require.NoError(t, err)
				legacyBudgetHash := fmt.Sprintf("%x", sha256.Sum256(legacyHashInput))
				// Model the previous binary (up to v0.9.0-alpha.5) persisting a bare
				// component-JSON hash before the API serializer started omitting
				// creationTimestamp:null. The new identity must re-stamp it in place.
				migratedRevision := before.Status.GroupRestartRevision
				require.Contains(t, migratedRevision, "/")
				before.Status.GroupRestartRevision = legacyBudgetHash
				// Revision selection precedes status convergence on the next reconcile.
				before.Status.UpdateRevision = statusRevision
				require.NoError(t, c.Status().Update(ctx, before))
				retained := make([]*v1.Pod, len(pods))
				for i, original := range pods {
					retained[i] = &v1.Pod{}
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(original), retained[i]))
					require.Equal(t, original.UID, retained[i].UID)
					require.NotNil(t, retained[i].DeletionTimestamp)
					if wantExhausted {
						require.Contains(t, retained[i].Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
					}
				}

				// A process restart loses both the wave marker and the semantic-equality cache.
				control.ClearRestarting(instance)
				control = synccontrol.New(c, c, record.NewFakeRecorder(30), nil)
				r = newReconciler()
				current, selected, _, err = r.getActiveRevisions(before, []*apps.ControllerRevision{legacy})
				require.NoError(t, err)
				require.Equal(t, legacy.Name, selected.Name)
				require.NotEqual(t, proposed.Data.Raw, selected.Data.Raw)
				syncPass := func(live *workloadsv1alpha2.RoleInstance, members []*v1.Pod) {
					status := &workloadsv1alpha2.RoleInstanceStatus{
						ObservedGeneration: live.Generation, CurrentRevision: current.Name, UpdateRevision: selected.Name,
						RestartCount: live.Status.RestartCount, LastRestartTime: live.Status.LastRestartTime,
						LastReadyGeneration: live.Status.LastReadyGeneration,
					}
					result := r.syncInstance(ctx, live, status, current, selected, []*apps.ControllerRevision{legacy, selected}, nil, members)
					require.NoError(t, result.err)
					require.NoError(t, newStatusUpdater(c, c).UpdateInstanceStatus(ctx, live, status, nil))
				}
				syncPass(before, retained)
				live := getLive()
				require.Equal(t, migratedRevision, live.Status.GroupRestartRevision, "a legacy budget revision is re-stamped in place")
				require.Equal(t, before.Status.GroupRestartCount, live.Status.GroupRestartCount)
				require.Equal(t, before.Status.RestartBudgetExhausted, live.Status.RestartBudgetExhausted)
				require.Equal(t, before.Status.RestartCount, live.Status.RestartCount)
				require.Equal(t, before.Status.LastRestartTime, live.Status.LastRestartTime)
				for _, original := range retained {
					pod := &v1.Pod{}
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(original), pod))
					require.Equal(t, original.UID, pod.UID)
					require.Equal(t, original.Finalizers, pod.Finalizers, "serializer drift must not release retained originals")
				}
				if state == "spent" || state == "exhausted" {
					return
				}

				live.Generation++
				if state == "template change" {
					live.Spec.Components[0].Template.Spec.Containers[0].Image = "nginx:1.28"
				} else {
					live.Spec.Components[0].Size = ptr.To[int32](2)
				}
				require.NoError(t, c.Update(ctx, live))
				live.Status.UpdateRevision = statusRevision
				require.NoError(t, c.Status().Update(ctx, live))
				changedProposal, err := revisions.NewRevision(live, legacy.Revision+1, ptr.To[int32](0))
				require.NoError(t, err)
				current, selected, _, err = r.getActiveRevisions(live, []*apps.ControllerRevision{legacy})
				require.NoError(t, err)
				if state == "template change" {
					require.NotEqual(t, legacy.Name, selected.Name)
					require.Equal(t, changedProposal.Name, selected.Name)
					stored := &apps.ControllerRevision{}
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(selected), stored))
					require.Equal(t, changedProposal.Data.Raw, stored.Data.Raw)
				} else {
					require.Equal(t, proposed.Data.Raw, changedProposal.Data.Raw, "sizes are excluded from RI revisions")
					require.Equal(t, legacy.Name, selected.Name, "size-only recovery must not require a new RI revision")
				}
				syncPass(live, retained)
				live = getLive()
				require.True(t, live.Status.RestartBudgetExhausted, "a changed target cannot reset until retained originals disappear")
				require.Equal(t, migratedRevision, live.Status.GroupRestartRevision)
				require.EqualValues(t, 1, live.Status.GroupRestartCount)
				for _, original := range retained {
					pod := &v1.Pod{}
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(original), pod))
					require.Equal(t, original.UID, pod.UID)
					require.NotContains(t, pod.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
					require.Equal(t, []string{"test.rbg.io/hold-original"}, pod.Finalizers)
					pod.Finalizers = nil
					require.NoError(t, c.Update(ctx, pod))
					require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), &v1.Pod{})))
				}
				syncPass(live, nil)
				live = getLive()
				require.False(t, live.Status.RestartBudgetExhausted)
				require.Zero(t, live.Status.GroupRestartCount)
				require.NotEqual(t, migratedRevision, live.Status.GroupRestartRevision)
				require.Zero(t, live.Status.RestartCount)
				require.Nil(t, live.Status.LastRestartTime)
				require.NotContains(t, live.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
				syncPass(live, nil)
				list := &v1.PodList{}
				require.NoError(t, c.List(ctx, list, client.InNamespace(instance.Namespace),
					client.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name}))
				wantPods := 2
				if state == "size only" {
					wantPods = 3
				}
				require.Len(t, list.Items, wantPods, "recovery must resume normal creation for the selected topology")
				for _, pod := range list.Items {
					require.True(t, metav1.IsControlledBy(&pod, instance))
					require.True(t, instanceutil.EqualToRevisionHash("", &pod, selected.Name))
				}
				require.Zero(t, getLive().Status.GroupRestartCount, "ordinary replacement creation must not spend the reset budget")
			})
		}
	}
}

func TestBudgetRestartCommitResponseLostKeepsGuard(t *testing.T) {
	for _, reject := range []bool{false, true} {
		for _, retryStatus := range []bool{false, true} {
			t.Run(fmt.Sprintf("reject=%t/statusRetry=%t", reject, retryStatus), func(t *testing.T) {
				ctx := context.Background()
				instance := newReadinessTestInstance()
				instance.Spec.ReadinessGates = nil
				instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
					Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
					ActivateAfter:    workloadsv1alpha2.RestartPolicyActivateAfterCreated,
					MaxGroupRestarts: ptr.To[int32](1), BaseDelaySeconds: ptr.To[int32](0), MaxDelaySeconds: ptr.To[int32](0),
				}
				instance.Status.ObservedGeneration = instance.Generation
				revisions := revisioncontrol.NewRevisionControl()
				revision, err := revisions.NewRevision(instance, 1, ptr.To[int32](0))
				require.NoError(t, err)
				instance.Status.CurrentRevision, instance.Status.UpdateRevision = revision.Name, revision.Name
				pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
				for i, pod := range pods {
					pod.UID = types.UID(fmt.Sprintf("original-%d", i))
					pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
					pod.Finalizers = []string{"test.rbg.io/hold-original"}
					pod.Labels = map[string]string{
						constants.RoleInstanceNameLabelKey: instance.Name,
						constants.ComponentNameLabelKey:    instance.Spec.Components[i].Name,
						constants.ComponentIDLabelKey:      "0",
					}
				}
				pods[0].Status.Phase = v1.PodFailed
				base := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance, &v1.Pod{}).
					WithObjects(instance, pods[0], pods[1]).Build()
				patches, deletes, statusWrites := 0, 0, 0
				cli := interceptor.NewClient(base, interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, inner client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						patches++
						if reject {
							return apierrors.NewConflict(schema.GroupResource{Resource: "roleinstances"}, obj.GetName(), fmt.Errorf("injected rejection"))
						}
						// Storage commits, but the caller never receives the successful response.
						require.NoError(t, inner.SubResource(sub).Patch(ctx, obj.DeepCopyObject().(client.Object), patch, opts...))
						return fmt.Errorf("injected lost commit response")
					},
					SubResourceUpdate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						statusWrites++
						if retryStatus && statusWrites == 1 {
							return apierrors.NewConflict(schema.GroupResource{Resource: "roleinstances"}, obj.GetName(), fmt.Errorf("injected status conflict"))
						}
						return inner.SubResource(sub).Update(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deletes++
						return inner.Delete(ctx, obj, opts...)
					},
				})
				control := synccontrol.New(cli, base, record.NewFakeRecorder(20), nil)
				control.ClearRestarting(instance)
				t.Cleanup(func() { control.ClearRestarting(instance) })
				r := &reconciler{revisionControl: revisions, syncControl: control, recorder: record.NewFakeRecorder(20)}
				computed := instance.Status.DeepCopy()
				result := r.syncInstance(ctx, instance, computed, revision, revision, nil, pods[1:], pods[:1])
				require.Error(t, result.err)
				require.Equal(t, 1, patches)
				require.Zero(t, deletes)
				getLive := func() *workloadsv1alpha2.RoleInstance {
					live := &workloadsv1alpha2.RoleInstance{}
					require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(instance), live))
					return live
				}
				committed := getLive()
				require.NoError(t, newStatusUpdater(cli, base).UpdateInstanceStatus(ctx, instance, computed, pods[1:]))
				live := getLive()
				require.Equal(t, committed.Status.GroupRestartCount, live.Status.GroupRestartCount)
				require.Equal(t, committed.Status.RestartCount, live.Status.RestartCount)
				require.Equal(t, committed.Status.LastRestartTime, live.Status.LastRestartTime)
				hasGuard := slices.ContainsFunc(live.Status.Conditions, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
					return cond.Type == workloadsv1alpha2.RoleInstanceRestarting && cond.Status == v1.ConditionTrue
				})
				if reject {
					require.Zero(t, live.Status.GroupRestartCount)
					require.False(t, hasGuard, "a rejected transaction must not acquire a guard")
					return
				}
				require.EqualValues(t, 1, live.Status.GroupRestartCount)
				require.True(t, hasGuard, "error-path status writing must preserve the committed restart intent")
				// With no in-memory marker, the next serialized reconcile resumes the
				// committed wave instead of exhausting the already-consumed budget.
				retryControl := synccontrol.New(base, base, record.NewFakeRecorder(20), nil)
				handled, _, err := retryControl.Scale(ctx, live, revision, revision, nil, pods[1:], pods[:1])
				require.NoError(t, err)
				require.True(t, handled)
				require.False(t, getLive().Status.RestartBudgetExhausted)
				require.EqualValues(t, 1, getLive().Status.GroupRestartCount)
				for _, original := range pods {
					pod := &v1.Pod{}
					require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(original), pod))
					require.Equal(t, original.UID, pod.UID)
					require.NotNil(t, pod.DeletionTimestamp)
				}
			})
		}
	}
}

func TestBudgetRestartConditionUsesPersistedTransaction(t *testing.T) {
	for _, tc := range []struct {
		name         string
		live, cached v1.ConditionStatus
		ready        bool
		want         v1.ConditionStatus
	}{
		{name: "accepted replaces cached completion", live: v1.ConditionTrue, cached: v1.ConditionFalse, want: v1.ConditionTrue},
		{name: "completion cannot be resurrected", live: v1.ConditionFalse, cached: v1.ConditionTrue, want: v1.ConditionFalse},
		{name: "recovery removed guard", cached: v1.ConditionTrue},
		{name: "ready drops completed guard", live: v1.ConditionFalse, cached: v1.ConditionFalse, ready: true},
		{name: "stale ready cannot erase accepted guard", live: v1.ConditionTrue, ready: true, want: v1.ConditionTrue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			instance := newReadinessTestInstance()
			instance.Status.GroupRestartRevision = "budget-revision"
			instance.Status.Conditions = nil
			if tc.live != "" {
				instance.Status.Conditions = append(instance.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{
					Type: workloadsv1alpha2.RoleInstanceRestarting, Status: tc.live,
				})
			}
			cli := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance).WithObjects(instance).Build()
			computed := &workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: instance.Generation}
			if tc.cached != "" {
				computed.Conditions = append(computed.Conditions, workloadsv1alpha2.RoleInstanceCondition{
					Type: workloadsv1alpha2.RoleInstanceRestarting, Status: tc.cached,
				})
			}
			if tc.ready {
				computed.Conditions = append(computed.Conditions, workloadsv1alpha2.RoleInstanceCondition{
					Type: workloadsv1alpha2.RoleInstanceReady, Status: v1.ConditionTrue,
				})
			}
			before := computed.DeepCopy()
			require.NoError(t, (&realStatusUpdater{Client: cli, apiReader: cli}).updateStatus(ctx, instance, computed, instanceConditionInputs{}))
			require.Equal(t, before, computed, "merging persisted conditions must not mutate computed status")
			live := &workloadsv1alpha2.RoleInstance{}
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(instance), live))
			var guards []workloadsv1alpha2.RoleInstanceCondition
			for _, cond := range live.Status.Conditions {
				if cond.Type == workloadsv1alpha2.RoleInstanceRestarting {
					guards = append(guards, cond)
				}
			}
			if tc.want == "" {
				require.Empty(t, guards)
			} else {
				require.Len(t, guards, 1)
				require.Equal(t, tc.want, guards[0].Status)
			}
		})
	}
}

func TestStatusWithInformerPredatingBudget(t *testing.T) {
	for _, lag := range []string{"caller-only", "reader-then-refresh", "reader-stays-stale", "generation"} {
		t.Run(lag, func(t *testing.T) {
			ctx := context.Background()
			stale := newReadinessTestInstance()
			live := stale.DeepCopy()
			live.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
				Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](1),
			}
			if lag == "generation" {
				live.Generation++
			}
			live.Status.GroupRestartCount = 1
			live.Status.GroupRestartRevision = "budget-revision"
			live.Status.RestartBudgetExhausted = true
			synccontrol.EnforceRestartBudgetConditions(live)
			liveBudgetCount := "Recovery is waiting for 2 old owned Pod object(s) to disappear"
			for i := range live.Status.Conditions {
				if live.Status.Conditions[i].Type == workloadsv1alpha2.RoleInstanceDegraded {
					live.Status.Conditions[i].Message = liveBudgetCount
				}
			}
			base := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(live).WithObjects(live).Build()
			// Match a real informer snapshot's old resourceVersion so stale writes
			// conflict instead of receiving the fake client's unconditional update.
			fresh := &workloadsv1alpha2.RoleInstance{}
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(live), fresh))
			stale.ResourceVersion = fresh.ResourceVersion
			fresh.Status.LabelSelector = "newer-status"
			require.NoError(t, base.Status().Update(ctx, fresh))
			reads := 0
			cache := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					if lag == "reader-stays-stale" || (lag == "reader-then-refresh" && reads == 1) {
						stale.DeepCopyInto(obj.(*workloadsv1alpha2.RoleInstance))
						return nil
					}
					return cli.Get(ctx, key, obj, opts...)
				},
			})
			computed := stale.Status.DeepCopy()
			computed.ObservedGeneration = stale.Generation
			computed.Conditions = []workloadsv1alpha2.RoleInstanceCondition{{Type: workloadsv1alpha2.RoleInstanceReady, Status: v1.ConditionTrue}}
			err := newStatusUpdater(cache, base).(*realStatusUpdater).updateStatus(ctx, stale, computed, instanceConditionInputs{})
			if lag == "reader-stays-stale" {
				require.True(t, apierrors.IsConflict(err), "old cache revisions must never overwrite new live state")
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(live), fresh))
			require.EqualValues(t, 1, fresh.Status.GroupRestartCount)
			require.Equal(t, "budget-revision", fresh.Status.GroupRestartRevision)
			require.True(t, fresh.Status.RestartBudgetExhausted)
			var degraded []workloadsv1alpha2.RoleInstanceCondition
			for _, cond := range fresh.Status.Conditions {
				if cond.Type == workloadsv1alpha2.RoleInstanceDegraded {
					degraded = append(degraded, cond)
				}
			}
			require.Len(t, degraded, 1, "the generic writer must not duplicate the budget-owned Degraded condition")
			require.Equal(t, v1.ConditionTrue, degraded[0].Status)
			require.Equal(t, synccontrol.GroupRestartBudgetExceeded, degraded[0].Reason)
			require.Equal(t, liveBudgetCount, degraded[0].Message, "the generic writer must preserve authoritative recovery progress")
			require.True(t, slices.ContainsFunc(fresh.Status.Conditions, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
				return cond.Type == workloadsv1alpha2.RoleInstanceReady && cond.Status == v1.ConditionFalse
			}))
		})
	}
}

func TestBudgetTransitionInReconcile(t *testing.T) {
	for _, denyDelete := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleteForbidden=%t", denyDelete), func(t *testing.T) {
			ctx := context.Background()
			instance := newReadinessTestInstance()
			instance.Status.ObservedGeneration = instance.Generation
			instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
				Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, ActivateAfter: workloadsv1alpha2.RestartPolicyActivateAfterCreated,
				MaxGroupRestarts: ptr.To[int32](0),
			}
			pod := newReadinessTestPod(instance, "router")
			pod.UID = "original-member"
			pod.Labels = map[string]string{
				constants.RoleInstanceNameLabelKey: instance.Name, constants.ComponentNameLabelKey: "router", constants.ComponentIDLabelKey: "0",
			}
			pod.Status.Phase = v1.PodFailed
			scheme := readinessTestScheme(t)
			require.NoError(t, apps.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(instance, pod).WithObjects(instance, pod).
				WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(obj client.Object) []string {
					return []string{string(metav1.GetControllerOf(obj).UID)}
				}).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*v1.Pod); ok && denyDelete {
						return apierrors.NewForbidden(v1.Resource("pods"), obj.GetName(), stderrors.New(`User "controller" cannot delete resource "pods"`))
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			events := record.NewFakeRecorder(24)
			control := synccontrol.New(c, c, events, nil)
			t.Cleanup(func() { control.ClearRestarting(instance) })
			r := &reconciler{
				Client: c, scheme: scheme, recorder: events, syncControl: control, revisionControl: revisioncontrol.NewRevisionControl(),
				controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, c), revisionEqualityCache: lru.New(32),
			}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(instance)}
			step := func() map[workloadsv1alpha2.RoleInstanceConditionType]workloadsv1alpha2.RoleInstanceCondition {
				t.Helper()
				_, err := r.Reconcile(ctx, req)
				if denyDelete {
					require.ErrorContains(t, err, "cannot delete")
				} else {
					require.NoError(t, err)
				}
				require.NoError(t, c.Get(ctx, req.NamespacedName, instance))
				conditions := map[workloadsv1alpha2.RoleInstanceConditionType]workloadsv1alpha2.RoleInstanceCondition{}
				for _, cond := range instance.Status.Conditions {
					conditions[cond.Type] = cond
				}
				return conditions
			}
			checkExhaustion := func() {
				t.Helper()
				conditions := step()
				require.True(t, instance.Status.RestartBudgetExhausted)
				require.Equal(t, v1.ConditionFalse, conditions[workloadsv1alpha2.RoleInstanceReady].Status)
				require.Equal(t, synccontrol.GroupRestartBudgetExceeded, conditions[workloadsv1alpha2.RoleInstanceDegraded].Reason)
				require.Equal(t, synccontrol.GroupRestartBudgetExceeded, conditions[workloadsv1alpha2.RoleInstanceProgressing].Reason)
			}
			checkExhaustion()
			checkExhaustion()
			instance.Annotations = map[string]string{constants.RoleInstanceRecoverAnnotationKey: "true"}
			require.NoError(t, c.Update(ctx, instance))
			if denyDelete {
				checkExhaustion()
				return
			}
			// Recovery releases the old member first. On the first write that
			// clears exhaustion, Progressing and Ready must also use the new budget.
			conditions := step()
			for remaining := 3; instance.Status.RestartBudgetExhausted && remaining > 0; remaining-- {
				conditions = step()
			}
			require.False(t, instance.Status.RestartBudgetExhausted)
			require.NotContains(t, conditions, workloadsv1alpha2.RoleInstanceDegraded)
			require.Contains(t, conditions, workloadsv1alpha2.RoleInstanceProgressing)
			require.NotEqual(t, synccontrol.GroupRestartBudgetExceeded, conditions[workloadsv1alpha2.RoleInstanceProgressing].Reason)
			require.NotEqual(t, synccontrol.GroupRestartBudgetExceeded, conditions[workloadsv1alpha2.RoleInstanceReady].Reason)
		})
	}
}

func TestStaleStatusPreservesLiveRestartBudget(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](2),
	}
	stale := instance.DeepCopy()
	instance.Status.GroupRestartCount = 2
	instance.Status.GroupRestartRevision = "template-hash"
	instance.Status.RestartBudgetExhausted = true
	instance.Status.Conditions = append(instance.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{Type: workloadsv1alpha2.RoleInstanceCustomReady, Status: v1.ConditionFalse, Reason: "LiveExternal"})
	synccontrol.EnforceRestartBudgetConditions(instance)
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance).WithObjects(instance).Build()
	persistedLive := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), persistedLive))
	liveTransitions := map[workloadsv1alpha2.RoleInstanceConditionType]metav1.Time{}
	for _, condition := range persistedLive.Status.Conditions {
		if condition.Reason == synccontrol.GroupRestartBudgetExceeded {
			liveTransitions[condition.Type] = condition.LastTransitionTime
		}
	}
	updater := &realStatusUpdater{Client: c, apiReader: c}
	status := &workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: instance.Generation, Conditions: []workloadsv1alpha2.RoleInstanceCondition{
		{Type: workloadsv1alpha2.RoleInstanceReady, Status: v1.ConditionTrue},
		{Type: workloadsv1alpha2.RoleInstanceCustomReady, Status: v1.ConditionTrue, Reason: "StaleExternal"},
		{Type: workloadsv1alpha2.RoleInstanceProgressing, Status: v1.ConditionFalse, Reason: workloadsv1alpha2.ReasonInstanceConverged},
	}}
	require.NoError(t, updater.updateStatus(ctx, stale, status, instanceConditionInputs{}))
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.EqualValues(t, 2, live.Status.GroupRestartCount)
	require.Equal(t, "template-hash", live.Status.GroupRestartRevision)
	require.True(t, live.Status.RestartBudgetExhausted)
	conditions := map[workloadsv1alpha2.RoleInstanceConditionType]workloadsv1alpha2.RoleInstanceCondition{}
	for _, condition := range live.Status.Conditions {
		require.NotContains(t, conditions, condition.Type)
		conditions[condition.Type] = condition
	}
	require.Equal(t, v1.ConditionFalse, conditions[workloadsv1alpha2.RoleInstanceReady].Status)
	require.Equal(t, synccontrol.GroupRestartBudgetExceeded, conditions[workloadsv1alpha2.RoleInstanceProgressing].Reason)
	require.Equal(t, synccontrol.GroupRestartBudgetExceeded, conditions[workloadsv1alpha2.RoleInstanceDegraded].Reason)
	for _, condition := range conditions {
		if condition.Reason == synccontrol.GroupRestartBudgetExceeded {
			require.EqualValues(t, instance.Generation, condition.ObservedGeneration)
			require.Equal(t, liveTransitions[condition.Type], condition.LastTransitionTime)
		}
	}
	// CustomReady is projected into computed status by main's status model, so
	// it follows that ownership rule; only budget state is merged from live here.
	require.Equal(t, "StaleExternal", conditions[workloadsv1alpha2.RoleInstanceCustomReady].Reason)
	// Nor can a stale exhausted snapshot resurrect state after explicit recovery.
	stale = live.DeepCopy()
	stale.Status.Conditions = append(stale.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{
		Type: workloadsv1alpha2.RoleInstanceInPlaceUpdateReady, Status: v1.ConditionTrue,
	})
	live.Status.RestartBudgetExhausted = false
	live.Status.GroupRestartCount = 0
	live.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{{
		Type: workloadsv1alpha2.RoleInstanceInPlaceUpdateReady, Status: v1.ConditionFalse,
	}}
	require.NoError(t, c.Status().Update(ctx, live))
	staleStatus := stale.Status.DeepCopy()
	require.NoError(t, updater.updateStatus(ctx, stale, staleStatus, instanceConditionInputs{}))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.False(t, live.Status.RestartBudgetExhausted)
	require.Zero(t, live.Status.GroupRestartCount)
	require.Contains(t, live.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{
		Type: workloadsv1alpha2.RoleInstanceInPlaceUpdateReady, Status: v1.ConditionFalse,
	})
	require.False(t, slices.ContainsFunc(live.Status.Conditions, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
		return cond.Type == workloadsv1alpha2.RoleInstanceProgressing &&
			cond.Status == v1.ConditionTrue &&
			cond.Reason == synccontrol.GroupRestartBudgetExceeded
	}), "a live reset must clear the budget-owned Progressing blocker")
	require.False(t, slices.ContainsFunc(live.Status.Conditions, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
		return cond.Type == workloadsv1alpha2.RoleInstanceReady &&
			cond.Reason == synccontrol.GroupRestartBudgetExceeded
	}), "a live reset must clear the budget-owned Ready fact")
	for _, cond := range live.Status.Conditions {
		require.NotEqual(t, workloadsv1alpha2.RoleInstanceDegraded, cond.Type)
		require.NotEqual(t, synccontrol.GroupRestartBudgetExceeded, cond.Reason)
	}
}

func TestBudgetRefreshPreservesNewReadyGeneration(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Generation = 4
	instance.Spec.ReadyPolicy = workloadsv1alpha2.RoleInstanceReadyPolicyTypeNone
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](1),
	}
	instance.Status.LastReadyGeneration = 3
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance).WithObjects(instance).Build()
	updater := &realStatusUpdater{Client: c, apiReader: c}
	computed := &workloadsv1alpha2.RoleInstanceStatus{
		ObservedGeneration: instance.Generation, CurrentRevision: "target", UpdateRevision: "target",
	}
	observed := updater.setInstanceConditions(instance, computed, nil, nil)
	require.Equal(t, instance.Generation, computed.LastReadyGeneration)

	key := client.ObjectKeyFromObject(instance)
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, key, live))
	live.Status.GroupRestartCount = 1
	live.Status.GroupRestartRevision = "target"
	live.Status.RestartBudgetExhausted = true
	synccontrol.EnforceRestartBudgetConditions(live)
	require.NoError(t, c.Status().Update(ctx, live))

	require.NoError(t, updater.updateStatus(ctx, instance, computed, observed))
	require.NoError(t, c.Get(ctx, key, live))
	require.True(t, live.Status.RestartBudgetExhausted)
	require.True(t, slices.ContainsFunc(live.Status.Conditions, func(c workloadsv1alpha2.RoleInstanceCondition) bool {
		return c.Type == workloadsv1alpha2.RoleInstanceReady && c.Status == v1.ConditionFalse && c.Reason == synccontrol.GroupRestartBudgetExceeded
	}))
	require.Equal(t, instance.Generation, live.Status.LastReadyGeneration, "refreshing current readiness must not erase the Ready observation")
}

type budgetStatusWriteCounter struct {
	client.Client
	writes int
}
type budgetCountingStatusWriter struct {
	client.SubResourceWriter
	owner *budgetStatusWriteCounter
}

func (c *budgetStatusWriteCounter) Status() client.SubResourceWriter {
	return &budgetCountingStatusWriter{SubResourceWriter: c.Client.Status(), owner: c}
}
func (c *budgetCountingStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	c.owner.writes++
	return c.SubResourceWriter.Update(ctx, obj, opts...)
}

func TestExhaustedRestartBudgetStatusConverges(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.ReadyPolicy = workloadsv1alpha2.RoleInstanceReadyPolicyTypeNone
	instance.Status.RestartBudgetExhausted = true
	instance.Status.GroupRestartRevision = "template"
	synccontrol.EnforceRestartBudgetConditions(instance)
	cli := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance).WithObjects(instance).Build()
	counter := &budgetStatusWriteCounter{Client: cli}
	updater := newStatusUpdater(counter, cli)
	update := func() {
		live := &workloadsv1alpha2.RoleInstance{}
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(instance), live))
		status := &workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: live.Generation}
		require.NoError(t, updater.UpdateInstanceStatus(ctx, live, status, nil))
	}
	update()
	require.Positive(t, counter.writes, "initial component-status projection should be written")
	writes := counter.writes
	update()
	require.Equal(t, writes, counter.writes, "unchanged exhausted conditions must not rewrite status every reconcile")
}

func TestStaleBudgetStatusDoesNotRollBackObservedGeneration(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](2),
	}
	stale := instance.DeepCopy()
	instance.Status.ObservedGeneration = 5
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance).WithObjects(instance).Build()
	updater := &realStatusUpdater{Client: c, apiReader: c}
	require.NoError(t, updater.updateStatus(ctx, stale, &workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: 1}, instanceConditionInputs{}))
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.EqualValues(t, 5, live.Status.ObservedGeneration)
	// Different RI UID at the same name must never receive the old object's status.
	stale.UID = "old-uid"
	require.NoError(t, updater.updateStatus(ctx, stale, &workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: 9, LastRestartTime: &metav1.Time{}}, instanceConditionInputs{}))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.EqualValues(t, 5, live.Status.ObservedGeneration)
}

func TestInconsistentConditionDetectsObservedGenerationChange(t *testing.T) {
	oldConds := []workloadsv1alpha2.RoleInstanceCondition{{
		Type:               workloadsv1alpha2.RoleInstanceProgressing,
		Status:             v1.ConditionFalse,
		Reason:             workloadsv1alpha2.ReasonInstanceConverged,
		ObservedGeneration: 1,
	}}
	sameConds := append([]workloadsv1alpha2.RoleInstanceCondition(nil), oldConds...)
	require.False(t, inconsistentCondition(oldConds, sameConds))
	newConds := append([]workloadsv1alpha2.RoleInstanceCondition(nil), oldConds...)
	newConds[0].ObservedGeneration = 2
	require.True(t, inconsistentCondition(oldConds, newConds))
}

// Budget recovery and a regular budgeted wave (resumeBudgetRestartWave ->
// completeRestartingCondition) both record a completed Restarting condition from
// a live read before the new group exists. A status write computed from an
// informer snapshot that still shows the drained group as Ready must not drop
// it, or the missing-member trigger would take the empty slots for lost and
// start another counted wave instead of recreating the group.
// IsCompletedRestartCondition matches Type/Status/Reason only, so both
// completion sources take the same updateStatus/replaceConditionFrom path; the
// cases only pin that neither message changes that.
func TestCompletedWaveGuardSurvivesStaleReadySnapshot(t *testing.T) {
	for name, message := range map[string]string{
		"budget recovery":    "Group restart budget recovered; waiting for the recreated group to become Ready",
		"regular completion": "Restart policy recreation completed; new failures re-arm after backoff",
	} {
		t.Run(name, func(t *testing.T) {
			testCompletedWaveSurvivesStaleReadySnapshot(t, message)
		})
	}
}

type completedWaveFixture struct {
	instance  *workloadsv1alpha2.RoleInstance
	c         client.Client
	updater   StatusUpdater
	recovered metav1.Time
	readyPods func(created time.Time) []*v1.Pod
	guard     func() bool
}

func newCompletedWaveFixture(t *testing.T, message string) completedWaveFixture {
	t.Helper()
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.ReadinessGates = nil
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		ActivateAfter:    workloadsv1alpha2.RestartPolicyActivateAfterCreated,
		MaxGroupRestarts: ptr.To[int32](1),
	}
	revision, err := revisioncontrol.NewRevisionControl().NewRevision(instance, 1, ptr.To[int32](0))
	require.NoError(t, err)
	instance.Status.ObservedGeneration = instance.Generation
	instance.Status.LastReadyGeneration = instance.Generation
	instance.Status.CurrentRevision, instance.Status.UpdateRevision = revision.Name, revision.Name
	instance.Status.GroupRestartRevision = "recovered-revision"
	recovered := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	instance.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{{
		Type: workloadsv1alpha2.RoleInstanceRestarting, Status: v1.ConditionFalse, LastTransitionTime: recovered,
		Reason: "RestartCompleted", Message: message,
	}}
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance).WithObjects(instance).Build()
	updater := newStatusUpdater(c, c)
	readyPods := func(created time.Time) []*v1.Pod {
		pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
		for i, pod := range pods {
			pod.CreationTimestamp = metav1.NewTime(created)
			pod.Labels = map[string]string{
				constants.RoleInstanceNameLabelKey:  instance.Name,
				constants.ComponentNameLabelKey:     instance.Spec.Components[i].Name,
				constants.ComponentIDLabelKey:       "0",
				apps.ControllerRevisionHashLabelKey: revision.Name,
			}
		}
		return pods
	}
	guard := func() bool {
		live := &workloadsv1alpha2.RoleInstance{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
		return slices.ContainsFunc(live.Status.Conditions, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
			return cond.Type == workloadsv1alpha2.RoleInstanceRestarting && cond.Reason == "RestartCompleted"
		})
	}

	return completedWaveFixture{instance: instance, c: c, updater: updater, recovered: recovered, readyPods: readyPods, guard: guard}
}

func testCompletedWaveSurvivesStaleReadySnapshot(t *testing.T, message string) {
	t.Helper()
	ctx := context.Background()
	f := newCompletedWaveFixture(t, message)
	instance, c, updater, recovered, readyPods, guard := f.instance, f.c, f.updater, f.recovered, f.readyPods, f.guard

	// The informer still lists the drained group, Ready and created before recovery.
	drained := readyPods(recovered.Add(-time.Hour))
	for _, pod := range drained {
		require.NoError(t, c.Create(ctx, pod))
	}
	stale := instance.DeepCopy()
	computed := stale.Status.DeepCopy()
	require.NoError(t, updater.UpdateInstanceStatus(ctx, stale, computed, drained))
	require.True(t, guard(), "a Ready snapshot of the drained group must not clear the completed wave")

	// Once the recreated group is Ready, the guard is dropped as usual.
	recreated := readyPods(recovered.Add(time.Second))
	for i, pod := range recreated {
		require.NoError(t, c.Delete(ctx, drained[i]))
		require.NoError(t, c.Create(ctx, pod))
	}
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	computed = live.Status.DeepCopy()
	require.NoError(t, updater.UpdateInstanceStatus(ctx, live, computed, recreated))
	require.False(t, guard(), "the recreated group becoming Ready completes recovery")
}

// CreationTimestamp and LastTransitionTime are second-granular and the guard
// compares them strictly, so a group created in the completion's second already
// counts as the recreated group and drops the completed condition. Treating
// equal as pre-completion would pin the condition for a same-second
// replacement group.
func TestCompletedWaveGuardSameSecondCountsAsRecreated(t *testing.T) {
	ctx := context.Background()
	f := newCompletedWaveFixture(t, "Restart policy recreation completed; new failures re-arm after backoff")
	pods := f.readyPods(f.recovered.Time)
	for _, pod := range pods {
		require.NoError(t, f.c.Create(ctx, pod))
	}
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, f.c.Get(ctx, client.ObjectKeyFromObject(f.instance), live))
	require.NoError(t, f.updater.UpdateInstanceStatus(ctx, live, live.Status.DeepCopy(), pods))
	require.False(t, f.guard(), "a group created in the completion's second is post-completion")
}

// Like the wave drain checks, the guard only attributes the Ready snapshot to
// desired members: a scale-in surplus Pod that predates the completion must not
// keep the completed condition once the recreated group is Ready.
func TestCompletedWaveGuardIgnoresNonDesiredPods(t *testing.T) {
	ctx := context.Background()
	f := newCompletedWaveFixture(t, "Restart policy recreation completed; new failures re-arm after backoff")
	pods := f.readyPods(f.recovered.Add(time.Second))
	surplus := pods[0].DeepCopy()
	surplus.Name = instanceutil.FormatComponentPodName(f.instance.Name, "router", 1, f.instance.GetRoleTemplateType())
	surplus.Labels[constants.ComponentIDLabelKey] = "1"
	surplus.CreationTimestamp = metav1.NewTime(f.recovered.Add(-time.Hour))
	pods = append(pods, surplus)
	for _, pod := range pods {
		require.NoError(t, f.c.Create(ctx, pod))
	}
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, f.c.Get(ctx, client.ObjectKeyFromObject(f.instance), live))
	require.NoError(t, f.updater.UpdateInstanceStatus(ctx, live, live.Status.DeepCopy(), pods))
	require.False(t, f.guard(), "an old scale-in surplus Pod must not pin the completed wave")
}

// TestUnbudgetedWaveHandoffKeepsCompletedGuard walks the budget handoff of a
// wave that started while the instance was unbudgeted: a spec edit enables
// maxGroupRestarts between the wave's Pod deletions and the status PUT, so the
// restart-effects merge persists the wave guard without a GroupRestartRevision.
// The completed wave must then hold off missing-member detection through the
// first budget activation, or the freshly enabled zero budget is exhausted
// before the replacement group can start.
func TestUnbudgetedWaveHandoffKeepsCompletedGuard(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type:          workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		ActivateAfter: workloadsv1alpha2.RestartPolicyActivateAfterCreated,
	}
	ri.Status.ObservedGeneration = ri.Generation
	ri.Status.LastReadyGeneration = ri.Generation
	revisions := revisioncontrol.NewRevisionControl()
	rev, err := revisions.NewRevision(ri, 1, ptr.To[int32](0))
	require.NoError(t, err)
	ri.Status.CurrentRevision, ri.Status.UpdateRevision = rev.Name, rev.Name
	a, b := newReadinessTestPod(ri, "router"), newReadinessTestPod(ri, "sidecar")
	for i, pod := range []*v1.Pod{a, b} {
		pod.UID = types.UID(pod.Name)
		pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
		pod.Labels = map[string]string{
			constants.RoleInstanceNameLabelKey: ri.Name,
			constants.ComponentNameLabelKey:    ri.Spec.Components[i].Name,
			constants.ComponentIDLabelKey:      "0",
		}
		instanceutil.WriteRevisionHash(pod, rev.Name)
	}
	// The crash that starts the wave.
	a.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", RestartCount: 1}}

	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(ri).WithObjects(ri, a, b).Build()
	key := client.ObjectKeyFromObject(ri)
	// The budget is enabled between the wave's Pod deletions and the status PUT.
	writes := 0
	writer := interceptor.NewClient(c, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			writes++
			if writes == 1 {
				live := &workloadsv1alpha2.RoleInstance{}
				require.NoError(t, inner.Get(ctx, key, live))
				live.Spec.RestartPolicyConfig.MaxGroupRestarts = ptr.To[int32](0)
				live.Generation++
				require.NoError(t, inner.Update(ctx, live))
			}
			return inner.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	// A lagging informer keeps serving the drained group while the live budget
	// reads already see no Pods.
	behind := true
	cached := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if pod, ok := obj.(*v1.Pod); ok && behind {
				for _, stale := range []*v1.Pod{a, b} {
					if key == client.ObjectKeyFromObject(stale) {
						stale.DeepCopyInto(pod)
						return nil
					}
				}
			}
			return inner.Get(ctx, key, obj, opts...)
		},
	})
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(ri) })
	r := &reconciler{Client: c, revisionControl: revisions, syncControl: control, recorder: record.NewFakeRecorder(20)}
	reconcilePods := func(pods []*v1.Pod) *workloadsv1alpha2.RoleInstanceStatus {
		next := &workloadsv1alpha2.RoleInstanceStatus{
			ObservedGeneration:  ri.Generation,
			CurrentRevision:     rev.Name,
			UpdateRevision:      rev.Name,
			CollisionCount:      new(int32),
			RestartCount:        ri.Status.RestartCount,
			LastRestartTime:     ri.Status.LastRestartTime,
			LastReadyGeneration: ri.Status.LastReadyGeneration,
		}
		res := r.syncInstance(ctx, ri, next, rev, rev, []*apps.ControllerRevision{rev}, pods, nil)
		require.NoError(t, res.err)
		return next
	}
	completedGuard := func() *workloadsv1alpha2.RoleInstanceCondition {
		require.NoError(t, c.Get(ctx, key, ri))
		for i := range ri.Status.Conditions {
			if synccontrol.IsCompletedRestartCondition(ri.Status.Conditions[i]) {
				return &ri.Status.Conditions[i]
			}
		}
		return nil
	}

	// The unbudgeted wave deletes both members. The retried status write hands
	// its committed effects to the budget-enabled live object.
	next := reconcilePods([]*v1.Pod{a, b})
	require.EqualValues(t, 1, next.RestartCount)
	require.True(t, hasConditionTrue(next.Conditions, workloadsv1alpha2.RoleInstanceRestarting))
	for _, pod := range []*v1.Pod{a, b} {
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), &v1.Pod{})))
	}
	require.NoError(t, newStatusUpdater(writer, c).UpdateInstanceStatus(ctx, ri, next, []*v1.Pod{a, b}))
	require.Equal(t, 2, writes, "one conflict, one merge commit, no repeated write")
	require.NoError(t, c.Get(ctx, key, ri))
	require.True(t, hasConditionTrue(ri.Status.Conditions, workloadsv1alpha2.RoleInstanceRestarting))
	require.Empty(t, ri.Status.GroupRestartRevision, "the handoff guard carries no revision")
	require.EqualValues(t, 1, ri.Status.RestartCount)

	// The budget's live drain sees no Pods and completes the wave while the
	// informer still lists the drained group as Ready. That stale Ready snapshot
	// latches the new generation but must keep the completed guard.
	require.NoError(t, newStatusUpdater(cached, c).UpdateInstanceStatus(ctx, ri, reconcilePods([]*v1.Pod{a, b}), []*v1.Pod{a, b}))
	guard := completedGuard()
	require.NotNil(t, guard, "a stale Ready snapshot must not drop the completed handoff guard")
	require.Equal(t, ri.Generation, ri.Status.LastReadyGeneration)
	require.EqualValues(t, 1, ri.Status.RestartCount)

	// Once the cache empties, the completed guard holds off the missing-member
	// fault: maxGroupRestarts=0 is not exhausted before replacements can start.
	behind = false
	require.NoError(t, newStatusUpdater(cached, c).UpdateInstanceStatus(ctx, ri, reconcilePods(nil), nil))
	require.NotNil(t, completedGuard(), "the guard must survive until the replacement group is Ready")
	require.Empty(t, ri.Status.GroupRestartRevision, "the handoff guard carries no revision")
	require.False(t, ri.Status.RestartBudgetExhausted)
	require.Zero(t, ri.Status.GroupRestartCount, "zero budget usage")
	require.EqualValues(t, 1, ri.Status.RestartCount)

	// The replacement group becomes Ready after the completion and the guard
	// is removed, leaving one recorded restart and no exhaustion.
	replacements := []*v1.Pod{{}, {}}
	for i, name := range []string{a.Name, b.Name} {
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: ri.Namespace, Name: name}, replacements[i]))
		replacements[i].CreationTimestamp = metav1.NewTime(guard.LastTransitionTime.Add(time.Second))
		require.NoError(t, c.Update(ctx, replacements[i]))
		replacements[i].Status.Phase = v1.PodRunning
		replacements[i].Status.Conditions = []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}
		require.NoError(t, c.Status().Update(ctx, replacements[i]))
	}
	final := reconcilePods(replacements)
	require.NoError(t, newStatusUpdater(c, c).UpdateInstanceStatus(ctx, ri, final, replacements))
	require.Nil(t, completedGuard(), "the recreated group becoming Ready removes the completed guard")
	require.EqualValues(t, 1, ri.Status.RestartCount)
	require.False(t, ri.Status.RestartBudgetExhausted)
}

// TestPreReadyRestartBaselinePreventsDelayedRecreation verifies the full
// activateAfter=Ready lifecycle when a container crashes before the instance
// first becomes Ready, recovers to Ready, and later crashes again after Ready:
//  1. Becoming Ready snapshots the pre-Ready RestartCount into baselines so the
//     next reconcile does NOT immediately recreate the newly-Ready instance.
//  2. A subsequent crash (RestartCount > baseline) still triggers full instance
//     recreation and clears the stale baselines for the replacement generation.
func TestPreReadyRestartBaselinePreventsDelayedRecreation(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Generation = 1
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart}
	instance.Status.ObservedGeneration = 1
	instance.Status.LastReadyGeneration = 0

	revisions := revisioncontrol.NewRevisionControl()
	revision, err := revisions.NewRevision(instance, 1, ptr.To(int32(0)))
	require.NoError(t, err)
	instance.Status.CurrentRevision = revision.Name
	instance.Status.UpdateRevision = revision.Name

	routerPod := newReadinessTestPod(instance, "router")
	routerPod.Labels = map[string]string{
		constants.ComponentNameLabelKey:     "router",
		apps.ControllerRevisionHashLabelKey: revision.Name,
	}
	routerPod.Status.ContainerStatuses = []v1.ContainerStatus{{
		Name:         "main",
		ImageID:      "sha256:v1",
		RestartCount: 1, // restarted once before first Ready, then recovered
	}}
	sidecarPod := newReadinessTestPod(instance, "sidecar")
	sidecarPod.Labels = map[string]string{
		constants.ComponentNameLabelKey:     "sidecar",
		apps.ControllerRevisionHashLabelKey: revision.Name,
	}
	sidecarPod.Status.ContainerStatuses = []v1.ContainerStatus{{
		Name:         "main",
		ImageID:      "sha256:v1",
		RestartCount: 0,
	}}
	pods := []*v1.Pod{routerPod, sidecarPod}

	c := fake.NewClientBuilder().
		WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(instance, routerPod, sidecarPod).
		WithObjects(instance, routerPod, sidecarPod).
		Build()
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(instance) })
	r := &reconciler{
		Client:          c,
		revisionControl: revisions,
		syncControl:     control,
		statusUpdater:   newStatusUpdater(c),
	}

	// Reconcile 1: instance transitions from unarmed (NotReady) -> Ready.
	// Scale() must skip recreation; status update must latch LastReadyGeneration
	// and snapshot router's pre-Ready RestartCount=1 atomically.
	status1 := &workloadsv1alpha2.RoleInstanceStatus{
		ObservedGeneration:              instance.Generation,
		CurrentRevision:                 revision.Name,
		UpdateRevision:                  revision.Name,
		InPlaceUpdateContainerBaselines: deepCopyBaselines(instance.Status.InPlaceUpdateContainerBaselines),
		LastReadyGeneration:             instance.Status.LastReadyGeneration,
	}
	res1 := r.syncInstance(ctx, instance, status1, revision, revision, []*apps.ControllerRevision{revision}, pods, nil)
	require.NoError(t, res1.err)
	require.NoError(t, r.statusUpdater.UpdateInstanceStatus(ctx, instance, status1, pods))

	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.EqualValues(t, 1, live.Status.LastReadyGeneration)
	require.True(t, hasConditionTrue(live.Status.Conditions, workloadsv1alpha2.RoleInstanceReady))
	expectedBaselines := map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		routerPod.Name: {
			"main": {RestartCount: 1, ImageID: "sha256:v1"},
		},
	}
	require.Equal(t, expectedBaselines, live.Status.RestartContainerBaselines, "only containers with pre-Ready restarts should be recorded")
	require.Equal(t, expectedBaselines, live.Status.InPlaceUpdateContainerBaselines, "legacy baseline mirror must be dual-written for rollback compatibility")

	// Reconcile 2: instance is now Ready and armed. Historical RestartCount=1
	// must NOT trigger a delayed whole-instance recreation.
	status2 := live.Status.DeepCopy()
	res2 := r.syncInstance(ctx, live, status2, revision, revision, []*apps.ControllerRevision{revision}, pods, nil)
	require.NoError(t, res2.err)
	require.Zero(t, status2.RestartCount, "pre-Ready restart must not cause delayed recreation after Ready")
	require.False(t, hasConditionTrue(status2.Conditions, workloadsv1alpha2.RoleInstanceRestarting))
	// Both pods must still exist.
	var podList v1.PodList
	require.NoError(t, c.List(ctx, &podList, client.InNamespace(instance.Namespace)))
	require.Len(t, podList.Items, 2)

	// Reconcile 3: a NEW crash happens after Ready (RestartCount 1 -> 2).
	// The Pod informer sees it before the instance informer sees the first Ready.
	routerPod.Status.ContainerStatuses[0].RestartCount = 2
	require.NoError(t, c.Status().Update(ctx, routerPod))
	staleStatus := instance.Status.DeepCopy()
	staleResult := r.syncInstance(ctx, instance, staleStatus, revision, revision, []*apps.ControllerRevision{revision}, pods, nil)
	require.NoError(t, staleResult.err)
	require.NoError(t, r.statusUpdater.UpdateInstanceStatus(ctx, instance, staleStatus, pods))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.EqualValues(t, 1, live.Status.RestartContainerBaselines[routerPod.Name]["main"].RestartCount,
		"a stale first-Ready observation must not absorb a post-Ready crash")
	require.EqualValues(t, 1, live.Status.InPlaceUpdateContainerBaselines[routerPod.Name]["main"].RestartCount,
		"legacy baseline mirror must stay aligned with authoritative baselines")

	// Reconcile 4: once the instance informer catches up, the new crash must
	// trigger full instance recreation and clear stale baselines.
	status3 := live.Status.DeepCopy()
	res3 := r.syncInstance(ctx, live, status3, revision, revision, []*apps.ControllerRevision{revision}, pods, nil)
	require.NoError(t, res3.err)
	require.EqualValues(t, 1, status3.RestartCount, "new post-Ready crash must trigger whole-instance recreation")
	require.True(t, hasConditionTrue(status3.Conditions, workloadsv1alpha2.RoleInstanceRestarting))
	require.Nil(t, status3.RestartContainerBaselines, "starting a restart wave must clear stale baselines")
	require.Nil(t, status3.InPlaceUpdateContainerBaselines, "starting a restart wave must clear legacy baseline mirror")
	require.NoError(t, c.List(ctx, &podList, client.InNamespace(instance.Namespace)))
	require.Empty(t, podList.Items, "all member pods should be deleted on post-Ready crash")
}

func TestReadyRestartBaselinesModeAndCleanStartup(t *testing.T) {
	t.Run("clean startup with zero restarts leaves baselines nil", func(t *testing.T) {
		instance := newReadinessTestInstance()
		instance.Generation = 1
		instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart}
		instance.Status.LastReadyGeneration = 0
		pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
		for i, name := range []string{"router", "sidecar"} {
			pods[i].Labels = map[string]string{
				constants.ComponentNameLabelKey:     name,
				apps.ControllerRevisionHashLabelKey: "r1",
			}
			pods[i].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "sha256:v1", RestartCount: 0}}
		}
		c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithObjects(pods[0], pods[1]).Build()
		updater := &realStatusUpdater{Client: c}
		status := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "r1", UpdateRevision: "r1"}
		updater.calculateStatus(instance, status, nil, pods)
		require.EqualValues(t, 1, status.LastReadyGeneration)
		require.Nil(t, status.InPlaceUpdateContainerBaselines)
	})

	t.Run("activateAfter=Created does not snapshot Ready-time baselines", func(t *testing.T) {
		instance := newReadinessTestInstance()
		instance.Generation = 1
		instance.Status.LastReadyGeneration = 0
		instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
			Type:          workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
			ActivateAfter: workloadsv1alpha2.RestartPolicyActivateAfterCreated,
		}
		pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
		for i, name := range []string{"router", "sidecar"} {
			pods[i].Labels = map[string]string{
				constants.ComponentNameLabelKey:     name,
				apps.ControllerRevisionHashLabelKey: "r1",
			}
			pods[i].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "sha256:v1", RestartCount: 1}}
		}
		c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithObjects(pods[0], pods[1]).Build()
		updater := &realStatusUpdater{Client: c}
		status := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "r1", UpdateRevision: "r1"}
		updater.calculateStatus(instance, status, nil, pods)
		require.EqualValues(t, 1, status.LastReadyGeneration)
		require.Nil(t, status.InPlaceUpdateContainerBaselines)
	})
}

func TestCalculateStatusPrunesStaleBaselinesOnPodRecreation(t *testing.T) {
	instance := newReadinessTestInstance()
	instance.Generation = 1
	instance.Status.LastReadyGeneration = 1
	pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
	for i, name := range []string{"router", "sidecar"} {
		pods[i].Labels = map[string]string{
			constants.ComponentNameLabelKey:     name,
			apps.ControllerRevisionHashLabelKey: "r1",
		}
	}
	// Simulate a recreated router pod whose RestartCount reset to 0 while
	// sidecar kept its existing RestartCount=2.
	pods[0].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "sha256:v1", RestartCount: 0}}
	pods[1].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "sha256:v1", RestartCount: 2}}

	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithObjects(pods[0], pods[1]).Build()
	updater := &realStatusUpdater{Client: c}
	status := &workloadsv1alpha2.RoleInstanceStatus{
		CurrentRevision:     "r1",
		UpdateRevision:      "r1",
		LastReadyGeneration: 1,
		InPlaceUpdateContainerBaselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			pods[0].Name: {"main": {RestartCount: 1, ImageID: "sha256:v1"}},
			pods[1].Name: {
				"main":    {RestartCount: 2, ImageID: "sha256:v1"},
				"removed": {RestartCount: 1, ImageID: "sha256:old"},
			},
		},
	}
	updater.calculateStatus(instance, status, nil, pods)
	expectedPruned := map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		pods[1].Name: {"main": {RestartCount: 2, ImageID: "sha256:v1"}},
	}
	require.Equal(t, expectedPruned, status.RestartContainerBaselines, "stale baselines for recreated pods or missing containers must be pruned while valid sibling baseline is retained")
	require.Equal(t, expectedPruned, status.InPlaceUpdateContainerBaselines, "legacy baseline mirror must be pruned in sync")
}

func TestRestartCleanupPreservesLiveReadiness(t *testing.T) {
	ctx := context.Background()
	for _, gate := range []workloadsv1alpha2.RoleInstanceConditionType{workloadsv1alpha2.RoleInstanceInPlaceUpdateReady, workloadsv1alpha2.RoleInstanceCustomReady} {
		t.Run(string(gate), func(t *testing.T) {
			ri := newReadinessTestInstance()
			ri.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{"old": {"main": {ImageID: "v1"}}})
			ri.Status.Conditions = append(ri.Status.Conditions,
				workloadsv1alpha2.RoleInstanceCondition{Type: workloadsv1alpha2.RoleInstanceReady, Status: v1.ConditionTrue},
				workloadsv1alpha2.RoleInstanceCondition{Type: workloadsv1alpha2.RoleInstanceCustomReady, Status: v1.ConditionFalse, Message: "previous"},
			)
			live := ri.DeepCopy()
			for i := range live.Status.Conditions {
				cond := &live.Status.Conditions[i]
				if cond.Type == gate {
					cond.Status = v1.ConditionFalse
					cond.Message = "new blocker"
				}
				if cond.Type == workloadsv1alpha2.RoleInstanceReady && gate == workloadsv1alpha2.RoleInstanceInPlaceUpdateReady {
					cond.Status = v1.ConditionFalse
				}
			}
			c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(ri).WithObjects(live).Build()
			next := ri.Status.DeepCopy()
			next.SetRestartContainerBaselines(nil)
			next.LastReadyGeneration = ri.Generation
			updater := &realStatusUpdater{Client: c, apiReader: c}
			require.NoError(t, updater.updateStatus(ctx, ri, next, instanceConditionInputs{}))
			got := &workloadsv1alpha2.RoleInstance{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), got))
			require.Empty(t, got.Status.RestartContainerBaselines)
			require.Empty(t, got.Status.InPlaceUpdateContainerBaselines)
			require.Equal(t, live.Status.Conditions, got.Status.Conditions)
			require.Zero(t, got.Status.LastReadyGeneration)
		})
	}
}

func TestLegacyBaselineMixedUpdate(t *testing.T) {
	ri := newReadinessTestInstance()
	ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart}
	ri.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		"deleted": {"main": {ImageID: "v1"}},
	})
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(ri).WithObjects(ri).Build()
	// One fallback deletion and one successful in-place update share a status PUT.
	next := ri.Status.DeepCopy()
	next.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		"sibling": {"main": {PodUID: "s", ImageID: "v1"}},
	})
	writeAcrossSpecChange(t, c, ri, next, false)
}

func TestLegacyBaselineBudgetEnabledDuringCleanup(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart}
	ri.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		"deleted": {"main": {ImageID: "v1"}},
	})
	live := ri.DeepCopy()
	live.Generation++
	live.Spec.RestartPolicyConfig.MaxGroupRestarts = ptr.To[int32](2)
	live.Status.GroupRestartCount = 1
	next := ri.Status.DeepCopy()
	next.SetRestartContainerBaselines(nil)
	next.CurrentRevision, next.UpdateRevision = "target", "target"
	pods := []*v1.Pod{newReadinessTestPod(ri, "router"), newReadinessTestPod(ri, "sidecar")}
	for i, pod := range pods {
		pod.UID = types.UID(pod.Name)
		pod.Labels = map[string]string{constants.ComponentNameLabelKey: ri.Spec.Components[i].Name}
		instanceutil.WriteRevisionHash(pod, "target")
		pod.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", RestartCount: 1}}
	}
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(ri).WithObjects(live, pods[0], pods[1]).Build()
	require.NoError(t, newStatusUpdater(c).UpdateInstanceStatus(ctx, ri, next, pods))
	require.NotEmpty(t, next.GetRestartContainerBaselines(), "the stale Ready snapshot must not be replayed")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), live))
	require.Empty(t, live.Status.GetRestartContainerBaselines())
	require.EqualValues(t, 1, live.Status.GroupRestartCount)
}

func TestLegacyBaselineAfterFallback(t *testing.T) {
	t.Run("confirmed conflict", func(t *testing.T) { testFallbackRestart(t, true, false) })
	t.Run("transient status rejections", func(t *testing.T) {
		testFallbackRestart(t, true, false, apierrors.NewServiceUnavailable("unavailable"), apierrors.NewTooManyRequests("busy", 0))
	})
	t.Run("uncommitted status timeout", func(t *testing.T) {
		testFallbackRestart(t, true, false, apierrors.NewTimeoutError("before update", 0))
	})
	t.Run("server timeout", func(t *testing.T) {
		testFallbackRestart(t, true, false, apierrors.NewServerTimeout(workloadsv1alpha2.SchemeGroupVersion.WithResource("roleinstances").GroupResource(), "update", 0))
	})
	t.Run("successful delete across spec change", func(t *testing.T) { testFallbackRestart(t, false, false) })
	t.Run("concurrent UID and sibling edits", func(t *testing.T) { testFallbackRestart(t, true, true) })
}

// Advance the backoff configuration between the status GET and PUT.
// The fake client requires an explicit generation bump.
func writeAcrossSpecChange(t *testing.T, c client.WithWatch, ri *workloadsv1alpha2.RoleInstance, next *workloadsv1alpha2.RoleInstanceStatus, enableBudget bool) {
	t.Helper()
	ctx := context.Background()
	writes := 0
	key := client.ObjectKeyFromObject(ri)
	cli := interceptor.NewClient(c, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			writes++
			if writes == 1 {
				live := &workloadsv1alpha2.RoleInstance{}
				require.NoError(t, inner.Get(ctx, key, live))
				live.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(live.Spec.GetBaseDelaySeconds() + 15)
				if enableBudget {
					live.Spec.RestartPolicyConfig.MaxGroupRestarts = ptr.To[int32](2)
				}
				live.Generation++
				require.NoError(t, inner.Update(ctx, live))
				if enableBudget {
					live.Status.GroupRestartCount = 1
					require.NoError(t, inner.Status().Update(ctx, live))
				}
			}
			err := inner.SubResource(sub).Update(ctx, obj, opts...)
			if enableBudget && writes == 2 && err == nil {
				// The retry committed the wave but the response was lost.
				return apierrors.NewTimeoutError("after update", 0)
			}
			return err
		},
	})
	updater := &realStatusUpdater{Client: cli, apiReader: c}
	next.CurrentRevision = "stale"
	require.NoError(t, updater.updateStatus(ctx, ri, next, instanceConditionInputs{}))
	require.NoError(t, updater.updateStatus(ctx, ri, next, instanceConditionInputs{}))
	require.Equal(t, 2, writes, "one conflict, one commit, no repeated write")
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, key, live))
	require.Equal(t, ri.Status.CurrentRevision, live.Status.CurrentRevision)
	wantConditions := slices.Clone(ri.Status.Conditions)
	if hasConditionTrue(next.Conditions, workloadsv1alpha2.RoleInstanceRestarting) {
		replaceConditionFrom(&wantConditions, next.Conditions, workloadsv1alpha2.RoleInstanceRestarting, nil)
	}
	wantJSON, err := json.Marshal(wantConditions)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(live.Status.Conditions)
	require.NoError(t, err)
	require.JSONEq(t, string(wantJSON), string(gotJSON))
	require.Equal(t, next.GetRestartContainerBaselines(), live.Status.RestartContainerBaselines)
	require.Equal(t, next.GetRestartContainerBaselines(), live.Status.InPlaceUpdateContainerBaselines)
	require.Equal(t, next.RestartCount, live.Status.RestartCount)
	if next.LastRestartTime != nil {
		require.NotNil(t, live.Status.LastRestartTime)
		require.Equal(t, next.LastRestartTime.Unix(), live.Status.LastRestartTime.Unix())
	}
	if enableBudget {
		require.EqualValues(t, 1, live.Status.GroupRestartCount)
		require.EqualValues(t, 2, *live.Spec.RestartPolicyConfig.MaxGroupRestarts)
	}
	*ri = *live
}

func testFallbackRestart(t *testing.T, conflict, concurrentUpdate bool, rejections ...error) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart}
	ri.Status.LastReadyGeneration = ri.Generation
	ri.Status.ObservedGeneration = ri.Generation
	revisions := revisioncontrol.NewRevisionControl()
	target, err := revisions.NewRevision(ri, 1, ptr.To[int32](0))
	require.NoError(t, err)
	ri.Status.CurrentRevision, ri.Status.UpdateRevision = "old", target.Name
	b, sibling := newReadinessTestPod(ri, "router"), newReadinessTestPod(ri, "sidecar")
	for i, pod := range []*v1.Pod{b, sibling} {
		pod.UID = types.UID(pod.Name)
		pod.Labels = map[string]string{
			constants.ComponentNameLabelKey:     ri.Spec.Components[i].Name,
			apps.ControllerRevisionHashLabelKey: target.Name,
		}
		pod.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "v2"}}
	}
	a := b.DeepCopy()
	a.UID = "old-uid"
	a.Labels[apps.ControllerRevisionHashLabelKey] = "old"
	a.Status.ContainerStatuses[0].ImageID = "v1"
	ri.Status.InPlaceUpdateContainerBaselines = map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		a.Name: {"main": {ImageID: "v1"}},
	}
	first := a
	if conflict {
		first = b
	}
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(ri, b).
		WithObjects(ri, first, sibling).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if conflict && obj.GetUID() == a.UID {
				return apierrors.NewConflict(v1.Resource("pods"), a.Name, stderrors.New("UID mismatch"))
			}
			return inner.Delete(ctx, obj, opts...)
		},
	}).Build()
	// The informer still sees A when the direct reader can already verify B.
	behind := true
	cached := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if pod, ok := obj.(*v1.Pod); ok && behind && key == client.ObjectKeyFromObject(a) {
				a.DeepCopyInto(pod)
				return nil
			}
			return inner.Get(ctx, key, obj, opts...)
		},
	})
	control := synccontrol.New(cached, c, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(ri) })
	r := &reconciler{Client: c, revisionControl: revisions, syncControl: control, statusUpdater: newStatusUpdater(c)}
	stale := ri.Status.DeepCopy()
	_, err = control.Update(ctx, ri, stale, target, target, nil, []*v1.Pod{a, sibling})
	behind = false
	if conflict {
		require.True(t, apierrors.IsConflict(err), "got %v", err)
		writer := interceptor.NewClient(c, interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstance); ok && len(rejections) > 0 {
					err := rejections[0]
					rejections = rejections[1:]
					return err
				}
				return inner.SubResource(sub).Update(ctx, obj, opts...)
			},
		})
		require.NoError(t, newStatusUpdater(writer, c).UpdateInstanceStatus(ctx, ri, stale, []*v1.Pod{a, sibling}))
		require.Empty(t, rejections)
	} else {
		require.NoError(t, err)
		writeAcrossSpecChange(t, c, ri, stale, false)
		require.NoError(t, c.Create(ctx, b))
	}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), ri))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(b), b))
	require.NotEqual(t, a.UID, b.UID)
	require.Nil(t, b.DeletionTimestamp)

	pods := []*v1.Pod{b, sibling}
	reconcilePods := func() *workloadsv1alpha2.RoleInstanceStatus {
		next := ri.Status.DeepCopy()
		next.ObservedGeneration = ri.Generation
		res := r.syncInstance(ctx, ri, next, target, target, []*apps.ControllerRevision{target}, pods, nil)
		require.NoError(t, res.err)
		return next
	}
	require.NoError(t, r.statusUpdater.UpdateInstanceStatus(ctx, ri, reconcilePods(), pods))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), ri))
	require.Equal(t, target.Name, ri.Status.CurrentRevision)
	require.True(t, hasConditionTrue(ri.Status.Conditions, workloadsv1alpha2.RoleInstanceReady))
	if concurrentUpdate {
		// A stale sibling edit races with B's new baseline at the same key.
		legacy := ri.DeepCopy()
		legacy.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			b.Name: {"main": {ImageID: "v1"}},
		})
		ri.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			b.Name: {"main": {ImageID: "v1", PodUID: b.UID}},
		})
		require.NoError(t, c.Status().Update(ctx, ri))
		late := legacy.Status.DeepCopy()
		late.RestartContainerBaselines[sibling.Name] = map[string]workloadsv1alpha2.ContainerUpdateBaseline{"main": {ImageID: "v2"}}
		updater := &realStatusUpdater{Client: c, apiReader: c}
		require.NoError(t, updater.updateStatus(ctx, legacy, late, instanceConditionInputs{}))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), ri))
		require.Equal(t, b.UID, ri.Status.RestartContainerBaselines[b.Name]["main"].PodUID)
		require.Contains(t, ri.Status.RestartContainerBaselines, sibling.Name)
		require.Equal(t, ri.Status.RestartContainerBaselines, ri.Status.InPlaceUpdateContainerBaselines)
		b.Status.ContainerStatuses[0].RestartCount++
		require.NoError(t, c.Status().Update(ctx, b))
		require.Zero(t, reconcilePods().RestartCount, "expected image restart")
	}
	b.Status.ContainerStatuses[0].RestartCount++
	require.NoError(t, c.Status().Update(ctx, b))
	wave := reconcilePods()
	require.EqualValues(t, 1, wave.RestartCount, "B's first crash must trigger instance recreation")
	require.NotNil(t, wave.LastRestartTime)
	if !concurrentUpdate {
		require.Empty(t, ri.Status.GetRestartContainerBaselines())
	}
	for _, pod := range pods {
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), &v1.Pod{})))
	}
	writeAcrossSpecChange(t, c, ri, wave, !concurrentUpdate)
}

func TestLegacyBaselineWaveRecovery(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, ActivateAfter: workloadsv1alpha2.RestartPolicyActivateAfterCreated,
	}
	ri.Status.ObservedGeneration = ri.Generation
	revisions := revisioncontrol.NewRevisionControl()
	rev, err := revisions.NewRevision(ri, 1, new(int32))
	require.NoError(t, err)
	ri.Status.CurrentRevision, ri.Status.UpdateRevision = rev.Name, rev.Name
	a, b := newReadinessTestPod(ri, "router"), newReadinessTestPod(ri, "sidecar")
	for i, pod := range []*v1.Pod{a, b} {
		pod.UID = types.UID(pod.Name)
		pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
		pod.Labels = map[string]string{constants.ComponentNameLabelKey: ri.Spec.Components[i].Name, constants.ComponentIDLabelKey: "0"}
		instanceutil.WriteRevisionHash(pod, rev.Name)
	}
	a.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", RestartCount: 1}}
	ri.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		b.Name: {"main": {ImageID: "v1"}},
	})
	fail := true
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(ri).WithObjects(ri, a, b).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if fail && obj.GetUID() == b.UID {
					return stderrors.New("delete failed")
				}
				return inner.Delete(ctx, obj, opts...)
			},
		}).Build()
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(ri) })
	r := &reconciler{Client: c, revisionControl: revisions, syncControl: control, recorder: record.NewFakeRecorder(20)}
	next := ri.Status.DeepCopy()
	res := r.syncInstance(ctx, ri, next, rev, rev, []*apps.ControllerRevision{rev}, []*v1.Pod{a, b}, nil)
	require.ErrorContains(t, res.err, "delete failed")
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(a), &v1.Pod{})))
	require.EqualValues(t, 1, next.RestartCount)
	writeAcrossSpecChange(t, c, ri, next, false)

	// Lose the in-memory wave marker. The persisted guard must drain B before replacing A.
	control.ClearRestarting(ri)
	fail = false
	_, _, err = control.Scale(ctx, ri, rev, rev, nil, []*v1.Pod{b}, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, ri.Status.RestartCount)
	for _, pod := range []*v1.Pod{a, b} {
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), &v1.Pod{})))
	}
}

func TestFallbackFailurePreservesLegacyBaseline(t *testing.T) {
	ri := newReadinessTestInstance()
	a := newReadinessTestPod(ri, "router")
	a.UID = "a"
	ri.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		a.Name: {"main": {ImageID: "v1"}},
	})
	conflict := apierrors.NewConflict(v1.Resource("pods"), a.Name, stderrors.New("conflict"))
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "target"}}
	for _, tc := range []struct {
		name  string
		uid   types.UID
		owner types.UID
		err   error
	}{
		{"same pod", a.UID, ri.UID, conflict},
		{"read failed", "b", ri.UID, conflict},
		{"different owner", "b", "other", conflict},
		{"ordinary failure", "b", ri.UID, stderrors.New("unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := a.DeepCopy()
			live.UID, live.OwnerReferences[0].UID = tc.uid, tc.owner
			c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithObjects(live).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if tc.name == "read failed" {
							return context.DeadlineExceeded
						}
						return inner.Get(ctx, key, obj, opts...)
					},
					Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
						return tc.err
					},
				}).Build()
			control := synccontrol.New(c, c, record.NewFakeRecorder(10), nil)
			next := ri.Status.DeepCopy()
			_, err := control.Update(context.Background(), ri, next, target, target, nil, []*v1.Pod{a})
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, ri.Status.RestartContainerBaselines, next.RestartContainerBaselines)
			require.Equal(t, ri.Status.InPlaceUpdateContainerBaselines, next.InPlaceUpdateContainerBaselines)
		})
	}
}

func TestLegacyBaselineRemovalRetriesAgainstLiveStatus(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		"router":  {"main": {ImageID: "v1"}, "other": {ImageID: "v1"}, "keep": {PodUID: "b"}},
		"sibling": {"main": {ImageID: "v1"}},
	})
	next := ri.Status.DeepCopy()
	next.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		"router":  {"keep": {PodUID: "b"}},
		"sibling": {"main": {ImageID: "v1"}},
	})
	want := map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		"router":  {"main": {ImageID: "v1", PodUID: "b"}, "keep": {PodUID: "b"}},
		"sibling": {"main": {ImageID: "v2", PodUID: "s"}},
	}
	reads, attempts := 0, 0
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(ri).WithObjects(ri).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				reads++
				if reads == 1 {
					return apierrors.NewTimeoutError("before live read", 0)
				}
				return inner.Get(ctx, key, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				attempts++
				if attempts == 1 {
					concurrent := ri.DeepCopy()
					require.NoError(t, inner.Get(ctx, client.ObjectKeyFromObject(ri), concurrent))
					entries := deepCopyBaselines(want)
					entries["router"]["other"] = workloadsv1alpha2.ContainerUpdateBaseline{ImageID: "v1"}
					concurrent.Status.SetRestartContainerBaselines(entries)
					concurrent.Status.LastReadyGeneration = ri.Generation
					require.NoError(t, inner.Status().Update(ctx, concurrent))
				}
				return inner.SubResource(sub).Update(ctx, obj, opts...)
			},
		}).Build()
	// A cached reader serves the informer's initial snapshot while apiReader sees
	// the concurrent edit; the unbudgeted cleanup must read through apiReader.
	riSnapshot := ri.DeepCopy()
	staleOn := true
	cached := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, cli client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*workloadsv1alpha2.RoleInstance); ok && staleOn {
				riSnapshot.DeepCopyInto(obj.(*workloadsv1alpha2.RoleInstance))
				return nil
			}
			return cli.Get(ctx, key, obj, opts...)
		},
	})
	updater := &realStatusUpdater{Client: cached, apiReader: c}
	require.NoError(t, updater.updateStatus(ctx, ri, next, instanceConditionInputs{}))
	require.Equal(t, 3, reads)
	require.Equal(t, 2, attempts)
	staleOn = false
	stale := ri.DeepCopy()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), ri))
	require.Equal(t, want, ri.Status.RestartContainerBaselines)
	require.Equal(t, want, ri.Status.InPlaceUpdateContainerBaselines)

	// A later write from a lagging informer must not overwrite B's baseline while recording another container's update.
	stale.Status.LastReadyGeneration = ri.Status.LastReadyGeneration
	late := stale.Status.DeepCopy()
	added := workloadsv1alpha2.ContainerUpdateBaseline{ImageID: "new", PodUID: "s"}
	late.RestartContainerBaselines["sibling"]["added"] = added
	require.NoError(t, updater.updateStatus(ctx, stale, late, instanceConditionInputs{}))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ri), ri))
	want["sibling"]["added"] = added
	require.Equal(t, want, ri.Status.RestartContainerBaselines)
	require.Equal(t, want, ri.Status.InPlaceUpdateContainerBaselines)
}

func TestUpdateStatusPreservesLiveBaselinesOnStaleInformer(t *testing.T) {
	ctx := context.Background()
	liveInstance := newReadinessTestInstance()
	liveInstance.Generation = 2
	liveInstance.Status.LastReadyGeneration = 2
	liveBaselines := map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		"inst-router-0": {"main": {RestartCount: 1, ImageID: "sha256:v1"}},
	}
	liveInstance.Status.InPlaceUpdateContainerBaselines = liveBaselines

	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(liveInstance).WithObjects(liveInstance).Build()
	updater := &realStatusUpdater{Client: c}

	// Simulate a stale informer copy that has not yet seen LastReadyGeneration=2
	// or the Ready-time baselines persisted alongside it.
	stale := liveInstance.DeepCopy()
	stale.Status.LastReadyGeneration = 1
	stale.Status.InPlaceUpdateContainerBaselines = nil
	newStatus := stale.Status.DeepCopy()

	require.NoError(t, updater.updateStatus(ctx, stale, newStatus, instanceConditionInputs{}))

	got := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(liveInstance), got))
	require.EqualValues(t, 2, got.Status.LastReadyGeneration)
	require.Equal(t, liveBaselines, got.Status.RestartContainerBaselines,
		"a stale informer must not drop baselines persisted alongside a newer LastReadyGeneration")
	require.Equal(t, liveBaselines, got.Status.InPlaceUpdateContainerBaselines,
		"legacy baseline mirror must remain in sync when preserving live baselines")

	// Same-generation stale informer: live and cached LastReadyGeneration are equal
	// (both 2), live already has baselines (e.g. from an in-place update), while the
	// stale informer still has nil baselines and writes an unrelated status change.
	staleSameGen := got.DeepCopy()
	staleSameGen.Status.SetRestartContainerBaselines(nil)
	unrelatedNewStatus := staleSameGen.Status.DeepCopy()
	unrelatedNewStatus.LabelSelector = "updated-selector"
	require.NoError(t, updater.updateStatus(ctx, staleSameGen, unrelatedNewStatus, instanceConditionInputs{}))

	gotSameGen := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(liveInstance), gotSameGen))
	require.Equal(t, "updated-selector", gotSameGen.Status.LabelSelector)
	require.Equal(t, liveBaselines, gotSameGen.Status.RestartContainerBaselines,
		"an unrelated status write from a stale informer must not drop same-generation live baselines")
	require.Equal(t, liveBaselines, gotSameGen.Status.InPlaceUpdateContainerBaselines,
		"legacy baseline mirror must remain in sync for same-generation preservation")
}

func TestFallbackCleanupOnlyRemovesUnchangedBaselines(t *testing.T) {
	type baseline = workloadsv1alpha2.ContainerUpdateBaseline
	cached := &workloadsv1alpha2.RoleInstanceStatus{}
	cached.SetRestartContainerBaselines(map[string]map[string]baseline{
		"a": {"main": {PodUID: "old"}, "sidecar": {PodUID: "old"}},
		"b": {"main": {PodUID: "b"}, "sidecar": {PodUID: "b"}},
	})
	live := cached.DeepCopy()
	live.SetRestartContainerBaselines(map[string]map[string]baseline{
		"a": {"main": {PodUID: "replacement"}},
		"b": {"main": {PodUID: "b", RestartCount: 1}, "sidecar": {PodUID: "b"}},
		"c": {"main": {PodUID: "c"}},
	})
	computed := &workloadsv1alpha2.RoleInstanceStatus{}
	computed.SetRestartContainerBaselines(map[string]map[string]baseline{
		"b": {"main": {PodUID: "b"}},
		"c": {"sidecar": {PodUID: "c"}},
	})
	preserveReadyStatus(cached, live, computed, computed, false)
	want := deepCopyBaselines(live.GetRestartContainerBaselines())
	delete(want["b"], "sidecar")
	want["c"]["sidecar"] = baseline{PodUID: "c"}
	require.Equal(t, want, computed.RestartContainerBaselines)
	require.Equal(t, want, computed.InPlaceUpdateContainerBaselines)
}

func TestFallbackNotFoundPreservesSiblingRestartBaselineOnRetry(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		ActivateAfter:    workloadsv1alpha2.RestartPolicyActivateAfterCreated,
		MaxGroupRestarts: ptr.To[int32](0),
	}
	rev, err := revisioncontrol.NewRevisionControl().NewRevision(ri, 1, new(int32))
	require.NoError(t, err)
	ri.Status.CurrentRevision, ri.Status.UpdateRevision = rev.Name, rev.Name
	ri.Status.ObservedGeneration = ri.Generation
	a, c := newReadinessTestPod(ri, "router"), newReadinessTestPod(ri, "sidecar")
	a.UID, c.UID = "old", "sibling"
	for i, pod := range []*v1.Pod{a, c} {
		pod.Labels = map[string]string{
			constants.RoleInstanceNameLabelKey: ri.Name,
			constants.ComponentNameLabelKey:    ri.Spec.Components[i].Name,
			constants.ComponentIDLabelKey:      "0",
		}
		instanceutil.WriteRevisionHash(pod, rev.Name)
	}
	old := a.DeepCopy()
	instanceutil.WriteRevisionHash(old, "missing")
	ri.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		a.Name: {"main": {PodUID: old.UID, ImageID: "v1"}},
	})
	base := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(ri, a).WithObjects(ri).Build()
	control := synccontrol.New(base, base, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(ri) })
	computed := ri.Status.DeepCopy()
	_, err = control.Update(ctx, ri, computed, rev, rev, nil, []*v1.Pod{old})
	require.NoError(t, err)
	require.Empty(t, computed.GetRestartContainerBaselines(), "DELETE returned NotFound")

	// A concurrent status writer records the sibling's update between GET and PUT.
	want := map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		c.Name: {"main": {PodUID: c.UID, ImageID: "v1"}},
	}
	key := client.ObjectKeyFromObject(ri)
	live := &workloadsv1alpha2.RoleInstance{}
	writes := 0
	cli := interceptor.NewClient(base, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, inner client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			writes++
			if writes == 1 {
				require.NoError(t, inner.Get(ctx, key, live))
				live.Status.SetRestartContainerBaselines(want)
				require.NoError(t, inner.Status().Update(ctx, live))
			}
			return inner.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	updater := &realStatusUpdater{Client: cli, apiReader: base}
	require.NoError(t, updater.updateStatus(ctx, ri, computed, instanceConditionInputs{}))
	require.Equal(t, 2, writes)
	require.NoError(t, base.Get(ctx, key, live))
	require.Equal(t, want, live.Status.RestartContainerBaselines)
	require.Equal(t, want, live.Status.InPlaceUpdateContainerBaselines)

	a.UID = "replacement"
	c.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "v2", RestartCount: 1}}
	require.NoError(t, base.Create(ctx, a))
	require.NoError(t, base.Create(ctx, c))
	scale := func() {
		_, _, err := control.Scale(ctx, live, rev, rev, nil, []*v1.Pod{a, c}, nil)
		require.NoError(t, err)
		require.NoError(t, base.Get(ctx, key, live))
	}
	scale()
	require.False(t, live.Status.RestartBudgetExhausted)
	require.Zero(t, live.Status.GroupRestartCount)
	for _, pod := range []*v1.Pod{a, c} {
		require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(pod), pod))
		require.Nil(t, pod.DeletionTimestamp)
	}
	c.Status.ContainerStatuses[0].RestartCount++
	require.NoError(t, base.Status().Update(ctx, c))
	scale()
	require.True(t, live.Status.RestartBudgetExhausted, "the next crash must count")
}

func TestPreReadyRestartBaselineWithRestartBudget(t *testing.T) {
	t.Run("fresh snapshot", func(t *testing.T) { testPreReadyRestartBudget(t, false, 2) })
	t.Run("stale replacement", func(t *testing.T) { testPreReadyRestartBudget(t, true, 2) })
	t.Run("stale replacement with zero budget", func(t *testing.T) { testPreReadyRestartBudget(t, true, 0) })
}

func testPreReadyRestartBudget(t *testing.T, stale bool, limit int32) {
	t.Helper()
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Generation = 1
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		MaxGroupRestarts: ptr.To(limit),
	}
	instance.Status.ObservedGeneration = 1
	if stale {
		instance.Generation, instance.Status.ObservedGeneration = 2, 2
		instance.Status.LastReadyGeneration = 1
	}

	revisions := revisioncontrol.NewRevisionControl()
	revision, err := revisions.NewRevision(instance, 1, ptr.To[int32](0))
	require.NoError(t, err)
	instance.Status.CurrentRevision = revision.Name
	instance.Status.UpdateRevision = revision.Name

	pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
	for i, name := range []string{"router", "sidecar"} {
		pods[i].UID = types.UID(fmt.Sprintf("budget-pod-%d", i))
		pods[i].Labels = map[string]string{
			constants.RoleInstanceNameLabelKey:  instance.Name,
			constants.ComponentNameLabelKey:     name,
			constants.ComponentIDLabelKey:       "0",
			apps.ControllerRevisionHashLabelKey: revision.Name,
		}
	}
	pods[0].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "sha256:v1", RestartCount: 1}}
	pods[1].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "sha256:v1", RestartCount: 0}}

	c := fake.NewClientBuilder().
		WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(instance, &v1.Pod{}).
		WithObjects(instance, pods[0], pods[1]).
		Build()
	control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
	t.Cleanup(func() { control.ClearRestarting(instance) })
	r := &reconciler{
		Client:          c,
		revisionControl: revisions,
		syncControl:     control,
		statusUpdater:   newStatusUpdater(c),
	}

	if stale {
		// Only the informer still has the previous Pod's baseline.
		instance.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			pods[0].Name: {"main": {PodUID: "previous", ImageID: "sha256:v1"}},
		})
	}

	// Reconcile 1: first Ready records pre-Ready baseline without spending budget.
	status1 := instance.Status.DeepCopy()
	res1 := r.syncInstance(ctx, instance, status1, revision, revision, []*apps.ControllerRevision{revision}, pods, nil)
	require.NoError(t, res1.err)
	require.NoError(t, r.statusUpdater.UpdateInstanceStatus(ctx, instance, status1, pods))

	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.Equal(t, instance.Generation, live.Status.LastReadyGeneration)
	require.Zero(t, live.Status.GroupRestartCount)
	require.Equal(t, map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		pods[0].Name: {"main": {RestartCount: 1, ImageID: "sha256:v1", PodUID: pods[0].UID}},
	}, live.Status.RestartContainerBaselines)
	require.Equal(t, live.Status.RestartContainerBaselines, live.Status.InPlaceUpdateContainerBaselines)

	// Reconcile 2: armed Ready state must not spend budget on historical RestartCount=1.
	status2 := live.Status.DeepCopy()
	res2 := r.syncInstance(ctx, live, status2, revision, revision, []*apps.ControllerRevision{revision}, pods, nil)
	require.NoError(t, res2.err)
	require.NoError(t, r.statusUpdater.UpdateInstanceStatus(ctx, live, status2, pods))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	require.Zero(t, live.Status.GroupRestartCount)

	require.False(t, live.Status.RestartBudgetExhausted)
	for _, pod := range pods {
		got := &v1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), got))
		require.Nil(t, got.DeletionTimestamp)
	}

	// Reconcile 3: post-Ready crash triggers a budgeted restart wave.
	// acceptBudgetRestart commits LastRestartTime + clears baselines before
	// UpdateInstanceStatus runs, so baselines must stay nil even when status
	// reconciliation runs after the budget transaction.
	pods[0].Status.ContainerStatuses[0].RestartCount = 2
	require.NoError(t, c.Status().Update(ctx, pods[0]))
	status3 := live.Status.DeepCopy()
	res3 := r.syncInstance(ctx, live, status3, revision, revision, []*apps.ControllerRevision{revision}, pods, nil)
	require.NoError(t, res3.err)
	require.NoError(t, r.statusUpdater.UpdateInstanceStatus(ctx, live, status3, pods))

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), live))
	if limit == 0 {
		require.True(t, live.Status.RestartBudgetExhausted)
		require.Zero(t, live.Status.GroupRestartCount)
		return
	}
	require.EqualValues(t, 1, live.Status.GroupRestartCount)
	require.True(t, hasConditionTrue(live.Status.Conditions, workloadsv1alpha2.RoleInstanceRestarting))
	require.Nil(t, live.Status.RestartContainerBaselines,
		"budgeted restart wave must clear baselines and keep them nil after status write")
	require.Nil(t, live.Status.InPlaceUpdateContainerBaselines,
		"budgeted restart wave must clear legacy baseline mirror as well")
}

func TestRestartContainerBaselinesUpgradeAndPrecedence(t *testing.T) {
	ctx := context.Background()

	t.Run("upgrade fallback uses legacy InPlaceUpdateContainerBaselines when new field is absent", func(t *testing.T) {
		instance := newReadinessTestInstance()
		instance.Generation = 1
		instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
			Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		}
		instance.Status.ObservedGeneration = 1
		instance.Status.LastReadyGeneration = 1
		revisions := revisioncontrol.NewRevisionControl()
		revision, err := revisions.NewRevision(instance, 1, ptr.To[int32](0))
		require.NoError(t, err)
		instance.Status.CurrentRevision = revision.Name
		instance.Status.UpdateRevision = revision.Name

		pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
		for i, name := range []string{"router", "sidecar"} {
			pods[i].Labels = map[string]string{
				constants.ComponentNameLabelKey:     name,
				apps.ControllerRevisionHashLabelKey: revision.Name,
			}
		}
		pods[0].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "sha256:v1", RestartCount: 1}}
		pods[1].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "sha256:v1", RestartCount: 0}}
		// Legacy-only object written before upgrade.
		instance.Status.InPlaceUpdateContainerBaselines = map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			pods[0].Name: {"main": {RestartCount: 1, ImageID: "sha256:v1"}},
		}

		c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
			WithStatusSubresource(instance, &v1.Pod{}).WithObjects(instance, pods[0], pods[1]).Build()
		control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
		t.Cleanup(func() { control.ClearRestarting(instance) })
		handled, _, err := control.Scale(ctx, instance, revision, revision, nil, pods, nil)
		require.NoError(t, err)
		require.False(t, handled, "legacy baseline alone must still suppress expected restarts during upgrade")
	})

	t.Run("RestartContainerBaselines is authoritative when both fields are present", func(t *testing.T) {
		instance := newReadinessTestInstance()
		instance.Generation = 1
		instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
			Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		}
		instance.Status.ObservedGeneration = 1
		instance.Status.LastReadyGeneration = 1
		revisions := revisioncontrol.NewRevisionControl()
		revision, err := revisions.NewRevision(instance, 1, ptr.To[int32](0))
		require.NoError(t, err)
		instance.Status.CurrentRevision = revision.Name
		instance.Status.UpdateRevision = revision.Name

		pods := []*v1.Pod{newReadinessTestPod(instance, "router"), newReadinessTestPod(instance, "sidecar")}
		for i, name := range []string{"router", "sidecar"} {
			pods[i].Labels = map[string]string{
				constants.ComponentNameLabelKey:     name,
				apps.ControllerRevisionHashLabelKey: revision.Name,
			}
		}
		pods[0].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "sha256:v1", RestartCount: 2}}
		pods[1].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "sha256:v1", RestartCount: 0}}
		// New field says baseline is 1 (so RestartCount=2 is a real crash),
		// while legacy field says 2. Authoritative new field must win.
		instance.Status.RestartContainerBaselines = map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			pods[0].Name: {"main": {RestartCount: 1, ImageID: "sha256:v1"}},
		}
		instance.Status.InPlaceUpdateContainerBaselines = map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			pods[0].Name: {"main": {RestartCount: 2, ImageID: "sha256:v1"}},
		}

		c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).
			WithStatusSubresource(instance, &v1.Pod{}).WithObjects(instance, pods[0], pods[1]).Build()
		control := synccontrol.New(c, c, record.NewFakeRecorder(20), nil)
		t.Cleanup(func() { control.ClearRestarting(instance) })
		handled, _, err := control.Scale(ctx, instance, revision, revision, nil, pods, nil)
		require.NoError(t, err)
		require.True(t, handled, "RestartContainerBaselines must take precedence over legacy InPlaceUpdateContainerBaselines")
	})
}

func TestBudgetRecoveryRecordsReadyBaselines(t *testing.T) {
	ctx := context.Background()
	live := newReadinessTestInstance()
	live.Generation = 1
	live.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](2),
	}
	live.Status.LastReadyGeneration = 0
	live.Status.CurrentRevision, live.Status.UpdateRevision = "target", "target"
	cached := live.DeepCopy()
	cached.Status.RestartBudgetExhausted = true
	pods := []*v1.Pod{newReadinessTestPod(live, "router"), newReadinessTestPod(live, "sidecar")}
	pods[0].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "v1", RestartCount: 1}}
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(live).WithObjects(live, pods[0], pods[1]).Build()
	r := &realStatusUpdater{Client: c, apiReader: c}
	computed := cached.Status.DeepCopy()
	observed := r.calculateStatus(cached, computed, nil, pods)
	require.Zero(t, computed.LastReadyGeneration)
	require.NoError(t, r.updateStatus(ctx, cached, computed, observed))
	got := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(live), got))
	require.EqualValues(t, 1, got.Status.LastReadyGeneration)
	require.EqualValues(t, 1, got.Status.RestartContainerBaselines[pods[0].Name]["main"].RestartCount)
	require.Equal(t, got.Status.RestartContainerBaselines, got.Status.InPlaceUpdateContainerBaselines)
}

func TestLegacyBaselineStatusConverges(t *testing.T) {
	instance := newReadinessTestInstance()
	instance.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		"pod": {"main": {RestartCount: 1, ImageID: "v1"}},
	})
	r := &realStatusUpdater{}
	for range 2 {
		// Simulate an old CRD pruning the unknown field on every API round trip.
		instance.Status.RestartContainerBaselines = nil
		next := instance.Status.DeepCopy()
		next.SetRestartContainerBaselines(instance.Status.GetRestartContainerBaselines())
		require.False(t, r.inconsistentStatus(instance, next), "dual-write alone must not request another status write")
		instance.Status = *next
	}
	next := instance.Status.DeepCopy()
	next.SetRestartContainerBaselines(nil)
	require.True(t, r.inconsistentStatus(instance, next), "intentional clears still require a write")
}

func TestGangDrainRefreshReportsUpdateForbidden(t *testing.T) {
	instance := newReadinessTestInstance()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	revisions := revisioncontrol.NewRevisionControl()
	target, err := revisions.NewRevision(instance, 1, new(int32))
	require.NoError(t, err)
	active := newReadinessTestPod(instance, "router")
	held := newReadinessTestPod(instance, "sidecar")
	for i, pod := range []*v1.Pod{active, held} {
		pod.Labels = map[string]string{constants.ComponentNameLabelKey: instance.Spec.Components[i].Name, constants.ComponentIDLabelKey: "0"}
		instanceutil.WriteRevisionHash(pod, target.Name)
	}
	active.Spec.ReadinessGates = []v1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
	held.DeletionTimestamp = ptr.To(metav1.Now())
	held.Finalizers = []string{"test.rbg.io/hold"}
	denied := apierrors.NewForbidden(v1.Resource("pods/status"), active.Name, stderrors.New(`User "controller" cannot update resource "pods/status"`))
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance).
		WithObjects(instance, active, held).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceUpdate: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
			require.Equal(t, "status", sub)
			require.Equal(t, active.Name, obj.GetName())
			return denied
		},
	}).Build()
	recorder := record.NewFakeRecorder(10)
	r := &reconciler{Client: c, revisionControl: revisions, syncControl: synccontrol.New(c, c, recorder, nil), recorder: recorder}
	status := &workloadsv1alpha2.RoleInstanceStatus{UpdateRevision: target.Name}
	result := r.syncInstance(context.Background(), instance, status, target, target, []*apps.ControllerRevision{target}, []*v1.Pod{active}, []*v1.Pod{held})
	require.ErrorIs(t, result.err, denied)
	require.Len(t, status.Conditions, 1)
	require.Equal(t, workloadsv1alpha2.ReasonPodUpdateForbidden, status.Conditions[0].Reason)
}

// TestGangDrainRetargetRecordsBaselines covers the mid-drain retarget of a
// superseded in-place update at the syncInstance level: the drain skips Update,
// so the baselines recorded by the retarget must be propagated to the status
// that the reconciler persists.
func TestGangDrainRetargetRecordsBaselines(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	revisions := revisioncontrol.NewRevisionControl()
	instance.Spec.Components[0].Template.Spec.Containers = []v1.Container{{Name: "main", Image: "nginx:2.0"}}
	revB, err := revisions.NewRevision(instance, 1, new(int32))
	require.NoError(t, err)
	instance.Spec.Components[0].Template.Spec.Containers[0].Image = "nginx:3.0"
	revC, err := revisions.NewRevision(instance, 2, new(int32))
	require.NoError(t, err)
	active := newReadinessTestPod(instance, "router")
	held := newReadinessTestPod(instance, "sidecar")
	for i, pod := range []*v1.Pod{active, held} {
		pod.Labels = map[string]string{constants.ComponentNameLabelKey: instance.Spec.Components[i].Name, constants.ComponentIDLabelKey: "0"}
	}
	instanceutil.WriteRevisionHash(active, revB.Name)
	held.DeletionTimestamp = ptr.To(metav1.Now())
	held.Finalizers = []string{"test.rbg.io/hold"}
	active.Spec.ReadinessGates = []v1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
	active.Status.Conditions = []v1.PodCondition{{Type: constants.InPlaceUpdateReady, Status: v1.ConditionFalse}}
	start := time.Now().Add(-time.Minute)
	active.Annotations = map[string]string{
		constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":%q,"updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"nginx:1.0"}}}`, revB.Name, start.UTC().Format(time.RFC3339)),
		constants.InPlaceUpdateGraceKey: fmt.Sprintf(`{"revision":%q,"containerImages":{"main":"nginx:2.0"},"graceSeconds":10}`, revB.Name),
	}
	active.Spec.Containers = []v1.Container{{Name: "main", Image: "nginx:1.0"}}
	active.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", Image: "nginx:1.0", ImageID: "nginx:1.0"}}
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance, active, held).
		WithObjects(instance, active, held).Build()
	recorder := record.NewFakeRecorder(10)
	r := &reconciler{Client: c, revisionControl: revisions, syncControl: synccontrol.New(c, c, recorder, nil), recorder: recorder}
	t.Cleanup(func() { instanceutil.ResourceVersionExpectations.Delete(active) })
	status := &workloadsv1alpha2.RoleInstanceStatus{UpdateRevision: revC.Name}
	result := r.syncInstance(ctx, instance, status, revB, revC, []*apps.ControllerRevision{revB, revC}, []*v1.Pod{active}, []*v1.Pod{held})
	require.NoError(t, result.err)
	require.Positive(t, result.requeue, "the drain must still hold creation")

	// The retarget moved the survivor to C without applying B, and recorded
	// the pre-update baseline for the retargeted container.
	got := &v1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
	require.Equal(t, "nginx:3.0", got.Spec.Containers[0].Image, "the survivor must retarget to C, never B")
	require.NotContains(t, got.Annotations, constants.InPlaceUpdateGraceKey)
	require.Equal(t, instanceutil.GetShortHash(revC.Name), got.Labels[apps.ControllerRevisionHashLabelKey])
	baselines := status.GetRestartContainerBaselines()
	require.Contains(t, baselines, active.Name)
	require.Equal(t, "nginx:1.0", baselines[active.Name]["main"].ImageID)
	// The held sibling was not replaced while it drained.
	heldStill := &v1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(held), heldStill))
	require.Equal(t, held.UID, heldStill.UID)
}

func TestRecreatePodSupersedesOldMembers(t *testing.T) {
	for _, scenario := range []string{"completed", "current completion", "obsolete grace", "current grace"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			instance := newReadinessTestInstance()
			instance.Spec.Components = instance.Spec.Components[:1]
			instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			revisions := revisioncontrol.NewRevisionControl()
			target, err := revisions.NewRevision(instance, 2, new(int32))
			require.NoError(t, err)
			old := target.DeepCopy()
			old.Name = "revision-old"
			pod := newReadinessTestPod(instance, "router")
			pod.UID = "member"
			pod.Labels = map[string]string{constants.ComponentNameLabelKey: "router", constants.ComponentIDLabelKey: "0"}
			instanceutil.WriteRevisionHash(pod, old.Name)
			current := strings.HasPrefix(scenario, "current")
			if current {
				instanceutil.WriteRevisionHash(pod, target.Name)
			}
			var active, inactive []*v1.Pod
			if strings.HasSuffix(scenario, "grace") {
				// Refreshing this unfinished patch would fail before deletion.
				pod.Annotations = map[string]string{constants.InPlaceUpdateGraceKey: "{}"}
				active = []*v1.Pod{pod}
			} else {
				pod.Status.Phase = v1.PodSucceeded
				inactive = []*v1.Pod{pod}
			}
			c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(instance).WithObjects(instance, pod).Build()
			recorder := record.NewFakeRecorder(20)
			control := synccontrol.New(c, c, recorder, nil)
			t.Cleanup(func() { control.ClearRestarting(instance) })
			r := &reconciler{Client: c, revisionControl: revisions, syncControl: control, recorder: recorder}
			status := &workloadsv1alpha2.RoleInstanceStatus{UpdateRevision: target.Name}
			result := r.syncInstance(ctx, instance, status, old, target, []*apps.ControllerRevision{old, target}, active, inactive)
			if scenario == "current grace" {
				require.ErrorContains(t, result.err, constants.InPlaceUpdateGraceKey)
			} else {
				require.NoError(t, result.err)
			}
			err = c.Get(ctx, client.ObjectKeyFromObject(pod), &v1.Pod{})
			if current {
				require.NoError(t, err)
			} else {
				require.True(t, apierrors.IsNotFound(err), "outdated member must release its name: %v", err)
			}
		})
	}
}

func TestRecreateStartAfterUsesReadyTargetMembers(t *testing.T) {
	instance := newReadinessTestInstance()
	instance.Spec.Components[0].Template.Annotations = map[string]string{
		"rolebasedgroup.workloads.x-k8s.io/component-depends-on": `{"startAfter":["sidecar"]}`,
	}
	instance.Spec.Components[1].Size = ptr.To[int32](2)
	instance.Status.ComponentStatuses = []workloadsv1alpha2.RoleInstanceComponentStatus{{Name: "sidecar", Size: 1, ReadyReplicas: 1}}
	old := newReadinessTestPod(instance, "sidecar")
	instanceutil.WriteRevisionHash(old, "old")
	terminating := old.DeepCopy()
	terminating.DeletionTimestamp = ptr.To(metav1.Now())
	current := old.DeepCopy()
	current.Status.Conditions = append(current.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
	instanceutil.WriteRevisionHash(current, "target")
	_, inactive := prepareRecreatePods(instance, "target", []*v1.Pod{old, current}, []*v1.Pod{terminating})
	require.Len(t, inactive, 1)
	require.EqualValues(t, 2, instance.Status.ComponentStatuses[1].Size)
	require.EqualValues(t, 1, instance.Status.ComponentStatuses[1].ReadyReplicas)
	prepareRecreatePods(instance, "target", nil, []*v1.Pod{terminating})
	require.Zero(t, instance.Status.ComponentStatuses[1].ReadyReplicas)
}

func TestRecreateStartAfterCreatesDependentWhileInstanceGateIsHeld(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Name = "ordered"
	ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	ri.Spec.Components[0].Template.Annotations = map[string]string{"rolebasedgroup.workloads.x-k8s.io/component-depends-on": `{"startAfter":["sidecar"]}`}
	ri.Status.Conditions[0].Status = v1.ConditionFalse
	revisions := revisioncontrol.NewRevisionControl()
	target, err := revisions.NewRevision(ri, 2, new(int32))
	require.NoError(t, err)
	pod := newReadinessTestPod(ri, "sidecar")
	pod.Labels = map[string]string{constants.ComponentNameLabelKey: "sidecar", constants.ComponentIDLabelKey: "0"}
	instanceutil.WriteRevisionHash(pod, target.Name)
	pod.Spec.ReadinessGates = []v1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}, {ConditionType: constants.InstancePodReadyConditionType}, {ConditionType: "example.com/ready"}}
	const held = `[{"userAgent":"Lifecycle","key":"InstanceReady"}]`
	pod.Status.Conditions = []v1.PodCondition{
		{Type: v1.PodReady, Status: v1.ConditionFalse},
		{Type: v1.ContainersReady, Status: v1.ConditionTrue},
		{Type: constants.InPlaceUpdateReady, Status: v1.ConditionTrue},
		{Type: constants.InstancePodReadyConditionType, Status: v1.ConditionFalse, Message: held},
		{Type: "example.com/ready", Status: v1.ConditionTrue},
	}
	for _, i := range []int{1, 2, 4} {
		blocked := pod.DeepCopy()
		blocked.Status.Conditions[i].Status = v1.ConditionFalse
		copyRI := ri.DeepCopy()
		prepareRecreatePods(copyRI, target.Name, []*v1.Pod{blocked}, nil)
		require.Zero(t, copyRI.Status.ComponentStatuses[1].ReadyReplicas, "blocked by %s", blocked.Status.Conditions[i].Type)
	}
	blocked := pod.DeepCopy()
	blocked.Status.Conditions[3].Message = `[{"userAgent":"Lifecycle","key":"InstanceReady"},{"userAgent":"Other","key":"Hold"}]`
	prepareRecreatePods(ri, target.Name, []*v1.Pod{blocked}, nil)
	require.Zero(t, ri.Status.ComponentStatuses[1].ReadyReplicas)
	c := fake.NewClientBuilder().WithScheme(readinessTestScheme(t)).WithStatusSubresource(ri).WithObjects(ri, pod).Build()
	recorder := record.NewFakeRecorder(20)
	control := synccontrol.New(c, c, recorder, nil)
	t.Cleanup(func() { control.ClearRestarting(ri) })
	r := &reconciler{Client: c, revisionControl: revisions, syncControl: control, recorder: recorder}
	result := r.syncInstance(ctx, ri, &workloadsv1alpha2.RoleInstanceStatus{}, target, target, []*apps.ControllerRevision{target}, []*v1.Pod{pod}, nil)
	require.NoError(t, result.err)
	router := newReadinessTestPod(ri, "router")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(router), &v1.Pod{}))
}

func TestRecreatePodWaitsForMembersAfterMissedStatus(t *testing.T) {
	for _, tc := range []struct {
		name               string
		ordered            bool
		checkAfterDeletion bool
	}{
		{name: "first update"},
		{name: "rollback during deletion", checkAfterDeletion: true},
		{name: "rollback with same-name replacement", checkAfterDeletion: true},
		{name: "rollback after in-place update"},
		{name: "rollback before dependent creation", ordered: true, checkAfterDeletion: true},
		{name: "rollback to unfinished revision", ordered: true},
		{name: "rollback with unready prerequisite", ordered: true},
		{name: "rollback with active prerequisite", ordered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			scenario := tc.name
			active := scenario == "rollback with active prerequisite"
			ordered := tc.ordered
			if ordered {
				ri.Spec.Components[1].Template.Annotations = map[string]string{"rolebasedgroup.workloads.x-k8s.io/component-depends-on": `{"startAfter":["router"]}`}
			} else {
				ri.Spec.Components = ri.Spec.Components[:1]
			}
			ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			ri.Generation = 3
			ri.Status.ObservedGeneration = 1
			ri.Status.LastReadyGeneration = 1
			revisions := revisioncontrol.NewRevisionControl()
			a, err := revisions.NewRevision(ri, 1, new(int32))
			require.NoError(t, err)
			ri.Status.CurrentRevision, ri.Status.UpdateRevision = a.Name, a.Name
			if scenario == "first update" {
				// RIS can move an unavailable instance before its first status write.
				ri.Generation = 2
				ri.Status = workloadsv1alpha2.RoleInstanceStatus{}
			}
			pod := newReadinessTestPod(ri, "router")
			pod.UID = "original"
			pod.Finalizers = []string{"test.rbg.io/hold"}
			pod.Status.Conditions = append(pod.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
			pod.Labels = map[string]string{constants.RoleInstanceNameLabelKey: ri.Name, constants.ComponentNameLabelKey: "router", constants.ComponentIDLabelKey: "0"}
			instanceutil.WriteRevisionHash(pod, a.Name)
			if scenario == "first update" {
				instanceutil.WriteRevisionHash(pod, "old")
			}
			a.Namespace = ri.Namespace
			objects := []client.Object{ri, pod, a}
			if scenario == "rollback to unfinished revision" {
				// C -> A -> B -> A. A never finished, so C is still current.
				old := ri.DeepCopy()
				old.Spec.Components[0].Template.Annotations = map[string]string{"version": "C"}
				cRev, err := revisions.NewRevision(old, 0, new(int32))
				require.NoError(t, err)
				require.NotEqual(t, a.Name, cRev.Name)
				cRev.Namespace = ri.Namespace
				objects = append(objects, cRev)
				ri.Generation, ri.Status.ObservedGeneration = 4, 3
				ri.Status.CurrentRevision, ri.Status.UpdateRevision = cRev.Name, "B"
			}
			scheme := readinessTestScheme(t)
			require.NoError(t, apps.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, pod).WithObjects(objects...).
				WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(obj client.Object) []string { return []string{string(metav1.GetControllerOf(obj).UID)} }).Build()
			// The RI watch sees A again before the Pod watch catches up.
			member := pod.DeepCopy()
			switch scenario {
			case "rollback with active prerequisite":
			case "rollback with unready prerequisite":
				member.Status.Conditions = nil
			case "rollback after in-place update":
				instanceutil.WriteRevisionHash(member, "B")
			case "rollback with same-name replacement":
				member.UID = "replacement"
			default:
				member.DeletionTimestamp = ptr.To(metav1.Now())
			}
			live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ri, member).Build()
			recorder := record.NewFakeRecorder(20)
			control := synccontrol.New(c, c, recorder, nil)
			t.Cleanup(func() { control.ClearRestarting(ri) })
			r := &reconciler{Client: c, scheme: scheme, recorder: recorder, syncControl: control, revisionControl: revisions,
				apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
			key := client.ObjectKeyFromObject(ri)
			if scenario == "rollback to unfinished revision" {
				// A queued Ready event can arrive after rollback but before the
				// DELETE. A NotReady observation must not consume the rollback check.
				cached := pod.DeepCopy()
				cached.Status.Conditions = nil
				require.NoError(t, c.Status().Update(ctx, cached))
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				require.NoError(t, err)
				cached.Status = pod.Status
				require.NoError(t, c.Status().Update(ctx, cached))
			}
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			if ordered {
				dependent := newReadinessTestPod(ri, "sidecar")
				err := c.Get(ctx, client.ObjectKeyFromObject(dependent), &v1.Pod{})
				if active {
					require.NoError(t, err, "a confirmed router should release its dependent")
					return
				}
				require.True(t, apierrors.IsNotFound(err), "a stale router cannot satisfy startAfter: %v", err)
			}
			if scenario != "first update" {
				require.Positive(t, result.RequeueAfter)
				before := &workloadsv1alpha2.RoleInstance{}
				require.NoError(t, c.Get(ctx, key, before))
				require.Equal(t, ri.Status.ObservedGeneration, before.Status.ObservedGeneration)
				if !tc.checkAfterDeletion {
					return
				}
				// Once the Pod watch reports the deletion, publish an incomplete revision.
				require.NoError(t, c.Delete(ctx, pod))
				_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				require.NoError(t, err)
			}
			got := &workloadsv1alpha2.RoleInstance{}
			require.NoError(t, c.Get(ctx, key, got))
			require.Equal(t, a.Name, got.Status.UpdateRevision)
			require.Empty(t, got.Status.CurrentRevision)
			require.Zero(t, got.Status.ComponentStatuses[0].UpdatedReplicas)
			require.Equal(t, ri.Status.LastReadyGeneration, got.Status.LastReadyGeneration)
		})
	}
}

func TestGangObservedDeletion(t *testing.T) {
	for _, scenario := range []string{"gone", "replaced", "delayed termination", "cached failed", "cached failed replaced"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
				BaseDelaySeconds: ptr.To[int32](0), MaxDelaySeconds: ptr.To[int32](0),
				Type:          workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
				ActivateAfter: workloadsv1alpha2.RestartPolicyActivateAfterCreated,
			}
			revisions := revisioncontrol.NewRevisionControl()
			target, err := revisions.NewRevision(ri, 2, new(int32))
			require.NoError(t, err)
			target.Namespace = ri.Namespace
			ri.Status.CurrentRevision, ri.Status.UpdateRevision = target.Name, target.Name
			ri.Status.ObservedGeneration = ri.Generation
			pod := func(name, revision string) *v1.Pod {
				p := newReadinessTestPod(ri, name)
				p.UID = types.UID(name)
				p.Labels = map[string]string{constants.RoleInstanceNameLabelKey: ri.Name, constants.ComponentNameLabelKey: name, constants.ComponentIDLabelKey: "0"}
				instanceutil.WriteRevisionHash(p, revision)
				return p
			}
			router, sidecar := pod("router", target.Name), pod("sidecar", target.Name)

			router.Status.Conditions = nil
			if scenario == "delayed termination" {
				ri.Status.LastReadyGeneration = ri.Generation
			}
			scheme := readinessTestScheme(t)
			require.NoError(t, apps.AddToScheme(scheme))
			live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, &v1.Pod{}).WithObjects(ri, target, router, sidecar).
				WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(client.Object) []string { return []string{string(ri.UID)} }).Build()

			cached := &v1.PodList{Items: []v1.Pod{*router.DeepCopy(), *sidecar.DeepCopy()}}
			c := interceptor.NewClient(live, interceptor.Funcs{
				List: func(ctx context.Context, b client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
					if x, ok := l.(*v1.PodList); ok && cached != nil {
						cached.DeepCopyInto(x)
						return nil
					}
					return b.List(ctx, l, opts...)
				},
			})
			rec := record.NewFakeRecorder(100)
			r := &reconciler{Client: c, scheme: scheme, recorder: rec, syncControl: synccontrol.New(c, live, rec, nil), revisionControl: revisions, apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
			key := client.ObjectKeyFromObject(ri)
			t.Cleanup(func() { r.syncControl.ClearRestarting(ri) })
			list := func() []v1.Pod {
				l := &v1.PodList{}
				require.NoError(t, live.List(ctx, l))
				return l.Items
			}
			run := func() *workloadsv1alpha2.RoleInstance {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				require.NoError(t, err)
				got := &workloadsv1alpha2.RoleInstance{}
				require.NoError(t, live.Get(ctx, key, got))
				return got
			}

			require.NoError(t, live.Delete(ctx, router))
			if scenario == "delayed termination" {
				// Both are gone, but the watch reports the second deletion one pass later.
				require.NoError(t, live.Delete(ctx, sidecar))
				cached.Items = cached.Items[1:]
				require.EqualValues(t, 1, run().Status.RestartCount)
				cached.Items[0].DeletionTimestamp = ptr.To(metav1.Now())
				require.EqualValues(t, 1, run().Status.RestartCount)
				return
			}
			if scenario == "cached failed" || scenario == "cached failed replaced" {
				// The informer last saw the member Failed and it is gone from the
				// API before a deletion timestamp was ever observed.
				cached.Items[0].Status.Phase = v1.PodFailed
			} else {
				cached.Items[0].DeletionTimestamp = ptr.To(metav1.Now())
			}
			if scenario == "replaced" || scenario == "cached failed replaced" {
				replacement := pod("router", target.Name)
				replacement.UID = "replacement"
				require.NoError(t, live.Create(ctx, replacement))
				require.Zero(t, run().Status.RestartCount, "a live successor suppresses the stale trigger")
				cached = nil
				require.Zero(t, run().Status.RestartCount)
				require.Len(t, list(), 2)
				return
			}
			require.EqualValues(t, 1, run().Status.RestartCount)
			require.Empty(t, list(), "the surviving sibling must restart")
			cached = nil
			require.EqualValues(t, 1, run().Status.RestartCount)
		})
	}
}

func TestGangReplacementReconcile(t *testing.T) {
	for _, failDelete := range []bool{false, true} {
		t.Run(fmt.Sprintf("delete-fail-%t", failDelete), func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
				Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
				MaxGroupRestarts: ptr.To[int32](0),
			}
			revisions := revisioncontrol.NewRevisionControl()
			prev := ri.DeepCopy()
			prev.Spec.Components[0].Template.Spec.NodeName = "previous-node"
			old, err := revisions.NewRevision(prev, 1, new(int32))
			require.NoError(t, err)
			target, err := revisions.NewRevision(ri, 2, new(int32))
			require.NoError(t, err)
			old.Namespace, target.Namespace = ri.Namespace, ri.Namespace
			ri.Generation = 2
			ri.Status.CurrentRevision, ri.Status.UpdateRevision = old.Name, target.Name
			ri.Status.ObservedGeneration, ri.Status.LastReadyGeneration, ri.Status.LastPhaseCompleteGeneration = 1, 1, 1
			objects := make([]client.Object, 0, 3+len(ri.Spec.Components))
			objects = append(objects, ri, old, target)
			for _, component := range ri.Spec.Components {
				p := newReadinessTestPod(ri, component.Name)
				p.UID = types.UID(component.Name)
				p.Labels = map[string]string{
					constants.RoleInstanceNameLabelKey: ri.Name,
					constants.ComponentNameLabelKey:    component.Name,
					constants.ComponentIDLabelKey:      "0",
				}
				p.Status.Conditions = append(p.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
				instanceutil.WriteRevisionHash(p, old.Name)
				objects = append(objects, p)
			}
			scheme := readinessTestScheme(t)
			require.NoError(t, apps.AddToScheme(scheme))
			live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, &v1.Pod{}).WithObjects(objects...).
				WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(client.Object) []string { return []string{string(ri.UID)} }).Build()
			injected := stderrors.New("first DELETE failed")
			fail := failDelete
			var creates atomic.Int32
			c := interceptor.NewClient(live, interceptor.Funcs{
				Delete: func(ctx context.Context, b client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*v1.Pod); ok && fail {
						fail = false
						return injected
					}
					return b.Delete(ctx, obj, opts...)
				},
				Create: func(ctx context.Context, b client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*v1.Pod); !ok {
						return b.Create(ctx, obj, opts...)
					}
					if obj.GetUID() == "" {
						obj.SetUID(types.UID("new-" + obj.GetName()))
					}
					creates.Add(1)
					return b.Create(ctx, obj, opts...)
				},
			})
			recorder := record.NewFakeRecorder(100)
			r := &reconciler{Client: c, scheme: scheme, recorder: recorder, syncControl: synccontrol.New(c, live, recorder, nil), revisionControl: revisions, apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
			key := client.ObjectKeyFromObject(ri)
			t.Cleanup(func() { r.syncControl.ClearRestarting(ri) })
			list := func() []v1.Pod {
				l := &v1.PodList{}
				require.NoError(t, live.List(ctx, l))
				return l.Items
			}
			run := func(wantErr error) *workloadsv1alpha2.RoleInstance {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				require.ErrorIs(t, err, wantErr)
				got := &workloadsv1alpha2.RoleInstance{}
				require.NoError(t, live.Get(ctx, key, got))
				return got
			}
			setPodsReady := func() {
				for _, pod := range list() {
					p := &v1.Pod{}
					require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: pod.Name}, p))
					p.Status = v1.PodStatus{
						Phase: v1.PodRunning,
						Conditions: []v1.PodCondition{
							{Type: v1.PodReady, Status: v1.ConditionTrue},
							{Type: v1.ContainersReady, Status: v1.ConditionTrue},
						},
					}
					require.NoError(t, live.Status().Update(ctx, p))
				}
			}

			got := run(nil) // commit the selected identities into status
			require.NotNil(t, got.Status.GangReplacement)
			require.Equal(t, workloadsv1alpha2.GangReplacementPhaseDeleting, got.Status.GangReplacement.Phase)
			require.Len(t, got.Status.GangReplacement.Members, 2)
			require.Zero(t, creates.Load(), "no create before the delete phase finishes")

			if failDelete {
				run(injected)
			}
			for i := 0; i < 3 && len(list()) > 0; i++ {
				run(nil)
			}
			require.Empty(t, list())
			require.Zero(t, creates.Load())
			run(nil) // transition to Creating and create replacements
			if creates.Load() == 0 {
				run(nil)
			}
			require.EqualValues(t, 2, creates.Load())
			setPodsReady()
			for i := 0; i < 3; i++ {
				got = run(nil)
				if got.Status.GangReplacement == nil && got.Status.CurrentRevision == target.Name {
					break
				}
			}
			require.Nil(t, got.Status.GangReplacement)
			require.Equal(t, target.Name, got.Status.CurrentRevision)
			require.Equal(t, target.Name, got.Status.UpdateRevision)
			pods := list()
			require.Len(t, pods, 2)
			for i := range pods {
				require.True(t, instanceutil.EqualToRevisionHash("", &pods[i], target.Name))
			}
			require.Zero(t, got.Status.RestartCount)
			require.Zero(t, got.Status.GroupRestartCount)
			require.False(t, got.Status.RestartBudgetExhausted)

			// A genuine loss after the update converged still exhausts the zero budget.
			p := &v1.Pod{}
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(&pods[0]), p))
			p.Status.Phase = v1.PodFailed
			require.NoError(t, live.Status().Update(ctx, p))
			require.True(t, run(nil).Status.RestartBudgetExhausted)
		})
	}
}

// TestGangReplacementArmedConvergedRepair covers N4: an armed, already
// converged status with a known older member commits a gang replacement; the
// durable Creating phase keeps the zero budget intact through the drain/refill
// gap, and a later real loss still exhausts the budget.
func TestGangReplacementArmedConvergedRepair(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		MaxGroupRestarts: ptr.To[int32](0),
	}
	revisions := revisioncontrol.NewRevisionControl()
	prev := ri.DeepCopy()
	prev.Spec.Components[0].Template.Spec.NodeName = "previous-node"
	old, err := revisions.NewRevision(prev, 1, new(int32))
	require.NoError(t, err)
	target, err := revisions.NewRevision(ri, 2, new(int32))
	require.NoError(t, err)
	old.Namespace, target.Namespace = ri.Namespace, ri.Namespace
	ri.Generation = 1
	ri.Status.CurrentRevision, ri.Status.UpdateRevision = target.Name, target.Name
	ri.Status.ObservedGeneration, ri.Status.LastReadyGeneration, ri.Status.LastPhaseCompleteGeneration = 1, 1, 1
	objects := make([]client.Object, 0, 3+len(ri.Spec.Components))
	objects = append(objects, ri, old, target)
	for i, component := range ri.Spec.Components {
		p := newReadinessTestPod(ri, component.Name)
		p.UID = types.UID(component.Name)
		p.Labels = map[string]string{
			constants.RoleInstanceNameLabelKey: ri.Name,
			constants.ComponentNameLabelKey:    component.Name,
			constants.ComponentIDLabelKey:      "0",
		}
		p.Status.Conditions = append(p.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
		if i == 0 {
			instanceutil.WriteRevisionHash(p, target.Name)
		} else {
			instanceutil.WriteRevisionHash(p, old.Name)
		}
		objects = append(objects, p)
	}
	scheme := readinessTestScheme(t)
	require.NoError(t, apps.AddToScheme(scheme))
	live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, &v1.Pod{}).WithObjects(objects...).
		WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(client.Object) []string { return []string{string(ri.UID)} }).Build()
	var creates atomic.Int32
	c := interceptor.NewClient(live, interceptor.Funcs{
		Create: func(ctx context.Context, b client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return b.Create(ctx, obj, opts...)
			}
			obj.SetUID(types.UID("new-" + obj.GetName()))
			creates.Add(1)
			return b.Create(ctx, obj, opts...)
		},
	})
	newReconciler := func() *reconciler {
		recorder := record.NewFakeRecorder(100)
		return &reconciler{Client: c, scheme: scheme, recorder: recorder, syncControl: synccontrol.New(c, live, recorder, nil), revisionControl: revisions, apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
	}
	r := newReconciler()
	key := client.ObjectKeyFromObject(ri)
	t.Cleanup(func() { r.syncControl.ClearRestarting(ri) })
	run := func() *workloadsv1alpha2.RoleInstance {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		require.NoError(t, err)
		got := &workloadsv1alpha2.RoleInstance{}
		require.NoError(t, live.Get(ctx, key, got))
		return got
	}
	list := func() []v1.Pod {
		l := &v1.PodList{}
		require.NoError(t, live.List(ctx, l))
		return l.Items
	}

	got := run() // commit replacement; budget must stay untouched
	require.NotNil(t, got.Status.GangReplacement)
	require.Equal(t, workloadsv1alpha2.GangReplacementPhaseDeleting, got.Status.GangReplacement.Phase)
	require.False(t, got.Status.RestartBudgetExhausted)

	run() // drain both selected Pods
	require.Empty(t, list())
	// A cold restart after the drain resumes from the durable Creating phase;
	// refill must not exhaust the zero budget.
	r = newReconciler()
	got = run()
	require.NotNil(t, got.Status.GangReplacement)
	require.Equal(t, workloadsv1alpha2.GangReplacementPhaseCreating, got.Status.GangReplacement.Phase)
	require.False(t, got.Status.RestartBudgetExhausted)
	for i := 0; i < 3 && creates.Load() < 2; i++ {
		got = run()
	}
	require.EqualValues(t, 2, creates.Load(), "both replacements are created")
	require.False(t, got.Status.RestartBudgetExhausted)
	for i := 0; i < 2 && got.Status.GangReplacement != nil; i++ {
		got = run()
	}
	require.Nil(t, got.Status.GangReplacement)
	require.False(t, got.Status.RestartBudgetExhausted)
	require.Len(t, list(), 2)

	// A subsequent real loss exhausts the zero budget.
	pods := list()
	p := &v1.Pod{}
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(&pods[0]), p))
	p.Status.Phase = v1.PodFailed
	require.NoError(t, live.Status().Update(ctx, p))
	require.True(t, run().Status.RestartBudgetExhausted)
}

// TestGangDeletionTerminatingMemberDoesNotSpendBudget covers a stale RI
// snapshot while a selected member is held Terminating: the planned deletion
// must not spend the zero restart budget.
func TestGangDeletionTerminatingMemberDoesNotSpendBudget(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		MaxGroupRestarts: ptr.To[int32](0),
	}
	revisions := revisioncontrol.NewRevisionControl()
	prev := ri.DeepCopy()
	prev.Spec.Components[0].Template.Spec.NodeName = "previous-node"
	old, err := revisions.NewRevision(prev, 1, new(int32))
	require.NoError(t, err)
	target, err := revisions.NewRevision(ri, 2, new(int32))
	require.NoError(t, err)
	old.Namespace, target.Namespace = ri.Namespace, ri.Namespace
	ri.Generation = 2
	ri.Status.CurrentRevision, ri.Status.UpdateRevision = old.Name, target.Name
	ri.Status.ObservedGeneration, ri.Status.LastReadyGeneration, ri.Status.LastPhaseCompleteGeneration = 1, 1, 1
	objects := make([]client.Object, 0, 3+len(ri.Spec.Components))
	objects = append(objects, ri, old, target)
	pods := make([]*v1.Pod, 0, len(ri.Spec.Components))
	for _, component := range ri.Spec.Components {
		p := newReadinessTestPod(ri, component.Name)
		p.UID = types.UID(component.Name)
		p.Labels = map[string]string{
			constants.RoleInstanceNameLabelKey: ri.Name,
			constants.ComponentNameLabelKey:    component.Name,
			constants.ComponentIDLabelKey:      "0",
		}
		p.Status.Conditions = append(p.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
		instanceutil.WriteRevisionHash(p, old.Name)
		pods = append(pods, p)
		objects = append(objects, p)
	}
	scheme := readinessTestScheme(t)
	require.NoError(t, apps.AddToScheme(scheme))
	live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, &v1.Pod{}).WithObjects(objects...).
		WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(client.Object) []string { return []string{string(ri.UID)} }).Build()
	var stale atomic.Bool
	var creates atomic.Int32
	c := interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, b client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if x, ok := o.(*workloadsv1alpha2.RoleInstance); ok && stale.Swap(false) {
				ri.DeepCopyInto(x)
				return nil
			}
			return b.Get(ctx, k, o, opts...)
		},
		Create: func(ctx context.Context, b client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return b.Create(ctx, obj, opts...)
			}
			obj.SetUID(types.UID("new-" + obj.GetName()))
			creates.Add(1)
			return b.Create(ctx, obj, opts...)
		},
	})
	recorder := record.NewFakeRecorder(100)
	r := &reconciler{Client: c, scheme: scheme, recorder: recorder, syncControl: synccontrol.New(c, live, recorder, nil), revisionControl: revisions, apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
	key := client.ObjectKeyFromObject(ri)
	t.Cleanup(func() { r.syncControl.ClearRestarting(ri) })
	run := func() *workloadsv1alpha2.RoleInstance {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		require.NoError(t, err)
		got := &workloadsv1alpha2.RoleInstance{}
		require.NoError(t, live.Get(ctx, key, got))
		return got
	}

	run() // commit plan
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(pods[0]), pods[0]))
	pods[0].Finalizers = []string{"test.rbg.io/hold"}
	require.NoError(t, live.Update(ctx, pods[0]))
	require.NoError(t, live.Delete(ctx, pods[0]))
	run() // delete: pod[1] deleted, pod[0] held Terminating
	stale.Store(true)
	got := run() // stale RI snapshot without the plan must still not spend budget
	require.False(t, got.Status.RestartBudgetExhausted)
	require.Zero(t, got.Status.RestartCount)
	require.Zero(t, got.Status.GroupRestartCount)
	require.Zero(t, creates.Load())
	held := &v1.Pod{}
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(pods[0]), held))
	require.NotNil(t, held.DeletionTimestamp)
	held.Finalizers = nil
	require.NoError(t, live.Update(ctx, held))
	for i := 0; i < 3; i++ {
		got = run()
		if creates.Load() == 2 && got.Status.GangReplacement == nil {
			break
		}
	}
	require.EqualValues(t, 2, creates.Load())
	require.False(t, got.Status.RestartBudgetExhausted)
	require.Zero(t, got.Status.RestartCount)
	require.Zero(t, got.Status.GroupRestartCount)
}

func TestGangRollbackWithFailedDelete(t *testing.T) {
	for _, policy := range []workloadsv1alpha2.RoleInstanceUpdatePolicyType{
		workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
		workloadsv1alpha2.RoleInstanceUpdatePolicyInPlaceIfPossible,
	} {
		t.Run(string(policy), func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: policy}
			revisions := revisioncontrol.NewRevisionControl()
			a, err := revisions.NewRevision(ri, 1, new(int32))
			require.NoError(t, err)
			a.Namespace = ri.Namespace
			ri.Status.CurrentRevision, ri.Status.UpdateRevision = a.Name, a.Name
			ri.Status.ObservedGeneration = 1
			ri.Status.LastReadyGeneration = 1
			ri.Status.LastPhaseCompleteGeneration = 1
			ri.Generation = 2
			ri.Spec.Components[0].Template.Annotations = map[string]string{"version": "B"}
			ri.Spec.Components[0].Template.Spec.NodeName = "node-b"
			objects := make([]client.Object, 0, 2+len(ri.Spec.Components))
			objects = append(objects, ri, a)
			for _, component := range ri.Spec.Components {
				p := newReadinessTestPod(ri, component.Name)
				p.UID = types.UID(component.Name)
				p.Labels = map[string]string{constants.RoleInstanceNameLabelKey: ri.Name, constants.ComponentNameLabelKey: component.Name, constants.ComponentIDLabelKey: "0"}
				p.Status.Conditions = append(p.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
				instanceutil.WriteRevisionHash(p, a.Name)
				objects = append(objects, p)
			}
			scheme := readinessTestScheme(t)
			require.NoError(t, apps.AddToScheme(scheme))
			live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, &v1.Pod{}).WithObjects(objects...).
				WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(client.Object) []string { return []string{string(ri.UID)} }).Build()
			injected := stderrors.New("first DELETE failed")
			var cachedPods *v1.PodList
			c := interceptor.NewClient(live, interceptor.Funcs{
				Delete: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*v1.Pod); ok {
						return injected
					}
					return base.Delete(ctx, obj, opts...)
				},
				List: func(ctx context.Context, base client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
					if pods, ok := l.(*v1.PodList); ok && cachedPods != nil {
						cachedPods.DeepCopyInto(pods)
						return nil
					}
					return base.List(ctx, l, opts...)
				},
			})
			recorder := record.NewFakeRecorder(50)
			r := &reconciler{Client: c, scheme: scheme, recorder: recorder, syncControl: synccontrol.New(c, live, recorder, nil),
				revisionControl: revisions, apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
			key := client.ObjectKeyFromObject(ri)
			run := func(wantErr error) *workloadsv1alpha2.RoleInstance {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				require.ErrorIs(t, err, wantErr)
				got := &workloadsv1alpha2.RoleInstance{}
				require.NoError(t, live.Get(ctx, key, got))
				return got
			}
			run(nil)      // commit the A -> B replacement plan in status
			run(injected) // first DELETE fails
			rollback := run(injected)
			rollback.Spec.Components[0].Template.Annotations = nil
			rollback.Spec.Components[0].Template.Spec.NodeName = ""
			rollback.Generation++
			require.NoError(t, live.Update(ctx, rollback))
			// A stale Pod cache (still showing unmarked, Ready A Pods) must not let
			// the pending plan report completion or advance the latch.
			cachedPods = &v1.PodList{}
			require.NoError(t, live.List(ctx, cachedPods))
			for i := 0; i < 2; i++ {
				got := run(injected)
				require.Equal(t, a.Name, got.Status.UpdateRevision)
				require.NotEqual(t, a.Name, got.Status.CurrentRevision)
				require.EqualValues(t, 1, got.Status.LastPhaseCompleteGeneration,
					"the pending replacement keeps the phase latch at the previous generation")
				require.Equal(t, workloadsv1alpha2.RoleInstancePhaseUpdating, got.Status.Phase)
				require.Len(t, got.Status.ComponentStatuses, 2)
				for _, component := range got.Status.ComponentStatuses {
					require.EqualValues(t, 1, component.ReadyReplicas)
					require.Zero(t, component.UpdatedReplicas)
					require.Zero(t, component.UpdatedReadyReplicas)
				}
			}

			cachedPods = nil
			pods := &v1.PodList{}
			require.NoError(t, live.List(ctx, pods))
			require.Len(t, pods.Items, 2)
			for i := range pods.Items {
				p := &pods.Items[i]
				require.NoError(t, live.Delete(ctx, p))
				p.UID = "new-" + p.UID
				p.ResourceVersion = ""
				require.NoError(t, live.Create(ctx, p))
				updated := &v1.Pod{}
				require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(p), updated))
				updated.Status = v1.PodStatus{
					Phase: v1.PodRunning,
					Conditions: []v1.PodCondition{
						{Type: v1.PodReady, Status: v1.ConditionTrue},
						{Type: v1.ContainersReady, Status: v1.ConditionTrue},
					},
				}
				require.NoError(t, live.Status().Update(ctx, updated))
			}
			done := run(nil)
			require.Equal(t, a.Name, done.Status.CurrentRevision)
			for _, component := range done.Status.ComponentStatuses {
				require.EqualValues(t, 1, component.UpdatedReplicas)
				require.EqualValues(t, 1, component.UpdatedReadyReplicas)
			}
			converged := run(nil)
			require.EqualValues(t, rollback.Generation, converged.Status.LastPhaseCompleteGeneration)
			settled := run(nil)
			require.Equal(t, workloadsv1alpha2.RoleInstancePhaseRunning, settled.Status.Phase)
		})
	}
}

func TestRecreatePodRollbackRechecksDelayedMembers(t *testing.T) {
	for _, ordered := range []bool{false, true} {
		name := "parallel delayed ADD"
		if ordered {
			name = "ordered delayed Ready"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			ri.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
				Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
				ActivateAfter:    workloadsv1alpha2.RestartPolicyActivateAfterCreated,
				MaxGroupRestarts: ptr.To[int32](0),
			}
			if ordered {
				ri.Spec.Components[1].Template.Annotations = map[string]string{"rolebasedgroup.workloads.x-k8s.io/component-depends-on": `{"startAfter":["router"]}`}
			}

			// C -> A -> B -> A. Neither A nor B finished, so C is still current.
			revisions := revisioncontrol.NewRevisionControl()
			ri.Spec.Components[0].Template.Annotations = map[string]string{"version": "C"}
			current, err := revisions.NewRevision(ri, 1, new(int32))
			require.NoError(t, err)
			ri.Spec.Components[0].Template.Annotations = map[string]string{"version": "A"}
			target, err := revisions.NewRevision(ri, 2, new(int32))
			require.NoError(t, err)
			current.Namespace, target.Namespace = ri.Namespace, ri.Namespace
			ri.Generation, ri.Status.ObservedGeneration = 4, 3
			ri.Status.CurrentRevision, ri.Status.UpdateRevision = current.Name, "B"
			member := func(component string) *v1.Pod {
				pod := newReadinessTestPod(ri, component)
				pod.Status.Conditions = append(pod.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
				pod.UID = types.UID(component)
				pod.Labels = map[string]string{constants.RoleInstanceNameLabelKey: ri.Name, constants.ComponentNameLabelKey: component, constants.ComponentIDLabelKey: "0"}
				instanceutil.WriteRevisionHash(pod, target.Name)
				return pod
			}
			router, sidecar := member("router"), member("sidecar")
			router.Finalizers = []string{"test.rbg.io/hold"}
			scheme := readinessTestScheme(t)
			require.NoError(t, apps.AddToScheme(scheme))
			live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, router).WithObjects(ri, current, target, router).
				WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(client.Object) []string { return []string{string(ri.UID)} }).Build()
			cached := &v1.PodList{Items: []v1.Pod{*router.DeepCopy()}}
			if ordered {
				cached.Items[0].Status.Conditions = nil
				unready := router.DeepCopy()
				unready.Status.Conditions = nil
				require.NoError(t, live.Status().Update(ctx, unready))
			} else {
				require.NoError(t, live.Create(ctx, sidecar))
				require.NoError(t, live.Delete(ctx, router))
			}
			// Only Pod reads lag. Writes (including a duplicate create) hit the API.
			c := interceptor.NewClient(live, interceptor.Funcs{
				List: func(ctx context.Context, base client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if pods, ok := list.(*v1.PodList); ok && cached != nil {
						cached.DeepCopyInto(pods)
						return nil
					}
					return base.List(ctx, list, opts...)
				},
				Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*v1.Pod); ok && cached != nil && len(cached.Items) == 1 && key.Name == sidecar.Name {
						return apierrors.NewNotFound(v1.Resource("pods"), key.Name)
					}
					return base.Get(ctx, key, obj, opts...)
				},
			})
			recorder := record.NewFakeRecorder(30)
			control := synccontrol.New(c, live, recorder, nil)
			t.Cleanup(func() { control.ClearRestarting(ri) })
			r := &reconciler{Client: c, scheme: scheme, recorder: recorder, syncControl: control, revisionControl: revisions,
				apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
			key := client.ObjectKeyFromObject(ri)
			run := func() (reconcile.Result, error) {
				return r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			}
			status := func() workloadsv1alpha2.RoleInstanceStatus {
				got := &workloadsv1alpha2.RoleInstance{}
				require.NoError(t, live.Get(ctx, key, got))
				return got.Status
			}
			_, err = run()
			if ordered {
				require.NoError(t, err)
				// The informer sees a transient Ready event after the live Pod lost readiness.
				cached.Items[0].Status = router.Status
			} else {
				require.ErrorContains(t, err, "already exists")
				// The sidecar ADD arrives before the router DELETE.
				cached.Items = append(cached.Items, *sidecar.DeepCopy())
			}
			before := status()
			require.Equal(t, ri.Generation, before.ObservedGeneration)
			require.Equal(t, current.Name, before.CurrentRevision)
			require.Equal(t, target.Name, before.UpdateRevision)

			result, err := run()
			require.NoError(t, err)
			if ordered {
				require.True(t, apierrors.IsNotFound(live.Get(ctx, client.ObjectKeyFromObject(sidecar), &v1.Pod{})))
			}
			assert.Equal(t, current.Name, status().CurrentRevision)
			assert.Positive(t, result.RequeueAfter)

			// Deliver the actual Pod state. The rollout deletion must not be
			// charged to the zero restart budget.
			cached = nil
			_, err = run()
			require.NoError(t, err)
			require.False(t, status().RestartBudgetExhausted)

			// A confirmed replacement or a genuinely ready prerequisite must
			// still let the rollout progress.
			fresh := &v1.Pod{}
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(router), fresh))
			if ordered {
				fresh.Status = router.Status
				require.NoError(t, live.Status().Update(ctx, fresh))
			} else {
				fresh.Finalizers = nil
				require.NoError(t, live.Update(ctx, fresh))
				replacement := member("router")
				replacement.UID = "replacement"
				require.NoError(t, live.Create(ctx, replacement))
			}
			_, err = run()
			require.NoError(t, err)
			if ordered {
				require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(sidecar), &v1.Pod{}))
			} else {
				require.Equal(t, target.Name, status().CurrentRevision)
			}
			require.False(t, status().RestartBudgetExhausted)
		})
	}
}

// TestGangReplacementDiscoversLivePlanThroughReconcile covers a cached RI that
// predates a committed Deleting plan: the selected member must drain before
// ordinary topology scaling can partially refill the missing slot.
func TestGangReplacementDiscoversLivePlanThroughReconcile(t *testing.T) {
	for _, staleCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("stale=%t", staleCache), func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			revisions := revisioncontrol.NewRevisionControl()
			a, err := revisions.NewRevision(ri, 1, new(int32))
			require.NoError(t, err)
			a.Namespace = ri.Namespace
			ri.Status.CurrentRevision, ri.Status.UpdateRevision = a.Name, a.Name
			ri.Status.ObservedGeneration, ri.Status.LastReadyGeneration, ri.Status.LastPhaseCompleteGeneration = 1, 1, 1
			pod := newReadinessTestPod(ri, "sidecar")
			pod.UID = "sidecar-uid"
			pod.Labels = map[string]string{constants.RoleInstanceNameLabelKey: ri.Name, constants.ComponentNameLabelKey: "sidecar", constants.ComponentIDLabelKey: "0"}
			pod.Status.Conditions = append(pod.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
			instanceutil.WriteRevisionHash(pod, a.Name)
			ri.Status.GangReplacement = &workloadsv1alpha2.GangReplacementStatus{
				Phase: workloadsv1alpha2.GangReplacementPhaseDeleting,
				Members: map[string]string{
					instanceutil.FormatComponentPodName(ri.Name, "router", 0, ri.GetRoleTemplateType()): "old-router-uid",
					pod.Name: string(pod.UID),
				},
			}
			cachedRI := ri.DeepCopy()
			cachedRI.Status.GangReplacement = nil
			scheme := readinessTestScheme(t)
			require.NoError(t, apps.AddToScheme(scheme))
			live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, &v1.Pod{}).WithObjects(ri, a, pod).
				WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(client.Object) []string { return []string{string(ri.UID)} }).Build()
			var stale atomic.Bool
			stale.Store(staleCache)
			var creates atomic.Int32
			c := interceptor.NewClient(live, interceptor.Funcs{
				Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*workloadsv1alpha2.RoleInstance); ok && stale.Swap(false) {
						cachedRI.DeepCopyInto(obj.(*workloadsv1alpha2.RoleInstance))
						return nil
					}
					return base.Get(ctx, key, obj, opts...)
				},
				Create: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*v1.Pod); ok {
						creates.Add(1)
						obj.SetUID(types.UID("new-" + obj.GetName()))
					}
					return base.Create(ctx, obj, opts...)
				},
			})
			recorder := record.NewFakeRecorder(50)
			r := &reconciler{Client: c, scheme: scheme, recorder: recorder, syncControl: synccontrol.New(c, live, recorder, nil),
				revisionControl: revisions, apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
			key := client.ObjectKeyFromObject(ri)
			t.Cleanup(func() { r.syncControl.ClearRestarting(ri) })

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			require.Zero(t, creates.Load(), "the selected sibling must drain before any refill")
			require.True(t, apierrors.IsNotFound(live.Get(ctx, client.ObjectKeyFromObject(pod), &v1.Pod{})),
				"the selected member must be deleted")
			got := &workloadsv1alpha2.RoleInstance{}
			require.NoError(t, live.Get(ctx, key, got))
			require.NotNil(t, got.Status.GangReplacement)
			require.Equal(t, workloadsv1alpha2.GangReplacementPhaseDeleting, got.Status.GangReplacement.Phase)
		})
	}
}

// TestGangRollbackWithGangDisabledConverges covers N5 through Reconcile: a
// committed plan keeps draining and recreating after a rollback that also
// removes the gang scheduling annotation.
func TestGangRollbackWithGangDisabledConverges(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	revisions := revisioncontrol.NewRevisionControl()
	a, err := revisions.NewRevision(ri, 1, new(int32))
	require.NoError(t, err)
	a.Namespace = ri.Namespace
	ri.Status.CurrentRevision, ri.Status.UpdateRevision = a.Name, a.Name
	ri.Status.ObservedGeneration, ri.Status.LastReadyGeneration, ri.Status.LastPhaseCompleteGeneration = 1, 1, 1
	ri.Generation = 2
	ri.Spec.Components[0].Template.Annotations = map[string]string{"version": "B"}
	ri.Spec.Components[0].Template.Spec.NodeName = "node-b"
	objects := make([]client.Object, 0, 2+len(ri.Spec.Components))
	objects = append(objects, ri, a)
	for _, component := range ri.Spec.Components {
		p := newReadinessTestPod(ri, component.Name)
		p.UID = types.UID(component.Name)
		p.Labels = map[string]string{constants.RoleInstanceNameLabelKey: ri.Name, constants.ComponentNameLabelKey: component.Name, constants.ComponentIDLabelKey: "0"}
		p.Status.Conditions = append(p.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
		instanceutil.WriteRevisionHash(p, a.Name)
		objects = append(objects, p)
	}
	scheme := readinessTestScheme(t)
	require.NoError(t, apps.AddToScheme(scheme))
	live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, &v1.Pod{}).WithObjects(objects...).
		WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(client.Object) []string { return []string{string(ri.UID)} }).Build()
	injected := stderrors.New("first DELETE failed")
	failDelete := true
	var creates atomic.Int32
	c := interceptor.NewClient(live, interceptor.Funcs{
		Delete: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*v1.Pod); ok && failDelete {
				failDelete = false
				return injected
			}
			return base.Delete(ctx, obj, opts...)
		},
		Create: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return base.Create(ctx, obj, opts...)
			}
			obj.SetUID(types.UID("new-" + obj.GetName()))
			creates.Add(1)
			return base.Create(ctx, obj, opts...)
		},
	})
	recorder := record.NewFakeRecorder(50)
	r := &reconciler{Client: c, scheme: scheme, recorder: recorder, syncControl: synccontrol.New(c, live, recorder, nil),
		revisionControl: revisions, apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
	key := client.ObjectKeyFromObject(ri)
	t.Cleanup(func() { r.syncControl.ClearRestarting(ri) })
	run := func(wantErr error) *workloadsv1alpha2.RoleInstance {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		require.ErrorIs(t, err, wantErr)
		got := &workloadsv1alpha2.RoleInstance{}
		require.NoError(t, live.Get(ctx, key, got))
		return got
	}
	setPodsReady := func() {
		l := &v1.PodList{}
		require.NoError(t, live.List(ctx, l))
		for i := range l.Items {
			p := l.Items[i].DeepCopy()
			p.Status = v1.PodStatus{Phase: v1.PodRunning, Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
				{Type: v1.ContainersReady, Status: v1.ConditionTrue},
			}}
			require.NoError(t, live.Status().Update(ctx, p))
		}
	}

	got := run(nil) // commit the A -> B replacement plan in status
	require.NotNil(t, got.Status.GangReplacement)
	got = run(injected) // first DELETE fails while the plan stays committed
	require.NotNil(t, got.Status.GangReplacement)
	require.Equal(t, workloadsv1alpha2.GangReplacementPhaseDeleting, got.Status.GangReplacement.Phase)

	rollback := got
	rollback.Spec.Components[0].Template.Annotations = nil
	rollback.Spec.Components[0].Template.Spec.NodeName = ""
	delete(rollback.Annotations, constants.RoleInstanceGangSchedulingAnnotationKey)
	rollback.Generation++
	require.NoError(t, live.Update(ctx, rollback))

	for i := 0; i < 4 && creates.Load() < 2; i++ {
		run(nil)
	}
	require.EqualValues(t, 2, creates.Load())
	setPodsReady()
	for i := 0; i < 6; i++ {
		got = run(nil)
		if got.Status.GangReplacement == nil && got.Status.CurrentRevision == a.Name && got.Status.Phase == workloadsv1alpha2.RoleInstancePhaseRunning {
			break
		}
	}
	require.Nil(t, got.Status.GangReplacement)
	require.Equal(t, a.Name, got.Status.CurrentRevision)
	require.Equal(t, workloadsv1alpha2.RoleInstancePhaseRunning, got.Status.Phase)
	require.EqualValues(t, rollback.Generation, got.Status.LastPhaseCompleteGeneration)
	l := &v1.PodList{}
	require.NoError(t, live.List(ctx, l))
	require.Len(t, l.Items, 2)
	for i := range l.Items {
		require.True(t, strings.HasPrefix(string(l.Items[i].UID), "new-"))
		require.True(t, instanceutil.EqualToRevisionHash("", &l.Items[i], a.Name))
	}
}

// TestGangTemplateDeleteLabelDoesNotTriggerReplacement covers N6 through
// Reconcile: a component template carrying the retired controller label must
// not start any replacement, and repeated reconciles keep stable UIDs.
func TestGangTemplateDeleteLabelDoesNotTriggerReplacement(t *testing.T) {
	ctx := context.Background()
	const label = "rbg.workloads.x-k8s.io/pod-gang-delete"
	ri := newReadinessTestInstance()
	ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	for i := range ri.Spec.Components {
		if ri.Spec.Components[i].Template.Labels == nil {
			ri.Spec.Components[i].Template.Labels = map[string]string{}
		}
		ri.Spec.Components[i].Template.Labels[label] = "true"
	}
	revisions := revisioncontrol.NewRevisionControl()
	a, err := revisions.NewRevision(ri, 1, new(int32))
	require.NoError(t, err)
	a.Namespace = ri.Namespace
	ri.Status.CurrentRevision, ri.Status.UpdateRevision = a.Name, a.Name
	ri.Status.ObservedGeneration, ri.Status.LastReadyGeneration, ri.Status.LastPhaseCompleteGeneration = 1, 1, 1
	objects := make([]client.Object, 0, 2+len(ri.Spec.Components))
	objects = append(objects, ri, a)
	for _, component := range ri.Spec.Components {
		p := newReadinessTestPod(ri, component.Name)
		p.UID = types.UID(component.Name)
		p.Labels = map[string]string{
			constants.RoleInstanceNameLabelKey: ri.Name,
			constants.ComponentNameLabelKey:    component.Name,
			constants.ComponentIDLabelKey:      "0",
			label:                              "true",
		}
		p.Status.Conditions = append(p.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
		instanceutil.WriteRevisionHash(p, a.Name)
		objects = append(objects, p)
	}
	scheme := readinessTestScheme(t)
	require.NoError(t, apps.AddToScheme(scheme))
	live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, &v1.Pod{}).WithObjects(objects...).
		WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(client.Object) []string { return []string{string(ri.UID)} }).Build()
	var creates, deletes atomic.Int32
	c := interceptor.NewClient(live, interceptor.Funcs{
		Delete: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*v1.Pod); ok {
				deletes.Add(1)
			}
			return base.Delete(ctx, obj, opts...)
		},
		Create: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); ok {
				obj.SetUID(types.UID("new-" + obj.GetName()))
				creates.Add(1)
			}
			return base.Create(ctx, obj, opts...)
		},
	})
	recorder := record.NewFakeRecorder(50)
	r := &reconciler{Client: c, scheme: scheme, recorder: recorder, syncControl: synccontrol.New(c, live, recorder, nil),
		revisionControl: revisions, apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
	key := client.ObjectKeyFromObject(ri)
	t.Cleanup(func() { r.syncControl.ClearRestarting(ri) })
	run := func() *workloadsv1alpha2.RoleInstance {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		require.NoError(t, err)
		got := &workloadsv1alpha2.RoleInstance{}
		require.NoError(t, live.Get(ctx, key, got))
		return got
	}
	list := func() []v1.Pod {
		l := &v1.PodList{}
		require.NoError(t, live.List(ctx, l))
		return l.Items
	}
	setPodsReady := func() {
		for i := range list() {
			p := &v1.Pod{}
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(&list()[i]), p))
			p.Status = v1.PodStatus{Phase: v1.PodRunning, Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
				{Type: v1.ContainersReady, Status: v1.ConditionTrue},
			}}
			require.NoError(t, live.Status().Update(ctx, p))
		}
	}

	initial := map[string]types.UID{}
	for i := range list() {
		initial[list()[i].Name] = list()[i].UID
	}
	for i := 0; i < 3; i++ {
		got := run()
		require.Nil(t, got.Status.GangReplacement)
	}
	require.Zero(t, creates.Load())
	require.Zero(t, deletes.Load())
	for name, uid := range initial {
		p := &v1.Pod{}
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: ri.Namespace, Name: name}, p))
		require.Equal(t, uid, p.UID)
	}

	// Update once; the replacement group inherits the template label and must
	// stay stable across repeated reconciles.
	liveRI := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, live.Get(ctx, key, liveRI))
	liveRI.Spec.Components[0].Template.Annotations = map[string]string{"version": "B"}
	liveRI.Spec.Components[0].Template.Spec.NodeName = "node-b"
	liveRI.Generation++
	require.NoError(t, live.Update(ctx, liveRI))
	for i := 0; i < 6 && creates.Load() < 2; i++ {
		run()
	}
	require.EqualValues(t, 2, creates.Load())
	setPodsReady()
	for i := 0; i < 4; i++ {
		if got := run(); got.Status.GangReplacement == nil {
			break
		}
	}
	refilled := list()
	require.Len(t, refilled, 2)
	uids := map[string]types.UID{}
	for i := range refilled {
		require.Equal(t, "true", refilled[i].Labels[label])
		require.True(t, strings.HasPrefix(string(refilled[i].UID), "new-"))
		uids[refilled[i].Name] = refilled[i].UID
	}
	created, deleted := creates.Load(), deletes.Load()
	for i := 0; i < 3; i++ {
		got := run()
		require.Nil(t, got.Status.GangReplacement)
	}
	require.Equal(t, created, creates.Load())
	require.Equal(t, deleted, deletes.Load())
	for name, uid := range uids {
		p := &v1.Pod{}
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: ri.Namespace, Name: name}, p))
		require.Equal(t, uid, p.UID)
	}
}

// TestGangReplacementCreatingDoesNotPromoteFromStaleCache covers N2/N4 while
// the plan is in Creating: a stale Pod snapshot showing a full target group
// must not promote CurrentRevision or latch completion while a replacement is
// still terminating and the live API has a missing slot.
func TestGangReplacementCreatingDoesNotPromoteFromStaleCache(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyInPlaceIfPossible}
	revisions := revisioncontrol.NewRevisionControl()
	prev := ri.DeepCopy()
	prev.Spec.Components[0].Template.Spec.NodeName = "previous-node"
	old, err := revisions.NewRevision(prev, 1, new(int32))
	require.NoError(t, err)
	target, err := revisions.NewRevision(ri, 2, new(int32))
	require.NoError(t, err)
	old.Namespace, target.Namespace = ri.Namespace, ri.Namespace
	ri.Generation = 2
	ri.Status.CurrentRevision, ri.Status.UpdateRevision = old.Name, target.Name
	ri.Status.ObservedGeneration, ri.Status.LastReadyGeneration, ri.Status.LastPhaseCompleteGeneration = 1, 1, 1
	objects := make([]client.Object, 0, 3+len(ri.Spec.Components))
	objects = append(objects, ri, old, target)
	for _, component := range ri.Spec.Components {
		p := newReadinessTestPod(ri, component.Name)
		p.UID = types.UID(component.Name)
		p.Labels = map[string]string{constants.RoleInstanceNameLabelKey: ri.Name, constants.ComponentNameLabelKey: component.Name, constants.ComponentIDLabelKey: "0"}
		p.Status.Conditions = append(p.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
		instanceutil.WriteRevisionHash(p, old.Name)
		objects = append(objects, p)
	}
	scheme := readinessTestScheme(t)
	require.NoError(t, apps.AddToScheme(scheme))
	live := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri, &v1.Pod{}).WithObjects(objects...).
		WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(client.Object) []string { return []string{string(ri.UID)} }).Build()
	var stalePods *v1.PodList
	var creates atomic.Int32
	c := interceptor.NewClient(live, interceptor.Funcs{
		List: func(ctx context.Context, base client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if pods, ok := l.(*v1.PodList); ok && stalePods != nil {
				stalePods.DeepCopyInto(pods)
				return nil
			}
			return base.List(ctx, l, opts...)
		},
		Create: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1.Pod); !ok {
				return base.Create(ctx, obj, opts...)
			}
			obj.SetUID(types.UID("new-" + obj.GetName()))
			creates.Add(1)
			return base.Create(ctx, obj, opts...)
		},
	})
	recorder := record.NewFakeRecorder(100)
	r := &reconciler{Client: c, scheme: scheme, recorder: recorder, syncControl: synccontrol.New(c, live, recorder, nil),
		revisionControl: revisions, apiReader: live, controllerHistory: historyutil.NewHistory(c), statusUpdater: newStatusUpdater(c, live), revisionEqualityCache: lru.New(32)}
	key := client.ObjectKeyFromObject(ri)
	t.Cleanup(func() { r.syncControl.ClearRestarting(ri) })
	run := func() *workloadsv1alpha2.RoleInstance {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		require.NoError(t, err)
		got := &workloadsv1alpha2.RoleInstance{}
		require.NoError(t, live.Get(ctx, key, got))
		return got
	}
	list := func() []v1.Pod {
		l := &v1.PodList{}
		require.NoError(t, live.List(ctx, l))
		return l.Items
	}
	setPodsReady := func() {
		for i := range list() {
			p := &v1.Pod{}
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(&list()[i]), p))
			p.Status = v1.PodStatus{Phase: v1.PodRunning, Conditions: []v1.PodCondition{
				{Type: v1.PodReady, Status: v1.ConditionTrue},
				{Type: v1.ContainersReady, Status: v1.ConditionTrue},
			}}
			require.NoError(t, live.Status().Update(ctx, p))
		}
	}

	got := run() // commit Deleting plan
	require.NotNil(t, got.Status.GangReplacement)
	run() // drain selected Pods
	require.Empty(t, list())
	for i := 0; i < 4 && creates.Load() < 2; i++ {
		got = run()
	}
	require.EqualValues(t, 2, creates.Load())
	require.NotNil(t, got.Status.GangReplacement)
	require.Equal(t, workloadsv1alpha2.GangReplacementPhaseCreating, got.Status.GangReplacement.Phase)
	setPodsReady()

	// The cache still shows both Ready target Pods; one is actually held
	// Terminating in the live API.
	stalePods = &v1.PodList{Items: make([]v1.Pod, 0, 2)}
	for _, pod := range list() {
		stalePods.Items = append(stalePods.Items, *pod.DeepCopy())
	}
	held := list()[0]
	liveHeld := &v1.Pod{}
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(&held), liveHeld))
	liveHeld.Finalizers = []string{"test.rbg.io/hold"}
	require.NoError(t, live.Update(ctx, liveHeld))
	require.NoError(t, live.Delete(ctx, liveHeld))

	got = run()
	require.NotNil(t, got.Status.GangReplacement)
	require.Equal(t, workloadsv1alpha2.GangReplacementPhaseCreating, got.Status.GangReplacement.Phase)
	require.NotEqual(t, target.Name, got.Status.CurrentRevision)
	require.EqualValues(t, 1, got.Status.LastPhaseCompleteGeneration)
	require.EqualValues(t, 1, got.Status.LastReadyGeneration)

	// Release the held Pod and converge.
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(&held), liveHeld))
	liveHeld.Finalizers = nil
	require.NoError(t, live.Update(ctx, liveHeld))
	stalePods = nil
	for i := 0; i < 6; i++ {
		got = run()
		setPodsReady()
		if got.Status.GangReplacement == nil && got.Status.CurrentRevision == target.Name &&
			got.Status.LastPhaseCompleteGeneration == ri.Generation {
			break
		}
	}
	require.Nil(t, got.Status.GangReplacement)
	require.Equal(t, target.Name, got.Status.CurrentRevision)
	require.EqualValues(t, ri.Generation, got.Status.LastPhaseCompleteGeneration)
	require.EqualValues(t, ri.Generation, got.Status.LastReadyGeneration)
	pods := list()
	require.Len(t, pods, 2)
	for i := range pods {
		require.True(t, instanceutil.EqualToRevisionHash("", &pods[i], target.Name))
	}
}
