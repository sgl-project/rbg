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
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// RolePortRequests groups annotation keys by component, the scope in which
// incrementally allocated ports must avoid earlier assignments.
type RolePortRequests map[string][]string

func ValidateRolePortKey(key string) error {
	if strings.Contains(key, "/") || len(validation.IsQualifiedName(key)) != 0 {
		return fmt.Errorf("invalid RoleScoped port annotation key %q", key)
	}
	return nil
}

func RequestedRolePorts(components []v1alpha2.RoleInstanceComponent) (RolePortRequests, error) {
	return collectRolePorts(components, map[string]string{})
}

// IncludeRevision adds a revision still used to create instances. Only ports
// declared in that revision can be recovered from its annotations.
func (requests RolePortRequests) IncludeRevision(components []v1alpha2.RoleInstanceComponent, annotations map[string]string) (map[string]string, error) {
	additional := map[string]string{}
	previous, err := collectRolePorts(components, additional)
	if err != nil {
		return nil, err
	}
	for component, keys := range requests {
		for _, key := range keys {
			if owner, found := additional[key]; found && owner != component {
				return nil, fmt.Errorf("ambiguous RoleScoped port %s", key)
			}
			delete(additional, key)
		}
	}
	fallback := map[string]string{}
	for component, keys := range previous {
		for _, key := range keys {
			if _, found := additional[key]; found {
				requests[component] = append(requests[component], key)
			}
			if value := annotations[key]; value != "" {
				if _, err := parsePortValue(value); err == nil {
					fallback[key] = value
				}
			}
		}
	}
	return fallback, nil
}

func collectRolePorts(components []v1alpha2.RoleInstanceComponent, seen map[string]string) (RolePortRequests, error) {
	requests := RolePortRequests{}
	for i := range components {
		component := &components[i]
		config, err := ParseComponentPortConfig(component)
		if err != nil {
			return nil, fmt.Errorf("invalid port configuration for %s: %w", component.Name, err)
		}
		for _, alloc := range config.GetRoleScopedAllocations() {
			key := FormatRoleScopedPortKey(component.Name, alloc.Name)
			if err := ValidateRolePortKey(key); err != nil {
				return nil, err
			}
			if previous, ok := seen[key]; ok {
				if previous != component.Name {
					return nil, fmt.Errorf("ambiguous RoleScoped port %s", key)
				}
				// Multiple environment variables can reference the same assignment.
				continue
			}
			seen[key] = component.Name
			requests[component.Name] = append(requests[component.Name], key)
		}
	}
	return requests, nil
}

// MatchesInstance skips reparsing a replica only when it uses the same
// declarations. A previous revision may still need additional assignments.
func (requests RolePortRequests) MatchesInstance(set *v1alpha2.RoleInstanceSet, instance *v1alpha2.RoleInstance) bool {
	current, desired := instance.Spec.Components, set.Spec.RoleInstanceTemplate.Components
	if len(current) != len(desired) || !requests.matches(set.Annotations, instance.Annotations) {
		return false
	}
	for i := range current {
		if current[i].Name != desired[i].Name || ComponentPortAnnotation(&current[i]) != ComponentPortAnnotation(&desired[i]) {
			return false
		}
	}
	return true
}

func (requests RolePortRequests) matches(annotations, instance map[string]string) bool {
	for _, keys := range requests {
		for _, key := range keys {
			if value := annotations[key]; value == "" || value != instance[key] {
				return false
			}
		}
	}
	return true
}

// Plan returns only missing or damaged assignments. A surviving instance is
// evidence for a lost set annotation, but unrelated annotations are not.
func (requests RolePortRequests) Plan(annotations map[string]string, instances []*v1alpha2.RoleInstance) (map[string]string, error) {
	return requests.PlanWithFallback(annotations, instances, nil)
}

// PlanWithFallback consults the revision only when neither the set nor a
// surviving instance has a valid assignment.
func (requests RolePortRequests) PlanWithFallback(annotations map[string]string, instances []*v1alpha2.RoleInstance, fallback map[string]string) (map[string]string, error) {
	observed := map[string]string{}
	for _, instance := range instances {
		if requests.matches(annotations, instance.Annotations) {
			continue
		}
		if err := requests.observe(instance, observed); err != nil {
			return nil, err
		}
	}
	changes := map[string]string{}
	for _, component := range slices.Sorted(maps.Keys(requests)) {
		if err := planComponentPorts(requests[component], annotations, observed, fallback, changes); err != nil {
			return nil, err
		}
	}
	return changes, nil
}

func (requests RolePortRequests) observe(instance *v1alpha2.RoleInstance, observed map[string]string) error {
	for i := range instance.Spec.Components {
		component := &instance.Spec.Components[i]
		if len(requests[component.Name]) == 0 {
			continue
		}
		config, err := ParseComponentPortConfig(component)
		if err != nil {
			// Allow a corrected template to replace a malformed old revision.
			continue
		}
		for _, alloc := range config.GetRoleScopedAllocations() {
			key := FormatRoleScopedPortKey(component.Name, alloc.Name)
			if !slices.Contains(requests[component.Name], key) {
				continue
			}
			value := instance.Annotations[key]
			if _, err := parsePortValue(value); err != nil {
				continue
			}
			if old := observed[key]; old != "" && old != value {
				return fmt.Errorf("conflicting RoleScoped port %s on RoleInstances", key)
			}
			observed[key] = value
		}
	}
	return nil
}

func planComponentPorts(keys []string, annotations, observed, fallback, changes map[string]string) error {
	missing := make([]string, 0, len(keys))
	reserved := make(map[int32]string, len(keys))
	for _, key := range keys {
		value := annotations[key]
		n, err := parsePortValue(value)
		if err != nil {
			value = cmp.Or(observed[key], fallback[key])
			n, err = parsePortValue(value)
			if err != nil {
				missing = append(missing, key)
				continue
			}
			changes[key] = value
		} else if old := observed[key]; old != "" && old != value {
			return fmt.Errorf("conflicting RoleScoped port %s: set has %s, instances have %s", key, value, old)
		}
		if previous, ok := reserved[int32(n)]; ok && previous != key {
			return fmt.Errorf("conflicting RoleScoped ports %s and %s both use %d", previous, key, n)
		}
		reserved[int32(n)] = key
	}
	if len(missing) == 0 {
		return nil
	}
	return assignMissing(missing, reserved, changes)
}

func assignMissing(missing []string, reserved map[int32]string, changes map[string]string) error {
	if !IsEnabled() {
		return ErrPortAllocatorDisabled
	}
	// AllocateBatch only guarantees uniqueness within a single call. One
	// extra draw per in-range reservation suffices even for a nearly full pool.
	count := len(missing)
	for port := range reserved {
		if port >= portAllocator.startPort && port-portAllocator.startPort < portAllocator.portRange {
			count++
		}
	}
	ports, err := AllocateBatch(int32(count))
	if err != nil {
		return fmt.Errorf("allocate RoleScoped port %s: %w", missing[0], err)
	}
	for _, port := range ports {
		if _, used := reserved[port]; used || port < 1 || port > 65535 {
			continue
		}
		reserved[port] = missing[0]
		changes[missing[0]] = strconv.Itoa(int(port))
		missing = missing[1:]
		if len(missing) == 0 {
			return nil
		}
	}
	return fmt.Errorf("no free port for RoleScoped port %s", missing[0])
}
