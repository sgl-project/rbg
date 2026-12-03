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

package utils

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

func TestSummarizeNamesFitsWarningEvents(t *testing.T) {
	names := []string{"ri-a", "ri-b", "ri-c", "ri-d", "ri-e", "ri-f"}
	for i := range names {
		names[i] += strings.Repeat("x", 253-len(names[i]))
	}
	summary := SummarizeNames(names)
	require.Less(t, len(summary), 850) // leave room for the recovery instructions
	require.Contains(t, summary, "(6 total)")
	require.NotContains(t, summary, "ri-f")
}

func TestFilterSystemLabelsPreservesManagedMarker(t *testing.T) {
	input := map[string]string{constants.ManagedLabelKey: "true", constants.GroupNameLabelKey: "group"}
	got := FilterSystemLabels(input)
	if got[constants.ManagedLabelKey] != "true" {
		t.Fatal("managed marker was not preserved")
	}
	if got[constants.GroupNameLabelKey] != "group" {
		t.Fatal("group label was ignored")
	}
	if input[constants.ManagedLabelKey] != "true" {
		t.Fatal("input labels mutated")
	}
}

func TestFilterSystemLabelsIgnoresManagedMarker(t *testing.T) {
	input := map[string]string{
		constants.ManagedLabelKey:   constants.ManagedLabelValue,
		constants.GroupNameLabelKey: "group",
		constants.RoleNameLabelKey:  "worker",
		constants.GroupUIDLabelKey:  "group-uid",
	}
	got := FilterSystemLabels(input, constants.ManagedLabelKey)
	assert.Equal(t, map[string]string{
		constants.GroupNameLabelKey: "group",
		constants.RoleNameLabelKey:  "worker",
		constants.GroupUIDLabelKey:  "group-uid",
	}, got)
	assert.Equal(t, constants.ManagedLabelValue, input[constants.ManagedLabelKey])
}

func TestContainsString(t *testing.T) {
	tests := []struct {
		name     string
		slice    []string
		str      string
		expected bool
	}{
		{
			name:     "string exists in slice",
			slice:    []string{"a", "b", "c"},
			str:      "b",
			expected: true,
		},
		{
			name:     "string does not exist in slice",
			slice:    []string{"a", "b", "c"},
			str:      "d",
			expected: false,
		},
		{
			name:     "empty slice",
			slice:    []string{},
			str:      "a",
			expected: false,
		},
		{
			name:     "nil slice",
			slice:    nil,
			str:      "a",
			expected: false,
		},
		{
			name:     "empty string in slice",
			slice:    []string{"", "b", "c"},
			str:      "",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := ContainsString(tt.slice, tt.str)
				assert.Equal(t, tt.expected, result)
			},
		)
	}
}

func TestPrettyJson(t *testing.T) {
	tests := []struct {
		name     string
		object   interface{}
		expected string
	}{
		{
			name:     "simple object",
			object:   map[string]string{"key": "value"},
			expected: "{\n    \"key\": \"value\"\n}",
		},
		{
			name:     "nil object",
			object:   nil,
			expected: "null",
		},
		{
			name: "complex object",
			object: struct {
				Name string `json:"name"`
				Age  int    `json:"age"`
			}{
				Name: "test",
				Age:  25,
			},
			expected: "{\n    \"name\": \"test\",\n    \"age\": 25\n}",
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := PrettyJson(tt.object)
				assert.Equal(t, tt.expected, result)
			},
		)
	}
}

