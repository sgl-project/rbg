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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
		// stateless runs the set in the stateless instance pattern.
		stateless bool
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
		// wantDeferred is the set of roles whose write this reconcile must hold back.
		wantDeferred []string
	}{
		{
			name:    "settled group stays fully updated",
			prefill: child{updated: 10}, decode: child{updated: 10},
			want: map[string]int32{"prefill": 0, "decode": 0},
		},
		{
			name:    "new template does not inherit the old revision's progress",
			prefill: child{updated: 10}, decode: child{updated: 10}, change: changeImage,
			// Equal progress: the tie-break gives the first step to decode, the other waits.
			want: map[string]int32{"prefill": 10, "decode": 9},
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
			want:   map[string]int32{"prefill": 5, "decode": 4},
		},
		{
			name:    "a missing workload counts as not updated",
			prefill: child{missing: true}, decode: child{missing: true},
			want: map[string]int32{"prefill": 10, "decode": 9},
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
			want:    map[string]int32{"prefill": 5, "decode": 4},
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
		{
			// A stateless set acknowledges an unparsable partition, so its write can wait
			// for that observation instead of being replaced with the replica count, which
			// its diff would answer by moving the updated members back to v1.
			name:    "a stateless invalid partition is deferred until it is observed",
			prefill: child{updated: 5, invalidPartition: true, unobserved: true, stateless: true},
			decode:  child{updated: 4, partition: 6, unobserved: true},
			// Decode holds its applied partition. Prefill's progress is unknown, so the rule
			// computes no limit for it and its write is what is held back.
			want:         map[string]int32{"decode": 6},
			wantDeferred: []string{"prefill"},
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
				if state.stateless {
					if ris.Annotations == nil {
						ris.Annotations = map[string]string{}
					}
					ris.Annotations[constants.RoleInstancePatternKey] = string(constants.StatelessPattern)
					// The pause patch tests the child's UID, as the API server would have set it.
					ris.UID = types.UID("ris-" + role.Name)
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

			deferred := map[string]error{}
			plan := &roleReconcilePlan{
				statuses: statuses, observations: liveRoleInstanceSets(ctx, r, desired),
				hashes: hashes, deferred: deferred,
				rollingUpdates: map[string]workloadsv1alpha2.RollingUpdate{},
				planBases:      map[string]reconciler.RolloutPlanBasis{},
			}
			_, err := r.handleCoordinationStrategies(ctx, desired, plan)
			require.NoError(t, err)
			strategies := plan.rollingUpdates
			deferredRoles := make([]string, 0, len(deferred))
			for name := range deferred {
				deferredRoles = append(deferredRoles, name)
			}
			assert.ElementsMatch(t, tt.wantDeferred, deferredRoles)

			got := map[string]int32{}
			for name, strategy := range strategies {
				if strategy.Partition != nil {
					got[name] = strategy.Partition.IntVal
				}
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
		// wantDependent is the replica count the later-tier role must reach in the failing
		// reconcile. Its dependency is ready, so only prefill's deferral can hold it.
		wantDependent int32
	}{
		{
			name: "the RoleInstanceSet read fails once",
			fail: func(uncached bool, key client.ObjectKey, obj client.Object) bool {
				_, ok := obj.(*workloadsv1alpha2.RoleInstanceSet)
				return uncached && ok && key.Name == group+"-prefill"
			},
			// The rollout status check and the pacing share this one read before the writes.
			decodeObserved: true,
			wantPrefill:    "5", wantErr: "observe the RoleInstanceSet of role prefill: injected read failure",
			wantDependent: 2,
		},
		{
			name: "the template comparison fails once",
			fail: func(_ bool, _ client.ObjectKey, obj client.Object) bool {
				_, ok := obj.(*workloadsv1alpha2.ClusterEngineRuntimeProfile)
				return ok
			},
			wantPrefill: "5", wantErr: "compare the applied template of role prefill",
			wantDependent: 2,
		},
		{
			name:             "the stored partition is invalid",
			fail:             func(bool, client.ObjectKey, client.Object) bool { return false },
			invalidPartition: true, wantPrefill: "10",
			wantDependent: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

			prefill := wrappersv2.BuildStandaloneRole("prefill").WithReplicas(10).Obj()
			prefill.EngineRuntimes = []workloadsv1alpha2.EngineRuntime{{ProfileName: "profile"}}
			// Added during the rollout: a later dependency tier whose only dependency is
			// ready. A deferral of prefill must not keep it waiting.
			dependent := wrappersv2.BuildStandaloneRole("dependent").WithReplicas(2).Obj()
			dependent.Dependencies = []string{"decode"}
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
			tryGet := func(role string) (*workloadsv1alpha2.RoleInstanceSet, error) {
				ris := &workloadsv1alpha2.RoleInstanceSet{}
				err := store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: group + "-" + role}, ris)
				return ris, err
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
			rbg.Spec.Roles = append(rbg.Spec.Roles[:3], dependent)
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
			dependentReplicas := int32(0)
			if ris, gerr := tryGet("dependent"); gerr == nil {
				dependentReplicas = *ris.Spec.Replicas
			}
			assert.Equal(t, tt.wantDependent, dependentReplicas,
				"a later tier whose dependency is ready must still be reconciled")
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
			assert.Equal(t, "5", get("prefill").Spec.UpdateStrategy.Partition.String())
			assert.Equal(t, "4", get("decode").Spec.UpdateStrategy.Partition.String())
		})
	}
}

// TestCoordinatedRolloutProgressTieIsDeterministic covers the first step of a coordinated
// template change. Both roles restart at zero updated replicas, so the fastest and slowest
// role come from a tie, and the pick must not depend on map iteration: a partition lowered
// on one reconcile must not be raised again on the next one, which would roll back an
// instance that is already updated in stateless mode.
func TestCoordinatedRolloutProgressTieIsDeterministic(t *testing.T) {
	const newHash = "new"

	ctx := context.Background()
	build := func() *workloadsv1alpha2.RoleBasedGroup {
		rbg := wrappersv2.BuildBasicRoleBasedGroup("group", "default").WithRoles([]workloadsv1alpha2.RoleSpec{
			wrappersv2.BuildStandaloneRole("prefill").WithReplicas(10).Obj(),
			wrappersv2.BuildStandaloneRole("decode").WithReplicas(10).Obj(),
		}).Obj()
		rbg.UID = "group-uid"
		return rbg
	}
	desired := build()
	for i := range desired.Spec.Roles {
		desired.Spec.Roles[i].StandalonePattern.Template.Spec.Containers[0].Image = "new:v2"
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
	hashes := map[string]string{"prefill": newHash, "decode": newHash}

	// The state after the first step: the new template is applied and observed, the applied
	// partitions are 9/10, and the snapshot still counts zero updated replicas for both roles.
	partitions := map[string]int32{"prefill": 10, "decode": 9}
	statuses := make([]workloadsv1alpha2.RoleStatus, 0, len(desired.Spec.Roles))
	for i := range desired.Spec.Roles {
		role := &desired.Spec.Roles[i]
		statuses = append(statuses, workloadsv1alpha2.RoleStatus{
			Name: role.Name, Replicas: 10, ReadyReplicas: 10, UpdatedReplicas: 0,
		})
		rec, err := r.getOrCreateWorkloadReconciler(ctx, role.GetWorkloadSpec())
		require.NoError(t, err)
		require.NoError(t, rec.Reconciler(ctx, desired, role.DeepCopy(),
			&workloadsv1alpha2.RollingUpdate{Partition: ptr.To(intstr.FromInt32(partitions[role.Name]))}, newHash))

		ris := &workloadsv1alpha2.RoleInstanceSet{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: desired.GetWorkloadName(role)}, ris))
		ris.Generation = 2
		ris.Status = workloadsv1alpha2.RoleInstanceSetStatus{
			ObservedGeneration: 2, Replicas: 10, ReadyReplicas: 10, UpdatedReplicas: 0,
		}
		require.NoError(t, c.Update(ctx, ris))
	}

	want := map[string]int32{"prefill": 10, "decode": 9}
	for i := 0; i < 100; i++ {
		deferred := map[string]error{}
		plan := &roleReconcilePlan{
			statuses: statuses, observations: liveRoleInstanceSets(ctx, r, desired),
			hashes: hashes, deferred: deferred,
			rollingUpdates: map[string]workloadsv1alpha2.RollingUpdate{},
			planBases:      map[string]reconciler.RolloutPlanBasis{},
		}
		_, err := r.handleCoordinationStrategies(ctx, desired, plan)
		strategies := plan.rollingUpdates
		require.NoError(t, err)
		require.Empty(t, deferred)
		got := map[string]int32{}
		for name, strategy := range strategies {
			if strategy.Partition != nil {
				got[name] = strategy.Partition.IntVal
			}
		}
		require.Equal(t, want, got, "reconcile %d must keep the applied partitions", i)
	}
}

