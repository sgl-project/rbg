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

package sync

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apps "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	inplaceupdate "sigs.k8s.io/rbgs/pkg/inplace/instance/inplaceupdate"
	"sigs.k8s.io/rbgs/pkg/inplace/instance/lifecycle"
	core "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/core"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
)

// fakeStatelessInplaceControl is a recording fake for the stateless inplace interface.
type fakeStatelessInplaceControl struct {
	canUpdateCalls   int
	updateCalls      int
	canUpdateInPlace bool
	updateErr        error
}

func (f *fakeStatelessInplaceControl) CanUpdateInPlace(_, _ *apps.ControllerRevision, _ *inplaceupdate.UpdateOptions) bool {
	f.canUpdateCalls++
	return f.canUpdateInPlace
}

func (f *fakeStatelessInplaceControl) Update(instance *workloadsv1alpha2.RoleInstance, _, _ *apps.ControllerRevision, opts *inplaceupdate.UpdateOptions) inplaceupdate.UpdateResult {
	f.updateCalls++
	for _, fn := range opts.AdditionalFuncs {
		fn(instance)
	}
	if f.updateErr != nil {
		return inplaceupdate.UpdateResult{InPlaceUpdate: true, UpdateErr: f.updateErr}
	}
	for _, fn := range opts.PostPatchSpecFuncs {
		fn(instance)
	}
	return inplaceupdate.UpdateResult{InPlaceUpdate: true, NewResourceVersion: "2"}
}

func (f *fakeStatelessInplaceControl) Refresh(_ *workloadsv1alpha2.RoleInstance, _ *inplaceupdate.UpdateOptions) inplaceupdate.RefreshResult {
	return inplaceupdate.RefreshResult{}
}

func requireCustomReadyCondition(t *testing.T, instance *workloadsv1alpha2.RoleInstance) workloadsv1alpha2.RoleInstanceCondition {
	t.Helper()
	for i := range instance.Status.Conditions {
		if instance.Status.Conditions[i].Type == workloadsv1alpha2.RoleInstanceCustomReady {
			return instance.Status.Conditions[i]
		}
	}
	t.Fatal("RoleInstanceCustomReady condition must be present")
	return workloadsv1alpha2.RoleInstanceCondition{}
}

func TestBlockedScaleInPreservesStatelessCapacity(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Name: "blocked", Namespace: "default"}}
	set.Spec.Replicas = ptr.To[int32](1)
	set.Status.CurrentRevision = "blocked-current"
	t.Cleanup(func() { utils.ScaleExpectations.DeleteExpectations(utils.GetControllerKey(set)) })
	member := func(name string) *workloadsv1alpha2.RoleInstance {
		ri := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: set.Namespace, UID: types.UID(name)}}
		utils.WriteRevisionHash(ri, set.Status.CurrentRevision)
		ri.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{{Type: workloadsv1alpha2.RoleInstanceReady, Status: "True"}}
		return ri
	}
	a, b := member("a"), member("b")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b).Build()
	control := New(c, record.NewFakeRecorder(10))
	check := func(want int) {
		t.Helper()
		require.NoError(t, control.ReconcileBlocked(set, []*workloadsv1alpha2.RoleInstance{a, b}, 1))
		var remaining workloadsv1alpha2.RoleInstanceList
		require.NoError(t, c.List(t.Context(), &remaining))
		require.Len(t, remaining.Items, want)
	}
	set.Spec.ScaleStrategy.RoleInstanceToDelete = []string{a.Name}
	check(2)
	set.Spec.ScaleStrategy.RoleInstanceToDelete = nil
	b.Labels[constants.RoleInstanceDeleteLabelKey] = "true"
	check(2)
	delete(b.Labels, constants.RoleInstanceDeleteLabelKey)
	utils.WriteRevisionHash(b, "blocked-surge")
	check(2)
	utils.WriteRevisionHash(b, set.Status.CurrentRevision)
	a.Generation++
	check(2)
	a.Status.ObservedGeneration = a.Generation
	a.Status.Conditions[0].Status = "False"
	b.Status.Conditions[0].Status = "False"
	check(2)
	a.Status.Conditions[0].Status = "True"
	check(1)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(a), &workloadsv1alpha2.RoleInstance{}))
}

