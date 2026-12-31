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

package reconciler

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// TestClassifyRolloutProgress renders a child with the real writer, changes what the test
// case is about, and classifies it. The classifier must also write nothing.
func TestClassifyRolloutProgress(t *testing.T) {
	const appliedRevision, nextRevision = "applied", "next"

	changeImage := func(role *workloadsv1alpha2.RoleSpec) {
		role.StandalonePattern.Template.Spec.Containers[0].Image = "new:v2"
	}
	changeStrategy := func(role *workloadsv1alpha2.RoleSpec) {
		role.RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
			Type:          workloadsv1alpha2.RollingUpdateStrategyType,
			RollingUpdate: &workloadsv1alpha2.RollingUpdate{MaxUnavailable: ptr.To(intstr.FromInt32(3))},
		}
	}

	for _, tt := range []struct {
		name string
		// The child as stored: the partition, the counts it reports and whether its
		// controller has observed its generation.
		partition  intstr.IntOrString
		updated    int32
		unobserved bool
		stateless  bool
		// missing drops the child; foreign and orphan change who controls it.
		missing, foreign, orphan bool
		// change edits the role after the child was written, which moves the role revision.
		change func(*workloadsv1alpha2.RoleSpec)
		// failCompare makes the render that compares the templates fail.
		failCompare bool

		want         RolloutProgress
		wantHold     bool
		wantDeferErr string
	}{
		{
			name:    "no child is pending with nothing ready",
			missing: true,
			want:    RolloutProgress{State: RolloutProgressPending, Partition: 10},
		},
		{
			// It matches the revision and reports ten updated, and none of it counts.
			name:    "a child of another group is pending",
			updated: 10, foreign: true,
			want: RolloutProgress{State: RolloutProgressPending, Partition: 10},
		},
		{
			name:      "an orphan with the group label keeps its progress for adoption",
			partition: intstr.FromInt32(5), updated: 5, orphan: true,
			want: RolloutProgress{State: RolloutProgressObserved, Updated: 5, Ready: 9, Partition: 5},
		},
		{
			name:    "a settled child is observed",
			updated: 10,
			want:    RolloutProgress{State: RolloutProgressObserved, Updated: 10, Ready: 9},
		},
		{
			// The child still reports ten updated, of the previous template.
			name:    "a new template starts from zero and keeps the capacity",
			updated: 10, change: changeImage,
			want: RolloutProgress{State: RolloutProgressPending, Partition: 10, Ready: 7},
		},
		{
			name:      "a strategy edit moves the revision and keeps the progress",
			partition: intstr.FromInt32(5), updated: 5, change: changeStrategy,
			want: RolloutProgress{State: RolloutProgressObserved, Updated: 5, Ready: 9, Partition: 5},
		},
		{
			name:      "an applied template that is not observed is waiting at its partition",
			partition: intstr.FromInt32(9), updated: 10, unobserved: true,
			want: RolloutProgress{State: RolloutProgressWaiting, Partition: 9},
		},
		{
			name:      "a percentage partition is resolved against the stored replicas",
			partition: intstr.FromString("50%"), updated: 5,
			want: RolloutProgress{State: RolloutProgressObserved, Updated: 5, Ready: 9, Partition: 5},
		},
		{
			// Not pending: a failed comparison says nothing about the template.
			name:      "a failed comparison is unknown and deferred",
			partition: intstr.FromInt32(5), updated: 5, change: changeStrategy, failCompare: true,
			wantDeferErr: "compare the applied template of role prefill: get engine runtime profile: injected profile read failure",
		},
		{
			name:      "an observed invalid partition is replaced from the count",
			partition: intstr.FromString("2"), updated: 7,
			want: RolloutProgress{State: RolloutProgressObserved, Updated: 7, Ready: 9, Partition: 3},
		},
		{
			name:      "an unobserved invalid partition on a stateless child is held and deferred",
			partition: intstr.FromString("2"), updated: 7, unobserved: true, stateless: true,
			wantHold:     true,
			wantDeferErr: "role prefill: stored partition 2 is not parsable and the RoleInstanceSet is not observed yet",
		},
		{
			name:      "an unobserved invalid partition on a stateful child allows no updates",
			partition: intstr.FromString("2"), updated: 7, unobserved: true,
			want: RolloutProgress{State: RolloutProgressWaiting, Partition: 10},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

			role := wrappersv2.BuildStandaloneRole("prefill").WithReplicas(10).Obj()
			role.EngineRuntimes = []workloadsv1alpha2.EngineRuntime{{ProfileName: "profile"}}
			rbg := wrappersv2.BuildBasicRoleBasedGroup("group", "default").
				WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
			rbg.UID = "group-uid"
			profile := &workloadsv1alpha2.ClusterEngineRuntimeProfile{ObjectMeta: metav1.ObjectMeta{Name: "profile"}}

			writes, failProfile := 0, false
			store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg, profile).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*workloadsv1alpha2.ClusterEngineRuntimeProfile); ok && failProfile {
							return errors.New("injected profile read failure")
						}
						return c.Get(ctx, key, obj, opts...)
					},
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						writes++
						return c.Create(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						writes++
						return c.Update(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						writes++
						return c.Patch(ctx, obj, patch, opts...)
					},
					Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
						writes++
						return c.Apply(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						writes++
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
			r := NewRoleInstanceSetReconciler(scheme, store)
			r.SetRecorder(record.NewFakeRecorder(100))

			applied := &rbg.Spec.Roles[0]
			require.NoError(t, r.Reconciler(ctx, rbg, applied.DeepCopy(),
				&workloadsv1alpha2.RollingUpdate{Partition: ptr.To(intstr.FromInt32(0))}, appliedRevision))
			set := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, store.Get(ctx, client.ObjectKey{Namespace: "default", Name: rbg.GetWorkloadName(applied)}, set))

			set.Generation = 2
			set.Spec.UpdateStrategy.Partition = &tt.partition
			set.Status = workloadsv1alpha2.RoleInstanceSetStatus{
				ObservedGeneration: 2, Replicas: 10, ReadyReplicas: 9, UpdatedReplicas: tt.updated,
			}
			if tt.unobserved {
				set.Status.ObservedGeneration = 1
			}
			if tt.stateless {
				set.Annotations = map[string]string{constants.RoleInstancePatternKey: string(constants.StatelessPattern)}
			}
			require.True(t, metav1.IsControlledBy(set, rbg))
			if tt.foreign {
				set.OwnerReferences[0].UID = "another-group-uid"
			}
			if tt.orphan {
				set.OwnerReferences = nil
			}

			desired, revision := rbg.DeepCopy(), appliedRevision
			if tt.change != nil {
				tt.change(&desired.Spec.Roles[0])
				revision = nextRevision
			}
			in := RolloutProgressInput{Set: set, ExpectedRevision: revision, DesiredReplicas: 10, CapacityReady: 7}
			if tt.missing {
				in.Set = nil
			}

			writes, failProfile = 0, tt.failCompare
			got := r.ClassifyRolloutProgress(ctx, desired, &desired.Spec.Roles[0], in)

			// The table states the values alone; the basis is asserted on its own below.
			values := got.Progress
			values.Basis = RolloutPlanBasis{}
			assert.Equal(t, tt.want, values)
			// The values describe the child that was read, and the plan built from them
			// carries it.
			if in.Set == nil {
				assert.Equal(t, RolloutPlanBasis{}, got.Progress.Basis)
			} else {
				assert.Equal(t, RolloutPlanBasis{UID: in.Set.UID, Generation: in.Set.Generation},
					got.Progress.Basis)
			}
			assert.Equal(t, tt.wantHold, got.HoldUpdates)
			if tt.wantDeferErr == "" {
				assert.NoError(t, got.DeferErr)
			} else {
				assert.EqualError(t, got.DeferErr, tt.wantDeferErr)
				assert.Equal(t, RolloutProgressUnknown, got.Progress.State,
					"a deferred role must not look like one with zero progress")
			}
			assert.Zero(t, writes, "classifying a child must not write")
		})
	}
}