// TestCoordinatedRolloutStatelessInvalidPartitionRecovery covers the partial stateless
// recovery case: a set whose template is current but whose stored partition cannot be parsed
// and whose status is behind its spec. Replacing that partition with the replica count would
// make the stateless diff read a negative update and move the members that are already on the
// new revision back to the old one, so the write has to wait for the observation instead.
// The sequence here is the real one: the template is written by the workload reconciler, then
// the set reports its generation and progress.
func TestCoordinatedRolloutStatelessInvalidPartitionRecovery(t *testing.T) {
	const group, namespace = "group", "default"
	const newHash = "new"

	type ordering struct {
		name string
		// setObservesFirst reports whether the RoleInstanceSet controller has already
		// acknowledged the unparsable partition when the group reconciles.
		setObservesFirst bool
		// stateless runs the set in the stateless pattern; stateful keeps the repair.
		stateless bool
	}
	for _, tt := range []ordering{
		{name: "the group reconciles before the set observes", stateless: true},
		{name: "the set observes before the group reconciles", stateless: true, setObservesFirst: true},
		{name: "a stateful set still repairs the unparsable partition", stateless: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

			rbg := wrappersv2.BuildBasicRoleBasedGroup(group, namespace).WithRoles([]workloadsv1alpha2.RoleSpec{
				wrappersv2.BuildStandaloneRole("prefill").WithReplicas(10).Obj(),
				wrappersv2.BuildStandaloneRole("decode").WithReplicas(10).Obj(),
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

			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg, policy).
				WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}, &workloadsv1alpha2.RoleInstanceSet{}).Build()
			r := &RoleBasedGroupReconciler{
				client:             store,
				apiReader:          store,
				scheme:             scheme,
				recorder:           record.NewFakeRecorder(1000),
				workloadReconciler: map[string]reconciler.WorkloadReconciler{},
			}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rbg)}

			// Write both templates through the real workload reconciler, so the sets carry
			// the same revision label and generation the RoleInstanceSet controller sees.
			for i := range rbg.Spec.Roles {
				role := &rbg.Spec.Roles[i]
				rec, err := r.getOrCreateWorkloadReconciler(ctx, role.GetWorkloadSpec())
				require.NoError(t, err)
				require.NoError(t, rec.Reconciler(ctx, rbg, role.DeepCopy(),
					&workloadsv1alpha2.RollingUpdate{Partition: ptr.To(intstr.FromInt32(0))}, newHash))
			}

			// A ten-instance v1 to v2 rollout with five members already on v2, then only the
			// stored partition is changed to a value the schema accepts and nothing parses.
			// Prefill's status lags its spec unless the set observes first.
			setProgress := func(roleName string, partition intstr.IntOrString, updated int32, observed bool) {
				ris := &workloadsv1alpha2.RoleInstanceSet{}
				require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: group + "-" + roleName}, ris))
				ris.Generation++
				ris.Spec.UpdateStrategy.Partition = &partition
				if tt.stateless {
					if ris.Annotations == nil {
						ris.Annotations = map[string]string{}
					}
					ris.Annotations[constants.RoleInstancePatternKey] = string(constants.StatelessPattern)
					// The pause patch tests the child's UID, as the API server would have set it.
					ris.UID = types.UID("ris-" + roleName)
				}
				require.NoError(t, store.Update(ctx, ris))
				ris.Status = workloadsv1alpha2.RoleInstanceSetStatus{
					ObservedGeneration: ris.Generation, Replicas: 10, ReadyReplicas: 10, UpdatedReplicas: updated,
				}
				if !observed {
					ris.Status.ObservedGeneration--
				}
				require.NoError(t, store.Status().Update(ctx, ris))
			}
			storedPartition := func(roleName string) string {
				ris := &workloadsv1alpha2.RoleInstanceSet{}
				require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: group + "-" + roleName}, ris))
				return ris.Spec.UpdateStrategy.Partition.String()
			}
			updatesPaused := func(roleName string) bool {
				ris := &workloadsv1alpha2.RoleInstanceSet{}
				require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: group + "-" + roleName}, ris))
				return ris.Spec.UpdateStrategy.Paused
			}

			setProgress("prefill", intstr.FromString("2"), 5, tt.setObservesFirst)
			setProgress("decode", intstr.FromInt32(6), 4, true)

			_, err := r.Reconcile(ctx, request)
			if tt.stateless && !tt.setObservesFirst {
				// The write is held back: the stored partition stays unparsable rather than
				// being replaced with the replica count, which would move the five v2 members
				// back to v1.
				require.ErrorContains(t, err, "not parsable")
				assert.Equal(t, "2", storedPartition("prefill"),
					"a stateless set must not have its partition repaired before it is observed")
				assert.True(t, updatesPaused("prefill"),
					"the set reads the invalid partition as zero, so its updates must be held")
				assert.Equal(t, "6", storedPartition("decode"), "the observed peer must hold its partition")
				assert.False(t, updatesPaused("decode"), "an observed peer is not held")

				// The set now acknowledges the partition and reports the progress it has.
				ris := &workloadsv1alpha2.RoleInstanceSet{}
				require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: namespace, Name: group + "-prefill"}, ris))
				ris.Status.ObservedGeneration = ris.Generation
				ris.Status.UpdatedReplicas = 5
				require.NoError(t, store.Status().Update(ctx, ris))

				_, err = r.Reconcile(ctx, request)
				require.NoError(t, err)
				assert.Equal(t, "5", storedPartition("prefill"),
					"the observed progress must be written as a partition that keeps the v2 members")
				assert.NotEqual(t, "10", storedPartition("prefill"),
					"writing the replica count would roll the five updated members back")
				assert.False(t, updatesPaused("prefill"),
					"the hold must be released once the set has observed the generation")
				return
			}

			require.NoError(t, err)
			if tt.stateless {
				assert.Equal(t, "5", storedPartition("prefill"),
					"an observed stateless set is paced from the progress it reports")
				assert.NotEqual(t, "10", storedPartition("prefill"))
				assert.False(t, updatesPaused("prefill"),
					"a set that observed before the group reconciled is never held")
				return
			}
			assert.False(t, updatesPaused("prefill"), "a stateful set is never held")
			// Stateful recovery is unchanged: the controller never observes an unparsable
			// partition, so allowing no updates writes a valid one over it.
			assert.Equal(t, "10", storedPartition("prefill"))
		})
	}
}

