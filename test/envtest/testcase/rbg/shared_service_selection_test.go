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

package rbg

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
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	componentdiscovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

var _ = Describe("SharedServiceSelection", func() {
	const (
		sssTimeout  = time.Second * 60
		sssInterval = time.Millisecond * 500
	)

	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-sss-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	// createRbg creates an RBG and returns the
	// object as persisted by the API server, so that defaulted fields are visible.
	createRbg := func(name string, roles ...workloadsv1alpha2.RoleSpec) *workloadsv1alpha2.RoleBasedGroup {
		rbg := wrappersv2.BuildBasicRoleBasedGroup(name, testNs).
			WithRoles(roles).
			Obj()
		ExpectWithOffset(1, testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

		created := &workloadsv1alpha2.RoleBasedGroup{}
		ExpectWithOffset(1, testutil.K8sClient.Get(
			testutil.Ctx, types.NamespacedName{Name: name, Namespace: testNs}, created,
		)).Should(Succeed())
		return created
	}

	// updateRbg re-reads the RBG and applies mutate, retrying on conflict because the controller
	// writes to the same object.
	updateRbg := func(name string, mutate func(*workloadsv1alpha2.RoleBasedGroup)) {
		ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latest := &workloadsv1alpha2.RoleBasedGroup{}
			if err := testutil.K8sClient.Get(
				testutil.Ctx, types.NamespacedName{Name: name, Namespace: testNs}, latest,
			); err != nil {
				return err
			}
			mutate(latest)
			return testutil.K8sClient.Update(testutil.Ctx, latest)
		})).Should(Succeed())
	}

	// componentServiceNames waits for the RoleInstanceSet of the role and returns its
	// component name -> serviceName mapping.
	componentServiceNames := func(
		rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	) map[string]string {
		ris := &workloadsv1alpha2.RoleInstanceSet{}
		EventuallyWithOffset(1, func() error {
			return testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{
				Name: rbg.GetWorkloadName(role), Namespace: testNs,
			}, ris)
		}, sssTimeout, sssInterval).Should(Succeed())

		serviceNames := map[string]string{}
		for _, component := range ris.Spec.RoleInstanceTemplate.Components {
			serviceNames[component.Name] = component.ServiceName
		}
		return serviceNames
	}

	serviceSelector := func(
		rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	) map[string]string {
		svc := &corev1.Service{}
		EventuallyWithOffset(1, func() error {
			return testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{
				Name: rbg.GetServiceName(role), Namespace: testNs,
			}, svc)
		}, sssTimeout, sssInterval).Should(Succeed())
		return svc.Spec.Selector
	}

	// podsByComponent waits until every pod of the role is created and indexes them by
	// component name.
	podsByComponent := func(rbgName, roleName string, count int) map[string]corev1.Pod {
		pods := map[string]corev1.Pod{}
		EventuallyWithOffset(1, func() int {
			podList := &corev1.PodList{}
			if err := testutil.K8sClient.List(testutil.Ctx, podList,
				client.InNamespace(testNs),
				client.MatchingLabels{
					constants.GroupNameLabelKey: rbgName,
					constants.RoleNameLabelKey:  roleName,
				},
			); err != nil {
				return 0
			}
			pods = map[string]corev1.Pod{}
			for i := range podList.Items {
				pod := podList.Items[i]
				if pod.DeletionTimestamp != nil {
					continue
				}
				pods[pod.Labels[constants.ComponentNameLabelKey]] = pod
			}
			return len(pods)
		}, sssTimeout, sssInterval).Should(Equal(count))
		return pods
	}

	markRoleReady := func(group, role string) {
		for _, pod := range podsByComponent(group, role, 1) {
			Expect(testutil.UpdatePodStatusOnConflict(testutil.Ctx, &pod, func(p *corev1.Pod) bool {
				testutil.SetPodRunningAndReady(p)
				return false
			})).To(Succeed())
		}
	}

	DescribeTable("refreshes addressRefs when the referenced Service changes", func(strategy workloadsv1alpha2.UpdateStrategyType, gang bool) {
		const key = componentdiscovery.ComponentDiscoveryAnnotationKey
		const valid = `{"addressRefs":[{"env":"MAIN_HOST","component":"main"}]}`
		for _, name := range []string{"target-a", "target-b"} {
			Expect(testutil.K8sClient.Create(testutil.Ctx, &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNs},
				Spec:       corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone, Ports: []corev1.ServicePort{{Port: 80}}},
			})).To(Succeed())
		}
		role := workloadsv1alpha2.RoleSpec{
			Name: "worker", Replicas: ptr.To(int32(1)),
			RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
				Type:          workloadsv1alpha2.RollingUpdateStrategyType,
				RollingUpdate: &workloadsv1alpha2.RollingUpdate{Type: strategy},
			},
			Pattern: workloadsv1alpha2.Pattern{CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{
				Components: []workloadsv1alpha2.InstanceComponent{
					{Name: "main", ServiceName: "target-a", Template: nginxPodTemplate()},
					{Name: "peer", Template: nginxPodTemplate(), Annotations: map[string]string{
						key: valid,
					}},
					{Name: "other", Template: nginxPodTemplate()},
				},
			}},
		}
		if gang {
			role.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		}
		rbg := createRbg("address-refs", role)
		waitForRollout := func(service, previousHash string) map[string]corev1.Pod {
			var pods map[string]corev1.Pod
			Eventually(func(g Gomega) {
				pods = podsByComponent(rbg.Name, role.Name, 3)
				main := pods["main"]
				g.Expect(main.Spec.Subdomain).To(Equal(service))
				hash := main.Labels[appsv1.ControllerRevisionHashLabelKey]
				g.Expect(hash).NotTo(BeEmpty())
				g.Expect(hash).NotTo(Equal(previousHash))
				for _, pod := range pods {
					g.Expect(pod.Labels[appsv1.ControllerRevisionHashLabelKey]).To(Equal(hash))
					g.Expect(testutil.UpdatePodStatusOnConflict(testutil.Ctx, &pod, func(p *corev1.Pod) bool {
						testutil.SetPodRunningAndReady(p)
						return false
					})).To(Succeed())
				}
				set := &workloadsv1alpha2.RoleInstanceSet{}
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{
					Name: rbg.GetWorkloadName(&role), Namespace: testNs,
				}, set)).To(Succeed())
				g.Expect(set.Status.ReadyReplicas).To(Equal(int32(1)))
				g.Expect(set.Status.UpdatedReplicas).To(Equal(int32(1)))
			}, sssTimeout, sssInterval).Should(Succeed())
			main := pods["main"]
			Expect(pods["peer"].Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name: "MAIN_HOST", Value: fmt.Sprintf("%s.%s.%s.svc.cluster.local", main.Spec.Hostname, main.Spec.Subdomain, testNs),
			}))
			return pods
		}
		before := waitForRollout("target-a", "")
		if strategy == workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType {
			By("reporting invalid discovery before deleting or relabeling any serving Pod")
			updateRbg(rbg.Name, func(group *workloadsv1alpha2.RoleBasedGroup) {
				group.Spec.Roles[0].CustomComponentsPattern.Components[1].Annotations[key] = "{not-valid"
			})
			peer := before["peer"]
			instanceKey := types.NamespacedName{Namespace: testNs, Name: metav1.GetControllerOf(&peer).Name}
			Eventually(func(g Gomega) {
				ri := &workloadsv1alpha2.RoleInstance{}
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, instanceKey, ri)).To(Succeed())
				if gang {
					g.Expect(ri.Annotations).To(HaveKeyWithValue(constants.RoleInstanceGangSchedulingAnnotationKey, "true"))
				} else {
					g.Expect(ri.Annotations[constants.RoleInstanceGangSchedulingAnnotationKey]).NotTo(Equal("true"))
				}
				g.Expect(ri.Status.Conditions).To(ContainElement(And(
					HaveField("Type", workloadsv1alpha2.RoleInstanceProgressing),
					HaveField("Message", ContainSubstring("invalid component-discovery annotation JSON")),
				)))
			}, sssTimeout, sssInterval).Should(Succeed())
			for _, old := range before {
				live := &corev1.Pod{}
				Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(&old), live)).To(Succeed())
				Expect(live.DeletionTimestamp).To(BeNil())
				Expect(live.UID).To(Equal(old.UID))
				Expect(live.Labels[appsv1.ControllerRevisionHashLabelKey]).To(Equal(old.Labels[appsv1.ControllerRevisionHashLabelKey]))
			}
			By("resuming the rollout after the directive is corrected")
		}
		updateRbg(rbg.Name, func(group *workloadsv1alpha2.RoleBasedGroup) {
			group.Spec.Roles[0].CustomComponentsPattern.Components[1].Annotations[key] = valid
			group.Spec.Roles[0].CustomComponentsPattern.Components[0].ServiceName = "target-b"
		})
		after := waitForRollout("target-b", before["main"].Labels[appsv1.ControllerRevisionHashLabelKey])
		Expect(after["main"].UID).NotTo(Equal(before["main"].UID))
		Expect(after["peer"].UID).NotTo(Equal(before["peer"].UID))
		if strategy == workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType && !gang {
			Expect(after["other"].UID).To(Equal(before["other"].UID))
			By("preserving the consumer when only an unrelated Service changes")
			updateRbg(rbg.Name, func(group *workloadsv1alpha2.RoleBasedGroup) {
				group.Spec.Roles[0].CustomComponentsPattern.Components[2].ServiceName = "target-a"
			})
			control := waitForRollout("target-b", after["main"].Labels[appsv1.ControllerRevisionHashLabelKey])
			Expect(control["other"].UID).NotTo(Equal(after["other"].UID))
			Expect(control["peer"].UID).To(Equal(after["peer"].UID))
			Expect(control["main"].UID).To(Equal(after["main"].UID))
		} else {
			Expect(after["other"].UID).NotTo(Equal(before["other"].UID))
		}
	},
		Entry("in place", workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType, false),
		Entry("gang", workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType, true),
		Entry("recreate", workloadsv1alpha2.RecreatePodUpdateStrategyType, false),
	)

	It("repairs a delegated Service while dependencies block new changes", func() {
		a := wrappersv2.BuildStandaloneRole("a").Obj()
		b := wrappersv2.BuildLeaderWorkerRole("b").WithReplicas(1).WithDependencies([]string{"a"}).Obj()
		b.Annotations = map[string]string{"example.com/version": "old"}
		rbg := createRbg("dep-service", a, b)
		markRoleReady(rbg.Name, a.Name)
		setKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetWorkloadName(&b)}
		svcKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetServiceName(&b)}
		set := &workloadsv1alpha2.RoleInstanceSet{}
		svc := &corev1.Service{}
		Eventually(func(g Gomega) {
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, set)).To(Succeed())
			g.Expect(set.Status.UpdateRevision).NotTo(BeEmpty())
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
			g.Expect(svc.Spec.Selector).To(HaveKeyWithValue(constants.ComponentNameLabelKey, "leader"))
		}, sssTimeout, sssInterval).Should(Succeed())

		By("leaving the first role at one of two ready replicas")
		updateRbg(rbg.Name, func(group *workloadsv1alpha2.RoleBasedGroup) {
			group.Spec.Roles[0].Replicas = ptr.To(int32(2))
		})
		Eventually(func(g Gomega) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{Namespace: testNs, Name: rbg.GetWorkloadName(&a)}, current)).To(Succeed())
			g.Expect(current.Status.Replicas).To(Equal(int32(2)))
			g.Expect(current.Status.ReadyReplicas).To(Equal(int32(1)))
		}, sssTimeout, sssInterval).Should(Succeed())
		updateRbg(rbg.Name, func(group *workloadsv1alpha2.RoleBasedGroup) {
			group.Spec.Roles[1].Replicas = ptr.To(int32(2))
			group.Spec.Roles[1].LeaderWorkerPattern.SharedServiceSelection = ptr.To(workloadsv1alpha2.SharedServiceSelectionAll)
			group.Spec.Roles[1].Annotations["example.com/version"] = "pending"
		})

		By("dropping the group and role labels while dependencies prevent RBG from restoring them")
		drifted := set.DeepCopy()
		delete(drifted.Labels, constants.GroupNameLabelKey)
		delete(drifted.Labels, constants.RoleNameLabelKey)
		Expect(testutil.K8sClient.Patch(testutil.Ctx, drifted, client.MergeFrom(set))).To(Succeed())
		Eventually(func(g Gomega) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			g.Expect(testutil.TestMgr.GetCache().Get(testutil.Ctx, setKey, current)).To(Succeed())
			g.Expect(current.Labels).NotTo(HaveKey(constants.GroupNameLabelKey))
			g.Expect(current.Labels).NotTo(HaveKey(constants.RoleNameLabelKey))
		}, sssTimeout, sssInterval).Should(Succeed())

		By("repairing a deleted Service using only the last dispatched role")
		uid := svc.UID
		Expect(testutil.K8sClient.Delete(testutil.Ctx, svc, client.Preconditions{UID: &uid})).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
			g.Expect(svc.UID).NotTo(Equal(uid))
			g.Expect(metav1.IsControlledBy(svc, set)).To(BeTrue())
			g.Expect(svc.Labels).To(HaveKeyWithValue(constants.GroupNameLabelKey, rbg.Name))
			g.Expect(svc.Labels).To(HaveKeyWithValue(constants.RoleNameLabelKey, b.Name))
			g.Expect(svc.Spec.Selector).To(Equal(set.Spec.SharedHeadlessService.Selector))
			g.Expect(svc.Annotations).To(Equal(rbg.GetCommonAnnotationsFromRole(&b)))
		}, 15*time.Second, sssInterval).Should(Succeed())

		By("repairing the selector while a referenced annotation is missing")
		noVersion := drifted.DeepCopy()
		delete(noVersion.Annotations, "example.com/version")
		Expect(testutil.K8sClient.Patch(testutil.Ctx, noVersion, client.MergeFrom(drifted))).To(Succeed())
		Eventually(func(g Gomega) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			g.Expect(testutil.TestMgr.GetCache().Get(testutil.Ctx, setKey, current)).To(Succeed())
			g.Expect(current.Annotations).NotTo(HaveKey("example.com/version"))
		}, sssTimeout, sssInterval).Should(Succeed())
		uid = svc.UID
		broken := svc.DeepCopy()
		broken.Spec.Selector = map[string]string{"unexpected": "selector"}
		broken.Annotations["example.com/external"] = "keep"
		Expect(testutil.K8sClient.Patch(testutil.Ctx, broken, client.MergeFrom(svc))).To(Succeed())
		Eventually(func(g Gomega) {
			current := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, current)).To(Succeed())
			g.Expect(current.UID).To(Equal(uid))
			g.Expect(current.Spec.Selector).To(Equal(set.Spec.SharedHeadlessService.Selector))
			g.Expect(current.Annotations).To(HaveKeyWithValue("example.com/version", "old"))
			g.Expect(current.Annotations).To(HaveKeyWithValue("example.com/external", "keep"))
		}, 15*time.Second, sssInterval).Should(Succeed())

		By("recreating the Service without reading pending role annotations")
		Expect(testutil.K8sClient.Delete(testutil.Ctx, svc, client.Preconditions{UID: &uid})).To(Succeed())
		Eventually(func(g Gomega) {
			current := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, current)).To(Succeed())
			g.Expect(current.UID).NotTo(Equal(uid))
			g.Expect(metav1.IsControlledBy(current, set)).To(BeTrue())
			g.Expect(current.Spec.Selector).To(Equal(set.Spec.SharedHeadlessService.Selector))
			g.Expect(current.Annotations).NotTo(HaveKey("example.com/version"))
			g.Expect(current.Annotations).To(HaveKeyWithValue(constants.RoleSizeAnnotationKey, "1"))
		}, 15*time.Second, sssInterval).Should(Succeed())

		By("keeping the last dispatched template and delegation until the dependency recovers")
		Consistently(func(g Gomega) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, current)).To(Succeed())
			g.Expect(current.Labels).NotTo(HaveKey(constants.GroupNameLabelKey))
			g.Expect(current.Labels).NotTo(HaveKey(constants.RoleNameLabelKey))
			g.Expect(current.Spec).To(Equal(set.Spec))
			g.Expect(current.Status.UpdateRevision).To(Equal(set.Status.UpdateRevision))
		}, 2*time.Second, sssInterval).Should(Succeed())

		By("applying the pending selector, annotations and replicas together")
		pods := &corev1.PodList{}
		Eventually(func(g Gomega) {
			g.Expect(testutil.K8sClient.List(testutil.Ctx, pods, client.InNamespace(testNs),
				client.MatchingLabels{constants.RoleNameLabelKey: a.Name})).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(2))
		}, sssTimeout, sssInterval).Should(Succeed())
		for i := range pods.Items {
			Expect(testutil.UpdatePodStatusOnConflict(testutil.Ctx, &pods.Items[i], func(p *corev1.Pod) bool {
				testutil.SetPodRunningAndReady(p)
				return false
			})).To(Succeed())
		}
		Eventually(func(g Gomega) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, current)).To(Succeed())
			g.Expect(current.Labels).To(HaveKeyWithValue(constants.GroupNameLabelKey, rbg.Name))
			g.Expect(current.Labels).To(HaveKeyWithValue(constants.RoleNameLabelKey, b.Name))
			g.Expect(current.Spec.SharedHeadlessService).NotTo(BeNil())
			g.Expect(*current.Spec.Replicas).To(Equal(int32(2)))
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
			g.Expect(svc.Spec.Selector).NotTo(HaveKey(constants.ComponentNameLabelKey))
			g.Expect(svc.Annotations).To(HaveKeyWithValue("example.com/version", "pending"))
			g.Expect(svc.Annotations).To(HaveKeyWithValue(constants.RoleSizeAnnotationKey, "2"))
		}, sssTimeout, sssInterval).Should(Succeed())
	})

	It("waits for a dependency before delegating a pre-upgrade set", func() {
		a := wrappersv2.BuildStandaloneRole("a").Obj()
		b := wrappersv2.BuildStandaloneRole("b").WithReplicas(0).WithDependencies([]string{"a"}).Obj()
		rbg := createRbg("first-delegation", a, b)
		labels := rbg.GetCommonLabelsFromRole(&b)
		key := client.ObjectKey{Namespace: testNs, Name: rbg.GetWorkloadName(&b)}
		svcKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetServiceName(&b)}
		legacy := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testNs, Name: key.Name, Labels: labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rbg, workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))},
			},
			Spec: workloadsv1alpha2.RoleInstanceSetSpec{
				Replicas: b.Replicas, Selector: &metav1.LabelSelector{MatchLabels: labels},
			},
		}
		legacy.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{
			{Name: b.Name, ServiceName: key.Name, Template: wrappersv2.BuildBasicPodTemplateSpec()},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, legacy)).To(Succeed())
		Consistently(func(g Gomega) {
			set := &workloadsv1alpha2.RoleInstanceSet{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, key, set)).To(Succeed())
			g.Expect(set.Spec.SharedHeadlessService).To(BeNil())
			g.Expect(set.Spec.RoleInstanceTemplate.Components[0].ServiceName).To(Equal(key.Name))
			g.Expect(apierrors.IsNotFound(testutil.K8sClient.Get(testutil.Ctx, svcKey, &corev1.Service{}))).To(BeTrue())
			g.Expect(apierrors.IsNotFound(testutil.K8sClient.Get(testutil.Ctx, key, &corev1.Service{}))).To(BeTrue())
		}, 2*time.Second, sssInterval).Should(Succeed())

		markRoleReady(rbg.Name, a.Name)
		Eventually(func(g Gomega) {
			set := &workloadsv1alpha2.RoleInstanceSet{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, key, set)).To(Succeed())
			g.Expect(set.UID).To(Equal(legacy.UID))
			g.Expect(set.Spec.SharedHeadlessService).NotTo(BeNil())
			g.Expect(set.Spec.SharedHeadlessService.Name).To(Equal(svcKey.Name))
			g.Expect(set.Spec.RoleInstanceTemplate.Components[0].ServiceName).To(Equal(svcKey.Name))
			svc := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
			g.Expect(metav1.IsControlledBy(svc, set)).To(BeTrue())
			g.Expect(apierrors.IsNotFound(testutil.K8sClient.Get(testutil.Ctx, key, &corev1.Service{}))).To(BeTrue())
		}, sssTimeout, sssInterval).Should(Succeed())
	})

	DescribeTable("retries a Service conflict without blocking instances or dependent roles",
		func(pattern constants.InstancePatternType, replicas int32) {
			foreign := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "s-conflict-a", Namespace: testNs},
				Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
			}
			Expect(testutil.K8sClient.Create(testutil.Ctx, foreign)).To(Succeed())
			a := wrappersv2.BuildStandaloneRole("a").WithReplicas(replicas).
				WithAnnotations(map[string]string{constants.RoleInstancePatternKey: string(pattern)}).Obj()
			b := wrappersv2.BuildStandaloneRole("b").WithDependencies([]string{"a"}).Obj()
			rbg := createRbg("conflict", a, b)
			aKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetWorkloadName(&a)}
			bKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetWorkloadName(&b)}
			set := &workloadsv1alpha2.RoleInstanceSet{}
			if replicas > 0 {
				markRoleReady(rbg.Name, a.Name)
			}
			Eventually(func(g Gomega) {
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, aKey, set)).To(Succeed())
				g.Expect(set.Status.ReadyReplicas).To(Equal(replicas))
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, bKey, &workloadsv1alpha2.RoleInstanceSet{})).To(Succeed())
			}, sssTimeout, sssInterval).Should(Succeed())
			svc := &corev1.Service{}
			key := client.ObjectKeyFromObject(foreign)
			Expect(testutil.K8sClient.Get(testutil.Ctx, key, svc)).To(Succeed())
			Expect(svc.ResourceVersion).To(Equal(foreign.ResourceVersion))

			Expect(testutil.K8sClient.Delete(testutil.Ctx, foreign)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, key, svc)).To(Succeed())
				g.Expect(metav1.IsControlledBy(svc, set)).To(BeTrue())
				g.Expect(svc.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))
			}, sssTimeout, sssInterval).Should(Succeed())
		},
		Entry("stateful first creation", constants.StatefulPattern, int32(1)),
		Entry("stateless first creation", constants.StatelessPattern, int32(1)),
		Entry("zero replicas", constants.StatefulPattern, int32(0)),
	)

	DescribeTable("allows an established role to scale down during a Service conflict",
		func(pattern constants.InstancePatternType) {
			role := wrappersv2.BuildStandaloneRole("worker").WithReplicas(1).
				WithAnnotations(map[string]string{constants.RoleInstancePatternKey: string(pattern)}).Obj()
			rbg := createRbg("scale-conflict", role)
			markRoleReady(rbg.Name, role.Name)
			setKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetWorkloadName(&role)}
			svcKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetServiceName(&role)}
			set := &workloadsv1alpha2.RoleInstanceSet{}
			svc := &corev1.Service{}
			Eventually(func(g Gomega) {
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, set)).To(Succeed())
				g.Expect(set.Status.ReadyReplicas).To(Equal(int32(1)))
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
				g.Expect(metav1.IsControlledBy(svc, set)).To(BeTrue())
			}, sssTimeout, sssInterval).Should(Succeed())

			By("removing the owner reference before scaling down")
			orphan := svc.DeepCopy()
			orphan.OwnerReferences = nil
			Expect(testutil.K8sClient.Patch(testutil.Ctx, orphan, client.MergeFrom(svc))).To(Succeed())
			updateRbg(rbg.Name, func(group *workloadsv1alpha2.RoleBasedGroup) {
				group.Spec.Roles[0].Replicas = ptr.To(int32(0))
			})
			Eventually(func(g Gomega) {
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, set)).To(Succeed())
				g.Expect(*set.Spec.Replicas).To(BeZero())
				g.Expect(set.Status.ObservedGeneration).To(Equal(set.Generation))
				g.Expect(set.Status.Replicas).To(BeZero())
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
				g.Expect(svc.ResourceVersion).To(Equal(orphan.ResourceVersion))
			}, sssTimeout, sssInterval).Should(Succeed())
		},
		Entry("stateful", constants.StatefulPattern),
		Entry("stateless", constants.StatelessPattern),
	)

	It("repairs and recreates a shared Service without changes to the role", func() {
		// No instances or pods should be generating events that could mask a missing watch.
		role := wrappersv2.BuildStandaloneRole("worker").WithReplicas(0).
			WithAnnotations(map[string]string{"example.com/managed": "original"}).Obj()
		rbg := createRbg("service-repair", role)
		set := &workloadsv1alpha2.RoleInstanceSet{}
		setKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetWorkloadName(&role)}
		svcKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetServiceName(&role)}
		getService := func(g Gomega) *corev1.Service {
			svc := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
			g.Expect(svc.DeletionTimestamp).To(BeNil())
			return svc
		}
		var original *corev1.Service
		Eventually(func(g Gomega) {
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, set)).To(Succeed())
			g.Expect(set.Status.ObservedGeneration).To(Equal(set.Generation))
			g.Expect(set.Spec.SharedHeadlessService).NotTo(BeNil())
			g.Expect(set.Spec.SharedHeadlessService.Name).To(Equal(svcKey.Name))
			original = getService(g)
			g.Expect(set.Spec.SharedHeadlessService.Selector).To(Equal(original.Spec.Selector))
			g.Expect(original.Annotations).To(HaveKeyWithValue("example.com/managed", "original"))
		}, sssTimeout, sssInterval).Should(Succeed())

		By("rejecting a rebind to the legacy name and an incomplete selector")
		invalid := set.DeepCopy()
		invalid.Spec.SharedHeadlessService.Name = set.Name
		err := testutil.K8sClient.Patch(testutil.Ctx, invalid, client.MergeFrom(set))
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an invalid Service name update, got %v", err)
		Expect(err).To(MatchError(ContainSubstring("spec.sharedHeadlessService.name")))
		invalid = set.DeepCopy()
		delete(invalid.Spec.SharedHeadlessService.Selector, constants.RoleNameLabelKey)
		err = testutil.K8sClient.Patch(testutil.Ctx, invalid, client.MergeFrom(set))
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an invalid selector, got %v", err)
		Expect(err).To(MatchError(ContainSubstring("spec.sharedHeadlessService.selector")))

		By("repairing the selector in place and preserving third-party metadata")
		drifted := original.DeepCopy()
		drifted.Spec.Selector = map[string]string{"unexpected": "selector"}
		drifted.Annotations["example.com/external"] = "keep"
		Expect(testutil.K8sClient.Update(testutil.Ctx, drifted)).To(Succeed())
		Eventually(func(g Gomega) {
			svc := getService(g)
			g.Expect(svc.UID).To(Equal(original.UID))
			g.Expect(svc.Spec.Selector).To(Equal(original.Spec.Selector))
			g.Expect(svc.Annotations).To(HaveKeyWithValue("example.com/external", "keep"))
		}, 15*time.Second, sssInterval).Should(Succeed())

		By("restoring a missing delegated annotation without copying unrelated set metadata")
		changedSet := set.DeepCopy()
		delete(changedSet.Annotations, "example.com/managed")
		changedSet.Annotations["example.com/set-only"] = "external"
		Expect(testutil.K8sClient.Patch(testutil.Ctx, changedSet, client.MergeFrom(set))).To(Succeed())
		Eventually(func(g Gomega) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, current)).To(Succeed())
			g.Expect(current.Generation).To(Equal(set.Generation))
			g.Expect(current.Annotations).To(HaveKeyWithValue("example.com/managed", "original"))
			g.Expect(current.Annotations).To(HaveKeyWithValue("example.com/set-only", "external"))
			svc := getService(g)
			g.Expect(svc.Annotations).To(HaveKeyWithValue("example.com/managed", "original"))
			g.Expect(svc.Annotations).NotTo(HaveKey("example.com/set-only"))
		}, 15*time.Second, sssInterval).Should(Succeed())

		By("updating a managed annotation without changing the set of keys")
		updateRbg(rbg.Name, func(latest *workloadsv1alpha2.RoleBasedGroup) {
			latest.Spec.Roles[0].Annotations["example.com/managed"] = "updated"
		})
		Eventually(func(g Gomega) {
			svc := getService(g)
			g.Expect(svc.UID).To(Equal(original.UID))
			g.Expect(svc.Annotations).To(HaveKeyWithValue("example.com/managed", "updated"))
		}, sssTimeout, sssInterval).Should(Succeed())

		By("dropping metadata no longer managed by the role")
		updateRbg(rbg.Name, func(latest *workloadsv1alpha2.RoleBasedGroup) {
			delete(latest.Spec.Roles[0].Annotations, "example.com/managed")
		})
		Eventually(func(g Gomega) {
			svc := getService(g)
			g.Expect(svc.Annotations).NotTo(HaveKey("example.com/managed"))
			g.Expect(svc.Annotations).To(HaveKeyWithValue("example.com/external", "keep"))
		}, sssTimeout, sssInterval).Should(Succeed())

		By("recreating the Service under its saved name")
		Expect(testutil.K8sClient.Delete(testutil.Ctx, original, client.Preconditions{UID: &original.UID})).To(Succeed())
		Eventually(func(g Gomega) {
			svc := getService(g)
			g.Expect(svc.UID).NotTo(Equal(original.UID))
			g.Expect(metav1.IsControlledBy(svc, set)).To(BeTrue())
			g.Expect(svc.Spec.Selector).To(Equal(original.Spec.Selector))
		}, 15*time.Second, sssInterval).Should(Succeed())

		By("repairing identity label drift without a generation or revision change")
		before := &workloadsv1alpha2.RoleInstanceSet{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, before)).To(Succeed())
		changed := before.DeepCopy()
		delete(changed.Labels, constants.GroupNameLabelKey)
		delete(changed.Labels, constants.RoleNameLabelKey)
		delete(changed.Labels, constants.RoleTypeLabelKey)
		Expect(testutil.K8sClient.Patch(testutil.Ctx, changed, client.MergeFrom(before))).To(Succeed())
		Expect(changed.Generation).To(Equal(before.Generation))
		Eventually(func(g Gomega) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, current)).To(Succeed())
			g.Expect(current.Labels).To(Equal(before.Labels))
			g.Expect(current.Status.UpdateRevision).To(Equal(before.Status.UpdateRevision))
			g.Expect(current.Generation).To(Equal(before.Generation))
		}, 15*time.Second, sssInterval).Should(Succeed())
	})

	It("watches legacy Services without rewriting healthy ones in stateless mode", func() {
		role := wrappersv2.BuildStandaloneRole("worker").WithReplicas(0).
			WithAnnotations(map[string]string{constants.RoleInstancePatternKey: string(constants.StatelessPattern)}).Obj()
		rbg := createRbg("legacy-service", role)
		setKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetWorkloadName(&role)}
		svcKey := client.ObjectKey{Namespace: testNs, Name: rbg.GetServiceName(&role)}
		set := &workloadsv1alpha2.RoleInstanceSet{}
		svc := &corev1.Service{}
		Eventually(func(g Gomega) {
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, set)).To(Succeed())
			g.Expect(set.Status.UpdateRevision).NotTo(BeEmpty())
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
			g.Expect(metav1.IsControlledBy(svc, set)).To(BeTrue())
		}, sssTimeout, sssInterval).Should(Succeed())

		By("simulating the non-controller owner reference written by the previous release")
		legacy := svc.DeepCopy()
		legacy.OwnerReferences[0].Controller = nil
		Expect(testutil.K8sClient.Patch(testutil.Ctx, legacy, client.MergeFrom(svc))).To(Succeed())
		Consistently(func(g Gomega) {
			got := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, got)).To(Succeed())
			g.Expect(got.ResourceVersion).To(Equal(legacy.ResourceVersion))
		}, 2*time.Second, sssInterval).Should(Succeed())

		By("repairing selector drift from the legacy Service event without rolling the set")
		changed := legacy.DeepCopy()
		changed.Spec.Selector = map[string]string{"unexpected": "selector"}
		Expect(testutil.K8sClient.Update(testutil.Ctx, changed)).To(Succeed())
		Eventually(func(g Gomega) {
			got := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, got)).To(Succeed())
			g.Expect(got.UID).To(Equal(svc.UID))
			g.Expect(got.Spec.Selector).To(Equal(svc.Spec.Selector))
			g.Expect(metav1.IsControlledBy(got, set)).To(BeTrue())
			current := &workloadsv1alpha2.RoleInstanceSet{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, current)).To(Succeed())
			g.Expect(current.Status.UpdateRevision).To(Equal(set.Status.UpdateRevision))
		}, 15*time.Second, sssInterval).Should(Succeed())
	})

	Context("When the policy is not set", func() {
		It("Should fall back to LeaderOnly and only give the leader component a serviceName", func() {
			role := wrappersv2.BuildLeaderWorkerRole("role-1").Obj()
			role.LeaderWorkerPattern.SharedServiceSelection = nil

			rbg := createRbg("rbg-default", role)

			// The default lives in the controller, not in the CRD, so the stored field stays unset.
			By("verifying the API server does not populate the field")
			Expect(rbg.Spec.Roles[0].LeaderWorkerPattern.SharedServiceSelection).Should(BeNil())

			By("verifying only the leader component is bound to the shared service")
			serviceNames := componentServiceNames(rbg, &rbg.Spec.Roles[0])
			Expect(serviceNames[string(constants.LeaderComponentType)]).
				Should(Equal(rbg.GetServiceName(&rbg.Spec.Roles[0])))
			Expect(serviceNames[string(constants.WorkerComponentType)]).Should(BeEmpty())

			By("verifying the shared service only selects leader pods")
			Expect(serviceSelector(rbg, &rbg.Spec.Roles[0])).
				Should(HaveKeyWithValue(constants.ComponentNameLabelKey, string(constants.LeaderComponentType)))

			By("verifying only the leader pod has a network identity")
			pods := podsByComponent(rbg.Name, rbg.Spec.Roles[0].Name, 2)
			leader := pods[string(constants.LeaderComponentType)]
			Expect(leader.Spec.Hostname).Should(Equal(leader.Name))
			Expect(leader.Spec.Subdomain).Should(Equal(rbg.GetServiceName(&rbg.Spec.Roles[0])))
			Expect(pods[string(constants.WorkerComponentType)].Spec.Subdomain).Should(BeEmpty())

			By("checking that both Pods carry the literal leader address even without a worker subdomain")
			address := fmt.Sprintf("%s.%s.%s", leader.Name, leader.Spec.Subdomain, testNs)
			for _, pod := range pods {
				Expect(pod.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
					Name: constants.EnvRBGLeaderAddress, Value: address,
				}))
			}

			By("checking that the address is absent from the RoleInstance template")
			instance := &workloadsv1alpha2.RoleInstance{}
			Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{
				Namespace: testNs, Name: leader.Labels[constants.RoleInstanceNameLabelKey],
			}, instance)).To(Succeed())
			for _, component := range instance.Spec.Components {
				_, found := envValue(&component.Template.Spec.Containers[0], constants.EnvRBGLeaderAddress)
				Expect(found).To(BeFalse())
			}
		})
	})

	Context("When the policy is All", func() {
		It("Should give every component a serviceName and a pod network identity", func() {
			role := wrappersv2.BuildLeaderWorkerRole("role-1").Obj()
			role.LeaderWorkerPattern.SharedServiceSelection = ptr.To(
				workloadsv1alpha2.SharedServiceSelectionAll,
			)

			rbg := createRbg("rbg-all", role)
			svcName := rbg.GetServiceName(&rbg.Spec.Roles[0])

			By("verifying both components are bound to the shared service")
			serviceNames := componentServiceNames(rbg, &rbg.Spec.Roles[0])
			Expect(serviceNames[string(constants.LeaderComponentType)]).Should(Equal(svcName))
			Expect(serviceNames[string(constants.WorkerComponentType)]).Should(Equal(svcName))

			By("verifying the shared service selects every pod of the role")
			Expect(serviceSelector(rbg, &rbg.Spec.Roles[0])).
				ShouldNot(HaveKey(constants.ComponentNameLabelKey))

			By("verifying leader and worker pods both have a network identity")
			pods := podsByComponent(rbg.Name, rbg.Spec.Roles[0].Name, 2)
			for _, component := range []string{
				string(constants.LeaderComponentType), string(constants.WorkerComponentType),
			} {
				pod := pods[component]
				Expect(pod.Spec.Hostname).Should(Equal(pod.Name), "component %s", component)
				Expect(pod.Spec.Subdomain).Should(Equal(svcName), "component %s", component)
			}
		})
	})

	// Switching All -> LeaderOnly drops WithServiceName from the worker apply configuration.
	// ServiceName is a plain string with omitempty, so there is no explicit-empty value to send:
	// the field only disappears because server-side apply retires a field the rbg field manager
	// previously owned. That is worth pinning down rather than inferring from the code.
	Context("When the policy changes from All to LeaderOnly", func() {
		It("Should clear the worker component serviceName and narrow the shared service in place", func() {
			role := wrappersv2.BuildLeaderWorkerRole("role-1").Obj()
			role.LeaderWorkerPattern.SharedServiceSelection = ptr.To(
				workloadsv1alpha2.SharedServiceSelectionAll,
			)

			rbg := createRbg("rbg-all-to-leaderonly", role)
			roleRef := &rbg.Spec.Roles[0]
			svcName := rbg.GetServiceName(roleRef)

			By("verifying both components start out bound to the shared service")
			Eventually(func() string {
				return componentServiceNames(rbg, roleRef)[string(constants.WorkerComponentType)]
			}, sssTimeout, sssInterval).Should(Equal(svcName))

			svc := &corev1.Service{}
			Eventually(func() error {
				return testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{Name: svcName, Namespace: testNs}, svc)
			}, sssTimeout, sssInterval).Should(Succeed())
			originalSvcUID := svc.UID

			By("switching the policy to LeaderOnly")
			updateRbg(rbg.Name, func(latest *workloadsv1alpha2.RoleBasedGroup) {
				latest.Spec.Roles[0].LeaderWorkerPattern.SharedServiceSelection = ptr.To(
					workloadsv1alpha2.SharedServiceSelectionLeaderOnly,
				)
			})

			By("verifying the worker component's serviceName is removed")
			Eventually(func() string {
				return componentServiceNames(rbg, roleRef)[string(constants.WorkerComponentType)]
			}, sssTimeout, sssInterval).Should(BeEmpty())

			By("verifying the leader component stays bound to the shared service")
			Expect(componentServiceNames(rbg, roleRef)[string(constants.LeaderComponentType)]).
				Should(Equal(svcName))

			By("verifying the shared service selector narrows to leader pods")
			Eventually(func() map[string]string {
				return serviceSelector(rbg, roleRef)
			}, sssTimeout, sssInterval).Should(
				HaveKeyWithValue(constants.ComponentNameLabelKey, string(constants.LeaderComponentType)),
			)

			By("verifying the shared service was updated in place")
			Expect(testutil.K8sClient.Get(
				testutil.Ctx, types.NamespacedName{Name: svcName, Namespace: testNs}, svc,
			)).Should(Succeed())
			Expect(svc.UID).Should(Equal(originalSvcUID))
		})
	})

	Context("When the role runs on a LeaderWorkerSet workload", func() {
		// The policy only drives the shared headless service that RBG manages itself, which
		// LeaderWorkerSet roles do not have, so LeaderOnly is rejected at admission there. Leaving
		// the field unset must stay valid: that is why the LeaderOnly default is applied by the
		// controller instead of by a CRD default, which would populate the field on every role.
		It("Should accept an unset policy and reject an explicit LeaderOnly", func() {
			role := wrappersv2.BuildLeaderWorkerRole("role-1").
				WithWorkload("leaderworkerset.x-k8s.io/v1", "LeaderWorkerSet").
				Obj()
			role.LeaderWorkerPattern.SharedServiceSelection = nil

			rbg := createRbg("rbg-lws", role)
			Expect(rbg.Spec.Roles[0].LeaderWorkerPattern.SharedServiceSelection).Should(BeNil())

			By("verifying an explicit LeaderOnly is rejected on this workload type")
			rejected := wrappersv2.BuildLeaderWorkerRole("role-1").
				WithWorkload("leaderworkerset.x-k8s.io/v1", "LeaderWorkerSet").
				Obj()
			rejected.LeaderWorkerPattern.SharedServiceSelection = ptr.To(
				workloadsv1alpha2.SharedServiceSelectionLeaderOnly,
			)
			rejectedRbg := wrappersv2.BuildBasicRoleBasedGroup("rbg-lws-leaderonly", testNs).
				WithRoles([]workloadsv1alpha2.RoleSpec{rejected}).
				Obj()
			err := testutil.K8sClient.Create(testutil.Ctx, rejectedRbg)
			Expect(err).Should(HaveOccurred())
			Expect(err.Error()).Should(ContainSubstring("only supported for RoleInstanceSet"))
		})
	})
})
