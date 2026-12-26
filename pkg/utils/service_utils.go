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

package utils

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// SharedServiceMetadataEqual compares only the set metadata used by the Service.
// A missing key and an explicit empty value have different meanings.
func SharedServiceMetadataEqual(a, b *workloadsv1alpha2.RoleInstanceSet) bool {
	equal := func(left, right map[string]string, key string) bool {
		v, present := left[key]
		other, ok := right[key]
		return present == ok && v == other
	}
	if !equal(a.Labels, b.Labels, constants.GroupNameLabelKey) || !equal(a.Labels, b.Labels, constants.RoleNameLabelKey) {
		return false
	}
	if service := a.Spec.SharedHeadlessService; service != nil {
		for _, key := range service.AnnotationKeys {
			if !equal(a.Annotations, b.Annotations, key) {
				return false
			}
		}
	}
	return true
}

// GetCompatibleHeadlessServiceName uses the same saved name for cross-role discovery
// as for the role's components, even while the Service is missing.
func GetCompatibleHeadlessServiceName(
	ctx context.Context, c client.Client, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
) (string, error) {
	set, err := DiscoveryRoleInstanceSet(ctx, c, rbg, role)
	if err != nil {
		return "", err
	}
	return ResolveHeadlessServiceName(ctx, c, c, rbg, role, set)
}

// DiscoveryRoleInstanceSet returns the read-only set used for DNS and membership.
// Callers must not mutate it or retain references into the cache.
func DiscoveryRoleInstanceSet(
	ctx context.Context, sets client.Reader, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
) (*workloadsv1alpha2.RoleInstanceSet, error) {
	set := &workloadsv1alpha2.RoleInstanceSet{}
	key := client.ObjectKey{Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(role)}
	if err := sets.Get(ctx, key, set, client.UnsafeDisableDeepCopy); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return set, nil
}

// ResolveHeadlessServiceName keeps the role's DNS name stable across Service deletion.
func ResolveHeadlessServiceName(
	ctx context.Context, cache, reader client.Reader, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	set *workloadsv1alpha2.RoleInstanceSet,
) (string, error) {
	if reader == nil {
		reader = cache
	}
	legacy, current := rbg.GetWorkloadName(role), rbg.GetServiceName(role)
	if set == nil || set.Name != legacy {
		return current, nil
	}
	// A recreated group may reclaim the same labeled, orphaned set and its DNS name.
	owner := metav1.GetControllerOfNoCopy(set)
	if (owner == nil && set.Labels[constants.GroupNameLabelKey] != rbg.Name) || (owner != nil && owner.UID != rbg.UID) {
		return current, nil
	}
	saved := set.Spec.SharedHeadlessService
	if saved != nil && saved.Name != legacy && saved.Name != current {
		return "", fmt.Errorf("unexpected Service name %q for role %q", saved.Name, role.Name)
	}
	if legacy == current {
		return current, nil
	}
	if saved == nil {
		return inferHeadlessServiceName(ctx, reader, role, set, current)
	}

	// A historical Service under the other name can outlive the binding.
	// Discovery must keep using the delegated name even during recreation.
	return saved.Name, nil
}

func inferHeadlessServiceName(
	ctx context.Context, reader client.Reader, role *workloadsv1alpha2.RoleSpec,
	set *workloadsv1alpha2.RoleInstanceSet, current string,
) (string, error) {
	legacy := set.Name
	custom := role.GetCustomComponentsPattern() != nil || set.Labels[constants.RoleTypeLabelKey] == string(constants.ComponentsTemplateType)
	// A custom component's previous override can look like either shared name.
	// Exclude foreign Services before interpreting the stored template.
	var owned []string
	var foreign string
	if custom {
		for _, name := range []string{legacy, current} {
			svc, err := lookupService(ctx, reader, set.Namespace, name)
			if err != nil {
				return "", err
			}
			if svc == nil {
				continue
			}
			if ServiceOwnedBySet(svc, set) {
				owned = append(owned, name)
			} else if foreign != "" {
				return "", fmt.Errorf("both Service names for RoleInstanceSet %s are in use", set.Name)
			} else {
				foreign = name
			}
		}
	}
	// Preserve the Pod subdomain even if only the other Service survived.
	var binding string
	for _, component := range set.Spec.RoleInstanceTemplate.Components {
		name := component.ServiceName
		if name == foreign || (name != legacy && name != current) || !usesSharedService(role, component.Name) {
			continue
		}
		if binding != "" && binding != name {
			if len(owned) == 1 {
				return owned[0], nil
			}
			return "", fmt.Errorf("ambiguous component serviceName on RoleInstanceSet %s", set.Name)
		}
		binding = name
	}
	if binding != "" {
		return binding, nil
	}
	if len(owned) == 1 {
		return owned[0], nil
	}
	if foreign == current {
		return "", fmt.Errorf("cannot infer shared serviceName for RoleInstanceSet %s: Service %s is in use", set.Name, current)
	}
	if !custom {
		svc, err := lookupService(ctx, reader, set.Namespace, legacy)
		if err != nil {
			return "", err
		}
		if svc != nil && ServiceOwnedBySet(svc, set) {
			return legacy, nil
		}
	}
	return current, nil
}

func lookupService(ctx context.Context, reader client.Reader, namespace, name string) (*corev1.Service, error) {
	svc := &corev1.Service{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, svc); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return svc, nil
}

func usesSharedService(role *workloadsv1alpha2.RoleSpec, name string) bool {
	if custom := role.GetCustomComponentsPattern(); custom != nil {
		for _, component := range custom.Components {
			if component.Name == name {
				return component.ServiceName == ""
			}
		}
		return false
	}
	if role.GetLeaderWorkerPattern() != nil {
		return name == string(constants.LeaderComponentType) ||
			(name == string(constants.WorkerComponentType) && role.GetSharedServiceSelection() == workloadsv1alpha2.SharedServiceSelectionAll)
	}
	return name == role.Name
}

// ServiceOwnedBySet also accepts the non-controller reference written by older RBGs.
func ServiceOwnedBySet(svc metav1.Object, set *workloadsv1alpha2.RoleInstanceSet) bool {
	if set.UID == "" {
		return false
	}
	if controller := metav1.GetControllerOfNoCopy(svc); controller != nil && controller.UID != set.UID {
		return false
	}
	for _, ref := range svc.GetOwnerReferences() {
		if ref.UID == set.UID && ref.Name == set.Name && ref.Kind == "RoleInstanceSet" && ref.APIVersion == workloadsv1alpha2.GroupVersion.String() {
			return true
		}
	}
	return false
}
