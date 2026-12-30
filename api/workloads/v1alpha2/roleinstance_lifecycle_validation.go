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
func ValidateRoleInstanceLifecycle(
	path string,
	lifecycle *RoleInstanceLifecycle,
	selector *metav1.LabelSelector,
) error {
	return validateLifecycle(path, lifecycle, selector, nil, nil)
}

// A selector may reference a key in both ways. Each is a separate rule.
type selectorUse struct {
	label, expression bool
}

func selectorUses(selector *metav1.LabelSelector, key string) selectorUse {
	if selector == nil {
		return selectorUse{}
	}
	_, label := selector.MatchLabels[key]
	expression := slices.ContainsFunc(selector.MatchExpressions, func(e metav1.LabelSelectorRequirement) bool {
		return e.Key == key
	})
	return selectorUse{label: label, expression: expression}
}

func (u selectorUse) any() bool { return u.label || u.expression }

// Passing no previous lifecycle gives CREATE and the controller strict validation.
// UPDATE matches signals by hook and key, independent of diagnostic text.
func validateLifecycle(path string, lifecycle *RoleInstanceLifecycle, selector *metav1.LabelSelector,
	old *RoleInstanceLifecycle, oldSelector *metav1.LabelSelector) error {
	if !HasRoleInstanceLifecycleHooks(lifecycle) {
		return nil
	}
	var errs []error
	for _, name := range LifecycleHookNames() {
		hook := RoleInstanceLifecycleHookFor(lifecycle, name)
		if hook == nil {
			continue
		}
		previous := RoleInstanceLifecycleHookFor(old, name)
		var oldLabels map[string]string
		if previous != nil {
			oldLabels = previous.SignalLabels
		}
		field := path + "." + name + ".signalLabels"
		if len(hook.SignalLabels) == 0 && (previous == nil || len(oldLabels) != 0) {
			errs = append(errs, fmt.Errorf("%s must not be empty", field))
		}
		for key, value := range hook.SignalLabels {
			errs = append(errs, validateSignal(field, key, value, oldLabels, selector, oldSelector)...)
		}
	}

	for _, key := range []string{constants.RoleInstanceLifecycleHookStateKey, constants.RoleInstancePreDeleteGuardLabelKey} {
		if selectorUses(selector, key).any() &&
			(!HasRoleInstanceLifecycleHooks(old) || !selectorUses(oldSelector, key).any()) {
			errs = append(errs, fmt.Errorf("selector key %s is reserved for RoleInstance lifecycle coordination", key))
		}
	}
	slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return utilerrors.NewAggregate(errs)
}

func validateSignal(field, key, value string, oldLabels map[string]string, selector, oldSelector *metav1.LabelSelector) []error {
	oldValue, existed := oldLabels[key]
	var prior selectorUse
	if existed {
		prior = selectorUses(oldSelector, key)
	}
	current := selectorUses(selector, key)
	if existed && oldValue == value && prior == current {
		return nil
	}
	if err := validateSignalKey(field, key); err != nil {
		if !existed {
			return []error{err}
		}
		return nil
	}
	var errs []error
	// Preserve the existing exemption for an already invalid value at this key.
	// Selector membership is independent of the value, even when invalid.
	if reasons := kubevalidation.IsValidLabelValue(value); len(reasons) > 0 &&
		(!existed || len(kubevalidation.IsValidLabelValue(oldValue)) == 0) {
		errs = append(errs, fmt.Errorf("%s[%s] has invalid value %q: %s",
			field, key, value, strings.Join(reasons, ", ")))
	}
	if current.label && !prior.label {
		errs = append(errs, fmt.Errorf("%s[%s] collides with the owning selector", field, key))
	}
	if current.expression && !prior.expression {
		errs = append(errs, fmt.Errorf("%s[%s] collides with owning selector expression %q", field, key, key))
	}
	return errs
}

func validateSignalKey(field, key string) error {
	switch {
	case key == "":
		return fmt.Errorf("%s key must not be empty", field)
	case strings.HasPrefix(key, constants.RBGPrefix):
		return fmt.Errorf("%s[%s] uses reserved prefix %q", field, key, constants.RBGPrefix)
	case key == apps.ControllerRevisionHashLabelKey || key == apps.StatefulSetPodNameLabel:
		return fmt.Errorf("%s[%s] collides with a controller-owned label", field, key)
	}
	if reasons := kubevalidation.IsQualifiedName(key); len(reasons) > 0 {
		return fmt.Errorf("%s[%s] is not a valid Kubernetes label key: %s", field, key, strings.Join(reasons, ", "))
	}
	return nil
}

// ValidateRoleInstanceSetLifecycle strictly validates the current snapshot.
func ValidateRoleInstanceSetLifecycle(set *RoleInstanceSet) error {
	return validateSetLifecycle(nil, set)
}

func unsupportedLifecyclePattern(pattern string) bool {
	return pattern != "" && pattern != string(constants.StatefulPattern)
}

func validateSetLifecycle(old, set *RoleInstanceSet) error {
	lifecycle := set.Spec.RoleInstanceTemplate.Lifecycle
	if !HasRoleInstanceLifecycleHooks(lifecycle) {
		return nil
	}
	if old == nil || !HasRoleInstanceLifecycleHooks(old.Spec.RoleInstanceTemplate.Lifecycle) {
		old = &RoleInstanceSet{}
	}
	var errs []error
	if unsupportedLifecyclePattern(set.Annotations[constants.RoleInstancePatternKey]) &&
		!unsupportedLifecyclePattern(old.Annotations[constants.RoleInstancePatternKey]) {
		errs = append(errs, fmt.Errorf("spec.roleInstanceTemplate.lifecycle requires the native Stateful RoleInstanceSet pattern"))
	}
	if set.Spec.Lifecycle != nil && old.Spec.Lifecycle == nil {
		errs = append(errs, fmt.Errorf(
			"RoleInstanceSet.spec.roleInstanceTemplate.lifecycle and legacy spec.lifecycle cannot both be non-empty"))
	}
	if err := validateLifecycle("spec.roleInstanceTemplate.lifecycle", lifecycle, set.Spec.Selector,
		old.Spec.RoleInstanceTemplate.Lifecycle, old.Spec.Selector); err != nil {
		errs = append(errs, err)
	}
	return utilerrors.NewAggregate(errs)
}
