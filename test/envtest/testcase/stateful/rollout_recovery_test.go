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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instancelifecycle "sigs.k8s.io/rbgs/pkg/inplace/instance/lifecycle"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statefulmode"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

var _ = DescribeTable("RoleInstanceSet observes scale and readiness changes", func(pattern constants.InstancePatternType) {
	ctx, cli := testutil.Ctx, testutil.K8sClient
	ns := fmt.Sprintf("test-ris-scale-%d", time.Now().UnixNano())
	testutil.CreateNamespace(ns)
	DeferCleanup(testutil.DeleteNamespace, ns)

	set := newRolloutRecoverySet("scale", ns)
	set.Annotations[constants.RoleInstancePatternKey] = string(pattern)
	Expect(cli.Create(ctx, set)).To(Succeed())
	key := client.ObjectKeyFromObject(set)
	waitForStatus := func(replicas, ready int32) {
		Eventually(func(g Gomega) {
			var current workloadsv1alpha2.RoleInstanceSet
			g.Expect(cli.Get(ctx, key, &current)).To(Succeed())
			g.Expect(current.Status.ObservedGeneration).To(Equal(current.Generation))
			g.Expect(current.Status.Replicas).To(Equal(replicas))
			g.Expect(current.Status.ReadyReplicas).To(Equal(ready))
		}, 25*time.Second, 250*time.Millisecond).Should(Succeed())
	}
	waitForMembers := func(count int) []rolloutInstance {
		members := make([]rolloutInstance, count)
		Eventually(func(g Gomega) {
			var instances workloadsv1alpha2.RoleInstanceList
			g.Expect(cli.List(ctx, &instances, client.InNamespace(ns))).To(Succeed())
			g.Expect(instances.Items).To(HaveLen(count))
			for i := range instances.Items {
				ri := &instances.Items[i]
				g.Expect(metav1.IsControlledBy(ri, set)).To(BeTrue())
				g.Expect(ri.DeletionTimestamp).To(BeNil())
				var pods corev1.PodList
				g.Expect(cli.List(ctx, &pods, client.InNamespace(ns),
					client.MatchingLabels{constants.RoleInstanceNameLabelKey: ri.Name})).To(Succeed())
				g.Expect(pods.Items).To(HaveLen(1))
				g.Expect(metav1.IsControlledBy(&pods.Items[0], ri)).To(BeTrue())
				members[i] = rolloutInstance{RoleInstance: ri, pod: &pods.Items[0]}
			}
		}, 25*time.Second, 250*time.Millisecond).Should(Succeed())
		return members
	}

	waitForStatus(1, 0)
	makeRolloutPodReady(waitForMembers(1)[0])
	waitForStatus(1, 1)

	By("observing both creates before any further Pod status change")
	updateRolloutSpec(key, func(s *workloadsv1alpha2.RoleInstanceSet) { s.Spec.Replicas = ptr.To[int32](3) })
	waitForStatus(3, 1)
	for _, member := range waitForMembers(3) {
		if !podutil.IsPodReady(member.pod) {
			makeRolloutPodReady(member)
		}
	}
	waitForStatus(3, 3)

	By("observing both deletes and subsequent readiness changes on the survivor")
	updateRolloutSpec(key, func(s *workloadsv1alpha2.RoleInstanceSet) { s.Spec.Replicas = ptr.To[int32](1) })
	waitForStatus(1, 1)
	survivor := waitForMembers(1)[0]
	Expect(setPodReady(survivor.pod, false)).To(Succeed())
	waitForStatus(1, 0)
	makeRolloutPodReady(survivor)
	waitForStatus(1, 1)
}, Entry("Stateful", constants.StatefulPattern), Entry("Stateless", constants.StatelessPattern))

