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
	"fmt"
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

type ServiceReconciler struct {
	client client.Client
}

func NewServiceReconciler(client client.Client) *ServiceReconciler {
	return &ServiceReconciler{
		client: client,
	}
}

func (r *ServiceReconciler) reconcileHeadlessService(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	workload client.Object,
) error {
	logger := log.FromContext(ctx)
	logger.V(1).Info("start to reconciling headless service")

	svcApplyConfig, err := r.constructServiceApplyConfiguration(ctx, rbg, role, workload)
	if err != nil {
		return fmt.Errorf("constructServiceApplyConfiguration error: %s", err.Error())
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(svcApplyConfig)
	if err != nil {
		logger.Error(err, "Converting obj apply configuration to json.")
		return err
	}

	newSvc := &corev1.Service{}
	if err = runtime.DefaultUnstructuredConverter.FromUnstructured(obj, newSvc); err != nil {
		return fmt.Errorf("convert svcApplyConfig to svc error: %s", err.Error())
	}

	oldSvc := &corev1.Service{}
	svcName, err := utils.GetCompatibleHeadlessServiceName(ctx, r.client, rbg, role)
	if err != nil {
		return fmt.Errorf("GetCompatibleHeadlessServiceName error: %s", err.Error())
	}
	err = r.client.Get(ctx, types.NamespacedName{Name: svcName, Namespace: rbg.Namespace}, oldSvc)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	equal, err := semanticallyEqualService(oldSvc, newSvc)
	if equal {
		logger.V(1).Info("svc equal, skip reconcile")
		return nil
	}

	logger.V(1).Info(fmt.Sprintf("svc not equal, diff: %s", err.Error()))

	if _, err := utils.ApplyObjectConfiguration(ctx, r.client, svcApplyConfig, utils.ApplySpec); err != nil {
		logger.Error(err, "Failed to patch svc apply configuration")
		return err
	}

	return nil
}

func (r *ServiceReconciler) constructServiceApplyConfiguration(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	workload client.Object,
) (*coreapplyv1.ServiceApplyConfiguration, error) {
	selectMap := map[string]string{
		constants.GroupNameLabelKey: rbg.Name,
		constants.RoleNameLabelKey:  role.Name,
	}
	if role.GetSharedServiceSelection() == workloadsv1alpha2.SharedServiceSelectionLeaderOnly {
		selectMap[constants.ComponentNameLabelKey] = string(constants.LeaderComponentType)
	}
	svcName, err := utils.GetCompatibleHeadlessServiceName(ctx, r.client, rbg, role)
	if err != nil {
		return nil, err
	}
	workloadSpec := role.GetWorkloadSpec()
	serviceConfig := coreapplyv1.Service(svcName, rbg.Namespace).
		WithSpec(
			coreapplyv1.ServiceSpec().
				WithType(corev1.ServiceTypeClusterIP).
				WithClusterIP(corev1.ClusterIPNone).
				WithSelector(selectMap).
				WithPublishNotReadyAddresses(true),
		).
		WithLabels(rbg.GetCommonLabelsFromRole(role)).
		WithAnnotations(rbg.GetCommonAnnotationsFromRole(role)).
		WithOwnerReferences(
			metaapplyv1.OwnerReference().
				WithAPIVersion(workloadSpec.APIVersion).
				WithKind(workloadSpec.Kind).
				WithName(workload.GetName()).
				WithUID(workload.GetUID()).
				WithBlockOwnerDeletion(true),
		)
	return serviceConfig, nil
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

	// A role that changes workload kind (for example from a StatefulSet to a
	// RoleInstanceSet) keeps its Service under the same name. A Service still owned
	// only by the old workload is garbage collected when the orphan cleanup deletes
	// that workload, so it must name the current workload as an owner. This only
	// happens on a pass where the role's workload reconcile succeeds and reaches the
	// Service reconcile; on a pass where creating or applying the new workload fails,
	// CleanupOrphanedObjs keeps the old workload while it is still the Service's only
	// owner (see deferForHeadlessServiceHandoff).
	if missing := missingOwnerReferences(svc1.OwnerReferences, svc2.OwnerReferences); len(missing) > 0 {
		return false, fmt.Errorf("owner references not equal, old: %v, missing: %v",
			ownerReferenceSummaries(svc1.OwnerReferences), ownerReferenceSummaries(missing))
	}

	return true, nil
}

// missingOwnerReferences returns the desired owner references whose UID the live
// object does not carry. Owners added by others are left alone. Desired references
// without a UID are ignored and never reported missing.
func missingOwnerReferences(live, desired []metav1.OwnerReference) []metav1.OwnerReference {
	var missing []metav1.OwnerReference
	for _, want := range desired {
		if want.UID == "" {
			continue
		}
		found := false
		for _, have := range live {
			if have.UID == want.UID {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, want)
		}
	}
	return missing
}

func ownerReferenceSummaries(refs []metav1.OwnerReference) []string {
	summaries := make([]string, 0, len(refs))
	for _, ref := range refs {
		summaries = append(summaries, fmt.Sprintf("%s/%s(%s)", ref.Kind, ref.Name, ref.UID))
	}
	return summaries
}
