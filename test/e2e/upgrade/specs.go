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
	"maps"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/yaml"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha1 "sigs.k8s.io/rbgs/api/workloads/v1alpha1"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/discovery"
	"sigs.k8s.io/rbgs/test/e2e/framework"
	"sigs.k8s.io/rbgs/test/utils"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// settleDuration is how far apart the two samples that have to agree are taken, and how
// long the controller is given to act after a write elsewhere in the suite.
//
// This is the single most important detail in the suite. Without it, a regression
// that rolls pods would still pass whenever the sample happened to land in the gap
// between "deployment is ready" and "the new controller finished its first
// reconcile of the existing objects". Two samples that agree, taken this far apart,
// is the evidence that the controller has looked at these objects and left them
// alone -- not that it had not looked yet.
const settleDuration = 30 * time.Second

// RunUpgradeSpecs is the body of the Ordered container. The specs are phases of one
// experiment and share fixtures, so they must run in order and none of them may be
// run in isolation.
func RunUpgradeSpecs(f *framework.Framework) {
	var (
		rbgs             []*workloadsv1alpha2.RoleBasedGroup
		rbgSet           *workloadsv1alpha2.RoleBasedGroupSet
		engineRuntimeSet *workloadsv1alpha2.RoleBasedGroupSet
		legacy           *workloadsv1alpha1.RoleBasedGroup
		// pending never becomes ready and legacySet is written through v1alpha1. Both
		// are kept out of the rbgs list because phase 1 treats that list uniformly and
		// neither of these is a plain ready-by-the-end RoleBasedGroup.
		pending   *workloadsv1alpha2.RoleBasedGroup
		legacySet *workloadsv1alpha1.RoleBasedGroupSet
		// legacyDiscovery is also deliberately not a ready-by-the-end fixture: the
		// from-release honors its legacy mode by leaving the ConfigMap absent, so its
		// stateful role cannot start until the upgraded controller creates it.
		legacyDiscovery *workloadsv1alpha2.RoleBasedGroup
		// legacySetV2 is the v1alpha2 RoleBasedGroupSet whose GroupTemplate carries the
		// legacy "Recreate" spelling. It is kept separate from legacySet (a v1alpha1
		// set) because the two prove different things: the v1alpha1 fixture covers the
		// conversion path, this one covers the RBGS -> child RBG propagation of a
		// legacy value and the controller's duty not to fight its healing.
		legacySetV2 *workloadsv1alpha2.RoleBasedGroupSet

		// before is the pre-upgrade snapshot every phase 3 assertion compares against.
		before map[string]RBGSnapshot
		// preUpgradeMark bounds the event search: only pod-removal events recorded
		// after this point can have been caused by the upgrade.
		preUpgradeMark metav1.Time
		// mutated collects RBGs whose churn a spec asked for -- phase 2's mid-rollout
		// fixture and the objects phase 4 disturbs -- so the "everything else is still
		// untouched" checks can exclude them.
		mutated []string
		// midRollPodsBefore are the mid-rollout fixture's pods as they were before phase 2
		// started rolling it. Every one of them must be gone once the partition is lifted
		// and the rollout converges, which is the only way to tell a finished rollout from
		// a stalled one.
		midRollPodsBefore map[string]PodFacts
		// midRollPodsAtPartition are the same pods once the rollout has halted at the
		// partition, immediately before helm runs: the instances still at the old revision
		// plus the ones already replaced. The upgrade must leave all of them alone, which
		// is a claim midRollPodsBefore cannot express because part of that set is meant to
		// have been replaced by then.
		midRollPodsAtPartition map[string]PodFacts
		// coordinatedPodsBefore and coordinatedPodsAtPartition are the fxCoordinated
		// fixture's pods per role before phase 2 rolled it and once the coordinated rollout
		// halted, immediately before helm runs. The upgrade has to leave that halted state
		// alone: the instances the partition pinned stay at the old revision and the ones
		// already replaced stay where they are.
		coordinatedPodsBefore      map[string]map[string]PodFacts
		coordinatedPodsAtPartition map[string]map[string]PodFacts

		coordinatedPolicy *workloadsv1alpha2.CoordinatedPolicy
		// changedPolicy is the policy bound to fxChangedInputs, which uses the three
		// inputs whose interpretation changed: an integer maxSkew and a percentage
		// role partition.
		changedPolicy *workloadsv1alpha2.CoordinatedPolicy
		// changedPodsBefore is fxChangedInputs' pods before its rollout, and
		// changedPodsAtHalt once the from-release brought the rollout to a stop.
		changedPodsBefore, changedPodsAtHalt map[string]map[string]PodFacts

		exclusiveGroup  *workloadsv1alpha2.RoleBasedGroup
		exclusiveBefore exclusiveTopologySnapshot
		// frozenSTSBefore is fxFrozen's StatefulSet as the from-release left
		// it. The frozen fixture's own phase 3 spec compares against it.
		frozenSTSBefore *appsv1.StatefulSet
	)

	ginkgo.BeforeAll(
		func() {
			rbgs = buildFixtures(f.Namespace)
			rbgSet = buildSetFixture(f.Namespace)
			coordinatedPolicy = buildCoordinatedPolicy(f.Namespace)
			changedPolicy = buildChangedInputsPolicy(f.Namespace)
			engineRuntimeSet = buildEngineRuntimeSetFixture(f.Namespace)
			legacy = buildV1alpha1Fixture(f.Namespace)
			pending = buildPendingFixture(f.Namespace)
			legacyDiscovery = buildLegacyDiscoveryFixture(f.Namespace)
			legacySet = buildV1alpha1SetFixture(f.Namespace)
			legacySetV2 = buildLegacySetFixture(f.Namespace)
			exclusiveGroup = createExclusiveTopologyFixture(f, fromProfile().exclusiveTopologyFromLabel)
		},
	)

	// The debug dump is wired here rather than through f.RegisterDebugFn, which only
	// runs from f.AfterEach() -- and this suite calls that once in AfterSuite, where
	// the spec report is no longer the failed spec's.
	ginkgo.AfterEach(
		func() {
			if ginkgo.CurrentSpecReport().Failed() {
				dumpUpgradeDebugInfo(f, &before)
			}
		},
	)

	// ---------------------------------------------------------------------------
	// Phase 1: build the "already running on the from-release" world.
	// ---------------------------------------------------------------------------

	ginkgo.It(
		fmt.Sprintf("[phase 1] rejects fields the %s CRDs do not know", fromGitTag()),
		func() { runPruneProbe(f) },
	)

	ginkgo.It(
		"[phase 1] stores an explicit empty update strategy type", func() {
			// v0.7.0's CRDs had no enum on the update strategy type, so an object
			// could carry any string, including the empty one. The typed client's
			// omitempty tags cannot express `type: ""` -- they drop the field -- so
			// this fixture is written through an unstructured object and the field
			// is injected by hand. Phase 3 then has a stored empty value to assert
			// on, which is what a v0.7.0 object written with the field unset
			// actually looks like.
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(buildLegacyStrategyEmptyFixture(f.Namespace))
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			empty := &unstructured.Unstructured{Object: raw}
			gomega.Expect(setFirstRoleStrategyType(empty, "")).To(gomega.Succeed())

			gomega.Expect(f.Client.Create(f.Ctx, empty)).To(gomega.Succeed())

			stored := &unstructured.Unstructured{}
			stored.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxLegacyStrategyEmpty}, stored),
			).To(gomega.Succeed())
			val, found, err := firstRoleStrategyType(stored)
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			gomega.Expect(found).To(
				gomega.BeTrue(), "the explicit empty strategy type was dropped instead of stored",
			)
			gomega.Expect(val).To(gomega.BeEmpty())

			// The fixture is part of the experiment, so it must converge like every
			// other one before the snapshot is taken.
			f.ExpectRbgV2Equal(buildLegacyStrategyEmptyFixture(f.Namespace))
		},
	)

	ginkgo.It(
		fmt.Sprintf("[phase 1] creates RoleBasedGroups on %s and waits for every role to be ready", fromGitTag()), func() {
			for _, rbg := range rbgs {
				ginkgo.By("creating " + rbg.Name)
				gomega.Expect(f.Client.Create(f.Ctx, rbg)).To(gomega.Succeed())
			}
			gomega.Expect(f.Client.Create(f.Ctx, rbgSet)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, engineRuntimeSet)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, legacy)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, legacySet)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, legacySetV2)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, pending)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, legacyDiscovery)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, coordinatedPolicy)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, changedPolicy)).To(gomega.Succeed())

			for _, rbg := range rbgs {
				ginkgo.By("waiting for " + rbg.Name + " to be ready")
				f.ExpectRbgV2Equal(rbg)
			}
			f.ExpectRbgV2ScalingAdapterEqual(findFixture(rbgs, fxScaling))
			f.ExpectRbgSetV2Equal(rbgSet)
			f.ExpectRbgSetV2Equal(engineRuntimeSet)
			f.ExpectRbgSetV2Equal(legacySetV2)
			f.ExpectRbgEqual(legacy)
			f.ExpectRbgSetEqual(legacySet)

			// The two ExpectRbgSet*Equal helpers only wait for the child RBGs to exist,
			// so without this the snapshot could be taken while a child's pods are still
			// starting -- and a baseline of a half-started world proves nothing.
			ginkgo.By("waiting for every RoleBasedGroup in the namespace to be ready")
			waitAllRBGsReady(f, fxPending, fxLegacyDiscovery)

			// And the gate above is not enough on its own, because an RBG's Ready
			// condition is only as good as the workload status it is derived from. This
			// waits on the pods themselves: all of them present, all of them Running.
			ginkgo.By("waiting for every pod the snapshot will record to be Running")
			waitAllPodsRunning(f, fxPending, fxLegacyDiscovery)

			// The never-ready fixture is still required to have got as far as a Pending
			// pod. Without that it would contribute nothing to compare, and "the upgrade
			// left the Pending pod alone" would be a claim about an empty set.
			ginkgo.By("waiting for " + fxPending + " to have a Pending pod")
			waitForPendingPod(f, pending)
			ginkgo.By("waiting for " + fxLegacyDiscovery + " to have a Pending pod")
			waitForPendingPod(f, legacyDiscovery)
		},
	)

	ginkgo.It("[phase 1] leaves a direct legacy RBG without a discovery ConfigMap", func() {
		for _, name := range slices.Sorted(maps.Keys(fromProfile().rewrites.discoveryConfigRBGs)) {
			cm := &corev1.ConfigMap{}
			err := f.Client.Get(
				f.Ctx,
				client.ObjectKey{Namespace: f.Namespace, Name: name},
				cm,
			)
			gomega.Expect(apierrors.IsNotFound(err)).To(
				gomega.BeTrue(), "the from-release should not write a ConfigMap for a legacy-mode RBG",
			)
		}
	})

	ginkgo.It(
		"[phase 1] records the running pods", func() {
			// Marked before the snapshot, not after, so no removal event can slip
			// into the untracked window between the two.
			preUpgradeMark = metav1.Now()
			ginkgo.By(fmt.Sprintf("waiting for the old controller to settle for %s", settleDuration))
			before = waitQuiesced(f)

			gomega.Expect(before).ToNot(gomega.BeEmpty(), "no RoleBasedGroups were captured")

			reportProblems("the pre-upgrade baseline is not ready", baselineProblems(before))

			ginkgo.By(fmt.Sprintf("captured %d RoleBasedGroups before the upgrade", len(before)))
			printSnapshots(before)

			// RBGSnapshot captures the RBG-owned workloads' specs but not their
			// status fields, so the frozen StatefulSet is captured separately.
			frozenSTS, err := f.Clientset.AppsV1().StatefulSets(f.Namespace).Get(
				f.Ctx, frozenWorkload, metav1.GetOptions{},
			)
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			frozenSTSBefore = frozenSTS
		},
	)

	ginkgo.It("[phase 1] records a running group using the legacy exclusive topology selector", func() {
		legacyLabel := fromProfile().exclusiveTopologyFromLabel
		gomega.Eventually(func(g gomega.Gomega) {
			exclusiveBefore = captureExclusiveTopology(g, f, exclusiveGroup, legacyLabel)
		}, utils.Timeout, utils.Interval).Should(gomega.Succeed())
	})

	// ---------------------------------------------------------------------------
	// Phase 2: perform the upgrade.
	// ---------------------------------------------------------------------------

	ginkgo.It(
		"[phase 2] rejects the upgrade with the cutoff gate while pre-cutoff state remains", func() {
			// The default hop keeps exactly the state the gate exists to reject:
			// the frozen deprecated-role fixture and the v1alpha1-only
			// Instance/InstanceSet CRDs. Run one gated upgrade attempt here,
			// before the compatibility hop, and prove the release is blocked
			// before the controller or CRDs can move.
			controllerBefore, err := managerPodNames(f)
			gomega.Expect(err).ToNot(gomega.HaveOccurred())

			ginkgo.By("attempting the upgrade with the cutoff gate enabled")
			args := []string{
				"upgrade", helmRelease(), chartPath(),
				"--namespace", controllerNamespace(),
				"--set", "controller.image.repository=" + toRepo(),
				"--set", "controller.image.tag=" + toTag(),
				"--set", "controller.image.pullPolicy=IfNotPresent",
				"--set", "cutoffCheck.enabled=true",
				"--timeout", "5m",
			}
			out, err := exec.Command("helm", args...).CombinedOutput()
			ginkgo.GinkgoWriter.Printf("gated upgrade output:\n%s\n", out)
			gomega.Expect(err).To(gomega.HaveOccurred(), "the cutoff gate must fail the upgrade on pre-cutoff state")
			gomega.Expect(string(out)).To(gomega.ContainSubstring("cutoff-check"), "the upgrade failed before reaching the cutoff hook")

			ginkgo.By("verifying the cutoff hook reported the pre-cutoff state")
			jobLogs := cutoffCheckJobLogs(f)
			gomega.Expect(jobLogs).To(gomega.ContainSubstring(fxFrozen), "the gate did not report the deprecated-role fixture")
			gomega.Expect(jobLogs).To(gomega.ContainSubstring("instances.workloads.x-k8s.io"),
				"the gate did not report the removed v1alpha1-only Instance CRD")

			ginkgo.By("verifying the controller and CRD bundle were not changed")
			controllerAfter, err := managerPodNames(f)
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			gomega.Expect(controllerAfter).To(gomega.Equal(controllerBefore),
				"the blocked upgrade must not roll the controller")
			gomega.Expect(fromProfile().newBundleMarker.present(f)).To(gomega.BeFalse(),
				"the blocked upgrade must not run the CRD upgrader before the gate")
		},
	)

	ginkgo.It(
		"[phase 2] upgrades the release to the version under test", func() {
			// The upgrade deliberately lands on a cluster that is not at rest. Every other
			// fixture is converged and quiet by now, which is the one state a real upgrade
			// is least likely to arrive in, and a controller that mishandles a half-rolled
			// workload would leave it stuck rather than churn anything else.
			//
			// The rollout is started and then allowed to halt at its partition before helm
			// runs, so the upgrade is guaranteed to land on mixed revisions. Racing a
			// deliberately slow rollout against helm was the earlier approach and it could
			// only report the overlap afterwards, because how long helm takes is not
			// something this suite controls.
			target := findFixture(rbgs, fxMidRoll)
			mutated = append(mutated, target.Name)
			midRollPodsBefore = listPodFactsForRole(gomega.Default, f, target, midRollRole)
			gomega.Expect(midRollPodsBefore).To(gomega.HaveLen(midRollReplicas))

			ginkgo.By("starting a rollout of " + target.Name)
			startMidRollout(f, target)

			ginkgo.By(fmt.Sprintf("waiting for the rollout to halt with %d instances still at the old revision", midRollPartition))
			gomega.Eventually(
				func(g gomega.Gomega) {
					pods := listPodFactsForRole(g, f, target, midRollRole)
					g.Expect(pods).To(gomega.HaveLen(midRollReplicas))
					// Counted by UID, not by name: a RoleInstanceSet gives its pods stable
					// names, so a replaced pod comes back under the name it had and
					// counting names would report a rollout that never started.
					g.Expect(countSurvivors(midRollPodsBefore, pods)).To(
						gomega.Equal(midRollPartition),
						"the rollout did not halt at the partition",
					)
					for name, facts := range pods {
						g.Expect(facts.Phase).To(gomega.Equal(corev1.PodRunning), "pod %s is %s", name, facts.Phase)
					}
				}, utils.Timeout, utils.Interval,
			).Should(gomega.Succeed())
			midRollPodsAtPartition = listPodFactsForRole(gomega.Default, f, target, midRollRole)

			coordinatedPodsBefore, coordinatedPodsAtPartition = prepareCoordinatedMidRollout(f, rbgs, &mutated)
			changedPodsBefore, changedPodsAtHalt = prepareChangedInputsRollout(f, rbgs, &mutated)

			if job := runHelmUpgrade(f); job != nil {
				logs := podLabelMigrationLogs(f, job.Name)
				gomega.Expect(logs).To(gomega.ContainSubstring("candidates=0 patched=0 failed=0 dry-run=false check=true"))
				gomega.Expect(logs).NotTo(gomega.ContainSubstring("WARNING: Pod label migration"))
			} else {
				gomega.Expect(listPodLabelMigrationJobs(f)).To(gomega.BeEmpty(), "the default upgrade must not run Pod label migration")
			}

			// Creating the missing discovery ConfigMap intentionally moves this
			// fixture's pod from Pending to Running. Keep it out of the
			// nothing-else-changed comparison; its own phase 3 spec asserts the
			// ConfigMap migration directly.
			mutated = append(mutated, fxLegacyDiscovery)

			// The cutoff is also an intended status change for the deprecated-role
			// fixture: its Ready condition is replaced by the InvalidSpec blocker.
			// Its own phase 3 spec asserts that change and everything it must not
			// touch.
			mutated = append(mutated, fxFrozen)

			// Asserted rather than reported: the partition holds the fixture here for as
			// long as it takes, so the upgrade cannot have missed the half-rolled state.
			//
			// This also doubles as the check that the halt was real. The wait above can be
			// satisfied by a rollout that is merely between two instances at the moment it
			// samples, whereas this spans the whole helm upgrade, which is far longer than
			// replacing one nginx pod. So a count that has moved means one of two things,
			// and the failure cannot say which: the upgrade rolled instances the partition
			// had pinned, or the partition never pinned them.
			gomega.Expect(
				countSurvivors(midRollPodsBefore, listPodFactsForRole(gomega.Default, f, target, midRollRole)),
			).To(
				gomega.Equal(midRollPartition),
				"instances that partition %d should have pinned at the old revision were rolled, either by "+
					"the upgrade or because the partition never held", midRollPartition,
			)

			// The readiness gate needs an object that already exists and is readable through
			// the only served version (v1alpha2); the pre-upgrade v1alpha1 fixture is it.
			waitForUpgradeReady(f, fxV1alpha1)
		},
	)

	// ---------------------------------------------------------------------------
	// Phase 3: the actual claim.
	// ---------------------------------------------------------------------------

	ginkgo.It(
		"[phase 3] leaves every pod that was already running untouched", func() {
			// The comparison below is only meaningful once the controller has stopped
			// changing things: until then a difference against `before` could just as
			// well be the sampling moment as the upgrade. waitQuiesced establishes that
			// and hands back the sample it established it with.
			//
			// The mid-rollout fixture is excluded from the quiescence check: it is
			// legitimately moving, so leaving it in would never let the wait succeed.
			ginkgo.By(fmt.Sprintf("waiting for two samples %s apart to agree", settleDuration))
			after := waitQuiesced(f, mutated...)

			fs := &findings{}
			runDetectors(fs, f, before, after, preUpgradeMark, fromProfile().rewrites, mutated)
			fs.report()
			expectMigratedPodLabels(after)
		},
	)

	ginkgo.It("[phase 3] stops serving v1alpha1 after the upgrade", func() {
		// The four dual-version CRDs are the upgrade contract: their v1alpha1
		// endpoints must stop serving while their storage flips to v1alpha2. The
		// v1alpha1-only Instance and InstanceSet CRDs intentionally outlive this
		// upgrade; they are inert and are removed manually per the installation
		// docs, so group-wide discovery cannot be the assertion here.
		for _, name := range []string{
			"rolebasedgroups.workloads.x-k8s.io",
			"rolebasedgroupsets.workloads.x-k8s.io",
			"rolebasedgroupscalingadapters.workloads.x-k8s.io",
			"clusterengineruntimeprofiles.workloads.x-k8s.io",
		} {
			crd := &apiextv1.CustomResourceDefinition{}
			gomega.Expect(f.Client.Get(f.Ctx, client.ObjectKey{Name: name}, crd)).To(gomega.Succeed())
			findVersion := func(version string) *apiextv1.CustomResourceDefinitionVersion {
				for i := range crd.Spec.Versions {
					if crd.Spec.Versions[i].Name == version {
						return &crd.Spec.Versions[i]
					}
				}
				return nil
			}
			v1alpha1 := findVersion("v1alpha1")
			gomega.Expect(v1alpha1).NotTo(gomega.BeNil(), "CRD %s lost its v1alpha1 version", name)
			gomega.Expect(v1alpha1.Served).To(gomega.BeFalse(), "CRD %s still serves v1alpha1", name)
			gomega.Expect(v1alpha1.Storage).To(gomega.BeFalse(), "CRD %s still stores v1alpha1", name)
			v1alpha2 := findVersion("v1alpha2")
			gomega.Expect(v1alpha2).NotTo(gomega.BeNil(), "CRD %s lost its v1alpha2 version", name)
			gomega.Expect(v1alpha2.Served).To(gomega.BeTrue(), "CRD %s does not serve v1alpha2", name)
			gomega.Expect(v1alpha2.Storage).To(gomega.BeTrue(), "CRD %s does not store v1alpha2", name)
		}
	})

	ginkgo.It("[phase 3] freezes a deprecated-workload role without touching its workload or pods", func() {
		// fxFrozen is the highest-risk population for this release: an RBG whose
		// role still names a StatefulSet. The upgraded controller must refuse to
		// reconcile it, loudly (the blocker and observedGeneration below), and
		// without disturbing the legacy workload or its pod while doing so.
		target := findFixture(rbgs, fxFrozen)

		frozen := &workloadsv1alpha2.RoleBasedGroup{}
		gomega.Eventually(func(g gomega.Gomega) {
			g.Expect(f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxFrozen}, frozen)).To(gomega.Succeed())
			condition := apimeta.FindStatusCondition(frozen.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
			g.Expect(condition).NotTo(gomega.BeNil(), "frozen RBG carries no Progressing condition")
			g.Expect(condition.Status).To(gomega.Equal(metav1.ConditionTrue))
			g.Expect(condition.Reason).To(gomega.Equal(constants.ProgressingReasonInvalidSpec))
			g.Expect(condition.Message).To(gomega.ContainSubstring("unsupported workload type"))
			ready := apimeta.FindStatusCondition(frozen.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady))
			g.Expect(ready).NotTo(gomega.BeNil(), "frozen RBG carries no Ready condition")
			g.Expect(ready.Status).To(gomega.Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(gomega.Equal(constants.ProgressingReasonInvalidSpec))
			g.Expect(ready.Message).To(gomega.ContainSubstring("reconciliation is blocked"))
			degraded := apimeta.FindStatusCondition(frozen.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
			g.Expect(degraded).NotTo(gomega.BeNil(), "frozen RBG carries no Degraded condition")
			g.Expect(degraded.Status).To(gomega.Equal(metav1.ConditionUnknown),
				"frozen RBG has no RoleInstanceSet observation to confirm recovery state")
			g.Expect(degraded.Reason).To(gomega.Equal(constants.DegradedReasonObservationIncomplete))
			g.Expect(frozen.Status.ObservedGeneration).To(gomega.Equal(frozen.Generation),
				"the freeze must advance observedGeneration, not skip the status write")
		}, utils.Timeout, utils.Interval).Should(gomega.Succeed())

		// The stored spec is exactly what the from-release reconciled: the role
		// still names the StatefulSet, so nothing but status moved.
		gomega.Expect(frozen.Spec.Roles).To(gomega.HaveLen(1))
		gomega.Expect(frozen.Spec.Roles[0].GetWorkloadType()).To(gomega.Equal(constants.StatefulSetWorkloadType))

		// The dedicated checks above cover the intended status transition; this
		// runs the suite's full snapshot comparison so the "nothing but status
		// moved" claim is checked the same way as every other fixture: UID,
		// generation, the whole spec, revisions, owned objects and Services.
		// checkStillReady is dropped rather than taught about the freeze: the
		// conditions are already asserted above, and every other detector must
		// hold exactly.
		// Both sides of the comparison are scoped to the frozen fixture: the
		// other fixtures have their own expected upgrade changes and their own
		// phase 3 spec. checkSameRBGSet compares the maps in both directions,
		// so an unscoped after map would report every other fixture in the
		// namespace as having appeared.
		frozenBefore := map[string]RBGSnapshot{fxFrozen: before[fxFrozen]}
		frozenAfter := map[string]RBGSnapshot{fxFrozen: captureAll(gomega.Default, f)[fxFrozen]}
		frozenDiff := &findings{}
		checkSameRBGSet(frozenDiff, frozenBefore, frozenAfter)
		checkNoPodChurn(frozenDiff, frozenBefore, frozenAfter)
		checkNoRestarts(frozenDiff, frozenBefore, frozenAfter)
		checkPodMetadataStable(frozenDiff, frozenBefore, frozenAfter)
		checkServicesStable(frozenDiff, frozenBefore, frozenAfter, nil)
		checkOwnersStable(frozenDiff, frozenBefore, frozenAfter, nil)
		checkNoRevisionExplosion(frozenDiff, f, frozenBefore, frozenAfter, nil)
		checkDiscoveryConfigVersionStable(frozenDiff, frozenBefore, frozenAfter)
		checkEngineRuntimeLabelStable(frozenDiff, frozenBefore, frozenAfter, nil)
		frozenDiff.report()

		sts, err := f.Clientset.AppsV1().StatefulSets(f.Namespace).Get(f.Ctx, frozenWorkload, metav1.GetOptions{})
		gomega.Expect(err).ToNot(gomega.HaveOccurred())
		gomega.Expect(sts.UID).To(gomega.Equal(frozenSTSBefore.UID), "the StatefulSet was replaced")
		gomega.Expect(sts.Generation).To(gomega.Equal(frozenSTSBefore.Generation), "the StatefulSet spec was rewritten")
		gomega.Expect(sts.Status.ObservedGeneration).To(gomega.Equal(frozenSTSBefore.Status.ObservedGeneration))
		gomega.Expect(sts.Status.ReadyReplicas).To(gomega.Equal(frozenSTSBefore.Status.ReadyReplicas))

		// Identity, restart counts and metadata of the surviving pod, compared
		// through the same detectors as every other fixture. The managed marker
		// may appear when the opt-in pod-label migration hook ran.
		afterPods := listPodFactsForRole(gomega.Default, f, target, frozenRole)
		fs := &findings{}
		checkNoPodChurn(fs, roleSnapshot(fxFrozen, frozenRole, before[fxFrozen].Roles[frozenRole]),
			roleSnapshot(fxFrozen, frozenRole, afterPods))
		frozenPodsBefore := map[string]RBGSnapshot{fxFrozen: {Roles: before[fxFrozen].Roles}}
		frozenPodsAfter := map[string]RBGSnapshot{fxFrozen: {Roles: map[string]map[string]PodFacts{frozenRole: afterPods}}}
		checkNoRestarts(fs, frozenPodsBefore, frozenPodsAfter)
		checkPodMetadataStable(fs, frozenPodsBefore, frozenPodsAfter)
		fs.report()
	})

	ginkgo.It("[phase 3] migrates the generated exclusive topology selector", func() {
		want := exclusiveBefore.ris.Spec.DeepCopy()
		want.RoleInstanceTemplate.Components[0].Template.Spec.Affinity = exclusiveTopologyAffinity(exclusiveGroup, constants.GroupUIDLabelKey)
		gomega.Eventually(func(g gomega.Gomega) {
			after := captureExclusiveTopology(g, f, exclusiveGroup, constants.GroupUIDLabelKey)
			g.Expect(after.ris.UID).To(gomega.Equal(exclusiveBefore.ris.UID))
			g.Expect(storedSpecDiff(want, after.ris.Spec)).To(gomega.BeEmpty())
			g.Expect(after.ris.Status.UpdateRevision).NotTo(gomega.Equal(exclusiveBefore.ris.Status.UpdateRevision))
			g.Expect(after.pod.UID).NotTo(gomega.Equal(exclusiveBefore.pod.UID))
			g.Expect(after.pod.Labels[appsv1.ControllerRevisionHashLabelKey]).NotTo(
				gomega.Equal(exclusiveBefore.pod.Labels[appsv1.ControllerRevisionHashLabelKey]))
		}, utils.Timeout, utils.Interval).Should(gomega.Succeed())
	})

	ginkgo.It("[phase 3] creates the direct legacy RBG's discovery ConfigMap", func() {
		for _, name := range slices.Sorted(maps.Keys(fromProfile().rewrites.discoveryConfigRBGs)) {
			expectDirectRBGDiscoveryConfig(f, name)
		}
	})

	ginkgo.It(
		fmt.Sprintf("[phase 3] leaves the stored spec of %s objects as it was written", fromGitTag()), func() {
			// The new CRDs added restartPolicyConfig alongside the deprecated
			// restartPolicy string. Because restartPolicyConfig itself carries no
			// default, an object that never set it gets nothing defaulted onto it --
			// so the stored spec must still be exactly the v0.7.0 shape. A rewrite
			// here would be the mechanism behind a revision-hash change, and it
			// would show up in this assertion before the pods finished moving.
			lwp := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxLwp}, lwp),
			).To(gomega.Succeed())
			gomega.Expect(lwp.Spec.Roles).To(gomega.HaveLen(1))
			pattern := lwp.Spec.Roles[0].LeaderWorkerPattern
			gomega.Expect(pattern).ToNot(gomega.BeNil())
			gomega.Expect(pattern.RestartPolicy).To( //nolint:staticcheck // asserting the v0.7.0 wire shape
				gomega.Equal(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart),
				"the deprecated restartPolicy string was rewritten",
			)
			gomega.Expect(pattern.RestartPolicyConfig).To(
				gomega.BeNil(), "restartPolicyConfig was written onto an object that never had it",
			)

			cc := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxCustom}, cc),
			).To(gomega.Succeed())
			gomega.Expect(cc.Spec.Roles).To(gomega.HaveLen(1))
			ccPattern := cc.Spec.Roles[0].CustomComponentsPattern
			gomega.Expect(ccPattern).ToNot(gomega.BeNil())
			gomega.Expect(ccPattern.RestartPolicy).To( //nolint:staticcheck // asserting the v0.7.0 wire shape
				gomega.Equal(workloadsv1alpha2.RestartPolicyNone),
				"the deprecated restartPolicy string was rewritten",
			)
			gomega.Expect(ccPattern.RestartPolicyConfig).To(
				gomega.BeNil(), "restartPolicyConfig was written onto an object that never had it",
			)
		},
	)

	ginkgo.It(
		fmt.Sprintf("[phase 3] leaves the stored update strategy type of %s objects as it was written", fromGitTag()), func() {
			// The new CRDs add an enum to the update strategy type that rejects both
			// values these fixtures store. Any write back of the stored object --
			// controller-driven or not -- would therefore 422 on the new CRDs and
			// silently stop every later write to the role, while the object itself
			// stays broken. That the values survive the upgrade untouched is what
			// lets the mutating webhook heal them on the user's next write instead,
			// which phase 4 exercises.
			legacyRBG := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxLegacyStrategy}, legacyRBG),
			).To(gomega.Succeed())
			gomega.Expect(legacyRBG.Spec.Roles).To(gomega.HaveLen(1))
			gomega.Expect(legacyRBG.Spec.Roles[0].RolloutStrategy).ToNot(gomega.BeNil())
			gomega.Expect(legacyRBG.Spec.Roles[0].RolloutStrategy.RollingUpdate).ToNot(gomega.BeNil())
			gomega.Expect(legacyRBG.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type).To(
				gomega.Equal(workloadsv1alpha2.LegacyRecreateUpdateStrategyType),
				"the stored legacy strategy type was rewritten",
			)

			empty := &unstructured.Unstructured{}
			empty.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxLegacyStrategyEmpty}, empty),
			).To(gomega.Succeed())
			val, found, err := firstRoleStrategyType(empty)
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			gomega.Expect(found).To(
				gomega.BeTrue(), "the explicit empty strategy type was removed from the stored object",
			)
			gomega.Expect(val).To(
				gomega.BeEmpty(), "the stored empty strategy type was rewritten",
			)
		},
	)

	ginkgo.It(
		"[phase 3] leaves a legacy RoleBasedGroupSet template as written, and heals its child", func() {
			// The RBGS controller copies the GroupTemplate verbatim into its children, so
			// a legacy "Recreate" value written before the enum reaches both the stored
			// set and the child the controller stamped out of it. The two diverge at the
			// upgrade. The set has no writer above it, so its template keeps the legacy
			// spelling until someone writes the set -- phase 4 does, and watches the
			// heal. The child is different: the RBGS controller re-applies it with the
			// strategy type normalized, so the stored child is healed to "RecreatePod"
			// on the upgraded controller's first reconcile. Asserting the healed value
			// rather than "unchanged" keeps a second rewrite, or a rewrite to anything
			// else, a failure.
			set := &workloadsv1alpha2.RoleBasedGroupSet{}
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxLegacySet}, set),
			).To(gomega.Succeed())
			gomega.Expect(set.Spec.GroupTemplate.Spec.Roles).To(gomega.HaveLen(1))
			gomega.Expect(set.Spec.GroupTemplate.Spec.Roles[0].RolloutStrategy).ToNot(gomega.BeNil())
			gomega.Expect(set.Spec.GroupTemplate.Spec.Roles[0].RolloutStrategy.RollingUpdate).ToNot(gomega.BeNil())
			gomega.Expect(set.Spec.GroupTemplate.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type).To(
				gomega.Equal(workloadsv1alpha2.LegacyRecreateUpdateStrategyType),
				"the stored legacy template strategy type was rewritten",
			)

			child := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: legacySetChildName()}, child),
			).To(gomega.Succeed())
			gomega.Expect(child.Spec.Roles).To(gomega.HaveLen(1))
			gomega.Expect(child.Spec.Roles[0].RolloutStrategy).ToNot(gomega.BeNil())
			gomega.Expect(child.Spec.Roles[0].RolloutStrategy.RollingUpdate).ToNot(gomega.BeNil())
			gomega.Expect(child.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type).To(
				gomega.Equal(workloadsv1alpha2.RecreatePodUpdateStrategyType),
				"the stored legacy strategy type in the child RoleBasedGroup was not healed",
			)
		},
	)

	ginkgo.It(
		"[phase 3] maintains every RoleBasedGroupSet child's discovery ConfigMap", func() {
			// KEP-576 removes the mode selector, so the upgrade's observable #603
			// contract is that each child's ConfigMap exists and continues to follow
			// its spec. These children get no allowance from the pod, stored-spec and
			// revision detectors.
			expectSetChildrenMaintainDiscoveryConfig(f, before, fromProfile().rewrites.discoveryConfigChildren)
		},
	)

	ginkgo.It(
		"[phase 3] leaves a half-rolled workload alone and still finishes its rollout", func() {
			// Two separate claims about the fixture the upgrade caught at mixed revisions.
			//
			// First, that the upgrade did not touch it. The partition had it stopped, so
			// "stopped" is the state that has to survive: neither the instances pinned at
			// the old revision nor the ones already replaced may move. That is the same
			// pod-level standard every quiet fixture is held to -- churn, restarts and
			// metadata, not merely a count of survivors -- and it is only reachable
			// because the rollout is halted rather than racing helm. It cannot be folded
			// into the comparisons against `before`, which predates the deliberate churn.
			//
			// The object-level detectors are deliberately not run here: setting the
			// partition rewrote the RoleInstanceSet spec on purpose, so its generation and
			// revisions moved for a reason that has nothing to do with the upgrade.
			//
			// Second, that lifting the partition still converges. A controller that dropped
			// the rollout on the floor -- or advanced currentRevision while the partition
			// was still in force, so the remaining instances no longer look out of date --
			// passes the first claim and fails this one.
			target := findFixture(rbgs, fxMidRoll)

			ginkgo.By("checking the upgrade left the half-rolled pods untouched")
			fs := &findings{}
			atPartition := roleSnapshot(target.Name, midRollRole, midRollPodsAtPartition)
			nowSnap := roleSnapshot(
				target.Name, midRollRole, listPodFactsForRole(gomega.Default, f, target, midRollRole),
			)
			checkNoPodChurn(fs, atPartition, nowSnap)
			checkNoRestarts(fs, atPartition, nowSnap)
			checkPodMetadataStable(fs, atPartition, nowSnap)
			fs.report()

			ginkgo.By("lifting the partition so the rollout can finish")
			releaseMidRollout(f, target)

			// Replacement is checked by UID under the same name, because a RoleInstanceSet
			// brings a replaced pod back under the name it had.
			gomega.Eventually(
				func(g gomega.Gomega) {
					pods := listPodFactsForRole(g, f, target, midRollRole)
					g.Expect(pods).To(gomega.HaveLen(midRollReplicas))
					g.Expect(countSurvivors(midRollPodsBefore, pods)).To(
						gomega.BeZero(), "the rollout is stuck part-way through",
					)
					for name, facts := range pods {
						g.Expect(facts.Phase).To(gomega.Equal(corev1.PodRunning), "pod %s is %s", name, facts.Phase)
					}
				}, utils.Timeout, utils.Interval,
			).Should(gomega.Succeed())

			f.ExpectRbgV2Equal(target)
		},
	)

	ginkgo.It(
		"[phase 3] leaves the coordinated half-rolled group alone and still finishes its rollout", func() {
			assertCoordinatedMidRolloutHeld(f, rbgs, coordinatedPolicy, coordinatedPodsBefore, coordinatedPodsAtPartition)
			assertChangedInputsHeld(f, rbgs, changedPolicy, changedPodsBefore, changedPodsAtHalt)
		},
	)

	ginkgo.It(
		"[phase 3] changes nothing when the upgraded controller starts from cold", func() {
			// The controller process that upgraded these objects has been running since
			// before it last reconciled them, so everything it holds in memory -- informer
			// caches, the revision hashes it computed -- was built while the upgrade was
			// happening. A fresh process rebuilds all of it from what is stored, which is
			// what every later restart of the Deployment does. A rewrite that only happens
			// on a cold cache is invisible until then.
			//
			// The baseline is taken now rather than reusing `before`, and nothing is
			// tolerated: a controller start rewrites no spec content. The upgrade's own
			// changes do not apply either: the shared Service selector was already narrowed
			// by the hop, so narrowing it again here would be a finding.
			mark := metav1.Now()
			baseline := captureAll(gomega.Default, f)
			exclusiveBaseline := captureExclusiveTopology(gomega.Default, f, exclusiveGroup, constants.GroupUIDLabelKey)

			restartController(f, fxV1alpha1)

			ginkgo.By(fmt.Sprintf("letting the restarted controller settle for %s", settleDuration))
			time.Sleep(settleDuration)

			fs := &findings{}
			runDetectors(fs, f, baseline, captureAll(gomega.Default, f), mark, recordedRewrites{}, nil)
			fs.report()
			after := captureExclusiveTopology(gomega.Default, f, exclusiveGroup, constants.GroupUIDLabelKey)
			gomega.Expect(after.ris.Generation).To(gomega.Equal(exclusiveBaseline.ris.Generation))
			gomega.Expect(after.ris.Status.UpdateRevision).To(gomega.Equal(exclusiveBaseline.ris.Status.UpdateRevision))
			gomega.Expect(after.pod.UID).To(gomega.Equal(exclusiveBaseline.pod.UID))
			gomega.Expect(after.pod.Labels[appsv1.ControllerRevisionHashLabelKey]).To(
				gomega.Equal(exclusiveBaseline.pod.Labels[appsv1.ControllerRevisionHashLabelKey]))
		},
	)

	ginkgo.It(
		"[phase 3] changes nothing when the same helm upgrade is run again", func() {
			// A release is upgraded more than once over its life, and the second run of the
			// same chart has to be a no-op. It also separates two explanations of the clean
			// result above that otherwise look identical: that the new controller does not
			// rewrite these objects, and that the rewrite already happened during the first
			// upgrade and simply cannot happen twice.
			//
			// This re-runs the crd-upgrade hook as well, which is the part that drops the
			// conversion caBundle while it replaces the CRDs.
			mark := metav1.Now()
			baseline := captureAll(gomega.Default, f)

			runHelmUpgrade(f)
			waitForUpgradeReady(f, fxV1alpha1)

			ginkgo.By(fmt.Sprintf("letting the controller settle for %s", settleDuration))
			time.Sleep(settleDuration)

			fs := &findings{}
			// A second run of the same chart rewrites nothing, whether or not it
			// replaces the controller pods: a controller start rewrites no spec
			// content, so there is no per-start allowance to scale with the delta.
			runDetectors(fs, f, baseline, captureAll(gomega.Default, f), mark, recordedRewrites{}, nil)
			fs.report()
		},
	)

	runPodCacheRollbackSpec(f)

	// ---------------------------------------------------------------------------
	// Phase 4: the upgraded controller is not merely quiet -- it still works.
	//
	// "Nothing churned" is also true of a controller that crashed on startup or
	// silently stopped reconciling these objects, which would be a worse outcome
	// than a rollout. These specs rule that out. Each one disturbs an RBG on
	// purpose, so that RBG is added to `mutated` and excluded from the later
	// "everything else is still untouched" check.
	// ---------------------------------------------------------------------------

	ginkgo.It(
		"[phase 4] still recreates a pod that is deleted after the upgrade", func() {
			target := findFixture(rbgs, fxDeploy)
			roleName := target.Spec.Roles[0].Name
			mutated = append(mutated, target.Name)

			podsBefore := listPodFactsForRole(gomega.Default, f, target, roleName)
			gomega.Expect(podsBefore).ToNot(gomega.BeEmpty())

			var victim string
			for name := range podsBefore {
				victim = name
				break
			}
			ginkgo.By("deleting pod " + victim)
			gomega.Expect(
				f.Client.Delete(
					f.Ctx, &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{Namespace: f.Namespace, Name: victim},
					},
				),
			).To(gomega.Succeed())

			// The victim is checked by name rather than the whole set, because a
			// replacement legitimately arrives either under a fresh generated name or
			// under the same stable name with a new UID, and the surviving replicas of
			// a multi-replica role must still compare equal.
			gomega.Eventually(
				func(g gomega.Gomega) {
					pods := listPodFactsForRole(g, f, target, roleName)
					g.Expect(pods).To(gomega.HaveLen(len(podsBefore)))
					current, stillThere := pods[victim]
					g.Expect(stillThere && current.UID == podsBefore[victim].UID).To(
						gomega.BeFalse(), "pod %s is still the deleted one", victim,
					)
				}, utils.Timeout, utils.Interval,
			).Should(gomega.Succeed(), "the deleted pod was not replaced")

			f.ExpectRbgV2Equal(target)
		},
	)

	ginkgo.It(
		fmt.Sprintf("[phase 4] still scales a role that %s created", fromGitTag()), func() {
			target := findFixture(rbgs, fxStandalone)
			roleName := target.Spec.Roles[0].Name
			mutated = append(mutated, target.Name)

			ginkgo.By("scaling " + roleName + " to 3")
			scaleRole(f, target, roleName, 3)
			gomega.Eventually(
				func(g gomega.Gomega) {
					g.Expect(listPodFactsForRole(g, f, target, roleName)).To(gomega.HaveLen(3))
				}, utils.Timeout, utils.Interval,
			).Should(gomega.Succeed())
			f.ExpectRbgV2Equal(target)

			ginkgo.By("scaling " + roleName + " back to 2")
			scaleRole(f, target, roleName, 2)
			gomega.Eventually(
				func(g gomega.Gomega) {
					g.Expect(listPodFactsForRole(g, f, target, roleName)).To(gomega.HaveLen(2))
				}, utils.Timeout, utils.Interval,
			).Should(gomega.Succeed())
			f.ExpectRbgV2Equal(target)
		},
	)

	ginkgo.It(
		"[phase 4] rolls only the role whose template actually changed", func() {
			// This is the counterpart to phase 3: it shows the clean result there was
			// not simply an upgraded controller that never rolls anything. The change
			// goes into the shared roleTemplate, which only the dependent role
			// references, so the sibling role must not move.
			target := findFixture(rbgs, fxDeps)
			mutated = append(mutated, target.Name)

			beforeA := listPodFactsForRole(gomega.Default, f, target, roleA)
			beforeB := listPodFactsForRole(gomega.Default, f, target, roleB)
			gomega.Expect(beforeA).ToNot(gomega.BeEmpty())
			gomega.Expect(beforeB).ToNot(gomega.BeEmpty())

			ginkgo.By("changing the container env of roleTemplate " + sharedTemplateName)
			gomega.Expect(
				retry.RetryOnConflict(
					retry.DefaultRetry, func() error {
						live := &workloadsv1alpha2.RoleBasedGroup{}
						if err := f.Client.Get(f.Ctx, client.ObjectKeyFromObject(target), live); err != nil {
							return err
						}
						for i := range live.Spec.RoleTemplates {
							if live.Spec.RoleTemplates[i].Name != sharedTemplateName {
								continue
							}
							containers := live.Spec.RoleTemplates[i].Template.Spec.Containers
							gomega.Expect(containers).ToNot(gomega.BeEmpty())
							containers[0].Env = append(
								containers[0].Env,
								corev1.EnvVar{Name: "UPGRADE_E2E_ROLL", Value: "1"},
							)
						}
						return f.Client.Update(f.Ctx, live)
					},
				),
			).To(gomega.Succeed())

			gomega.Eventually(
				func(g gomega.Gomega) {
					pods := listPodFactsForRole(g, f, target, roleB)
					g.Expect(pods).To(gomega.HaveLen(len(beforeB)))
					for name, facts := range pods {
						old, existed := beforeB[name]
						g.Expect(existed && old.UID == facts.UID).To(
							gomega.BeFalse(), "pod %s of role %s has not been replaced yet", name, roleB,
						)
					}
				}, utils.Timeout, utils.Interval,
			).Should(gomega.Succeed(), "role %s did not roll after its template changed", roleB)

			fs := &findings{}

			ginkgo.By("checking the sibling role did not move")
			checkNoPodChurn(
				fs,
				roleSnapshot(target.Name, roleA, beforeA),
				roleSnapshot(target.Name, roleA, listPodFactsForRole(gomega.Default, f, target, roleA)),
			)

			ginkgo.By("checking every other RoleBasedGroup is still untouched")
			after := exclude(captureAll(gomega.Default, f), mutated...)
			baseline := exclude(before, mutated...)
			checkSameRBGSet(fs, baseline, after)
			checkNoPodChurn(fs, baseline, after)
			checkNoRestarts(fs, baseline, after)
			checkOwnersStable(fs, baseline, after, fromProfile().rewrites.specRewrites)
			checkDiscoveryConfigVersionStable(fs, baseline, after)
			fs.report()
		},
	)

	ginkgo.It(
		"[phase 4] heals legacy update strategy types on the next write through the mutating webhook", func() {
			// The stored values phase 3 confirmed cannot be written again: the new
			// CRD enums reject both. What keeps upgraded clusters working is the
			// mutating webhook, which normalizes a legacy value before validation.
			// This spec performs the first post-upgrade write a user or the
			// controller would make -- a metadata-only update -- and asserts the
			// stored value comes out of it as a value the enum accepts.
			//
			// Both writes change the stored spec, so each fixture may roll its pod;
			// both are added to `mutated` for the untouched checks.
			heal := func(name string) {
				mutated = append(mutated, name)
				key := client.ObjectKey{Namespace: f.Namespace, Name: name}
				ginkgo.By("annotating " + name + " through the mutating webhook")
				gomega.Expect(
					retry.RetryOnConflict(
						retry.DefaultRetry, func() error {
							live := &workloadsv1alpha2.RoleBasedGroup{}
							if err := f.Client.Get(f.Ctx, key, live); err != nil {
								return err
							}
							if live.Annotations == nil {
								live.Annotations = map[string]string{}
							}
							live.Annotations["upgrade-e2e/legacy-strategy-healed"] = "1"
							return f.Client.Update(f.Ctx, live)
						},
					),
				).To(gomega.Succeed())
			}

			heal(fxLegacyStrategy)
			heal(fxLegacyStrategyEmpty)

			legacyRBG := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxLegacyStrategy}, legacyRBG),
			).To(gomega.Succeed())
			gomega.Expect(legacyRBG.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type).To(
				gomega.Equal(workloadsv1alpha2.RecreatePodUpdateStrategyType),
				"the mutating webhook did not normalize the legacy strategy type",
			)

			empty := &unstructured.Unstructured{}
			empty.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxLegacyStrategyEmpty}, empty),
			).To(gomega.Succeed())
			val, found, err := firstRoleStrategyType(empty)
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			gomega.Expect(found).To(
				gomega.BeTrue(), "the mutating webhook did not default the empty strategy type",
			)
			gomega.Expect(val).To(gomega.Equal(string(workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType)))
		},
	)

	ginkgo.It(
		"[phase 4] heals a legacy RoleBasedGroupSet template without re-updating its children", func() {
			// The RoleBasedGroupSet defaulter only runs on the set's own spec writes, so
			// the stored template can keep the legacy "Recreate" spelling while a child
			// gets healed on its own write at any time. An unnormalized comparison would
			// then read parent(Recreate) and child(RecreatePod) as different and re-issue
			// child updates forever (webhooks on) or fail validation on every write
			// (webhooks off). The controller must normalize before comparing and before
			// assigning into children so the healed child is left alone, and the children
			// must stay quiet once the template itself heals.
			children := childRBGNames(f, fxLegacySet)
			gomega.Expect(children).To(
				gomega.HaveLen(1), "the legacy set has no child RoleBasedGroup, so there is nothing to observe",
			)
			childName := children[0]
			childKey := client.ObjectKey{Namespace: f.Namespace, Name: childName}

			ginkgo.By("healing the child through its own write while the template stays legacy")
			gomega.Expect(
				retry.RetryOnConflict(
					retry.DefaultRetry, func() error {
						live := &workloadsv1alpha2.RoleBasedGroup{}
						if err := f.Client.Get(f.Ctx, childKey, live); err != nil {
							return err
						}
						return f.Client.Update(f.Ctx, live)
					},
				),
			).To(gomega.Succeed())

			child := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Eventually(
				func(g gomega.Gomega) {
					g.Expect(f.Client.Get(f.Ctx, childKey, child)).To(gomega.Succeed())
					g.Expect(child.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type).To(
						gomega.Equal(workloadsv1alpha2.RecreatePodUpdateStrategyType),
						"the mutating webhook did not normalize the child's legacy strategy type",
					)
				}, utils.Timeout, utils.Interval,
			).Should(gomega.Succeed())

			ginkgo.By("letting the RBGS controller reconcile against the healed child")
			time.Sleep(settleDuration)
			quietBefore := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(f.Client.Get(f.Ctx, childKey, quietBefore)).To(gomega.Succeed())
			time.Sleep(settleDuration)
			quietAfter := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(f.Client.Get(f.Ctx, childKey, quietAfter)).To(gomega.Succeed())
			// Generation is the discriminator: the divergence loop the fix removes is a
			// spec rewrite on every reconcile, and only spec writes advance generation.
			// ResourceVersion is deliberately not asserted -- any status write bumps it
			// (see the PodFacts comment in snapshot.go).
			gomega.Expect(quietAfter.Generation).To(gomega.Equal(quietBefore.Generation))
			gomega.Expect(quietAfter.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type).To(
				gomega.Equal(workloadsv1alpha2.RecreatePodUpdateStrategyType),
				"the RBGS controller wrote the legacy template value back into the healed child",
			)

			ginkgo.By("healing the set's template with a metadata-only write")
			mutated = append(mutated, fxLegacySet)
			mutated = append(mutated, childName)
			setKey := client.ObjectKey{Namespace: f.Namespace, Name: fxLegacySet}
			gomega.Expect(
				retry.RetryOnConflict(
					retry.DefaultRetry, func() error {
						live := &workloadsv1alpha2.RoleBasedGroupSet{}
						if err := f.Client.Get(f.Ctx, setKey, live); err != nil {
							return err
						}
						if live.Annotations == nil {
							live.Annotations = map[string]string{}
						}
						live.Annotations["upgrade-e2e/legacy-set-healed"] = "1"
						return f.Client.Update(f.Ctx, live)
					},
				),
			).To(gomega.Succeed())

			set := &workloadsv1alpha2.RoleBasedGroupSet{}
			gomega.Eventually(
				func(g gomega.Gomega) {
					g.Expect(f.Client.Get(f.Ctx, setKey, set)).To(gomega.Succeed())
					g.Expect(set.Spec.GroupTemplate.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type).To(
						gomega.Equal(workloadsv1alpha2.RecreatePodUpdateStrategyType),
						"the mutating webhook did not normalize the set's legacy template type",
					)
				}, utils.Timeout, utils.Interval,
			).Should(gomega.Succeed())

			ginkgo.By("requiring the children to stay quiet once the template is healed")
			time.Sleep(settleDuration)
			templateHealedBefore := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(f.Client.Get(f.Ctx, childKey, templateHealedBefore)).To(gomega.Succeed())
			time.Sleep(settleDuration)
			templateHealedAfter := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(f.Client.Get(f.Ctx, childKey, templateHealedAfter)).To(gomega.Succeed())
			gomega.Expect(templateHealedAfter.Generation).To(gomega.Equal(templateHealedBefore.Generation))
		},
	)

	ginkgo.It(
		"[phase 4] keeps the discovery ConfigMap of a RoleBasedGroupSet child current", func() {
			// What the pin to refine mode is for. Outside refine mode the controller
			// skips the child's discovery ConfigMap, so a membership change made
			// through the set template reached the child's spec and its pods but
			// never /etc/rbg/config.yaml (#603). Scaling the template role must now
			// show up in the ConfigMap, and the template sync that carries the new
			// replica count is the write that used to remove the mode annotation.
			children := childRBGNames(f, fxSet)
			gomega.Expect(children).To(
				gomega.HaveLen(1), "the set fixture has no child RoleBasedGroup, so there is nothing to observe",
			)
			childName := children[0]
			mutated = append(mutated, fxSet, childName)

			expectSetChildDiscoveryConfigFollowsScale(f, fxSet, childName)
		},
	)

	ginkgo.It(
		"[phase 4] accepts the RoleBasedGroupWarmup API the upgrade introduced", func() {
			// A shallow check on purpose: the point is that the new API surface is
			// reachable on an upgraded cluster, not that warmup works -- the main e2e
			// suite owns that.
			target := findFixture(rbgs, fxSts)
			warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{Namespace: f.Namespace, Name: "up-warmup"},
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					Policies: &workloadsv1alpha2.WarmupPolicies{
						TTLSecondsAfterFinished: ptr.To(int32(60)),
					},
					TargetRoleBasedGroup: &workloadsv1alpha2.TargetRoleBasedGroup{
						Name: target.Name,
						Roles: map[string]workloadsv1alpha2.WarmupActions{
							target.Spec.Roles[0].Name: {
								ImagePreload: &workloadsv1alpha2.ImagePreloadAction{
									Images: []string{utils.DefaultImage},
								},
							},
						},
					},
				},
			}
			gomega.Expect(f.Client.Create(f.Ctx, warmup)).To(gomega.Succeed())
			ginkgo.DeferCleanup(
				func() {
					gomega.Expect(client.IgnoreNotFound(f.Client.Delete(f.Ctx, warmup))).To(gomega.Succeed())
				},
			)

			gomega.Eventually(
				func(g gomega.Gomega) {
					live := &workloadsv1alpha2.RoleBasedGroupWarmup{}
					g.Expect(f.Client.Get(f.Ctx, client.ObjectKeyFromObject(warmup), live)).To(gomega.Succeed())
					g.Expect(live.Status.Phase).ToNot(gomega.BeEmpty(), "the warmup was never reconciled")
				}, utils.Timeout, utils.Interval,
			).Should(gomega.Succeed())
		},
	)
}

