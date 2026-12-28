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
	"fmt"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/e2e/framework"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

type exclusiveTopologySnapshot struct {
	ris *workloadsv1alpha2.RoleInstanceSet
	pod *corev1.Pod
	// revisions are the group's ControllerRevisions and roleRevision is the child's role revision
	// label. The fixture sits outside captureAll, so these are the only place the revision
	// stability of this group is checked: a revision can appear, or the label can move through
	// AddGroupAnnotationsToRoleHashes, while the child's UpdateRevision and the pod hash stay put.
	revisions    []string
	roleRevision string
}

// expectExclusiveTopologyUnchanged asserts that the fixture came through a phase untouched. The
// fixture is outside captureAll, so this is the only place its Pod metadata and its revisions are
// compared: a phase can rewrite a Pod annotation, add a ControllerRevision or move the child's role
// revision label while the child's own revision and the Pod's hash stay put.
func expectExclusiveTopologyUnchanged(g gomega.Gomega, before, after exclusiveTopologySnapshot) {
	expectExclusiveTopologyStable(g, before, after)
	g.Expect(after.ris.Generation).To(gomega.Equal(before.ris.Generation))
}

// expectExclusiveTopologyGainedSharedService is the first-upgrade variant for a target whose
// CRD carries RoleInstanceSet.spec.sharedHeadlessService. The upgraded controller writes that
// field into the child, and a spec write is what the generation counts, so it advances by
// exactly one. Everything else in the snapshot still has to be identical: the field describes
// the Service, not the pod template, so the child's revision, the Pod, its hash, its restarts
// and its metadata all stay put. The second run of the same upgrade adds no field and is
// asserted with expectExclusiveTopologyUnchanged, where the generation is strict again.
func expectExclusiveTopologyGainedSharedService(g gomega.Gomega, before, after exclusiveTopologySnapshot) {
	expectExclusiveTopologyStable(g, before, after)
	g.Expect(after.ris.Generation).To(gomega.Equal(before.ris.Generation+1),
		"the shared Service spec is one write to the child, so its generation advances by exactly one")
}

// expectExclusiveTopologyStable is everything expectExclusiveTopologyUnchanged checks except the
// generation, which the two callers above treat differently.
func expectExclusiveTopologyStable(g gomega.Gomega, before, after exclusiveTopologySnapshot) {
	g.Expect(after.ris.UID).To(gomega.Equal(before.ris.UID))
	g.Expect(after.ris.Status.UpdateRevision).To(gomega.Equal(before.ris.Status.UpdateRevision))
	g.Expect(after.pod.UID).To(gomega.Equal(before.pod.UID))
	g.Expect(after.pod.Labels[appsv1.ControllerRevisionHashLabelKey]).To(
		gomega.Equal(before.pod.Labels[appsv1.ControllerRevisionHashLabelKey]))
	g.Expect(podContainerRestarts(after.pod)).To(gomega.Equal(podContainerRestarts(before.pod)))
	g.Expect(podLabelDiff(before.pod.Labels, after.pod.Labels, podLabelMigrationEnabled())).To(
		gomega.BeEmpty(), "the pod labels must not change")
	g.Expect(stringMapDiff(before.pod.Annotations, after.pod.Annotations)).To(
		gomega.BeEmpty(), "the pod annotations must not change")
	g.Expect(after.revisions).To(gomega.Equal(before.revisions),
		"no ControllerRevision may be added")
	g.Expect(after.roleRevision).To(gomega.Equal(before.roleRevision),
		"the role revision label must not move")
	g.Expect(after.roleRevision).ToNot(gomega.BeEmpty(), "the fixture has no role revision label to compare")
}

func createExclusiveTopologyFixture(f *framework.Framework, selectorKey string) *workloadsv1alpha2.RoleBasedGroup {
	// The upgraded anti-affinity would block the rest of the fixtures on a single node.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "up-exclusive-"}}
	gomega.Expect(f.Client.Create(f.Ctx, ns)).To(gomega.Succeed())
	ginkgo.DeferCleanup(func() error { return f.Client.Delete(f.Ctx, ns) })

	rbg := wrappersv2.BuildBasicRoleBasedGroup("up-exclusive", ns.Name).
		WithAnnotations(map[string]string{constants.GroupExclusiveTopologyKey: corev1.LabelHostname}).Obj()
	// Seed the group's own selector label so the affinity rules can place the
	// first Pod before the upgrade.
	rbg.Spec.Roles[0].GetTemplate().Labels = map[string]string{selectorKey: rbg.GenGroupUniqueKey()}
	gomega.Expect(f.Client.Create(f.Ctx, rbg)).To(gomega.Succeed())
	return rbg
}

func captureExclusiveTopology(g gomega.Gomega, f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup, selectorKey string) exclusiveTopologySnapshot {
	role := &rbg.Spec.Roles[0]
	ris := &workloadsv1alpha2.RoleInstanceSet{}
	key := client.ObjectKey{Namespace: rbg.Namespace, Name: rbg.GetWorkloadName(role)}
	g.Expect(f.Client.Get(f.Ctx, key, ris)).To(gomega.Succeed())
	g.Expect(ris.Spec.RoleInstanceTemplate.Components).To(gomega.HaveLen(1))
	wantAffinity := exclusiveTopologyAffinity(rbg, selectorKey)
	g.Expect(ris.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Affinity).To(gomega.Equal(wantAffinity))
	g.Expect(ris.Status.UpdateRevision).NotTo(gomega.BeEmpty())
	g.Expect(ris.Status.CurrentRevision).To(gomega.Equal(ris.Status.UpdateRevision))

	pods := &corev1.PodList{}
	g.Expect(f.Client.List(f.Ctx, pods, client.InNamespace(rbg.Namespace), client.MatchingLabels{
		constants.GroupNameLabelKey: rbg.Name,
	})).To(gomega.Succeed())
	g.Expect(pods.Items).To(gomega.HaveLen(1))
	pod := &pods.Items[0]
	g.Expect(pod.DeletionTimestamp).To(gomega.BeNil())
	g.Expect(podutil.IsPodReady(pod)).To(gomega.BeTrue())
	g.Expect(pod.Spec.Affinity).To(gomega.Equal(wantAffinity))
	g.Expect(pod.Labels).To(gomega.HaveKeyWithValue(selectorKey, rbg.GenGroupUniqueKey()))
	g.Expect(pod.Labels[appsv1.ControllerRevisionHashLabelKey]).NotTo(gomega.BeEmpty())
	return exclusiveTopologySnapshot{
		ris:          ris,
		pod:          pod,
		revisions:    listRevisionsForRBG(g, f, rbg),
		roleRevision: ris.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)],
	}
}

func exclusiveTopologyAffinity(rbg *workloadsv1alpha2.RoleBasedGroup, selectorKey string) *corev1.Affinity {
	group := []string{rbg.GenGroupUniqueKey()}
	return &corev1.Affinity{
		PodAffinity: &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			TopologyKey: corev1.LabelHostname,
			LabelSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: selectorKey, Operator: metav1.LabelSelectorOpIn, Values: group},
			}},
		}}},
		PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			TopologyKey: corev1.LabelHostname,
			LabelSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: selectorKey, Operator: metav1.LabelSelectorOpExists},
				{Key: selectorKey, Operator: metav1.LabelSelectorOpNotIn, Values: group},
			}},
		}}},
	}
}
