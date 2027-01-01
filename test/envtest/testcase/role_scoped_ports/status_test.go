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
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappers "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

func httpWithExtraPorts(extra int) string {
	ports := make([]string, 1, 1+extra)
	ports[0] = `{"name":"http","env":"HTTP_PORT","scope":"RoleScoped"}`
	for i := range extra {
		ports = append(ports, fmt.Sprintf(`{"name":"p%d","env":"PORT_%d","scope":"RoleScoped"}`, i, i))
	}
	return `{"allocations":[` + strings.Join(ports, ",") + `]}`
}

func expectPortBlocker(g Gomega, group *workloadsv1alpha2.RoleBasedGroup) *workloadsv1alpha2.RoleInstanceSet {
	set := workerSet(g, group)
	g.Expect(set.Status.ObservedGeneration).To(Equal(set.Generation))
	g.Expect(set.Status.Conditions).To(ContainElement(And(
		HaveField("Type", workloadsv1alpha2.RoleInstanceSetProgressing),
		HaveField("Status", corev1.ConditionTrue),
		HaveField("ObservedGeneration", set.Generation),
		HaveField("Message", ContainSubstring("requested 51 ports")))))
	return set
}

var _ = Describe("RoleScoped allocation failure", func() {
	for _, mode := range []string{"Stateful", "Stateless"} {
		Context(mode, func() {
			const key = portallocator.PortAllocatorAnnotationKey
			role := func() workloadsv1alpha2.RoleSpec {
				template := httpTemplate()
				return wrappers.BuildStandaloneRole("worker").WithTemplate(&template).
					WithAnnotations(map[string]string{constants.RoleInstancePatternKey: mode}).
					WithRollingUpdate(workloadsv1alpha2.RollingUpdate{Type: workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType}).Obj()
			}

			It("publishes the initial blocker and recovers when the role fits", func() {
				ns := testutil.CreateNamespace("initial-failure-" + strings.ToLower(mode))
				group := wrappers.BuildBasicRoleBasedGroup("group", ns.Name).WithRoles([]workloadsv1alpha2.RoleSpec{role()}).Obj()
				group.Spec.Roles[0].StandalonePattern.Template.Annotations[key] = httpWithExtraPorts(50)
				Expect(testutil.K8sClient.Create(testutil.Ctx, group)).To(Succeed())
				Eventually(func(g Gomega) {
					s := expectPortBlocker(g, group)
					g.Expect(s.Status.Replicas).To(BeZero())
					g.Expect(s.Status.CurrentReplicas).To(BeZero())
					g.Expect(s.Status.ReadyReplicas).To(BeZero())
					g.Expect(s.Status.AvailableReplicas).To(BeZero())
					g.Expect(s.Status.UpdatedReplicas).To(BeZero())
					g.Expect(s.Status.UpdatedReadyReplicas).To(BeZero())
					var instances workloadsv1alpha2.RoleInstanceList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &instances, client.InNamespace(ns.Name))).To(Succeed())
					g.Expect(instances.Items).To(BeEmpty())
					var events corev1.EventList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &events, client.InNamespace(ns.Name))).To(Succeed())
					g.Expect(events.Items).To(ContainElement(And(
						HaveField("InvolvedObject.UID", s.UID),
						HaveField("Type", corev1.EventTypeWarning),
						HaveField("Reason", "RoleScopedPortAllocationFailed"))))
				}, timeout, interval).Should(Succeed())
				base := group.DeepCopy()
				group.Spec.Roles[0].StandalonePattern.Template.Annotations[key] = httpConfig
				Expect(testutil.K8sClient.Patch(testutil.Ctx, group, client.MergeFrom(base))).To(Succeed())
				after := waitForWorkers(ns.Name, mode, 1, "")
				after.markReady()
				Eventually(func(g Gomega) {
					var s workloadsv1alpha2.RoleInstanceSet
					g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(&after.set), &s)).To(Succeed())
					g.Expect(s.Status.ObservedGeneration).To(Equal(s.Generation))
					g.Expect(s.Status.UpdatedReadyReplicas).To(Equal(int32(1)))
					g.Expect(s.Status.Conditions).NotTo(ContainElement(HaveField("Message", ContainSubstring("requested 51 ports"))))
				}, timeout, interval).Should(Succeed())
			})

			It("keeps observing readiness while an update is blocked", func() {
				ns := testutil.CreateNamespace("blocked-readiness-" + strings.ToLower(mode))
				group := wrappers.BuildBasicRoleBasedGroup("group", ns.Name).WithRoles([]workloadsv1alpha2.RoleSpec{role()}).Obj()
				Expect(testutil.K8sClient.Create(testutil.Ctx, group)).To(Succeed())
				before := waitForWorkers(ns.Name, mode, 1, "")
				before.markReady()
				base := group.DeepCopy()
				group.Spec.Roles[0].StandalonePattern.Template.Annotations[key] = httpWithExtraPorts(50)
				Expect(testutil.K8sClient.Patch(testutil.Ctx, group, client.MergeFrom(base))).To(Succeed())
				expectReady := func(ready int32) {
					EventuallyWithOffset(1, func(g Gomega) {
						s := expectPortBlocker(g, group)
						g.Expect(s.Status.Replicas).To(Equal(int32(1)))
						g.Expect(s.Status.ReadyReplicas).To(Equal(ready))
						g.Expect(s.Status.AvailableReplicas).To(Equal(ready))
						g.Expect(s.Status.UpdatedReplicas).To(BeZero())
						g.Expect(s.Status.UpdatedReadyReplicas).To(BeZero())
						var live workloadsv1alpha2.RoleBasedGroup
						g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(group), &live)).To(Succeed())
						g.Expect(live.Status.RoleStatuses).To(HaveLen(1))
						g.Expect(live.Status.RoleStatuses[0].ReadyReplicas).To(Equal(ready))
					}, timeout, interval).Should(Succeed())
				}
				expectReady(1)
				Expect(testutil.UpdatePodStatusOnConflict(testutil.Ctx, &before.pods[0], func(pod *corev1.Pod) bool {
					testutil.SetPodCondition(pod, corev1.ContainersReady, corev1.ConditionFalse)
					testutil.SetPodCondition(pod, corev1.PodReady, corev1.ConditionFalse)
					pod.Status.ContainerStatuses[0].Ready = false
					return false
				})).To(Succeed())
				expectReady(0)
			})

			It("holds the group rollout budget until shared ports are available", func() {
				ns := testutil.CreateNamespace("blocked-budget-" + strings.ToLower(mode))
				strategy := wrappers.BuildRecreateRolloutStrategy(1, 0, 0)
				strategy.Type = workloadsv1alpha2.InPlaceUpdateStrategyType
				set := wrappers.BuildBasicRoleBasedGroupSet("groups", ns.Name).WithReplicas(2).WithRolloutStrategy(strategy).Obj()
				set.Spec.GroupTemplate.Spec.Roles = []workloadsv1alpha2.RoleSpec{role()}
				Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
				fetch := func(g Gomega) *workloadsv1alpha2.RoleBasedGroupSet {
					var live workloadsv1alpha2.RoleBasedGroupSet
					g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(set), &live)).To(Succeed())
					g.Expect(live.Status.ObservedGeneration).To(Equal(set.Generation))
					return &live
				}
				converge := func(g Gomega) {
					var pods corev1.PodList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &pods, client.InNamespace(ns.Name))).To(Succeed())
					for i := range pods.Items {
						g.Expect(testutil.UpdatePodStatusOnConflict(testutil.Ctx, &pods.Items[i], func(p *corev1.Pod) bool {
							if testutil.ShouldSkipPodStatusUpdate(p) || podutil.IsPodReady(p) {
								return true
							}
							testutil.SetPodRunningAndReady(p)
							return false
						})).To(Succeed())
					}
					current := fetch(g)
					g.Expect(current.Status.UpdatedReadyReplicas).To(Equal(int32(2)))
					g.Expect(meta.IsStatusConditionFalse(current.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))).To(BeTrue())
				}
				Eventually(converge, timeout, interval).Should(Succeed())
				update := func(cfg string) {
					base := set.DeepCopy()
					set.Spec.GroupTemplate.Spec.Roles[0].StandalonePattern.Template.Annotations[key] = cfg
					Expect(testutil.K8sClient.Patch(testutil.Ctx, set, client.MergeFrom(base))).To(Succeed())
				}
				update(httpWithExtraPorts(50))
				expectInstances := func(g Gomega, config string) {
					var instances workloadsv1alpha2.RoleInstanceList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &instances, client.InNamespace(ns.Name))).To(Succeed())
					g.Expect(instances.Items).To(HaveLen(2))
					for _, instance := range instances.Items {
						g.Expect(instance.DeletionTimestamp).To(BeNil())
						g.Expect(instance.Spec.Components[0].Template.Annotations).To(HaveKeyWithValue(key, config))
					}
				}
				blocked := func(g Gomega) {
					current := fetch(g)
					g.Expect(current.Status.UpdatedReadyReplicas).To(BeZero())
					g.Expect(meta.IsStatusConditionTrue(current.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))).To(BeTrue())
					var children workloadsv1alpha2.RoleBasedGroupList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &children, client.InNamespace(ns.Name))).To(Succeed())
					g.Expect(children.Items).To(HaveLen(2))
					updated := 0
					for i := range children.Items {
						child := &children.Items[i]
						if child.Labels[constants.GroupSetRevisionLabelKey] != current.Status.UpdateRevision {
							continue
						}
						updated++
						request := child.Annotations[constants.RolloutRequestAnnotationKey]
						g.Expect(request).NotTo(BeEmpty())
						g.Expect(child.Status.ObservedRolloutRequest).NotTo(Equal(request))
						expectPortBlocker(g, child)
					}
					g.Expect(updated).To(Equal(1))
					expectInstances(g, httpConfig)
				}
				Eventually(blocked, timeout, interval).Should(Succeed())
				Consistently(blocked, time.Second, interval).Should(Succeed())
				update(bothConfig)
				Eventually(func(g Gomega) {
					converge(g)
					expectInstances(g, bothConfig)
				}, timeout, interval).Should(Succeed())
			})
		})
	}
})
