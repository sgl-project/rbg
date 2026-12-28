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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/yaml"

	"sigs.k8s.io/rbgs/api/workloads/constants"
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
	state := &upgradeState{}

	registerUpgradeHooks(f, state)
	registerPreUpgradeSpecs(f, state)
	registerUpgradeExecutionSpecs(f, state)
	registerPostUpgradeSpecs(f, state)
	registerRecoverySpecs(f, state)
}

// upgradeState holds fixtures and observations shared by the ordered specs.
type upgradeState struct {
	rbgs             []*workloadsv1alpha2.RoleBasedGroup
	rbgSet           *workloadsv1alpha2.RoleBasedGroupSet
	engineRuntimeSet *workloadsv1alpha2.RoleBasedGroupSet
	// pending never becomes ready, so it is kept out of the rbgs list: phase 1
	// treats that list uniformly and this is not a plain ready-by-the-end
	// RoleBasedGroup.
	pending *workloadsv1alpha2.RoleBasedGroup

	// before is the pre-upgrade snapshot every phase 3 assertion compares against.
	before                  map[string]RBGSnapshot
	rewrites                recordedRewrites
	expectSharedServiceSpec bool
	standaloneServiceBefore corev1.Service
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

	exclusiveGroup  *workloadsv1alpha2.RoleBasedGroup
	exclusiveBefore exclusiveTopologySnapshot
	legacyWarmupPod types.UID
}

func registerUpgradeHooks(f *framework.Framework, state *upgradeState) {
	ginkgo.BeforeAll(
		func() {
			state.rbgs = buildFixtures(f.Namespace)
			state.rbgSet = buildSetFixture(f.Namespace)
			state.engineRuntimeSet = buildEngineRuntimeSetFixture(f.Namespace)
			state.pending = buildPendingFixture(f.Namespace)
			state.exclusiveGroup = createExclusiveTopologyFixture(f, fromProfile().exclusiveTopologyFromLabel)
		},
	)

	// The debug dump is wired here rather than through f.RegisterDebugFn, which only
	// runs from f.AfterEach() -- and this suite calls that once in AfterSuite, where
	// the spec report is no longer the failed spec's.
	ginkgo.AfterEach(
		func() {
			if ginkgo.CurrentSpecReport().Failed() {
				dumpUpgradeDebugInfo(f, &state.before)
			}
		},
	)
}

