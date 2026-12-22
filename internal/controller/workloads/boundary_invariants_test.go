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
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	constants "sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/scheduler"
	"sigs.k8s.io/rbgs/pkg/scheduler/common"
	"sigs.k8s.io/rbgs/pkg/utils"
)

// These tests state the invariants the coordinated rolling boundary has to hold, one per test, so a
// derivation can be judged against them rather than against the arithmetic it replaced.
//
// Each drives the real entry point with a shaped RBG and child, so the same test can be run against
// an older head and against the derivation.

func boundaryFixture(t *testing.T, roles []workloadsv1alpha2.RoleSpec, rule workloadsv1alpha2.CoordinatedPolicyRule) (*RoleBasedGroupReconciler, *workloadsv1alpha2.RoleBasedGroup, *workloadsv1alpha2.CoordinatedPolicy) {
	t.Helper()
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default", UID: "uid-1"},
		Spec:       workloadsv1alpha2.RoleBasedGroupSpec{Roles: roles},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
		Spec:       workloadsv1alpha2.CoordinatedPolicySpec{Policies: []workloadsv1alpha2.CoordinatedPolicyRule{rule}},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	cli := fake.NewClientBuilder().WithScheme(scheme).Build()
	return &RoleBasedGroupReconciler{client: cli, apiReader: cli, scheme: scheme}, rbg, policy
}

// I3 - the band. After a round, no two coordinated roles differ by more than maxSkew updated
// replicas, measured on the counts they render with.
func TestInvariant_BandHoldsOnEveryRound(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	skew := intstr.FromInt32(1)
	rule := workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "rule",
		Roles: []string{"a", "b"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &skew},
		},
	}
	r, rbg, policy := boundaryFixture(t, []workloadsv1alpha2.RoleSpec{
		{Name: "a", Replicas: replicas(4)},
		{Name: "b", Replicas: replicas(4)},
	}, rule)

	updated := map[string]int32{"a": 0, "b": 0}
	partition := map[string]int32{"a": 0, "b": 0}
	hash := "target"
	for round := 1; round <= 6; round++ {
		roleStatuses := []workloadsv1alpha2.RoleStatus{
			{Name: "a", Replicas: 4, UpdatedReplicas: updated["a"], ReadyReplicas: 4},
			{Name: "b", Replicas: 4, UpdatedReplicas: updated["b"], ReadyReplicas: 4},
		}
		childA := heldRoleInstanceSet(rbg, "a", hash, updated["a"])
		childA.Spec.Replicas = replicas(4)
		childA.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(partition["a"]))
		childB := heldRoleInstanceSet(rbg, "b", hash, updated["b"])
		childB.Spec.Replicas = replicas(4)
		childB.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(partition["b"]))
		r.client = fake.NewClientBuilder().WithScheme(r.scheme).WithObjects(childA, childB).Build()
		r.apiReader = r.client

		strategies, err := r.CalculateRollingUpdateForAllCoordination(
			context.Background(), rbg, policy, roleStatuses, nil, nil,
			map[string]string{"a": hash, "b": hash}, nil,
		)
		require.NoError(t, err, "round %d", round)
		for _, role := range []string{"a", "b"} {
			require.NotNil(t, strategies[role].Partition, "round %d: %s has no partition", round, role)
			partition[role] = strategies[role].Partition.IntVal
			updated[role] = max(updated[role], 4-partition[role])
		}
		assert.LessOrEqual(t, abs32(updated["a"]-updated["b"]), skew.IntVal,
			"round %d: skew between a (%d) and b (%d) exceeds maxSkew", round, updated["a"], updated["b"])
	}
}

// simulatedInstances returns the RoleInstances a child owns after a rollout that reached the given
// partition: every position at or above it carries the update revision, the rest the previous one.
// The projection reads the updated positions from these objects, so a harness that models a
// partially updated stateful role has to supply them: without them the controller cannot tell which
// positions are updated and holds the partition it finds instead of advancing.
func simulatedInstances(
	child *workloadsv1alpha2.RoleInstanceSet, replicas, partition int32, updateRevision string,
) []client.Object {
	out := make([]client.Object, 0, replicas)
	for position := int32(0); position < replicas; position++ {
		revision := updateRevision + "-previous"
		if position >= partition {
			revision = updateRevision
		}
		out = append(out, &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-%d", child.Name, position),
				Namespace: child.Namespace,
				Labels: map[string]string{
					appsv1.ControllerRevisionHashLabelKey: revision,
					constants.RoleInstanceIndexLabelKey:   strconv.Itoa(int(position)),
				},
			},
		})
	}
	return out
}

