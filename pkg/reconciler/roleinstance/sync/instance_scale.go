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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	componentdiscovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	podinplace "sigs.k8s.io/rbgs/pkg/inplace/pod"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instancecore "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/core"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

const (
	// When batching pod creates, initialBatchSize is the size of the initial batch.
	initialBatchSize = 1
)

// RecreatePodConflictError reports a same-name Pod collision that is provably
// part of the recreate flow racing garbage collection: the Pod is already being
// deleted, or it is controlled by a previous incarnation of the same
// RoleInstance (same name, different UID). A collision with a genuinely foreign
// Pod is returned as a plain error instead, so it is still published as a
// current blocker.
type RecreatePodConflictError struct {
	Pod      string
	Instance string
	UID      types.UID
}

func (e *RecreatePodConflictError) Error() string {
	return fmt.Sprintf("pod %s is not controlled by RoleInstance %s (UID %s): awaiting garbage collection of the previous instance",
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
	revisions []*apps.ControllerRevision, pods []*v1.Pod, inactivePods []*v1.Pod) (bool, time.Duration, error) {
	if err := c.restoreGangPlan(ctx, updateInstance); err != nil {
		return true, 0, err
	}
	allPods := append(slices.Clone(pods), inactivePods...)
	observeGangReplacements(updateInstance, allPods)
	// Settle ambiguous gang-delete outcomes and unobserved replacement losses
	// before the budget can charge them and before any new deletion is issued.
	present := make(map[string]bool, len(allPods))
	for _, p := range allPods {
		present[p.Name] = true
	}
	if err := c.resolveGangDeletes(ctx, updateInstance); err != nil {
		return true, 0, err
	}
	if err := c.resolveGangReplacementLoss(ctx, updateInstance, present); err != nil {
		return true, 0, err
	}
	if updateInstance.Annotations[gangPlanKey] != "" {
		if err := c.saveGangPlan(ctx, updateInstance, nil); err != nil {
			return true, 0, err
		}
	}
	// Budget lifecycle precedes backoff, ordinary scale and in-place updates.
	if blocked, err := c.reconcileRestartBudgetOnce(ctx, updateInstance, selectedControllerRevision(updateRevision), allPods); blocked || err != nil {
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
	if diffRes.toDeleteNum > 0 {
		// deletePods records the accepted and uncertain gang-delete outcomes
		// itself; the handled prefix only decides whether the rebuild wave
		// started (blocking Update) and which trigger to name.
		if diffRes.gangRebuild {
			if err := c.saveGangPlan(ctx, updateInstance, diffRes.toDeletePod); err != nil {
				return true, 0, err
			}
		}
		handled, scaleErr := c.deletePods(ctx, updateInstance, diffRes.toDeletePod, diffRes.gangRebuild, diffRes.gangRebuildTrigger)
		if diffRes.gangRebuild && updateInstance.Annotations[gangPlanKey] != "" {
			// Drop rejected, unattempted and first-time NotFound slots.
			scaleErr = errors.Join(scaleErr, c.saveGangPlan(ctx, updateInstance, nil))
		}
		// A started wave counts as handled even when its first DELETE fails: the
		// reconciler must propagate the restart tracking (RestartCount /
		// LastRestartTime) written by updateRestartTracking, otherwise the API
		// persists Restarting=True with stale tracking and backoff plus the
		// marker-less fallback key on the old values.
		// A failed first DELETE must not let Update relabel unchanged
		// siblings and erase the gang rebuild decision before retry.
		return handled > 0 || diffRes.waveStarted || diffRes.gangRebuild, 0, scaleErr
	}
	if diffRes.waveStarted {
		// Every member was already gone, so the wave has nothing to delete. It is
		// still handled: the restart accounting must be persisted, and the next
		// reconcile releases the drained wave before the group is created again.
		return true, 0, nil
	}
	if diffRes.toScaleNum > 0 {
		// A reused RI still owns the draining Pods, so the foreign-owner
		// check in createPods cannot prevent a partial gang replacement.
		// On rollback even a Pod at the target revision may be draining.
		// In-place updates can also fall back to group recreation.
		if IsGangSchedulingEnabled(updateInstance) {
			for _, pod := range inactivePods {
				if pod.DeletionTimestamp != nil && IsDesiredMember(updateInstance, pod) {
					delay, err := c.refreshDuringGangDrain(ctx, updateInstance, updateRevision, revisions, pods)
					if err != nil {
						return true, 0, err
					}
					klog.V(4).InfoS("Waiting for terminating gang member before creating Pods",
						"roleInstance", klog.KObj(updateInstance), "pod", klog.KObj(pod), "requeueAfter", delay)
					return false, delay, nil
				}
			}
		}
		scaled, scaleErr := c.createPods(ctx, updateInstance, diffRes.toScaleRoleIDS, updateRevision.Name)
		if scaled && updateInstance.Annotations[gangPlanKey] != "" {
			scaleErr = errors.Join(scaleErr, c.saveGangPlan(ctx, updateInstance, nil))
		}
		return scaled, 0, scaleErr
	}
	return false, 0, nil
}

// PodRefreshError distinguishes an in-place refresh or retarget failure from
// creation errors returned by Scale while a gang drains.
type PodRefreshError struct {
	Pod string
	Err error
}

func (e *PodRefreshError) Error() string {
	return fmt.Sprintf("refresh gang member %s: %v", e.Pod, e.Err)
}
func (e *PodRefreshError) Unwrap() error { return e.Err }

// A positive Scale delay skips Update. Finish existing work without starting
// updates or replacing any Pod during the drain.
func (c *realControl) refreshDuringGangDrain(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision, pods []*v1.Pod) (time.Duration, error) {
	delay := restartWaveDrainRequeueAfter
	control := instancecore.NewForUpdate(instance, updateRevision.Name)
	for _, pod := range pods {
		// A newer target can arrive after the image changed but before its
		// grace or readiness gate recovered. Retarget the pending update so the
		// abandoned revision is neither applied nor left holding the gate
		// closed until the drain ends.
		if hasSupersededGrace(instance, pod, updateRevision.Name) {
			retargetDelay, err := c.retargetSupersededGrace(ctx, instance, &instance.Status, updateRevision, revisions, pod)
			if err != nil {
				return 0, &PodRefreshError{Pod: pod.Name, Err: err}
			}
			if retargetDelay > 0 {
				delay = min(delay, retargetDelay)
			}
			continue
		}
		result := c.inplaceControl.Refresh(ctx, pod, control.GetUpdateOptions())
		if result.RefreshErr != nil {
			return 0, &PodRefreshError{Pod: pod.Name, Err: result.RefreshErr}
		}
		if result.DelayDuration > 0 {
			delay = min(delay, result.DelayDuration)
		}
	}
	return delay, nil
}

// hasSupersededGrace reports whether a gang member holds a pending grace patch
// for a revision the update target has already moved past.
func hasSupersededGrace(instance *workloadsv1alpha2.RoleInstance, pod *v1.Pod, target string) bool {
	if !IsGangSchedulingEnabled(instance) {
		return false
	}
	_, pending := pod.Annotations[constants.InPlaceUpdateGraceKey]
	return pending && !instanceutil.EqualToRevisionHash("", pod, target)
}

// retargetSupersededGrace supersedes a gang member's pending grace patch for
// an abandoned revision: the target moved on after the Pod claimed the
// abandoned revision's hash but before the grace applied its image. Without a
// retarget the readiness gate stays closed for the whole drain, and the
// post-drain refresh would apply the abandoned image before the target
// supersedes it. The retarget is in-place only: a Pod that cannot reach the
// target in place keeps serving its current image with the abandoned grace
// dropped, and the normal update path converges it after the drain. It never
// deletes a Pod, so the creation barrier keeps holding. In-place update
// baselines are recorded on the given status (the revision copy during a gang
// drain, the reconciled status from Update) so the retargeted containers keep
// their crash-detection baselines.
func (c *realControl) retargetSupersededGrace(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	status *workloadsv1alpha2.RoleInstanceStatus, updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision, pod *v1.Pod) (time.Duration, error) {
	// The target no longer contains the Pod's component: the ordinary update
	// path deletes such a Pod after the drain, but a retarget must never
	// delete, so only drop the abandoned grace. CanUpdateInPlace would pass
	// (it iterates only the components the target still has) and Update would
	// then fall back to recreation mid-drain.
	if !componentInRevision(updateRevision, instanceutil.GetPodComponentName(pod)) {
		return 0, c.dropSupersededGrace(ctx, pod)
	}
	var claimed *apps.ControllerRevision
	for _, r := range revisions {
		if instanceutil.EqualToRevisionHash("", pod, r.Name) {
			claimed = r
			break
		}
	}
	// The pending grace never applied, so the claimed revision's images are
	// not what the Pod serves. Diff from the serving images so changes the
	// target still requires are carried over and changes it no longer wants
	// are dropped.
	oldRevision := revisionWithServingImages(claimed, pod)
	opts := instancecore.New(instance).GetUpdateOptions()
	if oldRevision == nil || !c.inplaceControl.CanUpdateInPlace(ctx, oldRevision, updateRevision, opts) {
		// Drop the abandoned grace patch instead of letting a later refresh
		// apply it; the Pod keeps serving its current image until the normal
		// update path converges it.
		return 0, c.dropSupersededGrace(ctx, pod)
	}
	// The revision-only update path (the target already matches what the Pod
	// serves, e.g. a rollback that lands before the grace applies) does not
	// rewrite the grace annotation, so drop it here; the next refresh then
	// completes the update and recovers the gate.
	if len(c.inplaceControl.GetUpdatedContainerNames(ctx, pod, oldRevision, updateRevision, opts)) == 0 {
		if err := c.dropSupersededGrace(ctx, pod); err != nil {
			return 0, err
		}
	}
	klog.V(4).InfoS("Retargeting superseded in-place update",
		"roleInstance", klog.KObj(instance), "pod", klog.KObj(pod),
		"fromRevision", claimed.Name, "toRevision", updateRevision.Name)
	return c.updatePodWithRevision(ctx, instance, status, updateRevision, pod, oldRevision)
}

// revisionWithServingImages returns a copy of rev with the pod component's
// container images replaced by the images the pod currently serves. A pending
// grace patch means the claimed revision's images never reached the spec.
func revisionWithServingImages(rev *apps.ControllerRevision, pod *v1.Pod) *apps.ControllerRevision {
	if rev == nil || len(rev.Data.Raw) == 0 {
		return rev
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(rev.Data.Raw, &raw); err != nil {
		return rev
	}
	spec, ok := raw["spec"].(map[string]interface{})
	if !ok {
		return rev
	}
	components, ok := spec["components"].([]interface{})
	if !ok {
		return rev
	}
	componentName := instanceutil.GetPodComponentName(pod)
	serving := make(map[string]string, len(pod.Spec.Containers))
	for i := range pod.Spec.Containers {
		serving[pod.Spec.Containers[i].Name] = pod.Spec.Containers[i].Image
	}
	for _, ci := range components {
		component, ok := ci.(map[string]interface{})
		if !ok || component["name"] != componentName {
			continue
		}
		template, ok := component["template"].(map[string]interface{})
		if !ok {
			continue
		}
		templateSpec, ok := template["spec"].(map[string]interface{})
		if !ok {
			continue
		}
		containers, ok := templateSpec["containers"].([]interface{})
		if !ok {
			continue
		}
		for _, cj := range containers {
			container, ok := cj.(map[string]interface{})
			if !ok {
				continue
			}
			if name, ok := container["name"].(string); ok {
				if image, served := serving[name]; served {
					container["image"] = image
				}
			}
		}
	}
	clone := rev.DeepCopy()
	out, err := json.Marshal(raw)
	if err != nil {
		return rev
	}
	clone.Data.Raw = out
	return clone
}

// componentInRevision reports whether rev's component list contains the named
// component. A revision that cannot be parsed reports false.
func componentInRevision(rev *apps.ControllerRevision, componentName string) bool {
	if rev == nil || len(rev.Data.Raw) == 0 {
		return false
	}
	var raw struct {
		Spec struct {
			Components []struct {
				Name string `json:"name"`
			} `json:"components"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(rev.Data.Raw, &raw); err != nil {
		return false
	}
	for i := range raw.Spec.Components {
		if raw.Spec.Components[i].Name == componentName {
			return true
		}
	}
	return false
}

// dropSupersededGrace removes a pending grace patch for an abandoned revision
// without applying its image, so the abandoned image never reaches the Pod spec.
func (c *realControl) dropSupersededGrace(ctx context.Context, pod *v1.Pod) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		clone := &v1.Pod{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(pod), clone); err != nil {
			return err
		}
		if _, ok := clone.Annotations[constants.InPlaceUpdateGraceKey]; !ok {
			return nil
		}
		delete(clone.Annotations, constants.InPlaceUpdateGraceKey)
		return c.Client.Update(ctx, clone)
	})
}

type expectationDiff struct {
	toDeleteNum int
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

	// A revision-driven gang rebuild does not consume restart-policy budget.
	gangRebuild bool

	// gangRebuildTrigger names the member that cannot be updated in place and
	// triggered the rebuild, so the transition event reports the real cause.
	gangRebuildTrigger string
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
	_, updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision, pods []*v1.Pod, inactivePods []*v1.Pod) (*expectationDiff, error) {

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
	if holdCreations == 0 && IsGangSchedulingEnabled(updateInstance) {
		for i := range pods {
			if !IsDesiredMember(updateInstance, pods[i]) || instanceutil.EqualToRevisionHash("", pods[i], updateRevision.Name) {
				continue
			}
			// A member holding a superseded pending grace is handled by the
			// drain refresh path (refreshDuringGangDrain): its claimed revision
			// may be missing from the history because the target moved past
			// it, and the retarget drops or retargets the abandoned grace
			// without deleting the survivor mid-drain. Treating it as an
			// unknown-revision trigger here would rebuild the gang while the
			// sibling is still draining.
			if hasSupersededGrace(updateInstance, pods[i], updateRevision.Name) {
				continue
			}
			oldRevision := podRevision(pods[i], revisions)
			if oldRevision == nil || !c.inplaceControl.CanUpdateInPlace(ctx, oldRevision, updateRevision, coreControl.GetUpdateOptions()) {
				// deletePods stops at the first error. Keep the trigger observable
				// for the next reconcile if a sibling deletion fails.
				ordered := slices.Concat(pods[:i], pods[i+1:], pods[i:i+1])
				return &expectationDiff{toDeleteNum: len(ordered), toDeletePod: ordered,
					gangRebuild: true, gangRebuildTrigger: pods[i].Name}, nil
			}
		}
	}

	var (
		toDeleteNum  = 0
		toDeletePods []*v1.Pod

		toScaleNum     = 0
		toScaleRoleIDS = make(map[string]sets.Set[int32])
	)

	// Delete inactive (Failed) pods so that replacements can be created on a later
	// reconcile. Same-name foreign pods are handled separately by createPods.
	for _, p := range inactivePods {
		if p.Status.Phase == v1.PodFailed && p.DeletionTimestamp == nil {
			toDeleteNum++
			toDeletePods = append(toDeletePods, p)
		}
	}

	prt, err := coreControl.GetComponentsTopology(pods)
	if err != nil {
		return nil, err
	}
	// The topology only covers declared components. Gang Update cannot
	// recreate individual Pods, so scale in removed components here.
	if IsGangSchedulingEnabled(updateInstance) {
		for _, pod := range pods {
			if !prt.Components.Has(instanceutil.GetPodComponentName(pod)) {
				toDeletePods = append(toDeletePods, pod)
				toDeleteNum++
			}
		}
	}
	scaleNum, scaleRoleIDs, deleteNum, deletePods, err := topologyScaleDiff(updateInstance, prt)
	if err != nil {
		return nil, err
	}
	toScaleNum += scaleNum
	for name, ids := range scaleRoleIDs {
		toScaleRoleIDS[name] = ids
	}
	toDeleteNum += deleteNum
	toDeletePods = append(toDeletePods, deletePods...)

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
		return &expectationDiff{toDeleteNum: len(actionable), toDeletePod: actionable}, nil
	}

	return &expectationDiff{
		toDeleteNum:    toDeleteNum,
		toScaleNum:     toScaleNum,
		toScaleRoleIDS: toScaleRoleIDS,
		toDeletePod:    toDeletePods,
	}, nil
}

// topologyScaleDiff computes the per-component scale-out and scale-in work for
// the observed topology: dependency-gated when the components declare
// startAfter/deleteAfter ordering (and the graphs are acyclic), otherwise all
// components in parallel.
func topologyScaleDiff(instance *workloadsv1alpha2.RoleInstance, prt *instancecore.ComponentsTopology) (
	toScaleNum int, toScaleRoleIDS map[string]sets.Set[int32], toDeleteNum int, toDeletePods []*v1.Pod, err error) {
	toScaleRoleIDS = make(map[string]sets.Set[int32])
	// Gang Update cannot recreate individual Pods. Include malformed members
	// that have a Pod to delete but no parseable ID, including in deletion gates.
	gang := IsGangSchedulingEnabled(instance)
	scaleInCount := func(group *instancecore.ComponentPodGroup) int {
		if gang {
			return len(group.ToDeletePod)
		}
		return group.ToDeleteIDs.Len()
	}
	// Build the per-component dependency graphs from template annotations.
	startDeps, deleteDeps, err := componentdiscovery.ParseAllComponentDependencies(instance.Spec.Components)
	if err != nil {
		return 0, nil, 0, nil, fmt.Errorf("failed to parse component dependencies: %w", err)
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
			pendingDeletes := make(map[string]int, len(prt.Topologies))
			for i := range prt.Topologies {
				group := &prt.Topologies[i]
				pendingDeletes[group.Name] = scaleInCount(group)
			}

			// Scale out: create pods for a component only when all its startAfter dependencies
			// have ReadyReplicas == Size in the instance's componentStatuses.
			for _, rg := range prt.Topologies {
				if rg.ToScaleIDs.Len() > 0 {
					if allNamedComponentsReady(startDeps[rg.Name], instance.Status.ComponentStatuses) {
						toScaleNum += rg.ToScaleIDs.Len()
						toScaleRoleIDS[rg.Name] = rg.ToScaleIDs
					}
				}
			}

			// Scale in: delete pods for a component only when every component in its deletion
			// gates (reverse-of-start ∪ explicit deleteAfter) has no remaining excess pods.
			for _, rg := range prt.Topologies {
				if count := pendingDeletes[rg.Name]; count > 0 && allDependentsDeleted(deletionGates[rg.Name], pendingDeletes) {
					toDeleteNum += count
					toDeletePods = append(toDeletePods, rg.ToDeletePod...)
				}
			}
		}
	}

	if !hasDeps {
		// Default parallel mode: process all components concurrently.
		for _, rg := range prt.Topologies {
			if count := scaleInCount(&rg); count > 0 {
				toDeleteNum += count
				toDeletePods = append(toDeletePods, rg.ToDeletePod...)
			}
			if rg.ToScaleIDs.Len() > 0 {
				toScaleNum += rg.ToScaleIDs.Len()
				toScaleRoleIDS[rg.Name] = rg.ToScaleIDs
			}
		}
	}

	return toScaleNum, toScaleRoleIDS, toDeleteNum, toDeletePods, nil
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
			return &expectationDiff{toDeleteNum: len(livePods), toDeletePod: livePods, waveStarted: true}, nil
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
		return &expectationDiff{toDeleteNum: len(allPods), toDeletePod: allPods, waveStarted: true}, nil
	}
	if pending := pendingWaveDeletions(instance, allPods); len(pending) > 0 {
		return &expectationDiff{toDeleteNum: len(pending), toDeletePod: pending}, nil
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

func (c *realControl) createPods(ctx context.Context, updateInstance *workloadsv1alpha2.RoleInstance, expectedCreations map[string]sets.Set[int32], updateRevision string) (bool, error) {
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
				if IsGangSchedulingEnabled(updateInstance) {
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
	var createdSlots chan string
	if IsGangSchedulingEnabled(updateInstance) && updateInstance.Spec.GetRestartPolicy() == workloadsv1alpha2.RecreateRoleInstanceOnPodRestart {
		createdSlots = make(chan string, toCreatePodNum)
	}
	created, err := instanceutil.DoItSlowly(toCreatePodNum, initialBatchSize, func() error {
		pod := <-podsCreationChan
		if createErr := c.createOnePod(ctx, updateInstance, pod); createErr != nil {
			return createErr
		}
		if createdSlots != nil {
			createdSlots <- pod.Name
		}
		return nil
	})
	// DoItSlowly joins every worker even on partial failure. Only the
	// reconcile goroutine may mutate the shared per-instance slot maps.
	if createdSlots != nil {
		close(createdSlots)
		for slot := range createdSlots {
			rememberGangReplacement(updateInstance, slot)
		}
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

// deletePods returns the length of the handled prefix. Terminating and NotFound members count
// as handled so the caller persists restart bookkeeping and skips the update path.
// For a gang rebuild it also records each member's deletion outcome: accepted
// requests become planned losses, ambiguous failures (the request may have
// been applied) are recorded as uncertain for resolveGangDeletes, and a
// first-time NotFound that no earlier request explains stays unexempted so a
// real loss still charges the restart budget. The rebuild transition event
// names the trigger (gangRebuildTrigger), never the first member deleted.
func (c *realControl) deletePods(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, podsToDelete []*v1.Pod, gangRebuild bool, gangRebuildTrigger string) (int, error) {
	var handled int

	for _, pod := range podsToDelete {
		if instance.UID != "" && !metav1.IsControlledBy(pod, instance) {
			return handled, fmt.Errorf("refusing to delete foreign pod %s", pod.Name)
		}
		if pod.DeletionTimestamp != nil {
			markWaveDeleteIssued(instance, pod)
			if gangRebuild && handled == 0 && !gangDeleteKnown(instance, pod) {
				// First observation of the wave: a transition.
				c.emitGangRebuildEvent(instance, gangRebuildTrigger)
			}
			if gangRebuild {
				rememberGangDelete(instance, pod)
			}
			handled++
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
				markWaveDeleteIssued(instance, pod)
				// NotFound counts as handled, but only exempts the loss when an
				// earlier request of ours explains the disappearance. A
				// first-time NotFound is an external loss.
				if gangRebuild && gangDeleteKnown(instance, pod) {
					rememberGangDelete(instance, pod)
				}
				handled++
				continue
			}
			if gangRebuild && ambiguousDeleteError(err) {
				// The request may have reached the API server and been applied;
				// settle it against live state before any budget charge.
				rememberUncertainGangDelete(instance, pod)
			}
			c.recorder.Eventf(instance, v1.EventTypeWarning, "FailedDelete", "failed to delete pod %s: %v", pod.Name, err)
			return handled, err
		}
		markWaveDeleteIssued(instance, pod)
		if gangRebuild {
			if handled == 0 && !gangDeleteKnown(instance, pod) {
				// The rebuild wave issued its first accepted DELETE: a
				// transition worth an event.
				c.emitGangRebuildEvent(instance, gangRebuildTrigger)
			}
			rememberGangDelete(instance, pod)
		}
		handled++
		c.recorder.Event(instance, v1.EventTypeNormal, "SuccessfulDelete", fmt.Sprintf("succeed to delete pod %s", pod.Name))
	}
	return handled, nil
}

// emitGangRebuildEvent reports the gang rebuild transition, naming the member
// that cannot be updated in place (the trigger). The trigger is always set on
// the gang rebuild diff; a restart wave (gangRebuild=false) never calls this.
func (c *realControl) emitGangRebuildEvent(instance *workloadsv1alpha2.RoleInstance, trigger string) {
	c.recorder.Eventf(instance, v1.EventTypeNormal, "ReCreateInstance",
		"Rebuilding gang because Pod %s cannot be updated in place", trigger)
}

// ambiguousDeleteError reports whether a failed DELETE leaves the outcome
// unknown: the request may have reached the API server and been applied even
// though the response was lost or unusable. Two families qualify:
//
//   - transport failures without an API status (a truncated or lost response
//     body, a connection reset, a client-side timeout): the server may have
//     applied the request before the failure;
//   - API statuses that prove the server processed the request but cannot
//     confirm the outcome: 5xx and server-side timeouts.
//
// A definitive API rejection — 4xx including 429 throttling, 409 conflict,
// 403 forbidden — proves the request never executed and records nothing. A 429
// is a rejection, not an application: conflating it here would exempt a member
// that was externally deleted before the retry.
func ambiguousDeleteError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *apierrors.StatusError
	if errors.As(err, &statusErr) {
		code := statusErr.Status().Code
		switch {
		case code >= 500:
			// The server took the request and failed after (or while) processing
			// it; the outcome cannot be assumed.
			return true
		case code == http.StatusTooManyRequests:
			// A throttling rejection: the request was not executed.
			return false
		default:
			// A definitive 4xx rejection (including 409, 403, 400).
			return false
		}
	}
	// No API status: a transport-level failure (unexpected EOF while reading
	// the response body, connection reset, context deadline). The request may
	// have been applied before the failure, so treat it as ambiguous — but a
	// client-side cancellation of our own request is still ambiguous, because
	// a watch informer read racing the delete can surface either way.
	return !isNotFoundLike(err)
}

// isNotFoundLike reports errors that unambiguously prove absence rather than
// transport loss, so they are not misclassified as ambiguous.
func isNotFoundLike(err error) bool {
	return apierrors.IsNotFound(err) || apierrors.IsAlreadyExists(err)
}

// markWaveDeleteIssued records that the Pod's deletion was accepted, so the
// wave deletion retry does not re-issue it while the pod informer lags.
func markWaveDeleteIssued(instance *workloadsv1alpha2.RoleInstance, pod *v1.Pod) {
	// Retire the allowances that a same-name replacement could inherit: the
	// legacy UID-less ones, and ones bound to an older incarnation. Allowances
	// bound to this exact incarnation are kept: a lagging snapshot can still
	// show the deleted Pod as active, and without its baseline that snapshot
	// would look like a fresh crash and start a new restart wave.
	if IsGangSchedulingEnabled(instance) {
		prunePodRestartBaselines(&instance.Status, pod)
	}
	v, _ := waveDeletesIssued.LoadOrStore(instanceKey(instance), sets.New[string]())
	if issued, ok := v.(sets.Set[string]); ok {
		issued.Insert(restartWavePodKey(pod))
	}
}

// prunePodRestartBaselines retires the recorded restart allowances of a Pod
// whose deletion was just accepted, except those bound to that exact
// incarnation: a same-name replacement has a different UID and cannot inherit
// them, while the still-observed old Pod keeps its explanation until the
// informer catches up. The dual-written baseline fields are pruned in place.
func prunePodRestartBaselines(status *workloadsv1alpha2.RoleInstanceStatus, pod *v1.Pod) {
	prune := func(baselines map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline) {
		containers, ok := baselines[pod.Name]
		if !ok {
			return
		}
		kept := make(map[string]workloadsv1alpha2.ContainerUpdateBaseline, len(containers))
		for container, baseline := range containers {
			if pod.UID != "" && baseline.PodUID != "" && baseline.PodUID == pod.UID {
				kept[container] = baseline
			}
		}
		if len(kept) == 0 {
			delete(baselines, pod.Name)
		} else {
			baselines[pod.Name] = kept
		}
	}
	prune(status.RestartContainerBaselines)
	prune(status.InPlaceUpdateContainerBaselines)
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
			if !IsDesiredMember(instance, p) || plannedGangLoss(instance, p.Name, p.UID) {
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
			if !IsDesiredMember(instance, p) || plannedGangLoss(instance, p.Name, p.UID) {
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
				name := instanceutil.FormatComponentPodName(instance.Name, component.Name, id, instance.GetRoleTemplateType())
				if !plannedGangLoss(instance, name, "") {
					return name, true
				}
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
		if !recorded || (baseline.PodUID != "" && baseline.PodUID != pod.UID) {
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

// A Ready snapshot can outlive the DELETEs it triggered. Track only handled
// members, separately from restart waves, until their replacements appear.
// The durable plan restores pending deletes across controller handoff.
type gangDeletes struct {
	owner      types.UID
	generation int64
	// pods holds members whose deletion was accepted by the API server (or
	// whose ambiguous request a live read later confirmed). Their loss must
	// not spend the restart budget.
	pods map[string]types.UID
	// uncertain holds members for which a DELETE was issued but the outcome
	// is unknown (for example a timeout after the request may have been
	// applied). They grant no exemption until resolveGangDeletes settles
	// them against live state.
	uncertain map[string]types.UID
	// replacements records the slots this controller created a replacement
	// for after the rebuild deletes. The entry itself grants nothing; it keeps
	// the slot under live-read surveillance: while the informer has not yet
	// shown any Pod in the slot, each reconcile live-reads it, and an absent
	// or terminating Pod drops the old pods exemption so the loss charges the
	// budget. The entry is retired by observing any Pod in the slot, live
	// confirmation of absence, or instance teardown.
	replacements map[string]bool
}

// Reconciles for a given namespace/name are serialized by the work queue.
var plannedGangDeletes sync.Map

func gangDeletesFor(instance *workloadsv1alpha2.RoleInstance) *gangDeletes {
	v, _ := plannedGangDeletes.Load(instanceKey(instance))
	d, _ := v.(*gangDeletes)
	if d == nil || d.owner != instance.UID || d.generation != instance.Generation || !IsGangSchedulingEnabled(instance) {
		return nil
	}
	return d
}

// newGangDeletes returns the instance's record, creating it when the instance
// uses the restart policy the exemption exists for.
func newGangDeletes(instance *workloadsv1alpha2.RoleInstance) *gangDeletes {
	if instance.Spec.GetRestartPolicy() != workloadsv1alpha2.RecreateRoleInstanceOnPodRestart {
		return nil
	}
	d := gangDeletesFor(instance)
	if d == nil {
		d = &gangDeletes{owner: instance.UID, generation: instance.Generation,
			pods: make(map[string]types.UID), uncertain: make(map[string]types.UID),
			replacements: make(map[string]bool)}
	}
	return d
}

func rememberGangDeletes(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) {
	for _, p := range pods {
		rememberGangDelete(instance, p)
	}
}

// rememberGangDelete records an accepted deletion of one member as a planned
// loss. Desired members only: scale-in Pods are not part of the rebuilt group.
func rememberGangDelete(instance *workloadsv1alpha2.RoleInstance, pod *v1.Pod) {
	d := newGangDeletes(instance)
	if d == nil {
		return
	}
	if pod.UID != "" && IsDesiredMember(instance, pod) {
		d.pods[pod.Name] = pod.UID
		delete(d.uncertain, pod.Name)
	}
	if len(d.pods) > 0 || len(d.uncertain) > 0 {
		plannedGangDeletes.Store(instanceKey(instance), d)
	}
}

// rememberUncertainGangDelete records a DELETE whose outcome is unknown. It
// grants no exemption until resolveGangDeletes confirms it against live state.
func rememberUncertainGangDelete(instance *workloadsv1alpha2.RoleInstance, pod *v1.Pod) {
	d := newGangDeletes(instance)
	if d == nil {
		return
	}
	if pod.UID != "" && IsDesiredMember(instance, pod) {
		d.uncertain[pod.Name] = pod.UID
	}
	if len(d.pods) > 0 || len(d.uncertain) > 0 {
		plannedGangDeletes.Store(instanceKey(instance), d)
	}
}

// rememberGangReplacement records that this controller created a replacement
// for the slot after a gang rebuild. The entry does not retire the old pods
// exemption by itself; it puts the slot under live-read surveillance (see
// resolveGangReplacementLoss) while the informer has not yet shown any Pod
// there, so a replacement that disappears before ever being observed is
// confirmed absent live and charged as a real loss.
func rememberGangReplacement(instance *workloadsv1alpha2.RoleInstance, slot string) {
	d := newGangDeletes(instance)
	if d == nil || slot == "" {
		return
	}
	d.replacements[slot] = true
	plannedGangDeletes.Store(instanceKey(instance), d)
}

// resolveGangReplacementLoss drops the planned-loss exemption of slots whose
// replacement this controller created but whose Pod the snapshot has never
// shown. The informer may simply lag, so absence is confirmed live: a Pod that
// exists and is not terminating keeps the wave moving (watch lag); a missing
// or terminating Pod with no other observed member in the slot is a real loss,
// so both the exemption and the evidence are dropped and the restart budget
// can charge it. A read error surfaces as a reconcile error instead of a guess.
func (c *realControl) resolveGangReplacementLoss(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, present map[string]bool) error {
	d := gangDeletesFor(instance)
	if d == nil || len(d.replacements) == 0 || c.apiReader == nil {
		return nil
	}
	for slot := range d.replacements {
		if present[slot] {
			// The informer already shows a Pod in the slot; observeGangReplacements
			// (which ran just before) normally retired the evidence already. The
			// check is defense in depth so the slot can never keep surveillance
			// while a Pod is visible in the snapshot.
			delete(d.replacements, slot)
			continue
		}
		pod := &v1.Pod{}
		err := c.apiReader.Get(ctx, client.ObjectKey{Namespace: instance.Namespace, Name: slot}, pod)
		switch {
		case apierrors.IsNotFound(err):
			// The replacement never became visible before disappearing, or was
			// force-deleted: a real loss the budget must charge.
			delete(d.replacements, slot)
			delete(d.pods, slot)
		case err != nil:
			return fmt.Errorf("resolve gang replacement of pod %s: %w", slot, err)
		case pod.DeletionTimestamp != nil:
			delete(d.replacements, slot)
			delete(d.pods, slot)
		default:
			// The replacement exists live; the informer is lagging. Keep the
			// evidence so the next reconcile live-reads the slot again until
			// the informer shows the Pod: if the replacement disappears inside
			// this window, the loss must still be confirmed and charged.
			continue
		}
	}
	if len(d.pods) == 0 && len(d.uncertain) == 0 && len(d.replacements) == 0 {
		plannedGangDeletes.Delete(instanceKey(instance))
	}
	return nil
}

// gangDeleteKnown reports whether this controller already issued a gang-delete
// request for the Pod that explains its disappearance: an accepted request, or
// one still awaiting resolution. A first-time NotFound carries no such record
// and must not exempt the loss.
func gangDeleteKnown(instance *workloadsv1alpha2.RoleInstance, pod *v1.Pod) bool {
	d := gangDeletesFor(instance)
	return d != nil && pod.UID != "" && (d.pods[pod.Name] == pod.UID || d.uncertain[pod.Name] == pod.UID)
}

func observeGangReplacements(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) {
	d := gangDeletesFor(instance)
	if d == nil {
		return
	}
	for _, p := range pods {
		if old, found := d.pods[p.Name]; found && old != p.UID {
			delete(d.pods, p.Name)
		}
		if old, found := d.uncertain[p.Name]; found && old != p.UID {
			// A replacement with a new UID settles the question: the member
			// was replaced as planned.
			delete(d.uncertain, p.Name)
		}
		// Any Pod observed in the slot (old or new UID) retires the
		// replacement-creation evidence: from here the ordinary observation
		// path owns the slot's accounting.
		delete(d.replacements, p.Name)
	}
	if len(d.pods) == 0 && len(d.uncertain) == 0 && len(d.replacements) == 0 {
		plannedGangDeletes.Delete(instanceKey(instance))
	}
}

// resolveGangDeletes settles DELETE requests whose outcome is unknown, before
// the restart budget can charge their loss. A live read of the Pod decides:
// still active means the request never applied and will be retried; missing,
// terminating or replaced confirms the planned loss. A read error leaves the
// request unsettled and surfaces as a reconcile error instead of a guess.
// A confirmed deletion runs the same baseline pruning as markWaveDeleteIssued,
// keyed to the original UID, so a legacy UID-less allowance cannot survive the
// loss and excuse a same-name replacement's first crash.
func (c *realControl) resolveGangDeletes(ctx context.Context, instance *workloadsv1alpha2.RoleInstance) error {
	d := gangDeletesFor(instance)
	if d == nil || len(d.uncertain) == 0 || c.apiReader == nil {
		return nil
	}
	for name, uid := range d.uncertain {
		pod := &v1.Pod{}
		err := c.apiReader.Get(ctx, client.ObjectKey{Namespace: instance.Namespace, Name: name}, pod)
		switch {
		case apierrors.IsNotFound(err):
			delete(d.uncertain, name)
			confirmGangDelete(instance, d, name, uid)
		case err != nil:
			return fmt.Errorf("resolve gang delete of pod %s: %w", name, err)
		case pod.UID == uid && pod.DeletionTimestamp == nil:
			// The request never applied; the retry on this pass re-issues it.
			delete(d.uncertain, name)
		default:
			// Terminating or already replaced: the issued request took effect.
			delete(d.uncertain, name)
			confirmGangDelete(instance, d, name, uid)
			if pod.UID != uid {
				d.replacements[name] = true
			}
		}
	}
	if len(d.pods) == 0 && len(d.uncertain) == 0 && len(d.replacements) == 0 {
		plannedGangDeletes.Delete(instanceKey(instance))
	}
	return nil
}

// confirmGangDelete records a settled ambiguous DELETE as a planned loss and
// applies the baseline pruning an accepted deletion would have done, keyed to
// the deleted incarnation's UID.
func confirmGangDelete(instance *workloadsv1alpha2.RoleInstance, d *gangDeletes, name string, uid types.UID) {
	d.pods[name] = uid
	if IsGangSchedulingEnabled(instance) {
		deleted := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid}}
		prunePodRestartBaselines(&instance.Status, deleted)
	}
}

func plannedGangLoss(instance *workloadsv1alpha2.RoleInstance, name string, uid types.UID) bool {
	d := gangDeletesFor(instance)
	return d != nil && d.pods[name] != "" && (uid == "" || d.pods[name] == uid)
}

// ClearRestarting removes the instance from the in-memory restarting caches.
func (c *realControl) ClearRestarting(instance *workloadsv1alpha2.RoleInstance) {
	// A Ready cache snapshot may still describe the deleted generation.
	if instance.DeletionTimestamp != nil || instance.UID == "" || gangDeletesFor(instance) == nil {
		plannedGangDeletes.Delete(instanceKey(instance))
	}
	restartingCache.Delete(instanceKey(instance))
	waveDeletesIssued.Delete(instanceKey(instance))
	waveDrainStallReported.Delete(instanceKey(instance))
}

// instanceKey returns a unique key for the instance used in the restarting cache.
func instanceKey(instance *workloadsv1alpha2.RoleInstance) string {
	return instance.Namespace + "/" + instance.Name
}

// IsGangSchedulingEnabled reports whether gang-scheduling constraints are active for the
// given RoleInstance. The annotation is derived from the parent RBG's gang-scheduling
// annotation during RoleInstanceSet reconciliation, or set directly via role.Annotations.
func IsGangSchedulingEnabled(instance *workloadsv1alpha2.RoleInstance) bool {
	return instance.Annotations[constants.RoleInstanceGangSchedulingAnnotationKey] == "true"
}

// NormalizeGangSlots corrects the local observation of owned Pods whose mutable
// component labels drifted: an owned Pod occupying a required name cannot be
// scaled in just because its component/ID labels are stale or malformed, and
// the restart budget must identify slots the same way the informer path does.
// The component and ordinal are recovered from the Pod name alone, and the
// complete name is re-validated before the recovered labels are trusted. The
// observed copy is label-corrected in place; nothing is written back.
func NormalizeGangSlots(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) {
	if !IsGangSchedulingEnabled(instance) {
		return
	}
	template := instance.GetRoleTemplateType()
	for i, pod := range pods {
		name, id := instanceutil.GetPodComponentName(pod), instanceutil.GetPodComponentID(pod)
		if id >= 0 && IsDesiredMember(instance, pod) && pod.Name == instanceutil.FormatComponentPodName(instance.Name, name, id, template) {
			continue
		}
		// Recover the ordinal from the name alone. Validate the complete
		// name, including the component, before trusting the suffix.
		index := instanceutil.GetPodComponentID(&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod.Name}})
		ordinal := index
		switch template {
		case constants.ComponentsTemplateType:
			// A removed component can still have a stale label pointing to
			// a retained slot. Recover even names outside the new topology.
			name = strings.TrimSuffix(strings.TrimPrefix(pod.Name, instance.Name+"-"), "-"+strconv.Itoa(int(index)))
		case constants.LeaderWorkerSetTemplateType:
			name = string(constants.LeaderComponentType)
			if index > 0 {
				name = string(constants.WorkerComponentType)
				ordinal--
			}
		case constants.PodTemplateTemplateType:
			if len(instance.Spec.Components) != 1 {
				continue
			}
			name, ordinal = instance.Spec.Components[0].Name, 0
		default:
			continue
		}
		if name == "" || ordinal < 0 || pod.Name != instanceutil.FormatComponentPodName(instance.Name, name, ordinal, template) {
			continue
		}
		observed := pod.DeepCopy()
		if observed.Labels == nil {
			observed.Labels = make(map[string]string)
		}
		observed.Labels[constants.ComponentNameLabelKey] = name
		observed.Labels[constants.ComponentIDLabelKey] = strconv.Itoa(int(ordinal))
		pods[i] = observed
	}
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
// excess pods remaining to delete.
func allDependentsDeleted(dependentNames []string, pendingDeletes map[string]int) bool {
	for _, name := range dependentNames {
		if pendingDeletes[name] > 0 {
			return false
		}
	}
	return true
}
