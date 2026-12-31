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

package stateful

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

// The RoleBasedGroup holds a stateless set whose stored partition cannot be parsed, so the
// pause has to stop the set's own controller from moving members while the group waits. This
// pins that the field the group writes is the one the stateless consumer honours, against the
// real controller rather than a fake.
var _ = Describe("Stateless RoleInstanceSet pause", func() {
	const (
		timeout  = 25 * time.Second
		interval = 250 * time.Millisecond
	)

	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-stateless-pause-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	It("stops moving members while updateStrategy.paused is set", func() {
		setName := "stateless-pause"
		setKey := types.NamespacedName{Name: setName, Namespace: testNs}

		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      setName,
				Namespace: testNs,
				Labels:    map[string]string{"app": setName},
				Annotations: map[string]string{
					constants.RoleInstancePatternKey: string(constants.StatelessPattern),
				},
			},
			Spec: workloadsv1alpha2.RoleInstanceSetSpec{
				Replicas:            ptr.To[int32](3),
				PodManagementPolicy: constants.ParallelPodManagement,
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": setName},
				},
				RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
					RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
						Components: []workloadsv1alpha2.RoleInstanceComponent{
							{
								Name: "worker",
								Size: ptr.To[int32](1),
								Template: corev1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											{Name: "nginx", Image: "nginx:1.0"},
										},
									},
								},
							},
						},
					},
				},
				UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
					Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
					// Surge keeps availability while a member is replaced, so the rollout can
					// move at all and the pause is the only thing holding it.
					MaxUnavailable: ptr.To(intstr.FromInt32(0)),
					MaxSurge:       ptr.To(intstr.FromInt32(1)),
					Partition:      ptr.To(intstr.FromInt32(0)),
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())

		listInstances := func() map[string]*workloadsv1alpha2.RoleInstance {
			list := &workloadsv1alpha2.RoleInstanceList{}
			Expect(testutil.K8sClient.List(testutil.Ctx, list,
				client.InNamespace(testNs), client.MatchingLabels{"app": setName})).To(Succeed())
			instances := make(map[string]*workloadsv1alpha2.RoleInstance, len(list.Items))
			for i := range list.Items {
				instances[list.Items[i].Name] = &list.Items[i]
			}
			return instances
		}
		instancePods := func(instance *workloadsv1alpha2.RoleInstance) []corev1.Pod {
			pods := &corev1.PodList{}
			Expect(testutil.K8sClient.List(testutil.Ctx, pods,
				client.InNamespace(testNs),
				client.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name})).To(Succeed())
			return pods.Items
		}

		// Settle on v1.
		Eventually(func() error {
			instances := listInstances()
			if len(instances) != 3 {
				return fmt.Errorf("want 3 instances, got %d", len(instances))
			}
			for _, instance := range instances {
				pods := instancePods(instance)
				if len(pods) != 1 {
					return fmt.Errorf("want 1 pod for %s, got %d", instance.Name, len(pods))
				}
				if !podutil.IsPodReady(&pods[0]) {
					if err := setPodReady(&pods[0], true); err != nil {
						return err
					}
				}
			}
			return nil
		}, timeout, interval).Should(Succeed())

		settled := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 3 &&
				current.Status.CurrentRevision != "" &&
				current.Status.CurrentRevision == current.Status.UpdateRevision
		})
		v1Revision := settled.Status.CurrentRevision

		By("holding the set before the new template rolls any member")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
			current.Spec.UpdateStrategy.Paused = true
		})

		// Give the set's own controller room to act on the new template. The members are
		// what matter: a paused set must leave every one of them on the old image.
		imagesDuringHold := func() []string {
			var images []string
			for _, instance := range listInstances() {
				for _, pod := range instancePods(instance) {
					images = append(images, pod.Spec.Containers[0].Image)
				}
			}
			return images
		}
		Consistently(imagesDuringHold, 5*time.Second, interval).Should(
			And(HaveLen(3), ConsistOf("nginx:1.0", "nginx:1.0", "nginx:1.0")),
			"no member may carry the new image while the set is paused")

		By("releasing the hold")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.UpdateStrategy.Paused = false
		})
		// Mark rebuilt members ready so the rollout can progress under maxUnavailable=0.
		Eventually(func() int {
			rebuilt := 0
			for _, instance := range listInstances() {
				for _, pod := range instancePods(instance) {
					if pod.Spec.Containers[0].Image != "nginx:2.0" {
						continue
					}
					rebuilt++
					if !podutil.IsPodReady(&pod) {
						Expect(setPodReady(&pod, true)).To(Succeed())
					}
				}
			}
			return rebuilt
		}, 60*time.Second, interval).ShouldNot(BeZero(),
			"the rollout must continue once the hold is released")

		// The revision the set started from is the one it left behind.
		current := &workloadsv1alpha2.RoleInstanceSet{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, current)).To(Succeed())
		Expect(current.Status.UpdateRevision).NotTo(Equal(v1Revision))
	})
})
