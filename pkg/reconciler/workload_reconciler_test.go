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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

func TestNewWorkloadReconciler(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	for _, tc := range []struct {
		name      string
		workload  workloadsv1alpha2.WorkloadSpec
		wantError bool
	}{
		{
			name:      "RoleInstanceSet",
			workload:  workloadsv1alpha2.WorkloadSpec{APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleInstanceSet"},
			wantError: false,
		},
		{
			name:      "Deployment is removed",
			workload:  workloadsv1alpha2.WorkloadSpec{APIVersion: "apps/v1", Kind: "Deployment"},
			wantError: true,
		},
		{
			name:      "StatefulSet is removed",
			workload:  workloadsv1alpha2.WorkloadSpec{APIVersion: "apps/v1", Kind: "StatefulSet"},
			wantError: true,
		},
		{
			name:      "LeaderWorkerSet is removed",
			workload:  workloadsv1alpha2.WorkloadSpec{APIVersion: "leaderworkerset.x-k8s.io/v1", Kind: "LeaderWorkerSet"},
			wantError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewWorkloadReconciler(tc.workload, scheme, client)
			if gotError := err != nil; gotError != tc.wantError {
				t.Fatalf("NewWorkloadReconciler() error = %v, want error = %v", err, tc.wantError)
			}
		})
	}
}

func TestWorkloadEqual(t *testing.T) {
	metadata := metav1.ObjectMeta{Name: "test-ris", Namespace: "default", Generation: 1}
	status := workloadsv1alpha2.RoleInstanceSetStatus{Replicas: 1, ReadyReplicas: 1}

	for _, tc := range []struct {
		name      string
		obj1      interface{}
		obj2      interface{}
		wantEqual bool
		wantError bool
	}{
		{
			name:      "equal RoleInstanceSets",
			obj1:      &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metadata, Status: status},
			obj2:      &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metadata, Status: status},
			wantEqual: true,
		},
		{
			name: "different RoleInstanceSet status",
			obj1: &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metadata, Status: status},
			obj2: &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: metadata,
				Status:     workloadsv1alpha2.RoleInstanceSetStatus{Replicas: 2, ReadyReplicas: 1},
			},
			wantError: true,
		},
		{
			name:      "mismatched workload types",
			obj1:      &workloadsv1alpha2.RoleInstanceSet{},
			obj2:      &workloadsv1alpha2.RoleInstance{},
			wantError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			equal, err := WorkloadEqual(tc.obj1, tc.obj2)
			if gotError := err != nil; gotError != tc.wantError {
				t.Fatalf("WorkloadEqual() error = %v, want error = %v", err, tc.wantError)
			}
			if equal != tc.wantEqual {
				t.Fatalf("WorkloadEqual() = %v, want %v", equal, tc.wantEqual)
			}
		})
	}
}

// Admission rejects a role whose workload type the controller cannot reconcile
// (#624). Its list has to match the types this factory builds a reconciler for.
func TestNewWorkloadReconcilerMatchesAdmission(t *testing.T) {
	scheme := runtime.NewScheme()
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	for _, wt := range []string{
		constants.RoleInstanceSetWorkloadType,
		constants.DeploymentWorkloadType,
		constants.StatefulSetWorkloadType,
		constants.LeaderWorkerSetWorkloadType,
		constants.InstanceSetWorkloadType,
		constants.InstanceWorkloadType,
		"workloads.x-k8s.io/v1alpha2/InstanceSet",
		"apps/v1/DaemonSet",
		"apps/v1/Statefulset",
	} {
		t.Run(wt, func(t *testing.T) {
			role := workloadsv1alpha2.RoleSpec{
				Annotations: map[string]string{constants.RoleWorkloadTypeAnnotationKey: wt},
			}
			_, err := NewWorkloadReconciler(role.GetWorkloadSpec(), scheme, client)
			if workloadsv1alpha2.IsReconcilableWorkloadType(wt) {
				if err != nil {
					t.Fatalf("admission accepts %q but no reconciler supports it: %v", wt, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("a reconciler supports %q but admission rejects it", wt)
			}
		})
	}

	// A value that is not apiVersion/kind is not a canonical selector, so admission
	// rejects it, but the role does not stop the group: GetWorkloadSpec falls back
	// to RoleInstanceSet whatever the value names.
	for _, wt := range []string{"RoleInstanceSet", "StatefulSet", "/RoleInstanceSet"} {
		t.Run("not apiVersion/kind "+wt, func(t *testing.T) {
			role := workloadsv1alpha2.RoleSpec{
				Annotations: map[string]string{constants.RoleWorkloadTypeAnnotationKey: wt},
			}
			if workloadsv1alpha2.IsReconcilableWorkloadType(wt) {
				t.Fatalf("admission accepts the non-canonical value %q", wt)
			}
			spec := role.GetWorkloadSpec()
			if got := spec.APIVersion + "/" + spec.Kind; got != constants.RoleInstanceSetWorkloadType {
				t.Fatalf("%q resolves to %q, want the RoleInstanceSet fallback", wt, got)
			}
			if _, err := NewWorkloadReconciler(spec, scheme, client); err != nil {
				t.Fatalf("the RoleInstanceSet fallback for %q has no reconciler: %v", wt, err)
			}
		})
	}
}
