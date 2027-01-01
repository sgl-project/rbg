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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// The planner tests need no client: pacing is a calculation over RolloutProgress values.

func pending(desired, ready int32) reconciler.RolloutProgress {
	return reconciler.RolloutProgress{State: reconciler.RolloutProgressPending, Partition: desired, Ready: ready}
}

func waiting(partition int32) reconciler.RolloutProgress {
	return reconciler.RolloutProgress{State: reconciler.RolloutProgressWaiting, Partition: partition}
}

func observed(updated, partition int32) reconciler.RolloutProgress {
	return reconciler.RolloutProgress{
		State: reconciler.RolloutProgressObserved, Updated: updated, Ready: 10, Partition: partition,
	}
}

// withBasis records the child the values were read from, as the classifier does.
func withBasis(progress reconciler.RolloutProgress, basis reconciler.RolloutPlanBasis) reconciler.RolloutProgress {
	progress.Basis = basis
	return progress
}

func skewRule(name string, maxSkew intstr.IntOrString, roles ...string) workloadsv1alpha2.CoordinatedPolicyRule {
	return workloadsv1alpha2.CoordinatedPolicyRule{
		Name: name, Roles: roles,
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkew},
		},
	}
}

func groupWithReplicas(replicas map[string]int32, order ...string) *workloadsv1alpha2.RoleBasedGroup {
	roles := make([]workloadsv1alpha2.RoleSpec, 0, len(order))
	for _, name := range order {
		roles = append(roles, wrappersv2.BuildStandaloneRole(name).WithReplicas(replicas[name]).Obj())
	}
	return wrappersv2.BuildBasicRoleBasedGroup("group", "default").WithRoles(roles).Obj()
}

func TestPlanRolloutTargets(t *testing.T) {
	ten := map[string]int32{"prefill": 10, "decode": 10}

	for _, tt := range []struct {
		name     string
		replicas map[string]int32
		rule     workloadsv1alpha2.CoordinatedPolicyRule
		progress map[string]reconciler.RolloutProgress
		// want is the number of updated replicas each role may have. A role that is absent
		// gets no limit from this rule.
		want map[string]int32
	}{
		{
			name: "both roles pending take the first step from zero",
			progress: map[string]reconciler.RolloutProgress{
				"prefill": pending(10, 10), "decode": pending(10, 10),
			},
			want: map[string]int32{"prefill": 0, "decode": 1},
		},
		{
			name: "observed roles advance the slower one",
			progress: map[string]reconciler.RolloutProgress{
				"prefill": observed(5, 5), "decode": observed(5, 5),
			},
			want: map[string]int32{"prefill": 5, "decode": 6},
		},
		{
			// Three of ten are updated and the partition of five already allows five. The
			// hold keeps that allowance; recomputing from the count would give three.
			name: "a waiting peer holds an observed role at its applied limit, not at its count",
			progress: map[string]reconciler.RolloutProgress{
				"prefill": observed(3, 5), "decode": waiting(9),
			},
			want: map[string]int32{"prefill": 5, "decode": 1},
		},
		{
			name: "a pending peer gets no allowance while the rule holds",
			progress: map[string]reconciler.RolloutProgress{
				"prefill": waiting(9), "decode": pending(10, 10),
			},
			want: map[string]int32{"prefill": 1, "decode": 0},
		},
		{
			name: "an unknown role holds its peer and gets no limit itself",
			progress: map[string]reconciler.RolloutProgress{
				"prefill": {}, "decode": observed(4, 6),
			},
			want: map[string]int32{"decode": 4},
		},
		{
			name:     "a role without a result is unknown",
			progress: map[string]reconciler.RolloutProgress{"decode": observed(4, 6)},
			want:     map[string]int32{"decode": 4},
		},
		{
			// The stored partition was resolved against more replicas than the role has now.
			name:     "an applied partition above the desired count allows no updates",
			replicas: map[string]int32{"prefill": 4, "decode": 10},
			progress: map[string]reconciler.RolloutProgress{
				"prefill": waiting(9), "decode": observed(1, 9),
			},
			want: map[string]int32{"prefill": 0, "decode": 1},
		},
		{
			// Scaling up while the rule holds keeps the old-revision count, so the new
			// replicas come up on the new revision and nothing moves back.
			name:     "a role scaled up while the rule holds keeps its applied partition",
			replicas: map[string]int32{"prefill": 20, "decode": 10},
			progress: map[string]reconciler.RolloutProgress{
				"prefill": waiting(5), "decode": observed(5, 5),
			},
			want: map[string]int32{"prefill": 15, "decode": 5},
		},
		{
			name: "a rule without maxSkew does not pace",
			rule: workloadsv1alpha2.CoordinatedPolicyRule{
				Name: "rule", Roles: []string{"prefill", "decode"},
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
						MaxUnavailable: ptr.To(intstr.FromInt32(1)),
					},
				},
			},
			progress: map[string]reconciler.RolloutProgress{"prefill": {}, "decode": waiting(9)},
			want:     nil,
		},
		{
			name:     "one role with replicas is not paced, whatever is known about it",
			replicas: map[string]int32{"prefill": 10, "decode": 0},
			progress: map[string]reconciler.RolloutProgress{"prefill": waiting(9)},
			want:     nil,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			replicas := tt.replicas
			if replicas == nil {
				replicas = ten
			}
			rule := tt.rule
			if rule.Name == "" {
				rule = skewRule("rule", intstr.FromString("10%"), "prefill", "decode")
			}
			rbg := groupWithReplicas(replicas, "prefill", "decode")
			roles := sets.New[string]()
			for name, count := range replicas {
				if count > 0 {
					roles.Insert(name)
				}
			}

			// The result must not depend on map iteration, so it is asked for repeatedly.
			for i := 0; i < 50; i++ {
				got := planRolloutTargets(rbg, &rule, roles, tt.progress)
				require.Equal(t, tt.want, got, "call %d", i)
			}
		})
	}
}

