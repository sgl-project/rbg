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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	"sigs.k8s.io/rbgs/pkg/scheduler"
	gangcommon "sigs.k8s.io/rbgs/pkg/scheduler/common"
	"sigs.k8s.io/rbgs/pkg/utils"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

func rolloutTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	return scheme
}

func rolloutTestFixture(t *testing.T) (*workloadsv1alpha2.RoleBasedGroup, []client.Object) {
	t.Helper()
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "group", Namespace: "default", UID: "rbg-uid", Generation: 2},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{{
			Name: "role", Replicas: ptr.To(int32(1)),
		}}},
	}
	role := &rbg.Spec.Roles[0]
	meta := metav1.ObjectMeta{
		Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace, UID: "workload-uid", Generation: 2,
		Labels:          map[string]string{fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name): "target"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rbg, workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))},
	}
	ris := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: meta,
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "role"}},
		},
		Status: workloadsv1alpha2.RoleInstanceSetStatus{
			ObservedGeneration: 2, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, UpdatedReadyReplicas: 1,
			UpdateRevision: "group-role-targetri",
		},
	}
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name: "instance", Namespace: rbg.Namespace, UID: "instance-uid", Generation: 2,
			Labels: map[string]string{
				"app":                                 "role",
				appsv1.ControllerRevisionHashLabelKey: "targetri",
				constants.RoleInstanceOwnerLabelKey:   string(ris.UID),
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ris, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet"))},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{Components: []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker", Size: ptr.To(int32(1))}}},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			ObservedGeneration: 2,
			ComponentStatuses:  []workloadsv1alpha2.RoleInstanceComponentStatus{{Name: "worker", Size: 1, ReadyReplicas: 1, UpdatedReplicas: 1}},
			Conditions:         []workloadsv1alpha2.RoleInstanceCondition{{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue}},
		},
	}
	return rbg, []client.Object{ris, instance}
}

func TestRoleWorkloadRolloutComplete(t *testing.T) {
	for _, test := range []string{"complete", "old hash", "missing hash", "unknown target", "foreign owner", "terminating", "replica drift", "old generation", "updating or paused", "missing workload", "wrong name", "long name", "unsupported kind"} {
		t.Run(test, func(t *testing.T) {
			rbg, objects := rolloutTestFixture(t)
			role := &rbg.Spec.Roles[0]
			expected := "target"
			switch test {
			case "old hash":
				objects[0].GetLabels()[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)] = "old"
			case "missing hash":
				objects[0].SetLabels(nil)
			case "unknown target":
				expected = ""
			case "foreign owner":
				objects[0].GetOwnerReferences()[0].UID = "another-rbg"
			case "terminating":
				objects[0].SetDeletionTimestamp(ptr.To(metav1.Now()))
				objects[0].SetFinalizers([]string{"test-finalizer"})
			case "replica drift":
				role.Replicas = ptr.To(int32(2))
			case "old generation":
				objects[0].SetGeneration(3)
			case "updating or paused":
				ris := objects[0].(*workloadsv1alpha2.RoleInstanceSet)
				ris.Spec.UpdateStrategy.Paused = true
				ris.Status.UpdatedReplicas = 0
			case "missing workload":
				objects = objects[1:]
			case "wrong name":
				objects[0].SetName("not-the-target")
			case "long name":
				// Name lookup must use GetWorkloadName's 63-character truncation.
				rbg.Name = strings.Repeat("g", 60)
				objects[0].SetName(rbg.GetWorkloadName(role))
			case "unsupported kind":
				// v0.10.0 reconciles only RoleInstanceSet; a role that slips past
				// preCheck must fail closed instead of reporting completion.
				role.Annotations = map[string]string{
					constants.RoleWorkloadTypeAnnotationKey: constants.StatefulSetWorkloadType,
				}
			}
			c := fake.NewClientBuilder().WithScheme(rolloutTestScheme(t)).WithObjects(objects...).Build()
			r := &RoleBasedGroupReconciler{client: c, apiReader: c}
			complete, err := r.roleWorkloadRolloutComplete(context.Background(), rbg, role, expected)
			if test == "unsupported kind" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "unsupported rollout workload kind")
				assert.False(t, complete)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test == "complete" || test == "long name", complete)
		})
	}
}

