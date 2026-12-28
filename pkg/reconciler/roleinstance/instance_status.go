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

package roleinstance

import (
	"context"
	"fmt"
	"slices"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	inplace "sigs.k8s.io/rbgs/pkg/inplace/instance"
	instancecore "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/core"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/lifecycle"
	synccontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/sync"
	instanceutils "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

var initialBatchSize = 3

// StatusUpdater is interface for updating CloneSet status.
type StatusUpdater interface {
	UpdateInstanceStatus(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus, pods []*v1.Pod) error
}

func newStatusUpdater(c client.Client, readers ...client.Reader) StatusUpdater {
	reader := client.Reader(c)
	if len(readers) > 0 && readers[0] != nil {
		reader = readers[0]
	}
	return &realStatusUpdater{Client: c, apiReader: reader, lifecycleControl: lifecycle.New(c)}
}

type realStatusUpdater struct {
	client.Client
	apiReader        client.Reader
	lifecycleControl lifecycle.Interface
}

func (r *realStatusUpdater) UpdateInstanceStatus(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus, pods []*v1.Pod) error {
	operations := *newStatus
	observed := r.calculateStatus(instance, newStatus, newStatus.Conditions, pods)
	observed.operations = &operations
	for _, pod := range pods {
		// Only desired members attribute the Ready snapshot to a group, as in the
		// wave drain checks: a scale-in surplus Pod that predates the completion
		// must not keep the completed wave alive once the recreated group is Ready.
		if !synccontrol.IsDesiredMember(instance, pod) {
			continue
		}
		if observed.oldestPodCreation == nil || pod.CreationTimestamp.Before(observed.oldestPodCreation) {
			observed.oldestPodCreation = pod.CreationTimestamp.DeepCopy()
		}
	}
	var updateStatusErr error
	if r.inconsistentStatus(instance, newStatus) {
		updateStatusErr = r.updateStatus(ctx, instance, newStatus, observed)
	}
	updatePodsConditionErr := r.updatePodsLifeCycle(ctx, instance, pods)
	return utilerrors.NewAggregate([]error{updateStatusErr, updatePodsConditionErr})
}

// controllerOwnedConditionTypes returns the stable set of condition types whose
// values in newStatus.Conditions take precedence over whatever is in the live object.
// All other condition types are considered externally-owned and must be carried
// forward from the freshly-fetched clone on every status update.
//
// NOTE: Do NOT derive this set from newStatus.Conditions at call time. By the
// point this function is called, setInstanceConditions has already appended
// externally-owned conditions copied from the live object into newStatus.Conditions.
// Deriving the set dynamically would therefore misclassify those external types as
// owned, silently clobbering concurrent writes from other controllers.
//
// The rule for inclusion is:
//   - Ready and AllPodsReady are generated fresh each reconcile.
//   - FailedScale and FailedUpdate are generated when the corresponding operation
//     reports a failure. Their absence means no failure was reported in this
//     reconcile: the operation succeeded or was not attempted. Either way,
//     setInstanceConditions drops stale copies from the live object.
//   - Restarting has an explicit lifecycle: it is set when a restart wave starts,
//     flips to False (RestartCompleted) when the wave completes (all pre-restart
//     Pods are gone, see sync.releaseCompletedRestartWave), and is dropped when
//     the instance becomes Ready.
//   - RoleInstanceInPlaceUpdateReady and RoleInstanceCustomReady are written by
//     external controllers, but setInstanceConditions always copies them from
//     instance.Status into newStatus (via getInstanceInplaceUpdateReadyCondition and
//     the custom-condition passthrough). They are therefore already present in
//     newStatus.Conditions, so they must be listed here to prevent a duplicate entry
//     being appended from the live clone.
func controllerOwnedConditionTypes() sets.Set[workloadsv1alpha2.RoleInstanceConditionType] {
	return sets.New[workloadsv1alpha2.RoleInstanceConditionType](
		// Computed by this controller on every reconcile.
		workloadsv1alpha2.RoleInstanceReady,
		workloadsv1alpha2.RoleInstanceAllPodsReady,
		workloadsv1alpha2.RoleInstanceFailedScale,
		workloadsv1alpha2.RoleInstanceFailedUpdate,
		workloadsv1alpha2.RoleInstanceRestarting,
		// Written externally but always copied into newStatus by setInstanceConditions,
		// so they are already present and must not be appended again from the live clone.
		workloadsv1alpha2.RoleInstanceInPlaceUpdateReady,
		workloadsv1alpha2.RoleInstanceCustomReady,
		workloadsv1alpha2.RoleInstanceProgressing,
	)
}

// controllerFailureConditionTypes returns failure conditions whose absence from
// the freshly computed conditions means the corresponding operation did not
// report a failure in this reconcile. The operation may have succeeded or may
// not have been attempted. These conditions must not be carried forward from
// the live object; otherwise a transient FailedScale/FailedUpdate condition
// would remain True after recovery.
func controllerFailureConditionTypes() sets.Set[workloadsv1alpha2.RoleInstanceConditionType] {
	return sets.New[workloadsv1alpha2.RoleInstanceConditionType](
		workloadsv1alpha2.RoleInstanceFailedScale,
		workloadsv1alpha2.RoleInstanceFailedUpdate,
	)
}

// Pod and operation observations stay fixed across status-write retries. The
// budget and in-place readiness gate come from the RoleInstance being written.
type instanceConditionInputs struct {
	// Status calculation replaces baseline maps. Keep the operation results
	// separate from pruning and first-Ready snapshots on stale writes.
	operations            *workloadsv1alpha2.RoleInstanceStatus
	pods                  []*v1.Pod
	podsReady             *workloadsv1alpha2.RoleInstanceCondition
	operationConditions   []workloadsv1alpha2.RoleInstanceCondition
	insufficientResources string
	// oldestPodCreation is the earliest creation time among the observed desired
	// members (see synccontrol.IsDesiredMember). A
	// Ready snapshot that contains a Pod created before a restart wave was
	// recorded as completed still describes the drained group.
	oldestPodCreation *metav1.Time
}

// A repair of a converged generation must keep restart detection armed.
func alreadyConvergedAt(instance *workloadsv1alpha2.RoleInstance, target string) bool {
	previous := &instance.Status
	return previous.ObservedGeneration == instance.Generation &&
		previous.CurrentRevision == target && previous.UpdateRevision == target
}

// gangReplacementPlan returns the committed replacement plan for status
// calculations. The plan carried on newStatus was refreshed from the API by
// Scale, so it is authoritative even when the Pod informer snapshot is stale or
// when Scale has just cleared a completed plan.
func gangReplacementPlan(instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus) *workloadsv1alpha2.GangReplacementStatus {
	if newStatus != nil {
		return newStatus.GangReplacement
	}
	return synccontrol.GangReplacementPlan(instance)
}

// gangReplacementBlocksCompletion reports whether a rollback target that
// already matches the observed Pods must still wait for an outstanding gang
// replacement plan. The same check gates the status counts and the phase
// completion latch, so a failed DELETE cannot release rollout capacity or
// advance the latch while the replacement is in progress.
func gangReplacementBlocksCompletion(instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus) bool {
	return gangReplacementPlan(instance, newStatus) != nil &&
		newStatus.CurrentRevision == newStatus.UpdateRevision &&
		!alreadyConvergedAt(instance, newStatus.UpdateRevision)
}

func (r *realStatusUpdater) calculateStatus(instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus,
	operations []workloadsv1alpha2.RoleInstanceCondition, pods []*v1.Pod) instanceConditionInputs {
	coreControl := instancecore.New(instance)
	componentStatuses := make(map[string]workloadsv1alpha2.RoleInstanceComponentStatus)
	plan := gangReplacementPlan(instance, newStatus)
	// On rollback the target can already be current. Require the counts
	// below to confirm completion while a replacement plan is outstanding.
	if gangReplacementBlocksCompletion(instance, newStatus) {
		newStatus.CurrentRevision = ""
	}

	for _, pod := range pods {
		componentStatus := componentStatuses[instanceutils.GetPodComponentName(pod)]
		componentStatus.Size++
		ready := coreControl.IsPodUpdateReady(pod, 0)
		if ready {
			componentStatus.ReadyReplicas++
			componentStatus.AvailableReplicas++
		}
		if instanceutils.IsPodScheduled(pod) {
			componentStatus.ScheduledReplicas++
		}
		// Selected members can still serve traffic after a failed DELETE, but
		// they must not release rollout capacity even at the target revision.
		selected := plan != nil && plan.Members[pod.Name] == string(pod.UID)
		if !selected && instanceutils.EqualToRevisionHash("", pod, newStatus.UpdateRevision) {
			componentStatus.UpdatedReplicas++
			if ready {
				componentStatus.UpdatedReadyReplicas++
			}
		}
		componentStatuses[instanceutils.GetPodComponentName(pod)] = componentStatus
	}

	var (
		newStatusUpdatedReplicas int32
		newStatusReplicas        = int32(len(pods))
		componentSize            int32
	)
	newStatus.ComponentStatuses = make([]workloadsv1alpha2.RoleInstanceComponentStatus, len(instance.Spec.Components))
	for i, component := range instance.Spec.Components {
		newStatus.ComponentStatuses[i] = componentStatuses[component.Name]
		newStatus.ComponentStatuses[i].Name = component.Name
		newStatusUpdatedReplicas += componentStatuses[component.Name].UpdatedReplicas
		componentSize += *component.Size
	}
	if newStatusUpdatedReplicas == newStatusReplicas && newStatusReplicas == componentSize {
		// A committed gang replacement still owns the rollout: a stale Pod
		// snapshot must not declare the target revision current before the
		// replacement plan clears.
		if plan == nil {
			newStatus.CurrentRevision = newStatus.UpdateRevision
		}
		// Garbage-collect baselines for pods that no longer exist, and prune
		// container entries whose container is missing from the active Pod or
		// whose RestartCount dropped below the recorded baseline (proving the
		// Pod was recreated with the same name).
		// Keep valid baselines for existing pods so expected restarts (from
		// in-place updates or pre-Ready startup under activateAfter=Ready)
		// remain protected against false recreation on subsequent reconciles.
		if baselines := deepCopyBaselines(newStatus.GetRestartContainerBaselines()); baselines != nil {
			activePods := make(map[string]*v1.Pod, len(pods))
			for _, pod := range pods {
				activePods[pod.Name] = pod
			}
			for podName, containerBaselines := range baselines {
				pod, exists := activePods[podName]
				if !exists {
					delete(baselines, podName)
					continue
				}
				restartCounts := make(map[string]int32, len(pod.Status.ContainerStatuses))
				for _, cs := range pod.Status.ContainerStatuses {
					restartCounts[cs.Name] = cs.RestartCount
				}
				for cName, baseline := range containerBaselines {
					if rc, ok := restartCounts[cName]; !ok || rc < baseline.RestartCount ||
						(baseline.PodUID != "" && baseline.PodUID != pod.UID) {
						delete(containerBaselines, cName)
					}
				}
				if len(containerBaselines) == 0 {
					delete(baselines, podName)
				}
			}
			newStatus.SetRestartContainerBaselines(baselines)
		}
	}
	inputs := r.setInstanceConditions(instance, newStatus, operations, pods)
	// Under activateAfter=Ready, when an unarmed generation becomes Ready for the
	// first time, record any container that already restarted before Ready so
	// arming does not immediately trigger a delayed whole-instance recreation on
	// the next reconcile (which would also race with RoleInstanceSet advancing
	// maxUnavailable rollouts).
	if newStatus.LastReadyGeneration == instance.Generation &&
		shouldRecordReadyRestartBaselines(instance, newStatus.Conditions) {
		recordReadyRestartBaselines(newStatus, pods)
	}
	return inputs
}

func (r *realStatusUpdater) setInstanceConditions(instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus,
	operations []workloadsv1alpha2.RoleInstanceCondition, pods []*v1.Pod) instanceConditionInputs {
	conditions := make([]workloadsv1alpha2.RoleInstanceCondition, 0, len(instance.Status.Conditions)+1)
	for _, condition := range operations {
		// The blocker Progressing condition from this reconcile is finalized below;
		// appending it here as well would duplicate the entry.
		if condition.Type == workloadsv1alpha2.RoleInstanceProgressing {
			continue
		}
		conditions = append(conditions, condition)
	}
	podsReadyCondition := r.getInstancePodsReadyCondition(instance)
	if podsReadyCondition != nil {
		podsReadyCondition.LastTransitionTime = preserveConditionTransitionTime(
			instance.Status.Conditions, workloadsv1alpha2.RoleInstanceAllPodsReady, podsReadyCondition.Status)
	}
	instanceReadyCondition := getInstanceReadyCondition(
		instance,
		podsReadyCondition,
		r.getInstanceInplaceUpdateReadyCondition(instance),
	)
	instanceReadyCondition.LastTransitionTime = preserveConditionTransitionTime(
		instance.Status.Conditions, workloadsv1alpha2.RoleInstanceReady, instanceReadyCondition.Status)
	conditions = append(conditions, instanceReadyCondition)
	if instance.Spec.ReadyPolicy == workloadsv1alpha2.RoleInstanceReadyOnAllPodReady && podsReadyCondition != nil {
		conditions = append(conditions, *podsReadyCondition)
	}
	instanceReady := instanceReadyCondition.Status == v1.ConditionTrue
	// Latch readiness only after the target revision converges, not from old Pods.
	// The latch keeps recovery armed if this generation later becomes NotReady.
	if instanceReady && newStatus.UpdateRevision != "" && newStatus.CurrentRevision == newStatus.UpdateRevision {
		newStatus.LastReadyGeneration = instance.Generation
	}
	// Clear the completed Restarting condition (False/RestartCompleted) when the
	// instance becomes Ready, whether it was propagated by syncInstance or would
	// be carried forward from the live object below. An in-progress wave
	// (Restarting=True) must survive a Ready pod snapshot: a trigger can fire
	// while the snapshot is still Ready (for example a container restart), and
	// dropping the condition there would disarm the wave that just started.
	if instanceReady {
		filtered := make([]workloadsv1alpha2.RoleInstanceCondition, 0, len(conditions))
		for _, c := range conditions {
			if c.Type == workloadsv1alpha2.RoleInstanceRestarting && c.Status != v1.ConditionTrue {
				continue
			}
			filtered = append(filtered, c)
		}
		conditions = filtered
	}

	resources := insufficientResourcesMessage(pods)
	progressing := computeInstanceProgressingCondition(instance, newStatus.Phase, instanceReady, operations, resources)
	progressing.LastTransitionTime = preserveConditionTransitionTime(
		instance.Status.Conditions, workloadsv1alpha2.RoleInstanceProgressing, progressing.Status)
	conditions = append(conditions, progressing)

	innerConditionTypes := sets.New[workloadsv1alpha2.RoleInstanceConditionType]()
	for _, c := range conditions {
		innerConditionTypes.Insert(c.Type)
	}
	failureConditionTypes := controllerFailureConditionTypes()
	var customInstanceConditions []workloadsv1alpha2.RoleInstanceCondition
	for _, c := range instance.Status.Conditions {
		if failureConditionTypes.Has(c.Type) {
			// FailedScale and FailedUpdate are computed by this controller. When
			// they are absent from this reconcile's conditions, the corresponding
			// operation did not report a failure: it succeeded or was not attempted.
			// Drop the stale live condition instead of carrying it forward.
			continue
		}
		if !innerConditionTypes.Has(c.Type) {
			// Clear Restarting condition when instance becomes Ready
			if c.Type == workloadsv1alpha2.RoleInstanceRestarting && instanceReady {
				continue
			}
			customInstanceConditions = append(customInstanceConditions, c)
		}
	}
	conditions = append(conditions, customInstanceConditions...)
	newStatus.Conditions = conditions
	return instanceConditionInputs{pods: pods, podsReady: podsReadyCondition, operationConditions: operations, insufficientResources: resources}
}

// shouldRecordReadyRestartBaselines reports whether this reconcile is newly
// transitioning an unarmed activateAfter=Ready instance into the Ready state
// for its current generation. Only on this transition should pre-Ready container
// restarts be snapshotted into baselines so arming does not immediately trigger
// a delayed recreation from historical startup restarts.
func shouldRecordReadyRestartBaselines(instance *workloadsv1alpha2.RoleInstance, conditions []workloadsv1alpha2.RoleInstanceCondition) bool {
	if instance.Spec.GetRestartPolicy() != workloadsv1alpha2.RecreateRoleInstanceOnPodRestart {
		return false
	}
	if instance.Spec.GetRestartPolicyConfig().GetActivateAfter() != workloadsv1alpha2.RestartPolicyActivateAfterReady {
		return false
	}
	if instance.Status.LastReadyGeneration >= instance.Generation {
		return false
	}
	// If the instance was already Ready (e.g. upgraded object with
	// LastReadyGeneration == 0) or already armed via a recent restart, or if
	// Scale() just started a restart wave on this same reconcile, do not absorb
	// container restarts as baselines.
	if hasConditionTrue(instance.Status.Conditions, workloadsv1alpha2.RoleInstanceReady) {
		return false
	}
	if hasConditionTrue(conditions, workloadsv1alpha2.RoleInstanceRestarting) {
		return false
	}
	if synccontrol.HasRecentRestart(instance) {
		return false
	}
	return true
}

// recordReadyRestartBaselines records any container that already restarted
// before the instance first became Ready into RestartContainerBaselines (and
// mirrors to legacy InPlaceUpdateContainerBaselines) with its current
// RestartCount and ImageID. Because ImageID matches, isContainerRestartExpected
// grants zero extra restart allowance: existing pre-Ready restarts will not
// trigger recreation, while any subsequent crash (RestartCount > baseline)
// still triggers full instance recreation.
func recordReadyRestartBaselines(newStatus *workloadsv1alpha2.RoleInstanceStatus, pods []*v1.Pod) {
	baselines := deepCopyBaselines(newStatus.GetRestartContainerBaselines())
	changed := false
	for _, pod := range pods {
		if pod.Annotations != nil && pod.Annotations[constants.RestartTriggerPolicyAnnotationKey] == constants.RestartTriggerPolicyIgnore {
			continue
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.RestartCount == 0 {
				continue
			}
			if baselines == nil {
				baselines = make(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline)
			}
			podBaselines := baselines[pod.Name]
			if podBaselines == nil {
				podBaselines = make(map[string]workloadsv1alpha2.ContainerUpdateBaseline)
				baselines[pod.Name] = podBaselines
			}
			podBaselines[cs.Name] = workloadsv1alpha2.ContainerUpdateBaseline{
				RestartCount: cs.RestartCount,
				ImageID:      cs.ImageID,
				PodUID:       pod.UID,
			}
			changed = true
		}
	}
	if changed {
		newStatus.SetRestartContainerBaselines(baselines)
	}
}

func hasConditionTrue(conditions []workloadsv1alpha2.RoleInstanceCondition, condType workloadsv1alpha2.RoleInstanceConditionType) bool {
	for _, c := range conditions {
		if c.Type == condType && c.Status == v1.ConditionTrue {
			return true
		}
	}
	return false
}

// hasRestartingCondition reports whether conditions carry a Restarting entry in
// any state: an in-progress wave (True) or a completed one (False). Both hold
// off missing-member detection while replacements are created.
func hasRestartingCondition(conditions []workloadsv1alpha2.RoleInstanceCondition) bool {
	for _, c := range conditions {
		if c.Type == workloadsv1alpha2.RoleInstanceRestarting {
			return true
		}
	}
	return false
}

// hasLiveRestartGuard reports whether the live budget status carries a wave
// guard: a budgeted wave always records a GroupRestartRevision, and any live
// Restarting condition guards wave effects even without one, as written by the
// restart-effects merge when a spec edit enables the budget after an
// unbudgeted wave already issued its Pod deletions.
func hasLiveRestartGuard(liveBudget *workloadsv1alpha2.RoleInstanceStatus) bool {
	return liveBudget.GroupRestartRevision != "" || hasRestartingCondition(liveBudget.Conditions)
}

func (r *realStatusUpdater) getInstancePodsReadyCondition(instance *workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.RoleInstanceCondition {
	policy := instance.Spec.ReadyPolicy
	if policy == "" {
		policy = workloadsv1alpha2.RoleInstanceReadyOnAllPodReady
	}
	switch policy {
	case workloadsv1alpha2.RoleInstanceReadyOnAllPodReady:
		return r.getAllReadyCondition(instance)
	case workloadsv1alpha2.RoleInstanceReadyPolicyTypeNone:
		return nil
	default:
		return r.getAllReadyCondition(instance)
	}
}

func (r *realStatusUpdater) getAllReadyCondition(instance *workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.RoleInstanceCondition {
	readyCondition := &workloadsv1alpha2.RoleInstanceCondition{
		Type:               workloadsv1alpha2.RoleInstanceAllPodsReady,
		LastTransitionTime: metav1.NewTime(time.Now()),
		Status:             v1.ConditionFalse,
	}
	coreControl := instancecore.New(instance)
	pods, err := r.getExpectOwnedPods(instance)
	if err != nil {
		readyCondition.Message = err.Error()
		return readyCondition
	}
	for _, pod := range pods {
		if !coreControl.IsPodUpdateReady(pod, 0) {
			readyCondition.Message = fmt.Sprintf("instance need all pods to be ready, "+
				"but %v is in notready condition", klog.KObj(pod))
			readyCondition.Reason = "AtLeastOnePodNotReady"
			return readyCondition
		}
	}
	readyCondition.Status = v1.ConditionTrue
	readyCondition.Reason = "PodsReady"
	readyCondition.Message = "Ready"
	return readyCondition
}

func (r *realStatusUpdater) getExpectOwnedPods(instance *workloadsv1alpha2.RoleInstance) ([]*v1.Pod, error) {
	var pods []*v1.Pod
	for _, component := range instance.Spec.Components {
		size := *component.Size
		for i := 0; i < int(size); i++ {
			pod := new(v1.Pod)
			if err := r.Get(context.TODO(), client.ObjectKey{
				Namespace: instance.Namespace,
				Name: instanceutils.FormatComponentPodName(instance.Name, component.Name, int32(i),
					instance.GetRoleTemplateType()),
			}, pod); err != nil {
				return nil, err
			}
			// A recreated instance can encounter a same-name Pod left behind
			// by its previous UID while garbage collection is still pending.
			if !metav1.IsControlledBy(pod, instance) {
				return nil, fmt.Errorf("pod %s is not controlled by RoleInstance %s (UID %s)",
					klog.KObj(pod), klog.KObj(instance), instance.UID)
			}
			if pod.DeletionTimestamp != nil {
				return nil, fmt.Errorf("pod %s is terminating", klog.KObj(pod))
			}
			pods = append(pods, pod)
		}
	}
	return pods, nil
}

func (r *realStatusUpdater) getInstanceInplaceUpdateReadyCondition(instance *workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.RoleInstanceCondition {
	if !containsInstanceInplaceUpdateReadinessGates(instance) {
		return nil
	}
	for _, condition := range instance.Status.Conditions {
		if condition.Type == workloadsv1alpha2.RoleInstanceInPlaceUpdateReady {
			return &condition
		}
	}
	return &workloadsv1alpha2.RoleInstanceCondition{
		Type:               workloadsv1alpha2.RoleInstanceInPlaceUpdateReady,
		Status:             v1.ConditionFalse,
		LastTransitionTime: metav1.NewTime(time.Now()),
	}
}

func containsInstanceInplaceUpdateReadinessGates(instance *workloadsv1alpha2.RoleInstance) bool {
	for _, gate := range instance.Spec.ReadinessGates {
		if gate.ConditionType == workloadsv1alpha2.RoleInstanceInPlaceUpdateReady {
			return true
		}
	}
	return false
}

func getInstanceReadyCondition(instance *workloadsv1alpha2.RoleInstance, podsReady, inplace *workloadsv1alpha2.RoleInstanceCondition) workloadsv1alpha2.RoleInstanceCondition {
	instanceReady := workloadsv1alpha2.RoleInstanceCondition{
		Type:               workloadsv1alpha2.RoleInstanceReady,
		Status:             v1.ConditionFalse,
		LastTransitionTime: metav1.NewTime(time.Now()),
	}
	if instance.Status.RestartBudgetExhausted {
		instanceReady.ObservedGeneration = instance.Generation
		instanceReady.Reason = synccontrol.GroupRestartBudgetExceeded
		instanceReady.Message = synccontrol.GroupRestartBudgetMessage
		return instanceReady
	}
	if containsInstanceInplaceUpdateReadinessGates(instance) {
		if inplace != nil {
			if inplace.Status == v1.ConditionFalse {
				instanceReady.Reason = "InplaceUpdateNotReady"
				instanceReady.Message = "NotReady"
				return instanceReady
			}
		} else {
			instanceReady.Reason = "ReadinessGatesNotReady"
			instanceReady.Message = fmt.Sprintf("corresponding condition of pod readiness gate \"%s\" does not exist.",
				workloadsv1alpha2.RoleInstanceInPlaceUpdateReady)
			return instanceReady
		}
	}
	if podsReady != nil && podsReady.Status == v1.ConditionFalse {
		instanceReady.Reason = "PodsNotReady"
		instanceReady.Message = "NotReady"
		return instanceReady
	}
	instanceReady.Status = v1.ConditionTrue
	instanceReady.Reason = "Ready"
	return instanceReady
}

func (r *realStatusUpdater) inconsistentStatus(instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus) bool {
	oldStatus := instance.Status
	if newStatus.ObservedGeneration > oldStatus.ObservedGeneration ||
		newStatus.Phase != oldStatus.Phase ||
		newStatus.LabelSelector != oldStatus.LabelSelector ||
		newStatus.CurrentRevision != oldStatus.CurrentRevision ||
		newStatus.UpdateRevision != oldStatus.UpdateRevision ||
		newStatus.RestartCount != oldStatus.RestartCount ||
		newStatus.LastReadyGeneration != oldStatus.LastReadyGeneration ||
		newStatus.LastPhaseCompleteGeneration != oldStatus.LastPhaseCompleteGeneration ||
		inconsistentRestartTime(oldStatus.LastRestartTime, newStatus.LastRestartTime) {
		return true
	}
	if len(oldStatus.ComponentStatuses) != len(newStatus.ComponentStatuses) {
		return true
	}
	for i := range newStatus.ComponentStatuses {
		if inconsistentComponentStatus(oldStatus.ComponentStatuses[i], newStatus.ComponentStatuses[i]) {
			return true
		}
	}
	if inconsistentCondition(oldStatus.Conditions, newStatus.Conditions) {
		return true
	}
	// Old CRDs prune the new field; compare effective values to avoid repeated writes.
	return inconsistentBaselines(oldStatus.GetRestartContainerBaselines(), newStatus.GetRestartContainerBaselines()) ||
		inconsistentBaselines(oldStatus.InPlaceUpdateContainerBaselines, newStatus.InPlaceUpdateContainerBaselines)
}

// inconsistentBaselines checks whether a container baseline map has changed.
func inconsistentBaselines(old, new map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline) bool {
	if len(old) != len(new) {
		return true
	}
	for podName, oldContainers := range old {
		newContainers, ok := new[podName]
		if !ok || len(oldContainers) != len(newContainers) {
			return true
		}
		for cName, oldBaseline := range oldContainers {
			newBaseline, exists := newContainers[cName]
			if !exists || oldBaseline.RestartCount != newBaseline.RestartCount ||
				oldBaseline.ImageID != newBaseline.ImageID || oldBaseline.PodUID != newBaseline.PodUID {
				return true
			}
		}
	}
	return false
}

// inconsistentRestartTime checks whether LastRestartTime has changed.
func inconsistentRestartTime(old, new *metav1.Time) bool {
	if old == nil && new == nil {
		return false
	}
	if old == nil || new == nil {
		return true
	}
	return !old.Equal(new)
}

// restartTrackingChanged detects whether updateRestartTracking ran this reconcile.
// It returns true when newLastRestartTime differs from BOTH the informer-cached
// value and the live API value, indicating an intentional write by updateRestartTracking
// (which sets metav1.Now(), producing a timestamp that differs from both stale sources).
func restartTrackingChanged(newLastRestartTime, instanceLastRestartTime, liveLastRestartTime *metav1.Time) bool {
	return newLastRestartTime != nil &&
		(instanceLastRestartTime == nil ||
			!newLastRestartTime.Equal(instanceLastRestartTime)) &&
		(liveLastRestartTime == nil ||
			!newLastRestartTime.Equal(liveLastRestartTime))
}

func inconsistentComponentStatus(oldRoleStatus, newRoleStatus workloadsv1alpha2.RoleInstanceComponentStatus) bool {
	return oldRoleStatus.Size != newRoleStatus.Size ||
		oldRoleStatus.Name != newRoleStatus.Name ||
		oldRoleStatus.ReadyReplicas != newRoleStatus.ReadyReplicas ||
		oldRoleStatus.UpdatedReadyReplicas != newRoleStatus.UpdatedReadyReplicas ||
		oldRoleStatus.AvailableReplicas != newRoleStatus.AvailableReplicas ||
		oldRoleStatus.UpdatedReplicas != newRoleStatus.UpdatedReplicas
}

func inconsistentCondition(oldConditions, newConditions []workloadsv1alpha2.RoleInstanceCondition) bool {
	if len(oldConditions) != len(newConditions) {
		return true
	}
	oldConditionMap := make(map[workloadsv1alpha2.RoleInstanceConditionType]workloadsv1alpha2.RoleInstanceCondition, len(oldConditions))
	for _, c := range oldConditions {
		oldConditionMap[c.Type] = c
	}
	for _, c := range newConditions {
		old, ok := oldConditionMap[c.Type]
		if !ok {
			return true
		}
		if old.Status != c.Status ||
			old.Message != c.Message ||
			old.Reason != c.Reason ||
			old.ObservedGeneration != c.ObservedGeneration {
			return true
		}
	}
	return false
}

// A budget transaction can commit between Scale and a status write or retry.
// Refresh the dependent conditions against that same persisted budget.
func (r *realStatusUpdater) refreshBudgetDependentConditions(live *workloadsv1alpha2.RoleInstance, status *workloadsv1alpha2.RoleInstanceStatus,
	observed instanceConditionInputs) {
	ready := getInstanceReadyCondition(live, observed.podsReady, r.getInstanceInplaceUpdateReadyCondition(live))
	isReady := ready.Status == v1.ConditionTrue
	progressing := computeInstanceProgressingCondition(live, status.Phase, isReady, observed.operationConditions, observed.insufficientResources)
	for i := range status.Conditions {
		condition := &status.Conditions[i]
		switch condition.Type {
		case workloadsv1alpha2.RoleInstanceReady:
			*condition = ready
		case workloadsv1alpha2.RoleInstanceProgressing:
			*condition = progressing
		default:
			continue
		}
		condition.LastTransitionTime = preserveConditionTransitionTime(live.Status.Conditions, condition.Type, condition.Status)
	}
	status.LastReadyGeneration = max(status.LastReadyGeneration, live.Status.LastReadyGeneration)
	if isReady && status.UpdateRevision != "" && status.CurrentRevision == status.UpdateRevision {
		status.LastReadyGeneration = max(status.LastReadyGeneration, live.Generation)
	}
	// Ready was computed using the live in-place gate. Keep that writer's
	// fact rather than persisting the old snapshot's gate alongside it.
	replaceConditionFrom(&status.Conditions, live.Status.Conditions, workloadsv1alpha2.RoleInstanceInPlaceUpdateReady, nil)
}

// replaceConditionFrom removes all entries of typ from dst and appends the first
// matching entry from src that satisfies keep (or any entry of typ when keep is nil).
func replaceConditionFrom(
	dst *[]workloadsv1alpha2.RoleInstanceCondition,
	src []workloadsv1alpha2.RoleInstanceCondition,
	typ workloadsv1alpha2.RoleInstanceConditionType,
	keep func(workloadsv1alpha2.RoleInstanceCondition) bool,
) {
	*dst = slices.DeleteFunc(*dst, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
		return cond.Type == typ
	})
	for _, cond := range src {
		if cond.Type == typ && (keep == nil || keep(cond)) {
			*dst = append(*dst, cond)
			return
		}
	}
}

// needsLiveStatusRead reports whether a status write must read the RoleInstance
// from the API server instead of the informer cache, so restart bookkeeping
// and a committed gang replacement plan are never rolled back by a stale copy.
func (r *realStatusUpdater) needsLiveStatusRead(instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus, restartWrite bool) bool {
	return r.apiReader != nil && (restartWrite || newStatus.GangReplacement != nil || instance.Status.GangReplacement != nil)
}

// A first crash after cleanup can start a wave with no baselines left.
// Its Pod deletions still need to survive a concurrent spec update.
func startsUnbudgetedWave(instance *workloadsv1alpha2.RoleInstance, next *workloadsv1alpha2.RoleInstanceStatus) bool {
	return !synccontrol.HasRestartBudgetLifecycle(instance) &&
		hasConditionTrue(next.Conditions, workloadsv1alpha2.RoleInstanceRestarting) &&
		restartTrackingChanged(next.LastRestartTime, instance.Status.LastRestartTime, nil)
}

// The next reconcile may only see the replacement and cannot reconstruct
// the old Pod's identity. Retry transient rejections while we still have it.
func retryRestartStatus(err error, restartEffects bool) bool {
	// A timeout can follow a successful PUT. Each attempt reads fresh status
	// and merges the same operation results without repeating Pod deletions.
	return apierrors.IsConflict(err) || restartEffects && (apierrors.IsServiceUnavailable(err) ||
		apierrors.IsTooManyRequests(err) || apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err))
}

func (r *realStatusUpdater) updateStatus(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus,
	observed instanceConditionInputs) error {
	ownedTypes := controllerOwnedConditionTypes()
	budgetManaged := synccontrol.HasRestartBudgetLifecycle(instance)
	operations := observed.operations
	if operations == nil {
		operations = newStatus
	}
	restartEffects := startsUnbudgetedWave(instance, operations) || removesLegacyBaseline(&instance.Status, operations)
	retriable := func(err error) bool {
		return retryRestartStatus(err, restartEffects)
	}
	return retry.OnError(retry.DefaultBackoff, retriable, func() error {
		clone := &workloadsv1alpha2.RoleInstance{}
		reader := client.Reader(r.Client)
		if r.needsLiveStatusRead(instance, newStatus, budgetManaged || restartEffects) {
			reader = r.apiReader
		}
		if err := reader.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: instance.Name}, clone); err != nil {
			if apierrors.IsNotFound(err) {
				// Instance has been deleted; nothing to update.
				return nil
			}
			return err
		}
		// The informer snapshot may predate the first budget configuration.
		// Discover budget ownership from the fetched object as well.
		budgetManaged = budgetManaged || synccontrol.HasRestartBudgetLifecycle(clone)
		if budgetManaged || restartEffects {
			if handled, err := r.handleStaleRestartStatus(ctx, instance, clone, operations, restartEffects); handled {
				return err
			}
		}
		liveBudget := clone.Status
		// Snapshot the live custom conditions before overwriting clone.Status.
		// These are conditions not owned by this controller (e.g. RoleInstanceCustomReady
		// written by readiness/*, RoleInstanceInPlaceUpdateReady written by inplaceupdate/*).
		// They may have been updated concurrently between when we fetched instance at the
		// top of Reconcile and now, so we must carry them forward rather than silently
		// rolling them back via the precomputed newStatus.
		liveCustomConditions := make([]workloadsv1alpha2.RoleInstanceCondition, 0)
		for _, c := range clone.Status.Conditions {
			if !ownedTypes.Has(c.Type) && c.Type != workloadsv1alpha2.RoleInstanceDegraded {
				liveCustomConditions = append(liveCustomConditions, c)
			}
		}
		computed := newStatus.DeepCopy()
		if budgetManaged {
			if liveBudget.RestartBudgetExhausted != instance.Status.RestartBudgetExhausted {
				r.refreshBudgetDependentConditions(clone, computed, observed)
			}
			// Degraded is owned by the budget lifecycle. Preserve its live message
			// while exhausted (including drain progress), but discard stale copies
			// after recovery has committed.
			replaceConditionFrom(&computed.Conditions, liveBudget.Conditions, workloadsv1alpha2.RoleInstanceDegraded, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
				return liveBudget.RestartBudgetExhausted && cond.Status == v1.ConditionTrue && cond.Reason == synccontrol.GroupRestartBudgetExceeded
			})
			if hasLiveRestartGuard(&liveBudget) {
				// Budget acceptance and completion persist Restarting in their own
				// status transaction. Even if its response was lost, computed status
				// must not erase that guard or resurrect an already completed wave.
				// A wave that started while the instance was unbudgeted carries the
				// same guard without a GroupRestartRevision: the restart-effects
				// merge persists it after a spec edit enables the budget. Without
				// this arm, a stale Ready snapshot drops the completed guard, and the
				// missing-member fault it was holding off exhausts the freshly
				// enabled budget before replacements can start.
				ready := slices.ContainsFunc(computed.Conditions, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
					return cond.Type == workloadsv1alpha2.RoleInstanceReady && cond.Status == v1.ConditionTrue
				})
				// A completed wave (regular or budget recovery) is recorded from a
				// live read before the new group exists. A Ready computed from Pods
				// that predate it is the drained group seen through a lagging cache,
				// not the recreated group. CreationTimestamp and LastTransitionTime
				// are second-granular, so a drained Pod created in the same second as
				// the completion compares equal and counts as post-completion here.
				// That needs the Pod's creation, the wave start (LastRestartTime) and
				// its completion to share one second. The strict comparison is kept
				// on purpose: treating equal as pre-completion would let a replacement
				// group created in the completion's second pin the completed
				// condition, and any Restarting condition holds off missing-member
				// detection. Same boundary as hasPreRestartPods.
				replaceConditionFrom(&computed.Conditions, liveBudget.Conditions, workloadsv1alpha2.RoleInstanceRestarting, func(cond workloadsv1alpha2.RoleInstanceCondition) bool {
					return cond.Status == v1.ConditionTrue || !ready ||
						(synccontrol.IsCompletedRestartCondition(cond) && observed.oldestPodCreation != nil &&
							observed.oldestPodCreation.Before(&cond.LastTransitionTime))
				})
			}
		}
		restartTrackingModified := restartTrackingChanged(newStatus.LastRestartTime, instance.Status.LastRestartTime, liveBudget.LastRestartTime)
		preserveReadyStatus(&instance.Status, &liveBudget, computed, operations, restartTrackingModified)
		// A stale cleanup can conflict with a replacement's startup baseline.
		// Snapshot after merging only if this write first arms the live generation.
		// On retry, an already committed Ready must not absorb a later crash.
		if !restartTrackingModified && computed.LastReadyGeneration == clone.Generation &&
			shouldRecordReadyRestartBaselines(clone, computed.Conditions) {
			recordReadyRestartBaselines(computed, observed.pods)
		}
		clone.Status = *computed
		// The gang replacement plan is written by dedicated status patches
		// during Scale. Preserve the live value so a routine status write never
		// clears or rolls back a concurrently updated plan.
		clone.Status.GangReplacement = liveBudget.GangReplacement
		// These fields belong only to the budget lifecycle, including when the
		// informer snapshot does not know that budgeting has been enabled yet.
		clone.Status.GroupRestartCount = liveBudget.GroupRestartCount
		clone.Status.GroupRestartRevision = liveBudget.GroupRestartRevision
		clone.Status.RestartBudgetExhausted = liveBudget.RestartBudgetExhausted
		clone.Status.Conditions = append(clone.Status.Conditions, liveCustomConditions...)
		clone.Status.LastPhaseCompleteGeneration = max(clone.Status.LastPhaseCompleteGeneration, liveBudget.LastPhaseCompleteGeneration)
		if budgetManaged {
			synccontrol.EnforceRestartBudgetConditions(clone)
			preserveLiveBudgetTransitionTimes(clone, liveBudget)
		}
		// Preserve live restart tracking unless this reconcile intentionally changed it.
		if !restartTrackingModified {
			clone.Status.RestartCount = liveBudget.RestartCount
			clone.Status.LastRestartTime = liveBudget.LastRestartTime
		}
		return r.Status().Update(ctx, clone)
	})
}

