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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	coreapplyv1 "k8s.io/client-go/applyconfigurations/core/v1"
	metaapplyv1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// envtest runs no garbage collector, so these cases delete a Service by hand
// where a cluster would remove it after its owner is gone.
var _ = Describe("RoleBasedGroup headless Service ownership", func() {
	const (
		timeout  = time.Second * 30
		interval = time.Millisecond * 250
	)

	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-svc-owner-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	newRBG := func(name string) *workloadsv1alpha2.RoleBasedGroup {
		return wrappersv2.BuildBasicRoleBasedGroup(name, testNs).
			WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").WithReplicas(0).Obj()}).Obj()
	}

	getSet := func(rbg *workloadsv1alpha2.RoleBasedGroup) *workloadsv1alpha2.RoleInstanceSet {
		set := &workloadsv1alpha2.RoleInstanceSet{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{
				Namespace: testNs, Name: rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
			}, set)
		}, timeout, interval).Should(Succeed())
		return set
	}

	expectControlledBy := func(svcKey types.NamespacedName, set *workloadsv1alpha2.RoleInstanceSet) {
		Eventually(func(g Gomega) {
			svc := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
			g.Expect(svc.OwnerReferences).To(HaveLen(1))
			g.Expect(metav1.IsControlledBy(svc, set)).To(BeTrue())
			g.Expect(svc.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))
		}, timeout, interval).Should(Succeed())
	}

	// foreignStatefulSet donates an owner UID that is neither the RBG nor its
	// RoleInstanceSet. It carries no group label or RBG owner reference, so no
	// controller touches it.
	foreignStatefulSet := func(name string) *appsv1.StatefulSet {
		labels := map[string]string{"app": name}
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNs},
			Spec: appsv1.StatefulSetSpec{
				Replicas: ptr.To[int32](0),
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, sts)).To(Succeed())
		return sts
	}

	It("creates the headless Service with the RoleInstanceSet as controller owner", func() {
		rbg := newRBG("svc-owner-create")
		Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).To(Succeed())
		set := getSet(rbg)
		svcKey := types.NamespacedName{Namespace: testNs, Name: rbg.GetServiceName(&rbg.Spec.Roles[0])}
		expectControlledBy(svcKey, set)

		// Deleting the Service (as garbage collection would) brings it back.
		svc := &corev1.Service{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
		oldUID := svc.UID
		Expect(testutil.K8sClient.Delete(testutil.Ctx, svc)).To(Succeed())
		Eventually(func(g Gomega) {
			current := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, current)).To(Succeed())
			g.Expect(current.UID).NotTo(Equal(oldUID))
		}, timeout, interval).Should(Succeed())
		expectControlledBy(svcKey, set)
	})

	// Before the upgrade the RBG controller applied the Service with the
	// RoleInstanceSet as a non-controller owner, from the "rbg" field manager.
	It("takes over a Service that lists the RoleInstanceSet as a non-controller owner", func() {
		rbg := newRBG("svc-owner-legacy")
		Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).To(Succeed())
		set := getSet(rbg)
		svcKey := types.NamespacedName{Namespace: testNs, Name: rbg.GetServiceName(&rbg.Spec.Roles[0])}
		expectControlledBy(svcKey, set)

		svc := &corev1.Service{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
		applyConfig, err := coreapplyv1.ExtractService(svc, utils.FieldManager)
		Expect(err).NotTo(HaveOccurred())
		applyConfig.OwnerReferences = nil
		applyConfig.WithOwnerReferences(metaapplyv1.OwnerReference().
			WithAPIVersion(workloadsv1alpha2.GroupVersion.String()).
			WithKind("RoleInstanceSet").
			WithName(set.Name).
			WithUID(set.UID).
			WithBlockOwnerDeletion(true))
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(applyConfig)
		Expect(err).NotTo(HaveOccurred())
		applied := &unstructured.Unstructured{Object: content}
		Expect(testutil.K8sClient.Patch(testutil.Ctx, applied, client.Apply,
			client.FieldOwner(utils.FieldManager), client.ForceOwnership)).To(Succeed())
		Expect(applied.GetOwnerReferences()).To(HaveLen(1))
		Expect(applied.GetOwnerReferences()[0].Controller).To(BeNil())

		// The Service update re-enqueues the owning set.
		expectControlledBy(svcKey, set)
	})

	// A role that moved from a StatefulSet keeps its Service under the legacy
	// <rbg>-<role> name, owned by the old StatefulSet. The RoleInstanceSet leaves
	// that Service alone and reports the conflict; once it is gone the set
	// recreates it under the same name, so the pods' subdomain never changes.
	It("leaves a foreign-owned Service alone and recreates it under the same name once it is gone", func() {
		rbg := newRBG("svc-owner-handoff")
		role := &rbg.Spec.Roles[0]
		legacyName := rbg.GetWorkloadName(role)
		sts := foreignStatefulSet(legacyName)
		legacy := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name: legacyName, Namespace: testNs,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "StatefulSet", Name: sts.Name, UID: sts.UID,
					BlockOwnerDeletion: ptr.To(true),
				}},
			},
			Spec: corev1.ServiceSpec{
				ClusterIP: corev1.ClusterIPNone,
				Selector:  map[string]string{"app": "legacy"},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, legacy)).To(Succeed())
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
		legacyRV := legacy.ResourceVersion

		Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).To(Succeed())
		set := getSet(rbg)
		Expect(set.Spec.RoleInstanceTemplate.Components).NotTo(BeEmpty())
		Expect(set.Spec.RoleInstanceTemplate.Components[0].ServiceName).To(Equal(legacyName))

		Eventually(func(g Gomega) {
			events := &corev1.EventList{}
			g.Expect(testutil.K8sClient.List(testutil.Ctx, events, client.InNamespace(testNs))).To(Succeed())
			found := false
			for _, ev := range events.Items {
				if ev.InvolvedObject.UID == set.UID && ev.Reason == "HeadlessServiceConflict" {
					found = true
				}
			}
			g.Expect(found).To(BeTrue())
		}, timeout, interval).Should(Succeed())
		Eventually(func(g Gomega) {
			progressing := setProgressing(g, rbg)
			g.Expect(progressing).NotTo(BeNil(), "the conflict is recorded in the set status")
			g.Expect(progressing.Reason).To(Equal(constants.ProgressingReasonUnclassifiedBlocker))
			g.Expect(progressing.Message).To(ContainSubstring("headless service is not owned by this RoleInstanceSet"))
		}, timeout, interval).Should(Succeed())
		Consistently(func(g Gomega) {
			current := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(legacy), current)).To(Succeed())
			g.Expect(current.ResourceVersion).To(Equal(legacyRV))
		}, 2*time.Second, interval).Should(Succeed())
		Expect(testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{
			Namespace: testNs, Name: rbg.GetServiceName(role),
		}, &corev1.Service{})).NotTo(Succeed(), "no Service may appear under the s- name")

		Expect(testutil.K8sClient.Delete(testutil.Ctx, legacy)).To(Succeed())

		legacyKey := types.NamespacedName{Namespace: testNs, Name: legacyName}
		expectControlledBy(legacyKey, set)
		set = getSet(rbg)
		Expect(set.Spec.RoleInstanceTemplate.Components[0].ServiceName).To(Equal(legacyName))
		Eventually(func(g Gomega) {
			progressing := setProgressing(g, rbg)
			g.Expect(progressing).NotTo(BeNil())
			g.Expect(progressing.Message).NotTo(ContainSubstring("headless service is not owned"),
				"the pattern reconciler replaces the conflict blocker once it clears")
		}, timeout, interval).Should(Succeed())
		Consistently(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{
				Namespace: testNs, Name: rbg.GetServiceName(role),
			}, &corev1.Service{})
		}, 2*time.Second, interval).ShouldNot(Succeed())
	})
})

// setProgressing returns the Progressing condition of rbg's RoleInstanceSet for role 0.
func setProgressing(g Gomega, rbg *workloadsv1alpha2.RoleBasedGroup) *workloadsv1alpha2.RoleInstanceSetCondition {
	set := &workloadsv1alpha2.RoleInstanceSet{}
	g.Expect(testutil.K8sClient.Get(testutil.Ctx, types.NamespacedName{
		Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(&rbg.Spec.Roles[0]),
	}, set)).To(Succeed())
	for i := range set.Status.Conditions {
		if set.Status.Conditions[i].Type == workloadsv1alpha2.RoleInstanceSetProgressing {
			return &set.Status.Conditions[i]
		}
	}
	return nil
}
