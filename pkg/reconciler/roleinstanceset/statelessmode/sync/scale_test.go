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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
)

func newScaleTestSet(t *testing.T, alloc *portallocator.PortAllocation) *workloadsv1alpha2.RoleInstanceSet {
	t.Helper()
	component := workloadsv1alpha2.RoleInstanceComponent{
		Name: "worker",
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx:1.0"}}},
		},
	}
	if alloc != nil {
		raw, err := json.Marshal(&portallocator.PortAllocatorConfig{Allocations: []portallocator.PortAllocation{*alloc}})
		require.NoError(t, err)
		component.Template.Annotations = map[string]string{portallocator.PortAllocatorAnnotationKey: string(raw)}
	}
	return &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-set", Namespace: "default", UID: "test-set-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Components: []workloadsv1alpha2.RoleInstanceComponent{component},
				},
			},
		},
	}
}

// A port allocation failure in the update revision does not hold back the
// current-revision instances of the same scale-up: they are created, the
// failed one is not, and the allocation error is returned.
func TestCreateInstancesCreatesBuiltInstancesOnPortAllocationError(t *testing.T) {
	currentSet := newScaleTestSet(t, nil)
	updateSet := newScaleTestSet(t, &portallocator.PortAllocation{
		Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped,
	})
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	rc := New(c, record.NewFakeRecorder(16)).(*realControl)
	t.Cleanup(func() { utils.ScaleExpectations.DeleteExpectations(utils.GetControllerKey(updateSet)) })

	modified, err := rc.createInstances(2, 1, currentSet, updateSet, "current-rev", "update-rev", []string{"a", "b"})

	require.True(t, modified)
	require.ErrorIs(t, err, portallocator.ErrRoleScopedPortNotFound)
	require.Contains(t, err.Error(), "revision update-rev")
	require.NotContains(t, err.Error(), "test-set-b")
	list := &workloadsv1alpha2.RoleInstanceList{}
	require.NoError(t, c.List(context.Background(), list))
	require.Len(t, list.Items, 1)
	require.Equal(t, "test-set-a", list.Items[0].Name)
}

// When nothing can be built, nothing is created and the error is returned. The
// failed scale-out still reports modified so the reconciler skips the update
// pass for this reconcile.
func TestCreateInstancesCreatesNothingWhenEveryAllocationFails(t *testing.T) {
	set := newScaleTestSet(t, &portallocator.PortAllocation{
		Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped,
	})
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	rc := New(c, record.NewFakeRecorder(16)).(*realControl)
	t.Cleanup(func() { utils.ScaleExpectations.DeleteExpectations(utils.GetControllerKey(set)) })

	modified, err := rc.createInstances(2, 2, set, set, "rev", "rev", []string{"a", "b"})

	require.True(t, modified)
	require.ErrorIs(t, err, portallocator.ErrRoleScopedPortNotFound)
	list := &workloadsv1alpha2.RoleInstanceList{}
	require.NoError(t, c.List(context.Background(), list))
	require.Empty(t, list.Items)
}

// When every Create fails and no allocation failed, the scale-out still
// reports modified, so the reconciler skips the update pass instead of
// specified-deleting old-revision instances whose replacements do not exist.
func TestCreateInstancesReportsModifiedWhenEveryCreateFails(t *testing.T) {
	set := newScaleTestSet(t, nil)
	createErr := errors.New("create rejected")
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return createErr
		},
	}).Build()
	rc := New(c, record.NewFakeRecorder(16)).(*realControl)
	t.Cleanup(func() { utils.ScaleExpectations.DeleteExpectations(utils.GetControllerKey(set)) })

	modified, err := rc.createInstances(2, 2, set, set, "rev", "rev", []string{"a", "b"})

	require.True(t, modified)
	require.ErrorIs(t, err, createErr)
	list := &workloadsv1alpha2.RoleInstanceList{}
	require.NoError(t, c.List(context.Background(), list))
	require.Empty(t, list.Items)
}

// An allocation failure in one revision and a creation failure for an instance
// that did build are both returned, matching errors.Is, on one line: the
// message goes into the Progressing condition and the Warning event.
func TestCreateInstancesKeepsAllocationAndCreateErrorsOnOneLine(t *testing.T) {
	currentSet := newScaleTestSet(t, nil)
	updateSet := newScaleTestSet(t, &portallocator.PortAllocation{
		Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped,
	})
	createErr := errors.New("create rejected")
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return createErr
		},
	}).Build()
	rc := New(c, record.NewFakeRecorder(16)).(*realControl)
	t.Cleanup(func() { utils.ScaleExpectations.DeleteExpectations(utils.GetControllerKey(updateSet)) })

	modified, err := rc.createInstances(2, 1, currentSet, updateSet, "current-rev", "update-rev", []string{"a", "b"})

	require.True(t, modified)
	require.ErrorIs(t, err, portallocator.ErrRoleScopedPortNotFound)
	require.ErrorIs(t, err, createErr)
	require.NotContains(t, err.Error(), "\n")
}
