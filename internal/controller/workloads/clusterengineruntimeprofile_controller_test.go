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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// controllerHarness builds the reference-tracking reconciler over a fake client
// with the status subresource enabled, plus a drained event recorder. The
// fake client does not maintain metadata.generation, so tests that need a
// generation drift set the field explicitly — the reconciler only reads it.
func controllerHarness(t *testing.T, objs ...client.Object) (
	*ClusterEngineRuntimeProfileReconciler, *record.FakeRecorder, client.WithWatch,
) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	// The label-convergence gate is process-global; every harness starts
	// unconverged so the backfill scan actually runs.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&workloadsv1alpha2.ClusterEngineRuntimeProfile{}).
		WithObjects(objs...).Build()
	recorder := record.NewFakeRecorder(32)
	return newProfileReconciler(c, recorder), recorder, c
}

func cerpFor(name string) *workloadsv1alpha2.ClusterEngineRuntimeProfile {
	return &workloadsv1alpha2.ClusterEngineRuntimeProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Generation: 1},
		Spec:       workloadsv1alpha2.ClusterEngineRuntimeProfileSpec{UpdateStrategy: "NoUpdate"},
	}
}

func controllerRBG(name, namespace, profileName string) *workloadsv1alpha2.RoleBasedGroup {
	return &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{{
			Name:           "worker",
			EngineRuntimes: []workloadsv1alpha2.EngineRuntime{{ProfileName: profileName}},
		}}},
	}
}

func controllerRBGSet(name, namespace, profileName string) *workloadsv1alpha2.RoleBasedGroupSet {
	return &workloadsv1alpha2.RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
			GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{{
					Name:           "worker",
					EngineRuntimes: []workloadsv1alpha2.EngineRuntime{{ProfileName: profileName}},
				}}},
			},
			RolloutStrategy: &workloadsv1alpha2.GroupSetRolloutStrategy{
				Type: workloadsv1alpha2.InPlaceUpdateStrategyType,
			},
		},
	}
}

func reconcileProfile(t *testing.T, ctx context.Context, r *ClusterEngineRuntimeProfileReconciler, name string) {
	t.Helper()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
	require.NoError(t, err)
}

func getProfile(t *testing.T, ctx context.Context, c client.Client, name string) *workloadsv1alpha2.ClusterEngineRuntimeProfile {
	t.Helper()
	profile := &workloadsv1alpha2.ClusterEngineRuntimeProfile{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: name}, profile))
	return profile
}

func frozenCondition(t *testing.T, profile *workloadsv1alpha2.ClusterEngineRuntimeProfile) *metav1.Condition {
	t.Helper()
	for i := range profile.Status.Conditions {
		if profile.Status.Conditions[i].Type == workloadsv1alpha2.FrozenConditionType {
			return &profile.Status.Conditions[i]
		}
	}
	return nil
}

func drainControllerEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case ev := <-recorder.Events:
			events = append(events, ev)
		default:
			return events
		}
	}
}

// TestClusterEngineRuntimeProfileTracking pins the KEP-531 reference
// tracking: the none-to-referenced transition records the baseline
// generation and the Frozen condition, the baseline never refreshes while
// referenced, a live generation drifting from it flips the condition's
// reason and fires the bypass-detection warning once (not per reconcile),
// and the last reference leaving restores the unreferenced shape — count
// zero, baseline cleared, condition gone.
func TestClusterEngineRuntimeProfileTracking(t *testing.T) {
	ctx := context.Background()

	t.Run("an unreferenced profile carries no tracking state", func(t *testing.T) {
		r, recorder, c := controllerHarness(t, cerpFor("ik"))
		reconcileProfile(t, ctx, r, "ik")
		profile := getProfile(t, ctx, c, "ik")
		assert.Equal(t, int32(0), profile.Status.ReferenceCount)
		assert.Equal(t, int64(0), profile.Status.ReferencedGeneration)
		assert.Nil(t, frozenCondition(t, profile))
		assert.Empty(t, drainControllerEvents(recorder))
	})

	t.Run("the none-to-referenced transition records the baseline and freezes", func(t *testing.T) {
		r, recorder, c := controllerHarness(t,
			cerpFor("ik"),
			controllerRBG("grp", "ns-a", "ik"),
			controllerRBG("grp-two", "ns-b", "ik"),
		)
		reconcileProfile(t, ctx, r, "ik")
		profile := getProfile(t, ctx, c, "ik")
		assert.Equal(t, int32(2), profile.Status.ReferenceCount)
		assert.Equal(t, int64(1), profile.Status.ReferencedGeneration,
			"the baseline records metadata.generation when the profile becomes referenced")
		cond := frozenCondition(t, profile)
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, workloadsv1alpha2.ReasonReferenced, cond.Reason)
		assert.Empty(t, drainControllerEvents(recorder), "a clean freeze is no bypass")
	})

	t.Run("generation drift flips the reason and warns once", func(t *testing.T) {
		r, recorder, c := controllerHarness(t,
			cerpFor("ik"),
			controllerRBG("grp", "ns-a", "ik"),
		)
		reconcileProfile(t, ctx, r, "ik")

		// a spec edit the webhook did not block: generation moves past the baseline
		profile := getProfile(t, ctx, c, "ik")
		profile.Generation = 2
		require.NoError(t, c.Update(ctx, profile))

		reconcileProfile(t, ctx, r, "ik")
		profile = getProfile(t, ctx, c, "ik")
		assert.Equal(t, int64(1), profile.Status.ReferencedGeneration,
			"the baseline never refreshes while referenced")
		cond := frozenCondition(t, profile)
		require.NotNil(t, cond)
		assert.Equal(t, workloadsv1alpha2.ReasonSpecChangedWhileReferenced, cond.Reason)
		events := drainControllerEvents(recorder)
		require.Len(t, events, 1, "the bypass warning fires once per drift")
		assert.Contains(t, events[0], ReasonEngineRuntimeProfileMutatedWhileReferenced)

		// the next reconcile re-observes the same drift and stays silent
		reconcileProfile(t, ctx, r, "ik")
		assert.Empty(t, drainControllerEvents(recorder),
			"the event is deduped on the condition's reason flip, not re-fired per reconcile")
	})

	t.Run("a new reference added to an already-frozen profile keeps the baseline", func(t *testing.T) {
		r, _, c := controllerHarness(t,
			cerpFor("ik"),
			controllerRBG("grp", "ns-a", "ik"),
		)
		reconcileProfile(t, ctx, r, "ik")

		profile := getProfile(t, ctx, c, "ik")
		profile.Generation = 3 // the profile drifted before this reference landed
		require.NoError(t, c.Update(ctx, profile))
		require.NoError(t, c.Create(ctx, controllerRBG("grp-two", "ns-b", "ik")))

		reconcileProfile(t, ctx, r, "ik")
		profile = getProfile(t, ctx, c, "ik")
		assert.Equal(t, int32(2), profile.Status.ReferenceCount)
		assert.Equal(t, int64(1), profile.Status.ReferencedGeneration,
			"a later reference never re-records the baseline")
	})

	t.Run("the last reference leaving clears the tracking state", func(t *testing.T) {
		r, _, c := controllerHarness(t,
			cerpFor("ik"),
			controllerRBG("grp", "ns-a", "ik"),
		)
		reconcileProfile(t, ctx, r, "ik")
		require.NoError(t, c.Delete(ctx, controllerRBG("grp", "ns-a", "ik")))
		reconcileProfile(t, ctx, r, "ik")
		profile := getProfile(t, ctx, c, "ik")
		assert.Equal(t, int32(0), profile.Status.ReferenceCount)
		assert.Equal(t, int64(0), profile.Status.ReferencedGeneration)
		assert.Nil(t, frozenCondition(t, profile))
	})

	t.Run("a profile mid-deletion is left alone", func(t *testing.T) {
		doomed := cerpFor("ik")
		now := metav1.Now()
		doomed.DeletionTimestamp = &now
		doomed.Finalizers = []string{"test.example.com/keep"} // the fake client refuses a deletionTimestamp without one
		r, recorder, c := controllerHarness(t, doomed)
		reconcileProfile(t, ctx, r, "ik")
		profile := getProfile(t, ctx, c, "ik")
		assert.Equal(t, int32(0), profile.Status.ReferenceCount,
			"tracking never races the delete")
		assert.Empty(t, drainControllerEvents(recorder))
	})
}

