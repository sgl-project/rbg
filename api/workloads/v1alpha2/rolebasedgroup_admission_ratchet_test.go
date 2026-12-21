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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/rbgs/api/workloads/constants"
)

func templateWithoutContainers(name string) RoleTemplate {
	return RoleTemplate{Name: name}
}

// TestRatchetKeysTheNegativePartitionViolationByRoleName covers a stored negative partition. The
// ratchet compares violation text across updates, so an index-keyed violation would reject a role
// whose position moved with its violation unchanged, and let a different role inherit the exemption
// at the same position.
func TestRatchetKeysTheNegativePartitionViolationByRoleName(t *testing.T) {
	withNegativePartition := func(role RoleSpec) RoleSpec {
		role.RolloutStrategy = &RolloutStrategy{
			Type: RollingUpdateStrategyType,
			RollingUpdate: &RollingUpdate{
				Partition: ptr.To(intstr.FromInt32(-1)),
			},
		}
		return role
	}
	stored := &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "group"},
		Spec: RoleBasedGroupSpec{Roles: []RoleSpec{
			patternedRole("a"),
			withNegativePartition(patternedRole("b")),
		}},
	}
	validator := &RoleBasedGroupValidator{Client: fake.NewClientBuilder().Build()}
	ctx := context.Background()

	// Removing role a moves b to index zero. Its violation is the one already stored, so the update
	// has to be admitted.
	reordered := stored.DeepCopy()
	reordered.Spec.Roles = []RoleSpec{reordered.Spec.Roles[1]}
	_, err := validator.ValidateUpdate(ctx, stored, reordered)
	require.NoError(t, err, "a role whose violation is unchanged must not be rejected because its index moved")

	// A different role at the same index carrying the same invalid value is a new violation.
	replaced := stored.DeepCopy()
	replaced.Spec.Roles[1] = withNegativePartition(patternedRole("c"))
	_, err = validator.ValidateUpdate(ctx, stored, replaced)
	require.Error(t, err, "a newly invalid role must be rejected even at the index the stored one occupies")
	require.Contains(t, err.Error(), `name="c"`)
}

// TestNegativePartitionCheckedAtZeroReplicas covers the replica-dependent skip. A role at zero
// replicas stored partition -1 because the sign check sat behind that skip; scaling it back to one
// then made the unchanged partition read as a newly introduced violation, and the ratchet rejected
// the scale-up.
func TestNegativePartitionCheckedAtZeroReplicas(t *testing.T) {
	zeroReplicas := func(name string, partition int32) RoleSpec {
		role := patternedRole(name)
		role.Replicas = ptr.To(int32(0))
		role.RolloutStrategy = &RolloutStrategy{
			Type: RollingUpdateStrategyType,
			RollingUpdate: &RollingUpdate{
				Partition: ptr.To(intstr.FromInt32(partition)),
			},
		}
		return role
	}

	// Creation at zero replicas with a negative partition is rejected at its source.
	invalid := rbgWithRoles(zeroReplicas("a", -1))
	validator := &RoleBasedGroupValidator{Client: fake.NewClientBuilder().Build()}
	_, err := validator.ValidateCreate(context.Background(), invalid)
	require.Error(t, err, "a negative partition must be rejected even at zero replicas")
	require.Contains(t, err.Error(), `name="a"`)

	// A role scaled from zero to one keeps its stored partition, so the ratchet must not read the
	// unchanged violation as a new one.
	stored := rbgWithRoles(zeroReplicas("a", -1))
	scaled := stored.DeepCopy()
	scaled.Spec.Roles[0].Replicas = ptr.To(int32(1))
	_, err = validator.ValidateUpdate(context.Background(), stored, scaled)
	require.NoError(t, err, "a stored negative partition must not block the scale-up: %v", err)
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