func TestFilterSystemAnnotations(t *testing.T) {
	tests := []struct {
		name     string
		input    map[string]string
		expected map[string]string
	}{
		{
			name: "filter kubernetes system annotations",
			input: map[string]string{
				"deployment.kubernetes.io/revision":           "1",
				"rolebasedgroup.workloads.x-k8s.io/role-size": "3",
				"app.kubernetes.io/name":                      "test-app",
				"user.annotation":                             "user-value",
				"custom.annotation":                           "custom-value",
			},
			expected: map[string]string{
				"user.annotation":   "user-value",
				"custom.annotation": "custom-value",
			},
		},
		{
			name: "no system annotations",
			input: map[string]string{
				"user.annotation":   "user-value",
				"custom.annotation": "custom-value",
			},
			expected: map[string]string{
				"user.annotation":   "user-value",
				"custom.annotation": "custom-value",
			},
		},
		{
			name:     "nil annotations",
			input:    nil,
			expected: nil,
		},
		{
			name:     "empty annotations",
			input:    map[string]string{},
			expected: map[string]string{},
		},
		{
			name: "only system annotations",
			input: map[string]string{
				"deployment.kubernetes.io/revision":           "1",
				"rolebasedgroup.workloads.x-k8s.io/role-size": "3",
				"app.kubernetes.io/name":                      "test-app",
			},
			expected: map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := FilterSystemAnnotations(tt.input)
				assert.Equal(t, tt.expected, result)
			},
		)
	}
}

func TestFilterSystemLabels(t *testing.T) {
	tests := []struct {
		name     string
		input    map[string]string
		expected map[string]string
	}{
		{
			name: "filter kubernetes system labels",
			input: map[string]string{
				"app.kubernetes.io/name":                 "test-app",
				"app.kubernetes.io/component":            "worker",
				"rolebasedgroup.workloads.x-k8s.io/name": "test-rbg",
				"rolebasedgroup.workloads.x-k8s.io/role": "worker",
				"user.label":                             "user-value",
				"custom.label":                           "custom-value",
			},
			expected: map[string]string{
				"user.label":   "user-value",
				"custom.label": "custom-value",
			},
		},
		{
			name: "no system labels",
			input: map[string]string{
				"user.label":   "user-value",
				"custom.label": "custom-value",
			},
			expected: map[string]string{
				"user.label":   "user-value",
				"custom.label": "custom-value",
			},
		},
		{
			name:     "nil labels",
			input:    nil,
			expected: nil,
		},
		{
			name:     "empty labels",
			input:    map[string]string{},
			expected: map[string]string{},
		},
		{
			name: "only system labels",
			input: map[string]string{
				"app.kubernetes.io/name":                 "test-app",
				"rolebasedgroup.workloads.x-k8s.io/name": "test-rbg",
			},
			expected: map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := FilterSystemLabels(tt.input)
				assert.Equal(t, tt.expected, result)
			},
		)
	}
}

func TestFilterSystemEnvs(t *testing.T) {
	tests := []struct {
		name     string
		input    []corev1.EnvVar
		expected []corev1.EnvVar
	}{
		{
			name: "filter system environment variables",
			input: []corev1.EnvVar{
				{Name: "ROLE_INDEX", Value: "3"},
				{Name: "GROUP_NAME", Value: "nginx-cluster"},
				{Name: "USER_ENV", Value: "user-value"},
				{Name: "CUSTOM_ENV", Value: "custom-value"},
			},
			expected: []corev1.EnvVar{
				{Name: "USER_ENV", Value: "user-value"},
				{Name: "CUSTOM_ENV", Value: "custom-value"},
			},
		},
		{
			name: "no system environment variables",
			input: []corev1.EnvVar{
				{Name: "USER_ENV", Value: "user-value"},
				{Name: "CUSTOM_ENV", Value: "custom-value"},
			},
			expected: []corev1.EnvVar{
				{Name: "USER_ENV", Value: "user-value"},
				{Name: "CUSTOM_ENV", Value: "custom-value"},
			},
		},
		{
			name:     "nil environment variables",
			input:    nil,
			expected: nil,
		},
		{
			name:     "empty environment variables",
			input:    []corev1.EnvVar{},
			expected: nil,
		},
		{
			name: "only system environment variables",
			input: []corev1.EnvVar{
				{Name: "ROLE_INDEX", Value: "3"},
				{Name: "GROUP_NAME", Value: "nginx-cluster"},
			},
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := FilterSystemEnvs(tt.input)
				assert.Equal(t, tt.expected, result)
			},
		)
	}
}

