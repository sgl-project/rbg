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
	v1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	v2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

var _ = DescribeTable("[restart-budget-status] propagates exhaustion and explicit recovery",
	func(pattern constants.InstancePatternType) {
		ctx, cli := testutil.Ctx, testutil.K8sClient
		ns := fmt.Sprintf("budget-status-%d", time.Now().UnixNano())
		testutil.CreateNamespace(ns)
		DeferCleanup(func() { testutil.DeleteNamespace(ns) })

		role := budgetStatusRole("worker", pattern)
		group := &v2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "group", Namespace: ns}, Spec: v2.RoleBasedGroupSpec{Roles: []v2.RoleSpec{role}}}
		Expect(cli.Create(ctx, group)).To(Succeed())
		groupKey := client.ObjectKeyFromObject(group)
		setKey := client.ObjectKey{Namespace: ns, Name: group.GetWorkloadName(&role)}
		var target v2.RoleInstance
		var members []v1.Pod
		Eventually(func(g Gomega) {
			var instances v2.RoleInstanceList
			g.Expect(cli.List(ctx, &instances, client.InNamespace(ns))).To(Succeed())
			g.Expect(instances.Items).To(HaveLen(1))
			target = instances.Items[0]
			g.Expect(target.Status.ObservedGeneration).To(Equal(target.Generation))
			g.Expect(target.Status.CurrentRevision).To(Equal(target.Status.UpdateRevision))
			var pods v1.PodList
			g.Expect(cli.List(ctx, &pods, client.InNamespace(ns))).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(2))
			members = pods.Items
		}, timeout, interval).Should(Succeed())

		held := members[0].DeepCopy()
		const hold = "test.rbg.io/hold-recovery"
		before := held.DeepCopy()
		controllerutil.AddFinalizer(held, hold)
		Expect(cli.Patch(ctx, held, client.MergeFrom(before))).To(Succeed())
		Expect(testutil.UpdatePodStatusOnConflict(ctx, held, func(pod *v1.Pod) bool {
			pod.Status.Phase = v1.PodFailed
			return false
		})).To(Succeed())

		set := &v2.RoleInstanceSet{}
		checkParents := func(g Gomega, want v1.ConditionStatus) {
			g.Expect(cli.Get(ctx, setKey, set)).To(Succeed())
			g.Expect(set.Status.Conditions).To(ContainElement(And(
				HaveField("Type", v2.RoleInstanceSetDegraded), HaveField("Status", want), HaveField("ObservedGeneration", set.Generation))))
			g.Expect(cli.Get(ctx, groupKey, group)).To(Succeed())
			condition := apimeta.FindStatusCondition(group.Status.Conditions, string(v2.RoleBasedGroupDegraded))
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionStatus(want)))
			g.Expect(condition.ObservedGeneration).To(Equal(group.Generation))
		}
		key := client.ObjectKeyFromObject(&target)
		live := &v2.RoleInstance{}
		Eventually(func(g Gomega) {
			checkParents(g, v1.ConditionTrue)
			g.Expect(cli.Get(ctx, key, live)).To(Succeed())
			g.Expect(live.Status.Conditions).To(ContainElement(And(HaveField("Type", v2.RoleInstanceProgressing),
				HaveField("Status", v1.ConditionTrue), HaveField("Reason", constants.ProgressingReasonGroupRestartBudgetExceeded))))
			g.Expect(set.Status.Conditions).To(ContainElement(And(HaveField("Type", v2.RoleInstanceSetProgressing),
				HaveField("Reason", constants.ProgressingReasonRestartBudgetExceeded))))
			progress := apimeta.FindStatusCondition(group.Status.Conditions, string(v2.RoleBasedGroupProgressing))
			g.Expect(progress).NotTo(BeNil())
			g.Expect(progress.Reason).To(Equal(constants.ProgressingReasonRestartBudgetExceeded))
		}, timeout, interval).Should(Succeed())
		Expect(cli.Patch(ctx, live, client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(
			`{"metadata":{"annotations":{%q:"true"}}}`, constants.RoleInstanceRecoverAnnotationKey))))).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(held), held)).To(Succeed())
			g.Expect(held.DeletionTimestamp).NotTo(BeNil())
			g.Expect(held.Finalizers).To(ConsistOf(hold))
			g.Expect(cli.Get(ctx, key, live)).To(Succeed())
			g.Expect(live.Status.RestartBudgetExhausted).To(BeTrue())
			checkParents(g, v1.ConditionTrue)
		}, timeout, interval).Should(Succeed())
		before = held.DeepCopy()
		controllerutil.RemoveFinalizer(held, hold)
		Expect(cli.Patch(ctx, held, client.MergeFrom(before))).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(cli.Get(ctx, key, live)).To(Succeed())
			g.Expect(live.UID).To(Equal(target.UID))
			g.Expect(live.Status.RestartBudgetExhausted).To(BeFalse())
			g.Expect(live.Status.Conditions).NotTo(ContainElement(And(HaveField("Type", v2.RoleInstanceDegraded), HaveField("Status", v1.ConditionTrue))))
			g.Expect(live.Annotations).NotTo(HaveKey(constants.RoleInstanceRecoverAnnotationKey))
			for _, old := range members {
				var replacement v1.Pod
				g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(&old), &replacement)).To(Succeed())
				g.Expect(replacement.UID).NotTo(Equal(old.UID))
			}
			checkParents(g, v1.ConditionFalse)
		}, timeout, interval).Should(Succeed())

		Eventually(func(g Gomega) {
			var events v1.EventList
			g.Expect(cli.List(ctx, &events, client.InNamespace(ns))).To(Succeed())
			warnings := map[types.UID]int32{}
			for _, event := range events.Items {
				if event.Type == v1.EventTypeWarning && event.Reason == constants.ProgressingReasonGroupRestartBudgetExceeded {
					warnings[event.InvolvedObject.UID] += event.Count
				}
			}
			g.Expect(warnings).To(Equal(map[types.UID]int32{target.UID: 1, set.UID: 1, group.UID: 1}))
		}, timeout, interval).Should(Succeed())
	},
	Entry("stateful", constants.StatefulPattern),
	Entry("stateless", constants.StatelessPattern),
)

