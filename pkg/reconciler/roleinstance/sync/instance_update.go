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
	"fmt"
	"slices"
	"time"

	"github.com/openkruise/kruise/pkg/util/requeueduration"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	componentdiscovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	instancecore "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/core"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

func (c *realControl) Update(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus, _, updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision, pods []*v1.Pod, inactivePods []*v1.Pod) (time.Duration, error) {
	// Guard direct Update calls as well as the normal Scale -> Update path.
	if blocked, err := c.reconcileRestartBudgetOnce(ctx, instance, selectedControllerRevision(updateRevision)); blocked || err != nil {
		if err != nil {
			return 0, err
		}
		return RestartBudgetRequeueAfter, nil
	}
	logger := log.FromContext(ctx)
	requeueDuration := requeueduration.Duration{}
	coreControl := instancecore.NewForUpdate(instance, updateRevision.Name)

	if gangWaitingForSlot(instance, inactivePods) {
		logger.V(2).Info("Waiting for gang slots while refreshing active members")
		requeueDuration.Update(DeletionGateRequeueAfter)
	}
	var outdated []*v1.Pod
	for _, pod := range pods {
		if res := c.inplaceControl.Refresh(ctx, pod, coreControl.GetUpdateOptions()); res.RefreshErr != nil {
			logger.Error(res.RefreshErr, "Instance failed to update pod condition for inplace", "pod", pod.Name)
			return requeueDuration.Get(), res.RefreshErr
		} else if res.DelayDuration > 0 {
			requeueDuration.Update(res.DelayDuration)
		}
		if !instanceutil.EqualToRevisionHash("", pod, updateRevision.Name) {
			outdated = append(outdated, pod)
		}
	}
	for _, pod := range inactivePods {
		if pod.DeletionTimestamp != nil && !instanceutil.EqualToRevisionHash("", pod, updateRevision.Name) {
			dropInPlaceUpdateBaseline(newStatus, pod.Name)
		}
	}
	gates, err := replacementGates(instance)
	if err != nil {
		return 0, err
	}
	var occupied sets.Set[string]
	if len(gates) != 0 {
		occupied = outdatedComponents(instance, updateRevision, pods, inactivePods)
		for _, p := range inactivePods {
			if failedReplacementBlocked(instance, updateRevision, p, gates, occupied) {
				requeueDuration.Update(DeletionGateRequeueAfter)
				break
			}
		}
	}
	for _, pod := range outdated {
		blocked := slices.ContainsFunc(gates[instanceutil.GetPodComponentName(pod)], occupied.Has)
		duration, err := c.updatePod(ctx, instance, newStatus, updateRevision, revisions, blocked, pod)
		if err != nil {
			return requeueDuration.Get(), err
		}
		if duration > 0 {
			requeueDuration.Update(duration)
		}
	}
	return requeueDuration.Get(), nil
}

func (c *realControl) updatePod(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	newStatus *workloadsv1alpha2.RoleInstanceStatus,
	updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision,
	blocked bool, pod *v1.Pod) (time.Duration, error) {
	var oldRevision *apps.ControllerRevision
	for _, r := range revisions {
		if instanceutil.EqualToRevisionHash("", pod, r.Name) {
			oldRevision = r
			break
		}
	}
	if oldRevision == nil {
		return c.deletePodForUpdateWhenGatesReleased(ctx, instance, newStatus, pod, blocked, true)
	}
	coreControl := instancecore.New(instance)
	opts := coreControl.GetUpdateOptions()
	res := c.inplaceControl.Update(ctx, pod, oldRevision, updateRevision, opts)
	if res.InPlaceUpdate {
		if res.UpdateErr == nil {
			c.recorder.Eventf(instance, v1.EventTypeNormal, "SuccessfulUpdatePodInPlace", "successfully update pod %s in-place", pod.Name)
			instanceutil.ResourceVersionExpectations.Expect(&metav1.ObjectMeta{UID: pod.UID, ResourceVersion: res.NewResourceVersion})
			// Record pre-update RestartCount baselines only for containers that were
			// actually in-place updated (image changed). Non-updated containers should
			// not be protected — their restarts indicate real crashes.
			updatedContainers := c.inplaceControl.GetUpdatedContainerNames(ctx, pod, oldRevision, updateRevision, opts)
			if len(updatedContainers) == 0 {
				klog.Warningf("GetUpdatedContainerNames returned empty for pod %s/%s; baselines will not be recorded", pod.Namespace, pod.Name)
			}
			recordInPlaceUpdateBaselines(pod, newStatus, updatedContainers)
			return res.DelayDuration, nil
		}
		c.recorder.Eventf(instance, v1.EventTypeWarning, "FailedUpdatePodInPlace", "failed to update pod %s in-place: %v", pod.Name, res.UpdateErr)
		return res.DelayDuration, res.UpdateErr
	}
	return c.deletePodForUpdateWhenGatesReleased(ctx, instance, newStatus, pod, blocked, false)
}

