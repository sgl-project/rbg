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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

var _ = DescribeTable("OrderScheduled waits for bindings from the current batch", func(pattern constants.InstancePatternType) {
	const timeout, interval = 30 * time.Second, 100 * time.Millisecond
	ctx, c := testutil.Ctx, testutil.K8sClient
	ns := testutil.CreateNamespace(fmt.Sprintf("test-scheduled-%d", time.Now().UnixNano())).Name
	DeferCleanup(testutil.DeleteNamespace, ns)
	role := wrappersv2.BuildLeaderWorkerRole("worker").WithReplicas(4).WithSize(4).Obj()
	role.Annotations = map[string]string{constants.RoleInstancePatternKey: string(pattern)}
	peer := wrappersv2.BuildStandaloneRole("peer").WithReplicas(4).Obj()
	rbg := wrappersv2.BuildBasicRoleBasedGroup("batch", ns).WithRoles([]workloadsv1alpha2.RoleSpec{role, peer}).Obj()
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: rbg.Name, Namespace: ns},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
			Name: "scale", Roles: []string{role.Name, peer.Name},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
				MaxSkew: ptr.To(intstr.FromString("50%")), Progression: workloadsv1alpha2.OrderScheduledProgression,
			}},
		}}},
	}
	Expect(c.Create(ctx, policy)).To(Succeed())
	cache := testutil.TestMgr.GetCache()
	Eventually(func() error {
		return cache.Get(ctx, client.ObjectKeyFromObject(policy), &workloadsv1alpha2.CoordinatedPolicy{})
	}, timeout, interval).Should(Succeed())
	Expect(c.Create(ctx, rbg)).To(Succeed())

	checkProgress := func(g Gomega, target *workloadsv1alpha2.RoleSpec, expected, scheduled int64) *workloadsv1alpha2.RoleInstanceSet {
		key := client.ObjectKey{Namespace: ns, Name: rbg.GetWorkloadName(target)}
		set := &workloadsv1alpha2.RoleInstanceSet{}
		g.Expect(c.Get(ctx, key, set)).To(Succeed())
		g.Expect(set.Status.ObservedGeneration).To(Equal(set.Generation))
		progress := set.Status.SchedulingProgress
		g.Expect(progress).NotTo(BeNil())
		g.Expect(progress.ExpectedPods).To(Equal(expected))
		g.Expect(progress.ScheduledPods).To(Equal(scheduled))
		return set
	}
	listPods := func(g Gomega, name string, count int) []corev1.Pod {
		labels := client.MatchingLabels{constants.GroupNameLabelKey: rbg.Name, constants.RoleNameLabelKey: name}
		pods := &corev1.PodList{}
		g.Expect(c.List(ctx, pods, client.InNamespace(ns), labels)).To(Succeed())
		g.Expect(pods.Items).To(HaveLen(count))
		return pods.Items
	}
	var pods, peers []corev1.Pod
	var firstBatch, revision string
	Eventually(func(g Gomega) {
		set := checkProgress(g, &role, 8, 0)
		g.Expect(set.Spec.Replicas).To(HaveValue(Equal(int32(2))))
		g.Expect(set.Status.Replicas).To(Equal(int32(2)))
		firstBatch, revision = set.Status.SchedulingProgress.BatchID, set.Status.UpdateRevision
		g.Expect(firstBatch).NotTo(BeEmpty())
		g.Expect(revision).NotTo(BeEmpty())
		pods = listPods(g, role.Name, 8)
		peers = listPods(g, peer.Name, 2)
	}, timeout, interval).Should(Succeed())
	bind := func(pod *corev1.Pod) {
		Expect(c.SubResource("binding").Create(ctx, pod, &corev1.Binding{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: pod.Name, UID: pod.UID},
			Target:     corev1.ObjectReference{Kind: "Node", Name: "node-a"},
		})).To(Succeed())
	}
	for i := range peers {
		bind(&peers[i])
	}
	for i := range pods[:7] {
		bind(&pods[i])
	}
	Eventually(func(g Gomega) {
		checkProgress(g, &peer, 2, 2)
		checkProgress(g, &role, 8, 7)
	}, timeout, interval).Should(Succeed())

	By("adding a bound Pod from an older RoleInstance with the same labels as the pending Pod")
	owner := metav1.GetControllerOf(&pods[7])
	Expect(owner).NotTo(BeNil())
	owner.UID = "previous-instance"
	extra := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: "outside-batch", Labels: pods[7].Labels,
			OwnerReferences: []metav1.OwnerReference{*owner},
		},
		Spec: wrappersv2.BuildBasicPodTemplateSpec().Spec,
	}
	extra.Spec.NodeName = "node-a"
	Expect(c.Create(ctx, extra)).To(Succeed())
	Eventually(func() error {
		return cache.Get(ctx, client.ObjectKeyFromObject(extra), &corev1.Pod{})
	}, timeout, interval).Should(Succeed())
	// Force an RBG reconcile even if the unrelated Pod triggers no controller.
	before := rbg.DeepCopy()
	rbg.Annotations = map[string]string{"test": "check-batch"}
	Expect(c.Patch(ctx, rbg, client.MergeFrom(before))).To(Succeed())
	Consistently(func(g Gomega) {
		g.Expect(checkProgress(g, &role, 8, 7).Spec.Replicas).To(HaveValue(Equal(int32(2))))
		g.Expect(checkProgress(g, &peer, 2, 2).Spec.Replicas).To(HaveValue(Equal(int32(2))))
	}, 2*time.Second, interval).Should(Succeed())

	By("binding the final Pod without making any Pod ready")
	bind(&pods[7])
	Eventually(func(g Gomega) {
		g.Expect(checkProgress(g, &peer, 4, 2).Spec.Replicas).To(HaveValue(Equal(int32(4))))
		set := checkProgress(g, &role, 16, 8)
		g.Expect(set.Spec.Replicas).To(HaveValue(Equal(int32(4))))
		g.Expect(set.Status.SchedulingProgress.BatchID).NotTo(Equal(firstBatch))
		g.Expect(set.Status.UpdateRevision).To(Equal(revision))
		g.Expect(set.Status.ReadyReplicas).To(BeZero())
	}, timeout, interval).Should(Succeed())
}, Entry("Stateful", constants.StatefulPattern), Entry("Stateless", constants.StatelessPattern))