func TestNonZeroValue(t *testing.T) {
	tests := []struct {
		name     string
		value    int32
		expected int32
	}{
		{
			name:     "positive value",
			value:    5,
			expected: 5,
		},
		{
			name:     "zero value",
			value:    0,
			expected: 0,
		},
		{
			name:     "negative value",
			value:    -3,
			expected: 0,
		},
		{
			name:     "large positive value",
			value:    1000000,
			expected: 1000000,
		},
		{
			name:     "negative one",
			value:    -1,
			expected: 0,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := NonZeroValue(tt.value)
				assert.Equal(t, tt.expected, result)
			},
		)
	}
}

func TestCalculatePartitionReplicas(t *testing.T) {
	tests := []struct {
		name         string
		partition    *intstr.IntOrString
		replicas     *int32
		expected     int
		expectError  bool
		errorMessage string
	}{
		// Normal cases
		{
			name:      "nil partition",
			partition: nil,
			replicas:  ptrToInt32(10),
			expected:  0,
		},
		{
			name:      "absolute partition value",
			partition: ptrToIntStr(intstr.FromInt32(5)),
			replicas:  ptrToInt32(10),
			expected:  5,
		},
		{
			name:      "percentage partition 50%",
			partition: ptrToIntStr(intstr.FromString("50%")),
			replicas:  ptrToInt32(10),
			expected:  5,
		},
		{
			name:      "percentage partition 10%",
			partition: ptrToIntStr(intstr.FromString("10%")),
			replicas:  ptrToInt32(10),
			expected:  1, // roundUp=true ensures at least 1
		},
		{
			name:      "percentage partition 1%",
			partition: ptrToIntStr(intstr.FromString("1%")),
			replicas:  ptrToInt32(100),
			expected:  1,
		},
		{
			name:      "percentage partition 99%",
			partition: ptrToIntStr(intstr.FromString("99%")),
			replicas:  ptrToInt32(10),
			expected:  9, // partition < 100% ensures at least 1 pod upgraded
		},
		{
			name:      "percentage partition 100%",
			partition: ptrToIntStr(intstr.FromString("100%")),
			replicas:  ptrToInt32(10),
			expected:  10,
		},
		// Edge cases
		{
			name:      "partition equals replicas with percentage < 100%",
			partition: ptrToIntStr(intstr.FromString("50%")),
			replicas:  ptrToInt32(2),
			expected:  1, // Special case: if pValue == replicas and partition < 100%, reduce by 1
		},
		{
			name:      "partition 0%",
			partition: ptrToIntStr(intstr.FromString("0%")),
			replicas:  ptrToInt32(10),
			expected:  0,
		},
		{
			name:      "partition exceeds replicas",
			partition: ptrToIntStr(intstr.FromInt32(15)),
			replicas:  ptrToInt32(10),
			expected:  10, // Clamped to replicas
		},
		{
			name:      "negative partition",
			partition: ptrToIntStr(intstr.FromInt32(-5)),
			replicas:  ptrToInt32(10),
			expected:  0, // Clamped to 0
		},
		{
			name:      "nil replicas with absolute partition",
			partition: ptrToIntStr(intstr.FromInt32(5)),
			replicas:  nil,
			expected:  1,
		},
		{
			name:      "nil replicas with percentage partition",
			partition: ptrToIntStr(intstr.FromString("50%")),
			replicas:  nil,
			expected:  0, // replicas defaults to 1, 50% of 1 = 1 (roundUp)
		},
		{
			name:      "zero replicas",
			partition: ptrToIntStr(intstr.FromInt32(5)),
			replicas:  ptrToInt32(0),
			expected:  0,
		},
		{
			name:      "small replicas with percentage",
			partition: ptrToIntStr(intstr.FromString("30%")),
			replicas:  ptrToInt32(3),
			expected:  1, // roundUp ensures at least 1
		},
		{
			name:      "large replicas with percentage",
			partition: ptrToIntStr(intstr.FromString("25%")),
			replicas:  ptrToInt32(1000),
			expected:  250,
		},
		// Error cases
		{
			name:         "invalid percentage format",
			partition:    ptrToIntStr(intstr.FromString("invalid")),
			replicas:     ptrToInt32(10),
			expectError:  true,
			errorMessage: "invalid",
		},
		{
			name:        "percentage over 100%",
			partition:   ptrToIntStr(intstr.FromString("150%")),
			replicas:    ptrToInt32(10),
			expectError: false, // GetValueFromIntOrPercent may accept it, but we clamp it
			expected:    10,    // Clamped to replicas
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result, err := CalculatePartitionReplicas(tt.partition, tt.replicas)
				if tt.expectError {
					assert.Error(t, err)
					if tt.errorMessage != "" {
						assert.Contains(t, err.Error(), tt.errorMessage)
					}
				} else {
					assert.NoError(t, err)
					assert.Equal(t, tt.expected, result)
				}
			},
		)
	}
}