func TestUpdateInstanceRecreatePodMovesSpecWhenShapeAllows(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-0",
			Namespace:       "default",
			UID:             types.UID("uid-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "old-rev",
			},
			// A controller annotation the set no longer carries: the spec move
			// must remove it, and the grace annotation must be re-synced.
			Annotations: map[string]string{
				constants.RoleInplaceUpdateGracePeriodSecondsKey: "999",
			},
		},
	}

	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-set",
			Namespace: "default",
			Labels: map[string]string{
				constants.RBGOwnerUIDLabelKey: "rbg-uid",
			},
			Annotations: map[string]string{
				constants.RoleInplaceUpdateGracePeriodSecondsKey: "30",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
			},
		},
	}

	oldRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old-rev"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new-rev"}}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
	inplaceControl := &fakeStatelessInplaceControl{canUpdateInPlace: true}

	rc := &realControl{
		Client:         fakeClient,
		inplaceControl: inplaceControl,
		recorder:       record.NewFakeRecorder(10),
	}
	coreCtrl := &fakeStatelessCoreControl{}

	_, err := rc.updateInstance(set, coreCtrl, updateRevision, []*apps.ControllerRevision{oldRevision}, instance)
	if err != nil {
		t.Fatalf("updateInstance() error = %v", err)
	}
	if inplaceControl.updateCalls != 1 {
		t.Fatalf("expected the spec move to run once, got %d", inplaceControl.updateCalls)
	}
	if policy := instance.Spec.GetUpdatePolicy(); policy.Type != workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod {
		t.Fatalf("expected RecreatePod policy stamped on the moved instance, got %+v", instance.Spec.UpdatePolicy)
	}
	if instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey] != "30" {
		t.Fatalf("expected the set-owned grace annotation re-synced to 30, got %q", instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey])
	}
	if instance.Labels[constants.RBGOwnerUIDLabelKey] != "rbg-uid" {
		t.Fatalf("expected the RBG owner-UID label copied from the set to the moved instance, got %q",
			instance.Labels[constants.RBGOwnerUIDLabelKey])
	}
	if _, ok := instance.Labels[constants.RoleInstanceDeleteLabelKey]; ok {
		t.Fatal("identity-preserving RecreatePod must not set the specified-delete label")
	}
	select {
	case event := <-rc.recorder.(*record.FakeRecorder).Events:
		if !strings.Contains(event, "SuccessfulMoveInstanceSpec") ||
			!strings.Contains(event, "member Pods are rebuilt when the revision changes Pod-affecting fields") {
			t.Fatalf("the spec move must emit SuccessfulMoveInstanceSpec with the Pod-affecting rebuild scoping, got %q", event)
		}
	default:
		t.Fatal("the spec move must emit a SuccessfulMoveInstanceSpec event")
	}
}

func TestUpdateInstanceRecreatePodNormalizesStalePreparingUpdate(t *testing.T) {
	t.Run("preparing", func(t *testing.T) {
		checkStaleUpdateRecovery(t, constants.RoleInstanceLifecycleStatePreparingUpdate, false)
	})
	t.Run("pod creation blocked while updating", func(t *testing.T) { checkStaleUpdateRecovery(t, constants.RoleInstanceLifecycleStateUpdating, false) })
	t.Run("exhausted while updating", func(t *testing.T) { checkStaleUpdateRecovery(t, constants.RoleInstanceLifecycleStateUpdating, true) })
}

func checkStaleUpdateRecovery(t *testing.T, state constants.RoleInstanceLifecycleStateType, exhausted bool) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// MarkNotReady recorded the preUpdateHook key before lifecycle was removed.
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-0",
			Namespace:       "default",
			UID:             types.UID("uid-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey:        "old-rev",
				constants.RoleInstanceSetLifecycleStateKey: string(state),
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			ReadinessGates: []workloadsv1alpha2.RoleInstanceReadinessGate{
				{ConditionType: workloadsv1alpha2.RoleInstanceCustomReady},
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{{
				Type:    workloadsv1alpha2.RoleInstanceCustomReady,
				Status:  "False",
				Message: `[{"userAgent":"Lifecycle","key":"preUpdateHook"}]`,
			}},
		},
	}
	instance.Status.RestartBudgetExhausted = exhausted
	size := int32(1)
	instance.Spec.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker", Size: &size}}
	instance.Status.ComponentStatuses = []workloadsv1alpha2.RoleInstanceComponentStatus{{Name: "worker"}}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-set", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
			},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(instance).
		WithObjects(instance).
		Build()
	rc := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeStatelessInplaceControl{canUpdateInPlace: true},
		lifecycleControl: lifecycle.New(fakeClient),
		recorder:         record.NewFakeRecorder(10),
	}

	patched, err := rc.moveInstanceSpecForRecreatePod(set, core.New(set), &apps.ControllerRevision{}, nil, instance)
	if err != nil {
		t.Fatalf("lifecycle recovery error = %v", err)
	}
	control := rc.inplaceControl.(*fakeStatelessInplaceControl)
	if !patched {
		t.Fatal("the selected instance must not be replaced")
	}
	live := &workloadsv1alpha2.RoleInstance{}
	if state == constants.RoleInstanceLifecycleStateUpdating {
		if control.updateCalls != 1 {
			t.Fatal("missing Pods must not block the corrective revision")
		}
		changed, _, err := rc.refreshInstanceState(set, core.New(set), instance)
		if err != nil || changed {
			t.Fatalf("incomplete revision must remain unavailable: changed=%v err=%v", changed, err)
		}
		if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
			t.Fatal(err)
		}
		if lifecycle.GetRoleInstanceLifecycleState(live) != state || !lifecycle.HasPreparingUpdateNotReadyKey(live) {
			t.Fatal("must keep the active update and its readiness gate until completion")
		}
		// A strategy-only edit does not change the active revision's policy.
		if !exhausted {
			set.Spec.UpdateStrategy.Type = workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType
		}
		instance.Status.RestartBudgetExhausted = false
		instance.Status.ComponentStatuses[0].UpdatedReplicas = 1
		changed, _, err = rc.refreshInstanceState(set, core.New(set), instance)
		if err != nil || !changed {
			t.Fatalf("completed correction must release the gate: changed=%v err=%v", changed, err)
		}
	} else if control.updateCalls != 0 {
		t.Fatal("preparing hook recovery must finish before writing the revision")
	}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
		t.Fatalf("failed to read the live instance: %v", err)
	}
	if state := lifecycle.GetRoleInstanceLifecycleState(live); state != constants.RoleInstanceLifecycleStateNormal {
		t.Fatalf("stale update state must be normalized, got %q", state)
	}
	cond := requireCustomReadyCondition(t, live)
	if cond.Status != "True" {
		t.Fatalf("RoleInstanceCustomReady must be True after clearing the stale preUpdateHook key, got %q (message %q)", cond.Status, cond.Message)
	}
	if strings.Contains(cond.Message, "preUpdateHook") {
		t.Fatalf("stale preUpdateHook key must be removed, got message %q", cond.Message)
	}
	if state == constants.RoleInstanceLifecycleStateUpdating {
		return
	}
	moved, err := rc.moveInstanceSpecForRecreatePod(set, core.New(set), &apps.ControllerRevision{}, nil, live)
	if err != nil || !moved || control.updateCalls != 1 {
		t.Fatalf("the next reconcile must move the recovered instance exactly once: moved=%v calls=%d err=%v", moved, control.updateCalls, err)
	}
}