var _ = Describe("Stateful RoleInstanceSet rollout recovery", func() {
	const (
		timeout  = 25 * time.Second
		interval = 250 * time.Millisecond
	)

	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-stateful-rollout-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	It("holds the original Pod until preDelete is released during scale-down", func() {
		ctx, cli := testutil.Ctx, testutil.K8sClient
		const drain = "example.org/drain"
		set := newRolloutRecoverySet("drain", testNs)
		set.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
			PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{drain: "yes"}},
		}
		Expect(cli.Create(ctx, set)).To(Succeed())
		key := client.ObjectKeyFromObject(set)
		initial := awaitRolloutInstance(key, 0, "", "nginx:1.0")
		makeRolloutPodReady(initial)
		riKey, podKey := client.ObjectKeyFromObject(initial.RoleInstance), client.ObjectKeyFromObject(initial.pod)
		updateRolloutSpec(key, func(set *workloadsv1alpha2.RoleInstanceSet) { set.Spec.Replicas = ptr.To(int32(0)) })
		waiting := func(g Gomega) {
			var ri workloadsv1alpha2.RoleInstance
			g.Expect(cli.Get(ctx, riKey, &ri)).To(Succeed())
			g.Expect(ri.UID).To(Equal(initial.UID))
			g.Expect(ri.DeletionTimestamp).NotTo(BeNil())
			g.Expect(ri.Finalizers).To(ContainElement(constants.RoleInstancePreDeleteFinalizer))
			g.Expect(ri.Labels).To(HaveKeyWithValue(drain, "yes"))
			var pod corev1.Pod
			g.Expect(cli.Get(ctx, podKey, &pod)).To(Succeed())
			g.Expect(pod.UID).To(Equal(initial.pod.UID))
			g.Expect(pod.DeletionTimestamp).To(BeNil())
			g.Expect(pod.Labels).To(HaveKeyWithValue(drain, "yes"))
		}
		Eventually(waiting, timeout, interval).Should(Succeed())
		Consistently(waiting, time.Second, interval).Should(Succeed())
		releaseLifecycleSignal(riKey, drain)
		Eventually(func(g Gomega) {
			g.Expect(apierrors.IsNotFound(cli.Get(ctx, podKey, &corev1.Pod{}))).To(BeTrue())
			g.Expect(apierrors.IsNotFound(cli.Get(ctx, riKey, &workloadsv1alpha2.RoleInstance{}))).To(BeTrue())
		}, timeout, interval).Should(Succeed())
	})

	It("requires preUpdate after a policy-only edit on an unready Pod", func() {
		ctx, cli := testutil.Ctx, testutil.K8sClient
		const drain = "example.org/drain"
		set := newRolloutRecoverySet("policy", testNs)
		set.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
			PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{drain: "yes"}},
		}
		set.Spec.RoleInstanceTemplate.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart}
		Expect(cli.Create(ctx, set)).To(Succeed())
		key := client.ObjectKeyFromObject(set)
		initial := awaitRolloutInstance(key, 0, "", "nginx:1.0")
		makeRolloutPodReady(initial)
		riKey := client.ObjectKeyFromObject(initial.RoleInstance)
		awaitRolloutSet(key, func(s *workloadsv1alpha2.RoleInstanceSet) bool {
			return s.Status.ReadyReplicas == 1 && s.Status.CurrentRevision == s.Status.UpdateRevision
		})
		Eventually(func() error { return setPodReady(initial.pod, false) }, timeout, interval).Should(Succeed())
		awaitRolloutSet(key, func(s *workloadsv1alpha2.RoleInstanceSet) bool {
			return s.Status.ReadyReplicas == 0
		})
		updateRolloutSpec(key, func(s *workloadsv1alpha2.RoleInstanceSet) {
			s.Spec.RoleInstanceTemplate.RestartPolicyConfig.ActivateAfter = workloadsv1alpha2.RestartPolicyActivateAfterCreated
		})
		Eventually(func(g Gomega) {
			var ri workloadsv1alpha2.RoleInstance
			g.Expect(cli.Get(ctx, riKey, &ri)).To(Succeed())
			g.Expect(ri.Spec.RestartPolicyConfig.ActivateAfter).To(Equal(workloadsv1alpha2.RestartPolicyActivateAfterCreated))
			g.Expect(ri.Status.ObservedGeneration).To(Equal(ri.Generation))
			g.Expect(ri.Labels).NotTo(HaveKey(drain))
		}, timeout, interval).Should(Succeed())
		updateRolloutSpec(key, func(s *workloadsv1alpha2.RoleInstanceSet) {
			s.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
		})
		Eventually(func(g Gomega) {
			var ri workloadsv1alpha2.RoleInstance
			g.Expect(cli.Get(ctx, riKey, &ri)).To(Succeed())
			g.Expect(ri.Spec.Components[0].Template.Spec.Containers[0].Image).To(Equal("nginx:2.0"))
			var pod corev1.Pod
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(initial.pod), &pod)).To(Succeed())
			g.Expect(pod.Spec.Containers[0].Image).To(Equal("nginx:1.0"))
			g.Expect(pod.UID).To(Equal(initial.pod.UID))
			g.Expect(ri.Labels).To(HaveKeyWithValue(drain, "yes"))
		}, timeout, interval).Should(Succeed())
	})

	DescribeTable("gates Pod updates on the RoleInstance after the set publishes the target",
		func(strategy workloadsv1alpha2.UpdateStrategyType) {
			ctx, cli := testutil.Ctx, testutil.K8sClient
			const drain = "example.org/drain"
			const register = "example.org/register"
			set := newRolloutRecoverySet("hook", testNs)
			set.Spec.UpdateStrategy.Type = strategy
			set.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
				PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{drain: "yes"}},
				PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{register: "yes"}},
			}
			Expect(cli.Create(ctx, set)).To(Succeed())
			key := client.ObjectKeyFromObject(set)
			initial := awaitRolloutInstance(key, 0, "", "nginx:1.0")
			makeRolloutPodReady(initial)
			awaitRolloutSet(key, func(s *workloadsv1alpha2.RoleInstanceSet) bool {
				return s.Status.ReadyReplicas == 1 && s.Status.CurrentRevision == s.Status.UpdateRevision
			})
			riKey := client.ObjectKeyFromObject(initial.RoleInstance)
			registered := func(g Gomega) {
				var ri workloadsv1alpha2.RoleInstance
				g.Expect(cli.Get(ctx, riKey, &ri)).To(Succeed())
				g.Expect(ri.Status.Phase).To(Equal(workloadsv1alpha2.RoleInstancePhaseRunning))
				g.Expect(ri.Labels).To(HaveKeyWithValue(constants.RoleInstanceLifecycleHookStateKey, string(constants.RoleInstanceHookStatePostReady)))
				g.Expect(ri.Labels).To(HaveKeyWithValue(register, "yes"))
			}
			// A pending postReady must not hold the next update.
			Eventually(registered, timeout, interval).Should(Succeed())
			updateRolloutSpec(key, func(s *workloadsv1alpha2.RoleInstanceSet) {
				s.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
			})

			waiting := func(g Gomega) {
				var ri workloadsv1alpha2.RoleInstance
				g.Expect(cli.Get(ctx, riKey, &ri)).To(Succeed())
				g.Expect(ri.UID).To(Equal(initial.UID))
				g.Expect(ri.Spec.Components[0].Template.Spec.Containers[0].Image).To(Equal("nginx:2.0"))
				g.Expect(ri.Status.Phase).To(Equal(workloadsv1alpha2.RoleInstancePhaseUpdating))
				g.Expect(ri.Labels).To(HaveKeyWithValue(constants.RoleInstanceLifecycleHookStateKey, string(constants.RoleInstanceHookStatePreUpdate)))
				g.Expect(ri.Labels).To(HaveKeyWithValue(drain, "yes"))
				g.Expect(ri.Labels).NotTo(HaveKey(register))
				var pod corev1.Pod
				g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(initial.pod), &pod)).To(Succeed())
				g.Expect(pod.UID).To(Equal(initial.pod.UID))
				g.Expect(pod.DeletionTimestamp).To(BeNil())
				g.Expect(pod.Spec.Containers[0].Image).To(Equal("nginx:1.0"))
				g.Expect(pod.Labels).To(HaveKeyWithValue(drain, "yes"))
				g.Expect(pod.Labels).NotTo(HaveKey(constants.RoleInstanceLifecycleHookStateKey))
			}
			Eventually(waiting, timeout, interval).Should(Succeed())
			Consistently(waiting, time.Second, interval).Should(Succeed())

			releaseLifecycleSignal(riKey, drain)
			updated := awaitRolloutInstance(key, 0, initial.UID, "nginx:2.0")
			if strategy == workloadsv1alpha2.RecreatePodUpdateStrategyType {
				Expect(updated.pod.UID).NotTo(Equal(initial.pod.UID))
			} else {
				Expect(updated.pod.UID).To(Equal(initial.pod.UID))
			}
			// InPlaceIfPossible can expose the new image before the post-status
			// mirror cleanup removes the drain label. Poll the fresh Pod until
			// UID, image and the released drain label agree.
			expectedPodUID := updated.pod.UID
			Eventually(func(g Gomega) {
				var pod corev1.Pod
				g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(initial.pod), &pod)).To(Succeed())
				owner := metav1.GetControllerOf(&pod)
				g.Expect(owner).NotTo(BeNil())
				g.Expect(owner.UID).To(Equal(updated.UID))
				g.Expect(pod.UID).To(Equal(expectedPodUID))
				g.Expect(pod.Spec.Containers[0].Image).To(Equal("nginx:2.0"))
				g.Expect(pod.Labels).NotTo(HaveKey(drain))
				updated.pod = pod.DeepCopy()
			}, timeout, interval).Should(Succeed())
			makeRolloutPodReady(updated)
			Eventually(registered, timeout, interval).Should(Succeed())
		},
		Entry("RecreatePod", workloadsv1alpha2.RecreatePodUpdateStrategyType),
		Entry("InPlaceIfPossible", workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType),
	)

	DescribeTable("emits postReady after restart recovery",
		func(withPreRecover bool) {
			ctx, cli := testutil.Ctx, testutil.K8sClient
			const register = "example.org/register"
			const recoverSignal = "example.org/recover"
			set := newRolloutRecoverySet("recover", testNs)
			template := &set.Spec.RoleInstanceTemplate
			template.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart}
			template.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
				PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{register: "yes"}},
			}
			if withPreRecover {
				template.Lifecycle.PreRecover = &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{recoverSignal: "yes"}}
			}
			Expect(cli.Create(ctx, set)).To(Succeed())
			key := client.ObjectKeyFromObject(set)
			initial := awaitRolloutInstance(key, 0, "", "nginx:1.0")
			riKey := client.ObjectKeyFromObject(initial.RoleInstance)
			podKey := client.ObjectKeyFromObject(initial.pod)
			registered := func(g Gomega) {
				var ri workloadsv1alpha2.RoleInstance
				g.Expect(cli.Get(ctx, riKey, &ri)).To(Succeed())
				g.Expect(ri.UID).To(Equal(initial.UID))
				g.Expect(ri.Status.Phase).To(Equal(workloadsv1alpha2.RoleInstancePhaseRunning))
				g.Expect(ri.Labels).To(HaveKeyWithValue(register, "yes"))
				g.Expect(ri.Labels).To(HaveKeyWithValue(constants.RoleInstanceLifecycleHookStateKey, string(constants.RoleInstanceHookStatePostReady)))
			}
			makeRolloutPodReady(initial)
			Eventually(registered, timeout, interval).Should(Succeed())
			releaseLifecycleSignal(riKey, register)
			Expect(testutil.UpdatePodStatusOnConflict(ctx, initial.pod, func(pod *corev1.Pod) bool {
				testutil.SetPodContainerRestarted(pod, "nginx", 1)
				return false
			})).To(Succeed())

			if withPreRecover {
				waiting := func(g Gomega) {
					var ri workloadsv1alpha2.RoleInstance
					g.Expect(cli.Get(ctx, riKey, &ri)).To(Succeed())
					g.Expect(ri.Status.Phase).To(Equal(workloadsv1alpha2.RoleInstancePhaseRecovering))
					g.Expect(ri.Labels).To(HaveKeyWithValue(recoverSignal, "yes"))
					g.Expect(ri.Labels).NotTo(HaveKey(register))
					var pod corev1.Pod
					g.Expect(cli.Get(ctx, podKey, &pod)).To(Succeed())
					g.Expect(pod.UID).To(Equal(initial.pod.UID))
					g.Expect(pod.DeletionTimestamp).To(BeNil())
					g.Expect(pod.Labels).To(HaveKeyWithValue(recoverSignal, "yes"))
				}
				Eventually(waiting, timeout, interval).Should(Succeed())
				Consistently(waiting, time.Second, interval).Should(Succeed())
				releaseLifecycleSignal(riKey, recoverSignal)
			}

			Eventually(func(g Gomega) {
				var pod corev1.Pod
				g.Expect(cli.Get(ctx, podKey, &pod)).To(Succeed())
				g.Expect(pod.UID).NotTo(Equal(initial.pod.UID))
				var ri workloadsv1alpha2.RoleInstance
				g.Expect(cli.Get(ctx, riKey, &ri)).To(Succeed())
				g.Expect(ri.Labels).NotTo(HaveKey(register))
				g.Expect(ri.Labels).NotTo(HaveKey(recoverSignal))
			}, timeout, interval).Should(Succeed())
			replacement := awaitRolloutInstance(key, 0, initial.UID, "nginx:1.0")
			makeRolloutPodReady(replacement)
			Eventually(registered, timeout, interval).Should(Succeed())
		},
		Entry("with preRecover", true),
		Entry("without preRecover", false),
	)

	It("reserves rollout budget while preUpdate is pending and cancels it on rollback", func() {
		ctx, cli := testutil.Ctx, testutil.K8sClient
		const drain = "example.org/drain"
		set := newRolloutRecoverySet("hook-budget", testNs)
		set.Spec.Replicas = ptr.To[int32](2)
		set.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
			PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{drain: "yes"}},
		}
		Expect(cli.Create(ctx, set)).To(Succeed())
		key := client.ObjectKeyFromObject(set)
		low := awaitRolloutInstance(key, 0, "", "nginx:1.0")
		high := awaitRolloutInstance(key, 1, "", "nginx:1.0")
		makeRolloutPodReady(low)
		makeRolloutPodReady(high)
		awaitRolloutSet(key, func(s *workloadsv1alpha2.RoleInstanceSet) bool {
			return s.Status.ReadyReplicas == 2 && s.Status.CurrentRevision == s.Status.UpdateRevision
		})
		setImage := func(image string) {
			updateRolloutSpec(key, func(s *workloadsv1alpha2.RoleInstanceSet) {
				s.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = image
			})
		}
		setImage("nginx:2.0")
		waiting := func(g Gomega) {
			var first, second workloadsv1alpha2.RoleInstance
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(high.RoleInstance), &first)).To(Succeed())
			g.Expect(first.Labels).To(HaveKeyWithValue(drain, "yes"))
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(low.RoleInstance), &second)).To(Succeed())
			g.Expect(second.Spec.Components[0].Template.Spec.Containers[0].Image).To(Equal("nginx:1.0"))
			g.Expect(second.Labels).NotTo(HaveKey(drain))
		}
		Eventually(waiting, timeout, interval).Should(Succeed())
		Consistently(waiting, time.Second, interval).Should(Succeed())

		setImage("nginx:1.0")
		Eventually(func(g Gomega) {
			var ri workloadsv1alpha2.RoleInstance
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(high.RoleInstance), &ri)).To(Succeed())
			g.Expect(ri.UID).To(Equal(high.UID))
			g.Expect(ri.Spec.Components[0].Template.Spec.Containers[0].Image).To(Equal("nginx:1.0"))
			g.Expect(ri.Status.Phase).To(Equal(workloadsv1alpha2.RoleInstancePhaseRunning))
			g.Expect(ri.Labels).NotTo(HaveKey(constants.RoleInstanceLifecycleHookStateKey))
			g.Expect(ri.Labels).NotTo(HaveKey(drain))
			var pod corev1.Pod
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(high.pod), &pod)).To(Succeed())
			g.Expect(pod.UID).To(Equal(high.pod.UID))
			g.Expect(pod.Labels).NotTo(HaveKey(drain))
		}, timeout, interval).Should(Succeed())
		setImage("nginx:2.0")
		Eventually(waiting, timeout, interval).Should(Succeed())

		// Cancel a second update after the Pod has been lost. Holding the
		// terminating object forces recovery to span multiple reconciles.
		release := holdRolloutPod(high.pod)
		Expect(cli.Delete(ctx, high.pod, client.GracePeriodSeconds(0))).To(Succeed())
		setImage("nginx:1.0")
		recovering := func(g Gomega) {
			var ri workloadsv1alpha2.RoleInstance
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(high.RoleInstance), &ri)).To(Succeed())
			g.Expect(ri.Spec.Components[0].Template.Spec.Containers[0].Image).To(Equal("nginx:1.0"))
			g.Expect(ri.Status.Phase).To(Equal(workloadsv1alpha2.RoleInstancePhaseRecovering))
			g.Expect(ri.Status.CurrentRevision).NotTo(BeEmpty())
			g.Expect(ri.Status.CurrentRevision).To(Equal(ri.Status.UpdateRevision))
			g.Expect(ri.Labels).NotTo(HaveKey(drain))
		}
		Eventually(recovering, timeout, interval).Should(Succeed())
		Consistently(recovering, time.Second, interval).Should(Succeed())
		release()
		restored := awaitRolloutInstance(key, 1, high.UID, "nginx:1.0")
		Expect(restored.pod.UID).NotTo(Equal(high.pod.UID))
		makeRolloutPodReady(restored)
		setImage("nginx:2.0")
		Eventually(waiting, timeout, interval).Should(Succeed())
	})

	It("waits for terminating gang members before creating any RecreatePod replacement", func() {
		ctx, cli := testutil.Ctx, testutil.K8sClient
		set := newRolloutRecoverySet("gang-drain", testNs)
		set.Annotations[constants.RoleInstanceGangSchedulingAnnotationKey] = "true"
		set.Spec.RoleInstanceTemplate.Components[0].Size = ptr.To[int32](2)
		Expect(cli.Create(ctx, set)).To(Succeed())
		key := client.ObjectKeyFromObject(set)
		workers := func(g Gomega) []corev1.Pod {
			var list corev1.PodList
			g.Expect(cli.List(ctx, &list, client.InNamespace(testNs))).To(Succeed())
			return list.Items
		}
		var old []corev1.Pod
		Eventually(func(g Gomega) {
			old = workers(g)
			g.Expect(old).To(HaveLen(2))
		}, timeout, interval).Should(Succeed())
		owner := metav1.GetControllerOf(&old[0])
		Expect(owner).NotTo(BeNil())
		for i := range old {
			Expect(setPodReady(&old[i], true)).To(Succeed())
		}
		awaitRolloutSet(key, func(s *workloadsv1alpha2.RoleInstanceSet) bool {
			return s.Status.ReadyReplicas == 1 && s.Status.CurrentRevision == s.Status.UpdateRevision
		})

		release := holdRolloutPod(&old[0])
		updateRolloutSpec(key, func(s *workloadsv1alpha2.RoleInstanceSet) {
			s.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
		})
		Eventually(func(g Gomega) {
			var held corev1.Pod
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(&old[0]), &held)).To(Succeed())
			g.Expect(held.DeletionTimestamp).NotTo(BeNil())
			for _, pod := range workers(g) {
				g.Expect(pod.UID).NotTo(Equal(old[1].UID))
			}
		}, timeout, interval).Should(Succeed())
		Consistently(func(g Gomega) {
			pods := workers(g)
			g.Expect(pods).To(HaveLen(1), "new workers must not overlap the draining gang")
			g.Expect(pods[0].UID).To(Equal(old[0].UID))
		}, 2*time.Second, interval).Should(Succeed())

		release()
		var replacements []corev1.Pod
		Eventually(func(g Gomega) {
			replacements = workers(g)
			g.Expect(replacements).To(HaveLen(2))
			for i := range replacements {
				pod := &replacements[i]
				g.Expect(metav1.GetControllerOf(pod)).NotTo(BeNil())
				g.Expect(metav1.GetControllerOf(pod).UID).To(Equal(owner.UID))
				g.Expect(pod.UID).NotTo(BeElementOf(old[0].UID, old[1].UID))
				g.Expect(pod.Spec.Containers[0].Image).To(Equal("nginx:2.0"))
				g.Expect(pod.DeletionTimestamp).To(BeNil())
			}
		}, timeout, interval).Should(Succeed())
		for i := range replacements {
			Expect(setPodReady(&replacements[i], true)).To(Succeed())
		}
		awaitRolloutSet(key, func(s *workloadsv1alpha2.RoleInstanceSet) bool {
			return s.Status.ObservedGeneration == s.Generation && s.Status.UpdatedReadyReplicas == 1 && s.Status.CurrentRevision == s.Status.UpdateRevision
		})
	})

	It("replaces a stably unhealthy rollout target through the controller requeue path", func() {
		setName := "stale-rollout"
		setKey := types.NamespacedName{Name: setName, Namespace: testNs}

		set := newRolloutRecoverySet(setName, testNs)
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())

		instanceKey := types.NamespacedName{Name: fmt.Sprintf("%s-0", setName), Namespace: testNs}
		initialInstance := &workloadsv1alpha2.RoleInstance{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, instanceKey, initialInstance)
		}, timeout, interval).Should(Succeed(), "initial RoleInstance should be created")

		podKey := types.NamespacedName{Name: fmt.Sprintf("%s-0-worker-0", setName), Namespace: testNs}
		initialPod := &corev1.Pod{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, podKey, initialPod)
		}, timeout, interval).Should(Succeed(), "initial pod should be created")
		Expect(setPodReady(initialPod, true)).To(Succeed())
		Eventually(func() (int32, error) {
			created := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, created); err != nil {
				return 0, err
			}
			return created.Status.ReadyReplicas, nil
		}, timeout, interval).Should(Equal(int32(1)), "initial instance should become ready")

		Eventually(func() error {
			return setPodReady(initialPod, false)
		}, timeout, interval).Should(Succeed(), "initial pod should become unhealthy")
		Eventually(func() (int32, error) {
			created := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, created); err != nil {
				return 0, err
			}
			return created.Status.ReadyReplicas, nil
		}, timeout, interval).Should(Equal(int32(0)), "controller should observe the unhealthy instance")

		current := &workloadsv1alpha2.RoleInstanceSet{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, current)).To(Succeed())
		current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
		Expect(testutil.K8sClient.Update(testutil.Ctx, current)).To(Succeed())

		var updateRevision string
		Eventually(func() (string, error) {
			created := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, created); err != nil {
				return "", err
			}
			if created.Status.UpdateRevision == "" || created.Status.UpdateRevision == created.Status.CurrentRevision {
				return "", fmt.Errorf("update revision %q has not diverged from current revision %q", created.Status.UpdateRevision, created.Status.CurrentRevision)
			}
			updateRevision = created.Status.UpdateRevision
			return updateRevision, nil
		}, timeout, interval).ShouldNot(BeEmpty(), "update revision should be created")

		oldUID := initialInstance.UID
		Consistently(func() (types.UID, error) {
			instance := &workloadsv1alpha2.RoleInstance{}
			if err := testutil.K8sClient.Get(testutil.Ctx, instanceKey, instance); err != nil {
				return "", err
			}
			return instance.UID, nil
		}, 8*time.Second, interval).Should(Equal(oldUID), "replacement should wait for the stable-unhealthy window")

		Eventually(func() (bool, error) {
			instance := &workloadsv1alpha2.RoleInstance{}
			if err := testutil.K8sClient.Get(testutil.Ctx, instanceKey, instance); err != nil {
				return false, err
			}
			return instance.UID == oldUID && instance.Labels["controller-revision-hash"] == updateRevision, nil
		}, timeout, interval).Should(BeTrue(), "the RoleInstance should move to the update revision without being replaced")

		finalInstance := &workloadsv1alpha2.RoleInstance{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, instanceKey, finalInstance)).To(Succeed())
		Expect(finalInstance.UID).To(Equal(oldUID))
		Expect(finalInstance.Labels["controller-revision-hash"]).To(Equal(updateRevision))

		// The instance reaching the update revision alone does not prove the
		// member Pod was rebuilt: pin the replacement Pod explicitly.
		Eventually(func() error {
			pod := &corev1.Pod{}
			if err := testutil.K8sClient.Get(testutil.Ctx, podKey, pod); err != nil {
				return err
			}
			owner := metav1.GetControllerOf(pod)
			if owner == nil || owner.UID != finalInstance.UID {
				return fmt.Errorf("waiting for a pod owned by instance %s", finalInstance.UID)
			}
			if pod.Spec.Containers[0].Image != "nginx:2.0" {
				return fmt.Errorf("pod image %q, want nginx:2.0", pod.Spec.Containers[0].Image)
			}
			if pod.UID == initialPod.UID {
				return fmt.Errorf("the member Pod was not rebuilt")
			}
			return nil
		}, timeout, interval).Should(Succeed())
	})

	It("recovers early-rollback surge protection from persisted status", func() {
		set := newRolloutRecoverySet("persisted-rollback", testNs)
		set.Spec.UpdateStrategy.MaxSurge = ptr.To(intstr.FromInt32(1))
		set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstr.FromInt32(0))
		set.Spec.UpdateStrategy.Paused = true
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		setKey := types.NamespacedName{Name: set.Name, Namespace: testNs}
		baseKey := types.NamespacedName{Name: set.Name + "-0", Namespace: testNs}
		base := &workloadsv1alpha2.RoleInstance{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, baseKey, base)
		}, timeout, interval).Should(Succeed())

		// Seed only API state, as seen by a controller starting after the stale
		// base was replaced. No process-local replacement signal is involved.
		writer := statefulmode.NewRealStatefulInstanceSetStatusUpdater(testutil.K8sClient, nil, nil)
		Eventually(func() error {
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, set); err != nil {
				return err
			}
			if set.Status.UpdateRevision == "" || set.Status.CurrentRevision != set.Status.UpdateRevision {
				return fmt.Errorf("initial revisions have not converged")
			}
			return writer.PersistRolloutReplacementState(testutil.Ctx, set, &workloadsv1alpha2.RolloutReplacementState{
				UpdateRevision: set.Status.UpdateRevision,
				Replicas:       1,
			})
		}, timeout, interval).Should(Succeed())

		surge := base.DeepCopy()
		surge.ObjectMeta = metav1.ObjectMeta{
			Name: set.Name + "-1", Namespace: testNs,
			Labels: surge.Labels, Annotations: surge.Annotations, OwnerReferences: surge.OwnerReferences,
		}
		surge.Status = workloadsv1alpha2.RoleInstanceStatus{}
		surge.Labels[constants.RoleInstanceIndexLabelKey] = "1"
		surge.Labels[appsv1.StatefulSetPodNameLabel] = surge.Name
		for i := range surge.Spec.Components {
			labels := surge.Spec.Components[i].Template.Labels
			labels[constants.RoleInstanceIndexLabelKey] = "1"
			labels[constants.RoleInstanceNameLabelKey] = surge.Name
			labels[appsv1.StatefulSetPodNameLabel] = surge.Name
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, surge)).To(Succeed())
		surgePodKey := types.NamespacedName{Name: surge.Name + "-worker-0", Namespace: testNs}
		surgePod := &corev1.Pod{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, surgePodKey, surgePod)
		}, timeout, interval).Should(Succeed())
		Expect(setPodReady(surgePod, true)).To(Succeed())
		assertSurgeProtected := func() {
			Consistently(func() (types.UID, error) {
				current := &workloadsv1alpha2.RoleInstance{}
				if err := testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: surge.Name, Namespace: testNs}, current); err != nil {
					return "", err
				}
				return current.UID, nil
			}, 2*time.Second, interval).Should(Equal(surge.UID), "surge must survive while the base is not ready")
		}
		assertSurgeProtected()
		Eventually(func() error {
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, set); err != nil {
				return err
			}
			set.Spec.UpdateStrategy.Paused = false
			return testutil.K8sClient.Update(testutil.Ctx, set)
		}, timeout, interval).Should(Succeed())
		assertSurgeProtected()

		basePodKey := types.NamespacedName{Name: base.Name + "-worker-0", Namespace: testNs}
		basePod := &corev1.Pod{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, basePodKey, basePod)
		}, timeout, interval).Should(Succeed())
		Expect(setPodReady(basePod, true)).To(Succeed())
		Eventually(func() bool {
			current := &workloadsv1alpha2.RoleInstance{}
			return apierrors.IsNotFound(testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: surge.Name, Namespace: testNs}, current))
		}, timeout, interval).Should(BeTrue(), "surge should be released after the base converges")
		Eventually(func() (bool, error) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, current); err != nil {
				return false, err
			}
			return current.Status.RolloutReplacementState == nil, nil
		}, timeout, interval).Should(BeTrue(), "completed replacement intent should be cleared")
	})

	It("retains surge through a complete A to B to A rollback when partition decreases", func() {
		set := newRolloutRecoverySet("complete-rollback", testNs)
		set.Spec.Replicas = ptr.To[int32](2)
		set.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(1))
		set.Spec.UpdateStrategy.MaxSurge = ptr.To(intstr.FromInt32(1))
		set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstr.FromInt32(0))
		set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.TerminationGracePeriodSeconds = ptr.To[int64](0)
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		setKey := types.NamespacedName{Name: set.Name, Namespace: testNs}

		By("bringing both initial A instances to Ready")
		initialBase := awaitRolloutInstance(setKey, 1, "", "nginx:1.0")
		makeRolloutPodReady(initialBase)
		initialZero := awaitRolloutInstance(setKey, 0, "", "nginx:1.0")
		makeRolloutPodReady(initialZero)
		initialSet := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 2 && current.Status.CurrentRevision != "" && current.Status.CurrentRevision == current.Status.UpdateRevision
		})
		revisionA := initialSet.Status.CurrentRevision

		By("rolling out B to ordinal 1 while ordinal 0 remains at A")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
		})
		surgeB := awaitRolloutInstance(setKey, 2, "", "nginx:2.0")
		makeRolloutPodReady(surgeB)
		baseB := awaitRolloutInstance(setKey, 1, initialBase.UID, "nginx:2.0")
		makeRolloutPodReady(baseB)
		awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.CurrentRevision == revisionA && current.Status.UpdateRevision != revisionA && current.Status.UpdatedReadyReplicas > 0
		})
		Expect(awaitRolloutInstance(setKey, 0, "", "nginx:1.0").UID).To(Equal(initialZero.UID), "partition should leave ordinal 0 at A")

		By("rolling back to A and holding the replacement base unready")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:1.0"
		})
		// Depending on reconcile timing the surge ordinal can be reused or
		// recycled. Either way the B member must have been replaced.
		surgeA := awaitRolloutInstance(setKey, 2, "", "nginx:1.0")
		Expect(surgeA.pod.UID).NotTo(Equal(surgeB.pod.UID), "the rollback must replace the B surge Pod")
		makeRolloutPodReady(surgeA)
		baseA := awaitRolloutInstance(setKey, 1, baseB.UID, "nginx:1.0")
		awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			state := current.Status.RolloutReplacementState
			return current.Status.CurrentRevision == revisionA && current.Status.UpdateRevision == revisionA && state != nil && state.Partition == 1
		})

		By("lowering partition without releasing the Ready surge")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(0))
		})
		awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ObservedGeneration == current.Generation && current.Status.RolloutReplacementState != nil
		})
		Consistently(func() error {
			return readyRolloutSurgeUnchanged(surgeA, baseA)
		}, 2*time.Second, interval).Should(Succeed(), "surge must remain Ready while the replacement base is unready")

		By("releasing surge only after the replacement base is Ready")
		makeRolloutPodReady(baseA)
		Eventually(func() (bool, error) {
			return rolloutInstanceAndPodDeleted(surgeA)
		}, timeout, interval).Should(BeTrue(), "surge and its pod should be deleted after rollback completes")
		awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.RolloutReplacementState == nil && current.Status.ReadyReplicas == 2
		})
	})

	It("keeps base identities while RecreatePod rolls out with surge", func() {
		set := newRolloutRecoverySet("recreate-surge", testNs)
		set.Spec.Replicas = ptr.To[int32](2)
		set.Spec.UpdateStrategy.MaxSurge = ptr.To(intstr.FromInt32(1))
		set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstr.FromInt32(0))
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		setKey := client.ObjectKeyFromObject(set)

		By("bringing both initial instances to Ready")
		base0 := awaitRolloutInstance(setKey, 0, "", "nginx:1.0")
		makeRolloutPodReady(base0)
		base1 := awaitRolloutInstance(setKey, 1, "", "nginx:1.0")
		makeRolloutPodReady(base1)
		awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 2 && current.Status.CurrentRevision == current.Status.UpdateRevision
		})

		By("rolling out a same-shape revision with RecreatePod and surge")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
		})
		surge := awaitRolloutInstance(setKey, 2, "", "nginx:2.0")
		makeRolloutPodReady(surge)

		// Targets are processed in descending ordinal order, and the zero
		// maxUnavailable budget releases ordinal 0 only after ordinal 1 is
		// ready again.
		moved1 := awaitRolloutInstance(setKey, 1, base1.UID, "nginx:2.0")
		makeRolloutPodReady(moved1)
		moved0 := awaitRolloutInstance(setKey, 0, base0.UID, "nginx:2.0")
		makeRolloutPodReady(moved0)

		Expect(moved0.UID).To(Equal(base0.UID), "base RoleInstance identities survive a RecreatePod rollout")
		Expect(moved1.UID).To(Equal(base1.UID), "base RoleInstance identities survive a RecreatePod rollout")
		Expect(moved0.pod.UID).NotTo(Equal(base0.pod.UID), "member Pods are rebuilt under RecreatePod")
		Expect(moved1.pod.UID).NotTo(Equal(base1.pod.UID), "member Pods are rebuilt under RecreatePod")
		Expect(moved0.Spec.GetUpdatePolicy().Type).To(Equal(workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod))
		Expect(moved1.Spec.GetUpdatePolicy().Type).To(Equal(workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod))

		By("releasing the surge once the rollout completes")
		awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 2 &&
				current.Status.CurrentRevision == current.Status.UpdateRevision &&
				current.Status.UpdateRevision != ""
		})
		Eventually(func(g Gomega) {
			list := &workloadsv1alpha2.RoleInstanceList{}
			g.Expect(testutil.K8sClient.List(testutil.Ctx, list, client.InNamespace(testNs), client.MatchingLabels{"app": set.Name})).To(Succeed())
			g.Expect(list.Items).To(ConsistOf(HaveField("UID", base0.UID), HaveField("UID", base1.UID)))
			for i := range list.Items {
				g.Expect(list.Items[i].DeletionTimestamp).To(BeNil())
			}
		}, timeout, interval).Should(Succeed())
	})

	It("restores the same ordinal when an in-progress scale-down is canceled", func() {
		set := newRolloutRecoverySet("cancel-scale-down", testNs)
		set.Spec.Replicas = ptr.To[int32](2)
		set.Spec.PodManagementPolicy = constants.OrderedReadyPodManagement
		set.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceSetLifecycle{
			PreDelete: &workloadsv1alpha2.RoleInstanceSetLifecycleHook{
				LabelsHandler: map[string]string{"consumer.example/held": "true"},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		setKey := client.ObjectKeyFromObject(set)
		makeRolloutPodReady(awaitRolloutInstance(setKey, 0, "", "nginx:1.0"))
		held := awaitRolloutInstance(setKey, 1, "", "nginx:1.0")
		makeRolloutPodReady(held)
		heldKey := client.ObjectKeyFromObject(held.RoleInstance)
		Eventually(func() error {
			current := &workloadsv1alpha2.RoleInstance{}
			if err := testutil.K8sClient.Get(testutil.Ctx, heldKey, current); err != nil {
				return err
			}
			before := current.DeepCopy()
			current.Labels["consumer.example/held"] = "true"
			return testutil.K8sClient.Patch(testutil.Ctx, current, client.MergeFrom(before))
		}, timeout, interval).Should(Succeed())

		scale := func(replicas int32) {
			updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
				current.Spec.Replicas = ptr.To(replicas)
			})
		}
		state := func() (constants.RoleInstanceLifecycleStateType, error) {
			current := &workloadsv1alpha2.RoleInstance{}
			if err := testutil.K8sClient.Get(testutil.Ctx, heldKey, current); err != nil {
				return "", err
			}
			if current.UID != held.UID || current.DeletionTimestamp != nil {
				return "", fmt.Errorf("held ordinal was deleted or replaced")
			}
			return instancelifecycle.GetRoleInstanceLifecycleState(current), nil
		}
		scale(1)
		Eventually(state, timeout, interval).Should(Equal(constants.RoleInstanceLifecycleStatePreparingDelete))
		scale(2)
		Eventually(state, timeout, interval).Should(Equal(constants.RoleInstanceLifecycleStateNormal))
		scale(1)
		Eventually(state, timeout, interval).Should(Equal(constants.RoleInstanceLifecycleStatePreparingDelete))
	})
})

