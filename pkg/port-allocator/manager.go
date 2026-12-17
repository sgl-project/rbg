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
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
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

// AllocatePodScopedPorts allocates PodScoped ports and returns a map for annotation
// The returned map uses format: <pod-name>.<port-name> -> port value (string)
func AllocatePodScopedPorts(config *PortAllocatorConfig, podName string) (map[string]string, error) {
	if config == nil {
		return nil, nil
	}

	podScopedAllocs := config.GetPodScopedAllocations()
	if len(podScopedAllocs) == 0 {
		return nil, nil
	}

	ports, err := AllocateBatch(int32(len(podScopedAllocs)))
	if err != nil {
		return nil, fmt.Errorf("failed to allocate pod-scoped ports: %w", err)
	}

	result := make(map[string]string, len(podScopedAllocs))
	for i, alloc := range podScopedAllocs {
		key := FormatPodScopedPortKey(podName, alloc.Name)
		result[key] = strconv.Itoa(int(ports[i]))
	}
	return result, nil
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

// PodMissingAllocatedPorts reports whether the running Pod lacks any port
// allocation or reference that InjectPortsIntoPod would inject with the values
// currently assigned to the RoleInstance. A Pod created before an allocation
// was added (or before a missing key was filled) does not carry the env,
// containerPort, or annotation; the member-Pod in-place updater only patches
// container images and pod metadata, so such a Pod must be recreated to
// converge. Missing RoleInstance
// keys are reported as an error: the Pod cannot be created or validated against
// an unassigned allocation.
func PodMissingAllocatedPorts(pod *corev1.Pod, instance *workloadsv1alpha2.RoleInstance, config *PortAllocatorConfig, componentName string) (bool, error) {
	if config == nil || pod == nil || instance == nil {
		return false, nil
	}
	if len(pod.Spec.Containers) == 0 {
		return true, nil
	}
	for _, alloc := range config.Allocations {
		var key string
		if alloc.Scope == PodScoped {
			key = FormatPodScopedPortKey(pod.Name, alloc.Name)
		} else {
			key = FormatRoleScopedPortKey(componentName, alloc.Name)
		}
		portValue, exists := instance.Annotations[key]
		if !exists {
			return false, fmt.Errorf("port not found for allocation %s (key: %s)", alloc.Name, key)
		}
		port, err := strconv.ParseUint(portValue, 10, 16)
		if err != nil || port == 0 {
			return false, fmt.Errorf("invalid port value for allocation %s (key: %s): %q", alloc.Name, key, portValue)
		}
		if !podDeclaresContainerPort(pod, int32(port), alloc.Protocol) {
			return true, nil
		}
		if alloc.Env != "" && !allContainersHaveEnv(pod, alloc.Env, portValue) {
			return true, nil
		}
		if alloc.AnnotationKey != "" && pod.Annotations[alloc.AnnotationKey] != portValue {
			return true, nil
		}
	}
	for _, ref := range config.References {
		_, refComponentName, portName, err := ParseReference(ref.From)
		if err != nil {
			return false, fmt.Errorf("invalid reference %s: %w", ref.From, err)
		}
		refPodName := GetReferencePodName(instance, refComponentName)
		if refPodName == "" {
			return false, fmt.Errorf("cannot determine pod name for reference %s", ref.From)
		}
		key := FormatPodScopedPortKey(refPodName, portName)
		portValue, exists := instance.Annotations[key]
		if !exists {
			return false, fmt.Errorf("referenced port not found: %s (key: %s)", ref.From, key)
		}
		if ref.Env != "" && !allContainersHaveEnv(pod, ref.Env, portValue) {
			return true, nil
		}
	}
	return false, nil
}

// RemovedPortInjections reports whether any allocation or reference that
// oldConfig would inject is absent from newConfig. A Pod created under
// oldConfig carries its env, containerPort, and annotation, and a member-Pod
// in-place update can only patch container images and pod metadata, so such
// stale injections can only converge by recreating the Pod.
func RemovedPortInjections(oldConfig, newConfig *PortAllocatorConfig) bool {
	if oldConfig == nil {
		return false
	}
	current := injectionDescriptors(newConfig)
	for _, alloc := range oldConfig.Allocations {
		if !current.Has(allocationDescriptor(alloc)) {
			return true
		}
	}
	for _, ref := range oldConfig.References {
		if !current.Has(referenceDescriptor(ref)) {
			return true
		}
	}
	return false
}

// ValidateReferencesResolvable reports whether every reference declared by
// any component config still targets an allocation declared by the referenced
// component in the same RoleInstance spec, in the pod-scoped or role-scoped
// scope InjectPortsIntoPod resolves, and whether the instance already carries
// a present, valid value for that key. Instance port annotations are never
// pruned when an allocation is removed, so a surviving reference to a removed
// allocation would keep resolving against the stale annotation key and
// silently inject an obsolete port value into new Pods. Callers should run
// this before deleting Pods so the invalid configuration fails closed while
// the old Pods survive.
func ValidateReferencesResolvable(instance *workloadsv1alpha2.RoleInstance) error {
	if instance == nil {
		return nil
	}
	configs := map[string]*PortAllocatorConfig{}
	components := map[string]*workloadsv1alpha2.RoleInstanceComponent{}
	for i := range instance.Spec.Components {
		component := &instance.Spec.Components[i]
		components[component.Name] = component
		if !HasPortAllocatorConfig(&component.Template) {
			continue
		}
		config, err := ParsePortAllocatorConfigFromTemplate(&component.Template)
		if err != nil {
			return fmt.Errorf("component %s has an invalid port-allocator config: %w", component.Name, err)
		}
		configs[component.Name] = config
	}
	for i := range instance.Spec.Components {
		component := &instance.Spec.Components[i]
		config := configs[component.Name]
		if config == nil {
			continue
		}
		for _, ref := range config.References {
			_, refComponentName, portName, err := ParseReference(ref.From)
			if err != nil {
				return fmt.Errorf("component %s has an invalid reference %s: %w", component.Name, ref.From, err)
			}
			// An annotation key with an empty value makes
			// HasPortAllocatorConfig true but parses to a nil config; treat
			// that like a missing config rather than dereferencing nil.
			refConfig, exists := configs[refComponentName]
			if !exists || refConfig == nil {
				return fmt.Errorf("reference %s targets component %s, which declares no port-allocator config",
					ref.From, refComponentName)
			}
			// The injector resolves a reference through the pod-scoped key of
			// the target's first member and falls back to the target's
			// role-scoped key, so an allocation in either scope satisfies the
			// reference. Validation must accept exactly the same set.
			podScopedTarget, roleScopedTarget := false, false
			for _, alloc := range refConfig.Allocations {
				if alloc.Name != portName {
					continue
				}
				switch alloc.Scope {
				case PodScoped:
					podScopedTarget = true
				case RoleScoped:
					roleScopedTarget = true
				}
			}
			if !podScopedTarget && !roleScopedTarget {
				return fmt.Errorf("reference %s targets an allocation %s that component %s no longer declares",
					ref.From, portName, refComponentName)
			}
			// The target must also be able to provide the port. A purely
			// pod-scoped target needs a member Pod to carry the allocation: a
			// size-0 component never receives the pod-scoped annotation, and a
			// missing or invalid value would otherwise surface only when
			// createPods fails, after a deletion path has already removed
			// healthy member Pods. A role-scoped target needs no Pod.
			if podScopedTarget && !roleScopedTarget {
				if refComponent, exists := components[refComponentName]; !exists || instanceutil.GetComponentSize(refComponent) == 0 {
					return fmt.Errorf("reference %s targets component %s with size 0, which cannot provide pod-scoped allocation %s",
						ref.From, refComponentName, portName)
				}
			}
			// Resolve the value exactly as InjectPortsIntoPod does: the
			// pod-scoped key first, then the role-scoped fallback.
			refPodName := GetReferencePodName(instance, refComponentName)
			key := FormatPodScopedPortKey(refPodName, portName)
			portValue, exists := instance.Annotations[key]
			if !exists {
				roleKey := FormatRoleScopedPortKey(refComponentName, portName)
				if portValue, exists = instance.Annotations[roleKey]; !exists {
					return fmt.Errorf("reference %s has no allocated port on the instance (key: %s)",
						ref.From, key)
				}
			}
			if _, err := parsePortValue(portValue); err != nil {
				return fmt.Errorf("reference %s has an invalid port value (key: %s): %w", ref.From, key, err)
			}
		}
	}
	return nil
}

// allocationDescriptor identifies everything that determines where an
// allocation's port value is injected: the assignment key (scope and name),
// the env name, and the annotation key. A change to any of them leaves an
// injection on the old Pod that the new configuration no longer owns.
func allocationDescriptor(alloc PortAllocation) string {
	return "alloc/" + string(alloc.Scope) + "/" + alloc.Name + "/" + alloc.Env + "/" + alloc.AnnotationKey
}

func referenceDescriptor(ref PortReference) string {
	return "ref/" + ref.From + "/" + ref.Env
}

func injectionDescriptors(config *PortAllocatorConfig) sets.Set[string] {
	descriptors := sets.New[string]()
	if config == nil {
		return descriptors
	}
	for _, alloc := range config.Allocations {
		descriptors.Insert(allocationDescriptor(alloc))
	}
	for _, ref := range config.References {
		descriptors.Insert(referenceDescriptor(ref))
	}
	return descriptors
}

// podDeclaresContainerPort mirrors injectContainerPort's reuse rule: the port
// may be declared by any regular container.
func podDeclaresContainerPort(pod *corev1.Pod, port int32, protocol corev1.Protocol) bool {
	for ci := range pod.Spec.Containers {
		for pi := range pod.Spec.Containers[ci].Ports {
			existing := &pod.Spec.Containers[ci].Ports[pi]
			if normalizeProtocol(existing.Protocol) != normalizeProtocol(protocol) || existing.ContainerPort != port {
				continue
			}
			// Host-network Pods reserve the allocated port through HostPort;
			// a matching declaration without it has not converged.
			if pod.Spec.HostNetwork && existing.HostPort != port {
				continue
			}
			return true
		}
	}
	return false
}

// allContainersHaveEnv mirrors injectEnvVar's injection rule: the variable is
// present with the assigned value in every regular and init container.
func allContainersHaveEnv(pod *corev1.Pod, envName, value string) bool {
	hasEnv := func(envs []corev1.EnvVar) bool {
		for i := range envs {
			if envs[i].Name == envName {
				return envs[i].Value == value
			}
		}
		return false
	}
	for ci := range pod.Spec.Containers {
		if !hasEnv(pod.Spec.Containers[ci].Env) {
			return false
		}
	}
	for ci := range pod.Spec.InitContainers {
		if !hasEnv(pod.Spec.InitContainers[ci].Env) {
			return false
		}
	}
	return len(pod.Spec.Containers) > 0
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

// AllocateMissingRoleScopedPorts returns the role-scoped ports for a component:
// keys already present in existing keep their value so existing assignments
// stay stable, while keys requested by the config but not yet allocated are
// newly allocated. A set update uses it to converge when a revision requests
// new role-scoped allocations instead of leaving the keys unallocated.
func AllocateMissingRoleScopedPorts(existing map[string]string, config *PortAllocatorConfig, componentName string) (map[string]string, error) {
	result := make(map[string]string)
	missing := make([]PortAllocation, 0, len(config.GetRoleScopedAllocations()))
	for _, alloc := range config.GetRoleScopedAllocations() {
		key := FormatRoleScopedPortKey(componentName, alloc.Name)
		if port, exists := existing[key]; exists {
			result[key] = port
			continue
		}
		missing = append(missing, alloc)
	}
	if len(missing) > 0 {
		ports, err := AllocateBatch(int32(len(missing)))
		if err != nil {
			return nil, fmt.Errorf("failed to allocate role-scoped ports: %w", err)
		}
		for i, alloc := range missing {
			key := FormatRoleScopedPortKey(componentName, alloc.Name)
			result[key] = strconv.Itoa(int(ports[i]))
		}
	}
	return result, nil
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

// AllocatePortsForInstance derives RoleScoped ports and allocates PodScoped ports for an instance
func AllocatePortsForInstance(instance *workloadsv1alpha2.RoleInstance, instanceSet *workloadsv1alpha2.RoleInstanceSet) {
	if instance.Annotations == nil {
		instance.Annotations = make(map[string]string)
	}

	for _, component := range instance.Spec.Components {
		if !HasPortAllocatorConfig(&component.Template) {
			continue
		}
		config, err := ParsePortAllocatorConfigFromTemplate(&component.Template)
		if err != nil {
			continue
		}

		// Copy RoleScoped ports from InstanceSet annotation to Instance annotation
		for _, alloc := range config.GetRoleScopedAllocations() {
			key := FormatRoleScopedPortKey(component.Name, alloc.Name)
			if port, exists := instanceSet.Annotations[key]; exists {
				instance.Annotations[key] = port
			}
		}

		// Allocate PodScoped ports for each pod that will be created
		size := instanceutil.GetComponentSize(&component)
		for id := int32(0); id < size; id++ {
			roleTemplateType := instance.GetRoleTemplateType()
			podName := roleinstanceutil.FormatComponentPodName(instance.Name, component.Name, id, roleTemplateType)
			podAnnotations, err := AllocatePodScopedPorts(config, podName)
			if err != nil {
				continue
			}
			for k, v := range podAnnotations {
				instance.Annotations[k] = v
			}
		}
	}
}

// EnsurePortsForInstance fills in missing port annotations for an existing
// RoleInstance. Pod-scoped keys are never overwritten: they are stable per
// pod name, and re-allocating them would change the environment of running
// Pods. Requested role-scoped keys instead always copy the RoleInstanceSet
// value, which is the role-wide allocation authority. It runs after every
// propagated spec move — for example when a same-shape revision changed the
// port-allocator configuration or an earlier assignment is missing — never
// when a topology revision replaces the object. Convergence therefore happens
// on the next propagated spec move: a remove/re-add cycle that returns to an
// identical template can reuse the existing content-based ControllerRevision,
// so surviving instances keep their previous values until the set controller
// propagates a spec move again (or the revision changes).
//
// Retry semantics: callers run this inside the conflict-retry closure of a
// RoleInstance in-place update, so a retried attempt re-fetches a clone whose
// annotations still lack the keys and allocates again. The shipped random
// allocator is stateless (Release is a no-op and no registry tracks previous
// batches), so a failed attempt leaks nothing, and only the values of the
// attempt whose update persists ever reach a Pod. A future stateful allocator
// implementation must tolerate this re-allocation or callers must hoist the
// assignments out of the retry loop.
func EnsurePortsForInstance(instance *workloadsv1alpha2.RoleInstance, instanceSet *workloadsv1alpha2.RoleInstanceSet) error {
	if instance.Annotations == nil {
		instance.Annotations = make(map[string]string)
	}

	for _, component := range instance.Spec.Components {
		if !HasPortAllocatorConfig(&component.Template) {
			continue
		}
		config, err := ParsePortAllocatorConfigFromTemplate(&component.Template)
		if err != nil {
			return fmt.Errorf("component %s has an invalid port-allocator config: %w", component.Name, err)
		}

		// RoleScoped ports are shared across the whole role, so the
		// InstanceSet annotation is the allocation authority: copy the set
		// value for every requested key, including when the instance already
		// carries one. A remove/re-add cycle can re-allocate a different value
		// at the set level; keeping the stale instance value would split the
		// role-wide port between old and newly created instances. A changed
		// value converges through the member-Pod recreation path.
		for _, alloc := range config.GetRoleScopedAllocations() {
			key := FormatRoleScopedPortKey(component.Name, alloc.Name)
			port, exists := instanceSet.Annotations[key]
			if !exists {
				return fmt.Errorf("role-scoped port %s for component %s is not allocated on the RoleInstanceSet", alloc.Name, component.Name)
			}
			// Validate the set value before copying it into the instance: a
			// malformed or zero value must abort the spec move before
			// persistence, because a later fix on the set annotation does not
			// re-trigger a spec move for an instance already at the target
			// revision.
			if portValue, err := strconv.ParseUint(port, 10, 16); err != nil || portValue == 0 {
				return fmt.Errorf("role-scoped port %s for component %s has an invalid value on the RoleInstanceSet (key: %s): %q",
					alloc.Name, component.Name, key, port)
			}
			instance.Annotations[key] = port
		}

		// PodScoped ports are stable per pod name; allocate only keys that are
		// still missing so existing Pods keep their assigned ports.
		size := instanceutil.GetComponentSize(&component)
		for id := int32(0); id < size; id++ {
			roleTemplateType := instance.GetRoleTemplateType()
			podName := roleinstanceutil.FormatComponentPodName(instance.Name, component.Name, id, roleTemplateType)
			podScopedAllocs := config.GetPodScopedAllocations()
			if len(podScopedAllocs) == 0 {
				continue
			}
			missing := make([]PortAllocation, 0, len(podScopedAllocs))
			for _, alloc := range podScopedAllocs {
				if _, exists := instance.Annotations[FormatPodScopedPortKey(podName, alloc.Name)]; !exists {
					missing = append(missing, alloc)
				}
			}
			if len(missing) == 0 {
				continue
			}
			ports, err := AllocateBatch(int32(len(missing)))
			if err != nil {
				return fmt.Errorf("failed to allocate pod-scoped ports for %s: %w", podName, err)
			}
			for i, alloc := range missing {
				instance.Annotations[FormatPodScopedPortKey(podName, alloc.Name)] = strconv.Itoa(int(ports[i]))
			}
		}
	}
	return nil
}