// runPruneProbe is the phase-1 spec body that proves the fixtures are being written
// against the old schema: it writes a field the from-release CRDs do not know and
// observes the apiserver pruning it. Extracted from RunUpgradeSpecs because the
// profile gate below is what tips that function over the gocyclo budget.
func runPruneProbe(f *framework.Framework) {
	if !fromProfile().prunesRestartPolicyConfig {
		// The probe watches a field the old CRDs prune. v0.8.0 already knows
		// restartPolicyConfig, and no schema change between v0.8.0 and the version
		// under test adds another RoleBasedGroup field to watch, so this hop has
		// nothing to probe with. The legacy-strategy fixtures carry the proof
		// instead: their spellings only store because the old CRDs have no enum to
		// reject them.
		ginkgo.Skip(fmt.Sprintf(
			"the %s CRDs do not prune restartPolicyConfig, so there is no field this probe can watch",
			fromGitTag()))
	}

	// Positive proof that the fixtures really are being written against the old
	// schema. The preflight infers this from the absent new-bundle marker; this
	// observes the pruning itself, which is the property phase 3 depends on: if a
	// newer field survived here, the fixtures would not be from-release-shaped and
	// the whole comparison would be measuring nothing.
	probe := wrappersv2.BuildBasicRoleBasedGroup("up-prune-probe", f.Namespace).
		WithRoles(
			[]workloadsv1alpha2.RoleSpec{
				wrappersv2.BuildLeaderWorkerRole("probe").
					WithReplicas(1).
					WithSize(2).
					WithRestartPolicy(workloadsv1alpha2.RestartPolicyNone).
					WithBaseDelaySeconds(7).
					Obj(),
			},
		).Obj()

	gomega.Expect(f.Client.Create(f.Ctx, probe)).To(gomega.Succeed())
	ginkgo.DeferCleanup(
		func() {
			gomega.Expect(client.IgnoreNotFound(f.Client.Delete(f.Ctx, probe))).To(gomega.Succeed())
		},
	)

	stored := &workloadsv1alpha2.RoleBasedGroup{}
	gomega.Expect(f.Client.Get(f.Ctx, client.ObjectKeyFromObject(probe), stored)).To(gomega.Succeed())
	gomega.Expect(stored.Spec.Roles).To(gomega.HaveLen(1))
	gomega.Expect(stored.Spec.Roles[0].LeaderWorkerPattern).ToNot(gomega.BeNil())
	gomega.Expect(stored.Spec.Roles[0].LeaderWorkerPattern.RestartPolicyConfig).To(
		gomega.BeNil(),
		"restartPolicyConfig survived, so this cluster is not running the %s CRDs and "+
			"the fixtures would not be %s-shaped", fromGitTag(), fromGitTag(),
	)
}