type rolloutInstance struct {
	*workloadsv1alpha2.RoleInstance
	pod *corev1.Pod
}

// awaitRolloutInstance waits for the ordinal's RoleInstance to run image.
// A non-empty wantUID additionally requires identity preservation, which pins
// the contracts that survive a same-shape rollout; an empty UID accepts both
// a same-identity spec move and an object replacement.
func awaitRolloutInstance(setKey types.NamespacedName, ordinal int, wantUID types.UID, image string) rolloutInstance {
	var observed rolloutInstance
	key := types.NamespacedName{Name: fmt.Sprintf("%s-%d", setKey.Name, ordinal), Namespace: setKey.Namespace}
	Eventually(func() error {
		instance := &workloadsv1alpha2.RoleInstance{}
		if err := testutil.K8sClient.Get(testutil.Ctx, key, instance); err != nil {
			return err
		}
		if wantUID != "" && instance.UID != wantUID {
			return fmt.Errorf("waiting for instance %s to keep UID %s, got %s", key, wantUID, instance.UID)
		}
		if instance.DeletionTimestamp != nil || instance.Spec.Components[0].Template.Spec.Containers[0].Image != image {
			// A same-shape revision converges through a spec move that keeps the
			// observed UID; surge recycling and topology revisions replace the
			// object. Both are valid here: the contract under test is that the
			// instance reaches the target image with a matching member pod.
			return fmt.Errorf("waiting for instance %s at %s", key, image)
		}
		if instance.Labels["controller-revision-hash"] == "" {
			return fmt.Errorf("waiting for revision label on instance %s", key)
		}
		pod := &corev1.Pod{}
		if err := testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: key.Name + "-worker-0", Namespace: key.Namespace}, pod); err != nil {
			return err
		}
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.UID != instance.UID {
			// envtest has no garbage collector. If a stale pod survived a
			// replacement from an older protocol generation, emulate collection
			// of its old pod so the new pod can exist.
			if err := deleteOrphanedRolloutPod(pod); err != nil {
				return err
			}
			return fmt.Errorf("waiting for pod owned by instance %s", instance.UID)
		}
		if pod.DeletionTimestamp != nil || pod.Spec.Containers[0].Image != image {
			return fmt.Errorf("waiting for new %s pod %s", image, pod.Name)
		}
		observed = rolloutInstance{RoleInstance: instance, pod: pod}
		return nil
	}, 25*time.Second, 250*time.Millisecond).Should(Succeed())
	return observed
}

