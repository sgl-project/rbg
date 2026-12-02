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
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/rbgs/api/workloads/constants"
)

func TestExcludedOrdinalsAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, value, pattern, backend string
		managed, internal, bad        bool
	}{
		{name: "native stateful", value: "1,3,8-10"},
		{name: "empty input"},
		{name: "normalized ranges", value: "2-4,1,2,3-8"},
		{name: "negative", value: "-1", bad: true},
		{name: "empty entry", value: "1,,2", bad: true},
		{name: "reversed", value: "3-1", bad: true},
		{name: "overflow", value: "2147483648", bad: true},
		{name: "stateless", pattern: string(constants.StatelessPattern), value: "1", bad: true},
		{name: "non RIS", backend: constants.StatefulSetWorkloadType, value: "1", bad: true},
		{name: "RBGSet child", managed: true, value: "1", bad: true},
		{name: "internal key", internal: true, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			role := patternedRole("worker")
			role.Annotations = map[string]string{constants.ExcludedOrdinalsAnnotationKey: tc.value}
			if tc.pattern != "" {
				role.Annotations[constants.RoleInstancePatternKey] = tc.pattern
			}
			if tc.backend != "" {
				role.Annotations[constants.RoleWorkloadTypeAnnotationKey] = tc.backend
			}
			if tc.internal {
				role.Annotations[constants.CommittedSkipOrdinalsAnnotationKey] = "1"
			}
			rbg := &RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "group"}, Spec: RoleBasedGroupSpec{Roles: []RoleSpec{role}}}
			if tc.managed {
				rbg.OwnerReferences = []metav1.OwnerReference{{APIVersion: GroupVersion.String(), Kind: "RoleBasedGroupSet", Name: "set"}}
			}
			validator := &RoleBasedGroupValidator{EnableDeprecatedWorkloadTypes: true, Client: fake.NewClientBuilder().Build()}
			_, err := validator.ValidateCreate(context.Background(), rbg)
			if tc.bad {
				require.True(t, apierrors.IsInvalid(err), "%v", err)
				require.Contains(t, err.Error(), "spec.roles[0].annotations")
			} else {
				require.NoError(t, err)
			}
			// A violation that already exists in the persisted object must not
			// block updates (ratchet): objects written before the check existed
			// stay fixable, and only newly introduced violations are rejected.
			_, err = validator.ValidateUpdate(context.Background(), rbg, rbg.DeepCopy())
			require.NoError(t, err, "%v", err)
			old := rbg.DeepCopy()
			delete(old.Spec.Roles[0].Annotations, constants.ExcludedOrdinalsAnnotationKey)
			delete(old.Spec.Roles[0].Annotations, constants.CommittedSkipOrdinalsAnnotationKey)
			_, err = validator.ValidateUpdate(context.Background(), old, rbg)
			if tc.bad {
				require.True(t, apierrors.IsInvalid(err), "%v", err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestExcludedOrdinalsAdmissionDeletionFlow(t *testing.T) {
	// An object persisted with violations while the webhook was unavailable must
	// stay deletable: garbage collection removes finalizers through PATCHes that
	// carry a deletionTimestamp, and spec validation must not block them.
	role := patternedRole("worker")
	role.Annotations = map[string]string{
		constants.ExcludedOrdinalsAnnotationKey:      "3-1",
		constants.CommittedSkipOrdinalsAnnotationKey: "1",
	}
	rbg := &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "group", DeletionTimestamp: ptr.To(metav1.Now())},
		Spec:       RoleBasedGroupSpec{Roles: []RoleSpec{role}},
	}
	old := rbg.DeepCopy()
	old.DeletionTimestamp = nil
	validator := &RoleBasedGroupValidator{EnableDeprecatedWorkloadTypes: true, Client: fake.NewClientBuilder().Build()}
	_, err := validator.ValidateUpdate(context.Background(), old, rbg)
	require.NoError(t, err, "%v", err)
}

func TestRBGSetExcludedOrdinalsAdmission(t *testing.T) {
	templateRole := patternedRole("worker")
	templateRole.Annotations = map[string]string{constants.ExcludedOrdinalsAnnotationKey: ""}
	rbgs := &RoleBasedGroupSet{ObjectMeta: metav1.ObjectMeta{Name: "set"}, Spec: RoleBasedGroupSetSpec{GroupTemplate: RoleBasedGroupTemplateSpec{Spec: RoleBasedGroupSpec{Roles: []RoleSpec{templateRole}}}}}
	validator := &RoleBasedGroupSetValidator{}
	_, err := validator.ValidateCreate(context.Background(), rbgs)
	require.True(t, apierrors.IsInvalid(err))
	require.Contains(t, err.Error(), "spec.groupTemplate.spec.roles[0]")
	_, err = validator.ValidateUpdate(context.Background(), rbgs, rbgs.DeepCopy())
	require.True(t, apierrors.IsInvalid(err))
	delete(rbgs.Spec.GroupTemplate.Spec.Roles[0].Annotations, constants.ExcludedOrdinalsAnnotationKey)
	_, err = validator.ValidateCreate(context.Background(), rbgs)
	require.NoError(t, err)
}

