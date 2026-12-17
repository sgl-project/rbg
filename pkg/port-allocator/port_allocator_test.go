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
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// testAllocator is a simple test implementation of PortAllocatorInterface
type testAllocator struct {
	startPort int32
	portRange int32
	usedPorts map[int32]bool
	nextPort  int32
}

func newTestAllocator(startPort, portRange int32) *PortAllocator {
	return &PortAllocator{
		enabled: true,
		pa: &testAllocator{
			startPort: startPort,
			portRange: portRange,
			usedPorts: make(map[int32]bool),
			nextPort:  startPort,
		},
	}
}

func (t *testAllocator) Start(_ client.Client) error {
	return nil
}

func (t *testAllocator) Release(port int32) error {
	delete(t.usedPorts, port)
	return nil
}

func (t *testAllocator) AllocateBatch(num int32) ([]int32, error) {
	result := make([]int32, num)
	for i := int32(0); i < num; i++ {
		port := t.nextPort
		t.usedPorts[port] = true
		t.nextPort++
		result[i] = port
	}
	return result, nil
}

func TestPodScopedPortAllocation(t *testing.T) {
	portAllocator = newTestAllocator(31000, 2000)

	podName := "test-pod-0"
	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "grpc-port", Env: "GRPC_PORT", Scope: PodScoped},
			{Name: "http-port", Env: "HTTP_PORT", Scope: PodScoped},
		},
	}

	annotations, err := AllocatePodScopedPorts(config, podName)
	require.NoError(t, err)
	assert.Len(t, annotations, 2)

	// Verify keys are formatted correctly
	grpcKey := FormatPodScopedPortKey(podName, "grpc-port")
	httpKey := FormatPodScopedPortKey(podName, "http-port")

	_, exists := annotations[grpcKey]
	assert.True(t, exists)
	_, exists = annotations[httpKey]
	assert.True(t, exists)

	// Verify different ports were allocated
	assert.NotEqual(t, annotations[grpcKey], annotations[httpKey])
}

func TestRoleScopedPortAllocation(t *testing.T) {
	portAllocator = newTestAllocator(30000, 2768)

	componentName := "leader"
	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "http-port", Env: "HTTP_PORT", Scope: RoleScoped},
		},
	}

	annotations, err := AllocateRoleScopedPorts(config, componentName)
	require.NoError(t, err)
	assert.Len(t, annotations, 1)

	// Verify key is formatted correctly
	key := FormatRoleScopedPortKey(componentName, "http-port")
	port, exists := annotations[key]
	assert.True(t, exists)
	assert.NotEmpty(t, port)
}

func TestInjectPortsIntoPod(t *testing.T) {
	portAllocator = newTestAllocator(30000, 2768)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-instance-leader-0",
		},
		Spec: corev1.PodSpec{
			HostNetwork: true,
			Containers: []corev1.Container{
				{Name: "nginx", Image: "nginx:1.28.0"},
			},
		},
	}

	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "grpc-port", Env: "GRPC_PORT", AnnotationKey: "test/grpc-port", Scope: PodScoped},
			{Name: "http-port", Env: "HTTP_PORT", AnnotationKey: "test/http-port", Scope: RoleScoped},
		},
	}

	podAnnotations, err := AllocatePodScopedPorts(config, pod.Name)
	require.NoError(t, err)

	roleScopedAnnotations, err := AllocateRoleScopedPorts(config, "leader")
	require.NoError(t, err)

	// Merge annotations
	allAnnotations := maps.Clone(podAnnotations)
	maps.Copy(allAnnotations, roleScopedAnnotations)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-instance",
			Labels:      map[string]string{constants.RoleTypeLabelKey: string(constants.ComponentsTemplateType)},
			Annotations: allAnnotations,
		},
	}

	err = InjectPortsIntoPod(pod, instance, config, "leader")
	require.NoError(t, err)

	// Verify environment variables were injected
	assert.Len(t, pod.Spec.Containers[0].Env, 2)

	// Verify annotations were injected
	assert.NotEmpty(t, pod.Annotations["test/grpc-port"])
	assert.NotEmpty(t, pod.Annotations["test/http-port"])

	// Verify allocated ports are declared as host ports for the scheduler.
	require.Len(t, pod.Spec.Containers[0].Ports, 2)
	for _, containerPort := range pod.Spec.Containers[0].Ports {
		assert.Equal(t, containerPort.ContainerPort, containerPort.HostPort)
	}
	assert.Equal(t, corev1.ProtocolTCP, pod.Spec.Containers[0].Ports[0].Protocol)
	assert.Equal(t, corev1.ProtocolTCP, pod.Spec.Containers[0].Ports[1].Protocol)
}

