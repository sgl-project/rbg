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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappers "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

func createManagedWorkers(name, mode, config string, replicas int32) *workloadsv1alpha2.RoleBasedGroup {
	GinkgoHelper()
	ns := testutil.CreateNamespace(name + "-" + strings.ToLower(mode))
	template := httpTemplate()
	template.Annotations[portallocator.PortAllocatorAnnotationKey] = config
	role := wrappers.BuildStandaloneRole("worker").WithTemplate(&template).WithReplicas(replicas).
		WithAnnotations(map[string]string{constants.RoleInstancePatternKey: mode}).
		WithRollingUpdate(workloadsv1alpha2.RollingUpdate{Type: workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType}).Obj()
	role.PodManagementPolicy = constants.ParallelPodManagement
	group := wrappers.BuildBasicRoleBasedGroup("group", ns.Name).WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
	Expect(testutil.K8sClient.Create(testutil.Ctx, group)).To(Succeed())
	return group
}

func updateWorkerPorts(group *workloadsv1alpha2.RoleBasedGroup, config string, replicas, partition int32) {
	GinkgoHelper()
	base := group.DeepCopy()
	role := &group.Spec.Roles[0]
	role.Replicas = ptr.To(replicas)
	role.StandalonePattern.Template.Annotations[portallocator.PortAllocatorAnnotationKey] = config
	role.RolloutStrategy.RollingUpdate.Partition = ptr.To(intstr.FromInt32(partition))
	Expect(workloadsv1alpha2.ValidateRollingUpdate(group)).To(Succeed())
	Expect(testutil.K8sClient.Patch(testutil.Ctx, group, client.MergeFrom(base))).To(Succeed())
}

func workerSet(g Gomega, group *workloadsv1alpha2.RoleBasedGroup) *workloadsv1alpha2.RoleInstanceSet {
	var set workloadsv1alpha2.RoleInstanceSet
	key := client.ObjectKey{Namespace: group.Namespace, Name: group.GetWorkloadName(&group.Spec.Roles[0])}
	g.Expect(testutil.K8sClient.Get(testutil.Ctx, key, &set)).To(Succeed())
	g.Expect(metav1.IsControlledBy(&set, group)).To(BeTrue())
	return &set
}

