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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// TestCoordinatedRolloutProgress drives handleCoordinationStrategies against RoleInstanceSets
// rendered by the real workload reconciler, starting from a settled group.
func TestCoordinatedRolloutProgress(t *testing.T) {
	const oldHash, newHash = "old", "new"

	type child struct {
		partition         int32
		updated           int32
		unobserved        bool
		missing           bool
		appliedNewVersion bool
	}
	changeImage := func(rbg *workloadsv1alpha2.RoleBasedGroup) {
		for i := range rbg.Spec.Roles {
			rbg.Spec.Roles[i].StandalonePattern.Template.Spec.Containers[0].Image = "new:v2"
		}
	}
	changeStrategy := func(rbg *workloadsv1alpha2.RoleBasedGroup) {
		for i := range rbg.Spec.Roles {
			rbg.Spec.Roles[i].RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
				Type:          workloadsv1alpha2.RollingUpdateStrategyType,
				RollingUpdate: &workloadsv1alpha2.RollingUpdate{MaxUnavailable: ptr.To(intstr.FromInt32(3))},
			}
		}
	}

	for _, tt := range []struct {
		name            string
		prefill, decode child
		change          func(*workloadsv1alpha2.RoleBasedGroup)
		decodeReplicas  int32
		want            map[string]int32
	}{
		{
			name:    "settled group stays fully updated",
			prefill: child{updated: 10}, decode: child{updated: 10},
			want: map[string]int32{"prefill": 0, "decode": 0},
		},
		{
			name:    "new template does not inherit the old revision's progress",
			prefill: child{updated: 10}, decode: child{updated: 10}, change: changeImage,
			// Equal progress: one role takes the first step, the other waits.
			want: map[string]int32{"one": 9, "other": 10},
		},
		{
			name:    "applied but unobserved template keeps the applied partitions",
			prefill: child{updated: 10, partition: 9, unobserved: true, appliedNewVersion: true},
			decode:  child{updated: 10, partition: 10, unobserved: true, appliedNewVersion: true},
			change:  changeImage,
			want:    map[string]int32{"prefill": 9, "decode": 10},
		},
		{
			name:    "one unobserved role holds its observed peer",
			prefill: child{updated: 10, partition: 9, unobserved: true, appliedNewVersion: true},
			decode:  child{updated: 0, partition: 10, appliedNewVersion: true},
			change:  changeImage,
			want:    map[string]int32{"prefill": 9, "decode": 10},
		},
		{
			name:    "a role that still has the old template does not let its peer run ahead",
			prefill: child{updated: 1, partition: 9, appliedNewVersion: true},
			decode:  child{updated: 10}, change: changeImage,
			want: map[string]int32{"prefill": 9, "decode": 9},
		},
		{
			name:    "a rollout strategy change keeps the progress of a running rollout",
			prefill: child{updated: 5, partition: 5}, decode: child{updated: 5, partition: 5},
			change: changeStrategy,
			want:   map[string]int32{"one": 4, "other": 5},
		},
		{
			name:    "a missing workload counts as not updated",
			prefill: child{missing: true}, decode: child{missing: true},
			want: map[string]int32{"one": 9, "other": 10},
		},
		{
			name:    "an unobserved role without an active peer is not paced",
			prefill: child{updated: 10, unobserved: true}, decode: child{missing: true},
			decodeReplicas: -1,
			want:           map[string]int32{},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			build := func() *workloadsv1alpha2.RoleBasedGroup {
				rbg := wrappersv2.BuildBasicRoleBasedGroup("group", "default").WithRoles([]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildStandaloneRole("prefill").WithReplicas(10).Obj(),
					wrappersv2.BuildStandaloneRole("decode").WithReplicas(10).Obj(),
				}).Obj()
				rbg.UID = "group-uid"
				return rbg
			}
			applied, desired := build(), build()
			if tt.change != nil {
				tt.change(desired)
			}
			if tt.decodeReplicas < 0 {
				desired.Spec.Roles[1].Replicas = ptr.To(int32(0))
			}
			policy := &workloadsv1alpha2.CoordinatedPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: desired.Name, Namespace: desired.Namespace},
				Spec: workloadsv1alpha2.CoordinatedPolicySpec{Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
					Name:  "rule",
					Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxSkew: ptr.To(intstr.FromString("10%")),
						},
					},
				}}},
			}

			r, c := discoveryTestReconciler(t, policy)
			r.apiReader = c
			r.workloadReconciler = map[string]reconciler.WorkloadReconciler{}
			hashes := map[string]string{"prefill": oldHash, "decode": oldHash}
			if tt.change != nil {
				hashes = map[string]string{"prefill": newHash, "decode": newHash}
			}
			var statuses []workloadsv1alpha2.RoleStatus
			for i, state := range []child{tt.prefill, tt.decode} {
				source, hash := applied, oldHash
				if state.appliedNewVersion {
					source, hash = desired, newHash
				}
				role := &source.Spec.Roles[i]
				statuses = append(statuses, workloadsv1alpha2.RoleStatus{
					Name: role.Name, Replicas: 10, ReadyReplicas: 10, UpdatedReplicas: state.updated,
				})
				if state.missing {
					continue
				}
				rec, err := r.getOrCreateWorkloadReconciler(ctx, role.GetWorkloadSpec())
				require.NoError(t, err)
				strategy := &workloadsv1alpha2.RollingUpdate{Partition: ptr.To(intstr.FromInt32(state.partition))}
				require.NoError(t, rec.Reconciler(ctx, source, role.DeepCopy(), strategy, hash))

				ris := &workloadsv1alpha2.RoleInstanceSet{}
				require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: source.GetWorkloadName(role)}, ris))
				require.Equal(t, hash, ris.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)])
				ris.Generation = 2
				ris.Status = workloadsv1alpha2.RoleInstanceSetStatus{
					ObservedGeneration: 2, Replicas: 10, ReadyReplicas: 10, UpdatedReplicas: state.updated,
				}
				if state.unobserved {
					ris.Status.ObservedGeneration = 1
				}
				require.NoError(t, c.Update(ctx, ris))
			}

			_, strategies, err := r.handleCoordinationStrategies(ctx, desired, statuses, hashes)
			require.NoError(t, err)

			got := map[string]int32{}
			for name, strategy := range strategies {
				if strategy.Partition != nil {
					got[name] = strategy.Partition.IntVal
				}
			}
			if _, anyOrder := tt.want["one"]; anyOrder {
				// The roles are tied, so either of them may take the step.
				assert.ElementsMatch(t, []int32{tt.want["one"], tt.want["other"]}, []int32{got["prefill"], got["decode"]})
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