// TestRolloutDeferralWarningFiresOnChange pins the notification policy for a deferred role:
// the retry repeats the deferral, but the warning is an edge, so the same message is emitted
// once and a changed one emits again.
func TestRolloutDeferralWarningFiresOnChange(t *testing.T) {
	recorder := record.NewFakeRecorder(10)
	r := &RoleBasedGroupReconciler{recorder: recorder}
	rbg := wrappersv2.BuildBasicRoleBasedGroup("group", "default").Obj()
	rbg.UID = "group-uid"

	cause := errors.New("observe the RoleInstanceSet of role prefill: injected read failure")
	r.recordRolloutDeferralEventf(rbg, "prefill", cause)
	require.Len(t, recorder.Events, 1, "the first deferral is an edge")
	r.recordRolloutDeferralEventf(rbg, "prefill", cause)
	require.Len(t, recorder.Events, 1, "the same deferral on the retry must not emit again")

	r.recordRolloutDeferralEventf(rbg, "prefill", errors.New("a different deferral"))
	require.Len(t, recorder.Events, 2, "a changed deferral is a new edge")

	// Once the role is no longer deferred, the next deferral is an edge again.
	r.warnedRolloutDeferrals.Delete(rolloutDeferralKey(rbg, "prefill"))
	r.recordRolloutDeferralEventf(rbg, "prefill", cause)
	require.Len(t, recorder.Events, 3)
}