// I4 - liveness. With no pins, no unreadable input and a reachable band, a coordinated rollout of two
// stateful roles finishes: every role reaches the full updated count in a bounded number of rounds.
// This is the invariant the partition floor violated: it kept a role at the boundary its child
// rendered with, which for a role that had updated nothing is the full count, so the pair froze.
func TestInvariant_SerialRolloutOfTwoStatefulRolesFinishes(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	skew := intstr.FromInt32(1)
	rule := workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "rule",
		Roles: []string{"a", "b"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &skew},
		},
	}
	r, rbg, policy := boundaryFixture(t, []workloadsv1alpha2.RoleSpec{
		{Name: "a", Replicas: replicas(4)},
		{Name: "b", Replicas: replicas(4)},
	}, rule)

	updated := map[string]int32{"a": 0, "b": 0}
	partition := map[string]int32{"a": 0, "b": 0}
	hash := "target"
	finished := false
	for round := 1; round <= 12 && !finished; round++ {
		roleStatuses := []workloadsv1alpha2.RoleStatus{
			{Name: "a", Replicas: 4, UpdatedReplicas: updated["a"], ReadyReplicas: 4},
			{Name: "b", Replicas: 4, UpdatedReplicas: updated["b"], ReadyReplicas: 4},
		}
		childA := heldRoleInstanceSet(rbg, "a", hash, updated["a"])
		childA.Spec.Replicas = replicas(4)
		childA.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(partition["a"]))
		childB := heldRoleInstanceSet(rbg, "b", hash, updated["b"])
		childB.Spec.Replicas = replicas(4)
		childB.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(partition["b"]))
		r.client = fake.NewClientBuilder().WithScheme(r.scheme).WithObjects(childA, childB).Build()
		r.apiReader = r.client

		strategies, err := r.CalculateRollingUpdateForAllCoordination(
			context.Background(), rbg, policy, roleStatuses, nil, nil,
			map[string]string{"a": hash, "b": hash}, nil,
		)
		require.NoError(t, err, "round %d", round)
		for _, role := range []string{"a", "b"} {
			require.NotNil(t, strategies[role].Partition, "round %d: %s has no partition", round, role)
			partition[role] = strategies[role].Partition.IntVal
			updated[role] = max(updated[role], 4-partition[role])
		}
		finished = updated["a"] == 4 && updated["b"] == 4
	}
	assert.True(t, finished,
		"the rollout has to finish: after 12 rounds a is at %d of 4 and b at %d of 4", updated["a"], updated["b"])
}

// I2 - no rollback, and no release. Two things: a role never loses an instance it already updated,
// and a role whose band has no headroom does not advance while the role it is paced against stands
// still. Monotonicity alone cannot see the second, which is the shape the two Musts cite: the hold
// was released and the role advanced on top of the instances it already had.
func TestInvariant_RolloutNeverRollsBackOrReleasesTheHold(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	skew := intstr.FromInt32(1)
	rule := workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "rule",
		Roles: []string{"a", "b"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &skew},
		},
	}
	r, rbg, policy := boundaryFixture(t, []workloadsv1alpha2.RoleSpec{
		{Name: "a", Replicas: replicas(4)},
		{Name: "b", Replicas: replicas(4)},
	}, rule)

	// b never advances: its child keeps the partition it was given and reports nothing updated, so
	// the pair sits at the skew limit from the first round the band lets a move.
	updated := map[string]int32{"a": 0, "b": 0}
	partition := map[string]int32{"a": 0, "b": 0}
	hash := "target"
	for round := 1; round <= 6; round++ {
		roleStatuses := []workloadsv1alpha2.RoleStatus{
			{Name: "a", Replicas: 4, UpdatedReplicas: updated["a"], ReadyReplicas: 4},
			{Name: "b", Replicas: 4, UpdatedReplicas: 0, ReadyReplicas: 4},
		}
		childA := heldRoleInstanceSet(rbg, "a", hash, updated["a"])
		childA.Spec.Replicas = replicas(4)
		childA.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(partition["a"]))
		childB := heldRoleInstanceSet(rbg, "b", hash, 0)
		childB.Spec.Replicas = replicas(4)
		childB.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(partition["b"]))
		r.client = fake.NewClientBuilder().WithScheme(r.scheme).WithObjects(childA, childB).Build()
		r.apiReader = r.client

		strategies, err := r.CalculateRollingUpdateForAllCoordination(
			context.Background(), rbg, policy, roleStatuses, nil, nil,
			map[string]string{"a": hash, "b": hash}, nil,
		)
		require.NoError(t, err, "round %d", round)
		require.NotNil(t, strategies["a"].Partition, "round %d: a has no partition", round)
		partition["a"] = strategies["a"].Partition.IntVal
		if strategies["b"].Partition != nil {
			partition["b"] = strategies["b"].Partition.IntVal
		}
		previous := updated["a"]
		updated["a"] = max(updated["a"], 4-partition["a"])
		assert.GreaterOrEqual(t, updated["a"], previous,
			"round %d: a lost an instance it had already updated (%d -> %d)", round, previous, updated["a"])
		assert.LessOrEqual(t, updated["a"], updated["b"]+skew.IntVal,
			"round %d: a advanced to %d while b stands at %d, past the skew the rule allows",
			round, updated["a"], updated["b"])
	}
	assert.Equal(t, int32(1), updated["a"],
		"a has to reach the one instance the band allows against a stalled b and then hold there, not advance round after round")
}

