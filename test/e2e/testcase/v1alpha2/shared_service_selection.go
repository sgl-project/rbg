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

package v1alpha2

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	pkgutils "sigs.k8s.io/rbgs/pkg/utils"
	"sigs.k8s.io/rbgs/test/e2e/framework"
	testutils "sigs.k8s.io/rbgs/test/utils"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

func RunSharedServiceSelectionTestCases(f *framework.Framework) {
	ginkgo.Describe("shared service selection", ginkgo.Label("feature"), func() {
		ginkgo.It("should let the RoleInstanceSet repair and recreate its shared headless Service", func() {
			rbg := wrappersv2.BuildBasicRoleBasedGroup("shared-service-repair", f.Namespace).Obj()
			f.RegisterDebugFn(func() {
				dumpDebugInfo(f, rbg)
				dumpSharedServiceSelectionDebugInfo(f, rbg, rbg.Spec.Roles[0].Name)
			})
			gomega.Expect(f.Client.Create(f.Ctx, rbg)).Should(gomega.Succeed())
			f.ExpectRbgV2Equal(rbg)

			role := &rbg.Spec.Roles[0]
			ris := &workloadsv1alpha2.RoleInstanceSet{}
			risKey := client.ObjectKey{Namespace: f.Namespace, Name: rbg.GetWorkloadName(role)}
			gomega.Expect(f.Client.Get(f.Ctx, risKey, ris)).Should(gomega.Succeed())
			owner := metav1.NewControllerRef(ris, pkgutils.GetRoleInstanceSetGVK())
			svcName := rbg.GetServiceName(role)
			selector := map[string]string{
				constants.GroupNameLabelKey: rbg.Name,
				constants.RoleNameLabelKey:  role.Name,
			}
			svc := expectServiceSelector(f, f.Namespace, svcName, selector)
			// Remove this exception when the release matrix drops this pre-delegation image.
			if ris.Spec.SharedHeadlessService == nil {
				deploy, err := f.Clientset.AppsV1().Deployments(controllerNamespace()).Get(
					f.Ctx, "rbgs-controller-manager", metav1.GetOptions{},
				)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				for _, container := range deploy.Spec.Template.Spec.Containers {
					if strings.HasSuffix(container.Image, "/rbgs-controller:v0.10.0-90a23da2") {
						owner.Controller = nil
						gomega.Expect(svc.OwnerReferences).To(gomega.ContainElement(*owner))
						ginkgo.Skip("Verified the legacy Service owner. Controller v0.10.0-90a23da2 predates RIS repair and recreation.")
					}
				}
			}
			gomega.Expect(ris.Spec.SharedHeadlessService).NotTo(gomega.BeNil())
			gomega.Expect(ris.Spec.SharedHeadlessService.Name).To(gomega.Equal(svcName))
			gomega.Expect(ris.Spec.SharedHeadlessService.Selector).To(gomega.Equal(selector))
			gomega.Expect(metav1.GetControllerOf(svc)).Should(gomega.Equal(owner))

			ginkgo.By("Changing only the Service selector and waiting for in-place repair")
			svc.Spec.Selector[constants.RoleNameLabelKey] = "wrong-role"
			gomega.Expect(f.Client.Update(f.Ctx, svc)).Should(gomega.Succeed())
			gomega.Expect(svc.Spec.Selector).ShouldNot(gomega.Equal(selector))
			repaired := expectServiceSelector(f, f.Namespace, svcName, selector)
			gomega.Expect(repaired.UID).Should(gomega.Equal(svc.UID))

			ginkgo.By("Deleting the Service and waiting for a new one under the same name")
			gomega.Expect(f.Client.Delete(f.Ctx, repaired, client.Preconditions{UID: &repaired.UID})).Should(gomega.Succeed())
			recreated := expectServiceSelector(f, f.Namespace, svcName, selector)
			gomega.Expect(recreated.UID).ShouldNot(gomega.Equal(svc.UID))
			gomega.Expect(metav1.GetControllerOf(recreated)).Should(gomega.Equal(owner))
			gomega.Expect(recreated.Spec.ClusterIP).Should(gomega.Equal(corev1.ClusterIPNone))
			gomega.Expect(recreated.Spec.PublishNotReadyAddresses).Should(gomega.BeTrue())
		})

		ginkgo.It("should follow the policy round trip between LeaderOnly and All", func() {
			role := wrappersv2.BuildLeaderWorkerRole("decode").Obj()
			role.LeaderWorkerPattern.Template = &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:            "main",
							Image:           "registry.k8s.io/pause:3.10",
							ImagePullPolicy: corev1.PullIfNotPresent,
						},
					},
				},
			}
			role.LeaderWorkerPattern.SharedServiceSelection = ptr.To(workloadsv1alpha2.SharedServiceSelectionLeaderOnly)

			rbg := wrappersv2.BuildBasicRoleBasedGroup("shared-service-selection", f.Namespace).
				WithRoles([]workloadsv1alpha2.RoleSpec{role}).
				Obj()

			f.RegisterDebugFn(func() {
				dumpDebugInfo(f, rbg)
				dumpSharedServiceSelectionDebugInfo(f, rbg, role.Name)
			})

			ginkgo.By("Creating an RBG with LeaderOnly shared service selection")
			gomega.Expect(f.Client.Create(f.Ctx, rbg)).Should(gomega.Succeed())
			f.ExpectRbgV2Equal(rbg)

			svcName, err := pkgutils.GetCompatibleHeadlessServiceName(f.Ctx, f.Client, rbg, &rbg.Spec.Roles[0])
			gomega.Expect(err).Should(gomega.Succeed())

			ginkgo.By("Verifying the shared service only selects the leader pod")
			leaderOnlyService := expectServiceSelector(
				f,
				rbg.Namespace,
				svcName,
				map[string]string{
					constants.GroupNameLabelKey:     rbg.Name,
					constants.RoleNameLabelKey:      role.Name,
					constants.ComponentNameLabelKey: "leader",
				},
			)

			podsByComponent := expectLeaderWorkerPods(f, rbg.Namespace, rbg.Name, role.Name)
			expectEndpointSliceTargets(
				f,
				rbg.Namespace,
				svcName,
				podIPsByName(podsByComponent),
				[]string{podsByComponent["leader"].Name},
			)

			ginkgo.By("Verifying only the leader pod has a network identity under the shared service")
			leaderPod := podsByComponent["leader"]
			gomega.Expect(leaderPod.Spec.Hostname).Should(gomega.Equal(leaderPod.Name))
			gomega.Expect(leaderPod.Spec.Subdomain).Should(gomega.Equal(svcName))
			gomega.Expect(podsByComponent["worker"].Spec.Subdomain).Should(gomega.BeEmpty())

			ginkgo.By("Switching to All and verifying the Service is updated in place")
			updateRbgV2(f, rbg, func(rbg *workloadsv1alpha2.RoleBasedGroup) {
				rbg.Spec.Roles[0].LeaderWorkerPattern.SharedServiceSelection = ptr.To(
					workloadsv1alpha2.SharedServiceSelectionAll,
				)
			})
			f.ExpectRbgV2Equal(rbg)

			allService := expectServiceSelector(
				f,
				rbg.Namespace,
				svcName,
				map[string]string{
					constants.GroupNameLabelKey: rbg.Name,
					constants.RoleNameLabelKey:  role.Name,
				},
			)
			gomega.Expect(allService.UID).Should(gomega.Equal(leaderOnlyService.UID))

			// hostname and subdomain are immutable, so worker pods are replaced by a rollout
			// before they can be addressed through the shared service.
			ginkgo.By("Verifying every pod is recreated with a network identity under the shared service")
			podsByComponent = expectLeaderWorkerPodsSharingService(f, rbg.Namespace, rbg.Name, role.Name, svcName)

			expectEndpointSliceTargets(
				f,
				rbg.Namespace,
				svcName,
				podIPsByName(podsByComponent),
				[]string{
					podsByComponent["leader"].Name,
					podsByComponent["worker"].Name,
				},
			)

			ginkgo.By("Switching back to LeaderOnly and verifying the Service is updated in place")
			updateRbgV2(f, rbg, func(rbg *workloadsv1alpha2.RoleBasedGroup) {
				rbg.Spec.Roles[0].LeaderWorkerPattern.SharedServiceSelection = ptr.To(
					workloadsv1alpha2.SharedServiceSelectionLeaderOnly,
				)
			})
			f.ExpectRbgV2Equal(rbg)

			revertedService := expectServiceSelector(
				f,
				rbg.Namespace,
				svcName,
				map[string]string{
					constants.GroupNameLabelKey:     rbg.Name,
					constants.RoleNameLabelKey:      role.Name,
					constants.ComponentNameLabelKey: "leader",
				},
			)
			gomega.Expect(revertedService.UID).Should(gomega.Equal(leaderOnlyService.UID))

			// The worker component loses its serviceName, so its pods are replaced by a rollout
			// and come back without a subdomain.
			ginkgo.By("Verifying worker pods are recreated without a network identity")
			podsByComponent = expectLeaderWorkerPodsLeaderIdentityOnly(
				f, rbg.Namespace, rbg.Name, role.Name, svcName,
			)

			expectEndpointSliceTargets(
				f,
				rbg.Namespace,
				svcName,
				podIPsByName(podsByComponent),
				[]string{podsByComponent["leader"].Name},
			)
		})
	})
}