func TestInjectPortsIntoPodWithoutHostNetworkOmitsHostPort(t *testing.T) {
	portAllocator = newTestAllocator(30000, 2768)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "worker", Image: "worker:latest"}},
		},
	}
	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "metrics", Env: "METRICS_PORT", Scope: PodScoped, Protocol: corev1.ProtocolUDP},
		},
	}
	annotations, err := AllocatePodScopedPorts(config, pod.Name)
	require.NoError(t, err)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-instance",
			Labels:      map[string]string{constants.RoleTypeLabelKey: string(constants.ComponentsTemplateType)},
			Annotations: annotations,
		},
	}

	err = InjectPortsIntoPod(pod, instance, config, "worker")
	require.NoError(t, err)

	require.Len(t, pod.Spec.Containers[0].Ports, 1)
	port := pod.Spec.Containers[0].Ports[0]
	assert.Equal(t, corev1.ProtocolUDP, port.Protocol)
	assert.Zero(t, port.HostPort)
	assert.NotZero(t, port.ContainerPort)
	assert.Len(t, pod.Spec.Containers[0].Env, 1)
}

func TestInjectPortsIntoPodUsesConfiguredProtocol(t *testing.T) {
	portAllocator = newTestAllocator(30000, 2768)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
		Spec: corev1.PodSpec{
			HostNetwork: true,
			Containers:  []corev1.Container{{Name: "worker", Image: "worker:latest"}},
		},
	}
	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "metrics", Env: "METRICS_PORT", Scope: PodScoped, Protocol: corev1.ProtocolUDP},
		},
	}
	annotations, err := AllocatePodScopedPorts(config, pod.Name)
	require.NoError(t, err)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-instance",
			Labels:      map[string]string{constants.RoleTypeLabelKey: string(constants.ComponentsTemplateType)},
			Annotations: annotations,
		},
	}

	err = InjectPortsIntoPod(pod, instance, config, "worker")
	require.NoError(t, err)

	require.Len(t, pod.Spec.Containers[0].Ports, 1)
	port := pod.Spec.Containers[0].Ports[0]
	assert.Equal(t, corev1.ProtocolUDP, port.Protocol)
	assert.Equal(t, port.ContainerPort, port.HostPort)
}

func TestGetReferencePodName(t *testing.T) {
	tests := []struct {
		name           string
		instance       *workloadsv1alpha2.RoleInstance
		componentName  string
		expectedResult string
	}{
		// CustomComponentsPattern
		{
			name: "worker to leader reference (ComponentsTemplateType)",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "rbg-prefill-0",
					Labels: map[string]string{constants.RoleTypeLabelKey: string(constants.ComponentsTemplateType)},
				},
			},
			componentName:  "leader",
			expectedResult: "rbg-prefill-0-leader-0",
		},
		{
			name: "leader to worker reference (ComponentsTemplateType)",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "rbg-prefill-0",
					Labels: map[string]string{constants.RoleTypeLabelKey: string(constants.ComponentsTemplateType)},
				},
			},
			componentName:  "worker",
			expectedResult: "rbg-prefill-0-worker-0",
		},
		// LeaderWorkerPattern
		{
			name: "worker to leader reference (LWS pattern)",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-prefill-0",
					Labels: map[string]string{constants.RoleTypeLabelKey: string(constants.LeaderWorkerSetTemplateType)},
				},
			},
			componentName:  "leader",
			expectedResult: "test-prefill-0-0",
		},
		{
			name: "leader reference from worker pod (LWS pattern)",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test-prefill-0",
					Labels: map[string]string{constants.RoleTypeLabelKey: string(constants.LeaderWorkerSetTemplateType)},
				},
			},
			componentName:  "leader",
			expectedResult: "test-prefill-0-0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := GetReferencePodName(tt.instance, tt.componentName)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestPortRangeValidation(t *testing.T) {
	startPort := int32(30000)
	portRange := int32(2768)

	portAllocator = newTestAllocator(startPort, portRange)

	ports, err := AllocateBatch(10)
	require.NoError(t, err)

	for _, port := range ports {
		assert.GreaterOrEqual(t, port, startPort)
		assert.LessOrEqual(t, port, startPort+portRange-1)
	}
}

