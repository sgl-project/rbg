/*
Copyright 2025 The RBG Authors.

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

package workloads

import (
	"context"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// metadataBackfillWouldChangeSpec reports whether the mutating defaulters would
// change the stored spec of obj, which a metadata-only patch would then persist.
func metadataBackfillWouldChangeSpec(ctx context.Context, obj client.Object) bool {
	switch typed := obj.(type) {
	case *workloadsv1alpha2.RoleBasedGroup:
		candidate := typed.DeepCopy()
		if err := (&workloadsv1alpha2.RoleBasedGroupDefaulter{}).Default(ctx, candidate); err != nil {
			return true
		}
		return !apiequality.Semantic.DeepEqual(typed.Spec, candidate.Spec)
	case *workloadsv1alpha2.RoleBasedGroupSet:
		candidate := typed.DeepCopy()
		if err := (&workloadsv1alpha2.RoleBasedGroupSetDefaulter{}).Default(ctx, candidate); err != nil {
			return true
		}
		return !apiequality.Semantic.DeepEqual(typed.Spec, candidate.Spec)
	default:
		return true
	}
}