// TestCoordinatedRollingUpdateIsACalculation covers what surrounds the planner: the limits a
// user set, rules that share a role, and a role nobody could observe.
func TestCoordinatedRollingUpdateIsACalculation(t *testing.T) {
	partitions := func(strategies map[string]workloadsv1alpha2.RollingUpdate) map[string]string {
		got := map[string]string{}
		for name, strategy := range strategies {
			if strategy.Partition != nil {
				got[name] = strategy.Partition.String()
			}
		}
		return got
	}
	policyOf := func(rules ...workloadsv1alpha2.CoordinatedPolicyRule) *workloadsv1alpha2.CoordinatedPolicy {
		return &workloadsv1alpha2.CoordinatedPolicy{
			Spec: workloadsv1alpha2.CoordinatedPolicySpec{Policies: rules},
		}
	}
	r := &RoleBasedGroupReconciler{}

	t.Run("a partition the user set is a floor under the step", func(t *testing.T) {
		rbg := groupWithReplicas(map[string]int32{"prefill": 10, "decode": 10}, "prefill", "decode")
		rbg.Spec.Roles[1].RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
			Type:          workloadsv1alpha2.RollingUpdateStrategyType,
			RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: ptr.To(intstr.FromInt32(8))},
		}
		// The step would let decode reach six updated, a partition of four. The user keeps
		// eight on the previous revision, and that wins.
		got, _, err := r.CalculateRollingUpdateForAllCoordination(rbg,
			policyOf(skewRule("rule", intstr.FromString("10%"), "prefill", "decode")),
			map[string]reconciler.RolloutProgress{"prefill": observed(5, 5), "decode": observed(5, 5)})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"prefill": "5", "decode": "8"}, partitions(got))
	})

	t.Run("rules that share a role keep the stricter limit for it", func(t *testing.T) {
		rbg := groupWithReplicas(map[string]int32{"prefill": 10, "decode": 10, "router": 10},
			"prefill", "decode", "router")
		// The first rule would let decode step to a partition of four. The second rule holds
		// because the router is waiting, and keeps decode at the five already applied.
		got, _, err := r.CalculateRollingUpdateForAllCoordination(rbg,
			policyOf(
				skewRule("first", intstr.FromString("10%"), "prefill", "decode"),
				skewRule("second", intstr.FromString("10%"), "decode", "router"),
			),
			map[string]reconciler.RolloutProgress{
				"prefill": observed(5, 5), "decode": observed(5, 5), "router": waiting(6),
			})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"prefill": "5", "decode": "5", "router": "6"}, partitions(got))
	})

	t.Run("an unknown role gets no partition from any rule", func(t *testing.T) {
		rbg := groupWithReplicas(map[string]int32{"prefill": 10, "decode": 10, "router": 10},
			"prefill", "decode", "router")
		got, _, err := r.CalculateRollingUpdateForAllCoordination(rbg,
			policyOf(
				skewRule("first", intstr.FromString("10%"), "prefill", "decode"),
				skewRule("second", intstr.FromString("10%"), "decode", "router"),
			),
			map[string]reconciler.RolloutProgress{"prefill": observed(5, 5), "router": observed(4, 6)})
		require.NoError(t, err)
		// Both rules hold, so the observed roles keep what is applied. Decode is in both
		// and gets a limit from neither: its write is deferred by the caller.
		assert.Equal(t, map[string]string{"prefill": "5", "router": "6"}, partitions(got))
	})
}

