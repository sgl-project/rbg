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

package rbgs_rolling

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha1 "sigs.k8s.io/rbgs/api/workloads/v1alpha1"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	workloadscontroller "sigs.k8s.io/rbgs/internal/controller/workloads"
	"sigs.k8s.io/rbgs/pkg/inplace/pod/inplaceupdate"
	"sigs.k8s.io/rbgs/pkg/scheduler"
	"sigs.k8s.io/rbgs/pkg/utils"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

var _ = Describe("RoleBasedGroupSet rolling update", func() {
	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-rbgs-rolling-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	// The v1alpha1 coordination migration writer was removed in v0.10.0. What
	// remains under test is that a v1alpha2 set carries the conversion annotation
	// onto its children without treating it as template drift.
	DescribeTable("carries the converted v1alpha1 coordination annotation without policy migration",
		func(strategy workloadsv1alpha2.GroupUpdateStrategyType) {
			setName := "rbgs-coordination"
			base := buildRollingSet(setName, testNs, 2, 0, 1, 0, 1)
			base.Spec.RolloutStrategy.Type = strategy
			legacy := &workloadsv1alpha1.RoleBasedGroupSet{}
			Expect(legacy.ConvertFrom(base.DeepCopy())).To(Succeed())
			roles := []string{legacy.Spec.Template.Roles[0].Name}
			convert := func(skew string) *workloadsv1alpha2.RoleBasedGroupSet {
				legacy.Spec.Template.CoordinationRequirements = []workloadsv1alpha1.Coordination{{
					Name: "rollout-and-scaling", Roles: roles,
					Strategy: &workloadsv1alpha1.CoordinationStrategy{
						RollingUpdate: &workloadsv1alpha1.CoordinationRollingUpdate{
							MaxSkew: ptr.To(skew), Partition: ptr.To("0%"), MaxUnavailable: ptr.To("100%"),
						},
						Scaling: &workloadsv1alpha1.CoordinationScaling{
							MaxSkew: ptr.To(skew), Progression: ptr.To(workloadsv1alpha1.OrderScheduled),
						},
					},
				}}
				// No conversion webhook runs in this suite: exercise the real converter explicitly, not webhook E2E.
				hub := &workloadsv1alpha2.RoleBasedGroupSet{}
				Expect(legacy.ConvertTo(hub)).To(Succeed())
				return hub
			}
			wantSkew := "10%"
			set := convert(wantSkew)
			Expect(set.Spec.RolloutStrategy).To(Equal(base.Spec.RolloutStrategy))
			coordinationKey := constants.ConversionV1alpha1CoordinationAnnotationKey
			stashKey := constants.ConversionV1alpha1PodGroupPolicyAnnotationKey
			wantCoordination := set.Spec.GroupTemplate.Annotations[coordinationKey]
			Expect(wantCoordination).NotTo(BeEmpty())
			set.Spec.GroupTemplate.Labels = map[string]string{"ordinary": "stable"}
			set.Spec.GroupTemplate.Annotations["ordinary"] = "stable"
			Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())

			assertChildren := func(g Gomega) {
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(2))
				for _, child := range children {
					g.Expect(child.Annotations).To(HaveKeyWithValue(coordinationKey, wantCoordination))
				}
			}
			Eventually(assertChildren, timeout, interval).Should(Succeed())
			oldRevision := waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision
			before := fetchChildren(testNs, setName)
			patchChild := func(mutate func(*workloadsv1alpha2.RoleBasedGroup)) {
				Eventually(func() error {
					child := &workloadsv1alpha2.RoleBasedGroup{}
					if err := testutil.K8sClient.Get(testutil.Ctx,
						client.ObjectKey{Namespace: testNs, Name: childName(setName, 0)}, child); err != nil {
						return err
					}
					original := child.DeepCopy()
					mutate(child)
					return testutil.K8sClient.Patch(testutil.Ctx, child,
						client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
				}, timeout, interval).Should(Succeed())
			}
			const childOnlyStash = `{"kubeScheduling":{"scheduleTimeoutSeconds":30}}`
			Expect(set.Spec.GroupTemplate.Annotations).NotTo(HaveKey(stashKey))
			patchChild(func(child *workloadsv1alpha2.RoleBasedGroup) {
				child.Annotations[stashKey] = childOnlyStash
			})

			By("updating only coordination intent, including the child below partition")
			wantSkew = "20%"
			wantCoordination = convert(wantSkew).Spec.GroupTemplate.Annotations[coordinationKey]
			Expect(wantCoordination).NotTo(Equal(set.Spec.GroupTemplate.Annotations[coordinationKey]))
			updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
				set.Spec.GroupTemplate.Annotations[coordinationKey] = wantCoordination
			})
			assertUnchanged := func(g Gomega) {
				assertChildren(g)
				current := mustFetchSet(testNs, setName)
				g.Expect(current.Status.ObservedGeneration).To(BeNumerically(">=", current.Generation))
				g.Expect(current.Status.CurrentRevision).To(Equal(oldRevision))
				g.Expect(current.Status.UpdateRevision).To(Equal(oldRevision))
				g.Expect(current.Spec.RolloutStrategy.Partition).To(Equal(ptr.To(intstr.FromInt32(1))))
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(2))
				for ordinal, original := range before {
					g.Expect(children).To(HaveKey(ordinal))
					child := children[ordinal]
					g.Expect(child.UID).To(Equal(original.UID))
					g.Expect(child.Spec).To(Equal(original.Spec))
					g.Expect(child.Generation).To(Equal(original.Generation))
					g.Expect(child.Labels).To(Equal(original.Labels))
					g.Expect(child.Annotations).To(HaveKeyWithValue("ordinary", "stable"))
				}
				g.Expect(children[0].Annotations).To(HaveKeyWithValue(stashKey, childOnlyStash))
				revisions := &appsv1.ControllerRevisionList{}
				g.Expect(testutil.K8sClient.List(testutil.Ctx, revisions, client.InNamespace(testNs),
					client.MatchingLabels{constants.GroupSetNameLabelKey: setName})).To(Succeed())
				g.Expect(revisions.Items).To(HaveLen(1))
				g.Expect(revisions.Items[0].Name).To(Equal(oldRevision))
			}
			Eventually(assertUnchanged, timeout, interval).Should(Succeed())
			Consistently(assertUnchanged, 3*time.Second, interval).Should(Succeed())

			By("not treating coordination annotation drift as template drift")
			for _, remove := range []bool{true, false} {
				patchChild(func(child *workloadsv1alpha2.RoleBasedGroup) {
					if remove {
						delete(child.Annotations, coordinationKey)
					} else {
						child.Annotations[coordinationKey] = set.Spec.GroupTemplate.Annotations[coordinationKey]
					}
				})
				Eventually(assertUnchanged, timeout, interval).Should(Succeed())
				Consistently(assertUnchanged, 3*time.Second, interval).Should(Succeed())
			}

			if strategy == workloadsv1alpha2.RecreateStrategyType {
				By("retaining current coordination intent during a normal spec rollout")
				updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
					setTemplateImage(set, updatedImage)
					set.Spec.RolloutStrategy.Partition = ptr.To(intstr.FromInt32(0))
				})
				newRevision := waitUpdateRevision(testNs, setName, oldRevision)
				final := waitRollout(testNs, setName, rolloutComplete)
				Expect(final.Status.CurrentRevision).To(Equal(newRevision))
				Eventually(assertChildren, timeout, interval).Should(Succeed())
				for ordinal, child := range fetchChildren(testNs, setName) {
					Expect(child.UID).NotTo(Equal(before[ordinal].UID))
					Expect(child.Labels[constants.GroupSetRevisionLabelKey]).To(Equal(newRevision))
					Expect(childImage(child)).To(Equal(updatedImage))
					Expect(child.Labels).To(HaveKeyWithValue("ordinary", "stable"))
					Expect(child.Annotations).To(HaveKeyWithValue("ordinary", "stable"))
					Expect(child.Annotations).To(HaveKeyWithValue(coordinationKey, wantCoordination))
				}
			}
		},
		Entry("Recreate", workloadsv1alpha2.RecreateStrategyType),
		Entry("InPlaceUpdate", workloadsv1alpha2.InPlaceUpdateStrategyType),
	)

	DescribeTable("falls back to maxUnavailable=1 when both budgets resolve to zero",
		func(maxUnavailable string) {
			setName := "rbgs-zero-budget"
			set := buildRollingSet(setName, testNs, 3, 1, 0, 0, 0)
			set.Spec.RolloutStrategy.MaxUnavailable = ptr.To(intstr.FromString(maxUnavailable))
			set.Spec.RolloutStrategy.MaxSurge = ptr.To(intstr.FromString("0%"))
			Expect(testutil.K8sClient.Create(testutil.Ctx, set)).Should(Succeed())
			initial := waitRollout(testNs, setName, rolloutComplete)
			oldRevision := initial.Status.CurrentRevision
			Expect(oldRevision).To(Equal(initial.Status.UpdateRevision))
			Expect(initial.Status.UpdatedReplicas).To(Equal(int32(3)))
			Expect(initial.Status.ExpectedUpdatedReplicas).To(Equal(int32(3)))
			for _, child := range fetchChildren(testNs, setName) {
				Expect(child.Labels[constants.GroupSetRevisionLabelKey]).To(Equal(oldRevision))
			}
			revisions := &appsv1.ControllerRevisionList{}
			Expect(testutil.K8sClient.List(testutil.Ctx, revisions, client.InNamespace(testNs),
				client.MatchingLabels{constants.GroupSetNameLabelKey: setName})).Should(Succeed())
			Expect(revisions.Items).To(HaveLen(1))
			Expect(revisions.Items[0].Name).To(Equal(oldRevision))

			updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
				setTemplateImage(set, updatedImage)
			})
			newRevision := waitUpdateRevision(testNs, setName, oldRevision)

			// Withhold each replacement's Pod readiness to expose the effective delete budget.
			for ordinal := 2; ordinal >= 0; ordinal-- {
				child := waitChildRevision(testNs, setName, ordinal, newRevision)
				Expect(childImage(child)).To(Equal(updatedImage))
				Eventually(func(g Gomega) {
					set := mustFetchSet(testNs, setName)
					g.Expect(set.Status.ReadyReplicas).To(Equal(int32(2)))
					g.Expect(set.Status.UpdatedReplicas).To(Equal(int32(3 - ordinal)))
				}, timeout, interval).Should(Succeed())
				Consistently(func(g Gomega) {
					children := fetchChildren(testNs, setName)
					g.Expect(children).To(HaveLen(3))
					for lower := 0; lower < ordinal; lower++ {
						g.Expect(children).To(HaveKey(lower))
						g.Expect(children[lower].Labels[constants.GroupSetRevisionLabelKey]).To(Equal(oldRevision))
					}
					set := mustFetchSet(testNs, setName)
					g.Expect(set.Status.CurrentRevision).To(Equal(oldRevision))
					g.Expect(set.Status.Replicas).To(Equal(int32(3)))
					g.Expect(set.Status.ReadyReplicas).To(Equal(int32(2)))
					g.Expect(set.Status.UpdatedReplicas).To(Equal(int32(3 - ordinal)))
					g.Expect(set.Spec.RolloutStrategy.MaxUnavailable.String()).To(Equal(maxUnavailable))
					g.Expect(set.Spec.RolloutStrategy.MaxSurge.String()).To(Equal("0%"))
					g.Expect(rollingState(set)).To(Equal(rolloutInProgress))
				}, 3*time.Second, interval).Should(Succeed())
				waitChildReady(testNs, childName(setName, ordinal))
			}

			final := waitRollout(testNs, setName, rolloutComplete)
			Expect(final.Status.CurrentRevision).To(Equal(newRevision))
			Expect(final.Status.UpdatedReadyReplicas).To(Equal(int32(3)))
		},
		// This suite has no webhook: explicit zero exercises persisted-object fallback,
		// not admission acceptance of a newly submitted zero-budget strategy.
		Entry("legacy explicit zero percentages without admission", "0%"),
		Entry("a positive unavailable percentage rounds down to zero", "1%"),
	)

	It("returns the completed revision after reclaiming a surge group", func() {
		setName := "rbgs-surge-cleanup"
		set := buildRollingSet(setName, testNs, 2, 1, 0, 1, 0)
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		initial := waitRollout(testNs, setName, rolloutComplete)
		updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
			setTemplateImage(set, updatedImage)
		})
		target := waitUpdateRevision(testNs, setName, initial.Status.CurrentRevision)
		final := waitRollout(testNs, setName, rolloutComplete)
		Expect(final.Status.CurrentRevision).To(Equal(target))
		Expect(final.Status.Replicas).To(Equal(*set.Spec.Replicas))
	})

	It("does not reopen a finished rollout when a group is deleted", func() {
		setName := "rbgs-fault"
		Expect(testutil.K8sClient.Create(testutil.Ctx,
			buildRollingSet(setName, testNs, 2, 1, 1, 0, 0))).Should(Succeed())
		revision := waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision
		deletedUID := deleteChild(testNs, setName, 1)

		Consistently(func() (string, error) {
			return rollingStateOf(testNs, setName)
		}, 5*time.Second, interval).Should(Equal(rolloutComplete))

		rebuilt := waitChildRevision(testNs, setName, 1, revision)
		Expect(rebuilt.UID).NotTo(Equal(deletedUID))
		Eventually(func() int32 {
			return mustFetchSet(testNs, setName).Status.ReadyReplicas
		}, timeout, interval).Should(Equal(int32(1)))
		Consistently(func(g Gomega) {
			set := mustFetchSet(testNs, setName)
			g.Expect(set.Status.ReadyReplicas).To(Equal(int32(1)))
			g.Expect(set.Status.CurrentRevision).To(Equal(revision))
			g.Expect(set.Status.UpdateRevision).To(Equal(revision))
			g.Expect(rollingState(set)).To(Equal(rolloutComplete))
		}, 3*time.Second, interval).Should(Succeed())

		set := waitRollout(testNs, setName, rolloutComplete)
		Expect(set.Status.CurrentRevision).To(Equal(revision))
		Expect(set.Status.UpdateRevision).To(Equal(revision))
	})

	DescribeTable("repairs an identity label of a ready group in place", func(label string, maxUnavailable int32) {
		setName := "rbgs-identity-label"
		Expect(testutil.K8sClient.Create(testutil.Ctx,
			buildRollingSet(setName, testNs, 2, 1, maxUnavailable, 1, 0))).Should(Succeed())
		waitRollout(testNs, setName, rolloutComplete)
		child := fetchChildren(testNs, setName)[1]
		Expect(child).NotTo(BeNil())
		uid := child.UID
		want := child.Labels[label]
		Expect(want).NotTo(BeEmpty())
		base := child.DeepCopy()
		delete(child.Labels, label)
		Expect(testutil.K8sClient.Patch(testutil.Ctx, child, client.MergeFrom(base))).Should(Succeed())

		Eventually(func(g Gomega) {
			got := &workloadsv1alpha2.RoleBasedGroup{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx,
				client.ObjectKey{Namespace: testNs, Name: childName(setName, 1)}, got)).To(Succeed())
			g.Expect(got.Labels).To(HaveKeyWithValue(label, want))
			g.Expect(got.UID).To(Equal(uid))
		}, timeout, interval).Should(Succeed())
		set := waitRollout(testNs, setName, rolloutComplete)
		Expect(set.Status.Replicas).To(Equal(int32(2)))
		Expect(fetchChildren(testNs, setName)).To(HaveLen(2))
	},
		// The name still maps to the ordinal, so the label is repaired whether or not a delete budget is
		// available; with maxUnavailable=1 the group used to be deleted and rebuilt.
		Entry("ordinal label, maxUnavailable 0", constants.GroupSetIndexLabelKey, int32(0)),
		Entry("ordinal label, maxUnavailable 1", constants.GroupSetIndexLabelKey, int32(1)),
		// Without the set-name label the group isn't listed at all, so no delete budget reaches it.
		Entry("set-name label, maxUnavailable 0", constants.GroupSetNameLabelKey, int32(0)),
		Entry("set-name label, maxUnavailable 1", constants.GroupSetNameLabelKey, int32(1)),
	)

	DescribeTable("paces role scaling until downstream workloads are ready", func(strategy workloadsv1alpha2.GroupUpdateStrategyType, pattern constants.InstancePatternType) {
		setName := "rbgs-scaling"
		set := buildRollingSet(setName, testNs, 3, 1, 1, 0, 1)
		set.Spec.RolloutStrategy.Type = strategy
		for i := range set.Spec.GroupTemplate.Spec.Roles {
			role := &set.Spec.GroupTemplate.Spec.Roles[i]
			role.Annotations = map[string]string{constants.RoleInstancePatternKey: string(pattern)}
			role.StandalonePattern.Template.Spec.TerminationGracePeriodSeconds = ptr.To(int64(0))
		}
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).Should(Succeed())
		initial := waitRollout(testNs, setName, rolloutComplete)
		oldRevision := initial.Status.CurrentRevision
		initialChildren := fetchChildren(testNs, setName)

		updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
			for i := range set.Spec.GroupTemplate.Spec.Roles {
				set.Spec.GroupTemplate.Spec.Roles[i].Replicas = ptr.To(int32(2))
			}
		})
		newRevision := waitUpdateRevision(testNs, setName, oldRevision)
		for ordinal := 2; ordinal >= 1; ordinal-- {
			child := waitChildRevision(testNs, setName, ordinal, newRevision)
			Expect(child.UID).To(Equal(initialChildren[ordinal].UID))
			assertBlocked := func(g Gomega) {
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(3))
				for lower := 0; lower < ordinal; lower++ {
					g.Expect(children).To(HaveKey(lower))
					g.Expect(children[lower].Labels[constants.GroupSetRevisionLabelKey]).To(Equal(oldRevision))
					g.Expect(*children[lower].Spec.Roles[0].Replicas).To(Equal(int32(1)))
				}
				for index, initialChild := range initialChildren {
					g.Expect(children[index].UID).To(Equal(initialChild.UID))
				}
				current := children[ordinal]
				g.Expect(current.Status.ObservedRolloutRequest).NotTo(Equal(current.Annotations[constants.RolloutRequestAnnotationKey]))
				pods := &corev1.PodList{}
				g.Expect(testutil.K8sClient.List(testutil.Ctx, pods, client.InNamespace(testNs),
					client.MatchingLabels{constants.GroupNameLabelKey: current.Name})).To(Succeed())
				g.Expect(pods.Items).To(HaveLen(2))
				g.Expect(pods.Items).To(ContainElement(HaveField("Status.Phase", corev1.PodPending)))
				set := mustFetchSet(testNs, setName)
				g.Expect(set.Status.ReadyReplicas).To(Equal(int32(2)))
				g.Expect(set.Status.CurrentRevision).To(Equal(oldRevision))
			}
			Eventually(assertBlocked, timeout, interval).Should(Succeed())
			Consistently(assertBlocked, 3*time.Second, interval).Should(Succeed())
			waitChildReady(testNs, child.Name)
		}
		partitioned := waitRollout(testNs, setName, "False=PartitionComplete")
		Expect(partitioned.Status.UpdatedReadyReplicas).To(Equal(int32(2)))
		Expect(partitioned.Status.CurrentRevision).To(Equal(oldRevision))

		updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
			set.Spec.RolloutStrategy.Partition = ptr.To(intstr.FromInt32(0))
		})
		waitChildRevision(testNs, setName, 0, newRevision)
		final := waitRollout(testNs, setName, rolloutComplete)
		Expect(final.Status.CurrentRevision).To(Equal(newRevision))
		Expect(final.Status.UpdatedReadyReplicas).To(Equal(int32(3)))
		for index, child := range fetchChildren(testNs, setName) {
			Expect(child.UID).To(Equal(initialChildren[index].UID))
		}
	},
		Entry("InPlaceUpdate stateful role replica changes", workloadsv1alpha2.InPlaceUpdateStrategyType, constants.StatefulPattern),
		Entry("InPlaceUpdate stateless role replica changes", workloadsv1alpha2.InPlaceUpdateStrategyType, constants.StatelessPattern),
		Entry("Recreate stateful role replica changes", workloadsv1alpha2.RecreateStrategyType, constants.StatefulPattern),
		Entry("Recreate stateless role replica changes", workloadsv1alpha2.RecreateStrategyType, constants.StatelessPattern),
	)

	Describe("recovery under a revised budget", func() {
		const setName = "rbgs-recovery"

		expectServing := func(g Gomega, child *workloadsv1alpha2.RoleBasedGroup, uid types.UID) {
			g.Expect(child).NotTo(BeNil())
			g.Expect(child.UID).To(Equal(uid))
			g.Expect(child.DeletionTimestamp).To(BeNil())
			g.Expect(meta.IsStatusConditionTrue(child.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))).To(BeTrue())
		}

		// Withhold surge readiness until we have checked every serving base group.
		warmSurge := func(before map[int]*workloadsv1alpha2.RoleBasedGroup, target string) types.UID {
			surge := waitChildRevision(testNs, setName, len(before), target)
			Consistently(func(g Gomega) {
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(len(before) + 1))
				for index, old := range before {
					expectServing(g, children[index], old.UID)
				}
			}, 2*time.Second, interval).Should(Succeed())
			waitChildReady(testNs, surge.Name)
			return surge.UID
		}

		type recovery struct {
			legacy          bool
			missingProfile  bool
			readyExtra      bool
			workerPartition *intstr.IntOrString
			coordination    *workloadsv1alpha2.RollingUpdateCoordinationStrategy
			pausedImage     string
			partition       int
		}
		expectHeld := func(g Gomega, child *workloadsv1alpha2.RoleBasedGroup, uid types.UID, revision string, tc recovery) {
			expectServing(g, child, uid)
			if revision == "" {
				g.Expect(child.Annotations).NotTo(HaveKey(constants.RolloutRequestAnnotationKey))
			} else {
				g.Expect(child.Labels[constants.GroupSetRevisionLabelKey]).To(Equal(revision))
				g.Expect(child.Annotations).To(HaveKey(constants.RolloutRequestAnnotationKey))
				g.Expect(child.Status.ObservedRolloutRequest).NotTo(Equal(child.Annotations[constants.RolloutRequestAnnotationKey]))
			}
			g.Expect(meta.IsStatusConditionTrue(child.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))).To(BeTrue())
			progress := meta.FindStatusCondition(child.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
			g.Expect(progress).NotTo(BeNil())
			g.Expect(progress.ObservedGeneration).To(Equal(child.Generation))
			switch {
			case tc.missingProfile:
				g.Expect(progress.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(progress.Message).To(ContainSubstring("missing-profile"))
			case tc.workerPartition != nil:
				g.Expect(progress.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(progress.Reason).To(Equal(constants.ProgressingReasonRoleInstanceSetUpdated))
			default:
				g.Expect(progress.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(progress.Reason).To(Equal(constants.ProgressingReasonPaused))
			}
		}

		// Retries can change Progressing between observations without changing the held workload.
		expectRetained := func(g Gomega, child, before *workloadsv1alpha2.RoleBasedGroup) {
			expectServing(g, child, before.UID)
			g.Expect(child.Generation).To(Equal(before.Generation))
			g.Expect(child.Labels[constants.GroupSetRevisionLabelKey]).To(Equal(before.Labels[constants.GroupSetRevisionLabelKey]))
			g.Expect(child.Annotations[constants.RolloutRequestAnnotationKey]).To(Equal(before.Annotations[constants.RolloutRequestAnnotationKey]))
			g.Expect(child.Status.ObservedRolloutRequest).To(Equal(before.Status.ObservedRolloutRequest))
			g.Expect(meta.IsStatusConditionTrue(child.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))).To(BeTrue())
		}

		waitInPlaceUpdateStarted := func(child, before *workloadsv1alpha2.RoleBasedGroup) {
			Expect(child.UID).To(Equal(before.UID))
			request := child.Annotations[constants.RolloutRequestAnnotationKey]
			Expect(request).NotTo(BeEmpty())
			Expect(request).NotTo(Equal(before.Annotations[constants.RolloutRequestAnnotationKey]))
			Eventually(func(g Gomega) {
				pods := &corev1.PodList{}
				g.Expect(testutil.K8sClient.List(testutil.Ctx, pods, client.InNamespace(testNs),
					client.MatchingLabels{constants.GroupNameLabelKey: child.Name, constants.RoleNameLabelKey: "test-role"})).To(Succeed())
				g.Expect(pods.Items).To(HaveLen(1))
				pod := &pods.Items[0]
				g.Expect(pod.DeletionTimestamp).To(BeNil())
				g.Expect(pod.Spec.Containers[0].Image).To(Equal(updatedImage))
				g.Expect(podConditionStatus(pod, constants.InPlaceUpdateReady)).To(Equal(corev1.ConditionFalse))
			}, timeout, interval).Should(Succeed())
		}

		waitPartitionComplete := func() {
			Eventually(func() (string, error) { return rollingStateOf(testNs, setName) }, timeout, interval).Should(Equal("False=PartitionComplete"))
		}

		startHeldRollout := func(replicas, partition int32, tc recovery) (map[int]*workloadsv1alpha2.RoleBasedGroup, string) {
			set := buildRollingSet(setName, testNs, replicas, 1, replicas, 0, partition)
			if tc.legacy {
				set.Spec.RolloutStrategy = nil
			} else {
				set.Spec.RolloutStrategy.Type = workloadsv1alpha2.InPlaceUpdateStrategyType
			}
			if tc.coordination != nil {
				roles := set.Spec.GroupTemplate.Spec.Roles
				if tc.coordination.Partition != nil {
					roles[0].Replicas = ptr.To(int32(2))
				}
				peer := roles[0].DeepCopy()
				peer.Name = "peer"
				peer.Replicas = ptr.To(int32(2))
				set.Spec.GroupTemplate.Spec.Roles = append(roles, *peer)
				for i := range int(replicas) {
					policy := &workloadsv1alpha2.CoordinatedPolicy{ObjectMeta: metav1.ObjectMeta{Name: childName(setName, i), Namespace: testNs}}
					policy.Spec.Policies = []workloadsv1alpha2.CoordinatedPolicyRule{{
						Name: "together", Roles: []string{roles[0].Name, peer.Name},
						Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{RollingUpdate: tc.coordination},
					}}
					Expect(testutil.K8sClient.Create(testutil.Ctx, policy)).To(Succeed())
				}
			}
			Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
			if partition == 0 && !tc.legacy {
				waitRollout(testNs, setName, rolloutComplete)
			} else {
				// During scale-down, leave ordinal 0 unavailable.
				for index := int(partition); index < int(replicas); index++ {
					waitChildReady(testNs, childName(setName, index))
				}
			}
			before := fetchChildren(testNs, setName)
			Expect(before).To(HaveLen(int(replicas)))
			updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
				setTemplateImage(set, updatedImage)
				role := &set.Spec.GroupTemplate.Spec.Roles[0]
				if tc.missingProfile {
					role.EngineRuntimes = []workloadsv1alpha2.EngineRuntime{{ProfileName: "missing-profile"}}
					return
				}
				role.RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
					Type:          workloadsv1alpha2.RollingUpdateStrategyType,
					RollingUpdate: &workloadsv1alpha2.RollingUpdate{Paused: tc.workerPartition == nil, Partition: tc.workerPartition},
				}
			})
			var pending string
			if !tc.legacy {
				pending = waitUpdateRevision(testNs, setName, before[int(partition)].Labels[constants.GroupSetRevisionLabelKey])
			}
			Eventually(func(g Gomega) {
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(len(before)))
				if tc.legacy && partition > 0 {
					g.Expect(children[0].Spec.Roles[0].EngineRuntimes).NotTo(BeEmpty())
					g.Expect(children[0].Annotations).NotTo(HaveKey(constants.RolloutRequestAnnotationKey))
				}
				for index := int(partition); index < len(before); index++ {
					child := children[index]
					if tc.coordination != nil {
						g.Expect(child).NotTo(BeNil())
						g.Expect(simulateChildKubelet(testNs, child.Name, true)).To(Succeed())
						worker, found := child.GetRoleStatus("test-role")
						g.Expect(found).To(BeTrue())
						g.Expect(worker.UpdatedReplicas).To(BeZero())
						g.Expect(worker.ReadyReplicas).To(Equal(*set.Spec.GroupTemplate.Spec.Roles[0].Replicas))
						peer, found := child.GetRoleStatus("peer")
						g.Expect(found).To(BeTrue())
						g.Expect(peer.UpdatedReplicas).To(Equal(int32(1)))
						g.Expect(peer.ReadyReplicas).To(Equal(int32(2)))
					}
					expectHeld(g, child, before[index].UID, pending, tc)
				}
				before = children
			}, timeout, interval).Should(Succeed())
			return before, pending
		}

		maxSkew := &workloadsv1alpha2.RollingUpdateCoordinationStrategy{MaxSkew: ptr.To(intstr.FromString("50%"))}
		DescribeTable("recovers two serving groups one at a time", func(strategy workloadsv1alpha2.GroupUpdateStrategyType, tc recovery) {
			before, pending := startHeldRollout(2, 0, tc)
			updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
				role := &set.Spec.GroupTemplate.Spec.Roles[0]
				switch {
				case tc.missingProfile:
					role.EngineRuntimes = nil
				case tc.workerPartition != nil:
					role.RolloutStrategy.RollingUpdate.Partition = ptr.To(intstr.FromInt(0))
				case tc.pausedImage != "":
					setTemplateImage(set, tc.pausedImage)
				default:
					role.RolloutStrategy.RollingUpdate.Paused = false
				}
				if strategy == workloadsv1alpha2.RecreateStrategyType {
					set.Spec.RolloutStrategy = wrappersv2.BuildRecreateRolloutStrategy(0, 1, int32(tc.partition))
				} else {
					set.Spec.RolloutStrategy = wrappersv2.BuildRecreateRolloutStrategy(1, 0, int32(tc.partition))
					set.Spec.RolloutStrategy.Type = strategy
				}
			})
			target := waitUpdateRevision(testNs, setName, pending)
			var surgeUID types.UID
			if strategy == workloadsv1alpha2.RecreateStrategyType {
				surgeUID = warmSurge(before, target)
			}
			first := 1
			if tc.missingProfile && tc.partition == 0 {
				// The two blockers can be observed in either order.
				Eventually(func() bool {
					for i, child := range fetchChildren(testNs, setName) {
						if (i == 0 || i == 1) && child.Labels[constants.GroupSetRevisionLabelKey] == target {
							first = i
							return true
						}
					}
					return false
				}, timeout, interval).Should(BeTrue())
			}
			for _, ordinal := range []int{first, 1 - first} {
				if ordinal < tc.partition {
					continue
				}
				child := waitChildRevision(testNs, setName, ordinal, target)
				if strategy == workloadsv1alpha2.InPlaceUpdateStrategyType {
					waitInPlaceUpdateStarted(child, before[ordinal])
				} else {
					Expect(child.UID).NotTo(Equal(before[ordinal].UID))
					expectServing(Default, fetchChildren(testNs, setName)[2], surgeUID)
					if tc.pausedImage != "" {
						Expect(child.Spec.Roles[0].RolloutStrategy.RollingUpdate.Paused).To(BeTrue())
						Expect(childImage(child)).To(Equal(tc.pausedImage))
					}
				}
				if ordinal == first {
					Consistently(func(g Gomega) {
						children := fetchChildren(testNs, setName)
						expectRetained(g, children[1-first], before[1-first])
						if strategy == workloadsv1alpha2.InPlaceUpdateStrategyType {
							g.Expect(children[first]).NotTo(BeNil())
							g.Expect(children[first].Status.ObservedRolloutRequest).NotTo(Equal(child.Annotations[constants.RolloutRequestAnnotationKey]))
						}
					}, 2*time.Second, interval).Should(Succeed())
				}
				Eventually(func(g Gomega) {
					g.Expect(simulateChildKubelet(testNs, child.Name, true)).To(Succeed())
					if strategy == workloadsv1alpha2.InPlaceUpdateStrategyType {
						current := fetchChildren(testNs, setName)[ordinal]
						g.Expect(current).NotTo(BeNil())
						g.Expect(current.Status.ObservedRolloutRequest).To(Equal(child.Annotations[constants.RolloutRequestAnnotationKey]))
					}
				}, timeout, interval).Should(Succeed())
				waitChildReady(testNs, child.Name)
			}
			if tc.partition == 1 {
				waitPartitionComplete()
				children := fetchChildren(testNs, setName)
				Expect(children).NotTo(HaveKey(2))
				expectRetained(Default, children[0], before[0])
				Expect(mustFetchSet(testNs, setName).Status.ReadyReplicas).To(Equal(int32(1)))
				return
			}
			Expect(waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision).To(Equal(target))
		},
			Entry("resume with maxUnavailable one", workloadsv1alpha2.InPlaceUpdateStrategyType, recovery{}),
			Entry("resume with Recreate and one surge", workloadsv1alpha2.RecreateStrategyType, recovery{}),
			Entry("reclaim surge above a raised partition", workloadsv1alpha2.RecreateStrategyType, recovery{partition: 1}),
			Entry("resume with a coordinated peer partition", workloadsv1alpha2.RecreateStrategyType, recovery{
				coordination: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{Partition: ptr.To(intstr.FromInt(1))},
			}),
			Entry("resume in place with maxSkew only", workloadsv1alpha2.InPlaceUpdateStrategyType, recovery{coordination: maxSkew}),
			Entry("resume a legacy maxSkew pause in place without prior requests", workloadsv1alpha2.InPlaceUpdateStrategyType, recovery{
				legacy: true, coordination: maxSkew,
			}),
			Entry("release a worker partition under maxSkew with a pending request", workloadsv1alpha2.InPlaceUpdateStrategyType, recovery{
				workerPartition: ptr.To(intstr.FromInt(1)), coordination: maxSkew,
			}),
			Entry("release a worker partition under maxSkew without prior requests", workloadsv1alpha2.InPlaceUpdateStrategyType, recovery{
				legacy: true, workerPartition: ptr.To(intstr.FromInt(1)), coordination: maxSkew,
			}),
			Entry("recreate with one surge while role updates remain paused", workloadsv1alpha2.RecreateStrategyType, recovery{pausedImage: "nginx:rebuild-paused"}),
			Entry("remove a missing profile with maxUnavailable one", workloadsv1alpha2.InPlaceUpdateStrategyType, recovery{missingProfile: true}),
			Entry("remove a missing profile with Recreate and one surge", workloadsv1alpha2.RecreateStrategyType, recovery{missingProfile: true}),
			Entry("remove a missing profile above a raised partition", workloadsv1alpha2.InPlaceUpdateStrategyType, recovery{missingProfile: true, partition: 1}),
		)

		shrinkAndResume := func(strategy workloadsv1alpha2.GroupUpdateStrategyType, partition int, tc recovery) (map[int]*workloadsv1alpha2.RoleBasedGroup, string) {
			replicas := int32(3)
			if tc.readyExtra {
				replicas = 2
			}
			before, pending := startHeldRollout(replicas, 1, tc)
			if tc.readyExtra {
				// A newly scaled-out group starts on the target revision without a pending update.
				updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
					set.Spec.Replicas = ptr.To(int32(3))
				})
				waitChildReady(testNs, childName(setName, 2))
				before = fetchChildren(testNs, setName)
			}
			updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
				set.Spec.Replicas = ptr.To(int32(2))
				set.Spec.RolloutStrategy = wrappersv2.BuildRecreateRolloutStrategy(1, 0, int32(partition))
				set.Spec.RolloutStrategy.Type = strategy
				role := &set.Spec.GroupTemplate.Spec.Roles[0]
				if tc.missingProfile {
					role.EngineRuntimes = nil
				} else {
					role.RolloutStrategy.RollingUpdate.Paused = false
				}
			})
			return before, waitUpdateRevision(testNs, setName, pending)
		}

		DescribeTable("keeps a serving child during scale-down until the resumed child acknowledges its update", func(tc recovery) {
			before, target := shrinkAndResume(workloadsv1alpha2.InPlaceUpdateStrategyType, 1, tc)
			resumed := waitChildRevision(testNs, setName, 1, target)
			waitInPlaceUpdateStarted(resumed, before[1])
			held := func(g Gomega) {
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(3))
				g.Expect(meta.IsStatusConditionTrue(children[0].Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))).To(BeFalse())
				g.Expect(meta.IsStatusConditionTrue(children[1].Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))).To(BeFalse())
				g.Expect(children[1].Status.ObservedRolloutRequest).NotTo(Equal(resumed.Annotations[constants.RolloutRequestAnnotationKey]))
				expectRetained(g, children[2], before[2])
			}
			Eventually(held, timeout, interval).Should(Succeed())
			Consistently(held, 2*time.Second, interval).Should(Succeed())

			Eventually(func() error { return simulateChildKubelet(testNs, resumed.Name, true) }, timeout, interval).Should(Succeed())
			waitChildReady(testNs, resumed.Name)
			waitPartitionComplete()
			remaining := fetchChildren(testNs, setName)
			Expect(remaining).To(HaveLen(2))
			Expect(remaining).NotTo(HaveKey(2))
			Expect(remaining[0].UID).To(Equal(before[0].UID))
			Expect(remaining[0].Generation).To(Equal(before[0].Generation))
			Expect(meta.IsStatusConditionTrue(remaining[0].Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))).To(BeFalse())
			expectServing(Default, remaining[1], before[1].UID)
		},
			Entry("paused with a pending request", recovery{}),
			Entry("blocked by a missing profile without prior requests", recovery{legacy: true, missingProfile: true}),
		)

		It("waits for room to recreate a paused base group during scale-down", func() {
			before, target := shrinkAndResume(workloadsv1alpha2.RecreateStrategyType, 1, recovery{})
			Consistently(func(g Gomega) {
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(3))
				g.Expect(meta.IsStatusConditionTrue(children[0].Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))).To(BeFalse())
				for _, index := range []int{1, 2} {
					expectRetained(g, children[index], before[index])
				}
			}, 2*time.Second, interval).Should(Succeed())
			waitChildReady(testNs, childName(setName, 0))
			rebuilt := waitChildRevision(testNs, setName, 1, target)
			Expect(rebuilt.UID).NotTo(Equal(before[1].UID))
			waitChildReady(testNs, rebuilt.Name)
			waitPartitionComplete()
			Expect(fetchChildren(testNs, setName)).NotTo(HaveKey(2))
		})

		DescribeTable("repairs an unavailable base before replacing the paused group when scale-down lowers the partition", func(tc recovery) {
			before, target := shrinkAndResume(workloadsv1alpha2.RecreateStrategyType, 0, tc)
			repaired := waitChildRevision(testNs, setName, 0, target)
			Expect(repaired.UID).NotTo(Equal(before[0].UID))
			Consistently(func(g Gomega) {
				children := fetchChildren(testNs, setName)
				g.Expect(children).NotTo(HaveKey(2))
				expectRetained(g, children[1], before[1])
			}, 2*time.Second, interval).Should(Succeed())
			waitChildReady(testNs, repaired.Name)
			rebuilt := waitChildRevision(testNs, setName, 1, target)
			Expect(rebuilt.UID).NotTo(Equal(before[1].UID))
			Expect(waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision).To(Equal(target))
		},
			Entry("with a paused extra group", recovery{}),
			Entry("with a ready extra group", recovery{readyExtra: true}),
		)

		It("uses one surge to replace serving groups blocked by a missing runtime profile", func() {
			Expect(testutil.K8sClient.Create(testutil.Ctx, buildSet(setName, testNs, 2, 1, nil))).To(Succeed())
			for index := range 2 {
				waitChildReady(testNs, childName(setName, index))
			}
			before := fetchChildren(testNs, setName)
			Expect(before).To(HaveLen(2))
			updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
				set.Spec.GroupTemplate.Spec.Roles[0].EngineRuntimes = []workloadsv1alpha2.EngineRuntime{{ProfileName: "missing-profile"}}
			})
			Eventually(func(g Gomega) {
				children := fetchChildren(testNs, setName)
				for index, old := range before {
					expectHeld(g, children[index], old.UID, "", recovery{missingProfile: true})
				}
			}, timeout, interval).Should(Succeed())
			updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
				set.Spec.RolloutStrategy = wrappersv2.BuildRecreateRolloutStrategy(0, 1, 0)
				set.Spec.GroupTemplate.Spec.Roles[0].EngineRuntimes = nil
			})
			target := waitUpdateRevision(testNs, setName, "")
			warmSurge(before, target)
			Expect(waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision).To(Equal(target))
			for index, old := range before {
				Expect(waitChildRevision(testNs, setName, index, target).UID).NotTo(Equal(old.UID))
			}
		})
	})

	DescribeTable("paces real downstream updates before touching a lower RBG", func(imageOnly bool, pattern constants.InstancePatternType) {
		setName := "rbgs-downstream"
		set := buildRollingSet(setName, testNs, 2, 1, 1, 0, 0)
		set.Spec.RolloutStrategy.Type = workloadsv1alpha2.InPlaceUpdateStrategyType
		role := &set.Spec.GroupTemplate.Spec.Roles[0]
		role.Annotations = map[string]string{constants.RoleInstancePatternKey: string(pattern)}
		role.RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
			Type: workloadsv1alpha2.RollingUpdateStrategyType,
			RollingUpdate: &workloadsv1alpha2.RollingUpdate{
				Type: workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType,
			},
		}
		role.StandalonePattern.Template.Spec.TerminationGracePeriodSeconds = ptr.To(int64(0))
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		oldRevision := waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision
		before := fetchChildren(testNs, setName)
		initial := map[int]downstream{}
		for ordinal, child := range before {
			initial[ordinal] = downstreamOf(Default, child)
			Expect(initial[ordinal].pod.Status.ContainerStatuses).To(HaveLen(1))
			Expect(initial[ordinal].pod.Status.ContainerStatuses[0].ImageID).NotTo(BeEmpty())
			Expect(initial[ordinal].pod.Status.ContainerStatuses[0].ContainerID).NotTo(BeEmpty())
		}

		updatedEnv := []corev1.EnvVar{{Name: "ROLLED", Value: "true"}}
		updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
			if imageOnly {
				setTemplateImage(set, updatedImage)
			} else {
				set.Spec.GroupTemplate.Spec.Roles[0].StandalonePattern.Template.Spec.Containers[0].Env = updatedEnv
			}
		})
		newRevision := waitUpdateRevision(testNs, setName, oldRevision)
		for ordinal := 1; ordinal >= 0; ordinal-- {
			child := waitChildRevision(testNs, setName, ordinal, newRevision)
			old := initial[ordinal]
			// Wait for the real RIS -> RI -> Pod update, not merely an RBG template patch.
			assertBlocked := func(g Gomega) {
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(2))
				for index, original := range before {
					g.Expect(children).To(HaveKey(index))
					g.Expect(children[index].UID).To(Equal(original.UID))
					if index < ordinal {
						g.Expect(children[index].Spec).To(Equal(original.Spec))
						g.Expect(children[index].Generation).To(Equal(original.Generation))
						g.Expect(children[index].Labels[constants.GroupSetRevisionLabelKey]).To(Equal(oldRevision))
					}
				}
				current := downstreamOf(g, children[ordinal])
				g.Expect(current.set.UID).To(Equal(old.set.UID))
				g.Expect(current.set.Spec.UpdateStrategy.Type).To(Equal(workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType))
				g.Expect(current.instance.UID).To(Equal(old.instance.UID))
				if imageOnly {
					g.Expect(current.pod.UID).To(Equal(old.pod.UID))
					g.Expect(current.pod.Spec.Containers[0].Image).To(Equal(updatedImage))
					g.Expect(current.pod.Status.ContainerStatuses).To(Equal(old.pod.Status.ContainerStatuses))
					g.Expect(current.pod.Annotations).To(HaveKey(constants.InPlaceUpdateStateKey))
					g.Expect(inplaceupdate.DefaultCheckInPlaceUpdateCompleted(current.pod)).To(HaveOccurred())
					g.Expect(podConditionStatus(current.pod, constants.InPlaceUpdateReady)).To(Equal(corev1.ConditionFalse))
				} else {
					// InPlaceIfPossible preserves RI but env cannot be patched into a Pod.
					g.Expect(current.pod.UID).NotTo(Equal(old.pod.UID))
					// The controller also injects component/group identity environment variables.
					g.Expect(current.pod.Spec.Containers[0].Env).To(ContainElements(updatedEnv))
					g.Expect(current.pod.Spec.Containers[0].Image).To(Equal(old.pod.Spec.Containers[0].Image))
				}
				g.Expect(podConditionStatus(current.pod, corev1.PodReady)).NotTo(Equal(corev1.ConditionTrue))
				g.Expect(meta.IsStatusConditionTrue(children[ordinal].Status.Conditions,
					string(workloadsv1alpha2.RoleBasedGroupReady))).To(BeFalse())
				set := mustFetchSet(testNs, setName)
				g.Expect(set.Status.CurrentRevision).To(Equal(oldRevision))
				g.Expect(rollingState(set)).To(Equal(rolloutInProgress))
			}
			Eventually(assertBlocked, timeout, interval).Should(Succeed())
			Consistently(assertBlocked, 3*time.Second, interval).Should(Succeed())

			// Only now simulate kubelet observing the new image. Gates remain controller-owned;
			// waitChildReady recomputes PodReady after those gates become true.
			if imageOnly {
				current := downstreamOf(Default, child)
				GinkgoWriter.Printf("Before kubelet completion pattern=%s ordinal=%d RI=%s baselines=%v\n",
					pattern, ordinal, current.instance.Name, current.instance.Status.InPlaceUpdateContainerBaselines)
				Eventually(func() error { return simulateChildKubelet(testNs, child.Name, true) }, timeout, interval).Should(Succeed())
			}
			waitChildReady(testNs, child.Name)
			current := downstreamOf(Default, child)
			if imageOnly {
				status := current.pod.Status.ContainerStatuses[0]
				Expect(status.Image).To(Equal(updatedImage))
				Expect(status.ImageID).NotTo(Equal(old.pod.Status.ContainerStatuses[0].ImageID))
				Expect(status.ContainerID).NotTo(Equal(old.pod.Status.ContainerStatuses[0].ContainerID))
				Expect(status.RestartCount).To(Equal(old.pod.Status.ContainerStatuses[0].RestartCount + 1))
				Expect(inplaceupdate.DefaultCheckInPlaceUpdateCompleted(current.pod)).To(Succeed())
			}
			GinkgoWriter.Printf("UID evidence pattern=%s imageOnly=%t ordinal=%d RBG=%s->%s RIS=%s->%s RI=%s->%s Pod=%s->%s\n",
				pattern, imageOnly, ordinal, before[ordinal].UID, child.UID, old.set.UID, current.set.UID,
				old.instance.UID, current.instance.UID, old.pod.UID, current.pod.UID)
		}
		final := waitRollout(testNs, setName, rolloutComplete)
		Expect(final.Status.CurrentRevision).To(Equal(newRevision))
		Expect(final.Status.UpdatedReadyReplicas).To(Equal(int32(2)))
		for ordinal, child := range fetchChildren(testNs, setName) {
			current := downstreamOf(Default, child)
			Expect(child.UID).To(Equal(before[ordinal].UID))
			Expect(current.set.UID).To(Equal(initial[ordinal].set.UID))
			Expect(current.instance.UID).To(Equal(initial[ordinal].instance.UID))
			if imageOnly {
				Expect(current.pod.UID).To(Equal(initial[ordinal].pod.UID))
			} else {
				Expect(current.pod.UID).NotTo(Equal(initial[ordinal].pod.UID))
			}
		}
	},
		Entry("stateful env rolls Pods while retaining RI", false, constants.StatefulPattern),
		Entry("stateless env rolls Pods while retaining RI", false, constants.StatelessPattern),
		Entry("stateful image-only updates RI and Pod in place", true, constants.StatefulPattern),
		Entry("stateless image-only updates RI and Pod in place", true, constants.StatelessPattern),
	)

	DescribeTable("propagates lifecycle-only changes without rolling the group or its members",
		func(strategy workloadsv1alpha2.GroupUpdateStrategyType) {
			const name = "live-hooks"
			set := buildRollingSet(name, testNs, 1, 1, 1, 0, 0)
			set.Spec.RolloutStrategy.Type = strategy
			role := &set.Spec.GroupTemplate.Spec.Roles[0]
			role.Annotations = map[string]string{constants.RoleInstancePatternKey: string(constants.StatefulPattern)}
			Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
			revision := waitRollout(testNs, name, rolloutComplete).Status.CurrentRevision
			original := fetchChildren(testNs, name)[0]
			initial := downstreamOf(Default, original)
			hashKey := fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)
			Expect(initial.set.Labels[hashKey]).NotTo(BeEmpty())
			Expect(initial.set.Status.CurrentRevision).NotTo(BeEmpty())
			Expect(initial.pod.Labels[appsv1.ControllerRevisionHashLabelKey]).NotTo(BeEmpty())

			for _, signal := range []string{"drain", "drain-v2", ""} {
				var desired *workloadsv1alpha2.RoleInstanceLifecycle
				if signal != "" {
					desired = &workloadsv1alpha2.RoleInstanceLifecycle{
						PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{
							SignalLabels: map[string]string{"example.org/" + signal: "yes"},
						},
					}
				}
				updateSetTemplate(testNs, name, func(s *workloadsv1alpha2.RoleBasedGroupSet) {
					s.Spec.GroupTemplate.Spec.Roles[0].Lifecycle = desired
				})
				Eventually(func(g Gomega) {
					current, err := fetchSet(testNs, name)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(current.Status.ObservedGeneration).To(Equal(current.Generation))
					g.Expect(current.Status.CurrentRevision).To(Equal(revision))
					g.Expect(current.Status.UpdateRevision).To(Equal(revision))
					g.Expect(current.Status.ReadyReplicas).To(Equal(int32(1)))
					child := fetchChildren(testNs, name)[0]
					g.Expect(child).NotTo(BeNil())
					g.Expect(child.UID).To(Equal(original.UID))
					g.Expect(child.Spec.Roles[0].Lifecycle).To(Equal(desired))
					g.Expect(child.Annotations).NotTo(HaveKey(constants.RolloutRequestAnnotationKey))
					live := downstreamOf(g, child)
					g.Expect(live.set.UID).To(Equal(initial.set.UID))
					g.Expect(live.set.Labels[hashKey]).To(Equal(initial.set.Labels[hashKey]))
					g.Expect(live.set.Status.CurrentRevision).To(Equal(initial.set.Status.CurrentRevision))
					g.Expect(live.set.Status.UpdateRevision).To(Equal(initial.set.Status.UpdateRevision))
					g.Expect(live.pod.Labels[appsv1.ControllerRevisionHashLabelKey]).To(Equal(initial.pod.Labels[appsv1.ControllerRevisionHashLabelKey]))
					g.Expect(live.set.Spec.RoleInstanceTemplate.Lifecycle).To(Equal(desired))
					g.Expect(live.set.Spec.Lifecycle).To(BeNil())
					g.Expect(live.instance.UID).To(Equal(initial.instance.UID))
					g.Expect(live.instance.Spec.Lifecycle).To(Equal(desired))
					g.Expect(live.instance.Status.ObservedGeneration).To(Equal(live.instance.Generation))
					g.Expect(live.instance.Status.Phase).To(Equal(workloadsv1alpha2.RoleInstancePhaseRunning))
					g.Expect(live.instance.Labels).NotTo(HaveKey(constants.RoleInstanceLifecycleHookStateKey))
					g.Expect(live.pod.UID).To(Equal(initial.pod.UID))
					g.Expect(live.pod.Spec).To(Equal(initial.pod.Spec))
				}, timeout, interval).Should(Succeed())
			}
		},
		Entry("Recreate", workloadsv1alpha2.RecreateStrategyType),
		Entry("InPlaceUpdate", workloadsv1alpha2.InPlaceUpdateStrategyType),
	)

	Describe("role labels-only updates", func() {
		assertCompletedChild := func(g Gomega, child, before *workloadsv1alpha2.RoleBasedGroup, old downstream) {
			g.Expect(child.UID).To(Equal(before.UID))
			g.Expect(child.Generation).To(BeNumerically(">", before.Generation))
			want := before.DeepCopy()
			want.Spec.Roles[0].Labels["tier"] = "b"
			g.Expect(child.Spec).To(Equal(want.Spec))
			g.Expect(child.Status.ObservedGeneration).To(BeNumerically(">=", child.Generation))
			g.Expect(meta.IsStatusConditionTrue(child.Status.Conditions,
				string(workloadsv1alpha2.RoleBasedGroupReady))).To(BeTrue())
			rolling := meta.FindStatusCondition(child.Status.Conditions,
				string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))
			g.Expect(rolling).NotTo(BeNil())
			g.Expect(rolling.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(rolling.ObservedGeneration).To(BeNumerically(">=", child.Generation))

			current := downstreamOf(g, child)
			g.Expect(current.set.UID).To(Equal(old.set.UID))
			g.Expect(current.set.Generation).To(Equal(old.set.Generation))
			g.Expect(current.set.Spec).To(Equal(old.set.Spec))
			g.Expect(current.set.Labels).To(HaveKeyWithValue("tier", "b"))
			hashKey := fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, child.Spec.Roles[0].Name)
			g.Expect(old.set.Labels[hashKey]).NotTo(BeEmpty())
			g.Expect(current.set.Labels[hashKey]).To(And(Not(BeEmpty()), Not(Equal(old.set.Labels[hashKey]))))
			g.Expect(current.instance.UID).To(Equal(old.instance.UID))
			g.Expect(current.pod.UID).To(Equal(old.pod.UID))
			g.Expect(current.pod.Spec).To(Equal(old.pod.Spec))
			g.Expect(current.pod.Status.ContainerStatuses).To(Equal(old.pod.Status.ContainerStatuses))
			g.Expect(podConditionStatus(current.pod, corev1.PodReady)).To(Equal(corev1.ConditionTrue))
		}

		It("completes an InPlaceUpdate set rollout without further workload events", func() {
			setName := "rbgs-role-labels"
			set := buildRollingSet(setName, testNs, 2, 1, 1, 0, 0)
			set.Spec.RolloutStrategy.Type = workloadsv1alpha2.InPlaceUpdateStrategyType
			set.Spec.GroupTemplate.Spec.Roles[0].Labels = map[string]string{"tier": "a"}
			Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
			initialSet := waitRollout(testNs, setName, rolloutComplete)
			before := fetchChildren(testNs, setName)
			Expect(before).To(HaveLen(2))
			initial := map[int]downstream{}
			for ordinal, child := range before {
				initial[ordinal] = downstreamOf(Default, child)
				Expect(initial[ordinal].set.Labels).To(HaveKeyWithValue("tier", "a"))
				Expect(podConditionStatus(initial[ordinal].pod, corev1.PodReady)).To(Equal(corev1.ConditionTrue))
			}

			updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
				set.Spec.GroupTemplate.Spec.Roles[0].Labels["tier"] = "b"
			})
			// Kubelet status writes here could hide a stall caused by the filtered metadata-only event.
			assertComplete := func(g Gomega) {
				current, err := fetchSet(testNs, setName)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(current.Generation).To(BeNumerically(">", initialSet.Generation))
				g.Expect(current.Status.ObservedGeneration).To(BeNumerically(">=", current.Generation))
				g.Expect(current.Status.UpdateRevision).To(And(Not(BeEmpty()), Not(Equal(initialSet.Status.CurrentRevision))))
				g.Expect(current.Status.CurrentRevision).To(Equal(current.Status.UpdateRevision))
				g.Expect(current.Status.Replicas).To(Equal(int32(2)))
				g.Expect(current.Status.ReadyReplicas).To(Equal(int32(2)))
				g.Expect(current.Status.UpdatedReplicas).To(Equal(int32(2)))
				g.Expect(current.Status.UpdatedReadyReplicas).To(Equal(int32(2)))
				g.Expect(current.Status.ExpectedUpdatedReplicas).To(Equal(int32(2)))
				rolling := meta.FindStatusCondition(current.Status.Conditions,
					string(workloadsv1alpha2.RoleBasedGroupSetRolling))
				g.Expect(rolling).NotTo(BeNil())
				g.Expect(rolling.ObservedGeneration).To(BeNumerically(">=", current.Generation))
				g.Expect(rollingState(current)).To(Equal(rolloutComplete))
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(2))
				for ordinal, original := range before {
					g.Expect(children).To(HaveKey(ordinal))
					child := children[ordinal]
					g.Expect(child.Labels[constants.GroupSetRevisionLabelKey]).To(Equal(current.Status.UpdateRevision))
					request := child.Annotations[constants.RolloutRequestAnnotationKey]
					g.Expect(request).To(And(Not(BeEmpty()), Not(Equal(original.Annotations[constants.RolloutRequestAnnotationKey]))))
					g.Expect(child.Status.ObservedRolloutRequest).To(Equal(request))
					assertCompletedChild(g, child, original, initial[ordinal])
				}
			}
			Eventually(assertComplete, timeout, interval).Should(Succeed())
			Consistently(assertComplete, 3*time.Second, interval).Should(Succeed())
		})

		It("clears rolling progress on a standalone RBG without a rollout request", func() {
			groupName := "rbg-role-labels"
			template := buildSet(groupName, testNs, 1, 1, nil).Spec.GroupTemplate
			group := &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{Name: groupName, Namespace: testNs},
				Spec:       template.Spec,
			}
			group.Spec.Roles[0].Labels = map[string]string{"tier": "a"}
			Expect(testutil.K8sClient.Create(testutil.Ctx, group)).To(Succeed())
			waitChildReady(testNs, groupName)
			before := &workloadsv1alpha2.RoleBasedGroup{}
			Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(group), before)).To(Succeed())
			Expect(before.Annotations).NotTo(HaveKey(constants.RolloutRequestAnnotationKey))
			old := downstreamOf(Default, before)
			Expect(old.set.Labels).To(HaveKeyWithValue("tier", "a"))
			Expect(podConditionStatus(old.pod, corev1.PodReady)).To(Equal(corev1.ConditionTrue))

			updated := before.DeepCopy()
			updated.Spec.Roles[0].Labels["tier"] = "b"
			Expect(testutil.K8sClient.Patch(testutil.Ctx, updated, client.MergeFrom(before))).To(Succeed())
			// Only reads follow, so no extra events or restart can unstick the rollout.
			assertComplete := func(g Gomega) {
				current := &workloadsv1alpha2.RoleBasedGroup{}
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(before), current)).To(Succeed())
				g.Expect(current.Annotations).NotTo(HaveKey(constants.RolloutRequestAnnotationKey))
				g.Expect(current.Status.ObservedRolloutRequest).To(BeEmpty())
				assertCompletedChild(g, current, before, old)
			}
			Eventually(assertComplete, timeout, interval).Should(Succeed())
			Consistently(assertComplete, 3*time.Second, interval).Should(Succeed())
		})
	})

	// The topology annotation changes no RBG spec, so neither the child generation nor its Ready
	// status moves when the set writes it; only the downstream Pod template does.
	DescribeTable("paces a metadata-only topology change by its downstream rollout", func(pattern constants.InstancePatternType) {
		setName := "rbgs-topology"
		const topology = "kubernetes.io/hostname"
		set := buildRollingSet(setName, testNs, 2, 1, 1, 0, 0)
		set.Spec.RolloutStrategy.Type = workloadsv1alpha2.InPlaceUpdateStrategyType
		role := &set.Spec.GroupTemplate.Spec.Roles[0]
		role.Annotations = map[string]string{constants.RoleInstancePatternKey: string(pattern)}
		role.StandalonePattern.Template.Spec.TerminationGracePeriodSeconds = ptr.To(int64(0))
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		oldRevision := waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision
		before := fetchChildren(testNs, setName)

		updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
			if set.Spec.GroupTemplate.Annotations == nil {
				set.Spec.GroupTemplate.Annotations = map[string]string{}
			}
			set.Spec.GroupTemplate.Annotations[constants.GroupExclusiveTopologyKey] = topology
		})
		newRevision := waitUpdateRevision(testNs, setName, oldRevision)
		for ordinal := 1; ordinal >= 0; ordinal-- {
			child := waitChildRevision(testNs, setName, ordinal, newRevision)
			Expect(child.Generation).To(Equal(before[ordinal].Generation))
			assertBlocked := func(g Gomega) {
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(2))
				for index := 0; index < ordinal; index++ {
					g.Expect(children[index].Labels[constants.GroupSetRevisionLabelKey]).To(Equal(oldRevision))
					g.Expect(children[index].Annotations).NotTo(HaveKey(constants.GroupExclusiveTopologyKey))
				}
				current := children[ordinal]
				g.Expect(current.Annotations).To(HaveKey(constants.RolloutRequestAnnotationKey))
				g.Expect(current.Status.ObservedRolloutRequest).NotTo(Equal(current.Annotations[constants.RolloutRequestAnnotationKey]),
					"the request must not be acknowledged before the topology reaches ready Pods")
				pod := downstreamOf(g, current).pod
				g.Expect(pod.Spec.Affinity).NotTo(BeNil())
				g.Expect(pod.Spec.Affinity.PodAntiAffinity).NotTo(BeNil())
				g.Expect(pod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution).
					To(ContainElement(HaveField("TopologyKey", topology)))
				g.Expect(podConditionStatus(pod, corev1.PodReady)).NotTo(Equal(corev1.ConditionTrue))
				set := mustFetchSet(testNs, setName)
				g.Expect(set.Status.CurrentRevision).To(Equal(oldRevision))
				g.Expect(rollingState(set)).To(Equal(rolloutInProgress))
			}
			Eventually(assertBlocked, timeout, interval).Should(Succeed())
			Consistently(assertBlocked, 3*time.Second, interval).Should(Succeed())
			waitChildReady(testNs, child.Name)
		}

		final := waitRollout(testNs, setName, rolloutComplete)
		Expect(final.Status.CurrentRevision).To(Equal(newRevision))
		for ordinal, child := range fetchChildren(testNs, setName) {
			Expect(child.UID).To(Equal(before[ordinal].UID))
			Expect(child.Generation).To(Equal(before[ordinal].Generation))
			Expect(child.Annotations).To(HaveKeyWithValue(constants.GroupExclusiveTopologyKey, topology))
			Expect(child.Status.ObservedRolloutRequest).To(Equal(child.Annotations[constants.RolloutRequestAnnotationKey]))
		}
	},
		Entry("stateful", constants.StatefulPattern),
		Entry("stateless", constants.StatelessPattern),
	)

	// Removing the request annotation from a child leaves its acknowledgement in status. The next
	// metadata-only write must not be answered by that old acknowledgement.
	It("holds the budget for a metadata-only change after a child lost its rollout request", func() {
		setName := "rbgs-request-removed"
		set := buildRollingSet(setName, testNs, 2, 1, 1, 0, 0)
		set.Spec.RolloutStrategy.Type = workloadsv1alpha2.InPlaceUpdateStrategyType
		set.Spec.GroupTemplate.Spec.Roles[0].StandalonePattern.Template.Spec.TerminationGracePeriodSeconds = ptr.To(int64(0))
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		firstRevision := waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision

		setTopology := func(topology string) {
			updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
				set.Spec.GroupTemplate.Annotations = map[string]string{constants.GroupExclusiveTopologyKey: topology}
			})
		}
		setTopology("kubernetes.io/hostname")
		secondRevision := waitUpdateRevision(testNs, setName, firstRevision)
		for ordinal := 1; ordinal >= 0; ordinal-- {
			waitChildReady(testNs, waitChildRevision(testNs, setName, ordinal, secondRevision).Name)
		}
		Expect(waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision).To(Equal(secondRevision))

		upper := fetchChildren(testNs, setName)[1]
		acknowledged := upper.Status.ObservedRolloutRequest
		Expect(acknowledged).NotTo(BeEmpty())
		Expect(upper.Annotations).To(HaveKeyWithValue(constants.RolloutRequestAnnotationKey, acknowledged))
		stripped := upper.DeepCopy()
		delete(stripped.Annotations, constants.RolloutRequestAnnotationKey)
		Expect(testutil.K8sClient.Patch(testutil.Ctx, stripped, client.MergeFrom(upper))).To(Succeed())
		Consistently(func(g Gomega) {
			current := fetchChildren(testNs, setName)[1]
			g.Expect(current.Annotations).NotTo(HaveKey(constants.RolloutRequestAnnotationKey))
			g.Expect(current.Status.ObservedRolloutRequest).To(Equal(acknowledged))
		}, 3*time.Second, interval).Should(Succeed())

		setTopology("topology.kubernetes.io/zone")
		thirdRevision := waitUpdateRevision(testNs, setName, secondRevision)
		upper = waitChildRevision(testNs, setName, 1, thirdRevision)
		Expect(upper.Annotations[constants.RolloutRequestAnnotationKey]).NotTo(Equal(acknowledged),
			"the new request must not reuse the acknowledged value")
		assertBlocked := func(g Gomega) {
			children := fetchChildren(testNs, setName)
			g.Expect(children).To(HaveLen(2))
			g.Expect(children[0].Labels[constants.GroupSetRevisionLabelKey]).To(Equal(secondRevision))
			current := children[1]
			g.Expect(current.Status.ObservedRolloutRequest).To(Equal(acknowledged))
			g.Expect(podConditionStatus(downstreamOf(g, current).pod, corev1.PodReady)).NotTo(Equal(corev1.ConditionTrue))
		}
		Eventually(assertBlocked, timeout, interval).Should(Succeed())
		Consistently(assertBlocked, 3*time.Second, interval).Should(Succeed())

		waitChildReady(testNs, upper.Name)
		waitChildReady(testNs, waitChildRevision(testNs, setName, 0, thirdRevision).Name)
		Expect(waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision).To(Equal(thirdRevision))
	})

	DescribeTable("upgrades a pre-annotation role hash without replacing running instances or Pods", func(pattern constants.InstancePatternType) {
		rbg := wrappersv2.BuildBasicRoleBasedGroup("hash-upgrade", testNs).Obj()
		rbg.Annotations = map[string]string{constants.GroupExclusiveTopologyKey: "kubernetes.io/hostname"}
		rbg.Spec.Roles[0].Annotations = map[string]string{constants.RoleInstancePatternKey: string(pattern)}
		Expect(testutil.K8sClient.Create(testutil.Ctx, rbg)).To(Succeed())
		waitChildReady(testNs, rbg.Name)
		Eventually(func() error {
			child := &workloadsv1alpha2.RoleBasedGroup{}
			if err := testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(rbg), child); err != nil {
				return err
			}
			progressing := meta.FindStatusCondition(child.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
			if progressing == nil || progressing.Status != metav1.ConditionFalse ||
				progressing.Reason != constants.ProgressingReasonConverged {
				return fmt.Errorf("RoleBasedGroup %s has not converged: %+v", child.Name, progressing)
			}
			return nil
		}, timeout, interval).Should(Succeed())
		risKey := client.ObjectKey{Name: rbg.GetWorkloadName(&rbg.Spec.Roles[0]), Namespace: rbg.Namespace}
		setConverged := func() error {
			set := &workloadsv1alpha2.RoleInstanceSet{}
			if err := testutil.K8sClient.Get(testutil.Ctx, risKey, set); err != nil {
				return err
			}
			if set.Status.ObservedGeneration < set.Generation {
				return fmt.Errorf("RoleInstanceSet %s is at observedGeneration %d, want %d",
					set.Name, set.Status.ObservedGeneration, set.Generation)
			}
			var progressing *workloadsv1alpha2.RoleInstanceSetCondition
			for i := range set.Status.Conditions {
				if set.Status.Conditions[i].Type == workloadsv1alpha2.RoleInstanceSetProgressing {
					progressing = &set.Status.Conditions[i]
					break
				}
			}
			if progressing == nil || progressing.Status != corev1.ConditionFalse ||
				progressing.Reason != constants.ProgressingReasonConverged {
				return fmt.Errorf("RoleInstanceSet %s has not converged: %+v", set.Name, progressing)
			}
			var established *workloadsv1alpha2.RoleInstanceSetCondition
			for i := range set.Status.Conditions {
				if set.Status.Conditions[i].Type == workloadsv1alpha2.RoleInstanceSetEstablished {
					established = &set.Status.Conditions[i]
					break
				}
			}
			if established == nil || established.Status != corev1.ConditionTrue {
				return fmt.Errorf("RoleInstanceSet %s is not established: %+v", set.Name, established)
			}
			return nil
		}
		Eventually(setConverged, timeout, interval).Should(Succeed())
		Consistently(setConverged, 2*time.Second, interval).Should(Succeed())
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(rbg), rbg)).To(Succeed())
		before := downstreamOf(Default, rbg)
		revisions := &appsv1.ControllerRevisionList{}
		Expect(testutil.K8sClient.List(testutil.Ctx, revisions, client.InNamespace(testNs),
			client.MatchingLabels{constants.GroupNameLabelKey: rbg.Name})).To(Succeed())
		var revision *appsv1.ControllerRevision
		for i := range revisions.Items {
			if metav1.IsControlledBy(&revisions.Items[i], rbg) {
				Expect(revision).To(BeNil())
				revision = &revisions.Items[i]
			}
		}
		Expect(revision).NotTo(BeNil())
		legacyHashes, err := utils.GetRolesRevisionHash(revision)
		Expect(err).NotTo(HaveOccurred())
		hashKey := fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, rbg.Spec.Roles[0].Name)
		legacyHash := legacyHashes[rbg.Spec.Roles[0].Name]
		Expect(legacyHash).NotTo(BeEmpty())
		Expect(before.set.Labels[hashKey]).NotTo(Equal(legacyHash))
		seeded := before.set.DeepCopy()
		seeded.Labels[hashKey] = legacyHash
		Expect(testutil.K8sClient.Patch(testutil.Ctx, seeded,
			client.MergeFromWithOptions(before.set, client.MergeFromWithOptimisticLock{}))).To(Succeed())
		// The workload predicate filters label-only updates, leaving the upgrade fixture intact.
		Consistently(func() string {
			return downstreamOf(Default, rbg).set.Labels[hashKey]
		}, 3*time.Second, interval).Should(Equal(legacyHash))
		upgraded, err := workloadscontroller.NewRoleBasedGroupReconciler(testutil.TestMgr, scheduler.KubeSchedulerPlugin, "", nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = upgraded.Reconcile(testutil.Ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rbg)})
		Expect(err).NotTo(HaveOccurred())

		assertUpgraded := func(g Gomega) {
			current := &workloadsv1alpha2.RoleBasedGroup{}
			g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(rbg), current)).To(Succeed())
			g.Expect(current.Spec).To(Equal(rbg.Spec))
			g.Expect(current.Generation).To(Equal(rbg.Generation))
			g.Expect(current.Status.ObservedRolloutRequest).To(BeEmpty())
			g.Expect(meta.IsStatusConditionFalse(current.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress))).To(BeTrue())
			after := downstreamOf(g, current)
			g.Expect(after.set.Labels[hashKey]).To(Equal(before.set.Labels[hashKey]))
			g.Expect(after.set.UID).To(Equal(before.set.UID))
			g.Expect(after.set.Spec).To(Equal(before.set.Spec))
			g.Expect(after.set.Generation).To(Equal(before.set.Generation))
			g.Expect(after.instance.UID).To(Equal(before.instance.UID))
			g.Expect(after.instance.Spec).To(Equal(before.instance.Spec))
			g.Expect(after.pod.UID).To(Equal(before.pod.UID))
			g.Expect(after.pod.Spec).To(Equal(before.pod.Spec))
			g.Expect(after.pod.Status.ContainerStatuses).To(Equal(before.pod.Status.ContainerStatuses))
			g.Expect(podConditionStatus(after.pod, corev1.PodReady)).To(Equal(corev1.ConditionTrue))
			stored := &appsv1.ControllerRevisionList{}
			g.Expect(testutil.K8sClient.List(testutil.Ctx, stored, client.InNamespace(testNs),
				client.MatchingLabels{constants.GroupNameLabelKey: rbg.Name})).To(Succeed())
			g.Expect(stored.Items).To(ConsistOf(revisions.Items))
		}
		Eventually(assertUpgraded, timeout, interval).Should(Succeed())
		Consistently(assertUpgraded, 5*time.Second, interval).Should(Succeed())
	}, Entry("stateful", constants.StatefulPattern), Entry("stateless", constants.StatelessPattern))

	It("defaults an empty rollout strategy through the CRD without a webhook", func() {
		set := buildSet("rbgs-default", testNs, 1, 0, &workloadsv1alpha2.GroupSetRolloutStrategy{})
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		stored := mustFetchSet(testNs, set.Name)
		Expect(stored.Spec.RolloutStrategy.Type).To(Equal(workloadsv1alpha2.InPlaceUpdateStrategyType))
		Expect(stored.Spec.RolloutStrategy.MaxUnavailable).To(Equal(ptr.To(intstr.FromInt32(1))))
		Expect(stored.Spec.RolloutStrategy.MaxSurge).To(Equal(ptr.To(intstr.FromInt32(0))))
		Expect(stored.Spec.RolloutStrategy.Partition).To(Equal(ptr.To(intstr.FromInt32(0))))
		final := waitRollout(testNs, set.Name, rolloutComplete)
		Expect(meta.FindStatusCondition(final.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling)).Status).
			To(Equal(metav1.ConditionFalse))
	})

	It("updates metadata in place without relying on a child generation change", func() {
		setName := "rbgs-inplace-metadata"
		set := buildRollingSet(setName, testNs, 2, 0, 1, 0, 0)
		set.Spec.RolloutStrategy.Type = workloadsv1alpha2.InPlaceUpdateStrategyType
		set.Spec.GroupTemplate.Labels = map[string]string{"remove": "old", "version": "old"}
		set.Spec.GroupTemplate.Annotations = map[string]string{"remove": "old", "version": "old"}
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).Should(Succeed())
		oldRevision := waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision
		before := fetchChildren(testNs, setName)
		updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
			set.Spec.GroupTemplate.Labels = map[string]string{"add": "new", "version": "new"}
			set.Spec.GroupTemplate.Annotations = map[string]string{"add": "new", "version": "new"}
		})
		newRevision := waitUpdateRevision(testNs, setName, oldRevision)
		final := waitRollout(testNs, setName, rolloutComplete)
		Expect(final.Status.CurrentRevision).To(Equal(newRevision))
		for index, child := range fetchChildren(testNs, setName) {
			Expect(child.UID).To(Equal(before[index].UID))
			Expect(child.Generation).To(Equal(before[index].Generation))
			Expect(child.Labels[constants.GroupSetRevisionLabelKey]).To(Equal(newRevision))
			for _, metadata := range []map[string]string{child.Labels, child.Annotations} {
				Expect(metadata).To(HaveKeyWithValue("add", "new"))
				Expect(metadata).To(HaveKeyWithValue("version", "new"))
				Expect(metadata).NotTo(HaveKey("remove"))
			}
		}
	})

	// Garbage collection orphans built-in dependents with a strategic-merge patch, which
	// re-serializes ControllerRevision data with sorted keys. A payload stored in struct field
	// order therefore fails the immutable-data check and the orphan finalizer never clears.
	It("keeps revision data mergeable so orphan cascading can proceed", func() {
		setName := "rbgs-orphan-merge"
		Expect(testutil.K8sClient.Create(testutil.Ctx, buildRollingSet(setName, testNs, 2, 0, 1, 0, 0))).Should(Succeed())
		final := waitRollout(testNs, setName, rolloutComplete)
		revision := &appsv1.ControllerRevision{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{
			Namespace: testNs, Name: final.Status.CurrentRevision,
		}, revision)).To(Succeed())
		stored := string(revision.Data.Raw)

		patched := revision.DeepCopy()
		patched.Annotations = map[string]string{"test.io/orphan-probe": "true"}
		Expect(testutil.K8sClient.Patch(testutil.Ctx, patched, client.StrategicMergeFrom(revision))).To(Succeed())

		merged := &appsv1.ControllerRevision{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(revision), merged)).To(Succeed())
		Expect(merged.Annotations).To(HaveKeyWithValue("test.io/orphan-probe", "true"))
		Expect(string(merged.Data.Raw)).To(Equal(stored))
	})

	// #522: a deleted current ControllerRevision used to fail every reconcile with
	// NotFound, so a later scale was never applied.
	It("rebuilds a deleted current revision from the groups that still run it", func() {
		setName := "rbgs-lost-revision"
		Expect(testutil.K8sClient.Create(testutil.Ctx, buildRollingSet(setName, testNs, 2, 1, 1, 0, 2))).Should(Succeed())
		oldRevision := waitRollout(testNs, setName, rolloutComplete).Status.CurrentRevision
		initialChildren := fetchChildren(testNs, setName)
		Expect(initialChildren).To(HaveLen(2))

		By("changing the template while partition 2 holds both groups on the current revision")
		updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
			setTemplateImage(set, "nginx:lost-revision")
		})
		newRevision := waitUpdateRevision(testNs, setName, oldRevision)

		By("deleting the current ControllerRevision, then scaling the set from 2 to 3")
		Expect(testutil.K8sClient.Delete(testutil.Ctx, &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Namespace: testNs, Name: oldRevision},
		})).To(Succeed())
		updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
			set.Spec.Replicas = ptr.To(int32(3))
		})
		Eventually(func(g Gomega) {
			set := mustFetchSet(testNs, setName)
			g.Expect(set.Status.ObservedGeneration).To(Equal(set.Generation))
			g.Expect(fetchChildren(testNs, setName)).To(HaveLen(3))
		}, timeout, interval).Should(Succeed())
		waitChildRevision(testNs, setName, 2, newRevision)

		rebuilt := &appsv1.ControllerRevision{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{Namespace: testNs, Name: oldRevision}, rebuilt)).
			To(Succeed(), "the groups' template hashes to the deleted revision's name")
		children := fetchChildren(testNs, setName)
		for ordinal, initial := range initialChildren {
			Expect(children[ordinal].UID).To(Equal(initial.UID))
			Expect(children[ordinal].Labels[constants.GroupSetRevisionLabelKey]).To(Equal(oldRevision))
			Expect(childImage(children[ordinal])).To(Equal(childImage(initial)))
		}
		Expect(mustFetchSet(testNs, setName).Status.CurrentRevision).To(Equal(oldRevision))
	})

	DescribeTable("refills an ordinal when a terminating orphan disappears without unrelated writes",
		func(strategy workloadsv1alpha2.GroupUpdateStrategyType) {
			setName := "rbgs-terminating-orphan"
			set := buildRollingSet(setName, testNs, 2, 0, 1, 0, 0)
			set.Spec.RolloutStrategy.Type = strategy
			orphan := &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name: childName(setName, 1), Namespace: testNs,
					Labels: map[string]string{
						constants.GroupSetNameLabelKey: setName, constants.GroupSetIndexLabelKey: "1",
					},
					Finalizers: []string{"test.io/hold"},
				},
				Spec: *set.Spec.GroupTemplate.Spec.DeepCopy(),
			}
			Expect(testutil.K8sClient.Create(testutil.Ctx, orphan)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(orphan), orphan)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(orphan.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))).To(BeTrue())
			}, timeout, interval).Should(Succeed())
			// envtest has no GC; foreground deletion lets the reaper remove old-UID dependents.
			Expect(testutil.K8sClient.Delete(testutil.Ctx, orphan,
				client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
			Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(orphan), orphan)).To(Succeed())
				g.Expect(orphan.Finalizers).To(ConsistOf("test.io/hold"))
				latest := mustFetchSet(testNs, setName)
				g.Expect(latest.Status.ReadyReplicas).To(Equal(int32(1)))
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveLen(1))
				g.Expect(children).To(HaveKey(0))
				g.Expect(metav1.IsControlledBy(children[0], set)).To(BeTrue())
			}, timeout, interval).Should(Succeed())

			stable := mustFetchSet(testNs, setName)
			Consistently(func(g Gomega) {
				g.Expect(mustFetchSet(testNs, setName).ResourceVersion).To(Equal(stable.ResourceVersion))
				g.Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(orphan), orphan)).To(Succeed())
				g.Expect(orphan.DeletionTimestamp.IsZero()).To(BeFalse())
				g.Expect(metav1.GetControllerOfNoCopy(orphan)).To(BeNil())
			}, 3*time.Second, interval).Should(Succeed())

			base := orphan.DeepCopy()
			controllerutil.RemoveFinalizer(orphan, "test.io/hold")
			Expect(testutil.K8sClient.Patch(testutil.Ctx, orphan,
				client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))).To(Succeed())
			Eventually(func(g Gomega) {
				children := fetchChildren(testNs, setName)
				g.Expect(children).To(HaveKey(1))
				g.Expect(children[1].UID).NotTo(Equal(base.UID))
				g.Expect(metav1.IsControlledBy(children[1], set)).To(BeTrue())
				latest := mustFetchSet(testNs, setName)
				g.Expect(latest.Status.ReadyReplicas).To(Equal(int32(2)))
				rolling := meta.FindStatusCondition(latest.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))
				g.Expect(rolling).NotTo(BeNil())
				g.Expect(rolling.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(rolling.Reason).To(Equal("RolloutComplete"))
			}, timeout, interval).Should(Succeed())
		},
		Entry("Recreate", workloadsv1alpha2.RecreateStrategyType),
		Entry("InPlaceUpdate", workloadsv1alpha2.InPlaceUpdateStrategyType),
	)

	It("adopts old-UID orphan revisions and prunes only excess unused history", func() {
		setName := "rbgs-orphan-history"
		set := buildRollingSet(setName, testNs, 2, 0, 1, 0, 0)
		set.Spec.RolloutStrategy.Type = workloadsv1alpha2.InPlaceUpdateStrategyType
		Expect(testutil.K8sClient.Create(testutil.Ctx, set)).To(Succeed())
		predecessor := waitRollout(testNs, setName, rolloutComplete)
		oldRevision := &appsv1.ControllerRevision{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{
			Namespace: testNs, Name: predecessor.Status.CurrentRevision,
		}, oldRevision)).To(Succeed())
		Expect(metav1.IsControlledBy(oldRevision, predecessor)).To(BeTrue())
		before := fetchChildren(testNs, setName)
		Expect(before).To(HaveLen(2))

		Expect(testutil.K8sClient.Delete(testutil.Ctx, predecessor,
			client.PropagationPolicy(metav1.DeletePropagationOrphan))).To(Succeed())
		// envtest has no GC: explicitly orphan dependents and remove the parent's orphan finalizer.
		for _, dependent := range []client.Object{oldRevision.DeepCopy(), before[0].DeepCopy(), before[1].DeepCopy()} {
			Eventually(func() error {
				if err := testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(dependent), dependent); err != nil {
					return err
				}
				base := dependent.DeepCopyObject().(client.Object)
				dependent.SetOwnerReferences(nil)
				return testutil.K8sClient.Patch(testutil.Ctx, dependent,
					client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
			}, timeout, interval).Should(Succeed())
		}
		Eventually(func() error {
			terminating, err := fetchSet(testNs, setName)
			if err != nil {
				return client.IgnoreNotFound(err)
			}
			base := terminating.DeepCopy()
			controllerutil.RemoveFinalizer(terminating, metav1.FinalizerOrphanDependents)
			return testutil.K8sClient.Patch(testutil.Ctx, terminating,
				client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
		}, timeout, interval).Should(Succeed())
		Eventually(func() bool {
			_, err := fetchSet(testNs, setName)
			return apierrors.IsNotFound(err)
		}, timeout, interval).Should(BeTrue())

		By("seeding more old-UID orphan history than the unused retention limit before recreation")
		history := []*appsv1.ControllerRevision{oldRevision}
		// Preserve the real controller's canonical payload, changing only a template annotation.
		template := map[string]json.RawMessage{}
		Expect(json.Unmarshal(oldRevision.Data.Raw, &template)).To(Succeed())
		for i := 0; i < utils.DefaultRevisionHistoryLimit+1; i++ {
			annotations, err := json.Marshal(map[string]string{"test.io/orphan-history": fmt.Sprint(i)})
			Expect(err).NotTo(HaveOccurred())
			template["annotations"] = annotations
			data, err := json.Marshal(template)
			Expect(err).NotTo(HaveOccurred())
			hash := sha256.Sum256(append([]byte(string(predecessor.UID)+"\x00"), data...))
			revision := &appsv1.ControllerRevision{
				ObjectMeta: metav1.ObjectMeta{
					Name: fmt.Sprintf("rbgs-%x", hash[:24]), Namespace: testNs,
					Labels: map[string]string{constants.GroupSetNameLabelKey: setName},
				},
				Data: runtime.RawExtension{Raw: data}, Revision: oldRevision.Revision + int64(i) + 1,
			}
			Expect(testutil.K8sClient.Create(testutil.Ctx, revision)).To(Succeed())
			history = append(history, revision.DeepCopy())
		}

		By("adopting every retained revision, including an old revision referenced only by a held child")
		replacement := buildRollingSet(setName, testNs, 2, 0, 1, 0, 1)
		replacement.Spec.RolloutStrategy.Type = workloadsv1alpha2.InPlaceUpdateStrategyType
		Expect(testutil.K8sClient.Create(testutil.Ctx, replacement)).To(Succeed())
		Expect(replacement.UID).NotTo(Equal(predecessor.UID))
		partitioned := waitRollout(testNs, setName, "False=PartitionComplete")
		Expect(partitioned.Status.CurrentRevision).To(Equal(partitioned.Status.UpdateRevision))
		Expect(partitioned.Status.UpdateRevision).NotTo(Equal(oldRevision.Name))
		children := fetchChildren(testNs, setName)
		Expect(children).To(HaveLen(2))
		for ordinal, child := range children {
			Expect(child.UID).To(Equal(before[ordinal].UID))
			Expect(metav1.IsControlledBy(child, replacement)).To(BeTrue())
		}
		Expect(children[0].Labels[constants.GroupSetRevisionLabelKey]).To(Equal(oldRevision.Name))
		Expect(children[1].Labels[constants.GroupSetRevisionLabelKey]).To(Equal(partitioned.Status.UpdateRevision))
		newRevision := &appsv1.ControllerRevision{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, client.ObjectKey{
			Namespace: testNs, Name: partitioned.Status.UpdateRevision,
		}, newRevision)).To(Succeed())
		history = append(history, newRevision)

		// The oldest revision is child-protected; the next oldest is the excess unused entry.
		pruned := map[string]bool{history[1].Name: true}
		assertHistory := func(g Gomega) {
			revisions := &appsv1.ControllerRevisionList{}
			g.Expect(testutil.K8sClient.List(testutil.Ctx, revisions, client.InNamespace(testNs),
				client.MatchingLabels{constants.GroupSetNameLabelKey: setName})).To(Succeed())
			g.Expect(revisions.Items).To(HaveLen(len(history) - len(pruned)))
			for i := range revisions.Items {
				g.Expect(metav1.IsControlledBy(&revisions.Items[i], replacement)).To(BeTrue())
			}
			for _, snapshot := range history {
				stored := &appsv1.ControllerRevision{}
				err := testutil.K8sClient.Get(testutil.Ctx, client.ObjectKeyFromObject(snapshot), stored)
				if pruned[snapshot.Name] {
					g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "excess unused revision %s must be deleted", snapshot.Name)
					continue
				}
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(metav1.IsControlledBy(stored, replacement)).To(BeTrue())
				g.Expect(stored.UID).To(Equal(snapshot.UID))
				g.Expect(stored.Data).To(Equal(snapshot.Data))
				g.Expect(stored.Revision).To(Equal(snapshot.Revision))
				g.Expect(stored.Labels).To(Equal(snapshot.Labels))
				g.Expect(stored.Annotations).To(Equal(snapshot.Annotations))
			}
		}
		Eventually(assertHistory, timeout, interval).Should(Succeed())
		Consistently(assertHistory, 3*time.Second, interval).Should(Succeed())

		By("finishing the rollout and pruning the old child reference only after it becomes unused")
		updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
			set.Spec.RolloutStrategy.Partition = ptr.To(intstr.FromInt32(0))
		})
		final := waitRollout(testNs, setName, rolloutComplete)
		Expect(final.Status.CurrentRevision).To(Equal(newRevision.Name))
		Expect(final.Status.UpdateRevision).To(Equal(newRevision.Name))
		pruned[oldRevision.Name] = true
		Eventually(assertHistory, timeout, interval).Should(Succeed())
	})

	It("keeps the legacy in-place path for a set without a rollout strategy", func() {
		setName := "rbgs-legacy"
		Expect(testutil.K8sClient.Create(testutil.Ctx, buildSet(setName, testNs, 2, 0, nil))).Should(Succeed())

		uids := map[int]types.UID{}
		Eventually(func() error {
			children := fetchChildren(testNs, setName)
			if len(children) != 2 {
				return fmt.Errorf("%d children exist, want 2", len(children))
			}
			for ordinal, child := range children {
				if _, ok := child.Labels[constants.GroupSetRevisionLabelKey]; ok {
					return fmt.Errorf("ordinal %d carries a revision label without a rollout strategy", ordinal)
				}
				uids[ordinal] = child.UID
			}
			return nil
		}, timeout, interval).Should(Succeed())

		set := mustFetchSet(testNs, setName)
		Expect(set.Status.CurrentRevision).To(BeEmpty())
		Expect(set.Status.UpdateRevision).To(BeEmpty())
		Expect(meta.FindStatusCondition(set.Status.Conditions,
			string(workloadsv1alpha2.RoleBasedGroupSetRolling))).To(BeNil())

		updateSetTemplate(testNs, setName, func(set *workloadsv1alpha2.RoleBasedGroupSet) {
			set.Spec.GroupTemplate.Spec.RoleTemplates = []workloadsv1alpha2.RoleTemplate{{
				Name:     "shared",
				Template: wrappersv2.BuildBasicPodTemplateSpec(),
			}}
		})

		Eventually(func() error {
			children := fetchChildren(testNs, setName)
			if len(children) != 2 {
				return fmt.Errorf("%d children exist, want 2", len(children))
			}
			for ordinal, child := range children {
				if child.UID != uids[ordinal] {
					return fmt.Errorf("ordinal %d was recreated", ordinal)
				}
				if len(child.Spec.RoleTemplates) != 1 || child.Spec.RoleTemplates[0].Name != "shared" {
					return fmt.Errorf("ordinal %d has roleTemplates %v, want the shared template",
						ordinal, child.Spec.RoleTemplates)
				}
			}
			return nil
		}, timeout, interval).Should(Succeed())
	})
})
