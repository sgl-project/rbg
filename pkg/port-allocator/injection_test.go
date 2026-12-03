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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

func injectionTestInstance(podName, portValue string) *workloadsv1alpha2.RoleInstance {
	return &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-instance",
			Labels:      map[string]string{constants.RoleTypeLabelKey: string(constants.ComponentsTemplateType)},
			Annotations: map[string]string{FormatPodScopedPortKey(podName, "metrics"): portValue},
		},
	}
}

func TestRemovedPortInjections(t *testing.T) {
	twoAllocations := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "http", Env: "HTTP_PORT", Scope: RoleScoped, Protocol: corev1.ProtocolTCP},
			{Name: "metrics", Env: "METRICS_PORT", Scope: RoleScoped, Protocol: corev1.ProtocolTCP},
		},
	}
	oneAllocation := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "metrics", Env: "METRICS_PORT", Scope: RoleScoped, Protocol: corev1.ProtocolTCP},
		},
	}
	withReference := &PortAllocatorConfig{
		References: []PortReference{{From: "coordinator.http", Env: "COORDINATOR_PORT"}},
	}

	tests := []struct {
		name     string
		old, new *PortAllocatorConfig
		removed  bool
	}{
		{name: "no old config", old: nil, new: twoAllocations, removed: false},
		{name: "identical configs", old: twoAllocations, new: twoAllocations, removed: false},
		{name: "allocation removed", old: twoAllocations, new: oneAllocation, removed: true},
		{name: "whole config removed", old: twoAllocations, new: nil, removed: true},
		{name: "allocation env renamed", old: twoAllocations, new: &PortAllocatorConfig{
			Allocations: []PortAllocation{
				{Name: "http", Env: "WEB_PORT", Scope: RoleScoped, Protocol: corev1.ProtocolTCP},
				{Name: "metrics", Env: "METRICS_PORT", Scope: RoleScoped, Protocol: corev1.ProtocolTCP},
			},
		}, removed: true},
		{name: "reference removed", old: withReference, new: &PortAllocatorConfig{}, removed: true},
		{name: "reference kept", old: withReference, new: withReference, removed: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.removed, RemovedPortInjections(tt.old, tt.new))
		})
	}
}

func TestInjectPortsIntoPodRejectsInvalidPortValues(t *testing.T) {
	tests := []struct {
		name      string
		portValue string
	}{
		{name: "empty value", portValue: ""},
		{name: "zero", portValue: "0"},
		{name: "negative value", portValue: "-1"},
		{name: "above maximum", portValue: "65536"},
		{name: "non-numeric value", portValue: "invalid"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "worker", Image: "worker:latest"}},
				},
			}
			config := &PortAllocatorConfig{
				Allocations: []PortAllocation{
					{Name: "metrics", Env: "METRICS_PORT", Scope: PodScoped},
				},
			}

			err := InjectPortsIntoPod(pod, injectionTestInstance(pod.Name, tt.portValue), config, "worker")

			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid port value")
			assert.Empty(t, pod.Spec.Containers[0].Ports)
			assert.Empty(t, pod.Spec.Containers[0].Env)
		})
	}
}

func TestInjectPortsIntoPodRequiresRegularContainer(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
	}
	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "metrics", Env: "METRICS_PORT", Scope: PodScoped},
		},
	}

	err := InjectPortsIntoPod(pod, injectionTestInstance(pod.Name, "30000"), config, "worker")

	require.ErrorContains(t, err, "pod has no regular containers")
}

