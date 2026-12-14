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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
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

	// This mirrors a role migrated from a StatefulSet to a RoleInstanceSet: the
	// headless Service is still owned by the old StatefulSet, which the orphan
	// cleanup deletes. The Service has to be handed over to the RoleInstanceSet,
	// or garbage collection removes it together with the StatefulSet.
	It("moves a headless Service owned by an old workload to the RoleInstanceSet", func() {
		rbg := wrappersv2.BuildBasicRoleBasedGroup("svc-owner", testNs).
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

		// Stand in for the workload the role used before the migration.
		labels := map[string]string{"app": "svc-owner-legacy"}
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "svc-owner-legacy", Namespace: testNs},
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

		svc := &corev1.Service{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, svc)).To(Succeed())
		patch := client.MergeFrom(svc.DeepCopy())
		svc.OwnerReferences = []metav1.OwnerReference{{
			APIVersion:         "apps/v1",
			Kind:               "StatefulSet",
			Name:               sts.Name,
			UID:                sts.UID,
			BlockOwnerDeletion: ptr.To(true),
		}}
		Expect(testutil.K8sClient.Patch(testutil.Ctx, svc, patch)).To(Succeed())

		// Trigger a reconcile without changing anything rendered into the Service.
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

		Eventually(func(g Gomega) {
			current := &corev1.Service{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, svcKey, current)).To(Succeed())
			g.Expect(ownerUIDs(current)).To(ContainElement(ris.UID))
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
