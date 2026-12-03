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
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// roleWithPattern returns a RoleInstanceSet role with the given instance pattern
// annotation; an empty pattern leaves the annotation unset.
func roleWithPattern(name, pattern string) RoleSpec {
	// The role carries a deployment pattern: every role a real write stores has
	// one, and the instance-pattern annotation is what these tests vary.
	role := RoleSpec{
		Name:     name,
		Replicas: ptr.To(int32(2)),
		Pattern: Pattern{
			StandalonePattern: &StandalonePattern{
				TemplateSource: TemplateSource{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "nginx"}}},
					},
				},
			},
		},
	}
	if pattern != "" {
		role.Annotations = map[string]string{constants.RoleInstancePatternKey: pattern}
	}
	return role
}

// roleWithMalformedSelector returns a role whose workload type annotation is the
// bare "RoleInstanceSet". Admission rejects that value on new roles but keeps it
// on stored ones, and the controller runs it as RoleInstanceSet.
func roleWithMalformedSelector(name, pattern string) RoleSpec {
	role := roleWithPattern(name, pattern)
	if role.Annotations == nil {
		role.Annotations = map[string]string{}
	}
	role.Annotations[constants.RoleWorkloadTypeAnnotationKey] = "RoleInstanceSet"
	return role
}

const (
	stateful  = string(constants.StatefulPattern)
	stateless = string(constants.StatelessPattern)
)

// switchEffect is the part of the warning that names a switch between the two patterns.
func switchEffect(from, to string) string {
	return "switching the instance pattern from " + from + " to " + to + " deletes all its RoleInstances at once"
}

// repairEffect is the part of the warning that names a change from an unknown value.
func repairEffect(to string) string {
	return "switching the instance pattern from an unknown value to " + to + " can delete all its RoleInstances at once"
}

// patternChangeCases are the role updates both validators see. effect is empty
// when the update must not warn.
var patternChangeCases = []struct {
	name             string
	oldRole, newRole RoleSpec
	effect           string
}{
	{name: "unset to Stateless", oldRole: roleWithPattern("worker", ""), newRole: roleWithPattern("worker", stateless), effect: switchEffect(stateful, stateless)},
	{name: "Stateful to Stateless", oldRole: roleWithPattern("worker", stateful), newRole: roleWithPattern("worker", stateless), effect: switchEffect(stateful, stateless)},
	{name: "Stateless to Stateful", oldRole: roleWithPattern("worker", stateless), newRole: roleWithPattern("worker", stateful), effect: switchEffect(stateless, stateful)},
	{name: "Stateless to unset", oldRole: roleWithPattern("worker", stateless), newRole: roleWithPattern("worker", ""), effect: switchEffect(stateless, stateful)},
	{
		name:    "a stored malformed RoleInstanceSet selector on both sides",
		oldRole: roleWithMalformedSelector("worker", ""),
		newRole: roleWithMalformedSelector("worker", stateless),
		effect:  switchEffect(stateful, stateless),
	},
	{
		name:    "a malformed selector fixed in the same update",
		oldRole: roleWithMalformedSelector("worker", stateless),
		newRole: roleWithPattern("worker", ""),
		effect:  switchEffect(stateless, stateful),
	},
	{name: "unknown to Stateless", oldRole: roleWithPattern("worker", "stateless"), newRole: roleWithPattern("worker", stateless), effect: repairEffect(stateless)},
	{name: "unknown to unset", oldRole: roleWithPattern("worker", "stateless"), newRole: roleWithPattern("worker", ""), effect: repairEffect(stateful)},
	{name: "unset to Stateful keeps the pattern", oldRole: roleWithPattern("worker", ""), newRole: roleWithPattern("worker", stateful)},
	{name: "Stateful to unset keeps the pattern", oldRole: roleWithPattern("worker", stateful), newRole: roleWithPattern("worker", "")},
	{
		name:    "a Stateless role that only scales",
		oldRole: roleWithPattern("worker", stateless),
		newRole: func() RoleSpec { r := roleWithPattern("worker", stateless); r.Replicas = ptr.To(int32(5)); return r }(),
	},
	{
		name:    "a role migrated from a Deployment that picks Stateless",
		oldRole: roleWithWorkloadType("worker", constants.DeploymentWorkloadType),
		newRole: roleWithPattern("worker", stateless),
	},
	{name: "unset to an unknown pattern", oldRole: roleWithPattern("worker", ""), newRole: roleWithPattern("worker", "stateless")},
	{name: "one unknown pattern to another", oldRole: roleWithPattern("worker", "stateless"), newRole: roleWithPattern("worker", "STATELESS")},
}

