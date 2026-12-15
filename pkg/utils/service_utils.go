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
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// HeadlessServiceTemplate is the headless Service a RoleBasedGroup role asks its
// RoleInstanceSet to create. The RBG controller renders it from the role and
// stores it on the RoleInstanceSet (constants.HeadlessServiceAnnotationKey); the
// RoleInstanceSet controller creates the Service from it and controls it.
type HeadlessServiceTemplate struct {
	Name        string            `json:"name"`
	Selector    map[string]string `json:"selector"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// EncodeHeadlessServiceTemplate serializes tpl for constants.HeadlessServiceAnnotationKey.
func EncodeHeadlessServiceTemplate(tpl HeadlessServiceTemplate) (string, error) {
	raw, err := json.Marshal(tpl)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// HeadlessServiceTemplateOf returns the headless Service template stored on set.
// ok is false when the set carries none, which is the case for a RoleInstanceSet
// not created by a RoleBasedGroup: such a set manages no Service.
func HeadlessServiceTemplateOf(set *workloadsv1alpha2.RoleInstanceSet) (tpl HeadlessServiceTemplate, ok bool, err error) {
	raw := set.GetAnnotations()[constants.HeadlessServiceAnnotationKey]
	if raw == "" {
		return tpl, false, nil
	}
	if err := json.Unmarshal([]byte(raw), &tpl); err != nil {
		return tpl, false, fmt.Errorf("invalid %s annotation: %w", constants.HeadlessServiceAnnotationKey, err)
	}
	if tpl.Name == "" {
		return tpl, false, fmt.Errorf("invalid %s annotation: empty service name", constants.HeadlessServiceAnnotationKey)
	}
	if len(tpl.Selector) == 0 {
		// An empty selector would select every pod in the namespace.
		return tpl, false, fmt.Errorf("invalid %s annotation: empty selector", constants.HeadlessServiceAnnotationKey)
	}
	// The annotation has no admission coverage. Reject what the apiserver would
	// reject, so an out-of-band write is treated like an unparseable one (the RBG
	// render rewrites it) instead of failing every Service apply.
	if errs := validation.IsDNS1035Label(tpl.Name); len(errs) > 0 {
		return tpl, false, fmt.Errorf("invalid %s annotation: service name %q: %s",
			constants.HeadlessServiceAnnotationKey, tpl.Name, strings.Join(errs, "; "))
	}
	fieldErrs := metav1validation.ValidateLabels(tpl.Selector, field.NewPath("selector"))
	fieldErrs = append(fieldErrs, metav1validation.ValidateLabels(tpl.Labels, field.NewPath("labels"))...)
	fieldErrs = append(fieldErrs, apivalidation.ValidateAnnotations(tpl.Annotations, field.NewPath("annotations"))...)
	if len(fieldErrs) > 0 {
		return tpl, false, fmt.Errorf("invalid %s annotation: %w", constants.HeadlessServiceAnnotationKey, fieldErrs.ToAggregate())
	}
	return tpl, true, nil
}

// GetCompatibleHeadlessServiceName returns the headless service name for a v1alpha2 RoleBasedGroup role.
//
// The name recorded on the role's live RoleInstanceSet wins. The RoleInstanceSet
// controller recreates its Service under that name, so a role that still uses the
// legacy <rbg>-<role> name keeps it, and its pod DNS names, even while the old
// Service is gone (for example after its previous owner was deleted and garbage
// collection removed it). A live set without a recorded name, which is how a set
// written before the RoleInstanceSet controller owned the Service looks on the
// first reconcile after an upgrade, keeps the name its components already use, so
// the upgrade does not change the pods' subdomain and roll them; an invalid
// recorded template is handled the same way. Without either,
// an existing Service under the legacy name selects it, and otherwise the
// s-<rbg>-<role> name is used.
func GetCompatibleHeadlessServiceName(
	ctx context.Context, kclient client.Client, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
) (string, error) {
	set := &workloadsv1alpha2.RoleInstanceSet{}
	err := kclient.Get(ctx, types.NamespacedName{Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace}, set)
	switch {
	case err == nil:
		// An unparseable annotation (for example a hand edit) is treated like a
		// missing one: the RBG render that calls this rewrites the annotation, so
		// failing here would leave both controllers blocked until it is fixed by
		// hand.
		if tpl, ok, tplErr := HeadlessServiceTemplateOf(set); tplErr == nil && ok {
			return tpl.Name, nil
		}
		if name, found := componentHeadlessServiceName(set, rbg, role); found {
			return name, nil
		}
	case !apierrors.IsNotFound(err) && !runtime.IsNotRegisteredError(err):
		return "", err
	}

	svc := &corev1.Service{}
	err = kclient.Get(ctx, types.NamespacedName{Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace}, svc)
	if err == nil {
		// if oldService exists, use old ServiceName
		return rbg.GetWorkloadName(role), nil
	} else {
		// if oldService not exists, use new ServiceName
		if apierrors.IsNotFound(err) {
			return rbg.GetServiceName(role), nil
		}
	}
	return "", err
}

// componentHeadlessServiceName returns the headless Service name the set's
// components already use. Only the two names GetCompatibleHeadlessServiceName can
// generate are accepted, so a component bound to a custom Service is not misread
// as the role's headless Service.
func componentHeadlessServiceName(
	set *workloadsv1alpha2.RoleInstanceSet, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
) (string, bool) {
	legacy, current := rbg.GetWorkloadName(role), rbg.GetServiceName(role)
	for _, component := range set.Spec.RoleInstanceTemplate.Components {
		if component.ServiceName == legacy || component.ServiceName == current {
			return component.ServiceName, true
		}
	}
	return "", false
}