// liveRoleInstanceSets reads every role's child the way Step 3 of the reconcile does.
func liveRoleInstanceSets(
	ctx context.Context, r *RoleBasedGroupReconciler, rbg *workloadsv1alpha2.RoleBasedGroup,
) map[string]liveRoleInstanceSet {
	observations := make(map[string]liveRoleInstanceSet, len(rbg.Spec.Roles))
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		observations[role.Name] = r.readLiveRoleInstanceSet(ctx, rbg, role)
	}
	return observations
}

// TestRolloutReadsEachChildOnce pins the shared read. The rollout completion check and the
// pacing judge the same child, so before a child is written it is read uncached twice: once
// for that shared observation, and once by the writer for its own preconditions. A separate
// read for the pacing would cost a request per paced role on every reconcile and could show
// the two a different child.
func TestRolloutReadsEachChildOnce(t *testing.T) {
	const group, namespace = "group", "default"

	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	rbg := wrappersv2.BuildBasicRoleBasedGroup(group, namespace).WithRoles([]workloadsv1alpha2.RoleSpec{
		wrappersv2.BuildStandaloneRole("prefill").WithReplicas(10).Obj(),
		wrappersv2.BuildStandaloneRole("decode").WithReplicas(10).Obj(),
		wrappersv2.BuildStandaloneRole("router").WithReplicas(1).Obj(),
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

	// reads counts the uncached reads of each child until that child is written.
	reads, written := map[string]int{}, map[string]bool{}
	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg, policy).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}, &workloadsv1alpha2.RoleInstanceSet{}).Build()
	writer := interceptor.NewClient(store, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			// The writer applies an unstructured configuration, so the child is named by its JSON.
			var applied struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			}
			if data, err := json.Marshal(obj); err == nil && json.Unmarshal(data, &applied) == nil &&
				applied.Kind == "RoleInstanceSet" {
				written[applied.Metadata.Name] = true
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
	reader := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok && !written[key.Name] {
				reads[key.Name]++
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	r := &RoleBasedGroupReconciler{
		client: writer, apiReader: reader, scheme: scheme,
		recorder:           record.NewFakeRecorder(1000),
		workloadReconciler: map[string]reconciler.WorkloadReconciler{},
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rbg)}

	// Create the children, then start a rollout so the paced roles differ from their target.
	_, err := r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.NoError(t, store.Get(ctx, request.NamespacedName, rbg))
	for i := range rbg.Spec.Roles {
		rbg.Spec.Roles[i].StandalonePattern.Template.Spec.Containers[0].Image = "new:v2"
	}
	require.NoError(t, store.Update(ctx, rbg))

	reads, written = map[string]int{}, map[string]bool{}
	_, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Len(t, written, 3, "the rollout must have written every child")
	assert.Equal(t, map[string]int{group + "-prefill": 2, group + "-decode": 2, group + "-router": 2}, reads)
}