func TestUpdateInstanceRecreatePodClearsStalePreparingUpdateNotReadyKey(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// A controller crash between the NotReady-key write and the PreparingUpdate
	// label write left only the readiness key behind: the label is empty while
	// RoleInstanceCustomReady still carries preUpdateHook.
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-partial-0",
			Namespace:       "default",
			UID:             types.UID("uid-partial-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "old-rev",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			ReadinessGates: []workloadsv1alpha2.RoleInstanceReadinessGate{
				{ConditionType: workloadsv1alpha2.RoleInstanceCustomReady},
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{{
				Type:    workloadsv1alpha2.RoleInstanceCustomReady,
				Status:  "False",
				Message: `[{"userAgent":"Lifecycle","key":"preUpdateHook"}]`,
			}},
		},
	}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "partial-set", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(instance).
		WithObjects(instance).
		Build()
	rc := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeStatelessInplaceControl{canUpdateInPlace: true},
		lifecycleControl: lifecycle.New(fakeClient),
		recorder:         record.NewFakeRecorder(10),
	}

	_, err := rc.moveInstanceSpecForRecreatePod(set, core.New(set), &apps.ControllerRevision{}, nil, instance)
	if err != nil {
		t.Fatalf("lifecycle recovery error = %v", err)
	}
	live := &workloadsv1alpha2.RoleInstance{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
		t.Fatalf("failed to read the live instance: %v", err)
	}
	cond := requireCustomReadyCondition(t, live)
	if cond.Status != "True" {
		t.Fatalf("RoleInstanceCustomReady must be True after clearing the stale preUpdateHook key, got %q (message %q)", cond.Status, cond.Message)
	}
	if strings.Contains(cond.Message, "preUpdateHook") {
		t.Fatalf("stale preUpdateHook key must be removed, got message %q", cond.Message)
	}
}

func TestUpdateSkipsStaleUpdateRescueForPreparingDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// An instance stuck in PreparingDelete with a stale preUpdate NotReady
	// key must stay on the PreparingDelete rescue path: the Normal transition
	// would remove the preDeleteHook key instead and prematurely flip the
	// hook-held deletion.
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-preparing-delete-0",
			Namespace:       "default",
			UID:             types.UID("uid-preparing-delete-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey:        "rev-old-aaa111",
				constants.RoleInstanceSetLifecycleStateKey: string(constants.RoleInstanceLifecycleStatePreparingDelete),
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{{
				Type:    workloadsv1alpha2.RoleInstanceCustomReady,
				Status:  "False",
				Message: `[{"userAgent":"Lifecycle","key":"preUpdateHook"}]`,
			}},
		},
	}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "preparing-delete-set", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(instance).
		WithObjects(instance).
		Build()
	rc := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeStatelessInplaceControl{canUpdateInPlace: true},
		lifecycleControl: lifecycle.New(fakeClient),
		recorder:         record.NewFakeRecorder(10),
	}

	patched, err := rc.rescueStalePreparingUpdate(set, instance)
	if err != nil {
		t.Fatalf("lifecycle recovery error = %v", err)
	}
	if patched {
		t.Fatal("the stale-update rescue must not run for a PreparingDelete label")
	}
	live := &workloadsv1alpha2.RoleInstance{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
		t.Fatalf("failed to read the live instance: %v", err)
	}
	if state := lifecycle.GetRoleInstanceLifecycleState(live); state != constants.RoleInstanceLifecycleStatePreparingDelete {
		t.Fatalf("the PreparingDelete label must be preserved, got %q", state)
	}
	if cond := requireCustomReadyCondition(t, live); !strings.Contains(cond.Message, "preUpdateHook") {
		t.Fatalf("the stale preUpdateHook key must be left for the PreparingDelete rescue path, got message %q", cond.Message)
	}
}