// TestPlanBasesFollowThePlannedPartition covers what a strategy is written against. Every
// role the plan gave a target carries the child its counts were read from, whichever
// partition wins: a floor the counts did not produce still writes to the child the plan
// classified, so a child that changed in between must refuse the write there too.
func TestPlanBasesFollowThePlannedPartition(t *testing.T) {
	prefillBasis := reconciler.RolloutPlanBasis{UID: "prefill-child", Generation: 4}
	decodeBasis := reconciler.RolloutPlanBasis{UID: "decode-child", Generation: 7}
	progress := map[string]reconciler.RolloutProgress{
		"prefill": withBasis(observed(5, 5), prefillBasis),
		"decode":  withBasis(observed(5, 5), decodeBasis),
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{Spec: workloadsv1alpha2.CoordinatedPolicySpec{
		Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
			skewRule("rule", intstr.FromString("10%"), "prefill", "decode"),
		},
	}}

	for _, tt := range []struct {
		name        string
		replicas    map[string]int32
		floor       *int32
		want        map[string]string
		wantNoBasis []string
	}{
		{
			name:     "the step wins and both roles carry their child",
			replicas: map[string]int32{"prefill": 10, "decode": 10},
			want:     map[string]string{"prefill": "5", "decode": "4"},
		},
		{
			name:     "a floor equal to the step still carries the child",
			replicas: map[string]int32{"prefill": 10, "decode": 10},
			floor:    ptr.To[int32](5),
			want:     map[string]string{"prefill": "5", "decode": "5"},
		},
		{
			name:     "a floor above the step still carries the child",
			replicas: map[string]int32{"prefill": 10, "decode": 10},
			floor:    ptr.To[int32](8),
			want:     map[string]string{"prefill": "5", "decode": "8"},
		},
		{
			name:     "a zero floor at one replica still carries the child",
			replicas: map[string]int32{"prefill": 1, "decode": 1},
			floor:    ptr.To[int32](0),
			// The step is zero and the floor is zero, which is the case the guard used to skip.
			want: map[string]string{"prefill": "1", "decode": "0"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &RoleBasedGroupReconciler{}
			rbg := groupWithReplicas(tt.replicas, "prefill", "decode")
			if tt.floor != nil {
				rbg.Spec.Roles[1].RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
					Type:          workloadsv1alpha2.RollingUpdateStrategyType,
					RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: ptr.To(intstr.FromInt32(*tt.floor))},
				}
			}
			caseProgress := progress
			if tt.replicas["prefill"] == 1 {
				// One replica each, both on the previous revision: the plan's step is zero and
				// so is the floor.
				caseProgress = map[string]reconciler.RolloutProgress{
					"prefill": withBasis(observed(0, 1), prefillBasis),
					"decode":  withBasis(observed(0, 1), decodeBasis),
				}
			}

			strategies, bases, err := r.CalculateRollingUpdateForAllCoordination(rbg, policy, caseProgress)
			require.NoError(t, err)
			gotPartitions := map[string]string{}
			for roleName, strategy := range strategies {
				if strategy.Partition != nil {
					gotPartitions[roleName] = strategy.Partition.String()
				}
			}
			assert.Equal(t, tt.want, gotPartitions)
			assert.Equal(t, map[string]reconciler.RolloutPlanBasis{
				"prefill": prefillBasis, "decode": decodeBasis,
			}, bases, "a role with a target from the plan must carry the child it was planned from")
		})
	}
}