// External writers can close a gate before changing the spec, or update
// the custom blocker message without changing the condition status.
func readinessGatesChanged(cached, live *workloadsv1alpha2.RoleInstance) bool {
	for _, typ := range []workloadsv1alpha2.RoleInstanceConditionType{
		workloadsv1alpha2.RoleInstanceInPlaceUpdateReady, workloadsv1alpha2.RoleInstanceCustomReady,
	} {
		if !ptr.Equal(inplace.GetRoleInstanceCondition(cached, typ), inplace.GetRoleInstanceCondition(live, typ)) {
			return true
		}
	}
	return false
}

// Only a current observation can replace the full status.
func (r *realStatusUpdater) handleStaleRestartStatus(ctx context.Context, instance, live *workloadsv1alpha2.RoleInstance,
	next *workloadsv1alpha2.RoleInstanceStatus, restartEffects bool) (bool, error) {
	if live.UID != instance.UID || live.DeletionTimestamp != nil {
		return true, nil
	}
	if live.Generation == instance.Generation && live.Status.ObservedGeneration <= next.ObservedGeneration &&
		(!restartEffects || !readinessGatesChanged(instance, live)) {
		return false, nil
	}
	if !restartEffects || !mergeRestartEffects(instance, next, &live.Status) {
		return true, nil
	}
	return true, r.Status().Update(ctx, live)
}

