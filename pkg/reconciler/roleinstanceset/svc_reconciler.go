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

package roleinstanceset

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	coreapplyv1 "k8s.io/client-go/applyconfigurations/core/v1"
	metaapplyv1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
)

// ErrSharedServiceConflict may clear without an event reaching the set's controller.
var ErrSharedServiceConflict = errors.New("shared Service name in use")

// ServiceReconciler manages only the shared Service delegated to the set.
// Component serviceName overrides may point at user-managed Services.
type ServiceReconciler struct {
	client    client.Client
	apiReader client.Reader
}

func NewServiceReconciler(c client.Client, reader client.Reader) *ServiceReconciler {
	return &ServiceReconciler{client: c, apiReader: reader}
}

func (r *ServiceReconciler) Reconcile(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet) error {
	if set.Spec.SharedHeadlessService == nil || set.DeletionTimestamp != nil {
		return nil
	}
	parent := metav1.GetControllerOfNoCopy(set)
	if parent == nil {
		return nil
	}
	want, err := sharedServiceForSet(set, parent)
	if err != nil {
		return fmt.Errorf("invalid shared Service on RoleInstanceSet %s: %w", set.Name, err)
	}
	key := client.ObjectKeyFromObject(want)
	cached := &corev1.Service{}
	if err := r.client.Get(ctx, key, cached); client.IgnoreNotFound(err) != nil {
		return err
	} else if err == nil && cached.DeletionTimestamp == nil && utils.ServiceOwnedBySet(cached, set) {
		copyServiceAnnotations(want, set, cached.Annotations)
		if sharedServiceCurrent(cached, want) {
			return nil
		}
	}

	// The cache can lag a repair or hide a Service missing its group label.
	svc := &corev1.Service{}
	err = r.apiReader.Get(ctx, key, svc)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	missing := apierrors.IsNotFound(err)
	if !missing {
		if svc.DeletionTimestamp != nil {
			return fmt.Errorf("%w: shared Service %s is being deleted", ErrSharedServiceConflict, key)
		}
		if !utils.ServiceOwnedBySet(svc, set) {
			return fmt.Errorf("%w: service %s is not owned by RoleInstanceSet %s (%s)", ErrSharedServiceConflict, key, set.Name, set.UID)
		}
		copyServiceAnnotations(want, set, svc.Annotations)
		if sharedServiceCurrent(svc, want) {
			return nil
		}
	}

	// Never recreate a Service for a deleted or superseded set on a stale event.
	live := &workloadsv1alpha2.RoleInstanceSet{}
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(set), live); err != nil {
		return client.IgnoreNotFound(err)
	}
	liveParent := metav1.GetControllerOfNoCopy(live)
	if live.UID == set.UID && (live.DeletionTimestamp != nil || liveParent == nil || live.Spec.SharedHeadlessService == nil) {
		return nil
	}
	if live.UID != set.UID || live.Generation != set.Generation || !reflect.DeepEqual(liveParent, parent) ||
		!utils.SharedServiceMetadataEqual(set, live) {
		return apierrors.NewConflict(workloadsv1alpha2.GroupVersion.WithResource("roleinstancesets").GroupResource(),
			set.Name, fmt.Errorf("RoleInstanceSet changed before shared Service write"))
	}
	if missing {
		copyServiceAnnotations(want, set, nil)
		// Create-only protects a concurrent same-name Service from forced apply.
		if err := r.client.Create(ctx, want, client.FieldOwner(utils.FieldManager)); err != nil {
			return err
		}
		return utils.UpgradeApplyOwnership(ctx, r.client, want)
	}

	version := svc.ResourceVersion
	if err := utils.UpgradeApplyOwnership(ctx, r.client, svc); err != nil {
		return err
	}
	if version != svc.ResourceVersion && sharedServiceCurrent(svc, want) {
		return nil
	}
	owner := want.OwnerReferences[0]
	config := coreapplyv1.Service(want.Name, want.Namespace).
		WithUID(svc.UID).WithResourceVersion(svc.ResourceVersion).
		WithLabels(want.Labels).WithAnnotations(want.Annotations).
		WithOwnerReferences(metaapplyv1.OwnerReference().
			WithAPIVersion(owner.APIVersion).WithKind(owner.Kind).
			WithName(owner.Name).WithUID(owner.UID).WithController(true).WithBlockOwnerDeletion(true)).
		WithSpec(coreapplyv1.ServiceSpec().
			WithType(want.Spec.Type).WithClusterIP(want.Spec.ClusterIP).
			WithSelector(want.Spec.Selector).WithPublishNotReadyAddresses(true))
	_, err = utils.ApplyObjectConfiguration(ctx, r.client, config, utils.ApplySpec)
	return err
}

