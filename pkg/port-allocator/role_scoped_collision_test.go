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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	roleinstanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

// replayAllocator hands out the same ports from start on every call, like a
// random allocator that happens to draw a port an earlier call returned.
type replayAllocator struct {
	start int32
	calls int
}

func (r *replayAllocator) Start(_ client.Client) error { return nil }

func (r *replayAllocator) Release(_ int32) error { return nil }

func (r *replayAllocator) AllocateBatch(num int32) ([]int32, error) {
	r.calls++
	ports := make([]int32, num)
	for i := range ports {
		ports[i] = r.start + int32(i)
	}
	return ports, nil
}

func mixedScopeInstance(t *testing.T, size int32) (*workloadsv1alpha2.RoleInstance, *PortAllocatorConfig) {
	t.Helper()
	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "dist-port", Env: "DIST_PORT", Scope: RoleScoped},
			{Name: "http-port", Env: "HTTP_PORT", Scope: PodScoped},
		},
	}
	raw, err := json.Marshal(config)
	require.NoError(t, err)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "rbg-decode-0",
			Labels: map[string]string{constants.RoleTypeLabelKey: string(constants.ComponentsTemplateType)},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{{
				Name: "worker",
				Size: ptr.To(size),
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{PortAllocatorAnnotationKey: string(raw)},
					},
				},
			}},
		},
	}
	return instance, config
}

func podScopedPortsDifferFromRoleScoped(t *testing.T, instance *workloadsv1alpha2.RoleInstance, size int32) {
	t.Helper()
	rolePort := instance.Annotations[FormatRoleScopedPortKey("worker", "dist-port")]
	require.NotEmpty(t, rolePort)
	for id := int32(0); id < size; id++ {
		podName := roleinstanceutil.FormatComponentPodName(instance.Name, "worker", id, instance.GetRoleTemplateType())
		podPort := instance.Annotations[FormatPodScopedPortKey(podName, "http-port")]
		require.NotEmpty(t, podPort, "pod %s has no pod-scoped port", podName)
		assert.NotEqual(t, rolePort, podPort,
			"pod %s got its role-scoped port as a pod-scoped port; both would be bound in the same Pod", podName)
	}
}

func TestAllocatePortsForInstanceKeepsPodScopedPortsOffRoleScopedPorts(t *testing.T) {
	allocator := &replayAllocator{start: 30000}
	portAllocator = &PortAllocator{enabled: true, pa: allocator}

	instance, config := mixedScopeInstance(t, 2)
	roleScoped, err := AllocateRoleScopedPorts(config, "worker")
	require.NoError(t, err)
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Annotations: roleScoped}}

	require.NoError(t, AllocatePortsForInstance(instance, set))

	podScopedPortsDifferFromRoleScoped(t, instance, 2)
	// One AllocateBatch call for the role-scoped ports, one per Pod.
	assert.Equal(t, 3, allocator.calls)
}

func TestAllocatePortsForInstanceWithRandomAllocatorNeverReusesRoleScopedPort(t *testing.T) {
	// With two ports in the range, an unrelated draw repeats the role-scoped
	// port half of the time.
	random, err := newRandomAllocator(30000, 2)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random}

	for round := 0; round < 64; round++ {
		instance, config := mixedScopeInstance(t, 1)
		roleScoped, err := AllocateRoleScopedPorts(config, "worker")
		require.NoError(t, err)
		set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Annotations: roleScoped}}

		require.NoError(t, AllocatePortsForInstance(instance, set))

		podScopedPortsDifferFromRoleScoped(t, instance, 1)
	}
}

func TestAllocatePodScopedPortsWithoutReservedPortsAllocatesOneBatch(t *testing.T) {
	allocator := &replayAllocator{start: 31000}
	portAllocator = &PortAllocator{enabled: true, pa: allocator}

	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "a", Env: "A", Scope: PodScoped},
			{Name: "b", Env: "B", Scope: PodScoped},
		},
	}
	annotations, err := allocatePodScopedPorts(config, "pod-0", nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"pod-0.a": "31000", "pod-0.b": "31001"}, annotations)
	assert.Equal(t, 1, allocator.calls)
}