// unpacedFixture is a group of roles that no CoordinatedPolicy paces, with a reader whose
// reads of RoleInstanceSets and of their instances can be made to fail.
type unpacedFixture struct {
	ctx     context.Context
	store   client.WithWatch
	r       *RoleBasedGroupReconciler
	request ctrl.Request
	// failGet names the child whose read fails and failList the role whose instances cannot
	// be listed. An empty name fails nothing.
	failGet, failList string
}

func newUnpacedFixture(t *testing.T, roles ...workloadsv1alpha2.RoleSpec) *unpacedFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	rbg := wrappersv2.BuildBasicRoleBasedGroup("group", "default").WithRoles(roles).Obj()
	rbg.UID = "group-uid"
	f := &unpacedFixture{ctx: context.Background(), request: ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rbg)}}
	f.store = fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}, &workloadsv1alpha2.RoleInstanceSet{}).Build()
	reader := interceptor.NewClient(f.store, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok && key.Name == f.failGet {
				return errors.New("injected read failure")
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*workloadsv1alpha2.RoleInstanceList); ok && f.failList != "" {
				options := &client.ListOptions{}
				options.ApplyOptions(opts)
				if options.LabelSelector != nil && strings.Contains(options.LabelSelector.String(), "role-name="+f.failList) {
					return errors.New("injected list failure")
				}
			}
			return c.List(ctx, list, opts...)
		},
	})
	f.r = &RoleBasedGroupReconciler{
		client: f.store, apiReader: reader, scheme: scheme,
		recorder:           record.NewFakeRecorder(1000),
		workloadReconciler: map[string]reconciler.WorkloadReconciler{},
	}
	return f
}

