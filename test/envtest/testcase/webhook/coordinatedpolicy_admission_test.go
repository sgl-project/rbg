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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

const coordinatedPolicyWebhookName = "vcoordinatedpolicy.kb.io"

var _ = Describe("CoordinatedPolicy admission", func() {
	var namespace string

	BeforeEach(func() {
		namespace = fmt.Sprintf("coordinatedpolicy-%d", time.Now().UnixNano())
		testutil.CreateNamespace(namespace)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(namespace)
	})

	It("rejects a create whose scaling maxSkew is an absolute number", func() {
		policy := buildCoordinatedPolicy("absolute-skew", namespace, intstr.FromInt32(5))

		err := testutil.K8sClient.Create(testutil.Ctx, policy)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.policies[name=scaling].strategy.scaling.maxSkew"))
		Expect(err.Error()).To(ContainSubstring("must be a percentage"))
	})

	It("admits a hexadecimal floating-point percentage", func() {
		// The documented grammar is strconv.ParseFloat's, which accepts Go
		// hexadecimal floating-point literals: 0x1p-2 is 0.25 percent.
		policy := buildCoordinatedPolicy("hex-percentage", namespace, intstr.FromString("0x1p-2%"))

		Expect(testutil.K8sClient.Create(testutil.Ctx, policy)).To(Succeed())

		stored := getCoordinatedPolicy(policy.Name, namespace)
		Expect(stored.Spec.Policies[0].Strategy.Scaling.MaxSkew.StrVal).To(Equal("0x1p-2%"))
	})

	It("admits a label-only update of a stored scaling violation and rejects a new one", func() {
		// A policy written before this webhook validated scaling maxSkew: the CRD
		// schema is x-kubernetes-int-or-string, so an absolute skew was persisted.
		seedStoredPolicy(buildCoordinatedPolicy("stored-scaling-violation", namespace, intstr.FromInt32(5)))

		stored := getCoordinatedPolicy("stored-scaling-violation", namespace)
		Expect(stored.Spec.Policies[0].Strategy.Scaling.MaxSkew.IntValue()).To(Equal(5))

		relabelled := getCoordinatedPolicy("stored-scaling-violation", namespace)
		if relabelled.Labels == nil {
			relabelled.Labels = map[string]string{}
		}
		relabelled.Labels["team"] = "inference"
		Expect(testutil.K8sClient.Update(testutil.Ctx, relabelled)).To(Succeed())

		introduced := getCoordinatedPolicy("stored-scaling-violation", namespace)
		skew := intstr.FromString("150%")
		introduced.Spec.Policies[0].Strategy.Scaling.MaxSkew = &skew
		err := testutil.K8sClient.Update(testutil.Ctx, introduced)
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring(`between "0%" and "100%"`))

		// A new violation on a second rule while the stored one stays: rejected, and
		// the stored violation the update is allowed to keep must not come back in the
		// message, which is what ratcheting per leaf instead of per aggregate entry
		// buys.
		mixed := getCoordinatedPolicy("stored-scaling-violation", namespace)
		added := intstr.FromString("150%")
		mixed.Spec.Policies = append(mixed.Spec.Policies, workloadsv1alpha2.CoordinatedPolicyRule{
			Name:  "scaling-second",
			Roles: []string{"prefill"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{MaxSkew: &added},
			},
		})
		err = testutil.K8sClient.Update(testutil.Ctx, mixed)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.policies[name=scaling-second].strategy.scaling.maxSkew"))
		Expect(err.Error()).NotTo(ContainSubstring("spec.policies[name=scaling]"))
	})

	It("rejects unreadable rolling update values at create", func() {
		quoted, word, negative := intstr.FromString("1"), intstr.FromString("ten"), intstr.FromInt32(-1)
		for field, rollingUpdate := range map[string]workloadsv1alpha2.RollingUpdateCoordinationStrategy{
			"maxUnavailable": {MaxUnavailable: &quoted},
			"partition":      {Partition: &word},
			"maxSkew":        {MaxSkew: &negative},
		} {
			err := testutil.K8sClient.Create(testutil.Ctx, buildRollingUpdatePolicy("bad-rolling-update", namespace, rollingUpdate))
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%s: %v", field, err)
			Expect(err.Error()).To(ContainSubstring("spec.policies[name=rolling-update].strategy.rollingUpdate." + field))
		}
	})

	It("admits a label-only update of a stored rolling update violation and rejects a new one", func() {
		// A policy written before this webhook validated rolling update values.
		quoted := intstr.FromString("1")
		seedStoredPolicy(buildRollingUpdatePolicy("stored-rolling-update-violation", namespace,
			workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxUnavailable: &quoted}))

		relabelled := getCoordinatedPolicy("stored-rolling-update-violation", namespace)
		relabelled.Labels = map[string]string{"team": "inference"}
		Expect(testutil.K8sClient.Update(testutil.Ctx, relabelled)).To(Succeed())

		introduced := getCoordinatedPolicy("stored-rolling-update-violation", namespace)
		introduced.Spec.Policies[0].Strategy.RollingUpdate.MaxSkew = &quoted
		err := testutil.K8sClient.Update(testutil.Ctx, introduced)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("rollingUpdate.maxSkew"))
		Expect(err.Error()).NotTo(ContainSubstring("rollingUpdate.maxUnavailable"))

		repaired := getCoordinatedPolicy("stored-rolling-update-violation", namespace)
		one := intstr.FromInt32(1)
		repaired.Spec.Policies[0].Strategy.RollingUpdate.MaxUnavailable = &one
		Expect(testutil.K8sClient.Update(testutil.Ctx, repaired)).To(Succeed())
	})

	It("admits a stored gang violation on a label-only update and rejects a new one", func() {
		// A policy whose per-role gang minimum names a role its rule does not list:
		// the check is in the webhook, not the schema, so such a policy can predate
		// it.
		seedStoredPolicy(buildGangPolicy("stored-gang-violation", namespace, map[string]int32{"encoder": 2}))

		stored := getCoordinatedPolicy("stored-gang-violation", namespace)
		Expect(stored.Spec.Policies[0].Strategy.Scheduling.Gang.MinReplicas).To(HaveKeyWithValue("encoder", int32(2)))

		relabelled := getCoordinatedPolicy("stored-gang-violation", namespace)
		if relabelled.Labels == nil {
			relabelled.Labels = map[string]string{}
		}
		relabelled.Labels["team"] = "inference"
		Expect(testutil.K8sClient.Update(testutil.Ctx, relabelled)).To(Succeed())

		introduced := getCoordinatedPolicy("stored-gang-violation", namespace)
		introduced.Spec.Policies = append(introduced.Spec.Policies, workloadsv1alpha2.CoordinatedPolicyRule{
			Name:  "gang-second",
			Roles: []string{"prefill"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				Scheduling: &workloadsv1alpha2.SchedulingCoordinationStrategy{
					Gang: &workloadsv1alpha2.GangSchedulingStrategy{MinReplicas: map[string]int32{"prefill": 0}},
				},
			},
		})
		err := testutil.K8sClient.Update(testutil.Ctx, introduced)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.policies[name=gang-second].strategy.scheduling.gang.minReplicas[prefill]"))
	})

	It("rejects a violation introduced on a second rule while a stored one stays", func() {
		seedStoredPolicy(buildCoordinatedPolicy("stored-then-gang", namespace, intstr.FromInt32(5)))

		mixed := getCoordinatedPolicy("stored-then-gang", namespace)
		mixed.Spec.Policies = append(mixed.Spec.Policies, workloadsv1alpha2.CoordinatedPolicyRule{
			Name:  "gang-second",
			Roles: []string{"prefill"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				Scheduling: &workloadsv1alpha2.SchedulingCoordinationStrategy{
					Gang: &workloadsv1alpha2.GangSchedulingStrategy{MinReplicas: map[string]int32{"decode": 2}},
				},
			},
		})
		err := testutil.K8sClient.Update(testutil.Ctx, mixed)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.policies[name=gang-second].strategy.scheduling.gang.minReplicas[decode]"))
		Expect(err.Error()).NotTo(ContainSubstring("spec.policies[name=scaling]"))
	})
})

