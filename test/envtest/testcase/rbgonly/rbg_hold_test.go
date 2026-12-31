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

package rbgonly

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

// A coordinated rollout whose stateless child stores a partition the group cannot parse, and
// whose child has not observed that write, is the state the deferral left unsafe: the group has
// no count, and the child reads the unparsable partition as zero and keeps updating members. The
// group's only safe move is to hold the child, and that is what this drives through the real
// group controller against a real API server.
//
// The unobserved state is built rather than raced. The child controller drops status-only updates
// (roleInstanceSetOwnStatusPredicate), so after the child observes the unparsable partition,
// writing status.observedGeneration back leaves the child unobserved until something else moves
// it, while the group controller still reconciles on that write.
var _ = Describe("Coordinated stateless hold", func() {
	const (
		timeout  = 60 * time.Second
		interval = 250 * time.Millisecond
	)

	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-coordinated-hold-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	It("holds a stateless child whose stored partition it cannot parse and has not been observed", func() {
		name := "coordinated-hold"
		podTemplate := func(image string) *corev1.PodTemplateSpec {
			return &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "nginx", Image: image}},
				},
			}
		}
		role := func(roleName string) workloadsv1alpha2.RoleSpec {
			return workloadsv1alpha2.RoleSpec{
				Name:     roleName,
				Replicas: ptr.To[int32](2),
				// The hold is written only for the stateless instance pattern; an unannotated
				// role gets a stateful child, which takes the other branch entirely.
				Annotations: map[string]string{
					constants.RoleInstancePatternKey: string(constants.StatelessPattern),
				},
				RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
					Type: workloadsv1alpha2.RollingUpdateStrategyType,
					RollingUpdate: &workloadsv1alpha2.RollingUpdate{
						Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
						MaxUnavailable: ptr.To(intstr.FromInt32(0)),
						MaxSurge:       ptr.To(intstr.FromInt32(1)),
					},
				},
				Pattern: workloadsv1alpha2.Pattern{
					StandalonePattern: &workloadsv1alpha2.StandalonePattern{
						TemplateSource: workloadsv1alpha2.TemplateSource{Template: podTemplate("nginx:1.0")},
					},
				},
			}
		}

		rbg := &workloadsv1alpha2.RoleBasedGroup{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNs},
			Spec: workloadsv1alpha2.RoleBasedGroupSpec{
				Roles: []workloadsv1alpha2.RoleSpec{role("role-a"), role("role-b")},
			},
		}
		// A rule paces a rollout only when it covers more than one role and carries a maxSkew.
		policy := &workloadsv1alpha2.CoordinatedPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNs},
			Spec: workloadsv1alpha2.CoordinatedPolicySpec{
				Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
					{
						Name:  "coordinated-update",
						Roles: []string{"role-a", "role-b"},
						Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
							RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
								MaxSkew: ptr.To(intstr.FromInt32(1)),
							},
						},
					},
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, policy)).To(Succeed())
		Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).To(Succeed())

		childKey := types.NamespacedName{Namespace: testNs, Name: rbg.GetWorkloadName(&rbg.Spec.Roles[0])}
		child := &workloadsv1alpha2.RoleInstanceSet{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, childKey, child)
		}, timeout, interval).Should(Succeed(), "the group must create the child set")

		By("storing a partition the group cannot parse")
		Eventually(func() error {
			live := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, childKey, live); err != nil {
				return err
			}
			live.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromString("2"))
			return testutil.K8sClient.Update(testutil.Ctx, live)
		}, timeout, interval).Should(Succeed())

		// The group reconciles on that write and has no count it can trust, so it must hold the
		// child instead of writing a partition it would have to guess. The hold may be brief: any
		// later reconcile of the child re-stamps observedGeneration and the group releases it, so
		// this records whether the hold was ever taken rather than requiring it to persist.
		sawPaused := false
		Eventually(func() error {
			live := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, childKey, live); err != nil {
				return err
			}
			if live.Spec.UpdateStrategy.Paused {
				sawPaused = true
				return nil
			}
			return fmt.Errorf("the group has not held the child (observed %d of generation %d)",
				live.Status.ObservedGeneration, live.Generation)
		}, timeout, interval).Should(Succeed(),
			"the group must hold a stateless child whose partition it cannot parse while it has no count")
		Expect(sawPaused).To(BeTrue())

	})
})
