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

// patternedRole returns a role that carries a standalonePattern.
func patternedRole(name string) RoleSpec {
	return RoleSpec{
		Name:     name,
		Replicas: ptr.To(int32(1)),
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
}

func TestRoleBasedGroupValidator_RejectsNewPatternlessRoles(t *testing.T) {
	ctx := context.Background()
	forBothDeprecatedModes(t, func(t *testing.T, enableDeprecated bool) {
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t), EnableDeprecatedWorkloadTypes: enableDeprecated}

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
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t), EnableDeprecatedWorkloadTypes: enableDeprecated}
		_, err := v.ValidateCreate(ctx, rbgWithRoles(roles...))
		require.NoError(t, err)
	})
}

func TestRoleBasedGroupSetValidator_RejectsNewPatternlessRoles(t *testing.T) {
	ctx := context.Background()
	forBothDeprecatedModes(t, func(t *testing.T, enableDeprecated bool) {
		v := &RoleBasedGroupSetValidator{EnableDeprecatedWorkloadTypes: enableDeprecated}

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

// TestPatternlessRoleCheckMirrorsControllerDispatch documents that the pattern
// presence check tests the same fields the reconciler's constructor switch
// dispatches on, so what admission rejects is exactly what the controller
// cannot construct.
func TestPatternlessRoleCheckMirrorsControllerDispatch(t *testing.T) {
	assert.False(t, roleHasPattern(&RoleSpec{Name: "worker"}))
	assert.True(t, roleHasPattern(&RoleSpec{
		Pattern: Pattern{StandalonePattern: &StandalonePattern{}},
	}))
	assert.True(t, roleHasPattern(&RoleSpec{
		Pattern: Pattern{LeaderWorkerPattern: &LeaderWorkerPattern{}},
	}))
	assert.True(t, roleHasPattern(&RoleSpec{
		Pattern: Pattern{CustomComponentsPattern: &CustomComponentsPattern{}},
	}))
	// The workload-type annotation does not substitute for a pattern: the
	// controller dispatches on it, but still needs a pattern to construct.
	typed := patternlessRole("worker")
	typed.Annotations = map[string]string{
		constants.RoleWorkloadTypeAnnotationKey: constants.RoleInstanceSetWorkloadType,
	}
	assert.False(t, roleHasPattern(&typed))
}

// TestPatternlessRoleCheckGatesOnRequestVersion pins the scope of the check to
// requests submitted through v1alpha2. A v1alpha1 request may carry its pattern
// in the v1alpha1-dialect template field, which the typed decode drops: a
// cluster with the conversion webhook delivers the request converted -- with
// the pattern visible and the check a no-op -- while conversion-less CRDs
// deliver the raw dialect shape. The raw v1alpha1-dialect write through the
// v1alpha2 endpoint is the case the check rejects, and only the request
// version tells the two apart.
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
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t), EnableDeprecatedWorkloadTypes: true}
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
		v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t), EnableDeprecatedWorkloadTypes: true}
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
		v := &RoleBasedGroupSetValidator{EnableDeprecatedWorkloadTypes: true}
		_, err := v.ValidateCreate(ctx, rbgSetWithRoles(patternlessRole("worker")))
		require.NoError(t, err)
	})
}