func TestUpdateDoesNotShortCircuitWhenStaleKeyCannotChange(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// The gate was dropped from spec.readinessGates after a crash left only
	// the stale preUpdateHook key; the label is already Normal. Reporting a
	// patch here would short-circuit every Update reconcile and stall the
	// rollout, while the key itself no longer gates readiness.
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-ungated-0",
			Namespace:       "default",
			UID:             types.UID("uid-ungated-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey:        "rev-old-aaa111",
				constants.RoleInstanceSetLifecycleStateKey: string(constants.RoleInstanceLifecycleStateNormal),
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{{
				Type:    workloadsv1alpha2.RoleInstanceCustomReady,
				Status:  "False",
				Message: `[{"userAgent":"Lifecycle","key":"preUpdateHook"}]`,
			}},
		},
	}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ungated-set", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Replicas: ptr.To[int32](1),
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			},
		},
	}
	oldRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-old-aaa111"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new-bbb222"}}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(instance).
		WithObjects(instance).
		Build()
	rc := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeStatelessInplaceControl{canUpdateInPlace: true},
		lifecycleControl: lifecycle.New(fakeClient),
		recorder:         record.NewFakeRecorder(10),
	}

	// The instance is outdated: Update must reach the spec move instead of
	// returning early after the (no-op) state refresh.
	err := rc.Update(set, oldRevision, updateRevision, []*apps.ControllerRevision{oldRevision}, []*workloadsv1alpha2.RoleInstance{instance})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if rc.inplaceControl.(*fakeStatelessInplaceControl).updateCalls != 1 {
		t.Fatalf("the rollout must proceed past the state refresh, got %d update calls", rc.inplaceControl.(*fakeStatelessInplaceControl).updateCalls)
	}

	// Persist the spec and revision the recording control would have written.
	instance.Labels[apps.ControllerRevisionHashLabelKey] = updateRevision.Name
	instance.Generation = 2
	instance.Spec.ReadinessGates = []workloadsv1alpha2.RoleInstanceReadinessGate{{ConditionType: workloadsv1alpha2.RoleInstanceCustomReady}}
	if err := fakeClient.Update(context.Background(), instance); err != nil {
		t.Fatal(err)
	}
	instance.Status.Conditions = append(instance.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{Type: workloadsv1alpha2.RoleInstanceReady, Status: "True"})
	if err := fakeClient.Status().Update(context.Background(), instance); err != nil {
		t.Fatal(err)
	}
	if IsInstanceReady(core.New(set), instance) {
		t.Fatal("stale hook should block the restored gate")
	}
	refresh := func() *workloadsv1alpha2.RoleInstance {
		t.Helper()
		if err := rc.Update(set, oldRevision, updateRevision, []*apps.ControllerRevision{oldRevision, updateRevision}, []*workloadsv1alpha2.RoleInstance{instance}); err != nil {
			t.Fatal(err)
		}
		live := &workloadsv1alpha2.RoleInstance{}
		if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
			t.Fatal(err)
		}
		return live
	}
	instance = refresh()
	if !lifecycle.HasPreparingUpdateNotReadyKey(instance) {
		t.Fatal("released the hook before the instance observed the restored gate")
	}
	instance.Status.ObservedGeneration = instance.Generation
	if err := fakeClient.Status().Update(context.Background(), instance); err != nil {
		t.Fatal(err)
	}
	live := refresh()
	if lifecycle.HasPreparingUpdateNotReadyKey(live) || !IsInstanceReady(core.New(set), live) {
		t.Fatalf("restored gate did not recover: %+v", live.Status.Conditions)
	}
}

func TestUpdateLeavesStalePreparingUpdateWithoutSelectedTarget(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-paused-0",
			Namespace:       "default",
			UID:             types.UID("uid-paused-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey:        "old-rev",
				constants.RoleInstanceSetLifecycleStateKey: string(constants.RoleInstanceLifecycleStatePreparingUpdate),
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			ReadinessGates: []workloadsv1alpha2.RoleInstanceReadinessGate{
				{ConditionType: workloadsv1alpha2.RoleInstanceCustomReady},
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{{
				Type:    workloadsv1alpha2.RoleInstanceCustomReady,
				Status:  "False",
				Message: `[{"userAgent":"Lifecycle","key":"preUpdateHook"}]`,
			}},
		},
	}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "paused-set", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type:   workloadsv1alpha2.RecreatePodUpdateStrategyType,
				Paused: true,
			},
		},
	}
	oldRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old-rev"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new-rev"}}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(instance).
		WithObjects(instance).
		Build()
	rc := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeStatelessInplaceControl{canUpdateInPlace: true},
		lifecycleControl: lifecycle.New(fakeClient),
		recorder:         record.NewFakeRecorder(10),
	}

	err := rc.Update(set, oldRevision, updateRevision, []*apps.ControllerRevision{oldRevision}, []*workloadsv1alpha2.RoleInstance{instance})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	live := &workloadsv1alpha2.RoleInstance{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
		t.Fatalf("failed to read the live instance: %v", err)
	}
	if live.ResourceVersion != instance.ResourceVersion {
		t.Fatal("paused rollout wrote lifecycle state")
	}
	set.Spec.UpdateStrategy.Paused = false
	set.Spec.Replicas = ptr.To[int32](1)
	if err := rc.Update(set, oldRevision, oldRevision, []*apps.ControllerRevision{oldRevision}, []*workloadsv1alpha2.RoleInstance{instance}); err != nil {
		t.Fatal(err)
	}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(instance), live); err != nil {
		t.Fatal(err)
	}
	if state := lifecycle.GetRoleInstanceLifecycleState(live); state != constants.RoleInstanceLifecycleStatePreparingUpdate {
		t.Fatalf("unexpected lifecycle transition without a selected target, got %q", state)
	}
	if cond := requireCustomReadyCondition(t, live); !strings.Contains(cond.Message, "preUpdateHook") {
		t.Fatalf("stale preUpdateHook key must be preserved without a selected target, got message %q", cond.Message)
	}
}

