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
	"fmt"
	"slices"
	"strings"

	apps "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	kubevalidation "k8s.io/apimachinery/pkg/util/validation"

	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// LifecycleHookNames returns hook names in a stable order.
func LifecycleHookNames() [4]string {
	return [4]string{"preUpdate", "preRecover", "postReady", "preDelete"}
}

// RoleInstanceLifecycleHookFor returns the configured hook for a stable hook name.
func RoleInstanceLifecycleHookFor(lifecycle *RoleInstanceLifecycle, name string) *RoleInstanceLifecycleHook {
	if lifecycle == nil {
		return nil
	}
	switch name {
	case "preUpdate":
		return lifecycle.PreUpdate
	case "preRecover":
		return lifecycle.PreRecover
	case "postReady":
		return lifecycle.PostReady
	case "preDelete":
		return lifecycle.PreDelete
	default:
		return nil
	}
}

// HasRoleInstanceLifecycleHooks reports whether at least one KEP-527 hook is configured.
func HasRoleInstanceLifecycleHooks(lifecycle *RoleInstanceLifecycle) bool {
	if lifecycle == nil {
		return false
	}
	return lifecycle.PreUpdate != nil || lifecycle.PreRecover != nil ||
		lifecycle.PostReady != nil || lifecycle.PreDelete != nil
}

// Effective treats an object containing only unknown pre-KEP fields as
// absent. This keeps empty lifecycle snapshots out of generated children.
func (lifecycle *RoleInstanceLifecycle) Effective() *RoleInstanceLifecycle {
	if !HasRoleInstanceLifecycleHooks(lifecycle) {
		return nil
	}
	return lifecycle
}

// ValidateRoleInstanceLifecycle validates the static KEP-527 configuration.
// selector may be nil. It rejects a signal key that can cause membership to
// flap or that collides with controller-owned state. Collisions with labels
// the user declares elsewhere are deliberately not checked: both sides are
// user configuration, and the check could not see TemplateRef-resolved labels
// without cross-resource admission reads.
//
// Each violation is returned as its own leaf error so admission can compare
// old and new individually (ratcheting) and partial repairs stay possible.
func ValidateRoleInstanceLifecycle(
	path string,
	lifecycle *RoleInstanceLifecycle,
	selector *metav1.LabelSelector,
) error {
	return validateRoleInstanceLifecycleConfig(path, path, lifecycle, selector)
}

// lifecycleViolation is one static lifecycle violation. Admission compares
// violationKey across updates, so identity is based on the owning role name,
// hook and signal key while the message keeps the display path with indices.
type lifecycleViolation struct {
	key string
	msg string
}

func (v lifecycleViolation) Error() string        { return v.msg }
func (v lifecycleViolation) violationKey() string { return v.key }

func newLifecycleViolation(identity, kind, hookName, signalKey, msg string) error {
	keyParts := []string{identity, kind}
	if hookName != "" {
		keyParts = append(keyParts, hookName)
	}
	if signalKey != "" {
		keyParts = append(keyParts, signalKey)
	}
	return lifecycleViolation{key: strings.Join(keyParts, "\x00"), msg: msg}
}