func TestRoleInstanceSetRolloutChecksLiveInstances(t *testing.T) {
	for _, test := range []string{"complete", "full revision name", "stateful without owner label", "old revision", "paused with stale updated counts", "old instance generation", "components still updating", "missing component status", "not ready", "terminating", "missing instance", "foreign instance", "surplus instance", "old updated ready count", "missing update revision", "zero replicas"} {
		t.Run(test, func(t *testing.T) {
			rbg, objects := rolloutTestFixture(t)
			ris := objects[0].(*workloadsv1alpha2.RoleInstanceSet)
			instance := objects[1].(*workloadsv1alpha2.RoleInstance)
			switch test {
			case "full revision name":
				instance.Labels[appsv1.ControllerRevisionHashLabelKey] = ris.Status.UpdateRevision
			case "stateful without owner label":
				delete(instance.Labels, constants.RoleInstanceOwnerLabelKey)
			case "old revision":
				instance.Labels[appsv1.ControllerRevisionHashLabelKey] = "old"
			case "paused with stale updated counts":
				// A pause must not let old, fully updated counts acknowledge a new spec.
				ris.Spec.UpdateStrategy.Paused = true
				ris.Generation++
			case "old instance generation":
				instance.Generation++
			case "components still updating":
				instance.Status.ComponentStatuses[0].UpdatedReplicas = 0
			case "missing component status":
				instance.Status.ComponentStatuses = nil
			case "not ready":
				instance.Status.Conditions = nil
			case "terminating":
				instance.DeletionTimestamp = ptr.To(metav1.Now())
				instance.Finalizers = []string{"test-finalizer"}
			case "missing instance":
				objects = objects[:1]
			case "foreign instance":
				instance.OwnerReferences[0].UID = "another-ris"
			case "surplus instance":
				extra := instance.DeepCopy()
				extra.Name = "extra"
				objects = append(objects, extra)
			case "old updated ready count":
				ris.Status.UpdatedReadyReplicas = 0
			case "missing update revision":
				ris.Status.UpdateRevision = ""
			case "zero replicas":
				rbg.Spec.Roles[0].Replicas = ptr.To(int32(0))
				ris.Spec.Replicas = ptr.To(int32(0))
				ris.Status = workloadsv1alpha2.RoleInstanceSetStatus{ObservedGeneration: 2}
				objects = objects[:1]
			}
			c := fake.NewClientBuilder().WithScheme(rolloutTestScheme(t)).WithObjects(objects...).Build()
			r := &RoleBasedGroupReconciler{client: c, apiReader: c}
			complete, err := r.roleWorkloadRolloutComplete(context.Background(), rbg, &rbg.Spec.Roles[0], "target")
			require.NoError(t, err)
			assert.Equal(t, test == "complete" || test == "full revision name" || test == "stateful without owner label" || test == "zero replicas", complete)
		})
	}
}

func TestRolloutStatusAPIError(t *testing.T) {
	apiErr := errors.New("apiserver unavailable")
	for _, operation := range []string{"get", "list"} {
		t.Run(operation, func(t *testing.T) {
			rbg, objects := rolloutTestFixture(t)
			c := fake.NewClientBuilder().WithScheme(rolloutTestScheme(t)).WithObjects(objects...).Build()
			reader := interceptor.NewClient(c, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if operation == "get" {
						return apiErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return apiErr },
			})
			r := &RoleBasedGroupReconciler{client: c, apiReader: reader}
			complete, err := r.roleWorkloadRolloutComplete(context.Background(), rbg, &rbg.Spec.Roles[0], "target")
			assert.False(t, complete)
			require.ErrorIs(t, err, apiErr)
		})
	}
}