func TestUpdateInstanceRecreatePodMoveErrorKeepsInstance(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-0",
			Namespace:       "default",
			UID:             types.UID("uid-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "old-rev",
			},
		},
	}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-set", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
			},
		},
	}
	oldRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old-rev"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new-rev"}}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
	inplaceControl := &fakeStatelessInplaceControl{
		canUpdateInPlace: true,
		updateErr:        errors.New("transient update failure"),
	}
	rc := &realControl{
		Client:         fakeClient,
		inplaceControl: inplaceControl,
		recorder:       record.NewFakeRecorder(10),
	}
	coreCtrl := &fakeStatelessCoreControl{}

	// A transient spec-move failure must be retried, not turned into a
	// replacement: the instance is kept without the specified-delete label.
	_, err := rc.updateInstance(set, coreCtrl, updateRevision, []*apps.ControllerRevision{oldRevision}, instance)
	if err == nil || !strings.Contains(err.Error(), "transient update failure") {
		t.Fatalf("expected the move error to be returned, got %v", err)
	}
	if !strings.Contains(err.Error(), instance.Name) || !strings.Contains(err.Error(), updateRevision.Name) || len(rc.recorder.(*record.FakeRecorder).Events) != 0 {
		t.Fatalf("expected only a contextual error for the outer reconciler, got %v", err)
	}
	updated := &workloadsv1alpha2.RoleInstance{}
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, updated); err != nil {
		t.Fatalf("failed to get updated instance: %v", err)
	}
	if _, ok := updated.Labels[constants.RoleInstanceDeleteLabelKey]; ok {
		t.Fatal("a failed spec move must not fall back to specified-delete")
	}
}

func TestUpdateInstanceReplacesInstanceOnRoleTypeChange(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ from, to constants.RoleTemplateType }{
		{constants.ComponentsTemplateType, constants.LeaderWorkerSetTemplateType},
		{constants.LeaderWorkerSetTemplateType, constants.ComponentsTemplateType},
	} {
		t.Run(string(tt.from)+"To"+string(tt.to), func(t *testing.T) {
			set := &workloadsv1alpha2.RoleInstanceSet{}
			set.Labels = map[string]string{constants.RoleTypeLabelKey: string(tt.to)}
			set.Spec.UpdateStrategy.Type = workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType
			old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old"}}
			next := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new"}}
			ri := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
				Name: "role-change", Namespace: "default", UID: "role-change",
				Labels: map[string]string{apps.ControllerRevisionHashLabelKey: old.Name, constants.RoleTypeLabelKey: string(tt.from)},
			}}
			move := &fakeStatelessInplaceControl{canUpdateInPlace: true}
			rc := &realControl{
				Client:         fake.NewClientBuilder().WithScheme(scheme).WithObjects(ri).Build(),
				inplaceControl: move, recorder: record.NewFakeRecorder(10),
			}
			if _, err := rc.updateInstance(set, core.New(set), next, []*apps.ControllerRevision{old, next}, ri); err != nil {
				t.Fatal(err)
			}
			if move.updateCalls != 0 || ri.Labels[constants.RoleInstanceDeleteLabelKey] != "true" {
				t.Fatalf("expected replacement, got %d spec moves and labels %v", move.updateCalls, ri.Labels)
			}
		})
	}
}

func TestUpdateInstanceRecreatePodWithLifecycleKeepsReplacement(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-0",
			Namespace:       "default",
			UID:             types.UID("uid-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "old-rev",
			},
		},
	}

	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-set", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
			},
			Lifecycle: &workloadsv1alpha2.RoleInstanceSetLifecycle{},
		},
	}

	oldRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old-rev"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new-rev"}}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
	// Even when the spec could move, a lifecycle set must keep replacement so
	// its deletion hooks keep firing.
	inplaceControl := &fakeStatelessInplaceControl{canUpdateInPlace: true}

	rc := &realControl{
		Client:         fakeClient,
		inplaceControl: inplaceControl,
		recorder:       record.NewFakeRecorder(10),
	}
	coreCtrl := &fakeStatelessCoreControl{}

	_, err := rc.updateInstance(set, coreCtrl, updateRevision, []*apps.ControllerRevision{oldRevision}, instance)
	if err != nil {
		t.Fatalf("updateInstance() error = %v", err)
	}
	if inplaceControl.canUpdateCalls != 0 || inplaceControl.updateCalls != 0 {
		t.Fatalf("expected in-place control not called for a lifecycle set, got canUpdate=%d update=%d",
			inplaceControl.canUpdateCalls, inplaceControl.updateCalls)
	}
	updated := &workloadsv1alpha2.RoleInstance{}
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, updated); err != nil {
		t.Fatalf("failed to get updated instance: %v", err)
	}
	if _, ok := updated.Labels[constants.RoleInstanceDeleteLabelKey]; !ok {
		t.Fatal("expected specified-delete label to be set for a lifecycle set")
	}
}

func TestPartitionRollbackChecksOldTemplatePorts(t *testing.T) {
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Name: "partition", Namespace: "default"}}
	set.Spec.Replicas = ptr.To[int32](3)
	set.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(2))
	set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstr.FromInt32(1))
	set.Spec.UpdateStrategy.Type = workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType
	set.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker"}}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}
	oldSet := set.DeepCopy()
	oldSet.Spec.RoleInstanceTemplate.Components[0].Template.Annotations = map[string]string{
		"rolebasedgroup.workloads.x-k8s.io/port-allocator": `{"allocations":[{"name":"rpc","scope":"RoleScoped","env":"RPC"}]}`,
	}
	raw, err := json.Marshal(oldSet)
	if err != nil {
		t.Fatal(err)
	}
	old.Data.Raw = raw
	next := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	instances := make([]*workloadsv1alpha2.RoleInstance, 0, 3)
	for _, member := range []struct{ name, hash string }{{"a", "old"}, {"b", "new"}, {"c", "new"}} {
		instance := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
			Name: member.name, Labels: map[string]string{apps.ControllerRevisionHashLabelKey: member.hash},
		}}
		instance.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{{Type: workloadsv1alpha2.RoleInstanceReady, Status: "True"}}
		instances = append(instances, instance)
	}
	rc := &realControl{inplaceControl: &fakeStatelessInplaceControl{}, recorder: record.NewFakeRecorder(10)}
	err = rc.Update(set, old, next, []*apps.ControllerRevision{old, next}, instances)
	if err == nil || !strings.Contains(err.Error(), "worker.rpc") {
		t.Fatalf("rollback must check the old template before deleting a serving member: %v", err)
	}
}

