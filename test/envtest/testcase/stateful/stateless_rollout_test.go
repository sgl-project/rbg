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
	"sort"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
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

var _ = Describe("Stateless RoleInstanceSet RecreatePod rollouts", func() {
	const (
		timeout  = 25 * time.Second
		interval = 250 * time.Millisecond
	)

	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-stateless-rollout-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	It("keeps RoleInstance identities while rebuilding member Pods", func() {
		setName := "stateless-recreate"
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
				Replicas:            ptr.To[int32](2),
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
					Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
					MaxUnavailable: ptr.To(intstr.FromInt32(2)),
					MaxSurge:       ptr.To(intstr.FromInt32(0)),
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())

		// Stateless instances use generated names; discover them through the
		// set selector. A standalone-pattern instance's single Pod carries the
		// instance's own name.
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
		awaitInstances := func() map[string]*workloadsv1alpha2.RoleInstance {
			var instances map[string]*workloadsv1alpha2.RoleInstance
			Eventually(func() int {
				instances = listInstances()
				return len(instances)
			}, timeout, interval).Should(Equal(2), "two stateless RoleInstances should be created")
			return instances
		}
		instancePod := func(instance *workloadsv1alpha2.RoleInstance) *corev1.Pod {
			pods := &corev1.PodList{}
			Expect(testutil.K8sClient.List(testutil.Ctx, pods,
				client.InNamespace(testNs),
				client.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name})).To(Succeed())
			Expect(pods.Items).To(HaveLen(1), "one member Pod per standalone stateless instance")
			return &pods.Items[0]
		}

		initial := awaitInstances()
		initialPods := make(map[string]*corev1.Pod, len(initial))
		for name, instance := range initial {
			pod := instancePod(instance)
			Expect(pod.Spec.Containers[0].Image).To(Equal("nginx:1.0"))
			initialPods[name] = pod
			Expect(setPodReady(types.NamespacedName{Name: pod.Name, Namespace: testNs}, true)).To(Succeed())
		}
		initialSet := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 2 && current.Status.CurrentRevision == current.Status.UpdateRevision
		})
		initialRevision := initialSet.Status.CurrentRevision

		By("rolling out a same-shape revision")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
		})
		// The two-instance rollout converges quickly, so wait for the current
		// revision to advance instead of observing the divergence window.
		var updateRevision string
		Eventually(func() (string, error) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, current); err != nil {
				return "", err
			}
			if current.Status.CurrentRevision != "" && current.Status.CurrentRevision != initialRevision {
				updateRevision = current.Status.CurrentRevision
				return updateRevision, nil
			}
			return "", fmt.Errorf("waiting for the rollout to reach a new revision")
		}, timeout, interval).ShouldNot(BeEmpty())
		// Stateless ControllerRevision names carry the set prefix; the
		// instance revision label stores the bare hash.
		updateHash := strings.TrimPrefix(updateRevision, setName+"-")

		// Each instance moves to the update revision without being replaced;
		// only its member Pod identity changes.
		names := make([]string, 0, len(initial))
		for name := range initial {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			var instance *workloadsv1alpha2.RoleInstance
			var pod *corev1.Pod
			Eventually(func() error {
				instances := listInstances()
				var ok bool
				instance, ok = instances[name]
				if !ok {
					return fmt.Errorf("instance %s disappeared", name)
				}
				if instance.UID != initial[name].UID {
					return fmt.Errorf("instance %s was replaced", name)
				}
				if instance.Labels[appsv1.ControllerRevisionHashLabelKey] != updateHash {
					return fmt.Errorf("instance %s is at revision %q, want %q",
						name, instance.Labels[appsv1.ControllerRevisionHashLabelKey], updateHash)
				}
				if policy := instance.Spec.GetUpdatePolicy(); policy.Type != workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod {
					return fmt.Errorf("instance %s does not carry the RecreatePod policy snapshot", name)
				}
				pod = instancePod(instance)
				if pod.Spec.Containers[0].Image != "nginx:2.0" {
					return fmt.Errorf("instance %s pod is still at the old image", name)
				}
				return nil
			}, timeout, interval).Should(Succeed())

			Expect(pod.UID).NotTo(Equal(initialPods[name].UID), "member Pods are rebuilt under RecreatePod")
			Expect(podutil.IsPodReady(pod)).To(BeFalse(), "the rebuilt Pod starts unready")
			Expect(setPodReady(types.NamespacedName{Name: pod.Name, Namespace: testNs}, true)).To(Succeed())
		}

		final := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 2 &&
				current.Status.CurrentRevision == current.Status.UpdateRevision &&
				current.Status.UpdateRevision == updateRevision
		})
		Expect(final.Status.CurrentRevision).To(Equal(updateRevision))

		instances := listInstances()
		Expect(instances).To(HaveLen(2))
		for name, instance := range instances {
			Expect(instance.UID).To(Equal(initial[name].UID), "stateless RoleInstance identities survive the rollout")
		}
	})
})
