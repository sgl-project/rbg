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
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/go-cmp/cmp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instancesync "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/sync"
	"sigs.k8s.io/rbgs/pkg/utils/fieldindex"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	"sigs.k8s.io/yaml"
)

// The spec temporarily edits the cluster-scoped webhook configurations shared by the suite.
var _ = Describe("ScalingAdapter label backfill through admission", Serial, func() {
	It("preserves historical specs and workloads while writes are denied and after automatic recovery", func() {
		const timeout = 30 * time.Second
		const interval = 100 * time.Millisecond
		namespace := fmt.Sprintf("scaling-label-%d", time.Now().UnixNano())
		testutil.CreateNamespace(namespace)
		DeferCleanup(testutil.DeleteNamespace, namespace)

		By("storing compatible, metadata-only-template and unsafe legacy objects before mutation is enabled")
		restore := excludeLabelFixtureMutation(namespace)
		historical := map[string]*unstructured.Unstructured{}
		for _, name := range []string{"compatible", "metadata-only-template", "legacy"} {
			obj := scalingLabelFixture(namespace, name)
			Expect(testutil.K8sClient.Create(testutil.Ctx, obj)).To(Succeed())
			Expect(obj.GetLabels()).NotTo(HaveKey(constants.HasScalingAdapterLabelKey))
			historical[name] = obj.DeepCopy()
		}
		restore()

		By("proving actual admission normalizes a legacy metadata patch but preserves compatible specs")
		Eventually(func(g Gomega) {
			obj := historical["legacy"].DeepCopy()
			g.Expect(testutil.K8sClient.Patch(testutil.Ctx, obj, client.RawPatch(types.MergePatchType,
				[]byte(`{"metadata":{"labels":{"example.com/probe":"true"}}}`)), client.DryRunAll)).To(Succeed())
			roles, _, err := unstructured.NestedSlice(obj.Object, "spec", "roles")
			g.Expect(err).NotTo(HaveOccurred())
			strategy, _, err := unstructured.NestedString(roles[0].(map[string]any), "rolloutStrategy", "rollingUpdate", "type")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strategy).To(Equal("InPlaceIfPossible"))
		}, timeout, interval).Should(Succeed())
		for _, name := range []string{"compatible", "metadata-only-template"} {
			obj := historical[name].DeepCopy()
			Expect(testutil.K8sClient.Patch(testutil.Ctx, obj, client.RawPatch(types.MergePatchType,
				[]byte(`{"metadata":{"labels":{"example.com/probe":"true"}}}`)), client.DryRunAll)).To(Succeed())
			Expect(obj.Object["spec"]).To(Equal(historical[name].Object["spec"]))
		}
		invalid := scalingLabelFixture(namespace, "invalid")
		invalid.SetAnnotations(map[string]string{
			constants.GangSchedulingAnnotationKey:             "true",
			constants.RoleInstanceGangSchedulingAnnotationKey: "true",
		})
		Expect(testutil.K8sClient.Create(testutil.Ctx, invalid, client.DryRunAll)).To(MatchError(ContainSubstring("cannot be set simultaneously")))

		gate := installScalingLabelGate(namespace)
		startScalingLabelControllers(namespace)

		By("finishing workload creation, adapter binding and Ready status despite rejected marker writes")
		Eventually(func(g Gomega) {
			for _, name := range []string{"compatible", "metadata-only-template"} {
				g.Expect(gate.denials(name)).To(BeNumerically(">", 0))
			}
			pods := &corev1.PodList{}
			g.Expect(testutil.K8sClient.List(testutil.Ctx, pods, client.InNamespace(namespace))).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(4))
			for i := range pods.Items {
				g.Expect(testutil.UpdatePodStatusOnConflict(testutil.Ctx, &pods.Items[i], func(pod *corev1.Pod) bool {
					if pod.Status.Phase == corev1.PodRunning {
						return true
					}
					testutil.SetPodRunningAndReady(pod)
					return false
				})).To(Succeed())
			}
			for name := range historical {
				rbg := &workloadsv1alpha2.RoleBasedGroup{}
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{Namespace: namespace, Name: name}, rbg)).To(Succeed())
				g.Expect(rbg.Status.ObservedGeneration).To(Equal(rbg.Generation))
				g.Expect(rbg.Status.Conditions).To(ContainElement(And(
					HaveField("Type", "Ready"), HaveField("Status", metav1.ConditionTrue))))
				adapter := &workloadsv1alpha2.RoleBasedGroupScalingAdapter{}
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{Namespace: namespace,
					Name: workloadsv1alpha2.GenerateScalingAdapterName(name, "prefill")}, adapter)).To(Succeed())
				g.Expect(adapter.Status.Phase).To(Equal(constants.AdapterPhaseBound))
				g.Expect(adapter.OwnerReferences).To(ContainElement(And(
					HaveField("UID", rbg.UID), HaveField("Kind", "RoleBasedGroup"), HaveField("Name", rbg.Name))))
			}
		}, timeout, interval).Should(Succeed())

		var before testutil.ScalingAdapterRenderedSnapshot
		Eventually(func(g Gomega) {
			before = testutil.SnapshotScalingAdapterResources(g, namespace)
			g.Expect(before.Workloads).To(HaveLen(4))
			g.Expect(before.Instances).To(HaveLen(4))
			g.Expect(before.Pods).To(HaveLen(4))
			g.Expect(before.Services).To(HaveLen(4))
			g.Expect(before.Revisions).To(HaveLen(11))
			for _, workload := range before.Workloads {
				g.Expect(workload.Status.UpdateRevision).NotTo(BeEmpty())
				g.Expect(workload.Status.CurrentRevision).To(Equal(workload.Status.UpdateRevision))
			}
			for _, instance := range before.Instances {
				g.Expect(instance.Status.UpdateRevision).NotTo(BeEmpty())
				g.Expect(instance.Status.CurrentRevision).To(Equal(instance.Status.UpdateRevision))
			}
		}, timeout, interval).Should(Succeed())
		Eventually(func(g Gomega) {
			current := testutil.SnapshotScalingAdapterResources(g, namespace)
			diff := cmp.Diff(before, current)
			before = current
			g.Expect(diff).To(BeEmpty())
		}, timeout, interval).MustPassRepeatedly(3).Should(Succeed())

		assertUnchanged := func(g Gomega, labeled bool) {
			for name, original := range historical {
				stored := &unstructured.Unstructured{}
				stored.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(original), stored)).To(Succeed())
				g.Expect(stored.Object["spec"]).To(Equal(original.Object["spec"]), name)
				g.Expect(stored.GetGeneration()).To(Equal(original.GetGeneration()), name)
				g.Expect(stored.GetUID()).To(Equal(original.GetUID()), name)
				g.Expect(stored.GetAnnotations()).To(Equal(original.GetAnnotations()), name)
				labels := map[string]string{"example.com/team": "inference"}
				if labeled && name != "legacy" {
					labels[constants.HasScalingAdapterLabelKey] = "true"
				}
				g.Expect(stored.GetLabels()).To(Equal(labels), name)
			}
			g.Expect(cmp.Diff(before, testutil.SnapshotScalingAdapterResources(g, namespace))).To(BeEmpty())
			g.Expect(gate.updates("legacy")).To(BeZero(), "unsafe historical backfill must send no UPDATE")
		}
		Consistently(func(g Gomega) { assertUnchanged(g, false) }, time.Second, interval).Should(Succeed())
		denied := gate.denials("compatible")
		Eventually(func() int { return gate.denials("compatible") }, timeout, interval).Should(BeNumerically(">", denied),
			"failed label writes must remain queued after business reconciliation settles")

		By("recovering through the existing retry queue without editing any RBG or restarting controllers")
		gate.deny.Store(false)
		Eventually(func(g Gomega) { assertUnchanged(g, true) }, timeout, interval).Should(Succeed())
		Consistently(func(g Gomega) { assertUnchanged(g, true) }, 2*time.Second, interval).Should(Succeed())
		selected := &workloadsv1alpha2.RoleBasedGroupList{}
		Expect(testutil.K8sClient.List(testutil.Ctx, selected, client.InNamespace(namespace),
			client.MatchingLabels{constants.HasScalingAdapterLabelKey: "true"})).To(Succeed())
		Expect(selected.Items).To(ConsistOf(HaveField("Name", "compatible"), HaveField("Name", "metadata-only-template")))
		Eventually(func(g Gomega) {
			events := &corev1.EventList{}
			g.Expect(testutil.K8sClient.List(testutil.Ctx, events, client.InNamespace(namespace),
				client.MatchingFields{"reason": "ScalingAdapterLabelBackfillSkipped"})).To(Succeed())
			g.Expect(events.Items).To(HaveLen(1))
			g.Expect(events.Items[0].InvolvedObject.UID).To(Equal(historical["legacy"].GetUID()))
			g.Expect(events.Items[0].Count).To(Equal(int32(1)))
		}, timeout, interval).Should(Succeed())

		By("delivering a Deleted event with the previous object to a label-filtered watch once the label is removed")
		watching, err := client.NewWithWatch(testutil.Cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		watcher, err := watching.Watch(testutil.Ctx, &workloadsv1alpha2.RoleBasedGroupList{}, client.InNamespace(namespace),
			client.MatchingLabels{constants.HasScalingAdapterLabelKey: "true"})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(watcher.Stop)
		obj := &workloadsv1alpha2.RoleBasedGroup{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{Namespace: namespace, Name: "compatible"}, obj)).To(Succeed())
		obj.Spec.Roles[0].ScalingAdapter.Enable = false
		Expect(testutil.K8sClient.Update(testutil.Ctx, obj)).To(Succeed())
		Eventually(func(g Gomega) *workloadsv1alpha2.RoleBasedGroup {
			select {
			case event, open := <-watcher.ResultChan():
				g.Expect(open).To(BeTrue())
				changed, ok := event.Object.(*workloadsv1alpha2.RoleBasedGroup)
				g.Expect(ok).To(BeTrue())
				g.Expect(changed.Name).To(Equal("compatible"))
				// The spec edit arrives first as Modified, while the label is still set.
				if event.Type == watch.Modified && changed.Labels[constants.HasScalingAdapterLabelKey] == "true" {
					return nil
				}
				g.Expect(event.Type).To(Equal(watch.Deleted))
				return changed
			default:
				return nil
			}
		}, timeout, interval).Should(And(
			HaveField("UID", Equal(historical["compatible"].GetUID())),
			HaveField("Labels", HaveKeyWithValue(constants.HasScalingAdapterLabelKey, "true"))))
		live := &workloadsv1alpha2.RoleBasedGroup{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(obj), live)).To(Succeed())
		Expect(live.Labels).NotTo(HaveKey(constants.HasScalingAdapterLabelKey))
	})
})

