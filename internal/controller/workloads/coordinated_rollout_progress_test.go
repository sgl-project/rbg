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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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
		// invalidPartition replaces partition with a value the schema allows but nothing can parse.
		invalidPartition bool
		// foreign makes the workload controlled by another group; orphan removes its controller.
		foreign, orphan bool
		// staleStatus is the updated count of the input status when it differs from the live one.
		staleStatus *int32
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
		{
			name:    "a workload of another group does not lend its progress",
			prefill: child{updated: 10, foreign: true, staleStatus: ptr.To(int32(0))},
			decode:  child{updated: 1, partition: 9},
			want:    map[string]int32{"prefill": 9, "decode": 9},
		},
		{
			name:    "an orphan with the group label keeps its progress for adoption",
			prefill: child{updated: 5, partition: 5, orphan: true},
			decode:  child{updated: 5, partition: 5},
			want:    map[string]int32{"one": 4, "other": 5},
		},
		{
			name:    "live counts replace a stale input status",
			prefill: child{updated: 1, partition: 9, staleStatus: ptr.To(int32(10))},
			decode:  child{updated: 0, partition: 10, staleStatus: ptr.To(int32(10))},
			want:    map[string]int32{"prefill": 9, "decode": 9},
		},
		{
			name:    "an observed invalid partition is replaced from the live progress",
			prefill: child{updated: 1, invalidPartition: true},
			decode:  child{updated: 1, partition: 9, unobserved: true},
			want:    map[string]int32{"prefill": 9, "decode": 9},
		},
		{
			name:    "an unobserved invalid partition is replaced without allowing updates",
			prefill: child{updated: 10, invalidPartition: true, unobserved: true},
			decode:  child{updated: 1, partition: 9},
			want:    map[string]int32{"prefill": 10, "decode": 9},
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
					Name: role.Name, Replicas: 10, ReadyReplicas: 10,
					UpdatedReplicas: ptr.Deref(state.staleStatus, state.updated),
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
				if state.invalidPartition {
					ris.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromString("2"))
				}
				require.True(t, metav1.IsControlledBy(ris, desired))
				if state.foreign {
					ris.OwnerReferences[0].UID = "deleted-group-uid"
				}
				if state.orphan {
					ris.OwnerReferences = nil
				}
				require.NoError(t, c.Update(ctx, ris))
			}

			_, strategies, deferred, err := r.handleCoordinationStrategies(ctx, desired, statuses, hashes)
			require.NoError(t, err)
			require.Empty(t, deferred)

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

