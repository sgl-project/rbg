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
	"slices"
	"time"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// HasPendingGangDelete reports whether the Pod is marked for deletion as part
// of a committed whole-gang replacement.
func HasPendingGangDelete(pod *v1.Pod) bool {
	return pod != nil && pod.Labels[constants.PodGangDeleteLabelKey] == constants.PodGangDeleteLabelValue
}

// listGangPods returns the live owned Pods when an API reader is available,
// falling back to the supplied snapshots in unit tests without one.
func (c *realControl) listGangPods(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, fallback ...[]*v1.Pod) ([]*v1.Pod, error) {
	if c.apiReader != nil {
		return c.listBudgetPods(ctx, instance)
	}
	var pods []*v1.Pod
	for _, snapshot := range fallback {
		pods = append(pods, snapshot...)
	}
	return pods, nil
}

// desiredGangPods returns the owned desired members of the current topology.
func desiredGangPods(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) []*v1.Pod {
	result := make([]*v1.Pod, 0, len(pods))
	for _, pod := range pods {
		if !metav1.IsControlledBy(pod, instance) || !IsDesiredMember(instance, pod) {
			continue
		}
		result = append(result, pod)
	}
	return result
}

// markPendingGangDelete adds the pending-delete label to one Pod. The Pod is
// re-read so the label lands on the live object under an optimistic lock.
func (c *realControl) markPendingGangDelete(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pod *v1.Pod) error {
	if HasPendingGangDelete(pod) {
		return nil
	}
	reader := client.Reader(c.Client)
	if c.apiReader != nil {
		reader = c.apiReader
	}
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		fresh := &v1.Pod{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(pod), fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		if fresh.UID != pod.UID || !metav1.IsControlledBy(fresh, instance) || HasPendingGangDelete(fresh) {
			return nil
		}
		base := fresh.DeepCopy()
		if fresh.Labels == nil {
			fresh.Labels = map[string]string{}
		}
		fresh.Labels[constants.PodGangDeleteLabelKey] = constants.PodGangDeleteLabelValue
		return c.Patch(ctx, fresh, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// startGangReplacement commits a whole-gang replacement for the current
// update: every owned desired Pod is marked with the pending-delete label
// before any deletion. The label is the durable record of the decision; a
// later reconcile drains every marked Pod before creating replacements.
func (c *realControl) startGangReplacement(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, active, inactive []*v1.Pod) error {
	live, err := c.listGangPods(ctx, instance, active, inactive)
	if err != nil {
		return err
	}
	for _, pod := range desiredGangPods(instance, live) {
		if err := c.markPendingGangDelete(ctx, instance, pod); err != nil {
			return err
		}
	}
	return nil
}

// reconcileGangDeletion drives the delete phase of a committed gang
// replacement. While any owned desired Pod carries the pending-delete label
// the instance is in its delete phase: every remaining desired Pod is marked
// and deleted, and creation is held until the live list shows no desired Pods
// left. Once the labels are gone, ordinary topology scaling recreates the
// whole group at the target revision.
func (c *realControl) reconcileGangDeletion(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, active, inactive []*v1.Pod) (bool, error) {
	live, err := c.listGangPods(ctx, instance, active, inactive)
	if err != nil {
		return true, err
	}
	desired := desiredGangPods(instance, live)
	deleting := false
	for _, pod := range desired {
		if HasPendingGangDelete(pod) {
			deleting = true
			break
		}
	}
	if !deleting {
		return false, nil
	}
	var pending []*v1.Pod
	for _, pod := range desired {
		if err := c.markPendingGangDelete(ctx, instance, pod); err != nil {
			return true, err
		}
		if pod.DeletionTimestamp == nil {
			pending = append(pending, pod)
		}
	}
	if len(pending) > 0 {
		// Rebuild the in-memory bindings from live members after a restart.
		RecordNodeBindings(c.bindings, instance, pending)
		if _, err := c.deletePods(ctx, instance, pending); err != nil {
			return true, err
		}
	}
	return true, nil
}

// The RI watch can report retirement before the Pod watch reports CREATE.
// Budgeted restarts already verify the trigger against live Pods. It returns
// the live API deletions and the trigger observations separately: a cached
// terminating or failed member may already be gone from LIST, and it must keep
// driving the restart decision without becoming a deletion target.
func (c *realControl) confirmGangRestart(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, cached []*v1.Pod) ([]*v1.Pod, []*v1.Pod, bool, error) {
	fresh, err := c.readBudgetInstance(ctx, instance)
	if err != nil || fresh.DeletionTimestamp != nil {
		return nil, nil, false, err
	}
	live, err := c.listBudgetPods(ctx, fresh)
	if err != nil {
		return nil, nil, false, err
	}
	// A terminating member can vanish between the watch and LIST. Before
	// first Ready an observed deletion is a trigger even when a gap alone
	// is not. The same holds for a cached Failed member gone from LIST: the
	// informer may never have shown a deletion timestamp. Never revive a
	// planned deletion or supersede a live successor.
	present := make(map[string]bool, len(live))
	for _, p := range live {
		present[p.Name] = true
	}
	observed := slices.Clone(live)
	for _, p := range cached {
		if present[p.Name] || p.UID == "" || HasPendingGangDelete(p) || !metav1.IsControlledBy(p, fresh) {
			continue
		}
		if p.DeletionTimestamp != nil || p.Status.Phase == v1.PodFailed {
			observed = append(observed, p)
		}
	}
	return live, observed, shouldRecreateInstance(fresh, observed, fresh.Status.GetRestartContainerBaselines()), nil
}

func waitForGang(instance *workloadsv1alpha2.RoleInstance, reason string, err error) (bool, time.Duration, error) {
	klog.V(4).InfoS(reason, "roleInstance", klog.KObj(instance), "requeueAfter", restartWaveDrainRequeueAfter)
	return true, restartWaveDrainRequeueAfter, err
}

func gangWaveStarted(instance, fresh *workloadsv1alpha2.RoleInstance) bool {
	_, tracked := restartingCache.Load(instanceKey(instance))
	return tracked || isInstanceRestarting(instance) || (fresh != nil && isInstanceRestarting(fresh))
}

// requiresGangDrain reports whether creation must wait for a terminating desired
// member: a RecreatePod update or a committed gang replacement (pending-delete
// mark) replaces the whole group together. Ordinary in-place updates do not.
func requiresGangDrain(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) bool {
	if isGangSchedulingEnabled(instance) || instance.Spec.GetUpdatePolicy().RecreatesPods() {
		return true
	}
	for _, pod := range pods {
		if HasPendingGangDelete(pod) {
			return true
		}
	}
	return false
}

func (c *realControl) waitBeforeGangCreate(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision,
	active, inactive []*v1.Pod) (bool, time.Duration, error) {
	allPods := slices.Concat(active, inactive)
	// A reused RI still owns the draining Pods. On rollback even a Pod
	// at the target revision may be draining.
	if requiresGangDrain(instance, allPods) {
		for _, pod := range inactive {
			if pod.DeletionTimestamp != nil && IsDesiredMember(instance, pod) {
				delay := restartWaveDrainRequeueAfter
				if isGangSchedulingEnabled(instance) {
					var err error
					delay, err = c.refreshDuringGangDrain(ctx, instance, updateRevision, revisions, active)
					if err != nil {
						return true, 0, err
					}
				}
				klog.V(4).InfoS("Waiting for terminating gang member before creating Pods",
					"roleInstance", klog.KObj(instance), "pod", klog.KObj(pod), "requeueAfter", delay)
				return false, delay, nil
			}
		}
	}
	if observed, err := c.gangMembersObserved(ctx, instance, allPods); err != nil || !observed {
		return waitForGang(instance, "Waiting for gang members in Pod cache", err)
	}
	return false, 0, nil
}

// A live restart decision or a rollback can precede the Pod ADD. An unseen
// sibling can still be draining or require replacement at a different revision.
func (c *realControl) gangMembersObserved(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) (bool, error) {
	live, err := c.listBudgetPods(ctx, instance)
	if err != nil {
		return false, err
	}
	observed := make(map[string]*v1.Pod, len(pods))
	for _, pod := range pods {
		observed[pod.Name] = pod
	}
	drainRequired := requiresGangDrain(instance, pods)
	for _, pod := range live {
		if !IsDesiredMember(instance, pod) {
			continue
		}
		cached := observed[pod.Name]
		if cached == nil || cached.UID != pod.UID {
			return false, nil
		}
		// The ADD can be visible before the deletion timestamp. Wait for
		// the inactive Pod guard to take over on the next watch event.
		if drainRequired && pod.DeletionTimestamp != nil && cached.DeletionTimestamp == nil {
			return false, nil
		}
	}
	return true, nil
}
