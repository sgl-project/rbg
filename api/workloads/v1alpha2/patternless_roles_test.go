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
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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

// TestRoleBasedGroupValidator_ValidateCreate_SetChildInheritsPatternlessRoles
// pins the availability half of the pattern-less check. A set re-creates a
// deleted child from its stored template, and a Recreate rollout deletes the
// child before re-creating it, so a mixed stored template -- one pattern-less
// role beside healthy ones -- must keep its replacement child admitted: the
// healthy roles reconcile independently of the role no reconciler can render,
// and rejecting the replacement would delete them with it. A user-facing
// create, or a template the verified parent does not account for, stays
// rejected.
func TestRoleBasedGroupValidator_ValidateCreate_SetChildInheritsPatternlessRoles(t *testing.T) {
	forBothDeprecatedModes(t, func(t *testing.T, enableDeprecated bool) {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		require.NoError(t, AddToScheme(scheme))

		mixedRoles := func() []RoleSpec {
			return []RoleSpec{patternlessRole("broken"), patternedRole("healthy")}
		}
		parent := func(roles ...RoleSpec) *RoleBasedGroupSet {
			set := rbgSetWithRoles(roles...)
			set.Name = "set"
			set.UID = "parent-uid"
			return set
		}
		controllerRef := func(p *RoleBasedGroupSet) *metav1.OwnerReference {
			return &metav1.OwnerReference{
				APIVersion: GroupVersion.String(), Kind: "RoleBasedGroupSet",
				Name: p.Name, UID: p.UID, Controller: ptr.To(true),
			}
		}
		child := func(owner *metav1.OwnerReference, roles ...RoleSpec) *RoleBasedGroup {
			child := rbgWithRoles(roles...)
			child.Name = "set-0"
			if owner != nil {
				child.OwnerReferences = []metav1.OwnerReference{*owner}
			}
			return child
		}
		newValidator := func(objects ...client.Object) *RoleBasedGroupValidator {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			return &RoleBasedGroupValidator{Client: c, APIReader: c, EnableDeprecatedWorkloadTypes: enableDeprecated}
		}

		t.Run("a replacement child of a mixed template is admitted", func(t *testing.T) {
			p := parent(mixedRoles()...)
			v := newValidator(p)
			_, err := v.ValidateCreate(ctx, child(controllerRef(p), mixedRoles()...))
			require.NoError(t, err, "the healthy roles must not go down with the pattern-less one")
		})

		t.Run("a create without an owner reference is rejected", func(t *testing.T) {
			v := newValidator(parent(mixedRoles()...))
			_, err := v.ValidateCreate(ctx, child(nil, mixedRoles()...))
			require.Error(t, err)
			assert.Contains(t, err.Error(), `spec.roles[0] (role "broken"): no deployment pattern is set`)
		})

		t.Run("a forged owner UID grants nothing", func(t *testing.T) {
			p := parent(mixedRoles()...)
			ref := controllerRef(p)
			ref.UID = "forged-uid"
			v := newValidator(p)
			_, err := v.ValidateCreate(ctx, child(ref, mixedRoles()...))
			require.Error(t, err)
		})

		t.Run("a template role that gained a pattern grants nothing", func(t *testing.T) {
			// The template was repaired for the same role name: the child's
			// pattern-less role is a new use again, not an inherited one.
			p := parent(patternedRole("broken"), patternedRole("healthy"))
			v := newValidator(p)
			_, err := v.ValidateCreate(ctx, child(controllerRef(p), mixedRoles()...))
			require.Error(t, err)
		})

		t.Run("an unrelated pattern-less role is not exempted by name overlap", func(t *testing.T) {
			// Only the healthy role is accounted for; the pattern-less claim
			// has no matching template role.
			p := parent(patternedRole("healthy"))
			v := newValidator(p)
			_, err := v.ValidateCreate(ctx, child(controllerRef(p), mixedRoles()...))
			require.Error(t, err)
		})
	})
}