func TestAllocatePodScopedPortsFailsWhenBatchCannotAvoidReservedPorts(t *testing.T) {
	// A broken allocator that repeats one port cannot yield a free port.
	portAllocator = &PortAllocator{enabled: true, pa: &repeatAllocator{port: 30000}}

	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{{Name: "a", Env: "A", Scope: PodScoped}},
	}
	_, err := allocatePodScopedPorts(config, "pod-0", tcpReserved(30000))
	require.Error(t, err)
}

func tcpReserved(ports ...int32) map[corev1.Protocol]map[int32]struct{} {
	reserved := make(map[int32]struct{}, len(ports))
	for _, port := range ports {
		reserved[port] = struct{}{}
	}
	return map[corev1.Protocol]map[int32]struct{}{corev1.ProtocolTCP: reserved}
}

type repeatAllocator struct{ port int32 }

func (r *repeatAllocator) Start(_ client.Client) error { return nil }

func (r *repeatAllocator) Release(_ int32) error { return nil }

func (r *repeatAllocator) AllocateBatch(num int32) ([]int32, error) {
	ports := make([]int32, num)
	for i := range ports {
		ports[i] = r.port
	}
	return ports, nil
}

func TestAllocatePodScopedPortsIgnoresReservedPortsOutsideTheRange(t *testing.T) {
	// A one-port range: a stale reserved port the allocator can never draw
	// must not enlarge the batch past the range.
	random, err := newRandomAllocator(30000, 1)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random, startPort: 30000, portRange: 1}

	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{{Name: "a", Env: "A", Scope: PodScoped}},
	}
	annotations, err := allocatePodScopedPorts(config, "pod-0", tcpReserved(29999, 30001))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"pod-0.a": "30000"}, annotations)

	// A reserved port inside the range still keeps the batch off it, and only
	// that one is counted in the error, not the ones outside the range.
	_, err = allocatePodScopedPorts(config, "pod-0", tcpReserved(29999, 30000, 30001))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "from 1 candidates avoids the reserved ports of their protocol (TCP: 1)")
}

func TestAllocatePodScopedPortsErrorReportsPerProtocolReservedCounts(t *testing.T) {
	random, err := newRandomAllocator(30000, 1)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random, startPort: 30000, portRange: 1}

	reserved := map[corev1.Protocol]map[int32]struct{}{
		corev1.ProtocolTCP: {30000: {}},
		corev1.ProtocolUDP: {30000: {}},
	}
	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{{Name: "a", Env: "A", Scope: PodScoped}},
	}
	_, err = allocatePodScopedPorts(config, "pod-0", reserved)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "(TCP: 1, UDP: 1)")

	// More PodScoped ports than the range holds is reported as such, not as
	// a reserved-port conflict.
	config.Allocations = append(config.Allocations, PortAllocation{Name: "b", Env: "B", Scope: PodScoped})
	_, err = allocatePodScopedPorts(config, "pod-0", reserved)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "2 ports needed but only 1 candidates in the range")
}