// seedStoredPolicy persists a policy the webhook rejects, the way an upgrade
// leaves one behind: the CoordinatedPolicy rule is taken out of force, the object
// is created, the rule is put back, and enforcement is polled until a fresh create
// of a rejected value fails again. Without that poll a green suite would only show
// the API server had not yet picked the configuration up.
func seedStoredPolicy(policy *workloadsv1alpha2.CoordinatedPolicy) {
	config := getValidatingWebhookConfiguration()
	kept := make([]admissionregistrationv1.ValidatingWebhook, 0, len(config.Webhooks))
	var rule *admissionregistrationv1.ValidatingWebhook
	for i := range config.Webhooks {
		if config.Webhooks[i].Name == coordinatedPolicyWebhookName {
			entry := config.Webhooks[i]
			rule = &entry
			continue
		}
		kept = append(kept, config.Webhooks[i])
	}
	Expect(rule).NotTo(BeNil(), "the test webhook configuration must carry the %s rule", coordinatedPolicyWebhookName)

	// Register the restore before the write that removes the rule: if that write
	// commits server-side and the client still returns an error, this spec fails but
	// the shared configuration is put back for the specs that run after it.
	DeferCleanup(func() { restoreCoordinatedPolicyRule(*rule, policy.Namespace) })

	config.Webhooks = kept
	Expect(testutil.K8sClient.Update(testutil.Ctx, config)).To(Succeed())

	// The API server caches admission state briefly, so the create can still be
	// denied right after the rule is removed; the immutability suite retries for the
	// same reason (test/envtest/testcase/immutability/cerp_immutability_test.go).
	Eventually(func() error {
		err := testutil.K8sClient.Create(testutil.Ctx, policy)
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}, 30*time.Second, 250*time.Millisecond).Should(Succeed(),
		"with the CoordinatedPolicy rule removed the violating object has to be accepted")

	restoreCoordinatedPolicyRule(*rule, policy.Namespace)
}

