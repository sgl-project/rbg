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
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	coreapply "k8s.io/client-go/applyconfigurations/core/v1"
	metaapply "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	apply "sigs.k8s.io/rbgs/client-go/applyconfiguration/workloads/v1alpha2"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappers "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

const (
	httpConfig = `{"allocations":[{"name":"http","env":"HTTP_PORT","scope":"RoleScoped"}]}`
	bothConfig = `{"allocations":[{"name":"http","env":"HTTP_PORT","scope":"RoleScoped"},{"name":"rpc","env":"RPC_PORT","scope":"RoleScoped"}]}`
	timeout    = 15 * time.Second
	interval   = 100 * time.Millisecond
)

// The allocator is process-wide, so these cases have their own test binary.
func TestRoleScopedPorts(t *testing.T) {
	t.Setenv("USE_EXISTING_CLUSTER", "false")
	RegisterFailHandler(Fail)
	RunSpecs(t, "RoleScoped ports")
}

var _ = BeforeSuite(func() {
	Expect(portallocator.SetupPortAllocator(31000, 50, "random", true, nil)).To(Succeed())
	testutil.SetupTestEnv()
})

var _ = AfterSuite(testutil.TeardownTestEnv)

func httpTemplate() corev1.PodTemplateSpec {
	template := wrappers.BuildBasicPodTemplateSpec()
	template.Annotations = map[string]string{portallocator.PortAllocatorAnnotationKey: httpConfig}
	return template
}

func directSet(namespace, mode string) *workloadsv1alpha2.RoleInstanceSet {
	labels := map[string]string{"app": "worker"}
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Name: "workers", Namespace: namespace, Labels: labels,
		Annotations: map[string]string{constants.RoleInstancePatternKey: mode},
	}}
	set.Spec.Replicas = ptr.To[int32](2)
	set.Spec.PodManagementPolicy = constants.ParallelPodManagement
	set.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
	set.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{
		{Name: "worker", Size: ptr.To[int32](1), Template: httpTemplate()},
	}
	return set
}

func allocatedPort(g Gomega, set *workloadsv1alpha2.RoleInstanceSet, key string) string {
	g.Expect(set.Annotations).To(HaveKey(key))
	value := set.Annotations[key]
	port, err := strconv.Atoi(value)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(port).To(BeNumerically(">=", 31000))
	g.Expect(port).To(BeNumerically("<", 31050))
	return value
}

type workers struct {
	set       workloadsv1alpha2.RoleInstanceSet
	instances []workloadsv1alpha2.RoleInstance
	pods      []corev1.Pod
}

func expectInjectedPort(g Gomega, pod *corev1.Pod, name, value string) {
	port, err := strconv.Atoi(value)
	g.Expect(err).NotTo(HaveOccurred())
	container := pod.Spec.Containers[0]
	g.Expect(container.Env).To(ContainElement(corev1.EnvVar{Name: name, Value: value}))
	g.Expect(container.Ports).To(ContainElement(HaveField("ContainerPort", Equal(int32(port)))))
}

func waitForWorkers(namespace, mode string, replicas int, preset string) workers {
	var result workers
	EventuallyWithOffset(1, func(g Gomega) {
		var sets workloadsv1alpha2.RoleInstanceSetList
		var instances workloadsv1alpha2.RoleInstanceList
		var pods corev1.PodList
		for _, list := range []client.ObjectList{&sets, &instances, &pods} {
			g.Expect(testutil.K8sClient.List(testutil.Ctx, list, client.InNamespace(namespace))).To(Succeed())
		}
		g.Expect(sets.Items).To(HaveLen(1))
		set := sets.Items[0]
		g.Expect(set.Annotations).To(HaveKeyWithValue(constants.RoleInstancePatternKey, mode))
		http := preset
		if http == "" {
			http = allocatedPort(g, &set, "worker.http")
		}
		g.Expect(set.Annotations).To(HaveKeyWithValue("worker.http", http))
		g.Expect(set.Status.UpdateRevision).NotTo(BeEmpty())
		g.Expect(instances.Items).To(HaveLen(replicas))
		for _, instance := range instances.Items {
			g.Expect(instance.DeletionTimestamp).To(BeNil())
			g.Expect(instance.Labels[appsv1.ControllerRevisionHashLabelKey]).NotTo(BeEmpty())
			g.Expect(instance.Annotations).To(HaveKeyWithValue("worker.http", http))
		}
		g.Expect(pods.Items).To(HaveLen(replicas))
		for _, pod := range pods.Items {
			g.Expect(pod.DeletionTimestamp).To(BeNil())
			g.Expect(pod.Labels[appsv1.ControllerRevisionHashLabelKey]).NotTo(BeEmpty())
			expectInjectedPort(g, &pod, "HTTP_PORT", http)
		}
		result = workers{set: set, instances: instances.Items, pods: pods.Items}
	}, timeout, interval).Should(Succeed())
	return result
}

