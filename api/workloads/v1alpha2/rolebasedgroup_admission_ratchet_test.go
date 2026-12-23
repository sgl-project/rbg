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
	apps "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/rbgs/api/workloads/constants"
)

func templateWithoutContainers(name string) RoleTemplate {
	return RoleTemplate{Name: name}
}

func TestRatchetAllowsUpdatesToInvalidDiscoveryConfigVersions(t *testing.T) {
	base := &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "group"},
		Spec:       RoleBasedGroupSpec{Roles: []RoleSpec{patternedRole("worker")}},
	}
	oldRBG := base.DeepCopy()
	oldRBG.SetDiscoveryConfigVersion(constants.DiscoveryConfigVersion("v2"))

	updated := oldRBG.DeepCopy()
	updated.Labels = map[string]string{"team": "a"}
	validator := &RoleBasedGroupValidator{Client: fake.NewClientBuilder().Build()}
	_, err := validator.ValidateUpdate(context.Background(), oldRBG, updated)
	require.NoError(t, err, "a persisted invalid version must not block unrelated updates: %v", err)

	newlyInvalid := base.DeepCopy()
	newlyInvalid.SetDiscoveryConfigVersion(constants.DiscoveryConfigVersion("v2"))
	_, err = validator.ValidateUpdate(context.Background(), base, newlyInvalid)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported value")

	deleting := oldRBG.DeepCopy()
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	_, err = validator.ValidateUpdate(context.Background(), oldRBG, deleting)
	require.NoError(t, err, "deletion-carried updates must not be blocked by the version ratchet: %v", err)
}

func TestRatchetAllowsRBGSetUpdatesToInvalidDiscoveryConfigVersions(t *testing.T) {
	base := &RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: "set"},
		Spec: RoleBasedGroupSetSpec{
			Replicas: ptr.To(int32(1)),
		},
	}
	oldRBGS := base.DeepCopy()
	oldRBGS.Spec.GroupTemplate.Annotations = map[string]string{
		constants.DiscoveryConfigVersionAnnotationKey: "v2",
	}

	updated := oldRBGS.DeepCopy()
	updated.Labels = map[string]string{"team": "a"}
	validator := &RoleBasedGroupSetValidator{}
	_, err := validator.ValidateUpdate(context.Background(), oldRBGS, updated)
	require.NoError(t, err, "a persisted invalid set version must not block unrelated updates: %v", err)

	newlyInvalid := base.DeepCopy()
	newlyInvalid.Spec.GroupTemplate.Annotations = map[string]string{
		constants.DiscoveryConfigVersionAnnotationKey: "v2",
	}
	_, err = validator.ValidateUpdate(context.Background(), base, newlyInvalid)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsupported value")

	deleting := oldRBGS.DeepCopy()
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	_, err = validator.ValidateUpdate(context.Background(), oldRBGS, deleting)
	require.NoError(t, err, "deletion-carried set updates must not be blocked by the version ratchet: %v", err)
}