func TestRoleBasedGroupValidator_WarnsOnRoleInstancePatternChange(t *testing.T) {
	ctx := context.Background()
	for _, tc := range patternChangeCases {
		t.Run(tc.name, func(t *testing.T) {
			v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t), EnableDeprecatedWorkloadTypes: true}
			warnings, err := v.ValidateUpdate(ctx, rbgWithRoles(tc.oldRole), rbgWithRoles(tc.newRole))
			require.NoError(t, err, "the switch is still accepted")
			if tc.effect == "" {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			assert.Equal(t,
				`spec.roles[0] (role "worker"): `+tc.effect+`, and a later release will reject it; `+
					`remove and re-add the role in separate updates instead`,
				warnings[0])
		})
	}

	t.Run("only the role that switches is named", func(t *testing.T) {
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t), EnableDeprecatedWorkloadTypes: true}
		oldRBG := rbgWithRoles(roleWithPattern("prefill", ""), roleWithPattern("decode", ""))
		newRBG := rbgWithRoles(roleWithPattern("prefill", ""), roleWithPattern("decode", stateless), roleWithPattern("router", stateless))
		warnings, err := v.ValidateUpdate(ctx, oldRBG, newRBG)
		require.NoError(t, err)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], `spec.roles[1] (role "decode")`)
	})

	t.Run("a deleting group is not warned about", func(t *testing.T) {
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t), EnableDeprecatedWorkloadTypes: true}
		oldRBG := rbgWithRoles(roleWithPattern("worker", ""))
		newRBG := rbgWithRoles(roleWithPattern("worker", stateless))
		newRBG.DeletionTimestamp = ptr.To(metav1.Now())
		warnings, err := v.ValidateUpdate(ctx, oldRBG, newRBG)
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})

	t.Run("the warning comes with a rejection of the same update", func(t *testing.T) {
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t), EnableDeprecatedWorkloadTypes: true}
		oldRBG := rbgWithRoles(roleWithPattern("worker", ""))
		newRBG := rbgWithRoles(roleWithPattern("worker", stateless))
		newRBG.Spec.Roles[0].Dependencies = []string{"ghost"}
		warnings, err := v.ValidateUpdate(ctx, oldRBG, newRBG)
		require.Error(t, err)
		assert.Len(t, warnings, 1)
	})
}

func TestRoleBasedGroupSetValidator_WarnsOnRoleInstancePatternChange(t *testing.T) {
	ctx := context.Background()
	for _, tc := range patternChangeCases {
		t.Run(tc.name, func(t *testing.T) {
			v := &RoleBasedGroupSetValidator{EnableDeprecatedWorkloadTypes: true}
			warnings, err := v.ValidateUpdate(ctx, rbgSetWithRoles(tc.oldRole), rbgSetWithRoles(tc.newRole))
			require.NoError(t, err, "the switch is still accepted")
			if tc.effect == "" {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			assert.Equal(t,
				`spec.groupTemplate.spec.roles[0] (role "worker"): `+tc.effect+` in each child; `+
					`remove and re-add the role in separate updates instead`,
				warnings[0])
		})
	}

	// rbgSetWithRoles has no rollout strategy, so the cases above use the legacy
	// path, which updates every child in place.
	for _, tc := range []struct {
		name     string
		strategy GroupUpdateStrategyType
		warns    bool
	}{
		{name: "empty type", strategy: "", warns: true},
		{name: "InPlaceUpdate", strategy: InPlaceUpdateStrategyType, warns: true},
		{name: "Recreate", strategy: RecreateStrategyType, warns: false},
	} {
		t.Run("rollout strategy "+tc.name, func(t *testing.T) {
			v := &RoleBasedGroupSetValidator{EnableDeprecatedWorkloadTypes: true}
			oldRBGS := rbgSetWithRoles(roleWithPattern("worker", ""))
			newRBGS := rbgSetWithRoles(roleWithPattern("worker", stateless))
			newRBGS.Spec.RolloutStrategy = &GroupSetRolloutStrategy{Type: tc.strategy}
			warnings, err := v.ValidateUpdate(ctx, oldRBGS, newRBGS)
			require.NoError(t, err)
			if tc.warns {
				assert.Len(t, warnings, 1)
			} else {
				assert.Empty(t, warnings, "a Recreate set rebuilds the child anyway")
			}
		})
	}

	t.Run("a deleting set is not warned about", func(t *testing.T) {
		v := &RoleBasedGroupSetValidator{EnableDeprecatedWorkloadTypes: true}
		oldRBGS := rbgSetWithRoles(roleWithPattern("worker", ""))
		newRBGS := rbgSetWithRoles(roleWithPattern("worker", stateless))
		newRBGS.DeletionTimestamp = ptr.To(metav1.Now())
		warnings, err := v.ValidateUpdate(ctx, oldRBGS, newRBGS)
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})
}

// TestRoleInstancePatternChangeWarnings_FitTheWarningLimit checks every warning
// variant against the 256 characters past which the API server may cut a warning,
// with a 32-character role name at a two-digit index.
func TestRoleInstancePatternChangeWarnings_FitTheWarningLimit(t *testing.T) {
	ctx := context.Background()
	const name = "prefill-decode-worker-gpu-pool-a"
	require.Len(t, name, 32)
	// rolesWith puts the role at index 10, after ten roles that keep their pattern.
	rolesWith := func(role RoleSpec) []RoleSpec {
		roles := make([]RoleSpec, 0, 11)
		for i := range 10 {
			roles = append(roles, roleWithPattern(fmt.Sprintf("r%d", i), ""))
		}
		return append(roles, role)
	}
	for _, tc := range []struct{ name, from, to string }{
		{name: "Stateful to Stateless", from: stateful, to: stateless},
		{name: "Stateless to Stateful", from: stateless, to: stateful},
		{name: "unknown to Stateless", from: "stateless", to: stateless},
		{name: "unknown to Stateful", from: "stateless", to: stateful},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRoles, newRoles := rolesWith(roleWithPattern(name, tc.from)), rolesWith(roleWithPattern(name, tc.to))

			v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t), EnableDeprecatedWorkloadTypes: true}
			warnings, err := v.ValidateUpdate(ctx, rbgWithRoles(oldRoles...), rbgWithRoles(newRoles...))
			require.NoError(t, err)
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], `spec.roles[10] (role "`+name+`")`)
			assert.LessOrEqual(t, utf8.RuneCountInString(warnings[0]), 256, warnings[0])

			sv := &RoleBasedGroupSetValidator{EnableDeprecatedWorkloadTypes: true}
			warnings, err = sv.ValidateUpdate(ctx, rbgSetWithRoles(oldRoles...), rbgSetWithRoles(newRoles...))
			require.NoError(t, err)
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], `spec.groupTemplate.spec.roles[10] (role "`+name+`")`)
			assert.LessOrEqual(t, utf8.RuneCountInString(warnings[0]), 256, warnings[0])
		})
	}
}

