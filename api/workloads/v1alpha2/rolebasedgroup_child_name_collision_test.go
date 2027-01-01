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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// collisionRBG is the reproduction: a group name long enough that two long role
// names are cut at the same point, so both roles resolve to one child name.
func collisionRBG() *RoleBasedGroup {
	return &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "serving-" + strings.Repeat("a", 30), Namespace: "default"},
		Spec: RoleBasedGroupSpec{Roles: []RoleSpec{
			patternedRole("worker-" + strings.Repeat("x", 26) + "-blue"),
			patternedRole("worker-" + strings.Repeat("x", 26) + "-green"),
		}},
	}
}

// distinctRBG has the same group name but two role names that differ before the
// cut, so nothing collides.
func distinctRBG() *RoleBasedGroup {
	return &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "serving-" + strings.Repeat("a", 30), Namespace: "default"},
		Spec: RoleBasedGroupSpec{Roles: []RoleSpec{
			patternedRole("worker-" + strings.Repeat("x", 26) + "-blue"),
			patternedRole("worker-" + strings.Repeat("y", 26) + "-green"),
		}},
	}
}

func TestValidateRoleChildNameCollisions(t *testing.T) {
	t.Run("two roles resolve to one workload name", func(t *testing.T) {
		rbg := collisionRBG()

		// Both role names are ordinary DNS labels and differ only after byte 63.
		assert.Equal(t,
			rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			rbg.GetWorkloadName(&rbg.Spec.Roles[1]))

		err := ValidateRoleChildNameCollisions(rbg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "generated workload name")
		assert.Contains(t, err.Error(), `spec.roles[0] (role "worker-`)
		assert.Contains(t, err.Error(), `spec.roles[1] (role "worker-`)
		assert.Contains(t, err.Error(), `"`+rbg.GetWorkloadName(&rbg.Spec.Roles[0])+`"`)
	})

	t.Run("service names collide where workload names differ", func(t *testing.T) {
		// A 39-byte group prefix leaves 24 bytes of each role name under the
		// workload cut and 22 under the service cut, which carries an "s-" prefix.
		role := func(suffix string) RoleSpec {
			return patternedRole(strings.Repeat("x", 22) + suffix)
		}
		rbg := &RoleBasedGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "serving-" + strings.Repeat("a", 30), Namespace: "default"},
			Spec:       RoleBasedGroupSpec{Roles: []RoleSpec{role("ab"), role("ac")}},
		}
		require.NotEqual(t,
			rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			rbg.GetWorkloadName(&rbg.Spec.Roles[1]))
		require.Equal(t,
			rbg.GetServiceName(&rbg.Spec.Roles[0]),
			rbg.GetServiceName(&rbg.Spec.Roles[1]))

		err := ValidateRoleChildNameCollisions(rbg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "generated service name")
		assert.NotContains(t, err.Error(), "generated workload name")
	})

	t.Run("distinct names are admitted", func(t *testing.T) {
		require.NoError(t, ValidateRoleChildNameCollisions(distinctRBG()))
	})

	t.Run("a single role cannot collide", func(t *testing.T) {
		rbg := collisionRBG()
		rbg.Spec.Roles = rbg.Spec.Roles[:1]
		require.NoError(t, ValidateRoleChildNameCollisions(rbg))
	})
}

func TestRoleBasedGroupValidator_ValidateCreate_RejectsChildNameCollision(t *testing.T) {
	v := &RoleBasedGroupValidator{}

	_, err := v.ValidateCreate(context.Background(), collisionRBG())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "generated workload name")

	_, err = v.ValidateCreate(context.Background(), distinctRBG())
	require.NoError(t, err)
}

// A group persisted before this check existed must stay updatable and fixable:
// the collision is pre-existing, so it is ratcheted, and only a newly
// introduced one is rejected.
func TestRatchetAllowsUpdatesToPersistedChildNameCollision(t *testing.T) {
	v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t)}

	oldRBG := collisionRBG()
	updated := oldRBG.DeepCopy()
	updated.Labels = map[string]string{"team": "a"}
	_, err := v.ValidateUpdate(context.Background(), oldRBG, updated)
	require.NoError(t, err, "a persisted collision must not block unrelated updates: %v", err)

	clean := distinctRBG()
	newlyColliding := clean.DeepCopy()
	newlyColliding.Spec.Roles[1] = patternedRole("worker-" + strings.Repeat("x", 26) + "-green")
	_, err = v.ValidateUpdate(context.Background(), clean, newlyColliding)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "generated workload name")
}

// collidingRoles returns count roles whose names all share the bytes before the
// 63-byte cut, so every one of them resolves to the same child name.
func collidingRoles(count int) []RoleSpec {
	suffixes := []string{"-blue", "-green", "-red"}
	roles := make([]RoleSpec, 0, count)
	for i := 0; i < count && i < len(suffixes); i++ {
		roles = append(roles, patternedRole("worker-"+strings.Repeat("x", 26)+suffixes[i]))
	}
	return roles
}

func collisionGroup(roles ...RoleSpec) *RoleBasedGroup {
	return &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "serving-" + strings.Repeat("a", 30), Namespace: "default"},
		Spec:       RoleBasedGroupSpec{Roles: roles},
	}
}

// The ratchet compares the collision itself, not the diagnostic text that reports
// it. Repairing a stored collision leaves the surviving roles colliding under the
// same child name with a different owner and different role indices, which is a
// partial repair and must stay allowed; adding a collider is a new violation.
func TestRatchetComparesChildNameCollisionMembership(t *testing.T) {
	v := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t)}

	t.Run("removing the first of three colliders is a repair", func(t *testing.T) {
		oldRBG := collisionGroup(collidingRoles(3)...)
		require.Error(t, ValidateRoleChildNameCollisions(oldRBG))

		updated := oldRBG.DeepCopy()
		updated.Spec.Roles = updated.Spec.Roles[1:]
		require.Error(t, ValidateRoleChildNameCollisions(updated), "the surviving pair still collides")

		_, err := v.ValidateUpdate(context.Background(), oldRBG, updated)
		require.NoError(t, err, "a partial repair must not be rejected as a new collision: %v", err)
	})

	t.Run("removing an unrelated preceding role shifts indices only", func(t *testing.T) {
		oldRBG := collisionGroup(append([]RoleSpec{patternedRole("head")}, collidingRoles(2)...)...)
		updated := oldRBG.DeepCopy()
		updated.Spec.Roles = updated.Spec.Roles[1:]
		require.Error(t, ValidateRoleChildNameCollisions(updated), "the shifted pair still collides")

		_, err := v.ValidateUpdate(context.Background(), oldRBG, updated)
		require.NoError(t, err, "a shifted collision is the same collision: %v", err)
	})

	t.Run("adding a collider to an already-invalid group is rejected", func(t *testing.T) {
		oldRBG := collisionGroup(collidingRoles(2)...)
		updated := oldRBG.DeepCopy()
		updated.Spec.Roles = append(updated.Spec.Roles, collidingRoles(3)[2])

		_, err := v.ValidateUpdate(context.Background(), oldRBG, updated)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "generated workload name")
		assert.Contains(t, err.Error(), "generated service name")
	})
}