func TestAllocatePortsForInstanceAllowsSamePortUnderAnotherProtocol(t *testing.T) {
	// A one-port range: the UDP role-scoped port and the TCP pod-scoped port
	// can only share the number, which does not conflict.
	random, err := newRandomAllocator(30000, 1)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random, startPort: 30000, portRange: 1}

	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "dist-port", Env: "DIST_PORT", Scope: RoleScoped, Protocol: corev1.ProtocolUDP},
			{Name: "http-port", Env: "HTTP_PORT", Scope: PodScoped},
		},
	}
	raw, err := json.Marshal(config)
	require.NoError(t, err)
	instance, _ := mixedScopeInstance(t, 1)
	instance.Spec.Components[0].Template.Annotations[PortAllocatorAnnotationKey] = string(raw)

	roleScoped, err := AllocateRoleScopedPorts(config, "worker")
	require.NoError(t, err)
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Annotations: roleScoped}}

	require.NoError(t, AllocatePortsForInstance(instance, set))

	podName := roleinstanceutil.FormatComponentPodName(instance.Name, "worker", 0, instance.GetRoleTemplateType())
	assert.Equal(t, "30000", instance.Annotations[FormatRoleScopedPortKey("worker", "dist-port")])
	assert.Equal(t, "30000", instance.Annotations[FormatPodScopedPortKey(podName, "http-port")])
}

func TestInAllocatorRange(t *testing.T) {
	portAllocator = &PortAllocator{enabled: true, startPort: 30000, portRange: 2}
	assert.False(t, inAllocatorRange(29999))
	assert.True(t, inAllocatorRange(30000))
	assert.True(t, inAllocatorRange(30001))
	assert.False(t, inAllocatorRange(30002))

	// Unknown range: keep every reserved port.
	portAllocator = &PortAllocator{enabled: true}
	assert.True(t, inAllocatorRange(1))
}

func TestAllocatePortsForInstanceReturnsRangeExhaustionError(t *testing.T) {
	// A one-port range already taken by the TCP role-scoped port leaves no
	// port for the TCP pod-scoped one; the allocator's error must come back
	// instead of being dropped.
	random, err := newRandomAllocator(30000, 1)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random, startPort: 30000, portRange: 1}

	instance, config := mixedScopeInstance(t, 1)
	roleScoped, err := AllocateRoleScopedPorts(config, "worker")
	require.NoError(t, err)
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Annotations: roleScoped}}

	err = AllocatePortsForInstance(instance, set)

	podName := roleinstanceutil.FormatComponentPodName(instance.Name, "worker", 0, instance.GetRoleTemplateType())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "component worker pod 0")
	assert.NotContains(t, err.Error(), instance.Name)
	assert.Contains(t, err.Error(), "failed to allocate pod-scoped ports")
	// The role-scoped port is still copied; the pod-scoped one is missing.
	assert.Equal(t, roleScoped[FormatRoleScopedPortKey("worker", "dist-port")],
		instance.Annotations[FormatRoleScopedPortKey("worker", "dist-port")])
	assert.NotContains(t, instance.Annotations, FormatPodScopedPortKey(podName, "http-port"))
}

func TestAllocatePortsForInstanceReturnsRoleScopedParseError(t *testing.T) {
	// An unparsable role-scoped port value cannot be reserved; the failure must
	// surface from allocation with the annotation key, not be skipped.
	random, err := newRandomAllocator(30000, 100)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random, startPort: 30000, portRange: 100}

	instance, _ := mixedScopeInstance(t, 1)
	key := FormatRoleScopedPortKey("worker", "dist-port")
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{key: "not-a-port"}}}

	err = AllocatePortsForInstance(instance, set)

	require.Error(t, err)
	assert.Contains(t, err.Error(), key)
	assert.Contains(t, err.Error(), "component worker")
	// Like a missing key, the unparsable value is not copied to the instance.
	assert.NotContains(t, instance.Annotations, key)
}

func TestAllocatePortsForInstanceReturnsConfigParseError(t *testing.T) {
	// A malformed port allocator annotation cannot be parsed; the failure must
	// surface from allocation with the component name, not be skipped.
	random, err := newRandomAllocator(30000, 100)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random, startPort: 30000, portRange: 100}

	instance, _ := mixedScopeInstance(t, 1)
	instance.Spec.Components[0].Template.Annotations[PortAllocatorAnnotationKey] = "{not json"

	err = AllocatePortsForInstance(instance, &workloadsv1alpha2.RoleInstanceSet{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "component worker")
	assert.Contains(t, err.Error(), "failed to parse port allocator config")
}

