/*
Copyright 2026 The RBG Authors.
Copyright 2019 The Kruise Authors.
Copyright 2016 The Kubernetes Authors.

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

package statefulmode

import (
	"context"
	"errors"
	"math"
	"sort"
	"time"

	apps "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/controller/history"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"
	sigsclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instanceinplace "sigs.k8s.io/rbgs/pkg/inplace/instance/inplaceupdate"
	instancelifecycle "sigs.k8s.io/rbgs/pkg/inplace/instance/lifecycle"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	roleinstancelifecycle "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/lifecycle"
	setprogressing "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/instancepolicy"
	"sigs.k8s.io/rbgs/pkg/utils"
	historyutil "sigs.k8s.io/rbgs/pkg/utils/history"
)

const (
	// MaxMinReadySeconds is the max value of MinReadySeconds
	MaxMinReadySeconds = 300

	// Realistic value for maximum in-flight requests when processing in parallel mode.
	MaxBatchSize = 500

	// stableUnhealthyDuration is the minimum CONSECUTIVE time an instance must
	// be observed unhealthy before progressUpdate is allowed to treat it as
	// "free" (cleanup-unhealthy semantics — i.e. delete it without consuming
	// the maxUnavailable budget).
	//
	// Without this gate, a transient cache view that briefly reports a ready
	// base instance as not-ready could let progressUpdate wrongly free-delete
	// it. Combined with surge that has just become available, this can
	// cascade into wiping out healthy ready replicas mid-rollout.
	//
	// The gate is enforced by tracking, per RoleInstance UID, the first time
	// THIS controller observed the instance as unhealthy (in
	// instanceUnhealthySince). The timer resets whenever the same UID is
	// subsequently observed as healthy — so flapping cache (Ready toggling on
	// the order of milliseconds) can never accumulate enough continuous time
	// to satisfy the gate. A genuinely broken instance is observed unhealthy
	// continuously and becomes eligible after this window.
	//
	// 10s is well above the typical informer cache lag (sub-second) while
	// keeping the recovery delay for genuinely broken pods small enough to
	// avoid wasting GPU resources for too long.
	stableUnhealthyDuration = 10 * time.Second
)

// instanceHealthState is immutable after publication. Reconciles for the same
// namespace/name are serialized by the controller workqueue, while pruning and
// observations for other sets may run concurrently.
type instanceHealthState struct {
	setUID types.UID
	since  map[types.UID]time.Time
}

// observeInstanceHealth replaces only this set's health snapshot. Unhealthy
// instances retain their first observation time; healthy or missing instances
// are omitted. A recreated set starts fresh even if it adopts the same instances.
func observeInstanceHealth(set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance) {
	key := types.NamespacedName{Namespace: set.Namespace, Name: set.Name}
	var previous *instanceHealthState
	if value, ok := instanceUnhealthySince.Load(key); ok {
		previous = value.(*instanceHealthState)
	}

	// Size for the previous unhealthy population, not every healthy instance.
	size := 0
	if previous != nil && previous.setUID == set.UID {
		size = min(len(instances), len(previous.since))
	}
	now := time.Now()
	var since map[types.UID]time.Time
	for _, inst := range instances {
		if inst == nil || inst.UID == "" || isHealthy(inst) {
			continue
		}
		if since == nil {
			since = make(map[types.UID]time.Time, size)
		}
		first := now
		if previous != nil && previous.setUID == set.UID {
			if observed, ok := previous.since[inst.UID]; ok {
				first = observed
			}
		}
		since[inst.UID] = first
	}

	if len(since) == 0 {
		instanceUnhealthySince.Delete(key)
		return
	}
	instanceUnhealthySince.Store(key, &instanceHealthState{setUID: set.UID, since: since})
}

func getUnhealthySince(set *workloadsv1alpha2.RoleInstanceSet, inst *workloadsv1alpha2.RoleInstance) (time.Time, bool) {
	if set == nil || inst == nil || inst.UID == "" {
		return time.Time{}, false
	}
	value, ok := instanceUnhealthySince.Load(types.NamespacedName{Namespace: set.Namespace, Name: set.Name})
	if !ok {
		return time.Time{}, false
	}
	state := value.(*instanceHealthState)
	if state.setUID != set.UID {
		return time.Time{}, false
	}
	first, ok := state.since[inst.UID]
	return first, ok
}

// isStablyUnhealthy returns true when the controller has observed `inst` as
// unhealthy for at least stableUnhealthyDuration of CONSECUTIVE time. This is
// the only signal progressUpdate uses to decide whether a base instance is
// "free" to update without consuming maxUnavailable budget. See
// stableUnhealthyDuration for the rationale.
func isStablyUnhealthy(set *workloadsv1alpha2.RoleInstanceSet, inst *workloadsv1alpha2.RoleInstance) bool {
	first, ok := getUnhealthySince(set, inst)
	if !ok {
		return false
	}
	return time.Since(first) >= stableUnhealthyDuration
}

// remainingUnhealthyWindow returns the time left before inst becomes eligible
// for the stably-unhealthy cleanup path. It returns false once the window has
// expired so callers do not schedule a hot loop of zero-length retries.
func remainingUnhealthyWindow(
	set *workloadsv1alpha2.RoleInstanceSet,
	inst *workloadsv1alpha2.RoleInstance,
) (time.Duration, bool) {
	first, ok := getUnhealthySince(set, inst)
	if !ok {
		return 0, false
	}
	wait := time.Until(first.Add(stableUnhealthyDuration))
	return wait, wait > 0
}

// pushUnhealthyRetry schedules a reconcile for the end of an instance's
// unhealthy window. Unlike progressUpdate's target-specific retry, this is also
// used for unhealthy instances that consume the availability budget but are not
// update targets (for example, instances already at updateRev or below
// partition). The retry does not release the budget; until the unhealthy
// window expires, it only removes the dependency on an unrelated instance event.
func pushUnhealthyRetry(set *workloadsv1alpha2.RoleInstanceSet, inst *workloadsv1alpha2.RoleInstance) {
	if wait, ok := remainingUnhealthyWindow(set, inst); ok {
		durationStore.Push(getInstanceSetKey(set), wait)
	}
}

// StatefulInstanceSetControlInterface implements the control logic for updating InstanceSets managing Instances
type StatefulInstanceSetControlInterface interface {
	// UpdateStatefulInstanceSet implements the control logic for Instance creation, update, and deletion
	UpdateStatefulInstanceSet(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance) error
	// ListRevisions returns a array of the ControllerRevisions that represent the revisions of set.
	ListRevisions(set *workloadsv1alpha2.RoleInstanceSet) ([]*apps.ControllerRevision, error)
	// AdoptOrphanRevisions adopts any orphaned ControllerRevisions that match set's Selector.
	AdoptOrphanRevisions(set *workloadsv1alpha2.RoleInstanceSet, revisions []*apps.ControllerRevision) error
}

// NewDefaultStatefulInstanceSetControl returns a new instance of the default implementation
func NewDefaultStatefulInstanceSetControl(
	instanceControl *StatefulInstanceControl,
	inplaceControl instanceinplace.Interface,
	lifecycleControl instancelifecycle.Interface,
	hookControl *roleinstancelifecycle.HookControl,
	statusUpdater StatusUpdaterInterface,
	controllerHistory history.Interface,
	recorder record.EventRecorder) StatefulInstanceSetControlInterface {
	return &defaultStatefulInstanceSetControl{
		instanceControl:       instanceControl,
		statusUpdater:         statusUpdater,
		controllerHistory:     controllerHistory,
		recorder:              recorder,
		inplaceControl:        inplaceControl,
		lifecycleControl:      lifecycleControl,
		hookControl:           hookControl,
		client:                hookControl.Client,
		revisionEqualityCache: lru.New(utils.MaxRevisionEqualityCacheEntries),
	}
}

// defaultStatefulInstanceSetControl implements ControlInterface
var _ StatefulInstanceSetControlInterface = &defaultStatefulInstanceSetControl{}

type defaultStatefulInstanceSetControl struct {
	instanceControl   *StatefulInstanceControl
	statusUpdater     StatusUpdaterInterface
	controllerHistory history.Interface
	recorder          record.EventRecorder
	inplaceControl    instanceinplace.Interface
	lifecycleControl  instancelifecycle.Interface
	hookControl       *roleinstancelifecycle.HookControl
	client            sigsclient.Client
	// revisionEqualityCache caches semantic revision equality results to avoid
	// expensive ApplyRevision + getPatch reconstruction on every reconcile.
	revisionEqualityCache *lru.Cache
}

// UpdateStatefulInstanceSet executes the core logic loop for a stateful set managing instances
func (ssc *defaultStatefulInstanceSetControl) UpdateStatefulInstanceSet(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance) error {
	set = set.DeepCopy()

	// list all revisions and sort them
	revisions, err := ssc.ListRevisions(set)
	if err != nil {
		return ssc.statusUpdater.ReportRevisionError(ctx, set, instances, err)
	}
	history.SortControllerRevisions(revisions)

	currentRevision, updateRevision, err := ssc.performUpdate(ctx, set, instances, revisions)
	if errors.Is(err, errRolloutSpecChanged) {
		// The spec event normally queues the next reconcile. Also retry soon
		// when the write conflict raced with delivery of that event.
		durationStore.Push(getInstanceSetKey(set), time.Second)
		return nil
	}
	if err != nil {
		return utilerrors.NewAggregate([]error{err, ssc.truncateHistory(set, instances, revisions, currentRevision, updateRevision)})
	}

	// maintain the set's revision history limit
	return ssc.truncateHistory(set, instances, revisions, currentRevision, updateRevision)
}

func (ssc *defaultStatefulInstanceSetControl) performUpdate(
	ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance, revisions []*apps.ControllerRevision) (*apps.ControllerRevision, *apps.ControllerRevision, error) {
	var currentStatus *workloadsv1alpha2.RoleInstanceSetStatus
	// get the current, and update revisions
	currentRevision, updateRevision, collisionCount, err := ssc.getInstanceSetRevisions(set, revisions)
	if err != nil {
		return currentRevision, updateRevision, ssc.statusUpdater.ReportRevisionError(ctx, set, instances, err)
	}

	// Refresh update expectations
	for _, instance := range instances {
		updateExpectations.ObserveUpdated(getInstanceSetKey(set), updateRevision.Name, instance)
	}

	// perform the main update function and get the status
	currentStatus, getStatusErr := ssc.updateStatefulInstanceSet(ctx, set, currentRevision, updateRevision, collisionCount, instances, revisions)
	if errors.Is(getStatusErr, errRolloutSpecChanged) {
		return currentRevision, updateRevision, getStatusErr
	}
	if getStatusErr != nil && currentStatus == nil {
		return currentRevision, updateRevision, getStatusErr
	}

	// Apply the KEP-502 Progressing condition before the status write; instances are
	// needed to map lower-level blockers and recovery facts. A failure from this
	// controller's own operations is classified and carried as the blocker.
	if getStatusErr != nil && currentStatus != nil {
		scaleReason := setprogressing.ClassifySetOperationError(getStatusErr)
		setprogressing.EmitOperationFailureEvent(ssc.recorder, set, scaleReason, getStatusErr)
		currentStatus.Conditions = append(currentStatus.Conditions, workloadsv1alpha2.RoleInstanceSetCondition{
			Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
			Reason:             scaleReason,
			Message:            getStatusErr.Error(),
		})
	}
	setprogressing.ApplySetProgressingCondition(set, currentStatus, instances)
	setprogressing.ApplySetDegradedCondition(set, currentStatus, instances)

	// make sure to update the latest status even if there is an error with non-nil currentStatus
	updateStatusErr := ssc.updateInstanceSetStatus(ctx, set, currentStatus)
	if updateStatusErr == nil {
		klog.V(4).InfoS("Updated status", "instanceSet", klog.KObj(set),
			"replicas", currentStatus.Replicas,
			"readyReplicas", currentStatus.ReadyReplicas,
			"updatedReplicas", currentStatus.UpdatedReplicas)
	}

	switch {
	case getStatusErr != nil && updateStatusErr != nil:
		klog.ErrorS(updateStatusErr, "Could not update status", "instanceSet", klog.KObj(set))
		return currentRevision, updateRevision, getStatusErr
	case getStatusErr != nil:
		return currentRevision, updateRevision, getStatusErr
	case updateStatusErr != nil:
		return currentRevision, updateRevision, updateStatusErr
	}

	klog.V(4).InfoS("InstanceSet revisions", "instanceSet", klog.KObj(set),
		"currentRevision", currentStatus.CurrentRevision,
		"updateRevision", currentStatus.UpdateRevision)

	return currentRevision, updateRevision, nil
}

func (ssc *defaultStatefulInstanceSetControl) ListRevisions(set *workloadsv1alpha2.RoleInstanceSet) ([]*apps.ControllerRevision, error) {
	selector, err := utils.ValidatedLabelSelectorAsSelector(set.Spec.Selector)
	if err != nil {
		return nil, err
	}
	return ssc.controllerHistory.ListControllerRevisions(set, selector)
}

func (ssc *defaultStatefulInstanceSetControl) AdoptOrphanRevisions(
	set *workloadsv1alpha2.RoleInstanceSet,
	revisions []*apps.ControllerRevision) error {
	for i := range revisions {
		adopted, err := ssc.controllerHistory.AdoptControllerRevision(set, controllerKind, revisions[i])
		if err != nil {
			return err
		}
		revisions[i] = adopted
	}
	return nil
}

// truncateHistory truncates any non-live ControllerRevisions in revisions from set's history
func (ssc *defaultStatefulInstanceSetControl) truncateHistory(
	set *workloadsv1alpha2.RoleInstanceSet,
	instances []*workloadsv1alpha2.RoleInstance,
	revisions []*apps.ControllerRevision,
	current *apps.ControllerRevision,
	update *apps.ControllerRevision) error {
	live := map[string]bool{}
	for i := range instances {
		live[getInstanceRevision(instances[i])] = true
	}

	historyLimit := workloadsv1alpha2.DefaultRoleInstanceSetRevisionHistoryLimit
	if set.Spec.RevisionHistoryLimit != nil {
		historyLimit = int(*set.Spec.RevisionHistoryLimit)
	}

	return historyutil.TruncateControllerRevisions(
		revisions,
		current,
		update,
		historyLimit,
		func(revisionName string) bool {
			return live[revisionName]
		},
		ssc.controllerHistory.DeleteControllerRevision,
	)
}

// getInstanceSetRevisions returns the current and update ControllerRevisions for set
func (ssc *defaultStatefulInstanceSetControl) getInstanceSetRevisions(
	set *workloadsv1alpha2.RoleInstanceSet,
	revisions []*apps.ControllerRevision) (*apps.ControllerRevision, *apps.ControllerRevision, int32, error) {
	var currentRevision, updateRevision *apps.ControllerRevision

	revisionCount := len(revisions)
	history.SortControllerRevisions(revisions)

	// Use a local copy of set.Status.CollisionCount to avoid modifying set.Status directly.
	var collisionCount int32
	if set.Status.CollisionCount != nil {
		collisionCount = *set.Status.CollisionCount
	}

	// create a new revision from the current set
	updateRevision, err := newRevision(set, nextRevision(revisions), &collisionCount)
	if err != nil {
		return nil, nil, collisionCount, err
	}

	// find any equivalent revisions
	equalRevisions := history.FindEqualRevisions(revisions, updateRevision)
	equalCount := len(equalRevisions)

	if equalCount > 0 {
		if history.EqualRevision(revisions[revisionCount-1], equalRevisions[equalCount-1]) {
			// if the equivalent revision is immediately prior the update revision has not changed
			updateRevision = revisions[revisionCount-1]
		} else {
			// if the equivalent revision is not immediately prior we will roll back by incrementing the
			// Revision of the equivalent revision
			updateRevision, err = ssc.controllerHistory.UpdateControllerRevision(
				equalRevisions[equalCount-1],
				updateRevision.Revision)
			if err != nil {
				return nil, nil, collisionCount, err
			}
		}
	} else {
		// if there is no equivalent revision we check semantic equality before creating a new one.
		// This handles serialization drift across client-go versions (e.g.,
		// "creationTimestamp": null vs omitted) that causes EqualRevision to
		// wrongly return false.
		if revisionCount > 0 && SetMatchesRevision(set, updateRevision, revisions[revisionCount-1], ssc.revisionEqualityCache) {
			updateRevision = revisions[revisionCount-1]
		} else {
			updateRevision, err = ssc.controllerHistory.CreateControllerRevision(set, updateRevision, &collisionCount)
			if err != nil {
				return nil, nil, collisionCount, err
			}
		}
	}

	// attempt to find the revision that corresponds to the current revision
	for i := range revisions {
		if revisions[i].Name == set.Status.CurrentRevision {
			currentRevision = revisions[i]
			break
		}
	}

	// if the current revision is nil we initialize the history by setting it to the update revision
	if currentRevision == nil {
		currentRevision = updateRevision
	}

	return currentRevision, updateRevision, collisionCount, nil
}

// refreshInstancesReadiness refreshes the in-place readiness condition for
// every created instance and collects the resulting retry durations.
func (ssc *defaultStatefulInstanceSetControl) refreshInstancesReadiness(
	set *workloadsv1alpha2.RoleInstanceSet,
	replicas []*workloadsv1alpha2.RoleInstance,
	updateRevision string,
) error {
	for i := range replicas {
		if replicas[i] == nil || !isCreated(replicas[i]) {
			continue
		}
		if _, duration, err := ssc.refreshInstanceState(set, replicas[i], updateRevision); err != nil {
			return err
		} else if duration > 0 {
			durationStore.Push(getInstanceSetKey(set), duration)
		}
	}
	return nil
}

// updateStatefulInstanceSet drives a single reconcile pass over the
// RoleInstanceSet, in four ordered phases that each have a clear contract:
//
//	Phase A — observe         compute revisions & topology, build the
//	                          desired status skeleton.
//	Phase B — scale & identity ensure ord [start, end) is fully populated:
//	                          condemn out-of-range, create missing slots,
//	                          process replicas (creation) & condemned (delete).
//	Phase C — progress update for in-rollout sets, drive rolling update with
//	                          a free-vs-costly maxUnavailable budget.
//	Phase D — status & advance recompute counts, decide whether to advance
//	                          status.CurrentRevision (multi-layer guard).
//
// The four phases share the topology computed in Phase A as the single source
// of truth for ordinal range, surge sizing, partition, and budget — so there
// is no second place that recomputes "where surge ends".
func (ssc *defaultStatefulInstanceSetControl) updateStatefulInstanceSet(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	currentRevision *apps.ControllerRevision,
	updateRevision *apps.ControllerRevision,
	collisionCount int32,
	instances []*workloadsv1alpha2.RoleInstance,
	revisions []*apps.ControllerRevision) (*workloadsv1alpha2.RoleInstanceSetStatus, error) {

	// =====================  Phase A — observe  =====================
	selector, err := utils.ValidatedLabelSelectorAsSelector(set.Spec.Selector)
	if err != nil {
		return set.Status.DeepCopy(), err
	}
	currentSet, err := ApplyRevision(set, currentRevision)
	if err != nil {
		return set.Status.DeepCopy(), err
	}
	updateSet, err := ApplyRevision(set, updateRevision)
	if err != nil {
		return set.Status.DeepCopy(), err
	}
	topo, err := computeTopologyForReconcile(set, instances, currentRevision.Name, updateRevision.Name)
	if err != nil {
		return set.Status.DeepCopy(), err
	}

	// Update the per-UID "first observed unhealthy" timestamps so the time
	// gate (isStablyUnhealthy) reflects the cache snapshot we are about to
	// reason over. Healthy instances clear their entry; unhealthy instances
	// either start a new timer or carry forward the prior one. See
	// stableUnhealthyDuration for why this gate is the bug-3 defense.
	observeInstanceHealth(set, instances)

	minReadySeconds := getMinReadySeconds(set)
	monotonic := !allowsBurst(set)

	status := workloadsv1alpha2.RoleInstanceSetStatus{
		RolloutReplacementState: inheritedRolloutReplacementState(set, instances, topo, updateRevision.Name),
	}
	status.ObservedGeneration = set.Generation
	status.CurrentRevision = currentRevision.Name
	status.UpdateRevision = updateRevision.Name
	status.CollisionCount = ptr.To[int32](collisionCount)
	status.LabelSelector = selector.String()
	status.ExpectedUpdatedReplicas = int32(topo.replicas - topo.partition)
	updateStatus(&status, minReadySeconds, currentRevision, updateRevision, instances)

	// ===============  Phase B — scale & identity  ==================
	// Partition instances into in-range slots and condemned (out-of-range).
	// Anything beyond endOrdinal — including stale-rev surge from a prior
	// rollout — falls into condemned and gets deleted by processCondemned.
	replicas := make([]*workloadsv1alpha2.RoleInstance, topo.endOrdinal-topo.startOrdinal)
	condemned := make([]*workloadsv1alpha2.RoleInstance, 0, len(instances))
	for i := range instances {
		ord := getOrdinal(instances[i])
		position := topo.position(ord)
		if position >= topo.startOrdinal && position < topo.endOrdinal {
			replicas[position-topo.startOrdinal] = instances[i]
		} else if ord >= 0 {
			condemned = append(condemned, instances[i])
		}
	}
	// Fill empty in-range slots. ord < partition uses currentRev (per
	// newVersionedInstance), the rest get updateRev — including surge slots.
	for ord := topo.startOrdinal; ord < topo.endOrdinal; ord++ {
		idx := ord - topo.startOrdinal
		if replicas[idx] == nil {
			replicas[idx] = newVersionedInstance(currentSet, updateSet, currentRevision.Name, updateRevision.Name, topo.ordinal(ord), ord)
		}
	}
	sort.Sort(descendingOrdinal(condemned))
	_, firstUnhealthyInstance := countUnhealthy(replicas, condemned)

	if set.DeletionTimestamp != nil {
		return &status, nil
	}

	if err := ssc.persistTerminatingRolloutReplacement(ctx, set, &status, instances, topo, currentRevision.Name, updateRevision.Name); err != nil {
		return &status, err
	}

	if err := ssc.restoreRetainedInstances(replicas, topo, updateRevision.Name); err != nil {
		return &status, err
	}

	// Refresh in-place readiness condition for all created instances. Without
	// this, freshly created instances would carry InPlaceUpdateReady=False
	// from the instance controller and could deadlock processReplica in
	// OrderedReady mode (which gates on isHealthy).
	if err := ssc.refreshInstancesReadiness(set, replicas, updateRevision.Name); err != nil {
		return &status, err
	}

	// End preUpdate for armed instances that are no longer update targets even
	// when no rollout is in progress: after a full revert the sweep inside
	// progressUpdate never runs and the armed state would linger forever. The
	// sweep is a no-op when no hook is armed, and an instance that is still a
	// target — including one paused by a raised partition — is not cancelled.
	if err := ssc.cancelUntargetedPreUpdateHooks(ctx, set, replicas,
		buildUpdateTargets(replicas, topo, updateRevision.Name)); err != nil {
		return &status, err
	}

	scaleMaxUnavailable, err := getScaleMaxUnavailable(set)
	if err != nil {
		return &status, err
	}
	processReplicaFn := func(i int) (bool, bool, error) {
		return ssc.processReplica(ctx, set, updateSet, monotonic, replicas, i, &status, scaleMaxUnavailable)
	}
	if shouldExit, err := runForAllWithBreak(replicas, processReplicaFn, monotonic); shouldExit || err != nil {
		// OrderedReady normally stops before Phase C when an instance is not
		// ready. If that first blocker is itself a stably-unhealthy update
		// target, run a restricted update for only that ordinal. This keeps
		// OrderedReady ordering for other replicas while allowing the rollout
		// to recover after the unhealthy window instead of waiting forever.
		if err == nil && monotonic {
			if updateErr := ssc.progressOrderedReadyUnhealthyTarget(ctx, set, &status,
				currentRevision, updateRevision, revisions, instances, replicas,
				minReadySeconds, topo); updateErr != nil {
				return &status, updateErr
			}
		}
		updateStatus(&status, minReadySeconds, currentRevision, updateRevision, replicas, condemned)
		return &status, err
	}
	processCondemnedFn := func(i int) (bool, error) {
		return ssc.processCondemned(ctx, set, firstUnhealthyInstance, monotonic, condemned, i)
	}
	if shouldExit, err := runForAll(condemned, processCondemnedFn, monotonic); shouldExit || err != nil {
		updateStatus(&status, minReadySeconds, currentRevision, updateRevision, replicas, condemned)
		return &status, err
	}

	// ===============  Phase C — progress rolling update  ===========
	if topo.inRollout {
		if _, err := ssc.progressUpdate(ctx, set, &status, currentRevision, updateRevision, revisions, instances, replicas, minReadySeconds, topo); err != nil {
			updateStatus(&status, minReadySeconds, currentRevision, updateRevision, replicas, condemned)
			return &status, err
		}
	}

	// ===============  Phase D — final status & advance  ============
	updateStatus(&status, minReadySeconds, currentRevision, updateRevision, replicas, condemned)
	if shouldAdvanceCurrentRevision(set, replicas, updateRevision.Name, topo) {
		klog.V(2).InfoS("Advancing CurrentRevision", "instanceSet", klog.KObj(set), "from", status.CurrentRevision, "to", updateRevision.Name)
		status.CurrentRevision = updateRevision.Name
	}
	return &status, nil
}

func inheritedRolloutReplacementState(
	set *workloadsv1alpha2.RoleInstanceSet,
	instances []*workloadsv1alpha2.RoleInstance,
	topo topology,
	updateRevision string,
) *workloadsv1alpha2.RolloutReplacementState {
	if rolloutReplacementStateActive(set, instances, topo.partition, topo.replicas, updateRevision) {
		return set.Status.RolloutReplacementState.DeepCopy()
	}
	return nil
}

// Record deletions already started outside this controller before pause or
// OrderedReady gates can hide their disappearance on the next observation.
func (ssc *defaultStatefulInstanceSetControl) persistTerminatingRolloutReplacement(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	status *workloadsv1alpha2.RoleInstanceSetStatus,
	instances []*workloadsv1alpha2.RoleInstance,
	topo topology,
	currentRevision, updateRevision string,
) error {
	if currentRevision != updateRevision || topo.maxSurge == 0 {
		return nil
	}
	for _, instance := range instances {
		if !isCreated(instance) || !isTerminating(instance) || getInstanceRevision(instance) == updateRevision {
			continue
		}
		ordinal := topo.position(getOrdinal(instance))
		if ordinal < topo.partition || ordinal >= topo.replicas || replacementStateCoversOrdinal(status.RolloutReplacementState, ordinal) {
			continue
		}
		return ssc.persistRolloutReplacementState(ctx, set, status, updateRevision, getOrdinal(instance))
	}
	return nil
}

// replacementStateCoversOrdinal checks whether another intent write is needed.
// Completion independently checks the whole current update range, since these
// recorded positions cannot identify original members after gap filling.
func replacementStateCoversOrdinal(state *workloadsv1alpha2.RolloutReplacementState, ordinal int) bool {
	return state != nil && ordinal >= int(state.Partition) && ordinal < int(state.Replicas)
}

// computeTopologyForReconcile derives early-rollback work from persisted status
// and the current observation, so a fresh controller retains surge protection.
func computeTopologyForReconcile(
	set *workloadsv1alpha2.RoleInstanceSet,
	instances []*workloadsv1alpha2.RoleInstance,
	currentRevision, updateRevision string,
) (topology, error) {
	partition, err := computePartition(set)
	if err != nil {
		return topology{}, err
	}
	specReplicas := 0
	if set.Spec.Replicas != nil {
		specReplicas = int(*set.Spec.Replicas)
	}
	earlyRollbackReplacement := rolloutReplacementStateActive(set, instances, partition, specReplicas, updateRevision)
	return computeTopology(set, instances, currentRevision, updateRevision, earlyRollbackReplacement)
}

// countUnhealthy returns the count of unhealthy instances across the in-range
// replicas slice and the condemned list, plus the lowest-ordinal unhealthy
// instance (used by processCondemned in OrderedReady mode).
func countUnhealthy(replicas, condemned []*workloadsv1alpha2.RoleInstance) (int, *workloadsv1alpha2.RoleInstance) {
	unhealthy := 0
	firstUnhealthyOrdinal := math.MaxInt32
	var firstUnhealthyInstance *workloadsv1alpha2.RoleInstance
	for i := range replicas {
		if replicas[i] == nil {
			continue
		}
		if !isHealthy(replicas[i]) {
			unhealthy++
			if ord := getOrdinal(replicas[i]); firstUnhealthyInstance == nil || ord < firstUnhealthyOrdinal {
				firstUnhealthyOrdinal = ord
				firstUnhealthyInstance = replicas[i]
			}
		}
	}
	for i := len(condemned) - 1; i >= 0; i-- {
		if !isHealthy(condemned[i]) {
			unhealthy++
			if ord := getOrdinal(condemned[i]); firstUnhealthyInstance == nil || ord < firstUnhealthyOrdinal {
				firstUnhealthyOrdinal = ord
				firstUnhealthyInstance = condemned[i]
			}
		}
	}
	if unhealthy > 0 && firstUnhealthyInstance != nil {
		klog.V(4).InfoS("InstanceSet has unhealthy Instances", "unhealthyReplicas", unhealthy, "instance", klog.KObj(firstUnhealthyInstance))
	}
	return unhealthy, firstUnhealthyInstance
}

// progressUpdate is Phase C: drive the rolling update by moving base instances
// at non-update revision to their updateRev counterparts (in-place spec move
// or delete-and-recreate).
//
// Budget model:
//
//	effectiveBudget = maxUnavailable + availableSurge
//
// where availableSurge counts surge ords [replicas, endOrdinal) that already
// hold a healthy, non-terminating instance at updateRev — only those provide a
// real availability buffer for base unavailability.
//
// Each target is classified:
//
//   - free   = target is not currently contributing to availability (already
//     unhealthy or terminating). Updating it does not violate the
//     maxUnavailable contract; it does not consume budget. This is the
//     k8s Deployment cleanupUnhealthyReplicas semantics.
//   - costly = target is currently healthy. Updating consumes 1 unit of
//     budget. The combined check
//     newlyUnavail >= maxUnavailable
//     OR (initialBaseUnavail+newlyUnavail >= effectiveBudget AND target not
//     already counted as unavailable)
//     blocks further costly updates this loop.
//
// The "costly" path is what protects ready instances from being deleted faster
// than maxUnavailable allows. The "free" path lets us recover from already-
// degraded states (broken rollout, mid-rollout config change with stale base).
func (ssc *defaultStatefulInstanceSetControl) progressUpdate(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	status *workloadsv1alpha2.RoleInstanceSetStatus,
	currentRevision *apps.ControllerRevision,
	updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision,
	instances []*workloadsv1alpha2.RoleInstance,
	replicas []*workloadsv1alpha2.RoleInstance,
	minReadySeconds int32,
	topo topology,
) (*workloadsv1alpha2.RoleInstanceSetStatus, error) {
	if updateSatisfied, _, dirty := updateExpectations.SatisfiedExpectations(getInstanceSetKey(set), updateRevision.Name); !updateSatisfied {
		klog.InfoS("Update expectations not satisfied, skipping update",
			"instanceSet", klog.KObj(set), "dirty", dirty, "updateRevision", updateRevision.Name)
		return status, nil
	}
	if modified, err := ssc.refreshAllInstanceStates(set, instances, updateRevision.Name); err != nil {
		return status, err
	} else if modified {
		return status, nil
	}

	availableSurge := countAvailableSurge(set, replicas, topo, updateRevision.Name)
	effectiveBudget := topo.maxUnavailable + availableSurge
	baseUnavail := ssc.collectBaseUnavailable(set, replicas, topo, minReadySeconds)
	initialBaseUnavail := len(baseUnavail)
	targets := buildUpdateTargets(replicas, topo, updateRevision.Name)

	klog.InfoS("Progress rolling update", "instanceSet", klog.KObj(set),
		"targets", targets, "maxUnavailable", topo.maxUnavailable,
		"maxSurge", topo.maxSurge, "activeSurge", topo.activeSurge,
		"availableSurge", availableSurge, "effectiveBudget", effectiveBudget,
		"initialBaseUnavail", initialBaseUnavail)

	newlyUnavail := 0
	for _, idx := range targets {
		target := replicas[idx]
		// "free" = updating this target does not violate the maxUnavailable
		// contract on BASE ordinals. Three sources of free:
		//   - surge slot: surge is extra capacity, not part of the base
		//     availability contract; replacing it never affects base availability.
		//   - target already terminating: nothing more to do this loop.
		//   - target stably unhealthy (Ready=False observed CONSECUTIVELY for
		//     >= stableUnhealthyDuration): cleanupUnhealthy semantics. The
		//     time gate prevents transient cache flap from triggering a
		//     wrongful free-delete on a base instance that is actually ready —
		//     millisecond-level mislabeling cannot accumulate enough continuous
		//     unhealthy time to satisfy it, while a genuinely broken instance
		//     accrues quickly.
		isSurgeSlot := idx+topo.startOrdinal >= topo.replicas
		isFree := isSurgeSlot || isTerminating(target) || isStablyUnhealthy(set, target)

		if !isFree && initialBaseUnavail+newlyUnavail >= effectiveBudget {
			if first, ok := getUnhealthySince(set, target); ok {
				// Retry when this target can pass the health window without
				// an unrelated instance event. The window may have just expired.
				wait := max(time.Until(first.Add(stableUnhealthyDuration)), time.Nanosecond)
				durationStore.Push(getInstanceSetKey(set), wait)
			}
			klog.InfoS("Rolling update budget exhausted",
				"instanceSet", klog.KObj(set), "instance", klog.KObj(target),
				"initialBaseUnavail", initialBaseUnavail, "newlyUnavail", newlyUnavail,
				"effectiveBudget", effectiveBudget)
			// A lower target may be free to update or need a timed retry.
			continue
		}
		if isTerminating(target) {
			continue
		}
		if blocked, err := ssc.prepareLifecycleUpdate(ctx, set, target); err != nil {
			return status, err
		} else if blocked {
			if !isFree && !baseUnavail.Has(target.Name) {
				newlyUnavail++
			}
			continue
		}
		if set.Spec.UpdateStrategy.Type == workloadsv1alpha2.RecreatePodUpdateStrategyType && set.Spec.Lifecycle != nil && set.Spec.Lifecycle.PreDelete != nil {
			// The hook may take a serving instance out of rotation immediately.
			if err := portallocator.ValidateReplacementPorts(set); err != nil {
				return status, err
			}
			blocked, err := ssc.prepareDelete(set, target)
			if err != nil {
				return status, err
			}
			if blocked {
				// Reserve a slot for a draining target not already counted as unavailable.
				if !isFree && !baseUnavail.Has(target.Name) {
					newlyUnavail++
				}
				continue
			}
		}

		decrement, err := ssc.applyTargetUpdate(ctx, set, status, target, currentRevision, updateRevision, revisions, isSurgeSlot, isFree)
		if err != nil {
			return status, err
		}
		if !isFree {
			baseUnavail.Insert(target.Name)
			newlyUnavail++
		}
		if decrement {
			status.CurrentReplicas--
		}
	}
	return status, nil
}

// countAvailableSurge counts surge slots [replicas, endOrdinal) whose instance
// is at updateRev and available under minReadySeconds. Only those provide a
// real buffer; stale, unhealthy, terminating or still-warming surge does not.
func countAvailableSurge(
	set *workloadsv1alpha2.RoleInstanceSet,
	replicas []*workloadsv1alpha2.RoleInstance,
	topo topology,
	updateRev string,
) int {
	out := 0
	for ord := topo.surgeStart; ord < topo.endOrdinal; ord++ {
		idx := ord - topo.startOrdinal
		if idx < 0 || idx >= len(replicas) {
			continue
		}
		inst := replicas[idx]
		if inst == nil || !isCreated(inst) || getInstanceRevision(inst) != updateRev {
			continue
		}
		// A reused surge can carry Ready from before the spec move.
		if instanceinplace.DefaultCheckInPlaceUpdateCompleted(inst) != nil {
			continue
		}
		available, wait := isInstanceRunningAndAvailable(inst, set.Spec.MinReadySeconds)
		if available {
			out++
		} else if wait > 0 {
			durationStore.Push(getInstanceSetKey(set), wait)
		}
	}
	return out
}

// collectBaseUnavailable returns the set of base ord [start, replicas) instance
// names that are currently NOT contributing to availability (unhealthy,
// in-place-update incomplete, or not-yet-available under minReadySeconds).
// These are "already unavailable" for budget purposes — updating them in
// progressUpdate is free. Also pushes any minReadySeconds wait into
// durationStore so the controller is requeued when those windows expire.
func (ssc *defaultStatefulInstanceSetControl) collectBaseUnavailable(
	set *workloadsv1alpha2.RoleInstanceSet,
	replicas []*workloadsv1alpha2.RoleInstance,
	topo topology,
	minReadySeconds int32,
) sets.Set[string] {
	out := sets.New[string]()
	opts := instanceinplace.SetOptionsDefaults(&instanceinplace.UpdateOptions{})
	minWaitTime := MaxMinReadySeconds * time.Second

	for ord := topo.startOrdinal; ord < topo.replicas; ord++ {
		idx := ord - topo.startOrdinal
		if idx < 0 || idx >= len(replicas) {
			continue
		}
		inst := replicas[idx]
		if inst == nil {
			continue
		}
		if !isHealthy(inst) || opts.CheckRoleInstanceUpdateCompleted(inst) != nil {
			out.Insert(inst.Name)
			if !isHealthy(inst) {
				pushUnhealthyRetry(set, inst)
			}
			continue
		}
		isAvailable, waitTime := isInstanceRunningAndAvailable(inst, minReadySeconds)
		if isAvailable {
			continue
		}
		out.Insert(inst.Name)
		if waitTime != 0 && waitTime <= minWaitTime {
			minWaitTime = waitTime
			durationStore.Push(getInstanceSetKey(set), waitTime)
		}
	}
	return out
}

// buildUpdateTargets returns indices into replicas[] of in-range ords
// [partition, endOrdinal) holding an instance whose revision != updateRev,
// sorted by descending ordinal. The range deliberately includes surge ords
// [replicas, endOrdinal): a surge slot may hold a stale-rev instance from a
// superseded rollout, and Phase B cannot condemn it (the slot is still
// in-range for the current rollout's surge needs), so progressUpdate must
// recycle it — otherwise stale-rev surge persists forever.
func buildUpdateTargets(
	replicas []*workloadsv1alpha2.RoleInstance,
	topo topology,
	updateRev string,
) []int {
	out := make([]int, 0, topo.endOrdinal-topo.partition)
	for ord := topo.partition; ord < topo.endOrdinal; ord++ {
		idx := ord - topo.startOrdinal
		if idx < 0 || idx >= len(replicas) {
			continue
		}
		if replicas[idx] == nil {
			continue
		}
		if getInstanceRevision(replicas[idx]) == updateRev {
			continue
		}
		out = append(out, idx)
	}
	// Highest ordinal first (statefulset convention; also means surge slots
	// are recycled before base, so we re-establish fresh surge at updateRev
	// before chipping at base).
	sort.Slice(out, func(i, j int) bool {
		return getOrdinal(replicas[out[i]]) > getOrdinal(replicas[out[j]])
	})
	return out
}

// applyTargetUpdate performs a single target's update. Without the legacy
// RoleInstanceSet lifecycle protocol, a same-shape revision moves the target's
// spec in place and the RoleInstance controller converges member Pods under
// the update policy stamped on the instance. Topology revisions — a changed
// component set or replica count — and legacy-lifecycle RecreatePod sets keep
// the established replacement semantics; a legacy-lifecycle set with an
// in-place strategy still uses the in-place move below. Returns
// `decrementCurrent=true` when the operation actually transitioned the target
// away from currentRevision (so caller can decrement status.CurrentReplicas).
func (ssc *defaultStatefulInstanceSetControl) applyTargetUpdate(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	status *workloadsv1alpha2.RoleInstanceSetStatus,
	target *workloadsv1alpha2.RoleInstance,
	currentRevision *apps.ControllerRevision,
	updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision,
	isSurgeSlot bool,
	isFree bool,
) (bool, error) {
	klog.InfoS("Updating instance", "instanceSet", klog.KObj(set), "instance", klog.KObj(target),
		"from", getInstanceRevision(target), "to", updateRevision.Name,
		"isSurge", isSurgeSlot, "free", isFree)
	if !isSurgeSlot && currentRevision.Name == updateRevision.Name {
		// Persist intent before either an in-place update or deletion. A failed
		// write must leave the target untouched so a restart cannot lose surge.
		if err := ssc.persistRolloutReplacementState(ctx, set, status, updateRevision.Name, getOrdinal(target)); err != nil {
			return false, err
		}
	}
	var inplacing bool
	var err error
	if set.Spec.UpdateStrategy.Type != workloadsv1alpha2.RecreatePodUpdateStrategyType || instancepolicy.CanReuseForRecreatePod(set, target) {
		inplacing, err = ssc.inPlaceUpdateInstance(set, target, updateRevision, revisions)
		if err != nil {
			return false, err
		}
	}
	transitioned := inplacing
	if !inplacing {
		if err := portallocator.ValidateReplacementPorts(set); err != nil {
			return false, err
		}
		_, actualDeleting, err := ssc.deleteInstance(set, target)
		if err != nil {
			return false, err
		}
		transitioned = actualDeleting
	}
	return transitioned && getInstanceRevision(target) == currentRevision.Name, nil
}

func (ssc *defaultStatefulInstanceSetControl) persistRolloutReplacementState(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	status *workloadsv1alpha2.RoleInstanceSetStatus,
	updateRevision string,
	ordinal int,
) error {
	members, err := set.CommittedOrdinals()
	if err != nil {
		return err
	}
	ordinal = memberPosition(ordinal, members)
	if ordinal < 0 || ordinal >= len(members) {
		return nil
	}
	maxSurge, err := computeMaxSurge(set)
	if err != nil {
		return err
	}
	if maxSurge == 0 || replacementStateCoversOrdinal(status.RolloutReplacementState, ordinal) {
		return nil
	}
	partition, err := computePartition(set)
	if err != nil {
		return err
	}
	state := &workloadsv1alpha2.RolloutReplacementState{
		UpdateRevision: updateRevision,
		Replicas:       ptr.Deref(set.Spec.Replicas, 0),
		Partition:      int32(partition),
	}
	if previous := status.RolloutReplacementState; previous != nil {
		// Only an actual additional replacement expands the persisted scope;
		// changing replicas or partition alone must not add unrelated blockers.
		state.Partition = min(state.Partition, previous.Partition)
		state.Replicas = max(state.Replicas, previous.Replicas)
	}
	if err := ssc.statusUpdater.PersistRolloutReplacementState(ctx, set, state); err != nil {
		if ssc.recorder != nil && !errors.Is(err, errRolloutSpecChanged) {
			ssc.recorder.Eventf(set, corev1.EventTypeWarning, "FailedPersistRolloutReplacementState", "Failed to persist rollout replacement state: %v", err)
		}
		return err
	}
	status.RolloutReplacementState = state
	return nil
}

// shouldAdvanceCurrentRevision decides whether status.CurrentRevision can be
// advanced to updateRev this reconcile. Multi-layer guard:
//
//	① We are actually in a rollout (currentRev != updateRev, !Paused).
//	② Partition has been fully consumed (partition == 0). When partition > 0
//	   the ords below partition are pinned at the "old" revision, so
//	   advancing CurrentRevision to updateRev would lie about their state and
//	   prevent later partition decreases from being recognized as
//	   "currentRev != updateRev → in rollout" — exactly the bug behind
//	   "lower partition does not progress".
//	③ The PRIOR persisted status already named updateRev as UpdateRevision
//	   AND counted UpdatedReplicas >= replicas - partition. This forces the
//	   "all base updated" observation to have survived at least one full
//	   reconcile cycle, so a transient cache lag in the current cycle cannot
//	   cause an erroneous advance. This is the central defense against the
//	   "rollout right after creation deletes everything" cascade.
//	④ updateExpectations are satisfied (no in-place updates we are still
//	   waiting for the API to acknowledge).
//	⑤ The observed in-memory snapshot for every base ord [partition,
//	   replicas) shows: at updateRev, isCreated, isHealthy, !isTerminating,
//	   ObservedGeneration synced, and all RecreatePod members updated.
//
// We never write to the in-memory rev label after an in-place update (see
// inPlaceUpdateInstance), so the snapshot is the unmodified Phase-A read.
func shouldAdvanceCurrentRevision(
	set *workloadsv1alpha2.RoleInstanceSet,
	replicas []*workloadsv1alpha2.RoleInstance,
	updateRev string,
	topo topology,
) bool {
	if !topo.inRollout {
		return false
	}
	// ② only advance once partition is fully consumed
	if topo.partition > 0 {
		return false
	}
	// ③ prior persisted concurrence
	if set.Status.UpdateRevision != updateRev {
		return false
	}
	if set.Status.UpdatedReplicas < int32(topo.replicas-topo.partition) {
		return false
	}
	// ④ no in-flight in-place updates
	if satisfied, _, _ := updateExpectations.SatisfiedExpectations(getInstanceSetKey(set), updateRev); !satisfied {
		return false
	}
	// ⑤ observed snapshot all green
	for ord := topo.partition; ord < topo.replicas; ord++ {
		idx := ord - topo.startOrdinal
		if idx < 0 || idx >= len(replicas) {
			return false
		}
		inst := replicas[idx]
		if inst == nil || !isCreated(inst) || isTerminating(inst) {
			return false
		}
		if getInstanceRevision(inst) != updateRev {
			return false
		}
		if !isHealthy(inst) {
			return false
		}
		if inst.Status.ObservedGeneration < inst.Generation || instanceinplace.RecreatePodUpdatePending(inst) {
			return false
		}
	}
	return true
}

// refreshAllInstanceStates refreshes states for all instances and returns if any was modified
func (ssc *defaultStatefulInstanceSetControl) refreshAllInstanceStates(
	set *workloadsv1alpha2.RoleInstanceSet,
	instances []*workloadsv1alpha2.RoleInstance,
	updateRevisionName string,
) (bool, error) {
	var modified bool
	for _, instance := range instances {
		if instance == nil {
			continue
		}
		refreshed, duration, err := ssc.refreshInstanceState(set, instance, updateRevisionName)
		if err != nil {
			return false, err
		}
		if duration > 0 {
			durationStore.Push(getInstanceSetKey(set), duration)
		}
		if refreshed {
			modified = true
		}
	}
	return modified, nil
}

// progressOrderedReadyUnhealthyTarget updates only the first unhealthy
// OrderedReady target that has passed the stable-unhealthy window. The target
// may be a base instance or an in-range stale-revision surge instance. It
// returns nil when the normal readiness gate should remain in control.
func (ssc *defaultStatefulInstanceSetControl) progressOrderedReadyUnhealthyTarget(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	status *workloadsv1alpha2.RoleInstanceSetStatus,
	currentRevision *apps.ControllerRevision,
	updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision,
	instances []*workloadsv1alpha2.RoleInstance,
	replicas []*workloadsv1alpha2.RoleInstance,
	minReadySeconds int32,
	topo topology,
) error {
	if !topo.inRollout {
		return nil
	}
	target := orderedReadyCleanupTarget(set, replicas, topo, updateRevision.Name)
	if target == nil {
		return nil
	}

	cleanupTopo := topo
	cleanupTopo.partition = topo.position(getOrdinal(target))
	cleanupTopo.endOrdinal = cleanupTopo.partition + 1
	cleanupTopo.activeSurge = 0
	_, err := ssc.progressUpdate(ctx, set, status, currentRevision, updateRevision,
		revisions, instances, replicas, minReadySeconds, cleanupTopo)
	return err
}

// orderedReadyCleanupTarget returns the first unhealthy in-range instance that
// may be updated despite OrderedReady's readiness gate. The instance must be
// the first ordinal that blocks the monotonic loop, be an update target, and
// have been continuously unhealthy for stableUnhealthyDuration. In-range
// includes stale-revision surge slots, which otherwise cannot be recycled when
// OrderedReady stops before Phase C. Returning nil keeps the normal OrderedReady
// behavior.
func orderedReadyCleanupTarget(
	set *workloadsv1alpha2.RoleInstanceSet,
	replicas []*workloadsv1alpha2.RoleInstance,
	topo topology,
	updateRev string,
) *workloadsv1alpha2.RoleInstance {
	for ord := topo.startOrdinal; ord < topo.endOrdinal; ord++ {
		idx := ord - topo.startOrdinal
		if idx < 0 || idx >= len(replicas) || replicas[idx] == nil {
			return nil
		}
		inst := replicas[idx]
		if !isCreated(inst) {
			return nil
		}
		if isHealthy(inst) {
			continue
		}
		if ord < topo.partition || getInstanceRevision(inst) == updateRev || !isStablyUnhealthy(set, inst) {
			return nil
		}
		return inst
	}
	return nil
}

// processReplica processes a single replica instance.
// When monotonic is true (OrderedReady policy), instances are created one at a time:
// the loop exits after each creation and waits for the instance to become healthy
// before proceeding to the next.
// When monotonic is false (Parallel policy), all pending instances are created in a
// single reconcile pass and the loop continues without waiting.
func (ssc *defaultStatefulInstanceSetControl) processReplica(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	_ *workloadsv1alpha2.RoleInstanceSet,
	monotonic bool,
	replicas []*workloadsv1alpha2.RoleInstance,
	i int,
	status *workloadsv1alpha2.RoleInstanceSetStatus,
	_ int) (bool, bool, error) {

	// if the Instance is in pending create it
	if !isCreated(replicas[i]) {
		if err := ssc.instanceControl.CreateStatefulInstance(ctx, set, replicas[i]); err != nil {
			return false, false, err
		}
		// Increment CurrentReplicas and Replicas
		status.Replicas++
		if getInstanceRevision(replicas[i]) == set.Status.CurrentRevision {
			status.CurrentReplicas++
		}
		// In monotonic (OrderedReady) mode, exit after each creation and wait for
		// the instance to become healthy before creating the next one.
		// In non-monotonic (Parallel) mode, continue to create all replicas at once.
		if monotonic {
			return true, false, nil
		}
		return false, true, nil
	}

	// If we find an Instance that has not become healthy yet, block in monotonic
	// mode so that the next replica is not processed until this one is ready.
	if !isHealthy(replicas[i]) {
		klog.V(4).InfoS("InstanceSet waiting for unhealthy Instance to become healthy", "instanceSet", klog.KObj(set), "instance", klog.KObj(replicas[i]))
		if monotonic {
			pushUnhealthyRetry(set, replicas[i])
		}
		return monotonic, false, nil
	}

	return false, false, nil
}

// processCondemned processes a condemned instance for deletion
func (ssc *defaultStatefulInstanceSetControl) processCondemned(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	firstUnhealthyInstance *workloadsv1alpha2.RoleInstance,
	monotonic bool,
	condemned []*workloadsv1alpha2.RoleInstance,
	i int) (bool, error) {

	instance := condemned[i]
	if !isCreated(instance) {
		return false, nil
	}

	// The drain itself may have marked the instance NotReady before the hook was removed.
	preparingDelete := instancelifecycle.GetRoleInstanceLifecycleState(instance) == constants.RoleInstanceLifecycleStatePreparingDelete
	if monotonic && !preparingDelete && instance != firstUnhealthyInstance && !isHealthy(instance) {
		return true, nil
	}
	if isTerminating(instance) {
		// A KEP-527 preDelete drain runs while the reserved finalizer holds
		// the deleting RoleInstance. Keep OrderedReady serialization until
		// the object is gone, replacing the set-level hook wait.
		return monotonic && controllerutil.ContainsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer), nil
	}
	klog.V(2).InfoS("InstanceSet terminating condemned Instance", "instanceSet", klog.KObj(set), "instance", klog.KObj(instance))
	_, deleting, err := ssc.deleteInstance(set, instance)
	if err != nil {
		return monotonic, err
	}

	// Hold the next ordinal only while a preDelete drain can be in flight
	// behind the reserved finalizer; a plain deletion keeps main's one-pass
	// pacing for workloads that never opted into lifecycle hooks.
	return monotonic && (!deleting ||
		controllerutil.ContainsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer)), nil
}

// restoreRetainedInstances cancels a drain when the desired topology again
// includes the instance and a rolling update does not still need to replace it.
func (ssc *defaultStatefulInstanceSetControl) restoreRetainedInstances(
	replicas []*workloadsv1alpha2.RoleInstance, topo topology, updateRev string,
) error {
	for i, instance := range replicas {
		if !isCreated(instance) || isTerminating(instance) ||
			instancelifecycle.GetRoleInstanceLifecycleState(instance) != constants.RoleInstanceLifecycleStatePreparingDelete {
			continue
		}
		if topo.updatePending && i+topo.startOrdinal >= topo.partition && getInstanceRevision(instance) != updateRev {
			continue
		}
		if _, _, err := ssc.lifecycleControl.UpdateRoleInstanceLifecycle(instance, constants.RoleInstanceLifecycleStateNormal, true); err != nil {
			return err
		}
	}
	return nil
}

func (ssc *defaultStatefulInstanceSetControl) updateInstanceSetStatus(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	status *workloadsv1alpha2.RoleInstanceSetStatus) error {
	return ssc.statusUpdater.UpdateInstanceSetStatus(ctx, set, status)
}

// Helper types and functions

type descendingOrdinal []*workloadsv1alpha2.RoleInstance

func (o descendingOrdinal) Len() int {
	return len(o)
}

func (o descendingOrdinal) Swap(i, j int) {
	o[i], o[j] = o[j], o[i]
}

func (o descendingOrdinal) Less(i, j int) bool {
	return getOrdinal(o[i]) > getOrdinal(o[j])
}

// refreshInstanceState refreshes the state of an instance and returns if state was refreshed
func (ssc *defaultStatefulInstanceSetControl) refreshInstanceState(
	set *workloadsv1alpha2.RoleInstanceSet,
	instance *workloadsv1alpha2.RoleInstance,
	_ string,
) (bool, time.Duration, error) {
	opts := &instanceinplace.UpdateOptions{}
	opts = instanceinplace.SetOptionsDefaults(opts)

	// if instance is updating and completed, refresh its state
	if opts.CheckRoleInstanceUpdateCompleted(instance) == nil {
		if msg, ok := instancelifecycle.PendingHookHold(set, instance); ok {
			if err := ssc.lifecycleControl.ReleaseHookHold(instance, msg); err != nil {
				return false, 0, err
			}
		}
		result := ssc.inplaceControl.Refresh(instance, opts)
		if result.RefreshErr != nil {
			return false, 0, result.RefreshErr
		}
		// Only return modified=true when Refresh has remaining work (grace period delay).
		// Do NOT use getInstanceInPlaceUpdateDuration here, as it returns time.Since(conditionSetTime)
		// which is always > 0 for completed updates, causing perpetual modified=true and
		// permanently blocking the update loop from reaching remaining replicas.
		if result.DelayDuration > 0 {
			klog.V(2).InfoS("InstanceSet refreshed Instance state after in-place update",
				"instanceSet", klog.KObj(set), "instance", klog.KObj(instance),
				"delayDuration", result.DelayDuration)
			return true, result.DelayDuration, nil
		}
	}
	return false, 0, nil
}

// inPlaceUpdateInstance performs in-place update on an instance
func (ssc *defaultStatefulInstanceSetControl) inPlaceUpdateInstance(
	set *workloadsv1alpha2.RoleInstanceSet,
	instance *workloadsv1alpha2.RoleInstance,
	updateRevision *apps.ControllerRevision,
	revisions []*apps.ControllerRevision,
) (bool, error) {
	opts := &instanceinplace.UpdateOptions{}
	opts = instanceinplace.SetOptionsDefaults(opts)

	if set.Spec.UpdateStrategy.InPlaceUpdateStrategy != nil {
		opts.GracePeriodSeconds = set.Spec.UpdateStrategy.InPlaceUpdateStrategy.GracePeriodSeconds
	}

	// Find old revision for this instance
	currentRevisionName := getInstanceRevision(instance)
	var currentRevision *apps.ControllerRevision
	for _, rev := range revisions {
		if rev.Name == currentRevisionName {
			currentRevision = rev
			break
		}
	}

	// The revision template does not carry the set-level update strategy,
	// so the controller-owned snapshot must be re-stamped after every
	// propagated spec replacement — including the legacy-lifecycle in-place
	// path, whose template replacement would otherwise silently drop the
	// snapshot. Only RecreatePod requires stable port configuration.
	opts.RecreatePod = set.Spec.UpdateStrategy.Type == workloadsv1alpha2.RecreatePodUpdateStrategyType
	opts.PostPatchSpecFuncs = append(opts.PostPatchSpecFuncs, instancepolicy.PropagateControllerState(set))

	if currentRevision == nil {
		// If no current revision found, cannot perform in-place update
		return false, nil
	}

	if !ssc.inplaceControl.CanUpdateInPlace(currentRevision, updateRevision, opts) {
		return false, nil
	}

	// Perform in-place update
	if set.Spec.RoleInstanceTemplate.Lifecycle != nil &&
		set.Spec.RoleInstanceTemplate.Lifecycle.PreUpdate != nil {
		// Consume the released preUpdate grant atomically: the Updating
		// hook-state lands in the same metadata write as the mutation, so a
		// failed mutation leaves the grant available for the retry.
		opts.AdditionalFuncs = append(opts.AdditionalFuncs,
			roleinstancelifecycle.SetHookStateLabel(constants.RoleInstanceHookStateUpdating))
	}
	result := ssc.inplaceControl.Update(instance, currentRevision, updateRevision, opts)
	if result.UpdateErr != nil {
		return false, result.UpdateErr
	}

	if result.InPlaceUpdate {
		klog.V(2).InfoS("InstanceSet in-place updating Instance",
			"instanceSet", klog.KObj(set), "instance", klog.KObj(instance))
		updateExpectations.ExpectUpdated(getInstanceSetKey(set), updateRevision.Name, instance)

		// NOTE: Do NOT mutate instance.Labels in memory here. inplaceControl.Update
		// patched the API server (label + spec + condition Ready=False), but the
		// in-memory object we hold reflects the snapshot from the start of this
		// reconcile. If we forced the rev label here, shouldAdvanceCurrentRevision
		// would see "rev=updateRev AND isHealthy=true (stale Ready)" and could
		// erroneously advance status.CurrentRevision, which is exactly the
		// cascade behind the "rollout right after creation deletes everything"
		// bug. Next reconcile reads fresh state and sees both new rev and
		// updated condition, at which point advance can fire safely.
	}

	return result.InPlaceUpdate, nil
}

// deleteInstance deletes an instance and returns if it was actually deleted.
// KEP-527 preDelete is deliberately not gated here: the RoleInstance
// controller runs the hook while the reserved finalizer holds the deleting
// object, so the drain follows the deletion intent instead of preceding it.
func (ssc *defaultStatefulInstanceSetControl) deleteInstance(
	set *workloadsv1alpha2.RoleInstanceSet,
	instance *workloadsv1alpha2.RoleInstance,
) (bool, bool, error) {
	if isTerminating(instance) {
		return false, false, nil
	}
	if set.Spec.RoleInstanceTemplate.Lifecycle != nil &&
		set.Spec.RoleInstanceTemplate.Lifecycle.PreDelete != nil &&
		!controllerutil.ContainsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) {
		// The reserved finalizer is the preDelete enablement window. Deletion
		// cannot start before the RoleInstance controller installs it, or the
		// hook is skipped entirely. This covers scale-down and Recreate
		// rollouts alike: enabling preDelete in the same change as an update
		// must not delete instances before the finalizer exists.
		return false, false, nil
	}
	if blocked, err := ssc.prepareDelete(set, instance); err != nil || blocked {
		return false, false, err
	}

	// Finalizer-held RIs are deleted with Background propagation and a UID
	// precondition: the GC skips items already deleting without Foreground,
	// so any Foreground cascade above this instance completes only after the
	// preDelete drain.
	var deleteOptions []sigsclient.DeleteOption
	if controllerutil.ContainsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) {
		background := metav1.DeletePropagationBackground
		deleteOptions = append(deleteOptions,
			&sigsclient.DeleteOptions{
				PropagationPolicy: &background,
				Preconditions:     &metav1.Preconditions{UID: &instance.UID},
			})
	}
	err := ssc.instanceControl.DeleteStatefulInstance(set, instance, deleteOptions...)
	if err != nil {
		return false, false, err
	}

	return true, true, nil
}

func (ssc *defaultStatefulInstanceSetControl) prepareLifecycleUpdate(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	instance *workloadsv1alpha2.RoleInstance,
) (bool, error) {
	hookState := roleinstancelifecycle.HookState(instance)
	if hookState == constants.RoleInstanceHookStateUpdating {
		// Updating is durable authorization: preUpdate was already released,
		// so a mutation retry proceeds without a second acknowledgement.
		return false, nil
	}
	if hookState == constants.RoleInstanceHookStatePreDelete ||
		hookState == constants.RoleInstanceHookStateTerminating {
		// preDelete owns the instance until its drain finishes; an update
		// target in this state is deleting, so wait instead of racing it.
		return true, nil
	}
	var hook *workloadsv1alpha2.RoleInstanceLifecycleHook
	if set.Spec.RoleInstanceTemplate.Lifecycle != nil {
		hook = set.Spec.RoleInstanceTemplate.Lifecycle.PreUpdate
	}
	if hook == nil {
		// Without a preUpdate hook this controller writes no hook-state, so
		// there is nothing to arbitrate: per the KEP an update interrupts
		// recovery and never waits on the asynchronous postReady.
		return false, nil
	}
	if hookState == constants.RoleInstanceHookStatePreRecover ||
		hookState == constants.RoleInstanceHookStateRecovering ||
		hookState == constants.RoleInstanceHookStatePostReady {
		// An armed preUpdate supersedes the RoleInstance-owned state: the
		// update that follows is the operation that fixes the workload, and
		// waiting would stall the rollout on an executor that may never
		// acknowledge. Signal labels the preUpdate hook does not share are
		// cleared so the superseded executor stops watching them.
		if ssc.hookControl == nil {
			return false, nil
		}
		pods, err := ssc.lifecyclePods(ctx, instance)
		if err != nil {
			return true, err
		}
		// The superseded hooks come from the instance's effective snapshot:
		// its executor arms preRecover/postReady from spec.lifecycle, which
		// the snapshot sync keeps aligned with the set template.
		superseded := instance.Spec.Lifecycle
		if superseded == nil {
			superseded = set.Spec.RoleInstanceTemplate.Lifecycle
		}
		if err := ssc.hookControl.SupersedeHook(ctx, instance,
			constants.RoleInstanceHookStatePreUpdate, hook,
			[]*workloadsv1alpha2.RoleInstanceLifecycleHook{superseded.PreRecover, superseded.PostReady},
			pods); err != nil {
			return true, err
		}
		if ssc.recorder != nil {
			ssc.recorder.Eventf(set, corev1.EventTypeNormal, "LifecycleHookEntered",
				"preUpdate lifecycle hook entered for instance %s; it supersedes the %s state and waits for signal labels to be removed",
				instance.Name, hookState)
		}
		return true, nil
	}
	return ssc.prepareLifecycleHook(ctx, set, instance, hook, constants.RoleInstanceHookStatePreUpdate)
}

// cancelUntargetedPreUpdateHooks ends preUpdate for armed instances that are
// no longer update targets (a reverted or re-partitioned rollout). The signals
// are removed and the state is cleared: a cancelled hook must leave no
// authorization behind, or a later unrelated update would consume it without
// a fresh acknowledgement from the executor. Without this, a reverted update
// leaves the instance drained and holding a stale grant.
func (ssc *defaultStatefulInstanceSetControl) cancelUntargetedPreUpdateHooks(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	replicas []*workloadsv1alpha2.RoleInstance,
	targets []int,
) error {
	if ssc.hookControl == nil {
		return nil
	}
	var hook *workloadsv1alpha2.RoleInstanceLifecycleHook
	if set.Spec.RoleInstanceTemplate.Lifecycle != nil {
		hook = set.Spec.RoleInstanceTemplate.Lifecycle.PreUpdate
	}
	if hook == nil {
		return nil
	}
	targetSet := make(map[int]bool, len(targets))
	for _, idx := range targets {
		targetSet[idx] = true
	}
	for i := range replicas {
		instance := replicas[i]
		if instance == nil || targetSet[i] || isTerminating(instance) {
			continue
		}
		if roleinstancelifecycle.HookState(instance) != constants.RoleInstanceHookStatePreUpdate {
			continue
		}
		pods, err := ssc.lifecyclePods(ctx, instance)
		if err != nil {
			return err
		}
		if err := ssc.hookControl.CancelHook(ctx, instance, "", hook, pods); err != nil {
			return err
		}
		if ssc.recorder != nil {
			ssc.recorder.Eventf(set, corev1.EventTypeNormal, "LifecycleHookCancelled",
				"preUpdate lifecycle hook cancelled for instance %s; it is no longer an update target",
				instance.Name)
		}
	}
	return nil
}

func (ssc *defaultStatefulInstanceSetControl) prepareLifecycleHook(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	instance *workloadsv1alpha2.RoleInstance,
	hook *workloadsv1alpha2.RoleInstanceLifecycleHook,
	state constants.RoleInstanceLifecycleHookStateType,
) (bool, error) {
	if ssc.hookControl == nil || hook == nil {
		return false, nil
	}
	pods, err := ssc.lifecyclePods(ctx, instance)
	if err != nil {
		return true, err
	}
	if roleinstancelifecycle.HookState(instance) != state {
		if err := ssc.hookControl.EnterHook(ctx, instance, state, hook, pods); err != nil {
			return true, err
		}
		if ssc.recorder != nil {
			ssc.recorder.Eventf(set, corev1.EventTypeNormal, "LifecycleHookEntered",
				"%s lifecycle hook entered for instance %s; waiting for signal labels to be removed",
				state, instance.Name)
		}
		return true, nil
	}
	if !roleinstancelifecycle.HookReleased(instance, hook) {
		if err := ssc.hookControl.SyncRuntimeLabels(ctx, instance, set.Spec.RoleInstanceTemplate.Lifecycle, pods); err != nil {
			return true, err
		}
		return true, nil
	}
	if err := ssc.hookControl.SyncRuntimeLabels(ctx, instance, set.Spec.RoleInstanceTemplate.Lifecycle, pods); err != nil {
		return true, err
	}
	// The released hook is the grant. The mutation that consumes it writes
	// the Updating state atomically (see inPlaceUpdateInstance); Recreate
	// deletes the instance, so the grant dies with the object. A grant that
	// is never consumed is cancelled by cancelUntargetedPreUpdateHooks.
	return false, nil
}

func (ssc *defaultStatefulInstanceSetControl) lifecyclePods(
	ctx context.Context,
	instance *workloadsv1alpha2.RoleInstance,
) ([]*corev1.Pod, error) {
	if ssc.client == nil {
		return nil, nil
	}
	podList := &corev1.PodList{}
	if err := ssc.client.List(ctx, podList,
		sigsclient.InNamespace(instance.Namespace),
		sigsclient.MatchingLabels{constants.RoleInstanceNameLabelKey: instance.Name},
	); err != nil {
		return nil, err
	}
	pods := make([]*corev1.Pod, 0, len(podList.Items))
	for i := range podList.Items {
		if !metav1.IsControlledBy(&podList.Items[i], instance) {
			// The name label alone can match foreign or leftover Pods; only
			// controller-owned members participate in the protocol.
			continue
		}
		pods = append(pods, &podList.Items[i])
	}
	return pods, nil
}

func (ssc *defaultStatefulInstanceSetControl) prepareDelete(set *workloadsv1alpha2.RoleInstanceSet, instance *workloadsv1alpha2.RoleInstance) (bool, error) {
	if set.Spec.Lifecycle == nil || set.Spec.Lifecycle.PreDelete == nil || isTerminating(instance) {
		return false, nil
	}
	hook := set.Spec.Lifecycle.PreDelete
	if instancelifecycle.GetRoleInstanceLifecycleState(instance) != constants.RoleInstanceLifecycleStatePreparingDelete {
		_, _, err := ssc.lifecycleControl.UpdateRoleInstanceLifecycle(instance, constants.RoleInstanceLifecycleStatePreparingDelete, hook.MarkNotReady)
		return true, err
	}
	return instancelifecycle.IsRoleInstanceHooked(hook, instance), nil
}
