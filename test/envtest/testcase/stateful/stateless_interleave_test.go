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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

// The group repairs a stateless set's unparsable partition from the count the set reports, and
// that repair is only safe if the set stopped moving members while the group had no count. These
// cases run the real set controller through a half-finished rollout with ten real members and
// both revisions, in the two orders the two controllers can meet: the hold written before the
// invalid partition is stored, and the invalid partition stored before the hold. The invariant in
// both is the same, and it is the one that matters to a user: once the group has its count back,
// no member that reached the new revision is moved back to the old one. The repair they commit is
// the group's: the partition is the complement of the count it reads, clamped at zero, so a set
// that already updated N of M members is left asking for M-N more, not for N.
var _ = Describe("Stateless RoleInstanceSet interleaving", func() {
	const (
		replicas = 10
		// Half the members finish the rollout, so a repair that reads the count wrong has
		// members on the new revision to roll back.
		finished = 7
		timeout  = 60 * time.Second
		interval = 250 * time.Millisecond
	)

	var testNs string

	BeforeEach(func() {
		testNs = fmt.Sprintf("test-stateless-interleave-%d", time.Now().UnixNano())
		testutil.CreateNamespace(testNs)
	})

	AfterEach(func() {
		testutil.DeleteNamespace(testNs)
	})

	// runOrder drives one ordering to the point where the group repairs the partition, and
	// returns the members that were on the new revision at that moment.
	runOrder := func(setName string, holdFirst bool) []string {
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
				Replicas:            ptr.To[int32](replicas),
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
										Containers: []corev1.Container{
											{Name: "nginx", Image: "nginx:1.0"},
										},
									},
								},
							},
						},
					},
				},
				UpdateStrategy: workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
					Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
					// Surge keeps a member available while another is replaced, so the
					// rollout can move one member at a time and the hold is what stops it.
					MaxUnavailable: ptr.To(intstr.FromInt32(0)),
					MaxSurge:       ptr.To(intstr.FromInt32(1)),
					Partition:      ptr.To(intstr.FromInt32(replicas - finished)),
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
		instancePods := func(instance *workloadsv1alpha2.RoleInstance) []corev1.Pod {
			pods := &corev1.PodList{}
			Expect(testutil.K8sClient.List(testutil.Ctx, pods,
				client.InNamespace(testNs),
				client.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name})).To(Succeed())
			return pods.Items
		}
		// membersOn maps an image to the members carrying it, by member name.
		membersOn := func(image string) []string {
			var members []string
			for name, instance := range listInstances() {
				for _, pod := range instancePods(instance) {
					if pod.Spec.Containers[0].Image == image {
						members = append(members, name)
					}
				}
			}
			sort.Strings(members)
			return members
		}
		// keepMembersReady marks every member ready, whichever revision it carries, and
		// returns how many are on the new one. The set waits for a member to be ready before
		// it moves the next, and a partition that asks for fewer updated members makes it
		// create that member on the old revision: marking only the new-revision Pods ready
		// would leave that surge Pod unavailable in envtest, so the rollback would never
		// happen and the no-rollback assertion would hold because nothing moved rather than
		// because nothing had to move.
		keepMembersReady := func() int {
			for _, instance := range listInstances() {
				for _, pod := range instancePods(instance) {
					if podutil.IsPodReady(&pod) {
						continue
					}
					Expect(setPodReady(&pod, true)).To(Succeed())
				}
			}
			return len(membersOn("nginx:2.0"))
		}

		By("settling every member on the old revision")
		Eventually(func() error {
			instances := listInstances()
			if len(instances) != replicas {
				return fmt.Errorf("want %d instances, got %d", replicas, len(instances))
			}
			for _, instance := range instances {
				pods := instancePods(instance)
				if len(pods) != 1 {
					return fmt.Errorf("want 1 pod for %s, got %d", instance.Name, len(pods))
				}
				if !podutil.IsPodReady(&pods[0]) {
					if err := setPodReady(&pods[0], true); err != nil {
						return err
					}
				}
			}
			return nil
		}, timeout, interval).Should(Succeed())
		settled := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ReadyReplicas == replicas &&
				current.Status.CurrentRevision != "" &&
				current.Status.CurrentRevision == current.Status.UpdateRevision
		})
		oldRevision := settled.Status.CurrentRevision

		By("rolling half the members onto the new revision")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
		})
		Eventually(func() int {
			keepMembersReady()
			return len(membersOn("nginx:2.0"))
		}, timeout, interval).Should(Equal(finished),
			"the rollout must reach the partition before the group loses its count")
		// The revision the finished members are on is a real revision, not a template string.
		halfway := awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.UpdatedReplicas == finished
		})
		Expect(halfway.Status.UpdateRevision).NotTo(Equal(oldRevision))

		// The two writes the group makes and the state it finds: an unparsable stored
		// partition ("2" is a string, so it is not a percentage and not an int) while the
		// set has not observed the write, and the hold that keeps the set from moving
		// members the group has not counted.
		storeInvalidPartition := func() {
			updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
				current.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromString("2"))
			})
		}
		hold := func() {
			updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
				current.Spec.UpdateStrategy.Paused = true
			})
		}
		if holdFirst {
			By("holding the set before the unparsable partition is stored")
			hold()
			storeInvalidPartition()
		} else {
			By("storing the unparsable partition before the hold lands")
			storeInvalidPartition()
			hold()
		}

		// The hold is in place. From here nothing may move: the members that finished keep
		// their revision, and the ones still on the old one stay there. Marking rebuilt members
		// ready is the kubelet the set waits on, so a set that is not really held would advance.
		images := func() map[string]string {
			byMember := map[string]string{}
			for name, instance := range listInstances() {
				for _, pod := range instancePods(instance) {
					byMember[name] = pod.Spec.Containers[0].Image
				}
			}
			return byMember
		}
		// Wait for the set to observe the writes and for any replacement already in flight to
		// finish, so the snapshot is the state the hold produced rather than a pod mid-swap.
		awaitRolloutSet(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) bool {
			return current.Status.ObservedGeneration >= current.Generation
		})
		time.Sleep(2 * time.Second)
		held := images()
		var finishedMembers []string
		for name, image := range held {
			if image == "nginx:2.0" {
				finishedMembers = append(finishedMembers, name)
			}
		}
		// A held set may still give back a surge member, so a member may disappear; what it may
		// not do is move. A member that is still there has to be carrying the same revision.
		unchanged := func(now map[string]string) error {
			for member, image := range held {
				current, ok := now[member]
				if ok && current != image {
					return fmt.Errorf("member %s moved from %s to %s while the set was held", member, image, current)
				}
			}
			return nil
		}
		Consistently(func() error {
			keepMembersReady()
			return unchanged(images())
		}, 5*time.Second, interval).Should(Succeed(),
			"the hold must stop the set from moving any member while the group has no count")

		By("committing the repaired partition and the release in one write")
		// The group's desired-strategy write carries both fields, so the set is never released
		// against a partition that is still the unparsable one. Two writes would leave a window
		// in which the set is free while its partition still reads as zero.
		current := &workloadsv1alpha2.RoleInstanceSet{}
		Expect(testutil.K8sClient.Get(testutil.Ctx, setKey, current)).To(Succeed())
		updatedTarget := current.Status.UpdatedReplicas
		Expect(updatedTarget).NotTo(BeZero())
		// The group repairs the partition from the count, and the two are complements: the
		// partition is the number of members left at the old revision, so writing the updated
		// count itself would ask for that many updated members on a set that already has
		// them. The clamp is the group's own (`max(replicas - updatedTarget, 0)`), which
		// matters when the count reaches the replica count.
		repaired := max(*current.Spec.Replicas-updatedTarget, 0)
		Expect(repaired).To(BeNumerically("<", updatedTarget),
			"the repaired partition is the complement of the count, not the count")
		updateRolloutSpec(setKey, func(current *workloadsv1alpha2.RoleInstanceSet) {
			current.Spec.UpdateStrategy.Partition = ptr.To(intstr.FromInt32(repaired))
			current.Spec.UpdateStrategy.Paused = false
		})

		// The failure this guards against is a repair that is one member short of what the set
		// already did: the set answers by moving that member back to the previous revision.
		Consistently(func() error {
			keepMembersReady()
			now := images()
			for _, member := range finishedMembers {
				if now[member] != "nginx:2.0" {
					return fmt.Errorf("member %s was moved back to %s after the repair", member, now[member])
				}
			}
			return nil
		}, 8*time.Second, interval).Should(Succeed(),
			"no member that reached the new revision may be moved back to the old one")
		return finishedMembers
	}

	It("keeps members on the new revision when the hold is written first", func() {
		runOrder("interleave-hold-first", true)
	})

	It("keeps members on the new revision when the invalid partition is stored first", func() {
		runOrder("interleave-partition-first", false)
	})
})