// I5 - unknown progress. A child whose status has not caught up with its own generation does not
// establish that the role has updated nothing: the boundary it renders with is the hold to keep, and
// recomputing a hold from a zero count releases it.
func TestInvariant_UnknownProgressKeepsTheHoldTheChildRendersWith(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	skew := intstr.FromInt32(2)
	rule := workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "rule",
		Roles: []string{"a", "b"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &skew},
		},
	}
	r, rbg, policy := boundaryFixture(t, []workloadsv1alpha2.RoleSpec{
		{Name: "a", Replicas: replicas(4)},
		{Name: "b", Replicas: replicas(4)},
	}, rule)

	// a renders four replicas with a partition of three and has been given a new generation, so its
	// status still describes the previous one and says nothing about the rollout it just started.
	childA := heldRoleInstanceSet(rbg, "a", "target", 0)
	childA.Spec.Replicas = replicas(4)
	childA.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(3))
	childA.Generation = 4
	childA.Status.ObservedGeneration = 3
	childB := heldRoleInstanceSet(rbg, "b", "target", 0)
	childB.Spec.Replicas = replicas(4)
	r.client = fake.NewClientBuilder().WithScheme(r.scheme).WithObjects(childA, childB).Build()
	r.apiReader = r.client

	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 0, ReadyReplicas: 4},
		{Name: "b", Replicas: 4, UpdatedReplicas: 0, ReadyReplicas: 4},
	}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(
		context.Background(), rbg, policy, roleStatuses, nil, nil,
		map[string]string{"a": "target", "b": "target"}, nil,
	)
	require.NoError(t, err)
	require.NotNil(t, strategies["a"].Partition)
	assert.Equal(t, int32(3), strategies["a"].Partition.IntVal,
		"the boundary has to stay at the one the child renders with instead of being recomputed from a count that has not caught up")
}

// I1 - retained updated positions. A stateful role that already updated an ordinal keeps it when the
// boundary moves past it on a scale-up: the ordinal sits below the new boundary and stays updated.
func TestInvariant_RetainedUpdatedOrdinalSurvivesAScaleUp(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	skew := intstr.FromInt32(2)
	rule := workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "rule",
		Roles: []string{"a", "b"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
				MaxSkew:         &skew,
				ParallelAdvance: ptr.To(true),
			},
		},
	}
	r, rbg, policy := boundaryFixture(t, []workloadsv1alpha2.RoleSpec{
		{Name: "a", Replicas: replicas(4)},
		{Name: "b", Replicas: replicas(8)},
	}, rule)

	// a is observed at one of four with ordinal three updated, and is scaled to eight; b has not
	// moved. The boundary for a has to leave ordinal three updated.
	childA := heldRoleInstanceSet(rbg, "a", "target", 1)
	childA.Spec.Replicas = replicas(4)
	childA.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(3))
	childB := heldRoleInstanceSet(rbg, "b", "target", 0)
	childB.Spec.Replicas = replicas(8)
	r.client = fake.NewClientBuilder().WithScheme(r.scheme).WithObjects(childA, childB).Build()
	r.apiReader = r.client

	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 4},
		{Name: "b", Replicas: 8, UpdatedReplicas: 0, ReadyReplicas: 8},
	}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(
		context.Background(), rbg, policy, roleStatuses, nil, map[string]int32{"a": 8},
		map[string]string{"a": "target", "b": "target"}, nil,
	)
	require.NoError(t, err)
	require.NotNil(t, strategies["a"].Partition)
	assert.Greater(t, strategies["a"].Partition.IntVal, int32(3),
		"the boundary has to sit above ordinal three so the ordinal the role already updated stays updated")
}