func withCachedProfile(c client.WithWatch, profile *workloadsv1alpha2.ClusterEngineRuntimeProfile) client.WithWatch {
	return interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if p, ok := obj.(*workloadsv1alpha2.ClusterEngineRuntimeProfile); ok && key.Name == profile.Name {
				profile.DeepCopyInto(p)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

func TestClusterEngineRuntimeProfileWaitsForStatusWrite(t *testing.T) {
	ctx := context.Background()
	profile := cerpFor("ik")
	group := controllerRBG("grp", "ns", profile.Name)
	r, _, c := controllerHarness(t, profile, group)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(profile)}
	before := getProfile(t, ctx, c, profile.Name)
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, result, "a successful write does not schedule a scan")
	written := getProfile(t, ctx, c, profile.Name)
	require.NotEqual(t, before.ResourceVersion, written.ResourceVersion)
	require.Equal(t, int32(1), written.Status.ReferenceCount)

	// The RBG informer sees the deletion before the profile informer sees count=1.
	require.NoError(t, c.Delete(ctx, group))
	lists := 0
	r.Client = interceptor.NewClient(withCachedProfile(c, before), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lists++
			return c.List(ctx, list, opts...)
		},
	})
	for range 2 {
		result, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter, "the delete must be retried even without a generation change")
	}
	require.Zero(t, lists, "skip reference scans while the profile cache is stale")
	require.Equal(t, written.ResourceVersion, getProfile(t, ctx, c, profile.Name).ResourceVersion)

	r.Client = c
	result, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, result)
	fresh := getProfile(t, ctx, c, profile.Name)
	assert.Zero(t, fresh.Status.ReferenceCount)
	assert.Zero(t, fresh.Status.ReferencedGeneration)
	assert.Nil(t, frozenCondition(t, fresh))

	// A later update can overtake the status event before the next reconcile.
	fresh.Labels = map[string]string{"tier": "gold"}
	require.NoError(t, c.Update(ctx, fresh))
	result, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Zero(t, result)
	assert.Equal(t, fresh.ResourceVersion, getProfile(t, ctx, c, profile.Name).ResourceVersion)
	_, pending := r.pendingStatusUIDs.Load(profile.Name)
	assert.False(t, pending)
}

func TestClusterEngineRuntimeProfileRepairsLabelsWhileWaitingForStatus(t *testing.T) {
	ctx := context.Background()
	for _, obj := range []client.Object{controllerRBG("rbg", "ns", "ik"), controllerRBGSet("rbgset", "ns", "ik")} {
		t.Run(obj.GetName(), func(t *testing.T) {
			t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
			profile := cerpFor("ik")
			obj.SetLabels(map[string]string{constants.HasEngineRuntimesLabelKey: constants.HasEngineRuntimesLabelValue})
			r, _, c := controllerHarness(t, profile, obj)
			before := getProfile(t, ctx, c, profile.Name)
			reconcileProfile(t, ctx, r, profile.Name)
			written := getProfile(t, ctx, c, profile.Name)
			require.Equal(t, int32(1), written.Status.ReferenceCount)

			// Removing the last reference without defaulting leaves the label behind.
			key := client.ObjectKeyFromObject(obj)
			require.NoError(t, c.Get(ctx, key, obj))
			old := obj.DeepCopyObject().(client.Object)
			handler := r.engineRuntimeProfileRequestsForRBG()
			switch group := obj.(type) {
			case *workloadsv1alpha2.RoleBasedGroup:
				group.Spec.Roles[0].EngineRuntimes = nil
			case *workloadsv1alpha2.RoleBasedGroupSet:
				group.Spec.GroupTemplate.Spec.Roles[0].EngineRuntimes = nil
				handler = r.engineRuntimeProfileRequestsForRBGSet()
			}
			require.NoError(t, c.Update(ctx, obj))
			q := newProfileRequestQueue(t)
			handler.Update(ctx, event.UpdateEvent{ObjectOld: old, ObjectNew: obj}, q)
			require.Equal(t, []string{profile.Name}, drainProfileRequests(q))
			require.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged())

			r.Client = withCachedProfile(c, before)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(profile)}
			result, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.Equal(t, written.ResourceVersion, getProfile(t, ctx, c, profile.Name).ResourceVersion)
			require.NoError(t, c.Get(ctx, key, obj))
			assert.NotContains(t, obj.GetLabels(), constants.HasEngineRuntimesLabelKey)

			// The profile can disappear before the retry gets a chance to repair the label.
			r.Client = c
			require.NoError(t, c.Delete(ctx, written))
			result, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Zero(t, result)
			assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged())
		})
	}
}

func TestClusterEngineRuntimeProfileBackfillRetriesWhileWaitingForStatus(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	profile := cerpFor("ik")
	r, _, c := controllerHarness(t, profile, controllerRBG("grp", "ns", profile.Name))
	before := getProfile(t, ctx, c, profile.Name)
	reconcileProfile(t, ctx, r, profile.Name)
	workloadsv1alpha2.MarkEngineRuntimeLabelDrift()

	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(profile)}
	listErr := errors.New("label scan failed")
	r.Client = interceptor.NewClient(withCachedProfile(c, before), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if listErr != nil {
				return listErr
			}
			// Invalidate this scan so label repair requests an earlier retry.
			workloadsv1alpha2.MarkEngineRuntimeLabelDrift()
			return c.List(ctx, list, opts...)
		},
	})
	result, err := r.Reconcile(ctx, req)
	require.ErrorIs(t, err, listErr)
	require.Zero(t, result)

	listErr = nil
	result, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, engineRuntimeLabelDriftRescanAfter, result.RequeueAfter)
}

func TestClusterEngineRuntimeProfileForgetsOldStatusWrite(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"deleted", "terminating", "replaced"} {
		t.Run(scenario, func(t *testing.T) {
			profile := cerpFor("ik")
			if scenario == "terminating" {
				profile.Finalizers = []string{"test.example.com/keep"}
			}
			r, _, c := controllerHarness(t, profile, controllerRBG("grp", "ns", profile.Name))
			before := getProfile(t, ctx, c, profile.Name)
			reconcileProfile(t, ctx, r, profile.Name)
			satisfied, _ := r.statusExpectations.IsSatisfied(before)
			require.False(t, satisfied)
			require.NoError(t, c.Delete(ctx, profile))
			if scenario == "replaced" {
				replacement := cerpFor(profile.Name)
				replacement.UID = "replacement"
				require.NoError(t, c.Create(ctx, replacement))
			}

			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(profile)})
			require.NoError(t, err)
			assert.Zero(t, result)
			satisfied, _ = r.statusExpectations.IsSatisfied(before)
			assert.True(t, satisfied, "the old UID must be forgotten")
			uid, pending := r.pendingStatusUIDs.Load(profile.Name)
			if scenario == "replaced" {
				assert.Equal(t, types.UID("replacement"), uid)
				assert.Equal(t, int32(1), getProfile(t, ctx, c, profile.Name).Status.ReferenceCount)
			} else {
				assert.False(t, pending)
			}
		})
	}
}