// Phase 1 establishes the baseline on the old release.
func registerPreUpgradeSpecs(f *framework.Framework, state *upgradeState) {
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
			gomega.Expect(val).To(gomega.Equal(storedEmptyStrategyType()),
				"the stored empty strategy type is not the value this release stores for an empty field")

			// The fixture is part of the experiment, so it must converge like every
			// other one before the snapshot is taken.
			f.ExpectRbgV2Equal(buildLegacyStrategyEmptyFixture(f.Namespace))
		},
	)

	ginkgo.It(
		fmt.Sprintf("[phase 1] creates RoleBasedGroups on %s and waits for every role to be ready", fromGitTag()), func() {
			for _, rbg := range state.rbgs {
				ginkgo.By("creating " + rbg.Name)
				gomega.Expect(f.Client.Create(f.Ctx, rbg)).To(gomega.Succeed())
			}
			legacySet := buildLegacySetFixture(f.Namespace)
			gomega.Expect(f.Client.Create(f.Ctx, legacySet)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, state.rbgSet)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, state.engineRuntimeSet)).To(gomega.Succeed())
			gomega.Expect(f.Client.Create(f.Ctx, state.pending)).To(gomega.Succeed())

			for _, rbg := range state.rbgs {
				ginkgo.By("waiting for " + rbg.Name + " to be ready")
				f.ExpectRbgV2Equal(rbg)
			}
			f.ExpectRbgV2ScalingAdapterEqual(findFixture(state.rbgs, fxScaling))
			f.ExpectRbgSetV2Equal(legacySet)
			f.ExpectRbgSetV2Equal(state.rbgSet)
			f.ExpectRbgSetV2Equal(state.engineRuntimeSet)

			// Read back both sources of the legacy spelling before the upgrade.
			for _, name := range []string{fxLegacyStrategy, legacySetChildName()} {
				stored := &unstructured.Unstructured{}
				stored.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
				key := client.ObjectKey{Namespace: f.Namespace, Name: name}
				gomega.Expect(f.Client.Get(f.Ctx, key, stored)).To(gomega.Succeed())
				value, found, err := firstRoleStrategyType(stored)
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
				gomega.Expect(found).To(gomega.BeTrue(), name)
				gomega.Expect(value).To(gomega.Equal(string(storedLegacyStrategyType())), name)
			}

			// The set helpers only wait for the child RBGs to exist,
			// so without this the snapshot could be taken while a child's pods are still
			// starting -- and a baseline of a half-started world proves nothing.
			ginkgo.By("waiting for every RoleBasedGroup in the namespace to be ready")
			waitAllRBGsReady(f, fxPending)

			// And the gate above is not enough on its own, because an RBG's Ready
			// condition is only as good as the workload status it is derived from. This
			// waits on the pods themselves: all of them present, all of them Running.
			ginkgo.By("waiting for every pod the snapshot will record to be Running")
			waitAllPodsRunning(f, fxPending)

			// The never-ready fixture is still required to have got as far as a Pending
			// pod. Without that it would contribute nothing to compare, and "the upgrade
			// left the Pending pod alone" would be a claim about an empty set.
			ginkgo.By("waiting for " + fxPending + " to have a Pending pod")
			waitForPendingPod(f, state.pending)
		},
	)

	ginkgo.It(
		"[phase 1] records the running pods", func() {
			// Marked before the snapshot, not after, so no removal event can slip
			// into the untracked window between the two.
			state.preUpgradeMark = metav1.Now()
			ginkgo.By(fmt.Sprintf("waiting for the old controller to settle for %s", settleDuration))
			state.before = waitQuiesced(f)

			gomega.Expect(state.before).ToNot(gomega.BeEmpty(), "no RoleBasedGroups were captured")

			reportProblems("the pre-upgrade baseline is not ready", baselineProblems(state.before))

			group := findFixture(state.rbgs, fxStandalone)
			role := &group.Spec.Roles[0]
			key := client.ObjectKey{Namespace: f.Namespace, Name: group.GetServiceName(role)}
			gomega.Expect(f.Client.Get(f.Ctx, key, &state.standaloneServiceBefore)).To(gomega.Succeed())
			expectMetadataSubset(state.standaloneServiceBefore.Labels, group.GetCommonLabelsFromRole(role))
			expectMetadataSubset(state.standaloneServiceBefore.Annotations, group.GetCommonAnnotationsFromRole(role))

			ginkgo.By(fmt.Sprintf("captured %d RoleBasedGroups before the upgrade", len(state.before)))
			printSnapshots(state.before)

		},
	)

	ginkgo.It(
		fmt.Sprintf("[phase 1] records a running group using the %s exclusive topology selector", fromGitTag()),
		func() {
			gomega.Eventually(func(g gomega.Gomega) {
				state.exclusiveBefore = captureExclusiveTopology(g, f, state.exclusiveGroup, fromProfile().exclusiveTopologyFromLabel)
			}, utils.Timeout, utils.Interval).Should(gomega.Succeed())
		})

	ginkgo.It(
		fmt.Sprintf("[phase 1] creates a Warmup with an invalid nodeNames entry on %s", fromGitTag()), func() {
			if !fromProfile().warmupNodeNameHop {
				ginkgo.Skip(fmt.Sprintf("%s has no RoleBasedGroupWarmup API", fromGitTag()))
			}
			if !warmupNodeNameTargetBuilt() {
				// Without the fixture the phase 3 warmup spec skips too.
				ginkgo.Skip("only a source-built upgrade target (RBGS_TO_TAG) runs the warmup node-name check")
			}
			state.legacyWarmupPod = createLegacyWarmup(f, fxWarmupInvalidNodeName, warmupInvalidNodeNameEntry)
			// The upgrade deletes this Pod on purpose; keep it out of the churn checks.
			state.mutated = append(state.mutated, fxWarmupInvalidNodeName)
		},
	)
}

// Phase 2 exercises the cutoff gate and upgrades the release.
func registerUpgradeExecutionSpecs(f *framework.Framework, state *upgradeState) {
	ginkgo.It(
		"[phase 2] rejects the upgrade with the cutoff gate while pre-cutoff state remains", func() {
			// The default hop keeps exactly the state the gate exists to reject:
			// the v1alpha1-only Instance/InstanceSet CRDs the from-release
			// installs and this suite deliberately leaves in place. Run one
			// gated upgrade attempt here, before the compatibility hop, and
			// prove the release is blocked before the controller or CRDs can
			// move.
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
			target := findFixture(state.rbgs, fxMidRoll)
			state.mutated = append(state.mutated, target.Name)
			state.midRollPodsBefore = listPodFactsForRole(gomega.Default, f, target, midRollRole)
			gomega.Expect(state.midRollPodsBefore).To(gomega.HaveLen(midRollReplicas))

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
					g.Expect(countSurvivors(state.midRollPodsBefore, pods)).To(
						gomega.Equal(midRollPartition),
						"the rollout did not halt at the partition",
					)
					for name, facts := range pods {
						g.Expect(facts.Phase).To(gomega.Equal(corev1.PodRunning), "pod %s is %s", name, facts.Phase)
					}
				}, utils.Timeout, utils.Interval,
			).Should(gomega.Succeed())
			state.midRollPodsAtPartition = listPodFactsForRole(gomega.Default, f, target, midRollRole)

			if job := runHelmUpgrade(f); job != nil {
				logs := podLabelMigrationLogs(f, job.Name)
				gomega.Expect(logs).To(gomega.ContainSubstring("candidates=0 patched=0 failed=0 dry-run=false check=true"))
				gomega.Expect(logs).NotTo(gomega.ContainSubstring("WARNING: Pod label migration"))
			} else {
				gomega.Expect(listPodLabelMigrationJobs(f)).To(gomega.BeEmpty(), "the default upgrade must not run Pod label migration")
			}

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
				countSurvivors(state.midRollPodsBefore, listPodFactsForRole(gomega.Default, f, target, midRollRole)),
			).To(
				gomega.Equal(midRollPartition),
				"instances that partition %d should have pinned at the old revision were rolled, either by "+
					"the upgrade or because the partition never held", midRollPartition,
			)

			// The readiness gate needs an object that already exists and is readable
			// through the only served version (v1alpha2).
			waitForUpgradeReady(f, fxStandalone)
			state.rewrites = fromProfile().rewrites
			state.expectSharedServiceSpec = targetHasSharedServiceSpec(f)
			if state.expectSharedServiceSpec {
				gomega.Expect(state.rewrites.recordSharedServiceSpecs(f.Namespace, state.before)).To(gomega.Succeed())
			}
		},
	)
}

