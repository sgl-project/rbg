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

package port_allocator

import (
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

func TestRolePortOwnership(t *testing.T) {
	http := &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{".":{},"f:worker.http":{}},"f:labels":{"f:worker.rpc":{}}}}`)}
	rpc := &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:annotations":{"f:worker.rpc":{}}}}`)}
	set := &v1alpha2.RoleInstanceSet{}
	set.ManagedFields = []metav1.ManagedFieldsEntry{
		{Manager: "rbg", Operation: metav1.ManagedFieldsOperationApply, FieldsV1: http},
		{Manager: RolePortFieldManager, Operation: metav1.ManagedFieldsOperationApply, FieldsV1: http},
		{Manager: RolePortFieldManager, Subresource: "status", Operation: metav1.ManagedFieldsOperationUpdate, FieldsV1: rpc},
		{Manager: "operator", Operation: metav1.ManagedFieldsOperationUpdate, FieldsV1: http},
		{Manager: "operator", Operation: metav1.ManagedFieldsOperationApply, FieldsV1: rpc},
	}
	keys, err := ManagedPortKeys(set, RolePortFieldManager)
	require.NoError(t, err)
	require.Equal(t, sets.New("worker.http"), keys)
	keys, err = ManagedPortKeys(set, "operator")
	require.NoError(t, err)
	require.Equal(t, sets.New("worker.http", "worker.rpc"), keys)
	require.ErrorContains(t, CheckPortRepairOwnership(set, "worker.rpc", "rbg"), "operator")
	require.NoError(t, CheckPortRepairOwnership(set, "worker.http", "rbg"))

	set.ManagedFields = append(set.ManagedFields, metav1.ManagedFieldsEntry{
		Manager: "unknown", Operation: metav1.ManagedFieldsOperationApply,
		FieldsV1: &metav1.FieldsV1{Raw: []byte("{")},
	})
	require.Error(t, CheckPortRepairOwnership(set, "worker.http", "rbg"))
}

func useRolePortPool(t *testing.T, size int) {
	t.Helper()
	previous := portAllocator
	t.Cleanup(func() { portAllocator = previous })
	portAllocator = &PortAllocator{}
	require.NoError(t, SetupPortAllocator(31000, size, "random", true, nil))
}

func TestRequestedRolePorts(t *testing.T) {
	useRolePortPool(t, 2)
	worker := v1alpha2.RoleInstanceComponent{Name: "worker"}
	worker.Template.Annotations = map[string]string{
		PortAllocatorAnnotationKey: `{"allocations":[
			{"name":"http","env":"HTTP_PORT","scope":"RoleScoped"},
			{"name":"http","env":"SERVICE_PORT","scope":"RoleScoped"},
			{"name":"local","env":"LOCAL_PORT"},
			{"name":"metrics","env":"METRICS_PORT","scope":"PodScoped"}
		]}`,
	}
	leader := v1alpha2.RoleInstanceComponent{Name: "leader", Annotations: worker.Template.Annotations}
	requests, err := RequestedRolePorts([]v1alpha2.RoleInstanceComponent{worker, leader, {Name: "router"}})
	require.NoError(t, err)
	require.Equal(t, RolePortRequests{"worker": {"worker.http"}, "leader": {"leader.http"}}, requests)
	changes, err := requests.Plan(map[string]string{"worker.http": "31000", "leader.http": "31000"}, nil)
	require.NoError(t, err)
	require.Empty(t, changes)

	ambiguous := worker.DeepCopy()
	ambiguous.Name = "worker.internal"
	worker.Template.Annotations = map[string]string{PortAllocatorAnnotationKey: `{"allocations":[{"name":"internal.http","env":"HTTP","scope":"RoleScoped"}]}`}
	_, err = RequestedRolePorts([]v1alpha2.RoleInstanceComponent{worker, *ambiguous})
	require.ErrorContains(t, err, "worker.internal.http")

	for _, tc := range []struct{ name, config, want string }{
		{"malformed", `{"allocations":`, "worker"},
		{"invalid scope", `{"allocations":[{"name":"rpc","env":"RPC","scope":"Role"}]}`, "scope"},
		{"qualified key", `{"allocations":[{"name":"rpc/port","env":"RPC","scope":"RoleScoped"}]}`, "worker.rpc/port"},
		{"oversized key", `{"allocations":[{"name":"` + strings.Repeat("x", 57) + `","env":"RPC","scope":"RoleScoped"}]}`, "worker."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := worker.DeepCopy()
			bad.Annotations = map[string]string{PortAllocatorAnnotationKey: tc.config}
			got, err := RequestedRolePorts([]v1alpha2.RoleInstanceComponent{leader, *bad})
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, got)
		})
	}
}

