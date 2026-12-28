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

// SharedServiceName refuses to publish a new DNS suffix for an immutable binding.
func SharedServiceName(
	rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec, set *workloadsv1alpha2.RoleInstanceSet,
) (string, error) {
	name := rbg.GetServiceName(role)
	if set != nil && set.Spec.SharedHeadlessService != nil && set.Spec.SharedHeadlessService.Name != name {
		return "", fmt.Errorf("RoleInstanceSet %s has immutable shared Service name %q, expected %q", set.Name, set.Spec.SharedHeadlessService.Name, name)
	}
	return name, nil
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
