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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappers "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

var _ = Describe("Role pattern validation", func() {
	var namespace string

	BeforeEach(func() {
		namespace = fmt.Sprintf("patternless-%d", time.Now().UnixNano())
		testutil.CreateNamespace(namespace)
	})
	AfterEach(func() { testutil.DeleteNamespace(namespace) })

	It("rejects creating a role without a pattern", func() {
		group := wrappers.BuildBasicRoleBasedGroup("group", namespace).
			WithRoles([]workloadsv1alpha2.RoleSpec{{Name: "worker", Replicas: ptr.To(int32(2))}}).
			Obj()
		err := testutil.K8sClient.Create(testutil.Ctx, group)
		Expect(err).To(HaveOccurred(), "a role with no pattern cannot be rendered by any reconciler")
		Expect(err.Error()).To(ContainSubstring(
			`spec.roles[0] (role "worker"): no deployment pattern is set`))
		Expect(err.Error()).To(ContainSubstring("fix: give the role exactly one of standalonePattern"))
	})

	It("rejects a typed update that strips the pattern", func() {
		role := wrappers.BuildStandaloneRole("worker").WithReplicas(2).Obj()
		group := wrappers.BuildBasicRoleBasedGroup("group", namespace).
			WithRoles([]workloadsv1alpha2.RoleSpec{role}).
			Obj()
		Expect(testutil.K8sClient.Create(testutil.Ctx, group)).To(Succeed())

		updated := getRBG(group.Name, namespace)
		updated.Spec.Roles[0].StandalonePattern = nil
		err := testutil.K8sClient.Update(testutil.Ctx, updated)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`no deployment pattern is set`))
		Expect(getRBG(group.Name, namespace).Spec.Roles[0].StandalonePattern).NotTo(BeNil())
	})

	It("rejects a v1alpha1-dialect roles patch through the v1alpha2 endpoint", func() {
		role := wrappers.BuildStandaloneRole("worker").WithReplicas(2).Obj()
		group := wrappers.BuildBasicRoleBasedGroup("group", namespace).
			WithRoles([]workloadsv1alpha2.RoleSpec{role}).
			Obj()
		Expect(testutil.K8sClient.Create(testutil.Ctx, group)).To(Succeed())

		// A JSON merge patch replaces spec.roles wholesale. Submitted through the
		// v1alpha2 endpoint with v1alpha1-shaped elements, it used to be admitted:
		// the v1alpha1-only template/workload fields were neither pruned nor
		// converted, the typed controller dropped them, the role lost its pattern
		// and workload type, and orphan cleanup deleted the live workload. The
		// unstructured object carries those dialect fields so this is the exact
		// write that reproduced it.
		patch := &unstructured.Unstructured{}
		patch.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
		patch.SetName(group.Name)
		patch.SetNamespace(namespace)
		patch.Object["spec"] = map[string]any{
			"roles": []any{map[string]any{
				"name":     "worker",
				"replicas": int64(2),
				"workload": map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet"},
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{map[string]any{
							"name":  "nginx",
							"image": "nginx:latest",
						}},
					},
				},
			}},
		}
		err := testutil.K8sClient.Patch(testutil.Ctx, patch, client.Merge)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`no deployment pattern is set`))

		By("leaving the stored object untouched, pattern and all")
		Expect(getRBG(group.Name, namespace).Spec.Roles[0].StandalonePattern).NotTo(BeNil())

		By("storing no v1alpha1-dialect fields either")
		stored := &unstructured.Unstructured{}
		stored.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
		Expect(testutil.K8sClient.Get(
			testutil.Ctx, client.ObjectKey{Namespace: namespace, Name: group.Name}, stored,
		)).To(Succeed())
		roles, found, err := unstructured.NestedSlice(stored.Object, "spec", "roles")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(roles).To(HaveLen(1))
		storedRole, ok := roles[0].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(storedRole).NotTo(HaveKey("template"))
		Expect(storedRole).NotTo(HaveKey("workload"))
	})

	It("rejects a RoleBasedGroupSet whose template role has no pattern", func() {
		set := wrappers.BuildBasicRoleBasedGroupSet("set", namespace).Obj()
		set.Spec.GroupTemplate.Spec.Roles = []workloadsv1alpha2.RoleSpec{
			{Name: "worker", Replicas: ptr.To(int32(1))},
		}
		err := testutil.K8sClient.Create(testutil.Ctx, set)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(
			`spec.groupTemplate.spec.roles[0] (role "worker"): no deployment pattern is set`))
	})
})