func TestClusterEngineRuntimeProfileFailedWriteDoesNotBlockRetry(t *testing.T) {
	ctx := context.Background()
	profile := cerpFor("ik")
	r, _, c := controllerHarness(t, profile, controllerRBG("grp", "ns", profile.Name))
	writeErr := errors.New("status write failed")
	r.Client = interceptor.NewClient(c, interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return writeErr
		},
	})
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(profile)}
	_, err := r.Reconcile(ctx, req)
	require.ErrorIs(t, err, writeErr)
	_, pending := r.pendingStatusUIDs.Load(profile.Name)
	require.False(t, pending)
	r.Client = c
	reconcileProfile(t, ctx, r, profile.Name)
	assert.Equal(t, int32(1), getProfile(t, ctx, c, profile.Name).Status.ReferenceCount)
}

// TestProfilesReferencedBy pins the spec-to-request mapping used by the real
// watch handlers: profiles are deduped, blank names are skipped, and order is
// preserved.
func TestProfilesReferencedBy(t *testing.T) {
	spec := workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{
		{Name: "a", EngineRuntimes: []workloadsv1alpha2.EngineRuntime{
			{ProfileName: "ik"}, {ProfileName: "ik"}, {ProfileName: "torch"},
		}},
		{Name: "b", EngineRuntimes: []workloadsv1alpha2.EngineRuntime{{ProfileName: ""}}},
	}}

	requests := profilesReferencedBy(&spec)
	names := make([]string, len(requests))
	for i := range requests {
		names[i] = requests[i].Name
	}
	assert.Equal(t, []string{"ik", "torch"}, names,
		"deduped, blank profile names skipped, order preserved")
	assert.Empty(t, profilesReferencedBy(&workloadsv1alpha2.RoleBasedGroupSpec{}))
}

func TestEngineRuntimeLabelOrGenerationChanged(t *testing.T) {
	t.Run("RoleBasedGroup", func(t *testing.T) {
		base := controllerRBG("grp", "ns-a", "ik")
		base.Generation = 1
		base.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: constants.HasEngineRuntimesLabelValue}

		generationChanged := base.DeepCopy()
		generationChanged.Generation = 2

		statusOnly := base.DeepCopy()
		statusOnly.Status.ObservedGeneration = 1

		labelOnly := base.DeepCopy()
		delete(labelOnly.Labels, constants.HasEngineRuntimesLabelKey)

		tests := []struct {
			name string
			old  *workloadsv1alpha2.RoleBasedGroup
			new  *workloadsv1alpha2.RoleBasedGroup
			want bool
		}{
			{name: "generation change", old: base, new: generationChanged, want: true},
			{name: "status-only change", old: base, new: statusOnly, want: false},
			{name: "label-only change", old: base, new: labelOnly, want: true},
			{name: "no material change", old: base, new: base.DeepCopy(), want: false},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				got := engineRuntimeLabelOrGenerationChanged().Update(event.UpdateEvent{
					ObjectOld: test.old,
					ObjectNew: test.new,
				})
				assert.Equal(t, test.want, got)
			})
		}
	})

	t.Run("RoleBasedGroupSet", func(t *testing.T) {
		base := controllerRBGSet("set", "ns-a", "ik")
		base.Generation = 1
		base.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: constants.HasEngineRuntimesLabelValue}

		generationChanged := base.DeepCopy()
		generationChanged.Generation = 2

		statusOnly := base.DeepCopy()
		statusOnly.Status.ReadyReplicas = 1

		labelOnly := base.DeepCopy()
		delete(labelOnly.Labels, constants.HasEngineRuntimesLabelKey)

		tests := []struct {
			name string
			old  *workloadsv1alpha2.RoleBasedGroupSet
			new  *workloadsv1alpha2.RoleBasedGroupSet
			want bool
		}{
			{name: "generation change", old: base, new: generationChanged, want: true},
			{name: "status-only change", old: base, new: statusOnly, want: false},
			{name: "label-only change", old: base, new: labelOnly, want: true},
			{name: "no material change", old: base, new: base.DeepCopy(), want: false},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				got := engineRuntimeLabelOrGenerationChanged().Update(event.UpdateEvent{
					ObjectOld: test.old,
					ObjectNew: test.new,
				})
				assert.Equal(t, test.want, got)
			})
		}
	})
}

// The RoleBasedGroup watch handlers that SetupWithManager wires.
func TestEngineRuntimeProfileWatchHandlersForRBG(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{}
	h := r.engineRuntimeProfileRequestsForRBG()
	group := func(profile string, labeled bool) *workloadsv1alpha2.RoleBasedGroup {
		obj := controllerRBG("grp", "ns-a", profile)
		obj.UID = "grp-uid"
		if labeled {
			obj.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: constants.HasEngineRuntimesLabelValue}
		}
		return obj
	}
	noRefs := func(labeled bool) *workloadsv1alpha2.RoleBasedGroup {
		obj := group("", false)
		obj.Spec.Roles[0].EngineRuntimes = nil
		if labeled {
			obj.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: constants.HasEngineRuntimesLabelValue}
		}
		return obj
	}

	// The backfill's own patch: only the old object lacks the label.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	q := newProfileRequestQueue(t)
	h.Update(ctx, event.UpdateEvent{ObjectOld: group("ik", false), ObjectNew: group("ik", true)}, q)
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"the backfill's own patch must not mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// A write that skipped the defaulter strips the label and moves the reference.
	q = newProfileRequestQueue(t)
	h.Update(ctx, event.UpdateEvent{ObjectOld: group("ik", true), ObjectNew: group("ik-v2", false)}, q)
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"an unlabeled referencing object must mark drift")
	assert.Equal(t, []string{"ik", "ik-v2"}, drainProfileRequests(q),
		"both the old and the new profile must be reconciled")

	// A label-only update still passes the watch predicate and reaches the handler.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	labelOnly := event.UpdateEvent{ObjectOld: group("ik", true), ObjectNew: group("ik", false)}
	assert.True(t, engineRuntimeLabelOrGenerationChanged().Update(labelOnly),
		"a label-only update must pass the watch predicate")
	q = newProfileRequestQueue(t)
	h.Update(ctx, labelOnly, q)
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"an unlabeled referencing object must mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// A stale label on an object with no profile references is the scanner's
	// responsibility; the controller must not mark drift or enqueue a profile.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	staleLabel := event.UpdateEvent{ObjectOld: noRefs(false), ObjectNew: noRefs(true)}
	assert.True(t, engineRuntimeLabelOrGenerationChanged().Update(staleLabel),
		"a label-only update must pass the watch predicate")
	q = newProfileRequestQueue(t)
	h.Update(ctx, staleLabel, q)
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"a no-reference stale label must not mark controller drift")
	assert.Empty(t, drainProfileRequests(q))

	// Removing the last profile reference leaves a stale label; the controller
	// must un-converge the gate and enqueue the old profile for repair.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	removeLastRef := event.UpdateEvent{ObjectOld: group("ik", true), ObjectNew: noRefs(true)}
	q = newProfileRequestQueue(t)
	h.Update(ctx, removeLastRef, q)
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"removing the last reference must mark drift when the label becomes stale")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q),
		"only the removed reference must be enqueued")

	// A create that skipped the defaulter marks drift and enqueues the profile.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	q = newProfileRequestQueue(t)
	h.Create(ctx, event.CreateEvent{Object: group("ik", false)}, q)
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"an unlabeled referencing object must mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// A correctly labeled create enqueues the profile without marking drift.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	q = newProfileRequestQueue(t)
	h.Create(ctx, event.CreateEvent{Object: group("ik", true)}, q)
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"a correctly labeled referencing object must not mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// An admitted write adds the first reference and maintains the label.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	addFirstRefOld := noRefs(false)
	addFirstRefOld.Generation = 1
	addFirstRefNew := group("ik", true)
	addFirstRefNew.Generation = 2
	addFirstRef := event.UpdateEvent{ObjectOld: addFirstRefOld, ObjectNew: addFirstRefNew}
	assert.True(t, engineRuntimeLabelOrGenerationChanged().Update(addFirstRef),
		"an admitted spec update must pass the watch predicate")
	q = newProfileRequestQueue(t)
	h.Update(ctx, addFirstRef, q)
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"adding the first reference with the correct label must not mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// An admitted write removes the last reference and the label.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	removeLastRefOld := group("ik", true)
	removeLastRefOld.Generation = 1
	removeLastRefNew := noRefs(false)
	removeLastRefNew.Generation = 2
	removeLastRefClean := event.UpdateEvent{ObjectOld: removeLastRefOld, ObjectNew: removeLastRefNew}
	assert.True(t, engineRuntimeLabelOrGenerationChanged().Update(removeLastRefClean),
		"an admitted spec update must pass the watch predicate")
	q = newProfileRequestQueue(t)
	h.Update(ctx, removeLastRefClean, q)
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"removing the last reference and its label must not mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// A wrong label value is still a bypassed write.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	wrongValue := group("ik", false)
	wrongValue.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: "false"}
	q = newProfileRequestQueue(t)
	h.Create(ctx, event.CreateEvent{Object: wrongValue}, q)
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"a referencing object with the wrong label value must mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// A delete drops the object's backfill failure state.
	gone := group("ik", false)
	r.recordEngineRuntimeLabelBackfillFailure(gone, errors.New("webhook rejected the patch"), time.Now())
	q = newProfileRequestQueue(t)
	h.Delete(ctx, event.DeleteEvent{Object: gone}, q)
	_, kept := r.engineRuntimeLabelBackfillFailure.Load(engineRuntimeLabelBackfillKeyForObject(gone))
	assert.False(t, kept, "a deleted object's failure state must be dropped")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))
}