func expectServiceSelector(
	f *framework.Framework, namespace, name string, expectedSelector map[string]string,
) *corev1.Service {
	logger := log.FromContext(f.Ctx).WithValues("service", client.ObjectKey{Namespace: namespace, Name: name})

	var svc *corev1.Service
	gomega.Eventually(func() bool {
		svc = &corev1.Service{}
		if err := f.Client.Get(f.Ctx, client.ObjectKey{Namespace: namespace, Name: name}, svc); err != nil {
			logger.Error(err, "failed to get service")
			return false
		}
		if svc.DeletionTimestamp != nil {
			return false
		}
		if !reflect.DeepEqual(svc.Spec.Selector, expectedSelector) {
			logger.V(1).Info(
				"waiting for service selector",
				"expectedSelector", expectedSelector,
				"actualSelector", svc.Spec.Selector,
			)
			return false
		}
		return true
	}, testutils.Timeout, testutils.Interval).Should(gomega.BeTrue())

	return svc
}

func expectLeaderWorkerPods(
	f *framework.Framework, namespace, groupName, roleName string,
) map[string]corev1.Pod {
	return expectLeaderWorkerPodsMatching(f, namespace, groupName, roleName, nil)
}

// expectLeaderWorkerPodsSharingService waits until every leader-worker pod of the role carries a
// network identity under the shared headless service, so each pod is addressable at
// <pod-name>.<svcName>.
func expectLeaderWorkerPodsSharingService(
	f *framework.Framework, namespace, groupName, roleName, svcName string,
) map[string]corev1.Pod {
	return expectLeaderWorkerPodsMatching(
		f, namespace, groupName, roleName, func(pod *corev1.Pod) bool {
			return pod.Spec.Hostname == pod.Name && pod.Spec.Subdomain == svcName
		},
	)
}