func (f *unpacedFixture) child(t *testing.T, role string) *workloadsv1alpha2.RoleInstanceSet {
	t.Helper()
	ris := &workloadsv1alpha2.RoleInstanceSet{}
	require.NoError(t, f.store.Get(f.ctx, client.ObjectKey{Namespace: "default", Name: "group-" + role}, ris))
	return ris
}

func (f *unpacedFixture) group(t *testing.T) *workloadsv1alpha2.RoleBasedGroup {
	t.Helper()
	rbg := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, f.store.Get(f.ctx, f.request.NamespacedName, rbg))
	return rbg
}

// settle creates the children and lets each of them report that it observed its spec. With
// no replicas that is a complete rollout, and the completion check goes on to list instances.
func (f *unpacedFixture) settle(t *testing.T, roles ...string) {
	t.Helper()
	_, err := f.r.Reconcile(f.ctx, f.request)
	require.NoError(t, err)
	for _, role := range roles {
		ris := f.child(t, role)
		ris.Status.ObservedGeneration = ris.Generation
		require.NoError(t, f.store.Status().Update(f.ctx, ris))
	}
	_, err = f.r.Reconcile(f.ctx, f.request)
	require.NoError(t, err)
}

func rolloutInProgress(rbg *workloadsv1alpha2.RoleBasedGroup) metav1.ConditionStatus {
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))
	if condition == nil {
		return ""
	}
	return condition.Status
}

// TestUnreadableChildDefersOnlyItsRole covers a failed read of a role no policy paces. The
// role is skipped, its peer is still reconciled, and the failure is reported as an incomplete
// observation rather than as a blocker. It does so for the read of the child and for the
// list of its instances.
func TestUnreadableChildDefersOnlyItsRole(t *testing.T) {
	for _, tt := range []struct {
		name string
		arm  func(*unpacedFixture)
		// editPrefill gives prefill a pending write, so the test can see that it is held
		// back. The instances are only listed for a child that already has its target.
		editPrefill bool
		wantErr     string
	}{
		{
			name:        "the child cannot be read",
			arm:         func(f *unpacedFixture) { f.failGet = "group-prefill" },
			editPrefill: true,
			wantErr:     "observe the RoleInstanceSet of role prefill: injected read failure",
		},
		{
			name:    "the instances of the child cannot be listed",
			arm:     func(f *unpacedFixture) { f.failList = "prefill" },
			wantErr: "observe the RoleInstanceSet of role prefill: injected list failure",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newUnpacedFixture(t,
				wrappersv2.BuildStandaloneRole("prefill").WithReplicas(0).Obj(),
				wrappersv2.BuildStandaloneRole("decode").WithReplicas(0).Obj(),
			)
			f.settle(t, "prefill", "decode")

			rbg := f.group(t)
			if tt.editPrefill {
				rbg.Spec.Roles[0].Labels = map[string]string{"edited": "yes"}
			}
			rbg.Spec.Roles[1].Replicas = ptr.To(int32(3))
			require.NoError(t, f.store.Update(f.ctx, rbg))

			tt.arm(f)
			_, err := f.r.Reconcile(f.ctx, f.request)
			require.ErrorContains(t, err, tt.wantErr)
			assert.NotContains(t, f.child(t, "prefill").Labels, "edited",
				"a role whose child cannot be read must not be written")
			assert.Equal(t, int32(3), *f.child(t, "decode").Spec.Replicas, "its peer must still be reconciled")

			progressing := apimeta.FindStatusCondition(f.group(t).Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
			require.NotNil(t, progressing)
			assert.Equal(t, metav1.ConditionUnknown, progressing.Status)
			assert.Equal(t, constants.DegradedReasonObservationIncomplete, progressing.Reason,
				"a failed read is an incomplete observation, not an operation blocker")

			f.failGet, f.failList = "", ""
			_, err = f.r.Reconcile(f.ctx, f.request)
			require.NoError(t, err)
			if tt.editPrefill {
				assert.Equal(t, "yes", f.child(t, "prefill").Labels["edited"], "the retry must reconcile the role")
			}
		})
	}
}