// The RoleBasedGroupSet watch handlers that SetupWithManager wires.
func TestEngineRuntimeProfileWatchHandlersForRBGSet(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{}
	h := r.engineRuntimeProfileRequestsForRBGSet()
	set := func(profile string, labeled bool) *workloadsv1alpha2.RoleBasedGroupSet {
		obj := controllerRBGSet("set", "ns-a", profile)
		obj.UID = "set-uid"
		if labeled {
			obj.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: constants.HasEngineRuntimesLabelValue}
		}
		return obj
	}
	noRefs := func(labeled bool) *workloadsv1alpha2.RoleBasedGroupSet {
		obj := set("", false)
		obj.Spec.GroupTemplate.Spec.Roles[0].EngineRuntimes = nil
		if labeled {
			obj.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: constants.HasEngineRuntimesLabelValue}
		}
		return obj
	}

	// The backfill's own patch: only the old object lacks the label.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	q := newProfileRequestQueue(t)
	h.Update(ctx, event.UpdateEvent{ObjectOld: set("ik", false), ObjectNew: set("ik", true)}, q)
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"the backfill's own patch must not mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// A write that skipped the defaulter strips the label and moves the reference.
	q = newProfileRequestQueue(t)
	h.Update(ctx, event.UpdateEvent{ObjectOld: set("ik", true), ObjectNew: set("ik-v2", false)}, q)
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"an unlabeled referencing object must mark drift")
	assert.Equal(t, []string{"ik", "ik-v2"}, drainProfileRequests(q),
		"both the old and the new profile must be reconciled")

	// A label-only update still passes the watch predicate and reaches the handler.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	labelOnly := event.UpdateEvent{ObjectOld: set("ik", true), ObjectNew: set("ik", false)}
	assert.True(t, engineRuntimeLabelOrGenerationChanged().Update(labelOnly),
		"a label-only update must pass the watch predicate")
	q = newProfileRequestQueue(t)
	h.Update(ctx, labelOnly, q)
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"an unlabeled referencing object must mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// A stale label on an object with no profile references is the scanner's
	// responsibility; the controller must not mark drift or enqueue a profile.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	staleLabel := event.UpdateEvent{ObjectOld: noRefs(false), ObjectNew: noRefs(true)}
	assert.True(t, engineRuntimeLabelOrGenerationChanged().Update(staleLabel),
		"a label-only update must pass the watch predicate")
	q = newProfileRequestQueue(t)
	h.Update(ctx, staleLabel, q)
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"a no-reference stale label must not mark controller drift")
	assert.Empty(t, drainProfileRequests(q))

	// Removing the last profile reference leaves a stale label; the controller
	// must un-converge the gate and enqueue the old profile for repair.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	removeLastRef := event.UpdateEvent{ObjectOld: set("ik", true), ObjectNew: noRefs(true)}
	q = newProfileRequestQueue(t)
	h.Update(ctx, removeLastRef, q)
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"removing the last reference must mark drift when the label becomes stale")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q),
		"only the removed reference must be enqueued")

	// A create that skipped the defaulter marks drift and enqueues the profile.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	q = newProfileRequestQueue(t)
	h.Create(ctx, event.CreateEvent{Object: set("ik", false)}, q)
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"an unlabeled referencing object must mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// A correctly labeled create enqueues the profile without marking drift.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	q = newProfileRequestQueue(t)
	h.Create(ctx, event.CreateEvent{Object: set("ik", true)}, q)
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"a correctly labeled referencing object must not mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// An admitted write adds the first reference and maintains the label.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	addFirstRefOld := noRefs(false)
	addFirstRefOld.Generation = 1
	addFirstRefNew := set("ik", true)
	addFirstRefNew.Generation = 2
	addFirstRef := event.UpdateEvent{ObjectOld: addFirstRefOld, ObjectNew: addFirstRefNew}
	assert.True(t, engineRuntimeLabelOrGenerationChanged().Update(addFirstRef),
		"an admitted spec update must pass the watch predicate")
	q = newProfileRequestQueue(t)
	h.Update(ctx, addFirstRef, q)
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"adding the first reference with the correct label must not mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// An admitted write removes the last reference and the label.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	removeLastRefOld := set("ik", true)
	removeLastRefOld.Generation = 1
	removeLastRefNew := noRefs(false)
	removeLastRefNew.Generation = 2
	removeLastRefClean := event.UpdateEvent{ObjectOld: removeLastRefOld, ObjectNew: removeLastRefNew}
	assert.True(t, engineRuntimeLabelOrGenerationChanged().Update(removeLastRefClean),
		"an admitted spec update must pass the watch predicate")
	q = newProfileRequestQueue(t)
	h.Update(ctx, removeLastRefClean, q)
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"removing the last reference and its label must not mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// A wrong label value is still a bypassed write.
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(true)
	wrongValue := set("ik", false)
	wrongValue.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: "false"}
	q = newProfileRequestQueue(t)
	h.Create(ctx, event.CreateEvent{Object: wrongValue}, q)
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"a referencing object with the wrong label value must mark drift")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))

	// A delete drops the object's backfill failure state.
	gone := set("ik", false)
	r.recordEngineRuntimeLabelBackfillFailure(gone, errors.New("webhook rejected the patch"), time.Now())
	q = newProfileRequestQueue(t)
	h.Delete(ctx, event.DeleteEvent{Object: gone}, q)
	_, kept := r.engineRuntimeLabelBackfillFailure.Load(engineRuntimeLabelBackfillKeyForObject(gone))
	assert.False(t, kept, "a deleted object's failure state must be dropped")
	assert.Equal(t, []string{"ik"}, drainProfileRequests(q))
}