func TestConstructRoleStatusesPublishesRolloutBarrier(t *testing.T) {
	for _, test := range []string{"before workload update", "unobserved workload", "complete"} {
		t.Run(test, func(t *testing.T) {
			ctx := context.Background()
			rbg, objects := rolloutTestFixture(t)
			rbg.Annotations = map[string]string{constants.RolloutRequestAnnotationKey: "3"}
			rbg.Status.ObservedRolloutRequest = "2"
			rbg.Status.RoleStatuses = []workloadsv1alpha2.RoleStatus{{Name: "role", Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1}}
			rbg.Status.Conditions = []metav1.Condition{{
				Type: string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress), Status: metav1.ConditionFalse,
				ObservedGeneration: 1, Reason: "AllRolesUpdated", LastTransitionTime: metav1.Now(),
			}}
			if test == "unobserved workload" {
				ris := objects[0].(*workloadsv1alpha2.RoleInstanceSet)
				ris.Generation++
				ris.Status.Replicas, ris.Status.ReadyReplicas, ris.Status.UpdatedReplicas = 0, 0, 0
			}
			scheme := rolloutTestScheme(t)
			patches := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, rbg)...).
				WithStatusSubresource(rbg).WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			// Before Step 8, only apiReader sees that the target was not applied.
			// An unobserved workload instead exercises preserved old capacity counts.
			ris := objects[0].(*workloadsv1alpha2.RoleInstanceSet)
			if test == "before workload update" {
				ris.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, "role")] = "old"
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			r := &RoleBasedGroupReconciler{client: c, apiReader: reader, scheme: scheme, recorder: record.NewFakeRecorder(10),
				workloadReconciler: make(map[string]reconciler.WorkloadReconciler)}
			_, _, err := r.constructAndUpdateRoleStatuses(ctx, rbg, map[string]string{"role": "target"}, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, patches)
			got := &workloadsv1alpha2.RoleBasedGroup{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rbg), got))
			assert.Equal(t, rbg.Generation, got.Status.ObservedGeneration)
			assert.True(t, apimeta.IsStatusConditionTrue(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady)))
			condition := apimeta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))
			require.NotNil(t, condition)
			assert.Equal(t, rbg.Generation, condition.ObservedGeneration)
			assert.Equal(t, test != "complete", condition.Status == metav1.ConditionTrue)
			assert.Equal(t, "2", got.Status.ObservedRolloutRequest, "status construction must not acknowledge a request before workload application")
			require.NoError(t, r.finalizeRolloutStatus(ctx, rbg, map[string]string{"role": "target"}))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rbg), got))
			wantAck := "2"
			if test == "complete" {
				wantAck = "3"
			}
			assert.Equal(t, wantAck, got.Status.ObservedRolloutRequest)
			require.NoError(t, r.setGangConfiguredCondition(ctx, rbg, &gangcommon.GangStrategy{}, nil))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rbg), got))
			assert.Equal(t, wantAck, got.Status.ObservedRolloutRequest, "the second SSA status writer must preserve acknowledgement")
		})
	}
}

func TestPostApplicationRolloutCompletion(t *testing.T) {
	for _, test := range []struct {
		name     string
		request  string
		observed string
	}{
		{name: "pending request", request: "3", observed: "2"},
		{name: "acknowledged request", request: "3", observed: "3"},
		{name: "standalone"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			rbg, objects := rolloutTestFixture(t)
			rbg.Annotations = map[string]string{constants.RolloutRequestAnnotationKey: test.request}
			rbg.Status.ObservedRolloutRequest = test.observed
			ris := objects[0].(*workloadsv1alpha2.RoleInstanceSet)
			hashKey := fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, "role")
			ris.Labels[hashKey] = "old"
			patches := 0
			scheme := rolloutTestScheme(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, rbg)...).
				WithStatusSubresource(rbg).WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					patches++
					return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme, recorder: record.NewFakeRecorder(10),
				workloadReconciler: make(map[string]reconciler.WorkloadReconciler)}
			expected := map[string]string{"role": "target"}
			_, _, err := r.constructAndUpdateRoleStatuses(ctx, rbg, expected, nil)
			require.NoError(t, err)
			require.True(t, apimeta.IsStatusConditionTrue(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress)))
			require.NoError(t, r.finalizeRolloutStatus(ctx, rbg, expected))
			assert.Equal(t, 1, patches, "incomplete workloads must retain the barrier and request")
			assert.Equal(t, test.observed, rbg.Status.ObservedRolloutRequest)

			updated := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ris), updated))
			updated.Labels[hashKey] = "target"
			require.NoError(t, c.Update(ctx, updated))
			assert.Equal(t, ris.Generation, updated.Generation)
			assert.Equal(t, ris.Spec, updated.Spec)
			assert.False(t, WorkloadPredicate().Update(event.UpdateEvent{ObjectOld: ris, ObjectNew: updated}))
			require.NoError(t, r.finalizeRolloutStatus(ctx, rbg, expected))
			got := &workloadsv1alpha2.RoleBasedGroup{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rbg), got))
			condition := apimeta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))
			require.NotNil(t, condition)
			assert.Equal(t, metav1.ConditionFalse, condition.Status)
			assert.Equal(t, rbg.Generation, condition.ObservedGeneration)
			assert.Equal(t, "AllRolesUpdated", condition.Reason)
			assert.Equal(t, test.request, got.Status.ObservedRolloutRequest)
			assert.Equal(t, 2, patches, "completion and acknowledgement must share one status patch")
			require.NoError(t, r.finalizeRolloutStatus(ctx, rbg, expected))
			assert.Equal(t, 2, patches, "completed rollouts must not be patched again")
		})
	}
}

