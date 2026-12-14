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

	"github.com/google/go-cmp/cmp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	"sigs.k8s.io/yaml"
)

// The layout from #627: the decode role's base template has metadata only and its
// container comes from leaderTemplatePatch. It is created as unstructured, as kubectl
// would, because the typed struct cannot leave a template spec out.
const scaledSiblingOfTemplateWithoutSpec = `
apiVersion: workloads.x-k8s.io/v1alpha2
kind: RoleBasedGroup
metadata:
  name: pd
spec:
  roles:
  - name: prefill
    replicas: 1
    scalingAdapter:
      enable: true
    leaderWorkerPattern:
      size: 1
      template:
        spec:
          containers:
          - name: sglang
            image: registry.k8s.io/pause:3.10
  - name: decode
    replicas: 1
    leaderWorkerPattern:
      size: 1
      template:
        metadata:
          labels:
            app: pd
      leaderTemplatePatch:
        spec:
          containers:
          - name: sglang
            image: registry.k8s.io/pause:3.10
`

var _ = Describe("ScalingAdapter next to a role template without spec", func() {
	const timeout = 30 * time.Second
	const interval = 200 * time.Millisecond
	var namespace string

	BeforeEach(func() {
		namespace = fmt.Sprintf("adapter-template-without-spec-%d", time.Now().UnixNano())
		testutil.CreateNamespace(namespace)
	})
	AfterEach(func() { testutil.DeleteNamespace(namespace) })

	newRBG := func() *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		Expect(yaml.Unmarshal([]byte(scaledSiblingOfTemplateWithoutSpec), &obj.Object)).To(Succeed())
		obj.SetNamespace(namespace)
		obj.SetLabels(map[string]string{"example.com/team": "inference"})
		return obj
	}
	getRBG := func(g Gomega, key client.ObjectKey) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
		g.Expect(testutil.K8sClient.Get(testutil.Ctx, key, obj)).To(Succeed())
		return obj
	}
	patchRBG := func(key client.ObjectKey, mutate func(*unstructured.Unstructured)) *unstructured.Unstructured {
		var patched *unstructured.Unstructured
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			patched = getRBG(Default, key)
			before := patched.DeepCopy()
			mutate(patched)
			return testutil.K8sClient.Patch(testutil.Ctx, patched,
				client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		})).To(Succeed())
		return patched
	}
	selectedNames := func() ([]string, error) {
		list := &workloadsv1alpha2.RoleBasedGroupList{}
		// The uncached client exercises API-server filtering without admission webhooks.
		err := testutil.K8sClient.List(testutil.Ctx, list, client.InNamespace(namespace),
			client.MatchingLabels{constants.HasScalingAdapterLabelKey: constants.HasScalingAdapterLabelValue})
		names := make([]string, 0, len(list.Items))
		for _, item := range list.Items {
			names = append(names, item.Name)
		}
		return names, err
	}

	// The adapter used to Update the whole RoleBasedGroup, which re-sent the decode
	// template as "spec: {containers: null}"; the API server rejected it with
	// "spec.roles[1].leaderWorkerPattern.template.spec.containers: Required value" and
	// the prefill replicas were never written.
	It("scales the sibling role and leaves the template without spec untouched", func() {
		obj := newRBG()
		Expect(testutil.K8sClient.Create(testutil.Ctx, obj)).To(Succeed())
		key := client.ObjectKeyFromObject(obj)
		Eventually(selectedNames, timeout, interval).Should(ConsistOf("pd"))

		adapterKey := client.ObjectKey{Namespace: namespace, Name: workloadsv1alpha2.GenerateScalingAdapterName("pd", "prefill")}
		Eventually(func() (constants.AdapterPhase, error) {
			adapter := &workloadsv1alpha2.RoleBasedGroupScalingAdapter{}
			err := testutil.K8sClient.Get(testutil.Ctx, adapterKey, adapter)
			return adapter.Status.Phase, err
		}, timeout, interval).Should(Equal(constants.AdapterPhaseBound))

		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &workloadsv1alpha2.RoleBasedGroupScalingAdapter{}
			if err := testutil.K8sClient.Get(testutil.Ctx, adapterKey, current); err != nil {
				return err
			}
			body := &autoscalingv1.Scale{
				ObjectMeta: metav1.ObjectMeta{Name: current.Name, Namespace: namespace, ResourceVersion: current.ResourceVersion},
				Spec:       autoscalingv1.ScaleSpec{Replicas: 2},
			}
			return testutil.K8sClient.SubResource("scale").Update(testutil.Ctx, current, client.WithSubResourceBody(body))
		})).To(Succeed())

		Eventually(func() (int32, error) {
			rbg := &workloadsv1alpha2.RoleBasedGroup{}
			if err := testutil.K8sClient.Get(testutil.Ctx, key, rbg); err != nil {
				return 0, err
			}
			return *rbg.Spec.Roles[0].Replicas, nil
		}, timeout, interval).Should(Equal(int32(2)), "the adapter did not write the prefill replicas")

		stored := &unstructured.Unstructured{}
		stored.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
		Expect(testutil.K8sClient.Get(testutil.Ctx, key, stored)).To(Succeed())
		roles, _, err := unstructured.NestedSlice(stored.Object, "spec", "roles")
		Expect(err).NotTo(HaveOccurred())
		template, _, err := unstructured.NestedMap(roles[1].(map[string]any), "leaderWorkerPattern", "template")
		Expect(err).NotTo(HaveOccurred())
		Expect(template).NotTo(HaveKey("spec"))
		Expect(stored.GetLabels()).To(HaveKeyWithValue(constants.HasScalingAdapterLabelKey, constants.HasScalingAdapterLabelValue))
	})

	DescribeTable("repairs the marker without changing specs, generations or rendered resources", func(marker string) {
		obj := newRBG()
		Expect(testutil.K8sClient.Create(testutil.Ctx, obj)).To(Succeed())
		key := client.ObjectKeyFromObject(obj)
		Eventually(selectedNames, timeout, interval).Should(ConsistOf("pd"))
		Eventually(func(g Gomega) {
			stored := getRBG(g, key)
			g.Expect(stored.Object["spec"]).To(Equal(obj.Object["spec"]))
			g.Expect(stored.GetGeneration()).To(Equal(obj.GetGeneration()))
		}, timeout, interval).Should(Succeed())

		// Pod UIDs alone miss in-place template changes; compare specs and revision identities too.
		var before testutil.ScalingAdapterRenderedSnapshot
		Eventually(func(g Gomega) {
			before = testutil.SnapshotScalingAdapterResources(g, namespace)
			g.Expect(before.Workloads).To(HaveLen(2))
			g.Expect(before.Revisions).To(HaveLen(5))
			g.Expect(before.Services).To(HaveLen(2))
			g.Expect(before.Instances).To(HaveLen(2))
			g.Expect(before.Pods).To(HaveLen(2))
			for _, workload := range before.Workloads {
				g.Expect(workload.Status.UpdateRevision).NotTo(BeEmpty())
				g.Expect(workload.Status.CurrentRevision).To(Equal(workload.Status.UpdateRevision))
			}
		}, timeout, interval).Should(Succeed())
		// Settle initial SSA writes before mutation; refreshing afterwards would hide repair-induced churn.
		Eventually(func(g Gomega) {
			current := testutil.SnapshotScalingAdapterResources(g, namespace)
			diff := cmp.Diff(before, current)
			before = current
			g.Expect(diff).To(BeEmpty())
		}, timeout, interval).MustPassRepeatedly(3).Should(Succeed())

		patched := patchRBG(key, func(current *unstructured.Unstructured) {
			labels := current.GetLabels()
			if marker == "" {
				delete(labels, constants.HasScalingAdapterLabelKey)
			} else {
				labels[constants.HasScalingAdapterLabelKey] = marker
			}
			current.SetLabels(labels)
		})
		Expect(patched.GetLabels()[constants.HasScalingAdapterLabelKey]).To(Equal(marker), "no webhook should repair the test write")
		Expect(patched.GetGeneration()).To(Equal(obj.GetGeneration()))
		Expect(patched.Object["spec"]).To(Equal(obj.Object["spec"]))

		Eventually(selectedNames, timeout, interval).Should(ConsistOf("pd"))
		Consistently(func(g Gomega) {
			stored := getRBG(g, key)
			g.Expect(stored.GetLabels()).To(Equal(map[string]string{
				"example.com/team":                  "inference",
				constants.HasScalingAdapterLabelKey: constants.HasScalingAdapterLabelValue,
			}))
			g.Expect(stored.Object["spec"]).To(Equal(patched.Object["spec"]))
			g.Expect(stored.GetGeneration()).To(Equal(patched.GetGeneration()))
			g.Expect(cmp.Diff(before, testutil.SnapshotScalingAdapterResources(g, namespace))).To(BeEmpty())
		}, 2*time.Second, interval).Should(Succeed())
	},
		Entry("after deletion", ""),
		Entry("after a false value", "false"),
		Entry("after an arbitrary spoofed value", "spoofed"),
	)

	It("removes the marker when the last adapter is disabled and repairs a spoofed positive", func() {
		obj := newRBG()
		Expect(testutil.K8sClient.Create(testutil.Ctx, obj)).To(Succeed())
		key := client.ObjectKeyFromObject(obj)
		Eventually(selectedNames, timeout, interval).Should(ConsistOf("pd"))

		disabled := patchRBG(key, func(current *unstructured.Unstructured) {
			roles, _, err := unstructured.NestedSlice(current.Object, "spec", "roles")
			Expect(err).NotTo(HaveOccurred())
			Expect(unstructured.SetNestedField(roles[0].(map[string]any), false, "scalingAdapter", "enable")).To(Succeed())
			Expect(unstructured.SetNestedSlice(current.Object, roles, "spec", "roles")).To(Succeed())
		})
		Expect(disabled.GetGeneration()).To(Equal(obj.GetGeneration() + 1))
		assertDisabled := func(g Gomega) {
			stored := getRBG(g, key)
			g.Expect(stored.GetLabels()).NotTo(HaveKey(constants.HasScalingAdapterLabelKey))
			g.Expect(stored.GetLabels()).To(HaveKeyWithValue("example.com/team", "inference"))
			g.Expect(stored.Object["spec"]).To(Equal(disabled.Object["spec"]))
			g.Expect(stored.GetGeneration()).To(Equal(disabled.GetGeneration()))
			g.Expect(selectedNames()).To(BeEmpty())
		}
		Eventually(assertDisabled, timeout, interval).Should(Succeed())

		spoofed := patchRBG(key, func(current *unstructured.Unstructured) {
			labels := current.GetLabels()
			labels[constants.HasScalingAdapterLabelKey] = constants.HasScalingAdapterLabelValue
			current.SetLabels(labels)
		})
		Expect(spoofed.GetLabels()).To(HaveKeyWithValue(constants.HasScalingAdapterLabelKey, constants.HasScalingAdapterLabelValue))
		Eventually(assertDisabled, timeout, interval).Should(Succeed())
		Consistently(assertDisabled, time.Second, interval).Should(Succeed())
	})
})