func newProfileRequestQueue(t *testing.T) workqueue.TypedRateLimitingInterface[ctrl.Request] {
	q := workqueue.NewTypedRateLimitingQueue(
		workqueue.DefaultTypedControllerRateLimiter[ctrl.Request]())
	t.Cleanup(q.ShutDown)
	return q
}

func drainProfileRequests(q workqueue.TypedRateLimitingInterface[ctrl.Request]) []string {
	var names []string
	for q.Len() > 0 {
		item, _ := q.Get()
		names = append(names, item.Name)
		q.Done(item)
	}
	return names
}

// TestClusterEngineRuntimeProfileLabelBackfill pins the upgrade path of the
// webhook's label-scoped reference lookup (#597): objects written before the
// has-engine-runtimes label shipped — or past the admission defaulters —
// get the label converged by the profile controller, in both directions.
func TestClusterEngineRuntimeProfileLabelBackfill(t *testing.T) {
	ctx := context.Background()
	referencing := controllerRBG("grp-old", "ns-a", "ik")
	stale := controllerRBG("grp-stale", "ns-a", "ik")
	stale.Spec.Roles[0].EngineRuntimes = nil
	stale.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: "true"}
	wrongValue := controllerRBG("grp-wrong", "ns-a", "ik")
	wrongValue.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: "false"}

	r, _, c := controllerHarness(t, referencing, stale, wrongValue, cerpFor("ik"))
	reconcileProfile(t, ctx, r, "ik")

	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns-a", Name: "grp-old"}, got))
	assert.Equal(t, "true", got.Labels[constants.HasEngineRuntimesLabelKey],
		"a referencing object written before the label must be backfilled")

	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns-a", Name: "grp-stale"}, got))
	assert.NotContains(t, got.Labels, constants.HasEngineRuntimesLabelKey,
		"a stale label on an object that no longer references any profile must be removed")

	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns-a", Name: "grp-wrong"}, got))
	assert.Equal(t, constants.HasEngineRuntimesLabelValue, got.Labels[constants.HasEngineRuntimesLabelKey],
		"a wrong label value must be repaired to the exact expected value")
}

func TestClusterEngineRuntimeProfileDriftWarningSurvivesBackfillFailure(t *testing.T) {
	ctx := context.Background()
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	profile := cerpFor("ik")
	profile.Generation = 2
	profile.Status = workloadsv1alpha2.ClusterEngineRuntimeProfileStatus{
		ReferenceCount:       1,
		ReferencedGeneration: 1,
		Conditions: []metav1.Condition{{
			Type: workloadsv1alpha2.FrozenConditionType, Status: metav1.ConditionTrue,
			Reason: workloadsv1alpha2.ReasonReferenced, ObservedGeneration: 1,
			LastTransitionTime: metav1.Now(),
		}},
	}
	unlabeled := controllerRBG("grp-old", "ns-a", "ik")

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	failures := 1
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&workloadsv1alpha2.ClusterEngineRuntimeProfile{}).
		WithObjects(profile, unlabeled).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok && failures > 0 {
					failures--
					return errors.New("failed calling webhook: no endpoints available")
				}
				return c.Patch(ctx, obj, p, opts...)
			},
		}).Build()
	recorder := record.NewFakeRecorder(32)
	r := newProfileReconciler(c, recorder)

	warnings := 0
	for i := 1; i <= 3; i++ {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "ik"}})
		if i == 1 {
			require.Error(t, err, "the failed backfill still returns an error for retry")
		} else {
			require.NoError(t, err)
		}
		for _, event := range drainControllerEvents(recorder) {
			if strings.Contains(event, ReasonEngineRuntimeProfileMutatedWhileReferenced) {
				warnings++
			}
		}
	}
	assert.Equal(t, 1, warnings,
		"the drift warning must survive a failed label backfill")
}

func TestClusterEngineRuntimeProfileLabelBackfillContinuesAfterPatchFailure(t *testing.T) {
	ctx := context.Background()
	bad := controllerRBG("grp-bad", "ns-a", "ik")
	good := controllerRBG("grp-good", "ns-a", "ik")
	recorder := record.NewFakeRecorder(32)

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(bad, good).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				if obj.GetName() == "grp-bad" {
					return errors.New("webhook rejected the patch")
				}
				return c.Patch(ctx, obj, p, opts...)
			},
		}).Build()
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{Client: c, Recorder: recorder}

	_, err := r.backfillHasEngineRuntimesLabels(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "grp-bad")
	_, err = r.backfillHasEngineRuntimesLabels(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "grp-bad")
	result, err := r.backfillHasEngineRuntimesLabels(ctx)
	require.NoError(t, err,
		"a permanently failing object must stop failing profile reconciles after bounded retries")
	assert.Equal(t, engineRuntimeLabelBackfillRetryAfter, result.RequeueAfter,
		"a transient failure must schedule a bounded retry")

	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns-a", Name: "grp-good"}, got))
	assert.Equal(t, constants.HasEngineRuntimesLabelValue, got.Labels[constants.HasEngineRuntimesLabelKey],
		"a patch failure on one object must not stop the rest of the backfill scan")
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"convergence must wait until every mismatching object is patched")

	events := drainControllerEvents(recorder)
	assert.Len(t, events, 1)
	assert.Contains(t, events[0], ReasonEngineRuntimeLabelBackfillFailed)
}

func TestClusterEngineRuntimeProfileLabelBackfillRetriesAfterWarning(t *testing.T) {
	recorder := record.NewFakeRecorder(32)
	r := &ClusterEngineRuntimeProfileReconciler{
		Recorder: recorder,
	}
	obj := controllerRBG("grp-old", "ns-a", "ik")
	obj.Generation = 1
	err := errors.New("webhook rejected the patch")
	now := time.Now()

	for i := 1; i < engineRuntimeLabelBackfillRetryLimit; i++ {
		retry, scheduledRetry := r.recordEngineRuntimeLabelBackfillFailure(obj, err, now)
		require.True(t, retry, "a failure before the warning threshold returns an error for retry")
		require.Zero(t, scheduledRetry)
	}
	retry, scheduledRetry := r.recordEngineRuntimeLabelBackfillFailure(obj, err, now)
	assert.False(t, retry)
	assert.Equal(t, engineRuntimeLabelBackfillRetryAfter, scheduledRetry)

	// Each failure after the warning doubles the wait, up to the cap.
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		attempt, wait := r.shouldAttemptEngineRuntimeLabelBackfill(obj, now.Add(scheduledRetry-time.Second))
		assert.False(t, attempt, "no patch is attempted before the scheduled retry")
		assert.Equal(t, time.Second, wait, "the wait runs to the scheduled retry")

		now = now.Add(scheduledRetry + time.Second)
		attempt, retryAfter := r.shouldAttemptEngineRuntimeLabelBackfill(obj, now)
		assert.True(t, attempt)
		assert.Zero(t, retryAfter)

		retry, scheduledRetry = r.recordEngineRuntimeLabelBackfillFailure(obj, err, now)
		assert.False(t, retry)
		assert.Equal(t, want, scheduledRetry,
			"a failure after the warning window must schedule a longer retry, up to the cap")
	}

	events := drainControllerEvents(recorder)
	assert.Len(t, events, 1,
		"the warning event must remain one-shot across repeated retries")
	assert.Contains(t, events[0], ReasonEngineRuntimeLabelBackfillFailed)
}