func scalingLabelFixture(namespace, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	Expect(yaml.Unmarshal([]byte(templateWithoutSpecRBG), &obj.Object)).To(Succeed())
	obj.SetNamespace(namespace)
	obj.SetName(name)
	obj.SetLabels(map[string]string{"example.com/team": "inference"})
	roles, _, err := unstructured.NestedSlice(obj.Object, "spec", "roles")
	Expect(err).NotTo(HaveOccurred())
	prefill := roles[0].(map[string]any)
	delete(prefill, "rolloutStrategy")
	prefill["scalingAdapter"] = map[string]any{"enable": true}
	if name == "legacy" {
		prefill["rolloutStrategy"] = map[string]any{"rollingUpdate": map[string]any{}}
	}
	if name != "metadata-only-template" {
		roles = roles[:1]
	}
	Expect(unstructured.SetNestedSlice(obj.Object, roles, "spec", "roles")).To(Succeed())
	return obj
}

func excludeLabelFixtureMutation(namespace string) func() {
	original := &admissionregistrationv1.MutatingWebhookConfiguration{}
	Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{Name: "mutating-webhook-configuration"}, original)).To(Succeed())
	excluded := original.DeepCopy()
	for i := range excluded.Webhooks {
		excluded.Webhooks[i].NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpNotIn, Values: []string{namespace},
		}}}
	}
	Expect(testutil.K8sClient.Patch(testutil.Ctx, excluded, client.MergeFrom(original))).To(Succeed())
	restored := false
	restore := func() {
		if !restored {
			current := &admissionregistrationv1.MutatingWebhookConfiguration{}
			Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(original), current)).To(Succeed())
			before := current.DeepCopy()
			current.Webhooks = original.Webhooks
			Expect(testutil.K8sClient.Patch(testutil.Ctx, current, client.MergeFrom(before))).To(Succeed())
			restored = true
		}
	}
	DeferCleanup(restore)
	Eventually(func(g Gomega) {
		probe := scalingLabelFixture(namespace, "legacy")
		g.Expect(testutil.K8sClient.Create(testutil.Ctx, probe, client.DryRunAll)).To(Succeed())
		roles, _, err := unstructured.NestedSlice(probe.Object, "spec", "roles")
		g.Expect(err).NotTo(HaveOccurred())
		_, found, err := unstructured.NestedString(roles[0].(map[string]any), "rolloutStrategy", "rollingUpdate", "type")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeFalse())
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	return restore
}

