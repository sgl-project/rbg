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

package v1alpha2

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// RoleBasedGroupValidator implements admission.CustomValidator for RoleBasedGroup.
// Wired into the manager by SetupWebhookWithManager.
//
// +kubebuilder:object:generate=false
type RoleBasedGroupValidator struct {
	Client client.Client
}

var _ admission.CustomValidator = &RoleBasedGroupValidator{}

// validateRBGStaticSpec checks the deterministic local spec errors that KEP-502
// assigns to admission: the gang-scheduling annotation mutual exclusion, role
// templates, and template references. The controller re-runs these checks as
// defense in depth and reports persisted violations through Progressing.
func validateRBGStaticSpec(rbg *RoleBasedGroup) []error {
	var errs []error
	if rbg.Annotations[constants.GangSchedulingAnnotationKey] == "true" &&
		rbg.Annotations[constants.RoleInstanceGangSchedulingAnnotationKey] == "true" {
		errs = append(errs, fmt.Errorf(
			"annotations %q and %q cannot be set simultaneously on the same RoleBasedGroup; "+
				"use %q for group-level gang scheduling, or set %q per role via role.Annotations",
			constants.GangSchedulingAnnotationKey,
			constants.RoleInstanceGangSchedulingAnnotationKey,
			constants.GangSchedulingAnnotationKey,
			constants.RoleInstanceGangSchedulingAnnotationKey,
		))
	}
	if err := ValidateRoleTemplates(rbg); err != nil {
		errs = append(errs, fmt.Errorf("invalid role templates: %w", err))
	}
	if err := ValidateRoleTemplateReferences(rbg); err != nil {
		errs = append(errs, fmt.Errorf("invalid template references: %w", err))
	}
	return errs
}

// submittedThroughV1alpha2 reports whether the admission request was made
// through the v1alpha2 API. With the webhooks' default matchPolicy Equivalent,
// the v1alpha2 validators also see v1alpha1 requests: a cluster with the
// conversion webhook delivers those converted, so every role carries its
// v1alpha2 pattern, but the conversion-less CRDs of envtest deliver the raw
// v1alpha1 shape, whose template/workload fields the typed decode drops and a
// role that does carry its template looks pattern-less. The pattern-less role
// check guards writes submitted through v1alpha2 -- the path where
// v1alpha1-dialect fields are neither pruned nor converted -- so it runs only
// for those. A context without an admission request (direct validator use in
// unit tests) counts as v1alpha2 so the check still runs.
func submittedThroughV1alpha2(ctx context.Context) bool {
	request, err := admission.RequestFromContext(ctx)
	if err != nil {
		return true
	}
	// Resource is the webhook rule's version; RequestResource is the version
	// the request was actually made through, which the API server sets for the
	// Equivalent matches that reach this v1alpha2 webhook.
	requested := request.Resource
	if request.RequestResource != nil {
		requested = *request.RequestResource
	}
	return requested.Version == GroupVersion.Version
}

func unsupportedLifecycleBackend(role *RoleSpec) bool {
	return role.GetWorkloadType() != constants.RoleInstanceSetWorkloadType ||
		unsupportedLifecyclePattern(role.Annotations[constants.RoleInstancePatternKey])
}

