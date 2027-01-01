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

package rolescopedports_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validation"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	"sigs.k8s.io/controller-runtime/pkg/client"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	inplacepod "sigs.k8s.io/rbgs/pkg/inplace/pod"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

var _ = Describe("RoleScoped update completion", func() {
	for _, mode := range []string{"Stateful", "Stateless"} {
		It("finishes an in-place image update while a newer paused target lacks ports in "+mode, func() {
			group := createManagedWorkers("completion", mode, httpConfig, 1)
			start := waitForWorkers(group.Namespace, mode, 1, "")
			start.markReady()
			ctx, cli := testutil.Ctx, testutil.K8sClient
			initial, member := &start.instances[0], &start.pods[0]

			// Hold the Pod at its old revision by leaving no room for the
			// in-place update annotation. The RI can still accept the new image.
			const hold = "example.org/hold"
			Expect(testutil.UpdatePodOnConflict(ctx, member, func(p *corev1.Pod) bool {
				space := validation.TotalAnnotationSizeLimitB - len(hold)
				for k, v := range p.Annotations {
					space -= len(k) + len(v)
				}
				p.Annotations[hold] = strings.Repeat("x", space)
				return false
			})).To(Succeed())

			const image = "registry.k8s.io/pause:3.10"
			base := group.DeepCopy()
			group.Spec.Roles[0].StandalonePattern.Template.Spec.Containers[0].Image = image
			Expect(cli.Patch(ctx, group, client.MergeFrom(base))).To(Succeed())
			instance := func(g Gomega) *workloadsv1alpha2.RoleInstance {
				var ri workloadsv1alpha2.RoleInstance
				g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(initial), &ri)).To(Succeed())
				g.Expect(ri.UID).To(Equal(initial.UID))
				g.Expect(ri.DeletionTimestamp).To(BeNil())
				g.Expect(ri.Status.ComponentStatuses).To(HaveLen(1))
				g.Expect(ri.Spec.Components[0].Template.Spec.Containers[0].Image).To(Equal(image))
				g.Expect(ri.Spec.Components[0].Template.Annotations).To(HaveKeyWithValue(portallocator.PortAllocatorAnnotationKey, httpConfig))
				return &ri
			}
			gate := And(HaveField("Type", workloadsv1alpha2.RoleInstanceInPlaceUpdateReady), HaveField("Status", corev1.ConditionTrue))
			var revision string
			Eventually(func(g Gomega) {
				ri := instance(g)
				g.Expect(ri.Status.ObservedGeneration).To(Equal(ri.Generation))
				g.Expect(ri.Status.ComponentStatuses[0].UpdatedReplicas).To(BeZero())
				g.Expect(ri.Status.Conditions).NotTo(ContainElement(gate))
				revision = ri.Labels[appsv1.ControllerRevisionHashLabelKey]
				g.Expect(revision).NotTo(Equal(initial.Labels[appsv1.ControllerRevisionHashLabelKey]))
			}, timeout, interval).Should(Succeed())

			base = group.DeepCopy()
			role := &group.Spec.Roles[0]
			role.RolloutStrategy.RollingUpdate.Paused = true
			blocked := httpWithExtraPorts(50)
			role.StandalonePattern.Template.Annotations[portallocator.PortAllocatorAnnotationKey] = blocked
			Expect(cli.Patch(ctx, group, client.MergeFrom(base))).To(Succeed())
			Eventually(func(g Gomega) {
				s := workerSet(g, group)
				g.Expect(s.Spec.UpdateStrategy.Paused).To(BeTrue())
				g.Expect(s.Status.ObservedGeneration).To(Equal(s.Generation))
				g.Expect(s.Status.UpdateRevision).To(BeEmpty())
				g.Expect(s.Spec.RoleInstanceTemplate.Components[0].Template.Annotations).To(
					HaveKeyWithValue(portallocator.PortAllocatorAnnotationKey, blocked))
				g.Expect(instance(g).Status.Conditions).NotTo(ContainElement(gate))
			}, timeout, interval).Should(Succeed())

			Expect(testutil.UpdatePodOnConflict(ctx, member, func(p *corev1.Pod) bool {
				delete(p.Annotations, hold)
				return false
			})).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(testutil.UpdatePodStatusOnConflict(ctx, member, func(p *corev1.Pod) bool {
					if p.Spec.Containers[0].Image != image || testutil.ShouldSkipPodStatusUpdate(p) {
						return true
					}
					status := &p.Status.ContainerStatuses[0]
					changed := status.Image != image
					if changed {
						status.Image = image
						status.ImageID = "sha256:" + strings.Repeat("a", 64)
						status.RestartCount++
					}
					ready := podutil.IsPodReady(p)
					inplacepod.UpdatePodReadyCondition(p)
					return !changed && ready == podutil.IsPodReady(p)
				})).To(Succeed())
				var pod corev1.Pod
				g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(member), &pod)).To(Succeed())
				g.Expect(pod.UID).To(Equal(member.UID))
				g.Expect(pod.DeletionTimestamp).To(BeNil())
				g.Expect(pod.Status.ContainerStatuses[0].Image).To(Equal(image))
				ri := instance(g)
				g.Expect(ri.Labels).To(HaveKeyWithValue(appsv1.ControllerRevisionHashLabelKey, revision))
				g.Expect(ri.Status.ComponentStatuses[0].UpdatedReplicas).To(Equal(int32(1)))
				g.Expect(ri.Status.Conditions).To(ContainElement(gate))
				g.Expect(ri.Status.Conditions).To(ContainElement(And(
					HaveField("Type", workloadsv1alpha2.RoleInstanceReady), HaveField("Status", corev1.ConditionTrue))))
				g.Expect(podutil.IsPodReady(&pod)).To(BeTrue())
				s := expectPortBlocker(g, group)
				g.Expect(s.Spec.UpdateStrategy.Paused).To(BeTrue())
				g.Expect(s.Status.ReadyReplicas).To(Equal(int32(1)))
				g.Expect(s.Status.UpdatedReplicas).To(BeZero())
			}, timeout, interval).Should(Succeed())
		})
	}
})