// findFixture returns the fixture with the given name, failing rather than returning
// nil so a renamed fixture surfaces as a clear message instead of a nil dereference.
func findFixture(rbgs []*workloadsv1alpha2.RoleBasedGroup, name string) *workloadsv1alpha2.RoleBasedGroup {
	for _, rbg := range rbgs {
		if rbg.Name == name {
			return rbg
		}
	}
	ginkgo.Fail(fmt.Sprintf("fixture %q is not in the fixture list", name))
	return nil
}

// scaleRole sets one role's replicas on the cluster and mirrors the change onto the
// local fixture, so the ExpectRbg* helpers keep comparing against the intended spec.
func scaleRole(
	f *framework.Framework,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleName string,
	replicas int32,
) {
	gomega.Expect(
		retry.RetryOnConflict(
			retry.DefaultRetry, func() error {
				live := &workloadsv1alpha2.RoleBasedGroup{}
				if err := f.Client.Get(f.Ctx, client.ObjectKeyFromObject(rbg), live); err != nil {
					return err
				}
				for i := range live.Spec.Roles {
					if live.Spec.Roles[i].Name == roleName {
						live.Spec.Roles[i].Replicas = ptr.To(replicas)
					}
				}
				return f.Client.Update(f.Ctx, live)
			},
		),
	).To(gomega.Succeed())

	for i := range rbg.Spec.Roles {
		if rbg.Spec.Roles[i].Name == roleName {
			rbg.Spec.Roles[i].Replicas = ptr.To(replicas)
		}
	}
}

