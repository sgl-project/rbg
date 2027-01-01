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

package webhook

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappers "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// rbgValidatingWebhookName is the rule that carries ValidateCreate and the update
// ratchet for RoleBasedGroup. Seeding a persisted violation means taking this rule out
// of force, creating the object, and putting it back.
const rbgValidatingWebhookName = "vrolebasedgroup.kb.io"

// childNameCollisionSuite drives the collision check through a real API server with the
// admission webhooks installed, so the installed dispatch, the schema check and the
// old/new object delivery are exercised rather than the validator function alone.
var _ = Describe("Child name collision admission", func() {
	var namespace string
	BeforeEach(func() {
		namespace = fmt.Sprintf("child-name-admission-%d", time.Now().UnixNano())
		testutil.CreateNamespace(namespace)
	})
	AfterEach(func() { testutil.DeleteNamespace(namespace) })

	It("rejects a schema-valid create whose roles resolve to one child name", func() {
		group := collisionGroup(namespace, collisionSuffixes(2)...)
		err := testutil.K8sClient.Create(testutil.Ctx, group)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "the create must be rejected by admission, not admitted: %v", err)
		// The collision itself, not the wording of the message: the grouped diagnostic is
		// asserted separately below, so this spec stays a behaviour control.
		Expect(err.Error()).To(ContainSubstring("generated workload name"))
	})

	It("reports the collision once per child kind and name", func() {
		group := collisionGroup(namespace, collisionSuffixes(2)...)
		err := testutil.K8sClient.Create(testutil.Ctx, group)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		// Diagnostic wording only: this is not a behaviour control.
		Expect(err.Error()).To(ContainSubstring("shared by more than one role"))
		Expect(err.Error()).To(ContainSubstring("spec.roles[0] (role \"worker-"))
		Expect(err.Error()).To(ContainSubstring("spec.roles[1] (role \"worker-"))
	})

	It("rejects a clean group that is updated into a collision", func() {
		clean := shortNameGroup(namespace, "alpha", "beta")
		Expect(testutil.K8sClient.Create(testutil.Ctx, clean)).To(Succeed())

		updated := getGroup(clean.Name, namespace)
		// Two long role names that share the bytes before the 63-byte cut.
		updated.Spec.Roles = collidingRoles(collisionSuffixes(2)...)
		err := testutil.K8sClient.Update(testutil.Ctx, updated)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("generated workload name"))
	})

	It("accepts distinct role names on create and on update, so the rejections are not vacuous", func() {
		clean := shortNameGroup(namespace, "alpha", "beta")
		Expect(testutil.K8sClient.Create(testutil.Ctx, clean)).To(Succeed())

		updated := getGroup(clean.Name, namespace)
		updated.Spec.Roles = shortRoles("gamma", "delta")
		Expect(testutil.K8sClient.Update(testutil.Ctx, updated)).To(Succeed())
	})

	It("accepts long role names that differ before the cut, so the rejection is about colliding names", func() {
		// Both names are long enough to be cut at 63 bytes, but they differ well before
		// that point, so nothing collides. Without this, a blanket denial of long names
		// would look like a working collision check.
		group := wrappers.BuildBasicRoleBasedGroup(collisionGroupName(), namespace).WithRoles([]workloadsv1alpha2.RoleSpec{
			wrappers.BuildStandaloneRole("worker-" + strings.Repeat("x", 26) + "-blue").WithReplicas(1).Obj(),
			wrappers.BuildStandaloneRole("worker-" + strings.Repeat("y", 26) + "-green").WithReplicas(1).Obj(),
		}).Obj()
		Expect(testutil.K8sClient.Create(testutil.Ctx, group)).To(Succeed())

		updated := getGroup(group.Name, namespace)
		updated.Spec.Roles = []workloadsv1alpha2.RoleSpec{
			wrappers.BuildStandaloneRole("worker-" + strings.Repeat("z", 26) + "-blue").WithReplicas(1).Obj(),
			wrappers.BuildStandaloneRole("worker-" + strings.Repeat("w", 26) + "-green").WithReplicas(1).Obj(),
		}
		Expect(testutil.K8sClient.Update(testutil.Ctx, updated)).To(Succeed())
	})

	It("accepts a metadata-only update of a persisted collision", func() {
		seeded := collisionGroup(namespace, collisionSuffixes(2)...)
		seedStoredGroup(seeded)

		updated := getGroup(seeded.Name, namespace)
		updated.Labels = map[string]string{"team": "a"}
		Expect(testutil.K8sClient.Update(testutil.Ctx, updated)).To(Succeed(),
			"a collision that predates the check must not block an unrelated update")
	})

	It("accepts repairing a persisted collision by removing the first of three colliders", func() {
		seeded := collisionGroup(namespace, collisionSuffixes(3)...)
		seedStoredGroup(seeded)

		updated := getGroup(seeded.Name, namespace)
		updated.Spec.Roles = updated.Spec.Roles[1:]
		Expect(testutil.K8sClient.Update(testutil.Ctx, updated)).To(Succeed(),
			"the surviving pair collided before the update, so the repair introduces nothing new")
	})

	It("rejects a newly added collider on a persisted collision", func() {
		seeded := collisionGroup(namespace, collisionSuffixes(2)...)
		seedStoredGroup(seeded)

		updated := getGroup(seeded.Name, namespace)
		updated.Spec.Roles = append(updated.Spec.Roles, collidingRoles(collisionSuffixes(3)...)[2])
		err := testutil.K8sClient.Update(testutil.Ctx, updated)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("generated workload name"))
	})
})

