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

package webhook

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

var _ = Describe("RoleInstance CRD schema", func() {
	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-ri-schema-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	It("rejects negative grace periods and unknown update policies", func() {
		size := int32(1)
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "negative-grace",
				Namespace: testNs,
			},
			// A minimal valid component so the object can only be rejected for
			// the negative grace period, not for a missing spec.components.
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{{
					Name: "worker",
					Size: &size,
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "worker", Image: "rbg:latest"}},
						},
					},
				}},
				UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
					Type: workloadsv1alpha2.RoleInstanceUpdatePolicyInPlaceIfPossible,
					InPlaceUpdatePolicy: &workloadsv1alpha2.RoleInstanceInPlaceUpdatePolicy{
						GracePeriodSeconds: -1,
					},
				},
			},
		}
		err := testutil.K8sClient.Create(testutil.Ctx, instance)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("gracePeriodSeconds"), "%v", err)

		stored := &workloadsv1alpha2.RoleInstance{}
		err = testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(instance), stored)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the rejected object must not be stored: %v", err)

		valid := instance.DeepCopy()
		valid.Spec.UpdatePolicy.InPlaceUpdatePolicy.GracePeriodSeconds = 0
		unknown := valid.DeepCopy()
		unknown.Spec.UpdatePolicy.Type = "Unknown"
		err = testutil.K8sClient.Create(testutil.Ctx, unknown)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("updatePolicy.type"))

		Expect(testutil.K8sClient.Create(testutil.Ctx, valid)).To(Succeed())
	})
})