// TestFailedReadKeepsTheRolloutVerdict pins what a failed read does to the rollout
// condition: nothing. It cannot confirm a rollout, and it must not report one on a settled
// group either, because a RoleBasedGroupSet stops counting such a child as ready.
func TestFailedReadKeepsTheRolloutVerdict(t *testing.T) {
	for _, tt := range []struct {
		name string
		// inProgress is what the status says before the read fails.
		inProgress metav1.ConditionStatus
	}{
		{name: "a settled group stays settled", inProgress: metav1.ConditionFalse},
		{name: "an unconfirmed rollout stays unconfirmed", inProgress: metav1.ConditionTrue},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newUnpacedFixture(t,
				wrappersv2.BuildStandaloneRole("prefill").WithReplicas(0).Obj(),
				wrappersv2.BuildStandaloneRole("decode").WithReplicas(0).Obj(),
			)
			f.settle(t, "prefill", "decode")
			rbg := f.group(t)
			require.Equal(t, metav1.ConditionFalse, rolloutInProgress(rbg), "the fixture must be settled")
			if tt.inProgress == metav1.ConditionTrue {
				apimeta.SetStatusCondition(&rbg.Status.Conditions, metav1.Condition{
					Type:   string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress),
					Status: metav1.ConditionTrue, Reason: "RolesUpdating", ObservedGeneration: rbg.Generation,
				})
				require.NoError(t, f.store.Status().Update(f.ctx, rbg))
			}

			// Decode is readable and complete. Only prefill is unknown.
			f.failGet = "group-prefill"
			_, err := f.r.Reconcile(f.ctx, f.request)
			require.ErrorContains(t, err, "observe the RoleInstanceSet of role prefill")
			assert.Equal(t, tt.inProgress, rolloutInProgress(f.group(t)))
		})
	}
}

// TestFailedReadIsReturnedWhenTheRoleIsNotReached covers a reconcile that ends before it
// reaches the role whose child could not be read. The failed read must still be returned.
func TestFailedReadIsReturnedWhenTheRoleIsNotReached(t *testing.T) {
	prefill := wrappersv2.BuildStandaloneRole("prefill").WithReplicas(0).Obj()
	prefill.Dependencies = []string{"gate"}
	f := newUnpacedFixture(t, prefill,
		// The gate never has a ready replica, so the reconcile ends at prefill's dependency.
		wrappersv2.BuildStandaloneRole("gate").WithReplicas(1).Obj(),
	)
	_, err := f.r.Reconcile(f.ctx, f.request)
	require.ErrorContains(t, err, "dependencies not met for role 'prefill'")

	f.failGet = "group-prefill"
	_, err = f.r.Reconcile(f.ctx, f.request)
	require.ErrorContains(t, err, "dependencies not met for role 'prefill'")
	require.ErrorContains(t, err, "observe the RoleInstanceSet of role prefill: injected read failure")
}
