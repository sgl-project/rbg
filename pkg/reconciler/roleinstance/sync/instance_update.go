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
	"maps"
	"time"

	"github.com/openkruise/kruise/pkg/util/requeueduration"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instancecore "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/core"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

func (c *realControl) Update(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus, _, updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision, pods []*v1.Pod) (time.Duration, error) {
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

	waitUpdateComponentPods := make(map[string][]*v1.Pod)
	for i := range pods {
		// A pending grace for a revision the target has moved past must not be
		// applied by the ordinary Refresh below: it would write the abandoned
		// image into the spec before the target supersedes it. This reaches
		// Update when the gang drain barrier did not hold it (a dependency-gated
		// scale diff creates nothing, or a drain retarget write failed and the
		// held finalizer cleared before the retry). Retarget it exactly like
		// the drain does; the budget guard above keeps its priority.
		if hasSupersededGrace(instance, pods[i], updateRevision.Name) {
			delay, err := c.retargetSupersededGrace(ctx, instance, newStatus, updateRevision, revisions, pods[i])
			if err != nil {
				return requeueDuration.Get(), err
			}
			if delay > 0 {
				requeueDuration.Update(delay)
			}
			continue
		}
		if res := c.inplaceControl.Refresh(ctx, pods[i], coreControl.GetUpdateOptions()); res.RefreshErr != nil {
			logger.Error(res.RefreshErr, "Instance failed to update pod condition for inplace", "pod", pods[i].Name)
			return requeueDuration.Get(), res.RefreshErr
		} else if res.DelayDuration > 0 {
			requeueDuration.Update(res.DelayDuration)
		}
		if !instanceutil.EqualToRevisionHash("", pods[i], updateRevision.Name) {
			waitUpdateComponentPods[instanceutil.GetPodComponentName(pods[i])] = append(waitUpdateComponentPods[instanceutil.GetPodComponentName(pods[i])], pods[i])
		}
	}
	for componentName := range waitUpdateComponentPods {
		componentPods := waitUpdateComponentPods[componentName]
		for i := range componentPods {
			if duration, err := c.updatePod(ctx, instance, newStatus, updateRevision, revisions, componentPods[i]); err != nil {
				return requeueDuration.Get(), err
			} else if duration > 0 {
				requeueDuration.Update(duration)
			}
		}
	}
	return requeueDuration.Get(), nil
}

// A missing history entry cannot establish that the Pod can update in place.
func podRevision(pod *v1.Pod, revisions []*apps.ControllerRevision) *apps.ControllerRevision {
	for _, r := range revisions {
		if instanceutil.EqualToRevisionHash("", pod, r.Name) {
			return r
		}
	}
	return nil
}

func (c *realControl) updatePod(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	newStatus *workloadsv1alpha2.RoleInstanceStatus,
	updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision, pod *v1.Pod) (time.Duration, error) {
	logger := log.FromContext(ctx)
	oldRevision := podRevision(pod, revisions)
	if oldRevision == nil {
		if isGangSchedulingEnabled(instance) {
			return 0, fmt.Errorf("missing revision for gang member %s, retry group scaling", pod.Name)
		}
		logger.Info("No matching ControllerRevision found for pod, falling back to ReCreate",
			"pod", klog.KObj(pod),
			"revisionHash", pod.Labels[apps.ControllerRevisionHashLabelKey])
		c.recorder.Eventf(instance, v1.EventTypeWarning, "RevisionNotFound",
			"no matching revision found for pod %s, falling back to recreate", pod.Name)
		return 0, c.deletePodForUpdate(ctx, instance, newStatus, pod)
	}
	return c.updatePodWithRevision(ctx, instance, newStatus, updateRevision, pod, oldRevision)
}

// updatePodWithRevision applies the updateRevision to the pod, diffing from the
// given oldRevision. A gang-drain retarget passes an oldRevision synthesized
// from the pod's serving images rather than the revision its hash claims, so
// pending changes the target still requires are carried over.
func (c *realControl) updatePodWithRevision(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	newStatus *workloadsv1alpha2.RoleInstanceStatus,
	updateRevision *apps.ControllerRevision, pod *v1.Pod,
	oldRevision *apps.ControllerRevision) (time.Duration, error) {
	logger := log.FromContext(ctx)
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
	if isGangSchedulingEnabled(instance) {
		return 0, fmt.Errorf("in-place update declined for gang member %s, retry group scaling: %v", pod.Name, res.UpdateErr)
	}
	logger.Info("Instance can not update Pod in-place, so it will back off to ReCreate", "pod", klog.KObj(pod))
	return 0, c.deletePodForUpdate(ctx, instance, newStatus, pod)
}

// A replacement can reuse the observed Pod's name before DELETE reaches the API server.
func (c *realControl) deletePodForUpdate(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	newStatus *workloadsv1alpha2.RoleInstanceStatus, pod *v1.Pod) error {
	if err := c.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); err != nil && !apierrors.IsNotFound(err) {
		c.retireReplacedPodBaselines(ctx, instance, newStatus, pod, err)
		c.recorder.Eventf(instance, v1.EventTypeWarning, "FailedUpdatePodReCreate", "failed to delete pod %s for update: %v", pod.Name, err)
		return err
	}
	clearPodRestartBaselines(newStatus, pod)
	return nil
}

// A conflict alone cannot distinguish a replacement from a failed delete of
// the same Pod. Only retire UID-less entries from the original observation.
func (c *realControl) retireReplacedPodBaselines(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	status *workloadsv1alpha2.RoleInstanceStatus, pod *v1.Pod, err error) {
	if !apierrors.IsConflict(err) || c.apiReader == nil || pod.UID == "" || instance.UID == "" || !metav1.IsControlledBy(pod, instance) {
		return
	}
	observed := instance.Status.GetRestartContainerBaselines()[pod.Name]
	if len(observed) == 0 {
		return
	}
	live := &v1.Pod{}
	if err := c.apiReader.Get(ctx, client.ObjectKeyFromObject(pod), live); err != nil {
		log.FromContext(ctx).Error(err, "Could not verify Pod replacement", "pod", klog.KObj(pod))
		return
	}
	if live.UID == "" || live.UID == pod.UID || !metav1.IsControlledBy(live, instance) {
		return
	}
	baselines := maps.Clone(status.GetRestartContainerBaselines())
	entries := maps.Clone(baselines[pod.Name])
	for name, old := range observed {
		if current, ok := entries[name]; ok && old.PodUID == "" && current == old {
			delete(entries, name)
		}
	}
	if len(entries) < len(baselines[pod.Name]) {
		baselines[pod.Name] = entries
		status.SetRestartContainerBaselines(baselines)
	}
}

// A replacement Pod must not inherit the old Pod's image-change allowance,
// even when both Pods have a zero restart count.
func clearPodRestartBaselines(status *workloadsv1alpha2.RoleInstanceStatus, pod *v1.Pod) {
	baselines := maps.Clone(status.GetRestartContainerBaselines())
	if len(baselines[pod.Name]) == 0 {
		return
	}
	containers := maps.Clone(baselines[pod.Name])
	maps.DeleteFunc(containers, func(_ string, b workloadsv1alpha2.ContainerUpdateBaseline) bool {
		return b.PodUID == "" || b.PodUID == pod.UID
	})
	baselines[pod.Name] = containers
	status.SetRestartContainerBaselines(baselines)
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