func releaseLifecycleSignal(key client.ObjectKey, label string) {
	EventuallyWithOffset(1, func() error {
		var ri workloadsv1alpha2.RoleInstance
		if err := testutil.K8sClient.Get(testutil.Ctx, key, &ri); err != nil {
			return err
		}
		base := ri.DeepCopy()
		delete(ri.Labels, label)
		return testutil.K8sClient.Patch(testutil.Ctx, &ri, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	}, 25*time.Second, 250*time.Millisecond).Should(Succeed())
}

func makeRolloutPodReady(instance rolloutInstance) {
	Eventually(func() error {
		return setPodReady(instance.pod, true)
	}, 25*time.Second, 250*time.Millisecond).Should(Succeed())
	Eventually(func() (bool, error) {
		current := &workloadsv1alpha2.RoleInstance{}
		if err := testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, current); err != nil {
			return false, err
		}
		return current.UID == instance.UID && rolloutInstanceReady(current), nil
	}, 25*time.Second, 250*time.Millisecond).Should(BeTrue())
}

func awaitRolloutSet(key types.NamespacedName, check func(*workloadsv1alpha2.RoleInstanceSet) bool) *workloadsv1alpha2.RoleInstanceSet {
	current := &workloadsv1alpha2.RoleInstanceSet{}
	Eventually(func() (bool, error) {
		if err := testutil.K8sClient.Get(testutil.Ctx, key, current); err != nil {
			return false, err
		}
		return check(current), nil
	}, 25*time.Second, 250*time.Millisecond).Should(BeTrue())
	return current
}