func TestMultiplePodsPodScopedPorts(t *testing.T) {
	portAllocator = newTestAllocator(30000, 2768)

	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "grpc-port", Env: "GRPC_PORT", Scope: PodScoped},
		},
	}

	portMap := make(map[string]string)
	for i := 0; i < 5; i++ {
		podName := "test-pod-" + strconv.Itoa(i)
		annotations, err := AllocatePodScopedPorts(config, podName)
		require.NoError(t, err)

		key := FormatPodScopedPortKey(podName, "grpc-port")
		port := annotations[key]
		portMap[port] = podName
	}

	assert.Len(t, portMap, 5, "Each pod should get a unique port")
}

func TestAllocateMissingRoleScopedPorts(t *testing.T) {
	portAllocator = newTestAllocator(30000, 2768)

	configJSON := `{"allocations":[
		{"name":"existing","env":"EXISTING_PORT","scope":"RoleScoped"},
		{"name":"added","env":"ADDED_PORT","scope":"RoleScoped"}
	]}`
	config, err := ParsePortAllocatorConfigFromAnnotations(map[string]string{
		PortAllocatorAnnotationKey: configJSON,
	})
	require.NoError(t, err)

	// A set update carries the allocation requested by an earlier revision and
	// requests one new allocation. The existing assignment must stay stable
	// while the new key is filled so a same-shape revision can converge.
	existing := map[string]string{
		FormatRoleScopedPortKey("comp", "existing"): "32000",
	}
	allocated, err := AllocateMissingRoleScopedPorts(existing, config, "comp")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		FormatRoleScopedPortKey("comp", "existing"): "32000",
		FormatRoleScopedPortKey("comp", "added"):    "30000",
	}, allocated)
}

func TestIncrementalAllocationExcludesActivePorts(t *testing.T) {
	previous := portAllocator
	t.Cleanup(func() { portAllocator = previous })
	pa, err := newRandomAllocator(31000, 3)
	require.NoError(t, err)
	portAllocator = &PortAllocator{enabled: true, pa: pa}
	assigned := map[string]string{"pod": "31000", "role": "31001", "outside": "32000"}
	ports, err := allocateMissing(1, assigned)
	require.NoError(t, err)
	require.Equal(t, []int32{31002}, ports)
	_, err = allocateMissing(2, assigned)
	require.ErrorContains(t, err, "only 1 available")

	instance := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{Name: "s-0"}}
	size := int32(1)
	instance.Spec.Components = []workloadsv1alpha2.RoleInstanceComponent{{
		Name: "worker", Size: &size,
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			PortAllocatorAnnotationKey: `{"allocations":[
				{"name":"http","env":"HTTP","scope":"PodScoped"},
				{"name":"metrics","env":"METRICS","scope":"PodScoped"},
				{"name":"rpc","env":"RPC","scope":"RoleScoped"}]}`,
		}}},
	}}
	pod := GetReferencePodName(instance, "worker")
	instance.Annotations = map[string]string{FormatPodScopedPortKey(pod, "http"): "31000"}
	set := &workloadsv1alpha2.RoleInstanceSet{}
	set.Annotations = map[string]string{"worker.rpc": "31001"}
	require.NoError(t, EnsurePortsForInstance(instance, set))
	require.Equal(t, "31002", instance.Annotations[FormatPodScopedPortKey(pod, "metrics")])
	set.Annotations["worker.rpc"] = "31000"
	require.ErrorContains(t, EnsurePortsForInstance(instance.DeepCopy(), set), "already assigned")
}