// The convergence gate is global, so every profile reconcile runs the backfill
// while one object is unlabeled and requeues on that object's retry. With five
// profiles and one RoleBasedGroup whose label patch is always rejected, each
// round reconciles every profile once, as the workqueue does when their
// requeues fire. The requeue has to back off instead of staying at 30 seconds.
func TestClusterEngineRuntimeProfileLabelBackfillRetryBacksOffAcrossProfiles(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	profiles := []string{"p-0", "p-1", "p-2", "p-3", "p-4"}
	objs := make([]client.Object, 0, 1+len(profiles))
	objs = append(objs, controllerRBG("grp-stuck", "ns-a", "p-0"))
	for _, name := range profiles {
		objs = append(objs, cerpFor(name))
	}
	rbgLists, patches := 0, 0
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&workloadsv1alpha2.ClusterEngineRuntimeProfile{}).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*workloadsv1alpha2.RoleBasedGroupList); ok {
					rbgLists++
				}
				return c.List(ctx, list, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				if obj.GetName() == "grp-stuck" {
					patches++
					return errors.New(`admission webhook "vrolebasedgroup.kb.io" denied the request`)
				}
				return c.Patch(ctx, obj, p, opts...)
			},
		}).Build()
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := newProfileReconciler(c, record.NewFakeRecorder(1024))

	all := func(d time.Duration) []time.Duration {
		return []time.Duration{d, d, d, d, d}
	}
	rounds := []struct {
		requeueAfter []time.Duration
		errors       int
		patches      int
	}{
		// The first two failures return errors; the third starts the scheduled retry.
		{requeueAfter: []time.Duration{0, 0, 30 * time.Second, 30 * time.Second, 30 * time.Second}, errors: 2, patches: 3},
		{requeueAfter: all(time.Minute), patches: 1},
		{requeueAfter: all(2 * time.Minute), patches: 1},
		{requeueAfter: all(4 * time.Minute), patches: 1},
		{requeueAfter: all(5 * time.Minute), patches: 1},
		{requeueAfter: all(5 * time.Minute), patches: 1},
	}
	for i, want := range rounds {
		r.engineRuntimeLabelBackfillFailure.Range(func(_, value any) bool {
			state := value.(*engineRuntimeLabelBackfillFailureState)
			state.mu.Lock()
			state.retryAt = time.Now().Add(-time.Second) // the scheduled retry is due
			state.mu.Unlock()
			return true
		})
		rbgLists, patches = 0, 0
		errs := 0
		requeueAfter := make([]time.Duration, 0, len(profiles))
		for _, name := range profiles {
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
			if err != nil {
				errs++
			}
			requeueAfter = append(requeueAfter, result.RequeueAfter)
		}
		// The profiles after the one that patched read the time left until the
		// retry it scheduled, so allow for the time the round itself takes.
		for j, name := range profiles {
			assert.InDelta(t, want.requeueAfter[j].Seconds(), requeueAfter[j].Seconds(), 5,
				"round %d: requeueAfter of %s", i+1, name)
		}
		assert.Equal(t, want.errors, errs, "round %d: reconcile errors", i+1)
		assert.Equal(t, want.patches, patches, "round %d: label patches", i+1)
		// Each reconcile lists RoleBasedGroups twice: once to count references
		// and once to scan the gate. Backing off makes rounds rarer, not cheaper.
		assert.Equal(t, 2*len(profiles), rbgLists, "round %d: RoleBasedGroup Lists", i+1)
	}
}

func TestClusterEngineRuntimeProfileLabelBackfillReturnsListErrors(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				return errors.New("simulated list error")
			},
		}).Build()
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{Client: c}

	_, err := r.backfillHasEngineRuntimesLabels(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listing rolebasedgroups")
}

func TestClusterEngineRuntimeProfileLabelBackfillUsesOptimisticLock(t *testing.T) {
	ctx := context.Background()
	live := controllerRBG("grp-racy", "ns-a", "ik")

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	var stale *workloadsv1alpha2.RoleBasedGroup
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(live).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if typed, ok := list.(*workloadsv1alpha2.RoleBasedGroupList); ok {
					typed.Items = []workloadsv1alpha2.RoleBasedGroup{*stale.DeepCopy()}
					return nil
				}
				return c.List(ctx, list, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				data, err := p.Data(obj)
				require.NoError(t, err)
				assert.Contains(t, string(data), `"resourceVersion":"`+stale.ResourceVersion+`"`,
					"the label backfill must carry the cached resourceVersion precondition")
				return errors.New("object was modified")
			},
		}).Build()
	current := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns-a", Name: "grp-racy"}, current))
	stale = current.DeepCopy()
	current.Labels = map[string]string{"probe": "changed"}
	require.NoError(t, c.Update(ctx, current))
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{Client: c}

	_, err := r.backfillHasEngineRuntimesLabels(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "object was modified")
}

func TestClusterEngineRuntimeProfileLabelBackfillFailureKeysIncludeKind(t *testing.T) {
	ctx := context.Background()
	badRBG := controllerRBG("same-name", "ns-a", "ik")
	badRBGSet := controllerRBGSet("same-name", "ns-a", "ik")

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(badRBG, badRBGSet).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				return errors.New("webhook rejected the patch")
			},
		}).Build()
	recorder := record.NewFakeRecorder(32)
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{Client: c, Recorder: recorder}

	for i := 0; i < engineRuntimeLabelBackfillRetryLimit; i++ {
		_, err := r.backfillHasEngineRuntimesLabels(ctx)
		if i < engineRuntimeLabelBackfillRetryLimit-1 {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
	}

	events := drainControllerEvents(recorder)
	assert.Len(t, events, 2,
		"an RBG and RBGSet with the same namespace/name must keep separate failure state")
	assert.Contains(t, events[0], ReasonEngineRuntimeLabelBackfillFailed)
	assert.Contains(t, events[1], ReasonEngineRuntimeLabelBackfillFailed)
}

// TestClusterEngineRuntimeProfileLabelBackfillGenerationKeepsBackoff covers an
// object whose spec keeps changing while its label patch keeps failing, such as
// an autoscaled one: each change allows one attempt at once, and a failure of
// that attempt continues the backoff instead of starting it over.
func TestClusterEngineRuntimeProfileLabelBackfillGenerationKeepsBackoff(t *testing.T) {
	recorder := record.NewFakeRecorder(32)
	r := &ClusterEngineRuntimeProfileReconciler{Recorder: recorder}
	obj := controllerRBG("grp-old", "ns-a", "ik")
	obj.Generation = 1
	err := errors.New("webhook rejected the patch")
	now := time.Now()

	for i := 0; i < engineRuntimeLabelBackfillRetryLimit; i++ {
		_, _ = r.recordEngineRuntimeLabelBackfillFailure(obj, err, now)
	}

	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		attempt, retryAfter := r.shouldAttemptEngineRuntimeLabelBackfill(obj, now)
		assert.False(t, attempt, "the retry is not due yet")
		require.NotZero(t, retryAfter)

		obj.Generation++
		attempt, retryAfter = r.shouldAttemptEngineRuntimeLabelBackfill(obj, now)
		assert.True(t, attempt, "a spec change allows one attempt at once")
		assert.Zero(t, retryAfter)

		retry, scheduledRetry := r.recordEngineRuntimeLabelBackfillFailure(obj, err, now)
		assert.False(t, retry, "a failure after a spec change must not return to the error retries")
		assert.Equal(t, want, scheduledRetry, "a failure after a spec change must continue the backoff")
	}

	events := drainControllerEvents(recorder)
	assert.Len(t, events, 1, "a spec change must not repeat the warning event")
	assert.Contains(t, events[0], ReasonEngineRuntimeLabelBackfillFailed)
}

