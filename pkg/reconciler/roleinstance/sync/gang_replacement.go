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
	"maps"
	"slices"
	"time"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instancecore "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/core"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

// errGangReplacementStaleGeneration signals that the API server holds a newer
// RoleInstance generation than the cached copy this reconcile computed its
// revisions from. The spec watch supplies fresh intent; acting now could commit
// or complete a plan against an obsolete target revision.
var errGangReplacementStaleGeneration = errors.New("RoleInstance generation changed while reconciling gang replacement")

// GangReplacementPlan returns the committed whole-gang replacement plan.
func GangReplacementPlan(instance *workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.GangReplacementStatus {
	if instance == nil {
		return nil
	}
	return instance.Status.GangReplacement
}

// readGangInstance reads the current RoleInstance from the API server so plan
// updates never rely on a stale informer snapshot. It falls back to the given
// object in unit tests without an API reader.
func (c *realControl) readGangInstance(ctx context.Context, instance *workloadsv1alpha2.RoleInstance) (*workloadsv1alpha2.RoleInstance, error) {
	if c.apiReader == nil {
		return instance.DeepCopy(), nil
	}
	fresh := &workloadsv1alpha2.RoleInstance{}
	if err := c.apiReader.Get(ctx, client.ObjectKeyFromObject(instance), fresh); err != nil {
		return nil, err
	}
	if fresh.UID != instance.UID {
		return nil, fmt.Errorf("RoleInstance identity changed during gang replacement")
	}
	return fresh, nil
}

// liveGangInstance returns the current RoleInstance for gang plan decisions,
// reusing a fresh observation from the restart budget lifecycle when one was
// already read for this reconcile.
func (c *realControl) liveGangInstance(ctx context.Context, instance *workloadsv1alpha2.RoleInstance) (*workloadsv1alpha2.RoleInstance, error) {
	if observation := budgetObservationFrom(ctx); observation != nil && observation.checked &&
		observation.uid == instance.UID && observation.generation == instance.Generation &&
		observation.fresh != nil {
		return observation.fresh, nil
	}
	return c.readGangInstance(ctx, instance)
}

// liveGangPods returns the live owned Pods when an API reader is available,
// falling back to the supplied snapshots in unit tests without one.
func (c *realControl) liveGangPods(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, fallback ...[]*v1.Pod) ([]*v1.Pod, error) {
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

func cloneGangPlan(plan *workloadsv1alpha2.GangReplacementStatus) *workloadsv1alpha2.GangReplacementStatus {
	if plan == nil {
		return nil
	}
	return plan.DeepCopy()
}

func gangPlanEqual(a, b *workloadsv1alpha2.GangReplacementStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Phase == b.Phase && maps.Equal(a.Members, b.Members)
}

func (c *realControl) writeGangReplacement(ctx context.Context, fresh *workloadsv1alpha2.RoleInstance, plan *workloadsv1alpha2.GangReplacementStatus) error {
	base := fresh.DeepCopy()
	fresh.Status.GangReplacement = plan
	return c.Status().Patch(ctx, fresh, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// updateGangReplacement mutates the committed plan under an optimistic status
// lock. Returning nil from mutate clears the plan. The resulting plan is also
// mirrored onto the in-memory instance copy so downstream sync and status
// decisions observe the same authoritative state.
func (c *realControl) updateGangReplacement(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	mutate func(*workloadsv1alpha2.GangReplacementStatus) *workloadsv1alpha2.GangReplacementStatus) (*workloadsv1alpha2.GangReplacementStatus, error) {
	var result *workloadsv1alpha2.GangReplacementStatus
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		fresh, err := c.readGangInstance(ctx, instance)
		if err != nil {
			return err
		}
		if fresh.DeletionTimestamp != nil {
			result = nil
			return nil
		}
		if fresh.Generation != instance.Generation {
			return errGangReplacementStaleGeneration
		}
		current := cloneGangPlan(fresh.Status.GangReplacement)
		next := cloneGangPlan(mutate(cloneGangPlan(current)))
		if gangPlanEqual(current, next) {
			result = current
			return nil
		}
		if err := c.writeGangReplacement(ctx, fresh, next); err != nil {
			return err
		}
		result = next
		return nil
	})
	if err == nil {
		instance.Status.GangReplacement = cloneGangPlan(result)
	}
	return cloneGangPlan(result), err
}

func (c *realControl) commitGangReplacement(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, members map[string]types.UID) error {
	plan := &workloadsv1alpha2.GangReplacementStatus{
		Phase:   workloadsv1alpha2.GangReplacementPhaseDeleting,
		Members: make(map[string]string, len(members)),
	}
	for name, uid := range members {
		plan.Members[name] = string(uid)
	}
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		fresh, err := c.readGangInstance(ctx, instance)
		if err != nil {
			return err
		}
		if fresh.DeletionTimestamp != nil {
			return nil
		}
		if fresh.Generation != instance.Generation {
			return errGangReplacementStaleGeneration
		}
		if fresh.Status.GangReplacement != nil {
			instance.Status.GangReplacement = fresh.Status.GangReplacement.DeepCopy()
			return nil
		}
		if err := c.writeGangReplacement(ctx, fresh, plan.DeepCopy()); err != nil {
			return err
		}
		instance.Status.GangReplacement = plan.DeepCopy()
		return nil
	})
}

