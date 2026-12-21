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

package restart_policy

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
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	discovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	synccontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/sync"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

const (
	timeout         = time.Second * 60
	interval        = time.Millisecond * 500
	defaultRoleName = "role-1"
)

var _ = Describe("RestartPolicy Controller Integration", func() {
	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-restart-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	It("protects a same-name replacement during stale fallback deletion", func() {
		ctx, cli := testutil.Ctx, testutil.K8sClient
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "fallback", Namespace: testNs, UID: "owner"},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker", Size: ptr.To[int32](1)}},
			},
		}
		template := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "fallback-worker-0", Namespace: testNs,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(instance, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleInstance"))},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker", Image: "example:v1"}}},
		}
		old, replacement := template.DeepCopy(), template.DeepCopy()
		Expect(cli.Create(ctx, old)).To(Succeed())
		Expect(cli.Delete(ctx, old.DeepCopy(), client.GracePeriodSeconds(0))).To(Succeed())
		Expect(cli.Create(ctx, replacement)).To(Succeed())
		Expect(replacement.UID).NotTo(Equal(old.UID))

		control := synccontrol.New(cli, cli, record.NewFakeRecorder(10), nil)
		target := &appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "target"}}
		status := &instance.Status
		status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			old.Name: {"worker": {RestartCount: 1}},
		})
		_, err := control.Update(ctx, instance, status, target, target, nil, []*corev1.Pod{old}, nil)
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "expected UID conflict, got %v", err)
		Expect(status.GetRestartContainerBaselines()).To(HaveKey(old.Name))
		live := &corev1.Pod{}
		Expect(cli.Get(ctx, client.ObjectKeyFromObject(old), live)).To(Succeed())
		Expect(live.UID).To(Equal(replacement.UID))
		Expect(live.DeletionTimestamp).To(BeNil())
	})

	It("drains the entire gang before replacing its members", func() {
		ctx, cli := testutil.Ctx, testutil.K8sClient
		component := func(name string) workloadsv1alpha2.RoleInstanceComponent {
			return workloadsv1alpha2.RoleInstanceComponent{
				Name: name, Size: ptr.To[int32](1),
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "example:v1"}},
				}},
			}
		}
		leader := component("leader")
		leader.Annotations = map[string]string{discovery.ComponentDependsOnAnnotationKey: `{"deleteAfter":["router"]}`}
		ri := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "ordered", Namespace: testNs,
				Annotations: map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}},
			Spec: workloadsv1alpha2.RoleInstanceSpec{Components: []workloadsv1alpha2.RoleInstanceComponent{leader, component("router")}},
		}
		Expect(cli.Create(ctx, ri)).To(Succeed())
		get := func(g Gomega, name string) *corev1.Pod {
			p := &corev1.Pod{}
			g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: testNs, Name: "ordered-" + name + "-0"}, p)).To(Succeed())
			return p
		}
		var leaderUID, routerUID types.UID
		Eventually(func(g Gomega) {
			leaderUID = get(g, "leader").UID
			routerUID = get(g, "router").UID
		}, timeout, interval).Should(Succeed())
		patchRouter := func(hold bool) {
			Eventually(func(g Gomega) {
				router := get(g, "router")
				g.Expect(router.UID).To(Equal(routerUID))
				base := router.DeepCopy()
				if hold {
					router.Labels[appsv1.ControllerRevisionHashLabelKey] = "missing"
					router.Finalizers = []string{"example.com/hold"}
				} else {
					router.Finalizers = nil
				}
				g.Expect(cli.Patch(ctx, router, client.MergeFrom(base))).To(Succeed())
			}, timeout, interval).Should(Succeed())
		}
		patchRouter(true)
		Eventually(func(g Gomega) {
			g.Expect(get(g, "router").DeletionTimestamp).NotTo(BeNil())
		}, timeout, interval).Should(Succeed())
		// Gang deletion bypasses component gates, but replacements wait for
		// the entire old group, including the finalizer-held router.
		leaderGone := func() bool {
			err := cli.Get(ctx, client.ObjectKey{Namespace: testNs, Name: "ordered-leader-0"}, &corev1.Pod{})
			return apierrors.IsNotFound(err)
		}
		Eventually(leaderGone, timeout, interval).Should(BeTrue())
		Consistently(leaderGone, 2*time.Second, interval).Should(BeTrue())
		patchRouter(false)
		Eventually(func(g Gomega) {
			g.Expect(get(g, "leader").UID).NotTo(Equal(leaderUID))
			g.Expect(get(g, "router").UID).NotTo(Equal(routerUID))
		}, timeout, interval).Should(Succeed())
	})

	// Helper: list pods owned by a specific RBG role
	listRolePods := func(rbgName, roleName string) *corev1.PodList {
		podList := &corev1.PodList{}
		ExpectWithOffset(1, testutil.K8sClient.List(testutil.Ctx, podList,
			client.InNamespace(testNs),
			client.MatchingLabels{
				constants.GroupNameLabelKey: rbgName,
				constants.RoleNameLabelKey:  roleName,
			},
		)).Should(Succeed())
		return podList
	}

	// Helper: get active pods (not Failed/Succeeded, not deleting)
	getActivePods := func(podList *corev1.PodList) []*corev1.Pod {
		var active []*corev1.Pod
		for i := range podList.Items {
			p := &podList.Items[i]
			if p.DeletionTimestamp != nil {
				continue
			}
			if p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded {
				continue
			}
			active = append(active, p)
		}
		return active
	}

	// Helper: collect pod UIDs from a pod list
	getPodUIDs := func(podList *corev1.PodList) map[string]types.UID {
		uids := make(map[string]types.UID)
		for i := range podList.Items {
			uids[podList.Items[i].Name] = podList.Items[i].UID
		}
		return uids
	}

	// Helper: set all pods in the list to Running and Ready
	makePodsReady := func(rbgName, roleName string) {
		Eventually(func() error {
			podList := listRolePods(rbgName, roleName)
			for i := range podList.Items {
				pod := &podList.Items[i]
				if pod.Status.Phase == corev1.PodRunning {
					continue
				}
				// Reread and retry on conflict: the controller can update the Pod
				// between our read and write, which advances resourceVersion.
				if err := testutil.UpdatePodStatusOnConflict(testutil.Ctx, pod, func(pod *corev1.Pod) bool {
					if testutil.ShouldSkipPodStatusUpdate(pod) {
						return true
					}
					testutil.SetPodRunningAndReady(pod)
					return false
				}); err != nil {
					return err
				}
			}
			return nil
		}, timeout, interval).Should(Succeed())
	}

	// Helper: wait for pods to exist for a role
	waitForPods := func(rbgName, roleName string, count int) {
		Eventually(func() int {
			podList := listRolePods(rbgName, roleName)
			active := getActivePods(podList)
			return len(active)
		}, timeout, interval).Should(Equal(count))
	}

	// Helper: get RoleInstance for a role
	getRoleInstance := func(rbgName, roleName string) *workloadsv1alpha2.RoleInstance {
		riList := &workloadsv1alpha2.RoleInstanceList{}
		ExpectWithOffset(1, testutil.K8sClient.List(testutil.Ctx, riList,
			client.InNamespace(testNs),
			client.MatchingLabels{
				constants.GroupNameLabelKey: rbgName,
				constants.RoleNameLabelKey:  roleName,
			},
		)).Should(Succeed())
		if len(riList.Items) == 0 {
			return nil
		}
		return &riList.Items[0]
	}

	// Fixtures write through fresh read-modify-write cycles with conflict
	// retries, just like the controller write paths and kubelet.
	updatePodStatus := func(snapshot *corev1.Pod, mutate func(*corev1.Pod) bool) {
		ExpectWithOffset(1, testutil.UpdatePodStatusOnConflict(testutil.Ctx, snapshot, mutate)).Should(Succeed())
	}
	updateInstanceStatus := func(snapshot *workloadsv1alpha2.RoleInstance, mutate func(*workloadsv1alpha2.RoleInstance) bool) {
		ExpectWithOffset(1, testutil.UpdateRoleInstanceStatusOnConflict(testutil.Ctx, snapshot, mutate)).Should(Succeed())
	}
	updatePod := func(snapshot *corev1.Pod, mutate func(*corev1.Pod) bool) {
		ExpectWithOffset(1, testutil.UpdatePodOnConflict(testutil.Ctx, snapshot, mutate)).Should(Succeed())
	}

	// Helper: wait for RoleInstance to reach Ready condition
	waitForRoleInstanceReady := func(rbgName, roleName string) {
		Eventually(func() bool {
			ri := getRoleInstance(rbgName, roleName)
			if ri == nil {
				return false
			}
			for _, cond := range ri.Status.Conditions {
				if cond.Type == workloadsv1alpha2.RoleInstanceReady && cond.Status == corev1.ConditionTrue {
					return true
				}
			}
			return false
		}, timeout, interval).Should(BeTrue())
	}

	Context("Controller chain diagnostic", func() {
		It("should verify the full controller chain creates all objects", func() {
			rbgName := "test-diag"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			// Step 1: Check RBG is created
			createdRBG := &workloadsv1alpha2.RoleBasedGroup{}
			Eventually(func() error {
				return testutil.K8sClient.Get(testutil.Ctx,
					types.NamespacedName{Name: rbgName, Namespace: testNs}, createdRBG)
			}, timeout, interval).Should(Succeed(), "RBG should be created")
			GinkgoWriter.Printf("RBG created: %s/%s, UID: %s\n", createdRBG.Namespace, createdRBG.Name, createdRBG.UID)

			// Step 2: Check RoleInstanceSet is created
			risList := &workloadsv1alpha2.RoleInstanceSetList{}
			Eventually(func() int {
				if err := testutil.K8sClient.List(testutil.Ctx, risList,
					client.InNamespace(testNs)); err != nil {
					GinkgoWriter.Printf("Error listing RIS: %v\n", err)
					return 0
				}
				return len(risList.Items)
			}, timeout, interval).Should(BeNumerically(">=", 1), "RoleInstanceSet should be created")
			for _, ris := range risList.Items {
				GinkgoWriter.Printf("RIS found: %s, labels: %v, replicas: %v\n",
					ris.Name, ris.Labels, ris.Spec.Replicas)
			}

			// Step 3: Check RoleInstance is created
			riList := &workloadsv1alpha2.RoleInstanceList{}
			Eventually(func() int {
				if err := testutil.K8sClient.List(testutil.Ctx, riList,
					client.InNamespace(testNs)); err != nil {
					GinkgoWriter.Printf("Error listing RI: %v\n", err)
					return 0
				}
				return len(riList.Items)
			}, timeout, interval).Should(BeNumerically(">=", 1), "RoleInstance should be created")
			for _, ri := range riList.Items {
				GinkgoWriter.Printf("RI found: %s, labels: %v\n", ri.Name, ri.Labels)
			}

			// Step 4: Check Pods are created
			allPods := &corev1.PodList{}
			Eventually(func() int {
				if err := testutil.K8sClient.List(testutil.Ctx, allPods,
					client.InNamespace(testNs)); err != nil {
					GinkgoWriter.Printf("Error listing pods: %v\n", err)
					return 0
				}
				for _, p := range allPods.Items {
					GinkgoWriter.Printf("Pod found: %s, labels: %v, phase: %s\n",
						p.Name, p.Labels, p.Status.Phase)
				}
				return len(allPods.Items)
			}, timeout, interval).Should(BeNumerically(">=", 1), "Pods should be created")

			// Verify labels match what we expect
			podList := listRolePods(rbgName, roleName)
			Expect(podList.Items).Should(HaveLen(1),
				"Should find 1 pod with GroupName+RoleName labels")
		})
	})

	Context("RecreateRoleInstanceOnPodRestart", func() {
		It("should recreate pod when it fails with single-pod LeaderWorker pattern", func() {
			rbgName := "test-recreate-standalone"
			roleName := defaultRoleName

			// Use LeaderWorker with Size=1 (single pod per instance) to test
			// restart policy. StandalonePattern does not support RestartPolicy.
			// The multi-pod "recreate ALL" scenario is covered by the LeaderWorker test below.
			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			// Wait for 1 pod to be created
			waitForPods(rbgName, roleName, 1)

			// Make pod Ready
			makePodsReady(rbgName, roleName)

			// Wait for RoleInstance to be Ready
			waitForRoleInstanceReady(rbgName, roleName)

			// Record original pod UID
			podList := listRolePods(rbgName, roleName)
			Expect(podList.Items).Should(HaveLen(1))
			originalUID := podList.Items[0].UID

			// Fail the pod
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				pod.Status.Reason = "Error"
				pod.Status.Message = "Container exited with error"
				return false
			})

			// Verify the pod is recreated with a new UID
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				active := getActivePods(podList)
				if len(active) == 0 {
					return false
				}
				// The replacement pod should have a different UID
				for _, p := range active {
					if p.UID == originalUID {
						return false // Original pod still exists
					}
				}
				return true
			}, timeout, interval).Should(BeTrue(),
				"restart policy should trigger recreation of the failed pod")

			// Make replacement pod Ready and verify recovery
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)
		})

		It("should recreate all component pods when worker fails in LeaderWorker pattern", func() {
			rbgName := "test-recreate-lw"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(2).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			// Wait for leader + worker pods (size=2 means 1 leader + 1 worker = 2 pods)
			waitForPods(rbgName, roleName, 2)

			// Make all pods Ready
			makePodsReady(rbgName, roleName)

			// Wait for RoleInstance Ready
			waitForRoleInstanceReady(rbgName, roleName)

			// Record original UIDs
			originalUIDs := getPodUIDs(listRolePods(rbgName, roleName))
			Expect(originalUIDs).Should(HaveLen(2))

			// Fail the worker pod (second pod)
			podList := listRolePods(rbgName, roleName)
			// Find the worker pod (higher index)
			var workerPod *corev1.Pod
			for i := range podList.Items {
				if podList.Items[i].Labels[constants.ComponentNameLabelKey] == "worker" {
					workerPod = &podList.Items[i]
					break
				}
			}
			if workerPod == nil {
				// Fallback: just pick the second pod
				workerPod = &podList.Items[1]
			}

			updatePodStatus(workerPod, func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				pod.Status.Reason = "Error"
				return false
			})

			// Verify ALL pods are recreated (both leader and worker), not just the worker
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				active := getActivePods(podList)
				for _, p := range active {
					if uid, ok := originalUIDs[p.Name]; ok && uid == p.UID {
						return false // Original pod still exists
					}
				}
				return len(active) >= 1
			}, timeout, interval).Should(BeTrue(),
				"restart policy should recreate ALL pods including leader when worker fails")

			// Recovery
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)
		})

		It("should set and clear Restarting condition during recreation cycle", func() {
			rbgName := "test-restarting-cond"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 1)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Trigger failure
			podList := listRolePods(rbgName, roleName)
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Verify Restarting condition is set
			Eventually(func() bool {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return false
				}
				for _, cond := range ri.Status.Conditions {
					if cond.Type == workloadsv1alpha2.RoleInstanceRestarting && cond.Status == corev1.ConditionTrue {
						return true
					}
				}
				return false
			}, timeout, interval).Should(BeTrue(),
				"Restarting condition should be set when restart policy triggers")

			// Wait for replacement pods and make them Ready
			waitForPods(rbgName, roleName, 1)
			makePodsReady(rbgName, roleName)

			// Verify Restarting condition is cleared when instance becomes Ready again
			Eventually(func() bool {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return false
				}
				for _, cond := range ri.Status.Conditions {
					if cond.Type == workloadsv1alpha2.RoleInstanceRestarting && cond.Status == corev1.ConditionTrue {
						return false // Still restarting
					}
				}
				// Also check that the instance is Ready
				for _, cond := range ri.Status.Conditions {
					if cond.Type == workloadsv1alpha2.RoleInstanceReady && cond.Status == corev1.ConditionTrue {
						return true
					}
				}
				return false
			}, timeout, interval).Should(BeTrue(),
				"Restarting condition should be cleared when instance becomes Ready")
		})

		It("should not recreate when container restart is on Ignore-annotated pod", func() {
			rbgName := "test-ignore-policy"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(2).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 2)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Record pod UIDs
			originalUIDs := getPodUIDs(listRolePods(rbgName, roleName))
			Expect(originalUIDs).Should(HaveLen(2))

			// Add Ignore annotation to one pod and simulate container restart on it
			podList := listRolePods(rbgName, roleName)
			ignoredPod := &podList.Items[0]

			// Add the Ignore annotation
			updatePod(ignoredPod, func(pod *corev1.Pod) bool {
				if pod.Annotations == nil {
					pod.Annotations = make(map[string]string)
				}
				pod.Annotations[constants.RestartTriggerPolicyAnnotationKey] = constants.RestartTriggerPolicyIgnore
				return false
			})

			// Now simulate container restart on the ignored pod
			updatePodStatus(ignoredPod, func(pod *corev1.Pod) bool {
				testutil.SetPodContainerRestarted(pod, "nginx", 1)
				return false
			})

			// Verify pods are NOT recreated (Ignore prevents recreation)
			Consistently(func() map[string]types.UID {
				return getPodUIDs(listRolePods(rbgName, roleName))
			}, 10*time.Second, interval).Should(Equal(originalUIDs),
				"pods should NOT be recreated when only Ignore-annotated pods have failures")
		})
	})

	Context("RestartPolicy=None", func() {
		It("should only replace the failed pod, not recreate all pods", func() {
			rbgName := "test-none-policy"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(2).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RestartPolicyNone).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 2)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Record UIDs
			originalUIDs := getPodUIDs(listRolePods(rbgName, roleName))
			Expect(originalUIDs).Should(HaveLen(2))

			// Fail one pod
			podList := listRolePods(rbgName, roleName)
			survivorName := podList.Items[1].Name
			survivorUID := podList.Items[1].UID

			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Verify the surviving pod is NOT deleted
			Consistently(func() types.UID {
				pod := &corev1.Pod{}
				if err := testutil.K8sClient.Get(testutil.Ctx,
					types.NamespacedName{Name: survivorName, Namespace: testNs}, pod); err != nil {
					return ""
				}
				return pod.UID
			}, 10*time.Second, interval).Should(Equal(survivorUID),
				"with RestartPolicy=None, the surviving pod should NOT be deleted")
		})
	})

	Context("restartPolicy / restartPolicyConfig resolution", func() {
		// Resolution happens entirely in the getters (no defaulting webhook), so
		// these cases cover the resolution logic and the RBG -> RoleInstance
		// propagation chain.
		type resolutionCase struct {
			name       string
			legacy     workloadsv1alpha2.RestartPolicyType
			configType workloadsv1alpha2.RestartPolicyType
			expected   workloadsv1alpha2.RestartPolicyType
		}

		cases := []resolutionCase{
			{
				name:     "legacy-recreate",
				legacy:   workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
				expected: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
			},
			{
				name:     "legacy-none",
				legacy:   workloadsv1alpha2.RestartPolicyNone,
				expected: workloadsv1alpha2.RestartPolicyNone,
			},
			{
				name:       "config-none",
				configType: workloadsv1alpha2.RestartPolicyNone,
				expected:   workloadsv1alpha2.RestartPolicyNone,
			},
			{
				name:       "conflict-config-none-wins",
				legacy:     workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
				configType: workloadsv1alpha2.RestartPolicyNone,
				expected:   workloadsv1alpha2.RestartPolicyNone,
			},
			{
				name:       "conflict-config-recreate-wins",
				legacy:     workloadsv1alpha2.RestartPolicyNone,
				configType: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
				expected:   workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
			},
			{
				name:     "both-unset-defaults-to-recreate",
				expected: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
			},
		}

		for _, tc := range cases {
			It(fmt.Sprintf("should resolve %s on leaderWorkerPattern", tc.name), func() {
				rbgName := "test-resolve-" + tc.name
				roleName := defaultRoleName

				rw := wrappersv2.BuildLeaderWorkerRole(roleName).WithReplicas(1).WithSize(1)
				if tc.legacy != "" {
					rw = rw.WithLegacyRestartPolicy(tc.legacy)
				}
				if tc.configType != "" {
					rw = rw.WithRestartPolicy(tc.configType)
				}

				rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
					[]workloadsv1alpha2.RoleSpec{rw.Obj()}).Obj()

				Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

				Eventually(func() workloadsv1alpha2.RestartPolicyType {
					ri := getRoleInstance(rbgName, roleName)
					if ri == nil {
						return ""
					}
					return ri.Spec.GetRestartPolicy()
				}, timeout, interval).Should(Equal(tc.expected),
					"resolved restart policy should propagate to the RoleInstance")

				// The deprecated field must survive untouched so that a rollback to
				// v0.7.0 still finds the policy where it expects it.
				stored := &workloadsv1alpha2.RoleBasedGroup{}
				Expect(testutil.K8sClient.Get(testutil.Ctx,
					client.ObjectKeyFromObject(rbg), stored)).Should(Succeed())
				Expect(stored.Spec.Roles[0].LeaderWorkerPattern.RestartPolicy).Should(Equal(tc.legacy)) //nolint:staticcheck // intentional use of deprecated field
			})
		}

		It("should resolve the deprecated field on customComponentsPattern", func() {
			rbgName := "test-resolve-ccp"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					{
						Name:     roleName,
						Replicas: ptr.To(int32(1)),
						Pattern: workloadsv1alpha2.Pattern{
							CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{
								RestartPolicy: workloadsv1alpha2.RestartPolicyNone, //nolint:staticcheck // intentional use of deprecated field
								Components: []workloadsv1alpha2.InstanceComponent{
									{
										Name:     "main",
										Size:     ptr.To(int32(1)),
										Template: wrappersv2.BuildBasicPodTemplateSpec(),
									},
								},
							},
						},
					},
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			Eventually(func() workloadsv1alpha2.RestartPolicyType {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return ""
				}
				return ri.Spec.GetRestartPolicy()
			}, timeout, interval).Should(Equal(workloadsv1alpha2.RestartPolicyNone))
		})
	})

	Context("StandalonePattern defaults to RestartPolicy=None", func() {
		It("should not trigger instance recreation when pod fails", func() {
			rbgName := "test-standalone-none"
			roleName := defaultRoleName

			// StandalonePattern does not support RestartPolicy field;
			// it always defaults to None. Verify that pod failure does NOT
			// trigger RoleInstance-level recreation.
			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildStandaloneRole(roleName).
						WithReplicas(2).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 2)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Record UIDs
			originalUIDs := getPodUIDs(listRolePods(rbgName, roleName))
			Expect(originalUIDs).Should(HaveLen(2))

			// Fail one pod
			podList := listRolePods(rbgName, roleName)
			survivorName := podList.Items[1].Name
			survivorUID := podList.Items[1].UID

			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Verify the surviving pod is NOT deleted (no instance-level recreation)
			Consistently(func() types.UID {
				pod := &corev1.Pod{}
				if err := testutil.K8sClient.Get(testutil.Ctx,
					types.NamespacedName{Name: survivorName, Namespace: testNs}, pod); err != nil {
					return ""
				}
				return pod.UID
			}, 10*time.Second, interval).Should(Equal(survivorUID),
				"standalone pattern should default to RestartPolicy=None, surviving pod should NOT be deleted")

			// Verify Restarting condition is NOT set
			Consistently(func() bool {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return false
				}
				for _, cond := range ri.Status.Conditions {
					if cond.Type == workloadsv1alpha2.RoleInstanceRestarting && cond.Status == corev1.ConditionTrue {
						return true // Restarting condition found — unexpected
					}
				}
				return false
			}, 10*time.Second, interval).Should(BeFalse(),
				"standalone pattern should not set Restarting condition")
		})
	})

	Context("Container restart (not PodFailed)", func() {
		It("should recreate all pods when container RestartCount > 0", func() {
			rbgName := "test-container-restart"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 1)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Record original UID
			podList := listRolePods(rbgName, roleName)
			originalUID := podList.Items[0].UID

			// Simulate container restart (pod still Running but RestartCount > 0)
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				testutil.SetPodContainerRestarted(pod, "nginx", 1)
				return false
			})

			// Verify pod gets recreated
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				active := getActivePods(podList)
				for _, p := range active {
					if p.UID == originalUID {
						return false // Original pod still exists
					}
				}
				return len(active) >= 1
			}, timeout, interval).Should(BeTrue(),
				"pod should be recreated when container RestartCount > 0 with RecreateRoleInstanceOnPodRestart")
		})
	})

	Context("Guard conditions", func() {
		It("should not recreate during initial creation (instance not yet Ready)", func() {
			rbgName := "test-guard-init"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(2).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			// Wait for pods to be created but DON'T make them Ready
			waitForPods(rbgName, roleName, 2)

			// Fail one pod while instance is NOT Ready yet
			podList := listRolePods(rbgName, roleName)
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// The other pod should NOT be deleted (restart policy should not trigger
			// because instance was never Ready)
			otherPod := &podList.Items[1]
			otherUID := otherPod.UID
			Consistently(func() types.UID {
				pod := &corev1.Pod{}
				if err := testutil.K8sClient.Get(testutil.Ctx,
					types.NamespacedName{Name: otherPod.Name, Namespace: testNs}, pod); err != nil {
					return ""
				}
				return pod.UID
			}, 10*time.Second, interval).Should(Equal(otherUID),
				"restart policy should NOT trigger during initial creation (instance not Ready yet)")
		})
	})

	Context("Multi-role RBG", func() {
		It("should only recreate the affected role's instance, not other roles", func() {
			rbgName := "test-multi-role"

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole("role-1").
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).Obj(),
					wrappersv2.BuildLeaderWorkerRole("role-2").
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			// Wait for both roles' pods
			waitForPods(rbgName, "role-1", 1)
			waitForPods(rbgName, "role-2", 1)

			// Make all pods Ready
			makePodsReady(rbgName, "role-1")
			makePodsReady(rbgName, "role-2")

			waitForRoleInstanceReady(rbgName, "role-1")
			waitForRoleInstanceReady(rbgName, "role-2")

			// Record role-2's pod UID
			role2Pods := listRolePods(rbgName, "role-2")
			role2UID := role2Pods.Items[0].UID

			// Fail role-1's pod
			role1Pods := listRolePods(rbgName, "role-1")
			updatePodStatus(&role1Pods.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Verify role-2's pod is NOT affected
			Consistently(func() types.UID {
				pod := &corev1.Pod{}
				if err := testutil.K8sClient.Get(testutil.Ctx,
					types.NamespacedName{Name: role2Pods.Items[0].Name, Namespace: testNs}, pod); err != nil {
					return ""
				}
				return pod.UID
			}, 10*time.Second, interval).Should(Equal(role2UID),
				"role-2's pods should NOT be affected when role-1 triggers restart policy")
		})
	})

	Context("Restarting guard prevents cascading recreations", func() {
		It("should not trigger recreation again during an active restart cycle", func() {
			rbgName := "test-cascade-guard"
			roleName := defaultRoleName

			// Use LeaderWorker (replicas=1, size=2) so we have 1 RoleInstance with
			// 2 pods. The Restarting guard is implicitly tested: during the restart
			// cycle, replacement pods are Pending (not Ready), and the guard prevents
			// the controller from triggering yet another recreation.
			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(2).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 2)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Record original UIDs
			originalUIDs := getPodUIDs(listRolePods(rbgName, roleName))

			// Fail one pod to trigger recreation
			podList := listRolePods(rbgName, roleName)
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Wait for Restarting condition to be set
			Eventually(func() bool {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return false
				}
				for _, cond := range ri.Status.Conditions {
					if cond.Type == workloadsv1alpha2.RoleInstanceRestarting && cond.Status == corev1.ConditionTrue {
						return true
					}
				}
				return false
			}, timeout, interval).Should(BeTrue(),
				"Restarting condition should be set when restart policy triggers")

			// Wait for replacement pods to appear (all original pods should be gone)
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				active := getActivePods(podList)
				if len(active) < 2 {
					return false
				}
				for _, p := range active {
					if uid, ok := originalUIDs[p.Name]; ok && uid == p.UID {
						return false // Original pod still around
					}
				}
				return true
			}, timeout, interval).Should(BeTrue(),
				"replacement pods should appear after restart policy recreation")

			// Make replacement pods Ready to recover
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Verify instance is stable — should stay Ready without further cascading
			Consistently(func() bool {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return false
				}
				for _, cond := range ri.Status.Conditions {
					if cond.Type == workloadsv1alpha2.RoleInstanceReady && cond.Status == corev1.ConditionTrue {
						return true
					}
				}
				return false
			}, 10*time.Second, interval).Should(BeTrue(),
				"instance should be stable after recovery from restart")
		})
	})

	Context("Restart wave completion (#563)", func() {
		It("should recreate again when the rebuilt group fails before Ready", func() {
			rbgName := "test-wave-second-failure"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(2).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).
						WithBaseDelaySeconds(1).
						WithMaxDelaySeconds(2).
						Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 2)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// First failure: trigger the first whole-instance recreation.
			podList := listRolePods(rbgName, roleName)
			firstGeneration := getPodUIDs(podList)
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// The first wave completes: every pre-restart Pod is gone and both
			// replacements exist. The instance is intentionally NOT made Ready.
			Eventually(func(g Gomega) {
				for name, oldUID := range firstGeneration {
					pod := &corev1.Pod{}
					g.Expect(testutil.K8sClient.Get(testutil.Ctx,
						types.NamespacedName{Name: name, Namespace: testNs}, pod)).Should(Succeed())
					g.Expect(pod.UID).NotTo(BeEmpty())
					g.Expect(pod.UID).NotTo(Equal(oldUID))
					g.Expect(pod.DeletionTimestamp).To(BeNil())
				}
				ri := getRoleInstance(rbgName, roleName)
				g.Expect(ri).NotTo(BeNil())
				g.Expect(ri.Status.RestartCount).To(Equal(int32(1)))
				// Pin the #563 scenario: the rebuilt group is not Ready yet, and
				// the completed wave must have released its guard persistently.
				ready := false
				var restartingCond *workloadsv1alpha2.RoleInstanceCondition
				for _, cond := range ri.Status.Conditions {
					if cond.Type == workloadsv1alpha2.RoleInstanceReady && cond.Status == corev1.ConditionTrue {
						ready = true
					}
					if cond.Type == workloadsv1alpha2.RoleInstanceRestarting {
						restartingCond = &cond
					}
				}
				g.Expect(ready).To(BeFalse(),
					"the second failure must be injected before the rebuilt group becomes Ready")
				g.Expect(restartingCond).NotTo(BeNil(),
					"the completed restart wave must persist a Restarting condition")
				if restartingCond != nil {
					g.Expect(restartingCond.Status).To(Equal(corev1.ConditionFalse),
						"the completed wave must persist Restarting=False")
					g.Expect(restartingCond.Reason).To(Equal("RestartCompleted"),
						"the completed wave must persist the RestartCompleted reason")
				}
			}, timeout, interval).Should(Succeed(),
				"the first recreation must finish before the second fault is injected")

			// Before the fix, the Restarting guard stayed armed until Ready, so this
			// pre-Ready failure could never start a second recreation (#563).
			rebuiltPods := listRolePods(rbgName, roleName)
			secondGeneration := getPodUIDs(rebuiltPods)

			// The completed wave's own cascade must not silently re-trigger:
			// no further recreation happens until the next fault is injected.
			Consistently(func(g Gomega) {
				ri := getRoleInstance(rbgName, roleName)
				g.Expect(ri).NotTo(BeNil())
				g.Expect(ri.Status.RestartCount).To(Equal(int32(1)))
				g.Expect(getPodUIDs(listRolePods(rbgName, roleName))).To(Equal(secondGeneration))
			}, 2*time.Second, interval).Should(Succeed(),
				"the completed wave must not re-trigger itself")

			updatePodStatus(&rebuiltPods.Items[0], func(pod *corev1.Pod) bool {
				if len(pod.Status.ContainerStatuses) == 0 {
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main"}}
				}
				pod.Status.ContainerStatuses[0].RestartCount = 1
				return false
			})

			// Backoff for the second recreation is baseDelay * 2^(RestartCount-1) = 1s,
			// measured from the first recreation. The second wave must eventually run.
			Eventually(func(g Gomega) {
				for name, oldUID := range secondGeneration {
					pod := &corev1.Pod{}
					g.Expect(testutil.K8sClient.Get(testutil.Ctx,
						types.NamespacedName{Name: name, Namespace: testNs}, pod)).Should(Succeed())
					g.Expect(pod.UID).NotTo(BeEmpty())
					g.Expect(pod.UID).NotTo(Equal(oldUID))
					g.Expect(pod.DeletionTimestamp).To(BeNil())
				}
				ri := getRoleInstance(rbgName, roleName)
				g.Expect(ri).NotTo(BeNil())
				g.Expect(ri.Status.RestartCount).To(Equal(int32(2)))
			}, timeout, interval).Should(Succeed(),
				"a pre-Ready failure of the rebuilt group must trigger a second recreation")
		})
	})

	Context("Exponential Backoff", func() {
		It("should track RestartCount and LastRestartTime after recreation", func() {
			rbgName := "test-backoff-tracking"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).
						WithBaseDelaySeconds(2).
						WithMaxDelaySeconds(10).
						Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 1)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Verify initial state: RestartCount=0, LastRestartTime=nil
			ri := getRoleInstance(rbgName, roleName)
			Expect(ri).NotTo(BeNil())
			Expect(ri.Status.RestartCount).Should(Equal(int32(0)))
			Expect(ri.Status.LastRestartTime).Should(BeNil())

			// Fail the pod to trigger recreation
			podList := listRolePods(rbgName, roleName)
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Wait for recreation to happen (pods get new UIDs)
			originalUID := podList.Items[0].UID
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				active := getActivePods(podList)
				for _, p := range active {
					if p.UID == originalUID {
						return false
					}
				}
				return len(active) >= 1
			}, timeout, interval).Should(BeTrue(),
				"pod should be recreated after failure")

			// Verify RestartCount incremented and LastRestartTime set
			Eventually(func() int32 {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return 0
				}
				return ri.Status.RestartCount
			}, timeout, interval).Should(Equal(int32(1)),
				"RestartCount should be 1 after first recreation")

			ri = getRoleInstance(rbgName, roleName)
			Expect(ri.Status.LastRestartTime).ShouldNot(BeNil(),
				"LastRestartTime should be set after recreation")
		})

		It("should delay second recreation due to backoff", func() {
			rbgName := "test-backoff-delay"
			roleName := defaultRoleName
			// Use baseDelay=10 so backoff=20s, long enough to not expire during test setup
			baseDelay := int32(10)

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).
						WithBaseDelaySeconds(baseDelay).
						WithMaxDelaySeconds(60).
						Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 1)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// --- First crash: no backoff (RestartCount=0, LastRestartTime=nil) ---
			podList := listRolePods(rbgName, roleName)
			firstUID := podList.Items[0].UID
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Wait for first recreation
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				active := getActivePods(podList)
				for _, p := range active {
					if p.UID == firstUID {
						return false
					}
				}
				return len(active) >= 1
			}, timeout, interval).Should(BeTrue(),
				"first recreation should happen without backoff")

			// Recover: make replacement pods Ready
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Verify RestartCount=1
			Eventually(func() int32 {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return 0
				}
				return ri.Status.RestartCount
			}, timeout, interval).Should(Equal(int32(1)))

			// --- Second crash: backoff should delay recreation ---
			podList = listRolePods(rbgName, roleName)
			secondUID := podList.Items[0].UID
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// During backoff window, the original pod should NOT be deleted.
			// backoff delay = baseDelay * 2^restartCount = 10 * 2^1 = 20 seconds
			// The backoff is measured from LastRestartTime (set during first crash),
			// not from the second crash. So we use a fixed Consistently duration
			// that's shorter than the remaining backoff time.
			// We check by UID because getActivePods filters out Failed pods,
			// but during backoff the failed pod should still exist (not deleted).
			Consistently(func() bool {
				podList := listRolePods(rbgName, roleName)
				for i := range podList.Items {
					if podList.Items[i].UID == secondUID {
						return true // Original pod still exists — backoff working
					}
				}
				return false
			}, 5*time.Second, interval).Should(BeTrue(),
				"pod should NOT be recreated during backoff window")

			// After backoff elapses, recreation should proceed
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				for i := range podList.Items {
					if podList.Items[i].UID == secondUID {
						return false
					}
				}
				// Original pod gone; verify a replacement exists
				active := getActivePods(podList)
				return len(active) >= 1
			}, timeout, interval).Should(BeTrue(),
				"pod should be recreated after backoff elapses")

			// Verify RestartCount=2
			Eventually(func() int32 {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return 0
				}
				return ri.Status.RestartCount
			}, timeout, interval).Should(Equal(int32(2)),
				"RestartCount should be 2 after second recreation")
		})

		It("should propagate BaseDelaySeconds and MaxDelaySeconds from RBG to RoleInstance", func() {
			rbgName := "test-backoff-propagate"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).
						WithBaseDelaySeconds(15).
						WithMaxDelaySeconds(120).
						Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			// Wait for RoleInstance to be created and verify delay config propagation
			Eventually(func() bool {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return false
				}
				cfg := ri.Spec.GetRestartPolicyConfig()
				return cfg.BaseDelaySeconds != nil && *cfg.BaseDelaySeconds == 15 &&
					cfg.MaxDelaySeconds != nil && *cfg.MaxDelaySeconds == 120
			}, timeout, interval).Should(BeTrue(),
				"BaseDelaySeconds and MaxDelaySeconds should propagate from RBG to RoleInstance")
		})

		It("should reset RestartCount after stable period", func() {
			rbgName := "test-backoff-reset"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).
						WithBaseDelaySeconds(1).
						WithMaxDelaySeconds(2).
						Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 1)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Trigger first recreation to set RestartCount=1
			podList := listRolePods(rbgName, roleName)
			originalUID := podList.Items[0].UID
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Wait for recreation
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				active := getActivePods(podList)
				for _, p := range active {
					if p.UID == originalUID {
						return false
					}
				}
				return len(active) >= 1
			}, timeout, interval).Should(BeTrue())

			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Verify RestartCount=1
			Eventually(func() int32 {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return 0
				}
				return ri.Status.RestartCount
			}, timeout, interval).Should(Equal(int32(1)))

			// Simulate a long stable period by backdating LastRestartTime to 11 minutes ago.
			// The reset threshold is max(maxDelaySeconds*2, 10min) = max(4, 600) = 600s = 10min.
			// Setting LastRestartTime to 11 minutes ago exceeds this threshold.
			ri := getRoleInstance(rbgName, roleName)
			Expect(ri).NotTo(BeNil())
			updateInstanceStatus(ri, func(ri *workloadsv1alpha2.RoleInstance) bool {
				ri.Status.LastRestartTime.Time = time.Now().Add(-11 * time.Minute)
				return false
			})

			// Trigger another recreation
			podList = listRolePods(rbgName, roleName)
			secondUID := podList.Items[0].UID
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Wait for recreation
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				active := getActivePods(podList)
				for _, p := range active {
					if p.UID == secondUID {
						return false
					}
				}
				return len(active) >= 1
			}, timeout, interval).Should(BeTrue())

			// RestartCount should be reset to 1 (not 2), because the stable period
			// caused the counter to reset before incrementing.
			Eventually(func() int32 {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return 0
				}
				return ri.Status.RestartCount
			}, timeout, interval).Should(Equal(int32(1)),
				"RestartCount should reset to 1 after long stable period (not continue from previous value)")
		})

		It("should keep restart triggers armed after Ready flips to False", func() {
			rbgName := "test-bypass-bound"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(2).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).
						WithBaseDelaySeconds(1).
						WithMaxDelaySeconds(2).
						Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 2)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Trigger first recreation to set LastRestartTime and RestartCount=1
			podList := listRolePods(rbgName, roleName)
			originalUIDs := getPodUIDs(podList)
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Wait for recreation (both pods recreated)
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				active := getActivePods(podList)
				if len(active) < 2 {
					return false
				}
				for _, p := range active {
					if originalUIDs[p.Name] == p.UID {
						return false
					}
				}
				return true
			}, timeout, interval).Should(BeTrue())

			// Recover: make pods Ready, wait for Restarting condition cleared
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Verify RestartCount=1 and LastRestartTime is set
			Eventually(func() int32 {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return 0
				}
				return ri.Status.RestartCount
			}, timeout, interval).Should(Equal(int32(1)))

			// Backdate LastRestartTime past the stable threshold.
			// stableThreshold = max(maxDelaySeconds*2, 10min) = max(4, 600) = 600s = 10min.
			// Setting to 11 minutes ago exceeds this threshold, making hasRecentRestart return false.
			ri := getRoleInstance(rbgName, roleName)
			Expect(ri).NotTo(BeNil())
			updateInstanceStatus(ri, func(ri *workloadsv1alpha2.RoleInstance) bool {
				ri.Status.LastRestartTime.Time = time.Now().Add(-11 * time.Minute)
				return false
			})

			// Make pods not Ready so the live Ready condition flips to False.
			// Set phase to Pending (IsRunningAndAvailable requires Phase==Running).
			// The persisted lastReadyGeneration keeps the triggers armed anyway.
			podList = listRolePods(rbgName, roleName)
			for i := range podList.Items {
				updatePodStatus(&podList.Items[i], func(pod *corev1.Pod) bool {
					pod.Status.Phase = corev1.PodPending
					pod.Status.Conditions = nil
					return false
				})
			}

			// Wait for the live Ready condition to flip; the latch stays armed.
			Eventually(func() bool {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return false
				}
				for _, cond := range ri.Status.Conditions {
					if cond.Type == workloadsv1alpha2.RoleInstanceReady && cond.Status == corev1.ConditionTrue {
						return false
					}
				}
				return true
			}, timeout, interval).Should(BeTrue(),
				"RoleInstance should become not Ready after pods are set to Pending")

			// Now fail one pod. The instance was Ready at this generation before the
			// Pods went Pending, so status.lastReadyGeneration keeps the triggers
			// armed and the failure must recreate the whole group.
			podList = listRolePods(rbgName, roleName)
			Expect(podList.Items).Should(HaveLen(2))
			originalUIDs = getPodUIDs(podList)

			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Require both expected names to exist with new, nonterminating UIDs;
			// absence during deletion is not evidence of successful replacement.
			Eventually(func(g Gomega) {
				for name, oldUID := range originalUIDs {
					pod := &corev1.Pod{}
					g.Expect(testutil.K8sClient.Get(testutil.Ctx,
						types.NamespacedName{Name: name, Namespace: testNs}, pod)).Should(Succeed())
					g.Expect(pod.UID).NotTo(BeEmpty())
					g.Expect(pod.UID).NotTo(Equal(oldUID))
					g.Expect(pod.DeletionTimestamp).To(BeNil())
				}
			}, timeout, interval).Should(Succeed(),
				"a Ready-at-this-generation latch must keep the trigger armed after Ready flips to False")
		})

		It("should not recreate a never-Ready generation with expired restart history (#409)", func() {
			rbgName := "test-expired-history-unarmed"
			roleName := defaultRoleName
			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).WithSize(2).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).
						WithBaseDelaySeconds(1).WithMaxDelaySeconds(2).Obj(),
				}).Obj()
			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())
			waitForPods(rbgName, roleName, 2)

			// Never report Ready, even briefly. A Running ordinary-container restart
			// is durable: unlike Failed, ordinary inactive-pod cleanup cannot consume it.
			pods := listRolePods(rbgName, roleName)
			original := getPodUIDs(pods)
			Expect(original).To(HaveLen(2))
			for i := range pods.Items {
				updatePodStatus(&pods.Items[i], func(pod *corev1.Pod) bool {
					testutil.SetPodRunningAndReady(pod)
					testutil.SetPodCondition(pod, corev1.PodReady, corev1.ConditionFalse)
					for j := range pod.Status.ContainerStatuses {
						pod.Status.ContainerStatuses[j].Ready = false
						pod.Status.ContainerStatuses[j].State.Running = &corev1.ContainerStateRunning{}
					}
					return false
				})
			}
			Eventually(func(g Gomega) {
				ri := getRoleInstance(rbgName, roleName)
				g.Expect(ri).NotTo(BeNil())
				g.Expect(ri.Status.ObservedGeneration).To(Equal(ri.Generation))
				g.Expect(ri.Status.CurrentRevision).NotTo(BeEmpty())
				g.Expect(ri.Status.CurrentRevision).To(Equal(ri.Status.UpdateRevision))
				g.Expect(ri.Status.LastReadyGeneration).To(BeNumerically("<", ri.Generation))
				g.Expect(ri.Status.Conditions).To(ContainElement(And(
					HaveField("Type", workloadsv1alpha2.RoleInstanceReady),
					HaveField("Status", corev1.ConditionFalse))))
			}, timeout, interval).Should(Succeed())

			ri := getRoleInstance(rbgName, roleName)
			riKey, riUID, generation := client.ObjectKeyFromObject(ri), ri.UID, ri.Generation
			oldRestart := metav1.NewTime(time.Now().Add(-11 * time.Minute).Truncate(time.Second))
			updateInstanceStatus(ri, func(ri *workloadsv1alpha2.RoleInstance) bool {
				ri.Status.RestartCount = 1
				ri.Status.LastRestartTime = &oldRestart
				return false
			})
			faultKey := client.ObjectKeyFromObject(&pods.Items[0])
			updatePodStatus(&pods.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.ContainerStatuses[0].RestartCount = 1
				return false
			})

			Consistently(func(g Gomega) {
				ri := &workloadsv1alpha2.RoleInstance{}
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, riKey, ri)).To(Succeed())
				g.Expect(ri.UID).To(Equal(riUID))
				g.Expect(ri.Generation).To(Equal(generation))
				g.Expect(ri.Status.ObservedGeneration).To(Equal(generation))
				g.Expect(ri.Status.CurrentRevision).To(Equal(ri.Status.UpdateRevision))
				g.Expect(ri.Status.LastReadyGeneration).To(BeNumerically("<", generation))
				g.Expect(ri.Status.RestartCount).To(Equal(int32(1)))
				g.Expect(ri.Status.LastRestartTime).NotTo(BeNil())
				g.Expect(ri.Status.LastRestartTime.Time).To(BeTemporally("==", oldRestart.Time))
				g.Expect(ri.Status.Conditions).To(ContainElement(And(
					HaveField("Type", workloadsv1alpha2.RoleInstanceReady),
					HaveField("Status", corev1.ConditionFalse))))
				for name, uid := range original {
					pod := &corev1.Pod{}
					g.Expect(testutil.K8sClient.Get(testutil.Ctx,
						types.NamespacedName{Namespace: testNs, Name: name}, pod)).To(Succeed())
					g.Expect(pod.UID).To(Equal(uid))
					g.Expect(pod.DeletionTimestamp).To(BeNil())
					g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning))
					if name == faultKey.Name {
						g.Expect(pod.Status.ContainerStatuses[0].RestartCount).To(Equal(int32(1)))
					}
				}
			}, 5*time.Second, interval).Should(Succeed(),
				"expired history must not arm a generation that has never been Ready")
		})

		It("should rebuild the whole instance when a member disappears during backoff (#542, #566)", func() {
			rbgName := "test-rank-rejoin-latch"
			roleName := defaultRoleName
			const rankRejoined corev1.PodConditionType = "test.rbg.io/rank-rejoined"
			role := wrappersv2.BuildLeaderWorkerRole(roleName).
				WithReplicas(1).WithSize(2).
				WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).
				WithBaseDelaySeconds(120).WithMaxDelaySeconds(120).Obj()
			role.LeaderWorkerPattern.Template.Spec.ReadinessGates = append(
				role.LeaderWorkerPattern.Template.Spec.ReadinessGates,
				corev1.PodReadinessGate{ConditionType: rankRejoined})
			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).
				WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())
			waitForPods(rbgName, roleName, 2)

			// envtest has no kubelet: emulate Running containers whose application
			// readiness gate remains closed until the replacement rank can rejoin.
			setRankReady := func(key client.ObjectKey, ready bool) {
				snapshot := &corev1.Pod{}
				Expect(testutil.K8sClient.Get(testutil.Ctx, key, snapshot)).Should(Succeed())
				updatePodStatus(snapshot, func(pod *corev1.Pod) bool {
					testutil.SetPodRunningAndReady(pod)
					status := corev1.ConditionTrue
					if !ready {
						status = corev1.ConditionFalse
					}
					// Mirror the gate into PodReady, as kubelet does when it
					// computes PodReady from readiness gates: the #542 deadlock
					// scenario needs the pod (and therefore the instance) to
					// report not Ready while the replacement rank cannot
					// rejoin. ContainersReady stays True; the gate is the
					// blocker. (SetPodRunningAndReady intentionally does not
					// derive PodReady from gates: see its doc comment.)
					testutil.SetPodCondition(pod, corev1.PodReady, status)
					testutil.SetPodCondition(pod, rankRejoined, status)
					for i := range pod.Status.ContainerStatuses {
						pod.Status.ContainerStatuses[i].State.Running = &corev1.ContainerStateRunning{}
					}
					return false
				})
			}
			pods := listRolePods(rbgName, roleName)
			for i := range pods.Items {
				setRankReady(client.ObjectKeyFromObject(&pods.Items[i]), true)
			}
			waitForRoleInstanceReady(rbgName, roleName)
			ri := getRoleInstance(rbgName, roleName)
			Expect(ri).NotTo(BeNil())
			Expect(ri.Status.LastReadyGeneration).To(Equal(ri.Generation))
			Expect(ri.Status.RestartCount).To(BeZero())
			riKey, riUID, generation := client.ObjectKeyFromObject(ri), ri.UID, ri.Generation
			original := getPodUIDs(pods)
			targetKey := client.ObjectKeyFromObject(&pods.Items[0])
			survivorKey := client.ObjectKeyFromObject(&pods.Items[1])

			// A pending backoff keeps the explicit fault from rebuilding the group at
			// once. envtest has no kubelet, so the deleted Pod object is gone before
			// the backoff expires and is usually never observed as Terminating. Its
			// slot is then simply missing, which must still count as member loss
			// (#562, #566): repairing only that member would leave the survivor
			// unable to accept the new rank.
			updateInstanceStatus(ri, func(ri *workloadsv1alpha2.RoleInstance) bool {
				ri.Status.RestartCount = 1
				now := metav1.Now()
				ri.Status.LastRestartTime = &now
				return false
			})
			setRankReady(survivorKey, false)
			targetUID := pods.Items[0].UID
			Expect(testutil.K8sClient.Delete(testutil.Ctx, &pods.Items[0],
				client.GracePeriodSeconds(0), client.Preconditions{UID: &targetUID})).To(Succeed())
			Consistently(func(g Gomega) {
				err := testutil.K8sClient.Get(testutil.Ctx, targetKey, &corev1.Pod{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the lost member must not be repaired on its own")
				survivor := &corev1.Pod{}
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, survivorKey, survivor)).To(Succeed())
				g.Expect(survivor.UID).To(Equal(original[survivorKey.Name]))
				g.Expect(survivor.DeletionTimestamp).To(BeNil())
				ri := &workloadsv1alpha2.RoleInstance{}
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, riKey, ri)).To(Succeed())
				g.Expect(ri.UID).To(Equal(riUID))
				g.Expect(ri.Generation).To(Equal(generation))
				g.Expect(ri.Status.LastReadyGeneration).To(Equal(generation))
				g.Expect(ri.Status.RestartCount).To(Equal(int32(1)))
				g.Expect(ri.Status.Conditions).NotTo(ContainElement(And(
					HaveField("Type", workloadsv1alpha2.RoleInstanceRestarting),
					HaveField("Status", corev1.ConditionTrue))))
			}, 3*time.Second, interval).Should(Succeed(), "the slot must stay empty while the backoff is pending")

			// Expire both backoff and the recent-restart bypass. Normalize the
			// synthetic counter to its stable-period reset value so the sole real
			// group restart below must increment it from 0 to 1. Do not touch the
			// spec, generation or readiness latch.
			oldRestart := metav1.NewTime(time.Now().Add(-11 * time.Minute).Truncate(time.Second))
			updateInstanceStatus(ri, func(ri *workloadsv1alpha2.RoleInstance) bool {
				ri.Status.RestartCount = 0
				ri.Status.LastRestartTime = &oldRestart
				return false
			})
			Eventually(func(g Gomega) {
				for name, oldUID := range original {
					pod := &corev1.Pod{}
					g.Expect(testutil.K8sClient.Get(testutil.Ctx,
						types.NamespacedName{Name: name, Namespace: testNs}, pod)).To(Succeed())
					g.Expect(pod.UID).NotTo(BeEmpty())
					g.Expect(pod.UID).NotTo(Equal(oldUID))
					g.Expect(pod.DeletionTimestamp).To(BeNil())
				}
				ri := getRoleInstance(rbgName, roleName)
				g.Expect(ri).NotTo(BeNil())
				g.Expect(ri.Status.RestartCount).To(Equal(int32(1)))
				g.Expect(ri.Status.LastRestartTime).NotTo(BeNil())
				g.Expect(ri.Status.LastRestartTime.After(oldRestart.Time)).To(BeTrue())
			}, timeout, interval).Should(Succeed(), "the expired backoff must rebuild the whole instance")

			rotated := getPodUIDs(listRolePods(rbgName, roleName))
			Expect(rotated).To(HaveLen(2))
			setRankReady(targetKey, true)
			setRankReady(survivorKey, true)
			waitForRoleInstanceReady(rbgName, roleName)
			Consistently(func(g Gomega) {
				g.Expect(getPodUIDs(listRolePods(rbgName, roleName))).To(Equal(rotated))
				ri := getRoleInstance(rbgName, roleName)
				g.Expect(ri).NotTo(BeNil())
				g.Expect(ri.UID).To(Equal(riUID))
				g.Expect(ri.Generation).To(Equal(generation))
				g.Expect(ri.Status.LastReadyGeneration).To(Equal(generation))
				g.Expect(ri.Status.RestartCount).To(Equal(int32(1)))
			}, 3*time.Second, interval).Should(Succeed(), "the member loss must cause exactly one group restart")
		})

		It("rebuilds the whole instance when a desired member is deleted", func() {
			rbgName := "test-member-deletion"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(2).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).
						WithBaseDelaySeconds(1).
						WithMaxDelaySeconds(2).
						Obj(),
				}).Obj()
			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 2)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			original := getPodUIDs(listRolePods(rbgName, roleName))
			Expect(original).Should(HaveLen(2))

			podList := listRolePods(rbgName, roleName)
			target := &podList.Items[0]
			targetKey := client.ObjectKeyFromObject(target)
			targetUID := target.UID

			// Hold the deletion so the controller observes the member as Terminating.
			// envtest has no kubelet, so without the finalizer the Pod object would be
			// gone before the next reconcile and this would be the #562 case instead.
			const holdFinalizer = "test.rbg.io/hold-member-deletion"
			DeferCleanup(func() {
				Expect(retry.RetryOnConflict(retry.DefaultBackoff, func() error {
					pod := &corev1.Pod{}
					if err := testutil.K8sClient.Get(testutil.Ctx, targetKey, pod); err != nil {
						return client.IgnoreNotFound(err)
					}
					pod.Finalizers = nil
					return testutil.K8sClient.Update(testutil.Ctx, pod)
				})).Should(Succeed())
			})
			Expect(retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				pod := &corev1.Pod{}
				if err := testutil.K8sClient.Get(testutil.Ctx, targetKey, pod); err != nil {
					return err
				}
				pod.Finalizers = append(pod.Finalizers, holdFinalizer)
				return testutil.K8sClient.Update(testutil.Ctx, pod)
			})).Should(Succeed())
			Expect(testutil.K8sClient.Delete(testutil.Ctx, target, client.Preconditions{UID: &targetUID})).Should(Succeed())

			// The Terminating member is member loss: the whole instance is rebuilt, so
			// the surviving member is deleted as well. Replacements are only created
			// once the whole pre-restart generation is gone (#582), so the survivor is
			// not replaced while the held member is still terminating.
			survivorName := podList.Items[1].Name

			Eventually(func(g Gomega) {
				g.Expect(getPodUIDs(listRolePods(rbgName, roleName))).NotTo(HaveKey(survivorName))
			}, timeout, interval).Should(Succeed(),
				"deleting one member must delete the surviving member too")

			Eventually(func() int32 {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return 0
				}
				return ri.Status.RestartCount
			}, timeout, interval).Should(Equal(int32(1)))

			Consistently(func(g Gomega) {
				g.Expect(getPodUIDs(listRolePods(rbgName, roleName))).NotTo(HaveKey(survivorName))
			}, 3*time.Second, interval).Should(Succeed(),
				"no replacement may be created while a pre-restart member is still terminating")

			// Release the held member; once the old generation is gone every member is
			// replaced.
			Expect(retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				pod := &corev1.Pod{}
				if err := testutil.K8sClient.Get(testutil.Ctx, targetKey, pod); err != nil {
					return client.IgnoreNotFound(err)
				}
				pod.Finalizers = nil
				return testutil.K8sClient.Update(testutil.Ctx, pod)
			})).Should(Succeed())

			Eventually(func() bool {
				current := getActivePods(listRolePods(rbgName, roleName))
				if len(current) < 2 {
					return false
				}
				for _, pod := range current {
					if original[pod.Name] == pod.UID {
						return false
					}
				}
				return true
			}, timeout, interval).Should(BeTrue(),
				"every member must end up replaced by a new Pod incarnation")
		})

		It("should not freeze rolling update when revision mismatch occurs during backoff", func() {
			// When shouldRecreateInstance returns false due to
			// CurrentRevision != UpdateRevision (rolling update in progress), the
			// slow path in checkRestartBackoff must skip the backoff and return 0.
			// Without the fix, the slow path computes backoff and returns a requeue,
			// freezing all scaling until the backoff expires.
			//
			// The RoleInstance controller only watches RoleInstance and Pod (not
			// RoleInstanceSet), so a spec change on the RBG doesn't directly trigger
			// a RoleInstance reconcile. Instead, we simulate the revision mismatch
			// by setting UpdateRevision in the RoleInstance status, which is what
			// the controller would observe after a real spec change propagates.
			rbgName := "test-backoff-rev-mismatch"
			roleName := defaultRoleName

			rbg := wrappersv2.BuildBasicRoleBasedGroup(rbgName, testNs).WithRoles(
				[]workloadsv1alpha2.RoleSpec{
					wrappersv2.BuildLeaderWorkerRole(roleName).
						WithReplicas(1).
						WithSize(1).
						WithRestartPolicy(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart).
						WithBaseDelaySeconds(120).
						WithMaxDelaySeconds(300).
						Obj(),
				}).Obj()

			Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).Should(Succeed())

			waitForPods(rbgName, roleName, 1)
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// --- First crash: no backoff (RestartCount=0) ---
			podList := listRolePods(rbgName, roleName)
			firstUID := podList.Items[0].UID
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Wait for first recreation
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				active := getActivePods(podList)
				for _, p := range active {
					if p.UID == firstUID {
						return false
					}
				}
				return len(active) >= 1
			}, timeout, interval).Should(BeTrue())

			// Recover
			makePodsReady(rbgName, roleName)
			waitForRoleInstanceReady(rbgName, roleName)

			// Verify RestartCount=1
			Eventually(func() int32 {
				ri := getRoleInstance(rbgName, roleName)
				if ri == nil {
					return 0
				}
				return ri.Status.RestartCount
			}, timeout, interval).Should(Equal(int32(1)))

			// --- Second crash: backoff should be active (120s delay) ---
			podList = listRolePods(rbgName, roleName)
			secondUID := podList.Items[0].UID
			updatePodStatus(&podList.Items[0], func(pod *corev1.Pod) bool {
				pod.Status.Phase = corev1.PodFailed
				return false
			})

			// Verify backoff is active: pod should NOT be recreated for 5s
			Consistently(func() bool {
				podList := listRolePods(rbgName, roleName)
				for i := range podList.Items {
					if podList.Items[i].UID == secondUID {
						return true
					}
				}
				return false
			}, 5*time.Second, interval).Should(BeTrue(),
				"pod should NOT be recreated during backoff window")

			// Simulate a revision mismatch by setting UpdateRevision to a different
			// value. This triggers a reconcile where shouldRecreateInstance returns
			// false (CurrentRevision != UpdateRevision). The slow path must skip
			// the backoff (return 0) to allow replacement pod creation.
			ri := getRoleInstance(rbgName, roleName)
			Expect(ri).NotTo(BeNil())
			updateInstanceStatus(ri, func(ri *workloadsv1alpha2.RoleInstance) bool {
				ri.Status.UpdateRevision = "fake-revision-during-backoff"
				return false
			})

			// With the fix: slow path detects revision mismatch → returns 0
			// → the controller acts on the failed pod and deletes it.
			// Without the fix: slow path computes backoff (120s) → returns requeue
			// → all scaling frozen, the failed pod is still there after 30s.
			//
			// The simulated mismatch lasts a single reconcile: the controller
			// recomputes UpdateRevision from the live revision right away. Once the
			// revisions agree again the instance is back at a Ready generation with
			// an empty member slot, which is member loss (#566) and waits for the
			// pending backoff like any other fault. So only the deletion is the
			// signal here, not a replacement Pod in that slot.
			Eventually(func() bool {
				podList := listRolePods(rbgName, roleName)
				for i := range podList.Items {
					if podList.Items[i].UID == secondUID && podList.Items[i].DeletionTimestamp == nil {
						return false
					}
				}
				return true
			}, 30*time.Second, interval).Should(BeTrue(),
				"the failed pod should be handled when revision mismatch overrides backoff")
		})
	})
})
