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
	"fmt"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instanceutil "sigs.k8s.io/rbgs/pkg/inplace/instance"
	roleinstanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

const (
	// PortAllocatorAnnotationKey is the annotation key for port allocator configuration
	PortAllocatorAnnotationKey = "rolebasedgroup.workloads.x-k8s.io/port-allocator"
)

// FormatPodScopedPortKey returns the key for pod-scoped port allocation
// Format: <pod-name>.<port-name>
func FormatPodScopedPortKey(podName, portName string) string {
	return podName + "." + portName
}

// FormatRoleScopedPortKey returns the key for role-scoped port allocation
// Format: <component-name>.<port-name> (shared across all pods with the same component)
func FormatRoleScopedPortKey(componentName, portName string) string {
	return componentName + "." + portName
}

// AllocateRoleScopedPorts allocates RoleScoped ports and returns a map for annotation
// The returned map uses format: <component-name>.<port-name> -> port value (string)
func AllocateRoleScopedPorts(config *PortAllocatorConfig, componentName string) (map[string]string, error) {
	roleScopedAllocs := config.GetRoleScopedAllocations()
	if len(roleScopedAllocs) == 0 {
		return nil, nil
	}

	ports, err := AllocateBatch(int32(len(roleScopedAllocs)))
	if err != nil {
		return nil, fmt.Errorf("failed to allocate role-scoped ports: %w", err)
	}

	result := make(map[string]string, len(roleScopedAllocs))
	for i, alloc := range roleScopedAllocs {
		key := FormatRoleScopedPortKey(componentName, alloc.Name)
		result[key] = strconv.Itoa(int(ports[i]))
	}
	return result, nil
}

// allocatePodScopedPorts allocates PodScoped ports that are not in reserved
// under their own protocol and returns them for the Pod annotation, keyed
// <pod-name>.<port-name> -> port value (string). It is unexported because a nil
// reserved map gives no RoleScoped collision avoidance at all; callers go
// through the reconcile path, which always passes the RoleScoped ports.
//
// The PodScoped and RoleScoped ports of a component are drawn in separate
// AllocateBatch calls, and an allocator only keeps the ports of one call apart,
// so a PodScoped port can come back equal to a RoleScoped port of the same Pod.
// Both are injected into that Pod, and when they share a protocol a server that
// listens on both fails to bind; the same number under another protocol does
// not conflict, so reserved is keyed by protocol and a PodScoped port only
// avoids the reserved ports of its own protocol. The ports are stored on the
// RoleInstance, so a recreated Pod gets the same pair again; an instance
// created before this check can therefore keep a colliding pair, and deleting
// that RoleInstance is what reallocates its ports.
//
// One batch of len(PodScoped) plus the largest per-protocol reserved count of
// distinct ports always holds a valid assignment. When that exceeds a known
// range the whole range is drawn instead, so a nearly full range still
// succeeds whenever any valid assignment exists (for example a UDP PodScoped
// port taking the number of a TCP RoleScoped one).
func allocatePodScopedPorts(config *PortAllocatorConfig, podName string, reserved map[corev1.Protocol]map[int32]struct{}) (map[string]string, error) {
	if config == nil {
		return nil, nil
	}

	podScopedAllocs := config.GetPodScopedAllocations()
	if len(podScopedAllocs) == 0 {
		return nil, nil
	}

	// Only reserved ports the allocator can draw can collide. The others (say
	// a stale annotation left after the range was narrowed) are left out so
	// they neither enlarge the batch for nothing nor inflate the reserved
	// counts in the error below; a nearly full range succeeds either way,
	// since the batch is capped at the range.
	drawable := make(map[corev1.Protocol]map[int32]struct{}, len(reserved))
	maxReserved := 0
	for protocol, ports := range reserved {
		protocol = normalizeProtocol(protocol)
		for port := range ports {
			if !inAllocatorRange(port) {
				continue
			}
			if drawable[protocol] == nil {
				drawable[protocol] = make(map[int32]struct{})
			}
			drawable[protocol][port] = struct{}{}
		}
		if n := len(drawable[protocol]); n > maxReserved {
			maxReserved = n
		}
	}

	batch := int32(len(podScopedAllocs) + maxReserved)
	if maxReserved > 0 && portAllocator != nil && portAllocator.portRange > 0 && batch > portAllocator.portRange {
		batch = portAllocator.portRange
	}
	candidates, err := AllocateBatch(batch)
	if err != nil {
		return nil, fmt.Errorf("failed to allocate pod-scoped ports: %w", err)
	}

	ports, ok := assignPodScopedPorts(podScopedAllocs, candidates, drawable)
	if !ok {
		if len(candidates) < len(podScopedAllocs) {
			return nil, fmt.Errorf("failed to allocate pod-scoped ports: %d ports needed but only %d candidates in the range",
				len(podScopedAllocs), len(candidates))
		}
		return nil, fmt.Errorf("failed to allocate pod-scoped ports: no assignment of %d ports from %d candidates avoids the reserved ports of their protocol (%s)",
			len(podScopedAllocs), len(candidates), formatReservedCounts(drawable))
	}

	result := make(map[string]string, len(podScopedAllocs))
	for i, alloc := range podScopedAllocs {
		key := FormatPodScopedPortKey(podName, alloc.Name)
		result[key] = strconv.Itoa(int(ports[i]))
	}
	return result, nil
}