func TestAllocatePortsForInstanceReturnsMissingRoleScopedPortError(t *testing.T) {
	// A RoleScoped allocation declared after the RoleInstanceSet was created has
	// no port in its annotations; creation must fail with that root cause rather
	// than persist an instance whose Pods later fail with "port not found".
	random, err := newRandomAllocator(30000, 100)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random, startPort: 30000, portRange: 100}

	instance, _ := mixedScopeInstance(t, 1)
	key := FormatRoleScopedPortKey("worker", "dist-port")

	err = AllocatePortsForInstance(instance, &workloadsv1alpha2.RoleInstanceSet{})

	require.ErrorIs(t, err, ErrRoleScopedPortNotFound)
	assert.Contains(t, err.Error(), key)
	assert.Contains(t, err.Error(), "component worker")
	assert.NotContains(t, instance.Annotations, key)
}

func TestAllocatePortsForInstanceKeepsFirstPodScopedErrorPerComponent(t *testing.T) {
	// Range exhaustion fails every pod of the component the same way; only the
	// first failure is returned so the message does not grow with its size.
	random, err := newRandomAllocator(30000, 1)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random, startPort: 30000, portRange: 1}

	instance, config := mixedScopeInstance(t, 3)
	roleScoped, err := AllocateRoleScopedPorts(config, "worker")
	require.NoError(t, err)
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Annotations: roleScoped}}

	err = AllocatePortsForInstance(instance, set)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "component worker pod 0")
	assert.NotContains(t, err.Error(), "pod 1")
	assert.NotContains(t, err.Error(), "pod 2")
	assert.Equal(t, 1, strings.Count(err.Error(), "failed to allocate pod-scoped ports"))
}

func TestAllocatePortsForInstanceKeepsMultiComponentErrorOnOneLine(t *testing.T) {
	// Two components each missing their RoleScoped port fail separately; the
	// error keeps the first one and counts the other instead of growing one
	// line per component, so the set's Progressing message stays one line.
	random, err := newRandomAllocator(30000, 100)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random, startPort: 30000, portRange: 100}

	instance, _ := mixedScopeInstance(t, 1)
	second := *instance.Spec.Components[0].DeepCopy()
	second.Name = "leader"
	instance.Spec.Components = append(instance.Spec.Components, second)

	err = AllocatePortsForInstance(instance, &workloadsv1alpha2.RoleInstanceSet{})

	require.ErrorIs(t, err, ErrRoleScopedPortNotFound)
	assert.NotContains(t, err.Error(), "\n")
	assert.Contains(t, err.Error(), "component worker")
	assert.Contains(t, err.Error(), "and 1 more port allocation errors")
}

func TestAllocatePortsForInstanceReservesRoleScopedPortsPerProtocol(t *testing.T) {
	// A two-port range with one TCP role-scoped port and TCP plus UDP
	// pod-scoped ports: the UDP pod-scoped port may reuse the TCP role-scoped
	// number, so allocation must succeed every time; a protocol-blind
	// reservation would ask for three ports and exhaust the range.
	random, err := newRandomAllocator(30000, 2)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: random, startPort: 30000, portRange: 2}

	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "dist-port", Env: "DIST_PORT", Scope: RoleScoped},
			{Name: "http-port", Env: "HTTP_PORT", Scope: PodScoped},
			{Name: "stats-port", Env: "STATS_PORT", Scope: PodScoped, Protocol: corev1.ProtocolUDP},
		},
	}
	raw, err := json.Marshal(config)
	require.NoError(t, err)

	for round := 0; round < 64; round++ {
		instance, _ := mixedScopeInstance(t, 1)
		instance.Spec.Components[0].Template.Annotations[PortAllocatorAnnotationKey] = string(raw)
		roleScoped, err := AllocateRoleScopedPorts(config, "worker")
		require.NoError(t, err)
		set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Annotations: roleScoped}}

		require.NoError(t, AllocatePortsForInstance(instance, set))

		podName := roleinstanceutil.FormatComponentPodName(instance.Name, "worker", 0, instance.GetRoleTemplateType())
		rolePort := instance.Annotations[FormatRoleScopedPortKey("worker", "dist-port")]
		httpPort := instance.Annotations[FormatPodScopedPortKey(podName, "http-port")]
		statsPort := instance.Annotations[FormatPodScopedPortKey(podName, "stats-port")]
		require.NotEmpty(t, httpPort)
		require.NotEmpty(t, statsPort)
		assert.NotEqual(t, rolePort, httpPort, "tcp pod-scoped port reused the tcp role-scoped port")
		assert.NotEqual(t, httpPort, statsPort)
		assert.Equal(t, rolePort, statsPort, "in a two-port range the udp port must take the role-scoped number")
	}
}