// gangReplacementNeeded revalidates the gang replacement trigger against the
// live Pod list, so a stale cached trigger cannot commit a batch after the Pods
// it observed have already been replaced.
func (c *realControl) gangReplacementNeeded(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod,
	currentRevision, updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision) bool {
	if updateRevision == nil {
		return false
	}
	opts := instancecore.New(instance).GetUpdateOptions()
	for _, pod := range pods {
		if !metav1.IsControlledBy(pod, instance) || !IsDesiredMember(instance, pod) {
			continue
		}
		oldRevision := currentRevision
		for _, r := range revisions {
			if instanceutil.EqualToRevisionHash("", pod, r.Name) {
				oldRevision = r
				break
			}
		}
		if !c.inplaceControl.CanUpdateInPlace(ctx, oldRevision, updateRevision, opts) {
			return true
		}
	}
	return false
}

// startGangReplacement commits a whole-gang replacement for the current
// update: the live trigger is revalidated and the exact selected Pod identities
// are persisted in RoleInstance status before any deletion.
func (c *realControl) startGangReplacement(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	currentRevision, updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision,
	active, inactive []*v1.Pod) error {
	fresh, err := c.readGangInstance(ctx, instance)
	if err != nil {
		return err
	}
	if fresh.DeletionTimestamp != nil {
		return nil
	}
	if fresh.Generation != instance.Generation {
		return errGangReplacementStaleGeneration
	}
	if !isGangSchedulingEnabled(fresh) || fresh.Status.GangReplacement != nil {
		return nil
	}
	live, err := c.liveGangPods(ctx, fresh, active, inactive)
	if err != nil {
		return err
	}
	desired := desiredGangPods(fresh, live)
	if !c.gangReplacementNeeded(ctx, fresh, desired, currentRevision, updateRevision, revisions) {
		return nil
	}
	members := make(map[string]types.UID, len(desired))
	for _, pod := range desired {
		if pod.UID == "" {
			return fmt.Errorf("cannot establish gang member identity for %s", pod.Name)
		}
		members[pod.Name] = pod.UID
	}
	if len(members) == 0 {
		return nil
	}
	return c.commitGangReplacement(ctx, instance, members)
}

// gangPodsCached reports whether every live desired Pod has the same identity
// in the cached snapshots, so the normal scale and update path never acts on an
// earlier incarnation of a replaced Pod.
func gangPodsCached(instance *workloadsv1alpha2.RoleInstance, liveDesired []*v1.Pod, snapshots ...[]*v1.Pod) bool {
	observed := make(map[string]types.UID)
	for _, snapshot := range snapshots {
		for _, pod := range snapshot {
			if IsDesiredMember(instance, pod) {
				observed[pod.Name] = pod.UID
			}
		}
	}
	for _, pod := range liveDesired {
		if observed[pod.Name] != pod.UID {
			return false
		}
	}
	return true
}

// gangCreationComplete reports whether every desired slot exists at the target
// revision with an owned Pod.
func gangCreationComplete(instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod, target *apps.ControllerRevision) bool {
	present := make(map[string]map[int32]bool, len(instance.Spec.Components))
	for _, pod := range pods {
		// A terminating Pod still occupies its slot name but does not satisfy
		// creation: clearing the plan now would drop restart accounting and the
		// drain guard while the refill is still incomplete.
		if pod.DeletionTimestamp != nil {
			continue
		}
		if target != nil && !instanceutil.EqualToRevisionHash("", pod, target.Name) {
			return false
		}
		name := instanceutil.GetPodComponentName(pod)
		if present[name] == nil {
			present[name] = make(map[int32]bool)
		}
		present[name][instanceutil.GetPodComponentID(pod)] = true
	}
	for i := range instance.Spec.Components {
		component := &instance.Spec.Components[i]
		if component.Size == nil {
			continue
		}
		for id := int32(0); id < *component.Size; id++ {
			if !present[component.Name][id] {
				return false
			}
		}
	}
	return true
}

