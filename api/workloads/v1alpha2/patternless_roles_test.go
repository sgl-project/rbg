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
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// patternlessRole returns a role with no deployment pattern: the shape a
// v1alpha1-dialect roles array leaves behind after a v1alpha2-endpoint merge
// patch replaces spec.roles wholesale.
func patternlessRole(name string) RoleSpec {
	return RoleSpec{Name: name, Replicas: ptr.To(int32(1))}
}

func forBothDeprecatedModes(t *testing.T, run func(t *testing.T, enableDeprecated bool)) {
	t.Helper()
	// The compatibility flag is gone in v0.10.0; keep the two-mode shape so the
	// ratchet assertions stay explicit about which mode they cover.
	run(t, false)
}

func TestRoleBasedGroupValidator_RejectsNewPatternlessRoles(t *testing.T) {
	ctx := context.Background()
	forBothDeprecatedModes(t, func(t *testing.T, enableDeprecated bool) {
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t)}

		t.Run("create rejects a role without a pattern", func(t *testing.T) {
			_, err := v.ValidateCreate(ctx, rbgWithRoles(patternlessRole("worker")))
			require.Error(t, err)
			assert.Contains(t, err.Error(), `spec.roles[0] (role "worker"): no deployment pattern is set`)
			assert.Contains(t, err.Error(), "fix: give the role exactly one of standalonePattern")
		})

		t.Run("an update that strips the pattern is rejected", func(t *testing.T) {
			_, err := v.ValidateUpdate(ctx, rbgWithRoles(patternedRole("worker")), rbgWithRoles(patternlessRole("worker")))
			require.Error(t, err)
			assert.Contains(t, err.Error(), `spec.roles[0] (role "worker"): no deployment pattern is set`)
		})

		t.Run("an update that adds a patternless role is rejected", func(t *testing.T) {
			_, err := v.ValidateUpdate(
				ctx,
				rbgWithRoles(patternedRole("worker")),
				rbgWithRoles(patternedRole("worker"), patternlessRole("router")),
			)
			require.Error(t, err)
			assert.Contains(t, err.Error(), `spec.roles[1] (role "router"): no deployment pattern is set`)
		})

		t.Run("a stored patternless role stays updatable", func(t *testing.T) {
			// Only the replicas change; the pattern-less role is pre-existing.
			scaled := patternlessRole("worker")
			scaled.Replicas = ptr.To(int32(3))
			_, err := v.ValidateUpdate(ctx, rbgWithRoles(patternlessRole("worker")), rbgWithRoles(scaled))
			require.NoError(t, err)
		})

		t.Run("repairing a stored patternless role is accepted", func(t *testing.T) {
			_, err := v.ValidateUpdate(ctx, rbgWithRoles(patternlessRole("worker")), rbgWithRoles(patternedRole("worker")))
			require.NoError(t, err)
		})
	})
}

func TestRoleBasedGroupValidator_AcceptsEveryPattern(t *testing.T) {
	ctx := context.Background()
	template := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "nginx"}}},
	}
	roles := []RoleSpec{
		{
			Name:     "standalone",
			Replicas: ptr.To(int32(1)),
			Pattern:  Pattern{StandalonePattern: &StandalonePattern{TemplateSource: TemplateSource{Template: &template}}},
		},
		{
			Name:     "leaderworker",
			Replicas: ptr.To(int32(1)),
			Pattern:  Pattern{LeaderWorkerPattern: &LeaderWorkerPattern{TemplateSource: TemplateSource{Template: &template}}},
		},
		{
			Name:     "components",
			Replicas: ptr.To(int32(1)),
			Pattern: Pattern{CustomComponentsPattern: &CustomComponentsPattern{
				Components: []InstanceComponent{{Name: "comp", Size: ptr.To(int32(1)), Template: template}},
			}},
		},
	}
	forBothDeprecatedModes(t, func(t *testing.T, enableDeprecated bool) {
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t)}
		_, err := v.ValidateCreate(ctx, rbgWithRoles(roles...))
		require.NoError(t, err)
	})
}

