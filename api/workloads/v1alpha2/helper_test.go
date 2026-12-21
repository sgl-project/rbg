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
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/rbgs/api/workloads/constants"
)

func TestSetHasScalingAdapterLabel(t *testing.T) {
	const key = "rbg.workloads.x-k8s.io/has-scaling-adapter"
	rbg := &RoleBasedGroup{}
	SetHasScalingAdapterLabel(rbg)
	assert.Nil(t, rbg.Labels)
	rbg.Spec.Roles = []RoleSpec{{Name: "disabled"}, {Name: "enabled", ScalingAdapter: &ScalingAdapter{Enable: true}}}
	before := rbg.Spec.DeepCopy()
	SetHasScalingAdapterLabel(rbg)
	assert.Equal(t, map[string]string{key: "true"}, rbg.Labels)
	assert.Equal(t, *before, rbg.Spec)
	assert.NotContains(t, rbg.GetCommonLabelsFromRole(&rbg.Spec.Roles[1]), key)
	SetHasScalingAdapterLabel(rbg)
	assert.Equal(t, map[string]string{key: "true"}, rbg.Labels, "an enabled role keeps the label")
	rbg.Labels["example.com/owner"] = "team"
	rbg.Spec.Roles[1].ScalingAdapter.Enable = false
	SetHasScalingAdapterLabel(rbg)
	assert.Equal(t, map[string]string{"example.com/owner": "team"}, rbg.Labels)
	SetHasScalingAdapterLabel(rbg)
	assert.Equal(t, map[string]string{"example.com/owner": "team"}, rbg.Labels, "a disabled role keeps the label absent")
}

// TestRoleSpec_GetResolvedTemplate tests the GetResolvedTemplate method
// which resolves base templates for both templateRef and inline template modes.
func TestRoleSpec_GetResolvedTemplate(t *testing.T) {
	// Create a base RoleTemplate
	baseTemplate := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "nginx",
					Image: "nginx:latest",
					Env: []corev1.EnvVar{
						{Name: "BASE_ENV", Value: "base_value"},
					},
				},
			},
		},
	}

	// Create template patch
	patchData := map[string]interface{}{
		"spec": map[string]interface{}{
			"containers": []map[string]interface{}{
				{
					"name": "nginx",
					"env": []map[string]string{
						{"name": "PATCHED_ENV", "value": "patched_value"},
					},
				},
			},
		},
	}
	patchBytes, _ := json.Marshal(patchData)
	templatePatch := &runtime.RawExtension{Raw: patchBytes}

	emptyPatch := &runtime.RawExtension{Raw: []byte("{}")}

	tests := []struct {
		name           string
		useTemplateRef bool
		templatePatch  *runtime.RawExtension
		expectError    bool
		errorMsg       string
		verifyEnv      func(t *testing.T, envs []corev1.EnvVar)
	}{
		{
			name:           "inline template mode",
			useTemplateRef: false,
			expectError:    false,
			verifyEnv: func(t *testing.T, envs []corev1.EnvVar) {
				assert.Len(t, envs, 1)
				assert.Equal(t, "BASE_ENV", envs[0].Name)
			},
		},
		{
			name:           "templateRef mode with patch",
			useTemplateRef: true,
			templatePatch:  templatePatch,
			expectError:    false,
			verifyEnv: func(t *testing.T, envs []corev1.EnvVar) {
				// Strategic merge patch merges env vars by name
				assert.Len(t, envs, 2)
				// Order may vary based on patch application
				envNames := make([]string, len(envs))
				for i, env := range envs {
					envNames[i] = env.Name
				}
				assert.Contains(t, envNames, "BASE_ENV")
				assert.Contains(t, envNames, "PATCHED_ENV")
			},
		},
		{
			name:           "templateRef mode with empty patch",
			useTemplateRef: true,
			templatePatch:  emptyPatch,
			expectError:    false,
			verifyEnv: func(t *testing.T, envs []corev1.EnvVar) {
				// Should only have base env
				assert.Len(t, envs, 1)
				assert.Equal(t, "BASE_ENV", envs[0].Name)
			},
		},
		{
			name:           "templateRef mode with nil patch",
			useTemplateRef: true,
			templatePatch:  nil,
			expectError:    false,
			verifyEnv: func(t *testing.T, envs []corev1.EnvVar) {
				// Should only have base env (no patch applied)
				assert.Len(t, envs, 1)
				assert.Equal(t, "BASE_ENV", envs[0].Name)
			},
		},
		{
			name:           "templateRef mode with non-existent template",
			useTemplateRef: true,
			templatePatch:  templatePatch,
			expectError:    true,
			errorMsg:       "not found in spec.roleTemplates",
			verifyEnv:      nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Build role
			role := &RoleSpec{
				Name:     "test-role",
				Replicas: ptr.To(int32(1)),
			}

			// Build RBG
			rbg := &RoleBasedGroup{
				Spec: RoleBasedGroupSpec{
					RoleTemplates: []RoleTemplate{
						{
							Name:     "test-template",
							Template: baseTemplate,
						},
					},
				},
			}

			if tt.useTemplateRef {
				templateRefName := "test-template"
				if tt.expectError {
					templateRefName = "non-existent-template"
				}
				role.Pattern = Pattern{
					StandalonePattern: &StandalonePattern{
						TemplateSource: TemplateSource{
							TemplateRef: &TemplateRef{
								Name:  templateRefName,
								Patch: tt.templatePatch,
							},
						},
					},
				}
			} else {
				inlineTemplate := baseTemplate.DeepCopy()
				role.Pattern = Pattern{
					StandalonePattern: &StandalonePattern{
						TemplateSource: TemplateSource{
							Template: inlineTemplate,
						},
					},
				}
			}

			// Call GetResolvedTemplate
			result, err := role.GetResolvedTemplate(rbg)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
				return
			}

			assert.NoError(t, err)
			assert.NotNil(t, result)

			// Verify the result is a deep copy (not the same pointer)
			if tt.useTemplateRef {
				assert.NotSame(t, &baseTemplate, &result)
			}

			// Verify env vars
			if tt.verifyEnv != nil {
				tt.verifyEnv(t, result.Spec.Containers[0].Env)
			}
		})
	}
}

