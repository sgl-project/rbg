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
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// RoleBasedGroupSetValidator implements admission.CustomValidator for RoleBasedGroupSet.
//
// +kubebuilder:object:generate=false
type RoleBasedGroupSetValidator struct {
}

var _ admission.CustomValidator = &RoleBasedGroupSetValidator{}

// ValidateCreate validates a RoleBasedGroupSet on creation.
func (v *RoleBasedGroupSetValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	rbgs, ok := obj.(*RoleBasedGroupSet)
	if !ok {
		return nil, fmt.Errorf("expected *RoleBasedGroupSet but got %T", obj)
	}
	klog.V(4).InfoS("validating RoleBasedGroupSet on create", "name", rbgs.Name, "namespace", rbgs.Namespace)

	if err := ValidateRestartPolicyWorkloadCompatibility("spec.groupTemplate.spec.roles", rbgs.Spec.GroupTemplate.Spec.Roles); err != nil {
		return nil, err
	}

	if err := validateRBGSetExcludedOrdinals(rbgs); err != nil {
		return nil, err
	}
	var allErrs []error
	if err := validateRBGSetRolePartitions(rbgs); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateGroupSetRolloutStrategy(&rbgs.Spec); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateGroupSetScalingAdapters(nil, rbgs.Spec.GroupTemplate.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateRoleDependencies("spec.groupTemplate.spec.roles", rbgs.Spec.GroupTemplate.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateNoNewEngineRuntimeViolations(rbgs.Spec.GroupTemplate.Spec.Roles, nil); err != nil {
		allErrs = append(allErrs, err)
	}
	if submittedThroughV1alpha2(ctx) {
		if err := validateNoNewPatternlessRoles("spec.groupTemplate.spec.roles", rbgs.Spec.GroupTemplate.Spec.Roles, nil); err != nil {
			allErrs = append(allErrs, err)
		}
	}
	if err := validateNoUnsupportedWorkloadTypes("spec.groupTemplate.spec.roles", rbgs.Spec.GroupTemplate.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateNoDeprecatedWorkloadTypes("spec.groupTemplate.spec.roles", rbgs.Spec.GroupTemplate.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateRBGSetDiscoveryConfigVersion(rbgs); err != nil {
		allErrs = append(allErrs, err)
	}
	return nil, utilerrors.NewAggregate(allErrs)
}

// ValidateUpdate validates a RoleBasedGroupSet on update.
func (v *RoleBasedGroupSetValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	rbgs, ok := newObj.(*RoleBasedGroupSet)
	if !ok {
		return nil, fmt.Errorf("expected *RoleBasedGroupSet but got %T", newObj)
	}
	klog.V(4).InfoS("validating RoleBasedGroupSet on update", "name", rbgs.Name, "namespace", rbgs.Namespace)
	if err := ValidateRestartPolicyWorkloadCompatibility("spec.groupTemplate.spec.roles", rbgs.Spec.GroupTemplate.Spec.Roles); err != nil {
		return nil, err
	}
	oldRBGS, ok := oldObj.(*RoleBasedGroupSet)
	if !ok {
		return nil, fmt.Errorf("expected *RoleBasedGroupSet but got %T", oldObj)
	}

	if err := validateRBGSetExcludedOrdinals(rbgs); err != nil {
		return nil, err
	}
	var allErrs []error
	if err := validateGroupSetRolloutStrategy(&rbgs.Spec); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateGroupSetScalingAdapters(oldRBGS.Spec.GroupTemplate.Spec.Roles, rbgs.Spec.GroupTemplate.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateRoleDependencies("spec.groupTemplate.spec.roles", rbgs.Spec.GroupTemplate.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	if err := validateNoNewEngineRuntimeViolations(rbgs.Spec.GroupTemplate.Spec.Roles, oldRBGS.Spec.GroupTemplate.Spec.Roles); err != nil {
		allErrs = append(allErrs, err)
	}
	var warnings admission.Warnings
	if rbgs.DeletionTimestamp == nil {
		if submittedThroughV1alpha2(ctx) {
			if err := validateNoNewPatternlessRoles("spec.groupTemplate.spec.roles", rbgs.Spec.GroupTemplate.Spec.Roles, oldRBGS.Spec.GroupTemplate.Spec.Roles); err != nil {
				allErrs = append(allErrs, err)
			}
		}
		// Fail-closed on purpose, without the patternless check's old-vs-new
		// exemption: a template's stored deprecated role names a reconciler
		// v0.10.0 no longer has, so updates must route the object through the
		// documented migration rather than leave it unreconcilable.
		if err := validateNoUnsupportedWorkloadTypes("spec.groupTemplate.spec.roles", rbgs.Spec.GroupTemplate.Spec.Roles); err != nil {
			allErrs = append(allErrs, err)
		}
		if err := validateNoDeprecatedWorkloadTypes("spec.groupTemplate.spec.roles", rbgs.Spec.GroupTemplate.Spec.Roles); err != nil {
			allErrs = append(allErrs, err)
		}
		if err := ratchetRBGSetDiscoveryConfigVersion(oldRBGS, rbgs); err != nil {
			allErrs = append(allErrs, err)
		}
		if err := ratchetRBGSetRolePartitions(oldRBGS, rbgs); err != nil {
			allErrs = append(allErrs, err)
		}
		warnings = groupSetRoleInstancePatternChangeWarnings(rbgs, oldRBGS)
	}

	return warnings, utilerrors.NewAggregate(allErrs)
}

// ratchetRBGSetDiscoveryConfigVersion permits updates to objects that already
// carry an invalid version (for example, one written while admission was
// unavailable), while rejecting a version violation introduced by this update.
// DeletionTimestamp updates skip the check entirely.
func ratchetRBGSetDiscoveryConfigVersion(oldRBGS, rbgs *RoleBasedGroupSet) error {
	newErr := validateRBGSetDiscoveryConfigVersion(rbgs)
	if newErr == nil {
		return nil
	}
	oldViolation := make(map[string]bool)
	for _, key := range violationKeys(validateRBGSetDiscoveryConfigVersion(oldRBGS)) {
		oldViolation[key] = true
	}
	return ratchetError(newErr, oldViolation)
}

// validateRBGSetRolePartitions applies the role-partition sign check to a set's
// group template. The set controller copies the template onto every child, so a
// template the parent accepts but a child rejects fails the child's creation
// instead of the template's. The check is keyed by role name, like the same check
// on a RoleBasedGroup, so the update ratchet can match violations across updates.
func validateRBGSetRolePartitions(rbgs *RoleBasedGroupSet) error {
	var allErrs []error
	roles := rbgs.Spec.GroupTemplate.Spec.Roles
	for i := range roles {
		role := &roles[i]
		if role.RolloutStrategy == nil || role.RolloutStrategy.RollingUpdate == nil {
			continue
		}
		if err := negativePartitionError("spec.groupTemplate.spec.roles", role.Name, role.RolloutStrategy.RollingUpdate); err != nil {
			allErrs = append(allErrs, err)
		}
	}
	return utilerrors.NewAggregate(allErrs)
}

// ratchetRBGSetRolePartitions rejects a negative role partition the update
// introduces while leaving a template that already stores one updatable, so a
// set written before this check existed (or while admission was unavailable) can
// still be repaired. Deletion-carried updates skip the check entirely.
func ratchetRBGSetRolePartitions(oldRBGS, rbgs *RoleBasedGroupSet) error {
	newErr := validateRBGSetRolePartitions(rbgs)
	if newErr == nil {
		return nil
	}
	oldViolation := make(map[string]bool)
	for _, key := range violationKeys(validateRBGSetRolePartitions(oldRBGS)) {
		oldViolation[key] = true
	}
	return ratchetError(newErr, oldViolation)
}

// ValidateDelete just implements admission.CustomValidator. This verb is currently no-op.
func (v *RoleBasedGroupSetValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

func validateGroupSetRolloutStrategy(spec *RoleBasedGroupSetSpec) error {
	strategy := spec.RolloutStrategy
	if strategy == nil {
		return nil
	}

	var allErrs []error
	if strategy.Type != "" && strategy.Type != RecreateStrategyType && strategy.Type != InPlaceUpdateStrategyType {
		allErrs = append(allErrs, fmt.Errorf("spec.rolloutStrategy.type: unsupported value %q; supported values are Recreate and InPlaceUpdate", strategy.Type))
	}

	maxUnavailable, _, unavailableErr := parseGroupSetIntOrPercent(strategy.MaxUnavailable, 1)
	if unavailableErr != nil {
		allErrs = append(allErrs, fmt.Errorf("spec.rolloutStrategy.maxUnavailable: %w", unavailableErr))
	} else if err := validateGroupSetRolloutPercentage("spec.rolloutStrategy.maxUnavailable", strategy.MaxUnavailable); err != nil {
		allErrs = append(allErrs, err)
	}
	maxSurge, _, surgeErr := parseGroupSetIntOrPercent(strategy.MaxSurge, 0)
	if surgeErr != nil {
		allErrs = append(allErrs, fmt.Errorf("spec.rolloutStrategy.maxSurge: %w", surgeErr))
	} else if err := validateGroupSetRolloutPercentage("spec.rolloutStrategy.maxSurge", strategy.MaxSurge); err != nil {
		allErrs = append(allErrs, err)
	}
	// Check the declared values, not percentages resolved against replicas: a positive
	// percentage that rounds down to zero is handled by the controller's fallback.
	switch strategy.Type {
	case RecreateStrategyType:
		if unavailableErr == nil && surgeErr == nil && maxUnavailable == 0 && maxSurge == 0 {
			allErrs = append(allErrs, fmt.Errorf("spec.rolloutStrategy: maxUnavailable and maxSurge cannot both be 0 or 0%% for Recreate"))
		}
	case "", InPlaceUpdateStrategyType:
		if surgeErr == nil && maxSurge > 0 {
			allErrs = append(allErrs, fmt.Errorf("spec.rolloutStrategy.maxSurge: must be omitted, 0 or 0%% for InPlaceUpdate"))
		}
		if unavailableErr == nil && maxUnavailable == 0 {
			allErrs = append(allErrs, fmt.Errorf("spec.rolloutStrategy.maxUnavailable: must be greater than 0 for InPlaceUpdate"))
		}
	}

	if _, _, err := parseGroupSetIntOrPercent(strategy.Partition, 0); err != nil {
		allErrs = append(allErrs, fmt.Errorf("spec.rolloutStrategy.partition: %w", err))
	} else if err := validateGroupSetRolloutPercentage("spec.rolloutStrategy.partition", strategy.Partition); err != nil {
		allErrs = append(allErrs, err)
	}
	return utilerrors.NewAggregate(allErrs)
}

func validateRBGSetDiscoveryConfigVersion(rbgs *RoleBasedGroupSet) error {
	version := constants.DiscoveryConfigVersion(rbgs.Spec.GroupTemplate.Annotations[constants.DiscoveryConfigVersionAnnotationKey])
	return validateDiscoveryConfigVersion(
		version,
		"spec.groupTemplate.annotations["+constants.DiscoveryConfigVersionAnnotationKey+"]",
	)
}

func validateGroupSetRolloutPercentage(field string, value *intstr.IntOrString) error {
	if value == nil {
		return nil
	}
	percentage, isPercent, err := parseGroupSetIntOrPercent(value, 0)
	if err != nil || !isPercent {
		return nil
	}
	if percentage > 100 {
		return fmt.Errorf("%s: percentage must be between 0%% and 100%%", field)
	}
	return nil
}

func parseGroupSetIntOrPercent(value *intstr.IntOrString, defaultValue int64) (int64, bool, error) {
	if value == nil {
		return defaultValue, false, nil
	}
	switch value.Type {
	case intstr.Int:
		if value.IntVal >= 0 {
			return int64(value.IntVal), false, nil
		}
	case intstr.String:
		if strings.HasSuffix(value.StrVal, "%") {
			digits := strings.TrimSuffix(value.StrVal, "%")
			if len(digits) == 0 {
				break
			}
			for _, digit := range digits {
				if digit < '0' || digit > '9' {
					return 0, false, fmt.Errorf("invalid value %q: must be a non-negative integer or percentage", value.String())
				}
			}
			percentage, err := strconv.ParseInt(digits, 10, 64)
			if err != nil {
				return 0, false, fmt.Errorf("invalid percentage %q: %w", value.StrVal, err)
			}
			return percentage, true, nil
		}
	}
	return 0, false, fmt.Errorf("invalid value %q: must be a non-negative integer or percentage", value.String())
}

func validateGroupSetScalingAdapters(oldRoles, newRoles []RoleSpec) error {
	oldEnabled := make(map[string]bool, len(oldRoles))
	for _, role := range oldRoles {
		oldEnabled[role.Name] = role.ScalingAdapter != nil && role.ScalingAdapter.Enable
	}

	var allErrs []error
	for i, role := range newRoles {
		if role.ScalingAdapter != nil && role.ScalingAdapter.Enable && !oldEnabled[role.Name] {
			allErrs = append(allErrs, fmt.Errorf("spec.groupTemplate.spec.roles[%d].scalingAdapter.enable (role %q): cannot enable scaling adapter in a RoleBasedGroupSet", i, role.Name))
		}
	}
	return utilerrors.NewAggregate(allErrs)
}