// A spec change cannot undo Pod deletions. Keep the effects of an accepted
// unbudgeted wave without publishing conditions or revisions for an old spec.
func mergeRestartEffects(instance *workloadsv1alpha2.RoleInstance, next, live *workloadsv1alpha2.RoleInstanceStatus) bool {
	cached := &instance.Status
	merged := *next
	mergeRestartBaselines(cached, live, &merged)
	changed := inconsistentBaselines(live.GetRestartContainerBaselines(), merged.GetRestartContainerBaselines())
	if changed {
		live.SetRestartContainerBaselines(merged.GetRestartContainerBaselines())
	}
	// Budgeted waves commit tracking separately. A spec edit may enable a
	// budget after an unbudgeted wave has already issued its deletions.
	if !startsUnbudgetedWave(instance, next) || next.LastRestartTime.Equal(live.LastRestartTime) {
		return changed
	}
	// API timestamps have second precision. Never reopen a completed wave.
	if live.LastRestartTime != nil && (live.LastRestartTime.Unix() > next.LastRestartTime.Unix() ||
		(live.LastRestartTime.Unix() == next.LastRestartTime.Unix() && live.RestartCount >= next.RestartCount)) {
		return changed
	}
	live.RestartCount = next.RestartCount
	live.LastRestartTime = next.LastRestartTime
	replaceConditionFrom(&live.Conditions, next.Conditions, workloadsv1alpha2.RoleInstanceRestarting, nil)
	return true
}