// Keep the last Service value while a referenced annotation is unavailable.
// Rebuild on every read so a stale cache value never reaches a live write.
func copyServiceAnnotations(want *corev1.Service, set *workloadsv1alpha2.RoleInstanceSet, existing map[string]string) {
	service := set.Spec.SharedHeadlessService
	for _, key := range service.AnnotationKeys {
		if _, overridden := service.Annotations[key]; overridden || key == constants.RoleSizeAnnotationKey {
			continue
		}
		if value, ok := set.Annotations[key]; ok {
			want.Annotations[key] = value
		} else if value, ok := existing[key]; ok {
			want.Annotations[key] = value
		} else {
			delete(want.Annotations, key)
		}
	}
}

func sharedServiceForSet(set *workloadsv1alpha2.RoleInstanceSet, parent *metav1.OwnerReference) (*corev1.Service, error) {
	service := set.Spec.SharedHeadlessService
	if set.Spec.Selector == nil {
		return nil, fmt.Errorf("missing set selector")
	}
	identity := set.Spec.Selector.MatchLabels
	group := identity[constants.GroupNameLabelKey]
	role := identity[constants.RoleNameLabelKey]
	groupKey := identity[constants.GroupUIDLabelKey]
	if group == "" || role == "" || groupKey == "" || set.UID == "" {
		return nil, fmt.Errorf("incomplete set identity: uid=%q group=%q role=%q groupUID=%q", set.UID, group, role, groupKey)
	}
	if parent.UID == "" || parent.Name == "" || parent.Kind == "" || parent.APIVersion == "" {
		return nil, fmt.Errorf("incomplete controller reference")
	}
	// During a dependency wait, only a matching RBG owner can stand in for a missing group label.
	if _, present := set.Labels[constants.GroupNameLabelKey]; !present {
		gvk := utils.GetRbgGVK()
		if parent.Name != group || parent.Kind != gvk.Kind || parent.APIVersion != gvk.GroupVersion().String() {
			return nil, fmt.Errorf("missing group label without a matching RoleBasedGroup controller")
		}
	}
	for _, key := range []string{constants.GroupNameLabelKey, constants.RoleNameLabelKey} {
		if value, present := set.Labels[key]; present && value != identity[key] {
			return nil, fmt.Errorf("set label %q must match selector value %q", key, identity[key])
		}
		if service.Selector[key] != identity[key] {
			return nil, fmt.Errorf("shared Service selector %q must match set selector value %q", key, identity[key])
		}
	}
	if problems := validation.IsDNS1123Label(service.Name); len(problems) != 0 {
		return nil, fmt.Errorf("invalid Service name %q: %s", service.Name, problems[0])
	}
	annotations := make(map[string]string, len(service.AnnotationKeys)+len(service.Annotations)+1)
	maps.Copy(annotations, service.Annotations)
	annotations[constants.RoleSizeAnnotationKey] = strconv.Itoa(int(ptr.Deref(set.Spec.Replicas, 1)))
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: service.Name, Namespace: set.Namespace,
			Labels: map[string]string{
				constants.GroupNameLabelKey: group,
				constants.RoleNameLabelKey:  role,
				constants.GroupUIDLabelKey:  groupKey,
			},
			Annotations:     annotations,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, utils.GetRoleInstanceSetGVK())},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP, ClusterIP: corev1.ClusterIPNone,
			PublishNotReadyAddresses: true, Selector: maps.Clone(service.Selector),
		},
	}, nil
}

func sharedServiceCurrent(svc, want *corev1.Service) bool {
	if svc.Spec.Type != want.Spec.Type || svc.Spec.ClusterIP != want.Spec.ClusterIP ||
		!svc.Spec.PublishNotReadyAddresses || !maps.Equal(svc.Spec.Selector, want.Spec.Selector) {
		return false
	}
	for _, ref := range svc.OwnerReferences {
		if ref.UID == want.OwnerReferences[0].UID && !ptr.Deref(ref.BlockOwnerDeletion, false) {
			return false
		}
	}
	for _, field := range svc.ManagedFields {
		if field.Manager == utils.FieldManager && field.Subresource == "" && field.Operation == metav1.ManagedFieldsOperationUpdate {
			return false
		}
	}
	if maps.Equal(svc.Labels, want.Labels) && maps.Equal(svc.Annotations, want.Annotations) {
		return true
	}
	// Additional metadata from other writers is fine. An omitted key still
	// owned by rbg requires an apply so that the API server can prune it.
	owned, err := coreapplyv1.ExtractService(svc, utils.FieldManager)
	return err == nil && maps.Equal(owned.Labels, want.Labels) && maps.Equal(owned.Annotations, want.Annotations)
}