func TestRoleBasedGroupSetValidator_RejectsNewPatternlessRoles(t *testing.T) {
	ctx := context.Background()
	forBothDeprecatedModes(t, func(t *testing.T, enableDeprecated bool) {
		v := &RoleBasedGroupSetValidator{}

		t.Run("create rejects a template role without a pattern", func(t *testing.T) {
			_, err := v.ValidateCreate(ctx, rbgSetWithRoles(patternlessRole("worker")))
			require.Error(t, err)
			assert.Contains(t, err.Error(),
				`spec.groupTemplate.spec.roles[0] (role "worker"): no deployment pattern is set`)
		})

		t.Run("an update that strips the template pattern is rejected", func(t *testing.T) {
			_, err := v.ValidateUpdate(
				ctx,
				rbgSetWithRoles(patternedRole("worker")),
				rbgSetWithRoles(patternlessRole("worker")),
			)
			require.Error(t, err)
			assert.Contains(t, err.Error(),
				`spec.groupTemplate.spec.roles[0] (role "worker"): no deployment pattern is set`)
		})

		t.Run("a stored patternless template role stays updatable", func(t *testing.T) {
			scaled := patternlessRole("worker")
			scaled.Replicas = ptr.To(int32(3))
			_, err := v.ValidateUpdate(ctx, rbgSetWithRoles(patternlessRole("worker")), rbgSetWithRoles(scaled))
			require.NoError(t, err)
		})
	})
}

// TestRoleBasedGroupValidator_ValidateCreate_RejectsSetChildWithPatternlessRole
// pins the v0.10.0 decision for RoleBasedGroupSet children. A set re-creates a
// deleted child, and a Recreate rollout deletes the child before re-creating
// it, from a template that may still store a pattern-less role. The old
// set-template exemption is gone: such a child is rejected, even when the
// controller owner reference proves the set accounts for the role, because an
// unreconcilable template role is broken state and re-creating it would only
// preserve it. The repair path stays open: the ratchet lets the template gain
// a pattern, after which children re-create cleanly.
func TestRoleBasedGroupValidator_ValidateCreate_RejectsSetChildWithPatternlessRole(t *testing.T) {
	ctx := context.Background()
	forBothDeprecatedModes(t, func(t *testing.T, enableDeprecated bool) {
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t)}

		child := rbgWithRoles(patternlessRole("broken"), patternedRole("healthy"))
		child.Name = "set-0"
		child.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: GroupVersion.String(), Kind: "RoleBasedGroupSet",
			Name: "set", UID: "set-uid", Controller: ptr.To(true),
		}}

		_, err := v.ValidateCreate(ctx, child)
		require.Error(t, err, "a re-created child must not preserve a pattern-less template role")
		assert.Contains(t, err.Error(), `spec.roles[0] (role "broken"): no deployment pattern is set`)

		set := &RoleBasedGroupSetValidator{}
		_, err = set.ValidateUpdate(ctx, rbgSetWithRoles(patternlessRole("broken")), rbgSetWithRoles(patternedRole("broken")))
		require.NoError(t, err, "repairing the stored template must stay possible")
	})
}