// formatReservedCounts lists the reserved port count of each protocol, sorted
// by protocol, such as "TCP: 2, UDP: 1".
func formatReservedCounts(reserved map[corev1.Protocol]map[int32]struct{}) string {
	protocols := make([]string, 0, len(reserved))
	for protocol := range reserved {
		protocols = append(protocols, string(protocol))
	}
	sort.Strings(protocols)
	parts := make([]string, 0, len(protocols))
	for _, protocol := range protocols {
		parts = append(parts, fmt.Sprintf("%s: %d", protocol, len(reserved[corev1.Protocol(protocol)])))
	}
	return strings.Join(parts, ", ")
}

// assignPodScopedPorts gives every allocation a distinct candidate that is not
// reserved under the allocation's protocol, or reports false when no such
// assignment exists. It is a bipartite matching (augmenting paths) over a
// handful of allocations that prefers free candidates in order, so without
// reserved ports allocation i simply gets candidate i. AllocateBatch returns
// distinct ports, so distinct candidates give distinct PodScoped ports.
func assignPodScopedPorts(allocs []PortAllocation, candidates []int32, reserved map[corev1.Protocol]map[int32]struct{}) ([]int32, bool) {
	owner := make([]int, len(candidates))
	for i := range owner {
		owner[i] = -1
	}
	allowed := func(alloc, candidate int) bool {
		_, taken := reserved[normalizeProtocol(allocs[alloc].Protocol)][candidates[candidate]]
		return !taken
	}
	var augment func(alloc int, seen []bool) bool
	augment = func(alloc int, seen []bool) bool {
		// Take a free candidate first, so assignments made earlier only move
		// when there is no other way to place this allocation.
		for c := range candidates {
			if owner[c] < 0 && allowed(alloc, c) {
				owner[c] = alloc
				return true
			}
		}
		for c := range candidates {
			if seen[c] || !allowed(alloc, c) {
				continue
			}
			seen[c] = true
			if augment(owner[c], seen) {
				owner[c] = alloc
				return true
			}
		}
		return false
	}
	for alloc := range allocs {
		if !augment(alloc, make([]bool, len(candidates))) {
			return nil, false
		}
	}
	ports := make([]int32, len(allocs))
	for c, alloc := range owner {
		if alloc >= 0 {
			ports[alloc] = candidates[c]
		}
	}
	return ports, true
}