// I7 - scoped failure. A role whose template patch cannot be merged does not change the partition of
// a role that has no such patch: the failure belongs to the role that owns it.
func TestInvariant_UnmergeablePatchDoesNotBlockAnotherRole(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	skew := intstr.FromInt32(1)
	rule := workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "rule",
		Roles: []string{"a", "b"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &skew},
		},
	}
	r, rbg, policy := boundaryFixture(t, []workloadsv1alpha2.RoleSpec{
		{Name: "a", Replicas: replicas(4)},
		{Name: "b", Replicas: replicas(4)},
	}, rule)

	childA := heldRoleInstanceSet(rbg, "a", "target", 0)
	childA.Spec.Replicas = replicas(4)
	childB := heldRoleInstanceSet(rbg, "b", "target", 0)
	childB.Spec.Replicas = replicas(4)
	r.client = fake.NewClientBuilder().WithScheme(r.scheme).WithObjects(childA, childB).Build()
	r.apiReader = r.client

	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 0, ReadyReplicas: 4},
		{Name: "b", Replicas: 4, UpdatedReplicas: 0, ReadyReplicas: 4},
	}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(
		context.Background(), rbg, policy, roleStatuses, nil, nil,
		map[string]string{"a": "target", "b": "target"}, nil,
	)
	require.NoError(t, err)
	require.NotNil(t, strategies["b"].Partition,
		"role b has to keep its strategy when role a is the one with the problem")
}

// I6 - decoration evidence. A child that carries the pod-group marker is not thereby shown to
// render the scheduling fields this controller would write now. Both plugins inject schedulerName
// into every role in the group, in-gang or not, so a role the gang leaves out has no marker to
// compare while its schedulerName was injected all the same, and a child rendered while a different
// plugin or profile was configured keeps its marker with a stale name under it.
func TestInvariant_GangMarkerAloneDoesNotEstablishTheSchedulingFields(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default", UID: "uid-1"},
	}
	role := &workloadsv1alpha2.RoleSpec{Name: "a"}
	// An empty Roles set covers every role, which is the shape the legacy annotation resolves to.
	strategy := &common.GangStrategy{}
	ris := heldRoleInstanceSet(rbg, "a", "target", 0)
	ris.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{{
		Name: "component0",
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{scheduler.VolcanoPodGroupAnnotationKey: rbg.Name},
			},
			Spec: corev1.PodSpec{SchedulerName: "volcano"},
		},
	}}
	assert.False(t, gangDecorationMismatch(rbg, role, ris, strategy, "volcano", true),
		"a child carrying the marker and the schedulerName the plugin writes is not a mismatch")

	// The same child, rendered while the controller ran a different plugin: the marker is still
	// there, and the field it would render with now is not.
	ris.Spec.RoleInstanceTemplate.Components[0].Template.Spec.SchedulerName = "scheduler-plugins-scheduler"
	assert.True(t, gangDecorationMismatch(rbg, role, ris, strategy, "volcano", true),
		"the marker cannot establish the scheduling fields when the schedulerName differs")

	// A plugin that injects no schedulerName leaves the field to the cluster and the role template,
	// so it is not evidence of a change either way.
	assert.False(t, gangDecorationMismatch(rbg, role, ris, strategy, "", false),
		"nothing was injected, so the schedulerName is not the controller's to compare")
}

