/*
Copyright 2027 The RBG Authors.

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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	workloadscontroller "sigs.k8s.io/rbgs/internal/controller/workloads"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/lifecycle"
	instancesync "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/sync"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

// SetupTestEnv installs no webhooks, so these snapshots reach the controller the way a value stored
// before admission covered it would.
var _ = Describe("RoleInstance with an invalid lifecycle snapshot", func() {
	const (
		timeout  = 25 * time.Second
		interval = 250 * time.Millisecond

		drain    = "example.org/drain"
		register = "example.org/register"
		hold     = "example.org/hold"
		podHold  = "example.org/pod-hold"
	)

	var (
		testNs string
		key    client.ObjectKey
		podKey client.ObjectKey
	)

	getInstance := func(g Gomega) *workloadsv1alpha2.RoleInstance {
		instance := &workloadsv1alpha2.RoleInstance{}
		g.Expect(testutil.K8sClient.Get(testutil.Ctx, key, instance)).To(Succeed())
		return instance
	}
	getPod := func(g Gomega) *corev1.Pod {
		pod := &corev1.Pod{}
		g.Expect(testutil.K8sClient.Get(testutil.Ctx, podKey, pod)).To(Succeed())
		return pod
	}
	updateInstance := func(mutate func(*workloadsv1alpha2.RoleInstance)) {
		EventuallyWithOffset(1, func(g Gomega) {
			instance := getInstance(g)
			mutate(instance)
			g.Expect(testutil.K8sClient.Update(testutil.Ctx, instance)).To(Succeed())
		}, timeout, interval).Should(Succeed())
	}

	// expectUntouched applies mutate, which must leave an invalid snapshot, and checks that the failing
	// passes write nothing to the instance or its Pod.
	expectUntouched := func(wantErr string, mutate func(*workloadsv1alpha2.RoleInstance)) {
		instance, pod := getInstance(Default), getPod(Default)
		unchanged := func(g Gomega) {
			expectSameMetadata(g, getInstance(g), instance)
			expectSameMetadata(g, getPod(g), pod)
		}
		updateInstance(mutate)
		Consistently(unchanged, 2*time.Second, interval).Should(Succeed())
		Eventually(func(g Gomega) {
			events := &corev1.EventList{}
			g.Expect(testutil.K8sClient.List(testutil.Ctx, events, client.InNamespace(testNs))).To(Succeed())
			g.Expect(events.Items).To(ContainElement(And(
				HaveField("InvolvedObject.UID", instance.UID),
				HaveField("Type", corev1.EventTypeWarning),
				HaveField("Reason", "InvalidLifecycle"),
				HaveField("Message", ContainSubstring(wantErr)),
			)))
		}, timeout, interval).Should(Succeed())
		// The running controller retries in the background, where its errors only reach the log. A
		// second reconciler on the same manager returns the error of each pass to the test.
		direct := workloadscontroller.NewRoleInstanceReconciler(testutil.TestMgr, instancesync.NewNodeBindingStore())
		for range 2 {
			_, err := direct.Reconcile(testutil.Ctx, reconcile.Request{NamespacedName: key})
			Expect(err).To(MatchError(ContainSubstring(wantErr)))
			unchanged(Default)
		}
	}

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-invalid-lifecycle-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "ri", Namespace: testNs, Finalizers: []string{hold}},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Lifecycle: &workloadsv1alpha2.RoleInstanceLifecycle{
					PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{register: "yes"}},
					PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{drain: "yes"}},
				},
				Components: []workloadsv1alpha2.RoleInstanceComponent{{
					Name: "worker",
					Size: ptr.To[int32](1),
					Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "nginx", Image: "nginx:1.0"}},
					}},
				}},
			},
		}
		key = client.ObjectKeyFromObject(instance)
		Expect(testutil.K8sClient.Create(testutil.Ctx, instance)).To(Succeed())
		DeferCleanup(func() {
			for _, obj := range []client.Object{&workloadsv1alpha2.RoleInstance{}, &corev1.Pod{}} {
				objKey := key
				if _, ok := obj.(*corev1.Pod); ok {
					objKey = podKey
				}
				Eventually(func(g Gomega) {
					err := testutil.K8sClient.Get(testutil.Ctx, objKey, obj)
					if apierrors.IsNotFound(err) {
						return
					}
					g.Expect(err).NotTo(HaveOccurred())
					obj.SetFinalizers(nil)
					g.Expect(testutil.K8sClient.Update(testutil.Ctx, obj)).To(Succeed())
					g.Expect(client.IgnoreNotFound(testutil.K8sClient.Delete(testutil.Ctx, obj))).To(Succeed())
				}, timeout, interval).Should(Succeed())
			}
			testutil.DeleteNamespace(testNs)
		})

		pods := &corev1.PodList{}
		Eventually(func(g Gomega) {
			g.Expect(testutil.K8sClient.List(testutil.Ctx, pods, client.InNamespace(testNs))).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(1))
			g.Expect(getInstance(g).Finalizers).To(ConsistOf(hold, constants.RoleInstancePreDeleteFinalizer))
		}, timeout, interval).Should(Succeed())
		podKey = client.ObjectKeyFromObject(&pods.Items[0])
		Eventually(func() error { return setPodReady(&pods.Items[0], true) }, timeout, interval).Should(Succeed())
		// The pending postReady gives every case a hook state, a signal record and a mirrored signal.
		Eventually(func(g Gomega) {
			instance := getInstance(g)
			g.Expect(instance.Status.ObservedGeneration).To(Equal(instance.Generation))
			g.Expect(instance.Labels).To(HaveKeyWithValue(
				constants.RoleInstanceLifecycleHookStateKey, string(constants.RoleInstanceHookStatePostReady)))
			g.Expect(instance.Labels).To(HaveKeyWithValue(register, "yes"))
			g.Expect(instance.Annotations).To(HaveKey(constants.RoleInstanceLifecycleHookSignalLabelKeys))
			g.Expect(getPod(g).Labels).To(HaveKeyWithValue(register, "yes"))
		}, timeout, interval).Should(Succeed())
	})

	It("keeps protection and signals until the hooks are explicitly removed", func() {
		expectUntouched("reserved prefix", func(instance *workloadsv1alpha2.RoleInstance) {
			instance.Spec.Lifecycle.PreDelete.SignalLabels = map[string]string{constants.RBGPrefix + "fake-state": "yes"}
		})

		updateInstance(func(instance *workloadsv1alpha2.RoleInstance) { instance.Spec.Lifecycle = nil })
		Eventually(func(g Gomega) {
			instance := getInstance(g)
			g.Expect(instance.Finalizers).To(ConsistOf(hold))
			g.Expect(instance.Labels).NotTo(HaveKey(constants.RoleInstanceLifecycleHookStateKey))
			g.Expect(instance.Labels).NotTo(HaveKey(register))
			g.Expect(instance.Annotations).NotTo(HaveKey(constants.RoleInstanceLifecycleHookSignalLabelKeys))
			g.Expect(getPod(g).Labels).NotTo(HaveKey(register))
		}, timeout, interval).Should(Succeed())
	})

	It("holds a pending drain until the snapshot is repaired and acknowledged", func() {
		Eventually(func(g Gomega) {
			pod := getPod(g)
			controllerutil.AddFinalizer(pod, podHold)
			g.Expect(testutil.K8sClient.Update(testutil.Ctx, pod)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		Expect(testutil.K8sClient.Delete(testutil.Ctx, getInstance(Default))).To(Succeed())
		draining := func(g Gomega) {
			instance, pod := getInstance(g), getPod(g)
			g.Expect(instance.DeletionTimestamp).NotTo(BeNil())
			g.Expect(instance.Finalizers).To(ConsistOf(hold, constants.RoleInstancePreDeleteFinalizer))
			g.Expect(instance.Labels).To(HaveKeyWithValue(
				constants.RoleInstanceLifecycleHookStateKey, string(constants.RoleInstanceHookStatePreDelete)))
			g.Expect(instance.Labels).To(HaveKeyWithValue(drain, "yes"))
			g.Expect(pod.Labels).To(HaveKeyWithValue(drain, "yes"))
			g.Expect(pod.Labels).NotTo(HaveKey(register))
			g.Expect(pod.DeletionTimestamp).To(BeNil())
		}
		Eventually(draining, timeout, interval).Should(Succeed())

		expectUntouched("invalid value", func(instance *workloadsv1alpha2.RoleInstance) {
			instance.Spec.Lifecycle.PreDelete.SignalLabels[drain] = strings.Repeat("x", 64)
		})

		// The repair alone is not an acknowledgement.
		updateInstance(func(instance *workloadsv1alpha2.RoleInstance) {
			instance.Spec.Lifecycle.PreDelete.SignalLabels[drain] = "yes"
		})
		Consistently(draining, 2*time.Second, interval).Should(Succeed())

		releaseLifecycleSignal(key, drain)
		terminating := func(g Gomega) {
			instance := getInstance(g)
			g.Expect(instance.Labels).To(HaveKeyWithValue(
				constants.RoleInstanceLifecycleHookStateKey, string(constants.RoleInstanceHookStateTerminating)))
			g.Expect(instance.Finalizers).To(ConsistOf(hold, constants.RoleInstancePreDeleteFinalizer))
			g.Expect(getPod(g).DeletionTimestamp).NotTo(BeNil())
		}
		Eventually(terminating, timeout, interval).Should(Succeed())
		Consistently(terminating, 2*time.Second, interval).Should(Succeed())

		Eventually(func(g Gomega) {
			pod := getPod(g)
			controllerutil.RemoveFinalizer(pod, podHold)
			g.Expect(testutil.K8sClient.Update(testutil.Ctx, pod)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(apierrors.IsNotFound(testutil.K8sClient.Get(testutil.Ctx, podKey, &corev1.Pod{}))).To(BeTrue())
			g.Expect(getInstance(g).Finalizers).To(ConsistOf(hold))
		}, timeout, interval).Should(Succeed())
	})

	It("rejects a direct signal sync without retiring the recorded signals", func() {
		instance, pod := getInstance(Default), getPod(Default)
		invalid := instance.Spec.Lifecycle.DeepCopy()
		invalid.PostReady.SignalLabels = map[string]string{constants.RoleInstanceNameLabelKey: "other"}

		err := lifecycle.NewHookControl(testutil.K8sClient).SyncRuntimeLabels(
			testutil.Ctx, instance.DeepCopy(), invalid, []*corev1.Pod{pod.DeepCopy()})
		// Compare first: a sync that accepted the snapshot would already have changed both objects.
		expectSameMetadata(Default, getInstance(Default), instance)
		expectSameMetadata(Default, getPod(Default), pod)
		Expect(err).To(MatchError(ContainSubstring("reserved prefix")))
	})
})

// expectSameMetadata compares the metadata the lifecycle protocol owns or depends on. It leaves out the
// resourceVersion, generation and managedFields, which status writes and the test's own edits change.
func expectSameMetadata(g Gomega, got, want client.Object) {
	type metadata struct {
		UID                 types.UID
		Labels, Annotations map[string]string
		Finalizers          []string
		DeletionTimestamp   *metav1.Time
	}
	normalize := func(obj client.Object) metadata {
		return metadata{obj.GetUID(), obj.GetLabels(), obj.GetAnnotations(), obj.GetFinalizers(), obj.GetDeletionTimestamp()}
	}
	g.Expect(normalize(got)).To(Equal(normalize(want)))
}
