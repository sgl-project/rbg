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

package sync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	componentdiscovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	podinplace "sigs.k8s.io/rbgs/pkg/inplace/pod"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	instancepolicy "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/instancepolicy"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instancecore "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/core"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

const (
	// When batching pod creates, initialBatchSize is the size of the initial batch.
	initialBatchSize = 1
)

// RecreatePodConflictError reports a same-name Pod collision that is expected
// to clear without operator action: the Pod is already terminating, or it is
// controlled by a previous incarnation of the same-named RoleInstance (same
// name, different UID) and awaits garbage collection. A collision with a live
// foreign Pod is returned as a plain error instead, so it is still published as
// a current blocker.
type RecreatePodConflictError struct {
	Pod      string
	Instance string
	UID      types.UID
}

func (e *RecreatePodConflictError) Error() string {
	return fmt.Sprintf("pod %s is not controlled by RoleInstance %s (UID %s): the collision is terminating or from a previous incarnation, awaiting garbage collection",
		e.Pod, e.Instance, e.UID)
}

// newPodNotControlledError classifies a same-name Pod collision.
func newPodNotControlledError(existingPod *v1.Pod, updateInstance *workloadsv1alpha2.RoleInstance) error {
	if existingPod.DeletionTimestamp != nil || previousIncarnationPod(existingPod, updateInstance) {
		return &RecreatePodConflictError{
			Pod:      klog.KObj(existingPod).String(),
			Instance: klog.KObj(updateInstance).String(),
			UID:      updateInstance.UID,
		}
	}
	return fmt.Errorf(
		"pod %s is not controlled by RoleInstance %s (UID %s)",
		klog.KObj(existingPod), klog.KObj(updateInstance), updateInstance.UID,
	)
}

// previousIncarnationPod reports whether the Pod is controlled by a previous
// UID of the same-named RoleInstance.
func previousIncarnationPod(pod *v1.Pod, instance *workloadsv1alpha2.RoleInstance) bool {
	reference := metav1.GetControllerOfNoCopy(pod)
	if reference == nil || reference.Kind != "RoleInstance" {
		return false
	}
	return reference.Name == instance.Name && reference.UID != instance.UID
}

func (c *realControl) Scale(ctx context.Context, updateInstance *workloadsv1alpha2.RoleInstance, currentRevision, updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision, pods []*v1.Pod, inactivePods []*v1.Pod,
	newStatus *workloadsv1alpha2.RoleInstanceStatus) (bool, time.Duration, error) {
	// Budget lifecycle precedes backoff, ordinary scale and in-place updates.
	// Scope the status under construction to this reconcile so the wave path
	// can clear baselines without shared mutable state.
	ctx = WithStatusUnderConstruction(ctx, newStatus)
	// Baselines are name-keyed: drop any that belong to a previous Pod
	// incarnation before any other decision reads them. The informer copy's
	// status feeds the restart decisions in this same Scale pass, so it must
	// consume the same cleaned view instead of the persisted stale baselines.
	dropForeignInPlaceBaselines(newStatus, pods, inactivePods)
	dropForeignInPlaceBaselines(&updateInstance.Status, pods, inactivePods)
	if blocked, err := c.reconcileRestartBudgetOnce(ctx, updateInstance, selectedControllerRevision(updateRevision), append(slices.Clone(pods), inactivePods...)); blocked || err != nil {
		if err != nil {
			return true, 0, err
		}
		return true, RestartBudgetRequeueAfter, nil
	}
	// Record node bindings for in-place scheduling.
	// Piggybacks on the already-fetched pods — no additional API calls.
	RecordNodeBindings(c.bindings, updateInstance, pods)

	diffRes, err := c.calculateDiffsWithExpectation(ctx, updateInstance, currentRevision, updateRevision, revisions, pods, inactivePods)
	if err != nil {
		return true, 0, err
	}
	// Backoff requeue: delay not elapsed, skip all scaling and just requeue.
	if diffRes.requeueAfter > 0 {
		return false, diffRes.requeueAfter, nil
	}
	if len(diffRes.toDeletePod) > 0 {
		scaled, scaleErr := c.deletePods(ctx, updateInstance, diffRes.toDeletePod, newStatus)
		// A gang-scheduled batch must never fall back to deleting one member
		// Pod at a time: report the scale as handled so syncInstance skips the
		// per-Pod update path even when the first batch DELETE fails.
		if diffRes.batchDeleteStarted {
			scaled = true
		}
		// A started wave counts as handled even when its first DELETE fails: the
		// reconciler must propagate the restart tracking (RestartCount /
		// LastRestartTime) written by updateRestartTracking, otherwise the API
		// persists Restarting=True with stale tracking and backoff plus the
		// marker-less fallback key on the old values.
		return scaled || diffRes.waveStarted, 0, scaleErr
	}
	if diffRes.waveStarted {
		// Every member was already gone, so the wave has nothing to delete. It is
		// still handled: the restart accounting must be persisted, and the next
		// reconcile releases the drained wave before the group is created again.
		return true, 0, nil
	}
	if diffRes.toScaleNum > 0 {
		scaled, scaleErr := c.createPods(ctx, updateInstance, diffRes.toScaleRoleIDS, updateRevision.Name, newStatus)
		return scaled, 0, scaleErr
	}
	return false, 0, nil
}

type expectationDiff struct {
	// toDeletePod lists every Pod selected for deletion in this diff; the
	// delete count is always len(toDeletePod).
	toDeletePod []*v1.Pod

	toScaleNum     int
	toScaleRoleIDS map[string]sets.Set[int32]

	// requeueAfter is set when the reconcile should be requeued after a delay
	// without performing any scaling actions (used by restart backoff).
	requeueAfter time.Duration

	// holdCreationsFor is set by calculateRestartDiff while a restart wave is
	// open: ordinary deletions still proceed, but no Pod is created, and when
	// nothing is left to delete the reconcile is requeued after this delay.
	holdCreationsFor time.Duration

	// waveStarted reports that this diff started a restart-policy recreation
	// wave: updateRestartTracking ran, so the restart accounting must be
	// propagated even when the deletion itself fails.
	waveStarted bool

	// batchDeleteStarted reports that this diff selected all member Pods for
	// a gang-scheduled batch rebuild. Even when the first DELETE fails, the
	// per-Pod update path must not run: podgroup integrity requires the batch.
	batchDeleteStarted bool
}