type scalingLabelGate struct {
	deny          atomic.Bool
	mu            sync.Mutex
	deniedByName  map[string]int
	updatesByName map[string]int
}

func (g *scalingLabelGate) Handle(_ context.Context, req admission.Request) admission.Response {
	var obj metav1.PartialObjectMetadata
	if err := json.Unmarshal(req.Object.Raw, &obj); err != nil {
		return admission.Errored(400, err)
	}
	deny := g.deny.Load() && obj.Labels[constants.HasScalingAdapterLabelKey] == "true"
	if req.DryRun == nil || !*req.DryRun {
		g.mu.Lock()
		g.updatesByName[req.Name]++
		if deny {
			g.deniedByName[req.Name]++
		}
		g.mu.Unlock()
	}
	if deny {
		return admission.Denied("scaling label writes temporarily denied")
	}
	return admission.Allowed("")
}

func (g *scalingLabelGate) denials(name string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.deniedByName[name]
}

func (g *scalingLabelGate) updates(name string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.updatesByName[name]
}

func installScalingLabelGate(namespace string) *scalingLabelGate {
	gate := &scalingLabelGate{deniedByName: map[string]int{}, updatesByName: map[string]int{}}
	gate.deny.Store(true)
	path := "/deny-scaling-label-" + namespace
	testutil.TestMgr.GetWebhookServer().Register(path, &admission.Webhook{Handler: gate})
	original := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{Name: "validating-webhook-configuration"}, original)).To(Succeed())
	hook := original.Webhooks[0].DeepCopy()
	hook.Name = "scaling-label.test.rbgs"
	hook.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": namespace}}
	hook.Rules = []admissionregistrationv1.RuleWithOperations{{
		Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.OperationType(admissionv1.Update)},
		Rule:       admissionregistrationv1.Rule{APIGroups: []string{"workloads.x-k8s.io"}, APIVersions: []string{"v1alpha2"}, Resources: []string{"rolebasedgroups"}},
	}}
	endpoint, err := url.Parse(*hook.ClientConfig.URL)
	Expect(err).NotTo(HaveOccurred())
	endpoint.Path = path
	address := endpoint.String()
	hook.ClientConfig.URL = &address
	config := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: namespace}, Webhooks: []admissionregistrationv1.ValidatingWebhook{*hook},
	}
	Expect(testutil.K8sClient.Create(testutil.Ctx, config)).To(Succeed())
	DeferCleanup(func() { Expect(testutil.K8sClient.Delete(testutil.Ctx, config)).To(Succeed()) })
	Eventually(func() error {
		obj := scalingLabelFixture(namespace, "compatible")
		return testutil.K8sClient.Patch(testutil.Ctx, obj, client.RawPatch(types.MergePatchType,
			[]byte(`{"metadata":{"labels":{"rbg.workloads.x-k8s.io/has-scaling-adapter":"true"}}}`)), client.DryRunAll)
	}, 10*time.Second, 100*time.Millisecond).Should(MatchError(ContainSubstring("scaling label writes temporarily denied")))
	return gate
}

