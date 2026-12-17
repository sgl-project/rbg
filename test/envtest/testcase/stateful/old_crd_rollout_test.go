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

package stateful

import (
	"fmt"
	"sort"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

var _ = Describe("RoleInstance CRD skew during RecreatePod rollouts", func() {
	const (
		timeout  = 25 * time.Second
		interval = 250 * time.Millisecond
	)

	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-old-crd-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	// pruneUpdatePolicyFromRoleInstanceCRD simulates an outdated RoleInstance
	// CRD: structural pruning drops spec.updatePolicy on every write, while
	// annotations survive. The returned function restores the schema.
	pruneUpdatePolicyFromRoleInstanceCRD := func() func() {
		roleInstanceCRD := &apiextensionsv1.CustomResourceDefinition{}
		roleInstanceCRDKey := types.NamespacedName{Name: "roleinstances.workloads.x-k8s.io"}
		Expect(testutil.K8sClient.Get(testutil.Ctx, roleInstanceCRDKey, roleInstanceCRD)).To(Succeed())
		var updatePolicyProperty apiextensionsv1.JSONSchemaProps
		for i := range roleInstanceCRD.Spec.Versions {
			properties := roleInstanceCRD.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["spec"].Properties
			updatePolicyProperty = properties["updatePolicy"]
			delete(properties, "updatePolicy")
		}
		Expect(testutil.K8sClient.Update(testutil.Ctx, roleInstanceCRD)).To(Succeed())
		return func() {
			restored := &apiextensionsv1.CustomResourceDefinition{}
			Expect(testutil.K8sClient.Get(testutil.Ctx, roleInstanceCRDKey, restored)).To(Succeed())
			for i := range restored.Spec.Versions {
				properties := restored.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["spec"].Properties
				properties["updatePolicy"] = updatePolicyProperty
			}
			Expect(testutil.K8sClient.Update(testutil.Ctx, restored)).To(Succeed())
		}
	}

	// prunePodUIDFromRoleInstanceCRD simulates the other CRD-skew surface of
	// this PR: an outdated schema structurally prunes the baseline podUID field
	// from both status baseline maps, so the PodUID incarnation guard reads back
	// empty and stays inert. The rollout then falls back to the legacy
	// name-keyed baseline behavior, which matches the pre-PR controller.
	prunePodUIDFromRoleInstanceCRD := func() func() {
		roleInstanceCRD := &apiextensionsv1.CustomResourceDefinition{}
		roleInstanceCRDKey := types.NamespacedName{Name: "roleinstances.workloads.x-k8s.io"}
		Expect(testutil.K8sClient.Get(testutil.Ctx, roleInstanceCRDKey, roleInstanceCRD)).To(Succeed())
		baselineFields := []string{"restartContainerBaselines", "inPlaceUpdateContainerBaselines"}
		saved := map[string]map[int]apiextensionsv1.JSONSchemaProps{}
		for i := range roleInstanceCRD.Spec.Versions {
			statusProperties := roleInstanceCRD.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"].Properties
			for _, field := range baselineFields {
				baselineSchema, exists := statusProperties[field]
				if !exists || baselineSchema.AdditionalProperties == nil ||
					baselineSchema.AdditionalProperties.Schema == nil {
					continue
				}
				baseline := baselineSchema.AdditionalProperties.Schema
				if _, exists := baseline.Properties["podUID"]; !exists {
					continue
				}
				if saved[field] == nil {
					saved[field] = map[int]apiextensionsv1.JSONSchemaProps{}
				}
				saved[field][i] = baseline.Properties["podUID"]
				// baseline aliases the nested schema, so the delete mutates it
				// in place; the map lookup above copied only the outer struct.
				delete(baseline.Properties, "podUID")
			}
		}
		Expect(testutil.K8sClient.Update(testutil.Ctx, roleInstanceCRD)).To(Succeed())
		return func() {
			restored := &apiextensionsv1.CustomResourceDefinition{}
			Expect(testutil.K8sClient.Get(testutil.Ctx, roleInstanceCRDKey, restored)).To(Succeed())
			for i := range restored.Spec.Versions {
				statusProperties := restored.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["status"].Properties
				for _, field := range baselineFields {
					if property, exists := saved[field][i]; exists {
						baselineSchema := statusProperties[field]
						if baselineSchema.AdditionalProperties == nil {
							baselineSchema.AdditionalProperties = &apiextensionsv1.JSONSchemaPropsOrBool{Allows: true}
						}
						if baselineSchema.AdditionalProperties.Schema == nil {
							baselineSchema.AdditionalProperties.Schema = &apiextensionsv1.JSONSchemaProps{}
						}
						if baselineSchema.AdditionalProperties.Schema.Properties == nil {
							baselineSchema.AdditionalProperties.Schema.Properties = map[string]apiextensionsv1.JSONSchemaProps{}
						}
						baselineSchema.AdditionalProperties.Schema.Properties["podUID"] = property
						statusProperties[field] = baselineSchema
					}
				}
			}
			Expect(testutil.K8sClient.Update(testutil.Ctx, restored)).To(Succeed())
		}
	}

	It("keeps rebuilding member Pods through the annotation carrier", func() {
		restoreCRD := pruneUpdatePolicyFromRoleInstanceCRD()
		DeferCleanup(restoreCRD)
		// The same outdated CRD also prunes the baseline podUID status field, so
		// this rollout pins both degraded surfaces at once: the annotation
		// carrier keeps the RecreatePod behavior, and the inert PodUID guard
		// falls back to the legacy name-keyed baseline semantics.
		restorePodUID := prunePodUIDFromRoleInstanceCRD()
		DeferCleanup(restorePodUID)

		setName := "old-crd-recreate"
		setKey := types.NamespacedName{Name: setName, Namespace: testNs}
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      setName,
				Namespace: testNs,
				Labels:    map[string]string{"app": setName},
				Annotations: map[string]string{
					constants.RoleInstancePatternKey: string(constants.StatelessPattern),
				},
			},
			Spec: workloadsv1alpha2.RoleInstanceSetSpec{
				Replicas:            ptr.To[int32](2),
				PodManagementPolicy: constants.ParallelPodManagement,
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": setName},
				},
				RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
					RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
						Components: []workloadsv1alpha2.RoleInstanceComponent{
							{
								Name: "worker",
								Size: ptr.To[int32](1),
								Template: corev1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{{Name: "nginx", Image: "nginx:1.0"}},
									},
								},
							},
						},
					},
				},
				UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
					Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
					MaxUnavailable: ptr.To(intstr.FromInt32(2)),
					MaxSurge:       ptr.To(intstr.FromInt32(0)),
					// A grace period on a directly created set: the strategy is
					// the only source, so the legacy annotation carrier must be
					// derived from it during the pruned-spec move.
					InPlaceUpdateStrategy: &workloadsv1alpha2.RoleInstanceSetInPlaceUpdateStrategy{
						GracePeriodSeconds: 30,
					},
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())

		listInstances := func() map[string]*workloadsv1alpha2.RoleInstance {
			list := &workloadsv1alpha2.RoleInstanceList{}
			Expect(testutil.K8sClient.List(testutil.Ctx, list,
				client.InNamespace(testNs), client.MatchingLabels{"app": setName})).To(Succeed())
			instances := make(map[string]*workloadsv1alpha2.RoleInstance, len(list.Items))
			for i := range list.Items {
				instances[list.Items[i].Name] = &list.Items[i]
			}
			return instances
		}
		var initial map[string]*workloadsv1alpha2.RoleInstance
		Eventually(func() int {
			initial = listInstances()
			return len(initial)
		}, timeout, interval).Should(Equal(2))

		instancePod := func(instance *workloadsv1alpha2.RoleInstance) (*corev1.Pod, error) {
			pods := &corev1.PodList{}
			if err := testutil.K8sClient.List(testutil.Ctx, pods,
				client.InNamespace(testNs),
				client.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name}); err != nil {
				return nil, err
			}
			if len(pods.Items) != 1 {
				return nil, fmt.Errorf("instance %s has %d member Pods, want 1", instance.Name, len(pods.Items))
			}
			return &pods.Items[0], nil
		}
		// The CRD update restarts the informers, so the first member Pods can
		// lag the instance creation; wait for each one instead of assuming it.
		awaitInstancePod := func(instance *workloadsv1alpha2.RoleInstance) *corev1.Pod {
			var pod *corev1.Pod
			Eventually(func() int {
				pods := &corev1.PodList{}
				Expect(testutil.K8sClient.List(testutil.Ctx, pods,
					client.InNamespace(testNs),
					client.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name})).To(Succeed())
				if len(pods.Items) == 1 {
					pod = &pods.Items[0]
				}
				return len(pods.Items)
			}, timeout, interval).Should(Equal(1))
			return pod
		}
		initialPods := make(map[string]*corev1.Pod, len(initial))
		for name, instance := range initial {
			pod := awaitInstancePod(instance)
			Expect(pod.Spec.Containers[0].Image).To(Equal("nginx:1.0"))
			initialPods[name] = pod
			Expect(setPodReady(types.NamespacedName{Name: pod.Name, Namespace: testNs}, true)).To(Succeed())
		}
		initialSet := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 2 && current.Status.CurrentRevision == current.Status.UpdateRevision
		})
		initialRevision := initialSet.Status.CurrentRevision

		By("rolling out a same-shape revision while the CRD prunes spec.updatePolicy")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
		})
		var updateRevision string
		Eventually(func() (string, error) {
			current := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, setKey, current); err != nil {
				return "", err
			}
			if current.Status.CurrentRevision != "" && current.Status.CurrentRevision != initialRevision {
				updateRevision = current.Status.CurrentRevision
				return updateRevision, nil
			}
			return "", fmt.Errorf("waiting for the rollout to reach a new revision")
		}, timeout, interval).ShouldNot(BeEmpty())
		updateHash := strings.TrimPrefix(updateRevision, setName+"-")

		names := make([]string, 0, len(initial))
		for name := range initial {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			Eventually(func() error {
				instances := listInstances()
				instance, ok := instances[name]
				if !ok {
					return fmt.Errorf("instance %s disappeared", name)
				}
				if instance.UID != initial[name].UID {
					return fmt.Errorf("instance %s was replaced", name)
				}
				if instance.Labels["controller-revision-hash"] != updateHash {
					return fmt.Errorf("instance %s is at revision %q, want %q",
						name, instance.Labels["controller-revision-hash"], updateHash)
				}
				// The old CRD prunes the spec snapshot; the annotation carrier
				// must keep expressing the RecreatePod behavior.
				if instance.Spec.UpdatePolicy != nil {
					return fmt.Errorf("instance %s unexpectedly carries a pruned spec snapshot", name)
				}
				if instance.Annotations[constants.RoleInstanceUpdatePolicyAnnotationKey] != "RecreatePod" {
					return fmt.Errorf("instance %s is missing the update-policy annotation carrier", name)
				}
				if instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey] != "30" {
					return fmt.Errorf("instance %s is missing the strategy-derived grace carrier, got %q",
						name, instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey])
				}
				pod, err := instancePod(instance)
				if err != nil {
					return err
				}
				if pod.Spec.Containers[0].Image != "nginx:2.0" {
					return fmt.Errorf("instance %s pod is still at the old image", name)
				}
				if pod.UID == initialPods[name].UID {
					return fmt.Errorf("instance %s pod was not rebuilt", name)
				}
				return nil
			}, timeout, interval).Should(Succeed())
		}
	})

	It("keeps the stateful backend rebuilding member Pods through the annotation carrier", func() {
		restoreCRD := pruneUpdatePolicyFromRoleInstanceCRD()
		DeferCleanup(restoreCRD)

		setName := "old-crd-stateful"
		setKey := types.NamespacedName{Name: setName, Namespace: testNs}
		set := &workloadsv1alpha2.RoleInstanceSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      setName,
				Namespace: testNs,
				Labels:    map[string]string{"app": setName},
				Annotations: map[string]string{
					constants.RoleInstancePatternKey: string(constants.StatefulPattern),
				},
			},
			Spec: workloadsv1alpha2.RoleInstanceSetSpec{
				Replicas:            ptr.To[int32](1),
				PodManagementPolicy: constants.ParallelPodManagement,
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": setName},
				},
				RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
					RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
						Components: []workloadsv1alpha2.RoleInstanceComponent{
							{
								Name: "worker",
								Size: ptr.To[int32](1),
								Template: corev1.PodTemplateSpec{
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{{Name: "nginx", Image: "nginx:1.0"}},
									},
								},
							},
						},
					},
				},
				UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
					Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
					MaxUnavailable: ptr.To(intstr.FromInt32(1)),
					MaxSurge:       ptr.To(intstr.FromInt32(0)),
					// The grace period must also survive the pruned-spec move
					// on the stateful backend's stamp path.
					InPlaceUpdateStrategy: &workloadsv1alpha2.RoleInstanceSetInPlaceUpdateStrategy{
						GracePeriodSeconds: 30,
					},
				},
			},
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())

		instanceKey := types.NamespacedName{Name: setName + "-0", Namespace: testNs}
		podKey := types.NamespacedName{Name: setName + "-0-worker-0", Namespace: testNs}
		initialInstance := &workloadsv1alpha2.RoleInstance{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, instanceKey, initialInstance)
		}, timeout, interval).Should(Succeed(), "the stateful RoleInstance should be created")
		initialUID := initialInstance.UID
		initialPod := &corev1.Pod{}
		Eventually(func() error {
			return testutil.K8sClient.Get(testutil.Ctx, podKey, initialPod)
		}, timeout, interval).Should(Succeed(), "the initial member Pod should be created")
		Expect(setPodReady(podKey, true)).To(Succeed())
		initialSet := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == 1 && current.Status.CurrentRevision == current.Status.UpdateRevision
		})
		initialRevision := initialSet.Status.CurrentRevision

		By("rolling out a same-shape revision while the CRD prunes spec.updatePolicy")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
		})
		Eventually(func() error {
			instance := &workloadsv1alpha2.RoleInstance{}
			if err := testutil.K8sClient.Get(testutil.Ctx, instanceKey, instance); err != nil {
				return err
			}
			if instance.UID != initialUID {
				return fmt.Errorf("instance was replaced")
			}
			if instance.Labels["controller-revision-hash"] == initialRevision {
				return fmt.Errorf("instance has not moved to the update revision")
			}
			if instance.Spec.UpdatePolicy != nil {
				return fmt.Errorf("instance unexpectedly carries a pruned spec snapshot")
			}
			if instance.Annotations[constants.RoleInstanceUpdatePolicyAnnotationKey] != "RecreatePod" {
				return fmt.Errorf("instance is missing the update-policy annotation carrier")
			}
			if instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey] != "30" {
				return fmt.Errorf("instance is missing the strategy-derived grace carrier, got %q",
					instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey])
			}
			pod := &corev1.Pod{}
			if err := testutil.K8sClient.Get(testutil.Ctx, podKey, pod); err != nil {
				return err
			}
			if pod.Spec.Containers[0].Image != "nginx:2.0" {
				return fmt.Errorf("member pod is still at the old image")
			}
			if pod.UID == initialPod.UID {
				return fmt.Errorf("member pod was not rebuilt")
			}
			return nil
		}, timeout, interval).Should(Succeed())
	})
})