// I1, at the revision boundary: switching a role from an inline template to a shared one that
// renders the same Pod template is not a template change. The projection has to credit the progress
// the child already made instead of reading its label as the previous template's.
func TestInvariant_TemplateFormSwitchKeepsTheCreditedProgress(t *testing.T) {
	ctx := context.Background()
	podTemplate := func(image string) *corev1.PodTemplateSpec {
		return &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: image}}},
		}
	}
	inline := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default", UID: "uid-1"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{
			{Name: "a", Replicas: ptr.To(int32(4)), Pattern: workloadsv1alpha2.Pattern{
				StandalonePattern: &workloadsv1alpha2.StandalonePattern{
					TemplateSource: workloadsv1alpha2.TemplateSource{Template: podTemplate("nginx:v1")},
				},
			}},
			{Name: "b", Replicas: ptr.To(int32(4)), Pattern: workloadsv1alpha2.Pattern{
				StandalonePattern: &workloadsv1alpha2.StandalonePattern{
					TemplateSource: workloadsv1alpha2.TemplateSource{Template: podTemplate("nginx:v1")},
				},
			}},
		}},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(inline).Build()

	inlineRevision, err := utils.NewRevision(ctx, cli, inline, nil)
	require.NoError(t, err)
	require.NoError(t, cli.Create(ctx, inlineRevision))
	inlineHashes, err := utils.GetRolesRevisionHash(inlineRevision)
	require.NoError(t, err)

	// The same group, written the other way: both roles reference one shared template whose Pod
	// template is the one they carried inline.
	switched := inline.DeepCopy()
	switched.Spec.RoleTemplates = []workloadsv1alpha2.RoleTemplate{{Name: "shared", Template: *podTemplate("nginx:v1")}}
	for i := range switched.Spec.Roles {
		switched.Spec.Roles[i].Pattern = workloadsv1alpha2.Pattern{
			StandalonePattern: &workloadsv1alpha2.StandalonePattern{
				TemplateSource: workloadsv1alpha2.TemplateSource{TemplateRef: &workloadsv1alpha2.TemplateRef{Name: "shared"}},
			},
		}
	}
	switchedRevision, err := utils.NewRevision(ctx, cli, switched, inlineRevision)
	require.NoError(t, err)
	switchedHashes, err := utils.GetRolesRevisionHash(switchedRevision)
	require.NoError(t, err)
	switchedProjection, err := utils.GetRolesTemplateHash(switchedRevision)
	require.NoError(t, err)
	require.NotEqual(t, inlineHashes["a"], switchedHashes["a"],
		"the persisted label covers the form the role was written in, so the switch moves it")

	// Both children still render the inline label, and both are one of four into the rollout.
	children := map[string]*workloadsv1alpha2.RoleInstanceSet{}
	for _, name := range []string{"a", "b"} {
		role := &workloadsv1alpha2.RoleSpec{Name: name}
		children[name] = &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:       switched.GetWorkloadName(role),
				Namespace:  switched.Namespace,
				Generation: 2,
				Labels:     map[string]string{fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, name): inlineHashes[name]},
			},
			Spec: workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To(int32(4))},
			Status: workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: 2, Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 4,
				UpdateRevision: "rev-2",
			},
		}
	}
	// One instance of each child is at the update revision, at the position its partition allows.
	for _, name := range []string{"a", "b"} {
		for _, object := range simulatedInstances(children[name], 4, 3, "rev-2") {
			require.NoError(t, cli.Create(ctx, object))
		}
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 4},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 4},
	}

	r := &RoleBasedGroupReconciler{client: cli, apiReader: cli, scheme: scheme}
	progress := r.progressAtTargetRevision(ctx, switched, roleStatuses, children, switchedHashes, switchedProjection, nil)
	for _, name := range []string{"a", "b"} {
		require.True(t, progress[name].known, "role %s: the child's status describes what it renders", name)
		assert.Equal(t, int32(1), progress[name].updated,
			"role %s: the instance it already updated is progress toward the template it still renders, whichever form the role is written in", name)
	}
}

// A marker the role declares itself belongs to a PodGroup this controller does not manage. The
// renderer preserves it whether or not a gang strategy exists, so reading it as a withdrawn
// injection resets the role's progress on every reconcile and, in a serial rule, lets the same role
// win the tie while its peer never advances.
func TestInvariant_UserSuppliedGangMarkerIsNotAWithdrawnInjection(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default", UID: "uid-1"},
	}
	role := &workloadsv1alpha2.RoleSpec{
		Name: "a",
		Pattern: workloadsv1alpha2.Pattern{
			StandalonePattern: &workloadsv1alpha2.StandalonePattern{
				TemplateSource: workloadsv1alpha2.TemplateSource{
					Template: &corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{scheduler.KubePodGroupLabelKey: "external-group"},
						},
					},
				},
			},
		},
	}
	ris := heldRoleInstanceSet(rbg, "a", "target", 0)
	ris.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{{
		Name: "component0",
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{scheduler.KubePodGroupLabelKey: "external-group"},
			},
		},
	}}

	// No gang strategy, and the marker is the role's own: not a mismatch.
	assert.False(t, gangDecorationMismatch(rbg, role, ris, nil, "", false),
		"a marker the role declares itself cannot show that a gang decoration was withdrawn")

	// The same child with a role that does not declare it: that marker is this controller's, and with
	// no strategy in force it is a withdrawal.
	plainRole := role.DeepCopy()
	plainRole.StandalonePattern.Template = &corev1.PodTemplateSpec{}
	assert.True(t, gangDecorationMismatch(rbg, plainRole, ris, nil, "", false),
		"an injected marker on a role that does not declare one is a decoration the strategy withdrew")

	// The same marker carried by a referenced template: the role declares no inline body, and the
	// renderer preserves the label the reference resolves to, so it is the role's own marker too.
	shared := rbg.DeepCopy()
	shared.Spec.RoleTemplates = []workloadsv1alpha2.RoleTemplate{{
		Name: "shared",
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{scheduler.KubePodGroupLabelKey: "external-group"},
			},
		},
	}}
	referencing := &workloadsv1alpha2.RoleSpec{
		Name: "a",
		Pattern: workloadsv1alpha2.Pattern{
			StandalonePattern: &workloadsv1alpha2.StandalonePattern{
				TemplateSource: workloadsv1alpha2.TemplateSource{
					TemplateRef: &workloadsv1alpha2.TemplateRef{Name: "shared"},
				},
			},
		},
	}
	assert.False(t, gangDecorationMismatch(shared, referencing, ris, nil, "", false),
		"a marker the role carries through a referenced template is its own, so it cannot show a withdrawal")
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

