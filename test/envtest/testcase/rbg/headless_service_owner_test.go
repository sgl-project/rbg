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
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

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

	// setUp creates an RBG with one RoleInstanceSet role, waits for its headless
	// Service, and creates a StatefulSet whose only job is to donate an owner UID for
	// the workload the role used before a migration from a StatefulSet. It carries
	// neither the group-name label nor an RBG owner reference, so the orphan cleanup
	// never lists or deletes it: these cases cover the Service owner handoff only.
	// The cleanup's deferral decision, including a Service read that lags the apply,
	// is covered by the CleanupOrphanedObjs unit tests in pkg/reconciler.
	setUp := func(name string) (*workloadsv1alpha2.RoleBasedGroup, *workloadsv1alpha2.RoleInstanceSet, *appsv1.StatefulSet, types.NamespacedName) {
		rbg := wrappersv2.BuildBasicRoleBasedGroup(name, testNs).
			WithRoles([]workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").WithReplicas(0).Obj()}).Obj()
		Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).To(Succeed())

		role := &rbg.Spec.Roles[0]
		risKey := types.NamespacedName{Namespace: testNs, Name: rbg.GetWorkloadName(role)}
		svcKey := types.NamespacedName{Namespace: testNs, Name: rbg.GetServiceName(role)}

		ris := &workloadsv1alpha2.RoleInstanceSet{}
		Eventually(func(g Gomega) {
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, risKey, ris)).To(Succeed())
			svc := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
			g.Expect(ownerUIDs(svc)).To(ConsistOf(ris.UID))
		}, timeout, interval).Should(Succeed())

		labels := map[string]string{"app": name + "-legacy"}
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-legacy", Namespace: testNs},
			Spec: appsv1.StatefulSetSpec{
				Replicas: ptr.To[int32](0),
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "c", Image: "busybox"}},
					},
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, sts)).To(Succeed())
		return rbg, ris, sts, svcKey
	}

	// resync triggers a reconcile without changing anything rendered into the Service.
	resync := func(rbg *workloadsv1alpha2.RoleBasedGroup) {
		Eventually(func() error {
			latest := &workloadsv1alpha2.RoleBasedGroup{}
			if err := testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(rbg), latest); err != nil {
				return err
			}
			if latest.Annotations == nil {
				latest.Annotations = map[string]string{}
			}
			latest.Annotations["example.com/resync"] = "1"
			return testutil.K8sClient.Update(testutil.Ctx, latest)
		}, timeout, interval).Should(Succeed())
	}

	legacyOwner := func(sts *appsv1.StatefulSet) metav1.OwnerReference {
		return metav1.OwnerReference{
			APIVersion:         "apps/v1",
			Kind:               "StatefulSet",
			Name:               sts.Name,
			UID:                sts.UID,
			BlockOwnerDeletion: ptr.To(true),
		}
	}

	// This is the production migration: the controller itself applied the Service
	// with the old StatefulSet as owner, so the "rbg" field manager owns that entry.
	// After the role becomes a RoleInstanceSet, the controller's apply has to replace
	// it, leaving the RoleInstanceSet as the only owner; otherwise garbage collection
	// removes the Service when the orphan cleanup deletes the StatefulSet.
	It("hands a Service applied with the old workload as owner over to the RoleInstanceSet", func() {
		rbg, ris, sts, svcKey := setUp("svc-owner-ssa")

		svc := &corev1.Service{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
		applyConfig, err := coreapplyv1.ExtractService(svc, utils.FieldManager)
		Expect(err).NotTo(HaveOccurred())
		owner := legacyOwner(sts)
		applyConfig.OwnerReferences = nil
		applyConfig.WithOwnerReferences(metaapplyv1.OwnerReference().
			WithAPIVersion(owner.APIVersion).
			WithKind(owner.Kind).
			WithName(owner.Name).
			WithUID(owner.UID).
			WithBlockOwnerDeletion(true))
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(applyConfig)
		Expect(err).NotTo(HaveOccurred())
		applied := &unstructured.Unstructured{Object: content}
		Expect(testutil.K8sClient.Patch(testutil.Ctx, applied, client.Apply,
			client.FieldOwner(utils.FieldManager), client.ForceOwnership)).To(Succeed())
		Expect(applied.GetOwnerReferences()).To(HaveLen(1))
		Expect(applied.GetOwnerReferences()[0].UID).To(Equal(sts.UID))

		resync(rbg)

		Eventually(func(g Gomega) {
			current := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, current)).To(Succeed())
			g.Expect(ownerUIDs(current)).To(ConsistOf(ris.UID))
		}, timeout, interval).Should(Succeed())
	})

	// An owner entry written by another field manager is not the controller's to
	// remove: the controller adds the RoleInstanceSet next to it and leaves it alone.
	It("adds the RoleInstanceSet next to an owner written by another field manager", func() {
		rbg, ris, sts, svcKey := setUp("svc-owner-foreign")

		svc := &corev1.Service{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
		patch := client.MergeFrom(svc.DeepCopy())
		svc.OwnerReferences = []metav1.OwnerReference{legacyOwner(sts)}
		Expect(testutil.K8sClient.Patch(testutil.Ctx, svc, patch)).To(Succeed())

		resync(rbg)

		Eventually(func(g Gomega) {
			current := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, current)).To(Succeed())
			g.Expect(ownerUIDs(current)).To(ConsistOf(sts.UID, ris.UID))
		}, timeout, interval).Should(Succeed())
	})
})

func ownerUIDs(obj metav1.Object) []types.UID {
	uids := make([]types.UID, 0, len(obj.GetOwnerReferences()))
	for _, ref := range obj.GetOwnerReferences() {
		uids = append(uids, ref.UID)
	}
	return uids
}
