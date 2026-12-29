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
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// RoleInstanceSetDefaulter normalizes legacy update-strategy type values on
// RoleInstanceSet writes. Objects stored before the updateStrategy.type enum
// was introduced can carry "" or the v1alpha1 "Recreate" spelling; normalizing
// them here keeps such objects writable instead of failing schema validation.
//
// +kubebuilder:object:generate=false
type RoleInstanceSetDefaulter struct{}

var _ admission.CustomDefaulter = &RoleInstanceSetDefaulter{}

// Default implements admission.CustomDefaulter.
func (d *RoleInstanceSetDefaulter) Default(_ context.Context, obj runtime.Object) error {
	ris, ok := obj.(*RoleInstanceSet)
	if !ok {
		return fmt.Errorf("expected *RoleInstanceSet but got %T", obj)
	}
	ris.Spec.UpdateStrategy.Type = NormalizeUpdateStrategyType(ris.Spec.UpdateStrategy.Type)
	// Standalone sets have no parent to route the first hook write to
	// validation. Mutating admission runs before the validator's selector.
	if HasRoleInstanceLifecycleHooks(ris.Spec.RoleInstanceTemplate.Lifecycle) {
		if ris.Labels == nil {
			ris.Labels = make(map[string]string)
		}
		ris.Labels[constants.RoleInstanceLifecycleConfiguredLabelKey] = constants.RoleInstanceLifecycleConfiguredLabelValue
	}
	return nil
}