// collisionSuffixes names the roles of a colliding group: the group prefix is long
// enough that these role names differ only after the 63-byte cut.
func collisionSuffixes(count int) []string {
	names := []string{"blue", "green", "red"}
	return names[:count]
}

func collidingRoles(suffixes ...string) []workloadsv1alpha2.RoleSpec {
	roles := make([]workloadsv1alpha2.RoleSpec, 0, len(suffixes))
	for _, suffix := range suffixes {
		roles = append(roles, wrappers.BuildStandaloneRole("worker-"+strings.Repeat("x", 26)+"-"+suffix).
			WithReplicas(1).Obj())
	}
	return roles
}

// collisionGroupName is long enough that a role name is cut at byte 63, which is what
// makes two roles that share their first bytes resolve to one child name.
func collisionGroupName() string { return "serving-" + strings.Repeat("a", 30) }

// shortRoles names roles that differ well before the 63-byte cut, so their child names
// stay distinct. The control cases need these: a long role name collides with every
// other long name of the same shape.
func shortRoles(names ...string) []workloadsv1alpha2.RoleSpec {
	roles := make([]workloadsv1alpha2.RoleSpec, 0, len(names))
	for _, name := range names {
		roles = append(roles, wrappers.BuildStandaloneRole(name).WithReplicas(1).Obj())
	}
	return roles
}

func shortNameGroup(namespace string, names ...string) *workloadsv1alpha2.RoleBasedGroup {
	return wrappers.BuildBasicRoleBasedGroup(collisionGroupName(), namespace).
		WithRoles(shortRoles(names...)).Obj()
}

func collisionGroup(namespace string, suffixes ...string) *workloadsv1alpha2.RoleBasedGroup {
	return wrappers.BuildBasicRoleBasedGroup(collisionGroupName(), namespace).
		WithRoles(collidingRoles(suffixes...)).Obj()
}

// probeGroup is a fresh colliding group for the enforcement probe: a unique name in the
// same namespace, still long enough for the roles to collide.
func probeGroup(namespace string) *workloadsv1alpha2.RoleBasedGroup {
	return wrappers.BuildBasicRoleBasedGroup(
		fmt.Sprintf("%s-%d", collisionGroupName(), time.Now().UnixNano()), namespace).
		WithRoles(collidingRoles(collisionSuffixes(2)...)).Obj()
}

func getGroup(name, namespace string) *workloadsv1alpha2.RoleBasedGroup {
	group := &workloadsv1alpha2.RoleBasedGroup{}
	Expect(testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: name, Namespace: namespace}, group)).To(Succeed())
	return group
}

// seedStoredGroup persists a group the webhook rejects, the way an upgrade leaves one
// behind: the RoleBasedGroup rule is taken out of force, the object is created, the rule
// is put back, and enforcement is polled until a fresh create of a collision fails again.
func seedStoredGroup(group *workloadsv1alpha2.RoleBasedGroup) {
	config := getValidatingWebhookConfiguration()
	kept := make([]admissionregistrationv1.ValidatingWebhook, 0, len(config.Webhooks))
	var rule *admissionregistrationv1.ValidatingWebhook
	for i := range config.Webhooks {
		if config.Webhooks[i].Name == rbgValidatingWebhookName {
			entry := config.Webhooks[i]
			rule = &entry
			continue
		}
		kept = append(kept, config.Webhooks[i])
	}
	Expect(rule).NotTo(BeNil(), "the test webhook configuration must carry the %s rule", rbgValidatingWebhookName)

	// Register the restore before the write that removes the rule, so a failed spec
	// cannot leave the shared configuration without it.
	DeferCleanup(func() { restoreRBGRule(*rule, group.Namespace) })

	config.Webhooks = kept
	Expect(testutil.K8sClient.Update(testutil.Ctx, config)).To(Succeed())

	// The API server caches admission state briefly, so the create can still be denied
	// right after the rule is removed.
	Eventually(func() error {
		err := testutil.K8sClient.Create(testutil.Ctx, group)
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}, 30*time.Second, 250*time.Millisecond).Should(Succeed(),
		"with the RoleBasedGroup rule removed the violating object has to be accepted")

	restoreRBGRule(*rule, group.Namespace)
}

// restoreRBGRule puts the rule back if it is missing and waits until a probe create with a
// collision is denied again, so the caller knows enforcement is live rather than assuming
// the API server has picked the configuration up. It is idempotent.
func restoreRBGRule(rule admissionregistrationv1.ValidatingWebhook, namespace string) {
	config := getValidatingWebhookConfiguration()
	present := false
	for _, entry := range config.Webhooks {
		if entry.Name == rbgValidatingWebhookName {
			present = true
			break
		}
	}
	if !present {
		config.Webhooks = append(config.Webhooks, rule)
		Expect(testutil.K8sClient.Update(testutil.Ctx, config)).To(Succeed())
	}

	ns := &corev1.Namespace{}
	if err := testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: namespace}, ns); err != nil ||
		ns.DeletionTimestamp != nil {
		return
	}

	Eventually(func() error {
		probe := probeGroup(namespace)
		// A dry-run probe: an admitted probe must not leave a stored object behind, and the
		// installed RoleBasedGroup webhook declares SideEffects None.
		err := testutil.K8sClient.Create(testutil.Ctx, probe, client.DryRunAll)
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), "generated workload name") {
			return nil
		}
		if err == nil {
			return fmt.Errorf("the probe create was admitted, so the rule is not in force yet")
		}
		return fmt.Errorf("the probe create failed for an unexpected reason: %w", err)
	}, 30*time.Second, 250*time.Millisecond).Should(Succeed())
}