// restoreCoordinatedPolicyRule puts the CoordinatedPolicy rule back if it is missing
// and waits until a probe create with an absolute maxSkew is denied again, so the
// caller knows enforcement is live rather than assuming the API server has picked the
// configuration up. It is idempotent, and both the success path and the cleanup path
// run it, so a failure between the removal and the re-enable cannot leave the shared
// configuration without the rule.
func restoreCoordinatedPolicyRule(rule admissionregistrationv1.ValidatingWebhook, namespace string) {
	config := getValidatingWebhookConfiguration()
	present := false
	for _, entry := range config.Webhooks {
		if entry.Name == coordinatedPolicyWebhookName {
			present = true
			break
		}
	}
	if !present {
		config.Webhooks = append(config.Webhooks, rule)
		Expect(testutil.K8sClient.Update(testutil.Ctx, config)).To(Succeed())
	}

	// A namespace that is gone or on its way out cannot host the probe. The rule is
	// back either way, which is what the caller needs, and the next spec that seeds
	// proves enforcement again.
	ns := &corev1.Namespace{}
	if err := testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: namespace}, ns); err != nil ||
		ns.DeletionTimestamp != nil {
		return
	}

	// Only the expected denial counts as enforcement: an admitted probe or any other
	// create error means the rule is not live yet.
	Eventually(func() error {
		probe := buildCoordinatedPolicy(
			fmt.Sprintf("enforcement-probe-%d", time.Now().UnixNano()),
			namespace,
			intstr.FromInt32(5),
		)
		err := testutil.K8sClient.Create(testutil.Ctx, probe)
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), "maxSkew") {
			return nil
		}
		if err == nil {
			return fmt.Errorf("the probe create was admitted, so the rule is not in force yet")
		}
		return fmt.Errorf("the probe create failed for an unexpected reason: %w", err)
	}, 30*time.Second, 250*time.Millisecond).Should(Succeed())
}

func getValidatingWebhookConfiguration() *admissionregistrationv1.ValidatingWebhookConfiguration {
	config := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	Expect(testutil.K8sClient.Get(
		testutil.Ctx,
		types.NamespacedName{Name: "validating-webhook-configuration"},
		config,
	)).To(Succeed())
	return config
}

func buildCoordinatedPolicy(
	name, namespace string,
	maxSkew intstr.IntOrString,
) *workloadsv1alpha2.CoordinatedPolicy {
	return &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "scaling",
					Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{MaxSkew: &maxSkew},
					},
				},
			},
		},
	}
}

func buildRollingUpdatePolicy(
	name, namespace string,
	rollingUpdate workloadsv1alpha2.RollingUpdateCoordinationStrategy,
) *workloadsv1alpha2.CoordinatedPolicy {
	return &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:     "rolling-update",
					Roles:    []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{RollingUpdate: &rollingUpdate},
				},
			},
		},
	}
}

func buildGangPolicy(
	name, namespace string,
	minReplicas map[string]int32,
) *workloadsv1alpha2.CoordinatedPolicy {
	return &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "gang",
					Roles: []string{"prefill", "decode"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						Scheduling: &workloadsv1alpha2.SchedulingCoordinationStrategy{
							Gang: &workloadsv1alpha2.GangSchedulingStrategy{MinReplicas: minReplicas},
						},
					},
				},
			},
		},
	}
}

func getCoordinatedPolicy(name, namespace string) *workloadsv1alpha2.CoordinatedPolicy {
	policy := &workloadsv1alpha2.CoordinatedPolicy{}
	Expect(testutil.K8sClient.Get(
		testutil.Ctx,
		types.NamespacedName{Name: name, Namespace: namespace},
		policy,
	)).To(Succeed())
	return policy
}