// TestRoleSpec_GetResolvedTemplate_DeepCopyIsolation verifies that
// GetResolvedTemplate returns a deep copy that doesn't affect the source.
func TestRoleSpec_GetResolvedTemplate_DeepCopyIsolation(t *testing.T) {
	// Create a base RoleTemplate
	baseTemplate := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "nginx",
					Image: "nginx:latest",
					Env: []corev1.EnvVar{
						{Name: "ORIGINAL", Value: "value"},
					},
				},
			},
		},
	}

	roleTemplate := RoleTemplate{
		Name:     "isolation-test",
		Template: baseTemplate,
	}

	role := &RoleSpec{
		Name:     "test-role",
		Replicas: ptr.To(int32(1)),
		Pattern: Pattern{
			StandalonePattern: &StandalonePattern{
				TemplateSource: TemplateSource{
					TemplateRef: &TemplateRef{
						Name:  "isolation-test",
						Patch: &runtime.RawExtension{Raw: []byte("{}")},
					},
				},
			},
		},
	}

	rbg := &RoleBasedGroup{
		Spec: RoleBasedGroupSpec{
			RoleTemplates: []RoleTemplate{roleTemplate},
		},
	}

	// Get resolved template
	result, err := role.GetResolvedTemplate(rbg)
	assert.NoError(t, err)

	// Mutate the result
	result.Spec.Containers[0].Env = append(result.Spec.Containers[0].Env, corev1.EnvVar{
		Name:  "MUTATED",
		Value: "mutated_value",
	})

	// Verify the original RoleTemplate was not affected
	assert.Len(t, rbg.Spec.RoleTemplates[0].Template.Spec.Containers[0].Env, 1)
	assert.Equal(t, "ORIGINAL", rbg.Spec.RoleTemplates[0].Template.Spec.Containers[0].Env[0].Name)
}

// TestRoleSpec_GetResolvedTemplate_NoTemplateError tests that
// GetResolvedTemplate returns an error when no template is set.
func TestRoleSpec_GetResolvedTemplate_NoTemplateError(t *testing.T) {
	role := &RoleSpec{
		Name:     "test-role",
		Replicas: ptr.To(int32(1)),
		// No template set
	}

	rbg := &RoleBasedGroup{}

	_, err := role.GetResolvedTemplate(rbg)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "has no template or templateRef set")
}