func TestSurgeWaitsForSharedPort(t *testing.T) {
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Name: "ports", Namespace: "default"}}
	set.Spec.Replicas = ptr.To[int32](1)
	set.Spec.UpdateStrategy.MaxSurge = ptr.To(intstr.FromInt32(1))
	set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstr.FromInt32(1))
	current := set.DeepCopy()
	set.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker"}}
	set.Spec.RoleInstanceTemplate.Components[0].Template.Annotations = map[string]string{
		"rolebasedgroup.workloads.x-k8s.io/port-allocator": `{"allocations":[{"name":"rpc","scope":"RoleScoped","env":"RPC"}]}`,
	}
	instance := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
		Name: "ports-old", Labels: map[string]string{apps.ControllerRevisionHashLabelKey: "old"},
	}}
	instance.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{{Type: workloadsv1alpha2.RoleInstanceReady, Status: "True"}}
	rc := &realControl{recorder: record.NewFakeRecorder(10)}
	scaled, err := rc.Scale(current, set, "old", "new", []*workloadsv1alpha2.RoleInstance{instance})
	if scaled || err == nil || !strings.Contains(err.Error(), "worker.rpc") {
		t.Fatalf("missing shared port must prevent surge creation, got scaled=%v err=%v", scaled, err)
	}
}

func TestUpdateInstanceRecreatePodSkipsInPlace(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-0",
			Namespace:       "default",
			UID:             types.UID("uid-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "old-rev",
			},
		},
	}

	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-set", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
			},
		},
	}

	oldRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old-rev"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new-rev"}}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
	inplaceControl := &fakeStatelessInplaceControl{}

	rc := &realControl{
		Client:         fakeClient,
		inplaceControl: inplaceControl,
		recorder:       record.NewFakeRecorder(10),
	}

	// coreControl with a minimal RoleInstanceSet (no UpdateStrategy.InPlaceUpdateStrategy)
	coreCtrl := &fakeStatelessCoreControl{}

	_, err := rc.updateInstance(set, coreCtrl, updateRevision, []*apps.ControllerRevision{oldRevision}, instance)
	if err != nil {
		t.Fatalf("updateInstance() error = %v", err)
	}
	// The shape check runs, but the spec cannot move, so the instance is
	// replaced through specified-delete instead of being updated in place.
	if inplaceControl.canUpdateCalls != 1 || inplaceControl.updateCalls != 0 {
		t.Fatalf("expected only the shape check without a spec move, got canUpdate=%d update=%d",
			inplaceControl.canUpdateCalls, inplaceControl.updateCalls)
	}
	// Verify specified-delete label was applied
	updated := &workloadsv1alpha2.RoleInstance{}
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, updated); err != nil {
		t.Fatalf("failed to get updated instance: %v", err)
	}
	if _, ok := updated.Labels[constants.RoleInstanceDeleteLabelKey]; !ok {
		t.Fatal("expected specified-delete label to be set on instance")
	}
}

func TestUpdateInstanceInPlaceStampsGracePolicy(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-0",
			Namespace:       "default",
			UID:             types.UID("uid-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "old-rev",
			},
		},
	}

	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-set", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type:                  workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType,
				InPlaceUpdateStrategy: &workloadsv1alpha2.RoleInstanceSetInPlaceUpdateStrategy{GracePeriodSeconds: 30},
			},
		},
	}

	oldRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old-rev"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new-rev"}}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
	inplaceControl := &fakeStatelessInplaceControl{canUpdateInPlace: true}

	rc := &realControl{
		Client:         fakeClient,
		inplaceControl: inplaceControl,
		recorder:       record.NewFakeRecorder(10),
	}
	coreCtrl := &fakeStatelessCoreControl{}

	_, err := rc.updateInstance(set, coreCtrl, updateRevision, []*apps.ControllerRevision{oldRevision}, instance)
	if err != nil {
		t.Fatalf("updateInstance() error = %v", err)
	}
	policy := instance.Spec.GetUpdatePolicy()
	if policy.InPlaceUpdatePolicy == nil || policy.InPlaceUpdatePolicy.GracePeriodSeconds != 30 {
		t.Fatalf("expected grace period 30 to be stamped on the stateless in-place move, got %+v", instance.Spec.UpdatePolicy)
	}
}