// TestRoleInstancePatternChangeWarnings_CutLongRoleNames checks that a role name,
// which has no length limit, can't push a warning past the 256 characters where
// the API server may cut it: the name is cut and ends in "...", and the warning
// still ends with the switch steps.
func TestRoleInstancePatternChangeWarnings_CutLongRoleNames(t *testing.T) {
	ctx := context.Background()
	// rolesWith puts the role at index, after roles that keep their pattern.
	rolesWith := func(index int, role RoleSpec) []RoleSpec {
		roles := make([]RoleSpec, 0, index+1)
		for i := range index {
			roles = append(roles, roleWithPattern(fmt.Sprintf("r%d", i), ""))
		}
		return append(roles, role)
	}
	for _, role := range []struct {
		desc, name string
		index      int
	}{
		{desc: "63-character name", name: strings.Repeat("a", 63), index: 10},
		{desc: "300-character name at a three-digit index", name: strings.Repeat("prefill-decode-", 20), index: 100},
		{desc: "multi-byte name", name: strings.Repeat("ü", 100), index: 10},
		{desc: "name that quoting escapes", name: strings.Repeat("\x00", 100), index: 10},
	} {
		for _, change := range []struct{ desc, from, to string }{
			{desc: "Stateful to Stateless", from: stateful, to: stateless},
			{desc: "Stateless to Stateful", from: stateless, to: stateful},
			{desc: "unknown to Stateless", from: "stateless", to: stateless},
			{desc: "unknown to Stateful", from: "stateless", to: stateful},
		} {
			t.Run(role.desc+", "+change.desc, func(t *testing.T) {
				oldRoles := rolesWith(role.index, roleWithPattern(role.name, change.from))
				newRoles := rolesWith(role.index, roleWithPattern(role.name, change.to))
				check := func(t *testing.T, field, warning string) {
					t.Helper()
					assert.LessOrEqual(t, utf8.RuneCountInString(warning), 256, warning)
					assert.True(t, strings.HasPrefix(warning, fmt.Sprintf(`%s[%d] (role "`, field, role.index)), warning)
					assert.Contains(t, warning, `...")`)
					assert.True(t, strings.HasSuffix(warning, "; "+roleInstancePatternSwitchSteps), warning)
					assert.True(t, utf8.ValidString(warning), warning)
				}

				v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t)}
				warnings, err := v.ValidateUpdate(ctx, rbgWithRoles(oldRoles...), rbgWithRoles(newRoles...))
				require.NoError(t, err)
				require.Len(t, warnings, 1)
				check(t, "spec.roles", warnings[0])

				sv := &RoleBasedGroupSetValidator{}
				warnings, err = sv.ValidateUpdate(ctx, rbgSetWithRoles(oldRoles...), rbgSetWithRoles(newRoles...))
				require.NoError(t, err)
				require.Len(t, warnings, 1)
				check(t, "spec.groupTemplate.spec.roles", warnings[0])
			})
		}
	}
}
