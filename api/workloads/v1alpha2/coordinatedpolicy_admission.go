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

	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// CoordinatedPolicyValidator implements admission.CustomValidator for CoordinatedPolicy.
// Wired into the manager by SetupWebhookWithManager.
//
// +kubebuilder:object:generate=false
type CoordinatedPolicyValidator struct {
	// PerRoleGangMinimumsSupported reports whether the configured scheduler can honor
	// scheduling.gang.minReplicas. Only Volcano implements the PodGroup subGroupPolicy
	// field that per-role minimums are built on.
	PerRoleGangMinimumsSupported bool
}

var _ admission.CustomValidator = &CoordinatedPolicyValidator{}

// ValidateCreate validates a CoordinatedPolicy on creation.
func (v *CoordinatedPolicyValidator) ValidateCreate(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	return nil, v.validate(obj)
}

// ValidateUpdate validates a CoordinatedPolicy on update.
//
// Only violations the update newly introduces are rejected. A policy that already
// stores a value this webhook now rejects, such as an absolute scaling maxSkew
// written before the scaling check existed, stays updatable: metadata-only changes
// and repairs are admitted instead of being blocked by the stored violation. Create
// keeps rejecting every violation.
//
// A violation is keyed by its message, which starts with a field path built from the
// rule's name: spec.policies is a list-map keyed by name, so a rule keeps its key
// when another rule is deleted or reordered, and the message carries only the
// violation itself rather than incidental context such as the rule's roles slice.
// Both objects are validated by this binary in the same request, so rewording a
// message in a release changes the old and the new keys together and cannot make a
// stored violation look newly introduced.
//
// The name is part of the key, so a rule renamed in an update is compared against a
// key that is not stored and its violation is reported again. That is deliberate:
// keying by the violation alone would let a duplicate rule re-introduce the same
// violation.
func (v *CoordinatedPolicyValidator) ValidateUpdate(_ context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldPolicy, ok := oldObj.(*CoordinatedPolicy)
	if !ok {
		return nil, fmt.Errorf("expected *CoordinatedPolicy but got %T", oldObj)
	}
	newPolicy, ok := newObj.(*CoordinatedPolicy)
	if !ok {
		return nil, fmt.Errorf("expected *CoordinatedPolicy but got %T", newObj)
	}
	klog.V(4).InfoS("validating CoordinatedPolicy on update", "name", newPolicy.Name, "namespace", newPolicy.Namespace)

	newErr := v.validate(newPolicy)
	if newErr == nil {
		return nil, nil
	}

	oldViolation := make(map[string]bool)
	for _, key := range violationKeys(v.validate(oldPolicy)) {
		oldViolation[key] = true
	}

	// Ratchet per violation rather than per aggregate entry. The scaling check
	// returns a nested aggregate, so ratcheting its entry would return the whole
	// scaling aggregate whenever one leaf is new, and the error would then also
	// report the stored violation the update is allowed to keep.
	var introduced []error
	for _, single := range violationLeaves(newErr) {
		if ratchetError(single, oldViolation) != nil {
			introduced = append(introduced, single)
		}
	}

	// A single validation error is returned as-is rather than as a one-element
	// aggregate, so the message a user sees is the violation itself.
	if len(introduced) == 1 {
		return nil, introduced[0]
	}
	return nil, utilerrors.NewAggregate(introduced)
}

// ValidateDelete just implements admission.CustomValidator. This verb is currently no-op.
func (v *CoordinatedPolicyValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

func (v *CoordinatedPolicyValidator) validate(obj runtime.Object) error {
	policy, ok := obj.(*CoordinatedPolicy)
	if !ok {
		return fmt.Errorf("expected *CoordinatedPolicy but got %T", obj)
	}
	klog.V(4).InfoS("validating CoordinatedPolicy", "name", policy.Name, "namespace", policy.Namespace)

	return utilerrors.NewAggregate([]error{
		ValidateCoordinatedPolicyGang(policy, v.PerRoleGangMinimumsSupported),
		ValidateCoordinatedPolicyScaling(policy),
		ValidateCoordinatedPolicyRollingUpdate(policy),
	})
}