// A persisted object with two invalid templates must stay partially fixable:
// repairing one template leaves the other violation pre-existing, so the
// update is admitted even though the aggregate error string changed.
// Lifecycle violations are compared individually: an invalid role must not
// hide a newly introduced violation in another role, and repairing one role
// stays possible while the other violation remains pre-existing.
func TestRatchetRoleInstanceLifecycleViolations(t *testing.T) {
	ctx := context.Background()
	invalid := func(name, key string) RoleSpec {
		role := patternedRole(name)
		role.Lifecycle = &RoleInstanceLifecycle{
			PreUpdate: &RoleInstanceLifecycleHook{SignalLabels: map[string]string{key: "wait"}},
		}
		return role
	}

	oldRBG := &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "group"},
		Spec:       RoleBasedGroupSpec{Roles: []RoleSpec{invalid("worker", apps.ControllerRevisionHashLabelKey)}},
	}
	validator := &RoleBasedGroupValidator{Client: fake.NewClientBuilder().Build()}

	metadataOnly := oldRBG.DeepCopy()
	metadataOnly.Labels = map[string]string{"team": "a"}
	_, err := validator.ValidateUpdate(ctx, oldRBG, metadataOnly)
	require.NoError(t, err, "a persisted lifecycle violation must not block metadata updates: %v", err)

	added := oldRBG.DeepCopy()
	added.Spec.Roles = append(added.Spec.Roles, invalid("helper", "statefulset.kubernetes.io/pod-name"))
	_, err = validator.ValidateUpdate(ctx, oldRBG, added)
	require.Error(t, err, "a new violation on a second role must not be hidden by the first")
	require.Contains(t, err.Error(), "statefulset.kubernetes.io/pod-name")

	repaired := added.DeepCopy()
	repaired.Spec.Roles[0].Lifecycle.PreUpdate.SignalLabels = map[string]string{"example.com/update": "true"}
	_, err = validator.ValidateUpdate(ctx, added, repaired)
	require.NoError(t, err, "repairing one role while another violation stays pre-existing must be admitted: %v", err)

	// Violations are identified by role name, hook and signal key: reordering
	// roles keeps the exemption, while moving the violation to another role does not.
	ordered := &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "group"},
		Spec: RoleBasedGroupSpec{Roles: []RoleSpec{
			invalid("a", apps.ControllerRevisionHashLabelKey),
			patternedRole("b"),
		}},
	}
	reordered := ordered.DeepCopy()
	reordered.Spec.Roles = []RoleSpec{reordered.Spec.Roles[1], reordered.Spec.Roles[0]}
	_, err = validator.ValidateUpdate(ctx, ordered, reordered)
	require.NoError(t, err, "reordering roles must keep a persisted lifecycle violation ratcheted: %v", err)

	moved := ordered.DeepCopy()
	moved.Spec.Roles = []RoleSpec{
		invalid("b", apps.ControllerRevisionHashLabelKey),
		patternedRole("a"),
	}
	_, err = validator.ValidateUpdate(ctx, ordered, moved)
	require.Error(t, err, "moving the violation to another role must be rejected")
	require.Contains(t, err.Error(), "controller-owned label")

	// Removing an earlier valid role must not change a later role's violation identity.
	earlierRole := &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "group"},
		Spec: RoleBasedGroupSpec{Roles: []RoleSpec{
			patternedRole("a"),
			invalid("b", apps.ControllerRevisionHashLabelKey),
		}},
	}
	withoutEarlier := earlierRole.DeepCopy()
	withoutEarlier.Spec.Roles = []RoleSpec{withoutEarlier.Spec.Roles[1]}
	_, err = validator.ValidateUpdate(ctx, earlierRole, withoutEarlier)
	require.NoError(t, err, "removing an earlier role must keep the later role's violation ratcheted: %v", err)
}

func TestRatchetRBGSetRoleInstanceLifecycleViolations(t *testing.T) {
	ctx := context.Background()
	invalid := func(name, key string) RoleSpec {
		role := patternedRole(name)
		role.Lifecycle = &RoleInstanceLifecycle{
			PreUpdate: &RoleInstanceLifecycleHook{SignalLabels: map[string]string{key: "wait"}},
		}
		return role
	}
	oldSet := rbgSetWithRoles(invalid("worker", apps.ControllerRevisionHashLabelKey))
	validator := &RoleBasedGroupSetValidator{}

	metadataOnly := oldSet.DeepCopy()
	metadataOnly.Labels = map[string]string{"team": "a"}
	_, err := validator.ValidateUpdate(ctx, oldSet, metadataOnly)
	require.NoError(t, err, "a persisted lifecycle violation must not block metadata updates: %v", err)

	added := oldSet.DeepCopy()
	added.Spec.GroupTemplate.Spec.Roles = append(added.Spec.GroupTemplate.Spec.Roles,
		invalid("helper", "statefulset.kubernetes.io/pod-name"))
	_, err = validator.ValidateUpdate(ctx, oldSet, added)
	require.Error(t, err, "a new violation on a second role must not be hidden by the first")
	require.Contains(t, err.Error(), "statefulset.kubernetes.io/pod-name")

	repaired := added.DeepCopy()
	repaired.Spec.GroupTemplate.Spec.Roles[0].Lifecycle.PreUpdate.SignalLabels = map[string]string{"example.com/update": "true"}
	_, err = validator.ValidateUpdate(ctx, added, repaired)
	require.NoError(t, err, "repairing one role while another violation stays pre-existing must be admitted: %v", err)

	// Violations are identified by role name, hook and signal key for RBGSet templates too.
	templateWithOrdered := rbgSetWithRoles(
		invalid("a", apps.ControllerRevisionHashLabelKey),
		patternedRole("b"),
	)
	reordered := templateWithOrdered.DeepCopy()
	reordered.Spec.GroupTemplate.Spec.Roles = []RoleSpec{
		reordered.Spec.GroupTemplate.Spec.Roles[1],
		reordered.Spec.GroupTemplate.Spec.Roles[0],
	}
	_, err = validator.ValidateUpdate(ctx, templateWithOrdered, reordered)
	require.NoError(t, err, "reordering template roles must keep a persisted lifecycle violation ratcheted: %v", err)

	moved := templateWithOrdered.DeepCopy()
	moved.Spec.GroupTemplate.Spec.Roles = []RoleSpec{
		invalid("b", apps.ControllerRevisionHashLabelKey),
		patternedRole("a"),
	}
	_, err = validator.ValidateUpdate(ctx, templateWithOrdered, moved)
	require.Error(t, err, "moving the violation to another template role must be rejected")
	require.Contains(t, err.Error(), "controller-owned label")

	earlierRole := rbgSetWithRoles(
		patternedRole("a"),
		invalid("b", apps.ControllerRevisionHashLabelKey),
	)
	withoutEarlier := earlierRole.DeepCopy()
	withoutEarlier.Spec.GroupTemplate.Spec.Roles = []RoleSpec{withoutEarlier.Spec.GroupTemplate.Spec.Roles[1]}
	_, err = validator.ValidateUpdate(ctx, earlierRole, withoutEarlier)
	require.NoError(t, err, "removing an earlier template role must keep the later role's violation ratcheted: %v", err)
}