var _ = appsv1.ControllerRevision{}

// I7 - a projection failure stays with the role that caused it. Computing the projected hashes used
// to abort the whole group's reconcile, including groups with no CoordinatedPolicy: one role whose
// templateRef patch cannot be merged stopped every independent sibling and the cleanup of removed
// roles. The renderer applies the same patch to the same template and reports the error against the
// role, so the projection hands back the hashes it could resolve and names the role it could not.
func TestInvariant_UnmergeableRolePatchDoesNotAbortTheGroup(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	sharedRef := func(patch string) workloadsv1alpha2.RoleSpec {
		ref := &workloadsv1alpha2.TemplateRef{Name: "shared"}
		if patch != "" {
			ref.Patch = &runtime.RawExtension{Raw: []byte(patch)}
		}
		return workloadsv1alpha2.RoleSpec{
			Name:     "role",
			Replicas: replicas(1),
			Pattern: workloadsv1alpha2.Pattern{
				StandalonePattern: &workloadsv1alpha2.StandalonePattern{
					TemplateSource: workloadsv1alpha2.TemplateSource{TemplateRef: ref},
				},
			},
		}
	}
	broken := sharedRef(`{"spec":{"containers":[{"image":"nginx:v2"}]}}`)
	broken.Name = "broken"
	sibling := sharedRef("")
	sibling.Name = "sibling"

	r, rbg, _ := boundaryFixture(t, []workloadsv1alpha2.RoleSpec{broken, sibling}, workloadsv1alpha2.CoordinatedPolicyRule{})
	r.recorder = record.NewFakeRecorder(10)
	r.revisionEqualityCache = lru.New(utils.MaxRevisionEqualityCacheEntries)
	rbg.Spec.RoleTemplates = []workloadsv1alpha2.RoleTemplate{{
		Name: "shared",
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "c", Image: "nginx:v1"},
		}}},
	}}

	hashes, templates, err := r.handleRevisions(context.Background(), rbg)
	require.NoError(t, err, "one unmergeable role patch must not abort the group's reconcile")
	require.NotEmpty(t, hashes["sibling"], "the independent sibling has to keep its revision hash")
	require.NotEmpty(t, templates["sibling"], "the independent sibling has to keep its projected hash")
	// The persisted role hash covers the raw role JSON and never resolves the patch, so it keeps the
	// failing role. Only the projection leaves it out, which withholds its progress credit.
	require.NotEmpty(t, hashes["broken"], "the persisted role hash does not resolve patches and keeps the role")
	require.NotContains(t, templates, "broken", "the failing role has no projected hash")
}

// I8 - the boundary indexes the child's committed membership, not its ordinals. A stateful child
// keeps the instances it updated before the partition moved, and the updated count does not say
// where they sit: the same count reads as "the instances this partition created" or as "instances
// that updated earlier and sit below it". Reading it the first way grants the boundary one step too
// far and lets the next round update more instances than the band allows.
func TestInvariant_PartitionDoesNotOverGrantFromTheCountAlone(t *testing.T) {
	// A paused stateful role scaled from 4 to 8 with ordinal 3 already updated, held at partition 8.
	// The band widens to two, the child adopts partition 7, and its updated count is still one.
	base := partitionInput{
		rendered:  8,
		stateful:  true,
		target:    2,
		hasTarget: true,
		observed: roleProgressAtTargetRevision{
			known:         true,
			updated:       1,
			heldPartition: ptr.To(intstr.FromInt32(7)),
			replicas:      8,
		},
	}

	countOnly := partitionFor(base)
	require.Equal(t, int32(6), countOnly,
		"the count alone credits the updated instance to the instance the partition created, which grants partition 6")

	// The instances say where the updated one actually is: ordinal 3, which is below the partition
	// the child renders with. It counts against the allowance instead of being credited to it.
	exact := base
	exact.observed.updatedPositions = map[int32]bool{3: true}
	require.Equal(t, int32(7), partitionFor(exact),
		"the updated instance sits below the boundary, so the boundary must not advance past it")
}