func validateRoleInstanceLifecycleList(path string, oldRoles, roles []RoleSpec) error {
	// Roles may move between indices. Only the same named role with active
	// hooks can carry a lifecycle exemption across an update.
	previous := make(map[string]*RoleSpec)
	for i := range oldRoles {
		if HasRoleInstanceLifecycleHooks(oldRoles[i].Lifecycle) {
			previous[oldRoles[i].Name] = &oldRoles[i]
		}
	}
	var errs []error
	for i := range roles {
		role := &roles[i]
		if !HasRoleInstanceLifecycleHooks(role.Lifecycle) {
			continue
		}
		old := previous[role.Name]
		var prior *RoleInstanceLifecycle
		if old != nil {
			prior = old.Lifecycle
		}
		field := fmt.Sprintf("%s[%d].lifecycle", path, i)
		if unsupportedLifecycleBackend(role) && (old == nil || !unsupportedLifecycleBackend(old)) {
			errs = append(errs, fmt.Errorf("%s requires the native Stateful RoleInstanceSet backend", field))
		}
		if err := validateLifecycle(field, role.Lifecycle, nil, prior, nil); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.NewAggregate(errs)
}

// ValidateCreate validates a RoleBasedGroup on creation.
func (v *RoleBasedGroupValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	rbg, ok := obj.(*RoleBasedGroup)
	if !ok {
		return nil, fmt.Errorf("expected *RoleBasedGroup but got %T", obj)
	}
	klog.V(4).InfoS("validating RoleBasedGroup on create", "name", rbg.Name, "namespace", rbg.Namespace)

	if err := ValidateRestartPolicyWorkloadCompatibility("spec.roles", rbg.Spec.Roles); err != nil {
		return nil, err
	}

	if err := ValidateExcludedOrdinals(rbg); err != nil {
		return nil, err
	}
	var allErrs []error
	if err := ValidateRoleBasedGroupName(rbg); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := ValidateRollingUpdate(rbg); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := ValidateRoleDependencies(rbg); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := ValidateRoleChildNameCollisions(rbg); err != nil {
		allErrs = append(allErrs, err)
	}
	allErrs = append(allErrs, validateRBGStaticSpec(rbg)...)
	if err := validateRoleInstanceLifecycleList("spec.roles", nil, rbg.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateNoNewEngineRuntimeViolations(rbg.Spec.Roles, nil); err != nil {
		allErrs = append(allErrs, err)
	}
	if submittedThroughV1alpha2(ctx) {
		if err := validateNoNewPatternlessRoles("spec.roles", rbg.Spec.Roles, nil); err != nil {
			allErrs = append(allErrs, err)
		}
	}
	if err := validateNoUnsupportedWorkloadTypes("spec.roles", rbg.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateNoDeprecatedWorkloadTypes("spec.roles", rbg.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	// Keep discovery-version rejection last so more specific workload and
	// render errors surface first when both apply.
	if err := ValidateDiscoveryConfigVersion(rbg); err != nil {
		allErrs = append(allErrs, err)
	}

	// A single validation error is returned unwrapped so apierrors.IsInvalid and
	// friends keep recognizing the rejection type.
	if len(allErrs) == 1 {
		return nil, allErrs[0]
	}
	return nil, utilerrors.NewAggregate(allErrs)
}

// ValidateUpdate validates a RoleBasedGroup on update.
func (v *RoleBasedGroupValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldRBG, ok := oldObj.(*RoleBasedGroup)
	if !ok {
		return nil, fmt.Errorf("expected *RoleBasedGroup but got %T", oldObj)
	}
	rbg, ok := newObj.(*RoleBasedGroup)
	if !ok {
		return nil, fmt.Errorf("expected *RoleBasedGroup but got %T", newObj)
	}
	klog.V(4).InfoS("validating RoleBasedGroup on update", "name", rbg.Name, "namespace", rbg.Namespace)

	if err := ValidateRestartPolicyWorkloadCompatibility("spec.roles", rbg.Spec.Roles); err != nil {
		return nil, err
	}
	var allErrs []error
	var warnings admission.Warnings
	if rbg.DeletionTimestamp != nil {
		// The deletion flow must not be blocked by spec validation: foreground
		// garbage collection removes finalizers through PATCHes that carry a
		// deletionTimestamp, and objects persisted before these checks existed
		// still need to be deletable.
	} else {
		warnings = roleInstancePatternChangeWarnings(rbg, oldRBG)
		// Removing or replacing the owner in this update must not bypass placement
		// validation: the proposed object is restricted when it is managed in either
		// snapshot. The persisted snapshot is validated with its own ownership, so a
		// newly managed object cannot smuggle a now-forbidden configuration through
		// the ratchet as if it had always been violating.
		managed := isRBGSetManaged(oldRBG) || isRBGSetManaged(rbg)
		allErrs = append(allErrs, ratchetUpdateableSpec(oldRBG, rbg, isRBGSetManaged(oldRBG), managed)...)
		if err := validateRoleInstanceLifecycleList("spec.roles", oldRBG.Spec.Roles, rbg.Spec.Roles); err != nil {
			allErrs = append(allErrs, err)
		}
		if submittedThroughV1alpha2(ctx) {
			if err := validateNoNewPatternlessRoles("spec.roles", rbg.Spec.Roles, oldRBG.Spec.Roles); err != nil {
				allErrs = append(allErrs, err)
			}
		}
		// Unlike the patternless check above, the workload-type check is
		// deliberately fail-closed with no old-vs-new exemption: a stored
		// deprecated role names a reconciler the v0.10.0 controller no longer
		// has, so any non-deletion update -- including a label-only one --
		// must send the object to the documented migration path instead of
		// leaving it waiting for a controller that will never reconcile it.
		if err := validateNoUnsupportedWorkloadTypes("spec.roles", rbg.Spec.Roles); err != nil {
			allErrs = append(allErrs, err)
		}
		if err := validateNoDeprecatedWorkloadTypes("spec.roles", rbg.Spec.Roles); err != nil {
			allErrs = append(allErrs, err)
		}
	}
	if err := ValidateScalingAdapterReplicas(ctx, v.Client, oldRBG, rbg); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateNoNewEngineRuntimeViolations(rbg.Spec.Roles, oldRBG.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	// A single validation error is returned unwrapped so apierrors.IsInvalid and
	// friends keep recognizing the rejection type.
	if len(allErrs) == 1 {
		return warnings, allErrs[0]
	}
	return warnings, utilerrors.NewAggregate(allErrs)
}

// ratchetUpdateableSpec validates the locally checkable spec on update with a
// ratchet: violations that already exist in the persisted object do not block
// the update, so objects written before these webhook checks existed (or while
// the webhook was unavailable) stay updatable and fixable; only newly introduced
// violations are rejected.
//
// Violations are compared individually: joined errors, wrapped aggregates, and
// API status errors are split into their concrete violations before old and new
// are compared, so partially repairing an invalid object is allowed. The old and
// new snapshots are validated with their own RBGSet ownership (the proposed
// object also stays restricted when ownership is being removed in this update).
func ratchetUpdateableSpec(oldRBG, rbg *RoleBasedGroup, oldManaged, newManaged bool) []error {
	checks := []func(*RoleBasedGroup, bool) error{
		validateExcludedOrdinals,
		func(g *RoleBasedGroup, _ bool) error { return ValidateRollingUpdate(g) },
		func(g *RoleBasedGroup, _ bool) error { return ValidateRoleDependencies(g) },
		func(g *RoleBasedGroup, _ bool) error { return ValidateDiscoveryConfigVersion(g) },
	}
	var newErrs, oldErrs []error
	for _, check := range checks {
		if err := check(rbg, newManaged); err != nil {
			newErrs = append(newErrs, err)
		}
		if err := check(oldRBG, oldManaged); err != nil {
			oldErrs = append(oldErrs, err)
		}
	}
	newErrs = append(newErrs, validateRBGStaticSpec(rbg)...)
	oldErrs = append(oldErrs, validateRBGStaticSpec(oldRBG)...)

	// Child name collisions are compared by their membership rather than by their
	// message. Repairing one collision of a stored group leaves the remaining roles
	// colliding under the same child name with a different owner and different role
	// indices, so a key built from the diagnostic text would read the repair as a
	// newly introduced collision and reject it.
	storedCollisions := roleChildNameCollisions(oldRBG)

	oldViolation := make(map[string]bool, len(oldErrs))
	for _, err := range oldErrs {
		for _, key := range violationKeys(err) {
			oldViolation[key] = true
		}
	}
	var ratcheted []error
	for _, err := range newErrs {
		if ratchetError(err, oldViolation) != nil {
			ratcheted = append(ratcheted, err)
		}
	}
	for _, collision := range roleChildNameCollisions(rbg) {
		if collision.persistedIn(storedCollisions) {
			continue
		}
		ratcheted = append(ratcheted, collision.err())
	}
	return ratcheted
}

// ratchetError returns the original error when at least one of its concrete
// violations is new, nil when every violation already existed in the persisted
// object. Returning the original error keeps rejection messages recognizable.
func ratchetError(err error, oldViolation map[string]bool) error {
	keys := violationKeys(err)
	if len(keys) == 0 {
		return nil
	}
	for _, key := range keys {
		if !oldViolation[key] {
			return err
		}
	}
	return nil
}

// violationKeys extracts one stable key per concrete violation. Aggregates are
// split into constituents, wrapped errors are unwrapped, and API status errors
// are keyed by their causes (field, type, reason, and message identify the
// violation; the aggregate error string does not, because it changes whenever
// any sibling violation is repaired).
func violationKeys(err error) []string {
	leaves := violationLeaves(err)
	keys := make([]string, 0, len(leaves))
	for _, leaf := range leaves {
		if statusErr, ok := leaf.(*apierrors.StatusError); ok && statusErr.Status().Details != nil {
			for _, cause := range statusErr.Status().Details.Causes {
				keys = append(keys, fmt.Sprintf("%s: %s: %s",
					cause.Field, cause.Type, cause.Message))
			}
			continue
		}
		keys = append(keys, leaf.Error())
	}
	return keys
}

// violationLeaves splits err into the concrete violations it reports, which is the
// walk violationKeys builds its keys on. Aggregates and multi-error unwraps are
// split, a single wrapped error is followed down to the error that carries the
// message, and an API status error with causes is a leaf because its causes are its
// violations. The ratchet compares these leaves and the keys are derived from the
// same leaves, so a new error shape cannot make one of them split differently from
// the other.
func violationLeaves(err error) []error {
	if err == nil {
		return nil
	}
	if aggregate, ok := err.(interface{ Errors() []error }); ok {
		var leaves []error
		for _, single := range aggregate.Errors() {
			leaves = append(leaves, violationLeaves(single)...)
		}
		return leaves
	}
	if aggregate, ok := err.(interface{ Unwrap() []error }); ok {
		var leaves []error
		for _, single := range aggregate.Unwrap() {
			leaves = append(leaves, violationLeaves(single)...)
		}
		return leaves
	}
	if statusErr, ok := err.(*apierrors.StatusError); ok &&
		statusErr.Status().Details != nil && len(statusErr.Status().Details.Causes) > 0 {
		return []error{err}
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return violationLeaves(wrapped)
	}
	return []error{err}
}

// ValidateDelete just implements admission.CustomValidator. This verb is currently no-op.
func (v *RoleBasedGroupValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}
