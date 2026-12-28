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

package upgrade

import (
	"os"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/e2e/framework"
	"sigs.k8s.io/rbgs/test/utils"
)

// The warmup node-name hop. Releases up to v0.8.0 pinned warmup Pods with
// nodeSelector {kubernetes.io/hostname: <entry>} and stored any nodeNames string;
// the version under test pins them by Node name and validates the entries.
// fxWarmupInvalidNodeName lists a hostname-label style entry that is not a Node
// name. The from-release creates a Pod for it that never schedules; after the
// upgrade the Warmup must enter Failed/InvalidWarmupSpec and that Pod must go.
const (
	fxWarmupInvalidNodeName    = "up-warmup-invalid-node"
	warmupInvalidNodeNameEntry = "Node_1"
)

// warmupNodeNameTargetBuilt reports whether the upgrade target is a source-built
// controller, which is the only target known to carry the warmup node-name
// validation. With RBGS_TO_TAG unset the suite upgrades to the chart's default
// image; on a /release-test published leg that image can predate this change,
// so the warmup hop spec skips there, as requirePodCacheUpgrade does for the Pod
// cache specs.
func warmupNodeNameTargetBuilt() bool { return os.Getenv("RBGS_TO_TAG") != "" }

// createLegacyWarmup writes a Warmup on the from-release and waits for its
// hostname-pinned Pod, returning that Pod's UID.
func createLegacyWarmup(f *framework.Framework, name, nodeName string) types.UID {
	warmup := newNodeWarmup(name, f.Namespace, nodeName)
	warmup.Spec.TargetNodes.ImagePreload = &workloadsv1alpha2.ImagePreloadAction{
		Images: []string{utils.DefaultImage},
	}
	gomega.Expect(f.Client.Create(f.Ctx, warmup)).To(gomega.Succeed())

	var uid types.UID
	gomega.Eventually(func(g gomega.Gomega) {
		pods := listWarmupPods(g, f, name)
		g.Expect(pods).To(gomega.HaveLen(1))
		g.Expect(pods[0].Spec.NodeSelector).To(gomega.HaveKeyWithValue(corev1.LabelHostname, nodeName),
			"the from-release should pin the warmup Pod by the hostname label")
		g.Expect(pods[0].Spec.NodeName).To(gomega.BeEmpty(), "no Node is named %q", nodeName)
		uid = pods[0].UID
	}, utils.Timeout, utils.Interval).Should(gomega.Succeed())
	return uid
}

// expectInvalidNodeNameWarmupFailed asserts the upgraded controller failed the
// pre-upgrade Warmup with InvalidWarmupSpec and deleted its legacy Pod.
func expectInvalidNodeNameWarmupFailed(f *framework.Framework, legacyPod types.UID) {
	gomega.Eventually(func(g gomega.Gomega) {
		live := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		g.Expect(f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxWarmupInvalidNodeName}, live)).
			To(gomega.Succeed())
		g.Expect(live.Status.Phase).To(gomega.Equal(workloadsv1alpha2.WarmupJobPhaseFailed))
		cond := apimeta.FindStatusCondition(live.Status.Conditions, "Failed")
		g.Expect(cond).ToNot(gomega.BeNil())
		g.Expect(cond.Reason).To(gomega.Equal("InvalidWarmupSpec"))
		// The failure path creates no Pods, so once the legacy Pod's deletion
		// completes the Warmup owns none at all, terminating ones included.
		pods := listAllWarmupPods(g, f, fxWarmupInvalidNodeName)
		for _, pod := range pods {
			g.Expect(pod.UID).To(gomega.Equal(legacyPod), "the InvalidWarmupSpec path created warmup Pod %s", pod.Name)
		}
		g.Expect(pods).To(gomega.BeEmpty(), "the legacy warmup Pod was not deleted")
	}, utils.Timeout, utils.Interval).Should(gomega.Succeed())
}

// listAllWarmupPods returns every Pod of the Warmup, terminating ones included.
func listAllWarmupPods(g gomega.Gomega, f *framework.Framework, warmupName string) []corev1.Pod {
	pods := &corev1.PodList{}
	g.Expect(f.Client.List(f.Ctx, pods, client.InNamespace(f.Namespace),
		client.MatchingLabels{constants.WarmupNameLabelKey: warmupName})).To(gomega.Succeed())
	return pods.Items
}

// listWarmupPods returns the Warmup's Pods that are not terminating.
func listWarmupPods(g gomega.Gomega, f *framework.Framework, warmupName string) []corev1.Pod {
	all := listAllWarmupPods(g, f, warmupName)
	live := make([]corev1.Pod, 0, len(all))
	for _, pod := range all {
		if pod.DeletionTimestamp.IsZero() {
			live = append(live, pod)
		}
	}
	return live
}
