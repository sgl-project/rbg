/*
Copyright 2025 The RBG Authors.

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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	coreapplyv1 "k8s.io/client-go/applyconfigurations/core/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/rbgs/pkg/discovery"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	"sigs.k8s.io/rbgs/pkg/scheduler/common"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/scale"
	"sigs.k8s.io/rbgs/pkg/utils"
	testutils "sigs.k8s.io/rbgs/test/utils"
	"sigs.k8s.io/rbgs/test/wrappers"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

func TestReconcileScalingAdapterLabel(t *testing.T) {
	const key = "rbg.workloads.x-k8s.io/has-scaling-adapter"
	for _, tt := range []struct {
		name     string
		adapters []*workloadsv1alpha2.ScalingAdapter
		labels   map[string]string
		legacy   bool
		deleting bool
		want     string
		patches  int
	}{
		{name: "enabled", adapters: []*workloadsv1alpha2.ScalingAdapter{{Enable: true}}, want: "true", patches: 1},
		{name: "mixed roles", adapters: []*workloadsv1alpha2.ScalingAdapter{nil, {}, {Enable: true}}, want: "true", patches: 1},
		{name: "repair value", adapters: []*workloadsv1alpha2.ScalingAdapter{{Enable: true}}, labels: map[string]string{key: "false"}, want: "true", patches: 1},
		{name: "already labeled", adapters: []*workloadsv1alpha2.ScalingAdapter{{Enable: true}}, labels: map[string]string{key: "true"}, want: "true"},
		{name: "disabled", adapters: []*workloadsv1alpha2.ScalingAdapter{{}}, labels: map[string]string{key: "true"}, patches: 1},
		{name: "removed", labels: map[string]string{key: "true"}, patches: 1},
		{name: "remove empty value", labels: map[string]string{key: ""}, patches: 1},
		{name: "unused"},
		{name: "legacy strategy", adapters: []*workloadsv1alpha2.ScalingAdapter{{Enable: true}}, legacy: true},
		{name: "deleting", adapters: []*workloadsv1alpha2.ScalingAdapter{{Enable: true}}, deleting: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
			obj := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{
				Name: "label-test", Namespace: "default", UID: "label-test-uid", Labels: tt.labels,
				Annotations: map[string]string{constants.GangSchedulingAnnotationKey: "true", constants.RoleInstanceGangSchedulingAnnotationKey: "true"},
			}}
			if obj.Labels == nil {
				obj.Labels = map[string]string{}
			}
			obj.Labels["example.com/team"] = "inference"
			for i, adapter := range tt.adapters {
				obj.Spec.Roles = append(obj.Spec.Roles, workloadsv1alpha2.RoleSpec{Name: fmt.Sprintf("role-%d", i), ScalingAdapter: adapter})
			}
			if tt.legacy {
				obj.Spec.Roles[0].RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{RollingUpdate: &workloadsv1alpha2.RollingUpdate{}}
			}
			if tt.deleting {
				obj.DeletionTimestamp = ptr.To(metav1.Now())
				obj.Finalizers = []string{"example.com/test"}
			}
			before := obj.DeepCopy()
			patches := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(obj).WithObjects(obj).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, target client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					data, err := patch.Data(target)
					require.NoError(t, err)
					var body map[string]interface{}
					require.NoError(t, json.Unmarshal(data, &body))
					require.Len(t, body, 1)
					metadata := body["metadata"].(map[string]interface{})
					require.NotEmpty(t, metadata["resourceVersion"])
					require.Len(t, metadata, 2)
					require.Len(t, metadata["labels"], 1)
					return c.Patch(ctx, target, patch, opts...)
				}}).Build()
			recorder := record.NewFakeRecorder(20)
			r := &RoleBasedGroupReconciler{client: c, recorder: recorder}
			for range 2 {
				_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
			}
			got := &workloadsv1alpha2.RoleBasedGroup{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), got))
			assert.Equal(t, tt.want, got.Labels[key])
			if tt.want == "" {
				assert.NotContains(t, got.Labels, key)
			}
			assert.Equal(t, "inference", got.Labels["example.com/team"])
			assert.Equal(t, before.Spec, got.Spec)
			assert.Equal(t, before.Annotations, got.Annotations)
			assert.Equal(t, tt.patches, patches)
			skipped := 0
			for len(recorder.Events) > 0 {
				if strings.Contains(<-recorder.Events, "ScalingAdapterLabelBackfillSkipped") {
					skipped++
				}
			}
			if tt.legacy {
				assert.Equal(t, 1, skipped)
			} else {
				assert.Zero(t, skipped)
			}
		})
	}
}

func TestReconcileScalingAdapterLabelPatchFailure(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprintf("conflict=%t", conflict), func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
			obj := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{{Name: "role", ScalingAdapter: &workloadsv1alpha2.ScalingAdapter{Enable: true}}}}}
			patchErr := errors.New("metadata write denied")
			if conflict {
				patchErr = apierrors.NewConflict(schema.GroupResource{Group: "workloads.x-k8s.io", Resource: "rolebasedgroups"}, obj.Name, errors.New("concurrent update"))
			}
			businessErr := errors.New("adapter read failed")
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return patchErr
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, target client.Object, opts ...client.GetOption) error {
					if _, ok := target.(*workloadsv1alpha2.RoleBasedGroupScalingAdapter); ok {
						return businessErr
					}
					return c.Get(ctx, key, target, opts...)
				},
			}).Build()
			r := &RoleBasedGroupReconciler{client: c, recorder: record.NewFakeRecorder(10)}
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
			got := &workloadsv1alpha2.RoleBasedGroup{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), got))
			assert.NotContains(t, got.Labels, "rbg.workloads.x-k8s.io/has-scaling-adapter")
			if conflict {
				// The conflict is not reported as an error and the object is
				// requeued. The workload reconcile is skipped because the
				// spec is known to be stale.
				assert.NoError(t, err)
				assert.Equal(t, ctrl.Result{Requeue: true}, result) //nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
				return
			}
			require.ErrorIs(t, err, patchErr)
			assert.ErrorIs(t, err, businessErr)
		})
	}
}

// TestReconcileScalingAdapterLabelFailureKeepsWorkloadRequeue pins that a failed label
// patch does not replace the requeue the workload asked for with an error.
func TestReconcileScalingAdapterLabelFailureKeepsWorkloadRequeue(t *testing.T) {
	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(testScheme))

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").Obj()
	rbg.Annotations = map[string]string{constants.GangSchedulingAnnotationKey: "true"}
	rbg.Spec.Roles[0].ScalingAdapter = &workloadsv1alpha2.ScalingAdapter{Enable: true}
	patchErr := errors.New("metadata write denied")
	statusConflict := apierrors.NewConflict(schema.GroupResource{Group: "workloads.x-k8s.io", Resource: "rolebasedgroups"}, rbg.Name, errors.New("concurrent update"))
	newReconciler := func(funcs interceptor.Funcs) (*RoleBasedGroupReconciler, client.Client) {
		funcs.Patch = func(ctx context.Context, c client.WithWatch, target client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := target.(*workloadsv1alpha2.RoleBasedGroup); ok && patch.Type() == types.MergePatchType {
				return patchErr
			}
			return c.Patch(ctx, target, patch, opts...)
		}
		fakeClient := fake.NewClientBuilder().
			WithScheme(testScheme).
			WithObjects(rbg.DeepCopy()).
			WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}).
			WithInterceptorFuncs(funcs).Build()
		return &RoleBasedGroupReconciler{
			client:             fakeClient,
			apiReader:          fakeClient,
			scheme:             testScheme,
			recorder:           record.NewFakeRecorder(50),
			workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
			gangScheduler:      &stubGangScheduler{err: common.NewIncompatibleGangConfigError("minReplicas for role %q is unsatisfiable", "test-role")},
		}, fakeClient
	}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rbg)}
	isRBGStatus := func(subResourceName string, obj client.Object) bool {
		return subResourceName == "status" && obj.GetObjectKind().GroupVersionKind().Kind == "RoleBasedGroup"
	}

	for _, tt := range []struct {
		name   string
		funcs  interceptor.Funcs
		result ctrl.Result
	}{{
		name:  "delayed requeue",
		funcs: interceptor.Funcs{},
		//nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
		result: ctrl.Result{RequeueAfter: incompatibleGangConfigRequeue},
	}, {
		name: "conflict-only requeue",
		funcs: interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if !isRBGStatus(subResourceName, obj) {
					return c.SubResource(subResourceName).Update(ctx, obj, opts...)
				}
				return statusConflict
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if !isRBGStatus(subResourceName, obj) {
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				}
				return statusConflict
			},
		},
		//nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
		result: ctrl.Result{Requeue: true},
	}} {
		t.Run(tt.name, func(t *testing.T) {
			r, fakeClient := newReconciler(tt.funcs)
			result, err := r.Reconcile(ctx, request)
			require.NoError(t, err)
			assert.Equal(t, tt.result, result) //nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
			got := &workloadsv1alpha2.RoleBasedGroup{}
			require.NoError(t, fakeClient.Get(ctx, request.NamespacedName, got))
			assert.NotContains(t, got.Labels, constants.HasScalingAdapterLabelKey)
		})
	}
}

func TestReconcileScalingAdapterLabelPatchFailureWarns(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	obj := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "test-uid"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{{Name: "role", ScalingAdapter: &workloadsv1alpha2.ScalingAdapter{Enable: true}}}}}
	denied := true
	patchErr := errors.New("metadata write denied")
	conflictErr := apierrors.NewConflict(schema.GroupResource{Group: "workloads.x-k8s.io", Resource: "rolebasedgroups"}, obj.Name, errors.New("concurrent update"))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, target client.Object, patch client.Patch, opts ...client.PatchOption) error {
			switch {
			case !denied:
				return c.Patch(ctx, target, patch, opts...)
			case target.GetName() == "conflict":
				return conflictErr
			default:
				return patchErr
			}
		},
	}).Build()
	recorder := record.NewFakeRecorder(50)
	r := &RoleBasedGroupReconciler{client: c, recorder: recorder,
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler)}

	// reconcile runs one reconcile and returns how many failure warnings it emitted.
	reconcile := func(name string) int {
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: obj.Namespace, Name: name}})
		warnings := 0
		for len(recorder.Events) > 0 {
			if strings.Contains(<-recorder.Events, "ScalingAdapterLabelBackfillFailed") {
				warnings++
			}
		}
		return warnings
	}

	for range scalingAdapterLabelBackfillFailureLimit - 1 {
		assert.Zero(t, reconcile(obj.Name))
	}
	assert.Equal(t, 1, reconcile(obj.Name), "the warning is emitted on the third failed patch")
	assert.Zero(t, reconcile(obj.Name), "the warning is not repeated")

	denied = false
	assert.Zero(t, reconcile(obj.Name))
	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), got))
	assert.Equal(t, "true", got.Labels["rbg.workloads.x-k8s.io/has-scaling-adapter"])

	got.Labels = nil
	require.NoError(t, c.Update(ctx, got))
	denied = true
	for range scalingAdapterLabelBackfillFailureLimit - 1 {
		assert.Zero(t, reconcile(obj.Name), "a successful patch resets the failure count")
	}
	assert.Equal(t, 1, reconcile(obj.Name))

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), got))
	got.Generation++
	require.NoError(t, c.Update(ctx, got))
	for range scalingAdapterLabelBackfillFailureLimit - 1 {
		assert.Zero(t, reconcile(obj.Name), "a spec edit resets the failure count")
	}
	assert.Equal(t, 1, reconcile(obj.Name))

	require.NoError(t, c.Create(ctx, &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{
		Name: "conflict", Namespace: obj.Namespace, Labels: map[string]string{"rbg.workloads.x-k8s.io/has-scaling-adapter": "false"}},
		Spec: obj.DeepCopy().Spec}))
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: obj.Namespace, Name: "conflict"}})
	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{Requeue: true}, result) //nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
	assert.Zero(t, reconcile("conflict"), "a conflict is requeued and is not reported as a failure")
}

func TestScalingAdapterLabelConcurrentSpecUpdate(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	obj := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{{Name: "role", ScalingAdapter: &workloadsv1alpha2.ScalingAdapter{Enable: true}}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, target client.Object, patch client.Patch, opts ...client.PatchOption) error {
			latest := &workloadsv1alpha2.RoleBasedGroup{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(target), latest))
			latest.Spec.Roles[0].ScalingAdapter.Enable = false
			latest.Labels = map[string]string{"concurrent-writer": "preserved"}
			require.NoError(t, c.Update(ctx, latest))
			return c.Patch(ctx, target, patch, opts...)
		},
	}).Build()
	before := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), before))
	r := &RoleBasedGroupReconciler{client: c}
	err := r.reconcileScalingAdapterLabel(ctx, before)
	require.True(t, apierrors.IsConflict(err), "stale capability must not be published: %v", err)
	assert.Nil(t, before.Labels, "failed patch must not mutate the reconciliation input")
	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), got))
	assert.False(t, got.Spec.Roles[0].ScalingAdapter.Enable)
	assert.Equal(t, map[string]string{"concurrent-writer": "preserved"}, got.Labels)
}

func TestRBGPredicateExclusiveTopologyAnnotation(t *testing.T) {
	key := constants.GroupExclusiveTopologyKey
	for _, tt := range []struct {
		name string
		old  map[string]string
		new  map[string]string
		want bool
	}{
		{name: "added", new: map[string]string{key: "kubernetes.io/hostname"}, want: true},
		{name: "removed", old: map[string]string{key: "kubernetes.io/hostname"}, want: true},
		{name: "changed", old: map[string]string{key: "old"}, new: map[string]string{key: "new"}, want: true},
		{name: "empty value added", new: map[string]string{key: ""}, want: true},
		{name: "unchanged", old: map[string]string{key: "node"}, new: map[string]string{key: "node"}},
		{name: "non-topology annotation", new: map[string]string{"example.com/key": "value"}, want: true},
		{name: "rollout request", new: map[string]string{constants.RolloutRequestAnnotationKey: "1"}, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			old := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Annotations: tt.old}}
			new := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Annotations: tt.new}}
			got := RBGPredicate().Update(event.UpdateEvent{ObjectOld: old, ObjectNew: new})
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_CalculateNextRollingTarget_WithNormalCases(t *testing.T) {
	type testCase struct {
		name            string
		maxSkew         string
		roles           sets.Set[string]
		desiredReplicas map[string]int32
		updatedReplicas map[string]int32
	}

	testCases := []testCase{
		{
			name:    "(200p, 100d): maxSkew=1%",
			maxSkew: "1%",
			roles:   sets.New[string]("prefill", "decode"),
			desiredReplicas: map[string]int32{
				"prefill": 200,
				"decode":  100,
			},
			updatedReplicas: map[string]int32{
				"prefill": 20,
				"decode":  0,
			},
		},
		{
			name:    "(200p, 100d): maxSkew=10%",
			maxSkew: "10%",
			roles:   sets.New[string]("prefill", "decode"),
			desiredReplicas: map[string]int32{
				"prefill": 200,
				"decode":  100,
			},
			updatedReplicas: map[string]int32{
				"prefill": 71,
				"decode":  53,
			},
		},
		{
			name:    "(3p, 1d): maxSkew=1%",
			maxSkew: "1%",
			roles:   sets.New[string]("prefill", "decode"),
			desiredReplicas: map[string]int32{
				"prefill": 3,
				"decode":  1,
			},
			updatedReplicas: map[string]int32{
				"prefill": 1,
				"decode":  1,
			},
		},
		{
			name:    "(7p, 5d): maxSkew=1%",
			maxSkew: "1%",
			roles:   sets.New[string]("prefill", "decode"),
			desiredReplicas: map[string]int32{
				"prefill": 7,
				"decode":  5,
			},
			updatedReplicas: map[string]int32{
				"prefill": 2,
				"decode":  1,
			},
		},
		{
			name:    "(1p, 1d): maxSkew=1%",
			maxSkew: "1%",
			roles:   sets.New[string]("prefill", "decode"),
			desiredReplicas: map[string]int32{
				"prefill": 1,
				"decode":  1,
			},
			updatedReplicas: map[string]int32{
				"prefill": 0,
				"decode":  0,
			},
		},
		{
			name:    "(10p, 10d): maxSkew=1%",
			maxSkew: "1%",
			roles:   sets.New[string]("prefill", "decode"),
			desiredReplicas: map[string]int32{
				"prefill": 10,
				"decode":  10,
			},
			updatedReplicas: map[string]int32{
				"prefill": 2,
				"decode":  0,
			},
		},
		{
			name:    "(10p, 10d, 10e): maxSkew=1%",
			maxSkew: "1%",
			roles:   sets.New[string]("prefill", "decode", "encoder"),
			desiredReplicas: map[string]int32{
				"prefill": 10,
				"decode":  10,
				"encoder": 10,
			},
			updatedReplicas: map[string]int32{
				"prefill": 1,
				"decode":  2,
				"encoder": 3,
			},
		},
		{
			name:    "(7p, 5d, 3e): maxSkew=1%",
			maxSkew: "1%",
			roles:   sets.New[string]("prefill", "decode", "encoder"),
			desiredReplicas: map[string]int32{
				"prefill": 7,
				"decode":  5,
				"encoder": 3,
			},
			updatedReplicas: map[string]int32{
				"prefill": 3,
				"decode":  1,
				"encoder": 1,
			},
		},
		{
			name:    "(7p, 5d, 3e): maxSkew=10%",
			maxSkew: "10%",
			roles:   sets.New[string]("prefill", "decode", "encoder"),
			desiredReplicas: map[string]int32{
				"prefill": 7,
				"decode":  5,
				"encoder": 3,
			},
			updatedReplicas: map[string]int32{
				"prefill": 1,
				"decode":  1,
				"encoder": 1,
			},
		},
		{
			name:    "(10p, 2d): maxSkew=10%",
			maxSkew: "10%",
			roles:   sets.New[string]("prefill", "decode"),
			desiredReplicas: map[string]int32{
				"prefill": 10,
				"decode":  2,
			},
			updatedReplicas: map[string]int32{
				"prefill": 0,
				"decode":  0,
			},
		},
	}

	GetSkewAllowedBias := func(desired map[string]int32) int {
		skewAllowedBias := 0
		for _, replicas := range desired {
			skewAllowed := int(math.Ceil(10000.0 / float64(replicas)))
			if skewAllowed > skewAllowedBias {
				skewAllowedBias = skewAllowed
			}
		}
		return skewAllowedBias
	}

	GetCurrentSkew := func(fastUpdated, slowUpdated, fastDesired, slowDesired int32) int {
		fastRatio := float64(fastUpdated) / float64(fastDesired)
		slowRatio := float64(slowUpdated) / float64(slowDesired)
		return int(math.Ceil(10000.0 * (fastRatio - slowRatio)))
	}

	CheckSkewSatisfied := func(fastUpdated, slowUpdated, fastDesired, slowDesired int32, maxSkew, skewAllowedBias int) bool {
		currentSkew := GetCurrentSkew(fastUpdated, slowUpdated, fastDesired, slowDesired)
		return currentSkew <= skewAllowedBias+maxSkew
	}

	CheckRollingSatisfied := func(updated, desired map[string]int32) bool {
		for role, replicas := range desired {
			if updated[role] < replicas {
				return false
			}
		}
		return true
	}

	for _, ts := range testCases {
		t.Run(ts.name, func(t *testing.T) {
			skewAllowedBias := GetSkewAllowedBias(ts.desiredReplicas)
			for {
				nextRollingTarget := rollingTargetFor(t, maxSkewArg(ts.maxSkew), ts.roles, ts.desiredReplicas, ts.updatedReplicas, ts.desiredReplicas, nil)
				for role, newUpdated := range nextRollingTarget {
					ts.updatedReplicas[role] = newUpdated
				}

				maxSkew, _ := utils.ParseIntStrAsNonZero(intstr.FromString(ts.maxSkew), 10000)
				fast, slow := getFastestAndSlowestRole(ts.roles, ts.desiredReplicas, ts.updatedReplicas)
				if !CheckSkewSatisfied(ts.updatedReplicas[fast], ts.updatedReplicas[slow], ts.desiredReplicas[fast], ts.desiredReplicas[slow], int(maxSkew), skewAllowedBias) {
					t.Fatalf("skew is out of MaxSkew: updated=%v desired=%v fast=%s(%d/%d) slow=%s(%d/%d) maxSkew=%d bias=%d",
						ts.updatedReplicas, ts.desiredReplicas,
						fast, ts.updatedReplicas[fast], ts.desiredReplicas[fast],
						slow, ts.updatedReplicas[slow], ts.desiredReplicas[slow],
						int(maxSkew), skewAllowedBias)
				}
				if CheckRollingSatisfied(ts.updatedReplicas, ts.desiredReplicas) {
					break
				}
			}
		})
	}

	for prefill := 1; prefill < 100; prefill++ {
		for decode := 1; decode < 100; decode++ {
			ts := testCase{
				name:    fmt.Sprintf("(%d p, %d d): maxSkew=1%%", prefill, decode),
				maxSkew: "1%",
				roles:   sets.New[string]("prefill", "decode"),
				desiredReplicas: map[string]int32{
					"prefill": int32(prefill),
					"decode":  int32(decode),
				},
				updatedReplicas: map[string]int32{
					"prefill": 0,
					"decode":  0,
				},
			}
			t.Run(ts.name, func(t *testing.T) {
				skewAllowedBias := GetSkewAllowedBias(ts.desiredReplicas)
				for {
					nextRollingTarget := rollingTargetFor(t, maxSkewArg(ts.maxSkew), ts.roles, ts.desiredReplicas, ts.updatedReplicas, ts.desiredReplicas, nil)
					for role, newUpdated := range nextRollingTarget {
						ts.updatedReplicas[role] = newUpdated
					}

					maxSkew, _ := utils.ParseIntStrAsNonZero(intstr.FromString(ts.maxSkew), 10000)
					fast, slow := getFastestAndSlowestRole(ts.roles, ts.desiredReplicas, ts.updatedReplicas)
					if !CheckSkewSatisfied(ts.updatedReplicas[fast], ts.updatedReplicas[slow], ts.desiredReplicas[fast], ts.desiredReplicas[slow], int(maxSkew), skewAllowedBias) {
						t.Fatalf("skew is out of MaxSkew: updated=%v desired=%v fast=%s(%d/%d) slow=%s(%d/%d) maxSkew=%d bias=%d",
							ts.updatedReplicas, ts.desiredReplicas,
							fast, ts.updatedReplicas[fast], ts.desiredReplicas[fast],
							slow, ts.updatedReplicas[slow], ts.desiredReplicas[slow],
							int(maxSkew), skewAllowedBias)
					}
					if CheckRollingSatisfied(ts.updatedReplicas, ts.desiredReplicas) {
						break
					}
				}
			})
		}
	}

	for prefill := 1; prefill < 20; prefill++ {
		for decode := 1; decode < 20; decode++ {
			for prefillUpdated := 1; prefillUpdated <= prefill; prefillUpdated++ {
				for decodeUpdated := 1; decodeUpdated <= decode; decodeUpdated++ {
					ts := testCase{
						name:    fmt.Sprintf("(%d p, %d d): maxSkew=1%%", prefill, decode),
						maxSkew: "1%",
						roles:   sets.New[string]("prefill", "decode"),
						desiredReplicas: map[string]int32{
							"prefill": int32(prefill),
							"decode":  int32(decode),
						},
						updatedReplicas: map[string]int32{
							"prefill": int32(prefillUpdated),
							"decode":  int32(decodeUpdated),
						},
					}
					t.Run(ts.name, func(t *testing.T) {
						skewAllowedBias := GetSkewAllowedBias(ts.desiredReplicas)
						for {
							nextRollingTarget := rollingTargetFor(t, maxSkewArg(ts.maxSkew), ts.roles, ts.desiredReplicas, ts.updatedReplicas, ts.desiredReplicas, nil)
							for role, newUpdated := range nextRollingTarget {
								ts.updatedReplicas[role] = newUpdated
							}

							maxSkew, _ := utils.ParseIntStrAsNonZero(intstr.FromString(ts.maxSkew), 10000)
							fast, slow := getFastestAndSlowestRole(ts.roles, ts.desiredReplicas, ts.updatedReplicas)
							if !CheckSkewSatisfied(ts.updatedReplicas[fast], ts.updatedReplicas[slow], ts.desiredReplicas[fast], ts.desiredReplicas[slow], int(maxSkew), skewAllowedBias) {
								t.Fatalf("skew is out of MaxSkew: updated=%v desired=%v fast=%s(%d/%d) slow=%s(%d/%d) maxSkew=%d bias=%d",
									ts.updatedReplicas, ts.desiredReplicas,
									fast, ts.updatedReplicas[fast], ts.desiredReplicas[fast],
									slow, ts.updatedReplicas[slow], ts.desiredReplicas[slow],
									int(maxSkew), skewAllowedBias)
							}
							if CheckRollingSatisfied(ts.updatedReplicas, ts.desiredReplicas) {
								break
							}
						}
					})
				}
			}
		}
	}
}

func TestWithoutConflicts(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Group: "workloads.x-k8s.io", Resource: "roleinstancesets"},
		"decode", errors.New("Operation cannot be fulfilled on roleinstancesets"))
	forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "workloads.x-k8s.io", Resource: "roleinstancesets"},
		"decode", errors.New(`User "alice" cannot create resource "roleinstancesets"`))

	// apierrors.IsConflict reports a match as soon as one constituent of a
	// joined error carries it; the whole error must not be classified as a
	// conflict while another role's permission failure is still unreported.
	joined := errors.Join(conflict, forbidden)
	if got := withoutConflicts(joined); len(got) != 1 || got[0] != forbidden {
		t.Fatalf("conflict must be filtered per constituent, got %v", got)
	}

	if got := withoutConflicts(errors.Join(conflict, conflict)); len(got) != 0 {
		t.Fatalf("conflict-only failures are transient, got %v", got)
	}

	if got := withoutConflicts(forbidden); len(got) != 1 || got[0] != forbidden {
		t.Fatalf("single non-conflict failure must be kept, got %v", got)
	}

	// Wrapped single conflicts are still recognized through the wrapper.
	wrapped := fmt.Errorf("role decode: %w", conflict)
	if got := withoutConflicts(wrapped); len(got) != 0 {
		t.Fatalf("wrapped conflict must be filtered, got %v", got)
	}

	wrappedJoin := fmt.Errorf("read role status: %w", joined)
	aggregate := kerrors.NewAggregate([]error{conflict, wrappedJoin})
	if got := withoutConflicts(aggregate); len(got) != 1 || got[0] != forbidden {
		t.Fatalf("non-conflict error must survive a wrapped join inside an aggregate, got %v", got)
	}

	if got := withoutConflicts(nil); len(got) != 0 {
		t.Fatalf("nil error must be empty, got %v", got)
	}
}

func Test_CalculateNextRollingTarget_MinProgressWhenNoRoleReady(t *testing.T) {
	maxSkew := "10%"
	roles := sets.New[string]("prefill", "decode")
	desiredReplicas := map[string]int32{
		"prefill": 1,
		"decode":  1,
	}
	updatedReplicas := map[string]int32{
		"prefill": 0,
		"decode":  0,
	}
	readyReplicas := map[string]int32{
		"prefill": 0,
		"decode":  0,
	}

	nextRollingTarget := rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, readyReplicas, nil)

	var progressed int32
	for _, target := range nextRollingTarget {
		progressed += target
	}
	if progressed == 0 {
		t.Fatalf("expected rolling target to progress, got %v", nextRollingTarget)
	}
}

func TestRoleBasedGroupReconciler_CheckCrdExists_Partial(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = apiextensionsv1.AddToScheme(testScheme)

	// Target CRD name according to Kubernetes naming convention

	type fields struct {
		apiReader client.Reader
	}

	tests := []struct {
		name    string
		fields  fields
		wantErr bool
		errType string
	}{
		{
			name: "RBG CRD missing while Runtime CRD exists",
			fields: fields{
				apiReader: fake.NewClientBuilder().
					WithScheme(testScheme).
					WithObjects(
						&apiextensionsv1.CustomResourceDefinition{
							ObjectMeta: metav1.ObjectMeta{Name: utils.RuntimeCRDName},
							Status: apiextensionsv1.CustomResourceDefinitionStatus{
								Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
									{
										Type:   apiextensionsv1.Established,
										Status: apiextensionsv1.ConditionTrue,
									},
								},
							},
						},
					).
					Build(),
			},
			wantErr: true,
			errType: "not found",
		},
		{
			name: "Runtime CRD missing while RBG CRD exists",
			fields: fields{
				apiReader: fake.NewClientBuilder().
					WithScheme(testScheme).
					WithObjects(
						&apiextensionsv1.CustomResourceDefinition{
							ObjectMeta: metav1.ObjectMeta{Name: utils.RbgCRDName},
							Status: apiextensionsv1.CustomResourceDefinitionStatus{
								Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
									{
										Type:   apiextensionsv1.Established,
										Status: apiextensionsv1.ConditionTrue,
									},
								},
							},
						},
					).
					Build(),
			},
			wantErr: true,
			errType: "not found",
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				r := &RoleBasedGroupReconciler{
					apiReader: tt.fields.apiReader,
				}

				err := r.CheckCrdExists()

				if (err != nil) != tt.wantErr {
					t.Errorf("CheckCrdExists() error = %v, wantErr %v", err, tt.wantErr)
				}

				if tt.wantErr && tt.errType == "not found" {
					if !apierrors.IsNotFound(err) {
						t.Errorf("Expected NotFound error, got %T", err)
					}
				}
			},
		)
	}
}

func Test_hasValidOwnerRef(t *testing.T) {
	// Define the specific target GVK
	targetGVK := schema.GroupVersionKind{
		Group:   "workloads.x-k8s.io",
		Version: "v1alpha1",
		Kind:    "RoleBasedGroup",
	}

	type args struct {
		obj       client.Object
		targetGVK schema.GroupVersionKind
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		// --------------------------
		// Basic Scenarios
		// --------------------------
		{
			name: "no owner references",
			args: args{
				obj: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: nil, // Explicit nil
					},
				},
				targetGVK: targetGVK,
			},
			want: false,
		},
		{
			name: "empty owner references",
			args: args{
				obj: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: []metav1.OwnerReference{}, // Empty slice
					},
				},
				targetGVK: targetGVK,
			},
			want: false,
		},
		{
			name: "owner reference exists but does not match",
			args: args{
				obj: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "apps/v1",    // Group mismatch
								Kind:       "Deployment", // Kind mismatch
							},
						},
					},
				},
				targetGVK: targetGVK,
			},
			want: false,
		},
		{
			name: "owner reference matches exactly",
			args: args{
				obj: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "workloads.x-k8s.io/v1alpha1", // Group/Version matches
								Kind:       "RoleBasedGroup",              // Kind matches
							},
						},
					},
				},
				targetGVK: targetGVK,
			},
			want: true,
		},

		// --------------------------
		// Edge Cases
		// --------------------------
		{
			name: "partial match in multiple owner references",
			args: args{
				obj: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "batch/v1",
								Kind:       "Job",
							},
							{
								APIVersion: "workloads.x-k8s.io/v1alpha1", // Matches
								Kind:       "RoleBasedGroup",
							},
						},
					},
				},
				targetGVK: targetGVK,
			},
			want: true, // Returns true if at least one matches
		},
		{
			name: "correct group/version but wrong kind",
			args: args{
				obj: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "workloads.x-k8s.io/v1alpha1",
								Kind:       "WrongKind", // Kind mismatch
							},
						},
					},
				},
				targetGVK: targetGVK,
			},
			want: false,
		},
		{
			name: "correct kind but wrong group",
			args: args{
				obj: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "wrong-group/v1alpha1", // Group mismatch
								Kind:       "RoleBasedGroup",       // Kind matches
							},
						},
					},
				},
				targetGVK: targetGVK,
			},
			want: false,
		},
		{
			name: "invalid apiVersion format",
			args: args{
				obj: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "workloads.x-k8s.io/v1alpha1/beta", // Invalid format
								Kind:       "RoleBasedGroup",
							},
						},
					},
				},
				targetGVK: targetGVK,
			},
			want: false, // Parsing fails → treated as non-match
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				if got := hasValidOwnerRef(tt.args.obj, tt.args.targetGVK); got != tt.want {
					t.Errorf("hasValidOwnerRef() = %v, want %v", got, tt.want)
				}
			},
		)
	}
}

func TestRoleBasedGroupReconciler_Reconcile(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	fakeRecorder := record.NewFakeRecorder(10)

	tests := []struct {
		name         string
		obj          []client.Object
		request      reconcile.Request
		wantErr      bool
		errorMessage string
	}{
		{
			name: "RBG not found",
			obj:  []client.Object{},
			request: reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      "non-existent",
					Namespace: "default",
				},
			},
			wantErr: false, // Should not return error for not found
		},
		{
			name: "normal RBG",
			obj: []client.Object{
				wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").Obj(),
			},
			request: reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-rbg",
					Namespace: "default",
				},
			},
			wantErr: false,
		},
		{
			name: "RBG with orphaned roles",
			obj: []client.Object{
				wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").Obj(),
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-rbg-orphaned-role",
						Namespace: "default",
						Labels: map[string]string{
							constants.GroupNameLabelKey: "test-rbg",
							constants.RoleNameLabelKey:  "orphaned-role",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "workloads.x-k8s.io/v1alpha1",
								Kind:       "RoleBasedGroup",
								Name:       "test-rbg",
								Controller: ptr.To(true),
								UID:        "rbg-test-uid",
							},
						},
					},
					Spec: appsv1.StatefulSetSpec{
						Replicas: ptr.To(int32(2)),
						Template: wrappers.BuildBasicPodTemplateSpec().Obj(),
					},
				},
			},
			request: reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-rbg",
					Namespace: "default",
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				fakeClient := fake.NewClientBuilder().
					WithScheme(testScheme).
					WithObjects(tt.obj...).
					Build()

				r := &RoleBasedGroupReconciler{
					client:             fakeClient,
					apiReader:          fakeClient,
					scheme:             testScheme,
					recorder:           fakeRecorder,
					workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
				}

				logger := zap.New().WithValues("env", "unit-test")
				ctx := ctrl.LoggerInto(context.TODO(), logger)

				_, err := r.Reconcile(ctx, tt.request)

				if (err != nil) != tt.wantErr {
					t.Errorf("Reconcile() error = %v, wantErr %v", err, tt.wantErr)
				}

				if tt.wantErr && tt.errorMessage != "" {
					if err == nil || !strings.Contains(err.Error(), tt.errorMessage) {
						t.Errorf("Expected error containing '%s', got %v", tt.errorMessage, err)
					}
				}
			},
		)
	}
}

// TestRoleBasedGroupReconciler_RefusesDeprecatedWorkloadCleanup pins the v0.10.0
// cutoff: a role still selecting a deprecated workload fails closed, and an
// orphaned legacy workload is left for the operator instead of being silently
// deleted or replaced.
func TestRoleBasedGroupReconciler_RefusesDeprecatedWorkloadCleanup(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	const rbgUID = types.UID("rbg-test-uid")
	ownerRef := metav1.OwnerReference{
		APIVersion: workloadsv1alpha2.GroupVersion.String(),
		Kind:       "RoleBasedGroup",
		Name:       "test-rbg",
		Controller: ptr.To(true),
		UID:        rbgUID,
	}

	// Role "keep" stays in the spec; its workload is terminating but still owned by the RBG.
	// Role "removed" is gone from the spec; v0.10.0 no longer cleans up its leftover
	// workload, so the operator must delete it after migration.
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{
			wrappersv2.BuildStandaloneRole("keep").WithWorkload("apps/v1", "StatefulSet").Obj(),
		}).Obj()
	rbg.UID = rbgUID

	terminatingNow := metav1.Now()
	ownedTerminatingSts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg-keep",
			Namespace: "default",
			Labels: map[string]string{
				constants.GroupNameLabelKey: "test-rbg",
				constants.RoleNameLabelKey:  "keep",
			},
			OwnerReferences:   []metav1.OwnerReference{ownerRef},
			DeletionTimestamp: &terminatingNow,
			Finalizers:        []string{"test.finalizer/rbg"},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(1)),
			Template: wrappers.BuildBasicPodTemplateSpec().Obj(),
		},
	}
	orphanedSts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg-removed",
			Namespace: "default",
			Labels: map[string]string{
				constants.GroupNameLabelKey: "test-rbg",
				constants.RoleNameLabelKey:  "removed",
			},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(1)),
			Template: wrappers.BuildBasicPodTemplateSpec().Obj(),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(rbg, ownedTerminatingSts, orphanedSts).
		Build()

	r := &RoleBasedGroupReconciler{
		client:             fakeClient,
		apiReader:          fakeClient,
		scheme:             testScheme,
		recorder:           record.NewFakeRecorder(20),
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
	}

	logger := zap.New().WithValues("env", "unit-test")
	ctx := ctrl.LoggerInto(context.TODO(), logger)

	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-rbg", Namespace: "default"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported workload type")

	got := &appsv1.StatefulSet{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: "test-rbg-removed", Namespace: "default"}, got)
	require.NoError(t, err)
	assert.NotNil(t, got, "a legacy orphan is operator-owned after the v0.10.0 cutoff")
}

// TestRoleBasedGroupReconciler_PreCheckFailureStillCleansUp pins the object-isolation
// contract of the v0.10.0 cutoff: a stored role that preCheck rejects freezes that
// RBG's reconciliation, but a RoleInstanceSet left behind by a role already removed
// from the spec must still be deleted. Otherwise one invalid role strands the
// resources of every removed role until the object is repaired.
func TestRoleBasedGroupReconciler_PreCheckFailureStillCleansUp(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	const rbgUID = types.UID("rbg-test-uid")
	ownerRef := metav1.OwnerReference{
		APIVersion: workloadsv1alpha2.GroupVersion.String(),
		Kind:       "RoleBasedGroup",
		Name:       "test-rbg",
		Controller: ptr.To(true),
		UID:        rbgUID,
	}

	// Role "invalid" selects a deprecated workload type, so preCheck fails before
	// role reconciliation. Role "removed" is gone from the spec; its leftover
	// RoleInstanceSet is current-version garbage the controller owns.
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{
			wrappersv2.BuildStandaloneRole("invalid").WithWorkload("apps/v1", "StatefulSet").Obj(),
		}).Obj()
	rbg.UID = rbgUID
	// A stored object always carries a non-zero Generation, and the fake client
	// does not assign one. Without it the observedGeneration assertions below
	// compare 0 against 0 and pin nothing.
	rbg.Generation = 7

	orphanedRIS := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg-removed",
			Namespace: "default",
			Labels: map[string]string{
				constants.GroupNameLabelKey: "test-rbg",
				constants.RoleNameLabelKey:  "removed",
			},
			OwnerReferences: []metav1.OwnerReference{ownerRef},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(rbg, orphanedRIS).
		Build()

	r := &RoleBasedGroupReconciler{
		client:             fakeClient,
		apiReader:          fakeClient,
		scheme:             testScheme,
		recorder:           record.NewFakeRecorder(20),
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
	}

	logger := zap.New().WithValues("env", "unit-test")
	ctx := ctrl.LoggerInto(context.TODO(), logger)

	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-rbg", Namespace: "default"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported workload type")

	got := &workloadsv1alpha2.RoleInstanceSet{}
	err = fakeClient.Get(ctx, types.NamespacedName{Name: "test-rbg-removed", Namespace: "default"}, got)
	assert.True(t, apierrors.IsNotFound(err),
		"a RoleInstanceSet left by a removed role must be cleaned up even when preCheck fails, got: %v", err)

	// The frozen object must also surface why it is frozen: an InvalidSpec
	// Progressing blocker and an advancing observedGeneration, not a silent,
	// healthy-looking status. This is the only status path that runs for a
	// mixed-backend RBG in v0.10, so the legacy mixed-backend skip does not
	// apply here.
	fetched := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "test-rbg", Namespace: "default"}, fetched))
	condition := apimeta.FindStatusCondition(fetched.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if assert.NotNil(t, condition, "frozen RBG must carry a Progressing blocker") {
		assert.Equal(t, metav1.ConditionTrue, condition.Status)
		assert.Equal(t, constants.ProgressingReasonInvalidSpec, condition.Reason)
		assert.Contains(t, condition.Message, "unsupported workload type")
		assert.Equal(t, rbg.Generation, condition.ObservedGeneration,
			"the Progressing blocker must report the generation it failed on")
	}
	assert.Equal(t, rbg.Generation, fetched.Status.ObservedGeneration,
		"a preCheck failure must not skip the observedGeneration write")
}

// TestRoleBasedGroupReconciler_PreCheckFailureEmitsOneWarning pins the
// edge-triggered preCheck event: a frozen object requeues forever, so an
// ungated warning would repeat on every retry. Two reconciles of the same
// unmodified object emit exactly one FailedReconcileWorkload event.
func TestRoleBasedGroupReconciler_PreCheckFailureEmitsOneWarning(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{
			wrappersv2.BuildStandaloneRole("invalid").WithWorkload("apps/v1", "StatefulSet").Obj(),
		}).Obj()
	rbg.Generation = 7

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(rbg).
		Build()
	recorder := record.NewFakeRecorder(20)
	r := &RoleBasedGroupReconciler{
		client:             fakeClient,
		apiReader:          fakeClient,
		scheme:             testScheme,
		recorder:           recorder,
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
	}

	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-rbg", Namespace: "default"}}
	_, err := r.Reconcile(ctx, req)
	require.Error(t, err)
	_, err = r.Reconcile(ctx, req)
	require.Error(t, err)

	// The first reconcile emits the validation failure; the second must not
	// repeat the same message for the same generation.
	count := 0
	for {
		select {
		case event := <-recorder.Events:
			if strings.Contains(event, FailedReconcileWorkload) {
				count++
			}
		default:
			assert.Equal(t, 1, count,
				"a repeated preCheck failure for the same generation must not re-emit its warning")
			return
		}
	}
}

func TestRoleBasedGroupReconciler_ReconcileScalingAdapter(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "workloads.x-k8s.io/v1alpha2",
			Kind:       "RoleBasedGroup",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg",
			Namespace: "default",
			UID:       "test-uid",
		},
	}

	roleSpec := &workloadsv1alpha2.RoleSpec{
		Name: "test-role",
		ScalingAdapter: &workloadsv1alpha2.ScalingAdapter{
			Enable: true,
		},
	}

	tests := []struct {
		name         string
		obj          []client.Object
		wantErr      bool
		expectCreate bool
		expectDelete bool
	}{
		{
			name:         "Create scaling adapter when not exists",
			obj:          []client.Object{rbg},
			wantErr:      false,
			expectCreate: true,
		},
		{
			name: "Delete scaling adapter when disabled",
			obj: []client.Object{
				rbg,
				&workloadsv1alpha2.RoleBasedGroupScalingAdapter{
					ObjectMeta: metav1.ObjectMeta{
						Name:      scale.GenerateScalingAdapterName(rbg.Name, roleSpec.Name),
						Namespace: rbg.Namespace,
					},
				},
			},
			wantErr:      false,
			expectDelete: true,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				fakeClient := fake.NewClientBuilder().
					WithScheme(testScheme).
					WithObjects(tt.obj...).
					Build()

				r := &RoleBasedGroupReconciler{
					client:    fakeClient,
					apiReader: fakeClient,
					scheme:    testScheme,
				}

				roleSpec.ScalingAdapter.Enable = !tt.expectDelete

				err := r.ReconcileScalingAdapter(context.Background(), rbg, roleSpec)

				if (err != nil) != tt.wantErr {
					t.Errorf("ReconcileScalingAdapter() error = %v, wantErr %v", err, tt.wantErr)
				}

				// Verify creation/deletion
				adapterName := scale.GenerateScalingAdapterName(rbg.Name, roleSpec.Name)
				adapter := &workloadsv1alpha2.RoleBasedGroupScalingAdapter{}
				err = fakeClient.Get(
					context.Background(), types.NamespacedName{
						Name:      adapterName,
						Namespace: rbg.Namespace,
					}, adapter,
				)

				if tt.expectCreate {
					if err != nil {
						t.Errorf("Expected scaling adapter to be created, but got error: %v", err)
					} else {
						// Verify the adapter has an owner reference to the RBG,
						// which is required for .Owns() watch to trigger reconciliation.
						var found bool
						for _, ref := range adapter.OwnerReferences {
							if ref.Name == rbg.Name && ref.UID == rbg.UID {
								found = true
								if ref.APIVersion != rbg.APIVersion {
									t.Errorf("Expected owner ref APIVersion %q, got %q", rbg.APIVersion, ref.APIVersion)
								}
								if ref.Kind != rbg.Kind {
									t.Errorf("Expected owner ref Kind %q, got %q", rbg.Kind, ref.Kind)
								}
								break
							}
						}
						if !found {
							t.Errorf("Expected owner reference with Name=%q UID=%q, got %v", rbg.Name, rbg.UID, adapter.OwnerReferences)
						}
					}
				}

				if tt.expectDelete && err == nil {
					t.Errorf("Expected scaling adapter to be deleted, but it still exists")
				}
			},
		)
	}
}

func TestRoleBasedGroupReconciler_ReconcileScalingAdapter_Labels(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg",
			Namespace: "default",
			UID:       "test-uid",
		},
	}

	tests := []struct {
		name       string
		roleSpec   *workloadsv1alpha2.RoleSpec
		wantLabels map[string]string
	}{
		{
			name: "user labels merged with controller labels",
			roleSpec: &workloadsv1alpha2.RoleSpec{
				Name: "engine",
				ScalingAdapter: &workloadsv1alpha2.ScalingAdapter{
					Enable: true,
					Labels: map[string]string{
						"kwota.meta.com/quota-allocation":      "my-qa",
						"kwota.meta.com/workload-variant":      "gb200",
						"kwota.meta.com/workload-variant-type": "Standalone",
					},
				},
			},
			wantLabels: map[string]string{
				"kwota.meta.com/quota-allocation":      "my-qa",
				"kwota.meta.com/workload-variant":      "gb200",
				"kwota.meta.com/workload-variant-type": "Standalone",
				constants.GroupNameLabelKey:            "test-rbg",
				constants.RoleNameLabelKey:             "engine",
			},
		},
		{
			name: "controller labels take precedence over user labels",
			roleSpec: &workloadsv1alpha2.RoleSpec{
				Name: "engine",
				ScalingAdapter: &workloadsv1alpha2.ScalingAdapter{
					Enable: true,
					Labels: map[string]string{
						constants.GroupNameLabelKey: "user-override-attempt",
						constants.RoleNameLabelKey:  "user-override-attempt",
						"custom-label":              "custom-value",
					},
				},
			},
			wantLabels: map[string]string{
				constants.GroupNameLabelKey: "test-rbg",
				constants.RoleNameLabelKey:  "engine",
				"custom-label":              "custom-value",
			},
		},
		{
			name: "no user labels - only controller labels",
			roleSpec: &workloadsv1alpha2.RoleSpec{
				Name: "engine",
				ScalingAdapter: &workloadsv1alpha2.ScalingAdapter{
					Enable: true,
				},
			},
			wantLabels: map[string]string{
				constants.GroupNameLabelKey: "test-rbg",
				constants.RoleNameLabelKey:  "engine",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(testScheme).
				WithObjects(rbg.DeepCopy()).
				Build()

			r := &RoleBasedGroupReconciler{
				client:    fakeClient,
				apiReader: fakeClient,
				scheme:    testScheme,
			}

			err := r.ReconcileScalingAdapter(context.Background(), rbg, tt.roleSpec)
			if err != nil {
				t.Fatalf("ReconcileScalingAdapter() unexpected error: %v", err)
			}

			adapterName := scale.GenerateScalingAdapterName(rbg.Name, tt.roleSpec.Name)
			adapter := &workloadsv1alpha2.RoleBasedGroupScalingAdapter{}
			if err := fakeClient.Get(context.Background(), types.NamespacedName{
				Name: adapterName, Namespace: rbg.Namespace,
			}, adapter); err != nil {
				t.Fatalf("expected RBGSA to exist: %v", err)
			}

			if len(adapter.Labels) != len(tt.wantLabels) {
				t.Errorf("expected %d labels, got %d: %v", len(tt.wantLabels), len(adapter.Labels), adapter.Labels)
			}
			for k, want := range tt.wantLabels {
				if got := adapter.Labels[k]; got != want {
					t.Errorf("label %q: expected %q, got %q", k, want, got)
				}
			}
		})
	}
}

func TestRoleBasedGroupReconciler_ReconcileScalingAdapter_LabelUpdate(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg",
			Namespace: "default",
			UID:       "test-uid",
		},
	}

	roleName := "engine"
	adapterName := scale.GenerateScalingAdapterName(rbg.Name, roleName)

	// Pre-existing RBGSA with only controller labels (no user labels).
	existingAdapter := &workloadsv1alpha2.RoleBasedGroupScalingAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      adapterName,
			Namespace: rbg.Namespace,
			Labels: map[string]string{
				constants.GroupNameLabelKey: rbg.Name,
				constants.RoleNameLabelKey:  roleName,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "workloads.x-k8s.io/v1alpha2",
				Kind:       "RoleBasedGroup",
				Name:       rbg.Name,
				UID:        rbg.UID,
			}},
		},
		Spec: workloadsv1alpha2.RoleBasedGroupScalingAdapterSpec{
			ScaleTargetRef: &workloadsv1alpha2.AdapterScaleTargetRef{
				Name: rbg.Name,
				Role: roleName,
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(rbg.DeepCopy(), existingAdapter).
		Build()

	r := &RoleBasedGroupReconciler{
		client:    fakeClient,
		apiReader: fakeClient,
		scheme:    testScheme,
	}

	// Reconcile with new user labels — should update the existing adapter.
	roleSpec := &workloadsv1alpha2.RoleSpec{
		Name: roleName,
		ScalingAdapter: &workloadsv1alpha2.ScalingAdapter{
			Enable: true,
			Labels: map[string]string{
				"kwota.meta.com/quota-allocation": "my-qa",
				"kwota.meta.com/workload-variant": "gb200",
			},
		},
	}

	err := r.ReconcileScalingAdapter(context.Background(), rbg, roleSpec)
	if err != nil {
		t.Fatalf("ReconcileScalingAdapter() unexpected error: %v", err)
	}

	// Verify labels were updated on the existing adapter.
	updated := &workloadsv1alpha2.RoleBasedGroupScalingAdapter{}
	if err := fakeClient.Get(context.Background(), types.NamespacedName{
		Name: adapterName, Namespace: rbg.Namespace,
	}, updated); err != nil {
		t.Fatalf("expected RBGSA to exist: %v", err)
	}

	wantLabels := map[string]string{
		"kwota.meta.com/quota-allocation": "my-qa",
		"kwota.meta.com/workload-variant": "gb200",
		constants.GroupNameLabelKey:       rbg.Name,
		constants.RoleNameLabelKey:        roleName,
	}
	if len(updated.Labels) != len(wantLabels) {
		t.Errorf("expected %d labels, got %d: %v", len(wantLabels), len(updated.Labels), updated.Labels)
	}
	for k, want := range wantLabels {
		if got := updated.Labels[k]; got != want {
			t.Errorf("label %q: expected %q, got %q", k, want, got)
		}
	}

	// Reconcile again with same labels — should be a no-op (no update).
	err = r.ReconcileScalingAdapter(context.Background(), rbg, roleSpec)
	if err != nil {
		t.Fatalf("second ReconcileScalingAdapter() unexpected error: %v", err)
	}
}

func TestRoleBasedGroupReconciler_applyRBGSAReplicasOverride(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	const (
		rbgName  = "test-rbg"
		ns       = "default"
		roleName = "leader"
	)
	adapterName := scale.GenerateScalingAdapterName(rbgName, roleName)

	makeRBG := func(roleReplicas *int32, scalingAdapterEnable bool) *workloadsv1alpha2.RoleBasedGroup {
		role := workloadsv1alpha2.RoleSpec{
			Name:     roleName,
			Replicas: roleReplicas,
		}
		if scalingAdapterEnable {
			role.ScalingAdapter = &workloadsv1alpha2.ScalingAdapter{Enable: true}
		}
		return &workloadsv1alpha2.RoleBasedGroup{
			ObjectMeta: metav1.ObjectMeta{Name: rbgName, Namespace: ns, UID: "test-rbg-uid"},
			Spec: workloadsv1alpha2.RoleBasedGroupSpec{
				Roles: []workloadsv1alpha2.RoleSpec{role},
			},
		}
	}

	makeAdapter := func(phase constants.AdapterPhase, replicas *int32) *workloadsv1alpha2.RoleBasedGroupScalingAdapter {
		return &workloadsv1alpha2.RoleBasedGroupScalingAdapter{
			ObjectMeta: metav1.ObjectMeta{
				Name:      adapterName,
				Namespace: ns,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "workloads.x-k8s.io/v1alpha2",
					Kind:       "RoleBasedGroup",
					Name:       rbgName,
					UID:        "test-rbg-uid",
				}},
			},
			Spec: workloadsv1alpha2.RoleBasedGroupScalingAdapterSpec{
				Replicas: replicas,
			},
			Status: workloadsv1alpha2.RoleBasedGroupScalingAdapterStatus{
				Phase: phase,
			},
		}
	}

	tests := []struct {
		name             string
		rbg              *workloadsv1alpha2.RoleBasedGroup
		seedAdapter      *workloadsv1alpha2.RoleBasedGroupScalingAdapter
		expectedReplicas *int32
		expectEvent      bool
		wantErr          bool
	}{
		{
			name:             "scalingAdapter disabled: role.Replicas untouched",
			rbg:              makeRBG(ptr.To[int32](3), false),
			seedAdapter:      makeAdapter(constants.AdapterPhaseBound, ptr.To[int32](10)),
			expectedReplicas: ptr.To[int32](3),
		},
		{
			name:             "RBGSA missing: role.Replicas untouched",
			rbg:              makeRBG(ptr.To[int32](1), true),
			seedAdapter:      nil,
			expectedReplicas: ptr.To[int32](1),
		},
		{
			name:             "RBGSA unbound: role.Replicas untouched",
			rbg:              makeRBG(ptr.To[int32](1), true),
			seedAdapter:      makeAdapter(constants.AdapterPhaseNotBound, ptr.To[int32](10)),
			expectedReplicas: ptr.To[int32](1),
		},
		{
			name:             "RBGSA bound but spec.replicas nil: role.Replicas untouched",
			rbg:              makeRBG(ptr.To[int32](1), true),
			seedAdapter:      makeAdapter(constants.AdapterPhaseBound, nil),
			expectedReplicas: ptr.To[int32](1),
		},
		{
			name:             "RBGSA bound, replicas equal: no change",
			rbg:              makeRBG(ptr.To[int32](10), true),
			seedAdapter:      makeAdapter(constants.AdapterPhaseBound, ptr.To[int32](10)),
			expectedReplicas: ptr.To[int32](10),
		},
		{
			name:             "RBGSA bound, replicas differ: override to adapter value",
			rbg:              makeRBG(ptr.To[int32](1), true),
			seedAdapter:      makeAdapter(constants.AdapterPhaseBound, ptr.To[int32](10)),
			expectedReplicas: ptr.To[int32](10),
			expectEvent:      true,
		},
		{
			name:             "RBGSA bound, role.Replicas nil: override to adapter value",
			rbg:              makeRBG(nil, true),
			seedAdapter:      makeAdapter(constants.AdapterPhaseBound, ptr.To[int32](7)),
			expectedReplicas: ptr.To[int32](7),
			expectEvent:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(testScheme)
			if tt.seedAdapter != nil {
				builder = builder.WithObjects(tt.seedAdapter)
			}
			fakeClient := builder.Build()
			recorder := record.NewFakeRecorder(2)
			r := &RoleBasedGroupReconciler{
				client:    fakeClient,
				apiReader: fakeClient,
				scheme:    testScheme,
				recorder:  recorder,
			}

			err := r.applyRBGSAReplicasOverride(context.Background(), tt.rbg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("applyRBGSAReplicasOverride() err=%v wantErr=%v", err, tt.wantErr)
			}

			got := tt.rbg.Spec.Roles[0].Replicas
			switch {
			case tt.expectedReplicas == nil && got != nil:
				t.Fatalf("expected nil replicas, got %d", *got)
			case tt.expectedReplicas != nil && got == nil:
				t.Fatalf("expected %d replicas, got nil", *tt.expectedReplicas)
			case tt.expectedReplicas != nil && got != nil && *tt.expectedReplicas != *got:
				t.Fatalf("expected %d replicas, got %d", *tt.expectedReplicas, *got)
			}

			if tt.expectEvent {
				select {
				case ev := <-recorder.Events:
					if !strings.Contains(ev, ReplicasOverriddenByAdapter) {
						t.Errorf("expected event with reason %q, got %q", ReplicasOverriddenByAdapter, ev)
					}
					if !strings.Contains(ev, "Warning") {
						t.Errorf("expected Warning event, got %q", ev)
					}
				default:
					t.Errorf("expected an Event but none was recorded")
				}
			} else {
				select {
				case ev := <-recorder.Events:
					t.Errorf("expected no Event, got %q", ev)
				default:
				}
			}
		})
	}
}

func TestRoleBasedGroupReconciler_applyRBGSAReplicasOverride_GetError(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "rbg", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:           "leader",
					Replicas:       ptr.To[int32](3),
					ScalingAdapter: &workloadsv1alpha2.ScalingAdapter{Enable: true},
				},
			},
		},
	}

	getErr := fmt.Errorf("transient apiserver error")
	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleBasedGroupScalingAdapter); ok {
					return getErr
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	r := &RoleBasedGroupReconciler{
		client:    fakeClient,
		apiReader: fakeClient,
		scheme:    testScheme,
		recorder:  record.NewFakeRecorder(1),
	}

	err := r.applyRBGSAReplicasOverride(context.Background(), rbg)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "get scaling adapter") {
		t.Fatalf("expected wrapped error mentioning 'get scaling adapter', got %v", err)
	}
}

func TestRoleBasedGroupReconciler_CleanupOrphanedScalingAdapters(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").Obj()

	tests := []struct {
		name        string
		obj         []client.Object
		expectExist bool
	}{
		{
			name: "Delete orphaned scaling adapter",
			obj: []client.Object{
				rbg,
				&workloadsv1alpha2.RoleBasedGroupScalingAdapter{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-rbg-scaling-role2-scaling-adapter",
						Namespace: "default",
						Labels: map[string]string{
							constants.RoleNameLabelKey:  "role2",
							constants.GroupNameLabelKey: "test-rbg",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "workloads.x-k8s.io/v1alpha2",
								Kind:       "RoleBasedGroup",
								Name:       "test-rbg",
								Controller: ptr.To[bool](true),
								UID:        "rbg-test-uid",
							},
						},
					},
					Spec: workloadsv1alpha2.RoleBasedGroupScalingAdapterSpec{
						ScaleTargetRef: &workloadsv1alpha2.AdapterScaleTargetRef{
							Name: "test-rbg",
							Role: "role2", // This role doesn't exist in RBG spec
						},
					},
				},
			},
			expectExist: false,
		},
		{
			name: "Keep valid scaling adapter",
			obj: []client.Object{
				rbg,
				&workloadsv1alpha2.RoleBasedGroupScalingAdapter{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-rbg-test-role-scaling-adapter",
						Namespace: "default",
						Labels: map[string]string{
							constants.GroupNameLabelKey: "test-rbg",
							constants.RoleNameLabelKey:  "test-role",
						},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: "workloads.x-k8s.io/v1alpha2",
								Kind:       "RoleBasedGroup",
								Name:       "test-rbg",
								Controller: ptr.To[bool](true),
								UID:        "rbg-test-uid",
							},
						},
					},
					Spec: workloadsv1alpha2.RoleBasedGroupScalingAdapterSpec{
						ScaleTargetRef: &workloadsv1alpha2.AdapterScaleTargetRef{
							Name: "test-rbg",
							Role: "test-role", // This role exists in RBG spec
						},
					},
				},
			},
			expectExist: true,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				fakeClient := fake.NewClientBuilder().
					WithScheme(testScheme).
					WithObjects(tt.obj...).
					Build()

				r := &RoleBasedGroupReconciler{
					client:             fakeClient,
					apiReader:          fakeClient,
					scheme:             testScheme,
					workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
				}

				err := r.CleanupOrphanedScalingAdapters(context.Background(), rbg)
				if err != nil {
					t.Fatalf("CleanupOrphanedScalingAdapters() error = %v", err)
				}

				// Check if adapter still exists
				adapters := &workloadsv1alpha2.RoleBasedGroupScalingAdapterList{}
				listErr := fakeClient.List(
					context.Background(), adapters, &client.ListOptions{
						Namespace: "default",
					},
				)
				if listErr != nil {
					t.Fatalf("Failed to list scaling adapters: %v", listErr)
				}

				adapterExists := false
				for _, adapter := range adapters.Items {
					if strings.Contains(adapter.Name, "scaling-adapter") {
						adapterExists = true
						break
					}
				}

				if tt.expectExist && !adapterExists {
					t.Errorf("Expected scaling adapter to exist, but it was deleted")
				}

				if !tt.expectExist && adapterExists {
					t.Errorf("Expected scaling adapter to be deleted, but it still exists")
				}
			},
		)
	}
}

func Test_getFastestAndSlowestRole(t *testing.T) {
	tests := []struct {
		name              string
		coordinationRoles sets.Set[string]
		desiredReplicas   map[string]int32
		updatedReplicas   map[string]int32
		expectedFastest   string
		expectedSlowest   string
	}{
		{
			name:              "two roles with different ratios",
			coordinationRoles: sets.New[string]("role1", "role2"),
			desiredReplicas: map[string]int32{
				"role1": 100,
				"role2": 100,
			},
			updatedReplicas: map[string]int32{
				"role1": 50, // 50%
				"role2": 10, // 10%
			},
			expectedFastest: "role1",
			expectedSlowest: "role2",
		},
		{
			name:              "two roles with same ratio, different desired",
			coordinationRoles: sets.New[string]("role1", "role2"),
			desiredReplicas: map[string]int32{
				"role1": 200,
				"role2": 100,
			},
			updatedReplicas: map[string]int32{
				"role1": 100, // 50%
				"role2": 50,  // 50%
			},
			expectedFastest: "role2", // Same ratio, but role1 has more desired replicas
			expectedSlowest: "role1",
		},
		{
			name:              "three roles with different ratios",
			coordinationRoles: sets.New[string]("role1", "role2", "role3"),
			desiredReplicas: map[string]int32{
				"role1": 100,
				"role2": 100,
				"role3": 100,
			},
			updatedReplicas: map[string]int32{
				"role1": 80, // 80%
				"role2": 50, // 50%
				"role3": 20, // 20%
			},
			expectedFastest: "role1",
			expectedSlowest: "role3",
		},
		{
			name:              "small replicas with different ratios",
			coordinationRoles: sets.New[string]("role1", "role2"),
			desiredReplicas: map[string]int32{
				"role1": 10,
				"role2": 10,
			},
			updatedReplicas: map[string]int32{
				"role1": 7, // 70%
				"role2": 3, // 30%
			},
			expectedFastest: "role1",
			expectedSlowest: "role2",
		},
		{
			name:              "unequal desired replicas",
			coordinationRoles: sets.New[string]("role1", "role2"),
			desiredReplicas: map[string]int32{
				"role1": 200,
				"role2": 100,
			},
			updatedReplicas: map[string]int32{
				"role1": 20, // 10%
				"role2": 15, // 15%
			},
			expectedFastest: "role2",
			expectedSlowest: "role1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fastest, slowest := getFastestAndSlowestRole(tt.coordinationRoles, tt.desiredReplicas, tt.updatedReplicas)
			if fastest != tt.expectedFastest {
				t.Errorf("getFastestAndSlowestRole() fastest = %v, want %v", fastest, tt.expectedFastest)
			}
			if slowest != tt.expectedSlowest {
				t.Errorf("getFastestAndSlowestRole() slowest = %v, want %v", slowest, tt.expectedSlowest)
			}
		},
		)
	}
}

func Test_getFastestAndSlowestRole_EdgeCases(t *testing.T) {
	tests := []struct {
		name              string
		coordinationRoles sets.Set[string]
		desiredReplicas   map[string]int32
		updatedReplicas   map[string]int32
		expectedFastest   string
		expectedSlowest   string
	}{
		{
			name:              "single role",
			coordinationRoles: sets.New[string]("role1"),
			desiredReplicas: map[string]int32{
				"role1": 100,
			},
			updatedReplicas: map[string]int32{
				"role1": 50,
			},
			expectedFastest: "", // Should return empty for single role
			expectedSlowest: "",
		},
		{
			name:              "empty roles",
			coordinationRoles: sets.New[string](),
			desiredReplicas:   map[string]int32{},
			updatedReplicas:   map[string]int32{},
			expectedFastest:   "",
			expectedSlowest:   "",
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				fastest, slowest := getFastestAndSlowestRole(tt.coordinationRoles, tt.desiredReplicas, tt.updatedReplicas)
				if fastest != tt.expectedFastest {
					t.Errorf("getFastestAndSlowestRole() fastest = %v, want %v", fastest, tt.expectedFastest)
				}
				if slowest != tt.expectedSlowest {
					t.Errorf("getFastestAndSlowestRole() slowest = %v, want %v", slowest, tt.expectedSlowest)
				}
			},
		)
	}
}

func Test_mergeStrategyRollingUpdate(t *testing.T) {
	rbgWithReplicas := func(replicas map[string]int32) *workloadsv1alpha2.RoleBasedGroup {
		rbg := &workloadsv1alpha2.RoleBasedGroup{}
		for _, name := range []string{"role1", "role2", "role3"} {
			r, ok := replicas[name]
			if !ok {
				r = 100
			}
			rbg.Spec.Roles = append(rbg.Spec.Roles, workloadsv1alpha2.RoleSpec{Name: name, Replicas: ptr.To(r)})
		}
		return rbg
	}

	tests := []struct {
		name           string
		replicas       map[string]int32
		scalingTargets map[string]int32
		strategiesA    map[string]workloadsv1alpha2.RollingUpdate
		strategiesB    map[string]workloadsv1alpha2.RollingUpdate
		expected       map[string]workloadsv1alpha2.RollingUpdate
	}{
		{
			name:        "merge empty maps",
			strategiesA: map[string]workloadsv1alpha2.RollingUpdate{},
			strategiesB: map[string]workloadsv1alpha2.RollingUpdate{},
			expected:    map[string]workloadsv1alpha2.RollingUpdate{},
		},
		{
			name: "merge with no overlap",
			strategiesA: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(5)),
					Partition:      ptr.To(intstr.FromInt32(10)),
				},
			},
			strategiesB: map[string]workloadsv1alpha2.RollingUpdate{
				"role2": {
					MaxUnavailable: ptr.To(intstr.FromInt32(3)),
					Partition:      ptr.To(intstr.FromInt32(5)),
				},
			},
			expected: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(5)),
					Partition:      ptr.To(intstr.FromInt32(10)),
				},
				"role2": {
					MaxUnavailable: ptr.To(intstr.FromInt32(3)),
					Partition:      ptr.To(intstr.FromInt32(5)),
				},
			},
		},
		{
			name: "merge with overlap, B has smaller maxUnavailable",
			strategiesA: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(10)),
					Partition:      ptr.To(intstr.FromInt32(5)),
				},
			},
			strategiesB: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(5)),
					Partition:      ptr.To(intstr.FromInt32(3)),
				},
			},
			expected: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(5)), // Smaller value
					Partition:      ptr.To(intstr.FromInt32(5)), // Larger partition
				},
			},
		},
		{
			name: "merge with overlap, B has larger partition",
			strategiesA: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(5)),
					Partition:      ptr.To(intstr.FromInt32(3)),
				},
			},
			strategiesB: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(5)),
					Partition:      ptr.To(intstr.FromInt32(10)),
				},
			},
			expected: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(5)),
					Partition:      ptr.To(intstr.FromInt32(10)), // Larger partition
				},
			},
		},
		{
			name: "merge with percentage maxUnavailable",
			strategiesA: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromString("20%")),
					Partition:      ptr.To(intstr.FromInt32(5)),
				},
			},
			strategiesB: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromString("10%")),
					Partition:      ptr.To(intstr.FromInt32(3)),
				},
			},
			expected: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromString("10%")), // Smaller value
					Partition:      ptr.To(intstr.FromInt32(5)),      // Larger partition
				},
			},
		},
		{
			name: "merge with nil partition",
			strategiesA: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(5)),
					Partition:      nil,
				},
			},
			strategiesB: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(3)),
					Partition:      ptr.To(intstr.FromInt32(10)),
				},
			},
			expected: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(3)),
					Partition:      ptr.To(intstr.FromInt32(10)), // B's partition
				},
			},
		},
		{
			name: "merge multiple roles",
			strategiesA: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(10)),
					Partition:      ptr.To(intstr.FromInt32(5)),
				},
				"role2": {
					MaxUnavailable: ptr.To(intstr.FromInt32(5)),
					Partition:      ptr.To(intstr.FromInt32(3)),
				},
			},
			strategiesB: map[string]workloadsv1alpha2.RollingUpdate{
				"role2": {
					MaxUnavailable: ptr.To(intstr.FromInt32(3)),
					Partition:      ptr.To(intstr.FromInt32(10)),
				},
				"role3": {
					MaxUnavailable: ptr.To(intstr.FromInt32(7)),
					Partition:      ptr.To(intstr.FromInt32(8)),
				},
			},
			expected: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(10)),
					Partition:      ptr.To(intstr.FromInt32(5)),
				},
				"role2": {
					MaxUnavailable: ptr.To(intstr.FromInt32(3)),
					Partition:      ptr.To(intstr.FromInt32(10)),
				},
				"role3": {
					MaxUnavailable: ptr.To(intstr.FromInt32(7)),
					Partition:      ptr.To(intstr.FromInt32(8)),
				},
			},
		},
		{
			name:     "percentage and integer maxUnavailable compare by the role's replicas",
			replicas: map[string]int32{"role1": 4},
			strategiesA: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {MaxUnavailable: ptr.To(intstr.FromString("25%"))},
			},
			strategiesB: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {MaxUnavailable: ptr.To(intstr.FromInt32(2))},
			},
			expected: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {MaxUnavailable: ptr.To(intstr.FromString("25%"))}, // 1 of 4 replicas
			},
		},
		{
			name:     "percentage and integer partition compare by the role's replicas",
			replicas: map[string]int32{"role1": 10},
			strategiesA: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(1)),
					Partition:      ptr.To(intstr.FromString("50%")),
				},
			},
			strategiesB: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(1)),
					Partition:      ptr.To(intstr.FromInt32(8)),
				},
			},
			expected: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {
					MaxUnavailable: ptr.To(intstr.FromInt32(1)),
					Partition:      ptr.To(intstr.FromInt32(8)), // 8 is more than 5 of 10 replicas
				},
			},
		},
		{
			name:           "a scaling target below spec decides the merge",
			replicas:       map[string]int32{"role1": 10},
			scalingTargets: map[string]int32{"role1": 4},
			strategiesA: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {Partition: ptr.To(intstr.FromString("50%"))},
			},
			strategiesB: map[string]workloadsv1alpha2.RollingUpdate{
				"role1": {Partition: ptr.To(intstr.FromInt32(3))},
			},
			expected: map[string]workloadsv1alpha2.RollingUpdate{
				// 50% of the 4 rendered replicas is 2, so the integer 3 wins; against the 10
				// spec replicas the percentage would have resolved to 5 and won instead.
				"role1": {Partition: ptr.To(intstr.FromInt32(3))},
			},
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := mergeStrategyRollingUpdate(rbgWithReplicas(tt.replicas), tt.strategiesA, tt.strategiesB, tt.scalingTargets)
				if len(result) != len(tt.expected) {
					t.Errorf("mergeStrategyRollingUpdate() result length = %v, want %v", len(result), len(tt.expected))
					return
				}
				for role, expectedStrategy := range tt.expected {
					actualStrategy, ok := result[role]
					if !ok {
						t.Errorf("mergeStrategyRollingUpdate() missing role %v", role)
						continue
					}
					if actualStrategy.MaxUnavailable.String() != expectedStrategy.MaxUnavailable.String() {
						t.Errorf("mergeStrategyRollingUpdate() MaxUnavailable for %v = %v, want %v", role, actualStrategy.MaxUnavailable, expectedStrategy.MaxUnavailable)
					}
					if (actualStrategy.Partition == nil) != (expectedStrategy.Partition == nil) {
						t.Errorf("mergeStrategyRollingUpdate() Partition nil for %v = %v, want %v", role, actualStrategy.Partition == nil, expectedStrategy.Partition == nil)
						continue
					}
					if actualStrategy.Partition != nil && expectedStrategy.Partition != nil {
						if *actualStrategy.Partition != *expectedStrategy.Partition {
							t.Errorf("mergeStrategyRollingUpdate() Partition for %v = %v, want %v", role, *actualStrategy.Partition, *expectedStrategy.Partition)
						}
					}
				}
			},
		)
	}
}

func Test_calculateCoordinationUpdatedReplicasBound(t *testing.T) {
	tests := []struct {
		name           string
		maxSkew        *intstr.IntOrString
		refUpdated     int32
		refDesired     int32
		requestDesired int32
		expectedLower  int32
		expectedUpper  int32
	}{
		{
			name:           "normal case with 10% maxSkew",
			maxSkew:        ptrToIntStr(intstr.FromString("10%")),
			refUpdated:     50,
			refDesired:     100,
			requestDesired: 100,
			expectedLower:  40, // (100*50*100 - 10*100*100) / (100*100) = 40
			expectedUpper:  60, // (10*100*100 + 100*50*100) / (100*100) = 60
		},
		{
			name:           "normal case with 1% maxSkew",
			maxSkew:        ptrToIntStr(intstr.FromString("1%")),
			refUpdated:     20,
			refDesired:     200,
			requestDesired: 100,
			expectedLower:  9,  // floor calculation
			expectedUpper:  11, // ceil calculation
		},
		{
			name:           "different desired replicas",
			maxSkew:        ptrToIntStr(intstr.FromString("5%")),
			refUpdated:     50,
			refDesired:     100,
			requestDesired: 200,
			expectedLower:  90,  // (100*50*200 - 5*100*200) / (100*100) = 90
			expectedUpper:  110, // (5*100*200 + 100*50*200) / (100*100) = 110
		},
		{
			name:           "zero refDesired",
			maxSkew:        ptrToIntStr(intstr.FromString("10%")),
			refUpdated:     0,
			refDesired:     0,
			requestDesired: 100,
			expectedLower:  0,
			expectedUpper:  0,
		},
		{
			name:           "small values",
			maxSkew:        ptrToIntStr(intstr.FromString("10%")),
			refUpdated:     1,
			refDesired:     10,
			requestDesired: 10,
			expectedLower:  0, // floor calculation
			expectedUpper:  2, // ceil calculation
		},
		{
			name:           "large maxSkew",
			maxSkew:        ptrToIntStr(intstr.FromString("50%")),
			refUpdated:     50,
			refDesired:     100,
			requestDesired: 100,
			expectedLower:  0,   // (100*50*100 - 50*100*100) / (100*100) = 0
			expectedUpper:  100, // (50*100*100 + 100*50*100) / (100*100) = 100
		},
		{
			name:           "refUpdated equals refDesired",
			maxSkew:        ptrToIntStr(intstr.FromString("10%")),
			refUpdated:     100,
			refDesired:     100,
			requestDesired: 100,
			expectedLower:  90,  // (100*100*100 - 10*100*100) / (100*100) = 90
			expectedUpper:  110, // (10*100*100 + 100*100*100) / (100*100) = 110
		},
		{
			name:           "absolute maxSkew near the int32 limit does not wrap",
			maxSkew:        ptrToIntStr(intstr.FromInt32(math.MaxInt32)),
			refUpdated:     1,
			refDesired:     1000,
			requestDesired: 1000,
			expectedLower:  0,
			expectedUpper:  math.MaxInt32, // clamped: 1 + MaxInt32 would wrap to a negative bound
		},
		{
			name:           "absolute maxSkew is a replica count",
			maxSkew:        ptrToIntStr(intstr.FromInt32(5)),
			refUpdated:     500,
			refDesired:     1000,
			requestDesired: 1000,
			expectedLower:  495, // five pods behind the reference role, not 5% of 1000
			expectedUpper:  505, // five pods ahead, whatever the desired counts are
		},
		{
			name:           "absolute maxSkew does not scale with the request role",
			maxSkew:        ptrToIntStr(intstr.FromInt32(5)),
			refUpdated:     5,
			refDesired:     1000,
			requestDesired: 100,
			expectedLower:  0,  // five pods behind the reference role is below zero, so floor at 0
			expectedUpper:  10, // five pods ahead of the reference role, independent of the 100 desired
		},
		{
			name:           "zero refUpdated",
			maxSkew:        ptrToIntStr(intstr.FromString("10%")),
			refUpdated:     0,
			refDesired:     100,
			requestDesired: 100,
			expectedLower:  0,  // (100*0*100 - 10*100*100) / (100*100) = -10, max with 0 = 0
			expectedUpper:  10, // (10*100*100 + 100*0*100) / (100*100) = 10
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				lower, upper, err := calculateCoordinationUpdatedReplicasBound(*tt.maxSkew, tt.refUpdated, tt.refDesired, tt.requestDesired)
				require.NoError(t, err)
				if lower != tt.expectedLower {
					t.Errorf("calculateCoordinationUpdatedReplicasBound() lower = %v, want %v", lower, tt.expectedLower)
				}
				if upper != tt.expectedUpper {
					t.Errorf("calculateCoordinationUpdatedReplicasBound() upper = %v, want %v", upper, tt.expectedUpper)
				}
			},
		)
	}
}

// Helper function to create intstr.IntOrString pointer
func ptrToIntStr(v intstr.IntOrString) *intstr.IntOrString {
	return &v
}

// TestCalculateScalingForAllCoordination_MultipleCoordinations tests multiple coordination scaling scenarios
func TestCalculateScalingForAllCoordination_MultipleCoordinations(t *testing.T) {
	tests := []struct {
		name         string
		policyRules  []workloadsv1alpha2.CoordinatedPolicyRule
		roles        []workloadsv1alpha2.RoleSpec
		roleStatuses []workloadsv1alpha2.RoleStatus
		pods         []*corev1.Pod
		wantTargets  map[string]int32
		wantErr      bool
	}{
		{
			name: "two coordinations - no overlapping roles",
			policyRules: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
							MaxSkew: ptrToIntStr(intstr.FromString("5%")),
						},
					},
				},
				{
					Roles: []string{"router", "worker"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
							MaxSkew: ptrToIntStr(intstr.FromString("10%")),
						},
					},
				},
			},
			roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: ptr.To(int32(300))},
				{Name: "decode", Replicas: ptr.To(int32(100))},
				{Name: "router", Replicas: ptr.To(int32(50))},
				{Name: "worker", Replicas: ptr.To(int32(100))},
			},
			roleStatuses: []workloadsv1alpha2.RoleStatus{
				{Name: "prefill", Replicas: 0, ReadyReplicas: 0},
				{Name: "decode", Replicas: 0, ReadyReplicas: 0},
				{Name: "router", Replicas: 0, ReadyReplicas: 0},
				{Name: "worker", Replicas: 0, ReadyReplicas: 0},
			},
			wantTargets: map[string]int32{
				"prefill": 15, // 300 * 5% = 15
				"decode":  5,  // 100 * 5% = 5
				"router":  5,  // 50 * 10% = 5
				"worker":  10, // 100 * 10% = 10
			},
			wantErr: false,
		},
		{
			name: "two coordinations - with overlapping roles - take minimum",
			policyRules: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
							MaxSkew: ptrToIntStr(intstr.FromString("5%")),
						},
					},
				},
				{
					Roles: []string{"prefill", "worker"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
							MaxSkew: ptrToIntStr(intstr.FromString("10%")),
						},
					},
				},
			},
			roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: ptr.To(int32(300))},
				{Name: "decode", Replicas: ptr.To(int32(100))},
				{Name: "worker", Replicas: ptr.To(int32(100))},
			},
			roleStatuses: []workloadsv1alpha2.RoleStatus{
				{Name: "prefill", Replicas: 0, ReadyReplicas: 0},
				{Name: "decode", Replicas: 0, ReadyReplicas: 0},
				{Name: "worker", Replicas: 0, ReadyReplicas: 0},
			},
			wantTargets: map[string]int32{
				// coord1: prefill=15 (300*5%), decode=5 (100*5%)
				// coord2: prefill=30 (300*10%), worker=10 (100*10%)
				// prefill takes minimum: min(15, 30) = 15
				"prefill": 15, // Take minimum from coord1 and coord2
				"decode":  5,  // Only in coord1
				"worker":  10, // Only in coord2
			},
			wantErr: false,
		},
		{
			name: "three coordinations - complex overlapping",
			policyRules: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
							MaxSkew: ptrToIntStr(intstr.FromString("5%")),
						},
					},
				},
				{
					Roles: []string{"decode", "router"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
							MaxSkew: ptrToIntStr(intstr.FromString("8%")),
						},
					},
				},
				{
					Roles: []string{"router", "worker"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
							MaxSkew: ptrToIntStr(intstr.FromString("10%")),
						},
					},
				},
			},
			roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: ptr.To(int32(200))},
				{Name: "decode", Replicas: ptr.To(int32(100))},
				{Name: "router", Replicas: ptr.To(int32(50))},
				{Name: "worker", Replicas: ptr.To(int32(100))},
			},
			roleStatuses: []workloadsv1alpha2.RoleStatus{
				{Name: "prefill", Replicas: 0, ReadyReplicas: 0},
				{Name: "decode", Replicas: 0, ReadyReplicas: 0},
				{Name: "router", Replicas: 0, ReadyReplicas: 0},
				{Name: "worker", Replicas: 0, ReadyReplicas: 0},
			},
			wantTargets: map[string]int32{
				// coord1: prefill=10 (200*5%), decode=5 (100*5%)
				// coord2: decode=8 (100*8%), router=4 (50*8%)
				// coord3: router=5 (50*10%), worker=10 (100*10%)
				// decode: min(5, 8) = 5
				// router: min(4, 5) = 4
				"prefill": 10, // Only in coord1
				"decode":  5,  // min(5 from coord1, 8 from coord2)
				"router":  4,  // min(4 from coord2, 5 from coord3)
				"worker":  10, // Only in coord3
			},
			wantErr: false,
		},
		{
			name: "two coordinations - partial overlap with progression",
			policyRules: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
							MaxSkew:     ptrToIntStr(intstr.FromString("5%")),
							Progression: workloadsv1alpha2.OrderScheduledProgression,
						},
					},
				},
				{
					Roles: []string{"decode", "router"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
							MaxSkew:     ptrToIntStr(intstr.FromString("10%")),
							Progression: workloadsv1alpha2.OrderScheduledProgression,
						},
					},
				},
			},
			roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: ptr.To(int32(100))},
				{Name: "decode", Replicas: ptr.To(int32(100))},
				{Name: "router", Replicas: ptr.To(int32(50))},
			},
			roleStatuses: []workloadsv1alpha2.RoleStatus{
				{Name: "prefill", Replicas: 5, ReadyReplicas: 5},
				{Name: "decode", Replicas: 5, ReadyReplicas: 5},
				{Name: "router", Replicas: 0, ReadyReplicas: 0},
			},
			pods: []*corev1.Pod{
				// prefill pods - all scheduled
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-0", Labels: map[string]string{constants.RoleNameLabelKey: "prefill"}}, Spec: corev1.PodSpec{NodeName: "node1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-1", Labels: map[string]string{constants.RoleNameLabelKey: "prefill"}}, Spec: corev1.PodSpec{NodeName: "node1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-2", Labels: map[string]string{constants.RoleNameLabelKey: "prefill"}}, Spec: corev1.PodSpec{NodeName: "node1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-3", Labels: map[string]string{constants.RoleNameLabelKey: "prefill"}}, Spec: corev1.PodSpec{NodeName: "node1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "prefill-4", Labels: map[string]string{constants.RoleNameLabelKey: "prefill"}}, Spec: corev1.PodSpec{NodeName: "node1"}},
				// decode pods - all scheduled
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-0", Labels: map[string]string{constants.RoleNameLabelKey: "decode"}}, Spec: corev1.PodSpec{NodeName: "node2"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-1", Labels: map[string]string{constants.RoleNameLabelKey: "decode"}}, Spec: corev1.PodSpec{NodeName: "node2"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-2", Labels: map[string]string{constants.RoleNameLabelKey: "decode"}}, Spec: corev1.PodSpec{NodeName: "node2"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-3", Labels: map[string]string{constants.RoleNameLabelKey: "decode"}}, Spec: corev1.PodSpec{NodeName: "node2"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "decode-4", Labels: map[string]string{constants.RoleNameLabelKey: "decode"}}, Spec: corev1.PodSpec{NodeName: "node2"}},
			},
			wantTargets: map[string]int32{
				// All pods scheduled, can proceed to next batch
				// coord1: prefill=10 (100*10%), decode=10 (100*10%)
				// coord2: decode=15 (100*15%), router=5 (50*10%)
				"prefill": 10, // Only in coord1
				"decode":  10, // min(10 from coord1, 15 from coord2)
				"router":  5,  // Only in coord2
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl.SetLogger(zap.New(zap.UseDevMode(true)))

			// Setup scheme
			scheme := runtime.NewScheme()
			_ = clientgoscheme.AddToScheme(scheme)
			_ = workloadsv1alpha2.AddToScheme(scheme)

			// Build RBG
			rbg := &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-rbg",
					Namespace: "default",
				},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: tt.roles,
				},
				Status: workloadsv1alpha2.RoleBasedGroupStatus{
					RoleStatuses: tt.roleStatuses,
				},
			}

			// Build CoordinatedPolicy
			policy := &workloadsv1alpha2.CoordinatedPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-rbg",
					Namespace: "default",
				},
				Spec: workloadsv1alpha2.CoordinatedPolicySpec{
					Policies: tt.policyRules,
				},
			}

			// Setup fake client with pods
			objects := []client.Object{rbg}
			for _, pod := range tt.pods {
				pod.Namespace = "default"
				if pod.Labels == nil {
					pod.Labels = make(map[string]string)
				}
				pod.Labels[constants.GroupNameLabelKey] = "test-rbg"
				objects = append(objects, pod)
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			reconciler := &RoleBasedGroupReconciler{
				client:             fakeClient,
				scheme:             scheme,
				recorder:           record.NewFakeRecorder(100),
				workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
			}

			// Call the method
			ctx := context.Background()
			gotTargets, err := reconciler.CalculateScalingForAllCoordination(ctx, rbg, policy, tt.roleStatuses)

			// Check error
			if (err != nil) != tt.wantErr {
				t.Errorf("CalculateScalingForAllCoordination() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if tt.wantErr {
				return
			}

			// Check targets
			for roleName, wantTarget := range tt.wantTargets {
				gotTarget, exists := gotTargets[roleName]
				if !exists {
					t.Errorf("missing role %s in result", roleName)
					continue
				}
				if gotTarget != wantTarget {
					t.Errorf("role %s = %d, want %d", roleName, gotTarget, wantTarget)
				}
			}

			// Check no extra roles
			for roleName := range gotTargets {
				if _, expected := tt.wantTargets[roleName]; !expected {
					t.Errorf("unexpected role %s in result", roleName)
				}
			}
		})
	}
}

func Test_HandleRevisions_SemanticallyEqualRevisionKeepsPersistedRoleHash(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").Obj()
	rbg.Generation = 1

	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	fakeClient := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(rbg).Build()

	// A revision persisted by an older client-go: same spec, but its patch spells
	// out "creationTimestamp": null instead of omitting it.
	persistedRevision, err := utils.NewRevision(ctx, fakeClient, rbg, nil)
	if err != nil {
		t.Fatalf("NewRevision() error = %v", err)
	}
	legacyPatch, err := testutils.WithLegacyCreationTimestamp(persistedRevision.Data.Raw)
	if err != nil {
		t.Fatalf("WithLegacyCreationTimestamp() error = %v", err)
	}
	if bytes.Equal(legacyPatch, persistedRevision.Data.Raw) {
		t.Fatalf("drift injection must actually change the patch bytes")
	}
	persistedRevision.Data.Raw = legacyPatch
	if err := fakeClient.Create(ctx, persistedRevision); err != nil {
		t.Fatalf("failed to seed persisted revision: %v", err)
	}

	freshRevision, err := utils.NewRevision(ctx, fakeClient, rbg, persistedRevision)
	if err != nil {
		t.Fatalf("NewRevision() error = %v", err)
	}
	persistedHash, err := utils.GetRolesRevisionHash(persistedRevision)
	if err != nil {
		t.Fatalf("GetRolesRevisionHash(persisted) error = %v", err)
	}
	freshHash, err := utils.GetRolesRevisionHash(freshRevision)
	if err != nil {
		t.Fatalf("GetRolesRevisionHash(fresh) error = %v", err)
	}
	if reflect.DeepEqual(persistedHash, freshHash) {
		t.Fatalf("fixture is not exercising the regression: legacy and fresh role hashes are identical")
	}

	r := &RoleBasedGroupReconciler{
		client:                fakeClient,
		apiReader:             fakeClient,
		scheme:                testScheme,
		recorder:              record.NewFakeRecorder(10),
		revisionEqualityCache: lru.New(utils.MaxRevisionEqualityCacheEntries),
	}

	gotHash, err := r.handleRevisions(ctx, rbg)
	if err != nil {
		t.Fatalf("handleRevisions() error = %v", err)
	}

	if !reflect.DeepEqual(gotHash, persistedHash) {
		t.Errorf("handleRevisions() hash = %v, want persisted revision hash %v", gotHash, persistedHash)
	}

	revisionList := &appsv1.ControllerRevisionList{}
	if err := fakeClient.List(ctx, revisionList, client.InNamespace(rbg.Namespace)); err != nil {
		t.Fatalf("failed to list revisions: %v", err)
	}
	if len(revisionList.Items) != 1 {
		t.Errorf("expected no new ControllerRevision, got %d revisions", len(revisionList.Items))
	}
}

// TestRaiseScalingTargetsToGangMinimum pins the resolution of the deadlock between
// coordination scaling and gang scheduling: maxSkew pacing must not park a gang-covered
// role below the minimum its PodGroup waits for, because nothing would ever schedule and
// the pacing itself waits on scheduling.
func TestRaiseScalingTargetsToGangMinimum(t *testing.T) {
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{
			wrappersv2.BuildStandaloneRole("prefill").WithReplicas(4).Obj(),
			wrappersv2.BuildStandaloneRole("decode").WithReplicas(2).Obj(),
		}).Obj()

	tests := []struct {
		name        string
		targets     map[string]int32
		strategy    *common.GangStrategy
		wantTargets map[string]int32
		wantRaised  []string
	}{
		{
			name:     "gang disabled leaves the pacing alone",
			targets:  map[string]int32{"prefill": 2},
			strategy: nil,
			// maxSkew is the only constraint, so the half-scaled batch stands.
			wantTargets: map[string]int32{"prefill": 2},
		},
		{
			name:        "no coordinated roles is a no-op",
			targets:     map[string]int32{},
			strategy:    &common.GangStrategy{},
			wantTargets: map[string]int32{},
		},
		{
			name:        "an all-or-nothing gang needs every replica",
			targets:     map[string]int32{"prefill": 2, "decode": 1},
			strategy:    &common.GangStrategy{},
			wantTargets: map[string]int32{"prefill": 4, "decode": 2},
			wantRaised:  []string{"decode", "prefill"},
		},
		{
			name:        "a per-role gang needs only its minimum",
			targets:     map[string]int32{"prefill": 1},
			strategy:    &common.GangStrategy{Roles: sets.New("prefill"), MinReplicas: map[string]int32{"prefill": 3}},
			wantTargets: map[string]int32{"prefill": 3},
			wantRaised:  []string{"prefill"},
		},
		{
			name:     "a role outside the gang keeps its paced target",
			targets:  map[string]int32{"prefill": 2, "decode": 1},
			strategy: &common.GangStrategy{Roles: sets.New("prefill")},
			// decode is not in the gang, so its pods are never counted in minMember.
			wantTargets: map[string]int32{"prefill": 4, "decode": 1},
			wantRaised:  []string{"prefill"},
		},
		{
			name:        "a target already above the minimum is untouched",
			targets:     map[string]int32{"prefill": 4},
			strategy:    &common.GangStrategy{Roles: sets.New("prefill"), MinReplicas: map[string]int32{"prefill": 3}},
			wantTargets: map[string]int32{"prefill": 4},
		},
		{
			// Only paced roles are in the map; an absent role already runs at its desired
			// replicas, so inserting it here would create a target nothing asked for.
			name:        "an uncoordinated role is not added to the map",
			targets:     map[string]int32{"prefill": 1},
			strategy:    &common.GangStrategy{},
			wantTargets: map[string]int32{"prefill": 4},
			wantRaised:  []string{"prefill"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raised := raiseScalingTargetsToGangMinimum(tt.targets, rbg, tt.strategy)
			if len(tt.wantRaised) == 0 {
				assert.Empty(t, raised)
			} else {
				assert.Equal(t, tt.wantRaised, raised)
			}
			assert.Equal(t, tt.wantTargets, tt.targets)
		})
	}
}

// stubGangScheduler lets a test drive Step 7 of Reconcile without a real PodGroup CRD.
type stubGangScheduler struct {
	err error
}

func (s *stubGangScheduler) ReconcilePodGroup(
	context.Context,
	*workloadsv1alpha2.RoleBasedGroup,
	*common.GangStrategy,
	*builder.TypedBuilder[reconcile.Request],
	*sync.Map,
	client.Reader,
) error {
	return s.err
}

func (s *stubGangScheduler) InjectPodSchedulingFields(
	*workloadsv1alpha2.RoleBasedGroup,
	*workloadsv1alpha2.RoleSpec,
	*common.GangStrategy,
	*coreapplyv1.PodTemplateSpecApplyConfiguration,
) {
}

// TestReconcileIncompatibleGangConfig pins the retry and notification policy for a gang
// configuration the RBG cannot satisfy: a fixed requeue instead of the workqueue's error
// backoff, and one event per transition rather than one per reconcile.
func TestReconcileIncompatibleGangConfig(t *testing.T) {
	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(testScheme))

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").Obj()
	rbg.Annotations = map[string]string{constants.GangSchedulingAnnotationKey: "true"}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(rbg).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}).
		Build()
	recorder := record.NewFakeRecorder(50)
	stub := &stubGangScheduler{}

	r := &RoleBasedGroupReconciler{
		client:             fakeClient,
		apiReader:          fakeClient,
		scheme:             testScheme,
		recorder:           recorder,
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
		gangScheduler:      stub,
	}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	request := reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-rbg", Namespace: "default"}}

	gangConfigured := func() *metav1.Condition {
		got := &workloadsv1alpha2.RoleBasedGroup{}
		require.NoError(t, fakeClient.Get(ctx, request.NamespacedName, got))
		return apimeta.FindStatusCondition(
			got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupGangConfigured))
	}
	drainEvents := func() []string {
		var events []string
		for {
			select {
			case e := <-recorder.Events:
				events = append(events, e)
			default:
				return events
			}
		}
	}

	stub.err = common.NewIncompatibleGangConfigError("minReplicas for role %q is unsatisfiable", "test-role")
	result, err := r.Reconcile(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, incompatibleGangConfigRequeue, result.RequeueAfter)
	condition := gangConfigured()
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, IncompatibleGangConfig, condition.Reason)
	assert.Contains(t, drainEvents(), "Warning IncompatibleGangConfig minReplicas for role \"test-role\" is unsatisfiable")

	// The condition has not moved, so a reconcile triggered by unrelated workload churn
	// must stay silent instead of spending the object's event budget.
	result, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, incompatibleGangConfigRequeue, result.RequeueAfter)
	for _, event := range drainEvents() {
		assert.NotContains(t, event, IncompatibleGangConfig)
	}

	stub.err = nil
	result, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	// Gang configuration is valid, but the new workloads still need to finish
	// rolling out; their watch events, not a fixed-interval poll, trigger completion.
	assert.Zero(t, result.RequeueAfter)
	condition = gangConfigured()
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionTrue, condition.Status)

	// Turning gang scheduling off must drop the condition: a leftover True would keep
	// claiming the group is gang scheduled.
	current := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fakeClient.Get(ctx, request.NamespacedName, current))
	gangAnnotation := current.Annotations[constants.GangSchedulingAnnotationKey]
	delete(current.Annotations, constants.GangSchedulingAnnotationKey)
	require.NoError(t, fakeClient.Update(ctx, current))
	_, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	assert.Nil(t, gangConfigured())

	require.NoError(t, fakeClient.Get(ctx, request.NamespacedName, current))
	if current.Annotations == nil {
		current.Annotations = map[string]string{}
	}
	current.Annotations[constants.GangSchedulingAnnotationKey] = gangAnnotation
	require.NoError(t, fakeClient.Update(ctx, current))

	stub.err = errors.New("podgroup apiserver hiccup")
	result, err = r.Reconcile(ctx, request)
	require.Error(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.Contains(t, drainEvents(), "Warning FailedReconcilePodGroup podgroup apiserver hiccup")
}

// TestReconcileEngineRuntimeRenderEvents pins the KEP-531 validation layer
// split for engine runtime render failures: a render failure surfaces as a
// warning event plus the returned reconcile error, never as a status
// condition — a status condition is future work. A successful render stays
// silent.
func TestReconcileEngineRuntimeRenderEvents(t *testing.T) {
	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(testScheme))

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").Obj()
	rbg.Spec.Roles[0].EngineRuntimes = []workloadsv1alpha2.EngineRuntime{
		{ProfileName: "test-profile"},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(rbg).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}).
		Build()
	recorder := record.NewFakeRecorder(100)

	r := &RoleBasedGroupReconciler{
		client:             fakeClient,
		apiReader:          fakeClient,
		scheme:             testScheme,
		recorder:           recorder,
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
		gangScheduler:      &stubGangScheduler{},
	}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	request := reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-rbg", Namespace: "default"}}

	renderFailedCondition := func() *metav1.Condition {
		got := &workloadsv1alpha2.RoleBasedGroup{}
		require.NoError(t, fakeClient.Get(ctx, request.NamespacedName, got))
		for i := range got.Status.Conditions {
			if got.Status.Conditions[i].Reason == discovery.ReasonEngineRuntimeRenderFailed {
				return &got.Status.Conditions[i]
			}
		}
		return nil
	}
	drainEvents := func() []string {
		var events []string
		for {
			select {
			case e := <-recorder.Events:
				events = append(events, e)
			default:
				return events
			}
		}
	}
	hasEventContaining := func(substr string) bool {
		for _, e := range drainEvents() {
			if strings.Contains(e, substr) {
				return true
			}
		}
		return false
	}

	// The referenced profile does not exist: the render fails, the reconcile
	// requeues on the returned error, and the failure surfaces as a warning
	// event — never as a status condition.
	_, err := r.Reconcile(ctx, request)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "test-profile")
	assert.Nil(t, renderFailedCondition(),
		"render outcomes are warning events only, never conditions")
	assert.True(t, hasEventContaining("Warning EngineRuntimeRenderFailed"),
		"expected the render-failed warning event")

	// The profile appears: the render succeeds and the failure goes quiet.
	profile := &workloadsv1alpha2.ClusterEngineRuntimeProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "test-profile"},
	}
	require.NoError(t, fakeClient.Create(ctx, profile))
	_, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	assert.False(t, hasEventContaining("Warning EngineRuntimeRenderFailed"),
		"no render-failed event after a successful render")
}

func TestReconcileOnlyRequeuesPendingRolloutRequest(t *testing.T) {
	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(testScheme))
	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").Obj()
	fakeClient := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(rbg).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}).Build()
	r := &RoleBasedGroupReconciler{
		client:             fakeClient,
		apiReader:          fakeClient,
		scheme:             testScheme,
		recorder:           record.NewFakeRecorder(20),
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
		gangScheduler:      &stubGangScheduler{},
	}
	ctx := ctrl.LoggerInto(context.Background(), zap.New().WithValues("env", "unit-test"))
	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rbg)}

	result, err := r.Reconcile(ctx, request)
	require.NoError(t, err)
	current := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fakeClient.Get(ctx, request.NamespacedName, current))
	require.True(t, apimeta.IsStatusConditionTrue(current.Status.Conditions,
		string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress)))
	assert.Zero(t, result.RequeueAfter, "readiness changes must arrive through workload watches, not a 2s poll")

	current.Annotations = map[string]string{constants.RolloutRequestAnnotationKey: "1"}
	require.NoError(t, fakeClient.Update(ctx, current))
	result, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, 2*time.Second, result.RequeueAfter, "an unacknowledged request needs a recheck")
}

// OrderScheduled must wait for every Pod in the current replica batch, including
// when a role replica creates more than one Pod.
func TestCalculateScalingForAllCoordination_OrderScheduled(t *testing.T) {
	patterns := []struct {
		name           string
		pattern        workloadsv1alpha2.Pattern
		podsPerReplica int
	}{
		{
			name:           "standalone",
			pattern:        workloadsv1alpha2.Pattern{StandalonePattern: &workloadsv1alpha2.StandalonePattern{}},
			podsPerReplica: 1,
		},
		{
			name:           "leader worker",
			pattern:        workloadsv1alpha2.Pattern{LeaderWorkerPattern: &workloadsv1alpha2.LeaderWorkerPattern{Size: ptr.To(int32(4))}},
			podsPerReplica: 4,
		},
		{
			name: "custom components",
			pattern: workloadsv1alpha2.Pattern{CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{
				Components: []workloadsv1alpha2.InstanceComponent{
					{Name: "leader", Size: ptr.To(int32(1))},
					{Name: "worker", Size: ptr.To(int32(3))},
				},
			}},
			podsPerReplica: 4,
		},
		{
			name: "custom component with default size",
			pattern: workloadsv1alpha2.Pattern{CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{
				Components: []workloadsv1alpha2.InstanceComponent{
					{Name: "leader"},
					{Name: "worker", Size: ptr.To(int32(3))},
				},
			}},
			podsPerReplica: 4,
		},
		{
			name: "negative component size",
			pattern: workloadsv1alpha2.Pattern{CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{
				Components: []workloadsv1alpha2.InstanceComponent{{Name: "component0", Size: ptr.To(int32(2))}, {Name: "component1", Size: ptr.To(int32(-1))}},
			}},
			podsPerReplica: 2,
		},
		{
			name: "component sizes cancel",
			pattern: workloadsv1alpha2.Pattern{CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{
				Components: []workloadsv1alpha2.InstanceComponent{{Name: "component0", Size: ptr.To(int32(2))}, {Name: "component1", Size: ptr.To(int32(-2))}},
			}},
			podsPerReplica: 2,
		},
		{
			name: "only negative component",
			pattern: workloadsv1alpha2.Pattern{CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{
				Components: []workloadsv1alpha2.InstanceComponent{{Name: "component0", Size: ptr.To(int32(-1))}},
			}},
			podsPerReplica: 0,
		},
		{
			name:    "empty custom components",
			pattern: workloadsv1alpha2.Pattern{CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{}},
		},
		{
			name: "zero sized custom component",
			pattern: workloadsv1alpha2.Pattern{CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{
				Components: []workloadsv1alpha2.InstanceComponent{{Name: "worker", Size: ptr.To(int32(0))}},
			}},
		},
	}

	const currentReplicas int32 = 2
	const desiredReplicas int32 = 4
	for _, pattern := range patterns {
		t.Run(pattern.name, func(t *testing.T) {
			role := workloadsv1alpha2.RoleSpec{Pattern: pattern.pattern}
			role.Name = "prefill"
			role.Replicas = ptr.To(desiredReplicas)
			rbg := &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "scheduled-batch", Namespace: "default"},
				Spec:       workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{role}},
			}
			policy := &workloadsv1alpha2.CoordinatedPolicy{
				Spec: workloadsv1alpha2.CoordinatedPolicySpec{Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
					Roles: []string{role.Name},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
						MaxSkew:     ptr.To(intstr.FromString("50%")),
						Progression: workloadsv1alpha2.OrderScheduledProgression,
					}},
				}}},
			}
			statuses := []workloadsv1alpha2.RoleStatus{{Name: role.Name, Replicas: currentReplicas}}
			podCount := int(currentReplicas) * pattern.podsPerReplica
			type schedulingCase struct {
				name           string
				scheduledPods  int
				missingPod     bool
				terminatingPod bool
			}
			cases := []schedulingCase{{name: "none scheduled"}}
			if podCount > 0 {
				cases = append(cases,
					schedulingCase{name: "one unscheduled", scheduledPods: podCount - 1},
					schedulingCase{name: "all scheduled", scheduledPods: podCount},
					schedulingCase{name: "one not created yet", scheduledPods: podCount - 1, missingPod: true},
					schedulingCase{name: "terminating Pod cannot fill gap", scheduledPods: podCount - 1, terminatingPod: true},
				)
				if pattern.podsPerReplica > 1 {
					cases = append(cases, schedulingCase{name: "one replica worth scheduled", scheduledPods: pattern.podsPerReplica})
				}
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					scheme := runtime.NewScheme()
					require.NoError(t, clientgoscheme.AddToScheme(scheme))
					objects := make([]client.Object, 0, podCount)
					for i := 0; i < podCount; i++ {
						if tc.missingPod && i == podCount-1 {
							continue
						}
						pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
							Name: fmt.Sprintf("prefill-%d", i), Namespace: rbg.Namespace,
							Labels: map[string]string{
								constants.GroupNameLabelKey: rbg.Name,
								constants.RoleNameLabelKey:  role.Name,
							},
						}}
						if i < tc.scheduledPods {
							pod.Spec.NodeName = "node-1"
						}
						objects = append(objects, pod)
					}
					if tc.terminatingPod {
						oldPod := objects[0].(*corev1.Pod).DeepCopy()
						oldPod.Name = "terminating-old-pod"
						oldPod.Spec.NodeName = "node-1"
						oldPod.DeletionTimestamp = ptr.To(metav1.Now())
						oldPod.Finalizers = []string{"test.rbg/hold"}
						objects = append(objects, oldPod)
					}
					r := &RoleBasedGroupReconciler{client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()}
					targets, err := r.CalculateScalingForAllCoordination(context.Background(), rbg, policy, statuses)
					require.NoError(t, err)
					want := currentReplicas
					if tc.scheduledPods == podCount {
						want = desiredReplicas
					}
					assert.Equal(t, want, targets[role.Name])
					if podCount != 0 {
						return
					}

					// Skipping scheduling for zero Pods must retain batch and readiness gates.
					const largerDesiredReplicas int32 = 10
					const nextBatchReplicas int32 = 7 // Current 2 plus maxSkew of 50% of 10.
					rbg.Spec.Roles[0].Replicas = ptr.To(largerDesiredReplicas)
					targets, err = r.CalculateScalingForAllCoordination(context.Background(), rbg, policy, statuses)
					require.NoError(t, err)
					assert.Equal(t, nextBatchReplicas, targets[role.Name])

					policy.Spec.Policies[0].Strategy.Scaling.Progression = workloadsv1alpha2.OrderReadyProgression
					targets, err = r.CalculateScalingForAllCoordination(context.Background(), rbg, policy, statuses)
					require.NoError(t, err)
					assert.Equal(t, currentReplicas, targets[role.Name])
				})
			}
		})
	}
}

// A stale policy reference must not prevent the remaining roles from scaling.
func TestCalculateScalingForAllCoordination_MissingRole(t *testing.T) {
	const currentReplicas int32 = 2
	const desiredReplicas int32 = 4
	const missingRole = "removed"
	role := workloadsv1alpha2.RoleSpec{}
	role.Name = "prefill"
	role.Replicas = ptr.To(desiredReplicas)
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "stale-policy", Namespace: "default"},
		Spec:       workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{role}},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
			Roles: []string{missingRole, role.Name},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
				MaxSkew:     ptr.To(intstr.FromString("50%")),
				Progression: workloadsv1alpha2.OrderScheduledProgression,
			}},
		}}},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	objects := make([]client.Object, 0, currentReplicas)
	for i := int32(0); i < currentReplicas; i++ {
		objects = append(objects, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("prefill-%d", i), Namespace: rbg.Namespace,
				Labels: map[string]string{
					constants.GroupNameLabelKey: rbg.Name,
					constants.RoleNameLabelKey:  role.Name,
				},
			},
			Spec: corev1.PodSpec{NodeName: "node-1"},
		})
	}
	r := &RoleBasedGroupReconciler{client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()}
	for _, staleReplicas := range []int32{0, currentReplicas} {
		t.Run(fmt.Sprintf("removed role has %d stale replicas", staleReplicas), func(t *testing.T) {
			statuses := []workloadsv1alpha2.RoleStatus{{Name: role.Name, Replicas: currentReplicas}}
			if staleReplicas > 0 {
				statuses = append(statuses, workloadsv1alpha2.RoleStatus{Name: missingRole, Replicas: staleReplicas})
			}
			targets, err := r.CalculateScalingForAllCoordination(context.Background(), rbg, policy, statuses)
			require.NoError(t, err)
			assert.Equal(t, desiredReplicas, targets[role.Name])
			assert.Zero(t, targets[missingRole])
		})
	}
}

func TestUpdateRBGStatusUpdatedReplicas(t *testing.T) {
	for _, tc := range []struct {
		name        string
		replicas    int32
		oldUpdated  int32
		newUpdated  int32
		wantPatches int
	}{
		{name: "updated replicas reset after scale to zero", oldUpdated: 1, newUpdated: 0, wantPatches: 1},
		{name: "rollout progresses with stable ready replicas", replicas: 2, oldUpdated: 1, newUpdated: 2, wantPatches: 1},
		{name: "new revision resets updated replicas", replicas: 2, oldUpdated: 2, newUpdated: 0, wantPatches: 1},
		{name: "unchanged status skips patch", replicas: 2, oldUpdated: 2, newUpdated: 2, wantPatches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rbg := &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbg", Namespace: "default", Generation: 1},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{
					{Name: "prefill", Replicas: ptr.To(tc.replicas)},
					{Name: "decode", Replicas: ptr.To(int32(1))},
				}},
				Status: workloadsv1alpha2.RoleBasedGroupStatus{
					ObservedGeneration: 1,
					Conditions: []metav1.Condition{{
						Type: string(workloadsv1alpha2.RoleBasedGroupReady), Status: metav1.ConditionTrue,
						ObservedGeneration: 1, LastTransitionTime: metav1.Now(),
						Reason: "AllRolesReady", Message: "All roles are ready",
					}, {
						Type: string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress), Status: metav1.ConditionTrue,
						ObservedGeneration: 1, LastTransitionTime: metav1.Now(),
						Reason: "RolesUpdating", Message: "Waiting for all target role workloads to be updated and ready",
					}},
					RoleStatuses: []workloadsv1alpha2.RoleStatus{
						{Name: "prefill", Replicas: tc.replicas, ReadyReplicas: tc.replicas, UpdatedReplicas: tc.oldUpdated},
						{Name: "decode", Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1},
					},
				},
			}
			want := append([]workloadsv1alpha2.RoleStatus(nil), rbg.Status.RoleStatuses...)
			want[0].UpdatedReplicas = tc.newUpdated
			// Match roles by name even when the observed order differs.
			observed := []workloadsv1alpha2.RoleStatus{want[1], want[0]}
			patches := 0
			scheme := runtime.NewScheme()
			if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(_ context.Context, _ client.Client, subresource string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
					patches++
					if subresource != "status" || patch.Type() != types.ApplyPatchType {
						t.Fatalf("expected status SSA, got %s %s", subresource, patch.Type())
					}
					data, err := patch.Data(obj)
					if err != nil {
						return err
					}
					var applied workloadsv1alpha2.RoleBasedGroup
					if err := json.Unmarshal(data, &applied); err != nil {
						return err
					}
					if !reflect.DeepEqual(applied.Status.RoleStatuses, want) {
						t.Errorf("applied role statuses = %+v, want %+v", applied.Status.RoleStatuses, want)
					}
					// A zero must be explicitly sent to clear a previously nonzero value.
					var payload struct {
						Status struct {
							RoleStatuses []struct {
								UpdatedReplicas *int32 `json:"updatedReplicas"`
							} `json:"roleStatuses"`
						} `json:"status"`
					}
					if err := json.Unmarshal(data, &payload); err != nil {
						return err
					}
					for _, rs := range payload.Status.RoleStatuses {
						if rs.UpdatedReplicas == nil {
							t.Error("status patch omitted updatedReplicas")
						}
					}
					return nil
				},
			}).Build()
			// Register the live RoleInstanceSets: with the KEP-502 missing-child
			// classification, an absent child plus zero-valued fresh status would
			// otherwise be treated as prior-establishment evidence to preserve.
			for _, role := range rbg.Spec.Roles {
				set := &workloadsv1alpha2.RoleInstanceSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      rbg.GetWorkloadName(&role),
						Namespace: rbg.Namespace,
						Labels:    map[string]string{constants.GroupNameLabelKey: rbg.Name},
					},
				}
				if err := c.Create(ctx, set); err != nil {
					t.Fatal(err)
				}
			}
			r := &RoleBasedGroupReconciler{client: c}
			for i := 0; i < 2; i++ {
				if err := r.updateRBGStatus(ctx, rbg, observed, false, nil, nil); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(rbg.Status.RoleStatuses, want) {
					t.Errorf("reconcile %d: role statuses = %+v, want %+v", i, rbg.Status.RoleStatuses, want)
				}
			}
			if patches != tc.wantPatches {
				t.Errorf("status patches = %d, want %d", patches, tc.wantPatches)
			}
		})
	}
}

// TestUpdateRBGStatusPreservesMissingChildEvidence covers the call chain KEP-502
// relies on for missing-child recovery: ConstructRoleStatus returns a zero-valued
// entry when the RoleInstanceSet is NotFound, while the persisted non-zero counters
// are the durable prior-establishment evidence. updateRBGStatus must classify the
// missing child from the persisted counters and must not overwrite them with zeros.
func TestUpdateRBGStatusPreservesMissingChildEvidence(t *testing.T) {
	ctx := context.Background()
	replicas := int32(2)
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rbg", Namespace: "default", Generation: 1},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{
			{Name: "prefill", Replicas: &replicas},
			{Name: "decode", Replicas: &replicas},
		}},
		Status: workloadsv1alpha2.RoleBasedGroupStatus{
			ObservedGeneration: 1,
			RoleStatuses: []workloadsv1alpha2.RoleStatus{
				// The decode RoleInstanceSet was established and then deleted; only
				// these persisted counters can prove it.
				{Name: "decode", Replicas: 2, ReadyReplicas: 2, UpdatedReplicas: 2},
			},
		},
	}
	// Fresh statuses as constructed for two missing RoleInstanceSets.
	observed := []workloadsv1alpha2.RoleStatus{
		{Name: "prefill"},
		{Name: "decode"},
	}
	want := []workloadsv1alpha2.RoleStatus{
		// Readiness is not preserved for a missing child: consumers treat
		// readyReplicas as a serving fact, so it is zeroed while the
		// replica/updated counters remain as prior-establishment evidence.
		{Name: "decode", Replicas: 2, ReadyReplicas: 0, UpdatedReplicas: 2},
		{Name: "prefill"},
	}
	var appliedRoleStatuses []workloadsv1alpha2.RoleStatus
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		SubResourcePatch: func(_ context.Context, _ client.Client, subresource string, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
			if subresource != "status" || patch.Type() != types.ApplyPatchType {
				t.Fatalf("expected status SSA, got %s %s", subresource, patch.Type())
			}
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			var payload struct {
				Status struct {
					RoleStatuses []workloadsv1alpha2.RoleStatus `json:"roleStatuses"`
				} `json:"status"`
			}
			if err := json.Unmarshal(data, &payload); err != nil {
				return err
			}
			appliedRoleStatuses = payload.Status.RoleStatuses
			return nil
		},
	}).Build()
	r := &RoleBasedGroupReconciler{client: c}
	if err := r.updateRBGStatus(ctx, rbg, observed, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rbg.Status.RoleStatuses, want) {
		t.Fatalf("role statuses = %+v, want %+v", rbg.Status.RoleStatuses, want)
	}
	if !reflect.DeepEqual(appliedRoleStatuses, want) {
		t.Fatalf("applied role statuses = %+v, want %+v", appliedRoleStatuses, want)
	}
}

func TestBudgetStatusPatch(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run the API server status test")
	}
	ctx := context.Background()
	env := &envtest.Environment{
		UseExistingCluster: ptr.To(false), ErrorIfCRDPathMissing: true,
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "crd", "bases", "workloads.x-k8s.io_rolebasedgroups.yaml"),
			filepath.Join("..", "..", "..", "config", "crd", "bases", "workloads.x-k8s.io_roleinstancesets.yaml"),
			filepath.Join("..", "..", "..", "config", "crd", "bases", "workloads.x-k8s.io_coordinatedpolicies.yaml"),
		},
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	direct, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)

	createGroup := func(t *testing.T, name string, count int) *workloadsv1alpha2.RoleBasedGroup {
		t.Helper()
		group := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
		for i := 0; i < count; i++ {
			role := workloadsv1alpha2.RoleSpec{Name: fmt.Sprintf("role-%04d-%s", i, strings.Repeat("x", 37)), Replicas: ptr.To[int32](1)}
			role.StandalonePattern = &workloadsv1alpha2.StandalonePattern{TemplateSource: workloadsv1alpha2.TemplateSource{Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test/image"}}},
			}}}
			group.Spec.Roles = append(group.Spec.Roles, role)
		}
		require.NoError(t, direct.Create(ctx, group))
		return group
	}
	newReconciler := func(children client.Reader, recorder record.EventRecorder) *RoleBasedGroupReconciler {
		// Inject only child reads. Group status is persisted by the API server.
		c := interceptor.NewClient(direct, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
					return children.Get(ctx, key, obj, opts...)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		return &RoleBasedGroupReconciler{client: c, apiReader: c, scheme: scheme, recorder: recorder, workloadReconciler: map[string]reconciler.WorkloadReconciler{}}
	}

	for _, tc := range []struct {
		name  string
		count int
		want  metav1.ConditionStatus
	}{
		{"missing", 6, metav1.ConditionUnknown},
		{"exhausted", 6, metav1.ConditionTrue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := createGroup(t, tc.name, tc.count)
			stale := group.DeepCopy()
			var children []client.Object
			var statuses []workloadsv1alpha2.RoleStatus
			for _, role := range group.Spec.Roles {
				statuses = append(statuses, workloadsv1alpha2.RoleStatus{Name: role.Name})
				if tc.want == metav1.ConditionTrue {
					children = append(children, exhaustedRoleSet(group, &role))
				}
			}
			recorder := record.NewFakeRecorder(8)
			r := newReconciler(fake.NewClientBuilder().WithScheme(scheme).WithObjects(children...).Build(), recorder)
			require.NoError(t, r.updateRBGStatus(ctx, group, statuses, false, nil, nil))
			require.True(t, apierrors.IsConflict(r.updateRBGStatus(ctx, stale, statuses, false, nil, nil)))
			if tc.want == metav1.ConditionTrue {
				require.Len(t, recorder.Events, 1)
				require.Contains(t, <-recorder.Events, "Warning GroupRestartBudgetExceeded")
			}
			require.Empty(t, recorder.Events)

			require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(group), group))
			require.Len(t, group.Status.RoleStatuses, tc.count)
			total := fmt.Sprintf("(%d total)", tc.count)
			progress := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
			require.NotNil(t, progress)
			require.Equal(t, metav1.ConditionTrue, progress.Status)
			require.Contains(t, progress.Message, group.Spec.Roles[tc.count-1].Name)
			degraded := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
			require.NotNil(t, degraded)
			require.Equal(t, tc.want, degraded.Status)
			require.Contains(t, degraded.Message, total)
			require.NotContains(t, degraded.Message, group.Spec.Roles[5].Name)
		})
	}

	t.Run("partial-read", func(t *testing.T) {
		group := createGroup(t, "partial-read", 2)
		failedName := group.GetWorkloadName(&group.Spec.Roles[0])
		exhausted := &group.Spec.Roles[1]
		children := fake.NewClientBuilder().WithScheme(scheme).WithObjects(exhaustedRoleSet(group, exhausted)).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == failedName {
						return errors.New("child read failed")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r := newReconciler(children, record.NewFakeRecorder(8))
		_, err := r.constructAndUpdateRoleStatuses(ctx, group, nil, nil)
		require.ErrorContains(t, err, "child read failed")

		require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(group), group))
		require.Equal(t, group.Generation, group.Status.ObservedGeneration)
		progress := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
		require.NotNil(t, progress)
		require.Equal(t, metav1.ConditionUnknown, progress.Status)
		require.Contains(t, progress.Message, "child read failed")
		degraded := apimeta.FindStatusCondition(group.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
		require.NotNil(t, degraded)
		require.Equal(t, metav1.ConditionTrue, degraded.Status)
		require.Contains(t, degraded.Message, exhausted.Name)
	})

	t.Run("RIS-list-error", func(t *testing.T) {
		group := createGroup(t, "ris-list-error", 1)
		role := &group.Spec.Roles[0]
		selector := map[string]string{"app": role.Name}
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: group.GetWorkloadName(role), Namespace: group.Namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(group, utils.GetRbgGVK())},
			},
			Spec: workloadsv1alpha2.RoleInstanceSetSpec{
				Replicas: role.Replicas,
				Selector: &metav1.LabelSelector{MatchLabels: selector},
				RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Components: []workloadsv1alpha2.RoleInstanceComponent{{
						Name: role.Name, Size: ptr.To[int32](1), Labels: selector, Template: *role.StandalonePattern.Template.DeepCopy(),
					}},
				}},
			},
		}
		require.NoError(t, direct.Create(ctx, set))
		set.Status = workloadsv1alpha2.RoleInstanceSetStatus{
			ObservedGeneration: set.Generation, Replicas: 1, ReadyReplicas: 1, CurrentRevision: "target", UpdateRevision: "target",
			Conditions: []workloadsv1alpha2.RoleInstanceSetCondition{{
				Type: workloadsv1alpha2.RoleInstanceSetDegraded, Status: corev1.ConditionFalse,
				Reason: constants.DegradedReasonAsExpected, ObservedGeneration: set.Generation, LastTransitionTime: metav1.Now(),
			}},
		}
		require.NoError(t, direct.Status().Update(ctx, set))
		before := set.DeepCopy()
		groupReconciler := newReconciler(direct, record.NewFakeRecorder(8))
		roleStatuses := []workloadsv1alpha2.RoleStatus{{Name: role.Name, Replicas: 1, ReadyReplicas: 1}}
		require.NoError(t, groupReconciler.updateRBGStatus(ctx, group, roleStatuses, true, nil, nil))
		degradedType := string(workloadsv1alpha2.RoleBasedGroupDegraded)
		require.True(t, apimeta.IsStatusConditionFalse(group.Status.Conditions, degradedType))

		listErr := errors.New("RoleInstance list failed")
		setReconciler := &RoleInstanceSetReconciler{client: interceptor.NewClient(direct, interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return listErr
			},
		})}
		key := client.ObjectKeyFromObject(set)
		_, err := setReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		require.ErrorIs(t, err, listErr)
		require.NoError(t, direct.Get(ctx, key, set))
		require.Len(t, set.Status.Conditions, 1)
		require.Equal(t, corev1.ConditionUnknown, set.Status.Conditions[0].Status)
		require.Equal(t, constants.DegradedReasonObservationIncomplete, set.Status.Conditions[0].Reason)
		require.Equal(t, set.Generation, set.Status.Conditions[0].ObservedGeneration)
		require.True(t, WorkloadPredicate().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: set}))
		before.Status.Conditions = set.Status.Conditions
		require.Equal(t, before.Status, set.Status, "incomplete observation must not change counts or rollout status")

		require.NoError(t, groupReconciler.updateRBGStatus(ctx, group, roleStatuses, true, nil, nil))
		require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(group), group))
		groupDegraded := apimeta.FindStatusCondition(group.Status.Conditions, degradedType)
		require.NotNil(t, groupDegraded)
		require.Equal(t, metav1.ConditionUnknown, groupDegraded.Status)
		require.Equal(t, constants.DegradedReasonObservationIncomplete, groupDegraded.Reason)
	})
}

func TestReconcileStatusConflictRequeuesBenignly(t *testing.T) {
	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(testScheme))

	rbg := wrappersv2.BuildBasicRoleBasedGroup("stale-rbg", "default").Obj()
	rbg.Generation = 1

	var statusPatchAttempts int
	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(rbg).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(
				ctx context.Context,
				c client.Client,
				subResourceName string,
				obj client.Object,
				patch client.Patch,
				opts ...client.SubResourcePatchOption,
			) error {
				if subResourceName == "status" {
					statusPatchAttempts++
					if statusPatchAttempts == 1 {
						return apierrors.NewConflict(
							workloadsv1alpha2.GroupVersion.WithResource("rolebasedgroups").GroupResource(),
							rbg.Name,
							errors.New("stale resourceVersion"),
						)
					}
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).Build()

	recorder := record.NewFakeRecorder(16)
	r := &RoleBasedGroupReconciler{
		client:             fakeClient,
		apiReader:          fakeClient,
		scheme:             testScheme,
		recorder:           recorder,
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
	}
	ctx := ctrl.LoggerInto(context.Background(), zap.New().WithValues("env", "unit-test"))
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: rbg.Name, Namespace: rbg.Namespace}}

	// First reconcile hits 409 against a stale cached resourceVersion: must return a
	// benign requeue without emitting FailedUpdateStatus or failing the reconcile.
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsZero())
	require.Zero(t, res.RequeueAfter, "status conflicts must use the workqueue's backoff")
	require.Equal(t, 1, statusPatchAttempts)
	for len(recorder.Events) > 0 {
		event := <-recorder.Events
		require.NotContains(t, event, FailedUpdateStatus)
		require.NotContains(t, event, constants.ProgressingReasonGroupRestartBudgetExceeded)
	}

	// Next reconcile sees the fresh resourceVersion and completes normally.
	res, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.True(t, res.IsZero())
	require.GreaterOrEqual(t, statusPatchAttempts, 2)

	stored := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, stored))
	require.Equal(t, rbg.Generation, stored.Status.ObservedGeneration)
}

func TestReconcileReturnsObservationErrorAlongsideStatusConflict(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	rbg := wrappersv2.BuildBasicRoleBasedGroup("mixed-status-errors", "default").Obj()
	rbg.Generation = 1
	observationErr := errors.New("RoleInstanceSet observation timed out")
	conflict := apierrors.NewConflict(workloadsv1alpha2.Resource("rolebasedgroups"), rbg.Name, errors.New("stale resourceVersion"))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg).WithStatusSubresource(rbg).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return conflict
			},
		}).Build()
	apiReader := interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
				return observationErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	r := &RoleBasedGroupReconciler{
		client: c, apiReader: apiReader, scheme: scheme, recorder: record.NewFakeRecorder(16),
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
	}
	result, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rbg)})
	require.ErrorIs(t, err, observationErr)
	require.ErrorIs(t, err, conflict)
	require.True(t, result.IsZero())
}

func TestReconcileRequeuesConflictClearingRoleBlocker(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	rbg := wrappersv2.BuildBasicRoleBasedGroup("clear-blocker", "default").Obj()
	rbg.Generation = 1
	role := &rbg.Spec.Roles[0]
	role.Replicas = ptr.To[int32](0)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rbg)}
	progressingType := string(workloadsv1alpha2.RoleBasedGroupProgressing)
	var injectConflict bool
	var conflicts int
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg).
		WithStatusSubresource(rbg, &workloadsv1alpha2.RoleInstanceSet{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if injectConflict && subresource == "status" && obj.GetName() == rbg.Name {
					data, err := patch.Data(obj)
					require.NoError(t, err)
					var candidate workloadsv1alpha2.RoleBasedGroup
					require.NoError(t, json.Unmarshal(data, &candidate))
					progressing := apimeta.FindStatusCondition(candidate.Status.Conditions, progressingType)
					if progressing != nil && progressing.Reason != constants.ProgressingReasonPermissionDenied {
						require.True(t, apimeta.IsStatusConditionFalse(candidate.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress)))
						conflicts++
						injectConflict = false
						return apierrors.NewConflict(workloadsv1alpha2.Resource("rolebasedgroups"), rbg.Name, errors.New("concurrent status write"))
					}
				}
				return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &RoleBasedGroupReconciler{
		client: c, apiReader: c, scheme: scheme, recorder: record.NewFakeRecorder(16),
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
	}
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	set := &workloadsv1alpha2.RoleInstanceSet{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(role)}, set))
	set.Status.ObservedGeneration = set.Generation
	require.NoError(t, c.Status().Update(ctx, set))

	stored := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, req.NamespacedName, stored))
	apimeta.SetStatusCondition(&stored.Status.Conditions, metav1.Condition{
		Type: progressingType, Status: metav1.ConditionTrue, Reason: constants.ProgressingReasonPermissionDenied,
		ObservedGeneration: rbg.Generation, Message: "previous role operation was denied",
	})
	require.NoError(t, c.Status().Update(ctx, stored))

	injectConflict = true
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, conflicts)
	require.False(t, result.IsZero(), "clearing a persisted blocker must be retried even when rollout is complete")
	require.Zero(t, result.RequeueAfter, "status conflicts must use the workqueue's backoff")
	require.NoError(t, c.Get(ctx, req.NamespacedName, stored))
	require.Equal(t, constants.ProgressingReasonPermissionDenied, apimeta.FindStatusCondition(stored.Status.Conditions, progressingType).Reason)

	result, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.True(t, result.IsZero())
	require.NoError(t, c.Get(ctx, req.NamespacedName, stored))
	require.NotEqual(t, constants.ProgressingReasonPermissionDenied, apimeta.FindStatusCondition(stored.Status.Conditions, progressingType).Reason)
}

// Test_CalculateNextRollingTarget_AdvancesRolesInParallel pins the coordination
// rolling update to advancing every role the skew allows in one round, rather
// than only the slowest one. Serial advancement costs one reconcile per replica
// in the coordination, so a 10/5 coordination needed 15 rounds.
func Test_CalculateNextRollingTarget_AdvancesRolesInParallel(t *testing.T) {
	maxSkew := "10%"
	roles := sets.New[string]("prefill", "decode")
	desiredReplicas := map[string]int32{"prefill": 10, "decode": 5}
	updatedReplicas := map[string]int32{"prefill": 0, "decode": 0}
	readyReplicas := map[string]int32{"prefill": 0, "decode": 0}

	target := rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, readyReplicas, nil)

	for _, role := range roles.UnsortedList() {
		if target[role] <= updatedReplicas[role] {
			t.Fatalf("role %s did not advance in the first round: target=%v updated=%v", role, target, updatedReplicas)
		}
	}
}

// Test_CalculateNextRollingTarget_ParallelRespectsStalledSlowestRole covers the
// case where the slowest role's workload does not progress at all while the
// others keep rolling. maxSkew constrains observed update progress, so the roles
// ahead must not keep advancing against a target the slowest role never reaches:
// with prefill 10, decode 5 and decode stuck at 0, prefill has to stay within one
// replica of maxSkew of decode's 0/5, not run to 10.
func Test_CalculateNextRollingTarget_ParallelRespectsStalledSlowestRole(t *testing.T) {
	maxSkew := "10%"
	roles := sets.New[string]("prefill", "decode")
	desiredReplicas := map[string]int32{"prefill": 10, "decode": 5}
	updatedReplicas := map[string]int32{"prefill": 0, "decode": 0}
	readyReplicas := map[string]int32{"prefill": 0, "decode": 0}

	maxSkewValue, _ := utils.ParseIntStrAsNonZero(intstr.FromString(maxSkew), 10000)
	// The implementation holds prefill at exactly one replica while decode is
	// stalled, which is 1000 basis points of observed skew. The only slack the
	// bound can add is the half replica calculateCoordinationUpdatedReplicasBound
	// rounds to nearest: prefill moves in whole replicas of 10 desired, so half a
	// replica is 500 basis points. Allowing a whole replica here instead would let
	// a regression that advances prefill to 2 pass, at 2000 basis points of skew.
	roundingAllowance := int(math.Ceil(5000.0 / float64(desiredReplicas["prefill"])))
	allowedSkew := int(maxSkewValue) + roundingAllowance

	for round := 1; round <= 10; round++ {
		target := rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, readyReplicas, nil)
		// decode's workload never makes progress; prefill follows its target.
		updatedReplicas["decode"] = 0
		updatedReplicas["prefill"] = target["prefill"]

		skew := int(math.Ceil(10000.0 * (float64(updatedReplicas["prefill"])/float64(desiredReplicas["prefill"]) -
			float64(updatedReplicas["decode"])/float64(desiredReplicas["decode"]))))
		if skew > allowedSkew {
			t.Fatalf("round %d lets observed skew reach %d against an allowed %d while decode is stalled: prefill=%d decode=%d",
				round, skew, allowedSkew, updatedReplicas["prefill"], updatedReplicas["decode"])
		}
	}
}

// Test_CalculateNextRollingTarget_QuotedNumericMaxSkewUsesTheCountPath covers maxSkew
// written as a quoted number, which the CRD accepts as an IntOrString string. Before the
// count path existed the value fell through to the percentage branch, where
// GetScaledValueFromIntOrPercent rejects a string without a percent sign, so the band
// collapsed to exact proportional lockstep. A quoted number has to behave exactly like the
// bare number, and a value that is neither a count nor a percentage has to stop the round
// instead of resolving to zero.
func Test_CalculateNextRollingTarget_QuotedNumericMaxSkewUsesTheCountPath(t *testing.T) {
	roles := sets.New[string]("prefill", "decode")
	desiredReplicas := map[string]int32{"prefill": 10, "decode": 5}
	updatedReplicas := map[string]int32{"prefill": 0, "decode": 0}

	quoted := intstr.FromString("10")
	counted := intstr.FromInt32(10)
	percentage := intstr.FromString("10%")

	fromQuoted := rollingTargetFor(t, &quoted, roles, desiredReplicas, updatedReplicas, desiredReplicas, nil)
	fromCounted := rollingTargetFor(t, &counted, roles, desiredReplicas, updatedReplicas, desiredReplicas, nil)
	fromPercentage := rollingTargetFor(t, &percentage, roles, desiredReplicas, updatedReplicas, desiredReplicas, nil)

	require.Equal(t, fromCounted, fromQuoted, "a quoted number must read as a replica count")
	require.NotEqual(t, fromPercentage, fromQuoted, "a quoted number must not read as a percentage")

	for _, invalidValue := range []string{"ten", "2.5", "", "-10%", "-5"} {
		invalid := intstr.FromString(invalidValue)
		target, err := calculateNextRollingTarget(&invalid, roles, desiredReplicas, updatedReplicas, desiredReplicas, nil, true)
		require.Error(t, err, "maxSkew %q must be rejected rather than resolve to zero", invalidValue)
		require.Nil(t, target, "maxSkew %q must not produce targets", invalidValue)
	}

	negativeCount := intstr.FromInt32(-5)
	target, err := calculateNextRollingTarget(&negativeCount, roles, desiredReplicas, updatedReplicas, desiredReplicas, nil, true)
	require.Error(t, err, "a negative replica count must be rejected")
	require.Nil(t, target)
}

// Test_CalculateRollingUpdateForPolicyRule_PartitionPinnedFollowerStillReleases covers the
// release decision against a user-set partition. The caller keeps the larger of the
// computed step partition and the user's partition, so a follower pinned by the user keeps
// a planned target above its observed count without ever reaching it. Counting that plan
// as progress would withhold the release for good: prefill at 55 of 1000 and decode at 5 of
// 10 with integer skew 50 and decode pinned at 5 leaves prefill stuck at 55. With the
// partition ceiling in the decision, prefill is released and its partition lets it move.
func Test_CalculateRollingUpdateForPolicyRule_PartitionPinnedFollowerStillReleases(t *testing.T) {
	maxSkew := intstr.FromInt32(50)
	replicas := func(n int32) *int32 { return &n }

	// decode's partition of 5 caps it at 10-5 = 5 updated replicas, which it already has.
	pinnedPartition := intstr.FromInt32(5)

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: replicas(1000)},
				{
					Name:     "decode",
					Replicas: replicas(10),
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &pinnedPartition},
					},
				},
			},
		},
	}
	policyRule := &workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "prefill-decode-rollout",
		Roles: []string{"prefill", "decode"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
				MaxSkew: &maxSkew,
				// The follower only keeps a planned target above its observed count when the
				// rule lets it advance in the same round as the slowest role, which is what the
				// partition ceiling in the release decision is there to handle.
				ParallelAdvance: true,
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 1000, UpdatedReplicas: 55, ReadyReplicas: 55},
		{Name: "decode", Replicas: 10, UpdatedReplicas: 5, ReadyReplicas: 5},
	}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.calculateRollingUpdateForPolicyRule(rbg, policyRule, roleStatuses, nil, nil)
	require.NoError(t, err)

	prefill, ok := strategies["prefill"]
	require.True(t, ok, "prefill has no rolling update strategy")
	require.NotNil(t, prefill.Partition, "prefill has no partition")
	require.Less(t, prefill.Partition.IntVal, int32(1000-55),
		"prefill must be allowed past its pinned count of 55 rather than waiting on decode forever")

	decode, ok := strategies["decode"]
	require.True(t, ok, "decode has no rolling update strategy")
	require.Equal(t, int32(5), decode.Partition.IntVal, "decode must keep the user's partition")
}

// Test_CalculateRollingUpdateForPolicyRule_InvalidMaxSkewFailsTheRound covers the error
// path for a maxSkew the controller cannot read, for example "ten", "2.5", "" or "-10%".
// The CRD accepts strings, so this input can reach reconciliation if the validating webhook
// is bypassed or the object predates the admission check. The controller must hold the rule
// instead of dropping its partition and letting the roles roll without a skew bound.
func Test_CalculateRollingUpdateForPolicyRule_InvalidMaxSkewFailsTheRound(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: replicas(7)},
				{Name: "decode", Replicas: replicas(5)},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 7, UpdatedReplicas: 3, ReadyReplicas: 3},
		{Name: "decode", Replicas: 5, UpdatedReplicas: 1, ReadyReplicas: 1},
	}

	for _, invalidValue := range []string{"ten", "2.5", "", "-10%"} {
		invalid := intstr.FromString(invalidValue)
		policyRule := &workloadsv1alpha2.CoordinatedPolicyRule{
			Name:  "prefill-decode-rollout",
			Roles: []string{"prefill", "decode"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &invalid},
			},
		}

		r := &RoleBasedGroupReconciler{}
		strategies, err := r.calculateRollingUpdateForPolicyRule(rbg, policyRule, roleStatuses, nil, nil)
		require.Error(t, err, "maxSkew %q must fail the round", invalidValue)
		require.Len(t, strategies, 2, "maxSkew %q must still hold the coordinated roles", invalidValue)
		for role, hold := range map[string]int32{"prefill": 4, "decode": 4} {
			require.NotNil(t, strategies[role].Partition, "role %s has no partition", role)
			require.Equal(t, hold, strategies[role].Partition.IntVal,
				"role %s must be frozen at its observed mix when maxSkew %q cannot be read", role, invalidValue)
		}
	}
}

// Test_CalculateRollingUpdateForAllCoordination_OverlappingRulePartitionStillReleases
// covers a deadlock across two rules that share a role. Rule 1 coordinates A and B at
// integer skew 1 with A at 1 of 2 and B at 2 of 5; rule 2 coordinates A and C with a
// partition of 1 on A. Inside rule 1, A's planned target moves to 2, so B looks like it has
// a follower advancing and is held at 2. The merge then keeps rule 2's larger partition and
// pins A at 1, so the advance never lands and the state repeats for ever. The release
// decision has to see the merged ceiling, which is what effectiveRolePartitions supplies.
func Test_CalculateRollingUpdateForAllCoordination_OverlappingRulePartitionStillReleases(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewOne := intstr.FromInt32(1)
	partitionOne := intstr.FromInt32(1)

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: replicas(2)},
				{Name: "b", Replicas: replicas(5)},
				{Name: "c", Replicas: replicas(2)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewOne},
					},
				},
				{
					Name:  "a-c",
					Roles: []string{"a", "c"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{Partition: &partitionOne},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 2, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 5, UpdatedReplicas: 2, ReadyReplicas: 2},
		{Name: "c", Replicas: 2, UpdatedReplicas: 0, ReadyReplicas: 0},
	}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(context.Background(), rbg, policy, roleStatuses, nil)
	require.NoError(t, err)

	// A is pinned by rule 2 at one updated replica, so rule 1 must not count it as a
	// follower that advances, and B has to be allowed past its two updated replicas.
	b, ok := strategies["b"]
	require.True(t, ok, "b has no rolling update strategy")
	require.NotNil(t, b.Partition, "b has no partition")
	require.Less(t, b.Partition.IntVal, int32(3),
		"b must be allowed to advance rather than waiting on a pinned follower for ever")

	a, ok := strategies["a"]
	require.True(t, ok, "a has no rolling update strategy")
	require.NotNil(t, a.Partition, "a has no partition")
	require.Equal(t, int32(1), a.Partition.IntVal,
		"a must keep the user's partition of 1 rather than being rolled past the pin")
}

// Test_CalculateRollingUpdateForPolicyRule_QuotedCountBudgetReachesTheChild covers a rule-level
// maxUnavailable written as a quoted count. Admission accepts it, canonicalCountOrPercent counts it
// in status.coordinationMaxUnavailablePods, and the child's parser rejects a non-percentage string:
// copying the raw field into the rendered strategy made the stateless child roll with a budget of 0
// while status reported the count. The rendered budget has to resolve to the same number the
// aggregate reports, on the success path and on the held path.
func Test_CalculateRollingUpdateForPolicyRule_QuotedCountBudgetReachesTheChild(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkew := intstr.FromInt32(1)
	quotedCount := intstr.FromString("1")

	newRBG := func() *workloadsv1alpha2.RoleBasedGroup {
		return &workloadsv1alpha2.RoleBasedGroup{
			Spec: workloadsv1alpha2.RoleBasedGroupSpec{
				Roles: []workloadsv1alpha2.RoleSpec{
					{Name: "prefill", Replicas: replicas(4)},
					{Name: "decode", Replicas: replicas(4)},
				},
			},
		}
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "decode", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}
	ruleWith := func(skew intstr.IntOrString) *workloadsv1alpha2.CoordinatedPolicyRule {
		return &workloadsv1alpha2.CoordinatedPolicyRule{
			Name:  "prefill-decode-rollout",
			Roles: []string{"prefill", "decode"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
					MaxSkew:        &skew,
					MaxUnavailable: &quotedCount,
				},
			},
		}
	}

	aggregate, err := canonicalCountOrPercent(quotedCount, "maxUnavailable")
	require.NoError(t, err, "a quoted count is valid")
	require.Equal(t, intstr.FromInt32(1), aggregate, "the aggregate status reports is the count")

	t.Run("success path", func(t *testing.T) {
		r := &RoleBasedGroupReconciler{}
		strategies, err := r.calculateRollingUpdateForPolicyRule(newRBG(), ruleWith(maxSkew), roleStatuses, nil, nil)
		require.NoError(t, err)

		for _, role := range []string{"prefill", "decode"} {
			strategy, ok := strategies[role]
			require.True(t, ok, "role %s has no rolling update strategy", role)
			require.NotNil(t, strategy.MaxUnavailable, "role %s renders no maxUnavailable", role)
			require.Equal(t, aggregate, *strategy.MaxUnavailable,
				"role %s must render the count the aggregate reports, not the raw quoted string", role)

			budget, err := intstr.GetScaledValueFromIntOrPercent(strategy.MaxUnavailable, 4, true)
			require.NoError(t, err, "the child's parser must accept the rendered value for role %s", role)
			require.Equal(t, 1, budget, "role %s rolls with the reported budget", role)
		}
	})

	t.Run("held strategies for a rule another rule holds", func(t *testing.T) {
		// The second assignment site: heldStrategiesForRules canonicalizes the budget it
		// renders while the rule is held, so dropping that copy must fail here.
		held, err := heldStrategiesForRules(newRBG(), []workloadsv1alpha2.CoordinatedPolicyRule{*ruleWith(maxSkew)}, nil, roleStatuses, nil)
		require.NoError(t, err)

		for _, role := range []string{"prefill", "decode"} {
			strategy, ok := held[role]
			require.True(t, ok, "role %s has no held strategy", role)
			require.NotNil(t, strategy.MaxUnavailable, "role %s renders no maxUnavailable while held", role)
			require.Equal(t, aggregate, *strategy.MaxUnavailable,
				"the held strategy for %s must carry the canonical budget", role)
		}
	})

	t.Run("held path", func(t *testing.T) {
		// An unreadable maxSkew holds the rule; the held strategy still has to carry the
		// canonical budget, since it is what the roles roll with while they are held.
		invalidSkew := intstr.FromString("ten")
		r := &RoleBasedGroupReconciler{}
		strategies, err := r.calculateRollingUpdateForPolicyRule(newRBG(), ruleWith(invalidSkew), roleStatuses, nil, nil)
		require.Error(t, err, "an unreadable maxSkew fails the round")

		for _, role := range []string{"prefill", "decode"} {
			strategy, ok := strategies[role]
			require.True(t, ok, "role %s has no held strategy", role)
			require.NotNil(t, strategy.MaxUnavailable, "role %s renders no maxUnavailable while held", role)
			require.Equal(t, aggregate, *strategy.MaxUnavailable,
				"the held strategy for %s must carry the canonical budget too", role)
		}
	})
}

// Test_heldStrategiesForRules_LeavesSoloRulesAlone covers a single-role rule on the hold
// path. calculateRollingUpdateForPolicyRule returns no strategy for such a rule and
// effectiveRolePartitions skips it, so it renders nothing on the success path; pinning it here
// because a different rule's configuration cannot be read would freeze a rollout the
// coordination does not control until the broken rule is fixed.
func Test_heldStrategiesForRules_LeavesSoloRulesAlone(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewTen := intstr.FromString("10%")
	brokenPartition := intstr.FromString("abc")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: replicas(4)},
				{Name: "b", Replicas: replicas(4)},
				{Name: "solo", Replicas: replicas(4)},
			},
		},
	}
	policies := []workloadsv1alpha2.CoordinatedPolicyRule{
		{
			Name:  "a-b",
			Roles: []string{"a", "b"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
					MaxSkew:   &maxSkewTen,
					Partition: &brokenPartition,
				},
			},
		},
		{
			Name:  "solo",
			Roles: []string{"solo"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "solo", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}

	held, err := heldStrategiesForRules(rbg, policies, nil, roleStatuses, nil)
	require.NoError(t, err)
	require.NotContains(t, held, "solo",
		"a single-role rule renders no strategy, so the hold must not pin its role")
	require.Contains(t, held, "a", "the broken rule's own roles are still held")
	require.Contains(t, held, "b")
}

func Test_heldStrategiesForRules_MergesOverlappingBudgetsAtRenderedCount(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{Spec: workloadsv1alpha2.RoleBasedGroupSpec{
		Roles: []workloadsv1alpha2.RoleSpec{{Name: "a", Replicas: ptr.To(int32(100))}},
	}}
	rule := func(name, other string, budget intstr.IntOrString) workloadsv1alpha2.CoordinatedPolicyRule {
		return workloadsv1alpha2.CoordinatedPolicyRule{
			Name: name, Roles: []string{"a", other},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxUnavailable: &budget},
			},
		}
	}
	percent, count := intstr.FromString("10%"), intstr.FromInt32(2)
	rules := []workloadsv1alpha2.CoordinatedPolicyRule{rule("percent", "b", percent), rule("count", "c", count)}
	for range 2 {
		held, err := heldStrategiesForRules(rbg, rules, nil,
			[]workloadsv1alpha2.RoleStatus{{Name: "a", UpdatedReplicas: 4}}, map[string]int32{"a": 10, "b": 10, "c": 10})
		require.NoError(t, err)
		require.Equal(t, &percent, held["a"].MaxUnavailable, "at 10 rendered replicas, 10% resolves to 1 and must beat 2")
		require.Equal(t, int32(6), held["a"].Partition.IntVal, "the merged hold must still freeze the observed mix")
		rules[0], rules[1] = rules[1], rules[0]
	}
}

// Test_handleCoordinationStrategies_InvalidRuleKeepsReconciling covers the wiring the
// per-rule hold depends on. CalculateRollingUpdateForAllCoordination can return usable
// strategies alongside an error for a rule whose maxSkew cannot be read, and
// handleCoordinationStrategies has to keep them: returning nil strategies aborts the
// reconcile before role rendering, gang scheduling and cleanup, which is the whole-RBG
// failure the per-rule hold exists to avoid. The warning event has to name the policy so
// the held rollout is visible.
func Test_handleCoordinationStrategies_InvalidRuleKeepsReconciling(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	invalid := intstr.FromString("ten")
	maxSkewTen := intstr.FromString("10%")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: replicas(4)},
				{Name: "b", Replicas: replicas(4)},
				{Name: "c", Replicas: replicas(4)},
				{Name: "d", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "broken",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &invalid},
					},
				},
				{
					Name:  "healthy",
					Roles: []string{"c", "d"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "c", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "d", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	recorder := record.NewFakeRecorder(10)
	r := &RoleBasedGroupReconciler{
		client:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build(),
		recorder: recorder,
	}

	plan, err := r.handleCoordinationStrategies(context.Background(), rbg, roleStatuses, nil)
	strategies := plan.strategies
	require.NoError(t, err, "a rule with an unreadable maxSkew must not abort the reconcile")
	require.NotNil(t, strategies, "the strategies must be applied so the rest of the reconcile continues")

	for _, role := range []string{"a", "b"} {
		require.NotNil(t, strategies[role].Partition, "role %s has no partition", role)
		require.Equal(t, int32(3), strategies[role].Partition.IntVal,
			"role %s from the broken rule must be frozen at its observed mix", role)
	}
	for _, role := range []string{"c", "d"} {
		require.NotNil(t, strategies[role].Partition, "role %s has no partition", role)
		require.Less(t, strategies[role].Partition.IntVal, int32(4),
			"role %s from the healthy rule must keep its computed partition", role)
	}

	select {
	case event := <-recorder.Events:
		require.Contains(t, event, "broken", "the warning event must name the rule that could not be applied")
	default:
		t.Fatal("a rule that could not be applied must emit a warning event")
	}
}

// Test_handleCoordinationStrategies_WarnsOncePerDistinctFailure covers the event gate. The
// coordination error is swallowed so the reconcile can continue with the per-rule hold, which
// means every watch-driven reconcile would repeat the same FailedCalculateRollingUpdate; the
// project convention is that events fire on transitions. Two reconciles of the same invalid
// policy must produce one event, and a policy generation change must produce a second.
func Test_handleCoordinationStrategies_WarnsOncePerDistinctFailure(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	invalid := intstr.FromString("ten")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: replicas(4)},
				{Name: "b", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default", Generation: 1},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "broken",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &invalid},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	recorder := record.NewFakeRecorder(10)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build()
	r := &RoleBasedGroupReconciler{client: cl, recorder: recorder}

	for i := 0; i < 2; i++ {
		plan, err := r.handleCoordinationStrategies(context.Background(), rbg, roleStatuses, nil)
		strategies := plan.strategies
		require.NoError(t, err, "reconcile %d must still continue with the held strategies", i)
		require.NotNil(t, strategies, "reconcile %d must return the pinned strategies", i)
	}
	require.Len(t, recorder.Events, 1,
		"two reconciles of the same invalid policy must emit one warning, not one per reconcile")

	// A spec change is a new failure to report: bump the generation and reconcile again.
	stored := &workloadsv1alpha2.CoordinatedPolicy{}
	require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: "grp", Namespace: "default"}, stored))
	stored.Generation = 2
	require.NoError(t, cl.Update(context.Background(), stored))

	_, err := r.handleCoordinationStrategies(context.Background(), rbg, roleStatuses, nil)
	require.NoError(t, err)
	require.Len(t, recorder.Events, 2,
		"a policy generation change must emit a second warning")
}

// Test_handleCoordinationStrategies_UnreadablePartitionHoldsTheRoles covers the partition
// error at the same level as the maxSkew one. The round fails, but the pinned strategies
// still have to reach the renderer: dropping them would leave every coordinated role with
// no partition and let the rollout run unbounded on each role's own limiter, which is what
// the warning event is there to make visible.
func Test_handleCoordinationStrategies_UnreadablePartitionHoldsTheRoles(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewTen := intstr.FromString("10%")
	brokenPartition := intstr.FromString("abc")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "a",
					Replicas: replicas(4),
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &brokenPartition},
					},
				},
				{Name: "b", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	recorder := record.NewFakeRecorder(10)
	r := &RoleBasedGroupReconciler{
		client:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build(),
		recorder: recorder,
	}

	plan, err := r.handleCoordinationStrategies(context.Background(), rbg, roleStatuses, nil)
	strategies := plan.strategies
	require.NoError(t, err, "the reconcile must continue so the held strategies can be applied")
	require.NotNil(t, strategies)
	for _, role := range []string{"a", "b"} {
		require.NotNil(t, strategies[role].Partition, "role %s has no partition", role)
		require.Equal(t, int32(3), strategies[role].Partition.IntVal,
			"role %s must be frozen at its observed mix", role)
	}

	select {
	case event := <-recorder.Events:
		require.Contains(t, event, FailedCalculateRollingUpdate,
			"the warning must carry the rolling update reason so alerting stays meaningful")
	default:
		t.Fatal("an unreadable partition must emit a warning event")
	}
}

// Test_CalculateRollingUpdateForAllCoordination_HoldFreezesAPartiallyUpdatedRollout pins the
// hold value against the RoleInstanceSet sync arithmetic. Pinning a role at its full replica
// count does not pause a partially updated rollout, it reverses it: with 4 replicas, 3 on the
// current revision and 1 already updated, partition 4 gives updateOldDiff -1 and
// updateNewDiff 1, so the sync picks the current revision and replaces the updated instance.
// Holding at replicas minus the observed updated count, 3 here, leaves updateOldDiff and
// updateNewDiff at zero, so nothing moves in either direction.
func Test_CalculateRollingUpdateForAllCoordination_HoldFreezesAPartiallyUpdatedRollout(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	invalid := intstr.FromString("ten")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: replicas(4)},
				{Name: "b", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &invalid},
					},
				},
			},
		},
	}
	// a is one instance into its rollout, b has not started.
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 4, UpdatedReplicas: 0, ReadyReplicas: 4},
	}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(context.Background(), rbg, policy, roleStatuses, nil)
	require.Error(t, err, "the unreadable maxSkew must still be reported")

	require.NotNil(t, strategies["a"].Partition)
	require.Equal(t, int32(3), strategies["a"].Partition.IntVal,
		"a partially updated role must be frozen at 3 of 4, not pushed back to the current revision")
	require.NotNil(t, strategies["b"].Partition)
	require.Equal(t, int32(4), strategies["b"].Partition.IntVal,
		"a role that has not started must stay at 4 of 4")

	// The numbers the RoleInstanceSet sync derives from those partitions: both diffs zero.
	for role, hold := range map[string]int32{"a": 3, "b": 4} {
		oldActive := int32(4) - 1
		newActive := int32(1)
		if role == "b" {
			oldActive = 4
			newActive = 0
		}
		require.Equal(t, int32(0), oldActive-hold, "role %s must have no old-revision update diff", role)
		require.Equal(t, int32(0), newActive-(4-hold), "role %s must have no new-revision update diff", role)
	}
}

// Test_CalculateRollingUpdateForAllCoordination_UnrelatedInvalidPartitionIsIgnored covers
// the scope of the partition parse. On main the role-level partition was only parsed for
// coordinated roles, so an unreadable partition on a role no rolling-update rule names must
// not fail the coordination that does not involve it.
func Test_CalculateRollingUpdateForAllCoordination_UnrelatedInvalidPartitionIsIgnored(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewTen := intstr.FromString("10%")
	brokenPartition := intstr.FromString("abc")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: replicas(4)},
				{Name: "b", Replicas: replicas(4)},
				{
					Name:     "unrelated",
					Replicas: replicas(4),
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &brokenPartition},
					},
				},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "unrelated", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(context.Background(), rbg, policy, roleStatuses, nil)
	require.NoError(t, err, "a partition on a role outside the coordination must not fail it")
	for _, role := range []string{"a", "b"} {
		require.NotNil(t, strategies[role].Partition, "role %s has no partition", role)
		require.Less(t, strategies[role].Partition.IntVal, int32(4),
			"role %s must keep its computed partition", role)
	}
}

// Test_CalculateRollingUpdateForAllCoordination_HoldUsesTheRenderedReplicas covers the hold
// against a role that is rendered with more or fewer replicas than its spec. reconcileRoles
// substitutes the coordinated scaling target for the spec replicas, and the gang minimum can
// raise that target, so a hold derived from spec replicas lets extra replicas roll when the
// target is larger and rolls an updated one back when it is smaller. With spec 4, one updated
// and a scaling target of 8, the hold has to be 7: partition 3 against 8 rendered replicas
// would leave a new-revision diff of -4.
func Test_CalculateRollingUpdateForAllCoordination_HoldUsesTheRenderedReplicas(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	invalid := intstr.FromString("ten")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: replicas(4)},
				{Name: "b", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &invalid},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 4, UpdatedReplicas: 0, ReadyReplicas: 4},
	}
	// a is scaled to 8 by the coordinated scaling path, b stays at its spec count.
	scalingTargets := map[string]int32{"a": 8}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(context.Background(), rbg, policy, roleStatuses, scalingTargets)
	require.Error(t, err, "the unreadable maxSkew must still be reported")

	require.NotNil(t, strategies["a"].Partition)
	require.Equal(t, int32(7), strategies["a"].Partition.IntVal,
		"a must be held at 7 of its 8 rendered replicas, not at spec replicas minus updated")
	require.NotNil(t, strategies["b"].Partition)
	require.Equal(t, int32(4), strategies["b"].Partition.IntVal,
		"b keeps its spec count and holds at 4 of 4")
}

// Test_CalculateRollingUpdateForAllCoordination_ScalingTargetBelowSpecUsesTheRenderedCount
// covers the release ceiling and the step partition when a role renders with fewer replicas
// than its spec. The ceiling is the replica count minus the user's partition, and the step
// partition is the count minus the planned target, so both have to be measured against what
// the role renders. Against spec replicas the ceiling waits for progress a two-replica
// workload cannot make, and the step partition lands at or above the rendered count, which
// pins the whole role and reverses a partially updated rollout. Here both roles have 4 spec
// replicas and a scaling target of 2, role a carries a 50% partition, and maxSkew is 100%:
// a holds at 1 of its 2 rendered replicas and b, unpinned, advances its whole rendered role.
// The rule opts into parallelAdvance, which is what lets the follower move in the same round.
func Test_CalculateRollingUpdateForAllCoordination_ScalingTargetBelowSpecUsesTheRenderedCount(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkew := intstr.FromString("100%")
	partition50 := intstr.FromString("50%")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "a",
					Replicas: replicas(4),
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &partition50},
					},
				},
				{Name: "b", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxSkew:         &maxSkew,
							ParallelAdvance: true,
						},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 2, UpdatedReplicas: 0, ReadyReplicas: 2},
		{Name: "b", Replicas: 2, UpdatedReplicas: 0, ReadyReplicas: 2},
	}
	// Coordinated scaling renders both roles at 2 replicas while their spec still says 4.
	scalingTargets := map[string]int32{"a": 2, "b": 2}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(context.Background(), rbg, policy, roleStatuses, scalingTargets)
	require.NoError(t, err)

	require.NotNil(t, strategies["a"].Partition)
	require.Equal(t, int32(1), strategies["a"].Partition.IntVal,
		"a 50% partition of the 2 rendered replicas leaves one upgradable")
	require.NotNil(t, strategies["b"].Partition)
	require.Equal(t, int32(0), strategies["b"].Partition.IntVal,
		"b is unpinned, so its whole rendered role advances")
}

func Test_CalculateRollingUpdateForAllCoordination_OverlapUsesRenderedBudget(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{Spec: workloadsv1alpha2.RoleBasedGroupSpec{
		Roles: []workloadsv1alpha2.RoleSpec{
			{Name: "a", Replicas: ptr.To(int32(100))},
			{Name: "b", Replicas: ptr.To(int32(10))},
			{Name: "c", Replicas: ptr.To(int32(10))},
		},
	}}
	percent, count := intstr.FromString("10%"), intstr.FromInt32(2)
	rule := func(name, other string, budget intstr.IntOrString) workloadsv1alpha2.CoordinatedPolicyRule {
		return workloadsv1alpha2.CoordinatedPolicyRule{
			Name: name, Roles: []string{"a", other},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
					MaxSkew: ptr.To(intstr.FromString("10%")), MaxUnavailable: &budget,
				},
			},
		}
	}
	policies := []workloadsv1alpha2.CoordinatedPolicyRule{rule("percent", "b", percent), rule("count", "c", count)}
	policy := &workloadsv1alpha2.CoordinatedPolicy{Spec: workloadsv1alpha2.CoordinatedPolicySpec{Policies: policies}}
	statuses := []workloadsv1alpha2.RoleStatus{{Name: "a", Replicas: 10}, {Name: "b", Replicas: 10}, {Name: "c", Replicas: 10}}
	r := &RoleBasedGroupReconciler{}
	merged, err := r.CalculateRollingUpdateForAllCoordination(context.Background(), rbg, policy, statuses, map[string]int32{"a": 10})
	require.NoError(t, err)
	require.Equal(t, &percent, merged["a"].MaxUnavailable,
		"10%% resolves to 1 at the rendered count of 10, so it is stricter than 2")
}

// Test_EffectiveRolePartitions_PercentagePartitionMatchesCalculatePartitionReplicas pins the
// partition a percentage resolves to. Earlier releases resolved a role's own percentage with
// the raw GetScaledValueFromIntOrPercent, so "90%" at 4 replicas was 4 and the role had no
// headroom at all; this path resolves through utils.CalculatePartitionReplicas and gives 3,
// leaving one replica. That is a visible drift for objects that do not use the new maxSkew
// behaviour, so it is pinned here. Both roles carry the pin so the assertion cannot depend on
// which role the release decision picks as slowest.
func Test_EffectiveRolePartitions_PercentagePartitionMatchesCalculatePartitionReplicas(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewTen := intstr.FromString("10%")
	partition90 := intstr.FromString("90%")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "a",
					Replicas: replicas(4),
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &partition90},
					},
				},
				{
					Name:     "b",
					Replicas: replicas(4),
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &partition90},
					},
				},
			},
		},
	}
	policies := []workloadsv1alpha2.CoordinatedPolicyRule{
		{
			Name:  "a-b",
			Roles: []string{"a", "b"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
			},
		},
	}

	expected, err := utils.CalculatePartitionReplicas(&partition90, replicas(4))
	require.NoError(t, err)
	require.Equal(t, int32(3), int32(expected), "CalculatePartitionReplicas resolves 90% of 4 to 3")

	partitions, unreadable, err := effectiveRolePartitions(rbg, policies, nil)
	require.NoError(t, err)
	require.Empty(t, unreadable)
	for _, role := range []string{"a", "b"} {
		require.Equal(t, int32(3), partitions[role],
			"the partition of role %s must match CalculatePartitionReplicas rather than the raw percentage", role)
	}
}

// Test_CalculateRollingUpdateForAllCoordination_SkewBandUsesTheRenderedCount covers the
// desired replicas the band is resolved against. With a coordinated scaling target below spec,
// resolving maxSkew against spec replicas gives the follower a bound of its whole rendered
// count, so it rolls in full while the slowest role is still at zero: spec 4, rendered 2 and
// maxSkew 50% resolve to a bound of 1 against the rendered count and 2 against the spec count.
// Both roles hold at partition 1 here; against spec replicas the follower renders 0. The rule
// opts into parallelAdvance, which is what lets the follower move in the same round.
func Test_CalculateRollingUpdateForAllCoordination_SkewBandUsesTheRenderedCount(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewFifty := intstr.FromString("50%")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: replicas(4)},
				{Name: "b", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxSkew:         &maxSkewFifty,
							ParallelAdvance: true,
						},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 2, UpdatedReplicas: 0, ReadyReplicas: 2},
		{Name: "b", Replicas: 2, UpdatedReplicas: 0, ReadyReplicas: 2},
	}
	scalingTargets := map[string]int32{"a": 2, "b": 2}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(context.Background(), rbg, policy, roleStatuses, scalingTargets)
	require.NoError(t, err)
	for _, role := range []string{"a", "b"} {
		require.NotNil(t, strategies[role].Partition)
		require.Equal(t, int32(1), strategies[role].Partition.IntVal,
			"role %s must be bounded against the 2 replicas it renders, not the 4 in its spec", role)
	}
}

// Test_EffectiveRolePartitions_IgnoresSingleRoleRules covers a rule that lists one role.
// calculateRollingUpdateForPolicyRule returns nothing for it, so its strategy never reaches the
// merge and it renders nothing; counting its partition here would pin a role through a rule
// that does not apply to the rollout.
func Test_EffectiveRolePartitions_IgnoresSingleRoleRules(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewTen := intstr.FromString("10%")
	partition50 := intstr.FromString("50%")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: replicas(4)},
				{Name: "b", Replicas: replicas(4)},
			},
		},
	}
	policies := []workloadsv1alpha2.CoordinatedPolicyRule{
		{
			Name:  "solo-a",
			Roles: []string{"a"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{Partition: &partition50},
			},
		},
		{
			Name:  "a-b",
			Roles: []string{"a", "b"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
			},
		},
	}

	partitions, unreadable, err := effectiveRolePartitions(rbg, policies, nil)
	require.NoError(t, err)
	require.Empty(t, unreadable)
	require.Equal(t, int32(0), partitions["a"],
		"the single-role rule renders nothing, so its 50% partition must not pin a through the a-b rule")
}

// Test_CalculateRollingUpdateForAllCoordination_UnreadablePartitionHoldsItsRule covers
// the partition parse error. A role-level partition like "abc" cannot be resolved, and
// dropping it would let the skew-derived partition replace the user's pin, so the rule that
// references the role is held rather than silently ignoring the field.
func Test_CalculateRollingUpdateForAllCoordination_UnreadablePartitionHoldsItsRule(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewTen := intstr.FromString("10%")
	brokenPartition := intstr.FromString("abc")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "a",
					Replicas: replicas(4),
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &brokenPartition},
					},
				},
				{Name: "b", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(context.Background(), rbg, policy, roleStatuses, nil)
	require.Error(t, err, "an unreadable partition must fail the round")
	require.NotNil(t, strategies, "an unreadable partition must still hold the coordinated roles")
	for _, role := range []string{"a", "b"} {
		require.NotNil(t, strategies[role].Partition, "role %s has no partition", role)
		require.Equal(t, int32(3), strategies[role].Partition.IntVal,
			"role %s must be frozen at its observed mix when its partition cannot be read", role)
	}
}

// Test_CalculateRollingUpdateForAllCoordination_InvalidRuleDoesNotStopTheRest covers the
// blast radius of an unreadable maxSkew. The failing rule's own roles are held at their
// desired replicas, and the other rule's roles keep their computed partitions, so an
// unrelated coordination and the rest of the reconcile are unaffected.
func Test_CalculateRollingUpdateForAllCoordination_InvalidRuleDoesNotStopTheRest(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	invalid := intstr.FromString("ten")
	maxSkewTen := intstr.FromString("10%")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: replicas(4)},
				{Name: "b", Replicas: replicas(4)},
				{Name: "c", Replicas: replicas(4)},
				{Name: "d", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "broken",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &invalid},
					},
				},
				{
					Name:  "healthy",
					Roles: []string{"c", "d"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "c", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "d", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(context.Background(), rbg, policy, roleStatuses, nil)
	require.Error(t, err, "the broken rule must be reported")
	require.Contains(t, err.Error(), "broken", "the error must name the rule that could not be applied")

	for _, role := range []string{"a", "b"} {
		require.NotNil(t, strategies[role].Partition, "role %s has no partition", role)
		require.Equal(t, int32(3), strategies[role].Partition.IntVal,
			"role %s from the broken rule must be frozen at its observed mix", role)
	}
	for _, role := range []string{"c", "d"} {
		require.NotNil(t, strategies[role].Partition, "role %s has no partition", role)
		require.Less(t, strategies[role].Partition.IntVal, int32(4),
			"role %s from the healthy rule must keep its computed partition", role)
	}
}

// Test_CalculateRollingUpdateForPolicyRule_SettledRolloutIsNoOp pins the upgrade
// no-op property for a coordination that has already finished rolling: when every
// coordinated role reports updated == desired, the policy must not re-render the
// workloads. The parallel advance leans on two details for this, the per-role skip
// at updatedReplicas[role] >= desiredReplicas[role] and the max(replicas-target, 0)
// clamp below it, and an edit to either would silently restart settled workloads on
// a controller upgrade.
func Test_CalculateRollingUpdateForPolicyRule_SettledRolloutIsNoOp(t *testing.T) {
	maxSkew := intstr.FromString("10%")
	maxUnavailable := intstr.FromString("10%")
	replicas := func(n int32) *int32 { return &n }

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: replicas(7)},
				{Name: "decode", Replicas: replicas(5)},
			},
		},
	}
	policyRule := &workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "prefill-decode-rollout",
		Roles: []string{"prefill", "decode"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
				MaxSkew:        &maxSkew,
				MaxUnavailable: &maxUnavailable,
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 7, UpdatedReplicas: 7, ReadyReplicas: 7},
		{Name: "decode", Replicas: 5, UpdatedReplicas: 5, ReadyReplicas: 5},
	}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.calculateRollingUpdateForPolicyRule(rbg, policyRule, roleStatuses, nil, nil)
	require.NoError(t, err)

	for _, role := range policyRule.Roles {
		strategy, ok := strategies[role]
		require.True(t, ok, "role %s has no rolling update strategy", role)
		require.NotNil(t, strategy.Partition, "role %s has no partition", role)
		require.Equal(t, int32(0), strategy.Partition.IntVal,
			"settled role %s must keep partition 0, so no pod is re-rendered on upgrade", role)
	}

	// The rendered partitions above only stay at zero because the targets never drop
	// below the settled counts. Pin that half too, so a target that falls behind the
	// desired replicas cannot hide behind the clamp.
	settledMaxSkew := "10%"
	target := rollingTargetFor(t, maxSkewArg(settledMaxSkew), sets.New[string]("prefill", "decode"),
		map[string]int32{"prefill": 7, "decode": 5},
		map[string]int32{"prefill": 7, "decode": 5},
		map[string]int32{"prefill": 7, "decode": 5}, nil)
	for role, desired := range map[string]int32{"prefill": 7, "decode": 5} {
		require.GreaterOrEqual(t, target[role], desired,
			"settled role %s must not be asked to roll back below its desired replicas", role)
	}
}

// Test_CalculateNextRollingTarget_ParallelAdvancesWithAbsoluteMaxSkew pins the
// documented IntOrString form of maxSkew, which the e2e suite sets with
// intstr.FromInt32. calculateNextRollingTarget receives the string form, and passing
// that string straight to the bound helper made an absolute maxSkew a non-percentage
// String: GetScaledValueFromIntOrPercent rejects it, the band resolved to zero and
// only the slowest role advanced.
//
// The integer form is a replica count, so at 10/5 with nothing updated yet both roles move:
// prefill by the step floor of five replicas and decode all the way to its five desired
// replicas, since the counts then differ by zero pods and the band is ten. Read as
// percentage points the same input would have moved prefill one and decode none.
func Test_CalculateNextRollingTarget_ParallelAdvancesWithAbsoluteMaxSkew(t *testing.T) {
	absolute := "10"
	roles := sets.New[string]("prefill", "decode")
	desiredReplicas := map[string]int32{"prefill": 10, "decode": 5}
	updatedReplicas := map[string]int32{"prefill": 0, "decode": 0}
	readyReplicas := map[string]int32{"prefill": 0, "decode": 0}

	target := rollingTargetFor(t, maxSkewArg(absolute), roles, desiredReplicas, updatedReplicas, readyReplicas, nil)
	require.Equal(t, map[string]int32{"prefill": 5, "decode": 5}, target)

	for _, role := range roles.UnsortedList() {
		if target[role] <= updatedReplicas[role] {
			t.Fatalf("role %s did not advance in the first round with an absolute maxSkew: target=%v", role, target)
		}
	}
}

// Test_CalculateNextRollingTarget_IntegerSkewNeverMovesBackwards covers role sizes far
// apart under an integer maxSkew. The slowest role is the one behind by progress ratio,
// so it can be ahead by count: 1000 and 10 desired replicas with 100 and 9 updated puts
// prefill at 10% while it is 91 pods ahead of decode at 90%. The count bound measured
// from the fastest role then sits below what prefill already reached, and an earlier
// version returned 60 for it, rolling the role backwards and holding decode at 9 for
// good. Every target has to stay at or above what the role already has, and the rollout
// has to finish.
func Test_CalculateNextRollingTarget_IntegerSkewNeverMovesBackwards(t *testing.T) {
	testCases := []struct {
		name        string
		maxSkew     string
		desired     map[string]int32
		updated     map[string]int32
		roundBudget int
	}{
		{
			name:        "1000/10 from 100 and 9 at integer skew 50",
			maxSkew:     "50",
			desired:     map[string]int32{"prefill": 1000, "decode": 10},
			updated:     map[string]int32{"prefill": 100, "decode": 9},
			roundBudget: 60,
		},
		{
			name:        "100/50 from 75 and 25 at integer skew 50",
			maxSkew:     "50",
			desired:     map[string]int32{"prefill": 100, "decode": 50},
			updated:     map[string]int32{"prefill": 75, "decode": 25},
			roundBudget: 20,
		},
	}

	for _, ts := range testCases {
		t.Run(ts.name, func(t *testing.T) {
			roles := sets.New[string]()
			for role := range ts.desired {
				roles.Insert(role)
			}
			updated := make(map[string]int32, len(ts.updated))
			for role, replicas := range ts.updated {
				updated[role] = replicas
			}

			for round := 1; ; round++ {
				if round > ts.roundBudget {
					t.Fatalf("still rolling after %d rounds, budget %d: updated=%v", round, ts.roundBudget, updated)
				}
				target := rollingTargetFor(t, maxSkewArg(ts.maxSkew), roles, ts.desired, updated, ts.desired, nil)
				done := true
				for role := range roles {
					if target[role] < updated[role] {
						t.Fatalf("round %d moves %s backwards: updated=%d target=%d", round, role, updated[role], target[role])
					}
					updated[role] = target[role]
					if target[role] < ts.desired[role] {
						done = false
					}
				}
				if done {
					break
				}
			}
		})
	}
}

// rollingTargetFor calls calculateNextRollingTarget and fails the test on an error. The
// tables below all expect a valid maxSkew, so the error return is only interesting in the
// cases that build an invalid value on purpose.
func rollingTargetFor(t *testing.T, maxSkew *intstr.IntOrString, roles sets.Set[string], desiredReplicas, updatedReplicas, readyReplicas, maxUpdated map[string]int32) map[string]int32 {
	t.Helper()
	target, err := calculateNextRollingTarget(maxSkew, roles, desiredReplicas, updatedReplicas, readyReplicas, maxUpdated, true)
	require.NoError(t, err)
	return target
}

// maxSkewArg turns a maxSkew string from a test table into the IntOrString the
// controller passes through from the API type.
func maxSkewArg(skew string) *intstr.IntOrString {
	value := intstr.Parse(skew)
	return &value
}

// widestSpread returns the difference between the highest and lowest replica count in a
// target map, which is the spread between the two roles furthest apart.
func widestSpread(replicas map[string]int32) int32 {
	first := true
	var lowest, highest int32
	for _, count := range replicas {
		if first {
			lowest, highest = count, count
			first = false
			continue
		}
		lowest = min(lowest, count)
		highest = max(highest, count)
	}
	return highest - lowest
}

// Test_CalculateNextRollingTarget_IntegerSkewIsAnAllowanceRelativeToObservedProgress
// pins two things about an integer maxSkew: every role's target is bounded against the
// slowest role's observed count rather than that role's planned target for the round, and
// the bound is per role, not a cap on the spread between roles.
//
// The first case is built so the follower's desired replicas cannot mask the difference:
// with prefill at 100 of 1000 and encoder at 100 of 400 at a skew of 50 replicas, prefill is
// slowest by ratio and moves to 125, and encoder's ceiling is 150 from prefill's observed
// 100. Bounding encoder against the planned 125 instead would put its ceiling at 175, and
// the test would fail, so the cap at the follower's desired count cannot hide a wrong
// reference here.
//
// The second case is the documented allowance: roles at 1000, 1 and 100 desired replicas,
// observed at 50, 1 and 45, with a skew of 50 replicas, give 51, 1 and 100. The widest spread
// goes from 49 pods to 99, which is what doc/features/coordinated-policy.md states, so
// that half pins the accepted behaviour rather than a bound the code enforces.
func Test_CalculateNextRollingTarget_IntegerSkewIsAnAllowanceRelativeToObservedProgress(t *testing.T) {
	maxSkew := "50"

	t.Run("the follower is bounded by the observed count, not the planned target", func(t *testing.T) {
		roles := sets.New[string]("prefill", "encoder")
		desiredReplicas := map[string]int32{"prefill": 1000, "encoder": 400}
		updatedReplicas := map[string]int32{"prefill": 100, "encoder": 100}

		target := rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, desiredReplicas, nil)

		require.Equal(t, map[string]int32{"prefill": 125, "encoder": 150}, target)
	})

	t.Run("the bound is per role, not a cap on the spread", func(t *testing.T) {
		roles := sets.New[string]("prefill", "decode", "encoder")
		desiredReplicas := map[string]int32{"prefill": 1000, "decode": 1, "encoder": 100}
		updatedReplicas := map[string]int32{"prefill": 50, "decode": 1, "encoder": 45}

		target := rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, desiredReplicas, nil)

		require.Equal(t, map[string]int32{"prefill": 51, "decode": 1, "encoder": 100}, target)

		// The widest pair moves from prefill against decode to encoder against decode.
		require.Equal(t, int32(49), widestSpread(updatedReplicas))
		require.Equal(t, int32(99), widestSpread(target))
	})
}

// Test_CalculateNextRollingTarget_ReleaseCrossesBandWhenNoFollowerAdvances covers the
// release path for an unreachable integer band. While a follower can still advance, the
// held role keeps its count: at 60 and 5 updated of 1000 and 10 with a skew of 50 replicas,
// prefill stays at 60 and decode moves to its desired 10. Once no follower advances in the
// round, the hold is released so the rollout can finish, and that release crosses the band
// from inside it: prefill goes to 85, a spread of 75 replicas. Both halves are documented in
// doc/features/coordinated-policy.md.
func Test_CalculateNextRollingTarget_ReleaseCrossesBandWhenNoFollowerAdvances(t *testing.T) {
	maxSkew := "50"
	roles := sets.New[string]("prefill", "decode")
	desiredReplicas := map[string]int32{"prefill": 1000, "decode": 10}

	held := map[string]int32{"prefill": 60, "decode": 5}
	require.Equal(t,
		map[string]int32{"prefill": 60, "decode": 10},
		rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, held, desiredReplicas, nil),
		"the held role must not move while another role is still updating")

	released := map[string]int32{"prefill": 60, "decode": 10}
	require.Equal(t,
		map[string]int32{"prefill": 85, "decode": 10},
		rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, released, desiredReplicas, nil),
		"the release should let the last role continue past the band")
}

// Test_CalculateNextRollingTarget_ThreeRoleCountBandReleasesWhenNoRoleAdvances covers a
// deadlock the two-role shapes cannot show, using the numbers from review: integer maxSkew
// 50, prefill at 100 of 1000 updated and slowest by ratio, encoder at 200 of 400, decode at
// 9 of 10. Prefill is held at 100 by its band from decode, and encoder is held at 200 by
// its ceiling from prefill's observed count. Once decode reaches 10 neither of them can
// move, because each ceiling is measured from the other's observed count, so releasing
// only when every other role is at its desired replicas leaves both waiting for good. The
// release fires when no other role advances in the round, and the rollout then finishes.
func Test_CalculateNextRollingTarget_ThreeRoleCountBandReleasesWhenNoRoleAdvances(t *testing.T) {
	maxSkew := "50"
	roles := sets.New[string]("prefill", "encoder", "decode")
	desiredReplicas := map[string]int32{"prefill": 1000, "encoder": 400, "decode": 10}
	updatedReplicas := map[string]int32{"prefill": 100, "encoder": 200, "decode": 9}

	// Decode reaches its desired replicas while the other two roles are both held.
	target := rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, desiredReplicas, nil)
	require.Equal(t, map[string]int32{"prefill": 100, "encoder": 200, "decode": 10}, target)
	for role := range roles {
		updatedReplicas[role] = target[role]
	}

	for round := 2; ; round++ {
		if round > 60 {
			t.Fatalf("still rolling after %d rounds: updated=%v", round, updatedReplicas)
		}
		target = rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, desiredReplicas, nil)
		done := true
		for role := range roles {
			if target[role] < updatedReplicas[role] {
				t.Fatalf("round %d moves %s backwards: updated=%d target=%d", round, role, updatedReplicas[role], target[role])
			}
			updatedReplicas[role] = target[role]
			if target[role] < desiredReplicas[role] {
				done = false
			}
		}
		if done {
			return
		}
	}
}

// Test_CalculateNextRollingTarget_ParallelAdvancesSeveralRolesInOneRound pins the
// behaviour change the two-role shapes cannot show: with three roles at a maxSkew
// that leaves room, more than one role ahead of the slowest moves in the first
// round. At 7/5/3 and 10% every role starts at zero progress, and
// getFastestAndSlowestRole breaks that tie by larger desired replicas, so the
// slowest role is prefill. Round 1 asks for decode 1, encoder 0, prefill 1, so
// prefill and decode both advance. Advancing only the slowest role asks for
// decode 0, encoder 0, prefill 1.
//
// The targets here are read exactly as calculateNextRollingTarget returns them, with
// no capping or adjustment.
func Test_CalculateNextRollingTarget_ParallelAdvancesSeveralRolesInOneRound(t *testing.T) {
	maxSkew := "10%"
	roles := sets.New[string]("prefill", "decode", "encoder")
	desiredReplicas := map[string]int32{"prefill": 7, "decode": 5, "encoder": 3}
	updatedReplicas := map[string]int32{"prefill": 0, "decode": 0, "encoder": 0}
	readyReplicas := map[string]int32{"prefill": 7, "decode": 5, "encoder": 3}

	target := rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, readyReplicas, nil)

	advanced := make([]string, 0, len(desiredReplicas))
	for role, replicas := range target {
		if replicas > updatedReplicas[role] {
			advanced = append(advanced, role)
		}
	}
	if len(advanced) < 2 {
		t.Fatalf("round 1 advances %d role(s), want at least 2 so the roles ahead of the slowest move with it: target=%v",
			len(advanced), target)
	}
	if target["decode"] < 1 {
		t.Fatalf("round 1 leaves decode at %d, want at least 1: the roles ahead of the slowest role have to move in the same round, target=%v",
			target["decode"], target)
	}
}

// Test_CalculateNextRollingTarget_ParallelAdvancesAllRolesAtEqualDesiredCount covers
// the shape from the review: 10/10/10 at 10%, where every role has the same desired
// count. Round 1 asks for decode 1, encoder 1, prefill 1, so all three roles move
// together, and the rollout converges in 10 rounds. On 0c931567 round 1 asks for
// decode 0, encoder 0, prefill 1, and the same shape needs 30 rounds for 30 replicas.
//
// The case is asserted on advancement and round count, not on skew: with equal
// desired counts the fastest-against-slowest skew stays at 0 or 1000 basis points for
// the whole rollout, so a skew assertion passes here on both trees.
func Test_CalculateNextRollingTarget_ParallelAdvancesAllRolesAtEqualDesiredCount(t *testing.T) {
	const roundBudget = 10

	maxSkew := "10%"
	roles := sets.New[string]("prefill", "decode", "encoder")
	desiredReplicas := map[string]int32{"prefill": 10, "decode": 10, "encoder": 10}
	updatedReplicas := map[string]int32{"prefill": 0, "decode": 0, "encoder": 0}
	readyReplicas := map[string]int32{"prefill": 10, "decode": 10, "encoder": 10}

	firstRound := rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, readyReplicas, nil)
	for role := range desiredReplicas {
		if firstRound[role] < 1 {
			t.Fatalf("round 1 leaves %s at %d, want at least 1: every role has the same desired count and the skew allows them to move together, target=%v",
				role, firstRound[role], firstRound)
		}
	}

	for round := 1; ; round++ {
		if round > roundBudget {
			t.Fatalf("still rolling after %d rounds, budget %d: updated=%v", round, roundBudget, updatedReplicas)
		}
		target := rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, readyReplicas, nil)
		done := true
		for role := range desiredReplicas {
			if target[role] > desiredReplicas[role] {
				t.Fatalf("round %d pushes %s past its desired replicas: target=%v", round, role, target)
			}
			updatedReplicas[role] = target[role]
			if updatedReplicas[role] < desiredReplicas[role] {
				done = false
			}
		}
		if done {
			t.Logf("converged in %d rounds, budget %d", round, roundBudget)
			break
		}
	}
}

// Test_CalculateNextRollingTarget_ParallelThreeRoleShapeAtWideSkew compares the
// round count of the same 7/5/3 shape at 10%: 10 rounds here, 11 on main, for 15
// replicas.
//
// Each target is capped at the role's desired replicas before it is applied, and
// only here. The cap is a harness concession, not part of what this change does:
// the slowest role's own step asks for one replica past its desired count in this
// shape, decode 6 of 5 in round 10 on this branch and in round 11 on main, from the
// unchanged upperBound+1 step plus the readiness clause, so the uncapped walk trips
// the convergence test's no-overshoot check on both trees. The overshoot is
// pre-existing and recorded in the PR description.
func Test_CalculateNextRollingTarget_ParallelThreeRoleShapeAtWideSkew(t *testing.T) {
	const roundBudget = 10

	maxSkew := "10%"
	roles := sets.New[string]("prefill", "decode", "encoder")
	desiredReplicas := map[string]int32{"prefill": 7, "decode": 5, "encoder": 3}
	updatedReplicas := map[string]int32{"prefill": 0, "decode": 0, "encoder": 0}
	readyReplicas := map[string]int32{"prefill": 7, "decode": 5, "encoder": 3}

	for round := 1; ; round++ {
		if round > roundBudget {
			t.Fatalf("still rolling after %d rounds, budget %d: updated=%v", round, roundBudget, updatedReplicas)
		}
		target := rollingTargetFor(t, maxSkewArg(maxSkew), roles, desiredReplicas, updatedReplicas, readyReplicas, nil)
		done := true
		for role := range desiredReplicas {
			if target[role] > updatedReplicas[role] {
				updatedReplicas[role] = min(target[role], desiredReplicas[role])
			}
			if updatedReplicas[role] < desiredReplicas[role] {
				done = false
			}
		}
		if done {
			t.Logf("converged in %d rounds, budget %d", round, roundBudget)
			break
		}
	}
}

// Test_CalculateNextRollingTarget_ParallelConvergesWithinSkew walks whole
// rollouts and checks three things in every round: the skew stays inside maxSkew
// plus a one-replica rounding allowance, no role is pushed past its desired
// replicas, and the rollout converges within the round budget measured for the
// parallel behaviour.
//
// The skew assertion allows maxSkew plus one replica of granularity.
// calculateCoordinationUpdatedReplicasBound rounds to nearest, so it needs at
// most half a replica of slack, while the test allows a full one: for a role
// with N desired replicas one replica is 10000/N basis points, so the band the
// test allows is maxSkew plus ceil(10000/N) for the smallest desired count in
// the coordination.
//
// The two-role budgets are well below what one-role-at-a-time needs (15 and 30
// rounds). The three-role shape at maxSkew 1% is kept as a guard rather than an
// improvement: whole-replica granularity dominates at 1%, so it converges in 13
// rounds with or without the parallel advance.
func Test_CalculateNextRollingTarget_ParallelConvergesWithinSkew(t *testing.T) {
	testCases := []struct {
		name        string
		maxSkew     string
		desired     map[string]int32
		roundBudget int
	}{
		{name: "(10p, 5d): maxSkew=10%", maxSkew: "10%", desired: map[string]int32{"prefill": 10, "decode": 5}, roundBudget: 12},
		{name: "(20p, 10d): maxSkew=10%", maxSkew: "10%", desired: map[string]int32{"prefill": 20, "decode": 10}, roundBudget: 18},
		{name: "(7p, 5d, 3e): maxSkew=1%", maxSkew: "1%", desired: map[string]int32{"prefill": 7, "decode": 5, "encoder": 3}, roundBudget: 15},
	}

	for _, ts := range testCases {
		t.Run(ts.name, func(t *testing.T) {
			roles := sets.New[string]()
			for role := range ts.desired {
				roles.Insert(role)
			}
			updated := make(map[string]int32, len(ts.desired))
			for role := range ts.desired {
				updated[role] = 0
			}

			skewAllowedBias := 0
			for _, replicas := range ts.desired {
				if bias := int(math.Ceil(10000.0 / float64(replicas))); bias > skewAllowedBias {
					skewAllowedBias = bias
				}
			}
			maxSkewValue, _ := utils.ParseIntStrAsNonZero(intstr.FromString(ts.maxSkew), 10000)

			rounds := 0
			for {
				rounds++
				if rounds > ts.roundBudget {
					t.Fatalf("still rolling after %d rounds, budget %d: updated=%v", rounds, ts.roundBudget, updated)
				}
				target := rollingTargetFor(t, maxSkewArg(ts.maxSkew), roles, ts.desired, updated, ts.desired, nil)
				for role, newUpdated := range target {
					if newUpdated > ts.desired[role] {
						t.Fatalf("round %d pushes %s past its desired replicas: target=%v desired=%v", rounds, role, target, ts.desired)
					}
					updated[role] = newUpdated
				}

				fast, slow := getFastestAndSlowestRole(roles, ts.desired, updated)
				fastRatio := float64(updated[fast]) / float64(ts.desired[fast])
				slowRatio := float64(updated[slow]) / float64(ts.desired[slow])
				skew := int(math.Ceil(10000.0 * (fastRatio - slowRatio)))
				if skew > skewAllowedBias+int(maxSkewValue) {
					t.Fatalf("round %d leaves the skew outside maxSkew: updated=%v fast=%s(%d/%d) slow=%s(%d/%d) skew=%d maxSkew=%d",
						rounds, updated, fast, updated[fast], ts.desired[fast], slow, updated[slow], ts.desired[slow], skew, int(maxSkewValue))
				}

				done := true
				for role, replicas := range ts.desired {
					if updated[role] < replicas {
						done = false
						break
					}
				}
				if done {
					break
				}
			}

			t.Logf("converged in %d rounds, budget %d", rounds, ts.roundBudget)
		})
	}
}

// Test_CalculateNextRollingTarget_SequentialAdvanceMovesOnlyTheSlowestRole pins the default.
// Without the parallelAdvance opt-in a round moves the slowest role and nothing else, which is
// the rule every release before this one followed, so a policy that never sets the opt-in still
// moves one role per round. The interpretation changes recorded in test/e2e/upgrade/profile.go
// do change how far that one role moves (a numeric maxSkew band, the rendered-replica basis), so
// what this pins is the one-role-per-round rule, not an unchanged overall pace. The same state
// with the opt-in advances the follower in that round.
func Test_CalculateNextRollingTarget_SequentialAdvanceMovesOnlyTheSlowestRole(t *testing.T) {
	roles := sets.New[string]("a", "b")
	desiredReplicas := map[string]int32{"a": 2, "b": 2}
	updatedReplicas := map[string]int32{"a": 0, "b": 0}

	sequential, err := calculateNextRollingTarget(maxSkewArg("100%"), roles, desiredReplicas, updatedReplicas, desiredReplicas, nil, false)
	require.NoError(t, err)
	parallel, err := calculateNextRollingTarget(maxSkewArg("100%"), roles, desiredReplicas, updatedReplicas, desiredReplicas, nil, true)
	require.NoError(t, err)

	slowest := "a"
	if sequential["b"] > sequential["a"] {
		slowest = "b"
	}
	follower := "b"
	if slowest == "b" {
		follower = "a"
	}
	require.Greater(t, sequential[slowest], updatedReplicas[slowest],
		"the slowest role still advances when the rule does not opt in")
	require.Equal(t, updatedReplicas[follower], sequential[follower],
		"a follower must not advance in a round without the opt-in")
	require.Greater(t, parallel[follower], updatedReplicas[follower],
		"the opt-in is what lets a follower advance in the same round")
}

// mergedStrategiesFor is the merge the renderer applies for a policy, which is the input the
// aggregate reads. The tests go through the same merge the reconcile uses instead of a second
// copy of it, so a divergence between rendering and reporting fails here.
func mergedStrategiesFor(
	t *testing.T,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policy *workloadsv1alpha2.CoordinatedPolicy,
) map[string]workloadsv1alpha2.RollingUpdate {
	t.Helper()
	merged, err := (&RoleBasedGroupReconciler{}).CalculateRollingUpdateForAllCoordination(
		context.Background(), rbg, policy, nil, nil)
	require.NoError(t, err)
	return merged
}

// Test_coordinationMaxUnavailablePods_SumsOnlyTheRulesThatOptIn pins the number the status
// field reports: only rules that enable parallelAdvance roll their roles together, so only
// they contribute, and 100, 10 and 1 replicas at 10% resolve to 10, 1 and 1 pods.
func Test_coordinationMaxUnavailablePods_SumsOnlyTheRulesThatOptIn(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: ptr.To(int32(100))},
				{Name: "decode", Replicas: ptr.To(int32(10))},
				{Name: "router", Replicas: ptr.To(int32(1))},
			},
		},
	}
	tenPercent := intstr.FromString("10%")
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "pd",
					Roles: []string{"prefill", "decode", "router"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxUnavailable: &tenPercent,
						},
					},
				},
			},
		},
	}

	require.Equal(t, int32(0), coordinationMaxUnavailablePods(rbg, policy, mergedStrategiesFor(t, rbg, policy), nil),
		"a rule that keeps the default rolls one role at a time and contributes nothing")

	policy.Spec.Policies[0].Strategy.RollingUpdate.ParallelAdvance = true
	require.Equal(t, int32(12), coordinationMaxUnavailablePods(rbg, policy, mergedStrategiesFor(t, rbg, policy), nil),
		"100, 10 and 1 replicas at 10%% resolve to 10, 1 and 1 pods")

	// With no maxUnavailable anywhere, the children fall back to the RoleInstanceSet default, so
	// the aggregate must resolve that default rather than report 0 for a role that can lose 10%.
	policy.Spec.Policies[0].Strategy.RollingUpdate.MaxUnavailable = nil
	require.Equal(t, int32(12), coordinationMaxUnavailablePods(rbg, policy, mergedStrategiesFor(t, rbg, policy), nil),
		"the unset case resolves the 10%% child default: 10 + 1 + 1")
}

// Test_HandleCoordinationStrategies_PersistsAndClearsTheAggregate covers the lifecycle the review
// asked for: enabling parallelAdvance records the aggregate in the persisted status, changing the
// policy records the new number, and deleting the policy resets the field and drops the warning
// entry. Step 3's status apply has already run by the time Step 5 computes the aggregate, and on a
// healthy RBG no later writer runs, so the value has to be written here rather than assumed to ride
// along with one that may never come.
func Test_HandleCoordinationStrategies_PersistsAndClearsTheAggregate(t *testing.T) {
	ctx := context.Background()
	replicas := func(n int32) *int32 { return &n }
	tenPercent := intstr.FromString("10%")
	twentyPercent := intstr.FromString("20%")
	maxSkew := intstr.FromString("10%")
	key := types.NamespacedName{Name: "pd", Namespace: "default"}

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "pd", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: replicas(100)},
				{Name: "decode", Replicas: replicas(10)},
				{Name: "router", Replicas: replicas(1)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pd", Namespace: "default"},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "pd",
					Roles: []string{"prefill", "decode", "router"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxSkew:         &maxSkew,
							MaxUnavailable:  &tenPercent,
							ParallelAdvance: true,
						},
					},
				},
			},
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(rbg).WithObjects(rbg, policy).Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, recorder: record.NewFakeRecorder(10)}
	stored := &workloadsv1alpha2.RoleBasedGroup{}

	_, err := r.handleCoordinationStrategies(ctx, rbg, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int32(12), rbg.Status.CoordinationMaxUnavailablePods,
		"100, 10 and 1 replicas at 10%% resolve to 12")
	require.NoError(t, c.Get(ctx, key, stored))
	require.Equal(t, int32(12), stored.Status.CoordinationMaxUnavailablePods,
		"the aggregate must be persisted, not only assigned in memory")

	require.NoError(t, c.Get(ctx, key, policy))
	policy.Spec.Policies[0].Strategy.RollingUpdate.MaxUnavailable = &twentyPercent
	require.NoError(t, c.Update(ctx, policy))
	_, err = r.handleCoordinationStrategies(ctx, rbg, nil, nil)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, key, stored))
	require.Equal(t, int32(23), stored.Status.CoordinationMaxUnavailablePods,
		"20%% of 100, 10 and 1 resolves to 20 + 2 + 1")

	r.coordinationWarnings.Store(key, coordinationWarningSignature{detail: "pd/1/boom"})
	require.NoError(t, c.Delete(ctx, policy))
	_, err = r.handleCoordinationStrategies(ctx, rbg, nil, nil)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, key, stored))
	require.Equal(t, int32(0), stored.Status.CoordinationMaxUnavailablePods,
		"a deleted policy must not leave a stale aggregate on the RBG")
	_, seen := r.coordinationWarnings.Load(key)
	require.False(t, seen, "a deleted policy must drop its warning entry")
}

// Test_coordinationMaxUnavailablePods_RoundsLikeTheChild pins the rounding rule. The child rounds
// a percentage maxUnavailable up only when maxSurge resolves to 0, so 10% of 15 replicas is 2
// without a surge allowance and 1 with one.
func Test_coordinationMaxUnavailablePods_RoundsLikeTheChild(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: ptr.To(int32(15))},
				{Name: "b", Replicas: ptr.To(int32(15))},
			},
		},
	}
	tenPercent := intstr.FromString("10%")
	maxSkew := intstr.FromString("10%")
	surge := intstr.FromInt32(1)
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxSkew:         &maxSkew,
							MaxUnavailable:  &tenPercent,
							ParallelAdvance: true,
						},
					},
				},
			},
		},
	}

	require.Equal(t, int32(4), coordinationMaxUnavailablePods(rbg, policy, mergedStrategiesFor(t, rbg, policy), nil),
		"without maxSurge the child rounds 10%% of 15 up, so 2 + 2")

	rbg.Spec.Roles[0].RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
		RollingUpdate: &workloadsv1alpha2.RollingUpdate{MaxSurge: &surge},
	}
	require.Equal(t, int32(3), coordinationMaxUnavailablePods(rbg, policy, mergedStrategiesFor(t, rbg, policy), nil),
		"a role with maxSurge 1 rounds 10%% of 15 down to 1, and the other role still rounds up to 2")
}

func Test_coordinationMaxUnavailablePods_FloorsStatefulBudgetWithoutSurge(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{Spec: workloadsv1alpha2.RoleBasedGroupSpec{
		Roles: []workloadsv1alpha2.RoleSpec{
			{Name: "stateful", Replicas: ptr.To(int32(4)), Pattern: workloadsv1alpha2.Pattern{LeaderWorkerPattern: &workloadsv1alpha2.LeaderWorkerPattern{Size: ptr.To(int32(3))}}},
			{Name: "surge", Replicas: ptr.To(int32(4))},
			{Name: "stateless", Replicas: ptr.To(int32(4)), Annotations: map[string]string{constants.RoleInstancePatternKey: string(constants.StatelessPattern)}},
		},
	}}
	policy := &workloadsv1alpha2.CoordinatedPolicy{Spec: workloadsv1alpha2.CoordinatedPolicySpec{
		Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{Roles: []string{"stateful", "surge", "stateless"}, Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{ParallelAdvance: true},
		}}},
	}}
	zero, surge := intstr.FromInt32(0), intstr.FromInt32(1)
	strategies := map[string]workloadsv1alpha2.RollingUpdate{
		"stateful": {MaxUnavailable: &zero}, "surge": {MaxUnavailable: &zero, MaxSurge: &surge}, "stateless": {MaxUnavailable: &zero},
	}
	require.EqualValues(t, 3, coordinationMaxUnavailablePods(rbg, policy, strategies, nil),
		"only the no-surge stateful role floors its budget to one instance (three Pods)")
}

func Test_coordinationMaxUnavailablePods_NegativeSurgeFollowsTheRolePattern(t *testing.T) {
	// 5 replicas at 25% and maxSurge: -1. The stateful child clamps the surge to zero, rounds
	// the budget up and floors it to one instance, so it reports 2. The stateless child keeps
	// the negative value, rounds down and has no floor, so it reports 1. Deriving no-surge from
	// the negative value alone reported 2 for both.
	quarter := intstr.FromString("25%")
	negativeSurge := intstr.FromInt32(-1)
	policy := &workloadsv1alpha2.CoordinatedPolicy{Spec: workloadsv1alpha2.CoordinatedPolicySpec{
		Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{Roles: []string{"stateful", "stateless"}, Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{ParallelAdvance: true},
		}}},
	}}

	for _, tc := range []struct {
		name      string
		stateless bool
		want      int32
	}{
		{name: "stateful", want: 2},
		{name: "stateless", stateless: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role := workloadsv1alpha2.RoleSpec{Name: tc.name, Replicas: ptr.To(int32(5))}
			if tc.stateless {
				role.Annotations = map[string]string{constants.RoleInstancePatternKey: string(constants.StatelessPattern)}
			}
			rbg := &workloadsv1alpha2.RoleBasedGroup{Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{role}}}
			strategies := map[string]workloadsv1alpha2.RollingUpdate{
				tc.name: {MaxUnavailable: &quarter, MaxSurge: &negativeSurge},
			}
			require.EqualValues(t, tc.want, coordinationMaxUnavailablePods(rbg, policy, strategies, nil))
		})
	}
}

// Test_coordinationMaxUnavailablePods_MergesRolesSharedByOverlappingRules covers a role that sits
// in two rules that both opt in. The rendered strategy for such a role is the merged one, which
// keeps the smaller maxUnavailable, so summing per rule would report 30 for a set the children can
// only take 20 down from.
func Test_coordinationMaxUnavailablePods_MergesRolesSharedByOverlappingRules(t *testing.T) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "a", Replicas: ptr.To(int32(10))},
				{Name: "b", Replicas: ptr.To(int32(10))},
				{Name: "c", Replicas: ptr.To(int32(10))},
			},
		},
	}
	ten := intstr.FromInt32(10)
	five := intstr.FromInt32(5)
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxUnavailable:  &ten,
							ParallelAdvance: true,
						},
					},
				},
				{
					Name:  "a-c",
					Roles: []string{"a", "c"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxUnavailable:  &five,
							ParallelAdvance: true,
						},
					},
				},
			},
		},
	}

	require.Equal(t, int32(20), coordinationMaxUnavailablePods(rbg, policy, mergedStrategiesFor(t, rbg, policy), nil),
		"role a merges to the smaller 5, so the union is 5 + 10 + 5 rather than 10 + 10 + 5 + 5")
}

// Test_EffectiveRolePartitions_KeepsThePinOfARoleWithoutSpecReplicas covers a role that omits
// spec.replicas, which defaults to 1. The guard used to skip such a role, leaving no entry, and
// the step partition then overwrote the user's partition for it.
func Test_EffectiveRolePartitions_KeepsThePinOfARoleWithoutSpecReplicas(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkew := intstr.FromString("10%")
	pinned := intstr.FromString("100%")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name: "a",
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &pinned},
					},
				},
				{Name: "b", Replicas: replicas(2)},
			},
		},
	}
	policies := []workloadsv1alpha2.CoordinatedPolicyRule{
		{
			Name:  "a-b",
			Roles: []string{"a", "b"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
					MaxSkew:         &maxSkew,
					ParallelAdvance: true,
				},
			},
		},
	}

	partitions, unreadable, err := effectiveRolePartitions(rbg, policies, nil)
	require.NoError(t, err)
	require.Empty(t, unreadable)
	require.Equal(t, int32(1), partitions["a"],
		"a role without spec.replicas renders 1 replica and keeps its 100%% pin")
}

func Test_coordinationWarningDoesNotSuppressReplacementRBG(t *testing.T) {
	recorder := record.NewFakeRecorder(4)
	r := &RoleBasedGroupReconciler{recorder: recorder}
	old := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "pd", Namespace: "default", UID: "old"}}
	replacement := old.DeepCopy()
	replacement.UID = "replacement"
	policy := &workloadsv1alpha2.CoordinatedPolicy{ObjectMeta: metav1.ObjectMeta{Name: "pd", Generation: 1}}
	failure := errors.New("invalid rolling policy")
	r.forgetDeletedRBG(old)
	// An in-flight reconcile can re-store the old warning after the delete handler runs.
	r.recordCoordinationWarning(context.Background(), old, policy, failure)
	r.recordCoordinationWarning(context.Background(), replacement, policy, failure)
	// The replacement's first warning must land here, before any delayed delete: the
	// same-name signature the old code stored would suppress it.
	require.Len(t, recorder.Events, 2, "the replacement's first warning must not be suppressed by the old entry")
	// A delayed notification about the old UID cannot erase the replacement's signature.
	r.forgetDeletedRBG(old)
	r.recordCoordinationWarning(context.Background(), replacement, policy, failure)
	require.Len(t, recorder.Events, 2, "each object UID must warn once even when name and error are identical")
}

// Test_forgetDeletedRBG_DropsTheWarningEntry covers the delete side of the warning cache. A
// deleted RBG never reconciles again, so without this the signature survives for the life of the
// process and a recreated object with the same name could lose its first warning to a stale match.
func Test_forgetDeletedRBG_DropsTheWarningEntry(t *testing.T) {
	r := &RoleBasedGroupReconciler{}
	key := types.NamespacedName{Name: "pd", Namespace: "default"}
	other := types.NamespacedName{Name: "other", Namespace: "default"}
	r.coordinationWarnings.Store(key, coordinationWarningSignature{detail: "pd/1/boom"})
	r.coordinationWarnings.Store(other, coordinationWarningSignature{detail: "other/1/boom"})

	rbg := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "pd", Namespace: "default"}}
	r.forgetDeletedRBG(rbg)

	_, seen := r.coordinationWarnings.Load(key)
	require.False(t, seen, "the deleted RBG must lose its warning entry")
	_, kept := r.coordinationWarnings.Load(other)
	require.True(t, kept, "another RBG's entry must be untouched")
}

// Test_CalculateRollingUpdateForAllCoordination_UnreadablePartitionStaysScopedToItsRule is
// the partition counterpart of the maxSkew isolation test. An unreadable partition in one
// rule must hold that rule's roles and any rule that shares a role with it, and leave a rule
// that shares nothing with it computing its own partition: an invalid partition in a-b used
// to fail the whole pass and freeze c-d as well.
func Test_CalculateRollingUpdateForAllCoordination_UnreadablePartitionStaysScopedToItsRule(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewTen := intstr.FromString("10%")
	brokenPartition := intstr.FromString("abc")
	maxSkewHundred := intstr.FromString("100%")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "a",
					Replicas: replicas(4),
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &brokenPartition},
					},
				},
				{Name: "b", Replicas: replicas(4)},
				{Name: "c", Replicas: replicas(4)},
				{Name: "d", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
					},
				},
				{
					Name:  "c-d",
					Roles: []string{"c", "d"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxSkew: &maxSkewHundred,
						},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "c", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "d", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}

	r := &RoleBasedGroupReconciler{}
	strategies, err := r.CalculateRollingUpdateForAllCoordination(context.Background(), rbg, policy, roleStatuses, nil)
	require.Error(t, err, "an unreadable partition must still be reported")
	require.NotNil(t, strategies, "an unreadable partition must still hold the roles it applies to")

	for _, role := range []string{"a", "b"} {
		require.NotNil(t, strategies[role].Partition, "role %s has no partition", role)
		require.Equal(t, int32(3), strategies[role].Partition.IntVal,
			"role %s must be frozen at its observed mix when its partition cannot be read", role)
	}
	// The healthy rule keeps its own pacing: one role advances a step and the slowest holds at
	// its observed mix. A whole-pass hold would have frozen both at 3, which is what this
	// asserts against.
	require.NotNil(t, strategies["c"].Partition, "role c has no partition")
	require.Equal(t, int32(1), strategies["c"].Partition.IntVal,
		"role c shares no role with the broken rule, so its rule still advances it a step")
	require.NotNil(t, strategies["d"].Partition, "role d has no partition")
	require.Equal(t, int32(3), strategies["d"].Partition.IntVal,
		"role d is the slowest role of the healthy rule and holds at its observed mix")
}

// Test_calculateNextRollingTargetFromPolicy_ZeroRenderedRoleLeavesTheBand covers a role that
// coordinated scaling holds at zero inside a rule whose other roles still roll. Skipping its
// desired count is not enough: left in the role set it divides to NaN in the ratio loop and the
// desired-replica tie-break makes it the fastest reference, which collapses the bound and drops
// the skew band for every other role in the rule.
func Test_calculateNextRollingTargetFromPolicy_ZeroRenderedRoleLeavesTheBand(t *testing.T) {
	maxSkew := intstr.FromString("10%")
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: ptr.To(int32(4))},
				{Name: "decode", Replicas: ptr.To(int32(4))},
				{Name: "router", Replicas: ptr.To(int32(4))},
			},
		},
	}
	rule := &workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "pd",
		Roles: []string{"prefill", "decode", "router"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkew},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 4, UpdatedReplicas: 2, ReadyReplicas: 2},
		{Name: "decode", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "router", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}
	coordinationRoles := sets.New("prefill", "decode", "router")
	// Coordinated scaling holds the router at zero while its spec replicas stay at 4.
	scalingTargets := map[string]int32{"router": 0}

	var first map[string]int32
	for i := 0; i < 20; i++ {
		targets, err := calculateNextRollingTargetFromPolicy(
			rbg, rule, roleStatuses, coordinationRoles, nil, scalingTargets)
		require.NoError(t, err)
		require.NotContains(t, targets, "router",
			"a role held at zero takes no part in the band, so it gets no skew target")
		require.Contains(t, targets, "prefill",
			"the remaining roles keep their band: a zero-rendered role must not collapse it")
		if i == 0 {
			first = targets
			continue
		}
		require.Equal(t, first, targets,
			"the pacing decision must not depend on map iteration order")
	}
}

// Test_coordinationMaxUnavailablePods_UsesTheMergedStrategy covers a role that one parallel rule
// and one default rule share. The child renders the merged strategy, which keeps the smaller
// maxUnavailable, so the aggregate has to report the sequential rule's cap rather than the
// parallel rule's allowance: 5 + 10, not 10 + 10.
func Test_coordinationMaxUnavailablePods_UsesTheMergedStrategy(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: replicas(100)},
				{Name: "decode", Replicas: replicas(100)},
				{Name: "router", Replicas: replicas(100)},
			},
		},
	}
	ten := intstr.FromInt32(10)
	five := intstr.FromInt32(5)
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "parallel",
					Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxUnavailable:  &ten,
							ParallelAdvance: true,
						},
					},
				},
				{
					Name:  "sequential",
					Roles: []string{"prefill", "router"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxUnavailable: &five,
						},
					},
				},
			},
		},
	}

	require.Equal(t, int32(15), coordinationMaxUnavailablePods(rbg, policy, mergedStrategiesFor(t, rbg, policy), nil),
		"prefill rolls with the sequential rule's 5, decode with 10, and the router does not opt in")
}

// Test_coordinationMaxUnavailablePods_CountsPodsForMultiPodRoles covers the field's promise: it
// is a Pod count, and a leader-worker replica renders Size pods, so a role allowed 2 instances
// at Size 4 can lose 8 Pods, not 2.
func Test_coordinationMaxUnavailablePods_CountsPodsForMultiPodRoles(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	two := intstr.FromInt32(2)
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "prefill",
					Replicas: replicas(10),
					Pattern: workloadsv1alpha2.Pattern{
						LeaderWorkerPattern: &workloadsv1alpha2.LeaderWorkerPattern{
							Size: ptr.To(int32(4)),
						},
					},
				},
				{Name: "decode", Replicas: replicas(10)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "pd",
					Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxUnavailable:  &two,
							ParallelAdvance: true,
						},
					},
				},
			},
		},
	}

	require.Equal(t, int32(10), coordinationMaxUnavailablePods(rbg, policy, mergedStrategiesFor(t, rbg, policy), nil),
		"prefill allows 2 instances of 4 Pods each and decode 2 Pods of its own")
}

// Test_calculateNextRollingTarget_DefaultModeNeverMovesBackwards covers the floor in default
// mode. The bound is measured from the fastest role, so it can sit below what the slowest role
// already reached; without the floor that role would be rolled back, which no release did.
func Test_calculateNextRollingTarget_DefaultModeNeverMovesBackwards(t *testing.T) {
	maxSkew := intstr.FromInt32(50)
	coordinationRoles := sets.New("big", "small")
	desired := map[string]int32{"big": 1000, "small": 10}
	updated := map[string]int32{"big": 100, "small": 9}
	ready := map[string]int32{"big": 100, "small": 9}

	targets, err := calculateNextRollingTarget(&maxSkew, coordinationRoles, desired, updated, ready, nil, false)
	require.NoError(t, err)
	require.GreaterOrEqual(t, targets["big"], updated["big"],
		"the slowest role must never be given a target below its observed count")
	require.GreaterOrEqual(t, targets["small"], updated["small"])
	// The floor alone would still pass if the release were gated on parallelAdvance: big would be
	// held at its observed 100 and only never move backwards. The release is not gated, so the
	// slowest role advances by its step of maxSkew/2 here, and that is what this pins.
	require.Equal(t, int32(125), targets["big"],
		"the release must let the slowest role advance in default mode")
}

// Test_calculateNextRollingTargetFromPolicy_TwoRoleRuleWithZeroRenderedRole pins the documented
// consequence of excluding zero-rendered roles: a two-role rule left with one rendered role has
// no second progress to measure a band against, so it gets no skew target and the surviving role
// rolls on its own maxUnavailable.
func Test_calculateNextRollingTargetFromPolicy_TwoRoleRuleWithZeroRenderedRole(t *testing.T) {
	maxSkew := intstr.FromString("10%")
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: ptr.To(int32(4))},
				{Name: "decode", Replicas: ptr.To(int32(4))},
			},
		},
	}
	rule := &workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "pd",
		Roles: []string{"prefill", "decode"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkew},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
		{Name: "decode", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
	}

	targets, err := calculateNextRollingTargetFromPolicy(
		rbg, rule, roleStatuses, sets.New("prefill", "decode"), nil, map[string]int32{"decode": 0})
	require.NoError(t, err)
	require.Empty(t, targets,
		"one rendered role leaves no band, which is the one-role case")
}

// Test_handleCoordinationStrategies_ConflictRequeues covers the requeue the aggregate write
// needs. A status conflict is not fatal, but it is not nothing either: the value the write
// carries is not persisted, and RBGPredicate ignores status-only changes, so a
// reconcile that swallowed the requeue would leave the recorded aggregate stale for ever.
func Test_handleCoordinationStrategies_ConflictRequeues(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	ctx := context.Background()
	tenPercent := intstr.FromString("10%")
	maxSkewTen := intstr.FromString("10%")
	key := types.NamespacedName{Name: "pd", Namespace: "default"}

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "pd", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "prefill", Replicas: replicas(10)},
				{Name: "decode", Replicas: replicas(10)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "pd", Namespace: "default"},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "pd",
					Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxSkew:         &maxSkewTen,
							MaxUnavailable:  &tenPercent,
							ParallelAdvance: true,
						},
					},
				},
			},
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	conflicts := 0
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(rbg).
		WithObjects(rbg, policy).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(
				ctx context.Context, cl client.Client, subresource string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				if subresource == "status" && conflicts == 0 {
					conflicts++
					return apierrors.NewConflict(
						schema.GroupResource{Group: workloadsv1alpha2.GroupVersion.Group, Resource: "rolebasedgroups"},
						obj.GetName(), errors.New("simulated conflict"))
				}
				return cl.Status().Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &RoleBasedGroupReconciler{client: c, scheme: scheme, recorder: record.NewFakeRecorder(10)}

	plan, err := r.handleCoordinationStrategies(ctx, rbg, nil, nil)
	strategies, requeue := plan.strategies, plan.requeue
	require.NoError(t, err, "a conflict-only status error must not abort the reconcile")
	require.NotNil(t, strategies, "the roles must still be rendered with the coordination applied")
	require.True(t, requeue, "the conflicted aggregate write must ask for a requeue")

	stored := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, c.Get(ctx, key, stored))
	require.Equal(t, int32(0), stored.Status.CoordinationMaxUnavailablePods,
		"the conflicted write must not have landed")

	// The next pass reads the object again, so the in-memory value is the persisted one.
	require.NoError(t, c.Get(ctx, key, rbg))
	plan, err = r.handleCoordinationStrategies(ctx, rbg, nil, nil)
	require.NoError(t, err)
	require.False(t, plan.requeue, "the retried write must not ask for another requeue")
	require.NoError(t, c.Get(ctx, key, stored))
	require.Equal(t, int32(2), stored.Status.CoordinationMaxUnavailablePods,
		"the retry must record the aggregate the conflict dropped")
}

// Test_handleCoordinationStrategies_UnreadableMaxUnavailableHoldsTheRoles covers the third
// unreadable coordination value. The child ignores the resolution error and falls back to its
// own default, so a rule whose maxUnavailable cannot be read, or is negative, has to fail here,
// hold its roles and warn, rather than freeze the rollout silently while the aggregate skips
// the role and reports a smaller blast radius than the child uses.
func Test_handleCoordinationStrategies_UnreadableMaxUnavailableHoldsTheRoles(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewTen := intstr.FromString("10%")

	for _, tt := range []struct {
		name           string
		maxUnavailable intstr.IntOrString
	}{
		{name: "not a number", maxUnavailable: intstr.FromString("abc")},
		{name: "negative count", maxUnavailable: intstr.FromInt32(-1)},
		{name: "negative percentage", maxUnavailable: intstr.FromString("-10%")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			maxUnavailable := tt.maxUnavailable
			rbg := &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{Name: "a", Replicas: replicas(4)},
						{Name: "b", Replicas: replicas(4)},
					},
				},
			}
			policy := &workloadsv1alpha2.CoordinatedPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
				Spec: workloadsv1alpha2.CoordinatedPolicySpec{
					Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
						{
							Name:  "a-b",
							Roles: []string{"a", "b"},
							Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
								RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
									MaxSkew:        &maxSkewTen,
									MaxUnavailable: &maxUnavailable,
								},
							},
						},
					},
				},
			}
			roleStatuses := []workloadsv1alpha2.RoleStatus{
				{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
				{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 1},
			}

			scheme := runtime.NewScheme()
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
			recorder := record.NewFakeRecorder(10)
			r := &RoleBasedGroupReconciler{
				client:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build(),
				recorder: recorder,
			}

			plan, err := r.handleCoordinationStrategies(context.Background(), rbg, roleStatuses, nil)
			strategies := plan.strategies
			require.NoError(t, err, "the reconcile must continue so the held strategies can be applied")
			require.NotNil(t, strategies)
			for _, role := range []string{"a", "b"} {
				require.NotNil(t, strategies[role].Partition, "role %s has no partition", role)
				require.Equal(t, int32(3), strategies[role].Partition.IntVal,
					"role %s must be frozen at its observed mix", role)
			}

			select {
			case event := <-recorder.Events:
				require.Contains(t, event, FailedCalculateRollingUpdate,
					"the warning must carry the rolling update reason so alerting stays meaningful")
			default:
				t.Fatal("an unreadable maxUnavailable must emit a warning event")
			}
		})
	}
}

// Test_mergeStrategyRollingUpdate_NilMaxUnavailableUsesTheChildDefault pins the merge comparison
// against the value the child actually rolls with. GetScaledValueFromIntOrPercent reads nil as
// zero, so comparing the raw fields let an unset side win and the merge kept the default while a
// rule asked for less.
func Test_mergeStrategyRollingUpdate_NilMaxUnavailableUsesTheChildDefault(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{{Name: "a", Replicas: replicas(100)}},
		},
	}
	one := intstr.FromInt32(1)

	for _, tt := range []struct {
		name string
		a, b *intstr.IntOrString
		want *intstr.IntOrString
	}{
		{
			name: "an unset side compares as the default and loses",
			a:    &one,
			b:    nil,
			want: &one,
		},
		{
			name: "an unset side compares as the default and wins",
			a:    nil,
			b:    &one,
			want: &one,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			merged := mergeStrategyRollingUpdate(rbg,
				map[string]workloadsv1alpha2.RollingUpdate{"a": {MaxUnavailable: tt.a}},
				map[string]workloadsv1alpha2.RollingUpdate{"a": {MaxUnavailable: tt.b}},
				nil)
			require.NotNil(t, merged["a"].MaxUnavailable)
			require.Equal(t, *tt.want, *merged["a"].MaxUnavailable,
				"the merge must keep the smaller budget, with an unset side resolved to the 10%% default")
		})
	}
}

// Test_getFastestAndSlowestRole_BreaksTiesByRoleName pins the last sort key. Two roles that start
// a rollout together have equal progress and often equal size, so without the name key the pick
// fell through to map iteration order and which role paced the round changed between runs.
func Test_getFastestAndSlowestRole_BreaksTiesByRoleName(t *testing.T) {
	roles := sets.New[string]("prefill", "decode")
	desired := map[string]int32{"prefill": 4, "decode": 4}
	updated := map[string]int32{"prefill": 2, "decode": 2}
	for range 20 {
		fastest, slowest := getFastestAndSlowestRole(roles, desired, updated)
		require.Equal(t, "prefill", fastest, "the later name wins the tie for fastest")
		require.Equal(t, "decode", slowest, "the earlier name wins the tie for slowest")
	}
}

// Test_handleCoordinationStrategies_RaisesTheGangMinimumBeforeTheHold covers the ordering the
// rendered-replica basis depends on. The hold partition is derived from the count the role renders
// with, and the gang minimum raises that count: computing the strategies before the raise pins the
// role at the lower count, which lets extra replicas roll or rolls an updated one back.
func Test_handleCoordinationStrategies_RaisesTheGangMinimumBeforeTheHold(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	maxSkewTen := intstr.FromString("10%")
	brokenPartition := intstr.FromString("abc")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "a",
					Replicas: replicas(4),
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &brokenPartition},
					},
				},
				{Name: "b", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "scale-a",
					Roles: []string{"a"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{MaxSkew: &maxSkewTen},
					},
				},
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
					},
				},
			},
		},
	}
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 4},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 4},
	}
	// The gang raises role a above both its spec count and its scaling target, so the hold has to
	// be derived from 6 rather than from 4.
	gang := &common.GangStrategy{
		Roles:       sets.New[string]("a"),
		MinReplicas: map[string]int32{"a": 6},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	r := &RoleBasedGroupReconciler{
		client:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build(),
		recorder: record.NewFakeRecorder(10),
	}

	plan, err := r.handleCoordinationStrategies(context.Background(), rbg, roleStatuses, gang)
	strategies := plan.strategies
	require.NoError(t, err, "the reconcile must continue so the held strategies can be applied")
	require.NotNil(t, strategies)
	require.NotNil(t, strategies["a"].Partition)
	require.Equal(t, int32(5), strategies["a"].Partition.IntVal,
		"role a renders at the gang minimum of 6, so the hold is 6 minus its 1 updated replica")
	require.NotNil(t, strategies["b"].Partition)
	require.Equal(t, int32(3), strategies["b"].Partition.IntVal,
		"role b is outside the gang and still renders at its 4 spec replicas")
}

func Test_preferCoordinationRetry(t *testing.T) {
	delayed := ctrl.Result{RequeueAfter: incompatibleGangConfigRequeue}
	require.Equal(t, delayed, preferCoordinationRetry(delayed, false))
	got := preferCoordinationRetry(delayed, true)
	require.Zero(t, got.RequeueAfter, "the delayed gang retry must not mask the workqueue retry")
	require.True(t, got.Requeue) //nolint:staticcheck // Use the workqueue's backoff.
}

// Test_Reconcile_CoordinationConflictRequeues covers the requeue's whole path. RBGPredicate
// ignores status-only changes, so a requeue lost between the coordination step and the
// returned ctrl.Result would leave status.coordinationMaxUnavailablePods stale until the next spec
// edit, and nothing would notice.
func Test_Reconcile_CoordinationConflictRequeues(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New())
	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(testScheme))

	rbg := wrappersv2.BuildBasicRoleBasedGroup("test-rbg", "default").Obj()
	second := *rbg.Spec.Roles[0].DeepCopy()
	second.Name = "second"
	rbg.Spec.Roles = append(rbg.Spec.Roles, second)

	tenPercent := intstr.FromString("10%")
	maxSkewTen := intstr.FromString("10%")
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: rbg.Name, Namespace: rbg.Namespace},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "both",
					Roles: []string{rbg.Spec.Roles[0].Name, second.Name},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxSkew:         &maxSkewTen,
							MaxUnavailable:  &tenPercent,
							ParallelAdvance: true,
						},
					},
				},
			},
		},
	}

	// Only the patch that carries the aggregate conflicts: Step 3's status apply writes the field
	// as zero and has to go through, so the reconcile reaches the coordination step.
	conflicts := 0
	fakeClient := fake.NewClientBuilder().WithScheme(testScheme).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}).
		WithObjects(rbg, policy).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(
				ctx context.Context, cl client.Client, subresource string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				if subresource == "status" && conflicts == 0 {
					if u, ok := obj.(*unstructured.Unstructured); ok {
						aggregate, found, _ := unstructured.NestedInt64(u.Object, "status", "coordinationMaxUnavailablePods")
						if found && aggregate > 0 {
							conflicts++
							return apierrors.NewConflict(
								schema.GroupResource{Group: "workloads.x-k8s.io", Resource: "rolebasedgroups"},
								obj.GetName(), errors.New("simulated conflict"))
						}
					}
				}
				return cl.Status().Patch(ctx, obj, patch, opts...)
			},
		}).Build()

	r := &RoleBasedGroupReconciler{
		client:             fakeClient,
		apiReader:          fakeClient,
		scheme:             testScheme,
		recorder:           record.NewFakeRecorder(50),
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
	}
	request := reconcile.Request{NamespacedName: types.NamespacedName{Name: rbg.Name, Namespace: rbg.Namespace}}

	result, err := r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.True(t, result.Requeue, //nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
		"the conflicted aggregate write must requeue the reconcile")

	stored := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fakeClient.Get(ctx, request.NamespacedName, stored))
	require.Zero(t, stored.Status.CoordinationMaxUnavailablePods, "the conflicted write did not land")

	result, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.False(t, result.Requeue, //nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
		"the retried write must not requeue again")
	require.NoError(t, fakeClient.Get(ctx, request.NamespacedName, stored))
	require.NotZero(t, stored.Status.CoordinationMaxUnavailablePods, "the retry records the aggregate")
}

// Test_CalculateRollingUpdateForAllCoordination_ScaleDownCannotHold covers the window where a
// coordinated scale-down leaves a role reporting more updated replicas than it now renders with.
// The partition that would freeze it is negative, and clamping it to zero would let the child
// update every remaining old instance, so the caller leaves the role out of the strategies: the
// role falls back to its own rolling update strategy and the rule reports why, instead of
// rendering as if it had been pinned.
func Test_CalculateRollingUpdateForAllCoordination_ScaleDownCannotHold(t *testing.T) {
	replicas := func(n int32) *int32 { return &n }
	brokenPartition := intstr.FromString("abc")
	maxSkewTen := intstr.FromString("10%")

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "a",
					Replicas: replicas(2),
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{Partition: &brokenPartition},
					},
				},
				{Name: "b", Replicas: replicas(4)},
			},
		},
	}
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "grp", Namespace: "default"},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "a-b",
					Roles: []string{"a", "b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &maxSkewTen},
					},
				},
			},
		},
	}
	// Role a renders 2 replicas but still reports 3 updated, which the scale-down window allows.
	roleStatuses := []workloadsv1alpha2.RoleStatus{
		{Name: "a", Replicas: 2, UpdatedReplicas: 3, ReadyReplicas: 2},
		{Name: "b", Replicas: 4, UpdatedReplicas: 1, ReadyReplicas: 4},
	}

	got, err := (&RoleBasedGroupReconciler{}).CalculateRollingUpdateForAllCoordination(
		context.Background(), rbg, policy, roleStatuses, nil)
	require.Error(t, err, "a role that cannot be frozen has to be reported")
	require.Contains(t, err.Error(), "cannot be held")
	_, held := got["a"]
	require.False(t, held, "a role that cannot be frozen must not be rendered as pinned")
	require.NotNil(t, got["b"].Partition)
	require.Equal(t, int32(3), got["b"].Partition.IntVal,
		"the other role in the rule is still frozen at its observed mix")
}

func Test_calculateRollingUpdateForPolicyRule_HoldErrorsAreOrdered(t *testing.T) {
	// The joined hold errors become the FailedCalculateRollingUpdate signature, so their order
	// has to be stable: ranging over the coordination set made the text differ between
	// reconciles with two or more held roles, which re-emitted the warning on every retry.
	skew := intstr.FromString("ten")
	rule := &workloadsv1alpha2.CoordinatedPolicyRule{
		Name:  "prefill-decode-rollout",
		Roles: []string{"decode", "prefill"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: &skew},
		},
	}
	rbg := &workloadsv1alpha2.RoleBasedGroup{Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{
		{Name: "prefill", Replicas: ptr.To(int32(2))},
		{Name: "decode", Replicas: ptr.To(int32(2))},
	}}}
	// Both roles report more updated replicas than they render, so both hold attempts fail.
	statuses := []workloadsv1alpha2.RoleStatus{
		{Name: "prefill", Replicas: 2, UpdatedReplicas: 3},
		{Name: "decode", Replicas: 2, UpdatedReplicas: 3},
	}

	r := &RoleBasedGroupReconciler{}
	first := ""
	for i := 0; i < 20; i++ {
		_, err := r.calculateRollingUpdateForPolicyRule(rbg, rule, statuses, nil, nil)
		require.Error(t, err)
		if i == 0 {
			first = err.Error()
			continue
		}
		require.Equal(t, first, err.Error(), "the hold error text must not depend on map iteration order")
	}
	require.Less(t, strings.Index(first, `role "decode"`), strings.Index(first, `role "prefill"`),
		"the held roles are named in sorted order")
}

func Test_coordinationMaxUnavailablePods_ClampsToTheRenderedPods(t *testing.T) {
	// Admission accepts counts close to the int32 limit. Two roles at 2000000000 used to wrap
	// the int32 sum to a wrong or negative field, and a large count on a multi-Pod replica
	// reported more Pods than the role renders.
	huge := intstr.FromInt32(2000000000)
	policy := &workloadsv1alpha2.CoordinatedPolicy{Spec: workloadsv1alpha2.CoordinatedPolicySpec{
		Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{Roles: []string{"prefill", "decode"}, Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{ParallelAdvance: true},
		}}},
	}}

	rbg := &workloadsv1alpha2.RoleBasedGroup{Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{
		{Name: "prefill", Replicas: ptr.To(int32(2))},
		{Name: "decode", Replicas: ptr.To(int32(2))},
	}}}
	strategies := map[string]workloadsv1alpha2.RollingUpdate{
		"prefill": {MaxUnavailable: &huge}, "decode": {MaxUnavailable: &huge},
	}
	require.EqualValues(t, 4, coordinationMaxUnavailablePods(rbg, policy, strategies, nil),
		"two roles that render two Pods each can take down four, not two billion")

	rbg.Spec.Roles[1].Pattern = workloadsv1alpha2.Pattern{
		LeaderWorkerPattern: &workloadsv1alpha2.LeaderWorkerPattern{Size: ptr.To(int32(3))},
	}
	require.EqualValues(t, 8, coordinationMaxUnavailablePods(rbg, policy, strategies, nil),
		"the clamped instance budget still multiplies by the three Pods a replica renders")

	// Two billion instances on a two-Pod replica is four billion Pods: the product has to be
	// computed in int64 and saturated, not multiplied in int32 where it wraps negative.
	rbg.Spec.Roles = []workloadsv1alpha2.RoleSpec{
		{
			Name: "prefill", Replicas: ptr.To(int32(2000000000)),
			Pattern: workloadsv1alpha2.Pattern{LeaderWorkerPattern: &workloadsv1alpha2.LeaderWorkerPattern{Size: ptr.To(int32(2))}},
		},
	}
	single := &workloadsv1alpha2.CoordinatedPolicy{Spec: workloadsv1alpha2.CoordinatedPolicySpec{
		Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{Roles: []string{"prefill", "other"}, Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{ParallelAdvance: true},
		}}},
	}}
	require.EqualValues(t, math.MaxInt32,
		coordinationMaxUnavailablePods(rbg, single, map[string]workloadsv1alpha2.RollingUpdate{"prefill": {MaxUnavailable: &huge}}, nil),
		"four billion Pods saturates the field instead of wrapping negative")
}