func rolePortInstance(port string) *v1alpha2.RoleInstance {
	instance := &v1alpha2.RoleInstance{}
	instance.Annotations = map[string]string{"worker.http": port}
	instance.Spec.Components = []v1alpha2.RoleInstanceComponent{{
		Name: "worker",
		Annotations: map[string]string{
			PortAllocatorAnnotationKey: `{"allocations":[{"name":"http","env":"HTTP_PORT","scope":"RoleScoped"}]}`,
		},
	}}
	return instance
}

func TestRolePortPlanRecoversAndExtendsComponent(t *testing.T) {
	useRolePortPool(t, 3)
	requests := RolePortRequests{"worker": {"worker.http", "worker.rpc", "worker.metrics", "worker.old"}}
	annotations := map[string]string{
		"worker.http": "broken", "worker.metrics": "31002", "worker.old": "65535", "unrelated": "31001",
	}
	before := maps.Clone(annotations)
	first, second := rolePortInstance("31000"), rolePortInstance("31000")
	first.Annotations["worker.rpc"] = "1234" // Its revision never requested rpc.
	instances := []*v1alpha2.RoleInstance{first, second, rolePortInstance("0")}

	changes, err := requests.Plan(annotations, instances)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"worker.http": "31000", "worker.rpc": "31001"}, changes)
	require.Equal(t, before, annotations)
	maps.Copy(annotations, changes)
	again, err := requests.Plan(annotations, instances)
	require.NoError(t, err)
	require.Empty(t, again)
}

func TestRolePortPlanFreshAssignments(t *testing.T) {
	useRolePortPool(t, 2)
	requests := RolePortRequests{"worker": {"worker.http", "worker.rpc"}}
	for _, annotations := range []map[string]string{nil, {"worker.http": "65536", "worker.rpc": "0"}} {
		changes, err := requests.Plan(annotations, nil)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"31000", "31001"}, []string{changes["worker.http"], changes["worker.rpc"]})
	}
}

func TestRolePortPlanRejectsReusedAssignment(t *testing.T) {
	useRolePortPool(t, 1)
	annotations := map[string]string{"worker.http": "31000"}
	rpc := RolePortRequests{"worker": {"worker.rpc"}}
	changes, err := rpc.Plan(annotations, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"worker.rpc": "31000"}, changes)
	maps.Copy(annotations, changes)

	both := RolePortRequests{"worker": {"worker.http", "worker.rpc"}}
	for _, value := range []string{"31000", "031000"} {
		annotations["worker.rpc"] = value
		changes, err = both.Plan(annotations, nil)
		require.ErrorContains(t, err, "worker.http")
		require.ErrorContains(t, err, "worker.rpc")
		require.ErrorContains(t, err, "31000")
		require.Nil(t, changes)
	}

	delete(annotations, "worker.http")
	changes, err = both.Plan(annotations, []*v1alpha2.RoleInstance{rolePortInstance("31000")})
	require.ErrorContains(t, err, "worker.http")
	require.Nil(t, changes)
}

func TestRolePortPlanPartitionedRevision(t *testing.T) {
	useRolePortPool(t, 2)
	current := rolePortInstance("31000")
	previous := current.DeepCopy()
	previous.Spec.Components[0].Annotations[PortAllocatorAnnotationKey] = `{"allocations":[
		{"name":"http","env":"HTTP_PORT","scope":"RoleScoped"},
		{"name":"rpc","env":"RPC_PORT","scope":"RoleScoped"}
	]}`
	previous.Annotations["worker.rpc"] = "31001"
	instances := []*v1alpha2.RoleInstance{previous, current}
	requests, err := RequestedRolePorts(current.Spec.Components)
	require.NoError(t, err)
	fallback, err := requests.IncludeRevision(previous.Spec.Components, map[string]string{
		"worker.http": "32000", "worker.rpc": "32001", "worker.metrics": "32002",
	})
	require.NoError(t, err)
	require.Equal(t, RolePortRequests{"worker": {"worker.http", "worker.rpc"}}, requests)
	require.Equal(t, map[string]string{"worker.http": "32000", "worker.rpc": "32001"}, fallback)

	annotations := maps.Clone(current.Annotations)
	changes, err := requests.PlanWithFallback(annotations, instances, fallback)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"worker.rpc": "31001"}, changes)
	maps.Copy(annotations, changes)
	changes, err = requests.PlanWithFallback(annotations, instances, fallback)
	require.NoError(t, err)
	require.Empty(t, changes)

	annotations["worker.rpc"] = fallback["worker.rpc"]
	changes, err = requests.PlanWithFallback(annotations, instances, fallback)
	require.ErrorContains(t, err, "worker.rpc")
	require.Nil(t, changes)
}