func updateRolloutSpec(key types.NamespacedName, change func(*workloadsv1alpha2.RoleInstanceSet)) {
	Eventually(func() error {
		current := &workloadsv1alpha2.RoleInstanceSet{}
		if err := testutil.K8sClient.Get(testutil.Ctx, key, current); err != nil {
			return err
		}
		change(current)
		return testutil.K8sClient.Update(testutil.Ctx, current)
	}, 25*time.Second, 250*time.Millisecond).Should(Succeed())
}

func readyRolloutSurgeUnchanged(surge, replacement rolloutInstance) error {
	current := &workloadsv1alpha2.RoleInstance{}
	if err := testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: surge.Name, Namespace: surge.Namespace}, current); err != nil {
		return err
	}
	if current.UID != surge.UID || current.DeletionTimestamp != nil || !rolloutInstanceReady(current) {
		return fmt.Errorf("surge instance was replaced, terminated, or became unready")
	}
	pod := &corev1.Pod{}
	if err := testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: surge.pod.Name, Namespace: surge.Namespace}, pod); err != nil {
		return err
	}
	if pod.UID != surge.pod.UID || pod.DeletionTimestamp != nil || !podutil.IsPodReady(pod) {
		return fmt.Errorf("surge pod was replaced, terminated, or became unready")
	}
	if err := testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: replacement.Name, Namespace: replacement.Namespace}, current); err != nil {
		return err
	}
	if current.UID != replacement.UID || rolloutInstanceReady(current) {
		return fmt.Errorf("replacement base was replaced again or unexpectedly became ready")
	}
	return nil
}

