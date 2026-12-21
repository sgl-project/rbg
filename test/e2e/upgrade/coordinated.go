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

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/e2e/framework"
	"sigs.k8s.io/rbgs/test/utils"
)

// coordinatedEnv marks the pods that run the template the coordinated fixture applies.
const coordinatedEnv = "UPGRADE_E2E_COORDINATED"

// startCoordinatedRollout changes both roles' pod templates and pins coordRoleA's lower
// ordinal, which starts a coordinated rollout that halts part-way. The partition lives on
// the role rather than on the policy rule because a rule-level partition is newer than
// v0.7.0 and would be pruned from the stored object.
func startCoordinatedRollout(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup) {
	env := corev1.EnvVar{Name: coordinatedEnv, Value: "1"}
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

	// One condition accepts the snapshot, because the three facts have to hold together: the child
	// template carries the change, both rosters are complete and Running, and, where the stored
	// partitions leave a role free to move, at least one instance has actually been replaced. Waiting
	// for them separately lets the template check pass before any Pod is replaced, and the snapshot
	// then equals `before`, which makes every replacement check below compare a roster with itself.
	//
	// A nonempty list is not a roster either: listPodFactsForRole skips terminating Pods, so an
	// ordinary replacement can leave three of four in a snapshot read after the check.
	permitsProgress := changedInputsPermitProgress(f, target)
	at = map[string]map[string]PodFacts{}
	gomega.Eventually(
		func(g gomega.Gomega) {
			for _, role := range []string{chgPinned, chgPlain} {
				g.Expect(childTemplateCarriesEnv(f, target, role, changedInputsEnv)).To(gomega.BeTrue(),
					"the %s child still renders the template from before the change", role)
				want := map[string]int{chgPinned: chgPinnedReplicas, chgPlain: chgPlainReplicas}[role]
				pods := listPodFactsForRole(g, f, target, role)
				g.Expect(pods).To(gomega.HaveLen(want), "the %s roster is not complete", role)
				for name, facts := range pods {
					g.Expect(facts.Phase).To(gomega.Equal(corev1.PodRunning), "pod %s/%s is %s", role, name, facts.Phase)
				}
				at[role] = pods
			}
			if permitsProgress {
				replaced := 0
				for _, role := range []string{chgPinned, chgPlain} {
					for name, facts := range at[role] {
						if original, known := before[role][name]; !known || original.UID != facts.UID {
							replaced++
						}
					}
				}
				g.Expect(replaced).To(gomega.BeNumerically(">=", 1),
					"the changed template reached the child but the from-release replaced none of the pods")
			}
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())

	return before, at
}

// changedInputsStoredPartition returns the pinned role's stored partition and whether the live object
// could be read at all. The form it is stored in is asserted rather than inferred from a failed read:
// a leg whose partition was rewritten to a count has to be reported, not read as a leg that never
// stored a percentage.
func changedInputsStoredPartition(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup) (intstr.IntOrString, bool) {
	live := &workloadsv1alpha2.RoleBasedGroup{}
	if err := f.Client.Get(f.Ctx, client.ObjectKeyFromObject(rbg), live); err != nil {
		return intstr.IntOrString{}, false
	}
	for i := range live.Spec.Roles {
		role := &live.Spec.Roles[i]
		if role.Name != chgPinned {
			continue
		}
		if role.RolloutStrategy == nil || role.RolloutStrategy.RollingUpdate == nil ||
			role.RolloutStrategy.RollingUpdate.Partition == nil {
			return intstr.IntOrString{}, true
		}
		return *role.RolloutStrategy.RollingUpdate.Partition, true
	}
	return intstr.IntOrString{}, true
}

// assertPreHopReplacementsSurvive checks the pods the from-release had already replaced against the
// pre-hop snapshot: each of them has to be the same pod, with the same restart counts, in the
// current roster. The movement bound is measured against the original snapshot, which cannot see a
// second replacement of an instance the from-release already replaced, so a pod replaced before the
// hop and replaced again after it would leave the survivor count unchanged and pass. Running this
// inside the stability window as well keeps that from slipping through after the first check.
func assertPreHopReplacementsSurvive(
	g gomega.Gomega,
	current, original, at map[string]PodFacts,
	role string,
) {
	for name, was := range at {
		// A stateful role reuses ordinal names, so the name alone does not say whether this is the
		// instance the fixture started with: a pod replaced before the hop has the same name and a
		// different UID. Only an unchanged identity is exempt from the survival check.
		if known, ok := original[name]; ok && known.UID == was.UID {
			continue
		}
		now, found := current[name]
		g.Expect(found).To(gomega.BeTrue(),
			"%s instance %s was already a replacement before the hop and is gone", role, name)
		g.Expect(now.UID).To(gomega.Equal(was.UID),
			"%s instance %s changed identity after the hop", role, name)
		g.Expect(now.RestartCounts).To(gomega.Equal(was.RestartCounts),
			"%s instance %s restarted after the hop", role, name)
	}
}

// roleHasPodCarryingEnv reports whether at least one live pod of the role carries the environment
// variable, which is the evidence that a replacement landed on the changed template.
func roleHasPodCarryingEnv(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup, roleName, envName string) bool {
	podList := &corev1.PodList{}
	if err := f.Client.List(f.Ctx, podList,
		client.InNamespace(rbg.Namespace),
		client.MatchingLabels{
			constants.GroupNameLabelKey: rbg.Name,
			constants.RoleNameLabelKey:  roleName,
		},
	); err != nil {
		return false
	}
	for i := range podList.Items {
		pod := &podList.Items[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		for _, container := range pod.Spec.Containers {
			for _, env := range container.Env {
				if env.Name == envName {
					return true
				}
			}
		}
	}
	return false
}

// changedInputsEnv marks the pods that run the template this fixture applies.
const changedInputsEnv = "UPGRADE_E2E_CHANGED_INPUTS"

// childTemplateCarriesEnv reports whether the role's rendered child carries the environment
// variable. The template is the evidence that the controller observed the change; the pods are not,
// because the pinned role deliberately keeps most of them on the original template until the
// partition is released.
func childTemplateCarriesEnv(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup, roleName, envName string) bool {
	childList := &workloadsv1alpha2.RoleInstanceSetList{}
	if err := f.Client.List(f.Ctx, childList,
		client.InNamespace(rbg.Namespace),
		client.MatchingLabels{constants.GroupNameLabelKey: rbg.Name},
	); err != nil {
		return false
	}
	wanted := ""
	for i := range rbg.Spec.Roles {
		if rbg.Spec.Roles[i].Name == roleName {
			wanted = rbg.GetWorkloadName(&rbg.Spec.Roles[i])
		}
	}
	for i := range childList.Items {
		child := &childList.Items[i]
		if child.Name != wanted {
			continue
		}
		if len(child.Spec.RoleInstanceTemplate.Components) == 0 {
			return false
		}
		for _, component := range child.Spec.RoleInstanceTemplate.Components {
			carries := false
			for _, container := range component.Template.Spec.Containers {
				for _, env := range container.Env {
					if env.Name == envName {
						carries = true
					}
				}
			}
			if !carries {
				return false
			}
		}
		return true
	}
	return false
}

// changedInputsPermitProgress reports whether the role partitions as the from-release stored them
// leave any instance of the fixture free to move.
func changedInputsPermitProgress(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup) bool {
	live := &workloadsv1alpha2.RoleBasedGroup{}
	if err := f.Client.Get(f.Ctx, client.ObjectKeyFromObject(rbg), live); err != nil {
		return false
	}
	for i := range live.Spec.Roles {
		role := &live.Spec.Roles[i]
		if role.Name != chgPinned && role.Name != chgPlain {
			continue
		}
		replicas := int32(0)
		if role.Replicas != nil {
			replicas = *role.Replicas
		}
		if role.RolloutStrategy == nil || role.RolloutStrategy.RollingUpdate == nil ||
			role.RolloutStrategy.RollingUpdate.Partition == nil {
			return true
		}
		partition, err := intstr.GetScaledValueFromIntOrPercent(role.RolloutStrategy.RollingUpdate.Partition, int(replicas), true)
		if err != nil {
			return false
		}
		if int32(partition) < replicas {
			return true
		}
	}
	return false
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

	// What the hop may do to the pods the from-release left is bounded by the movement the two
	// inputs allow: the partition releases at most its headroom on the pinned role, and the band
	// lets the unpinned role stay that far plus maxSkew ahead of it. The counts above are
	// measured against the original snapshot, which cannot see a second replacement of an
	// instance the from-release had already replaced -- that instance is not one of the pods the
	// original snapshot knows. This bound is measured against the pre-hop snapshot instead, so a
	// replaced instance that is replaced again counts, and so does any movement past the two
	// allowances. The pods that survive must also come through with the same restart counts: a
	// container that restarts and recovers keeps its identity.
	ginkgo.By("checking the hop moved no more of the pre-hop pods than the inputs allow")
	headroom := chgPinnedReplicas - chgPinnedFloor
	for role, allowed := range map[string]int{
		chgPinned: headroom,
		chgPlain:  headroom + chgMaxSkew,
	} {
		// The bound is only meaningful over the full pre-hop roster: an empty or partial
		// snapshot would satisfy it without looking at anything.
		gomega.Expect(at[role]).To(gomega.HaveLen(map[string]int{chgPinned: chgPinnedReplicas, chgPlain: chgPlainReplicas}[role]),
			"the pre-hop snapshot of %s does not hold its full roster", role)
		current := listPodFactsForRole(gomega.Default, f, target, role)
		moved := 0
		for name, was := range at[role] {
			now, found := current[name]
			if !found || now.UID != was.UID {
				moved++
				continue
			}
			gomega.Expect(now.RestartCounts).To(gomega.Equal(was.RestartCounts),
				"%s instance %s restarted during the hop", role, name)
		}
		gomega.Expect(moved).To(gomega.BeNumerically("<=", allowed),
			"the hop moved %d instances of %s out of the %d the partition and the band allow",
			moved, role, allowed)

		// The movement bound alone counts a replacement the from-release already made against the
		// same allowance, so a pre-hop instance could be replaced a second time by the hop and still
		// pass: A/B/C/D becoming A/B/C/E before the hop and A/B/C/F after is one movement and three
		// survivors. Instances that were not part of the original roster must survive unchanged.
		assertPreHopReplacementsSurvive(gomega.Default, current, before[role], at[role], role)
	}

	// The floor the partition leaves is the only movement this pin can allow: on the leg that
	// stored the whole count it is what the upgraded reading releases, and on the other it is
	// what the release stored itself.
	// On the leg that stored the percentage, the upgraded reading resolves the pin to three of four,
	// so exactly one instance moves. Waiting for that before the stability window is what separates a
	// controller that honoured the pin from one that kept all four originals in place, which would
	// satisfy the survivor floor below without any movement at all.
	// The leg is selected from the profile, not from the object after the upgrade. Deciding it from
	// the live object let an upgrade that rewrote the stored percentage to a count read as a leg
	// that never stored one, which skipped the assertion below and passed with all four originals
	// still running. The stored form is asserted here instead, so a rewrite is reported.
	if fromProfile().admitsRoundedFullPartition {
		stored, read := changedInputsStoredPartition(f, target)
		gomega.Expect(read).To(gomega.BeTrue(),
			"the %s group could not be read after the upgrade", fxChangedInputs)
		gomega.Expect(stored.Type).To(gomega.Equal(intstr.String),
			"the upgrade rewrote the stored percentage partition of %s to %q", chgPinned, stored.String())

		ginkgo.By("waiting for the one instance the resolved percentage releases")
		gomega.Eventually(
			func(g gomega.Gomega) {
				pods := listPodFactsForRole(g, f, target, chgPinned)
				g.Expect(pods).To(gomega.HaveLen(chgPinnedReplicas))
				g.Expect(countSurvivors(before[chgPinned], pods)).To(gomega.Equal(chgPinnedFloor),
					"the resolved percentage has to leave exactly %d original instances of %s", chgPinnedFloor, chgPinned)
				g.Expect(roleHasPodCarryingEnv(f, target, chgPinned, changedInputsEnv)).To(gomega.BeTrue(),
					"the released instance of %s does not carry the changed template", chgPinned)
			}, utils.Timeout, utils.Interval,
		).Should(gomega.Succeed())
	}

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
			// The checks above run once, before this window: a pod the from-release had already
			// replaced could be replaced again during it without moving the survivor count.
			assertPreHopReplacementsSurvive(g, pods, before[chgPinned], at[chgPinned], chgPinned)

			plainPods := listPodFactsForRole(g, f, target, chgPlain)
			assertPreHopReplacementsSurvive(g, plainPods, before[chgPlain], at[chgPlain], chgPlain)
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

	// Once the partition is released the whole roster runs the changed template, which is the check
	// that cannot be made before the release: the pinned role keeps most of its pods on the original
	// one until then. The four facts are asserted together in one condition, because each of them
	// alone accepts a partial roster: the marker check accepts any positive number of marked Pods,
	// the survivor check accepts missing Pods, and the phase check says nothing about the template.
	// Three updated Pods would satisfy all three separately while the fourth is still being replaced.
	gomega.Eventually(
		func(g gomega.Gomega) {
			for _, role := range []string{chgPinned, chgPlain} {
				want := map[string]int{chgPinned: chgPinnedReplicas, chgPlain: chgPlainReplicas}[role]
				pods := listPodFactsForRole(g, f, target, role)
				g.Expect(pods).To(gomega.HaveLen(want), "the %s roster is not complete", role)
				g.Expect(countSurvivors(before[role], pods)).To(
					gomega.BeZero(), "the rollout of %s is stuck part-way through", role,
				)
				g.Expect(podsCarryingEnv(f, target, role, changedInputsEnv)).To(gomega.HaveLen(want),
					"the %s roster is not entirely on the changed template after the release", role)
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

	// The snapshot is taken inside the condition that accepts it, and held steady over a few
	// seconds before it is recorded: a replacement in flight in coordRoleB would otherwise enter
	// the snapshot as a missing pod and be reported as churn the upgrade caused, and a read taken
	// after the check could capture a partial roster.
	at = map[string]map[string]PodFacts{}
	for _, role := range []string{coordRoleA, coordRoleB} {
		gomega.Consistently(
			func(g gomega.Gomega) {
				pods := listPodFactsForRole(g, f, coordTarget, role)
				g.Expect(pods).To(gomega.HaveLen(coordReplicas), "the %s roster is not complete", role)
				for name, facts := range pods {
					g.Expect(facts.Phase).To(gomega.Equal(corev1.PodRunning), "pod %s/%s is %s", role, name, facts.Phase)
				}
				if role == coordRoleA {
					g.Expect(countSurvivors(before[role], pods)).To(gomega.Equal(coordPartition))
				}
				at[role] = pods
			}, 5*time.Second, time.Second,
		).Should(gomega.Succeed())
	}

	return before, at
}

// podsCarryingEnv returns the names of the live Pods of the role that carry the environment variable,
// taken from the same list the caller uses for its roster checks, so a subset cannot pass for a
// complete rollout.
func podsCarryingEnv(f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup, roleName, envName string) []string {
	podList := &corev1.PodList{}
	if err := f.Client.List(f.Ctx, podList,
		client.InNamespace(rbg.Namespace),
		client.MatchingLabels{
			constants.GroupNameLabelKey: rbg.Name,
			constants.RoleNameLabelKey:  roleName,
		},
	); err != nil {
		return nil
	}
	var carrying []string
	for i := range podList.Items {
		for _, container := range podList.Items[i].Spec.Containers {
			for _, env := range container.Env {
				if env.Name == envName {
					carrying = append(carrying, podList.Items[i].Name)
				}
			}
		}
	}
	return carrying
}

// updatedOnly returns the pods in at that the from-release had already replaced, which are the
// instances of a role that are already updated. A pod that survives unchanged from the original
// roster is not one of them: it may still move inside the band without the upgrade causing it.
func updatedOnly(original, at map[string]PodFacts) map[string]PodFacts {
	updated := make(map[string]PodFacts, len(at))
	for name, facts := range at {
		if was, known := original[name]; known && was.UID == facts.UID {
			continue
		}
		updated[name] = facts
	}
	return updated
}

// waitCoordinatedPinRendered waits until the upgraded controller has reconciled the coordinated
// fixture with the pin still rendered on the child, and the pinned instances have held still across
// a settling interval.
//
// A single snapshot before the release cannot tell a controller that has not looked at this group
// yet from one that looked and kept the pin, and a pin dropped between the snapshot and the release
// is invisible in it: the replacements that follow the release satisfy the release assertion either
// way. Requiring the rendered partition, the reconciled generation and two agreeing samples makes
// the release a statement about a controller that has acted on this group.
func waitCoordinatedPinRendered(f *framework.Framework, target *workloadsv1alpha2.RoleBasedGroup) {
	ginkgo.By("waiting for the upgraded controller to reconcile " + target.Name + " with its pin still rendered")
	// First the group has to have been reconciled by the upgraded controller at all, with the pin
	// still rendered on the child. Until that holds, a snapshot of the pinned instances cannot tell a
	// controller that has not looked at this group from one that looked and kept the pin.
	var baseline map[string]PodFacts
	gomega.Eventually(func(g gomega.Gomega) {
		live := &workloadsv1alpha2.RoleBasedGroup{}
		g.Expect(f.Client.Get(f.Ctx, client.ObjectKeyFromObject(target), live)).To(gomega.Succeed())
		g.Expect(live.Status.ObservedGeneration).To(gomega.BeNumerically(">=", live.Generation),
			"the upgraded controller has not reconciled %s yet", live.Name)
		g.Expect(renderedRolePartition(g, f, live, coordRoleA)).To(gomega.Equal(int32(coordPartition)),
			"the child of %s does not render the partition the rollout halted at", coordRoleA)
		baseline = listPodFactsForRole(g, f, target, coordRoleA)
		g.Expect(baseline).To(gomega.HaveLen(coordReplicas), "the pinned roster is not complete")
	}, quiesceTimeout, utils.Interval).Should(gomega.Succeed())

	// Then the pin and the pinned instances have to hold through a settling interval. An Eventually
	// returns on its first successful pass, so a comparison inside it never sees a second sample: a
	// partition dropped during the window would be invisible, and the replacements after the release
	// would satisfy the release assertion either way.
	gomega.Consistently(func(g gomega.Gomega) {
		live := &workloadsv1alpha2.RoleBasedGroup{}
		g.Expect(f.Client.Get(f.Ctx, client.ObjectKeyFromObject(target), live)).To(gomega.Succeed())
		g.Expect(renderedRolePartition(g, f, live, coordRoleA)).To(gomega.Equal(int32(coordPartition)),
			"the pin on %s was dropped before the release", coordRoleA)
		sample := listPodFactsForRole(g, f, target, coordRoleA)
		g.Expect(sample).To(gomega.HaveLen(coordReplicas), "the pinned roster is not complete")
		for name, was := range baseline {
			now, found := sample[name]
			g.Expect(found).To(gomega.BeTrue(),
				"%s instance %s moved while the pin was in place", coordRoleA, name)
			g.Expect(now.UID).To(gomega.Equal(was.UID),
				"%s instance %s was replaced while the pin was in place", coordRoleA, name)
		}
	}, settleDuration, utils.Interval).Should(gomega.Succeed())
}

// renderedRolePartition returns the partition the role's child renders with, or -1 when the child is
// missing or carries none. The child's own spec is the evidence: the RBG's spec still holds the
// partition the fixture wrote, whether or not the controller has copied it down yet.
func renderedRolePartition(
	g gomega.Gomega, f *framework.Framework, rbg *workloadsv1alpha2.RoleBasedGroup, roleName string,
) int32 {
	wanted := ""
	for i := range rbg.Spec.Roles {
		if rbg.Spec.Roles[i].Name == roleName {
			wanted = rbg.GetWorkloadName(&rbg.Spec.Roles[i])
		}
	}
	g.Expect(wanted).ToNot(gomega.BeEmpty(), "role %s is not in the group", roleName)
	child := &workloadsv1alpha2.RoleInstanceSet{}
	g.Expect(f.Client.Get(f.Ctx, client.ObjectKey{Namespace: rbg.Namespace, Name: wanted}, child)).To(gomega.Succeed())
	partition := child.Spec.UpdateStrategy.Partition
	if partition == nil {
		return -1
	}
	resolved, err := intstr.GetScaledValueFromIntOrPercent(partition, int(ptr.Deref(child.Spec.Replicas, 0)), true)
	if err != nil {
		return -1
	}
	return int32(resolved)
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
	// The snapshot below is only evidence about a controller that has already acted on this group.
	// A read taken before the upgraded controller's first reconcile of it, or one taken just after
	// the pin was dropped, still shows the pinned instances in place, and the replacements that
	// follow the release satisfy the release assertion either way.
	waitCoordinatedPinRendered(f, target)
	// The mid-rollout fixture above is pinned by a partition alone. This one is pinned by
	// coordRoleA's role-level partition while it rolls under a CoordinatedPolicy, the object
	// whose maxSkew interpretation changed: the hop
	// must not restart the instances that already moved, must not roll the ones the
	// partition pinned, and must still be able to finish the rollout the old
	// controller started.
	ginkgo.By("checking the upgrade left the coordinated rollout where it halted")
	fs := &findings{}
	for _, role := range []string{coordRoleA, coordRoleB} {
		nowSnap := roleSnapshot(target.Name, role, listPodFactsForRole(gomega.Default, f, target, role))
		if role == coordRoleA {
			// This is the role the partition pins, so nothing of it may move.
			atPartition := roleSnapshot(target.Name, role, at[role])
			checkNoPodChurn(fs, atPartition, nowSnap)
			checkNoRestarts(fs, atPartition, nowSnap)
			checkPodMetadataStable(fs, atPartition, nowSnap)
			continue
		}
		// The other role is not pinned by anything: both source releases can select it when the two
		// are tied at one of two updated, because their equal-size tie-break depends on map order,
		// and the deterministic tie-break selects this one, which may legitimately advance to two of
		// two inside the 50% band. Only the instances it had already updated are protected, so
		// permitted progress is not reported as churn the upgrade caused.
		protected := updatedOnly(before[role], at[role])
		atUpdated := roleSnapshot(target.Name, role, protected)
		// checkNoPodChurn walks the after-snapshot as well and reports every name it does not know as
		// a new Pod, so the current snapshot is cut down to the protected names: an instance this
		// role legitimately rolled inside the band must not be reported as churn. A protected name
		// that is gone stays gone from both sides and is still reported, and a recreated one keeps
		// its name and fails on identity.
		current := listPodFactsForRole(gomega.Default, f, target, role)
		protectedNow := make(map[string]PodFacts, len(protected))
		for name := range protected {
			if facts, found := current[name]; found {
				protectedNow[name] = facts
			}
		}
		nowProtected := roleSnapshot(target.Name, role, protectedNow)
		checkNoPodChurn(fs, atUpdated, nowProtected)
		checkNoRestarts(fs, atUpdated, nowProtected)
		checkPodMetadataStable(fs, atUpdated, nowProtected)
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
				// Zero survivors only proves that replacements happened: a replacement running the
				// previous template satisfies it too, and the readiness check on the RBG does not look
				// at what the Pods run. Every Pod in the same list has to carry the changed template's
				// marker: a subset check passes while the last old Pod is still being replaced, and the
				// zero-survivor check accepts a partial roster at that moment.
				g.Expect(podsCarryingEnv(f, target, role, coordinatedEnv)).To(gomega.HaveLen(coordReplicas),
					"the released rollout of %s left a Pod on the previous template", role)
				for name, facts := range pods {
					g.Expect(facts.Phase).To(gomega.Equal(corev1.PodRunning), "pod %s/%s is %s", role, name, facts.Phase)
				}
			}
		}, utils.Timeout, utils.Interval,
	).Should(gomega.Succeed())
	f.ExpectRbgV2Equal(target)
}