// Phase 3 verifies that the upgrade preserved existing workloads.
func registerPostUpgradeSpecs(f *framework.Framework, state *upgradeState) {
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
			after := waitQuiesced(f, state.mutated...)

			fs := &findings{}
			runDetectors(fs, f, state.before, after, state.preUpgradeMark, state.rewrites, state.mutated)
			fs.report()
			expectMigratedPodLabels(after)
		},
	)

	ginkgo.It("[phase 3] preserves the shared Service labels and annotations", func() {
		after := &corev1.Service{}
		gomega.Expect(f.Client.Get(f.Ctx, client.ObjectKeyFromObject(&state.standaloneServiceBefore), after)).To(gomega.Succeed())
		gomega.Expect(after.Labels).To(gomega.Equal(state.standaloneServiceBefore.Labels))
		gomega.Expect(after.Annotations).To(gomega.Equal(state.standaloneServiceBefore.Annotations))
	})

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

	ginkgo.It("[phase 3] migrates the generated exclusive topology selector", func() {
		// A from-release that seeds the generated selector from the group's unique hash is
		// the one with a migration to perform: the current controller writes the same value
		// under a different label key, so on those hops this fixture is the single object
		// allowed to change its revision and replace its pod. The migration is a key change,
		// not a value change: both releases derive the value from GenGroupUniqueKey(), which
		// hashes the namespace and name, so the selector does not use the Kubernetes object UID.
		//
		// v0.9.0 already writes the current key, so that leg has nothing to migrate and the
		// same object must come through untouched. The three assertions that only move on a
		// migrated object are therefore gated on the profile: on a leg with no legacy selector
		// they assert the opposite, which is what the leg can actually prove.
		migrates := fromProfile().exclusiveTopologyFromLabel != constants.GroupUIDLabelKey

		want := state.exclusiveBefore.ris.Spec.DeepCopy()
		gomega.Expect(want.SharedHeadlessService).To(gomega.BeNil())
		if state.expectSharedServiceSpec {
			want.SharedHeadlessService = expectedSharedServiceSpec(state.exclusiveGroup, &state.exclusiveGroup.Spec.Roles[0])
		}
		want.RoleInstanceTemplate.Components[0].Template.Spec.Affinity = exclusiveTopologyAffinity(
			state.exclusiveGroup, constants.GroupUIDLabelKey,
		)
		gomega.Eventually(func(g gomega.Gomega) {
			after := captureExclusiveTopology(g, f, state.exclusiveGroup, constants.GroupUIDLabelKey)
			g.Expect(after.ris.UID).To(gomega.Equal(state.exclusiveBefore.ris.UID))
			g.Expect(storedSpecDiff(want, after.ris.Spec)).To(gomega.BeEmpty())
			if !migrates {
				g.Expect(after.ris.Status.UpdateRevision).To(
					gomega.Equal(state.exclusiveBefore.ris.Status.UpdateRevision),
					"this hop has no legacy selector to migrate, so the child revision must not move",
				)
				// Nothing about this fixture may move on a hop with no legacy selector to migrate,
				// except the one spec field the target adds: when its CRD carries
				// RoleInstanceSet.spec.sharedHeadlessService, the controller writes it into the
				// child and that write is the only difference the hop is allowed to make.
				if state.expectSharedServiceSpec {
					expectExclusiveTopologyGainedSharedService(g, state.exclusiveBefore, after)
					return
				}
				expectExclusiveTopologyUnchanged(g, state.exclusiveBefore, after)
				return
			}
			g.Expect(after.ris.Status.UpdateRevision).NotTo(gomega.Equal(state.exclusiveBefore.ris.Status.UpdateRevision))
			g.Expect(after.pod.UID).NotTo(gomega.Equal(state.exclusiveBefore.pod.UID))
			g.Expect(after.pod.Labels[appsv1.ControllerRevisionHashLabelKey]).NotTo(
				gomega.Equal(state.exclusiveBefore.pod.Labels[appsv1.ControllerRevisionHashLabelKey]))
		}, utils.Timeout, utils.Interval).Should(gomega.Succeed())
	})

	ginkgo.It(
		"[phase 3] fails a pre-upgrade Warmup whose nodeNames entry is not a Node name", func() {
			if state.legacyWarmupPod == "" {
				ginkgo.Skip("no pre-upgrade Warmup fixture")
			}
			expectInvalidNodeNameWarmupFailed(f, state.legacyWarmupPod)
		},
	)

	ginkgo.It(
		fmt.Sprintf("[phase 3] leaves the stored spec of %s objects as it was written", fromGitTag()), func() {
			// restartPolicyConfig carries no parent-level default, so an object that
			// never set it gets nothing defaulted onto it. The stored from-release shape
			// must survive the hop unchanged. A rewrite here would be the mechanism behind a
			// revision-hash change, and it would show up in this assertion before the
			// pods finished moving.
			lwp := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxLwp}, lwp),
			).To(gomega.Succeed())
			gomega.Expect(lwp.Spec.Roles).To(gomega.HaveLen(1))
			pattern := lwp.Spec.Roles[0].LeaderWorkerPattern
			gomega.Expect(pattern).ToNot(gomega.BeNil())
			gomega.Expect(pattern.RestartPolicy).To( //nolint:staticcheck // asserting the deprecated wire shape
				gomega.Equal(workloadsv1alpha2.RecreateRoleInstanceOnPodRestart),
				"the deprecated restartPolicy string was rewritten",
			)
			gomega.Expect(pattern.RestartPolicyConfig).To(
				gomega.BeNil(), "restartPolicyConfig was written onto an object that never had it",
			)

			ris := &workloadsv1alpha2.RoleInstanceSet{}
			gomega.Expect(f.Client.Get(f.Ctx, client.ObjectKey{
				Namespace: f.Namespace, Name: lwp.GetWorkloadName(&lwp.Spec.Roles[0]),
			}, ris)).To(gomega.Succeed())
			legacyAddress := corev1.EnvVar{
				Name:  constants.EnvRBGLeaderAddress,
				Value: fmt.Sprintf("$(RBG_ROLE_INSTANCE_NAME)-0.%s.%s", sharedServiceName(fxLwp, lwpRole), f.Namespace),
			}
			gomega.Expect(ris.Spec.RoleInstanceTemplate.Components).To(gomega.HaveLen(2))
			for _, component := range ris.Spec.RoleInstanceTemplate.Components {
				gomega.Expect(component.Template.Spec.Containers[0].Env).To(gomega.ContainElement(legacyAddress),
					"removing the stored %s address placeholder would change the revision", component.Name)
			}

			cc := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxCustom}, cc),
			).To(gomega.Succeed())
			gomega.Expect(cc.Spec.Roles).To(gomega.HaveLen(1))
			ccPattern := cc.Spec.Roles[0].CustomComponentsPattern
			gomega.Expect(ccPattern).ToNot(gomega.BeNil())
			gomega.Expect(ccPattern.RestartPolicy).To( //nolint:staticcheck // asserting the deprecated wire shape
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
			// The new CRDs add an enum to the update strategy type that rejects the raw
			// v1alpha1 spellings. On v0.7.0 and v0.8.0 both fixtures store one, so any
			// write back of the stored object -- controller-driven or not -- would 422 on
			// the new CRDs and silently stop every later write to the role, while the
			// object itself stays broken; that the values survive the upgrade untouched is
			// what lets the mutating webhook heal them on the user's next write instead,
			// which phase 4 exercises.
			//
			// A leg whose defaulter normalized the spelling on write
			// (normalizesStrategyTypeOnWrite) stores values the enum accepts, so there is
			// no heal to preserve and nothing here can 422: the assertion then proves the
			// weaker, still worthwhile thing, that the hop did not rewrite what it found.
			legacyRBG := &workloadsv1alpha2.RoleBasedGroup{}
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxLegacyStrategy}, legacyRBG),
			).To(gomega.Succeed())
			gomega.Expect(legacyRBG.Spec.Roles).To(gomega.HaveLen(1))
			gomega.Expect(legacyRBG.Spec.Roles[0].RolloutStrategy).ToNot(gomega.BeNil())
			gomega.Expect(legacyRBG.Spec.Roles[0].RolloutStrategy.RollingUpdate).ToNot(gomega.BeNil())
			gomega.Expect(legacyRBG.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type).To(
				gomega.Equal(storedLegacyStrategyType()),
				"the stored strategy type is not the one this release stores for the legacy spelling",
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
				gomega.Equal(storedEmptyStrategyType()),
				"the stored empty strategy type is not the value this release stores for an empty field",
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
			//
			// The child is normalized on every leg, by different means: on v0.7.0 and v0.8.0
			// the upgraded controller re-applies it with the healed value, which the snapshot
			// comparison records as a spec rewrite, and on a leg whose defaulter normalized the
			// spelling on write (normalizesStrategyTypeOnWrite) it is stored normalized already.
			// The child assertion is therefore the same on all three legs; only the template,
			// which has no writer above it, keeps the release's own stored value.
			set := &workloadsv1alpha2.RoleBasedGroupSet{}
			gomega.Expect(
				f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: fxLegacySet}, set),
			).To(gomega.Succeed())
			gomega.Expect(set.Spec.GroupTemplate.Spec.Roles).To(gomega.HaveLen(1))
			gomega.Expect(set.Spec.GroupTemplate.Spec.Roles[0].RolloutStrategy).ToNot(gomega.BeNil())
			gomega.Expect(set.Spec.GroupTemplate.Spec.Roles[0].RolloutStrategy.RollingUpdate).ToNot(gomega.BeNil())
			gomega.Expect(set.Spec.GroupTemplate.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type).To(
				gomega.Equal(storedLegacyStrategyType()),
				"the stored template strategy type is not the one this release stores for the legacy spelling",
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
				"the child RoleBasedGroup does not carry the normalized strategy type the set controller applies",
			)
		},
	)

	ginkgo.It(
		"[phase 3] maintains every RoleBasedGroupSet child's discovery ConfigMap", func() {
			// KEP-576 removes the mode selector, so the upgrade's observable #603
			// contract is that each child's ConfigMap exists and continues to follow
			// its spec. The legacy child's strategy and revision changes are
			// checked separately by the snapshot detectors.
			expectSetChildrenMaintainDiscoveryConfig(f, state.before, state.rewrites.discoveryConfigChildren)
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
			target := findFixture(state.rbgs, fxMidRoll)

			ginkgo.By("checking the upgrade left the half-rolled pods untouched")
			fs := &findings{}
			atPartition := roleSnapshot(target.Name, midRollRole, state.midRollPodsAtPartition)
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
					g.Expect(countSurvivors(state.midRollPodsBefore, pods)).To(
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
		"[phase 3] changes nothing when the upgraded controller starts from cold", func() {
			// The controller process that upgraded these objects has been running since
			// before it last reconciled them, so everything it holds in memory -- informer
			// caches, the revision hashes it computed -- was built while the upgrade was
			// happening. A fresh process rebuilds all of it from what is stored, which is
			// what every later restart of the Deployment does. A rewrite that only happens
			// on a cold cache is invisible until then.
			//
			// The baseline is taken now rather than reusing `before`, and nothing is
			// tolerated: a controller start rewrites no spec content.
			mark := metav1.Now()
			baseline := captureAll(gomega.Default, f)
			exclusiveBaseline := captureExclusiveTopology(gomega.Default, f, state.exclusiveGroup, constants.GroupUIDLabelKey)

			restartController(f, fxStandalone)

			ginkgo.By(fmt.Sprintf("letting the restarted controller settle for %s", settleDuration))
			time.Sleep(settleDuration)

			fs := &findings{}
			runDetectors(fs, f, baseline, captureAll(gomega.Default, f), mark, recordedRewrites{}, nil)
			fs.report()
			after := captureExclusiveTopology(gomega.Default, f, state.exclusiveGroup, constants.GroupUIDLabelKey)
			expectExclusiveTopologyUnchanged(gomega.Default, exclusiveBaseline, after)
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
			exclusiveBaseline := captureExclusiveTopology(gomega.Default, f, state.exclusiveGroup, constants.GroupUIDLabelKey)

			runHelmUpgrade(f)
			waitForUpgradeReady(f, fxStandalone)

			ginkgo.By(fmt.Sprintf("letting the controller settle for %s", settleDuration))
			time.Sleep(settleDuration)

			fs := &findings{}
			// A second run of the same chart rewrites nothing, whether or not it
			// replaces the controller pods: a controller start rewrites no spec
			// content, so there is no per-start allowance to scale with the delta.
			runDetectors(fs, f, baseline, captureAll(gomega.Default, f), mark, recordedRewrites{}, nil)
			fs.report()
			expectExclusiveTopologyUnchanged(gomega.Default, exclusiveBaseline,
				captureExclusiveTopology(gomega.Default, f, state.exclusiveGroup, constants.GroupUIDLabelKey))
		},
	)

	runPodCacheRollbackSpec(f)
}

// Phase 4 deliberately disturbs workloads to verify that reconciliation still works.
// Track each affected group so later stability checks exclude it.
func registerRecoverySpecs(f *framework.Framework, state *upgradeState) {
	ginkgo.It(
		"[phase 4] still recreates a pod that is deleted after the upgrade", func() {
			target := findFixture(state.rbgs, fxDeploy)
			roleName := target.Spec.Roles[0].Name
			state.mutated = append(state.mutated, target.Name)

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
			target := findFixture(state.rbgs, fxStandalone)
			roleName := target.Spec.Roles[0].Name
			state.mutated = append(state.mutated, target.Name)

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
			target := findFixture(state.rbgs, fxDeps)
			state.mutated = append(state.mutated, target.Name)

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
			after := exclude(captureAll(gomega.Default, f), state.mutated...)
			baseline := exclude(state.before, state.mutated...)
			checkSameRBGSet(fs, baseline, after)
			checkNoPodChurn(fs, baseline, after)
			checkNoRestarts(fs, baseline, after)
			checkOwnersStable(fs, baseline, after, state.rewrites.specRewrites)
			checkDiscoveryConfigVersionStable(fs, baseline, after)
			fs.report()
		},
	)

	ginkgo.It(
		"[phase 4] heals legacy update strategy types on the next write through the mutating webhook", func() {
			// A release whose defaulter already normalized the spelling on write has
			// nothing left for the upgraded webhook to heal: phase 1 stored the
			// normalized value, so this spec would assert a write that changed
			// nothing and prove nothing about the heal.
			if fromProfile().normalizesStrategyTypeOnWrite {
				ginkgo.Skip(fmt.Sprintf(
					"%s stores the normalized strategy type, so the fixtures never held a legacy value to heal",
					fromGitTag()))
			}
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
				state.mutated = append(state.mutated, name)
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
			//
			// A leg whose defaulter normalized the spelling on write
			// (normalizesStrategyTypeOnWrite) never reaches the diverged state: the
			// template and the child are both stored normalized, so the heal step below is a
			// no-op there. What the spec still proves on that leg is narrower, and it is what
			// the assertions below observe: the child's generation is unchanged across the two
			// observation windows, so the controller issued no spec write to it while it was
			// left alone. That does not rule out a write before the first sample, or repeated
			// writes that leave the persisted spec identical, so the claim stops at the windows
			// rather than covering the controller's behaviour in general.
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
			state.mutated = append(state.mutated, fxLegacySet)
			state.mutated = append(state.mutated, childName)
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
			// The upgraded controller must keep reconciling the whole set chain:
			// scaling the template role has to update both the child RoleBasedGroup
			// and the discovery ConfigMap its pods mount.
			children := childRBGNames(f, fxSet)
			gomega.Expect(children).To(
				gomega.HaveLen(1), "the set fixture has no child RoleBasedGroup, so there is nothing to observe",
			)
			childName := children[0]
			expectSetChildDiscoveryConfigFollowsScale(f, fxSet, childName)
		},
	)

	ginkgo.It(
		"[phase 4] still reconciles the RoleBasedGroupWarmup API after the upgrade", func() {
			// A shallow check on purpose: the point is that the upgraded controller serves
			// and reconciles this API. Whether warmup itself works is the main e2e
			// suite's question.
			target := findFixture(state.rbgs, fxSts)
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

func expectMetadataSubset(actual, expected map[string]string) {
	ginkgo.GinkgoHelper()
	for k, v := range expected {
		gomega.Expect(actual).To(gomega.HaveKeyWithValue(k, v))
	}
}

// runPruneProbe is the phase-1 spec body that proves the fixtures are being written
// against the old schema: it writes a field the from-release CRDs do not know and
// observes the apiserver pruning it.
func runPruneProbe(f *framework.Framework) {
	if !fromProfile().prunesRestartPolicyConfig {
		// The probe watches a field the old CRDs prune. v0.8.0 already knows
		// restartPolicyConfig, and no schema change between v0.8.0 and the version
		// under test adds another RoleBasedGroup field to watch, so this hop has
		// nothing to probe with.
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

// expectSetChildrenMaintainDiscoveryConfig runs
// expectSetChildMaintainsDiscoveryConfig for every recorded RoleBasedGroupSet child,
// each of which must predate the upgrade.
func expectSetChildrenMaintainDiscoveryConfig(
	f *framework.Framework, before map[string]RBGSnapshot, children map[string]bool,
) {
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
	// The member count is checked, not just the name: a payload that lists the role with zero
	// members would satisfy presence, and phase 4 only scales fxSet, so the missing membership
	// of the other child would go unnoticed.
	sizes := discoveryRoleSizes(gomega.Default, f, name)
	for i := range child.Spec.Roles {
		role := &child.Spec.Roles[i]
		if !workloadsv1alpha2.IsStatefulRole(role) {
			continue
		}
		expected := int(ptr.Deref(role.Replicas, 0))
		gomega.Expect(sizes).To(
			gomega.HaveKeyWithValue(role.Name, expected),
			"the discovery ConfigMap of %s does not list role %s with its %d members", name, role.Name, expected,
		)
	}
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
				// burn the whole timeout.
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
		if name == fxPending {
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
// The Ready gate above cannot establish this, because an RBG's Ready condition
// inherits whatever the workload underneath it calls ready, and that definition
// need not require every pod to be Running. A workload whose readiness accounting
// counts a created-but-not-yet-running pod as ready would let a Pending pod into
// the baseline here and start a minute later.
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
// Terminating objects are skipped for the same reason waitAllRBGsReady skips them:
// a terminating object never has its pods again.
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

// expectSetChildDiscoveryConfigFollowsScale scales the only template role of a set
// from one instance to two and waits for the child's discovery ConfigMap to show it.
func expectSetChildDiscoveryConfigFollowsScale(f *framework.Framework, setName, childName string) {
	setKey := client.ObjectKey{Namespace: f.Namespace, Name: setName}
	set := &workloadsv1alpha2.RoleBasedGroupSet{}
	gomega.Expect(f.Client.Get(f.Ctx, setKey, set)).To(gomega.Succeed())
	gomega.Expect(set.Spec.GroupTemplate.Spec.Roles).To(gomega.HaveLen(1))
	roleName := set.Spec.GroupTemplate.Spec.Roles[0].Name
	gomega.Expect(discoveryRoleSizes(gomega.Default, f, childName)[roleName]).To(
		gomega.Equal(1), "the fixture's role is expected to start with one instance",
	)

	// The format is captured before the scale and checked after it. KEP-576 keeps an existing
	// unannotated set on the legacy content, so a replica-only update must not restamp the
	// annotation; comparing the payload against the child's own annotation afterwards would
	// accept a switch that moved both together, which is exactly what a defaulting bug looks
	// like. The last snapshot comparison runs before this scale, so it cannot see it either.
	declaredBefore, payloadBefore := discoveryConfigFormat(gomega.Default, f, childName)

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
			g.Expect(discoveryRoleSizes(g, f, childName)[roleName]).To(
				gomega.Equal(2), "the discovery ConfigMap of %s was not updated", childName,
			)
			declaredAfter, payloadAfter := discoveryConfigFormat(g, f, childName)
			g.Expect(declaredAfter).To(gomega.Equal(declaredBefore),
				"a replica-only update changed the discovery format %s declares", childName)
			g.Expect(payloadAfter).To(gomega.Equal(payloadBefore),
				"a replica-only update changed the format of the discovery ConfigMap of %s", childName)
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())

}

// discoveryRoleSizes reads the discovery ConfigMap of one RoleBasedGroup, which is named
// after the group, and returns the member count of every role it lists.
//
// The format the child is supposed to be written in comes from the child's own annotation, not
// from the payload. Reading the payload's own apiVersion would let an unexpected format
// migration pass: an upgraded controller that wrote the compact form for an unannotated child
// would be decoded with the compact decoder, and the membership and scaling counts would still
// match. An absent annotation is the pre-KEP-576 form.
func discoveryRoleSizes(g gomega.Gomega, f *framework.Framework, rbgName string) map[string]int {
	cm := &corev1.ConfigMap{}
	g.Expect(
		f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: rbgName}, cm),
	).To(gomega.Succeed(), "RoleBasedGroup %s has no discovery ConfigMap", rbgName)

	rbg := &workloadsv1alpha2.RoleBasedGroup{}
	g.Expect(
		f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: rbgName}, rbg),
	).To(gomega.Succeed())

	declared := constants.DiscoveryConfigVersionV1Alpha1
	if annotation := rbg.Annotations[constants.DiscoveryConfigVersionAnnotationKey]; annotation != "" {
		declared = constants.DiscoveryConfigVersion(annotation)
	}
	sizes, err := discoverySizesFromPayload([]byte(cm.Data["config.yaml"]), declared)
	g.Expect(err).ToNot(gomega.HaveOccurred(), "the discovery ConfigMap of %s is not usable", rbgName)
	return sizes
}

// discoveryConfigFormat returns the annotation a RoleBasedGroup carries for its discovery content
// and the format its ConfigMap is actually written in, with an absent header read as the
// pre-KEP-576 form.
//
// The annotation is returned exactly as stored, not defaulted: an unannotated child that acquires
// an explicit "v1alpha1" has changed, even though both values select the same content, and a
// replica-only update that restamped it would otherwise pass the comparison below. The set
// controller preserves implicit legacy children on purpose, so that restamp is a regression to
// catch rather than a normalisation to absorb.
func discoveryConfigFormat(
	g gomega.Gomega, f *framework.Framework, rbgName string,
) (declared, payload constants.DiscoveryConfigVersion) {
	cm := &corev1.ConfigMap{}
	g.Expect(
		f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: rbgName}, cm),
	).To(gomega.Succeed(), "RoleBasedGroup %s has no discovery ConfigMap", rbgName)
	rbg := &workloadsv1alpha2.RoleBasedGroup{}
	g.Expect(
		f.Client.Get(f.Ctx, client.ObjectKey{Namespace: f.Namespace, Name: rbgName}, rbg),
	).To(gomega.Succeed())

	declared = constants.DiscoveryConfigVersion(rbg.Annotations[constants.DiscoveryConfigVersionAnnotationKey])
	var header struct {
		APIVersion string `json:"apiVersion"`
	}
	g.Expect(yaml.Unmarshal([]byte(cm.Data["config.yaml"]), &header)).To(
		gomega.Succeed(), "the discovery ConfigMap of %s does not parse", rbgName,
	)
	payload = constants.DiscoveryConfigVersion(header.APIVersion)
	if payload == "" {
		payload = constants.DiscoveryConfigVersionV1Alpha1
	}
	return declared, payload
}

// discoverySizesFromPayload decodes a discovery payload that is expected to be in the declared
// format and returns the member count of every role.
//
// The pre-KEP-576 form carries no apiVersion at all, so an absent header is that form rather
// than a mismatch; the compact KEP-576 form is the only one that names itself. A payload in the
// other format is an error, which is the regression this guards: the counts parse either way,
// so only the format itself can tell an unexpected migration from a correct hop.
func discoverySizesFromPayload(data []byte, declared constants.DiscoveryConfigVersion) (map[string]int, error) {
	var header struct {
		APIVersion string `json:"apiVersion"`
	}
	if err := yaml.Unmarshal(data, &header); err != nil {
		return nil, fmt.Errorf("discovery payload does not parse: %w", err)
	}
	payload := constants.DiscoveryConfigVersion(header.APIVersion)
	if payload == "" {
		payload = constants.DiscoveryConfigVersionV1Alpha1
	}
	if payload != declared {
		return nil, fmt.Errorf(
			"discovery payload is %q but the object declares %q", payload, declared)
	}

	if declared == constants.DiscoveryConfigVersionV1 {
		var compact discovery.CompactConfig
		if err := yaml.UnmarshalStrict(data, &compact); err != nil {
			return nil, fmt.Errorf("compact discovery payload does not parse: %w", err)
		}
		sizes := make(map[string]int, len(compact.Roles))
		for i := range compact.Roles {
			sizes[compact.Roles[i].Name] = compact.Roles[i].Members
		}
		return sizes, nil
	}

	var config discovery.ClusterConfig
	if err := yaml.UnmarshalStrict(data, &config); err != nil {
		return nil, fmt.Errorf("pre-KEP-576 discovery payload does not parse: %w", err)
	}
	sizes := make(map[string]int, len(config.Roles))
	for name, role := range config.Roles {
		// KEP-576 defines size as the number of serialized address entries, so a size that
		// disagrees with the instances describes nothing a consumer could discover. Trusting it
		// alone would pass a payload of size 1 with no addresses at all.
		if role.Size != len(role.Instances) {
			return nil, fmt.Errorf(
				"pre-KEP-576 discovery payload lists size %d for role %s but %d instances",
				role.Size, name, len(role.Instances))
		}
		sizes[name] = role.Size
	}
	return sizes, nil
}

// podContainerRestarts returns the per-container restart counts of a pod, so a container that
// restarted and recovered in place is visible where pod identity and the revision label are not.
func podContainerRestarts(pod *corev1.Pod) map[string]int32 {
	counts := make(map[string]int32, len(pod.Status.ContainerStatuses))
	for i := range pod.Status.ContainerStatuses {
		status := &pod.Status.ContainerStatuses[i]
		counts[status.Name] = status.RestartCount
	}
	return counts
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

// storedEmptyStrategyType is the value the from-release stores for a role whose update
// strategy type is written as the empty string. v0.7.0 and v0.8.0 had neither an enum nor
// a defaulter on the field, so the empty string is stored exactly as written; v0.9.0 ships
// a defaulter that maps it to InPlaceIfPossible on write.
func storedEmptyStrategyType() string {
	if fromProfile().normalizesStrategyTypeOnWrite {
		return string(workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType)
	}
	return ""
}

// storedLegacyStrategyType is the value the from-release stores for a role written with
// the v1alpha1 "Recreate" spelling. v0.7.0 and v0.8.0 store it verbatim; v0.9.0's
// defaulter normalizes it to RecreatePod on write, so the legacy spelling never reaches
// that release's etcd.
func storedLegacyStrategyType() workloadsv1alpha2.UpdateStrategyType {
	if fromProfile().normalizesStrategyTypeOnWrite {
		return workloadsv1alpha2.RecreatePodUpdateStrategyType
	}
	return workloadsv1alpha2.LegacyRecreateUpdateStrategyType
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