func TestRoleHashUpgradeConvergesWithoutChangingWorkloadTemplates(t *testing.T) {
	// A coordinated group is the case the plain fixture cannot reach: the children are only part
	// way through a rollout when the hash recipe changes, so the upgrade has to keep the progress
	// they already made. A label that only describes the same template must not read as zero
	// progress and hand the in-flight role a partition that rolls the remaining instances at once.
	t.Run("coordinated", func(t *testing.T) {
		ctx := context.Background()
		rbg, objects := rolloutTestFixture(t)
		rbg.APIVersion, rbg.Kind = workloadsv1alpha2.GroupVersion.String(), "RoleBasedGroup"
		rbg.Annotations = map[string]string{
			constants.DiscoveryConfigVersionAnnotationKey: "v1",
			constants.GroupExclusiveTopologyKey:           "kubernetes.io/hostname",
		}
		first := &rbg.Spec.Roles[0]
		first.Replicas = ptr.To(int32(4))
		second := *first.DeepCopy()
		second.Name = "other"
		rbg.Spec.Roles = append(rbg.Spec.Roles, second)
		for i := range rbg.Spec.Roles {
			role := &rbg.Spec.Roles[i]
			role.Pattern = wrappersv2.BuildStandaloneRole(role.Name).Obj().Pattern
			rolling := wrappersv2.BuildRollingUpdate(1, 0)
			rolling.Type = workloadsv1alpha2.RecreatePodUpdateStrategyType
			rolling.Partition = ptr.To(intstr.FromInt32(0))
			role.RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
				Type: workloadsv1alpha2.RollingUpdateStrategyType, RollingUpdate: &rolling,
			}
		}
		skew := intstr.FromInt32(1)
		policy := &workloadsv1alpha2.CoordinatedPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: rbg.Name, Namespace: rbg.Namespace},
			Spec: workloadsv1alpha2.CoordinatedPolicySpec{
				Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
					Name:  "rule",
					Roles: []string{first.Name, second.Name},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &skew},
					},
				}},
			},
		}
		scheme := rolloutTestScheme(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg, policy).
			WithStatusSubresource(rbg, objects[0]).Build()
		revision, err := utils.NewRevision(ctx, c, rbg, nil)
		require.NoError(t, err)
		revision.UID = "pre-upgrade-revision"
		require.NoError(t, c.Create(ctx, revision))
		legacyHashes, err := utils.GetRolesRevisionHash(revision)
		require.NoError(t, err)
		gang, err := scheduler.NewGangScheduler(scheduler.KubeSchedulerPlugin, c, "")
		require.NoError(t, err)
		reconcilers := make(map[string]reconciler.WorkloadReconciler, len(rbg.Spec.Roles))
		for i := range rbg.Spec.Roles {
			role := &rbg.Spec.Roles[i]
			rec, err := reconciler.NewWorkloadReconciler(role.GetWorkloadSpec(), scheme, c)
			require.NoError(t, err)
			rec.(reconciler.GangSchedulerSetter).SetGangScheduler(gang)
			require.NoError(t, rec.Reconciler(ctx, rbg, role.DeepCopy(), nil, legacyHashes[role.Name]))
			reconcilers[role.GetWorkloadType()] = rec
		}
		// Both roles have one of four instances on the target template: a coordinated rollout in
		// flight when the recipe changes.
		progress := map[string]int32{first.Name: 1, second.Name: 1}
		before := make(map[string]*workloadsv1alpha2.RoleInstanceSet, len(rbg.Spec.Roles))
		for i := range rbg.Spec.Roles {
			role := &rbg.Spec.Roles[i]
			child := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, c.Get(ctx, client.ObjectKey{
				Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(role),
			}, child))
			child.Generation = 2
			require.NoError(t, c.Update(ctx, child))
			child.Status = workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: 2, Replicas: 4, UpdatedReplicas: progress[role.Name], ReadyReplicas: progress[role.Name],
			}
			require.NoError(t, c.Status().Update(ctx, child))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(child), child))
			require.Equal(t, legacyHashes[role.Name], child.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)])
			before[role.Name] = child.DeepCopy()
		}
		r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme, recorder: record.NewFakeRecorder(20),
			workloadReconciler: reconcilers}
		expected, expectedTemplates, err := r.handleRevisions(ctx, rbg)
		require.NoError(t, err)
		require.NotEqual(t, legacyHashes[first.Name], expected[first.Name],
			"the old fixture must exercise the changed hash recipe")
		roleStatuses := make([]workloadsv1alpha2.RoleStatus, 0, len(rbg.Spec.Roles))
		for i := range rbg.Spec.Roles {
			role := &rbg.Spec.Roles[i]
			roleStatuses = append(roleStatuses, workloadsv1alpha2.RoleStatus{
				Name: role.Name, Replicas: 4, UpdatedReplicas: progress[role.Name], ReadyReplicas: progress[role.Name],
			})
		}
		plan, err := r.handleCoordinationStrategies(ctx, rbg, roleStatuses, nil, nil, expected, expectedTemplates)
		require.NoError(t, err)
		strategy, ok := plan.strategies[first.Name]
		require.True(t, ok, "the coordinated role must get a strategy")
		require.NotNil(t, strategy.Partition)
		// The same fixture with the label this controller writes is the reference: the two labels
		// describe one template, so the hold must come out the same. Without that equivalence the
		// legacy child reads as zero progress and the role loses the hold it already had.
		for i := range rbg.Spec.Roles {
			role := &rbg.Spec.Roles[i]
			child := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(before[role.Name]), child))
			child.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)] = expected[role.Name]
			require.NoError(t, c.Update(ctx, child))
		}
		relabelled, err := r.handleCoordinationStrategies(ctx, rbg, roleStatuses, nil, nil, expected, expectedTemplates)
		require.NoError(t, err)
		require.NotNil(t, relabelled.strategies[first.Name].Partition)
		assert.Equal(t, relabelled.strategies[first.Name].Partition.IntVal, strategy.Partition.IntVal,
			"a legacy label that describes the same template must hold the same partition as the label this controller writes")
		// Put the legacy label back: the rest of the test is the upgrade from the earlier release.
		for i := range rbg.Spec.Roles {
			role := &rbg.Spec.Roles[i]
			child := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(before[role.Name]), child))
			child.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)] = legacyHashes[role.Name]
			require.NoError(t, c.Update(ctx, child))
		}

		// The migration rewrites the label and nothing else: the template each child renders, its
		// identity and its owner stay as they were, and the hold the strategy asked for is the hold
		// the next pass asks for again.
		for i := range rbg.Spec.Roles {
			role := &rbg.Spec.Roles[i]
			rec := reconcilers[role.GetWorkloadType()]
			// Render with the hold the strategy asked for, as the reconcile does: passing nothing
			// would render the fixture's own partition of zero and skip the very hold this test
			// exists to protect.
			strategy, coordinated := plan.strategies[role.Name]
			require.True(t, coordinated, "role %s must get a coordination strategy", role.Name)
			require.NotNil(t, strategy.Partition)
			// The coordination strategy goes through the same argument the reconcile passes, so the
			// production override is what the assertion below exercises.
			require.NoError(t, rec.Reconciler(ctx, rbg, role.DeepCopy(), &strategy, expected[role.Name]))
			child := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(before[role.Name]), child))
			assert.Equal(t, expected[role.Name], child.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)])
			require.NotNil(t, child.Spec.UpdateStrategy.Partition, "role %s: the migrated child must render with the hold", role.Name)
			assert.Equal(t, strategy.Partition.IntVal, child.Spec.UpdateStrategy.Partition.IntVal,
				"role %s: the stored partition has to be the one the strategy asked for", role.Name)
			assert.Equal(t, before[role.Name].GetUID(), child.UID)
			assert.Equal(t, before[role.Name].GetOwnerReferences(), child.GetOwnerReferences())
			assert.Equal(t, upgradeWorkloadTemplate(before[role.Name]), upgradeWorkloadTemplate(child))
		}
		for pass := 0; pass < 3; pass++ {
			hashes, templates, err := r.handleRevisions(ctx, rbg)
			require.NoError(t, err)
			require.Equal(t, expected, hashes)
			again, err := r.handleCoordinationStrategies(ctx, rbg, roleStatuses, nil, nil, hashes, templates)
			require.NoError(t, err)
			require.Equal(t, plan.strategies, again.strategies, "repeated reconciliation must not move the hold")
		}
	})
	for _, annotation := range []string{constants.GroupExclusiveTopologyKey, constants.GangSchedulingAnnotationKey} {
		t.Run(annotation, func(t *testing.T) {
			ctx := context.Background()
			rbg, objects := rolloutTestFixture(t)
			rbg.APIVersion, rbg.Kind = workloadsv1alpha2.GroupVersion.String(), "RoleBasedGroup"
			rbg.Annotations = map[string]string{constants.DiscoveryConfigVersionAnnotationKey: "v1", annotation: "true"}
			if annotation == constants.GroupExclusiveTopologyKey {
				rbg.Annotations[annotation] = "kubernetes.io/hostname"
			}
			role := &rbg.Spec.Roles[0]
			role.Pattern = wrappersv2.BuildStandaloneRole(role.Name).Obj().Pattern
			rolling := wrappersv2.BuildRollingUpdate(1, 0)
			rolling.Type = workloadsv1alpha2.RecreatePodUpdateStrategyType
			rolling.Partition = ptr.To(intstr.FromInt32(0))
			role.RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
				Type: workloadsv1alpha2.RollingUpdateStrategyType, RollingUpdate: &rolling,
			}
			scheme := rolloutTestScheme(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg).WithStatusSubresource(rbg, objects[0]).Build()
			revision, err := utils.NewRevision(ctx, c, rbg, nil)
			require.NoError(t, err)
			revision.UID = "pre-upgrade-revision"
			require.NoError(t, c.Create(ctx, revision))
			// Before the annotation fold, workloads used the persisted revision's role hash directly.
			legacyHashes, err := utils.GetRolesRevisionHash(revision)
			require.NoError(t, err)
			hashKey := fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)
			rec, err := reconciler.NewWorkloadReconciler(role.GetWorkloadSpec(), scheme, c)
			require.NoError(t, err)
			gang, err := scheduler.NewGangScheduler(scheduler.KubeSchedulerPlugin, c, "")
			require.NoError(t, err)
			rec.(reconciler.GangSchedulerSetter).SetGangScheduler(gang)
			require.NoError(t, rec.Reconciler(ctx, rbg, role.DeepCopy(), nil, legacyHashes[role.Name]))
			workload := objects[0].DeepCopyObject().(client.Object)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(objects[0]), workload))
			workload.SetUID(objects[0].GetUID())
			workload.SetGeneration(2)
			require.NoError(t, c.Update(ctx, workload))
			objects = seedUpgradeWorkloadStatus(t, workload, objects)
			require.NoError(t, c.Status().Update(ctx, workload))
			for _, dependent := range objects[1:] {
				require.NoError(t, c.Create(ctx, dependent))
			}
			initialRevisions := &appsv1.ControllerRevisionList{}
			require.NoError(t, c.List(ctx, initialRevisions))
			before := workload.DeepCopyObject().(client.Object)
			require.Equal(t, legacyHashes[role.Name], before.GetLabels()[hashKey])
			r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme, recorder: record.NewFakeRecorder(20),
				workloadReconciler: map[string]reconciler.WorkloadReconciler{role.GetWorkloadType(): rec}}
			complete, err := r.roleWorkloadRolloutComplete(ctx, rbg, role, legacyHashes[role.Name])
			require.NoError(t, err)
			require.True(t, complete, "the fixture must already be serving before the upgrade")

			expected, _, err := r.handleRevisions(ctx, rbg)
			require.NoError(t, err)
			require.NotEqual(t, legacyHashes[role.Name], expected[role.Name], "the old fixture must exercise the changed hash recipe")
			_, _, err = r.constructAndUpdateRoleStatuses(ctx, rbg, expected, nil)
			require.NoError(t, err)
			require.True(t, apimeta.IsStatusConditionTrue(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress)))
			require.NoError(t, rec.Reconciler(ctx, rbg, role.DeepCopy(), nil, expected[role.Name]))
			require.NoError(t, r.finalizeRolloutStatus(ctx, rbg, expected))
			require.True(t, apimeta.IsStatusConditionFalse(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress)))
			require.Empty(t, rbg.Status.ObservedRolloutRequest, "standalone upgrades must not invent a rollout request")
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(before), workload))
			assert.Equal(t, expected[role.Name], workload.GetLabels()[hashKey])
			assert.Equal(t, before.GetUID(), workload.GetUID())
			assert.Equal(t, before.GetOwnerReferences(), workload.GetOwnerReferences())
			assert.Equal(t, upgradeWorkloadTemplate(before), upgradeWorkloadTemplate(workload))

			for pass := 0; pass < 5; pass++ {
				hashes, _, err := r.handleRevisions(ctx, rbg)
				require.NoError(t, err)
				require.Equal(t, expected, hashes)
				require.NoError(t, rec.Reconciler(ctx, rbg, role.DeepCopy(), nil, hashes[role.Name]))
				require.NoError(t, r.finalizeRolloutStatus(ctx, rbg, hashes))
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(before), workload))
				assert.Equal(t, before.GetUID(), workload.GetUID())
				assert.Equal(t, expected[role.Name], workload.GetLabels()[hashKey])
				assert.Equal(t, upgradeWorkloadTemplate(before), upgradeWorkloadTemplate(workload))
			}
			settled := workload.DeepCopyObject().(client.Object)
			require.NoError(t, rec.Reconciler(ctx, rbg, role.DeepCopy(), nil, expected[role.Name]))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(before), workload))
			assert.Equal(t, settled, workload, "repeated reconciliation must preserve the entire settled workload")
			for _, dependent := range objects[1:] {
				got := dependent.DeepCopyObject().(client.Object)
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(dependent), got))
				assert.Equal(t, dependent, got, "the existing instance or LWS leader/worker chain must stay untouched")
			}
			revisions := &appsv1.ControllerRevisionList{}
			require.NoError(t, c.List(ctx, revisions))
			assert.ElementsMatch(t, initialRevisions.Items, revisions.Items, "hash migration must reuse persisted revisions")
		})
	}
}