// TestCheckRolloutPlanBasis covers the comparison a plan must pass before it is written. The
// plan describes the child the caller observed, so only that child, unchanged in its spec,
// may receive it.
func TestCheckRolloutPlanBasis(t *testing.T) {
	notFound := apierrors.NewNotFound(workloadsv1alpha2.GroupVersion.WithResource("roleinstancesets").GroupResource(), "decode")
	current := func(uid types.UID, generation int64) *workloadsv1alpha2.RoleInstanceSet {
		return &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Name: "decode", UID: uid, Generation: generation}}
	}

	for _, tt := range []struct {
		name        string
		basis       RolloutPlanBasis
		child       *workloadsv1alpha2.RoleInstanceSet
		readErr     error
		wantStale   bool
		wantReadErr bool
	}{
		{
			name:  "the child the plan was derived from is written",
			basis: RolloutPlanBasis{UID: "child-1", Generation: 3},
			child: current("child-1", 3),
		},
		{
			name: "a status-only update leaves the plan valid",
			// The resourceVersion moves on every status write, the generation does not.
			basis: RolloutPlanBasis{UID: "child-1", Generation: 3},
			child: current("child-1", 3),
		},
		{
			name:      "a child whose spec changed since the plan refuses it",
			basis:     RolloutPlanBasis{UID: "child-1", Generation: 3},
			child:     current("child-1", 4),
			wantStale: true,
		},
		{
			name:      "a replaced child refuses the plan",
			basis:     RolloutPlanBasis{UID: "child-1", Generation: 3},
			child:     current("child-2", 3),
			wantStale: true,
		},
		{
			name:      "a child that appeared after the plan refuses it",
			basis:     RolloutPlanBasis{},
			child:     current("child-1", 1),
			wantStale: true,
		},
		{
			name:      "a child the plan was derived from and that is now gone refuses it",
			basis:     RolloutPlanBasis{UID: "child-1", Generation: 3},
			readErr:   notFound,
			wantStale: true,
		},
		{
			name:    "a role that had no child and still has none is written",
			basis:   RolloutPlanBasis{},
			readErr: notFound,
		},
		{
			name:        "a failed read is returned as it is",
			basis:       RolloutPlanBasis{UID: "child-1", Generation: 3},
			readErr:     apierrors.NewInternalError(errors.New("apiserver is down")),
			wantReadErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := checkRolloutPlanBasis(tt.basis, tt.child, tt.readErr)
			if tt.wantStale {
				require.Error(t, err)
				assert.True(t, IsStaleRolloutPlan(err), "want a stale plan, got %v", err)
				return
			}
			if tt.wantReadErr {
				require.Error(t, err)
				assert.False(t, IsStaleRolloutPlan(err))
				return
			}
			require.NoError(t, err)
		})
	}
}