func TestParseIntStrAsNonZero(t *testing.T) {
	tests := []struct {
		name        string
		input       *intstr.IntOrString
		replicas    int32
		expected    int32
		expectError bool
	}{
		// Normal cases
		{
			name:     "absolute value",
			input:    ptrToIntStr(intstr.FromInt32(5)),
			replicas: 100,
			expected: 5,
		},
		{
			name:     "percentage value 10%",
			input:    ptrToIntStr(intstr.FromString("10%")),
			replicas: 100,
			expected: 10,
		},
		{
			name:     "percentage value 1%",
			input:    ptrToIntStr(intstr.FromString("1%")),
			replicas: 100,
			expected: 1,
		},
		{
			name:     "percentage value 50%",
			input:    ptrToIntStr(intstr.FromString("50%")),
			replicas: 100,
			expected: 50,
		},
		{
			name:     "percentage value with roundUp",
			input:    ptrToIntStr(intstr.FromString("1%")),
			replicas: 99,
			expected: 1, // roundUp ensures at least 1
		},
		// Edge cases - should return at least 1
		{
			name:     "zero value should become 1",
			input:    ptrToIntStr(intstr.FromInt32(0)),
			replicas: 100,
			expected: 1,
		},
		{
			name:     "negative value should become 1",
			input:    ptrToIntStr(intstr.FromInt32(-5)),
			replicas: 100,
			expected: 1,
		},
		{
			name:     "percentage resulting in 0 should become 1",
			input:    ptrToIntStr(intstr.FromString("0%")),
			replicas: 100,
			expected: 1,
		},
		{
			name:     "large absolute value",
			input:    ptrToIntStr(intstr.FromInt32(1000)),
			replicas: 100,
			expected: 1000,
		},
		{
			name:     "percentage with small replicas",
			input:    ptrToIntStr(intstr.FromString("50%")),
			replicas: 2,
			expected: 1, // roundUp ensures at least 1
		},
		{
			name:     "percentage 100%",
			input:    ptrToIntStr(intstr.FromString("100%")),
			replicas: 100,
			expected: 100,
		},
		// Error cases
		{
			name:        "invalid percentage format",
			input:       ptrToIntStr(intstr.FromString("invalid")),
			replicas:    100,
			expectError: true,
			expected:    1, // Returns 1 on error
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result, err := ParseIntStrAsNonZero(*tt.input, tt.replicas)
				if tt.expectError {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
				assert.Equal(t, tt.expected, result)
			},
		)
	}
}