func upgradeWorkloadTemplate(workload client.Object) interface{} {
	if ris, ok := workload.(*workloadsv1alpha2.RoleInstanceSet); ok {
		return ris.Spec.RoleInstanceTemplate
	}
	return nil
}

// Workload statuses model an already-running controller; this is not a kubelet E2E.
func seedUpgradeWorkloadStatus(t *testing.T, workload client.Object, objects []client.Object) []client.Object {
	t.Helper()
	obj := workload.(*workloadsv1alpha2.RoleInstanceSet)
	obj.Status = objects[0].(*workloadsv1alpha2.RoleInstanceSet).Status
	instance := objects[1].(*workloadsv1alpha2.RoleInstance)
	for key, value := range obj.Spec.Selector.MatchLabels {
		instance.Labels[key] = value
	}
	return objects
}

func TestConstructRoleStatusesWaitsForEveryRole(t *testing.T) {
	ctx := context.Background()
	rbg, objects := rolloutTestFixture(t)
	first := objects[0].(*workloadsv1alpha2.RoleInstanceSet)
	instance := objects[1].(*workloadsv1alpha2.RoleInstance)
	first.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, "role")] = "old"
	secondRole := *rbg.Spec.Roles[0].DeepCopy()
	secondRole.Name = "other"
	rbg.Spec.Roles = append(rbg.Spec.Roles, secondRole)
	second := first.DeepCopy()
	second.Name = rbg.GetWorkloadName(&secondRole)
	second.UID = "other-workload"
	second.Labels = map[string]string{fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, secondRole.Name): "other-target"}
	secondInstance := instance.DeepCopy()
	secondInstance.Name = "other-instance"
	secondInstance.UID = "other-instance-uid"
	secondInstance.OwnerReferences = []metav1.OwnerReference{
		*metav1.NewControllerRef(second, workloadsv1alpha2.GroupVersion.WithKind("RoleInstanceSet")),
	}
	secondInstance.Labels[constants.RoleInstanceOwnerLabelKey] = string(second.UID)
	scheme := rolloutTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(rbg, first, second, instance, secondInstance).
		WithStatusSubresource(rbg).Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme, recorder: record.NewFakeRecorder(10),
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler)}
	expected := map[string]string{"role": "target", "other": "other-target"}
	_, _, err := r.constructAndUpdateRoleStatuses(ctx, rbg, expected, nil)
	require.NoError(t, err)
	assert.True(t, apimeta.IsStatusConditionTrue(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady)))
	assert.True(t, apimeta.IsStatusConditionTrue(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress)))

	// The last role being complete must not hide the first role still updating.
	current := &workloadsv1alpha2.RoleInstanceSet{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(first), current))
	current.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, "role")] = "target"
	require.NoError(t, c.Update(ctx, current))
	currentInstance := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(instance), currentInstance))
	currentInstance.Labels[appsv1.ControllerRevisionHashLabelKey] = current.Status.UpdateRevision
	require.NoError(t, c.Update(ctx, currentInstance))
	_, _, err = r.constructAndUpdateRoleStatuses(ctx, rbg, expected, nil)
	require.NoError(t, err)
	assert.True(t, apimeta.IsStatusConditionFalse(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress)))
}