func startScalingLabelControllers(namespace string) {
	controllerScheme := runtime.NewScheme()
	Expect(scheme.AddToScheme(controllerScheme)).To(Succeed())
	Expect(workloadsv1alpha2.AddToScheme(controllerScheme)).To(Succeed())
	Expect(apiextensionsv1.AddToScheme(controllerScheme)).To(Succeed())
	mgr, err := ctrl.NewManager(testutil.Cfg, ctrl.Options{
		Scheme: controllerScheme, Metrics: metricsserver.Options{BindAddress: "0"},
		Cache: cache.Options{
			DefaultFieldSelector: fields.OneTermEqualSelector("metadata.namespace", namespace),
			ByObject: map[client.Object]cache.ByObject{
				&corev1.Node{}: {Field: fields.Everything()},
				&apiextensionsv1.CustomResourceDefinition{}:      {Field: fields.Everything()},
				&workloadsv1alpha2.ClusterEngineRuntimeProfile{}: {Field: fields.Everything()},
			},
		},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(fieldindex.RegisterFieldIndexes(mgr.GetCache())).To(Succeed())
	bindings := instancesync.NewNodeBindingStore()
	Expect(testutil.SetupRBGController(mgr, bindings)).To(Succeed())
	Expect(testutil.SetupInstanceSetController(mgr)).To(Succeed())
	Expect(testutil.SetupInstanceController(mgr, bindings)).To(Succeed())
	Expect(testutil.SetupRBGScalingAdapterController(mgr)).To(Succeed())
	ctx, cancel := context.WithCancel(testutil.Ctx)
	done := make(chan error, 1)
	DeferCleanup(func() {
		cancel()
		Eventually(done, 10*time.Second).Should(Receive(Succeed()))
	})
	go func() { done <- mgr.Start(ctx) }()
	syncCtx, cancelSync := context.WithTimeout(ctx, 10*time.Second)
	defer cancelSync()
	Expect(mgr.GetCache().WaitForCacheSync(syncCtx)).To(BeTrue())
}