// During a partitioned rollout a set re-creates a missing child below the
// partition from the held ControllerRevision its groupset-revision label names,
// and that revision can still carry the pattern-less role the live template has
// since been repaired out of. The exemption has to accept it, with the same
// owner verification as the parent; only revisions the parent's status names
// are templates the set builds from, so retained history grants nothing.
func TestRoleBasedGroupValidator_SetChildFromHeldRevisionPatternless(t *testing.T) {
	forBothDeprecatedModes(t, func(t *testing.T, enableDeprecated bool) {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		require.NoError(t, AddToScheme(scheme))
		require.NoError(t, appsv1.AddToScheme(scheme))

		const heldName = "rbgs-held"
		// The live template has been repaired; the held revision has not.
		parent := rbgSetWithRoles(patternedRole("worker"))
		parent.UID = "parent-uid"
		revision := func(name string, ownerUID types.UID, roles ...RoleSpec) *appsv1.ControllerRevision {
			data, err := json.Marshal(&RoleBasedGroupTemplateSpec{Spec: RoleBasedGroupSpec{Roles: roles}})
			require.NoError(t, err)
			return &appsv1.ControllerRevision{
				ObjectMeta: metav1.ObjectMeta{
					Name: name, Namespace: parent.Namespace,
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: GroupVersion.String(), Kind: "RoleBasedGroupSet",
						Name: parent.Name, UID: ownerUID, Controller: ptr.To(true),
					}},
				},
				Data:     runtime.RawExtension{Raw: data},
				Revision: 1,
			}
		}
		held := revision(heldName, parent.UID, patternlessRole("worker"))
		retained := revision("rbgs-retained", parent.UID, patternlessRole("worker"))
		foreign := revision("rbgs-foreign", "other-set-uid", patternlessRole("worker"))

		statusNaming := func(name string) *RoleBasedGroupSet {
			p := parent.DeepCopy()
			p.Status.CurrentRevision = name
			p.Status.UpdateRevision = "rbgs-live"
			return p
		}
		newValidatorFor := func(p *RoleBasedGroupSet, objects ...client.Object) *RoleBasedGroupValidator {
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(append([]client.Object{p, held, retained, foreign}, objects...)...).
				Build()
			return &RoleBasedGroupValidator{Client: c, APIReader: c, EnableDeprecatedWorkloadTypes: enableDeprecated}
		}
		child := func(revision string) *RoleBasedGroup {
			c := rbgWithRoles(patternlessRole("worker"))
			c.Name = parent.Name + "-0"
			c.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: GroupVersion.String(), Kind: "RoleBasedGroupSet",
				Name: parent.Name, UID: parent.UID, Controller: ptr.To(true),
			}}
			if revision != "" {
				c.Labels = map[string]string{constants.GroupSetRevisionLabelKey: revision}
			}
			return c
		}

		t.Run("a child re-created from the held revision is admitted", func(t *testing.T) {
			v := newValidatorFor(statusNaming(heldName))
			_, err := v.ValidateCreate(ctx, child(heldName))
			require.NoError(t, err)
		})

		t.Run("the held revision named as the update revision is admitted too", func(t *testing.T) {
			p := parent.DeepCopy()
			p.Status.CurrentRevision = "rbgs-older"
			p.Status.UpdateRevision = heldName
			v := newValidatorFor(p)
			_, err := v.ValidateCreate(ctx, child(heldName))
			require.NoError(t, err)
		})

		t.Run("a retained revision the status does not name grants nothing", func(t *testing.T) {
			v := newValidatorFor(statusNaming(heldName))
			_, err := v.ValidateCreate(ctx, child("rbgs-retained"))
			require.Error(t, err)
		})

		t.Run("a revision of another set grants nothing", func(t *testing.T) {
			v := newValidatorFor(statusNaming(heldName))
			_, err := v.ValidateCreate(ctx, child("rbgs-foreign"))
			require.Error(t, err)
		})

		t.Run("a child without a revision label is checked against the live template only", func(t *testing.T) {
			v := newValidatorFor(statusNaming(heldName))
			_, err := v.ValidateCreate(ctx, child(""))
			require.Error(t, err)
		})
	})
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