func validateRoleInstanceLifecycleConfig(
	identity string,
	path string,
	lifecycle *RoleInstanceLifecycle,
	selector *metav1.LabelSelector,
) error {
	if !HasRoleInstanceLifecycleHooks(lifecycle) {
		return nil
	}

	var errs []error
	for _, hookName := range LifecycleHookNames() {
		hook := RoleInstanceLifecycleHookFor(lifecycle, hookName)
		if hook == nil {
			continue
		}
		if len(hook.SignalLabels) == 0 {
			errs = append(errs, newLifecycleViolation(identity, "empty-signal-labels", hookName, "",
				fmt.Sprintf("%s.%s.signalLabels must not be empty", path, hookName)))
			continue
		}
		for key, value := range hook.SignalLabels {
			if key == "" {
				errs = append(errs, newLifecycleViolation(identity, "empty-signal-label-key", hookName, "",
					fmt.Sprintf("%s.%s.signalLabels key must not be empty", path, hookName)))
				continue
			}
			if strings.HasPrefix(key, constants.RBGPrefix) {
				errs = append(errs, newLifecycleViolation(identity, "reserved-prefix", hookName, key,
					fmt.Sprintf("%s.%s.signalLabels[%s] uses reserved prefix %q", path, hookName, key, constants.RBGPrefix)))
				continue
			}
			if key == apps.ControllerRevisionHashLabelKey || key == apps.StatefulSetPodNameLabel {
				errs = append(errs, newLifecycleViolation(identity, "controller-owned-label", hookName, key,
					fmt.Sprintf("%s.%s.signalLabels[%s] collides with a controller-owned label", path, hookName, key)))
				continue
			}
			if reasons := kubevalidation.IsQualifiedName(key); len(reasons) > 0 {
				errs = append(errs, newLifecycleViolation(identity, "invalid-label-key", hookName, key,
					fmt.Sprintf("%s.%s.signalLabels[%s] is not a valid Kubernetes label key: %s",
						path, hookName, key, strings.Join(reasons, ", "))))
				continue
			}
			if reasons := kubevalidation.IsValidLabelValue(value); len(reasons) > 0 {
				errs = append(errs, newLifecycleViolation(identity, "invalid-label-value", hookName, key,
					fmt.Sprintf("%s.%s.signalLabels[%s] has invalid value %q: %s",
						path, hookName, key, value, strings.Join(reasons, ", "))))
				continue
			}
			if selector != nil {
				if _, found := selector.MatchLabels[key]; found {
					errs = append(errs, newLifecycleViolation(identity, "selector-match-label", hookName, key,
						fmt.Sprintf("%s.%s.signalLabels[%s] collides with the owning selector",
							path, hookName, key)))
				}
				for _, expression := range selector.MatchExpressions {
					if expression.Key == key {
						errs = append(errs, newLifecycleViolation(identity, "selector-expression", hookName, key,
							fmt.Sprintf("%s.%s.signalLabels[%s] collides with owning selector expression %q",
								path, hookName, key, expression.Key)))
						break
					}
				}
			}
		}
	}

	if selector != nil {
		selectorKeys := make(map[string]struct{}, len(selector.MatchLabels)+len(selector.MatchExpressions))
		for key := range selector.MatchLabels {
			selectorKeys[key] = struct{}{}
		}
		for _, expression := range selector.MatchExpressions {
			selectorKeys[expression.Key] = struct{}{}
		}
		for key := range selectorKeys {
			if key == constants.RoleInstanceLifecycleHookStateKey || key == constants.RoleInstancePreDeleteGuardLabelKey {
				errs = append(errs, newLifecycleViolation(identity, "selector-reserved-key", "", key,
					fmt.Sprintf("selector key %s is reserved for RoleInstance lifecycle coordination", key)))
			}
		}
	}

	return sortedAggregate(errs)
}

// sortedAggregate returns the violations as one error whose leaves are the
// individual violations, in a stable order.
func sortedAggregate(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return utilerrors.NewAggregate(errs)
}

// ValidateRoleInstanceSetLifecycle validates a standalone or RBG-owned
// RoleInstanceSet's new lifecycle snapshot and its mutual exclusion with the
// legacy RoleInstanceSet protocol.
func ValidateRoleInstanceSetLifecycle(set *RoleInstanceSet) error {
	lifecycle := set.Spec.RoleInstanceTemplate.Lifecycle
	if !HasRoleInstanceLifecycleHooks(lifecycle) {
		return nil
	}
	var errs []error
	if pattern := set.Annotations[constants.RoleInstancePatternKey]; pattern != "" && pattern != string(constants.StatefulPattern) {
		errs = append(errs, fmt.Errorf("spec.roleInstanceTemplate.lifecycle requires the native Stateful RoleInstanceSet pattern"))
	}
	if set.Spec.Lifecycle != nil {
		errs = append(errs, fmt.Errorf(
			"RoleInstanceSet.spec.roleInstanceTemplate.lifecycle and legacy spec.lifecycle cannot both be non-empty"))
	}
	if err := ValidateRoleInstanceLifecycle(
		"spec.roleInstanceTemplate.lifecycle", lifecycle, set.Spec.Selector); err != nil {
		errs = append(errs, err)
	}
	return utilerrors.NewAggregate(errs)
}

// ratchetRoleInstanceSetLifecycle rejects only lifecycle violations the update
// newly introduces. Update webhooks also see finalizer-only and label-only
// patches, so a persisted invalid snapshot must stay fixable.
func ratchetRoleInstanceSetLifecycle(oldSet, newSet *RoleInstanceSet) error {
	newErr := ValidateRoleInstanceSetLifecycle(newSet)
	if newErr == nil {
		return nil
	}
	oldViolation := make(map[string]bool)
	for _, key := range violationKeys(ValidateRoleInstanceSetLifecycle(oldSet)) {
		oldViolation[key] = true
	}
	return ratchetError(newErr, oldViolation)
}

// ratchetRoleInstanceLifecycleList applies the same per-violation ratchet to
// the role lifecycle list shared by RoleBasedGroup and RoleBasedGroupSet.
func ratchetRoleInstanceLifecycleList(path string, oldRoles, newRoles []RoleSpec) error {
	newErr := validateRoleInstanceLifecycleList(path, newRoles)
	if newErr == nil {
		return nil
	}
	oldViolation := make(map[string]bool)
	for _, key := range violationKeys(validateRoleInstanceLifecycleList(path, oldRoles)) {
		oldViolation[key] = true
	}
	return ratchetError(newErr, oldViolation)
}