// Test_applyStrategicMergePatch tests the applyStrategicMergePatch helper function.
func Test_applyStrategicMergePatch(t *testing.T) {
	base := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "nginx",
					Image: "nginx:latest",
					Env: []corev1.EnvVar{
						{Name: "EXISTING", Value: "existing_value"},
					},
				},
			},
		},
	}

	patchData := map[string]interface{}{
		"spec": map[string]interface{}{
			"containers": []map[string]interface{}{
				{
					"name": "nginx",
					"env": []map[string]string{
						{"name": "NEW", "value": "new_value"},
					},
				},
			},
		},
	}
	patchBytes, _ := json.Marshal(patchData)

	tests := []struct {
		name        string
		patch       *runtime.RawExtension
		expectError bool
		verifyEnv   func(t *testing.T, envs []corev1.EnvVar)
	}{
		{
			name:        "nil patch",
			patch:       nil,
			expectError: false,
			verifyEnv: func(t *testing.T, envs []corev1.EnvVar) {
				assert.Len(t, envs, 1)
				assert.Equal(t, "EXISTING", envs[0].Name)
			},
		},
		{
			name:        "empty patch",
			patch:       &runtime.RawExtension{Raw: []byte("{}")},
			expectError: false,
			verifyEnv: func(t *testing.T, envs []corev1.EnvVar) {
				assert.Len(t, envs, 1)
				assert.Equal(t, "EXISTING", envs[0].Name)
			},
		},
		{
			name:        "valid patch",
			patch:       &runtime.RawExtension{Raw: patchBytes},
			expectError: false,
			verifyEnv: func(t *testing.T, envs []corev1.EnvVar) {
				// Strategic merge patch merges env vars by name
				assert.Len(t, envs, 2)
				// Order may vary based on patch application
				envNames := make([]string, len(envs))
				for i, env := range envs {
					envNames[i] = env.Name
				}
				assert.Contains(t, envNames, "EXISTING")
				assert.Contains(t, envNames, "NEW")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := applyStrategicMergePatch(base, tt.patch)

			if tt.expectError {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			// Verify result is a deep copy
			assert.NotSame(t, &base, &result)

			if tt.verifyEnv != nil {
				tt.verifyEnv(t, result.Spec.Containers[0].Env)
			}
		})
	}
}

// TestRoleSpec_GetWorkloadType tests the GetWorkloadType method
// which returns the workload type from annotation or defaults to RoleInstanceSet.
func TestRoleSpec_GetWorkloadType(t *testing.T) {
	tests := []struct {
		name         string
		annotations  map[string]string
		expectedType string
	}{
		{
			name:         "no annotation - defaults to RoleInstanceSet",
			annotations:  nil,
			expectedType: constants.RoleInstanceSetWorkloadType,
		},
		{
			name:         "empty annotations - defaults to RoleInstanceSet",
			annotations:  map[string]string{},
			expectedType: constants.RoleInstanceSetWorkloadType,
		},
		{
			name: "annotation set to StatefulSet",
			annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: "apps/v1/StatefulSet",
			},
			expectedType: "apps/v1/StatefulSet",
		},
		{
			name: "annotation set to Deployment",
			annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: "apps/v1/Deployment",
			},
			expectedType: "apps/v1/Deployment",
		},
		{
			name: "annotation set to LeaderWorkerSet",
			annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: "leaderworkerset.x-k8s.io/v1/LeaderWorkerSet",
			},
			expectedType: "leaderworkerset.x-k8s.io/v1/LeaderWorkerSet",
		},
		{
			name: "annotation set to RoleInstanceSet",
			annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: "workloads.x-k8s.io/v1alpha2/RoleInstanceSet",
			},
			expectedType: "workloads.x-k8s.io/v1alpha2/RoleInstanceSet",
		},
		{
			name: "other annotation present but not workload type - defaults to RoleInstanceSet",
			annotations: map[string]string{
				"other-annotation": "some-value",
			},
			expectedType: constants.RoleInstanceSetWorkloadType,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			role := &RoleSpec{
				Name:        "test-role",
				Annotations: tt.annotations,
			}

			result := role.GetWorkloadType()
			assert.Equal(t, tt.expectedType, result)
		})
	}
}