func TestRatchetAllowsPartialTemplateRepairs(t *testing.T) {
	oldRBG := &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "group"},
		Spec:       RoleBasedGroupSpec{RoleTemplates: []RoleTemplate{templateWithoutContainers("a"), templateWithoutContainers("b")}},
	}
	newRBG := oldRBG.DeepCopy()
	newRBG.Spec.RoleTemplates[0].Template.Spec.Containers = []corev1.Container{{Name: "app"}}

	validator := &RoleBasedGroupValidator{Client: fake.NewClientBuilder().Build()}
	_, err := validator.ValidateUpdate(context.Background(), oldRBG, newRBG)
	require.NoError(t, err, "remaining pre-existing violations must be ratcheted: %v", err)

	// Introducing a fresh violation is still rejected.
	freshRBG := oldRBG.DeepCopy()
	freshRBG.Spec.RoleTemplates = append(freshRBG.Spec.RoleTemplates, templateWithoutContainers("c"))
	_, err = validator.ValidateUpdate(context.Background(), oldRBG, freshRBG)
	require.Error(t, err)
	require.Contains(t, err.Error(), `spec.roleTemplates[2].template.spec.containers`)
}

// ratchetUpdateableSpec must compare the old snapshot under its own ownership:
// otherwise a standalone object with excluded ordinals produces the same
// managed-placement violation in both snapshots, and the newly forbidden
// configuration is admitted as pre-existing.
func TestRatchetValidatesOldSnapshotWithItsOwnOwnership(t *testing.T) {
	controller := true
	owner := metav1.OwnerReference{APIVersion: GroupVersion.String(), Kind: "RoleBasedGroupSet", Name: "set", UID: "set-uid", Controller: &controller}

	standaloneWithExclusions := func() *RoleBasedGroup {
		role := patternedRole("worker")
		role.Annotations = map[string]string{constants.ExcludedOrdinalsAnnotationKey: "1"}
		return &RoleBasedGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "group"},
			Spec:       RoleBasedGroupSpec{Roles: []RoleSpec{role}},
		}
	}

	// Standalone with exclusions is valid on its own.
	validator := &RoleBasedGroupValidator{Client: fake.NewClientBuilder().Build()}
	_, err := validator.ValidateCreate(context.Background(), standaloneWithExclusions())
	require.NoError(t, err)

	// Adding the owner introduces the violation; it must not be ratcheted.
	managed := standaloneWithExclusions()
	managed.OwnerReferences = []metav1.OwnerReference{owner}
	_, err = validator.ValidateUpdate(context.Background(), standaloneWithExclusions(), managed)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not supported on RBGSet templates or RBGSet-managed RBGs")

	// A persisted managed violation stays updatable (ratcheted) and fixable.
	fixed := managed.DeepCopy()
	delete(fixed.Spec.Roles[0].Annotations, constants.ExcludedOrdinalsAnnotationKey)
	_, err = validator.ValidateUpdate(context.Background(), managed, fixed)
	require.NoError(t, err, "%v", err)
}
