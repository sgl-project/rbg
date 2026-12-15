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

package dependency

import (
	"context"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// TestDependencyOrder tests the DependencyOrder function with various dependency scenarios
func TestDependencyOrder(t *testing.T) {
	tests := []struct {
		name         string
		dependencies map[string][]string
		want         [][]string
		wantErr      bool
	}{
		{
			name: "simple chain",
			dependencies: map[string][]string{
				"a": {"b"},
				"b": {"c"},
				"c": {},
			},
			want: [][]string{
				{"c"},
				{"b"},
				{"a"},
			},
			wantErr: false,
		},
		{
			name: "no dependencies",
			dependencies: map[string][]string{
				"a": {},
				"b": {},
				"c": {},
			},
			want: [][]string{
				{"a", "b", "c"},
			},
			wantErr: false,
		},
		{
			name: "cycle detection",
			dependencies: map[string][]string{
				"a": {"b"},
				"b": {"c"},
				"c": {"a"},
			},
			want:    nil,
			wantErr: true,
		},
		{
			name: "cycle detection",
			dependencies: map[string][]string{
				"a": {"b"},
				"b": {},
				"c": {"d"},
				"d": {"c"},
			},
			want:    nil,
			wantErr: true,
		},
		{
			name: "same dependencies",
			dependencies: map[string][]string{
				"a": {"c"},
				"b": {"c"},
				"c": {},
			},
			want: [][]string{
				{"c"},
				{"a", "b"},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				ctx := log.IntoContext(context.TODO(), klog.NewKlogr())
				got, err := dependencyOrder(ctx, tt.dependencies)
				if tt.wantErr && err == nil {
					t.Errorf("DependencyOrder() expected error for cycle")
				}
				if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
					t.Errorf("DependencyOrder() = %v, want %v", got, tt.want)
				}
			},
		)
	}
}

func TestDefaultDependencyManager_SortRoles_EmptyRoles(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	client := fake.NewClientBuilder().Build()
	manager := NewDefaultDependencyManager(scheme, client)

	tests := []struct {
		name     string
		rbg      *workloadsv1alpha2.RoleBasedGroup
		wantErr  bool
		expected [][]*workloadsv1alpha2.RoleSpec
	}{
		{
			name:    "empty roles",
			rbg:     &workloadsv1alpha2.RoleBasedGroup{},
			wantErr: false,
		},
		{
			name: "no dependency",
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{
							Name: "role1",
						},
						{
							Name: "role2",
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "valid dependency",
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{
							Name:         "role1",
							Dependencies: []string{"role2"},
						},
						{
							Name: "role2",
						},
					},
				},
			},
			wantErr: false,
			expected: [][]*workloadsv1alpha2.RoleSpec{
				{
					{Name: "role2"},
				},
				{
					{Name: "role1", Dependencies: []string{"role2"}},
				},
			},
		},
		{
			name: "invalid dependency",
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{
							Name:         "role1",
							Dependencies: []string{"role2"},
						},
						{
							Name:         "role2",
							Dependencies: []string{"role1"},
						},
					},
				},
			},
			wantErr: true,
		},
		{
			name: "same dependency",
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{
							Name:         "role1",
							Dependencies: []string{"role3"},
						},
						{
							Name:         "role2",
							Dependencies: []string{"role3"},
						},
						{
							Name: "role3",
						},
					},
				},
			},
			wantErr: false,
			expected: [][]*workloadsv1alpha2.RoleSpec{
				{
					{Name: "role3"},
				},
				{
					{Name: "role1", Dependencies: []string{"role3"}},
					{Name: "role2", Dependencies: []string{"role3"}},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result, err := manager.SortRoles(context.TODO(), tt.rbg)
				assert.Equal(t, tt.wantErr, err != nil)

				if tt.expected != nil {
					assert.Equal(t, tt.expected, result)
				}
			},
		)
	}
}

