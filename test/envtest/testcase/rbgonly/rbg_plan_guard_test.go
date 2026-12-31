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

package rbgonly

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

// A coordinated plan is derived from the children the group reads, and written back to them
// afterwards. Another writer can change a child in that window. The write-time preconditions
// alone do not cover it: they compare against the read the writer makes itself, which already
// sees the new child, so the plan would be applied to a child whose counts it never saw.
//
// The ordering is forced rather than raced. The plan is built from a read of the child, the
// partition is then injected the way another writer would, and only then is the plan written
// through the real writer against the real API server. The injected partition must survive,
// and the group's own next reconcile must hold the child instead of writing a partition it
// cannot parse.
var _ = Describe("Coordinated rollout plan guard", func() {
	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-plan-guard-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	// One replica per role is the case that used to drop the guard: the plan's step and the
	// floor are both zero, so the partition carries no information, but the write still lands
	// on the child the plan classified.
	for _, replicas := range []int32{2, 1} {
		It(fmt.Sprintf("refuses a plan derived from a child that changed before the write (%d replica(s) per role)", replicas), func() {
			runPlanGuardSpec(testNs, replicas)
		})
	}
})

func runPlanGuardSpec(testNs string, replicas int32) {
	const (
		timeout  = 60 * time.Second
		interval = 250 * time.Millisecond
	)
	name := "plan-guard"
	podTemplate := func() *corev1.PodTemplateSpec {
		return &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "nginx", Image: "nginx:1.0"}},
			},
		}
	}
	role := func(roleName string) workloadsv1alpha2.RoleSpec {
		return workloadsv1alpha2.RoleSpec{
			Name:     roleName,
			Replicas: ptr.To[int32](replicas),
			// The hold is written only for the stateless instance pattern.
			Annotations: map[string]string{
				constants.RoleInstancePatternKey: string(constants.StatelessPattern),
			},
			RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
				Type: workloadsv1alpha2.RollingUpdateStrategyType,
				RollingUpdate: &workloadsv1alpha2.RollingUpdate{
					Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
					MaxUnavailable: ptr.To(intstr.FromInt32(0)),
					MaxSurge:       ptr.To(intstr.FromInt32(1)),
				},
			},
			Pattern: workloadsv1alpha2.Pattern{
				StandalonePattern: &workloadsv1alpha2.StandalonePattern{
					TemplateSource: workloadsv1alpha2.TemplateSource{Template: podTemplate()},
				},
			},
		}
	}

	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNs},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{role("role-a"), role("role-b")},
		},
	}
	// A rule paces a rollout only when it covers more than one role and carries a maxSkew.
	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNs},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{
			Policies: []workloadsv1alpha2.CoordinatedPolicyRule{
				{
					Name:  "coordinated-update",
					Roles: []string{"role-a", "role-b"},
					Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
							MaxSkew: ptr.To(intstr.FromInt32(1)),
						},
					},
				},
			},
		},
	}
	Expect(testutil.K8sClient.Create(testutil.Ctx, policy)).To(Succeed())
	Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).To(Succeed())

	childKey := types.NamespacedName{Namespace: testNs, Name: rbg.GetWorkloadName(&rbg.Spec.Roles[0])}
	child := &workloadsv1alpha2.RoleInstanceSet{}
	Eventually(func() error {
		return testutil.K8sClient.Get(testutil.Ctx, childKey, child)
	}, timeout, interval).Should(Succeed(), "the group must create the child set")

	// The observation the plan is derived from.
	basis := reconciler.RolloutPlanBasis{UID: child.UID, Generation: child.Generation}
	revisionKey := child.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, "role-a")]
	Expect(revisionKey).NotTo(BeEmpty())

	By("injecting a partition the group did not write")
	Eventually(func() error {
		live := &workloadsv1alpha2.RoleInstanceSet{}
		if err := testutil.K8sClient.Get(testutil.Ctx, childKey, live); err != nil {
			return err
		}
		live.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromString("2"))
		return testutil.K8sClient.Update(testutil.Ctx, live)
	}, timeout, interval).Should(Succeed())

	// The plan the group would write at the observed generation, written through the real
	// writer. It must be refused: the child it describes is not the child there any more.
	// The writer builds the child's owner reference from the group it is given.
	rbg.APIVersion, rbg.Kind = workloadsv1alpha2.GroupVersion.String(), "RoleBasedGroup"
	writer := reconciler.NewRoleInstanceSetReconciler(scheme.Scheme, testutil.K8sClient)
	// The group may be writing the same child at the same moment, so a conflicting write is
	// retried until the writer reaches its decision. What the property is about is the
	// decision, not the race for the write.
	var writeErr error
	Eventually(func() error {
		writeErr = writer.ReconcilerFromPlan(testutil.Ctx, rbg, &rbg.Spec.Roles[0],
			&workloadsv1alpha2.RollingUpdate{Partition: ptr.To(intstr.FromInt32(0))}, revisionKey, basis)
		if apierrors.IsConflict(writeErr) {
			return fmt.Errorf("a concurrent write conflicted, retrying: %v", writeErr)
		}
		return nil
	}, timeout, interval).Should(Succeed(), "the guarded write must reach a decision")

	// The property: a plan derived from an older child must not replace the partition
	// another writer stored.
	live := &workloadsv1alpha2.RoleInstanceSet{}
	Expect(testutil.K8sClient.Get(testutil.Ctx, childKey, live)).To(Succeed())
	Expect(live.Spec.UpdateStrategy.Partition).NotTo(BeNil())
	Expect(live.Spec.UpdateStrategy.Partition.String()).To(Equal("2"),
		"the stale plan overwrote the injected partition")
	Expect(reconciler.IsStaleRolloutPlan(writeErr)).To(BeTrue(),
		"the writer must refuse a plan derived from another child, got %v", writeErr)
	Expect(live.Generation).To(BeNumerically(">", basis.Generation),
		"the injection must be a spec change, which is what makes the plan stale")

	// The group's own reconcile observes the same child. It has no count it can trust and
	// must hold the child rather than write a partition it would have to guess.
	Eventually(func() error {
		held := &workloadsv1alpha2.RoleInstanceSet{}
		if err := testutil.K8sClient.Get(testutil.Ctx, childKey, held); err != nil {
			return err
		}
		if !held.Spec.UpdateStrategy.Paused {
			return fmt.Errorf("the group has not held the child")
		}
		return nil
	}, timeout, interval).Should(Succeed(), "the group must hold the unobserved stateless child")
}