// expectLeaderWorkerPodsLeaderIdentityOnly waits until the leader pod carries a network identity
// under the shared headless service and the worker pod carries none, which is the LeaderOnly
// steady state once the rollout replacing the worker pods has settled.
func expectLeaderWorkerPodsLeaderIdentityOnly(
	f *framework.Framework, namespace, groupName, roleName, svcName string,
) map[string]corev1.Pod {
	return expectLeaderWorkerPodsMatching(
		f, namespace, groupName, roleName, func(pod *corev1.Pod) bool {
			if pod.Labels[constants.ComponentNameLabelKey] == "leader" {
				return pod.Spec.Hostname == pod.Name && pod.Spec.Subdomain == svcName
			}
			return pod.Spec.Subdomain == ""
		},
	)
}

// expectLeaderWorkerPodsMatching waits for the leader and worker pod of the role to be running
// with an assigned IP, and, when matches is set, to additionally satisfy that predicate.
func expectLeaderWorkerPodsMatching(
	f *framework.Framework, namespace, groupName, roleName string, matches func(pod *corev1.Pod) bool,
) map[string]corev1.Pod {
	logger := log.FromContext(f.Ctx).WithValues("groupName", groupName, "roleName", roleName)

	podsByComponent := map[string]corev1.Pod{}
	gomega.Eventually(func() bool {
		podList := &corev1.PodList{}
		if err := f.Client.List(
			f.Ctx,
			podList,
			client.InNamespace(namespace),
			client.MatchingLabels{
				constants.GroupNameLabelKey: groupName,
				constants.RoleNameLabelKey:  roleName,
			},
		); err != nil {
			logger.Error(err, "failed to list pods")
			return false
		}

		next := map[string]corev1.Pod{}
		for i := range podList.Items {
			pod := podList.Items[i]
			if pod.DeletionTimestamp != nil {
				logger.V(1).Info("waiting for terminating pod to be replaced", "pod", pod.Name)
				return false
			}
			component := pod.Labels[constants.ComponentNameLabelKey]
			ready := podReady(&pod)
			if component == "" || pod.Status.PodIP == "" || !ready {
				logger.V(1).Info("waiting for labeled ready leader-worker pods", "pod", pod.Name, "component", component, "podIP", pod.Status.PodIP, "ready", ready)
				return false
			}
			if matches != nil && !matches(&pod) {
				logger.V(1).Info(
					"waiting for pod to match expectation",
					"pod", pod.Name, "hostname", pod.Spec.Hostname, "subdomain", pod.Spec.Subdomain,
				)
				return false
			}
			next[component] = pod
		}

		if len(next) != 2 {
			logger.V(1).Info("waiting for two leader-worker pods", "podCount", len(next))
			return false
		}
		if _, ok := next["leader"]; !ok {
			return false
		}
		if _, ok := next["worker"]; !ok {
			return false
		}

		podsByComponent = next
		return true
	}, testutils.Timeout, testutils.Interval).Should(gomega.BeTrue())

	return podsByComponent
}