// exclude returns a copy of snaps without the named entries.
func exclude(snaps map[string]RBGSnapshot, names ...string) map[string]RBGSnapshot {
	skip := make(map[string]bool, len(names))
	for _, name := range names {
		skip[name] = true
	}
	out := make(map[string]RBGSnapshot, len(snaps))
	for name, snap := range snaps {
		if !skip[name] {
			out[name] = snap
		}
	}
	return out
}

// waitAllRBGsReady waits until every RoleBasedGroup in the namespace reports Ready,
// except the named ones.
//
// It lists rather than taking a fixture list because the RBGs the set fixtures create are
// not in any list here, and they are exactly the ones the ExpectRbgSet*Equal helpers do
// not wait for: those only require the children to exist.
func waitAllRBGsReady(f *framework.Framework, except ...string) {
	skip := make(map[string]bool, len(except))
	for _, name := range except {
		skip[name] = true
	}

	gomega.Eventually(
		func(g gomega.Gomega) {
			list := &workloadsv1alpha2.RoleBasedGroupList{}
			g.Expect(f.Client.List(f.Ctx, list, client.InNamespace(f.Namespace))).To(gomega.Succeed())
			g.Expect(list.Items).ToNot(gomega.BeEmpty())

			for i := range list.Items {
				rbg := &list.Items[i]
				if skip[rbg.Name] {
					continue
				}
				// A terminating object never reaches Ready, so waiting on one would
				// burn the whole timeout. The prune probe of the first phase 1 spec is
				// deleted in a DeferCleanup and can still be here.
				if rbg.DeletionTimestamp != nil {
					continue
				}
				ready := false
				for _, cond := range rbg.Status.Conditions {
					if cond.Type == string(workloadsv1alpha2.RoleBasedGroupReady) {
						ready = cond.Status == metav1.ConditionTrue
					}
				}
				g.Expect(ready).To(gomega.BeTrue(), "RoleBasedGroup %s is not Ready", rbg.Name)
			}
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())
}

func baselineProblems(snapshots map[string]RBGSnapshot) []string {
	var problems []string
	for name, snap := range snapshots {
		if name == fxPending || name == fxLegacyDiscovery {
			continue
		}
		if snap.Kind == kindRBG && !snap.RBGReady {
			problems = append(problems, fmt.Sprintf("%s is not Ready", name))
		}
		for role, pods := range snap.Roles {
			running := 0
			for _, facts := range pods {
				if facts.Phase == corev1.PodRunning {
					running++
				}
			}
			if running == 0 {
				problems = append(problems, fmt.Sprintf("%s/%s has no Running pod (%d pods total)", name, role, len(pods)))
			}
		}
	}
	return problems
}

// waitAllPodsRunning waits until every role of every RoleBasedGroup in the namespace has
// its full expected pod count and every one of those pods is Running, except for the
// named RBGs.
//
// The Ready gate above cannot establish this, because an RBG's Ready condition inherits
// whatever the workload underneath it calls ready. For a LeaderWorkerSet role that is
// LWS's group accounting, and LWS v0.7.0 counts a group ready when the leader pod is
// Running and Ready and the worker StatefulSet merely has its pods *created*: its
// StatefulsetReady compares Spec.Replicas against Status.Replicas, not against
// Status.ReadyReplicas. A Pending worker beside a Running leader therefore makes the
// whole RBG report Ready, which is how up-v1a1-lw-0-1 reached the baseline still Pending
// and started a minute later.
//
// That matters because `before` is what every later phase compares against: a Pending pod
// captured into it becomes a Pending -> Running difference in phase 3, attributed to an
// upgrade that had nothing to do with it. Teaching checkStillReady to tolerate that would
// instead give up seeing an upgrade that really did restart a pod.
//
// The pod count is the same guard one level lower, and no workload has been observed
// opening the Ready gate with pods missing outright -- the condition also requires
// `*role.Replicas == status.Replicas`. It is here because it does not depend on any
// workload's definition of ready, so it still holds whatever a later version decides that
// word means.
//
// Terminating objects are skipped for the same reason waitAllRBGsReady skips them: the
// prune probe of the first phase 1 spec can still be here, and it will never have pods
// again.
func waitAllPodsRunning(f *framework.Framework, except ...string) {
	skip := make(map[string]bool, len(except))
	for _, name := range except {
		skip[name] = true
	}

	gomega.Eventually(
		func(g gomega.Gomega) {
			list := &workloadsv1alpha2.RoleBasedGroupList{}
			g.Expect(f.Client.List(f.Ctx, list, client.InNamespace(f.Namespace))).To(gomega.Succeed())
			g.Expect(list.Items).ToNot(gomega.BeEmpty())

			var problems []string
			for i := range list.Items {
				rbg := &list.Items[i]
				if skip[rbg.Name] || rbg.DeletionTimestamp != nil {
					continue
				}
				for j := range rbg.Spec.Roles {
					role := &rbg.Spec.Roles[j]
					// The same helper captureRBG uses, so this waits on exactly the pods
					// the snapshot will record.
					pods := listPodFactsForRole(g, f, rbg, role.Name)
					if want, err := expectedPodsForRole(role); err != nil {
						problems = append(problems, fmt.Sprintf("%s/%s: %s", rbg.Name, role.Name, err))
					} else if len(pods) != want {
						problems = append(
							problems,
							fmt.Sprintf("%s/%s: has %d of %d pods", rbg.Name, role.Name, len(pods), want),
						)
					}
					for pod, facts := range pods {
						if facts.Phase != corev1.PodRunning {
							problems = append(
								problems,
								fmt.Sprintf("%s/%s: pod %s is %s", rbg.Name, role.Name, pod, facts.Phase),
							)
						}
					}
				}
			}
			sort.Strings(problems)
			g.Expect(problems).To(
				gomega.BeEmpty(),
				"the namespace has not converged, so the baseline would be a half-started world:\n  - %s",
				strings.Join(problems, "\n  - "),
			)
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())
}

// expectedPodsForRole is how many pods a converged role has: one per replica, times the
// pods each replica is made of.
//
// An unrecognised pattern is an error rather than a guess of one pod per replica, because
// a guess would silently under-count a role a later version adds and quietly weaken the
// gate above -- the failure mode this whole suite exists to avoid.
func expectedPodsForRole(role *workloadsv1alpha2.RoleSpec) (int, error) {
	replicas := ptr.Deref(role.Replicas, 1)

	switch {
	case role.IsStandalonePattern():
		return int(replicas), nil
	case role.IsLeaderWorkerPattern():
		// Size counts the leader, so it is the number of pods per replica outright.
		return int(replicas * ptr.Deref(role.GetLeaderWorkerSize(), 1)), nil
	case role.GetCustomComponentsPattern() != nil:
		perReplica := int32(0)
		for _, component := range role.GetCustomComponentsPattern().Components {
			perReplica += ptr.Deref(component.Size, 1)
		}
		return int(replicas * perReplica), nil
	}
	return 0, fmt.Errorf("no pattern this gate can count pods for")
}

// waitForPendingPod waits until the given RBG's only role has a pod that exists and is
// Pending. Existence is the point: a fixture that never got as far as a pod would make
// every later comparison about it a comparison of two empty sets.
func waitForPendingPod(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup) {
	gomega.Expect(rbg.Spec.Roles).To(gomega.HaveLen(1))
	roleName := rbg.Spec.Roles[0].Name

	gomega.Eventually(
		func(g gomega.Gomega) {
			pods := listPodFactsForRole(g, f, rbg, roleName)
			g.Expect(pods).To(gomega.HaveLen(1))
			for name, facts := range pods {
				g.Expect(facts.Phase).To(
					gomega.Equal(corev1.PodPending),
					"pod %s is %s, so it was scheduled after all and no node carries %s",
					name, facts.Phase, unschedulableNodeLabel,
				)
			}
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())
}

// expectDirectRBGDiscoveryConfig asserts the one-hop rewrite for a direct
// legacy RBG: after the upgrade, its ConfigMap exists, carries only the
// discovery key, is selected by the group-name label, and is controlled by the
// RBG incarnation that owns it.
func expectDirectRBGDiscoveryConfig(f *framework.Framework, name string) {
	rbg := &workloadsv1alpha2.RoleBasedGroup{}
	gomega.Expect(f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: name}, rbg)).To(gomega.Succeed())
	gomega.Expect(rbg.Spec.Roles).To(gomega.HaveLen(1))

	cm := &corev1.ConfigMap{}
	gomega.Expect(f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: name}, cm)).To(gomega.Succeed())
	gomega.Expect(cm.Data).To(gomega.HaveLen(1), "the discovery ConfigMap should contain only config.yaml")
	gomega.Expect(cm.Labels[constants.GroupNameLabelKey]).To(gomega.Equal(name))
	owner := metav1.GetControllerOf(cm)
	gomega.Expect(owner).NotTo(gomega.BeNil())
	gomega.Expect(owner.UID).To(gomega.Equal(rbg.UID))

	config := discoveryConfig(gomega.Default, f, name)
	roleName := rbg.Spec.Roles[0].Name
	gomega.Expect(config.Roles).To(gomega.HaveKey(roleName))
	gomega.Expect(config.Roles[roleName].Size).To(gomega.Equal(int(*rbg.Spec.Roles[0].Replicas)))

	gomega.Eventually(func(g gomega.Gomega) {
		pods := listPodFactsForRole(g, f, rbg, roleName)
		g.Expect(pods).To(gomega.HaveLen(int(*rbg.Spec.Roles[0].Replicas)))
		for pod, facts := range pods {
			g.Expect(facts.Phase).To(
				gomega.Equal(corev1.PodRunning), "pod %s is %s", pod, facts.Phase,
			)
		}
	}, utils.Timeout, utils.Interval).Should(gomega.Succeed())
}

