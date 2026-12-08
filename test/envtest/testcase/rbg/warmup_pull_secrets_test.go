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
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

var _ = Describe("RoleBasedGroupWarmup customized action pull secrets", func() {
	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-warmup-pull-secrets-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	It("stores configured pull secrets without pruning or defaulting them", func() {
		warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
			ObjectMeta: metav1.ObjectMeta{Name: "warmup-pull-secrets", Namespace: testNs},
			Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
				TargetNodes: &workloadsv1alpha2.TargetNodes{
					NodeNames: []string{"node-1"},
					WarmupActions: workloadsv1alpha2.WarmupActions{
						CustomizedAction: &workloadsv1alpha2.CustomizedAction{
							Containers:       []corev1.Container{{Name: "warm", Image: "busybox"}},
							ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry-secret"}},
						},
					},
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, warmup)).To(Succeed())

		stored := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(warmup), stored)).To(Succeed())
		Expect(stored.Spec.TargetNodes.CustomizedAction.ImagePullSecrets).To(
			Equal([]corev1.LocalObjectReference{{Name: "registry-secret"}}))
	})

	It("leaves unset pull secrets unset on objects that never set them", func() {
		warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
			ObjectMeta: metav1.ObjectMeta{Name: "warmup-legacy-pull-secrets", Namespace: testNs},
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
		Expect(stored.Spec.TargetNodes.CustomizedAction.ImagePullSecrets).To(BeNil())
	})
})