func removesLegacyBaseline(cached, next *workloadsv1alpha2.RoleInstanceStatus) bool {
	for pod, entries := range cached.GetRestartContainerBaselines() {
		for name, old := range entries {
			if _, ok := next.GetRestartContainerBaselines()[pod][name]; !ok && old.PodUID == "" {
				return true
			}
		}
	}
	return false
}

// preserveReadyStatus keeps a newer committed Ready generation and its baselines.
// calculateStatus may already have advanced a stale snapshot to the same generation;
// its repeated baseline snapshot must not absorb post-Ready crashes. Concurrent
// baseline changes are merged per container on each status write attempt.
func preserveReadyStatus(cachedStatus, liveStatus, newStatus, operations *workloadsv1alpha2.RoleInstanceStatus, restartTrackingModified bool) {
	liveReadyAhead := liveStatus.LastReadyGeneration > newStatus.LastReadyGeneration ||
		(liveStatus.LastReadyGeneration == newStatus.LastReadyGeneration && liveStatus.LastReadyGeneration > cachedStatus.LastReadyGeneration)
	if liveReadyAhead {
		newStatus.LastReadyGeneration = liveStatus.LastReadyGeneration
		if !restartTrackingModified {
			if removesLegacyBaseline(cachedStatus, operations) {
				snapshot := *operations
				mergeRestartBaselines(cachedStatus, liveStatus, &snapshot)
				newStatus.SetRestartContainerBaselines(snapshot.GetRestartContainerBaselines())
			} else {
				newStatus.SetRestartContainerBaselines(liveStatus.GetRestartContainerBaselines())
			}
		}
		return
	}
	if restartTrackingModified {
		return
	}
	mergeRestartBaselines(cachedStatus, liveStatus, newStatus)
}