// expectSetChildrenMaintainDiscoveryConfig runs
// expectSetChildMaintainsDiscoveryConfig for every recorded RoleBasedGroupSet child,
// each of which must predate the upgrade.
func expectSetChildrenMaintainDiscoveryConfig(f *framework.Framework, before map[string]RBGSnapshot, children map[string]bool) {
	gomega.Expect(children).ToNot(gomega.BeEmpty(), "the profile records no set child to observe")
	for _, name := range slices.Sorted(maps.Keys(children)) {
		gomega.Expect(before).To(gomega.HaveKey(name), "set child %s was not there before the upgrade", name)
		expectSetChildMaintainsDiscoveryConfig(f, name)
	}
}

// expectSetChildMaintainsDiscoveryConfig asserts the end state for one
// RoleBasedGroupSet child: its stateful roles have the ConfigMap named after the
// group, which the pods mount.
func expectSetChildMaintainsDiscoveryConfig(f *framework.Framework, name string) {
	child := &workloadsv1alpha2.RoleBasedGroup{}
	gomega.Expect(f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: name}, child)).To(gomega.Succeed())
	gomega.Expect(child.HasStatefulRole()).To(
		gomega.BeTrue(), "set child %s has no stateful role, so it has no discovery ConfigMap to observe", name,
	)
	config := discoveryConfig(gomega.Default, f, name)
	for i := range child.Spec.Roles {
		role := &child.Spec.Roles[i]
		if workloadsv1alpha2.IsStatefulRole(role) {
			gomega.Expect(config.Roles).To(
				gomega.HaveKey(role.Name), "the discovery ConfigMap of %s does not list role %s", name, role.Name,
			)
		}
	}
}