func TestAssignPodScopedPortsMovesAnEarlierAssignment(t *testing.T) {
	// The UDP allocation comes first and the greedy pass, scanning candidates
	// in order, gives it 30001, leaving TCP only 30000, which is reserved for
	// TCP. The augmenting path moves UDP to 30000 so TCP can take 30001.
	allocs := []PortAllocation{
		{Name: "stats", Protocol: corev1.ProtocolUDP},
		{Name: "http"},
	}
	ports, ok := assignPodScopedPorts(allocs, []int32{30001, 30000}, tcpReserved(30000))
	require.True(t, ok)
	assert.Equal(t, []int32{30000, 30001}, ports)

	// Without reserved ports allocation i keeps candidate i.
	ports, ok = assignPodScopedPorts(allocs, []int32{30001, 30000}, nil)
	require.True(t, ok)
	assert.Equal(t, []int32{30001, 30000}, ports)

	// Both allocations TCP: one candidate is reserved, so no assignment exists.
	_, ok = assignPodScopedPorts([]PortAllocation{{Name: "a"}, {Name: "b"}}, []int32{30001, 30000}, tcpReserved(30000))
	assert.False(t, ok)
}

func TestSummarizeAllocationErrorsKeepsEveryCauseMatchable(t *testing.T) {
	parseErr := errors.New("invalid port allocator config")
	err := summarizeAllocationErrors([]error{
		fmt.Errorf("component leader: %w", parseErr),
		fmt.Errorf("component worker: role-scoped port worker.dist-port: %w", ErrRoleScopedPortNotFound),
	})

	require.ErrorIs(t, err, parseErr)
	require.ErrorIs(t, err, ErrRoleScopedPortNotFound)
	assert.Equal(t, "component leader: invalid port allocator config (and 1 more port allocation errors)", err.Error())
}

// shortAllocator breaks the AllocateBatch contract by returning one port
// fewer than requested without an error, as a third-party strategy could.
type shortAllocator struct{}

func (shortAllocator) Start(_ client.Client) error { return nil }

func (shortAllocator) Release(_ int32) error { return nil }

func (shortAllocator) AllocateBatch(num int32) ([]int32, error) {
	ports := make([]int32, 0, num)
	for i := int32(1); i < num; i++ {
		ports = append(ports, 30000+i)
	}
	return ports, nil
}

func TestAllocateBatchRejectsShortReturn(t *testing.T) {
	portAllocator = &PortAllocator{enabled: true, pa: shortAllocator{}}

	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "a", Env: "A", Scope: RoleScoped},
			{Name: "b", Env: "B", Scope: RoleScoped},
			{Name: "c", Env: "C", Scope: PodScoped},
		},
	}
	require.NotPanics(t, func() {
		_, err := AllocateRoleScopedPorts(config, "worker")
		require.ErrorContains(t, err, "returned 1 ports, 2 requested")
	})
	_, err := allocatePodScopedPorts(config, "pod-0", nil)
	require.ErrorContains(t, err, "returned 0 ports, 1 requested")
}