func TestABSFloat64(t *testing.T) {
	tests := []struct {
		name     string
		input    float64
		expected float64
	}{
		{
			name:     "positive value",
			input:    5.5,
			expected: 5.5,
		},
		{
			name:     "negative value",
			input:    -5.5,
			expected: 5.5,
		},
		{
			name:     "zero",
			input:    0.0,
			expected: 0.0,
		},
		{
			name:     "large positive value",
			input:    1000000.123,
			expected: 1000000.123,
		},
		{
			name:     "large negative value",
			input:    -1000000.123,
			expected: 1000000.123,
		},
		{
			name:     "small positive value",
			input:    0.000001,
			expected: 0.000001,
		},
		{
			name:     "small negative value",
			input:    -0.000001,
			expected: 0.000001,
		},
		{
			name:     "max float64",
			input:    1.7976931348623157e+308,
			expected: 1.7976931348623157e+308,
		},
		{
			name:     "min float64",
			input:    -1.7976931348623157e+308,
			expected: 1.7976931348623157e+308,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := ABSFloat64(tt.input)
				assert.Equal(t, tt.expected, result)
			},
		)
	}
}

// Helper function to create int32 pointer
func ptrToInt32(v int32) *int32 {
	return &v
}

// Helper function to create intstr.IntOrString pointer
func ptrToIntStr(v intstr.IntOrString) *intstr.IntOrString {
	return &v
}

type mockErrorReader struct {
	client.Reader
	err error
}

func (m *mockErrorReader) Get(_ context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return m.err
}

