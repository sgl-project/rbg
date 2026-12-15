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

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	coreapplyv1 "k8s.io/client-go/applyconfigurations/core/v1"
	metaapplyv1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
)

// ErrHeadlessServiceConflict reports that a Service with the name a
// RoleInstanceSet wants for its headless Service exists but belongs to
// something else. The RoleInstanceSet controller leaves such a Service alone.
var ErrHeadlessServiceConflict = errors.New("headless service is not owned by this RoleInstanceSet")

// headlessServiceTemplate renders the headless Service of a RoleBasedGroup role.
// The RBG controller stores it on the role's RoleInstanceSet, and the
// RoleInstanceSet controller creates the Service from it.
func headlessServiceTemplate(
	rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec, name string,
) utils.HeadlessServiceTemplate {
	selector := map[string]string{
		constants.GroupNameLabelKey: rbg.Name,
		constants.RoleNameLabelKey:  role.Name,
	}
	if role.GetSharedServiceSelection() == workloadsv1alpha2.SharedServiceSelectionLeaderOnly {
		selector[constants.ComponentNameLabelKey] = string(constants.LeaderComponentType)
	}
	return utils.HeadlessServiceTemplate{
		Name:        name,
		Selector:    selector,
		Labels:      rbg.GetCommonLabelsFromRole(role),
		Annotations: rbg.GetCommonAnnotationsFromRole(role),
	}
}

// ReconcileRoleInstanceSetHeadlessService creates or updates the headless Service
// described by the set's constants.HeadlessServiceAnnotationKey, with the set as
// its controller owner. A set without the annotation manages no Service.
//
// A Service with that name that the set does not control is a conflict, and the
// Service is left untouched. The one exception is a Service that lists the set
// as a non-controller owner, which is how the RBG controller wrote it before the
// RoleInstanceSet controller took the Service over: the set becomes its
// controller so existing roles keep working after an upgrade.
//
// The manager caches only Services labeled with the group name, so a foreign
// same-name Service without that label is invisible to c. A cache miss is
// therefore confirmed through apiReader, which reads the apiserver directly,
// before anything is applied; writes always go through c. A nil apiReader falls
// back to c.
func ReconcileRoleInstanceSetHeadlessService(
	ctx context.Context, c client.Client, apiReader client.Reader, set *workloadsv1alpha2.RoleInstanceSet,
) error {
	logger := log.FromContext(ctx)
	tpl, ok, err := utils.HeadlessServiceTemplateOf(set)
	if err != nil || !ok {
		return err
	}

	applyConfig := headlessServiceApplyConfiguration(set, tpl)
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(applyConfig)
	if err != nil {
		return err
	}
	desired := &corev1.Service{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(content, desired); err != nil {
		return fmt.Errorf("convert headless service apply configuration: %w", err)
	}

	live, err := getLiveHeadlessService(ctx, c, apiReader, types.NamespacedName{Name: tpl.Name, Namespace: set.Namespace})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	default:
		if live.DeletionTimestamp != nil && headlessServiceClaimedBy(live, set) {
			// The set's own Service is going away. Its delete event re-enqueues
			// the set, and the next reconcile recreates it.
			logger.V(1).Info("headless service is terminating, wait for it to be recreated", "service", tpl.Name)
			return nil
		}
		if err := checkHeadlessServiceClaimable(live, set); err != nil {
			return err
		}
		if metav1.IsControlledBy(live, set) {
			equal, diff := semanticallyEqualService(live, desired)
			if equal {
				logger.V(1).Info("headless service up to date, skip apply", "service", tpl.Name)
				return nil
			}
			logger.V(1).Info("headless service out of date", "service", tpl.Name, "diff", diff.Error())
		}
	}

	if _, err := utils.ApplyObjectConfiguration(ctx, c, applyConfig, utils.ApplySpec); err != nil {
		logger.Error(err, "Failed to apply headless service", "service", tpl.Name)
		return err
	}
	return nil
}