// TestRoleSpec_GetWorkloadSpec tests the GetWorkloadSpec method
// which parses the workload type annotation and returns WorkloadSpec.
func TestRoleSpec_GetWorkloadSpec(t *testing.T) {
	tests := []struct {
		name               string
		annotations        map[string]string
		expectedAPIVersion string
		expectedKind       string
	}{
		{
			name:               "no annotation - defaults to RoleInstanceSet",
			annotations:        nil,
			expectedAPIVersion: "workloads.x-k8s.io/v1alpha2",
			expectedKind:       "RoleInstanceSet",
		},
		{
			name: "annotation set to StatefulSet",
			annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: "apps/v1/StatefulSet",
			},
			expectedAPIVersion: "apps/v1",
			expectedKind:       "StatefulSet",
		},
		{
			name: "annotation set to Deployment",
			annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: "apps/v1/Deployment",
			},
			expectedAPIVersion: "apps/v1",
			expectedKind:       "Deployment",
		},
		{
			name: "annotation set to LeaderWorkerSet",
			annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: "leaderworkerset.x-k8s.io/v1/LeaderWorkerSet",
			},
			expectedAPIVersion: "leaderworkerset.x-k8s.io/v1",
			expectedKind:       "LeaderWorkerSet",
		},
		{
			name: "annotation set to RoleInstanceSet",
			annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: "workloads.x-k8s.io/v1alpha2/RoleInstanceSet",
			},
			expectedAPIVersion: "workloads.x-k8s.io/v1alpha2",
			expectedKind:       "RoleInstanceSet",
		},
		{
			name: "malformed annotation without slash - returns an empty workload spec",
			annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: "malformed-value",
			},
			expectedAPIVersion: "",
			expectedKind:       "",
		},
		{
			name: "empty annotation value - returns RoleInstanceSet defaults",
			annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: "",
			},
			expectedAPIVersion: "workloads.x-k8s.io/v1alpha2",
			expectedKind:       "RoleInstanceSet",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			role := &RoleSpec{
				Name:        "test-role",
				Annotations: tt.annotations,
			}

			result := role.GetWorkloadSpec()
			assert.Equal(t, tt.expectedAPIVersion, result.APIVersion)
			assert.Equal(t, tt.expectedKind, result.Kind)
		})
	}
}

// TestRoleSpec_GetSharedServiceSelection tests the GetSharedServiceSelection method, which
// resolves the effective policy: All without leaderWorkerPattern, LeaderOnly for an unset
// field on a leader-worker role, and the stored value whenever it is set.
func TestRoleSpec_GetSharedServiceSelection(t *testing.T) {
	lwpRole := func(policy *SharedServiceSelectionPolicy, workloadType string) *RoleSpec {
		role := &RoleSpec{
			Name: "role",
			Pattern: Pattern{
				LeaderWorkerPattern: &LeaderWorkerPattern{
					Size:                   ptr.To(int32(2)),
					SharedServiceSelection: policy,
				},
			},
		}
		if workloadType != "" {
			role.Annotations = map[string]string{constants.RoleWorkloadTypeAnnotationKey: workloadType}
		}
		return role
	}

	tests := []struct {
		name     string
		role     *RoleSpec
		expected SharedServiceSelectionPolicy
	}{
		{
			name:     "nil role falls back to All",
			role:     nil,
			expected: SharedServiceSelectionAll,
		},
		{
			name:     "role without leaderWorkerPattern falls back to All",
			role:     &RoleSpec{Name: "role"},
			expected: SharedServiceSelectionAll,
		},
		{
			name:     "unset policy on an implicit RoleInstanceSet role falls back to LeaderOnly",
			role:     lwpRole(nil, ""),
			expected: SharedServiceSelectionLeaderOnly,
		},
		{
			name:     "unset policy on an explicit RoleInstanceSet role falls back to LeaderOnly",
			role:     lwpRole(nil, constants.RoleInstanceSetWorkloadType),
			expected: SharedServiceSelectionLeaderOnly,
		},

		{
			name:     "explicit All is honored",
			role:     lwpRole(ptr.To(SharedServiceSelectionAll), ""),
			expected: SharedServiceSelectionAll,
		},
		{
			name:     "explicit LeaderOnly is honored",
			role:     lwpRole(ptr.To(SharedServiceSelectionLeaderOnly), ""),
			expected: SharedServiceSelectionLeaderOnly,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.role.GetSharedServiceSelection())
		})
	}
}

func TestValidateRollingUpdate_AllowsReplicasZero(t *testing.T) {
	rbg := &RoleBasedGroup{
		Spec: RoleBasedGroupSpec{
			Roles: []RoleSpec{
				{
					Name:     "worker",
					Replicas: ptr.To[int32](0),
					RolloutStrategy: &RolloutStrategy{
						Type: RollingUpdateStrategyType,
						RollingUpdate: &RollingUpdate{
							Partition: ptr.To(intstr.FromInt32(0)),
						},
					},
				},
			},
		},
	}

	assert.NoError(t, ValidateRollingUpdate(rbg))
}