func TestRolePortPlanLastReplicaLost(t *testing.T) {
	useRolePortPool(t, 2)
	previous := rolePortInstance("32000")
	requests := RolePortRequests{"worker": {"worker.rpc"}}
	fallback, err := requests.IncludeRevision(previous.Spec.Components, map[string]string{
		"worker.http": "32000", "worker.rpc": "32001",
	})
	require.NoError(t, err)
	require.Equal(t, previous.Annotations, fallback)
	for _, annotations := range []map[string]string{nil, {"worker.http": "invalid"}} {
		changes, err := requests.PlanWithFallback(annotations, nil, fallback)
		require.NoError(t, err)
		require.Equal(t, "32000", changes["worker.http"])
		require.Contains(t, []string{"31000", "31001"}, changes["worker.rpc"])
	}
	changes, err := requests.PlanWithFallback(map[string]string{"worker.http": "31000", "worker.rpc": "31001"}, nil, fallback)
	require.NoError(t, err)
	require.Empty(t, changes)

	changes, err = requests.PlanWithFallback(map[string]string{"worker.rpc": "32000"}, nil, fallback)
	require.ErrorContains(t, err, "worker.http")
	require.Nil(t, changes)

	fallback, err = requests.IncludeRevision(previous.Spec.Components, map[string]string{"worker.http": "65536"})
	require.NoError(t, err)
	require.Empty(t, fallback)
}

func TestRolePortRequestsRejectAmbiguousRevisions(t *testing.T) {
	useRolePortPool(t, 1)
	requests := RolePortRequests{"worker": {"worker.internal.http"}}
	worker := rolePortInstance("31000").Spec.Components[0]
	internal := worker
	internal.Name = "worker.internal"
	fallback, err := requests.IncludeRevision([]v1alpha2.RoleInstanceComponent{worker, internal}, worker.Annotations)
	require.ErrorContains(t, err, "worker.internal.http")
	require.Nil(t, fallback)
	require.Equal(t, RolePortRequests{"worker": {"worker.internal.http"}}, requests)
}

func TestRolePortPlanReservesPreviousRevision(t *testing.T) {
	useRolePortPool(t, 2)
	previous := rolePortInstance("31000")
	requests, err := RequestedRolePorts(nil)
	require.NoError(t, err)
	_, err = requests.IncludeRevision(previous.Spec.Components, nil)
	require.NoError(t, err)
	changes, err := requests.Plan(nil, []*v1alpha2.RoleInstance{previous})
	require.NoError(t, err)
	require.Equal(t, previous.Annotations, changes)

	requests = RolePortRequests{"worker": {"worker.rpc"}}
	_, err = requests.IncludeRevision(previous.Spec.Components, nil)
	require.NoError(t, err)
	changes, err = requests.Plan(previous.Annotations, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"worker.rpc": "31001"}, changes)
}

func TestRolePortPlanRejectsPartialAssignments(t *testing.T) {
	useRolePortPool(t, 1)
	requests := RolePortRequests{"worker": {"worker.http", "worker.rpc"}}
	for _, tc := range []struct {
		name      string
		existing  string
		instances []*v1alpha2.RoleInstance
		want      string
	}{
		{"capacity after recovery", "", []*v1alpha2.RoleInstance{rolePortInstance("31000")}, "worker.rpc"},
		{"conflicting instances", "", []*v1alpha2.RoleInstance{rolePortInstance("31000"), rolePortInstance("31001")}, "worker.http"},
		{"set and instance disagree", "31001", []*v1alpha2.RoleInstance{rolePortInstance("31000")}, "worker.http"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			annotations := map[string]string{"worker.http": tc.existing}
			changes, err := requests.Plan(annotations, tc.instances)
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, changes)
			require.Equal(t, map[string]string{"worker.http": tc.existing}, annotations)
		})
	}
}

func TestRolePortPlanChecksDivergentReplicas(t *testing.T) {
	useRolePortPool(t, 1)
	requests := RolePortRequests{"worker": {"worker.http"}}
	annotations := map[string]string{"worker.http": "31000"}
	first, second := rolePortInstance("31000"), rolePortInstance("31001")
	changes, err := requests.Plan(annotations, []*v1alpha2.RoleInstance{first, second})
	require.ErrorContains(t, err, "worker.http")
	require.Nil(t, changes)

	annotations["worker.http"] = "bad"
	first.Annotations["worker.http"] = "bad"
	changes, err = requests.Plan(annotations, []*v1alpha2.RoleInstance{first, second})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"worker.http": "31001"}, changes)
}