func budgetStatusRole(name string, pattern constants.InstancePatternType) v2.RoleSpec {
	role := v2.RoleSpec{Name: name, Replicas: ptr.To[int32](1),
		Annotations: map[string]string{constants.RoleInstancePatternKey: string(pattern)}}
	role.LeaderWorkerPattern = &v2.LeaderWorkerPattern{
		Size: ptr.To[int32](2),
		RestartPolicyConfig: &v2.RestartPolicyConfig{
			Type: v2.RecreateRoleInstanceOnPodRestart, ActivateAfter: v2.RestartPolicyActivateAfterCreated, MaxGroupRestarts: ptr.To[int32](0),
		},
		TemplateSource: v2.TemplateSource{Template: &v1.PodTemplateSpec{Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main", Image: "nginx"}}}}},
	}
	return role
}

var _ = It("[restart-budget-status] exposes a peer rollout and a Pod quota blocker while a role is exhausted", func() {
	ctx, cli := testutil.Ctx, testutil.K8sClient
	ns := fmt.Sprintf("budget-peers-%d", time.Now().UnixNano())
	testutil.CreateNamespace(ns)
	DeferCleanup(func() { testutil.DeleteNamespace(ns) })
	worker := budgetStatusRole("worker", constants.StatefulPattern)
	peer := budgetStatusRole("peer", constants.StatefulPattern)
	group := &v2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "group", Namespace: ns}, Spec: v2.RoleBasedGroupSpec{Roles: []v2.RoleSpec{worker, peer}}}
	Expect(cli.Create(ctx, group)).To(Succeed())
	groupKey := client.ObjectKeyFromObject(group)
	var workerPod v1.Pod
	Eventually(func(g Gomega) {
		var pods v1.PodList
		g.Expect(cli.List(ctx, &pods, client.InNamespace(ns))).To(Succeed())
		g.Expect(pods.Items).To(HaveLen(4))
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.Labels[constants.RoleNameLabelKey] == worker.Name {
				workerPod = *pod.DeepCopy()
			}
			if pod.Status.Phase != v1.PodRunning {
				g.Expect(testutil.UpdatePodStatusOnConflict(ctx, pod, func(p *v1.Pod) bool {
					testutil.SetPodRunningAndReady(p)
					return false
				})).To(Succeed())
			}
		}
		g.Expect(cli.Get(ctx, groupKey, group)).To(Succeed())
		g.Expect(apimeta.IsStatusConditionTrue(group.Status.Conditions, string(v2.RoleBasedGroupReady))).To(BeTrue())
	}, timeout, interval).Should(Succeed())
	Expect(testutil.UpdatePodStatusOnConflict(ctx, &workerPod, func(p *v1.Pod) bool {
		p.Status.Phase = v1.PodFailed
		return false
	})).To(Succeed())

	expectGroup := func(reason, affectedRole string) {
		Eventually(func(g Gomega) {
			g.Expect(cli.Get(ctx, groupKey, group)).To(Succeed())
			g.Expect(apimeta.IsStatusConditionTrue(group.Status.Conditions, string(v2.RoleBasedGroupDegraded))).To(BeTrue())
			progress := apimeta.FindStatusCondition(group.Status.Conditions, string(v2.RoleBasedGroupProgressing))
			g.Expect(progress).NotTo(BeNil())
			g.Expect(progress.Reason).To(Equal(reason))
			g.Expect(progress.Message).To(ContainSubstring(affectedRole))
		}, timeout, interval).Should(Succeed())
	}
	expectGroup(constants.ProgressingReasonRestartBudgetExceeded, worker.Name)
	base := group.DeepCopy()
	group.Spec.Roles[1].LeaderWorkerPattern.Template.Spec.Containers[0].Image = "nginx:2"
	Expect(cli.Patch(ctx, group, client.MergeFrom(base))).To(Succeed())
	expectGroup(constants.ProgressingReasonRoleInstanceSetUpdated, peer.Name)

	// Envtest runs quota admission without the quota controller that initializes status.
	limit := v1.ResourceList{v1.ResourcePods: resource.MustParse("0")}
	quota := &v1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "pods", Namespace: ns}, Spec: v1.ResourceQuotaSpec{Hard: limit}}
	Expect(cli.Create(ctx, quota)).To(Succeed())
	quota.Status = v1.ResourceQuotaStatus{Hard: limit, Used: limit}
	Expect(cli.Status().Update(ctx, quota)).To(Succeed())
	base = group.DeepCopy()
	group.Spec.Roles[1].Replicas = ptr.To[int32](2)
	Expect(cli.Patch(ctx, group, client.MergeFrom(base))).To(Succeed())
	expectGroup(constants.ProgressingReasonWaitingForQuota, peer.Name)
	Eventually(func(g Gomega) {
		var instances v2.RoleInstanceList
		g.Expect(cli.List(ctx, &instances, client.InNamespace(ns), client.MatchingLabels{constants.RoleNameLabelKey: peer.Name})).To(Succeed())
		g.Expect(instances.Items).To(ContainElement(HaveField("Status.Conditions", ContainElement(And(
			HaveField("Type", v2.RoleInstanceProgressing), HaveField("Reason", v2.ReasonPodCreateQuotaExceeded))))))
	}, timeout, interval).Should(Succeed())

	base = group.DeepCopy()
	group.Spec.Roles[0].Replicas = ptr.To[int32](0)
	Expect(cli.Patch(ctx, group, client.MergeFrom(base))).To(Succeed())
	Eventually(func(g Gomega) {
		var instances v2.RoleInstanceList
		g.Expect(cli.List(ctx, &instances, client.InNamespace(ns), client.MatchingLabels{constants.RoleNameLabelKey: worker.Name})).To(Succeed())
		g.Expect(instances.Items).To(BeEmpty())
		set := &v2.RoleInstanceSet{}
		g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: ns, Name: group.GetWorkloadName(&worker)}, set)).To(Succeed())
		g.Expect(set.Status.Conditions).To(ContainElement(And(HaveField("Type", v2.RoleInstanceSetDegraded), HaveField("Status", v1.ConditionFalse))))
		g.Expect(cli.Get(ctx, groupKey, group)).To(Succeed())
		g.Expect(apimeta.IsStatusConditionFalse(group.Status.Conditions, string(v2.RoleBasedGroupDegraded))).To(BeTrue())
	}, timeout, interval).Should(Succeed())
})