// TestCoordinatedRolloutProgressFailureIsolation runs the whole reconcile while one role of a
// paced rule cannot be observed. The other roles and the orphan cleanup must still be
// reconciled, nothing in the rule may move, and the rule must resume afterwards.
func TestCoordinatedRolloutProgressFailureIsolation(t *testing.T) {
	const group, namespace = "group", "default"

	for _, tt := range []struct {
		name string
		// fail reports whether an API read issued while the failure is armed must fail.
		fail func(uncached bool, key client.ObjectKey, obj client.Object) bool
		// skip is the number of matching reads that succeed before the one that fails.
		skip int
		// decodeObserved leaves the failed role as the only reason to hold decode.
		decodeObserved   bool
		invalidPartition bool
		wantPrefill      string
		wantErr          string
	}{
		{
			name: "the RoleInstanceSet read fails once",
			fail: func(uncached bool, key client.ObjectKey, obj client.Object) bool {
				_, ok := obj.(*workloadsv1alpha2.RoleInstanceSet)
				return uncached && ok && key.Name == group+"-prefill"
			},
			// The rollout status check reads it first.
			skip:           1,
			decodeObserved: true,
			wantPrefill:    "5", wantErr: "get RoleInstanceSet of role prefill: injected read failure",
		},
		{
			name: "the template comparison fails once",
			fail: func(_ bool, _ client.ObjectKey, obj client.Object) bool {
				_, ok := obj.(*workloadsv1alpha2.ClusterEngineRuntimeProfile)
				return ok
			},
			wantPrefill: "5", wantErr: "compare the applied template of role prefill",
		},
		{
			name:             "the stored partition is invalid",
			fail:             func(bool, client.ObjectKey, client.Object) bool { return false },
			invalidPartition: true, wantPrefill: "10",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

			prefill := wrappersv2.BuildStandaloneRole("prefill").WithReplicas(10).Obj()
			prefill.EngineRuntimes = []workloadsv1alpha2.EngineRuntime{{ProfileName: "profile"}}
			rbg := wrappersv2.BuildBasicRoleBasedGroup(group, namespace).WithRoles([]workloadsv1alpha2.RoleSpec{
				prefill,
				wrappersv2.BuildStandaloneRole("decode").WithReplicas(10).Obj(),
				wrappersv2.BuildStandaloneRole("router").WithReplicas(1).Obj(),
				wrappersv2.BuildStandaloneRole("removed").WithReplicas(1).Obj(),
			}).Obj()
			rbg.UID = "group-uid"
			policy := &workloadsv1alpha2.CoordinatedPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: group, Namespace: namespace},
				Spec: workloadsv1alpha2.CoordinatedPolicySpec{Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
					Name: "rule", Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxSkew: ptr.To(intstr.FromString("10%")),
						},
					},
				}}},
			}
			profile := &workloadsv1alpha2.ClusterEngineRuntimeProfile{ObjectMeta: metav1.ObjectMeta{Name: "profile"}}

			armed, skip := false, tt.skip
			failOnce := func(uncached bool) interceptor.Funcs {
				return interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if armed && tt.fail(uncached, key, obj) {
						if skip == 0 {
							armed = false
							return errors.New("injected read failure")
						}
						skip--
					}
					return cl.Get(ctx, key, obj, opts...)
				}}
			}
			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg, policy, profile).
				WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}, &workloadsv1alpha2.RoleInstanceSet{}).Build()
			r := &RoleBasedGroupReconciler{
				client:             interceptor.NewClient(store, failOnce(false)),
				apiReader:          interceptor.NewClient(store, failOnce(true)),
				scheme:             scheme,
				recorder:           record.NewFakeRecorder(1000),
				workloadReconciler: map[string]reconciler.WorkloadReconciler{},
			}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rbg)}
			get := func(role string) *workloadsv1alpha2.RoleInstanceSet {
				ris := &workloadsv1alpha2.RoleInstanceSet{}
				require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: group + "-" + role}, ris))
				return ris
			}
			// setProgress stands in for the RoleInstanceSet controller.
			setProgress := func(role string, partition intstr.IntOrString, updated int32, observed bool) {
				ris := get(role)
				ris.Generation++
				ris.Spec.UpdateStrategy.Partition = &partition
				require.NoError(t, store.Update(ctx, ris))
				ris.Status = workloadsv1alpha2.RoleInstanceSetStatus{
					ObservedGeneration: ris.Generation, Replicas: 10, ReadyReplicas: 10, UpdatedReplicas: updated,
				}
				if !observed {
					ris.Status.ObservedGeneration--
				}
				require.NoError(t, store.Status().Update(ctx, ris))
			}

			_, err := r.Reconcile(ctx, request)
			require.NoError(t, err)
			get("removed")

			// Halfway through a rollout, edit only prefill's strategy, scale the unrelated
			// router and remove a role. Decode is one step behind.
			stored := intstr.FromInt32(5)
			if tt.invalidPartition {
				stored = intstr.FromString("2")
			}
			setProgress("prefill", stored, 5, !tt.invalidPartition)
			setProgress("decode", intstr.FromInt32(6), 4, tt.decodeObserved)
			require.NoError(t, store.Get(ctx, request.NamespacedName, rbg))
			rbg.Spec.Roles = rbg.Spec.Roles[:3]
			rbg.Spec.Roles[0].RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
				Type: workloadsv1alpha2.RollingUpdateStrategyType,
				// The API server defaults the other two fields.
				RollingUpdate: &workloadsv1alpha2.RollingUpdate{
					MaxUnavailable: ptr.To(intstr.FromInt32(3)),
					MaxSurge:       ptr.To(intstr.FromInt32(0)),
					Partition:      ptr.To(intstr.FromInt32(0)),
				},
			}
			rbg.Spec.Roles[2].Replicas = ptr.To(int32(2))
			require.NoError(t, store.Update(ctx, rbg))

			armed = true
			_, err = r.Reconcile(ctx, request)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.False(t, armed)
			} else {
				require.NoError(t, err)
			}
			armed = false
			assert.Equal(t, tt.wantPrefill, get("prefill").Spec.UpdateStrategy.Partition.String())
			assert.Equal(t, "6", get("decode").Spec.UpdateStrategy.Partition.String())
			assert.Equal(t, int32(2), *get("router").Spec.Replicas, "an unrelated role must still be reconciled")
			err = store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: group + "-removed"}, &workloadsv1alpha2.RoleInstanceSet{})
			assert.True(t, apierrors.IsNotFound(err), "the removed role must still be cleaned up")

			// The retry applies the strategy, and the rule advances once both are observed.
			_, err = r.Reconcile(ctx, request)
			require.NoError(t, err)
			assert.Equal(t, "3", get("prefill").Spec.UpdateStrategy.MaxUnavailable.String())
			assert.Equal(t, tt.wantPrefill, get("prefill").Spec.UpdateStrategy.Partition.String())
			setProgress("prefill", *get("prefill").Spec.UpdateStrategy.Partition, 5, true)
			setProgress("decode", intstr.FromInt32(5), 5, true)
			_, err = r.Reconcile(ctx, request)
			require.NoError(t, err)
			assert.ElementsMatch(t, []string{"4", "5"}, []string{
				get("prefill").Spec.UpdateStrategy.Partition.String(),
				get("decode").Spec.UpdateStrategy.Partition.String(),
			})
		})
	}
}
