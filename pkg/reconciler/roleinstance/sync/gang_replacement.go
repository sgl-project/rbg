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
	"slices"
	"time"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

// Keep planned replacements separate from Restarting and its budget/backoff.
// Only the RI carries this intent. No Pod template or revision data changes.
const gangReplacementKey = "rbg.workloads.x-k8s.io/gang-replacement"

// GangReplacementMembers returns the old Pod identities selected for deletion.
func GangReplacementMembers(instance *workloadsv1alpha2.RoleInstance) (map[string]types.UID, error) {
	raw := instance.Annotations[gangReplacementKey]
	if raw == "" {
		return nil, nil
	}
	var members map[string]types.UID
	if err := json.Unmarshal([]byte(raw), &members); err != nil {
		return nil, fmt.Errorf("invalid gang replacement: %w", err)
	}
	return members, nil
}

func (c *realControl) writeGangReplacement(ctx context.Context, fresh *workloadsv1alpha2.RoleInstance, members map[string]types.UID) error {
	base := fresh.DeepCopy()
	if len(members) == 0 {
		delete(fresh.Annotations, gangReplacementKey)
	} else {
		data, err := json.Marshal(members)
		if err != nil {
			return err
		}
		fresh.Annotations[gangReplacementKey] = string(data)
	}
	return c.Patch(ctx, fresh, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (c *realControl) startGangReplacement(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod, revision string) error {
	fresh, err := c.readBudgetInstance(ctx, instance)
	if err != nil {
		return err
	}
	if fresh.DeletionTimestamp != nil || !isGangSchedulingEnabled(fresh) ||
		fresh.Annotations[gangReplacementKey] != instance.Annotations[gangReplacementKey] {
		return nil
	}
	// A new target can supersede a partial refill. resumeGangReplacement
	// already drained the previous UIDs, so preserve only its planned gaps.
	members, err := GangReplacementMembers(fresh)
	if err != nil {
		return err
	}
	if members == nil {
		members = make(map[string]types.UID, len(pods))
	}
	// Check all candidates at one resource version. A Pod may fail or
	// restart without changing UID between the informer read and this LIST.
	live, err := c.listBudgetPods(ctx, fresh)
	if err != nil {
		return err
	}
	if shouldRecreateInstance(fresh, live, fresh.Status.GetRestartContainerBaselines()) {
		_, err = c.reconcileRestartBudget(ctx, instance, revision)
		return err
	}
	current := make(map[string]types.UID, len(live))
	for _, pod := range live {
		if pod.DeletionTimestamp == nil {
			current[pod.Name] = pod.UID
		}
	}
	for _, pod := range pods {
		if pod.UID == "" || !metav1.IsControlledBy(pod, fresh) {
			return fmt.Errorf("cannot establish gang member identity for %s", pod.Name)
		}
		if current[pod.Name] != pod.UID {
			return nil
		}
		members[pod.Name] = pod.UID
	}
	// Wait for the RI informer to observe this write before the first DELETE.
	return c.writeGangReplacement(ctx, fresh, members)
}

// Keep observed identities across retries even if the replacement disappears.
// A newer selection for the same name must retain its own exemption.
func (c *realControl) retireGangMembers(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, retired map[string]types.UID) error {
	return retry.OnError(retry.DefaultBackoff, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsServiceUnavailable(err) ||
			apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsInternalError(err)
	}, func() error {
		fresh, err := c.readBudgetInstance(ctx, instance)
		if err != nil || fresh.DeletionTimestamp != nil {
			return err
		}
		members, err := GangReplacementMembers(fresh)
		if err != nil {
			return err
		}
		before := len(members)
		for name, uid := range retired {
			if members[name] == uid {
				delete(members, name)
			}
		}
		if len(members) == before {
			return nil
		}
		return c.writeGangReplacement(ctx, fresh, members)
	})
}

// The RI watch can report retirement before the Pod watch reports CREATE.
// Budgeted restarts already verify the trigger against live Pods. It returns
// the live API deletions and the trigger observations separately: a cached
// terminating or failed member may already be gone from LIST, and it must keep
// driving the restart decision without becoming a deletion target.
func (c *realControl) confirmGangRestart(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, cached []*v1.Pod) ([]*v1.Pod, []*v1.Pod, bool, error) {
	fresh, err := c.readBudgetInstance(ctx, instance)
	if err != nil || fresh.DeletionTimestamp != nil || fresh.Annotations[gangReplacementKey] != instance.Annotations[gangReplacementKey] {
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
	planned, err := GangReplacementMembers(fresh)
	if err != nil {
		return nil, nil, false, err
	}
	present := make(map[string]bool, len(live))
	for _, p := range live {
		present[p.Name] = true
	}
	observed := slices.Clone(live)
	for _, p := range cached {
		if present[p.Name] || p.UID == "" || planned[p.Name] != "" || !metav1.IsControlledBy(p, fresh) {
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

// resumeGangReplacement runs before failure detection. Once the old UIDs
// drain, ordinary topology scaling fills the gaps. Retire each missing-slot
// exemption as soon as its replacement is observed.
func (c *realControl) resumeGangReplacement(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, active, inactive []*v1.Pod) (bool, error) {
	fresh, err := c.readBudgetInstance(ctx, instance)
	if err != nil {
		return true, err
	}
	if fresh.DeletionTimestamp != nil || fresh.Annotations[gangReplacementKey] != instance.Annotations[gangReplacementKey] {
		return true, nil
	}
	members, err := GangReplacementMembers(fresh)
	if err != nil {
		return true, err
	}
	// A different cached UID may predate the selected Pod.
	observed := make(map[string]types.UID, len(active)+len(inactive))
	for _, p := range slices.Concat(active, inactive) {
		observed[p.Name] = p.UID
	}
	remaining := make(map[string]types.UID)
	for _, component := range instance.Spec.Components {
		if component.Size == nil {
			continue
		}
		for i := int32(0); i < *component.Size; i++ {
			name := instanceutil.FormatComponentPodName(instance.Name, component.Name, i, instance.GetRoleTemplateType())
			if uid := members[name]; uid != "" {
				remaining[name] = uid
			}
		}
	}
	// Delete all selected UIDs, but only desired slots gate creation.
	if draining, err := c.drainGangMembers(ctx, fresh, members, observed, remaining); draining || err != nil {
		return true, err
	}
	if len(remaining) != len(members) || len(members) == 0 {
		return true, c.writeGangReplacement(ctx, fresh, remaining)
	}
	return false, nil
}

func gangWaveStarted(instance, fresh *workloadsv1alpha2.RoleInstance) bool {
	_, tracked := restartingCache.Load(instanceKey(instance))
	return tracked || isInstanceRestarting(instance) || (fresh != nil && isInstanceRestarting(fresh))
}

// InPlaceIfPossible also replaces the whole gang when an update cannot
// run in place. Ordinary in-place scaling retains its existing behavior.
func requiresGangDrain(instance *workloadsv1alpha2.RoleInstance) bool {
	return isGangSchedulingEnabled(instance) || instance.Spec.GetUpdatePolicy().RecreatesPods() || instance.Annotations[gangReplacementKey] != ""
}

func (c *realControl) waitBeforeGangCreate(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision,
	active, inactive []*v1.Pod) (bool, time.Duration, error) {
	// In-place updates can also fall back to a gang replacement.
	if instance.Annotations[gangReplacementKey] == "" {
		fresh, err := c.readBudgetInstance(ctx, instance)
		if err != nil || fresh.DeletionTimestamp != nil || fresh.Annotations[gangReplacementKey] != "" {
			return waitForGang(instance, "Waiting for gang replacement plan cache", err)
		}
	}
	// A reused RI still owns the draining Pods. On rollback even a Pod
	// at the target revision may be draining.
	if requiresGangDrain(instance) {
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
	if observed, err := c.gangMembersObserved(ctx, instance, slices.Concat(active, inactive)); err != nil || !observed {
		return waitForGang(instance, "Waiting for gang members in Pod cache", err)
	}
	return false, 0, nil
}

// A live restart decision or a rollback can precede the Pod ADD. Even
// after retirement of the last exemption, an unseen sibling can still
// be draining or require replacement at a different revision.
func (c *realControl) gangMembersObserved(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) (bool, error) {
	live, err := c.listBudgetPods(ctx, instance)
	if err != nil {
		return false, err
	}
	// A replacement can also disappear or fail before its watch event.
	// Do not fill another planned slot while a new failure is hidden.
	if instance.Annotations[gangReplacementKey] != "" {
		baselines := instance.Status.GetRestartContainerBaselines()
		if shouldRecreateInstance(instance, live, baselines) && !shouldRecreateInstance(instance, pods, baselines) {
			return false, nil
		}
	}
	observed := make(map[string]*v1.Pod, len(pods))
	for _, pod := range pods {
		observed[pod.Name] = pod
	}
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
		if requiresGangDrain(instance) && pod.DeletionTimestamp != nil && cached.DeletionTimestamp == nil {
			return false, nil
		}
	}
	return true, nil
}

func (c *realControl) drainGangMembers(ctx context.Context, fresh *workloadsv1alpha2.RoleInstance, members, observed, desired map[string]types.UID) (bool, error) {
	var pending []*v1.Pod
	var readErr error
	retired := make(map[string]types.UID)
	draining := false
	for name, uid := range members {
		if uid == "" {
			return true, fmt.Errorf("empty UID for gang member %s", name)
		}
		pod := &v1.Pod{}
		err := c.apiReader.Get(ctx, client.ObjectKey{Namespace: fresh.Namespace, Name: name}, pod)
		if err != nil && !apierrors.IsNotFound(err) {
			readErr = errors.Join(readErr, err)
			continue
		}
		// Wait for stale informer entries too, so neither restart detection
		// nor a second replacement decision can act on the retired UID.
		if desired[name] == uid && observed[name] == uid {
			draining = true
		}
		if err != nil || pod.UID != uid {
			if err == nil && pod.UID != "" && metav1.IsControlledBy(pod, fresh) {
				retired[name] = uid
			}
			continue
		}
		if !metav1.IsControlledBy(pod, fresh) {
			readErr = errors.Join(readErr, fmt.Errorf("gang member %s changed owner", name))
			continue
		}
		if desired[name] == uid {
			draining = true
		}
		if pod.DeletionTimestamp == nil {
			pending = append(pending, pod)
		}
	}
	if len(retired) > 0 {
		draining = true
		if err := c.retireGangMembers(ctx, fresh, retired); err != nil {
			return true, errors.Join(readErr, err)
		}
	}
	if readErr != nil {
		return true, readErr
	}
	if len(pending) > 0 {
		// Rebuild the in-memory bindings from live members after a restart.
		RecordNodeBindings(c.bindings, fresh, pending)
		_, err := c.deletePods(ctx, fresh, pending)
		return true, err
	}
	return draining, nil
}