func TestUpdateInstanceStripsTemplateUpdatePolicyOnInPlaceUpdate(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// A directly written value (mirroring the user-editable template) must not
	// survive the stateless in-place spec replacement.
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "inst-0",
			Namespace:       "default",
			UID:             types.UID("uid-0"),
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "old-rev",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
		},
	}

	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-set",
			Namespace: "default",
			Annotations: map[string]string{
				constants.RoleInplaceUpdateGracePeriodSecondsKey: "30",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type: workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType,
			},
		},
	}

	oldRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old-rev"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new-rev"}}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
	inplaceControl := &fakeStatelessInplaceControl{canUpdateInPlace: true}

	rc := &realControl{
		Client:         fakeClient,
		inplaceControl: inplaceControl,
		recorder:       record.NewFakeRecorder(10),
	}
	coreCtrl := &fakeStatelessCoreControl{}

	_, err := rc.updateInstance(set, coreCtrl, updateRevision, []*apps.ControllerRevision{oldRevision}, instance)
	if err != nil {
		t.Fatalf("updateInstance() error = %v", err)
	}
	if inplaceControl.updateCalls != 1 {
		t.Fatalf("expected in-place update called once, got %d", inplaceControl.updateCalls)
	}
	// A default strategy renders nil; a grace-period strategy stamps the
	// controller-owned snapshot (spec-first at the RoleInstance controller).
	if instance.Spec.UpdatePolicy != nil {
		t.Fatalf("default strategy must keep the policy unset, got %+v", instance.Spec.UpdatePolicy)
	}
	if instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey] != "30" {
		t.Fatalf("the set-owned grace annotation must be re-synced on the in-place spec move, got %q",
			instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey])
	}
}

// fakeStatelessCoreControl satisfies core.Control just enough for updateInstance.
type fakeStatelessCoreControl struct{}

func (f *fakeStatelessCoreControl) IsInitializing() bool { return false }

func (f *fakeStatelessCoreControl) SetRevisionTemplate(_ map[string]interface{}, _ map[string]interface{}) {
}

func (f *fakeStatelessCoreControl) ApplyRevisionPatch(_ []byte) (*workloadsv1alpha2.RoleInstanceSet, error) {
	return nil, nil
}

func (f *fakeStatelessCoreControl) Selector() labels.Selector { return labels.Everything() }

func (f *fakeStatelessCoreControl) IsReadyToScale() bool { return true }

func (f *fakeStatelessCoreControl) NewVersionedInstances(_, _ *workloadsv1alpha2.RoleInstanceSet, _, _ string, _, _ int, _ []string) ([]*workloadsv1alpha2.RoleInstance, error) {
	return nil, nil
}

func (f *fakeStatelessCoreControl) IsInstanceUpdatePaused(_ *workloadsv1alpha2.RoleInstance) bool {
	return false
}

func (f *fakeStatelessCoreControl) IsInstanceUpdateReady(_ *workloadsv1alpha2.RoleInstance, _ int32) bool {
	return true
}

func (f *fakeStatelessCoreControl) GetInstancesSortFunc(_ []*workloadsv1alpha2.RoleInstance, _ []int) func(i, j int) bool {
	return func(i, j int) bool { return false }
}

func (f *fakeStatelessCoreControl) GetUpdateOptions() *inplaceupdate.UpdateOptions {
	return &inplaceupdate.UpdateOptions{}
}

func (f *fakeStatelessCoreControl) ExtraStatusCalculation(_ *workloadsv1alpha2.RoleInstanceSetStatus, _ []*workloadsv1alpha2.RoleInstance) error {
	return nil
}

func (f *fakeStatelessCoreControl) ValidateInstanceSetUpdate(_, _ *workloadsv1alpha2.RoleInstanceSet) error {
	return nil
}

func TestRecreateBudgetRejectsStaleReady(t *testing.T) {
	moved := &workloadsv1alpha2.RoleInstance{}
	moved.Generation = 2
	moved.Status.ObservedGeneration = 1
	moved.Labels = map[string]string{apps.ControllerRevisionHashLabelKey: "new"}
	moved.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	moved.Spec.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker"}}
	moved.Status.ComponentStatuses = []workloadsv1alpha2.RoleInstanceComponentStatus{{Name: "worker", Size: 1, ReadyReplicas: 1, UpdatedReplicas: 1}}
	moved.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{{Type: workloadsv1alpha2.RoleInstanceReady, Status: "True"}}

	moved.Labels[constants.RoleInstanceSetLifecycleStateKey] = string(constants.RoleInstanceLifecycleStateNormal)
	moved.Spec.ReadinessGates = []workloadsv1alpha2.RoleInstanceReadinessGate{{ConditionType: workloadsv1alpha2.RoleInstanceInPlaceUpdateReady}}
	moved.Status.Conditions = append(moved.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{Type: workloadsv1alpha2.RoleInstanceInPlaceUpdateReady, Status: "True"})
	other := moved.DeepCopy()
	other.Generation = 1
	other.Labels[apps.ControllerRevisionHashLabelKey] = "old"
	// An old status retry restored both Ready conditions after the first spec move.
	check := func(want int) {
		t.Helper()
		indexes := limitUpdateIndexes(core.New(&workloadsv1alpha2.RoleInstanceSet{}), 0, expectationDiffs{updateNum: 1, updateMaxUnavailable: 1}, []int{1}, []*workloadsv1alpha2.RoleInstance{moved, other}, "new")
		if len(indexes) != want {
			t.Fatalf("expected %d selectable instances, got %v", want, indexes)
		}
	}
	check(0)
	moved.Status.ObservedGeneration = 2
	moved.Status.ComponentStatuses[0].UpdatedReplicas = 0
	check(0)
	moved.Status.ComponentStatuses[0].UpdatedReplicas = 1
	check(1)
}