func TestEnsurePortsForInstanceKeepsExistingAssignments(t *testing.T) {
	portAllocator = newTestAllocator(30000, 2768)

	configJSON := `{"allocations":[
		{"name":"pod-port","env":"POD_PORT","scope":"PodScoped"},
		{"name":"role-port","env":"ROLE_PORT","scope":"RoleScoped"}
	]}`
	size := int32(2)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "s-0", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{
					Name: "comp",
					Size: &size,
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{PortAllocatorAnnotationKey: configJSON},
						},
					},
				},
			},
		},
	}
	instance.Annotations = map[string]string{
		// Already assigned by the original instance render; it must survive a
		// spec move that fills in only the missing pod.
		FormatPodScopedPortKey("s-0-comp-0", "pod-port"): "31000",
	}
	instanceSet := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "s",
			Namespace: "default",
			Annotations: map[string]string{
				FormatRoleScopedPortKey("comp", "role-port"): "32000",
			},
		},
	}

	require.NoError(t, EnsurePortsForInstance(instance, instanceSet))

	if got := instance.Annotations[FormatPodScopedPortKey("s-0-comp-0", "pod-port")]; got != "31000" {
		t.Fatalf("existing pod-scoped port changed: got %q, want 31000", got)
	}
	if got := instance.Annotations[FormatRoleScopedPortKey("comp", "role-port")]; got != "32000" {
		t.Fatalf("role-scoped port not copied: got %q, want 32000", got)
	}
	newPort := instance.Annotations[FormatPodScopedPortKey("s-0-comp-1", "pod-port")]
	if newPort == "" {
		t.Fatal("missing pod-scoped port was not allocated")
	}
	if newPort == "31000" {
		t.Fatalf("new pod-scoped port reused an existing assignment: %q", newPort)
	}
}

func TestEnsurePortsForInstanceCopiesReAllocatedRoleScopedPort(t *testing.T) {
	portAllocator = newTestAllocator(30000, 2768)

	configJSON := `{"allocations":[{"name":"role-port","env":"ROLE_PORT","scope":"RoleScoped"}]}`
	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "re-add-0",
			Namespace: "default",
			// The stale value from before the allocation was removed and
			// re-added at the set level with a new value.
			Annotations: map[string]string{
				FormatRoleScopedPortKey("comp", "role-port"): "31000",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{{
				Name: "comp",
				Size: &size,
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{PortAllocatorAnnotationKey: configJSON},
					},
				},
			}},
		},
	}
	instanceSet := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "re-add",
			Namespace: "default",
			Annotations: map[string]string{
				FormatRoleScopedPortKey("comp", "role-port"): "32000",
			},
		},
	}

	require.NoError(t, EnsurePortsForInstance(instance, instanceSet))
	if got := instance.Annotations[FormatRoleScopedPortKey("comp", "role-port")]; got != "32000" {
		t.Fatalf("a requested role-scoped port must follow the RoleInstanceSet allocation, got %q, want 32000", got)
	}
}

func TestEnsurePortsForInstanceRejectsInvalidRoleScopedSetValues(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "non-numeric value", value: "http"},
		{name: "zero value", value: "0"},
		{name: "value above uint16 range", value: "65536"},
		{name: "empty value", value: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			portAllocator = newTestAllocator(30000, 2768)

			configJSON := `{"allocations":[{"name":"role-port","env":"ROLE_PORT","scope":"RoleScoped"}]}`
			size := int32(1)
			instance := &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-set-value-0", Namespace: "default"},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					Components: []workloadsv1alpha2.RoleInstanceComponent{{
						Name: "comp",
						Size: &size,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{PortAllocatorAnnotationKey: configJSON},
							},
						},
					}},
				},
			}
			instanceSet := &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bad-set-value",
					Namespace: "default",
					Annotations: map[string]string{
						FormatRoleScopedPortKey("comp", "role-port"): tt.value,
					},
				},
			}

			err := EnsurePortsForInstance(instance, instanceSet)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid value on the RoleInstanceSet")
			assert.NotContains(t, instance.Annotations, FormatRoleScopedPortKey("comp", "role-port"),
				"an invalid set value must not be copied into the instance")
		})
	}
}