func TestClusterEngineRuntimeProfileLabelBackfillFailureKeysIncludeUID(t *testing.T) {
	r := &ClusterEngineRuntimeProfileReconciler{}
	old := controllerRBG("grp-old", "ns-a", "ik")
	old.UID = types.UID("old-uid")
	old.Generation = 1
	new := controllerRBG("grp-old", "ns-a", "ik")
	new.UID = types.UID("new-uid")
	new.Generation = 1
	err := errors.New("webhook rejected the patch")

	for i := 0; i < engineRuntimeLabelBackfillRetryLimit; i++ {
		_, _ = r.recordEngineRuntimeLabelBackfillFailure(old, err, time.Now())
	}
	attempt, retryAfter := r.shouldAttemptEngineRuntimeLabelBackfill(new, time.Now())
	assert.True(t, attempt,
		"a same-name replacement object must not inherit the deleted object's failure state")
	assert.Zero(t, retryAfter)
}

func TestClusterEngineRuntimeProfileLabelBackfillFailureStateIsConcurrencySafe(t *testing.T) {
	ctx := context.Background()
	bad := controllerRBG("grp-bad", "ns-a", "ik")

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(bad).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				return errors.New("webhook rejected the patch")
			},
		}).Build()
	recorder := record.NewFakeRecorder(32)
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{Client: c, Recorder: recorder}

	const workers = 4
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = r.backfillHasEngineRuntimesLabels(ctx)
		}()
	}
	wg.Wait()
	_, _ = r.backfillHasEngineRuntimesLabels(ctx)
	_, err := r.backfillHasEngineRuntimesLabels(ctx)
	require.NoError(t, err)

	events := drainControllerEvents(recorder)
	assert.Len(t, events, 1)
	assert.Contains(t, events[0], ReasonEngineRuntimeLabelBackfillFailed)
}

func TestClusterEngineRuntimeProfileLabelBackfillDeduplicatesConcurrentSuccess(t *testing.T) {
	ctx := context.Background()
	unlabeled := controllerRBG("grp-old", "ns-a", "ik")

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	var mu sync.Mutex
	patches := 0
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(unlabeled).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				mu.Lock()
				patches++
				mu.Unlock()
				return c.Patch(ctx, obj, p, opts...)
			},
		}).Build()
	recorder := record.NewFakeRecorder(32)
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{Client: c, Recorder: recorder}

	const workers = 10
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.backfillHasEngineRuntimesLabels(ctx)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, patches,
		"concurrent profile reconciles must share one global backfill, not patch the same object repeatedly")
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged())
	assert.Empty(t, drainControllerEvents(recorder),
		"a successful shared backfill must not emit a failure warning")
}

// A write that skipped the defaulter strips the label from a referencing
// RoleBasedGroup after an in-flight backfill has listed. The reconcile that
// the drift enqueues can join that backfill through the singleflight and get
// its result, so the result must ask for a fresh scan rather than end the
// retry chain with the object unlabeled and the gate unconverged.
func TestClusterEngineRuntimeProfileLabelBackfillRescansAfterDriftDuringScan(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	drifted := controllerRBG("grp-drift", "ns-a", "ik")
	drifted.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: constants.HasEngineRuntimesLabelValue}

	listed, release := make(chan struct{}), make(chan struct{})
	var hold sync.Once
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(controllerRBG("grp-old", "ns-a", "ik"), drifted).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				err := c.List(ctx, list, opts...)
				if _, ok := list.(*workloadsv1alpha2.RoleBasedGroupList); ok {
					hold.Do(func() { close(listed); <-release })
				}
				return err
			},
		}).Build()
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{Client: c, Recorder: record.NewFakeRecorder(32)}

	type outcome struct {
		result ctrl.Result
		err    error
	}
	inFlight := make(chan outcome, 1)
	go func() {
		result, err := r.backfillHasEngineRuntimesLabels(ctx)
		inFlight <- outcome{result, err}
	}()
	<-listed

	key := types.NamespacedName{Namespace: "ns-a", Name: "grp-drift"}
	live := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, key, live))
	delete(live.Labels, constants.HasEngineRuntimesLabelKey)
	require.NoError(t, c.Update(ctx, live))
	// As the RoleBasedGroup watch handler does for this update.
	markEngineRuntimeLabelDrift(live.Labels, &live.Spec)
	close(release)

	got := <-inFlight
	require.NoError(t, got.err)
	assert.Equal(t, engineRuntimeLabelDriftRescanAfter, got.result.RequeueAfter,
		"a scan invalidated by drift must requeue every caller that shares its result")
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged())

	// The requeued reconcile runs a fresh scan, which repairs the object.
	result, err := r.backfillHasEngineRuntimesLabels(ctx)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	repaired := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, key, repaired))
	assert.Equal(t, constants.HasEngineRuntimesLabelValue, repaired.Labels[constants.HasEngineRuntimesLabelKey])
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged())
}