// expectSetChildDiscoveryConfigFollowsScale scales the only template role of a set
// from one instance to two and waits for the child's discovery ConfigMap to show it.
func expectSetChildDiscoveryConfigFollowsScale(f *framework.Framework, setName, childName string) {
	setKey := client.ObjectKey{Namespace: f.Namespace, Name: setName}
	set := &workloadsv1alpha2.RoleBasedGroupSet{}
	gomega.Expect(f.Client.Get(f.Ctx, setKey, set)).To(gomega.Succeed())
	gomega.Expect(set.Spec.GroupTemplate.Spec.Roles).To(gomega.HaveLen(1))
	roleName := set.Spec.GroupTemplate.Spec.Roles[0].Name
	gomega.Expect(discoveryConfig(gomega.Default, f, childName).Roles[roleName].Size).To(
		gomega.Equal(1), "the fixture's role is expected to start with one instance",
	)

	ginkgo.By("scaling " + roleName + " to 2 in the template of " + setName)
	gomega.Expect(
		retry.RetryOnConflict(
			retry.DefaultRetry, func() error {
				live := &workloadsv1alpha2.RoleBasedGroupSet{}
				if err := f.Client.Get(f.Ctx, setKey, live); err != nil {
					return err
				}
				live.Spec.GroupTemplate.Spec.Roles[0].Replicas = ptr.To(int32(2))
				return f.Client.Update(f.Ctx, live)
			},
		),
	).To(gomega.Succeed())

	childKey := client.ObjectKey{Namespace: f.Namespace, Name: childName}
	gomega.Eventually(
		func(g gomega.Gomega) {
			child := &workloadsv1alpha2.RoleBasedGroup{}
			g.Expect(f.Client.Get(f.Ctx, childKey, child)).To(gomega.Succeed())
			g.Expect(child.Spec.Roles[0].Replicas).To(gomega.Equal(ptr.To(int32(2))))
			g.Expect(discoveryConfig(g, f, childName).Roles[roleName].Size).To(
				gomega.Equal(2), "the discovery ConfigMap of %s was not updated", childName,
			)
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())

}

// discoveryConfig reads the discovery ConfigMap of one RoleBasedGroup, which is named
// after the group, and parses the config.yaml its pods mount.
func discoveryConfig(g gomega.Gomega, f *framework.Framework, rbgName string) discovery.ClusterConfig {
	cm := &corev1.ConfigMap{}
	g.Expect(
		f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: rbgName}, cm),
	).To(gomega.Succeed(), "RoleBasedGroup %s has no discovery ConfigMap", rbgName)

	var config discovery.ClusterConfig
	g.Expect(yaml.Unmarshal([]byte(cm.Data["config.yaml"]), &config)).To(
		gomega.Succeed(), "the discovery ConfigMap of %s does not parse", rbgName,
	)
	return config
}

// childRBGNames returns the sorted names of the RoleBasedGroups a RoleBasedGroupSet owns.
func childRBGNames(f *framework.Framework, setName string) []string {
	list := &workloadsv1alpha2.RoleBasedGroupList{}
	gomega.Expect(
		f.Client.List(
			f.Ctx, list,
			client.InNamespace(f.Namespace),
			client.MatchingLabels{constants.GroupSetNameLabelKey: setName},
		),
	).To(gomega.Succeed())

	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}
	sort.Strings(names)
	return names
}

// startMidRollout changes the mid-rollout fixture's pod template and pins its lower
// ordinals with a partition, which together start a rollout that halts part-way, and
// mirrors both onto the local fixture so ExpectRbgV2Equal keeps comparing against the
// intended spec.
//
// Both go in one update on purpose. Written separately, the controller could observe the
// new template while the partition was still zero and roll all of the instances before the
// partition arrived, which is the state this fixture exists to avoid.
func startMidRollout(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup) {
	env := corev1.EnvVar{Name: "UPGRADE_E2E_MIDROLL", Value: "1"}
	partition := ptr.To(intstr.FromInt32(midRollPartition))

	gomega.Expect(
		retry.RetryOnConflict(
			retry.DefaultRetry, func() error {
				live := &workloadsv1alpha2.RoleBasedGroup{}
				if err := f.Client.Get(f.Ctx, client.ObjectKeyFromObject(rbg), live); err != nil {
					return err
				}
				containers := midRollTemplate(live).Spec.Containers
				containers[0].Env = append(containers[0].Env, env)
				midRollRollingUpdate(live).Partition = partition
				return f.Client.Update(f.Ctx, live)
			},
		),
	).To(gomega.Succeed())

	containers := midRollTemplate(rbg).Spec.Containers
	containers[0].Env = append(containers[0].Env, env)
	midRollRollingUpdate(rbg).Partition = partition
}