func TestUpdateRBGStatusUpdatedReplicasOnly(t *testing.T) {
	ctx := context.Background()
	rbg, _ := rolloutTestFixture(t)
	patches := 0
	c := fake.NewClientBuilder().WithScheme(rolloutTestScheme(t)).WithObjects(rbg).WithStatusSubresource(rbg).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				patches++
				return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &RoleBasedGroupReconciler{client: c, apiReader: c}
	statuses := []workloadsv1alpha2.RoleStatus{{Name: "role", Replicas: 1, ReadyReplicas: 1}}
	require.NoError(t, r.updateRBGStatus(ctx, rbg, statuses, false, nil, nil))
	statuses[0].UpdatedReplicas = 1
	require.NoError(t, r.updateRBGStatus(ctx, rbg, statuses, false, nil, nil))
	assert.Equal(t, 2, patches)
	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rbg), got))
	assert.Equal(t, int32(1), got.Status.RoleStatuses[0].UpdatedReplicas)
	require.NoError(t, r.updateRBGStatus(ctx, rbg, statuses, false, nil, nil))
	assert.Equal(t, 2, patches, "unchanged status should not be patched")
	// Same condition status, new generation must still publish a fresh barrier.
	rbg.Generation++
	require.NoError(t, r.updateRBGStatus(ctx, rbg, statuses, false, nil, nil))
	assert.Equal(t, 3, patches)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rbg), got))
	condition := apimeta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))
	require.NotNil(t, condition)
	assert.Equal(t, rbg.Generation, condition.ObservedGeneration)
}