// reconcileGangReplacement drives a committed whole-gang replacement through
// its delete and create phases. The plan lives in RoleInstance status, so it
// survives controller restarts, rollbacks, informer lag, and the temporary loss
// of the gang annotation. It runs regardless of the current gang flag; only new
// batches are gated by the flag.
func (c *realControl) reconcileGangReplacement(ctx context.Context, instance, fresh *workloadsv1alpha2.RoleInstance,
	currentRevision, updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision,
	active, inactive []*v1.Pod) (bool, error) {
	if fresh.Generation != instance.Generation {
		return true, errGangReplacementStaleGeneration
	}
	plan := cloneGangPlan(fresh.Status.GangReplacement)
	if plan == nil {
		instance.Status.GangReplacement = nil
		return false, nil
	}
	live, err := c.liveGangPods(ctx, fresh, active, inactive)
	if err != nil {
		return true, err
	}
	liveDesired := desiredGangPods(fresh, live)
	for {
		instance.Status.GangReplacement = cloneGangPlan(plan)
		switch plan.Phase {
		case workloadsv1alpha2.GangReplacementPhaseDeleting:
			byName := make(map[string]*v1.Pod, len(liveDesired))
			for _, pod := range liveDesired {
				byName[pod.Name] = pod
			}
			remaining := make(map[string]string, len(plan.Members))
			var pending []*v1.Pod
			for name, uid := range plan.Members {
				pod := byName[name]
				if pod == nil || string(pod.UID) != uid {
					// Either the selected Pod is gone, or a new same-name Pod
					// with a different UID took its place. Never touch the new
					// UID.
					continue
				}
				remaining[name] = uid
				if pod.DeletionTimestamp == nil {
					pending = append(pending, pod)
				}
			}
			if len(remaining) == 0 {
				updated, err := c.updateGangReplacement(ctx, instance, func(p *workloadsv1alpha2.GangReplacementStatus) *workloadsv1alpha2.GangReplacementStatus {
					if p == nil {
						return nil
					}
					p.Phase = workloadsv1alpha2.GangReplacementPhaseCreating
					p.Members = nil
					return p
				})
				if err != nil {
					return true, err
				}
				if updated == nil {
					return true, nil
				}
				plan = updated
				continue
			}
			if len(remaining) != len(plan.Members) {
				updated, err := c.updateGangReplacement(ctx, instance, func(p *workloadsv1alpha2.GangReplacementStatus) *workloadsv1alpha2.GangReplacementStatus {
					if p == nil {
						return nil
					}
					p.Members = remaining
					return p
				})
				if err != nil {
					return true, err
				}
				if updated == nil {
					return true, nil
				}
				plan = updated
				instance.Status.GangReplacement = cloneGangPlan(updated)
			}
			if len(pending) > 0 {
				// Rebuild the in-memory bindings from live members after a restart.
				RecordNodeBindings(c.bindings, fresh, pending)
				if _, err := c.deletePods(ctx, fresh, pending); err != nil {
					return true, err
				}
			}
			return true, nil

		case workloadsv1alpha2.GangReplacementPhaseCreating:
			if gangCreationComplete(fresh, liveDesired, updateRevision) {
				if _, err := c.updateGangReplacement(ctx, instance, func(*workloadsv1alpha2.GangReplacementStatus) *workloadsv1alpha2.GangReplacementStatus {
					return nil
				}); err != nil {
					return true, err
				}
				instance.Status.GangReplacement = nil
			}
			// Continue in the same reconcile only once the Pod cache reflects
			// the live identities; otherwise the ordinary update path could act
			// on an earlier Pod incarnation with the same name.
			if !gangPodsCached(fresh, liveDesired, active, inactive) {
				return true, nil
			}
			return false, nil

		default:
			// An unknown phase must not strand the instance: clear it and let
			// ordinary reconciliation continue.
			if _, err := c.updateGangReplacement(ctx, instance, func(*workloadsv1alpha2.GangReplacementStatus) *workloadsv1alpha2.GangReplacementStatus {
				return nil
			}); err != nil {
				return true, err
			}
			instance.Status.GangReplacement = nil
			return false, nil
		}
	}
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
	// informer may never have shown a deletion timestamp. Never supersede a
	// live successor.
	present := make(map[string]bool, len(live))
	for _, p := range live {
		present[p.Name] = true
	}
	observed := slices.Clone(live)
	for _, p := range cached {
		if present[p.Name] || p.UID == "" || !metav1.IsControlledBy(p, fresh) {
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
// member: gang scheduling, a RecreatePod update, or a committed gang
// replacement replaces or refreshes the whole group together.
func requiresGangDrain(instance *workloadsv1alpha2.RoleInstance) bool {
	return isGangSchedulingEnabled(instance) || instance.Spec.GetUpdatePolicy().RecreatesPods() || instance.Status.GangReplacement != nil
}

func (c *realControl) waitBeforeGangCreate(ctx context.Context, instance *workloadsv1alpha2.RoleInstance,
	updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision,
	active, inactive []*v1.Pod) (bool, time.Duration, error) {
	allPods := slices.Concat(active, inactive)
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
	drainRequired := requiresGangDrain(instance)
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