func TestInjectPortsIntoPodHandlesExistingPortDeclarations(t *testing.T) {
	tests := []struct {
		name          string
		hostNetwork   bool
		existingPorts []corev1.ContainerPort
		expectError   string
		expectedPorts []corev1.ContainerPort
	}{
		{
			name:          "reuses an existing non-host-network container port",
			hostNetwork:   false,
			existingPorts: []corev1.ContainerPort{{ContainerPort: 30000, Protocol: corev1.ProtocolTCP}},
			expectedPorts: []corev1.ContainerPort{{ContainerPort: 30000, Protocol: corev1.ProtocolTCP}},
		},
		{
			name:          "fills the host port for an existing host-network container port",
			hostNetwork:   true,
			existingPorts: []corev1.ContainerPort{{ContainerPort: 30000, Protocol: corev1.ProtocolTCP}},
			expectedPorts: []corev1.ContainerPort{{ContainerPort: 30000, HostPort: 30000, Protocol: corev1.ProtocolTCP}},
		},
		{
			name:          "reuses an identical host-network port declaration",
			hostNetwork:   true,
			existingPorts: []corev1.ContainerPort{{ContainerPort: 30000, HostPort: 30000, Protocol: corev1.ProtocolTCP}},
			expectedPorts: []corev1.ContainerPort{{ContainerPort: 30000, HostPort: 30000, Protocol: corev1.ProtocolTCP}},
		},
		{
			name:          "rejects a host-network declaration with mismatched host and container ports",
			hostNetwork:   true,
			existingPorts: []corev1.ContainerPort{{ContainerPort: 30000, HostPort: 30001, Protocol: corev1.ProtocolTCP}},
			expectError:   "host port 30001 does not match container port 30000",
		},
		{
			name:          "rejects an existing host port mapped to another container port",
			hostNetwork:   true,
			existingPorts: []corev1.ContainerPort{{ContainerPort: 29999, HostPort: 30000, Protocol: corev1.ProtocolTCP}},
			expectError:   "host port 30000 with protocol TCP already exists",
		},
		{
			name:          "keeps declarations for different protocols separate",
			hostNetwork:   false,
			existingPorts: []corev1.ContainerPort{{ContainerPort: 30000, Protocol: corev1.ProtocolUDP}},
			expectedPorts: []corev1.ContainerPort{
				{ContainerPort: 30000, Protocol: corev1.ProtocolUDP},
				{ContainerPort: 30000, Protocol: corev1.ProtocolTCP},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
				Spec: corev1.PodSpec{
					HostNetwork: tt.hostNetwork,
					Containers: []corev1.Container{{
						Name:  "worker",
						Image: "worker:latest",
						Ports: tt.existingPorts,
					}},
				},
			}
			config := &PortAllocatorConfig{
				Allocations: []PortAllocation{
					{Name: "metrics", Env: "METRICS_PORT", Scope: PodScoped, Protocol: corev1.ProtocolTCP},
				},
			}

			err := InjectPortsIntoPod(pod, injectionTestInstance(pod.Name, "30000"), config, "worker")
			if tt.expectError != "" {
				require.ErrorContains(t, err, tt.expectError)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectedPorts, pod.Spec.Containers[0].Ports)
		})
	}
}

func TestInjectPortsIntoPodReusesPortWithOmittedProtocol(t *testing.T) {
	tests := []struct {
		name        string
		hostNetwork bool
	}{
		{name: "non-host-network pod", hostNetwork: false},
		{name: "host-network pod", hostNetwork: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
				Spec: corev1.PodSpec{
					HostNetwork: tt.hostNetwork,
					Containers: []corev1.Container{{
						Name:  "worker",
						Image: "worker:latest",
						Ports: []corev1.ContainerPort{{ContainerPort: 30000}},
					}},
				},
			}
			config := &PortAllocatorConfig{
				Allocations: []PortAllocation{
					{Name: "metrics", Env: "METRICS_PORT", Scope: PodScoped, Protocol: corev1.ProtocolTCP},
				},
			}

			err := InjectPortsIntoPod(pod, injectionTestInstance(pod.Name, "30000"), config, "worker")
			require.NoError(t, err)

			require.Len(t, pod.Spec.Containers[0].Ports, 1)
			port := pod.Spec.Containers[0].Ports[0]
			assert.Equal(t, int32(30000), port.ContainerPort)
			assert.Equal(t, corev1.ProtocolTCP, normalizeProtocol(port.Protocol))
			if tt.hostNetwork {
				assert.Equal(t, int32(30000), port.HostPort)
			} else {
				assert.Zero(t, port.HostPort)
			}
		})
	}
}

func TestInjectPortsIntoPodReusesPortDeclaredInLaterContainer(t *testing.T) {
	tests := []struct {
		name        string
		hostNetwork bool
	}{
		{name: "non-host-network pod", hostNetwork: false},
		{name: "host-network pod", hostNetwork: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
				Spec: corev1.PodSpec{
					HostNetwork: tt.hostNetwork,
					Containers: []corev1.Container{
						{Name: "engine", Image: "engine:latest"},
						{
							Name:  "sidecar",
							Image: "sidecar:latest",
							Ports: []corev1.ContainerPort{{ContainerPort: 30000, Protocol: corev1.ProtocolTCP}},
						},
					},
				},
			}
			config := &PortAllocatorConfig{
				Allocations: []PortAllocation{
					{Name: "metrics", Env: "METRICS_PORT", Scope: PodScoped, Protocol: corev1.ProtocolTCP},
				},
			}

			err := InjectPortsIntoPod(pod, injectionTestInstance(pod.Name, "30000"), config, "worker")
			require.NoError(t, err)

			assert.Empty(t, pod.Spec.Containers[0].Ports)
			require.Len(t, pod.Spec.Containers[1].Ports, 1)
			port := pod.Spec.Containers[1].Ports[0]
			assert.Equal(t, int32(30000), port.ContainerPort)
			if tt.hostNetwork {
				assert.Equal(t, int32(30000), port.HostPort)
			} else {
				assert.Zero(t, port.HostPort)
			}
		})
	}
}