// TestClusterEngineRuntimeProfileLabelBackfillDriftRescanIgnoresOtherBackoff
// covers drift that arrives while a scan runs and another object cannot be
// labeled: the shared result must bring a fresh scan soon, whether that object
// waits for a backed-off retry or is skipped and schedules none.
func TestClusterEngineRuntimeProfileLabelBackfillDriftRescanIgnoresOtherBackoff(t *testing.T) {
	stuck := func() *workloadsv1alpha2.RoleBasedGroup {
		obj := controllerRBG("grp-stuck", "ns-a", "p-a")
		obj.UID = types.UID("stuck-uid")
		obj.Generation = 2
		return obj
	}
	skipped := stuck()
	skipped.Spec.Roles[0].RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
		Type:          workloadsv1alpha2.RollingUpdateStrategyType,
		RollingUpdate: &workloadsv1alpha2.RollingUpdate{},
	}
	cases := []struct {
		name string
		// other is the object that stays unlabeled.
		other *workloadsv1alpha2.RoleBasedGroup
		// priorFailures were recorded for its previous generation.
		priorFailures int
		// patches is how often its label patch is attempted in the first scan.
		patches int
		// nextRetry is what the fresh scan schedules for it.
		nextRetry time.Duration
	}{
		{name: "failure after a spec change", other: stuck(), priorFailures: engineRuntimeLabelBackfillRetryLimit, patches: 1, nextRetry: time.Minute},
		{name: "skipped object", other: skipped},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
			drifted := controllerRBG("grp-drift", "ns-a", "p-b")
			drifted.Labels = map[string]string{constants.HasEngineRuntimesLabelKey: constants.HasEngineRuntimesLabelValue}

			listed, release := make(chan struct{}), make(chan struct{})
			var hold sync.Once
			patches := 0
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(tc.other, drifted).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						err := c.List(ctx, list, opts...)
						if _, ok := list.(*workloadsv1alpha2.RoleBasedGroupList); ok {
							hold.Do(func() { close(listed); <-release })
						}
						return err
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
						if obj.GetName() == "grp-stuck" {
							patches++
							return errors.New("webhook rejected the patch")
						}
						return c.Patch(ctx, obj, p, opts...)
					},
				}).Build()
			workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
			t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
			r := &ClusterEngineRuntimeProfileReconciler{Client: c, Recorder: record.NewFakeRecorder(32)}
			previous := tc.other.DeepCopy()
			previous.Generation = 1
			for i := 0; i < tc.priorFailures; i++ {
				_, _ = r.recordEngineRuntimeLabelBackfillFailure(previous, errors.New("webhook rejected the patch"), time.Now())
			}

			type outcome struct {
				result ctrl.Result
				err    error
			}
			inFlight := make(chan outcome, 1)
			go func() {
				result, err := r.backfillHasEngineRuntimesLabels(ctx)
				inFlight <- outcome{result, err}
			}()
			<-listed

			key := types.NamespacedName{Namespace: "ns-a", Name: "grp-drift"}
			live := &workloadsv1alpha2.RoleBasedGroup{}
			require.NoError(t, c.Get(ctx, key, live))
			delete(live.Labels, constants.HasEngineRuntimesLabelKey)
			require.NoError(t, c.Update(ctx, live))
			// As the RoleBasedGroup watch handler does for this update.
			markEngineRuntimeLabelDrift(live.Labels, &live.Spec)
			close(release)

			got := <-inFlight
			require.NoError(t, got.err)
			assert.Equal(t, engineRuntimeLabelDriftRescanAfter, got.result.RequeueAfter,
				"drift during the scan must bring a rescan regardless of the other object")
			assert.Equal(t, tc.patches, patches)

			result, err := r.backfillHasEngineRuntimesLabels(ctx)
			require.NoError(t, err)
			repaired := &workloadsv1alpha2.RoleBasedGroup{}
			require.NoError(t, c.Get(ctx, key, repaired))
			assert.Equal(t, constants.HasEngineRuntimesLabelValue, repaired.Labels[constants.HasEngineRuntimesLabelKey],
				"the fresh scan repairs the drifted object")
			assert.Equal(t, tc.patches, patches, "the fresh scan must not retry the other object early")
			assert.InDelta(t, tc.nextRetry.Seconds(), result.RequeueAfter.Seconds(), 5,
				"the other object keeps its own retry time")
			assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
				"the gate stays unconverged while the other object is unlabeled")
		})
	}
}

func TestClusterEngineRuntimeProfileLabelBackfillSkipsLegacyStrategyObjects(t *testing.T) {
	ctx := context.Background()
	legacy := controllerRBG("grp-legacy", "ns-a", "ik")
	legacy.Spec.Roles[0].RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
		Type:          workloadsv1alpha2.RollingUpdateStrategyType,
		RollingUpdate: &workloadsv1alpha2.RollingUpdate{},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	patches := 0
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(legacy).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				patches++
				return c.Patch(ctx, obj, p, opts...)
			},
		}).Build()
	recorder := record.NewFakeRecorder(32)
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{Client: c, Recorder: recorder}

	result, err := r.backfillHasEngineRuntimesLabels(ctx)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	assert.Equal(t, 0, patches,
		"the backfill must not patch an object whose stored strategy the mutating webhook would heal")
	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns-a", Name: "grp-legacy"}, got))
	assert.NotContains(t, got.Labels, constants.HasEngineRuntimesLabelKey,
		"a skipped object must stay unlabeled so admission keeps the unscoped lookup")
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"the gate must not converge past a skipped referencing object")

	events := drainControllerEvents(recorder)
	assert.Len(t, events, 1)
	assert.Contains(t, events[0], ReasonEngineRuntimeLabelBackfillSkipped)
}

func TestClusterEngineRuntimeProfileLabelBackfillSkipsLegacyStrategySets(t *testing.T) {
	ctx := context.Background()
	legacy := controllerRBGSet("set-legacy", "ns-a", "ik")
	legacy.Spec.RolloutStrategy.Type = ""

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	patches := 0
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(legacy).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				patches++
				return c.Patch(ctx, obj, p, opts...)
			},
		}).Build()
	recorder := record.NewFakeRecorder(32)
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{Client: c, Recorder: recorder}

	result, err := r.backfillHasEngineRuntimesLabels(ctx)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	assert.Equal(t, 0, patches,
		"the backfill must not patch a set whose stored strategy the mutating webhook would heal")
	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns-a", Name: "set-legacy"}, got))
	assert.NotContains(t, got.Labels, constants.HasEngineRuntimesLabelKey,
		"a skipped set must stay unlabeled so admission keeps the unscoped lookup")
	assert.False(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"the gate must not converge past a skipped referencing set")

	events := drainControllerEvents(recorder)
	assert.Len(t, events, 1)
	assert.Contains(t, events[0], ReasonEngineRuntimeLabelBackfillSkipped)
}

func TestClusterEngineRuntimeProfileLabelBackfillsZeroReplicaSets(t *testing.T) {
	ctx := context.Background()
	set := controllerRBGSet("set-zero", "ns-a", "ik")
	set.Spec.Replicas = ptr.To(int32(0))

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	patches := 0
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(set).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				patches++
				return c.Patch(ctx, obj, p, opts...)
			},
		}).Build()
	recorder := record.NewFakeRecorder(32)
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := &ClusterEngineRuntimeProfileReconciler{Client: c, Recorder: recorder}

	result, err := r.backfillHasEngineRuntimesLabels(ctx)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	assert.Equal(t, 1, patches,
		"a pre-label zero-replica RoleBasedGroupSet must be backfilled")

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns-a", Name: "set-zero"}, got))
	assert.Equal(t, constants.HasEngineRuntimesLabelValue, got.Labels[constants.HasEngineRuntimesLabelKey])
	assert.True(t, workloadsv1alpha2.EngineRuntimeLabelConverged(),
		"the set's group template is the live reference, so zero replicas must still converge")
	assert.Empty(t, drainControllerEvents(recorder))
}

func TestClusterEngineRuntimeProfileLabelBackfillWarningIsConcurrencySafe(t *testing.T) {
	ctx := context.Background()
	profiles := []*workloadsv1alpha2.ClusterEngineRuntimeProfile{cerpFor("ik-a"), cerpFor("ik-b")}
	legacy := controllerRBG("grp-legacy", "ns-a", "ik-a")
	legacy.Spec.Roles[0].EngineRuntimes[0].ProfileName = "ik-b"
	legacy.Spec.Roles[0].RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
		Type:          workloadsv1alpha2.RollingUpdateStrategyType,
		RollingUpdate: &workloadsv1alpha2.RollingUpdate{},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&workloadsv1alpha2.ClusterEngineRuntimeProfile{}).
		WithObjects(profiles[0], profiles[1], legacy).Build()
	recorder := record.NewFakeRecorder(64)
	workloadsv1alpha2.SetEngineRuntimeLabelConverged(false)
	t.Cleanup(func() { workloadsv1alpha2.SetEngineRuntimeLabelConverged(false) })
	r := newProfileReconciler(c, recorder)

	const workers = 2
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: profiles[i%len(profiles)].Name}})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	assert.Equal(t, 1, len(drainControllerEvents(recorder)),
		"concurrent profile reconciles must emit one warning for the skipped object")
}