func TestRBGPredicateMetadataOnlyUpdates(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*workloadsv1alpha2.RoleBasedGroup)
		want   bool
	}{
		{"annotation", func(rbg *workloadsv1alpha2.RoleBasedGroup) { rbg.Annotations = map[string]string{"strategy": "new"} }, true},
		{"label", func(rbg *workloadsv1alpha2.RoleBasedGroup) { rbg.Labels = map[string]string{"strategy": "new"} }, true},
		{"remove annotation", func(rbg *workloadsv1alpha2.RoleBasedGroup) { rbg.Annotations = nil }, true},
		{"remove label", func(rbg *workloadsv1alpha2.RoleBasedGroup) { rbg.Labels = nil }, true},
		{"spec", func(rbg *workloadsv1alpha2.RoleBasedGroup) { rbg.Spec.Roles = nil }, true},
		{"status only", func(rbg *workloadsv1alpha2.RoleBasedGroup) { rbg.Status.ObservedGeneration++ }, false},
		{"resource version only", func(rbg *workloadsv1alpha2.RoleBasedGroup) { rbg.ResourceVersion = "2" }, false},
		{"unchanged", func(*workloadsv1alpha2.RoleBasedGroup) {}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			old, _ := rolloutTestFixture(t)
			old.Annotations = map[string]string{"strategy": "old"}
			old.Labels = map[string]string{"strategy": "old"}
			updated := old.DeepCopy()
			test.mutate(updated)
			assert.Equal(t, test.want, RBGPredicate().Update(event.UpdateEvent{ObjectOld: old, ObjectNew: updated}))
			assert.Equal(t, old.Generation, updated.Generation)
		})
	}
}

