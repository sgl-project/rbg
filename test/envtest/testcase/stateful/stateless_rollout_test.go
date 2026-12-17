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
	"strconv"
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
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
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
		instancePod := func(instance *workloadsv1alpha2.RoleInstance) (*corev1.Pod, error) {
			pods := &corev1.PodList{}
			if err := testutil.K8sClient.List(testutil.Ctx, pods,
				client.InNamespace(testNs),
				client.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name}); err != nil {
				return nil, err
			}
			if len(pods.Items) != 1 {
				return nil, fmt.Errorf("instance %s has %d member Pods, want 1", instance.Name, len(pods.Items))
			}
			return &pods.Items[0], nil
		}

		initial := awaitInstances()
		initialPods := make(map[string]*corev1.Pod, len(initial))
		for name, instance := range initial {
			Eventually(func() error {
				pod, err := instancePod(instance)
				if err != nil {
					return err
				}
				if pod.Spec.Containers[0].Image != "nginx:1.0" {
					return fmt.Errorf("unexpected image %q", pod.Spec.Containers[0].Image)
				}
				initialPods[name] = pod
				return nil
			}, timeout, interval).Should(Succeed())
			Expect(setPodReady(types.NamespacedName{Name: initialPods[name].Name, Namespace: testNs}, true)).To(Succeed())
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
				var podErr error
				pod, podErr = instancePod(instance)
				if podErr != nil {
					return podErr
				}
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

		By("holding the first rollback Pod unready under maxUnavailable=1")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstr.FromInt32(1))
			current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:1.0"
		})
		moved := func() []string {
			var result []string
			current := listInstances()
			Expect(current).To(HaveLen(2))
			for _, name := range names {
				Expect(current[name]).NotTo(BeNil())
				Expect(current[name].UID).To(Equal(initial[name].UID))
				if current[name].Spec.Components[0].Template.Spec.Containers[0].Image == "nginx:1.0" {
					result = append(result, name)
				}
			}
			return result
		}
		for i := range names {
			var next []string
			Eventually(func() int {
				next = moved()
				return len(next)
			}, timeout, interval).Should(Equal(i + 1))
			var key types.NamespacedName
			Eventually(func() bool {
				for _, name := range next {
					pod, err := instancePod(initial[name])
					if err == nil && pod.DeletionTimestamp == nil && pod.Spec.Containers[0].Image == "nginx:1.0" && !podutil.IsPodReady(pod) {
						key = client.ObjectKeyFromObject(pod)
						return true
					}
				}
				return false
			}, timeout, interval).Should(BeTrue())
			if i == 0 {
				Consistently(moved, 2*time.Second, interval).Should(Equal(next))
			}
			Expect(setPodReady(key, true)).To(Succeed())
		}
		awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 2 && current.Status.CurrentRevision == initialRevision &&
				current.Status.UpdateRevision == initialRevision
		})
	})

	It("keeps the promised identity mix for a stateless maxSurge rollout", func() {
		setName := "stateless-recreate-surge"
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
					Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
					MaxUnavailable: ptr.To(intstr.FromInt32(0)),
					MaxSurge:       ptr.To(intstr.FromInt32(1)),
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
		listInstancePods := func(instance *workloadsv1alpha2.RoleInstance) []corev1.Pod {
			pods := &corev1.PodList{}
			Expect(testutil.K8sClient.List(testutil.Ctx, pods,
				client.InNamespace(testNs),
				client.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name})).To(Succeed())
			return pods.Items
		}

		var initial map[string]*workloadsv1alpha2.RoleInstance
		Eventually(func() int {
			initial = listInstances()
			return len(initial)
		}, timeout, interval).Should(Equal(3), "three stateless RoleInstances should be created")

		initialPods := make(map[string]types.UID, len(initial))
		for _, instance := range initial {
			pods := listInstancePods(instance)
			Expect(pods).To(HaveLen(1), "one member Pod per standalone stateless instance")
			Expect(pods[0].Spec.Containers[0].Image).To(Equal("nginx:1.0"))
			initialPods[instance.Name] = pods[0].UID
			Expect(setPodReady(types.NamespacedName{Name: pods[0].Name, Namespace: testNs}, true)).To(Succeed())
		}
		initialSet := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 3 && current.Status.CurrentRevision == current.Status.UpdateRevision
		})
		initialRevision := initialSet.Status.CurrentRevision

		By("rolling out with a surge")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
		})
		var updateRevision string
		Eventually(func() (string, error) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, current); err != nil {
				return "", err
			}
			if current.Status.UpdateRevision != "" && current.Status.UpdateRevision != initialRevision {
				updateRevision = current.Status.UpdateRevision
				return updateRevision, nil
			}
			return "", fmt.Errorf("waiting for the update revision")
		}, timeout, interval).ShouldNot(BeEmpty())
		updateHash := strings.TrimPrefix(updateRevision, setName+"-")

		// The rollout runs with maxUnavailable=0, so rebuilt and surge member
		// Pods must be marked ready for the rollout to keep progressing. The
		// final identity mix is the documented contract: replicas-maxSurge
		// original identities that were moved in place, plus maxSurge new
		// surge identities.
		var finalInstances map[string]*workloadsv1alpha2.RoleInstance
		Eventually(func() error {
			for _, instance := range listInstances() {
				for _, pod := range listInstancePods(instance) {
					if pod.DeletionTimestamp != nil || pod.Spec.Containers[0].Image != "nginx:2.0" || podutil.IsPodReady(&pod) {
						continue
					}
					if err := setPodReady(types.NamespacedName{Name: pod.Name, Namespace: testNs}, true); err != nil {
						return err
					}
				}
			}

			finalInstances = listInstances()
			if len(finalInstances) != 3 {
				return fmt.Errorf("waiting for the surge scale-in, have %d instances", len(finalInstances))
			}
			originals, surges := 0, 0
			for name, instance := range finalInstances {
				if initialInstance, existed := initial[name]; existed {
					if instance.UID != initialInstance.UID {
						return fmt.Errorf("instance %s was replaced", name)
					}
					// Only moved identities carry the policy snapshot: the
					// stateless backend stamps it on every propagated spec
					// move, while instances created directly at the target
					// revision receive it on their first move.
					if policy := instance.Spec.GetUpdatePolicy(); policy.Type != workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod {
						return fmt.Errorf("instance %s does not carry the RecreatePod policy snapshot", name)
					}
					originals++
				} else {
					surges++
				}
				if instance.Labels[appsv1.ControllerRevisionHashLabelKey] != updateHash {
					return fmt.Errorf("instance %s is at revision %q, want %q",
						name, instance.Labels[appsv1.ControllerRevisionHashLabelKey], updateHash)
				}
				pods := listInstancePods(instance)
				if len(pods) != 1 {
					return fmt.Errorf("instance %s has %d member Pods, want 1", name, len(pods))
				}
				if pods[0].Spec.Containers[0].Image != "nginx:2.0" {
					return fmt.Errorf("instance %s pod is still at the old image", name)
				}
			}
			if originals != 2 || surges != 1 {
				return fmt.Errorf("final identity mix is %d originals and %d new instances, want 2 and 1", originals, surges)
			}
			return nil
		}, 2*timeout, interval).Should(Succeed())

		for name, instance := range finalInstances {
			if _, existed := initial[name]; !existed {
				continue
			}
			pods := listInstancePods(instance)
			Expect(pods).To(HaveLen(1))
			Expect(pods[0].UID).NotTo(Equal(initialPods[name]), "moved identities still rebuild their member Pods")
		}

		final := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 3 &&
				current.Status.CurrentRevision == current.Status.UpdateRevision &&
				current.Status.UpdateRevision == updateRevision
		})
		Expect(final.Status.CurrentRevision).To(Equal(updateRevision))
	})

	It("moves the spec without restarting member Pods for a policy-only revision", func() {
		setName := "stateless-policy-only"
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
				Replicas:            ptr.To[int32](1),
				PodManagementPolicy: constants.ParallelPodManagement,
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": setName},
				},
				RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
					RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
						RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{
							Type:          workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
							ActivateAfter: workloadsv1alpha2.RestartPolicyActivateAfterReady,
						},
						Components: []workloadsv1alpha2.RoleInstanceComponent{
							{
								Name: "worker",
								Size: ptr.To[int32](1),
								Template: corev1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{{Name: "nginx", Image: "nginx:1.0"}},
									},
								},
							},
						},
					},
				},
				UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
					Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
					MaxUnavailable: ptr.To(intstr.FromInt32(1)),
					MaxSurge:       ptr.To(intstr.FromInt32(0)),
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
		var initial map[string]*workloadsv1alpha2.RoleInstance
		Eventually(func() int {
			initial = listInstances()
			return len(initial)
		}, timeout, interval).Should(Equal(1))
		instancePod := func(instance *workloadsv1alpha2.RoleInstance) (*corev1.Pod, error) {
			pods := &corev1.PodList{}
			if err := testutil.K8sClient.List(testutil.Ctx, pods,
				client.InNamespace(testNs),
				client.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name}); err != nil {
				return nil, err
			}
			if len(pods.Items) != 1 {
				return nil, fmt.Errorf("instance %s has %d member Pods, want 1", instance.Name, len(pods.Items))
			}
			return &pods.Items[0], nil
		}
		var initialPod *corev1.Pod
		for _, instance := range initial {
			Eventually(func() error {
				pod, err := instancePod(instance)
				if err != nil {
					return err
				}
				initialPod = pod
				return nil
			}, timeout, interval).Should(Succeed())
			Expect(setPodReady(types.NamespacedName{Name: initialPod.Name, Namespace: testNs}, true)).To(Succeed())
		}
		initialSet := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 1 && current.Status.CurrentRevision == current.Status.UpdateRevision
		})
		initialRevision := initialSet.Status.CurrentRevision

		By("changing only the controller-side restart policy")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.RestartPolicyConfig.ActivateAfter =
				workloadsv1alpha2.RestartPolicyActivateAfterCreated
		})

		// A policy-only revision moves the RoleInstance spec (the revision
		// label advances and the identity is preserved) but never restarts the
		// member Pods: restartPolicyConfig does not render into a Pod spec, so
		// the new policy governs subsequent reconciles directly.
		var updateRevision string
		Eventually(func() error {
			currentSet := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, currentSet); err != nil {
				return err
			}
			if currentSet.Status.UpdateRevision == "" || currentSet.Status.UpdateRevision == initialRevision {
				return fmt.Errorf("waiting for the policy-only revision")
			}
			updateRevision = currentSet.Status.UpdateRevision
			instances := listInstances()
			if len(instances) != 1 {
				return fmt.Errorf("expected one instance, got %d", len(instances))
			}
			var instance *workloadsv1alpha2.RoleInstance
			for _, current := range instances {
				instance = current
			}
			for name, initialInstance := range initial {
				if instance.Name != name || instance.UID != initialInstance.UID {
					return fmt.Errorf("the instance was replaced")
				}
			}
			updateHash := strings.TrimPrefix(updateRevision, setName+"-")
			if instance.Labels["controller-revision-hash"] != updateHash {
				return fmt.Errorf("instance revision %q has not moved to %q",
					instance.Labels["controller-revision-hash"], updateHash)
			}
			pod, podErr := instancePod(instance)
			if podErr != nil {
				return podErr
			}
			if pod.UID != initialPod.UID {
				return fmt.Errorf("the member Pod was restarted for a policy-only change")
			}
			if pod.Spec.Containers[0].Image != "nginx:1.0" {
				return fmt.Errorf("unexpected image %q", pod.Spec.Containers[0].Image)
			}
			if instance.Spec.RestartPolicyConfig == nil ||
				instance.Spec.RestartPolicyConfig.ActivateAfter != workloadsv1alpha2.RestartPolicyActivateAfterCreated {
				return fmt.Errorf("the moved spec does not carry the new ActivateAfter, got %+v", instance.Spec.RestartPolicyConfig)
			}
			return nil
		}, timeout, interval).Should(Succeed())

		// The rollout completes with the instance Ready at the new revision,
		// and the member Pod identity still never changed.
		finalSet := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 1 &&
				current.Status.CurrentRevision == current.Status.UpdateRevision &&
				current.Status.UpdateRevision == updateRevision
		})
		Expect(finalSet.Status.CurrentRevision).To(Equal(updateRevision))
		instances := listInstances()
		Expect(instances).To(HaveLen(1))
		for _, instance := range instances {
			Eventually(func() error {
				finalPod, err := instancePod(instance)
				if err != nil {
					return err
				}
				if finalPod.UID != initialPod.UID {
					return fmt.Errorf("the member Pod identity must survive a policy-only revision")
				}
				return nil
			}, timeout, interval).Should(Succeed())
		}

		By("changing only the controller-side readiness gates")
		policyOnlyRevision := updateRevision
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.ReadinessGates = []workloadsv1alpha2.RoleInstanceReadinessGate{
				{ConditionType: "policy-only-test-gate"},
			}
		})
		Eventually(func() error {
			currentSet := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, currentSet); err != nil {
				return err
			}
			if currentSet.Status.UpdateRevision == "" || currentSet.Status.UpdateRevision == policyOnlyRevision {
				return fmt.Errorf("waiting for the readiness-gates-only revision")
			}
			instances := listInstances()
			if len(instances) != 1 {
				return fmt.Errorf("expected one instance, got %d", len(instances))
			}
			var instance *workloadsv1alpha2.RoleInstance
			for _, current := range instances {
				instance = current
			}
			for name, initialInstance := range initial {
				if instance.Name != name || instance.UID != initialInstance.UID {
					return fmt.Errorf("the instance was replaced")
				}
			}
			// The instance label carries the short hash for the stateless backend.
			gateRevisionHash := strings.TrimPrefix(currentSet.Status.UpdateRevision, setName+"-")
			if instance.Labels["controller-revision-hash"] != gateRevisionHash {
				return fmt.Errorf("instance revision %q has not moved to %q",
					instance.Labels["controller-revision-hash"], gateRevisionHash)
			}
			gateFound := false
			for _, gate := range instance.Spec.ReadinessGates {
				if gate.ConditionType == "policy-only-test-gate" {
					gateFound = true
				}
			}
			if !gateFound {
				return fmt.Errorf("the moved spec does not declare the new readiness gate")
			}
			pod, podErr := instancePod(instance)
			if podErr != nil {
				return podErr
			}
			if pod.UID != initialPod.UID {
				return fmt.Errorf("the member Pod was restarted for a readiness-gates-only change")
			}
			return nil
		}, timeout, interval).Should(Succeed())
	})

	It("moves the stateful spec without restarting member Pods for a policy-only revision", func() {
		setName := "stateful-policy-only"
		setKey := types.NamespacedName{Name: setName, Namespace: testNs}

		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      setName,
				Namespace: testNs,
				Labels:    map[string]string{"app": setName},
				Annotations: map[string]string{
					constants.RoleInstancePatternKey: string(constants.StatefulPattern),
				},
			},
			Spec: workloadsv1alpha2.RoleInstanceSetSpec{
				Replicas:            ptr.To[int32](1),
				PodManagementPolicy: constants.ParallelPodManagement,
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": setName},
				},
				RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
					RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
						RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{
							Type:          workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
							ActivateAfter: workloadsv1alpha2.RestartPolicyActivateAfterReady,
						},
						Components: []workloadsv1alpha2.RoleInstanceComponent{
							{
								Name: "worker",
								Size: ptr.To[int32](1),
								Template: corev1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{{Name: "nginx", Image: "nginx:1.0"}},
									},
								},
							},
						},
					},
				},
				UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
					Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
					MaxUnavailable: ptr.To(intstr.FromInt32(1)),
					MaxSurge:       ptr.To(intstr.FromInt32(0)),
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())

		instanceKey := types.NamespacedName{Name: setName + "-0", Namespace: testNs}
		podKey := types.NamespacedName{Name: setName + "-0-worker-0", Namespace: testNs}
		initialInstance := &workloadsv1alpha2.RoleInstance{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, instanceKey, initialInstance)
		}, timeout, interval).Should(Succeed())
		initialPod := &corev1.Pod{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, podKey, initialPod)
		}, timeout, interval).Should(Succeed())
		Expect(setPodReady(podKey, true)).To(Succeed())
		initialSet := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 1 && current.Status.CurrentRevision == current.Status.UpdateRevision
		})
		initialRevision := initialSet.Status.CurrentRevision

		By("changing only the controller-side restart policy")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.RestartPolicyConfig.ActivateAfter =
				workloadsv1alpha2.RestartPolicyActivateAfterCreated
		})

		var updateRevision string
		Eventually(func() error {
			currentSet := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, currentSet); err != nil {
				return err
			}
			if currentSet.Status.UpdateRevision == "" || currentSet.Status.UpdateRevision == initialRevision {
				return fmt.Errorf("waiting for the policy-only revision")
			}
			updateRevision = currentSet.Status.UpdateRevision
			instance := &workloadsv1alpha2.RoleInstance{}
			if err := testutil.K8sClient.Get(testutil.Ctx, instanceKey, instance); err != nil {
				return err
			}
			if instance.UID != initialInstance.UID {
				return fmt.Errorf("the instance was replaced")
			}
			// Stateful instances carry the full revision name in the label.
			if instance.Labels["controller-revision-hash"] != updateRevision {
				return fmt.Errorf("instance revision %q has not moved to %q",
					instance.Labels["controller-revision-hash"], updateRevision)
			}
			if instance.Spec.RestartPolicyConfig == nil ||
				instance.Spec.RestartPolicyConfig.ActivateAfter != workloadsv1alpha2.RestartPolicyActivateAfterCreated {
				return fmt.Errorf("the moved spec does not carry the new ActivateAfter, got %+v", instance.Spec.RestartPolicyConfig)
			}
			pod := &corev1.Pod{}
			if err := testutil.K8sClient.Get(testutil.Ctx, podKey, pod); err != nil {
				return err
			}
			if pod.UID != initialPod.UID {
				return fmt.Errorf("the member Pod was restarted for a policy-only change")
			}
			return nil
		}, timeout, interval).Should(Succeed())

		awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 1 &&
				current.Status.CurrentRevision == current.Status.UpdateRevision &&
				current.Status.UpdateRevision == updateRevision
		})
		finalPod := &corev1.Pod{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, podKey, finalPod)).To(Succeed())
		Expect(finalPod.UID).To(Equal(initialPod.UID), "the member Pod identity must survive a policy-only revision")
	})

	It("converges a newly added role-scoped port allocation end to end", func() {
		// The set-level allocation runs in the RBG→RoleInstanceSet render
		// path, so drive the whole chain from a RoleBasedGroup. The random
		// allocator is stateless, which keeps this global setup inert for the
		// other suites' tests (they carry no port-allocator configs).
		Expect(portallocator.SetupPortAllocator(30000, 2768, "random", true, testutil.K8sClient)).To(Succeed())

		rbgName := "stateless-role-port"
		role := wrappersv2.BuildStandaloneRole("worker").
			WithReplicas(1).
			WithRollingUpdate(workloadsv1alpha2.RollingUpdate{
				Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
			}).
			WithTemplate(&corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "nginx", Image: "nginx:1.0"}},
				},
			})
		rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).
			WithRoles([]workloadsv1alpha2.RoleSpec{role.Obj()})
		Expect(testutil.K8sClient.Create(testutil.Ctx, rbg.Obj())).To(Succeed())

		var instanceSet *workloadsv1alpha2.RoleInstanceSet
		Eventually(func() int {
			list := &workloadsv1alpha2.RoleInstanceSetList{}
			Expect(testutil.K8sClient.List(testutil.Ctx, list, client.InNamespace(testNs))).To(Succeed())
			if len(list.Items) == 1 {
				instanceSet = &list.Items[0]
			}
			return len(list.Items)
		}, timeout, interval).Should(Equal(1))
		setKey := types.NamespacedName{Name: instanceSet.Name, Namespace: testNs}

		listInstances := func() map[string]*workloadsv1alpha2.RoleInstance {
			list := &workloadsv1alpha2.RoleInstanceList{}
			Expect(testutil.K8sClient.List(testutil.Ctx, list, client.InNamespace(testNs))).To(Succeed())
			instances := make(map[string]*workloadsv1alpha2.RoleInstance, len(list.Items))
			for i := range list.Items {
				instances[list.Items[i].Name] = &list.Items[i]
			}
			return instances
		}
		var initial map[string]*workloadsv1alpha2.RoleInstance
		Eventually(func() int {
			initial = listInstances()
			return len(initial)
		}, timeout, interval).Should(Equal(1))
		instancePod := func(instance *workloadsv1alpha2.RoleInstance) (*corev1.Pod, error) {
			pods := &corev1.PodList{}
			if err := testutil.K8sClient.List(testutil.Ctx, pods,
				client.InNamespace(testNs),
				client.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name}); err != nil {
				return nil, err
			}
			if len(pods.Items) != 1 {
				return nil, fmt.Errorf("instance %s has %d member Pods, want 1", instance.Name, len(pods.Items))
			}
			return &pods.Items[0], nil
		}
		var initialPod *corev1.Pod
		for _, instance := range initial {
			Eventually(func() error {
				pod, err := instancePod(instance)
				if err != nil {
					return err
				}
				initialPod = pod
				return nil
			}, timeout, interval).Should(Succeed())
			Expect(setPodReady(types.NamespacedName{Name: initialPod.Name, Namespace: testNs}, true)).To(Succeed())
		}
		awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 1 && current.Status.CurrentRevision == current.Status.UpdateRevision
		})

		By("adding a role-scoped allocation to the existing role")
		currentRBG := &workloadsv1alpha2.RoleBasedGroup{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: rbgName, Namespace: testNs}, currentRBG)).To(Succeed())
		Expect(currentRBG.Spec.Roles).To(HaveLen(1))
		Expect(currentRBG.Spec.Roles[0].StandalonePattern).NotTo(BeNil())
		Expect(currentRBG.Spec.Roles[0].StandalonePattern.Template).NotTo(BeNil())
		currentRBG.Spec.Roles[0].StandalonePattern.Template.Annotations = map[string]string{
			"rolebasedgroup.workloads.x-k8s.io/port-allocator": `{"allocations":[{"name":"http","scope":"RoleScoped","env":"HTTP_PORT","protocol":"TCP"}]}`,
		}
		Expect(testutil.K8sClient.Update(testutil.Ctx, currentRBG)).To(Succeed())

		roleScopedKey := "worker.http"
		// The whole chain converges: the RBG render allocates the role-wide
		// key on the set, the propagated spec move copies it onto the
		// instance, and the member Pod is rebuilt with the injected env and
		// containerPort.
		Eventually(func() error {
			currentSet := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, currentSet); err != nil {
				return err
			}
			assigned := currentSet.Annotations[roleScopedKey]
			if assigned == "" {
				return fmt.Errorf("the set has not allocated the role-scoped port yet")
			}
			expectedPort, err := strconv.Atoi(assigned)
			if err != nil {
				return fmt.Errorf("invalid allocated port %q: %w", assigned, err)
			}
			instances := listInstances()
			if len(instances) != 1 {
				return fmt.Errorf("expected one instance, got %d", len(instances))
			}
			var instance *workloadsv1alpha2.RoleInstance
			for _, current := range instances {
				instance = current
			}
			for name, initialInstance := range initial {
				if instance.Name != name || instance.UID != initialInstance.UID {
					return fmt.Errorf("the instance was replaced instead of moved")
				}
			}
			if instance.Annotations[roleScopedKey] != assigned {
				return fmt.Errorf("instance annotation %q, want the set value %q", instance.Annotations[roleScopedKey], assigned)
			}
			pod, podErr := instancePod(instance)
			if podErr != nil {
				return podErr
			}
			if pod.Spec.Containers[0].Image != "nginx:1.0" {
				return fmt.Errorf("unexpected image %q", pod.Spec.Containers[0].Image)
			}
			if pod.UID == initialPod.UID {
				return fmt.Errorf("the member Pod was not rebuilt for the new allocation")
			}
			envFound := false
			for _, env := range pod.Spec.Containers[0].Env {
				if env.Name == "HTTP_PORT" {
					envFound = true
					if env.Value != assigned {
						return fmt.Errorf("HTTP_PORT env %q, want %q", env.Value, assigned)
					}
				}
			}
			if !envFound {
				return fmt.Errorf("the rebuilt Pod does not carry the HTTP_PORT env")
			}
			portFound := false
			for _, port := range pod.Spec.Containers[0].Ports {
				if port.ContainerPort == int32(expectedPort) {
					portFound = true
				}
			}
			if !portFound {
				return fmt.Errorf("the rebuilt Pod does not declare container port %d", expectedPort)
			}
			return nil
		}, timeout, interval).Should(Succeed())
	})
})