func TestValidateReferencesResolvable(t *testing.T) {
	targetConfig := func(portName string) string {
		return `{"allocations":[{"name":"` + portName + `","env":"TARGET_PORT","scope":"PodScoped"}]}`
	}
	referenceConfig := `{"references":[{"from":"ri-0.target.http","env":"TARGET_PORT"}]}`

	newInstance := func(targetPortName string) *workloadsv1alpha2.RoleInstance {
		size := int32(1)
		return &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "ri-0", Namespace: "default"},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{
					{
						Name: "target",
						Size: &size,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{PortAllocatorAnnotationKey: targetConfig(targetPortName)},
							},
						},
					},
					{
						Name: "consumer",
						Size: &size,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{PortAllocatorAnnotationKey: referenceConfig},
							},
						},
					},
				},
			},
		}
	}

	t.Run("resolvable reference passes", func(t *testing.T) {
		instance := newInstance("http")
		instance.Annotations = map[string]string{"ri-0-target-0.http": "31000"}
		require.NoError(t, ValidateReferencesResolvable(instance))
	})

	t.Run("size-zero target component fails closed before any deletion", func(t *testing.T) {
		instance := newInstance("http")
		zero := int32(0)
		instance.Spec.Components[0].Size = &zero
		err := ValidateReferencesResolvable(instance)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "with size 0")
	})

	t.Run("missing allocated reference value fails closed", func(t *testing.T) {
		instance := newInstance("http")
		err := ValidateReferencesResolvable(instance)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no allocated port")
	})

	t.Run("invalid allocated reference value fails closed", func(t *testing.T) {
		instance := newInstance("http")
		instance.Annotations = map[string]string{"ri-0-target-0.http": "0"}
		err := ValidateReferencesResolvable(instance)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid port value")
	})

	t.Run("removed target allocation fails closed", func(t *testing.T) {
		instance := newInstance("rpc")
		err := ValidateReferencesResolvable(instance)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no longer declares")
	})

	t.Run("scope changes follow the declared target even with both keys", func(t *testing.T) {
		instance := newInstance("http")
		podKey := FormatPodScopedPortKey(GetReferencePodName(instance, "target"), "http")
		instance.Annotations = map[string]string{podKey: "31001"}
		set := &workloadsv1alpha2.RoleInstanceSet{}
		set.Annotations = map[string]string{"target.http": "32002"}
		cfg, err := ParsePortAllocatorConfigFromTemplate(&instance.Spec.Components[1].Template)
		require.NoError(t, err)
		for _, step := range []struct{ scope, want string }{
			{"RoleScoped", "32002"},
			{"PodScoped", "31001"},
			{"RoleScoped", "32002"},
		} {
			instance.Spec.Components[0].Template.Annotations[PortAllocatorAnnotationKey] =
				`{"allocations":[{"name":"http","env":"TARGET_PORT","scope":"` + step.scope + `"}]}`
			require.NoError(t, EnsurePortsForInstance(instance, set))
			require.NoError(t, ValidateReferencesResolvable(instance))
			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "consumer"}}}}
			require.NoError(t, InjectPortsIntoPod(pod, instance, cfg, "consumer"))
			require.Equal(t, step.want, pod.Spec.Containers[0].Env[0].Value)
			missing, err := PodMissingAllocatedPorts(pod, instance, cfg, "consumer")
			require.NoError(t, err)
			require.False(t, missing)
			pod.Spec.Containers[0].Env[0].Value = "30000"
			missing, err = PodMissingAllocatedPorts(pod, instance, cfg, "consumer")
			require.NoError(t, err)
			require.True(t, missing)
		}
	})

	t.Run("role-scoped target resolves through the role-scoped key", func(t *testing.T) {
		instance := newInstance("http")
		instance.Spec.Components[0].Template.Annotations[PortAllocatorAnnotationKey] =
			`{"allocations":[{"name":"http","env":"TARGET_PORT","scope":"RoleScoped"}]}`
		// A role-scoped target needs only the component key.
		instance.Annotations = map[string]string{"target.http": "31000"}
		require.NoError(t, ValidateReferencesResolvable(instance))
	})

	t.Run("role-scoped target without an allocated value fails closed", func(t *testing.T) {
		instance := newInstance("http")
		instance.Spec.Components[0].Template.Annotations[PortAllocatorAnnotationKey] =
			`{"allocations":[{"name":"http","env":"TARGET_PORT","scope":"RoleScoped"}]}`
		err := ValidateReferencesResolvable(instance)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no allocated port")
	})

	t.Run("missing target component config fails closed", func(t *testing.T) {
		size := int32(1)
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "ri-0", Namespace: "default"},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{{
					Name: "consumer",
					Size: &size,
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{PortAllocatorAnnotationKey: referenceConfig},
						},
					},
				}},
			},
		}
		err := ValidateReferencesResolvable(instance)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "declares no port-allocator config")
	})

	t.Run("nil instance passes", func(t *testing.T) {
		require.NoError(t, ValidateReferencesResolvable(nil))
	})

	t.Run("empty target annotation value fails closed instead of panicking", func(t *testing.T) {
		size := int32(1)
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "ri-0", Namespace: "default"},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{
					{
						Name: "target",
						Size: &size,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								// Key present but empty: HasPortAllocatorConfig
								// is true while the parsed config is nil.
								Annotations: map[string]string{PortAllocatorAnnotationKey: ""},
							},
						},
					},
					{
						Name: "consumer",
						Size: &size,
						Template: corev1.PodTemplateSpec{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{PortAllocatorAnnotationKey: referenceConfig},
							},
						},
					},
				},
			},
		}
		err := ValidateReferencesResolvable(instance)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "declares no port-allocator config")
	})
}