// TestRoleSpecHasPatternCoversEveryPatternField keeps HasPattern in sync with
// the Pattern type itself: the test enumerates the struct through reflection,
// so a pattern variant added without extending HasPattern fails here instead
// of silently letting new-pattern roles count as pattern-less.
func TestRoleSpecHasPatternCoversEveryPatternField(t *testing.T) {
	patternType := reflect.TypeOf(Pattern{})
	require.NotZero(t, patternType.NumField())
	for i := 0; i < patternType.NumField(); i++ {
		field := patternType.Field(i)
		require.Equal(t, reflect.Pointer, field.Type.Kind(),
			"a pattern variant must stay an optional pointer field")
		role := RoleSpec{}
		reflect.ValueOf(&role.Pattern).Elem().Field(i).Set(reflect.New(field.Type.Elem()))
		assert.True(t, role.HasPattern(), "HasPattern misses Pattern.%s", field.Name)
	}

	// The workload-type annotation does not substitute for a pattern: the
	// controller dispatches on it, but still needs a pattern to construct.
	typed := patternlessRole("worker")
	typed.Annotations = map[string]string{
		constants.RoleWorkloadTypeAnnotationKey: constants.RoleInstanceSetWorkloadType,
	}
	assert.False(t, typed.HasPattern())
	assert.False(t, (&RoleSpec{Name: "worker"}).HasPattern())
}

// TestPatternlessRoleCheckGatesOnRequestVersion pins the scope of the check to
// requests submitted through v1alpha2. v0.10 no longer serves v1alpha1, so a
// v1alpha1 request no longer reaches the webhook; these cases pin the gate's
// version discrimination defensively. Historically a v1alpha1 request could
// carry its pattern in the v1alpha1-dialect template field, which the typed
// decode drops: a cluster with the conversion webhook delivered the request
// converted -- with the pattern visible and the check a no-op -- while
// conversion-less CRDs delivered the raw dialect shape. The raw
// v1alpha1-dialect write through the v1alpha2 endpoint is the case the check
// rejects, and only the request version tells the two apart.
func TestPatternlessRoleCheckGatesOnRequestVersion(t *testing.T) {
	rbgResource := metav1.GroupVersionResource{
		Group: GroupVersion.Group, Version: GroupVersion.Version, Resource: "rolebasedgroups",
	}
	request := func(requestedVersion string) context.Context {
		req := admissionv1.AdmissionRequest{Resource: rbgResource}
		if requestedVersion != "" {
			// The API server fills Resource with the webhook rule's version and
			// RequestResource with the version the request was made through.
			requested := rbgResource
			requested.Version = requestedVersion
			req.RequestResource = &requested
		}
		return admission.NewContextWithRequest(context.Background(), admission.Request{AdmissionRequest: req})
	}
	v1alpha1Request := request("v1alpha1")

	t.Run("a v1alpha1 request is not checked", func(t *testing.T) {
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t)}
		_, err := v.ValidateCreate(v1alpha1Request, rbgWithRoles(patternlessRole("worker")))
		require.NoError(t, err, "the pattern may be expressed in v1alpha1-dialect fields")
		_, err = v.ValidateUpdate(
			v1alpha1Request,
			rbgWithRoles(patternedRole("worker")),
			rbgWithRoles(patternlessRole("worker")),
		)
		require.NoError(t, err)
	})

	t.Run("a v1alpha2 request is checked", func(t *testing.T) {
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t)}
		_, err := v.ValidateCreate(request(GroupVersion.Version), rbgWithRoles(patternlessRole("worker")))
		require.Error(t, err)
		// A request without RequestResource (no Equivalent match, or an older
		// API server) falls back to the rule version and is checked too.
		_, err = v.ValidateCreate(request(""), rbgWithRoles(patternlessRole("worker")))
		require.Error(t, err)
	})

	t.Run("a RoleBasedGroupSet v1alpha1 request is not checked", func(t *testing.T) {
		setResource := metav1.GroupVersionResource{
			Group: GroupVersion.Group, Version: GroupVersion.Version, Resource: "rolebasedgroupsets",
		}
		requested := setResource
		requested.Version = "v1alpha1"
		req := admissionv1.AdmissionRequest{Resource: setResource, RequestResource: &requested}
		ctx := admission.NewContextWithRequest(context.Background(), admission.Request{AdmissionRequest: req})
		v := &RoleBasedGroupSetValidator{}
		_, err := v.ValidateCreate(ctx, rbgSetWithRoles(patternlessRole("worker")))
		require.NoError(t, err)
	})
}
