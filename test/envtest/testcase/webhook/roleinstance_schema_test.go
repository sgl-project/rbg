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

	It("rejects a negative in-place update grace period", func() {
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "negative-grace",
				Namespace: testNs,
			},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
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

		stored := &workloadsv1alpha2.RoleInstance{}
		err = testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(instance), stored)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the rejected object must not be stored: %v", err)
	})
})