// getLiveHeadlessService reads the Service through the cache and confirms a
// cache miss through apiReader: an unlabeled Service never reaches the cache.
func getLiveHeadlessService(
	ctx context.Context, c client.Client, apiReader client.Reader, key types.NamespacedName,
) (*corev1.Service, error) {
	live := &corev1.Service{}
	err := c.Get(ctx, key, live)
	if !apierrors.IsNotFound(err) || apiReader == nil {
		return live, err
	}
	live = &corev1.Service{}
	return live, apiReader.Get(ctx, key, live)
}

// headlessServiceClaimedBy reports whether svc is the set's own Service: the set
// controls it, or it lists the set's uid as a non-controller owner while no one
// else controls it, which is how a Service written before the upgrade looks.
func headlessServiceClaimedBy(svc *corev1.Service, set *workloadsv1alpha2.RoleInstanceSet) bool {
	if ref := metav1.GetControllerOfNoCopy(svc); ref != nil {
		return ref.UID == set.UID
	}
	for _, ref := range svc.OwnerReferences {
		if ref.UID == set.UID {
			return true
		}
	}
	return false
}

// checkHeadlessServiceClaimable accepts a Service the set controls, or one that
// lists the set's uid as a non-controller owner while no one else controls it.
func checkHeadlessServiceClaimable(svc *corev1.Service, set *workloadsv1alpha2.RoleInstanceSet) error {
	if svc.DeletionTimestamp != nil {
		return fmt.Errorf("%w: service %s is being deleted", ErrHeadlessServiceConflict, svc.Name)
	}
	if ref := metav1.GetControllerOfNoCopy(svc); ref != nil {
		if ref.UID == set.UID {
			return nil
		}
		return fmt.Errorf("%w: service %s is controlled by %s %s (uid %s)",
			ErrHeadlessServiceConflict, svc.Name, ref.Kind, ref.Name, ref.UID)
	}
	for _, ref := range svc.OwnerReferences {
		if ref.UID == set.UID {
			return nil
		}
	}
	return fmt.Errorf("%w: service %s exists and does not list RoleInstanceSet %s (uid %s) as owner",
		ErrHeadlessServiceConflict, svc.Name, set.Name, set.UID)
}

func headlessServiceApplyConfiguration(
	set *workloadsv1alpha2.RoleInstanceSet, tpl utils.HeadlessServiceTemplate,
) *coreapplyv1.ServiceApplyConfiguration {
	return coreapplyv1.Service(tpl.Name, set.Namespace).
		WithSpec(
			coreapplyv1.ServiceSpec().
				WithType(corev1.ServiceTypeClusterIP).
				WithClusterIP(corev1.ClusterIPNone).
				WithSelector(maps.Clone(tpl.Selector)).
				WithPublishNotReadyAddresses(true),
		).
		WithLabels(maps.Clone(tpl.Labels)).
		WithAnnotations(maps.Clone(tpl.Annotations)).
		WithOwnerReferences(
			metaapplyv1.OwnerReference().
				WithAPIVersion(workloadsv1alpha2.GroupVersion.String()).
				WithKind("RoleInstanceSet").
				WithName(set.Name).
				WithUID(set.UID).
				WithController(true).
				WithBlockOwnerDeletion(true),
		)
}

func semanticallyEqualService(svc1, svc2 *corev1.Service) (bool, error) {
	if svc1 == nil || svc2 == nil {
		if svc1 != svc2 {
			return false, fmt.Errorf("object is nil")
		} else {
			return true, nil
		}
	}

	if equal, err := objectMetaEqual(svc1.ObjectMeta, svc2.ObjectMeta); !equal {
		return false, fmt.Errorf("objectMeta not equal: %s", err.Error())
	}

	if !reflect.DeepEqual(svc1.Spec.Selector, svc2.Spec.Selector) {
		return false, fmt.Errorf("selector not equal, old: %v, new: %v", svc1.Spec.Selector, svc2.Spec.Selector)
	}

	return true, nil
}