// deletePodForUpdateWhenGatesReleased defers fallback deletion until dependents disappear.
func (c *realControl) deletePodForUpdateWhenGatesReleased(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	newStatus *workloadsv1alpha2.RoleInstanceStatus, pod *v1.Pod,
	blocked, missingRevision bool) (time.Duration, error) {
	componentName := instanceutil.GetPodComponentName(pod)
	if blocked {
		log.FromContext(ctx).V(2).Info("Deferring Pod recreation until its component deletion gates are released",
			"pod", klog.KObj(pod), "component", componentName)
		// The gate Pod's own deletion event normally re-triggers the reconcile,
		// but a Pod stuck terminating would never fire one; requeue instead.
		return DeletionGateRequeueAfter, nil
	}
	// Emit fallback events only on a deletion attempt, never on gate retries.
	if missingRevision {
		log.FromContext(ctx).Info("No matching ControllerRevision found for pod, falling back to ReCreate",
			"pod", klog.KObj(pod), "revisionHash", pod.Labels[apps.ControllerRevisionHashLabelKey])
		c.recorder.Eventf(instance, v1.EventTypeWarning, "RevisionNotFound",
			"no matching revision found for pod %s, falling back to recreate", pod.Name)
	} else {
		log.FromContext(ctx).Info("Cannot update Pod in place, falling back to ReCreate", "pod", klog.KObj(pod))
	}
	return 0, c.deletePodForUpdate(ctx, instance, newStatus, pod)
}

// deletePodForUpdate removes one member Pod so it is recreated from the
// current instance spec. The delete is addressed by the observed Pod UID: a
// same-name replacement created by a concurrent reconcile must never be
// removed, and an already-deleted incarnation counts as handled. The baseline
// of the old incarnation is dropped only once the delete is accepted (or the
// Pod is already gone): a failed delete must leave the still-running Pod's
// baseline intact.
func (c *realControl) deletePodForUpdate(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus, pod *v1.Pod) error {
	opts := &client.DeleteOptions{}
	if pod.UID != "" {
		uid := pod.UID
		opts.Preconditions = &metav1.Preconditions{UID: &uid}
	}
	if err := c.Delete(ctx, pod, opts); err != nil {
		if apierrors.IsNotFound(err) {
			// The old incarnation is already gone; a replacement is a new
			// incarnation and must not inherit the old baseline.
			dropInPlaceUpdateBaseline(newStatus, pod.Name)
			return nil
		}
		c.recorder.Eventf(instance, v1.EventTypeWarning, "FailedUpdatePodReCreate",
			"failed to delete pod %s for update: %v", pod.Name, err)
		return err
	}
	// The delete was accepted, so the Pod is being replaced by a new
	// incarnation: an old in-place baseline would otherwise grant the new Pod
	// one spurious "expected" restart allowance.
	dropInPlaceUpdateBaseline(newStatus, pod.Name)
	c.recorder.Eventf(instance, v1.EventTypeNormal, "SuccessfulDeletePodForUpdate",
		"accepted deletion of pod %s for the update revision", pod.Name)
	return nil
}