// TestRoleWorkloadRolloutCompleteWithChildRequiresOwnership covers the barrier an orphan must not
// clear. The coordination read accepts a claimable orphan so its counts can serve as progress, but a
// ready orphan is not a completed rollout for this RBG: adoption happens later in the reconcile, and
// if it fails the group would report a rollout it never performed.
func TestRoleWorkloadRolloutCompleteWithChildRequiresOwnership(t *testing.T) {
	rbg, objects := rolloutTestFixture(t)
	role := &rbg.Spec.Roles[0]
	child := objects[0].(*workloadsv1alpha2.RoleInstanceSet)
	scheme := rolloutTestScheme(t)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	r := &RoleBasedGroupReconciler{client: cli, apiReader: cli, scheme: scheme}

	complete, err := r.roleWorkloadRolloutCompleteWithChild(context.Background(), rbg, role, child, "target")
	require.NoError(t, err)
	require.True(t, complete, "a ready child this RBG owns completes the role")

	// The same child, ready and on the expected hash, but not yet adopted by this RBG.
	orphan := child.DeepCopy()
	orphan.OwnerReferences = nil
	orphan.Labels[constants.GroupNameLabelKey] = rbg.Name
	complete, err = r.roleWorkloadRolloutCompleteWithChild(context.Background(), rbg, role, orphan, "target")
	require.NoError(t, err)
	assert.False(t, complete, "a ready orphan must not clear the rollout barrier before it is adopted")
}
