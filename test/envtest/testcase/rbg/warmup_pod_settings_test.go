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
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

var _ = Describe("RoleBasedGroupWarmup pod settings", func() {
	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-warmup-settings-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	It("stores configured pod settings without defaulting or pruning them", func() {
		warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
			ObjectMeta: metav1.ObjectMeta{Name: "warmup-settings", Namespace: testNs},
			Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
				TargetNodes: &workloadsv1alpha2.TargetNodes{
					NodeNames: []string{"node-1"},
					WarmupActions: workloadsv1alpha2.WarmupActions{
						CustomizedAction: &workloadsv1alpha2.CustomizedAction{
							Containers:                   []corev1.Container{{Name: "warm", Image: "busybox"}},
							ImagePullSecrets:             []corev1.LocalObjectReference{{Name: "registry-secret"}},
							ServiceAccountName:           "model-reader",
							SecurityContext:              &corev1.PodSecurityContext{FSGroup: ptr.To(int64(1000))},
							AutomountServiceAccountToken: ptr.To(false),
						},
					},
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, warmup)).To(Succeed())

		stored := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(warmup), stored)).To(Succeed())
		customized := stored.Spec.TargetNodes.CustomizedAction
		Expect(customized.ImagePullSecrets).To(Equal([]corev1.LocalObjectReference{{Name: "registry-secret"}}))
		Expect(customized.ServiceAccountName).To(Equal("model-reader"))
		Expect(customized.SecurityContext).To(Equal(&corev1.PodSecurityContext{FSGroup: ptr.To(int64(1000))}))
		Expect(customized.AutomountServiceAccountToken).ToNot(BeNil())
		Expect(*customized.AutomountServiceAccountToken).To(BeFalse())
	})

	It("keeps explicitly empty settings distinct from unset settings", func() {
		warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
			ObjectMeta: metav1.ObjectMeta{Name: "warmup-empty-settings", Namespace: testNs},
			Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
				TargetNodes: &workloadsv1alpha2.TargetNodes{
					NodeNames: []string{"node-1"},
					WarmupActions: workloadsv1alpha2.WarmupActions{
						CustomizedAction: &workloadsv1alpha2.CustomizedAction{
							Containers:      []corev1.Container{{Name: "warm", Image: "busybox"}},
							SecurityContext: &corev1.PodSecurityContext{},
						},
					},
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, warmup)).To(Succeed())

		stored := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(warmup), stored)).To(Succeed())
		customized := stored.Spec.TargetNodes.CustomizedAction
		Expect(customized.SecurityContext).ToNot(BeNil())
		Expect(customized.SecurityContext).To(Equal(&corev1.PodSecurityContext{}))
		Expect(customized.AutomountServiceAccountToken).To(BeNil())
		Expect(customized.ServiceAccountName).To(BeEmpty())
		Expect(customized.ImagePullSecrets).To(BeEmpty())
	})

	It("does not default the new fields on objects that never set them", func() {
		warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
			ObjectMeta: metav1.ObjectMeta{Name: "warmup-legacy-settings", Namespace: testNs},
			Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
				TargetNodes: &workloadsv1alpha2.TargetNodes{
					NodeNames: []string{"node-1"},
					WarmupActions: workloadsv1alpha2.WarmupActions{
						CustomizedAction: &workloadsv1alpha2.CustomizedAction{
							Containers: []corev1.Container{{Name: "warm", Image: "busybox"}},
						},
					},
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, warmup)).To(Succeed())

		stored := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(warmup), stored)).To(Succeed())
		customized := stored.Spec.TargetNodes.CustomizedAction
		Expect(customized.ServiceAccountName).To(BeEmpty())
		Expect(customized.AutomountServiceAccountToken).To(BeNil())
		Expect(customized.SecurityContext).To(BeNil())
		Expect(customized.ImagePullSecrets).To(BeNil())
	})
})