func TestRoleInMaxSkewCoordinationV2WithClient(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rbg", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "roleA", Replicas: ptrToInt32(2)},
				{Name: "roleB", Replicas: ptrToInt32(2)},
				{Name: "roleDefault"},
				{Name: "roleZero", Replicas: ptrToInt32(0)},
			},
		},
	}
	makePolicy := func(roles []string, ru *workloadsv1alpha2.RollingUpdateCoordinationStrategy) client.Reader {
		p := &workloadsv1alpha2.CoordinatedPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "test-rbg", Namespace: "default"},
			Spec: workloadsv1alpha2.CoordinatedPolicySpec{
				Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
					Name:     "rule",
					Roles:    roles,
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{RollingUpdate: ru},
				}},
			},
		}
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(p).Build()
	}
	withMaxSkew := &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: ptrToIntStr(intstr.FromString("10%"))}

	tests := []struct {
		name      string
		reader    client.Reader
		rbg       *workloadsv1alpha2.RoleBasedGroup
		roleName  string
		expected  bool
		expectErr bool
	}{
		{name: "nil rbg", reader: fake.NewClientBuilder().WithScheme(scheme).Build(), roleName: "roleA"},
		{name: "nil reader", rbg: rbg, roleName: "roleA"},
		{name: "empty roleName", reader: fake.NewClientBuilder().WithScheme(scheme).Build(), rbg: rbg},
		{name: "policy not found", reader: fake.NewClientBuilder().WithScheme(scheme).Build(), rbg: rbg, roleName: "roleA"},
		{
			name: "CRD no match error",
			reader: &mockErrorReader{err: &meta.NoResourceMatchError{
				PartialResource: schema.GroupVersionResource{Group: "workloads.x-k8s.io", Resource: "coordinatedpolicies"},
			}},
			rbg: rbg, roleName: "roleA",
		},
		{name: "unregistered type in scheme", reader: fake.NewClientBuilder().Build(), rbg: rbg, roleName: "roleA"},
		{name: "unexpected reader error", reader: &mockErrorReader{err: errors.New("apiserver down")}, rbg: rbg, roleName: "roleA", expectErr: true},
		{name: "single role", reader: makePolicy([]string{"roleA"}, withMaxSkew), rbg: rbg, roleName: "roleA"},
		{name: "duplicate same role only", reader: makePolicy([]string{"roleA", "roleA"}, withMaxSkew), rbg: rbg, roleName: "roleA"},
		{name: "empty peer ignored", reader: makePolicy([]string{"roleA", ""}, withMaxSkew), rbg: rbg, roleName: "roleA"},
		{name: "unknown peer not in RBG", reader: makePolicy([]string{"roleA", "roleNotInRBG"}, withMaxSkew), rbg: rbg, roleName: "roleA"},
		{name: "zero-replica peer", reader: makePolicy([]string{"roleA", "roleZero"}, withMaxSkew), rbg: rbg, roleName: "roleA"},
		{name: "zero-replica target role", reader: makePolicy([]string{"roleZero", "roleA"}, withMaxSkew), rbg: rbg, roleName: "roleZero"},
		{name: "nil rolling update", reader: makePolicy([]string{"roleA", "roleB"}, nil), rbg: rbg, roleName: "roleA"},
		{name: "nil maxSkew", reader: makePolicy([]string{"roleA", "roleB"}, &workloadsv1alpha2.RollingUpdateCoordinationStrategy{}), rbg: rbg, roleName: "roleA"},
		{name: "matching role with active peer", reader: makePolicy([]string{"roleA", "roleB"}, withMaxSkew), rbg: rbg, roleName: "roleA", expected: true},
		{name: "matching role with default-replica peer", reader: makePolicy([]string{"roleA", "roleDefault"}, withMaxSkew), rbg: rbg, roleName: "roleA", expected: true},
		{name: "non-matching role", reader: makePolicy([]string{"roleA", "roleB"}, withMaxSkew), rbg: rbg, roleName: "roleDefault"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RoleInMaxSkewCoordinationV2WithClient(context.Background(), tt.reader, tt.rbg, tt.roleName)
			if tt.expectErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

type recordingLogSink struct {
	infoLevels []int
	errorCount int
}

func (s *recordingLogSink) Init(logr.RuntimeInfo) {}
func (s *recordingLogSink) Enabled(int) bool      { return true }
func (s *recordingLogSink) Info(level int, _ string, _ ...any) {
	s.infoLevels = append(s.infoLevels, level)
}
func (s *recordingLogSink) Error(error, string, ...any) {
	s.errorCount++
}
func (s *recordingLogSink) WithValues(...any) logr.LogSink { return s }
func (s *recordingLogSink) WithName(string) logr.LogSink   { return s }

func TestApplyObjectConfigurationStatusErrorLogging(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	conflictErr := apierrors.NewConflict(workloadsv1alpha2.Resource("rolebasedgroups"), "demo", errors.New("stale resourceVersion"))
	internalErr := apierrors.NewInternalError(errors.New("apiserver failed"))

	for _, tt := range []struct {
		name           string
		patchErr       error
		wantErrorCount int
		wantV1Logs     int
	}{
		{name: "409 conflict logs at V(1)", patchErr: conflictErr, wantErrorCount: 0, wantV1Logs: 2},
		{name: "non-conflict logs at Error", patchErr: internalErr, wantErrorCount: 1, wantV1Logs: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sink := &recordingLogSink{}
			ctx := log.IntoContext(context.Background(), logr.New(sink))
			c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
					return tt.patchErr
				},
			}).Build()

			patchObj := &workloadsv1alpha2.RoleBasedGroup{
				TypeMeta:   metav1.TypeMeta{APIVersion: workloadsv1alpha2.GroupVersion.String(), Kind: "RoleBasedGroup"},
				ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
			}
			_, err := ApplyObjectConfiguration(ctx, c, patchObj, ApplyStatus)
			require.ErrorIs(t, err, tt.patchErr)
			require.Equal(t, tt.wantErrorCount, sink.errorCount)
			v1Logs := 0
			for _, level := range sink.infoLevels {
				if level == 1 {
					v1Logs++
				}
			}
			require.Equal(t, tt.wantV1Logs, v1Logs)
		})
	}
}