func TestDefaultDependencyManager_CheckDependencyReady(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// The dependency's workload is one the RBG below already controls.
	ownerRef := metav1.OwnerReference{
		APIVersion: workloadsv1alpha2.GroupVersion.String(),
		Kind:       "RoleBasedGroup",
		Name:       "test-rbg",
		UID:        "test-rbg-uid",
		Controller: ptr.To(true),
	}
	maxSkewPolicy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rbg", Namespace: "default"},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
				Name:  "skew-rule",
				Roles: []string{"role1", "role2"},
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
						MaxSkew: ptr.To(intstr.FromString("10%")),
					},
				},
			}},
		},
	}

	tests := []struct {
		name        string
		set         *workloadsv1alpha2.RoleInstanceSet
		policy      *workloadsv1alpha2.CoordinatedPolicy
		wantErr     bool
		expectReady bool
	}{
		{
			name: "dependency ready",
			set: &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-rbg-role2",
					Namespace:       "default",
					OwnerReferences: []metav1.OwnerReference{ownerRef},
				},
				Spec: workloadsv1alpha2.RoleInstanceSetSpec{
					Replicas: ptr.To(int32(2)),
				},
				Status: workloadsv1alpha2.RoleInstanceSetStatus{
					ReadyReplicas: 2,
					Replicas:      2,
				},
			},
			wantErr:     false,
			expectReady: true,
		},
		{
			name: "dependency not ready",
			set: &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-rbg-role2",
					Namespace:       "default",
					OwnerReferences: []metav1.OwnerReference{ownerRef},
				},
				Spec: workloadsv1alpha2.RoleInstanceSetSpec{
					Replicas: ptr.To(int32(2)),
				},
				Status: workloadsv1alpha2.RoleInstanceSetStatus{
					ReadyReplicas: 1,
					Replicas:      2,
				},
			},
			wantErr:     false,
			expectReady: false,
		},
		{
			name: "dependency rolling without maxSkew blocks downstream",
			set: &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbg-role2", Namespace: "default", OwnerReferences: []metav1.OwnerReference{ownerRef}},
				Spec:       workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To(int32(2))},
				Status: workloadsv1alpha2.RoleInstanceSetStatus{
					ReadyReplicas: 1, Replicas: 2, CurrentRevision: "r1", UpdateRevision: "r2",
					UpdatedReplicas: 1, ExpectedUpdatedReplicas: 2,
				},
			},
			expectReady: false,
		},
		{
			name: "dependency rolling with maxSkew and readyReplicas 0 blocks downstream",
			set: &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbg-role2", Namespace: "default", OwnerReferences: []metav1.OwnerReference{ownerRef}},
				Spec:       workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To(int32(2))},
				Status: workloadsv1alpha2.RoleInstanceSetStatus{
					ReadyReplicas: 0, Replicas: 2, CurrentRevision: "r1", UpdateRevision: "r2",
					UpdatedReplicas: 1, ExpectedUpdatedReplicas: 2,
				},
			},
			policy:      maxSkewPolicy,
			expectReady: false,
		},
		{
			name: "dependency rolling with maxSkew unblocks downstream",
			set: &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbg-role2", Namespace: "default", OwnerReferences: []metav1.OwnerReference{ownerRef}},
				Spec:       workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To(int32(2))},
				Status: workloadsv1alpha2.RoleInstanceSetStatus{
					ReadyReplicas: 1, Replicas: 2, CurrentRevision: "r1", UpdateRevision: "r2",
					UpdatedReplicas: 1, ExpectedUpdatedReplicas: 2,
				},
			},
			policy:      maxSkewPolicy,
			expectReady: true,
		},
	}

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg",
			Namespace: "default",
			UID:       "test-rbg-uid",
		},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:         "role1",
					Dependencies: []string{"role2"},
				},
				{
					Name:     "role2",
					Replicas: ptr.To(int32(2)),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.set)
				if tt.policy != nil {
					builder = builder.WithObjects(tt.policy)
				}
				client := builder.Build()
				dependencyManager := NewDefaultDependencyManager(scheme, client)

				ctx := log.IntoContext(context.TODO(), zap.New().WithValues("env", "test"))
				ready, err := dependencyManager.CheckDependencyReady(ctx, rbg, &rbg.Spec.Roles[0])
				assert.Equal(t, err != nil, tt.wantErr)
				assert.Equal(t, ready, tt.expectReady)
			},
		)
	}
}
