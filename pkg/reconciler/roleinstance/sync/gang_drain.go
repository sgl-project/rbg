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
	"strings"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instancecore "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/core"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

// Only ordered drains need durable intent. The triggering Pod can be the
// first to disappear, leaving only target-revision siblings after restart.
// Record immutable UIDs so a replacement cannot inherit a deletion request.
const gangDrainAnnotation = constants.RBGPrefix + "gang-drain-uids"

func gangWaitingForSlot(instance *workloadsv1alpha2.RoleInstance, inactive []*v1.Pod) bool {
	return isGangSchedulingEnabled(instance) && slices.ContainsFunc(inactive, func(p *v1.Pod) bool {
		return p.DeletionTimestamp != nil && IsDesiredMember(instance, p)
	})
}

func (c *realControl) needsReplacement(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	pod *v1.Pod, target *apps.ControllerRevision, revisions []*apps.ControllerRevision) bool {
	if instanceutil.EqualToRevisionHash("", pod, target.Name) {
		return false
	}
	for _, rev := range revisions {
		if instanceutil.EqualToRevisionHash("", pod, rev.Name) {
			opts := instancecore.New(instance).GetUpdateOptions()
			if isGangSchedulingEnabled(instance) {
				return !c.inplaceControl.CanUpdateInPlace(ctx, rev, target, opts)
			}
			return !c.inplaceControl.CanUpdateComponentInPlace(ctx, instanceutil.GetPodComponentName(pod), rev, target, opts)
		}
	}
	return true
}

func (c *realControl) gangBatchRecreateDiff(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	target *apps.ControllerRevision, revisions []*apps.ControllerRevision, pods, inactive []*v1.Pod,
	gates map[string][]string) (*expectationDiff, error) {
	marker := instance.Annotations[gangDrainAnnotation]
	if !isGangSchedulingEnabled(instance) {
		c.ClearGangBatchEvents(instance)
		if marker != "" {
			return c.patchGangDrain(ctx, instance, "")
		}
		return nil, nil
	}
	members := slices.Concat(pods, inactive)
	if marker != "" {
		uids := sets.New(strings.Split(marker, ",")...)
		remaining := slices.DeleteFunc(members, func(p *v1.Pod) bool { return !uids.Has(string(p.UID)) })
		if len(remaining) == 0 {
			c.ClearGangBatchEvents(instance)
			return c.patchGangDrain(ctx, instance, "")
		}
		return orderedGangDeletes(instance, remaining, gates), nil
	}

	// A failed trigger still owns a partially deleted batch. A failed
	// target-revision Pod alone does not turn crash recovery into a rollout.
	candidates := slices.Concat(pods, collectFailedPodDeletions(inactive))
	for i, pod := range candidates {
		if !c.needsReplacement(ctx, instance, pod, target, revisions) {
			continue
		}
		if gates != nil {
			ids := make([]string, 0, len(members))
			for _, member := range members {
				if member.UID == "" {
					return nil, fmt.Errorf("cannot record gang drain without UID for pod %s", member.Name)
				}
				ids = append(ids, string(member.UID))
			}
			diff, err := c.patchGangDrain(ctx, instance, strings.Join(ids, ","))
			if err != nil {
				return nil, err
			}
			c.emitGangBatchEventOnce(instance, target, "pod %s requires ordered gang replacement", pod.Name)
			return diff, nil
		}
		c.emitGangBatchEventOnce(instance, target, "pod %s requires gang replacement", pod.Name)
		return gangDeletionBatch(candidates, i), nil
	}
	if !gangWaitingForSlot(instance, inactive) {
		c.ClearGangBatchEvents(instance)
	}
	return nil, nil
}

// Wait for the informer to observe each marker transition before deleting
// or creating Pods. An optimistic conflict leaves the whole batch untouched.
func (c *realControl) patchGangDrain(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, value string) (*expectationDiff, error) {
	next := instance.DeepCopy()
	if value == "" {
		delete(next.Annotations, gangDrainAnnotation)
	} else {
		next.Annotations[gangDrainAnnotation] = value
	}
	if err := c.Patch(ctx, next, client.MergeFromWithOptions(instance, client.MergeFromWithOptimisticLock{})); err != nil {
		return nil, fmt.Errorf("record gang drain for %s: %w", instance.Name, err)
	}
	klog.V(2).InfoS("Waiting for gang drain metadata observation", "instance", klog.KObj(instance))
	return &expectationDiff{requeueAfter: DeletionGateRequeueAfter}, nil
}

func orderedGangDeletes(instance *workloadsv1alpha2.RoleInstance, remaining []*v1.Pod, gates map[string][]string) *expectationDiff {
	occupied := sets.New[string]()
	for _, pod := range remaining {
		occupied.Insert(instanceutil.GetPodComponentName(pod))
	}
	diff := &expectationDiff{}
	for _, pod := range remaining {
		if pod.DeletionTimestamp != nil || slices.ContainsFunc(gates[instanceutil.GetPodComponentName(pod)], occupied.Has) {
			continue
		}
		diff.toDeletePod = append(diff.toDeletePod, pod)
	}
	if len(diff.toDeletePod) == 0 {
		klog.V(2).InfoS("Waiting for ordered gang deletion", "instance", klog.KObj(instance))
		diff.requeueAfter = DeletionGateRequeueAfter
	}
	return diff
}