func mergeRestartBaselines(cachedStatus, liveStatus, newStatus *workloadsv1alpha2.RoleInstanceStatus) {
	cached, live := cachedStatus.GetRestartContainerBaselines(), liveStatus.GetRestartContainerBaselines()
	if !inconsistentBaselines(cached, live) {
		return
	}
	// Apply local edits only where the persisted entry still matches the snapshot.
	// A stale fallback DELETE must neither erase a sibling nor undo a newer update.
	computed := newStatus.GetRestartContainerBaselines()
	merged := deepCopyBaselines(live)
	if merged == nil {
		merged = make(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline)
	}
	for pod, containers := range cached {
		for name, old := range containers {
			if _, kept := computed[pod][name]; !kept && live[pod][name] == old {
				delete(merged[pod], name)
			}
		}
	}
	for pod, containers := range computed {
		for name, next := range containers {
			old, existed := cached[pod][name]
			current, exists := live[pod][name]
			if exists != existed || current != old {
				continue
			}
			if merged[pod] == nil {
				merged[pod] = make(map[string]workloadsv1alpha2.ContainerUpdateBaseline)
			}
			merged[pod][name] = next
		}
	}
	newStatus.SetRestartContainerBaselines(merged)
}

// preserveLiveBudgetTransitionTimes keeps the API object's transition time when
// budget enforcement restores the same live condition status. A stale computed
// status may temporarily replace a live True condition with False; the final
// status is still True, so KEP-502 requires the original transition time.
func preserveLiveBudgetTransitionTimes(instance *workloadsv1alpha2.RoleInstance, live workloadsv1alpha2.RoleInstanceStatus) {
	for _, liveCondition := range live.Conditions {
		if liveCondition.Reason != synccontrol.GroupRestartBudgetExceeded {
			continue
		}
		for i := range instance.Status.Conditions {
			final := &instance.Status.Conditions[i]
			if final.Type == liveCondition.Type && final.Status == liveCondition.Status && final.Reason == liveCondition.Reason {
				final.LastTransitionTime = liveCondition.LastTransitionTime
			}
		}
	}
}