func TestInjectPortsIntoPodRejectsLaterContainerHostPortConflict(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
		Spec: corev1.PodSpec{
			HostNetwork: true,
			Containers: []corev1.Container{
				{Name: "engine", Image: "engine:latest"},
				{
					Name:  "sidecar",
					Image: "sidecar:latest",
					Ports: []corev1.ContainerPort{{ContainerPort: 29999, HostPort: 30000, Protocol: corev1.ProtocolTCP}},
				},
			},
		},
	}
	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "metrics", Env: "METRICS_PORT", Scope: PodScoped, Protocol: corev1.ProtocolTCP},
		},
	}

	err := InjectPortsIntoPod(pod, injectionTestInstance(pod.Name, "30000"), config, "worker")
	require.ErrorContains(t, err, "host port 30000 with protocol TCP already exists")
	assert.Empty(t, pod.Spec.Containers[0].Ports)
}

func TestInjectPortsIntoPodOnlyDeclaresPortsOnFirstRegularContainer(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "engine", Image: "engine:latest"},
				{Name: "sidecar", Image: "sidecar:latest"},
			},
		},
	}
	config := &PortAllocatorConfig{
		Allocations: []PortAllocation{
			{Name: "metrics", Env: "METRICS_PORT", Scope: PodScoped, Protocol: corev1.ProtocolUDP},
		},
	}

	err := InjectPortsIntoPod(pod, injectionTestInstance(pod.Name, "30000"), config, "worker")
	require.NoError(t, err)

	require.Len(t, pod.Spec.Containers[0].Ports, 1)
	assert.Equal(t, corev1.ContainerPort{
		ContainerPort: 30000,
		Protocol:      corev1.ProtocolUDP,
	}, pod.Spec.Containers[0].Ports[0])
	assert.Empty(t, pod.Spec.Containers[1].Ports)

	for i := range pod.Spec.Containers {
		assert.Len(t, pod.Spec.Containers[i].Env, 1)
	}
}

// TestInjectPortsIntoPodResolvesReferenceToRoleScopedPort covers a reference
// to a port the target component allocates RoleScoped. Its annotation is keyed
// by component, not by the target's first pod, as component discovery already
// resolves it for portRefs.
func TestInjectPortsIntoPodResolvesReferenceToRoleScopedPort(t *testing.T) {
	leaderPod := GetReferencePodName(injectionTestInstance("unused", "1"), "leader")
	tests := []struct {
		name        string
		annotations map[string]string
		want        string
		wantErr     bool
	}{
		{
			name:        "role scoped target",
			annotations: map[string]string{FormatRoleScopedPortKey("leader", "leader-grpc"): "30142"},
			want:        "30142",
		},
		{
			name: "pod scoped target wins",
			annotations: map[string]string{
				FormatPodScopedPortKey(leaderPod, "leader-grpc"): "31000",
				FormatRoleScopedPortKey("leader", "leader-grpc"): "30142",
			},
			want: "31000",
		},
		{
			name:        "port of another component",
			annotations: map[string]string{FormatRoleScopedPortKey("router", "leader-grpc"): "30142"},
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := injectionTestInstance("unused", "1")
			instance.Annotations = tt.annotations
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "worker", Image: "worker:latest"}},
				},
			}
			config := &PortAllocatorConfig{
				References: []PortReference{{Env: "LEADER_GRPC_PORT", From: "prefill.leader.leader-grpc"}},
			}

			err := InjectPortsIntoPod(pod, instance, config, "worker")

			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "referenced port not found")
				assert.Empty(t, pod.Spec.Containers[0].Env)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []corev1.EnvVar{{Name: "LEADER_GRPC_PORT", Value: tt.want}}, pod.Spec.Containers[0].Env)
		})
	}
}

func TestInjectPortsIntoPodRejectsInvalidReferencedPortValues(t *testing.T) {
	leaderPod := GetReferencePodName(injectionTestInstance("unused", "1"), "leader")
	for _, scope := range []struct {
		name string
		key  string
	}{
		{name: "pod scoped", key: FormatPodScopedPortKey(leaderPod, "leader-grpc")},
		{name: "role scoped", key: FormatRoleScopedPortKey("leader", "leader-grpc")},
	} {
		for _, value := range []string{"", "0", "-1", "65536", "invalid"} {
			t.Run(scope.name+"/"+value, func(t *testing.T) {
				instance := injectionTestInstance("unused", "1")
				instance.Annotations = map[string]string{scope.key: value}
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-worker-0"},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker", Image: "worker:latest"}},
					},
				}
				config := &PortAllocatorConfig{
					References: []PortReference{{Env: "LEADER_GRPC_PORT", From: "prefill.leader.leader-grpc"}},
				}

				err := InjectPortsIntoPod(pod, instance, config, "worker")

				require.Error(t, err)
				assert.Contains(t, err.Error(), "invalid port value for reference")
				assert.Contains(t, err.Error(), scope.key)
				assert.Empty(t, pod.Spec.Containers[0].Env)
			})
		}
	}
}
