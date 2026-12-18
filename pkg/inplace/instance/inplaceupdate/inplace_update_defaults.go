/*
Copyright 2025 The RBG Authors.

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

package inplaceupdate

import (
	"encoding/json"
	"fmt"
	"reflect"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	inplaceapi "sigs.k8s.io/rbgs/api/workloads/pub/inplace_update"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	inplaceutil "sigs.k8s.io/rbgs/pkg/inplace/instance"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	roleinstanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
	util "sigs.k8s.io/rbgs/pkg/utils"
)

func SetOptionsDefaults(opts *UpdateOptions) *UpdateOptions {
	if opts == nil {
		opts = &UpdateOptions{}
	}

	if opts.CalculateSpec == nil {
		opts.CalculateSpec = defaultCalculateInPlaceUpdateSpec
	}

	if opts.PatchSpecToRoleInstance == nil {
		opts.PatchSpecToRoleInstance = defaultPatchUpdateSpecToRoleInstance
	}

	if opts.CheckRoleInstanceUpdateCompleted == nil {
		opts.CheckRoleInstanceUpdateCompleted = DefaultCheckInPlaceUpdateCompleted
	}

	if opts.CheckComponentUpdateCompleted == nil {
		opts.CheckComponentUpdateCompleted = defaultCheckInPlaceUpdateCompleted
	}

	return opts
}

// defaultPatchUpdateSpecToRoleInstance returns new role instance that merges spec into old role instance
func defaultPatchUpdateSpecToRoleInstance(instance *workloadsv1alpha2.RoleInstance, spec *UpdateSpec, state *inplaceapi.InPlaceUpdateState) (*workloadsv1alpha2.RoleInstance, error) {
	klog.V(5).Infof("Begin to in-place update role instance %s/%s with update spec %v, state %v", instance.Namespace, instance.Name, util.DumpJSON(spec), util.DumpJSON(state))

	newRoleInstanceSpec := &workloadsv1alpha2.RoleInstanceSpec{}
	newBytes, _ := json.Marshal(spec.NewTemplate)
	if err := json.Unmarshal(newBytes, newRoleInstanceSpec); err != nil {
		return nil, err
	}

	instance.Spec = *newRoleInstanceSpec
	InjectVersionedRoleInstanceSpec(instance)

	klog.V(5).Infof("Decide to in-place update role instance %s/%s with state %v", instance.Namespace, instance.Name, util.DumpJSON(state))

	inPlaceUpdateStateJSON, _ := json.Marshal(state)
	instance.Annotations[constants.InPlaceUpdateStateKey] = string(inPlaceUpdateStateJSON)
	return instance, nil
}

// defaultCalculateInPlaceUpdateSpec allows a spec update only when component
// topology and port allocator configuration are unchanged.
func defaultCalculateInPlaceUpdateSpec(oldRevision, newRevision *apps.ControllerRevision, opts *UpdateOptions) *UpdateSpec {
	if oldRevision == nil || newRevision == nil {
		return nil
	}
	opts = SetOptionsDefaults(opts)

	oldTemp, err := GetTemplateFromRevision(oldRevision)
	if err != nil {
		return nil
	}
	newTemp, err := GetTemplateFromRevision(newRevision)
	if err != nil {
		return nil
	}

	// some fields cannot be in-place update, fallback to ReCreate.
	if canNotInPlaceUpdate(newTemp, oldTemp) {
		return nil
	}

	updateSpec := &UpdateSpec{
		Revision:    newRevision.Name,
		OldTemplate: oldTemp,
		NewTemplate: newTemp,
	}
	if opts.GetRevision != nil {
		updateSpec.Revision = opts.GetRevision(newRevision)
	}
	return updateSpec
}

// DefaultCheckInPlaceUpdateCompleted checks whether role instance status has been changed since in-place update.
// If all pods owned by this role instance are updated to new version, we consider this update is completed.
func DefaultCheckInPlaceUpdateCompleted(instance *workloadsv1alpha2.RoleInstance) error {
	if instance.Status.ObservedGeneration < instance.Generation {
		return fmt.Errorf("waiting for role instance %v generation consistent", klog.KObj(instance))
	}
	return defaultCheckInPlaceUpdateCompleted(instance)
}

func defaultCheckInPlaceUpdateCompleted(instance *workloadsv1alpha2.RoleInstance) error {
	if len(instance.Spec.Components) != len(instance.Status.ComponentStatuses) {
		return fmt.Errorf("waiting for role status")
	}
	componentSize := make(map[string]int32, len(instance.Spec.Components))
	for _, component := range instance.Spec.Components {
		componentSize[component.Name] = inplaceutil.GetComponentSize(&component)
	}
	for _, status := range instance.Status.ComponentStatuses {
		replicas, ok := componentSize[status.Name]
		if !ok {
			return fmt.Errorf("waiting for role status")
		}
		if status.UpdatedReplicas != replicas {
			return fmt.Errorf("waiting for role updated")
		}
	}
	return nil
}

// validateReusablePorts exercises the creation-time injector on disposable
// Pod specs. A matching allocator configuration alone does not guarantee the
// instance still has its assignments. Never allocate ports during a spec move.
func validateReusablePorts(instance *workloadsv1alpha2.RoleInstance, spec *UpdateSpec, setAnnotations map[string]string) error {
	if spec.NewTemplate == nil {
		return nil
	}
	for i := range spec.NewTemplate.Components {
		component := &spec.NewTemplate.Components[i]
		if !portallocator.HasPortAllocatorConfig(&component.Template) {
			continue
		}
		if spec.OldTemplate != nil && reflect.DeepEqual(spec.OldTemplate.Components, spec.NewTemplate.Components) {
			return nil // Controller-only changes leave every Pod running.
		}
		config, err := portallocator.ParsePortAllocatorConfigFromTemplate(&component.Template)
		if err != nil {
			return fmt.Errorf("invalid port configuration for %s: %w", component.Name, err)
		}
		if config == nil || len(config.Allocations)+len(config.References) == 0 {
			continue
		}
		for _, alloc := range config.GetRoleScopedAllocations() {
			key := portallocator.FormatRoleScopedPortKey(component.Name, alloc.Name)
			if setAnnotations[key] == "" || instance.Annotations[key] != setAnnotations[key] {
				return fmt.Errorf("role-scoped port %s does not match the RoleInstanceSet assignment", key)
			}
		}
		for id := int32(0); id < inplaceutil.GetComponentSize(component); id++ {
			pod := &v1.Pod{Spec: *component.Template.Spec.DeepCopy()}
			pod.Name = roleinstanceutil.FormatComponentPodName(instance.Name, component.Name, id, instance.GetRoleTemplateType())
			if len(instance.Annotations) == 0 {
				return fmt.Errorf("missing port assignments for %s", pod.Name)
			}
			if err := portallocator.InjectPortsIntoPod(pod, instance, config, component.Name); err != nil {
				return fmt.Errorf("cannot reuse ports for %s: %w", pod.Name, err)
			}
		}
	}
	return nil
}

func canNotInPlaceUpdate(newTemplate, oldTemplate *workloadsv1alpha2.RoleInstanceTemplate) bool {
	if componentShapeChanges(newTemplate.Components, oldTemplate.Components) {
		return true
	}
	// Only the creation path allocates ports. Reuse assignments for unchanged
	// configurations, matching components by name even when reordered.
	ports := make(map[string]string, len(oldTemplate.Components))
	for _, c := range oldTemplate.Components {
		ports[c.Name] = c.Template.Annotations[portallocator.PortAllocatorAnnotationKey]
	}
	for _, c := range newTemplate.Components {
		if ports[c.Name] != c.Template.Annotations[portallocator.PortAllocatorAnnotationKey] {
			return true
		}
	}
	return false
}

// componentShapeChanges reports whether the component topology changes between
// two component lists: the set of component names, their sizes, or the
// validity of the topology itself (a duplicated name on either side is not a
// valid topology). A zero size is a real size, so a rename between two
// zero-size components must be detected through key membership rather than
// comparing against the map's zero value.
func componentShapeChanges(newComponents, oldComponents []workloadsv1alpha2.RoleInstanceComponent) bool {
	oldSizes := componentSizeMap(oldComponents)
	newSizes := componentSizeMap(newComponents)
	if len(oldSizes) != len(oldComponents) || len(newSizes) != len(newComponents) {
		// A duplicated name on either side is not a valid topology.
		return true
	}
	if len(oldSizes) != len(newSizes) {
		// A component was added or removed.
		return true
	}
	for name, size := range oldSizes {
		newSize, ok := newSizes[name]
		if !ok || newSize != size {
			return true
		}
	}
	return false
}

func componentSizeMap(components []workloadsv1alpha2.RoleInstanceComponent) map[string]int32 {
	sizes := make(map[string]int32, len(components))
	for i := range components {
		sizes[components[i].Name] = inplaceutil.GetComponentSize(&components[i])
	}
	return sizes
}