func (r *realStatusUpdater) updatePodsLifeCycle(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) error {
	podsChan := make(chan *v1.Pod, len(pods))
	for _, p := range pods {
		podsChan <- p
	}
	inInplaceUpdating := isInstanceInInplaceUpdatingPhase(instance)
	markPodNotReady := inInplaceUpdating
	if getInstanceReadyPolicy(instance) == workloadsv1alpha2.RoleInstanceReadyOnAllPodReady {
		allPodRuntimeReady := r.allPodsRuntimeReady(ctx, instance, pods)
		markPodNotReady = inInplaceUpdating || !allPodRuntimeReady
	}
	_, err := instanceutils.DoItSlowly(len(pods), initialBatchSize, func() error {
		pod := <-podsChan
		if updated, gotPod, updateErr := r.lifecycleControl.UpdatePodLifecycle(instance, pod, markPodNotReady); updateErr != nil {
			return updateErr
		} else if updated {
			instanceutils.ResourceVersionExpectations.Expect(gotPod)
		}
		return nil
	})
	return err
}

func isInstanceInInplaceUpdatingPhase(instance *workloadsv1alpha2.RoleInstance) bool {
	if !instanceutils.ContainsReadinessGate(instance, workloadsv1alpha2.RoleInstanceInPlaceUpdateReady) {
		return false
	}
	for _, condition := range instance.Status.Conditions {
		if condition.Type == workloadsv1alpha2.RoleInstanceInPlaceUpdateReady {
			return condition.Status == v1.ConditionFalse
		}
	}
	return true
}

func getInstanceReadyPolicy(instance *workloadsv1alpha2.RoleInstance) workloadsv1alpha2.RoleInstanceReadyPolicyType {
	policy := instance.Spec.ReadyPolicy
	if policy == "" {
		policy = workloadsv1alpha2.RoleInstanceReadyOnAllPodReady
	}
	return policy
}

// allPodsRuntimeReady checks whether all existing pods in the instance are runtime-ready.
// It uses only the already-fetched filteredPods to avoid fetching pods that have not yet
// been created (e.g. components whose creation is gated on ordered startup dependencies).
// This prevents a false "not-ready" lifecycle mark on existing pods when some components
// haven't started yet due to startAfter ordering.
func (r *realStatusUpdater) allPodsRuntimeReady(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, pods []*v1.Pod) bool {
	logger := log.FromContext(ctx)
	for _, pod := range pods {
		if !instanceutils.IsPodRuntimeReady(pod, 0) {
			logger.Info("pod runtime not ready", "pod", klog.KObj(pod))
			return false
		}
	}
	return true
}
