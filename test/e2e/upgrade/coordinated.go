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
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/e2e/framework"
	"sigs.k8s.io/rbgs/test/utils"
)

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

	// Where the from-release admits the percentage it rounds "90%" of four up to the whole four,
	// so chgPinned cannot move, and it reads the integer maxSkew as zero, so the band collapses.
	// Where it does not, the fixture stores the count form and the pin leaves one instance of
	// headroom from the start. Either way which role the release lets through depends on the
	// release, so this waits for every pod to be Running rather than for a particular split; the
	// split is recorded below and every later bound is written against what was actually observed.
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

	// The hop's own check is about instances the from-release had already replaced, so the
	// snapshot has to be a state that contains one. Both are taken inside the condition, not
	// before it: a wait that only observed a replacement once could return and then be followed
	// by a snapshot taken later, which is a different state -- a pod briefly missing while it is
	// replaced satisfies a survivor count on its own, and the replacement can still be pending
	// when the next list runs. Taking the snapshot only when the condition holds removes that
	// gap, and the condition stays true only while a replaced instance is actually there.
	ginkgo.By("waiting for the from-release to replace an instance of " + chgPlain)
	gomega.Eventually(
		func(g gomega.Gomega) {
			snapshot := make(map[string]map[string]PodFacts, 2)
			for _, role := range []string{chgPinned, chgPlain} {
				pods := listPodFactsForRole(g, f, target, role)
				g.Expect(pods).ToNot(gomega.BeEmpty())
				snapshot[role] = pods
			}
			g.Expect(snapshot[chgPlain]).To(gomega.HaveLen(chgPlainReplicas))
			g.Expect(countSurvivors(before[chgPlain], snapshot[chgPlain])).To(
				gomega.BeNumerically("<", chgPlainReplicas),
				"the from-release has not replaced an instance of %s yet", chgPlain,
			)
			at = snapshot
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())

	// Sampled like the coordinated fixture, so a replacement in flight is not recorded as churn
	// the upgrade caused. The snapshot itself is the one the condition above accepted.
	for _, role := range []string{chgPinned, chgPlain} {
		gomega.Consistently(
			func(g gomega.Gomega) {
				g.Expect(listPodFactsForRole(g, f, target, role)).To(gomega.HaveLen(len(at[role])))
			}, 5*time.Second, time.Second,
		).Should(gomega.Succeed())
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

// assertChangedInputsHeld checks the hop against the two inputs whose interpretation changed:
// the integer maxSkew and the percentage role partition.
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

	// The hop is allowed to move instances the from-release left: on the leg that stored the whole
	// count the upgraded reading resolves "90%" of four to three and releases one instance, and on
	// the leg that stored the count the partition is the same three before and after. The integer
	// maxSkew then lets chgPlain run up to that movement plus the band. Requiring every captured
	// instance to survive would contradict the movement the fixture is built to allow, and would
	// only pass while the upgraded controller had not reconciled yet, so this pins the floor the
	// partition leaves. The bounds on the rest are asserted against `before` below.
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

	// An instance the from-release had already replaced has to come through the hop untouched.
	// Comparing only against the original snapshot cannot see a second replacement: an instance
	// replaced before the hop and again during it leaves that count unchanged, because the
	// replacement is not one of the pods the original snapshot knows. The instances the pre-hop
	// rollout replaced are the ones in the pre-hop snapshot that the original snapshot does not
	// know by that identity, and each of them has to still be there, on the same pod, with the
	// same restart counts. A pod's revision label is not a usable key here: it names the
	// instance's own revision, which differs per instance, not the child's update revision.
	ginkgo.By("checking the hop left the instances the from-release had replaced untouched")
	replacedBeforeHop := 0
	for _, role := range []string{chgPinned, chgPlain} {
		current := listPodFactsForRole(gomega.Default, f, target, role)
		for name, was := range at[role] {
			if original, known := before[role][name]; known && original.UID == was.UID {
				continue
			}
			replacedBeforeHop++
			now, found := current[name]
			gomega.Expect(found).To(gomega.BeTrue(),
				"%s instance %s was replaced before the hop and the hop replaced it again", role, name)
			gomega.Expect(now.UID).To(gomega.Equal(was.UID),
				"%s instance %s was replaced during the hop", role, name)
			gomega.Expect(now.RestartCounts).To(gomega.Equal(was.RestartCounts),
				"%s instance %s restarted during the hop", role, name)
		}
	}
	gomega.Expect(replacedBeforeHop).To(gomega.BeNumerically(">", 0),
		"the pre-hop rollout replaced no instance, so this check proves nothing")

	// The floor the partition leaves is the only movement this pin can allow: on the leg that
	// stored the whole count it is what the upgraded reading releases, and on the other it is
	// what the release stored itself.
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
			// chgPlain has more replicas than the band, so a controller that ignored the bound
			// could put it four ahead and this would catch it.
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
