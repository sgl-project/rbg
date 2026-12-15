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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	workloadscontroller "sigs.k8s.io/rbgs/internal/controller/workloads"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

// A Node name may be up to 253 characters, but a label value at most 63. The API
// server must accept the warmup Pod for such a Node: the tracking label carries a
// label-safe form of the name, the annotation the full name, and the Pod is pinned
// with a metadata.name matchFields affinity, which the API server validates as a
// Node name. The fake client checks none of this.
var _ = Describe("RoleBasedGroupWarmup on a Node with a long name", func() {
	const (
		timeout  = 30 * time.Second
		interval = 250 * time.Millisecond
	)
	var (
		testNs string
		node   *corev1.Node
	)

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-warmup-long-node-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
		node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   strings.Repeat("n", 60) + fmt.Sprintf(".%d.long-node.compute.internal", time.Now().UnixNano()),
			Labels: map[string]string{"warmup-long-node": testNs},
		}}
		Expect(len(node.Name)).To(BeNumerically(">", validation.LabelValueMaxLength))
		Expect(testutil.K8sClient.Create(testutil.Ctx, node)).To(Succeed())
	})

	AfterEach(func() {
		Expect(client.IgnoreNotFound(testutil.K8sClient.Delete(testutil.Ctx, node))).To(Succeed())
		testutil.DeleteNamespace(testNs)
	})

	It("creates the warmup Pod with a hashed label and the full name in the annotation", func() {
		warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
			ObjectMeta: metav1.ObjectMeta{Name: "long-node", Namespace: testNs},
			Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
				TargetNodes: &workloadsv1alpha2.TargetNodes{
					NodeSelector: map[string]string{"warmup-long-node": testNs},
					WarmupActions: workloadsv1alpha2.WarmupActions{
						ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
					},
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, warmup)).To(Succeed())

		r := workloadscontroller.NewRoleBasedGroupWarmupReconciler(testutil.TestMgr)
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}
		pods := &corev1.PodList{}
		Eventually(func(g Gomega) {
			_, err := r.Reconcile(testutil.Ctx, req)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(testutil.K8sClient.List(testutil.Ctx, pods, client.InNamespace(testNs),
				client.MatchingLabels{workloadscontroller.LabelWarmupName: warmup.Name})).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(1))
		}, timeout, interval).Should(Succeed())

		pod := pods.Items[0]
		label := pod.Labels[workloadscontroller.LabelNodeName]
		Expect(validation.IsValidLabelValue(label)).To(BeEmpty())
		Expect(label).NotTo(Equal(node.Name))
		Expect(pod.Annotations[workloadscontroller.AnnotationNodeName]).To(Equal(node.Name))
		Expect(pod.Spec.NodeSelector).NotTo(HaveKey(corev1.LabelHostname))
		Expect(pod.Spec.Affinity).NotTo(BeNil())
		terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		Expect(terms).To(HaveLen(1))
		Expect(terms[0].MatchFields).To(ConsistOf(corev1.NodeSelectorRequirement{
			Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{node.Name},
		}))

		updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, req.NamespacedName, updated)).To(Succeed())
		Expect(updated.Status.Phase).NotTo(Equal(workloadsv1alpha2.WarmupJobPhaseFailed))
	})
})