func TestParsePortAllocatorConfigFromAnnotations(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		expectNil   bool
		expectError bool
		checkResult func(t *testing.T, config *PortAllocatorConfig)
	}{
		{
			name:        "nil annotations",
			annotations: nil,
			expectNil:   true,
		},
		{
			name:        "no port allocator annotation",
			annotations: map[string]string{"other-key": "value"},
			expectNil:   true,
		},
		{
			name: "valid config",
			annotations: map[string]string{
				"rolebasedgroup.workloads.x-k8s.io/port-allocator": `{
					"allocations": [
						{"name": "grpc", "env": "GRPC_PORT", "scope": "PodScoped"}
					]
				}`,
			},
			checkResult: func(t *testing.T, config *PortAllocatorConfig) {
				assert.NotNil(t, config)
				assert.Len(t, config.Allocations, 1)
				assert.Equal(t, "grpc", config.Allocations[0].Name)
			},
		},
		{
			name: "invalid JSON",
			annotations: map[string]string{
				"rolebasedgroup.workloads.x-k8s.io/port-allocator": `{invalid}`,
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := ParsePortAllocatorConfigFromAnnotations(tt.annotations)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			if tt.expectNil {
				assert.Nil(t, config)
			}
			if tt.checkResult != nil {
				tt.checkResult(t, config)
			}
		})
	}
}

func TestEnsurePortsForInstanceFailsWhenAllocatorUnavailable(t *testing.T) {
	// The global allocator is disabled; requests fail instead of silently
	// leaving a spec move without its port annotations.
	portAllocator = &PortAllocator{enabled: false}

	configJSON := `{"allocations":[{"name":"pod-port","env":"POD_PORT","scope":"PodScoped"}]}`
	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "s-0", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{{
				Name: "comp",
				Size: &size,
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{PortAllocatorAnnotationKey: configJSON},
					},
				},
			}},
		},
	}
	instanceSet := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default"},
	}

	err := EnsurePortsForInstance(instance, instanceSet)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to allocate pod-scoped ports")
}