// TestInvariant_PartitionUsesPositionsNotOrdinals covers the layout where the two differ. With a
// skipped ordinal the child selects instances by membership position, so an instance at ordinal 2
// sits at position 1 and is below a partition of 2 even though its ordinal is not. Reading ordinals
// would put it above the boundary and grant the step the positions forbid.
func TestInvariant_PartitionUsesPositionsNotOrdinals(t *testing.T) {
	// Membership {0,2,3,4}: ordinal 2 is position 1.
	base := partitionInput{
		rendered:  4,
		stateful:  true,
		target:    2,
		hasTarget: true,
		observed: roleProgressAtTargetRevision{
			known:         true,
			updated:       1,
			heldPartition: ptr.To(intstr.FromInt32(2)),
			replicas:      4,
		},
	}

	countOnly := partitionFor(base)
	require.Equal(t, int32(2), countOnly,
		"counting treats the updated instance as the one at the boundary and keeps partition 2")

	exact := base
	exact.observed.updatedPositions = map[int32]bool{1: true}
	require.Equal(t, int32(3), partitionFor(exact),
		"the updated instance is at position 1, below the boundary, so the boundary has to stay at 3")
}

// TestUpdatedInstancePositions_ReadsTheChildLayout covers the observation the two invariants above
// depend on: the positions come from the child's own instances, mapped through the committed
// membership layout the child resolves its partition against.
func TestUpdatedInstancePositions_ReadsTheChildLayout(t *testing.T) {
	const updateRevision = "grp-worker-rev-2"
	child := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "grp-worker",
			Namespace: "default",
			UID:       "child-uid",
			// Membership {0,2,3,4}: ordinal 2 is position 1.
			Annotations: map[string]string{constants.CommittedSkipOrdinalsAnnotationKey: "1"},
		},
		Spec:   workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To(int32(4))},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{UpdateRevision: updateRevision},
	}
	instance := func(ordinal int32, revision string) *workloadsv1alpha2.RoleInstance {
		return &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("grp-worker-%d", ordinal),
				Namespace: "default",
				Labels: map[string]string{
					appsv1.ControllerRevisionHashLabelKey: revision,
					constants.RoleInstanceIndexLabelKey:   strconv.Itoa(int(ordinal)),
				},
				// The positions are read from this child's instances only.
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.GroupVersion.String(),
					Kind:       "RoleInstanceSet",
					Name:       child.Name,
					UID:        child.UID,
					Controller: ptr.To(true),
				}},
			},
		}
	}
	// An instance of another child that happens to carry the same revision must not be counted.
	foreign := instance(4, updateRevision)
	foreign.Name = "grp-other-4"
	foreign.OwnerReferences[0].Name = "grp-other"
	foreign.OwnerReferences[0].UID = "other-uid"
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		instance(0, "grp-worker-rev-1"),
		instance(2, updateRevision),
		instance(3, updateRevision),
		instance(4, "grp-worker-rev-1"),
		foreign,
	).Build()
	r := &RoleBasedGroupReconciler{client: cli, apiReader: cli, scheme: scheme}

	positions, ok := r.updatedInstancePositions(context.Background(), child)
	require.True(t, ok, "the instances could be read")
	require.Equal(t, map[int32]bool{1: true, 2: true}, positions,
		"ordinals 2 and 3 are positions 1 and 2 in a membership that skips ordinal 1")
}

// A scale-up keeps the positions the child reported: the members it has are still the same members at
// the same positions, with the new ones appended. Dropping them because the replica count moved falls
// back to counting, which credits the updated instance to the boundary and lets the new members update
// on top of it.
func TestInvariant_PartitionKeepsPositionsAcrossAScaleUp(t *testing.T) {
	// Paused stateful role at eight replicas, position 3 updated, partition 7, scaled to nine with a
	// band target of two.
	scaled := partitionInput{
		rendered:  9,
		stateful:  true,
		target:    2,
		hasTarget: true,
		observed: roleProgressAtTargetRevision{
			known:            true,
			updated:          1,
			heldPartition:    ptr.To(intstr.FromInt32(7)),
			replicas:         8,
			updatedPositions: map[int32]bool{3: true},
		},
	}
	assert.Equal(t, int32(8), partitionFor(scaled),
		"the retained position counts against the target, so the boundary holds at 8")

	// The same state without positions is the counting reading the reviewer reports: it grants 7 and
	// lets positions 7 and 8 update alongside position 3.
	withoutPositions := scaled
	withoutPositions.observed.updatedPositions = nil
	assert.Equal(t, int32(7), partitionFor(withoutPositions),
		"the count alone grants 7, which is the over-grant the positions prevent")
}