// InjectPortsIntoPod injects allocated ports into the pod spec as environment variables and annotations
// instance is used to determine the role template type for reference port resolution
// componentName is used to look up RoleScoped ports
func InjectPortsIntoPod(pod *corev1.Pod, instance *workloadsv1alpha2.RoleInstance, config *PortAllocatorConfig, componentName string) error {
	if config == nil || len(instance.Annotations) == 0 {
		return nil
	}
	portAnnotations := instance.Annotations

	for _, alloc := range config.Allocations {
		var key string
		if alloc.Scope == PodScoped {
			key = FormatPodScopedPortKey(pod.Name, alloc.Name)
		} else {
			key = FormatRoleScopedPortKey(componentName, alloc.Name)
		}

		portValue, exists := portAnnotations[key]
		if !exists {
			return fmt.Errorf("port not found for allocation %s (key: %s)", alloc.Name, key)
		}

		port, err := parsePortValue(portValue)
		if err != nil {
			return fmt.Errorf("invalid port value for allocation %s (key: %s): %q", alloc.Name, key, portValue)
		}

		if err := injectContainerPort(pod, int32(port), alloc.Protocol); err != nil {
			return fmt.Errorf("failed to inject port for allocation %s into pod %s: %w", alloc.Name, pod.Name, err)
		}

		injectEnvVar(pod, alloc.Env, portValue)

		if alloc.AnnotationKey != "" {
			if pod.Annotations == nil {
				pod.Annotations = make(map[string]string)
			}
			pod.Annotations[alloc.AnnotationKey] = portValue
		}
	}

	// Process references
	for _, ref := range config.References {
		// References resolve within the current RoleInstance: the role segment
		// is parsed for validation only and is not used for the lookup.
		_, refComponentName, portName, err := ParseReference(ref.From)
		if err != nil {
			return fmt.Errorf("invalid reference %s: %w", ref.From, err)
		}

		refPodName := GetReferencePodName(instance, refComponentName)
		if refPodName == "" {
			return fmt.Errorf("cannot determine pod name for reference %s", ref.From)
		}

		// The referenced port is PodScoped (keyed by the target pod) or
		// RoleScoped (keyed by the target component), as component discovery
		// resolves portRefs.
		key := FormatPodScopedPortKey(refPodName, portName)
		portValue, exists := portAnnotations[key]
		if !exists {
			roleKey := FormatRoleScopedPortKey(refComponentName, portName)
			if portValue, exists = portAnnotations[roleKey]; !exists {
				return fmt.Errorf("referenced port not found: %s (keys: %s, %s)", ref.From, key, roleKey)
			}
			key = roleKey
		}

		// Validate like allocations so a corrupted or hand-edited annotation
		// never reaches the container environment.
		if _, err := parsePortValue(portValue); err != nil {
			return fmt.Errorf("invalid port value for reference %s (key: %s): %q", ref.From, key, portValue)
		}

		injectEnvVar(pod, ref.Env, portValue)
	}

	return nil
}

// parsePortValue parses an annotated port value and rejects zero and values
// outside the 16-bit port range.
func parsePortValue(portValue string) (uint64, error) {
	port, err := strconv.ParseUint(portValue, 10, 16)
	if err != nil {
		return 0, err
	}
	if port == 0 {
		return 0, fmt.Errorf("port must be non-zero")
	}
	return port, nil
}

// injectContainerPort declares the allocated port on the first regular container.
// For host-network Pods, hostPort is set to the allocated port so the scheduler's
// NodePorts plugin can account for it. For regular Pods, hostPort remains unset;
// containerPort is declarative and does not reserve a port on the node.
func injectContainerPort(pod *corev1.Pod, port int32, protocol corev1.Protocol) error {
	if len(pod.Spec.Containers) == 0 {
		return fmt.Errorf("pod has no regular containers")
	}

	protocol = normalizeProtocol(protocol)

	// Reuse an existing declaration in any regular container. This avoids adding
	// a duplicate declaration to the first container when the port already exists
	// in a later container.
	for ci := range pod.Spec.Containers {
		ports := pod.Spec.Containers[ci].Ports
		for pi := range ports {
			existing := &ports[pi]
			if normalizeProtocol(existing.Protocol) != protocol || existing.ContainerPort != port {
				continue
			}

			if !pod.Spec.HostNetwork {
				return nil
			}

			switch existingHostPort := existing.HostPort; existingHostPort {
			case 0, port:
				existing.HostPort = port
				return nil
			default:
				return fmt.Errorf("host port %d does not match container port %d", existingHostPort, port)
			}
		}
	}

	if pod.Spec.HostNetwork {
		for ci := range pod.Spec.Containers {
			ports := pod.Spec.Containers[ci].Ports
			for pi := range ports {
				existing := &ports[pi]
				if normalizeProtocol(existing.Protocol) == protocol && existing.HostPort == port {
					return fmt.Errorf("host port %d with protocol %s already exists", port, protocol)
				}
			}
		}
	}

	containerPort := corev1.ContainerPort{
		ContainerPort: port,
		Protocol:      protocol,
	}
	if pod.Spec.HostNetwork {
		containerPort.HostPort = port
	}

	pod.Spec.Containers[0].Ports = append(pod.Spec.Containers[0].Ports, containerPort)
	return nil
}