func TestPodMissingAllocatedPorts(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ri-0",
			Namespace: "default",
			Annotations: map[string]string{
				FormatRoleScopedPortKey("worker", "http"):      "32000",
				FormatPodScopedPortKey("ri-0-worker-0", "rpc"): "32001",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{},
	}
	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "http", Scope: RoleScoped, Env: "HTTP_PORT", Protocol: "TCP", AnnotationKey: "rbg.io/http-port"},
			{Name: "rpc", Scope: PodScoped, Env: "RPC_PORT", Protocol: "TCP"},
		},
	}
	basePod := func() *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ri-0-worker-0",
				Namespace: "default",
				Annotations: map[string]string{
					"rbg.io/http-port": "32000",
				},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "worker",
				Ports: []corev1.ContainerPort{
					{ContainerPort: 32000, Protocol: corev1.ProtocolTCP},
					{ContainerPort: 32001, Protocol: corev1.ProtocolTCP},
				},
				Env: []corev1.EnvVar{
					{Name: "HTTP_PORT", Value: "32000"},
					{Name: "RPC_PORT", Value: "32001"},
				},
			}}},
		}
	}

	t.Run("fully injected pod matches", func(t *testing.T) {
		missing, err := PodMissingAllocatedPorts(basePod(), instance, config, "worker")
		require.NoError(t, err)
		assert.False(t, missing)
	})

	t.Run("missing env forces recreation", func(t *testing.T) {
		pod := basePod()
		pod.Spec.Containers[0].Env = pod.Spec.Containers[0].Env[:1]
		missing, err := PodMissingAllocatedPorts(pod, instance, config, "worker")
		require.NoError(t, err)
		assert.True(t, missing)
	})

	t.Run("missing container port forces recreation", func(t *testing.T) {
		pod := basePod()
		pod.Spec.Containers[0].Ports = pod.Spec.Containers[0].Ports[:1]
		missing, err := PodMissingAllocatedPorts(pod, instance, config, "worker")
		require.NoError(t, err)
		assert.True(t, missing)
	})

	t.Run("stale annotation forces recreation", func(t *testing.T) {
		pod := basePod()
		pod.Annotations["rbg.io/http-port"] = "31000"
		missing, err := PodMissingAllocatedPorts(pod, instance, config, "worker")
		require.NoError(t, err)
		assert.True(t, missing)
	})

	t.Run("unassigned allocation fails instead of recreating", func(t *testing.T) {
		bare := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{Name: "ri-0", Namespace: "default"}}
		_, err := PodMissingAllocatedPorts(basePod(), bare, config, "worker")
		require.Error(t, err)
	})

	t.Run("stale env value forces recreation", func(t *testing.T) {
		pod := basePod()
		pod.Spec.Containers[0].Env = []corev1.EnvVar{
			{Name: "HTTP_PORT", Value: "31000"},
			{Name: "RPC_PORT", Value: "32001"},
		}
		missing, err := PodMissingAllocatedPorts(pod, instance, config, "worker")
		require.NoError(t, err)
		assert.True(t, missing)
	})

	t.Run("host network pod without host port forces recreation", func(t *testing.T) {
		pod := basePod()
		pod.Spec.HostNetwork = true
		pod.Spec.Containers[0].Ports = []corev1.ContainerPort{
			{ContainerPort: 32000, Protocol: corev1.ProtocolTCP, HostPort: 0},
		}
		missing, err := PodMissingAllocatedPorts(pod, instance, config, "worker")
		require.NoError(t, err)
		assert.True(t, missing)
	})

	t.Run("host network pod with host port matches", func(t *testing.T) {
		pod := basePod()
		pod.Spec.HostNetwork = true
		pod.Spec.Containers[0].Ports = []corev1.ContainerPort{
			{ContainerPort: 32000, Protocol: corev1.ProtocolTCP, HostPort: 32000},
			{ContainerPort: 32001, Protocol: corev1.ProtocolTCP, HostPort: 32001},
		}
		missing, err := PodMissingAllocatedPorts(pod, instance, config, "worker")
		require.NoError(t, err)
		assert.False(t, missing)
	})

	t.Run("reference mismatch forces recreation", func(t *testing.T) {
		refConfig := &PortAllocatorConfig{References: []PortReference{{From: "ri-0.worker.rpc", Env: "RPC_PORT"}}}
		pod := basePod()
		pod.Spec.Containers[0].Env = nil
		missing, err := PodMissingAllocatedPorts(pod, instance, refConfig, "worker")
		require.NoError(t, err)
		assert.True(t, missing)
	})
}