func TestValidateRollingUpdate_PartitionBelowReplicas(t *testing.T) {
	tests := []struct {
		name      string
		replicas  int32
		partition intstr.IntOrString
		wantErr   string
	}{
		{
			name:      "largest_accepted_percentage",
			replicas:  3,
			partition: intstr.FromString("66%"),
		},
		{
			name:      "percentage_rounding_up_to_replicas",
			replicas:  3,
			partition: intstr.FromString("67%"),
			wantErr: `spec.roles[0].rolloutStrategy.rollingUpdate.partition: "67%" of 3 replicas rounds up to 3, ` +
				`which must be less than replicas 3; use at most 66% or an absolute partition below 3, ` +
				`or set paused: true to hold the whole rollout`,
		},
		{
			name:      "full_percentage",
			replicas:  4,
			partition: intstr.FromString("100%"),
			wantErr: `spec.roles[0].rolloutStrategy.rollingUpdate.partition: "100%" of 4 replicas rounds up to 4, ` +
				`which must be less than replicas 4; use at most 75% or an absolute partition below 4, ` +
				`or set paused: true to hold the whole rollout`,
		},
		{
			name:      "percentage_of_one_replica",
			replicas:  1,
			partition: intstr.FromString("1%"),
			wantErr: `spec.roles[0].rolloutStrategy.rollingUpdate.partition: "1%" of 1 replicas rounds up to 1, ` +
				`which must be less than replicas 1; use at most 0% or an absolute partition below 1, ` +
				`or set paused: true to hold the whole rollout`,
		},
		{
			name:      "absolute_partition_equal_to_replicas",
			replicas:  3,
			partition: intstr.FromInt32(3),
			wantErr: "spec.roles[0].rolloutStrategy.rollingUpdate.partition: 3 must be less than replicas 3; " +
				"set paused: true to hold the whole rollout",
		},
		{
			// The shared parser clamps a negative value to zero, so a negative partition used to be
			// admitted and then read as "release everything". The coordination refuses it while
			// deriving a rule and holds the rollout with a warning, which is a reachable warning path
			// that admission is the right place to close.
			name:      "negative_absolute_partition",
			replicas:  4,
			partition: intstr.FromInt32(-1),
			wantErr:   `spec.roles[name="worker"].rolloutStrategy.rollingUpdate.partition: must not be negative, got "-1"`,
		},
		{
			name:      "negative_percentage_partition",
			replicas:  4,
			partition: intstr.FromString("-10%"),
			wantErr:   `spec.roles[name="worker"].rolloutStrategy.rollingUpdate.partition: must not be negative, got "-10%"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rbg := &RoleBasedGroup{
				Spec: RoleBasedGroupSpec{
					Roles: []RoleSpec{
						{
							Name:     "worker",
							Replicas: ptr.To(tt.replicas),
							RolloutStrategy: &RolloutStrategy{
								Type:          RollingUpdateStrategyType,
								RollingUpdate: &RollingUpdate{Partition: ptr.To(tt.partition)},
							},
						},
					},
				},
			}

			err := ValidateRollingUpdate(rbg)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestValidateRollingUpdate_MaxUnavailablePercentage(t *testing.T) {
	const bothZero = "spec.roles[0].rolloutStrategy.rollingUpdate: maxSurge and maxUnavailable cannot both be 0"

	tests := []struct {
		name           string
		workloadType   string
		pattern        constants.InstancePatternType
		replicas       int32
		maxSurge       *intstr.IntOrString
		maxUnavailable intstr.IntOrString
		wantErr        string
	}{
		{
			name:           "percentage_below_one_replica_without_surge",
			replicas:       3,
			maxSurge:       ptr.To(intstr.FromInt32(0)),
			maxUnavailable: intstr.FromString("30%"),
		},
		{
			name:           "percentage_below_one_replica_with_surge_unset",
			replicas:       3,
			maxUnavailable: intstr.FromString("30%"),
		},
		{
			name:           "one_percent_of_one_replica_without_surge",
			replicas:       1,
			maxSurge:       ptr.To(intstr.FromString("0%")),
			maxUnavailable: intstr.FromString("1%"),
		},
		{
			name:           "explicit_role_instance_set_type",
			workloadType:   constants.RoleInstanceSetWorkloadType,
			replicas:       3,
			maxUnavailable: intstr.FromString("30%"),
		},
		{
			name:           "stored_type_the_controller_runs_as_role_instance_set",
			workloadType:   "RoleInstanceSet",
			replicas:       3,
			maxUnavailable: intstr.FromString("30%"),
		},
		{
			name:           "stateless_role_instance_set",
			pattern:        constants.StatelessPattern,
			replicas:       3,
			maxUnavailable: intstr.FromString("30%"),
		},
		{
			name:           "zero_percent_without_surge",
			replicas:       3,
			maxSurge:       ptr.To(intstr.FromInt32(0)),
			maxUnavailable: intstr.FromString("0%"),
			wantErr:        bothZero,
		},
		{
			name:           "absolute_zero_without_surge",
			replicas:       3,
			maxSurge:       ptr.To(intstr.FromInt32(0)),
			maxUnavailable: intstr.FromInt32(0),
			wantErr:        bothZero,
		},
		{
			name:           "percentage_below_one_replica_with_surge",
			replicas:       3,
			maxSurge:       ptr.To(intstr.FromInt32(1)),
			maxUnavailable: intstr.FromString("30%"),
		},
		{
			name:           "invalid_percentage",
			replicas:       3,
			maxUnavailable: intstr.FromString("thirty"),
			wantErr:        `spec.roles[0].rolloutStrategy.rollingUpdate.maxUnavailable: invalid value "thirty"`,
		},
		{
			name:           "negative_percentage",
			replicas:       3,
			maxUnavailable: intstr.FromString("-30%"),
			wantErr:        `spec.roles[0].rolloutStrategy.rollingUpdate.maxUnavailable: invalid value "-30%"`,
		},
		{
			name:           "negative_number",
			replicas:       3,
			maxUnavailable: intstr.FromInt32(-1),
			wantErr:        `spec.roles[0].rolloutStrategy.rollingUpdate.maxUnavailable: invalid value "-1"`,
		},
		{
			name:           "negative_surge",
			replicas:       3,
			maxSurge:       ptr.To(intstr.FromString("-30%")),
			maxUnavailable: intstr.FromInt32(1),
			wantErr:        `spec.roles[0].rolloutStrategy.rollingUpdate.maxSurge: invalid value "-30%"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			role := roleWithWorkloadType("worker", tt.workloadType)
			if tt.pattern != "" {
				role.Annotations = map[string]string{constants.RoleInstancePatternKey: string(tt.pattern)}
			}
			role.Replicas = ptr.To(tt.replicas)
			role.RolloutStrategy = &RolloutStrategy{
				Type: RollingUpdateStrategyType,
				RollingUpdate: &RollingUpdate{
					MaxSurge:       tt.maxSurge,
					MaxUnavailable: ptr.To(tt.maxUnavailable),
				},
			}

			err := ValidateRollingUpdate(rbgWithRoles(role))
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestRoleBasedGroupValidator_PercentageMaxUnavailable(t *testing.T) {
	const bothZero = "maxSurge and maxUnavailable cannot both be 0"

	makeRBG := func(workloadType string, replicas int32, maxUnavailable string) *RoleBasedGroup {
		role := roleWithWorkloadType("engine", workloadType)
		role.Replicas = ptr.To(replicas)
		role.RolloutStrategy = &RolloutStrategy{
			Type: RollingUpdateStrategyType,
			RollingUpdate: &RollingUpdate{
				MaxSurge:       ptr.To(intstr.FromInt32(0)),
				MaxUnavailable: ptr.To(intstr.FromString(maxUnavailable)),
			},
		}
		return rbgWithRoles(role)
	}

	scheme := runtime.NewScheme()
	require.NoError(t, AddToScheme(scheme))
	validator := &RoleBasedGroupValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	ctx := context.Background()

	t.Run("create_at_three_replicas", func(t *testing.T) {
		_, err := validator.ValidateCreate(ctx, makeRBG("", 3, "30%"))
		assert.NoError(t, err)
	})
	t.Run("scale_down_from_four_to_three", func(t *testing.T) {
		_, err := validator.ValidateUpdate(ctx, makeRBG("", 4, "30%"), makeRBG("", 3, "30%"))
		assert.NoError(t, err)
	})
	t.Run("stored_negative_percentage_stays_writable", func(t *testing.T) {
		_, err := validator.ValidateUpdate(ctx, makeRBG("", 4, "-30%"), makeRBG("", 3, "-30%"))
		assert.NoError(t, err)
	})
	t.Run("change_to_negative_percentage_is_rejected", func(t *testing.T) {
		_, err := validator.ValidateUpdate(ctx, makeRBG("", 3, "30%"), makeRBG("", 3, "-30%"))
		assert.ErrorContains(t, err, `maxUnavailable: invalid value "-30%"`)
	})
	t.Run("change_to_zero_percent_is_rejected", func(t *testing.T) {
		_, err := validator.ValidateUpdate(ctx, makeRBG("", 3, "30%"), makeRBG("", 3, "0%"))
		assert.ErrorContains(t, err, bothZero)
	})
}

// TestValidateRollingUpdate_SuggestedPercentageIsAccepted checks that the percentage the
// partition error suggests is accepted and that the next percentage up is rejected.
func TestValidateRollingUpdate_SuggestedPercentageIsAccepted(t *testing.T) {
	build := func(replicas int32, percent int64) *RoleBasedGroup {
		return &RoleBasedGroup{
			Spec: RoleBasedGroupSpec{
				Roles: []RoleSpec{
					{
						Name:     "worker",
						Replicas: ptr.To(replicas),
						RolloutStrategy: &RolloutStrategy{
							Type: RollingUpdateStrategyType,
							RollingUpdate: &RollingUpdate{
								Partition: ptr.To(intstr.FromString(fmt.Sprintf("%d%%", percent))),
							},
						},
					},
				},
			},
		}
	}

	for replicas := int32(1); replicas <= 250; replicas++ {
		maxPercent := int64(100) * int64(replicas-1) / int64(replicas)
		require.NoError(t, ValidateRollingUpdate(build(replicas, maxPercent)), "replicas %d", replicas)
		err := ValidateRollingUpdate(build(replicas, maxPercent+1))
		require.ErrorContains(t, err, fmt.Sprintf("use at most %d%%", maxPercent), "replicas %d", replicas)
	}
}

func TestRoleBasedGroupValidator_ValidateCreateName(t *testing.T) {
	tests := []struct {
		name        string
		rbgName     string
		wantErr     bool
		errContains string
	}{
		{
			name:    "allows DNS label name",
			rbgName: "test-rbg",
		},
		{
			name:        "rejects DNS subdomain name with dot",
			rbgName:     "test.rbg",
			wantErr:     true,
			errContains: "metadata.name: \"test.rbg\" is not a valid DNS label",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, AddToScheme(scheme))
			validator := &RoleBasedGroupValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
			rbg := &RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{Name: tt.rbgName, Namespace: "default"},
			}

			_, err := validator.ValidateCreate(context.Background(), rbg)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestRoleBasedGroupValidator_ValidateUpdateScalingAdapterReplicas(t *testing.T) {
	const (
		rbgName   = "test-rbg"
		namespace = "default"
		roleName  = "engine"
	)

	makeRBG := func(replicas int32, enableScalingAdapter bool) *RoleBasedGroup {
		role := patternedRole(roleName)
		role.Replicas = ptr.To(replicas)
		if enableScalingAdapter {
			role.ScalingAdapter = &ScalingAdapter{Enable: true}
		}
		return &RoleBasedGroup{
			ObjectMeta: metav1.ObjectMeta{Name: rbgName, Namespace: namespace},
			Spec: RoleBasedGroupSpec{
				Roles: []RoleSpec{role},
			},
		}
	}
	makeAdapter := func(replicas *int32) *RoleBasedGroupScalingAdapter {
		return &RoleBasedGroupScalingAdapter{
			ObjectMeta: metav1.ObjectMeta{Name: rbgName + "-" + roleName, Namespace: namespace},
			Spec: RoleBasedGroupScalingAdapterSpec{
				Replicas: replicas,
			},
		}
	}

	tests := []struct {
		name        string
		oldRBG      *RoleBasedGroup
		newRBG      *RoleBasedGroup
		adapter     *RoleBasedGroupScalingAdapter
		wantErr     bool
		errContains string
	}{
		{
			name:        "rejects manual replicas change when scaling adapter has different replicas",
			oldRBG:      makeRBG(2, true),
			newRBG:      makeRBG(3, true),
			adapter:     makeAdapter(ptr.To[int32](2)),
			wantErr:     true,
			errContains: "cannot be changed to 3 while scalingAdapter.enable is true",
		},
		{
			name:    "allows replicas change when scaling adapter already has same replicas",
			oldRBG:  makeRBG(2, true),
			newRBG:  makeRBG(3, true),
			adapter: makeAdapter(ptr.To[int32](3)),
		},
		{
			name:    "allows replicas change when scaling adapter is disabled",
			oldRBG:  makeRBG(2, false),
			newRBG:  makeRBG(3, false),
			adapter: makeAdapter(ptr.To[int32](2)),
		},
		{
			name:    "allows unchanged replicas even when adapter differs",
			oldRBG:  makeRBG(2, true),
			newRBG:  makeRBG(2, true),
			adapter: makeAdapter(ptr.To[int32](4)),
		},
		{
			name:   "allows replicas change before adapter is created",
			oldRBG: makeRBG(2, true),
			newRBG: makeRBG(3, true),
		},
		{
			name:    "allows replicas change before adapter replicas is set",
			oldRBG:  makeRBG(2, true),
			newRBG:  makeRBG(3, true),
			adapter: makeAdapter(nil),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			assert.NoError(t, AddToScheme(scheme))

			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.adapter != nil {
				builder = builder.WithObjects(tt.adapter)
			}
			validator := &RoleBasedGroupValidator{Client: builder.Build()}

			_, err := validator.ValidateUpdate(context.Background(), tt.oldRBG, tt.newRBG)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestComputeSubGroupSize covers the pod-count-per-replica calculation that drives
// both GetGroupSize and the Volcano gang subGroupSize.
func TestComputeSubGroupSize(t *testing.T) {
	tests := []struct {
		name string
		role *RoleSpec
		want int32
	}{
		{
			name: "nil role",
			role: nil,
			want: 1,
		},
		{
			name: "standalone pattern",
			role: &RoleSpec{Pattern: Pattern{StandalonePattern: &StandalonePattern{}}},
			want: 1,
		},
		{
			name: "no pattern specified",
			role: &RoleSpec{},
			want: 1,
		},
		{
			name: "leaderWorker pattern with size",
			role: &RoleSpec{Pattern: Pattern{LeaderWorkerPattern: &LeaderWorkerPattern{Size: ptr.To[int32](4)}}},
			want: 4,
		},
		{
			name: "leaderWorker pattern without size defaults to leader only",
			role: &RoleSpec{Pattern: Pattern{LeaderWorkerPattern: &LeaderWorkerPattern{}}},
			want: 1,
		},
		{
			name: "customComponents pattern sums component sizes",
			role: &RoleSpec{
				Pattern: Pattern{CustomComponentsPattern: &CustomComponentsPattern{
					Components: []InstanceComponent{
						{Name: "prefill", Size: ptr.To[int32](2)},
						{Name: "decode", Size: ptr.To[int32](3)},
					},
				}},
			},
			want: 5,
		},
		{
			name: "customComponents pattern counts components without size as one",
			role: &RoleSpec{
				Pattern: Pattern{CustomComponentsPattern: &CustomComponentsPattern{
					Components: []InstanceComponent{
						{Name: "prefill", Size: ptr.To[int32](2)},
						{Name: "decode"},
					},
				}},
			},
			want: 3,
		},
		{
			name: "customComponents pattern keeps an explicit zero size",
			role: &RoleSpec{
				Pattern: Pattern{CustomComponentsPattern: &CustomComponentsPattern{
					Components: []InstanceComponent{
						{Name: "prefill", Size: ptr.To[int32](2)},
						{Name: "decode", Size: ptr.To[int32](0)},
					},
				}},
			},
			want: 2,
		},
		{
			name: "customComponents pattern with no sizes falls back to 1",
			role: &RoleSpec{
				Pattern: Pattern{CustomComponentsPattern: &CustomComponentsPattern{
					Components: []InstanceComponent{{Name: "decode"}},
				}},
			},
			want: 1,
		},
		{
			name: "customComponents pattern with no components returns 0",
			role: &RoleSpec{Pattern: Pattern{CustomComponentsPattern: &CustomComponentsPattern{}}},
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ComputeSubGroupSize(tt.role))
		})
	}
}

// TestRoleBasedGroup_GetGroupSize verifies the group size is the sum of
// subGroupSize * replicas across roles, which is the gang minMember.
func TestRoleBasedGroup_GetGroupSize(t *testing.T) {
	rbg := &RoleBasedGroup{
		Spec: RoleBasedGroupSpec{
			Roles: []RoleSpec{
				{
					Name:     "prefill",
					Replicas: ptr.To[int32](2),
					Pattern:  Pattern{StandalonePattern: &StandalonePattern{}},
				},
				{
					Name:     "decode",
					Replicas: ptr.To[int32](3),
					Pattern:  Pattern{LeaderWorkerPattern: &LeaderWorkerPattern{Size: ptr.To[int32](4)}},
				},
			},
		},
	}

	assert.Equal(t, 14, rbg.GetGroupSize())
}

func TestNormalizeUpdateStrategyType(t *testing.T) {
	tests := []struct {
		name string
		in   UpdateStrategyType
		want UpdateStrategyType
	}{
		{"empty defaults to InPlaceIfPossible", "", InPlaceIfPossibleUpdateStrategyType},
		{"legacy Recreate maps to RecreatePod", LegacyRecreateUpdateStrategyType, RecreatePodUpdateStrategyType},
		{"RecreatePod passes through", RecreatePodUpdateStrategyType, RecreatePodUpdateStrategyType},
		{"InPlaceIfPossible passes through", InPlaceIfPossibleUpdateStrategyType, InPlaceIfPossibleUpdateStrategyType},
		{"InPlaceOnly passes through", InPlaceOnlyUpdateStrategyType, InPlaceOnlyUpdateStrategyType},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, NormalizeUpdateStrategyType(tt.in))
		})
	}
}