var _ = DescribeTable("[restart-budget-status] clears exhaustion after a Pod template change", func(pattern constants.InstancePatternType) {
	ctx, cli := testutil.Ctx, testutil.K8sClient
	ns := fmt.Sprintf("budget-template-%d", time.Now().UnixNano())
	testutil.CreateNamespace(ns)
	DeferCleanup(func() { testutil.DeleteNamespace(ns) })
	role := budgetStatusRole("worker", pattern)
	role.RolloutStrategy = &v2.RolloutStrategy{Type: v2.RollingUpdateStrategyType, RollingUpdate: &v2.RollingUpdate{
		Type: v2.RecreatePodUpdateStrategyType, MaxSurge: ptr.To(intstr.FromInt32(0)), MaxUnavailable: ptr.To(intstr.FromInt32(1)),
	}}
	group := &v2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "group", Namespace: ns}, Spec: v2.RoleBasedGroupSpec{Roles: []v2.RoleSpec{role}}}
	Expect(cli.Create(ctx, group)).To(Succeed())
	var pods v1.PodList
	Eventually(func(g Gomega) {
		g.Expect(cli.List(ctx, &pods, client.InNamespace(ns))).To(Succeed())
		g.Expect(pods.Items).To(HaveLen(2))
	}, timeout, interval).Should(Succeed())
	Expect(testutil.UpdatePodStatusOnConflict(ctx, &pods.Items[0], func(p *v1.Pod) bool {
		p.Status.Phase = v1.PodFailed
		return false
	})).To(Succeed())
	groupKey := client.ObjectKeyFromObject(group)
	setKey := client.ObjectKey{Namespace: ns, Name: group.GetWorkloadName(&role)}
	var exhausted v2.RoleInstance
	Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, groupKey, group)).To(Succeed())
		var instances v2.RoleInstanceList
		g.Expect(cli.List(ctx, &instances, client.InNamespace(ns))).To(Succeed())
		g.Expect(instances.Items).To(HaveLen(1))
		exhausted = instances.Items[0]
		g.Expect(exhausted.Status.RestartBudgetExhausted).To(BeTrue())
		g.Expect(exhausted.Status.GroupRestartRevision).NotTo(BeEmpty())
		set := &v2.RoleInstanceSet{}
		g.Expect(cli.Get(ctx, setKey, set)).To(Succeed())
		g.Expect(set.Status.Conditions).To(ContainElement(And(HaveField("Type", v2.RoleInstanceSetDegraded), HaveField("Status", v1.ConditionTrue))))
		g.Expect(apimeta.IsStatusConditionTrue(group.Status.Conditions, string(v2.RoleBasedGroupDegraded))).To(BeTrue())
	}, timeout, interval).Should(Succeed())
	base := group.DeepCopy()
	group.Spec.Roles[0].LeaderWorkerPattern.Template.Spec.Containers[0].Image = "nginx:2"
	Expect(cli.Patch(ctx, group, client.MergeFrom(base))).To(Succeed())
	Eventually(func(g Gomega) {
		var instances v2.RoleInstanceList
		g.Expect(cli.List(ctx, &instances, client.InNamespace(ns))).To(Succeed())
		g.Expect(instances.Items).To(HaveLen(1))
		instance := &instances.Items[0]
		g.Expect(instance.UID).To(Equal(exhausted.UID))
		g.Expect(instance.Status.GroupRestartRevision).NotTo(BeEmpty())
		g.Expect(instance.Status.GroupRestartRevision).NotTo(Equal(exhausted.Status.GroupRestartRevision))
		g.Expect(instance.Status.GroupRestartCount).To(BeZero())
		g.Expect(instance.Status.RestartBudgetExhausted).To(BeFalse())
		g.Expect(instance.Status.Conditions).NotTo(ContainElement(And(HaveField("Type", v2.RoleInstanceDegraded), HaveField("Status", v1.ConditionTrue))))
		g.Expect(instance.Spec.Components[0].Template.Spec.Containers[0].Image).To(Equal("nginx:2"))
		set := &v2.RoleInstanceSet{}
		for _, old := range pods.Items {
			var replacement v1.Pod
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(&old), &replacement)).To(Succeed())
			g.Expect(replacement.UID).NotTo(Equal(old.UID))
			g.Expect(replacement.Spec.Containers[0].Image).To(Equal("nginx:2"))
			if !testutil.ShouldSkipPodStatusUpdate(&replacement) {
				g.Expect(testutil.UpdatePodStatusOnConflict(ctx, &replacement, func(p *v1.Pod) bool {
					if testutil.ShouldSkipPodStatusUpdate(p) {
						return true
					}
					testutil.SetPodRunningAndReady(p)
					return false
				})).To(Succeed())
			}
		}
		g.Expect(instance.Status.Conditions).To(ContainElement(And(HaveField("Type", v2.RoleInstanceReady), HaveField("Status", v1.ConditionTrue))))
		g.Expect(cli.Get(ctx, setKey, set)).To(Succeed())
		g.Expect(set.Status.Conditions).To(ContainElement(And(HaveField("Type", v2.RoleInstanceSetDegraded), HaveField("Status", v1.ConditionFalse), HaveField("ObservedGeneration", set.Generation))))
		g.Expect(cli.Get(ctx, groupKey, group)).To(Succeed())
		degraded := apimeta.FindStatusCondition(group.Status.Conditions, string(v2.RoleBasedGroupDegraded))
		g.Expect(degraded).NotTo(BeNil())
		g.Expect(degraded.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(degraded.ObservedGeneration).To(Equal(group.Generation))
	}, timeout, interval).Should(Succeed())
}, Entry("stateful", constants.StatefulPattern), Entry("stateless", constants.StatelessPattern))
