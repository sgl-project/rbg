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
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

var _ = Describe("RoleInstanceSet lifecycle admission repair", func() {
	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-lifecycle-repair-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	seedWithoutRISValidation := func(set *workloadsv1alpha2.RoleInstanceSet) {
		clientset, err := kubernetes.NewForConfig(testutil.Cfg)
		Expect(err).NotTo(HaveOccurred())
		configs := clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations()
		config, err := configs.Get(testutil.Ctx, "validating-webhook-configuration", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		saved := config.DeepCopy()
		filtered := config.Webhooks[:0]
		for _, hook := range config.Webhooks {
			if hook.Name != "vroleinstanceset.kb.io" {
				filtered = append(filtered, hook)
			}
		}
		Expect(len(filtered)).To(Equal(len(config.Webhooks) - 1))
		config.Webhooks = filtered
		_, err = configs.Update(testutil.Ctx, config, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())

		restored := false
		restore := func() {
			current, err := configs.Get(context.Background(), "validating-webhook-configuration", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			current.Webhooks = saved.Webhooks
			_, err = configs.Update(context.Background(), current, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		DeferCleanup(func() {
			if !restored {
				restore()
			}
		})

		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		restore()
		restored = true

		stored := &workloadsv1alpha2.RoleInstanceSet{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(set), stored)).To(Succeed())
		*set = *stored
	}

	It("allows a value-only lifecycle repair after admission is re-enabled", func() {
		set := buildRIS("value-repair", testNs, workloadsv1alpha2.RecreatePodUpdateStrategyType)
		set.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "rbg"}}
		set.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
			PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"app": "bad value"}},
		}
		seedWithoutRISValidation(set)

		set.Spec.RoleInstanceTemplate.Lifecycle.PreUpdate.SignalLabels["app"] = "wait"
		Expect(testutil.K8sClient.Update(testutil.Ctx, set)).To(Succeed())

		strict := buildRIS("strict-create", testNs, workloadsv1alpha2.RecreatePodUpdateStrategyType)
		strict.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "rbg"}}
		strict.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
			PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"app": "wait"}},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, strict)).To(MatchError(ContainSubstring("collides with the owning selector")))
	})

	It("rejects a newly introduced selector collision while the value remains invalid", func() {
		set := buildRIS("new-collision", testNs, workloadsv1alpha2.RecreatePodUpdateStrategyType)
		set.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
			PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"app": "bad value"}},
		}
		seedWithoutRISValidation(set)

		set.Spec.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "app", Operator: metav1.LabelSelectorOpExists},
		}}
		set.Spec.RoleInstanceTemplate.Lifecycle.PreUpdate.SignalLabels["app"] = "also invalid"
		Expect(testutil.K8sClient.Update(testutil.Ctx, set)).To(MatchError(ContainSubstring("collides with owning selector expression")))

		set.Spec.RoleInstanceTemplate.Lifecycle.PreUpdate.SignalLabels["app"] = "wait"
		Expect(testutil.K8sClient.Update(testutil.Ctx, set)).To(MatchError(ContainSubstring("collides with owning selector expression")))

		set.Spec.Selector = nil
		Expect(testutil.K8sClient.Update(testutil.Ctx, set)).To(Succeed())
	})
})