func (c *realControl) restartTrackingObservation(ctx context.Context, instance *workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.RoleInstance {
	var freshInstance *workloadsv1alpha2.RoleInstance
	if observation := budgetObservationFrom(ctx); observation != nil && observation.checked &&
		observation.uid == instance.UID && observation.generation == instance.Generation &&
		observation.fresh != nil {
		// Hand out a copy: the shared observation is later mutated in place by
		// wave completion and must not be compared against by readers.
		freshInstance = syncRestartTrackingFromFresh(instance, observation.fresh.DeepCopy())
	} else if instance.Spec.GetRestartPolicy() == workloadsv1alpha2.RecreateRoleInstanceOnPodRestart {
		freshInstance = c.syncRestartTrackingFromAPI(ctx, instance)
	}

	return freshInstance
}

func (c *realControl) calculateDiffsWithExpectation(ctx context.Context, updateInstance *workloadsv1alpha2.RoleInstance,
	currentRevision, updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision, pods []*v1.Pod, inactivePods []*v1.Pod) (*expectationDiff, error) {

	// Validate cross-component port references before every deletion or
	// creation path that this diff can produce: restart-policy recreation,
	// failed-Pod cleanup, the gang batch, scale-up pod creation, and (via the
	// Scale error short-circuit) the update wave. Pod-scoped instance
	// annotations are never pruned, so a reference whose target allocation was
	// removed would otherwise resolve against the stale key and inject an
	// obsolete port value into the replacement Pods. The spec at the target
	// revision is authoritative, and an invalid reference fails closed as a
	// persistent blocker until the configuration is fixed or rolled back.
	if err := portallocator.ValidateReferencesResolvable(updateInstance); err != nil {
		return nil, err
	}

	// Read fresh restart tracking from API server once, before any restart-policy
	// logic. The informer cache may be stale for RestartCount, LastRestartTime,
	// and the Restarting condition. A single fresh read is shared between
	// checkRestartBackoff and shouldRecreateInstance to avoid duplicate API calls.
	freshInstance := c.restartTrackingObservation(ctx, updateInstance)

	// Check RestartPolicy: if RecreateInstanceOnPodRestart and any pod Failed,
	// recreate all pods of the instance.
	// We include inactive pods (Failed/Succeeded) in the check because Failed pods are
	// filtered out by IsPodActive but must be visible to trigger recreation.
	allPods := make([]*v1.Pod, 0, len(pods)+len(inactivePods))
	allPods = append(allPods, pods...)
	allPods = append(allPods, inactivePods...)

	restartDiff, err := c.calculateRestartDiff(ctx, updateInstance, allPods, pods, inactivePods, freshInstance, updateRevision)
	if err != nil {
		return restartDiff, err
	}
	var holdCreations time.Duration
	if restartDiff != nil {
		if restartDiff.holdCreationsFor == 0 {
			return restartDiff, nil
		}
		// An open restart wave only holds replacement creation (#582); the
		// ordinary deletions below (inactive Failed Pods, scale-in leftovers)
		// still converge while the pre-restart generation drains.
		holdCreations = restartDiff.holdCreationsFor
	}

	coreControl := instancecore.New(updateInstance)

	// While a restart wave drains, skip the gang recreate decision: the wave is
	// already deleting the whole pre-restart generation, and a delete-all diff
	// here would bypass the issued/terminating filter and the drain requeue
	// below. The decision is re-evaluated once the wave releases.
	if holdCreations == 0 {
		gangDiff, err := c.gangBatchRecreateDiff(ctx, updateInstance, coreControl, currentRevision, updateRevision, revisions, pods, inactivePods)
		if err != nil {
			return nil, err
		}
		if gangDiff != nil {
			gangDiff.batchDeleteStarted = true
			return gangDiff, nil
		}
	}

	var (
		toDeletePods = make([]*v1.Pod, 0, len(pods)+len(inactivePods))

		toScaleNum     = 0
		toScaleRoleIDS = make(map[string]sets.Set[int32])
	)

	prt, err := coreControl.GetComponentsTopology(pods)
	if err != nil {
		return nil, err
	}

	orphanComponentPods := collectOrphanComponentDeletions(prt.Components, pods, inactivePods)
	scaleDiff, err := topologyScaleDiff(updateInstance, prt, orphanComponentPods, updateRevision, pods, inactivePods)
	if err != nil {
		return nil, err
	}
	toScaleNum += scaleDiff.toScaleNum
	for name, ids := range scaleDiff.toScaleRoleIDS {
		toScaleRoleIDS[name] = ids
	}
	toDeletePods = append(toDeletePods, scaleDiff.toDeletePods...)

	if holdCreations > 0 {
		// Only creation is held. Delete candidates whose DELETE needs no
		// (re)issuing must not displace the drain fallback requeue: otherwise a
		// missed Pod event would leave creation frozen with no requeue until the
		// informer resync. That covers Pods already terminating in the cache and
		// Pods whose DELETE this wave already issued while the informer copy
		// still lacks the DeletionTimestamp (re-deleting them would only repeat
		// the DELETE and its SuccessfulDelete event on every reconcile).
		issued := issuedWaveDeletes(updateInstance)
		actionable := make([]*v1.Pod, 0, len(toDeletePods))
		for _, p := range toDeletePods {
			if p.DeletionTimestamp == nil && (issued == nil || !issued.Has(restartWavePodKey(p))) {
				actionable = append(actionable, p)
			}
		}
		if len(actionable) == 0 {
			return &expectationDiff{requeueAfter: holdCreations}, nil
		}
		return &expectationDiff{toDeletePod: actionable}, nil
	}

	if scaleDiff.gatedDeletionBlocked && len(toDeletePods) == 0 && toScaleNum == 0 && scaleDiff.updateWaveActiveOutdated.Len() == 0 {
		// The blocked deletion is the only pending work, and no active
		// outdated Pod of a spec-declared component remains for the update
		// path to advance — the gate evidence is terminating/Failed Pods
		// only. A gate Pod stuck terminating (finalizer, unreachable node)
		// fires no further watch event, so — like the update path — a
		// periodic requeue is the only backstop against parking the rollout
		// indefinitely. When an active outdated Pod still holds the gate,
		// fall through instead: Update rolls it, and its events release
		// this layer.
		klog.V(2).InfoS("Deferring gated scale deletion until the gate Pods disappear; requeueing as a backstop",
			"instance", klog.KObj(updateInstance))
		return &expectationDiff{requeueAfter: DeletionGateRequeueAfter}, nil
	}

	return &expectationDiff{
		toScaleNum:     toScaleNum,
		toScaleRoleIDS: toScaleRoleIDS,
		toDeletePod:    toDeletePods,
	}, nil
}

// componentScaleDiff is the per-component scale work computed by
// topologyScaleDiff for the observed topology.
type componentScaleDiff struct {
	toScaleNum     int
	toScaleRoleIDS map[string]sets.Set[int32]
	toDeletePods   []*v1.Pod

	gatedDeletionBlocked bool
	// updateWaveActiveOutdated holds components with active outdated member
	// Pods of components the spec still declares: only the update path can
	// advance them, so their presence must never turn a blocked scale-side
	// deletion into a requeue that skips Update.
	updateWaveActiveOutdated sets.Set[string]
}

// topologyScaleDiff computes the per-component scale-out and scale-in work for
// the observed topology: dependency-gated when the components declare
// startAfter/deleteAfter ordering (and the graphs are acyclic), otherwise all
// components in parallel.
func topologyScaleDiff(instance *workloadsv1alpha2.RoleInstance, prt *instancecore.ComponentsTopology, orphanComponentPods map[string][]*v1.Pod,
	updateRevision *apps.ControllerRevision, pods, inactivePods []*v1.Pod) (*componentScaleDiff, error) {
	diff := &componentScaleDiff{
		toScaleRoleIDS:           make(map[string]sets.Set[int32]),
		updateWaveActiveOutdated: sets.New[string](),
	}
	// Build the per-component dependency graphs from template annotations.
	startDeps, deleteDeps, err := componentdiscovery.ParseAllComponentDependencies(instance.Spec.Components)
	if err != nil {
		return nil, fmt.Errorf("failed to parse component dependencies: %w", err)
	}

	hasDeps := componentdiscovery.HasAnyDependency(instance.Spec.Components)
	if hasDeps {
		// Build the final deletion-gate graph (union of reverse-of-start and explicit deleteAfter).
		deletionGates := componentdiscovery.BuildDeletionGates(startDeps, deleteDeps)

		// Cycle detection: a cycle in either graph causes a deadlock — fall back to parallel.
		if componentdiscovery.DetectCycle(startDeps) || componentdiscovery.DetectCycle(deletionGates) {
			klog.ErrorS(nil, "component-depends-on graph has a cycle; falling back to parallel (no ordering)",
				"instance", klog.KObj(instance))
			hasDeps = false
		}

		if hasDeps {
			// The member-Pod update wave is a deletion producer too: the update
			// path gates a dependent's Pod deletion on every still-present
			// outdated member Pod, so the scale side must use the same
			// evidence. Otherwise a dependency could be scaled in or
			// orphan-deleted while its dependent's old generation still runs.
			updateWaveDeletes := updateWaveOutdatedComponents(updateRevision, pods, inactivePods)
			for i := range pods {
				if instanceutil.EqualToRevisionHash("", pods[i], updateRevision.Name) {
					continue
				}
				if componentName := instanceutil.GetPodComponentName(pods[i]); componentName != "" && prt.Components.Has(componentName) {
					diff.updateWaveActiveOutdated.Insert(componentName)
				}
			}
			// Build a name→group index for O(1) lookups (used by deletion gate check).
			topoMap := make(map[string]*instancecore.ComponentPodGroup, len(prt.Topologies))
			for i := range prt.Topologies {
				topoMap[prt.Topologies[i].Name] = &prt.Topologies[i]
			}

			// Scale out: create pods for a component only when all its startAfter dependencies
			// have ReadyReplicas == Size in the instance's componentStatuses.
			for _, rg := range prt.Topologies {
				if rg.ToScaleIDs.Len() > 0 {
					if allNamedComponentsReady(startDeps[rg.Name], instance.Status.ComponentStatuses) {
						diff.toScaleNum += rg.ToScaleIDs.Len()
						diff.toScaleRoleIDS[rg.Name] = rg.ToScaleIDs
					}
				}
			}

			// Scale in: delete pods for a component only when every component in its deletion
			// gates (reverse-of-start ∪ explicit deleteAfter) has no remaining excess pods
			// and no orphan Pods left — a deleteAfter reference to a component that was
			// removed from the spec must still hold the gate until its Pods are gone.
			for _, rg := range prt.Topologies {
				if rg.ToDeleteIDs.Len() > 0 {
					if allDependentsDeleted(deletionGates[rg.Name], topoMap, orphanComponentPods, updateWaveDeletes) {
						diff.toDeletePods = append(diff.toDeletePods, rg.ToDeletePod...)
					} else {
						diff.gatedDeletionBlocked = true
					}
				}
			}

			// Pods of removed components go through the same deletion-gate
			// decision: a removed dependency is deleted only after its
			// dependents are torn down, so a startAfter ordering cannot be
			// inverted by removing the component from the spec.
			orphanPods, orphanDeletionBlocked := gatedOrphanComponentDeletions(
				orphanComponentPods, deletionGates, topoMap, updateWaveDeletes)
			diff.toDeletePods = append(diff.toDeletePods, orphanPods...)
			diff.gatedDeletionBlocked = diff.gatedDeletionBlocked || orphanDeletionBlocked

			// Inactive (Failed) members are replacements-in-waiting: a target
			// revision member is a crash replacement and is cleaned immediately,
			// while an outdated member goes through the same deletion-gate
			// decision, so a gated dependency's Failed Pod is not removed while
			// a dependent's old generation still runs. A deferred member marks
			// the diff blocked so the requeue backstop still applies when a
			// gate Pod gets stuck terminating.
			failedDeletions, failedDeletionBlocked := gatedFailedPodDeletions(
				inactivePods, updateRevision, deletionGates, topoMap, orphanComponentPods, updateWaveDeletes)
			diff.toDeletePods = append(diff.toDeletePods, failedDeletions...)
			diff.gatedDeletionBlocked = diff.gatedDeletionBlocked || failedDeletionBlocked
		}
	}

	if !hasDeps {
		// Default parallel mode: process all components concurrently. No
		// deletion gates are declared, so inactive (Failed) members are
		// cleaned up immediately so their replacements can be created on a
		// later reconcile.
		diff.toScaleNum, diff.toScaleRoleIDS, diff.toDeletePods = parallelScaleDiff(prt, orphanComponentPods)
		diff.toDeletePods = append(diff.toDeletePods, collectFailedPodDeletions(inactivePods)...)
	}

	return diff, nil
}

// collectOrphanComponentDeletions returns the Pods of components that no
// longer exist in the spec, grouped by component name. Those Pods belong to no
// topology group, so the per-component diff never selects them. Without this
// cleanup a component removal leaves orphan Pods behind, and the instance never
// reports update completion because the Pod count stays above the sum of
// component sizes. Failed members already queued for replacement and
// terminating members are skipped; both are already handled by the caller.
func collectOrphanComponentDeletions(components sets.Set[string], pods, inactivePods []*v1.Pod) map[string][]*v1.Pod {
	orphaned := make(map[string][]*v1.Pod)
	for componentName, componentPods := range instanceutil.GroupPodsByComponentName(pods) {
		if componentName == "" || components.Has(componentName) {
			continue
		}
		orphaned[componentName] = append(orphaned[componentName], componentPods...)
	}
	for _, pod := range inactivePods {
		if pod.DeletionTimestamp != nil || pod.Status.Phase == v1.PodFailed {
			continue
		}
		componentName := instanceutil.GetPodComponentName(pod)
		if componentName == "" || components.Has(componentName) {
			continue
		}
		orphaned[componentName] = append(orphaned[componentName], pod)
	}
	return orphaned
}

// gatedOrphanComponentDeletions selects the orphan Pods that are no longer
// gated. An orphan component stays blocked while any dependent still declared
// by the updated spec — directly or through a deleteAfter reference — has
// orphan Pods or pending scale-in deletions, so removing a component from the
// spec cannot invert a declared deletion order. Dependents the spec
// intentionally keeps (no pending deletions, no orphan Pods) do not block:
// the removed dependency was explicitly deleted. When a dependency and its
// dependent are removed together, their edge is no longer declared anywhere
// and their orphan Pods are cleaned up in parallel.
func gatedOrphanComponentDeletions(
	orphaned map[string][]*v1.Pod,
	deletionGates map[string][]string,
	topoMap map[string]*instancecore.ComponentPodGroup,
	updateWaveDeletes sets.Set[string],
) ([]*v1.Pod, bool) {
	var toDeletePods []*v1.Pod
	blockedAny := false
	for componentName, orphanPods := range orphaned {
		blocked := false
		for _, dependent := range deletionGates[componentName] {
			if len(orphaned[dependent]) > 0 {
				blocked = true
				break
			}
			if updateWaveDeletes.Has(dependent) {
				blocked = true
				break
			}
			if rg, ok := topoMap[dependent]; ok && rg.ToDeleteIDs.Len() > 0 {
				blocked = true
				break
			}
		}
		if blocked {
			blockedAny = true
			continue
		}
		toDeletePods = append(toDeletePods, orphanPods...)
	}
	return toDeletePods, blockedAny
}

// gatedFailedPodDeletions selects the non-terminating Failed Pods that can be
// cleaned up now. A target-revision Failed member is a crash replacement and
// is cleaned immediately; an outdated Failed member uses the same
// deletion-gate decision as scale-in and orphan deletions, so the Failed Pod
// of a gated component waits until its dependents no longer hold old
// generation Pods.
func gatedFailedPodDeletions(inactivePods []*v1.Pod, updateRevision *apps.ControllerRevision,
	deletionGates map[string][]string, topoMap map[string]*instancecore.ComponentPodGroup,
	orphaned map[string][]*v1.Pod, updateWaveDeletes sets.Set[string]) ([]*v1.Pod, bool) {
	var toDeletePods []*v1.Pod
	blockedAny := false
	for _, p := range inactivePods {
		if p.Status.Phase != v1.PodFailed || p.DeletionTimestamp != nil {
			continue
		}
		if instanceutil.EqualToRevisionHash("", p, updateRevision.Name) {
			toDeletePods = append(toDeletePods, p)
			continue
		}
		componentName := instanceutil.GetPodComponentName(p)
		if componentName == "" {
			toDeletePods = append(toDeletePods, p)
			continue
		}
		if allDependentsDeleted(deletionGates[componentName], topoMap, orphaned, updateWaveDeletes) {
			toDeletePods = append(toDeletePods, p)
		} else {
			blockedAny = true
		}
	}
	return toDeletePods, blockedAny
}

// collectFailedPodDeletions queues non-terminating Failed Pods for deletion
// so their replacements can be created on a later reconcile.
func collectFailedPodDeletions(inactivePods []*v1.Pod) []*v1.Pod {
	var toDeletePods []*v1.Pod
	for _, p := range inactivePods {
		if p.Status.Phase == v1.PodFailed && p.DeletionTimestamp == nil {
			toDeletePods = append(toDeletePods, p)
		}
	}
	return toDeletePods
}

// parallelScaleDiff computes the diff for instances without declared
// dependencies: every pending component deletion and scale-up proceeds
// concurrently, and orphan Pods of removed components are cleaned up
// immediately.
func parallelScaleDiff(prt *instancecore.ComponentsTopology, orphanComponentPods map[string][]*v1.Pod) (int, map[string]sets.Set[int32], []*v1.Pod) {
	toScaleNum := 0
	toScaleRoleIDS := make(map[string]sets.Set[int32])
	var toDeletePods []*v1.Pod
	for _, rg := range prt.Topologies {
		if rg.ToDeleteIDs.Len() > 0 {
			toDeletePods = append(toDeletePods, rg.ToDeletePod...)
		}
		if rg.ToScaleIDs.Len() > 0 {
			toScaleNum += rg.ToScaleIDs.Len()
			toScaleRoleIDS[rg.Name] = rg.ToScaleIDs
		}
	}
	for _, orphanPods := range orphanComponentPods {
		toDeletePods = append(toDeletePods, orphanPods...)
	}
	return toScaleNum, toScaleRoleIDS, toDeletePods
}

// updateWaveOutdatedComponents returns the components that still have
// old-generation member Pods in the update wave: every active outdated Pod,
// plus terminating or Failed outdated Pods, exactly the evidence the
// member-Pod update path records in gateUpdateComponentPods. The wave either
// patches those Pods to the target revision or deletes and recreates them, so
// a dependency's scale-in or orphan deletion must wait until they are gone,
// mirroring updateDeletionGatesReleased. Pods already at the target revision
// are the new generation and never hold the gate.
func updateWaveOutdatedComponents(updateRevision *apps.ControllerRevision, pods, inactivePods []*v1.Pod) sets.Set[string] {
	components := sets.New[string]()
	for i := range pods {
		pod := pods[i]
		if instanceutil.EqualToRevisionHash("", pod, updateRevision.Name) {
			continue
		}
		if componentName := instanceutil.GetPodComponentName(pod); componentName != "" {
			components.Insert(componentName)
		}
	}
	for i := range inactivePods {
		pod := inactivePods[i]
		if pod.DeletionTimestamp == nil && pod.Status.Phase != v1.PodFailed {
			continue
		}
		if instanceutil.EqualToRevisionHash("", pod, updateRevision.Name) {
			continue
		}
		if componentName := instanceutil.GetPodComponentName(pod); componentName != "" {
			components.Insert(componentName)
		}
	}
	return components
}

// gangBatchRecreateDiff returns a delete diff that removes every member Pod
// of a gang-scheduled instance at once, or nil when the instance's Pods can be
// updated without breaking the podgroup. A gang-scheduled podgroup must keep
// its members in one batch: member Pods are all deleted and recreated
// together, never one by one. RecreatePod rebuilds every outdated member Pod,
// so it always selects the batch path while any Pod still waits for the target
// revision; Pods already at the target revision select nothing.
func (c *realControl) gangBatchRecreateDiff(
	ctx context.Context,
	updateInstance *workloadsv1alpha2.RoleInstance,
	coreControl instancecore.Control,
	currentRevision, updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision,
	pods []*v1.Pod,
	inactivePods []*v1.Pod,
) (*expectationDiff, error) {
	if !isGangSchedulingEnabled(updateInstance) {
		// The gang annotation can be removed mid-batch, and a same-name
		// instance can be recreated before its NotFound cleanup runs. Clearing
		// the dedup key here bounds it to incarnations that are still gang
		// scheduled, so a later batch transition cannot stay suppressed.
		gangBatchEventIssued.Delete(instanceKey(updateInstance))
		return nil, nil
	}
	recreatesPods := instancepolicy.EffectiveUpdatePolicy(updateInstance).RecreatesPods()
	for i := range pods {
		if instanceutil.EqualToRevisionHash("", pods[i], updateRevision.Name) {
			continue
		}
		oldRevision := currentRevision
		revisionMatched := false
		for _, r := range revisions {
			if instanceutil.EqualToRevisionHash("", pods[i], r.Name) {
				oldRevision = r
				revisionMatched = true
				break
			}
		}
		// An outdated member missing a newly assigned port, or still carrying
		// an injection the new configuration removed, must be recreated to
		// converge. That recreation must also keep the podgroup batch: a
		// per-Pod deletion would break the gang scheduling invariant. An
		// invalid or unassignable port configuration fails the whole Scale
		// before any deletion: the batch would delete every member Pod and the
		// replacements could not be created either.
		missingPorts, err := podMissingAllocatedPorts(updateInstance, pods[i], oldRevision)
		if err != nil {
			return nil, err
		}
		if missingPorts {
			c.emitGangBatchEventOnce(updateInstance, updateRevision, "component %s is missing allocated ports, "+
				"gang-scheduled instance recreates all pods at once: %v",
				instanceutil.GetPodComponentName(pods[i]), klog.KObj(updateInstance))
			return &expectationDiff{toDeletePod: pods}, nil
		}
		if recreatesPods {
			c.emitGangBatchEventOnce(updateInstance, updateRevision, "component %s is rebuilt by "+
				"RecreatePod, gang-scheduled instance recreates all pods at once: %v",
				instanceutil.GetPodComponentName(pods[i]), klog.KObj(updateInstance))
			return &expectationDiff{toDeletePod: pods}, nil
		}
		if !revisionMatched {
			// The member's revision hash matches no known revision. The
			// update path recreates such a Pod through RevisionNotFound, so
			// the gang batch must own it here: a per-Pod deletion would break
			// the podgroup invariant.
			c.emitGangBatchEventOnce(updateInstance, updateRevision, "component %s is on an unknown revision, "+
				"gang-scheduled instance recreates all pods at once: %v",
				instanceutil.GetPodComponentName(pods[i]), klog.KObj(updateInstance))
			return &expectationDiff{toDeletePod: pods}, nil
		}
		if !c.inplaceControl.CanUpdateInPlace(ctx, oldRevision, updateRevision, coreControl.GetUpdateOptions()) {
			c.emitGangBatchEventOnce(updateInstance, updateRevision, "component %s can't be updated "+
				"in place, gang-scheduled instance recreates all pods at once: %v",
				instanceutil.GetPodComponentName(pods[i]), klog.KObj(updateInstance))
			return &expectationDiff{toDeletePod: pods}, nil
		}
	}
	// A batch rebuild is still draining when an outdated member is
	// terminating but has not disappeared yet. The normal scale path must not
	// create replacements for members that are already gone while these Pods
	// still exist: that would leave a mixed old/new podgroup and break the
	// all-at-once gang invariant. Requeue until the old generation is fully
	// collected; the replacements are then created in one pass. Terminating
	// Pods already at the target revision are new-generation members, and
	// non-terminating inactive Pods keep their existing normal-diff handling.
	for i := range inactivePods {
		pod := inactivePods[i]
		if pod.DeletionTimestamp == nil {
			continue
		}
		if instanceutil.EqualToRevisionHash("", pod, updateRevision.Name) {
			continue
		}
		klog.V(2).InfoS("Deferring gang batch replacement until the outdated terminating member disappears; requeueing as a backstop",
			"instance", klog.KObj(updateInstance), "pod", klog.KObj(pod))
		return &expectationDiff{requeueAfter: DeletionGateRequeueAfter}, nil
	}
	// No member waits for the target revision any more: the batch state ended,
	// so a later rollout of the same instance emits its own transition event.
	gangBatchEventIssued.Delete(instanceKey(updateInstance))
	return nil, nil
}

// gangBatchEventRecord deduplicates a gang batch-rebuild event per instance
// incarnation and target revision. Keying the stored record by the instance
// UID makes the dedup incarnation-scoped: a same-name RoleInstance recreated
// before the previous entry is cleared still emits its own transition event.
type gangBatchEventRecord struct {
	instanceUID types.UID
	revision    string
}

// emitGangBatchEventOnce emits the gang batch-rebuild event only for the
// transition into the batch state. The key is kept while members still wait
// for the target revision, so retries and informer lag do not repeat it; it is
// cleared when the batch ends, when the instance stops being gang scheduled,
// and when the instance is deleted. A different target revision or a different
// instance incarnation overwrites the key and emits its own transition.
func (c *realControl) emitGangBatchEventOnce(instance *workloadsv1alpha2.RoleInstance, updateRevision *apps.ControllerRevision, messageFormat string, args ...interface{}) {
	key := instanceKey(instance)
	if stored, exists := gangBatchEventIssued.Load(key); exists {
		if record, valid := stored.(gangBatchEventRecord); valid &&
			record.instanceUID == instance.UID && record.revision == updateRevision.Name {
			return
		}
	}
	gangBatchEventIssued.Store(key, gangBatchEventRecord{instanceUID: instance.UID, revision: updateRevision.Name})
	c.recorder.Eventf(instance, v1.EventTypeNormal, "ReCreateInstance", messageFormat, args...)
}

// ClearGangBatchEvents removes the instance's in-memory gang batch-event state.
// Called when the instance is deleted so a later instance with the same name
// emits its own transition events and no state is retained forever.
func (c *realControl) ClearGangBatchEvents(instance *workloadsv1alpha2.RoleInstance) {
	gangBatchEventIssued.Delete(instanceKey(instance))
}

func (c *realControl) calculateRestartDiff(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, allPods, activePods, inactivePods []*v1.Pod, fresh *workloadsv1alpha2.RoleInstance, target *apps.ControllerRevision) (*expectationDiff, error) {
	budgeted := HasRestartBudgetLifecycle(instance)
	if fresh != nil && !budgeted && HasRestartBudgetLifecycle(fresh) {
		budgeted = true
		// A Pod event can precede the RI spec watch. Wait for that generation
		// instead of executing the old spec through the unbudgeted path.
		if fresh.UID != instance.UID {
			return nil, fmt.Errorf("RoleInstance identity changed while evaluating restart budget")
		}
		if fresh.Generation != instance.Generation {
			return &expectationDiff{requeueAfter: RestartBudgetRequeueAfter}, nil
		}
		if blocked, err := c.reconcileRestartBudgetOnce(ctx, fresh, selectedControllerRevision(target), allPods); blocked || err != nil {
			copyRestartBudgetStatus(instance, fresh)
			syncRestartingConditionFromFresh(instance, fresh)
			return &expectationDiff{requeueAfter: RestartBudgetRequeueAfter}, err
		}
	}
	// Release the guard against actual Pod state, never the pending synthetic list.
	waveOpen := c.releaseCompletedRestartWave(instance, fresh, allPods)
	if delay := c.checkRestartBackoff(instance, fresh, activePods, inactivePods); delay > 0 {
		return &expectationDiff{requeueAfter: delay}, nil
	}
	if fresh != nil {
		// The fresh API copy may still carry a persisted stale baseline whose
		// status write was lost; consume the same cleaned view.
		dropForeignInPlaceBaselines(&fresh.Status, allPods, nil)
	}
	if c.shouldRecreateInstanceGuarded(ctx, instance, allPods, instance.Status.GetRestartContainerBaselines(), fresh) {
		if budgeted {
			livePods, accepted, err := c.acceptBudgetRestart(ctx, instance, selectedControllerRevision(target))
			if errors.Is(err, errRestartBudgetGenerationChanged) {
				return &expectationDiff{requeueAfter: RestartBudgetRequeueAfter}, nil
			}
			if err != nil {
				return nil, err
			}
			if !accepted {
				return &expectationDiff{requeueAfter: RestartBudgetRequeueAfter}, nil
			}
			return &expectationDiff{toDeletePod: livePods, waveStarted: true}, nil
		}
		// Name the trigger before the wave marks the instance as restarting, which
		// disarms the missing-member check.
		reason, podName := recreateTriggerReason(instance, allPods, instance.Status.GetRestartContainerBaselines())
		setRestartingCondition(instance)
		rememberRestartWave(instance, allPods)
		updateRestartTracking(instance)
		c.recorder.Event(instance, v1.EventTypeNormal, "ReCreateInstance",
			fmt.Sprintf("RestartPolicy is %s, recreate all pods of instance: %v (reason=%s, pod=%s, restartCount=%d)",
				instance.Spec.GetRestartPolicy(), klog.KObj(instance), reason, podName, instance.Status.RestartCount))
		return &expectationDiff{toDeletePod: allPods, waveStarted: true}, nil
	}
	if pending := pendingWaveDeletions(instance, allPods); len(pending) > 0 {
		return &expectationDiff{toDeletePod: pending}, nil
	}
	// Delete-all completes before any replacement is created (#582). While a
	// pre-restart member is still present, creating the replacement of an
	// ordinal whose old Pod is already gone would let a new member dial a
	// terminating peer of the old generation and join a doomed ring. Pod
	// deletion events requeue the instance; the delay is only a fallback. Only
	// creation is held: deletions of Pods the instance no longer wants proceed.
	if waveOpen {
		members := drainingWaveMembers(instance, fresh, allPods)
		if logger := klog.V(2); logger.Enabled() {
			logger.InfoS("Restart wave waiting for the pre-restart generation to drain before creating Pods",
				"roleInstance", klog.KObj(instance), "drainingWaveMembers", drainingMemberNames(members),
				"requeueAfter", restartWaveDrainRequeueAfter)
		}
		c.reportStalledWaveDrain(instance, members, time.Now())
		return &expectationDiff{holdCreationsFor: restartWaveDrainRequeueAfter}, nil
	}
	return nil, nil
}

// RestartWaveDrainStalled is the Warning event reason emitted when a
// pre-restart member is still present well past its deletion deadline, so Pod
// creation for the open restart wave cannot proceed (e.g. a foreign finalizer
// that is never removed).
const RestartWaveDrainStalled = "RestartWaveDrainStalled"

// waveDrainStallReported remembers, per instance, the set of stalled members
// last reported by reportStalledWaveDrain so the Warning event is emitted on
// transitions only, not on every drain requeue. Cleared with the wave.
var waveDrainStallReported sync.Map

// stalledWaveMembers returns the names of draining members whose deletion
// deadline (DeletionTimestamp already includes the grace period) passed more
// than restartWaveDrainRequeueAfter ago.
func stalledWaveMembers(members []*v1.Pod, now time.Time) []string {
	var names []string
	for _, pod := range members {
		if pod.DeletionTimestamp != nil && now.Sub(pod.DeletionTimestamp.Time) > restartWaveDrainRequeueAfter {
			names = append(names, pod.Name)
		}
	}
	return names
}

// reportStalledWaveDrain emits a Warning event when the set of stalled draining
// members changes to a non-empty set, so operators see a drain that will not
// finish on its own instead of only a V(2) log and Restarting=True.
func (c *realControl) reportStalledWaveDrain(instance *workloadsv1alpha2.RoleInstance, members []*v1.Pod, now time.Time) {
	key := instanceKey(instance)
	stalled := stalledWaveMembers(members, now)
	if len(stalled) == 0 {
		waveDrainStallReported.Delete(key)
		return
	}
	// The Pod list comes from an informer index whose order varies per call;
	// sort so the same stalled set always yields the same signature.
	slices.Sort(stalled)
	signature := strings.Join(stalled, ",")
	if prev, ok := waveDrainStallReported.Load(key); ok && prev == signature {
		return
	}
	waveDrainStallReported.Store(key, signature)
	if c.recorder != nil {
		c.recorder.Eventf(instance, v1.EventTypeWarning, RestartWaveDrainStalled,
			"Restart wave is waiting for %d pre-restart Pod(s) past their deletion deadline before creating Pods: %s; "+
				"finalizers or unfinished Pod termination may block progress", len(stalled), signature)
	}
}

// drainingMemberNames formats draining members for logging.
func drainingMemberNames(members []*v1.Pod) []string {
	names := make([]string, 0, len(members))
	for _, pod := range members {
		if pod.DeletionTimestamp != nil {
			names = append(names, pod.Name+" (terminating)")
		} else {
			names = append(names, pod.Name)
		}
	}
	return names
}

// drainingWaveMembers returns the live Pods that hold the restart wave open,
// evaluated the same way as releaseCompletedRestartWave: with the in-memory
// marker, the recorded marker UIDs whose desired membership is checked against
// instance (as wavePodsRemaining does); without it, the marker-less fallback of
// hasDrainingPreRestartPods evaluated against fresh when available (desired
// members created strictly before LastRestartTime, plus terminating ones
// created in that same second). A live replacement created mid-wave is not
// returned; a terminating replacement created in the restart's second cannot be
// told apart from an old peer by the fallback and is conservatively included,
// as the gate does.
func drainingWaveMembers(instance, fresh *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) []*v1.Pod {
	var members []*v1.Pod
	if v, ok := restartingCache.Load(instanceKey(instance)); ok {
		oldPods, valid := v.(sets.Set[string])
		if !valid {
			return nil
		}
		for _, pod := range pods {
			if oldPods.Has(restartWavePodKey(pod)) && IsDesiredMember(instance, pod) {
				members = append(members, pod)
			}
		}
		return members
	}
	waveInstance := instance
	if fresh != nil {
		waveInstance = fresh
	}
	lastRestart := waveInstance.Status.LastRestartTime
	if lastRestart == nil {
		return nil
	}
	for _, pod := range pods {
		if !IsDesiredMember(waveInstance, pod) {
			continue
		}
		if pod.CreationTimestamp.Before(lastRestart) ||
			(pod.DeletionTimestamp != nil && !pod.CreationTimestamp.After(lastRestart.Time)) {
			members = append(members, pod)
		}
	}
	return members
}

func (c *realControl) createPods(ctx context.Context, updateInstance *workloadsv1alpha2.RoleInstance, expectedCreations map[string]sets.Set[int32], updateRevision string, newStatus *workloadsv1alpha2.RoleInstanceStatus) (bool, error) {
	coreControl := instancecore.New(updateInstance)
	var newPods []*v1.Pod
	componentPortConfigs := make(map[string]*portallocator.PortAllocatorConfig)
	componentDiscoveryEnabled := make(map[string]bool)

	for _, component := range updateInstance.Spec.Components {
		updatePods, err := coreControl.NewUpdatePods(updateRevision, component.Name, sets.List(expectedCreations[component.Name]))
		if err != nil {
			return false, err
		}
		newPods = append(newPods, updatePods...)

		// Parse port allocator config from component template
		if portallocator.HasPortAllocatorConfig(&component.Template) {
			config, err := portallocator.ParsePortAllocatorConfigFromTemplate(&component.Template)
			if err != nil {
				return false, fmt.Errorf("failed to parse port allocator config for component %s: %w", component.Name, err)
			}
			componentPortConfigs[component.Name] = config
		}

		// Check if component-discovery injection is needed for this component
		if componentdiscovery.HasComponentDiscoveryConfig(&component.Template) {
			componentDiscoveryEnabled[component.Name] = true
		}
	}

	podsCreationChan := make(chan *v1.Pod, len(newPods))
	toCreatePodNum := 0
	var foreignPodErrs []error
	for _, p := range newPods {
		existingPod, err := c.getExistingPod(ctx, p.Namespace, p.Name)
		if err != nil {
			return false, err
		}
		if existingPod != nil {
			if !metav1.IsControlledBy(existingPod, updateInstance) {
				err := newPodNotControlledError(existingPod, updateInstance)
				c.recorder.Eventf(updateInstance, v1.EventTypeWarning, "FailedCreate",
					"cannot create replacement pod: %v", err)
				// Gang scheduling requires all Pods to be created together. For
				// ordinary instances, preserve non-colliding sibling creation and
				// return the collision after those Pods have been created.
				if isGangSchedulingEnabled(updateInstance) {
					return false, err
				}
				foreignPodErrs = append(foreignPodErrs, err)
			}
			continue
		}

		// Handle port injection for the pod from Instance annotation
		componentName := instanceutil.GetPodComponentName(p)
		if config, exists := componentPortConfigs[componentName]; exists {
			// Inject ports into the pod spec from Instance annotation
			if err := portallocator.InjectPortsIntoPod(p, updateInstance, config, componentName); err != nil {
				return false, fmt.Errorf("failed to inject ports into pod %s: %w", p.Name, err)
			}
		}

		// Handle component-discovery injection (FQDN addresses and port env vars)
		if componentDiscoveryEnabled[componentName] {
			if err := componentdiscovery.InjectComponentDiscovery(p, updateInstance); err != nil {
				return false, fmt.Errorf("failed to inject component discovery into pod %s: %w", p.Name, err)
			}
		}

		// Handle in-place scheduling: inject nodeAffinity to prefer historical nodes
		InjectInPlaceScheduling(p, updateInstance, c.bindings)

		toCreatePodNum++
		podsCreationChan <- p
	}
	var created int64
	// DoItSlowly runs the create closure concurrently, so the shared status map
	// must not be touched from inside it: collect the created names and drop
	// their stale baselines on this goroutine after the batches complete.
	createdNames := make(chan string, toCreatePodNum)
	_, err := instanceutil.DoItSlowly(toCreatePodNum, initialBatchSize, func() error {
		pod := <-podsCreationChan
		if createErr := c.createOnePod(ctx, updateInstance, pod); createErr != nil {
			return createErr
		}
		atomic.AddInt64(&created, 1)
		createdNames <- pod.Name
		return nil
	})
	close(createdNames)
	// A newly created Pod incarnation must not inherit an in-place update
	// baseline recorded for the same name's previous incarnation. The creation
	// success is authoritative observation, so this also repairs a baseline
	// whose deletion was lost to a failed status write or a controller restart
	// after the old Pod's DELETE was accepted.
	for podName := range createdNames {
		dropInPlaceUpdateBaseline(newStatus, podName)
	}
	if len(foreignPodErrs) > 0 {
		errs := append([]error{}, foreignPodErrs...)
		if err != nil {
			errs = append(errs, err)
		}
		return created > 0, utilerrors.NewAggregate(errs)
	}
	return created > 0, err
}

// deletePods removes the given member Pods. Terminating and NotFound members count
// as handled so the caller persists restart bookkeeping and skips the update path.
func (c *realControl) deletePods(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, podsToDelete []*v1.Pod, newStatus *workloadsv1alpha2.RoleInstanceStatus) (bool, error) {
	var modified bool

	// handled marks a Pod whose deletion is accepted (or already in progress or
	// gone): record the issued delete for the wave retry and drop the old
	// incarnation's name-keyed baseline so a same-name replacement does not
	// inherit an expected-restart allowance.
	handled := func(pod *v1.Pod) {
		markWaveDeleteIssued(instance, pod)
		dropInPlaceUpdateBaseline(newStatus, pod.Name)
		modified = true
	}
	for _, pod := range podsToDelete {
		if instance.UID != "" && !metav1.IsControlledBy(pod, instance) {
			return modified, fmt.Errorf("refusing to delete foreign pod %s", pod.Name)
		}
		if pod.DeletionTimestamp != nil {
			handled(pod)
			continue
		}
		// Only the UID precondition: it pins the Pod incarnation, which is what the
		// delete is addressed by (namespace + name), so a same-name replacement
		// created between the read and the delete is never removed. The
		// resourceVersion comes from the informer snapshot, so any concurrent Pod
		// update (a kubelet status write is enough) would turn this delete into a 409
		// and surface FailedDelete/FailedScale for a delete that is still safe.
		opts := &client.DeleteOptions{}
		if pod.UID != "" {
			uid := pod.UID
			opts.Preconditions = &metav1.Preconditions{UID: &uid}
		}
		if err := c.Delete(ctx, pod, opts); err != nil {
			if apierrors.IsNotFound(err) {
				handled(pod)
				continue
			}
			c.recorder.Eventf(instance, v1.EventTypeWarning, "FailedDelete", "failed to delete pod %s: %v", pod.Name, err)
			return modified, err
		}
		handled(pod)
		c.recorder.Event(instance, v1.EventTypeNormal, "SuccessfulDelete", fmt.Sprintf("succeed to delete pod %s", pod.Name))
	}
	return modified, nil
}

// markWaveDeleteIssued records that the Pod's deletion was accepted, so the
// wave deletion retry does not re-issue it while the pod informer lags.
func markWaveDeleteIssued(instance *workloadsv1alpha2.RoleInstance, pod *v1.Pod) {
	v, _ := waveDeletesIssued.LoadOrStore(instanceKey(instance), sets.New[string]())
	if issued, ok := v.(sets.Set[string]); ok {
		issued.Insert(restartWavePodKey(pod))
	}
}

// issuedWaveDeletes returns the Pod identities already accepted for deletion
// during the instance's current restart wave.
func issuedWaveDeletes(instance *workloadsv1alpha2.RoleInstance) sets.Set[string] {
	v, ok := waveDeletesIssued.Load(instanceKey(instance))
	if !ok {
		return nil
	}
	issued, ok := v.(sets.Set[string])
	if !ok {
		return nil
	}
	return issued
}

func (c *realControl) getExistingPod(ctx context.Context, namespace, name string) (*v1.Pod, error) {
	pod := &v1.Pod{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return pod, nil
}

func (c *realControl) createOnePod(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pod *v1.Pod) error {
	if err := c.Create(ctx, pod); err != nil {
		// Edge-triggered and without the full pod dump: the same failure retries
		// repeatedly, and per-attempt events with large payloads would drain the
		// object's event budget (KEP-502). The current blocker fact is carried by
		// the Progressing condition; the event dedupes against its message.
		emit := true
		for _, condition := range instance.Status.Conditions {
			if condition.Type == workloadsv1alpha2.RoleInstanceProgressing && condition.Message == err.Error() {
				emit = false
				break
			}
		}
		if emit {
			c.recorder.Eventf(instance, v1.EventTypeWarning, "FailedCreate", "failed to create pod %s: %v", pod.Name, err)
		}
		return err
	}
	c.recorder.Eventf(instance, v1.EventTypeNormal, "SuccessfulCreate", "succeed to create pod %s", pod.Name)
	return nil
}

// shouldRecreateInstanceGuarded wraps shouldRecreateInstance with a deferred guard:
// when the core logic decides to recreate, a final check ensures the deletion of the
// pre-restart generation hasn't already started one. The guard is scoped to that
// deletion (see isAlreadyRestarting): once all pre-restart Pods are gone, the wave is
// complete and new failures may start another recreation, bounded by checkRestartBackoff.
func (c *realControl) shouldRecreateInstanceGuarded(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod, baselines map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline, fresh *workloadsv1alpha2.RoleInstance) (recreate bool) {
	defer func() {
		if recreate && c.isAlreadyRestarting(ctx, instance, pods, fresh) {
			recreate = false
		}
	}()
	return shouldRecreateInstance(instance, pods, baselines)
}

// checkRestartBackoff checks if a restart-policy-triggered recreation should be
// delayed due to exponential backoff. It returns the remaining delay duration,
// or 0 if the recreation can proceed immediately.
//
// The backoff is computed as: delay = min(baseDelay * 2^(restartCount-1), maxDelay)
// where restartCount is the number of previous restart-policy recreations.
// The first backoff (restartCount=1) equals baseDelay, then doubles each round.
//
// The fresh parameter is the latest API-server state obtained by
// syncRestartTrackingFromAPI; it may be nil when apiReader is unavailable
// (unit tests), in which case the informer-cached instance is used.
// syncRestartTrackingFromAPI reads fresh restart tracking from the API server
// when the informer cache may be stale. It treats (RestartCount, LastRestartTime)
// as a versioned pair: when the fresh timestamp is newer, BOTH fields are adopted
// — even if the count is lower (stable-period reset case). This prevents a
// stale-high count from surviving a reset.
// The persisted Restarting condition is adopted too: the informer copy may lag a
// status write, and propagating a stale condition (True after a completed wave, or
// absent while the API still holds RestartCompleted) would regress or delete the
// persisted state.
// Returns the fresh instance for callers that need additional fields
// (e.g., checkRestartBackoff needs the Restarting condition).
func (c *realControl) syncRestartTrackingFromAPI(ctx context.Context, instance *workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.RoleInstance {
	if c.apiReader == nil {
		return nil
	}
	fresh := &workloadsv1alpha2.RoleInstance{}
	if err := c.apiReader.Get(ctx, client.ObjectKeyFromObject(instance), fresh); err != nil {
		return nil
	}
	return syncRestartTrackingFromFresh(instance, fresh)
}

func syncRestartTrackingFromFresh(instance, fresh *workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.RoleInstance {
	// Adopt the versioned pair when the fresh timestamp is newer.
	// This carries resets downward (e.g. 5→1) unlike a monotonic-up guard.
	if fresh.Status.LastRestartTime != nil && (instance.Status.LastRestartTime == nil ||
		fresh.Status.LastRestartTime.After(instance.Status.LastRestartTime.Time)) {
		instance.Status.RestartCount = fresh.Status.RestartCount
		instance.Status.LastRestartTime = fresh.Status.LastRestartTime
	} else if fresh.Status.RestartCount > instance.Status.RestartCount {
		// Timestamps equal but count is higher (e.g. same-second writes) — adopt count.
		instance.Status.RestartCount = fresh.Status.RestartCount
	}
	syncRestartingConditionFromFresh(instance, fresh)
	return fresh
}

// syncRestartingConditionFromFresh replaces the Restarting condition on the
// (informer-derived) instance copy with the fresh API value, removing a stale
// condition when the API holds none.
func syncRestartingConditionFromFresh(instance *workloadsv1alpha2.RoleInstance, fresh *workloadsv1alpha2.RoleInstance) {
	var freshCond *workloadsv1alpha2.RoleInstanceCondition
	for i := range fresh.Status.Conditions {
		if fresh.Status.Conditions[i].Type == workloadsv1alpha2.RoleInstanceRestarting {
			freshCond = &fresh.Status.Conditions[i]
			break
		}
	}
	if freshCond == nil {
		filtered := make([]workloadsv1alpha2.RoleInstanceCondition, 0, len(instance.Status.Conditions))
		for _, cond := range instance.Status.Conditions {
			if cond.Type != workloadsv1alpha2.RoleInstanceRestarting {
				filtered = append(filtered, cond)
			}
		}
		instance.Status.Conditions = filtered
		return
	}
	for i := range instance.Status.Conditions {
		if instance.Status.Conditions[i].Type == workloadsv1alpha2.RoleInstanceRestarting {
			instance.Status.Conditions[i] = *freshCond
			return
		}
	}
	instance.Status.Conditions = append(instance.Status.Conditions, *freshCond)
}

func (c *realControl) checkRestartBackoff(instance *workloadsv1alpha2.RoleInstance,
	fresh *workloadsv1alpha2.RoleInstance, pods []*v1.Pod, inactivePods []*v1.Pod) time.Duration {
	// Only applies when restart policy is RecreateRoleInstanceOnPodRestart
	if instance.Spec.GetRestartPolicy() != workloadsv1alpha2.RecreateRoleInstanceOnPodRestart {
		return 0
	}

	allPods := make([]*v1.Pod, 0, len(pods)+len(inactivePods))
	allPods = append(allPods, pods...)
	allPods = append(allPods, inactivePods...)

	// Fast path: if shouldRecreateInstance returns true, backoff is applicable.
	// Slow path: if it returns false but there are failed pods and a recent
	// restart, we still need to apply backoff. This handles the case where
	// the instance status was just updated (Ready=False) from the previous
	// reconcile, making wasInstanceReady() return false on the next reconcile,
	// which would cause shouldRecreateInstance to skip the restart entirely.
	//
	// However, when shouldRecreateInstance returned false due to a rolling
	// update or spec change (Generation/Revision mismatch), we must NOT apply
	// backoff — doing so would freeze updates until the backoff window expires.
	if !shouldRecreateInstance(instance, allPods, instance.Status.GetRestartContainerBaselines()) {
		// Skip backoff when a spec change or rolling update is in progress
		if instance.Generation != instance.Status.ObservedGeneration ||
			instance.Status.CurrentRevision != instance.Status.UpdateRevision {
			return 0
		}
		hasFailedPods := false
		for _, p := range allPods {
			if hasTriggerPolicyIgnore(p) {
				continue
			}
			if p.Status.Phase == v1.PodFailed && p.DeletionTimestamp == nil {
				hasFailedPods = true
				break
			}
		}
		if !hasFailedPods {
			return 0
		}
	}

	// Use fresh API data (synced by syncRestartTrackingFromAPI) for restart
	// tracking fields. The informer cache may be stale for RestartCount,
	// LastRestartTime, and the Restarting condition.
	restartCount := instance.Status.RestartCount
	lastRestartTime := instance.Status.LastRestartTime
	restarting := isInstanceRestarting(instance)
	if fresh != nil {
		restartCount = fresh.Status.RestartCount
		lastRestartTime = fresh.Status.LastRestartTime
		restarting = isInstanceRestarting(fresh)
	}

	// Check if already restarting — skip backoff to let the in-progress restart continue.
	// Use FRESH data: the informer may still show Restarting=True from a previous
	// restart that has since completed (condition cleared on API server but informer
	// hasn't synced yet). This stale Restarting=True would incorrectly block both
	// backoff (here) and recreation (in isAlreadyRestarting).
	if restarting {
		return 0
	}

	// No delay config — proceed immediately
	baseDelay := instance.Spec.GetBaseDelaySeconds()
	maxDelay := instance.Spec.GetMaxDelaySeconds()
	if baseDelay == 0 && maxDelay == 0 {
		return 0
	}

	if lastRestartTime == nil {
		return 0
	}

	delay := calculateRestartDelay(baseDelay, maxDelay, restartCount)
	if delay == 0 {
		return 0
	}

	elapsed := time.Since(lastRestartTime.Time)
	remaining := time.Duration(delay)*time.Second - elapsed
	if remaining > 0 {
		klog.V(2).Infof("Restart backoff: instance %s waiting %v (restartCount=%d, delay=%ds)",
			klog.KObj(instance), remaining.Round(time.Second), restartCount, delay)
		return remaining
	}
	return 0
}

// calculateRestartDelay computes the exponential backoff delay for a restart attempt.
// Formula: min(baseDelay * 2^(restartCount-1), maxDelay)
// The first backoff (restartCount=1) equals baseDelay, then doubles each round.
// A maxDelaySeconds of 0 is treated as no cap, but CEL validation requires
// maxDelaySeconds >= baseDelaySeconds, so this only occurs when both are 0
// (backoff disabled) — the no-cap branch is effectively unreachable for valid input.
func calculateRestartDelay(baseDelaySeconds, maxDelaySeconds, restartCount int32) int32 {
	if baseDelaySeconds <= 0 || restartCount <= 0 {
		return 0
	}
	// Use (restartCount-1) so the first backoff equals baseDelay.
	rc := restartCount - 1
	// Guard against int64 overflow BEFORE the shift. For any base >= 1,
	// base * 2^rc overflows int64 when rc >= 63 - bits.Len64(base).
	// rc >= 62 always overflows; for larger bases the threshold is lower.
	// In all overflow cases the result far exceeds any practical maxDelay.
	if rc >= 62 || int64(baseDelaySeconds) > (int64(1)<<(62-rc)) {
		if maxDelaySeconds > 0 {
			return maxDelaySeconds
		}
		return 0x7FFFFFFF
	}
	delay := int64(baseDelaySeconds) * (int64(1) << rc)
	if maxDelaySeconds > 0 && delay > int64(maxDelaySeconds) {
		return maxDelaySeconds
	}
	if delay > int64(0x7FFFFFFF) {
		return 0x7FFFFFFF
	}
	return int32(delay)
}

// isAlreadyRestarting checks whether a restart-policy recreation wave is still
// deleting the pre-restart Pods. While those Pods remain (typically observed as
// Terminating), their deletion must not start another wave. Once they are all gone
// the wave is complete, even if the replacement generation has not become Ready yet
// (https://github.com/sgl-project/rbg/issues/563).
//
// The in-memory wave marker (exact Pod identities, zero informer lag) is
// authoritative. Without it — for example after the controller restarted mid-wave —
// the persisted Restarting condition decides, preferring the fresh API copy already
// read by this reconcile (fresh) and only falling back to a direct API server read
// when no fresh copy is available, combined with a creation-time heuristic to
// detect a completed wave.
func (c *realControl) isAlreadyRestarting(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod, fresh *workloadsv1alpha2.RoleInstance) bool {
	// Fast path: in-memory wave marker. While any recorded Pod is still present,
	// the deletion that must not re-trigger is still in progress.
	if v, ok := restartingCache.Load(instanceKey(instance)); ok {
		oldPods, valid := v.(sets.Set[string])
		if !valid {
			// Unknown marker value (e.g. written by an older version): stay
			// conservative and keep blocking.
			return true
		}
		return wavePodsRemaining(instance, oldPods, pods)
	}
	if fresh == nil {
		// No fresh copy from this reconcile: fall back to the in-memory condition,
		// and only read the API server when it reports restarting (the persisted
		// condition is authoritative over a stale informer copy).
		if !isInstanceRestarting(instance) {
			return false
		}
		if c.apiReader == nil {
			return true
		}
		apiFresh := &workloadsv1alpha2.RoleInstance{}
		if err := c.apiReader.Get(ctx, client.ObjectKeyFromObject(instance), apiFresh); err != nil {
			return true
		}
		fresh = apiFresh
	}
	if !isInstanceRestarting(fresh) {
		return false
	}
	// Persisted wave whose marker was lost (controller restart): Pods created
	// strictly before the last restart belong to the pre-restart generation, and
	// so may a terminating Pod created in the same second (see
	// hasDrainingPreRestartPods). The guard and the drain check agree, so that
	// Pod's deletion is absorbed instead of starting another wave.
	return hasDrainingPreRestartPods(fresh, pods)
}

// restartWaveDrainRequeueAfter is the fallback requeue while replacement creation
// waits for the pre-restart generation of a restart wave to be deleted. Pod
// deletion events requeue the instance as the generation drains, so this only
// bounds a missed event; it matches RestartBudgetRequeueAfter so a slow or
// finalizer-held drain does not turn every open wave into a frequent reconcile.
const restartWaveDrainRequeueAfter = RestartBudgetRequeueAfter

// releaseCompletedRestartWave completes the pre-restart deletion phase of a restart
// wave once every pre-restart Pod is gone, and reports whether the wave is still
// open, i.e. a pre-restart desired member is still present. The return value only
// covers a valid marker or the persisted fallback: an unknown marker value reports
// false and is left to the Ready/deletion cleanup paths. Completion is independent of readiness
// and does not imply that replacement creation has finished; the guard must stop
// absorbing the pre-restart deletion triggers at this point. It removes
// the in-memory marker and flips the Restarting condition to False (reason
// RestartCompleted) on the revision-patched copy and the fresh API copy. The same
// reconcile's backoff and recreation decisions observe the flip immediately, and
// syncInstance propagates the completed condition into the persisted status.
func (c *realControl) releaseCompletedRestartWave(instance *workloadsv1alpha2.RoleInstance, fresh *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) bool {
	if v, ok := restartingCache.Load(instanceKey(instance)); ok {
		oldPods, valid := v.(sets.Set[string])
		if !valid {
			// Unknown marker value: leave it to the Ready/deletion cleanup paths.
			return false
		}
		if wavePodsRemaining(instance, oldPods, pods) {
			return true
		}
		completeRestartWave(instance, fresh)
		return false
	}
	// No in-memory marker (controller restart mid-wave): use the persisted
	// Restarting condition plus the creation-time heuristic.
	restarting := isInstanceRestarting(instance)
	if fresh != nil {
		restarting = isInstanceRestarting(fresh)
	}
	if !restarting {
		return false
	}
	waveInstance := instance
	if fresh != nil {
		waveInstance = fresh
	}
	if hasDrainingPreRestartPods(waveInstance, pods) {
		return true
	}
	completeRestartWave(instance, fresh)
	return false
}

// hasDrainingPreRestartPods is the drain check of the marker-less fallback: it
// keeps a persisted wave open while a desired member may still belong to the
// pre-restart generation. Besides the members hasPreRestartPods finds (created
// strictly before LastRestartTime), it counts a terminating member created in the
// same second as LastRestartTime: CreationTimestamp has second granularity, so
// such a Pod may be an old peer still shutting down. The wave waits for it only
// while its deletion is in progress, i.e. until the deletion completes (which a
// finalizer may delay), whereas a live same-second Pod is taken to be a
// replacement so the wave cannot stall on it.
func hasDrainingPreRestartPods(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) bool {
	if hasPreRestartPods(instance, pods) {
		return true
	}
	if instance.Status.LastRestartTime == nil {
		return false
	}
	for _, pod := range pods {
		if pod.DeletionTimestamp == nil || pod.CreationTimestamp.After(instance.Status.LastRestartTime.Time) {
			continue
		}
		if IsDesiredMember(instance, pod) {
			return true
		}
	}
	return false
}

// completeRestartWave marks a restart wave complete: forget the in-memory marker
// and flip the Restarting condition to False (RestartCompleted) on the in-memory
// copies. syncInstance persists the flipped condition with the status update.
func completeRestartWave(instance *workloadsv1alpha2.RoleInstance, fresh *workloadsv1alpha2.RoleInstance) {
	restartingCache.Delete(instanceKey(instance))
	waveDeletesIssued.Delete(instanceKey(instance))
	waveDrainStallReported.Delete(instanceKey(instance))
	completeRestartingCondition(instance)
	if fresh != nil {
		completeRestartingCondition(fresh)
	}
}

// rememberRestartWave records the Pods present when a restart wave starts. While
// these Pods are still being deleted, observed triggers belong to the same wave.
func rememberRestartWave(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) {
	oldPods := sets.New[string]()
	for _, pod := range pods {
		oldPods.Insert(restartWavePodKey(pod))
	}
	restartingCache.Store(instanceKey(instance), oldPods)
}

// wavePodsRemaining reports whether any desired-member Pod recorded for a restart
// wave is still present (active, inactive or terminating). Non-desired members
// (e.g. a scale-in leftover stuck Terminating on a finalizer) neither produce
// triggers nor block readiness, so they must not keep the wave open — otherwise
// the guard would silently disable the restart policy for a Ready instance.
func wavePodsRemaining(instance *workloadsv1alpha2.RoleInstance, oldPods sets.Set[string], pods []*v1.Pod) bool {
	for _, pod := range pods {
		if oldPods.Has(restartWavePodKey(pod)) {
			if IsDesiredMember(instance, pod) {
				return true
			}
		}
	}
	return false
}

// pendingWaveDeletions returns the recorded pre-restart Pods that are still
// present but not terminating: their deletion belongs to the active wave and
// must be (re-)issued. Pods already terminating are left alone.
//
// The in-memory wave marker is authoritative. When it is absent — the
// controller restarted mid-wave — the persisted wave state serves as a fallback:
// a True Restarting condition plus the creation-time heuristic (strictly before
// LastRestartTime, see hasPreRestartPods). This keeps a wave whose DELETE failed
// before the restart from deadlocking the same way it would with the marker.
// Deletion is idempotent: already-terminating Pods are skipped here and
// already-gone Pods surface as NotFound inside deletePods. The fallback's
// same-second ambiguity is therefore bounded to one redundant deletion of a
// replacement Pod, which normal reconciliation recreates without touching
// RestartCount.
func pendingWaveDeletions(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) []*v1.Pod {
	v, ok := restartingCache.Load(instanceKey(instance))
	if !ok {
		return pendingDeletionsFromPersistedWave(instance, pods)
	}
	oldPods, valid := v.(sets.Set[string])
	if !valid {
		return nil
	}
	issued := issuedWaveDeletes(instance)
	var pending []*v1.Pod
	for _, pod := range pods {
		podKey := restartWavePodKey(pod)
		if !oldPods.Has(podKey) {
			continue
		}
		// A missing DeletionTimestamp in the pod list may be informer lag right
		// after our own delete; the issued set distinguishes that from a
		// deletion that genuinely never went through.
		if pod.DeletionTimestamp == nil && (issued == nil || !issued.Has(podKey)) {
			pending = append(pending, pod)
		}
	}
	return pending
}

// pendingDeletionsFromPersistedWave is the marker-less fallback of
// pendingWaveDeletions: non-terminating desired members created strictly before
// the last restart belong to a persisted, unfinished wave whose deletion must be
// re-issued.
func pendingDeletionsFromPersistedWave(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) []*v1.Pod {
	if !isInstanceRestarting(instance) {
		return nil
	}
	if instance.Status.LastRestartTime == nil {
		return nil
	}
	var pending []*v1.Pod
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		if !pod.CreationTimestamp.Before(instance.Status.LastRestartTime) {
			continue
		}
		if !IsDesiredMember(instance, pod) {
			continue
		}
		pending = append(pending, pod)
	}
	return pending
}

// restartWavePodKey identifies a Pod in a restart wave. UID is authoritative;
// the name fallback only serves unit-test fixtures without UIDs (replacement Pods
// reuse the same ordinal names as the Pods they replace).
func restartWavePodKey(pod *v1.Pod) string {
	if pod.UID != "" {
		return string(pod.UID)
	}
	return pod.Namespace + "/" + pod.Name
}

// hasPreRestartPods reports whether any Pod was created strictly before the last
// restart and therefore belongs to the pre-restart generation. This is the fallback
// for a persisted wave whose in-memory marker was lost (controller restart).
// CreationTimestamp has second granularity, so a Pod created within the same second
// as the restart counts as a replacement here; the wave guard and drain check use
// hasDrainingPreRestartPods, which also holds the wave for such a Pod while it is
// terminating.
func hasPreRestartPods(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) bool {
	if instance.Status.LastRestartTime == nil {
		return false
	}
	for _, pod := range pods {
		if !pod.CreationTimestamp.Before(instance.Status.LastRestartTime) {
			continue
		}
		// Mirror wavePodsRemaining: only desired members keep the persisted wave
		// open, so the marker-less fallback stays consistent with the marker path
		// (pendingDeletionsFromPersistedWave only re-deletes desired members).
		if IsDesiredMember(instance, pod) {
			return true
		}
	}
	return false
}

// recreateTriggerReason names what is about to trigger a recreation, for the
// ReCreateInstance event. It is only called once the decision has already been made, so
// it repeats the trigger scan purely to produce a human-readable reason and the Pod it
// points at; it never decides anything.
func recreateTriggerReason(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod,
	baselines map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline) (reason, podName string) {
	for _, p := range pods {
		if hasTriggerPolicyIgnore(p) {
			continue
		}
		if p.DeletionTimestamp != nil {
			if !IsDesiredMember(instance, p) {
				continue
			}
			return "MemberTerminating", p.Name
		}
		if p.Status.Phase == v1.PodFailed {
			return "PodFailed", p.Name
		}
		if isPodInPlaceUpdating(p) {
			continue
		}
		if containerRestarted(p) && !isContainerRestartExpected(p, baselines) {
			return "ContainerRestarted", p.Name
		}
	}
	if podName, missing := missingDesiredMember(instance, pods); missing {
		return "MemberMissing", podName
	}
	return "Unknown", ""
}

// shouldRecreateInstance checks if the instance should be recreated (all pods deleted then recreated).
// This applies when restartPolicy = RecreateRoleInstanceOnPodRestart AND any trigger fires:
//   - A desired member Pod is observed Terminating (member loss),
//   - Any Pod is in Failed phase,
//   - Any container has restarted (RestartCount > 0) beyond the recorded restart baselines (in-place update or first-Ready),
//   - A desired member Pod is missing although the instance has been Ready since its
//     current group was created (member loss that was never observed as Terminating,
//     see missingDesiredMember).
//
// Triggers fire only while the instance is armed: stable at its current generation and not
// in the middle of a rollout. restartPolicyConfig.activateAfter decides when arming starts.
// Ready (default) requires the instance to have been Ready at this generation, so creation
// and scale-up keep their protection; Created arms the triggers as soon as the instance
// exists, which also covers failures that happen before the instance first becomes Ready.
//
// Pods with the restart-trigger-policy annotation set to "Ignore" are excluded —
// their failures and container restarts will not trigger instance recreation.
// This is useful for auxiliary components (e.g., monitoring, logging sidecars)
// whose failures should not affect the main workload.
//
// For restartPolicy=None, Pod Failed triggers replacement Pod
// creation through normal reconciliation (GetActiveAndInactivePods → createPods).
//
// Succeeded phase alone is normal completion and does not trigger recreation;
// an observed desired-member deletion can still trigger it regardless of phase.
func shouldRecreateInstance(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod,
	baselines map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline) bool {
	if instance.Spec.GetRestartPolicy() != workloadsv1alpha2.RecreateRoleInstanceOnPodRestart {
		return false
	}

	if !restartTriggersArmed(instance) {
		return false
	}
	// CurrentRevision != UpdateRevision means a rolling update is in progress
	// (not all pods have converged to the target revision yet). Restarts and member
	// churn during this window belong to the update, not to unexpected failures.
	if instance.Status.CurrentRevision != instance.Status.UpdateRevision {
		return false
	}

	for _, p := range pods {
		if hasTriggerPolicyIgnore(p) {
			continue
		}
		// Failed/deletion cannot be explained by an in-place update. Scale-in
		// ordinals are not desired members. A member that is already gone is
		// handled by missingDesiredMember below.
		if p.DeletionTimestamp != nil {
			if !IsDesiredMember(instance, p) {
				continue
			}
			return true
		}
		if p.Status.Phase == v1.PodFailed {
			return true
		}
		if isPodInPlaceUpdating(p) {
			continue
		}
		// Check for restarts beyond the recorded in-place-update or first-Ready baseline.
		if containerRestarted(p) && !isContainerRestartExpected(p, baselines) {
			return true
		}
	}

	_, missing := missingDesiredMember(instance, pods)
	return missing
}

// missingDesiredMember reports the first desired member slot (a component ordinal
// below its size, without restart-trigger-policy: Ignore on the component
// template) that has no Pod at all, and the name its Pod would have.
//
// Terminating is an edge signal: a member that is force-deleted, removed by PodGC,
// deleted while the controller is down, or that finishes terminating while a
// restart backoff is pending is never seen in that state, and replacing only its
// slot cannot rejoin the process group the surviving ranks already formed
// (https://github.com/sgl-project/rbg/issues/562,
// https://github.com/sgl-project/rbg/issues/566). A missing slot is the level
// signal for the same loss, but it only means loss when every member is known to
// have existed in the current group:
//
//   - readyPolicy AllPodReady (or empty/unknown, which readiness treats the same),
//     under which Ready requires a Pod in every slot;
//   - status.lastReadyGeneration equals the generation, so the slots match the
//     spec that was Ready (creation, scale-up and spec changes create Pods first);
//   - no Restarting condition. A recreation wave sets it before deleting the group,
//     and it stays (False, RestartCompleted) until the replacement group becomes
//     Ready, so replacements that are still being created never look lost.
//
// The caller's generation and revision guards still apply. While a backoff is
// pending the slot stays empty, and the instance is recreated once it expires.
func missingDesiredMember(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) (string, bool) {
	// Resolve the policy like the readiness computation does: only None skips the
	// all-Pods check, and an empty or unknown value means AllPodReady.
	if instance.Spec.ReadyPolicy == workloadsv1alpha2.RoleInstanceReadyPolicyTypeNone {
		return "", false
	}
	if instance.Status.LastReadyGeneration != instance.Generation {
		return "", false
	}
	for _, cond := range instance.Status.Conditions {
		if cond.Type == workloadsv1alpha2.RoleInstanceRestarting {
			return "", false
		}
	}
	present := make(map[string]sets.Set[int32], len(instance.Spec.Components))
	for _, p := range pods {
		name := instanceutil.GetPodComponentName(p)
		if present[name] == nil {
			present[name] = sets.New[int32]()
		}
		present[name].Insert(instanceutil.GetPodComponentID(p))
	}
	for i := range instance.Spec.Components {
		component := &instance.Spec.Components[i]
		if component.Size == nil ||
			component.Template.Annotations[constants.RestartTriggerPolicyAnnotationKey] == constants.RestartTriggerPolicyIgnore {
			continue
		}
		for id := int32(0); id < *component.Size; id++ {
			if !present[component.Name].Has(id) {
				return instanceutil.FormatComponentPodName(instance.Name, component.Name, id, instance.GetRoleTemplateType()), true
			}
		}
	}
	return "", false
}

// restartTriggersArmed reports whether the instance is stable enough at its current
// generation for the restart triggers to be live.
//
// The stability fact is persisted rather than read from the current Ready condition.
// Status is written after scaling, so a fault makes the instance NotReady before the
// restart signal becomes visible; a gate on the current condition closes first and the
// policy never fires again. status.lastReadyGeneration records "Ready at this
// generation" instead, and the generation check resets it on any spec change, so
// creation, scale-up, rolling and in-place updates keep their protection by construction.
//
// hasRecentRestart keeps the previous bypass for the window right after a rebuild, where
// the instance is legitimately NotReady again. It is bounded by the stable threshold.
func restartTriggersArmed(instance *workloadsv1alpha2.RoleInstance) bool {
	if instance.Generation != instance.Status.ObservedGeneration {
		return false
	}
	if instance.Spec.GetRestartPolicyConfig().GetActivateAfter() == workloadsv1alpha2.RestartPolicyActivateAfterCreated {
		// Armed as soon as the instance exists; only the generation guard applies.
		return true
	}
	return wasInstanceReady(instance) ||
		instance.Status.LastReadyGeneration == instance.Generation ||
		hasRecentRestart(instance)
}

// IsDesiredMember reports whether the Pod still occupies a slot the instance wants:
// its component is declared and its ordinal is below the component size. A Pod
// removed by scale-in has no such slot and is not member loss.
func IsDesiredMember(instance *workloadsv1alpha2.RoleInstance, pod *v1.Pod) bool {
	id := instanceutil.GetPodComponentID(pod)
	for _, component := range instance.Spec.Components {
		if component.Name != instanceutil.GetPodComponentName(pod) || component.Size == nil {
			continue
		}
		if id >= 0 && id < *component.Size {
			return true
		}
	}
	return false
}

// containerRestarted checks if any container in the pod has been restarted.
func containerRestarted(pod *v1.Pod) bool {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].RestartCount > 0 {
			return true
		}
	}
	return false
}

// isPodInPlaceUpdating checks if a pod is currently undergoing an in-place update
// by looking at the InPlaceUpdateReady pod condition. When an in-place update starts,
// this condition is set to False; it returns to True after the update completes.
func isPodInPlaceUpdating(pod *v1.Pod) bool {
	cond := podinplace.GetInPlaceCondition(pod)
	return cond != nil && cond.Status == v1.ConditionFalse
}

// isContainerRestartExpected checks whether all container restarts in this pod
// are accounted for by recorded restart baselines (in-place update or first-Ready)
// in RoleInstance status.
// A container is granted +1 restart allowance only if its ImageID actually changed
// (indicating the in-place update pulled a new image). Non-updated containers
// tracked in baselines get no extra allowance — an increase beyond the baseline is a crash.
func isContainerRestartExpected(pod *v1.Pod, baselines map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline) bool {
	if baselines == nil {
		return false
	}
	containerBaselines, ok := baselines[pod.Name]
	if !ok {
		return false
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.RestartCount == 0 {
			continue
		}
		baseline, recorded := containerBaselines[cs.Name]
		if !recorded {
			// No baseline explains this container restart.
			return false
		}
		if cs.RestartCount < baseline.RestartCount {
			// Pod was likely recreated (RestartCount reset to a lower value).
			// The baseline is stale; treat any restart as real.
			return false
		}
		allowed := baseline.RestartCount
		if cs.ImageID != baseline.ImageID {
			// Image actually changed; one kubelet-driven restart is expected
			allowed++
		}
		if cs.RestartCount > allowed {
			// More restarts than expected → real crash
			return false
		}
	}
	return true
}

// hasTriggerPolicyIgnore checks if the pod has the restart-trigger-policy annotation set to "Ignore".
func hasTriggerPolicyIgnore(pod *v1.Pod) bool {
	if pod.Annotations == nil {
		return false
	}
	return pod.Annotations[constants.RestartTriggerPolicyAnnotationKey] == constants.RestartTriggerPolicyIgnore
}

// wasInstanceReady checks if the Instance was previously in Ready state
func wasInstanceReady(instance *workloadsv1alpha2.RoleInstance) bool {
	for _, cond := range instance.Status.Conditions {
		if cond.Type == workloadsv1alpha2.RoleInstanceReady && cond.Status == v1.ConditionTrue {
			return true
		}
	}
	return false
}

// isInstanceRestarting checks if the Instance is currently in a restart-policy recreation cycle.
func isInstanceRestarting(instance *workloadsv1alpha2.RoleInstance) bool {
	for _, cond := range instance.Status.Conditions {
		if cond.Type == workloadsv1alpha2.RoleInstanceRestarting && cond.Status == v1.ConditionTrue {
			return true
		}
	}
	return false
}

// setRestartingCondition marks the instance as currently restarting due to restart
// policy. The in-memory wave marker is recorded separately by rememberRestartWave
// because it must capture the pre-restart Pod identities.
func setRestartingCondition(instance *workloadsv1alpha2.RoleInstance) {
	for i, cond := range instance.Status.Conditions {
		if cond.Type == workloadsv1alpha2.RoleInstanceRestarting {
			instance.Status.Conditions[i].Status = v1.ConditionTrue
			instance.Status.Conditions[i].LastTransitionTime = metav1.Now()
			instance.Status.Conditions[i].Reason = "RestartPolicyTriggered"
			instance.Status.Conditions[i].Message = "Instance is being recreated due to restart policy"
			return
		}
	}
	instance.Status.Conditions = append(instance.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{
		Type:               workloadsv1alpha2.RoleInstanceRestarting,
		Status:             v1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             "RestartPolicyTriggered",
		Message:            "Instance is being recreated due to restart policy",
	})
}

// completeRestartingCondition marks a completed restart wave: the recreation action
// finished (all pre-restart Pods are gone) even though the replacement generation
// may not be Ready yet. Subsequent failures are governed by checkRestartBackoff.
func completeRestartingCondition(instance *workloadsv1alpha2.RoleInstance) {
	for i, cond := range instance.Status.Conditions {
		if cond.Type == workloadsv1alpha2.RoleInstanceRestarting {
			instance.Status.Conditions[i].Status = v1.ConditionFalse
			instance.Status.Conditions[i].LastTransitionTime = metav1.Now()
			instance.Status.Conditions[i].Reason = restartCompletedReason
			instance.Status.Conditions[i].Message = "Restart policy recreation completed; new failures re-arm after backoff"
			return
		}
	}
}

// stableThreshold returns the duration after which the instance is considered
// stable: max(maxDelaySeconds*2, 10 minutes). Used by updateRestartTracking to
// reset RestartCount and by hasRecentRestart to bound the wasInstanceReady bypass.
func stableThreshold(maxDelaySeconds int32) time.Duration {
	threshold := time.Duration(maxDelaySeconds) * 2 * time.Second
	if threshold < 10*time.Minute {
		threshold = 10 * time.Minute
	}
	return threshold
}

// hasRecentRestart reports whether the instance had a restart within the stable
// threshold. Used by shouldRecreateInstance to bound the wasInstanceReady bypass:
// the bypass only applies while a recent restart may still be recovering, not
// permanently. LastRestartTime is never cleared, preserving the historical record.
func hasRecentRestart(instance *workloadsv1alpha2.RoleInstance) bool {
	if instance.Status.LastRestartTime == nil {
		return false
	}
	return time.Since(instance.Status.LastRestartTime.Time) <= stableThreshold(instance.Spec.GetMaxDelaySeconds())
}

// HasRecentRestart reports whether the instance had a restart within the stable
// threshold. Exported so status reconciliation shares the exact same arming
// boundary as restartTriggersArmed.
func HasRecentRestart(instance *workloadsv1alpha2.RoleInstance) bool {
	return hasRecentRestart(instance)
}

// updateRestartTracking increments RestartCount and updates LastRestartTime
// on the instance status. Called when a restart-policy-triggered recreation
// is about to happen. The updated values are used by checkRestartBackoff
// on subsequent reconciles to compute exponential backoff delays.
//
// If the instance has been stable for a long period (no restarts for
// max(maxDelaySeconds*2, 10 minutes)), the RestartCount is reset to 0
// so that a future crash starts with a short backoff instead of the
// accumulated maximum.
func updateRestartTracking(instance *workloadsv1alpha2.RoleInstance) {
	// Reset counter if the instance has been stable for a long period.
	if instance.Status.LastRestartTime != nil {
		if time.Since(instance.Status.LastRestartTime.Time) > stableThreshold(instance.Spec.GetMaxDelaySeconds()) {
			instance.Status.RestartCount = 0
		}
	}
	instance.Status.RestartCount++
	now := metav1.Now()
	instance.Status.LastRestartTime = &now
}

// ClearRestarting removes the instance from the in-memory restarting caches.
func (c *realControl) ClearRestarting(instance *workloadsv1alpha2.RoleInstance) {
	restartingCache.Delete(instanceKey(instance))
	waveDeletesIssued.Delete(instanceKey(instance))
	waveDrainStallReported.Delete(instanceKey(instance))
}

// instanceKey returns a unique key for the instance used in the restarting cache.
func instanceKey(instance *workloadsv1alpha2.RoleInstance) string {
	return instance.Namespace + "/" + instance.Name
}

// isGangSchedulingEnabled reports whether gang-scheduling constraints are active for the
// given RoleInstance. The annotation is derived from the parent RBG's gang-scheduling
// annotation during RoleInstanceSet reconciliation, or set directly via role.Annotations.
func isGangSchedulingEnabled(instance *workloadsv1alpha2.RoleInstance) bool {
	return instance.Annotations[constants.RoleInstanceGangSchedulingAnnotationKey] == "true"
}

// allNamedComponentsReady returns true when every component named in depNames
// has ReadyReplicas >= Size (and Size > 0) in the RoleInstance's componentStatuses.
// It is used during scale-out to gate creation of a dependent component's pods:
// the dependent will only be created once every named dependency reports fully ready
// in the status aggregated from the previous reconcile.
func allNamedComponentsReady(depNames []string, componentStatuses []workloadsv1alpha2.RoleInstanceComponentStatus) bool {
	if len(depNames) == 0 {
		return true
	}
	// Build a quick lookup: component name → status entry.
	statusMap := make(map[string]*workloadsv1alpha2.RoleInstanceComponentStatus, len(componentStatuses))
	for i := range componentStatuses {
		statusMap[componentStatuses[i].Name] = &componentStatuses[i]
	}
	for _, name := range depNames {
		st, ok := statusMap[name]
		if !ok {
			// Dependency has no status entry yet — treat as not ready to block creation.
			return false
		}
		if st.Size <= 0 || st.ReadyReplicas < st.Size {
			return false
		}
	}
	return true
}

// allDependentsDeleted returns true when every component in dependentNames has no
// excess pods remaining to delete (ToDeleteIDs is empty), meaning all components
// that depend on the current one have already been torn down or reached their
// target size. It is used during scale-in to gate deletion of a dependency's pods.
func allDependentsDeleted(dependentNames []string, topoMap map[string]*instancecore.ComponentPodGroup, orphaned map[string][]*v1.Pod, updateWaveDeletes sets.Set[string]) bool {
	for _, name := range dependentNames {
		if updateWaveDeletes.Has(name) {
			return false
		}
		if len(orphaned[name]) > 0 {
			return false
		}
		rg, ok := topoMap[name]
		if !ok {
			continue
		}
		if rg.ToDeleteIDs.Len() > 0 {
			return false
		}
	}
	return true
}