// releaseMidRollout lowers the mid-rollout fixture's partition to zero, which is what lets
// the halted rollout converge, and mirrors the change onto the local fixture so
// ExpectRbgV2Equal keeps comparing against the intended spec.
func releaseMidRollout(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup) {
	released := ptr.To(intstr.FromInt32(0))

	gomega.Expect(
		retry.RetryOnConflict(
			retry.DefaultRetry, func() error {
				live := &workloadsv1alpha2.RoleBasedGroup{}
				if err := f.Client.Get(f.Ctx, client.ObjectKeyFromObject(rbg), live); err != nil {
					return err
				}
				midRollRollingUpdate(live).Partition = released
				return f.Client.Update(f.Ctx, live)
			},
		),
	).To(gomega.Succeed())

	midRollRollingUpdate(rbg).Partition = released
}

// midRollTemplate returns the pod template of the mid-rollout fixture's only role.
func midRollTemplate(rbg *workloadsv1alpha2.RoleBasedGroup) *corev1.PodTemplateSpec {
	gomega.Expect(rbg.Spec.Roles).To(gomega.HaveLen(1))
	pattern := rbg.Spec.Roles[0].StandalonePattern
	gomega.Expect(pattern).ToNot(gomega.BeNil())
	gomega.Expect(pattern.Template).ToNot(gomega.BeNil())
	gomega.Expect(pattern.Template.Spec.Containers).ToNot(gomega.BeEmpty())
	return pattern.Template
}

// midRollRollingUpdate returns the rolling update strategy of the mid-rollout fixture's
// only role, which is where its partition lives.
func midRollRollingUpdate(rbg *workloadsv1alpha2.RoleBasedGroup) *workloadsv1alpha2.RollingUpdate {
	gomega.Expect(rbg.Spec.Roles).To(gomega.HaveLen(1))
	strategy := rbg.Spec.Roles[0].RolloutStrategy
	gomega.Expect(strategy).ToNot(gomega.BeNil())
	gomega.Expect(strategy.RollingUpdate).ToNot(gomega.BeNil())
	return strategy.RollingUpdate
}

// firstRole returns the first entry of spec.roles of an unstructured RoleBasedGroup
// as a map. The unstructured nested-field helpers traverse maps only and do not
// interpret an index as a path element, so the roles slice is taken out first and its
// first element queried directly. A copy is used on the write path below, so mutating
// the returned map never aliases the object it was read from.
func firstRole(rbg *unstructured.Unstructured) (map[string]interface{}, error) {
	roles, found, err := unstructured.NestedSlice(rbg.Object, "spec", "roles")
	if err != nil {
		return nil, err
	}
	if !found || len(roles) == 0 {
		return nil, fmt.Errorf("spec.roles is missing or empty")
	}
	role, ok := roles[0].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("spec.roles[0] is a %T, not a map", roles[0])
	}
	return role, nil
}

// firstRoleStrategyType reads spec.roles[0].rolloutStrategy.rollingUpdate.type of an
// unstructured RoleBasedGroup.
func firstRoleStrategyType(rbg *unstructured.Unstructured) (string, bool, error) {
	role, err := firstRole(rbg)
	if err != nil {
		return "", false, err
	}
	return unstructured.NestedString(role, "rolloutStrategy", "rollingUpdate", "type")
}

// setFirstRoleStrategyType writes value to spec.roles[0].rolloutStrategy.rollingUpdate.type
// of an unstructured RoleBasedGroup. NestedSlice returns a deep copy, so the mutated
// slice is written back explicitly.
func setFirstRoleStrategyType(rbg *unstructured.Unstructured, value string) error {
	role, err := firstRole(rbg)
	if err != nil {
		return err
	}
	if err := unstructured.SetNestedField(role, value, "rolloutStrategy", "rollingUpdate", "type"); err != nil {
		return err
	}
	roles, _, err := unstructured.NestedSlice(rbg.Object, "spec", "roles")
	if err != nil {
		return err
	}
	roles[0] = role
	return unstructured.SetNestedSlice(rbg.Object, roles, "spec", "roles")
}

// countSurvivors returns how many of the pods in before are still the same pod in after.
//
// Identity is the name plus the UID, not the name alone: a RoleInstanceSet gives its pods
// stable names, so a replaced pod comes back under the name it had and counting names
// would report a finished rollout as one that never started.
// cutoffCheckJobLogs returns the concatenated pod logs of the most recent
// cutoff-check hook Job. The Job's delete policy keeps it on failure, which is
// the only state this helper is read from.
func cutoffCheckJobLogs(f *framework.Framework) string {
	ns := controllerNamespace()
	jobs := &batchv1.JobList{}
	gomega.Expect(f.Client.List(f.Ctx, jobs, client.InNamespace(ns))).To(gomega.Succeed())

	var cutoffJobs []batchv1.Job
	for i := range jobs.Items {
		if strings.HasPrefix(jobs.Items[i].Name, cutoffCheckJobPrefix) {
			cutoffJobs = append(cutoffJobs, jobs.Items[i])
		}
	}
	gomega.Expect(cutoffJobs).NotTo(gomega.BeEmpty(), "no cutoff-check Job was created")
	sort.Slice(cutoffJobs, func(i, j int) bool {
		return cutoffJobs[i].CreationTimestamp.Time.Before(cutoffJobs[j].CreationTimestamp.Time)
	})
	job := &cutoffJobs[len(cutoffJobs)-1]

	pods := &corev1.PodList{}
	gomega.Expect(f.Client.List(f.Ctx, pods, client.InNamespace(ns),
		client.MatchingLabels{"job-name": job.Name})).To(gomega.Succeed())
	gomega.Expect(pods.Items).NotTo(gomega.BeEmpty(), "cutoff-check Job %s has no pods", job.Name)

	var logs strings.Builder
	for i := range pods.Items {
		podLogs, err := f.GetPodLogs(ns, pods.Items[i].Name)
		gomega.Expect(err).ToNot(gomega.HaveOccurred(), "could not read cutoff-check pod %s", pods.Items[i].Name)
		logs.WriteString(podLogs)
	}
	return logs.String()
}

func countSurvivors(before, after map[string]PodFacts) int {
	survivors := 0
	for name, old := range before {
		if current, found := after[name]; found && current.UID == old.UID {
			survivors++
		}
	}
	return survivors
}

// startCoordinatedRollout changes both roles' pod templates and pins coordRoleA's lower
// ordinal, which starts a coordinated rollout that halts part-way. The partition lives on
// the role rather than on the policy rule because a rule-level partition is newer than
// v0.7.0 and would be pruned from the stored object.
func startCoordinatedRollout(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup) {
	env := corev1.EnvVar{Name: "UPGRADE_E2E_COORDINATED", Value: "1"}
	partition := ptr.To(intstr.FromInt32(coordPartition))

	gomega.Expect(
		retry.RetryOnConflict(
			retry.DefaultRetry, func() error {
				live := &workloadsv1alpha2.RoleBasedGroup{}
				if err := f.Client.Get(f.Ctx, client.ObjectKeyFromObject(rbg), live); err != nil {
					return err
				}
				for i := range live.Spec.Roles {
					applyCoordinatedRollout(&live.Spec.Roles[i], env, partition)
				}
				return f.Client.Update(f.Ctx, live)
			},
		),
	).To(gomega.Succeed())

	for i := range rbg.Spec.Roles {
		applyCoordinatedRollout(&rbg.Spec.Roles[i], env, partition)
	}
}

// releaseCoordinatedRollout lifts coordRoleA's partition so the halted rollout can finish.
func releaseCoordinatedRollout(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup) {
	released := ptr.To(intstr.FromInt32(0))

	gomega.Expect(
		retry.RetryOnConflict(
			retry.DefaultRetry, func() error {
				live := &workloadsv1alpha2.RoleBasedGroup{}
				if err := f.Client.Get(f.Ctx, client.ObjectKeyFromObject(rbg), live); err != nil {
					return err
				}
				for i := range live.Spec.Roles {
					if live.Spec.Roles[i].Name == coordRoleA {
						live.Spec.Roles[i].RolloutStrategy.RollingUpdate.Partition = released
					}
				}
				return f.Client.Update(f.Ctx, live)
			},
		),
	).To(gomega.Succeed())

	for i := range rbg.Spec.Roles {
		if rbg.Spec.Roles[i].Name == coordRoleA {
			rbg.Spec.Roles[i].RolloutStrategy.RollingUpdate.Partition = released
		}
	}
}

// applyCoordinatedRollout appends the marker env var to a role's template and, for
// coordRoleA, sets its partition.
func applyCoordinatedRollout(role *workloadsv1alpha2.RoleSpec, env corev1.EnvVar, partition *intstr.IntOrString) {
	gomega.Expect(role.StandalonePattern).ToNot(gomega.BeNil())
	gomega.Expect(role.StandalonePattern.Template).ToNot(gomega.BeNil())
	gomega.Expect(role.StandalonePattern.Template.Spec.Containers).ToNot(gomega.BeEmpty())
	containers := role.StandalonePattern.Template.Spec.Containers
	containers[0].Env = append(containers[0].Env, env)

	if role.Name != coordRoleA {
		return
	}
	gomega.Expect(role.RolloutStrategy).ToNot(gomega.BeNil())
	gomega.Expect(role.RolloutStrategy.RollingUpdate).ToNot(gomega.BeNil())
	role.RolloutStrategy.RollingUpdate.Partition = partition
}

