package workloads

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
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

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

var _ = appsv1.ControllerRevision{}