func normalizeProtocol(protocol corev1.Protocol) corev1.Protocol {
	if protocol == "" {
		return corev1.ProtocolTCP
	}
	return protocol
}

// injectEnvVar injects an environment variable with a direct value
func injectEnvVar(pod *corev1.Pod, envName, value string) {
	envVar := corev1.EnvVar{
		Name:  envName,
		Value: value,
	}

	// Add to all containers
	for i := range pod.Spec.Containers {
		pod.Spec.Containers[i].Env = appendOrReplaceEnv(pod.Spec.Containers[i].Env, envVar)
	}

	// Add to all init containers
	for i := range pod.Spec.InitContainers {
		pod.Spec.InitContainers[i].Env = appendOrReplaceEnv(pod.Spec.InitContainers[i].Env, envVar)
	}
}

// appendOrReplaceEnv appends or replaces an environment variable
func appendOrReplaceEnv(envs []corev1.EnvVar, newEnv corev1.EnvVar) []corev1.EnvVar {
	for i, env := range envs {
		if env.Name == newEnv.Name {
			envs[i] = newEnv
			return envs
		}
	}
	return append(envs, newEnv)
}

// GetReferencePodName constructs the pod name for a referenced component
// Uses the FormatComponentPodName utility to ensure consistent pod naming logic.
// The reference always points to the first pod (id=0) of the target component.
func GetReferencePodName(instance *workloadsv1alpha2.RoleInstance, componentName string) string {
	if instance == nil {
		return ""
	}
	roleTemplateType := instance.GetRoleTemplateType()
	return roleinstanceutil.FormatComponentPodName(instance.Name, componentName, 0, roleTemplateType)
}

// CollectRoleScopedPortsFromInstanceSet collects RoleScoped ports from InstanceSet annotation for a specific component
func CollectRoleScopedPortsFromInstanceSet(instanceSetAnnotations map[string]string, componentName string, config *PortAllocatorConfig) map[string]string {
	if instanceSetAnnotations == nil || config == nil {
		return nil
	}

	result := make(map[string]string)
	for _, alloc := range config.GetRoleScopedAllocations() {
		key := FormatRoleScopedPortKey(componentName, alloc.Name)
		if port, exists := instanceSetAnnotations[key]; exists {
			result[key] = port
		}
	}
	return result
}

// CollectAllPortsForInstance collects all ports needed for an instance
// This includes RoleScoped ports from InstanceSet and PodScoped ports for each pod
func CollectAllPortsForInstance(instanceSetAnnotations map[string]string, componentName string, config *PortAllocatorConfig) map[string]string {
	result := make(map[string]string)

	// Collect RoleScoped ports from InstanceSet annotation
	if roleScopedPorts := CollectRoleScopedPortsFromInstanceSet(instanceSetAnnotations, componentName, config); roleScopedPorts != nil {
		for k, v := range roleScopedPorts {
			result[k] = v
		}
	}

	return result
}