// prepareChangedInputsRollout starts a rollout of the fxChangedInputs fixture under a policy that
// carries an integer maxSkew and a percentage role partition, and records its pods before the
// rollout and once the from-release has taken it as far as it goes. Both inputs are read by the
// from-release with the older interpretation, so what this records is the pre-upgrade state the
// hop has to move from.
func prepareChangedInputsRollout(
	f *framework.Framework,
	rbgs []*workloadsv1alpha2.RoleBasedGroup,
	mutated *[]string,
) (before, at map[string]map[string]PodFacts) {
	target := findFixture(rbgs, fxChangedInputs)
	*mutated = append(*mutated, target.Name)

	before = map[string]map[string]PodFacts{
		chgPinned: listPodFactsForRole(gomega.Default, f, target, chgPinned),
		chgPlain:  listPodFactsForRole(gomega.Default, f, target, chgPlain),
	}
	gomega.Expect(before[chgPinned]).To(gomega.HaveLen(chgPinnedReplicas))
	gomega.Expect(before[chgPlain]).To(gomega.HaveLen(chgPlainReplicas))

	ginkgo.By("starting a rollout of " + target.Name + " under its integer maxSkew and percentage partition")
	startChangedInputsRollout(f, target)

	// The from-releases resolve "90%" of four up to the full four, so chgPinned cannot move, and
	// they read the integer maxSkew as zero, so the band collapses. Which role the release then
	// lets through depends on the release, so this waits for every pod to be Running rather than
	// for a particular split; the split is recorded below and every later bound is written
	// against what was actually observed.
	gomega.Eventually(
		func(g gomega.Gomega) {
			for _, role := range []string{chgPinned, chgPlain} {
				pods := listPodFactsForRole(g, f, target, role)
				g.Expect(pods).ToNot(gomega.BeEmpty())
				for name, facts := range pods {
					g.Expect(facts.Phase).To(gomega.Equal(corev1.PodRunning), "pod %s/%s is %s", role, name, facts.Phase)
				}
			}
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())

	// Sampled like the coordinated fixture, so a replacement in flight is not recorded as churn
	// the upgrade caused.
	at = map[string]map[string]PodFacts{}
	for _, role := range []string{chgPinned, chgPlain} {
		gomega.Consistently(
			func(g gomega.Gomega) {
				g.Expect(listPodFactsForRole(g, f, target, role)).ToNot(gomega.BeEmpty())
			}, 5*time.Second, time.Second,
		).Should(gomega.Succeed())
		at[role] = listPodFactsForRole(gomega.Default, f, target, role)
	}

	return before, at
}

// startChangedInputsRollout changes both roles' pod templates in one update so the rule sees a
// single rollout, and leaves the percentage partition where the fixture put it.
func startChangedInputsRollout(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup) {
	env := corev1.EnvVar{Name: "UPGRADE_E2E_CHANGED_INPUTS", Value: "1"}

	gomega.Expect(
		retry.RetryOnConflict(
			retry.DefaultRetry, func() error {
				live := &workloadsv1alpha2.RoleBasedGroup{}
				if err := f.Client.Get(f.Ctx, client.ObjectKeyFromObject(rbg), live); err != nil {
					return err
				}
				for i := range live.Spec.Roles {
					applyChangedInputsRollout(&live.Spec.Roles[i], env)
				}
				return f.Client.Update(f.Ctx, live)
			},
		),
	).To(gomega.Succeed())
}

// applyChangedInputsRollout appends the marker env var to a role's template without touching its
// partition.
func applyChangedInputsRollout(role *workloadsv1alpha2.RoleSpec, env corev1.EnvVar) {
	gomega.Expect(role.StandalonePattern).ToNot(gomega.BeNil())
	gomega.Expect(role.StandalonePattern.Template).ToNot(gomega.BeNil())
	gomega.Expect(role.StandalonePattern.Template.Spec.Containers).ToNot(gomega.BeEmpty())
	containers := role.StandalonePattern.Template.Spec.Containers
	containers[0].Env = append(containers[0].Env, env)
}

// releaseChangedInputsRollout lifts chgPinned's percentage partition so the halted rollout can
// finish.
func releaseChangedInputsRollout(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup) {
	released := ptr.To(intstr.FromInt32(0))

	gomega.Expect(
		retry.RetryOnConflict(
			retry.DefaultRetry, func() error {
				live := &workloadsv1alpha2.RoleBasedGroup{}
				if err := f.Client.Get(f.Ctx, client.ObjectKeyFromObject(rbg), live); err != nil {
					return err
				}
				for i := range live.Spec.Roles {
					if live.Spec.Roles[i].Name == chgPinned {
						live.Spec.Roles[i].RolloutStrategy.RollingUpdate.Partition = released
					}
				}
				return f.Client.Update(f.Ctx, live)
			},
		),
	).To(gomega.Succeed())

	for i := range rbg.Spec.Roles {
		if rbg.Spec.Roles[i].Name == chgPinned {
			rbg.Spec.Roles[i].RolloutStrategy.RollingUpdate.Partition = released
		}
	}
}

// assertChangedInputsHeld checks the hop against the three inputs whose interpretation changed.
// It pins bounds rather than an exact split, because the split the from-release reaches depends
// on the release: the percentage partition may now let exactly the headroom it leaves move, the
// integer maxSkew bounds how far the free role may run ahead, and nothing the from-release
// already replaced is restarted.
func assertChangedInputsHeld(
	f *framework.Framework,
	rbgs []*workloadsv1alpha2.RoleBasedGroup,
	policy *workloadsv1alpha2.CoordinatedPolicy,
	before, at map[string]map[string]PodFacts,
) {
	target := findFixture(rbgs, fxChangedInputs)

	// The hop is allowed to move instances the from-release left: the upgraded reading of "90%"
	// resolves the partition to three of four, so chgPinned has exactly one instance of headroom,
	// and the integer maxSkew lets chgPlain run up to that movement plus the band. Requiring every
	// captured instance to survive would contradict the movement the fixture is built to allow, and
	// would only pass while the upgraded controller had not reconciled yet, so this pins the floor
	// the partition leaves. The bounds on the rest are asserted against `before` below.
	ginkgo.By("checking the hop left " + target.Name + " inside the movement the from-release left")
	pinnedPods := listPodFactsForRole(gomega.Default, f, target, chgPinned)
	gomega.Expect(countSurvivors(at[chgPinned], pinnedPods)).To(
		gomega.BeNumerically(">=", chgPinnedFloor),
		"the hop replaced more than the %d instance of %s the upgraded partition allows",
		chgPinnedReplicas-chgPinnedFloor, chgPinned,
	)

	ginkgo.By("checking the upgraded controller reads the integer maxSkew it was given")
	live := &workloadsv1alpha2.CoordinatedPolicy{}
	gomega.Expect(f.Client.Get(f.Ctx, client.ObjectKeyFromObject(policy), live)).To(gomega.Succeed())
	gomega.Expect(live.Spec.Policies).To(gomega.HaveLen(1))
	gomega.Expect(live.Spec.Policies[0].Strategy.RollingUpdate).ToNot(gomega.BeNil())
	gomega.Expect(live.Spec.Policies[0].Strategy.RollingUpdate.MaxSkew).ToNot(gomega.BeNil())
	gomega.Expect(live.Spec.Policies[0].Strategy.RollingUpdate.MaxSkew.IntValue()).To(gomega.Equal(int(chgMaxSkew)))

	// The from-releases pinned all four instances of chgPinned, so the headroom the upgraded
	// reading of "90%" leaves is the only movement this partition can allow.
	ginkgo.By(fmt.Sprintf(
		"checking the percentage partition lets at most %d instance of %s move while the rule holds",
		chgPinnedReplicas-chgPinnedFloor, chgPinned,
	))
	gomega.Consistently(
		func(g gomega.Gomega) {
			pods := listPodFactsForRole(g, f, target, chgPinned)
			g.Expect(pods).To(gomega.HaveLen(chgPinnedReplicas))
			g.Expect(countSurvivors(before[chgPinned], pods)).To(
				gomega.BeNumerically(">=", chgPinnedFloor),
				"the percentage partition let more than %d instance of %s update",
				chgPinnedReplicas-chgPinnedFloor, chgPinned,
			)

			// The integer maxSkew is a band of two replicas against the slowest role's observed
			// count, so the unpinned role may not get further than that ahead of the pinned one.
			plainPods := listPodFactsForRole(g, f, target, chgPlain)
			plainUpdated := len(before[chgPlain]) - countSurvivors(before[chgPlain], plainPods)
			pinnedUpdated := chgPinnedReplicas - countSurvivors(before[chgPinned], pods)
			g.Expect(plainUpdated-pinnedUpdated).To(
				gomega.BeNumerically("<=", chgMaxSkew),
				"the integer maxSkew of %d did not bound %s against %s", chgMaxSkew, chgPlain, chgPinned,
			)
		}, 10*time.Second, time.Second,
	).Should(gomega.Succeed())

	ginkgo.By("lifting the percentage partition so the rollout can finish")
	releaseChangedInputsRollout(f, target)
	gomega.Eventually(
		func(g gomega.Gomega) {
			for _, role := range []string{chgPinned, chgPlain} {
				pods := listPodFactsForRole(g, f, target, role)
				g.Expect(countSurvivors(before[role], pods)).To(
					gomega.BeZero(), "the rollout of %s is stuck part-way through", role,
				)
				for name, facts := range pods {
					g.Expect(facts.Phase).To(gomega.Equal(corev1.PodRunning), "pod %s/%s is %s", role, name, facts.Phase)
				}
			}
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())
	f.ExpectRbgV2Equal(target)
}

// prepareCoordinatedMidRollout rolls the fxCoordinated fixture to a halt under its
// CoordinatedPolicy and returns its pods before the rollout and once it halted. It lives in a
// function rather than inline because RunUpgradeSpecs is already at the repo's
// cyclomatic-complexity limit.
func prepareCoordinatedMidRollout(
	f *framework.Framework,
	rbgs []*workloadsv1alpha2.RoleBasedGroup,
	mutated *[]string,
) (before, at map[string]map[string]PodFacts) {
	// The second half-rolled fixture is halted by coordRoleA's own role-level partition
	// while it rolls under its CoordinatedPolicy, which is the state the maxSkew rewrite
	// has to be exercised in: the object whose interpretation changed is the one the halted
	// rollout is running under, and the halt itself comes from the partition rather than
	// from the policy. One update carries both roles' new template and the
	// partition that pins coordRoleA, because written separately the old controller
	// could observe the new template while the partition was still zero and roll
	// every instance before it arrived.
	coordTarget := findFixture(rbgs, fxCoordinated)
	*mutated = append(*mutated, coordTarget.Name)
	before = map[string]map[string]PodFacts{
		coordRoleA: listPodFactsForRole(gomega.Default, f, coordTarget, coordRoleA),
		coordRoleB: listPodFactsForRole(gomega.Default, f, coordTarget, coordRoleB),
	}
	gomega.Expect(before[coordRoleA]).To(gomega.HaveLen(coordReplicas))
	gomega.Expect(before[coordRoleB]).To(gomega.HaveLen(coordReplicas))

	ginkgo.By("starting a coordinated rollout of " + coordTarget.Name)
	startCoordinatedRollout(f, coordTarget)

	// The pin is what holds the state. coordRoleB's progress is left to the policy,
	// because the from-releases pace a coordinated rollout differently: this waits
	// for the pinned role to halt and for every pod of both roles to be Running, not
	// for a particular split of coordRoleB.
	ginkgo.By(fmt.Sprintf("waiting for the coordinated rollout to halt with %d instances of %s at the old revision", coordPartition, coordRoleA))
	gomega.Eventually(
		func(g gomega.Gomega) {
			pinned := listPodFactsForRole(g, f, coordTarget, coordRoleA)
			g.Expect(pinned).To(gomega.HaveLen(coordReplicas))
			g.Expect(countSurvivors(before[coordRoleA], pinned)).To(
				gomega.Equal(coordPartition),
				"the coordinated rollout did not halt at the partition",
			)
			for _, role := range []string{coordRoleA, coordRoleB} {
				for name, facts := range listPodFactsForRole(g, f, coordTarget, role) {
					g.Expect(facts.Phase).To(gomega.Equal(corev1.PodRunning), "pod %s/%s is %s", role, name, facts.Phase)
				}
			}
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())

	// Sampled over a few seconds before it is recorded: a replacement in flight in
	// coordRoleB would otherwise enter the snapshot as a missing pod and be reported
	// as churn the upgrade caused.
	at = map[string]map[string]PodFacts{}
	for _, role := range []string{coordRoleA, coordRoleB} {
		gomega.Consistently(
			func(g gomega.Gomega) {
				pods := listPodFactsForRole(g, f, coordTarget, role)
				g.Expect(pods).To(gomega.HaveLen(coordReplicas))
				if role == coordRoleA {
					g.Expect(countSurvivors(before[role], pods)).To(gomega.Equal(coordPartition))
				}
			}, 5*time.Second, time.Second,
		).Should(gomega.Succeed())
		at[role] = listPodFactsForRole(gomega.Default, f, coordTarget, role)
	}

	return before, at
}

// assertCoordinatedMidRolloutHeld checks that the hop left the coordinated mid-rollout where it
// halted, that the policy it read is intact, and that lifting the partition still finishes the
// rollout the old controller started.
func assertCoordinatedMidRolloutHeld(
	f *framework.Framework,
	rbgs []*workloadsv1alpha2.RoleBasedGroup,
	policy *workloadsv1alpha2.CoordinatedPolicy,
	before, at map[string]map[string]PodFacts,
) {
	target := findFixture(rbgs, fxCoordinated)
	// The mid-rollout fixture above is pinned by a partition alone. This one is pinned by
	// coordRoleA's role-level partition while it rolls under a CoordinatedPolicy, the object
	// whose maxSkew interpretation changed: the hop
	// must not restart the instances that already moved, must not roll the ones the
	// partition pinned, and must still be able to finish the rollout the old
	// controller started.
	ginkgo.By("checking the upgrade left the coordinated rollout where it halted")
	fs := &findings{}
	for _, role := range []string{coordRoleA, coordRoleB} {
		atPartition := roleSnapshot(target.Name, role, at[role])
		nowSnap := roleSnapshot(target.Name, role, listPodFactsForRole(gomega.Default, f, target, role))
		checkNoPodChurn(fs, atPartition, nowSnap)
		checkNoRestarts(fs, atPartition, nowSnap)
		checkPodMetadataStable(fs, atPartition, nowSnap)
	}
	fs.report()

	ginkgo.By("checking the upgraded controller keeps the policy it read")
	live := &workloadsv1alpha2.CoordinatedPolicy{}
	gomega.Expect(f.Client.Get(f.Ctx, client.ObjectKeyFromObject(policy), live)).To(gomega.Succeed())
	gomega.Expect(live.Spec.Policies).To(gomega.HaveLen(1))
	gomega.Expect(live.Spec.Policies[0].Roles).To(gomega.ConsistOf(coordRoleA, coordRoleB))
	gomega.Expect(live.Spec.Policies[0].Strategy.RollingUpdate).ToNot(gomega.BeNil())
	gomega.Expect(live.Spec.Policies[0].Strategy.RollingUpdate.MaxSkew.String()).To(gomega.Equal(coordMaxSkew))

	ginkgo.By("lifting the partition so the coordinated rollout can finish")
	releaseCoordinatedRollout(f, target)
	gomega.Eventually(
		func(g gomega.Gomega) {
			for _, role := range []string{coordRoleA, coordRoleB} {
				pods := listPodFactsForRole(g, f, target, role)
				g.Expect(pods).To(gomega.HaveLen(coordReplicas))
				g.Expect(countSurvivors(before[role], pods)).To(
					gomega.BeZero(), "the coordinated rollout of %s is stuck part-way through", role,
				)
				for name, facts := range pods {
					g.Expect(facts.Phase).To(gomega.Equal(corev1.PodRunning), "pod %s/%s is %s", role, name, facts.Phase)
				}
			}
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())
	f.ExpectRbgV2Equal(target)
}
