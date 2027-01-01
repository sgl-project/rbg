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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// Verifies failure isolation through the real API server and workload writes.
// The injected admission failure affects only a's main-resource update. Its
// stored Ready status remains intact, so d and e test direct and transitive gating.
func TestReconcileRolesEnvtestIsolatesFailures(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run the API server failure-isolation test")
	}
	env := &envtest.Environment{
		UseExistingCluster: ptr.To(false), ErrorIfCRDPathMissing: true,
		CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	direct, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := context.Background()
	role := func(name string, deps ...string) workloadsv1alpha2.RoleSpec {
		return wrappersv2.BuildStandaloneRole(name).WithReplicas(1).WithDependencies(deps).Obj()
	}
	group := wrappersv2.BuildBasicRoleBasedGroup("isolation", "default").WithRoles([]workloadsv1alpha2.RoleSpec{
		role("a"), role("b"), role("d", "a"), role("e", "d"), role("c", "b"),
	}).Obj()
	group.UID = ""
	require.NoError(t, direct.Create(ctx, group))
	group.APIVersion = workloadsv1alpha2.GroupVersion.String()
	group.Kind = "RoleBasedGroup"

	denyA := false
	admissionErr := apierrors.NewForbidden(schema.GroupResource{
		Group: workloadsv1alpha2.GroupVersion.Group, Resource: "roleinstancesets",
	}, "isolation-a", fmt.Errorf("test admission rejected the update"))
	c := interceptor.NewClient(direct, interceptor.Funcs{
		Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if denyA && obj.GetName() == "isolation-a" {
				return admissionErr
			}
			return underlying.Patch(ctx, obj, patch, opts...)
		},
		Apply: func(ctx context.Context, underlying client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			named, _ := obj.(interface{ GetName() string })
			if denyA && named != nil && named.GetName() == "isolation-a" {
				return admissionErr
			}
			return underlying.Apply(ctx, obj, opts...)
		},
	})
	r := &RoleBasedGroupReconciler{
		client: c, apiReader: direct, scheme: scheme, recorder: record.NewFakeRecorder(50),
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
	}
	markReady := func(names ...string) {
		for _, name := range names {
			set := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, direct.Get(ctx, types.NamespacedName{Namespace: "default", Name: "isolation-" + name}, set))
			replicas := *set.Spec.Replicas
			set.Status.ReadyReplicas = replicas
			set.Status.UpdatedReplicas = replicas
			set.Status.UpdatedReadyReplicas = replicas
			set.Status.Replicas = replicas
			require.NoError(t, direct.Status().Update(ctx, set))
		}
	}

	// Bootstrap the real workloads in dependency order.
	initialErr := r.reconcileRoles(ctx, group, nil, nil, nil)
	require.ErrorContains(t, initialErr, "dependencies not met")
	markReady("a", "b")
	require.ErrorContains(t, r.reconcileRoles(ctx, group, nil, nil, nil), "dependencies not met")
	markReady("c", "d")
	require.NoError(t, r.reconcileRoles(ctx, group, nil, nil, nil))
	markReady("e")

	group.Spec.Roles[0].StandalonePattern.Template.Annotations = map[string]string{"test.example.com/attempt": "two"}
	aAttempt := func() string {
		set := &workloadsv1alpha2.RoleInstanceSet{}
		require.NoError(t, direct.Get(ctx, types.NamespacedName{Namespace: "default", Name: "isolation-a"}, set))
		return set.Spec.RoleInstanceTemplate.Components[0].Template.Annotations["test.example.com/attempt"]
	}

	denyA = true
	for range 2 {
		err = r.reconcileRoles(ctx, group, nil, map[string]int32{"c": 3, "d": 2, "e": 2}, nil)
		require.ErrorIs(t, err, admissionErr)
		require.Equal(t, []error{admissionErr}, withoutConflicts(err))
		require.Empty(t, aAttempt(), "a must retain its last successfully applied template")
		for name, want := range map[string]int32{"a": 1, "b": 1, "c": 3, "d": 1, "e": 1} {
			set := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, direct.Get(ctx, types.NamespacedName{Namespace: "default", Name: "isolation-" + name}, set))
			require.Equal(t, want, *set.Spec.Replicas, "stored replicas for role %s", name)
		}
	}

	denyA = false
	require.ErrorContains(t, r.reconcileRoles(ctx, group, nil, map[string]int32{"c": 3, "d": 2, "e": 2}, nil), "dependencies not met")
	for name, want := range map[string]int32{"a": 1, "b": 1, "c": 3, "d": 2, "e": 1} {
		set := &workloadsv1alpha2.RoleInstanceSet{}
		require.NoError(t, direct.Get(ctx, types.NamespacedName{Namespace: "default", Name: "isolation-" + name}, set))
		require.Equal(t, want, *set.Spec.Replicas, "intermediate recovered replicas for role %s", name)
	}
	require.Equal(t, "two", aAttempt(), "a must accept its pending template after recovery")
	markReady("d")
	require.NoError(t, r.reconcileRoles(ctx, group, nil, map[string]int32{"c": 3, "d": 2, "e": 2}, nil))
	for name, want := range map[string]int32{"a": 1, "b": 1, "c": 3, "d": 2, "e": 2} {
		set := &workloadsv1alpha2.RoleInstanceSet{}
		require.NoError(t, direct.Get(ctx, types.NamespacedName{Namespace: "default", Name: "isolation-" + name}, set))
		require.Equal(t, want, *set.Spec.Replicas, "recovered replicas for role %s", name)
	}
}