func TestExcludedOrdinalsAdmissionOwnerTransitions(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		oldManaged, oldExcluded bool
		newOwner                string
		newExcluded             bool
		value                   string
		bad                     bool
	}{
		{name: "remove owner and add exclusions", oldManaged: true, newExcluded: true, value: "1", bad: true},
		{name: "remove owner and add empty exclusions", oldManaged: true, newExcluded: true, bad: true},
		{name: "replace owner and add exclusions", oldManaged: true, newOwner: "Job", newExcluded: true, value: "1", bad: true},
		{name: "add owner and exclusions", newOwner: "RoleBasedGroupSet", newExcluded: true, value: "1", bad: true},
		// The old snapshot is validated with its own ownership: a standalone
		// object with exclusions is valid, so adding an RBGSet owner introduces
		// the placement violation and must be rejected instead of being
		// ratcheted as pre-existing.
		{name: "add owner with existing exclusions", oldExcluded: true, newOwner: "RoleBasedGroupSet", newExcluded: true, value: "1", bad: true},
		{name: "keep owner and add exclusions", oldManaged: true, newOwner: "RoleBasedGroupSet", newExcluded: true, value: "1", bad: true},
		{name: "standalone add exclusions", newExcluded: true, value: "1"},
		{name: "remove owner without exclusions", oldManaged: true},
		{name: "remove existing exclusions", oldManaged: true, oldExcluded: true, newOwner: "RoleBasedGroupSet"},
		{name: "remove owner and existing exclusions", oldManaged: true, oldExcluded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller := true
			owner := metav1.OwnerReference{APIVersion: GroupVersion.String(), Kind: "RoleBasedGroupSet", Name: "set", UID: "set-uid", Controller: &controller}
			oldRBG := &RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "group"},
				Spec:       RoleBasedGroupSpec{Roles: []RoleSpec{{Name: "worker", Annotations: map[string]string{}}}},
			}
			if tc.oldManaged {
				oldRBG.OwnerReferences = []metav1.OwnerReference{owner}
			}
			if tc.oldExcluded {
				oldRBG.Spec.Roles[0].Annotations[constants.ExcludedOrdinalsAnnotationKey] = "1"
			}
			newRBG := oldRBG.DeepCopy()
			newRBG.OwnerReferences = nil
			if tc.newOwner != "" {
				owner.Kind = tc.newOwner
				if tc.newOwner == "Job" {
					owner.APIVersion = "batch/v1"
				}
				newRBG.OwnerReferences = []metav1.OwnerReference{owner}
			}
			delete(newRBG.Spec.Roles[0].Annotations, constants.ExcludedOrdinalsAnnotationKey)
			if tc.newExcluded {
				newRBG.Spec.Roles[0].Annotations[constants.ExcludedOrdinalsAnnotationKey] = tc.value
			}
			validator := &RoleBasedGroupValidator{EnableDeprecatedWorkloadTypes: true, Client: fake.NewClientBuilder().Build()}
			_, err := validator.ValidateUpdate(context.Background(), oldRBG, newRBG)
			if !tc.bad {
				require.NoError(t, err)
				return
			}
			require.True(t, apierrors.IsInvalid(err), "%v", err)
			var status *apierrors.StatusError
			require.ErrorAs(t, err, &status)
			require.Contains(t, status.ErrStatus.Details.Causes, metav1.StatusCause{
				Type:    metav1.CauseTypeForbidden,
				Field:   "spec.roles[0].annotations[" + constants.ExcludedOrdinalsAnnotationKey + "]",
				Message: "Forbidden: not supported on RBGSet templates or RBGSet-managed RBGs",
			})
		})
	}
}

func TestRoleExcludedOrdinalsValidationIsIsolated(t *testing.T) {
	group := &RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "group"}, Spec: RoleBasedGroupSpec{Roles: []RoleSpec{
		{Name: "invalid", Annotations: map[string]string{constants.ExcludedOrdinalsAnnotationKey: "2-1"}},
		{Name: "valid", Annotations: map[string]string{constants.ExcludedOrdinalsAnnotationKey: "1"}},
	}}}
	require.Error(t, ValidateExcludedOrdinals(group))
	require.NoError(t, ValidateRoleExcludedOrdinals(group, &group.Spec.Roles[1]))
	require.ErrorContains(t, ValidateRoleExcludedOrdinals(group, &group.Spec.Roles[0]), "spec.roles[0]")
	group.OwnerReferences = []metav1.OwnerReference{{APIVersion: GroupVersion.String(), Kind: "RoleBasedGroupSet", Name: "set", UID: "set-uid"}}
	require.ErrorContains(t, ValidateRoleExcludedOrdinals(group, &group.Spec.Roles[1]), "spec.roles[1]")
}