var _ = Describe("Managed port revisions", func() {
	for _, mode := range []string{"Stateful", "Stateless"} {
		Context(mode, func() {
			It("scales in during a port conflict without advancing or replacing retained workers", func() {
				group := createManagedWorkers("scale-in", mode, httpConfig, 3)
				before := waitForWorkers(group.Namespace, mode, 3, "")
				before.markReady()
				http := before.set.Annotations["worker.http"]
				revisions := before.revisions()
				// Envtest leaves the deleted RI's Pod behind. Follow each retained owner's original Pod.
				pods := make(map[types.UID]*corev1.Pod)
				for i := range before.pods {
					pod := &before.pods[i]
					owner := metav1.GetControllerOf(pod)
					Expect(owner).NotTo(BeNil())
					pods[owner.UID] = pod
				}

				set := before.set.DeepCopy()
				set.Annotations["worker.http"] = "31049"
				if http == "31049" {
					set.Annotations["worker.http"] = "31048"
				}
				Expect(testutil.K8sClient.Patch(testutil.Ctx, set, client.MergeFrom(&before.set))).To(Succeed())
				conflict := func(g Gomega) *workloadsv1alpha2.RoleInstanceSet {
					live := workerSet(g, group)
					g.Expect(live.Status.ObservedGeneration).To(Equal(live.Generation))
					g.Expect(live.Annotations["worker.http"]).To(Equal(set.Annotations["worker.http"]))
					g.Expect(live.Status.Conditions).To(ContainElement(And(
						HaveField("ObservedGeneration", live.Generation),
						HaveField("Message", ContainSubstring("conflicting RoleScoped port worker.http")))))
					return live
				}
				Eventually(func(g Gomega) { conflict(g) }, timeout, interval).Should(Succeed())

				base := group.DeepCopy()
				group.Spec.Roles[0].Replicas = ptr.To[int32](2)
				Expect(testutil.K8sClient.Patch(testutil.Ctx, group, client.MergeFrom(base))).To(Succeed())
				retained := func(g Gomega, desired int32, config string) {
					live := conflict(g)
					g.Expect(*live.Spec.Replicas).To(Equal(desired))
					g.Expect(live.Spec.RoleInstanceTemplate.Components[0].Template.Annotations).To(HaveKeyWithValue(portallocator.PortAllocatorAnnotationKey, config))
					g.Expect(live.Annotations).NotTo(HaveKey("worker.rpc"))
					g.Expect(live.Status.Replicas).To(Equal(int32(2)))
					g.Expect(live.Status.ReadyReplicas).To(Equal(int32(2)))
					var instances workloadsv1alpha2.RoleInstanceList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &instances, client.InNamespace(group.Namespace))).To(Succeed())
					g.Expect(instances.Items).To(HaveLen(2))
					for _, ri := range instances.Items {
						g.Expect(ri.DeletionTimestamp).To(BeNil())
						g.Expect(metav1.IsControlledBy(&ri, live)).To(BeTrue())
						if mode == "Stateful" {
							g.Expect(ri.Name).To(BeElementOf(live.Name+"-0", live.Name+"-1"))
						}
						g.Expect(ri.Annotations).To(HaveKeyWithValue("worker.http", http))
						g.Expect(ri.Spec.Components[0].Template.Annotations).To(HaveKeyWithValue(portallocator.PortAllocatorAnnotationKey, httpConfig))
						g.Expect(revisions).To(HaveKeyWithValue(ri.UID, ri.Labels[appsv1.ControllerRevisionHashLabelKey]))
						old := pods[ri.UID]
						g.Expect(old).NotTo(BeNil())
						var pod corev1.Pod
						g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(old), &pod)).To(Succeed())
						g.Expect(pod.DeletionTimestamp).To(BeNil())
						g.Expect(pod.UID).To(Equal(old.UID))
						g.Expect(metav1.IsControlledBy(&pod, &ri)).To(BeTrue())
						g.Expect(pod.Labels[appsv1.ControllerRevisionHashLabelKey]).To(Equal(revisions[pod.UID]))
						expectInjectedPort(g, &pod, "HTTP_PORT", http)
					}
				}
				Eventually(func(g Gomega) { retained(g, 2, httpConfig) }, timeout, interval).Should(Succeed())

				updateWorkerPorts(group, bothConfig, 3, 0)
				blocked := func(g Gomega) { retained(g, 3, bothConfig) }
				Eventually(blocked, timeout, interval).Should(Succeed())
				Consistently(blocked, time.Second, interval).Should(Succeed())
			})

			It("recovers the RPC still required by a partition before replacing a lost instance", func() {
				group := createManagedWorkers("partition", mode, bothConfig, 3)
				before := waitForWorkers(group.Namespace, mode, 3, "")
				http := before.set.Annotations["worker.http"]
				rpc := allocatedPort(Default, &before.set, "worker.rpc")
				before.markReady()
				updateWorkerPorts(group, httpConfig, 3, 2)
				var victim workloadsv1alpha2.RoleInstance
				Eventually(func(g Gomega) {
					set := workerSet(g, group)
					g.Expect(set.Status.UpdateRevision).NotTo(Equal(set.Status.CurrentRevision))
					g.Expect(set.Status.UpdatedReplicas).To(Equal(int32(1)))
					var instances workloadsv1alpha2.RoleInstanceList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &instances, client.InNamespace(group.Namespace))).To(Succeed())
					var old []workloadsv1alpha2.RoleInstance
					for _, ri := range instances.Items {
						if ri.Spec.Components[0].Template.Annotations[portallocator.PortAllocatorAnnotationKey] == bothConfig {
							old = append(old, ri)
						}
					}
					g.Expect(old).To(HaveLen(2))
					victim = old[0]
				}, timeout, interval).Should(Succeed())

				set := workerSet(Default, group)
				base := set.DeepCopy()
				set.Annotations["worker.rpc"] = "32002"
				Expect(testutil.K8sClient.Patch(testutil.Ctx, set, client.MergeFrom(base))).To(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(workerSet(g, group).Status.Conditions).To(ContainElement(HaveField("Message", ContainSubstring("conflicting RoleScoped port worker.rpc"))))
				}, timeout, interval).Should(Succeed())
				Expect(testutil.K8sClient.Delete(testutil.Ctx, &victim, client.Preconditions{UID: &victim.UID})).To(Succeed())
				// Wait for the RI deletion to reach the cache before mimicking GC.
				// Otherwise a stale reconcile can recreate an orphan in envtest.
				Eventually(func(g Gomega) {
					g.Expect(workerSet(g, group).Status.Replicas).To(Equal(int32(2)))
					var pods corev1.PodList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &pods, client.InNamespace(group.Namespace))).To(Succeed())
					for i := range pods.Items {
						pod := &pods.Items[i]
						if metav1.IsControlledBy(pod, &victim) {
							g.Expect(client.IgnoreNotFound(testutil.K8sClient.Delete(testutil.Ctx, pod, client.GracePeriodSeconds(0), client.Preconditions{UID: &pod.UID}))).To(Succeed())
						}
					}
					g.Expect(pods.Items).To(HaveLen(2))
				}, timeout, interval).Should(Succeed())

				// Legacy RBG stopped writing RPC when it was removed from the target.
				base = set.DeepCopy()
				delete(set.Annotations, "worker.rpc")
				Expect(testutil.K8sClient.Patch(testutil.Ctx, set, client.MergeFrom(base))).To(Succeed())
				after := waitForWorkers(group.Namespace, mode, 3, http)
				Expect(after.set.Annotations).To(HaveKeyWithValue("worker.rpc", rpc))
				oldCount, oldPods := 0, 0
				for i := range after.instances {
					ri := &after.instances[i]
					Expect(ri.UID).NotTo(Equal(victim.UID))
					if ri.Spec.Components[0].Template.Annotations[portallocator.PortAllocatorAnnotationKey] != bothConfig {
						continue
					}
					oldCount++
					Expect(ri.Annotations).To(HaveKeyWithValue("worker.rpc", rpc))
					for j := range after.pods {
						if metav1.IsControlledBy(&after.pods[j], ri) {
							oldPods++
							expectInjectedPort(Default, &after.pods[j], "RPC_PORT", rpc)
						}
					}
				}
				Expect(oldCount).To(Equal(2))
				Expect(oldPods).To(Equal(2))
			})

			It("blocks two distinct active keys sharing a historical port and recovers", func() {
				// Occupy the pool once, then request a different key in isolation.
				// Its value must match one of the retained historical assignments.
				group := createManagedWorkers("collision", mode, httpWithExtraPorts(49), 0)
				Eventually(func(g Gomega) {
					allocatedPort(g, workerSet(g, group), "worker.p48")
				}, timeout, interval).Should(Succeed())
				const rpcConfig = `{"allocations":[{"name":"rpc","env":"RPC_PORT","scope":"RoleScoped"}]}`
				updateWorkerPorts(group, rpcConfig, 0, 0)
				var collision string
				Eventually(func(g Gomega) {
					set := workerSet(g, group)
					rpc := allocatedPort(g, set, "worker.rpc")
					for key, port := range set.Annotations {
						if key != "worker.rpc" && strings.HasPrefix(key, "worker.") && port == rpc {
							collision = strings.TrimPrefix(key, "worker.")
						}
					}
					g.Expect(collision).NotTo(BeEmpty())
				}, timeout, interval).Should(Succeed())
				updateWorkerPorts(group, strings.Replace(bothConfig, "http", collision, 1), 1, 0)
				Eventually(func(g Gomega) {
					set := workerSet(g, group)
					g.Expect(set.Status.ObservedGeneration).To(Equal(set.Generation))
					g.Expect(set.Status.Conditions).To(ContainElement(HaveField("Message", ContainSubstring("both use"))))
					var instances workloadsv1alpha2.RoleInstanceList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &instances, client.InNamespace(group.Namespace))).To(Succeed())
					g.Expect(instances.Items).To(BeEmpty())
				}, timeout, interval).Should(Succeed())
				updateWorkerPorts(group, httpConfig, 1, 0)
				waitForWorkers(group.Namespace, mode, 1, "")
			})
		})
	}
})