func TestCanceledDeleteReleasesRecreatePodBudget(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	set := &workloadsv1alpha2.RoleInstanceSet{}
	set.Spec.Replicas = ptr.To[int32](2)
	set.Spec.UpdateStrategy.Type = workloadsv1alpha2.RecreatePodUpdateStrategyType
	ri := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
		Name: "cancel-delete", Namespace: "default", UID: "cancel-delete",
		Labels: map[string]string{apps.ControllerRevisionHashLabelKey: "old"},
	}}
	ri.Spec.ReadinessGates = []workloadsv1alpha2.RoleInstanceReadinessGate{{ConditionType: workloadsv1alpha2.RoleInstanceCustomReady}}
	ri.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
		{Type: workloadsv1alpha2.RoleInstanceReady, Status: "True"},
		{Type: workloadsv1alpha2.RoleInstanceCustomReady, Status: "True"},
	}
	other := ri.DeepCopy()
	other.Name, other.UID = "other", "other"
	lifecycle.SetRoleInstanceLifecycle(constants.RoleInstanceLifecycleStatePreparingDelete)(ri)
	ri.Status.Conditions[1].Status = "False"
	ri.Status.Conditions[1].Message = `[{"userAgent":"Lifecycle","key":"preDeleteHook"}]`
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri).WithObjects(ri).Build()
	move := &fakeStatelessInplaceControl{canUpdateInPlace: true}
	rc := &realControl{
		Client: c, lifecycleControl: lifecycle.New(c),
		recorder: record.NewFakeRecorder(10), inplaceControl: move,
	}

	// The set restored its replica count and removed lifecycle during the drain.
	instances := []*workloadsv1alpha2.RoleInstance{ri, other}
	_, preDelete, count := getPlannedDeletedInstances(set, instances)
	if changed, err := rc.managePreparingDelete(set, instances, preDelete, count); err != nil || !changed {
		t.Fatalf("cancel deletion: changed=%v err=%v", changed, err)
	}
	live := &workloadsv1alpha2.RoleInstance{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(ri), live); err != nil {
		t.Fatal(err)
	}
	if lifecycle.GetRoleInstanceLifecycleState(live) != constants.RoleInstanceLifecycleStateNormal || requireCustomReadyCondition(t, live).Status != "True" {
		t.Fatalf("canceled drain left a lifecycle hold: %v", live.Status.Conditions)
	}
	control := core.New(set)
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "new"}}
	if moved, err := rc.moveInstanceSpecForRecreatePod(set, control, target, nil, live); err != nil || !moved || move.updateCalls != 1 {
		t.Fatalf("move spec: moved=%v calls=%d err=%v", moved, move.updateCalls, err)
	}
	// The recording update control only applies the policy. Model the revision label after the move.
	live.Labels[apps.ControllerRevisionHashLabelKey] = target.Name
	instances[0] = live
	indexes := limitUpdateIndexes(control, 0, expectationDiffs{updateNum: 1, updateMaxUnavailable: 1}, []int{1}, instances, target.Name)
	if len(indexes) != 1 || indexes[0] != 1 {
		t.Fatalf("expected next replica to be eligible, got %v", indexes)
	}
}

func TestInterruptedDeleteAfterRecreatePodMove(t *testing.T) {
	for _, external := range []bool{false, true} {
		scheme := runtime.NewScheme()
		if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		set := &workloadsv1alpha2.RoleInstanceSet{}
		set.Spec.UpdateStrategy.Type = workloadsv1alpha2.RecreatePodUpdateStrategyType
		// The scale-in wrote the hold but failed to patch PreparingDelete.
		// The next rollout kept the RI and its custom readiness gate.
		ri := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
			Name: "interrupted", Namespace: "default", UID: "interrupted", Generation: 2,
			Labels: map[string]string{apps.ControllerRevisionHashLabelKey: "new"},
		}}
		lifecycle.SetRoleInstanceLifecycle(constants.RoleInstanceLifecycleStateNormal)(ri)
		ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
		ri.Spec.ReadinessGates = []workloadsv1alpha2.RoleInstanceReadinessGate{{ConditionType: workloadsv1alpha2.RoleInstanceCustomReady}}
		ri.Status.ObservedGeneration = ri.Generation - 1
		msg := `[{"userAgent":"Lifecycle","key":"preDeleteHook"}]`
		if external {
			msg = `[{"userAgent":"Lifecycle","key":"preDeleteHook"},{"userAgent":"external","key":"preDeleteHook"}]`
		}
		ri.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
			{Type: workloadsv1alpha2.RoleInstanceReady, Status: "True"},
			{Type: workloadsv1alpha2.RoleInstanceCustomReady, Status: "False", Message: msg},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ri).WithObjects(ri).Build()
		rc := &realControl{Client: c, lifecycleControl: lifecycle.New(c), inplaceControl: &fakeStatelessInplaceControl{}}
		control := core.New(set)
		if changed, _, err := rc.refreshInstanceState(set, control, ri); err != nil || changed {
			t.Fatalf("unexpected cleanup before convergence: changed=%t err=%v", changed, err)
		}
		ri.Status.ObservedGeneration = ri.Generation
		if err := c.Status().Update(context.Background(), ri); err != nil {
			t.Fatal(err)
		}
		if changed, _, err := rc.refreshInstanceState(set, control, ri); err != nil || !changed {
			t.Fatalf("cleanup after convergence: changed=%t err=%v", changed, err)
		}
		live := &workloadsv1alpha2.RoleInstance{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(ri), live); err != nil {
			t.Fatal(err)
		}
		if changed, _, err := rc.refreshInstanceState(set, control, live); err != nil || changed {
			t.Fatalf("unexpected repeated cleanup: changed=%t err=%v", changed, err)
		}
		cond := requireCustomReadyCondition(t, live)
		if strings.Contains(cond.Message, "Lifecycle") || strings.Contains(cond.Message, "external") != external || IsInstanceReady(control, live) == external {
			t.Fatalf("external=%v: unexpected custom readiness: %+v", external, cond)
		}
	}
}