func (w workers) revisions() map[types.UID]string {
	revisions := map[types.UID]string{w.set.UID: w.set.Status.UpdateRevision}
	for _, instance := range w.instances {
		revisions[instance.UID] = instance.Labels[appsv1.ControllerRevisionHashLabelKey]
	}
	for _, pod := range w.pods {
		revisions[pod.UID] = pod.Labels[appsv1.ControllerRevisionHashLabelKey]
	}
	return revisions
}

func (w workers) markReady() {
	GinkgoHelper()
	for i := range w.pods {
		Expect(testutil.UpdatePodStatusOnConflict(testutil.Ctx, &w.pods[i], func(pod *corev1.Pod) bool {
			testutil.SetPodRunningAndReady(pod)
			return false
		})).To(Succeed())
	}
	key := client.ObjectKeyFromObject(&w.set)
	Eventually(func(g Gomega) {
		var set workloadsv1alpha2.RoleInstanceSet
		g.Expect(testutil.K8sClient.Get(testutil.Ctx, key, &set)).To(Succeed())
		g.Expect(set.Status.ReadyReplicas).To(Equal(int32(len(w.instances))))
	}, timeout, interval).Should(Succeed())
}

var _ = Describe("RoleScoped ports", func() {
	It("keeps a role annotation on the shared Service when its key is allocated on the set", func() {
		ns := testutil.CreateNamespace("shared-service-port-key")
		template := httpTemplate()
		role := wrappers.BuildStandaloneRole("worker").WithTemplate(&template).
			WithAnnotations(map[string]string{"worker.http": "team"}).Obj()
		group := wrappers.BuildBasicRoleBasedGroup("group", ns.Name).WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
		Expect(testutil.K8sClient.Create(testutil.Ctx, group)).To(Succeed())

		service := waitForWorkers(ns.Name, "Stateful", 1, "").set.Spec.SharedHeadlessService
		Expect(service).NotTo(BeNil())
		Expect(service.AnnotationKeys).NotTo(ContainElement("worker.http"))
		key := client.ObjectKey{Namespace: ns.Name, Name: service.Name}
		Eventually(func(g Gomega) {
			var live corev1.Service
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, key, &live)).To(Succeed())
			g.Expect(live.Annotations).To(HaveKeyWithValue("worker.http", "team"))
		}, timeout, interval).Should(Succeed())
	})

	It("keeps a legacy shared port when RBG stops applying the annotation", func() {
		ns := testutil.CreateNamespace("legacy-handoff")
		template := httpTemplate()
		role := wrappers.BuildStandaloneRole("worker").WithTemplate(&template).Obj()
		group := wrappers.BuildBasicRoleBasedGroup("group", ns.Name).WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
		key := client.ObjectKey{Namespace: ns.Name, Name: group.GetWorkloadName(&role)}
		labels := group.GetCommonLabelsFromRole(&role)
		// Seed the old rbg Apply ownership before the parent resumes reconciliation.
		component := apply.RoleInstanceComponent().WithName("worker").WithSize(1).
			WithTemplate(coreapply.PodTemplateSpec().WithAnnotations(template.Annotations))
		legacy := apply.RoleInstanceSet(key.Name, key.Namespace).WithLabels(labels).
			WithAnnotations(map[string]string{"worker.http": "32001"}).
			WithSpec(apply.RoleInstanceSetSpec().WithReplicas(0).
				WithSelector(metaapply.LabelSelector().WithMatchLabels(labels)).
				WithRoleInstanceTemplate(apply.RoleInstanceTemplate().WithComponents(component)))
		Expect(testutil.K8sClient.Apply(testutil.Ctx, legacy, client.FieldOwner("rbg"))).To(Succeed())
		owners := func(g Gomega) []string {
			var set workloadsv1alpha2.RoleInstanceSet
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, key, &set)).To(Succeed())
			g.Expect(set.Annotations).To(HaveKeyWithValue("worker.http", "32001"))
			var managers []string
			for _, entry := range set.ManagedFields {
				if entry.Operation == metav1.ManagedFieldsOperationApply && entry.FieldsV1 != nil && strings.Contains(string(entry.FieldsV1.Raw), `"f:worker.http"`) {
					managers = append(managers, entry.Manager)
				}
			}
			return managers
		}
		Eventually(owners, timeout, interval).Should(ConsistOf("rbg", "ris-role-ports"))
		Expect(testutil.K8sClient.Create(testutil.Ctx, group)).To(Succeed())
		Eventually(owners, timeout, interval).Should(ConsistOf("ris-role-ports"))
		waitForWorkers(ns.Name, "Stateful", 1, "32001")
	})

	for _, mode := range []string{"Stateful", "Stateless"} {
		Context(mode, func() {
			DescribeTable("allocates a shared port for a directly created set", func(location string) {
				ns := testutil.CreateNamespace("direct-" + strings.ToLower(mode) + "-" + location)
				set := directSet(ns.Name, mode)
				if location == "component" {
					component := &set.Spec.RoleInstanceTemplate.Components[0]
					component.Annotations = component.Template.Annotations
					component.Template.Annotations = nil
				}
				Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
				waitForWorkers(ns.Name, mode, 2, "")
			},
				Entry("from the pod template", "template"),
				Entry("from the component", "component"),
			)

			It("restores the shared value from instances without rolling them", func() {
				ns := testutil.CreateNamespace("restore-" + strings.ToLower(mode))
				set := directSet(ns.Name, mode)
				if mode == string(constants.StatelessPattern) {
					set.Spec.Selector = nil
				}
				// Outside the allocation range so a new random draw cannot pass.
				const preset = "32001"
				set.Annotations["worker.http"] = preset
				Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
				before := waitForWorkers(ns.Name, mode, 2, preset)
				repair := func(target client.Object, value string) {
					GinkgoHelper()
					damaged := target.DeepCopyObject().(client.Object)
					if value == "" {
						delete(damaged.GetAnnotations(), "worker.http")
					} else {
						damaged.GetAnnotations()["worker.http"] = value
					}
					Expect(testutil.K8sClient.Patch(testutil.Ctx, damaged, client.MergeFrom(target))).To(Succeed())
					Expect(damaged.GetAnnotations()["worker.http"]).To(Equal(value))
					after := waitForWorkers(ns.Name, mode, 2, preset)
					Expect(after.set.Generation).To(Equal(before.set.Generation))
					Expect(after.revisions()).To(Equal(before.revisions()))
				}
				repair(set, "")
				repair(set, "65536")
				repair(&before.instances[0], "")
			})

			It("repairs a paused replica using ports retained for its earlier revision", func() {
				ns := testutil.CreateNamespace("paused-" + strings.ToLower(mode))
				set := directSet(ns.Name, mode)
				set.Spec.Replicas = ptr.To[int32](1)
				set.Spec.RoleInstanceTemplate.Components[0].Template.Annotations[portallocator.PortAllocatorAnnotationKey] = bothConfig
				Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
				before := waitForWorkers(ns.Name, mode, 1, "")
				rpc := before.set.Annotations["worker.rpc"]
				Expect(rpc).NotTo(BeEmpty())
				instance := &before.instances[0]
				Expect(instance.Annotations).To(HaveKeyWithValue("worker.rpc", rpc))
				for _, config := range []string{httpConfig, ""} {
					base := set.DeepCopy()
					set.Spec.UpdateStrategy.Paused = true
					set.Spec.RoleInstanceTemplate.Components[0].Template.Annotations[portallocator.PortAllocatorAnnotationKey] = config
					Expect(testutil.K8sClient.Patch(testutil.Ctx, set, client.MergeFrom(base))).To(Succeed())
					Eventually(func(g Gomega) {
						var live workloadsv1alpha2.RoleInstanceSet
						g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(set), &live)).To(Succeed())
						g.Expect(live.Status.ObservedGeneration).To(Equal(set.Generation))
						g.Expect(live.Annotations).To(HaveKeyWithValue("worker.rpc", rpc))
					}, timeout, interval).Should(Succeed())

					patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"worker.rpc":null}}}`))
					Expect(testutil.K8sClient.Patch(testutil.Ctx, instance, patch)).To(Succeed())
					Expect(instance.Annotations).NotTo(HaveKey("worker.rpc"))
					Eventually(func(g Gomega) {
						var live workloadsv1alpha2.RoleInstance
						g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(instance), &live)).To(Succeed())
						g.Expect(live.UID).To(Equal(instance.UID))
						g.Expect(live.Spec.Components[0].Template.Annotations).To(HaveKeyWithValue(portallocator.PortAllocatorAnnotationKey, bothConfig))
						g.Expect(live.Annotations).To(HaveKeyWithValue("worker.rpc", rpc))
					}, timeout, interval).Should(Succeed())
				}
			})

			It("blocks an unsafe replacement but permits scaling to zero on a conflicting port", func() {
				ns := testutil.CreateNamespace("conflict-" + strings.ToLower(mode))
				set := directSet(ns.Name, mode)
				set.Spec.Replicas = ptr.To[int32](1)
				set.Spec.UpdateStrategy.Type = workloadsv1alpha2.RecreatePodUpdateStrategyType
				set.Annotations["worker.http"] = "32001"
				Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
				before := waitForWorkers(ns.Name, mode, 1, "32001")
				before.markReady()
				base := set.DeepCopy()
				set.Annotations["worker.http"] = "32002"
				set.Spec.RoleInstanceTemplate.Components[0].Template.Annotations[portallocator.PortAllocatorAnnotationKey] = bothConfig
				Expect(testutil.K8sClient.Patch(testutil.Ctx, set, client.MergeFrom(base))).To(Succeed())
				Eventually(func(g Gomega) {
					var live workloadsv1alpha2.RoleInstanceSet
					g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(set), &live)).To(Succeed())
					g.Expect(live.Status.Conditions).To(ContainElement(And(
						HaveField("Type", workloadsv1alpha2.RoleInstanceSetProgressing),
						HaveField("Status", corev1.ConditionTrue),
						HaveField("ObservedGeneration", set.Generation),
						HaveField("Message", ContainSubstring("worker.http")))))
					g.Expect(live.Annotations).NotTo(HaveKey("worker.rpc"))
					var instances workloadsv1alpha2.RoleInstanceList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &instances, client.InNamespace(ns.Name))).To(Succeed())
					g.Expect(instances.Items).To(HaveLen(1))
					g.Expect(instances.Items[0].UID).To(Equal(before.instances[0].UID))
					g.Expect(instances.Items[0].DeletionTimestamp).To(BeNil())
					g.Expect(instances.Items[0].Generation).To(Equal(before.instances[0].Generation))
					g.Expect(instances.Items[0].Annotations["worker.http"]).To(Equal(before.instances[0].Annotations["worker.http"]))
				}, timeout, interval).Should(Succeed())

				patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":0}}`))
				Expect(testutil.K8sClient.Patch(testutil.Ctx, set, patch)).To(Succeed())
				Eventually(func(g Gomega) {
					var instances workloadsv1alpha2.RoleInstanceList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &instances, client.InNamespace(ns.Name))).To(Succeed())
					g.Expect(instances.Items).To(BeEmpty())
				}, timeout, interval).Should(Succeed())
			})

			DescribeTable("keeps HTTP and adds RPC to the managed set", func(strategy workloadsv1alpha2.UpdateStrategyType, staleRPC bool) {
				namespace := "managed-" + strings.ToLower(mode+"-"+string(strategy))
				if staleRPC {
					namespace += "-stale"
				}
				ns := testutil.CreateNamespace(namespace)
				template := httpTemplate()
				role := wrappers.BuildStandaloneRole("worker").WithTemplate(&template).
					WithAnnotations(map[string]string{constants.RoleInstancePatternKey: mode}).
					WithRollingUpdate(workloadsv1alpha2.RollingUpdate{Type: strategy}).Obj()
				group := wrappers.BuildBasicRoleBasedGroup("group", ns.Name).WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
				Expect(testutil.K8sClient.Create(testutil.Ctx, group)).To(Succeed())
				before := waitForWorkers(ns.Name, mode, 1, "")
				before.markReady()
				key := client.ObjectKeyFromObject(&before.set)
				if staleRPC {
					// Legacy in-place removal left the old number on an HTTP-only RI.
					ri := before.instances[0].DeepCopy()
					ri.Annotations["worker.rpc"] = "1234"
					Expect(testutil.K8sClient.Patch(testutil.Ctx, ri, client.MergeFrom(&before.instances[0]))).To(Succeed())
				}

				Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
					var live workloadsv1alpha2.RoleBasedGroup
					if err := testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(group), &live); err != nil {
						return err
					}
					live.Spec.Roles[0].StandalonePattern.Template.Annotations[portallocator.PortAllocatorAnnotationKey] = bothConfig
					return testutil.K8sClient.Update(testutil.Ctx, &live)
				})).To(Succeed())
				http := before.set.Annotations["worker.http"]
				var rpc string
				var updated workloadsv1alpha2.RoleInstance
				Eventually(func(g Gomega) {
					var set workloadsv1alpha2.RoleInstanceSet
					g.Expect(testutil.K8sClient.Get(testutil.Ctx, key, &set)).To(Succeed())
					g.Expect(set.Spec.UpdateStrategy.Type).To(Equal(strategy))
					g.Expect(set.Annotations).To(HaveKeyWithValue("worker.http", http))
					rpc = allocatedPort(g, &set, "worker.rpc")
					g.Expect(rpc).NotTo(Equal(http))
					var instances workloadsv1alpha2.RoleInstanceList
					g.Expect(testutil.K8sClient.List(testutil.Ctx, &instances, client.InNamespace(ns.Name))).To(Succeed())
					g.Expect(instances.Items).To(HaveLen(1))
					updated = instances.Items[0]
					g.Expect(updated.DeletionTimestamp).To(BeNil())
					g.Expect(updated.Spec.Components[0].Template.Annotations).To(HaveKeyWithValue(portallocator.PortAllocatorAnnotationKey, bothConfig))
					g.Expect(updated.Annotations).To(HaveKeyWithValue("worker.http", http))
					g.Expect(updated.Annotations).To(HaveKeyWithValue("worker.rpc", rpc))
				}, timeout, interval).Should(Succeed())

				if strategy == workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType {
					Expect(updated.UID).To(Equal(before.instances[0].UID))
				} else {
					Expect(updated.UID).NotTo(Equal(before.instances[0].UID))
				}
				// envtest has no garbage collector. Recreate the Pod from the updated RI.
				oldPod := &before.pods[0]
				Expect(metav1.IsControlledBy(oldPod, &before.instances[0])).To(BeTrue())
				err := testutil.K8sClient.Delete(testutil.Ctx, oldPod, client.GracePeriodSeconds(0), client.Preconditions{UID: &oldPod.UID})
				Expect(client.IgnoreNotFound(err)).To(Succeed())
				after := waitForWorkers(ns.Name, mode, 1, http)
				Expect(after.set.Annotations["worker.rpc"]).To(Equal(rpc))
				Expect(after.pods[0].UID).NotTo(Equal(oldPod.UID))
				Expect(metav1.IsControlledBy(&after.pods[0], &updated)).To(BeTrue())
				expectInjectedPort(Default, &after.pods[0], "RPC_PORT", rpc)
			},
				Entry("with InPlaceIfPossible", workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType, false),
				Entry("with a stale RPC annotation after in-place removal", workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType, true),
				Entry("with RecreatePod", workloadsv1alpha2.RecreatePodUpdateStrategyType, false),
			)
		})
	}
})