// dropInPlaceUpdateBaseline removes the per-pod in-place update baseline from
// the status under construction. Deleting from a nil map is a no-op.
func dropInPlaceUpdateBaseline(newStatus *workloadsv1alpha2.RoleInstanceStatus, podName string) {
	if newStatus == nil {
		return
	}
	// RestartContainerBaselines is authoritative when populated and the legacy
	// mirror is dual-written alongside it; clear both so a replacement cannot
	// inherit either form of the old incarnation's baseline.
	delete(newStatus.RestartContainerBaselines, podName)
	delete(newStatus.InPlaceUpdateContainerBaselines, podName)
}

// A deletion is gated by the observed wave, not by the order in which
// DELETEs were issued. Terminating members hold their slots until gone.
func outdatedComponents(instance *workloadsv1alpha2.RoleInstance, target *apps.ControllerRevision, pods, inactive []*v1.Pod) sets.Set[string] {
	occupied := sets.New[string]()
	add := func(p *v1.Pod) {
		if IsDesiredMember(instance, p) && !instanceutil.EqualToRevisionHash("", p, target.Name) {
			occupied.Insert(instanceutil.GetPodComponentName(p))
		}
	}
	for _, p := range pods {
		add(p)
	}
	for _, p := range inactive {
		if p.DeletionTimestamp != nil || p.Status.Phase == v1.PodFailed {
			add(p)
		}
	}
	return occupied
}

func replacementGates(instance *workloadsv1alpha2.RoleInstance) (map[string][]string, error) {
	start, deletion, err := componentdiscovery.ParseAllComponentDependencies(instance.Spec.Components)
	if err != nil {
		return nil, fmt.Errorf("failed to parse component dependencies for update: %w", err)
	}
	if !componentdiscovery.HasAnyDependency(instance.Spec.Components) {
		return nil, nil
	}
	gates := componentdiscovery.BuildDeletionGates(start, deletion)
	if isGangSchedulingEnabled(instance) || componentdiscovery.DetectCycle(start) || componentdiscovery.DetectCycle(gates) {
		return nil, nil
	}
	return gates, nil
}

// recordInPlaceUpdateBaselines records the pre-update RestartCount and ImageID
// for containers that were actually in-place updated (image changed) and
// dual-writes both RestartContainerBaselines and the legacy
// InPlaceUpdateContainerBaselines. Only updated containers are recorded so that
// crashes in non-updated containers are still correctly detected. Baselines are
// merged into existing entries to preserve baselines from prior updates of
// different containers (sequential update support).
func recordInPlaceUpdateBaselines(pod *v1.Pod, newStatus *workloadsv1alpha2.RoleInstanceStatus, updatedContainers []string) {
	if len(updatedContainers) == 0 {
		return
	}
	baselines := make(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline)
	for podName, containers := range newStatus.GetRestartContainerBaselines() {
		cCopy := make(map[string]workloadsv1alpha2.ContainerUpdateBaseline, len(containers))
		for cName, b := range containers {
			cCopy[cName] = b
		}
		baselines[podName] = cCopy
	}
	updatedSet := make(map[string]bool, len(updatedContainers))
	for _, name := range updatedContainers {
		updatedSet[name] = true
	}
	// Merge into existing baselines instead of overwriting — preserves
	// baselines from prior in-place updates of different containers.
	existing := baselines[pod.Name]
	if existing == nil {
		existing = make(map[string]workloadsv1alpha2.ContainerUpdateBaseline, len(updatedContainers))
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if updatedSet[cs.Name] {
			existing[cs.Name] = workloadsv1alpha2.ContainerUpdateBaseline{
				RestartCount: cs.RestartCount,
				ImageID:      cs.ImageID,
				PodUID:       pod.UID,
			}
		}
	}
	if len(existing) > 0 {
		baselines[pod.Name] = existing
	}
	newStatus.SetRestartContainerBaselines(baselines)
}