// I9 - a frozen band pins the stateful role at its full count when the instances say the updated ones
// sit below the boundary. The count-based hold assumes they occupy the highest positions: three
// updated at positions 3, 4 and 5 under partition 7 read as a hold of five, which leaves position 7
// eligible and raises the progress the freeze exists to stop as soon as the role resumes.
func TestInvariant_UnreachableBandPinsThePositionsAtTheFullCount(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	skew := intstr.FromInt32(1)
	rule := workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "rule",
		Roles: []string{"a", "b"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &skew},
		},
	}
	r, rbg, policy := boundaryFixture(t, []workloadsv1alpha2.RoleSpec{
		{Name: "a", Replicas: replicas(8)},
		{Name: "b", Replicas: replicas(1)},
	}, rule)

	childA := heldRoleInstanceSet(rbg, "a", "target", 3)
	childA.Spec.Replicas = replicas(8)
	childA.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(7))
	childA.Status.Replicas = 8
	childA.Status.UpdateRevision = "rev-2"
	childB := heldRoleInstanceSet(rbg, "b", "target", 1)
	childB.Spec.Replicas = replicas(1)
	childB.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(0))

	// a's updated instances sit at positions 3, 4 and 5, all below the partition it renders with.
	objects := []client.Object{childA, childB}
	for position := int32(0); position < 8; position++ {
		revision := "rev-2-previous"
		if position >= 3 && position <= 5 {
			revision = "rev-2"
		}
		objects = append(objects, &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-%d", childA.Name, position),
				Namespace: childA.Namespace,
				Labels: map[string]string{
					appsv1.ControllerRevisionHashLabelKey: revision,
					constants.RoleInstanceIndexLabelKey:   strconv.Itoa(int(position)),
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.GroupVersion.String(),
					Kind:       "RoleInstanceSet",
					Name:       childA.Name,
					UID:        childA.UID,
					Controller: ptr.To(true),
				}},
			},
		})
	}
	r.client = fake.NewClientBuilder().WithScheme(r.scheme).WithObjects(objects...).Build()
	r.apiReader = r.client

	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 8, UpdatedReplicas: 3, ReadyReplicas: 8},
		{Name: "b", Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1},
	}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(
		context.Background(), rbg, policy, roleStatuses, nil, nil,
		map[string]string{"a": "target", "b": "target"}, nil,
	)
	require.Error(t, err, "the band is unreachable and is reported")
	require.NotNil(t, strategies["a"].Partition)
	assert.Equal(t, int32(8), strategies["a"].Partition.IntVal,
		"the rule cannot advance, so the stateful role is pinned at its full count rather than at the count-based hold of five")
}

// I10 - a position read that fails is unknown progress, not a count. Falling back to the count when
// the instances cannot be listed is the same over-grant the positions exist to prevent: eight
// replicas, position 3 updated, partition 7 and a target of two would come back at 6 and let
// positions 6 and 7 update alongside position 3. The role keeps the partition its child renders with.
func TestInvariant_UnreadablePositionsHoldTheChildPartition(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	skew := intstr.FromInt32(1)
	rule := workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "rule",
		Roles: []string{"a", "b"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &skew},
		},
	}
	r, rbg, policy := boundaryFixture(t, []workloadsv1alpha2.RoleSpec{
		{Name: "a", Replicas: replicas(8)},
		{Name: "b", Replicas: replicas(1)},
	}, rule)

	childA := heldRoleInstanceSet(rbg, "a", "target", 1)
	childA.Spec.Replicas = replicas(8)
	childA.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(7))
	childA.Status.Replicas = 8
	childA.Status.UpdateRevision = "rev-2"
	childB := heldRoleInstanceSet(rbg, "b", "target", 1)
	childB.Spec.Replicas = replicas(1)
	childB.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(0))

	r.client = fake.NewClientBuilder().
		WithScheme(r.scheme).
		WithObjects(childA, childB).
		WithInterceptorFuncs(interceptor.Funcs{
			// The child's instances cannot be read at all, which is the case the count must not
			// quietly stand in for.
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*workloadsv1alpha2.RoleInstanceList); ok {
					return fmt.Errorf("instances unavailable")
				}
				return c.List(ctx, list, opts...)
			},
		}).
		Build()
	r.apiReader = r.client

	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 8, UpdatedReplicas: 1, ReadyReplicas: 8},
		{Name: "b", Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1},
	}
	strategies, _ := r.CalculateRollingUpdateForAllCoordination(
		context.Background(), rbg, policy, roleStatuses, nil, nil,
		map[string]string{"a": "target", "b": "target"}, nil,
	)
	require.NotNil(t, strategies["a"].Partition)
	assert.Equal(t, int32(7), strategies["a"].Partition.IntVal,
		"the positions could not be read, so the role keeps the partition its child renders with instead of the count-based 6")
}