func rolloutInstanceReady(instance *workloadsv1alpha2.RoleInstance) bool {
	for _, condition := range instance.Status.Conditions {
		if condition.Type == workloadsv1alpha2.RoleInstanceReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func rolloutInstanceAndPodDeleted(surge rolloutInstance) (bool, error) {
	instance := &workloadsv1alpha2.RoleInstance{}
	err := testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: surge.Name, Namespace: surge.Namespace}, instance)
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	pod := &corev1.Pod{}
	err = testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: surge.pod.Name, Namespace: surge.Namespace}, pod)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, deleteOrphanedRolloutPod(pod)
}

func deleteOrphanedRolloutPod(pod *corev1.Pod) error {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "RoleInstance" {
		return fmt.Errorf("pod %s has no RoleInstance owner", pod.Name)
	}
	instance := &workloadsv1alpha2.RoleInstance{}
	err := testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{Name: owner.Name, Namespace: pod.Namespace}, instance)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil && instance.UID == owner.UID {
		return fmt.Errorf("pod %s still has a live owner", pod.Name)
	}
	return client.IgnoreNotFound(testutil.K8sClient.Delete(testutil.Ctx, pod, client.GracePeriodSeconds(0), client.Preconditions{UID: &pod.UID}))
}

func holdRolloutPod(member *corev1.Pod) func() {
	const hold = "test.rbg.io/hold-drain"
	Expect(testutil.UpdatePodOnConflict(testutil.Ctx, member, func(p *corev1.Pod) bool { return !controllerutil.AddFinalizer(p, hold) })).To(Succeed())
	released := false
	release := func() {
		if !released {
			Expect(testutil.UpdatePodOnConflict(testutil.Ctx, member, func(p *corev1.Pod) bool { return !controllerutil.RemoveFinalizer(p, hold) })).To(Succeed())
			released = true
		}
	}
	DeferCleanup(release)
	return release
}

func setPodReady(snapshot *corev1.Pod, ready bool) error {
	return testutil.UpdatePodStatusOnConflict(testutil.Ctx, snapshot, func(pod *corev1.Pod) bool {
		if ready {
			testutil.SetPodRunningAndReady(pod)
		} else {
			pod.Status.Phase = corev1.PodRunning
			pod.Status.Conditions = []corev1.PodCondition{
				{
					Type:               corev1.PodReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: metav1.Now(),
				},
				{
					Type:               corev1.ContainersReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: metav1.Now(),
				},
			}
			for i := range pod.Status.ContainerStatuses {
				pod.Status.ContainerStatuses[i].Ready = false
			}
		}
		return false
	})
}

func newRolloutRecoverySet(name, namespace string) *workloadsv1alpha2.RoleInstanceSet {
	return &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Annotations: map[string]string{
				constants.RoleInstancePatternKey: string(constants.StatefulPattern),
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Replicas:            ptr.To[int32](1),
			PodManagementPolicy: constants.ParallelPodManagement,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": name},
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
				MaxUnavailable: ptr.To(intstr.FromInt32(1)),
				MaxSurge:       ptr.To(intstr.FromInt32(0)),
			},
		},
	}
}