// AllocatePortsForInstance derives RoleScoped ports and allocates PodScoped ports for an instance.
//
// It runs only when the instance is created and nothing retries it, so an
// instance created after a PodScoped allocation failure would lack those
// annotations and its Pods would fail with a less specific "port not found"
// error. Allocation failures, config parse failures and RoleScoped ports
// missing from the RoleInstanceSet are returned (joined across components) so
// callers can fail the creation and surface the root cause; the annotations
// that could be allocated are still set. Within a component the PodScoped
// loop stops at the first allocation failure and records only that error,
// since the remaining pods would usually fail the same way. Callers do not
// create this instance on error, but may still create the other slots or
// instances whose allocation succeeded.
func AllocatePortsForInstance(instance *workloadsv1alpha2.RoleInstance, instanceSet *workloadsv1alpha2.RoleInstanceSet) error {
	if instance.Annotations == nil {
		instance.Annotations = make(map[string]string)
	}

	var errs []error

	for _, component := range instance.Spec.Components {
		if !HasPortAllocatorConfig(&component.Template) {
			continue
		}
		config, err := ParsePortAllocatorConfigFromTemplate(&component.Template)
		if err != nil {
			errs = append(errs, fmt.Errorf("component %s: %w", component.Name, err))
			continue
		}

		// Copy RoleScoped ports from InstanceSet annotation to Instance annotation.
		// They are injected into every Pod of the component, so its PodScoped
		// ports must differ from those of a protocol a PodScoped port uses; the
		// same number under another protocol does not conflict.
		podScopedProtocols := make(map[corev1.Protocol]struct{})
		for _, alloc := range config.GetPodScopedAllocations() {
			podScopedProtocols[normalizeProtocol(alloc.Protocol)] = struct{}{}
		}
		roleScopedPorts := make(map[corev1.Protocol]map[int32]struct{})
		for _, alloc := range config.GetRoleScopedAllocations() {
			key := FormatRoleScopedPortKey(component.Name, alloc.Name)
			port, exists := instanceSet.Annotations[key]
			if !exists {
				// RoleScoped ports are allocated only when the RoleInstanceSet is
				// created, so one declared later has no annotation to copy, and
				// updates only carry existing keys over. Allocating it on update
				// is out of scope here; until then the set stays in this error.
				// To recover, add the <component>.<port-name> annotation with a
				// free port to the RoleInstanceSet (updates keep it), or recreate
				// the set so every RoleScoped port is allocated.
				errs = append(errs, fmt.Errorf("component %s: role-scoped port %s: %w", component.Name, key, ErrRoleScopedPortNotFound))
				continue
			}
			value, err := parsePortValue(port)
			if err != nil {
				errs = append(errs, fmt.Errorf("component %s: role-scoped port %s: %w", component.Name, key, err))
				continue
			}
			instance.Annotations[key] = port
			protocol := normalizeProtocol(alloc.Protocol)
			if _, shared := podScopedProtocols[protocol]; shared {
				if roleScopedPorts[protocol] == nil {
					roleScopedPorts[protocol] = make(map[int32]struct{})
				}
				roleScopedPorts[protocol][int32(value)] = struct{}{}
			}
		}

		// Allocate PodScoped ports for each pod that will be created
		size := instanceutil.GetComponentSize(&component)
		for id := int32(0); id < size; id++ {
			roleTemplateType := instance.GetRoleTemplateType()
			podName := roleinstanceutil.FormatComponentPodName(instance.Name, component.Name, id, roleTemplateType)
			podAnnotations, err := allocatePodScopedPorts(config, podName, roleScopedPorts)
			if err != nil {
				// Name the pod by component and index, not podName: a stateless
				// instance that failed allocation is never created, so its random
				// name would change the message on every retry.
				errs = append(errs, fmt.Errorf("component %s pod %d: %w", component.Name, id, err))
				break
			}
			for k, v := range podAnnotations {
				instance.Annotations[k] = v
			}
		}
	}
	return summarizeAllocationErrors(errs)
}

// summarizeAllocationErrors keeps the first error's message and counts the
// rest, like the per-slot summary in the stateful reconciler, so the message
// stays one line when several components or ports fail; it feeds the set's
// Progressing condition and Warning event. Every error stays matchable with
// errors.Is and errors.As, not only the first.
func summarizeAllocationErrors(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}
	return &allocationErrors{errs: errs}
}

type allocationErrors struct {
	errs []error
}

func (e *allocationErrors) Error() string {
	return fmt.Sprintf("%v (and %d more port allocation errors)", e.errs[0], len(e.errs)-1)
}

func (e *allocationErrors) Unwrap() []error {
	return e.errs
}