func expectEndpointSliceTargets(
	f *framework.Framework, namespace, svcName string, podIPs map[string]string, expectedPodNames []string,
) {
	logger := log.FromContext(f.Ctx).WithValues("serviceName", svcName)

	expected := append([]string(nil), expectedPodNames...)
	sort.Strings(expected)

	gomega.Eventually(func() bool {
		sliceList := &discoveryv1.EndpointSliceList{}
		if err := f.Client.List(
			f.Ctx,
			sliceList,
			client.InNamespace(namespace),
			client.MatchingLabels{discoveryv1.LabelServiceName: svcName},
		); err != nil {
			logger.Error(err, "failed to list EndpointSlices")
			return false
		}

		found := make([]string, 0, len(expected))
		seen := map[string]struct{}{}
		for _, slice := range sliceList.Items {
			for _, endpoint := range slice.Endpoints {
				podName := resolveEndpointPodName(endpoint, podIPs)
				if podName == "" {
					logger.V(1).Info("waiting for endpoint target references", "endpoint", fmt.Sprintf("%+v", endpoint))
					return false
				}
				if _, ok := seen[podName]; ok {
					continue
				}
				seen[podName] = struct{}{}
				found = append(found, podName)
			}
		}

		sort.Strings(found)
		if !reflect.DeepEqual(found, expected) {
			logger.V(1).Info("waiting for EndpointSlice targets", "expectedPods", expected, "actualPods", found)
			return false
		}
		return true
	}, testutils.Timeout, testutils.Interval).Should(gomega.BeTrue())
}

func resolveEndpointPodName(endpoint discoveryv1.Endpoint, podIPs map[string]string) string {
	if endpoint.TargetRef != nil && endpoint.TargetRef.Kind == "Pod" && endpoint.TargetRef.Name != "" {
		return endpoint.TargetRef.Name
	}

	for _, address := range endpoint.Addresses {
		for podName, podIP := range podIPs {
			if podIP == address {
				return podName
			}
		}
	}

	return ""
}

func podIPsByName(podsByComponent map[string]corev1.Pod) map[string]string {
	podIPs := make(map[string]string, len(podsByComponent))
	for _, pod := range podsByComponent {
		podIPs[pod.Name] = pod.Status.PodIP
	}
	return podIPs
}

// podReady reports whether the kubelet has published Ready=True for the pod.
func podReady(pod *corev1.Pod) bool {
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func dumpSharedServiceSelectionDebugInfo(
	f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup, roleName string,
) {
	role := findRoleByName(rbg, roleName)
	if role == nil {
		fmt.Printf("[SharedServiceSelection] Role %s not found in RBG %s\n", roleName, rbg.Name)
		return
	}

	svcName, err := pkgutils.GetCompatibleHeadlessServiceName(f.Ctx, f.Client, rbg, role)
	if err != nil {
		fmt.Printf("[SharedServiceSelection] Failed to resolve Service name: %v\n", err)
		return
	}

	svc := &corev1.Service{}
	if err := f.Client.Get(f.Ctx, client.ObjectKey{Namespace: rbg.Namespace, Name: svcName}, svc); err != nil {
		fmt.Printf("[SharedServiceSelection] Failed to get Service %s: %v\n", svcName, err)
	} else {
		fmt.Printf("[SharedServiceSelection] Service %s selector=%v uid=%s\n", svc.Name, svc.Spec.Selector, svc.UID)
	}

	sliceList := &discoveryv1.EndpointSliceList{}
	if err := f.Client.List(
		f.Ctx,
		sliceList,
		client.InNamespace(rbg.Namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: svcName},
	); err != nil {
		fmt.Printf("[SharedServiceSelection] Failed to list EndpointSlices: %v\n", err)
		return
	}

	fmt.Printf("[SharedServiceSelection] Found %d EndpointSlices for Service %s\n", len(sliceList.Items), svcName)
	for _, slice := range sliceList.Items {
		fmt.Printf("[SharedServiceSelection] EndpointSlice %s endpoints=%d\n", slice.Name, len(slice.Endpoints))
		for _, endpoint := range slice.Endpoints {
			targetName := ""
			if endpoint.TargetRef != nil {
				targetName = endpoint.TargetRef.Name
			}
			fmt.Printf("[SharedServiceSelection] endpoint target=%s addresses=%v ready=%v\n",
				targetName, endpoint.Addresses, endpoint.Conditions.Ready)
		}
	}
}

func findRoleByName(rbg *workloadsv1alpha2.RoleBasedGroup, roleName string) *workloadsv1alpha2.RoleSpec {
	for i := range rbg.Spec.Roles {
		if rbg.Spec.Roles[i].Name == roleName {
			return &rbg.Spec.Roles[i]
		}
	}
	return nil
}
