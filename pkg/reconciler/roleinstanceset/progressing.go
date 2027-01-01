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

// Package roleinstanceset implements status-model helpers shared by the stateless and
// stateful RoleInstanceSet modes (KEP-502).
package roleinstanceset

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	workloadconstants "sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
)

type statusVersion struct {
	uid types.UID
	rv  string
}

var pendingStatusWrites sync.Map // client.ObjectKey -> statusVersion

// RecordStatusWrite remembers the version used for an optimistic write,
// including when its response was lost. Reconciles for a key run serially,
// so a later informer version supersedes that precondition.
func RecordStatusWrite(before, after *workloadsv1alpha2.RoleInstanceSet, err error) {
	key := client.ObjectKeyFromObject(before)
	if err == nil && after.ResourceVersion == before.ResourceVersion {
		ForgetStatusWrite(key)
		return
	}
	pendingStatusWrites.Store(key, statusVersion{before.UID, before.ResourceVersion})
}

// StatusWritePending reports whether the snapshot may predate our last write.
func StatusWritePending(set *workloadsv1alpha2.RoleInstanceSet) bool {
	key := client.ObjectKeyFromObject(set)
	version, ok := pendingStatusWrites.Load(key)
	if !ok {
		return false
	}
	if version == (statusVersion{set.UID, set.ResourceVersion}) {
		return true
	}
	ForgetStatusWrite(key)
	return false
}

// ForgetStatusWrite releases the record when the set disappears.
func ForgetStatusWrite(key client.ObjectKey) {
	pendingStatusWrites.Delete(key)
}

// familyPriority is the blocker-family reporting order from KEP-502. RIS does not
// own the configuration family. Restart-budget exhaustion is intentionally absent:
// it is reported by Degraded and, when no operation blocker or activity remains,
// by the low-priority Progressing reason below. The order affects reporting only,
// not controller execution order.
var familyPriority = []string{
	workloadconstants.ProgressingReasonPermissionDenied,
	workloadconstants.ProgressingReasonAdmissionDenied,
	workloadconstants.ProgressingReasonWaitingForQuota,
	workloadconstants.ProgressingReasonWaitingForResources,
	workloadconstants.ProgressingReasonUnclassifiedBlocker,
}

// restartBudgetMessage reports the exhausted RoleInstances using the same
// bounded name summary convention as the RBG status model. The RIS condition
// schema currently has no message maxLength, but a fixed five-name sample keeps
// kubectl output readable and deterministic no matter how many instances are
// affected; the complete list stays on the RoleInstance objects themselves.
func restartBudgetMessage(instanceNames []string) string {
	names := append([]string(nil), instanceNames...)
	sort.Strings(names)
	return fmt.Sprintf("restart budget exhausted for %d RoleInstances %s; annotate each with %s=true to recover",
		len(names), utils.SummarizeNames(names), workloadconstants.RoleInstanceRecoverAnnotationKey)
}

// instanceReasonFamily maps operation-specific RI Progressing reasons to the RIS
// canonical family reason.
var instanceReasonFamily = map[string]string{
	workloadsv1alpha2.ReasonPodCreateForbidden:            workloadconstants.ProgressingReasonPermissionDenied,
	workloadsv1alpha2.ReasonPodUpdateForbidden:            workloadconstants.ProgressingReasonPermissionDenied,
	workloadsv1alpha2.ReasonPodAdmissionRejected:          workloadconstants.ProgressingReasonAdmissionDenied,
	workloadsv1alpha2.ReasonPodCreateQuotaExceeded:        workloadconstants.ProgressingReasonWaitingForQuota,
	workloadsv1alpha2.ReasonPodUpdateQuotaExceeded:        workloadconstants.ProgressingReasonWaitingForQuota,
	workloadsv1alpha2.ReasonInstanceInsufficientResources: workloadconstants.ProgressingReasonWaitingForResources,
	workloadsv1alpha2.ReasonPodOperationUnclassified:      workloadconstants.ProgressingReasonUnclassifiedBlocker,
}

// ClassifySetOperationError maps a RoleInstanceSet CR-operation error (or a joined
// aggregate of such errors) to the canonical RIS blocker reason. Each constituent
// error is classified independently, because a joined Forbidden error and a quota
// message from different roles must not be classified from the combined text; the
// highest-priority family wins. Unclassified errors use UnclassifiedBlocker; RIS must
// not guess a family from the status code alone.
func ClassifySetOperationError(err error) string {
	if err == nil {
		return ""
	}
	classifications := map[string]bool{}
	for _, single := range flattenErrors(err) {
		classifications[classifySingleSetOperationError(single)] = true
	}
	for _, family := range familyPriority {
		if classifications[family] {
			return family
		}
	}
	return workloadconstants.ProgressingReasonUnclassifiedBlocker
}

// classifySingleSetOperationError classifies one concrete error.
func classifySingleSetOperationError(err error) string {
	switch {
	case apierrors.IsForbidden(err):
		// HTTP 403 is ambiguous: quota, admission, and RBAC all reject with
		// Forbidden. Only a positive RBAC match (User "..." cannot ...) is an RBAC
		// denial; other 403 responses are admission rejections.
		if utils.MentionsAdmissionRejection(err) {
			return workloadconstants.ProgressingReasonAdmissionDenied
		}
		if isQuotaExceededError(err) {
			return workloadconstants.ProgressingReasonWaitingForQuota
		}
		if isRBACDenial(err) {
			return workloadconstants.ProgressingReasonPermissionDenied
		}
		return workloadconstants.ProgressingReasonAdmissionDenied
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		if utils.MentionsAdmissionRejection(err) {
			return workloadconstants.ProgressingReasonAdmissionDenied
		}
		return workloadconstants.ProgressingReasonUnclassifiedBlocker
	default:
		return workloadconstants.ProgressingReasonUnclassifiedBlocker
	}
}

// flattenErrors expands joined and aggregated errors into their concrete
// constituents, keeping single errors unchanged.
func flattenErrors(err error) []error {
	if aggregate, ok := err.(interface{ Unwrap() []error }); ok {
		constituents := aggregate.Unwrap()
		out := make([]error, 0, len(constituents))
		for _, single := range constituents {
			out = append(out, flattenErrors(single)...)
		}
		return out
	}
	if aggregate, ok := err.(interface{ Errors() []error }); ok {
		constituents := aggregate.Errors()
		out := make([]error, 0, len(constituents))
		for _, single := range constituents {
			out = append(out, flattenErrors(single)...)
		}
		return out
	}
	return []error{err}
}

func isQuotaExceededError(err error) bool {
	if err == nil {
		return false
	}
	// Quota rejections are Forbidden with an "exceeded quota" detail, which is not
	// distinguishable through a typed helper.
	return strings.Contains(err.Error(), "exceeded quota")
}

// isRBACDenial positively matches the stable RBAC Forbidden shape
// (User "..." cannot <verb> ...). A 403 without that shape is not assumed to be
// an RBAC failure.
func isRBACDenial(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, `User "`) && strings.Contains(msg, " cannot ")
}

// SetBlocker carries a blocker fact observed by this controller's own operations.
type SetBlocker struct {
	Reason  string
	Message string
}

// ApplySetProgressingCondition computes the RIS Progressing condition and merges it into
// newStatus. RIS reports lower-level blockers by reading the RI Progressing condition
// and mapping reason families, without parsing messages. A blocker Progressing
// condition already present in newStatus carries this controller's own operation
// failure; it is replaced here by the finalized condition.
func ApplySetProgressingCondition(set *workloadsv1alpha2.RoleInstanceSet, newStatus *workloadsv1alpha2.RoleInstanceSetStatus, instances []*workloadsv1alpha2.RoleInstance) {
	condition := ComputeSetProgressingCondition(set, newStatus, instances, extractOwnSetBlocker(newStatus), priorSetBlocker(set))
	condition.LastTransitionTime = preserveSetConditionTransitionTime(set.Status.Conditions, condition.Type, condition.Status)
	// A scale failure and an update failure in the same reconcile can both append a
	// raw Progressing blocker. Remove every raw entry so exactly one finalized
	// condition is persisted; duplicate type keys would make readers pick a stale
	// or lower-priority fact.
	conditions := make([]workloadsv1alpha2.RoleInstanceSetCondition, 0, len(newStatus.Conditions)+1)
	for _, existing := range newStatus.Conditions {
		if existing.Type != workloadsv1alpha2.RoleInstanceSetProgressing {
			conditions = append(conditions, existing)
		}
	}
	newStatus.Conditions = append(conditions, condition)
	applyEstablishedCondition(set, newStatus, instances)
}

// ApplySetDegradedCondition reports exhaustion from a complete observation of
// owned RoleInstances.
func ApplySetDegradedCondition(set *workloadsv1alpha2.RoleInstanceSet, newStatus *workloadsv1alpha2.RoleInstanceSetStatus, instances []*workloadsv1alpha2.RoleInstance) {
	if message := exhaustedInstancesMessage(instances); message != "" {
		SetDegradedCondition(set, newStatus, v1.ConditionTrue, workloadconstants.ProgressingReasonGroupRestartBudgetExceeded, message)
		return
	}
	SetDegradedCondition(set, newStatus, v1.ConditionFalse, workloadconstants.DegradedReasonAsExpected, "all RoleInstances have automatic group recovery available")
}

// SetDegradedCondition keeps the transition time from the persisted verdict
// when only the reason, message, or observed generation changes.
func SetDegradedCondition(set *workloadsv1alpha2.RoleInstanceSet, newStatus *workloadsv1alpha2.RoleInstanceSetStatus, status v1.ConditionStatus, reason, message string) {
	condition := workloadsv1alpha2.RoleInstanceSetCondition{
		Type:               workloadsv1alpha2.RoleInstanceSetDegraded,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: set.Generation,
		LastTransitionTime: preserveSetConditionTransitionTime(set.Status.Conditions, workloadsv1alpha2.RoleInstanceSetDegraded, status),
	}
	if current := findSetCondition(newStatus.Conditions, condition.Type); current != nil {
		*current = condition
		return
	}
	newStatus.Conditions = append(newStatus.Conditions, condition)
}

// SetDegradedObservationIncomplete updates a copy of the persisted status when
// recovery cannot be confirmed, retaining any confirmed current-generation exhaustion.
func SetDegradedObservationIncomplete(set *workloadsv1alpha2.RoleInstanceSet, status *workloadsv1alpha2.RoleInstanceSetStatus, message string) bool {
	if current := findSetCondition(status.Conditions, workloadsv1alpha2.RoleInstanceSetDegraded); current != nil && current.ObservedGeneration == set.Generation {
		if current.Status == v1.ConditionTrue && current.Reason == workloadconstants.ProgressingReasonGroupRestartBudgetExceeded {
			return false
		}
		if current.Status == v1.ConditionUnknown && current.Reason == workloadconstants.DegradedReasonObservationIncomplete && current.Message == message {
			return false
		}
	}
	SetDegradedCondition(set, status, v1.ConditionUnknown, workloadconstants.DegradedReasonObservationIncomplete, message)
	return true
}

// ReportSetDegradedObservationError records an incomplete observation without
// changing replica or rollout status and returns the original error for retry.
func ReportSetDegradedObservationError(ctx context.Context, c client.Client, set *workloadsv1alpha2.RoleInstanceSet, cause error) error {
	if set.DeletionTimestamp != nil {
		return cause
	}
	updated := set.DeepCopy()
	if !SetDegradedObservationIncomplete(set, &updated.Status, "cannot confirm recovery state of owned RoleInstances") {
		return cause
	}
	return patchSetDegraded(ctx, c, nil, set, updated, cause)
}

// ReportSetRevisionError publishes a complete recovery observation even when
// revision resolution prevents computing rollout status.
func ReportSetRevisionError(ctx context.Context, c client.Client, recorder record.EventRecorder, set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance, cause error) error {
	if set.DeletionTimestamp != nil {
		return cause
	}
	updated := set.DeepCopy()
	ApplySetDegradedCondition(set, &updated.Status, instances)
	if !InconsistentConditions(set.Status.Conditions, updated.Status.Conditions) {
		return cause
	}
	return patchSetDegraded(ctx, c, recorder, set, updated, cause)
}

func patchSetDegraded(ctx context.Context, c client.Client, recorder record.EventRecorder, set, updated *workloadsv1alpha2.RoleInstanceSet, cause error) error {
	// A stale observation must not overwrite more recent exhaustion or rollout status.
	err := c.Status().Patch(ctx, updated, client.MergeFromWithOptions(set, client.MergeFromWithOptimisticLock{}))
	RecordStatusWrite(set, updated, err)
	if err != nil {
		return errors.Join(cause, fmt.Errorf("report RoleInstanceSet recovery observation: %w", err))
	}
	EmitSetDegradedEvent(recorder, updated, set.Status.Conditions, &updated.Status)
	return cause
}

// EmitSetDegradedEvent emits one warning when automatic group recovery becomes
// exhausted for a RoleInstanceSet.
func EmitSetDegradedEvent(recorder record.EventRecorder, set *workloadsv1alpha2.RoleInstanceSet, previousConditions []workloadsv1alpha2.RoleInstanceSetCondition, newStatus *workloadsv1alpha2.RoleInstanceSetStatus) {
	if recorder == nil {
		return
	}
	current := findSetCondition(newStatus.Conditions, workloadsv1alpha2.RoleInstanceSetDegraded)
	if current == nil || current.Status != v1.ConditionTrue {
		return
	}
	previous := findSetCondition(previousConditions, workloadsv1alpha2.RoleInstanceSetDegraded)
	if previous != nil && previous.Status == v1.ConditionTrue {
		return
	}
	recorder.Event(set, v1.EventTypeWarning, current.Reason, current.Message)
}

// PreserveConditionTransitionTimes aligns LastTransitionTime on status with the
// latest persisted conditions before a conflict-retry write so an unchanged
// condition status does not overwrite an earlier transition timestamp.
func PreserveConditionTransitionTimes(previous []workloadsv1alpha2.RoleInstanceSetCondition, status *workloadsv1alpha2.RoleInstanceSetStatus) {
	if status == nil {
		return
	}
	for i := range status.Conditions {
		cond := &status.Conditions[i]
		if prev := findSetCondition(previous, cond.Type); prev != nil && prev.Status == cond.Status && !prev.LastTransitionTime.IsZero() {
			cond.LastTransitionTime = prev.LastTransitionTime
		}
	}
}

func findSetCondition(conditions []workloadsv1alpha2.RoleInstanceSetCondition, conditionType workloadsv1alpha2.RoleInstanceSetConditionType) *workloadsv1alpha2.RoleInstanceSetCondition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}
	return nil
}

func exhaustedInstanceNames(instances []*workloadsv1alpha2.RoleInstance) []string {
	var exhausted []string
	for _, instance := range instances {
		if instance != nil && instance.DeletionTimestamp == nil && instance.Status.RestartBudgetExhausted {
			exhausted = append(exhausted, instance.Name)
		}
	}
	sort.Strings(exhausted)
	return exhausted
}

// exhaustedInstancesMessage names non-terminating owned RoleInstances with exhausted
// budgets and the recovery annotation. It is empty when there are none.
func exhaustedInstancesMessage(instances []*workloadsv1alpha2.RoleInstance) string {
	exhausted := exhaustedInstanceNames(instances)
	if len(exhausted) == 0 {
		return ""
	}
	return fmt.Sprintf("automatic group recovery exhausted for RoleInstances %s; annotate them with %s=true to recover", utils.SummarizeNames(exhausted), workloadconstants.RoleInstanceRecoverAnnotationKey)
}

// applyEstablishedCondition carries forward or records the durable
// establishment fact. Blocker reasons can replace the Progressing reason that
// previously proved establishment, and readiness counters drop during
// scale-up; the separate condition keeps the classification stable across
// such intermediate observations.
func applyEstablishedCondition(set *workloadsv1alpha2.RoleInstanceSet, newStatus *workloadsv1alpha2.RoleInstanceSetStatus, instances []*workloadsv1alpha2.RoleInstance) {
	var persisted *workloadsv1alpha2.RoleInstanceSetCondition
	for i := range set.Status.Conditions {
		if set.Status.Conditions[i].Type == workloadsv1alpha2.RoleInstanceSetEstablished {
			persisted = &set.Status.Conditions[i]
		}
	}
	if persisted == nil || persisted.Status != v1.ConditionTrue {
		if !newProgressingProvesEstablishment(newStatus, set.Generation) &&
			!legacyEvidenceProvesEstablishment(set, instances) {
			// A fresh set has no durable establishment evidence yet. Persisted
			// activity reasons and legacy fallbacks classify the current workflow,
			// but they must not mint the durable fact; only a current-generation
			// Converged write proves completion of this target.
			return
		}
		now := metav1.Now()
		established := workloadsv1alpha2.RoleInstanceSetCondition{
			Type:               workloadsv1alpha2.RoleInstanceSetEstablished,
			Status:             v1.ConditionTrue,
			LastTransitionTime: now,
			Reason:             "InstancesEstablished",
			Message:            "the set has established the instances of a previous target",
			ObservedGeneration: set.Generation,
		}
		if persisted != nil {
			established.LastTransitionTime = persisted.LastTransitionTime
		}
		for i := range newStatus.Conditions {
			if newStatus.Conditions[i].Type == workloadsv1alpha2.RoleInstanceSetEstablished {
				newStatus.Conditions[i] = established
				return
			}
		}
		newStatus.Conditions = append(newStatus.Conditions, established)
		return
	}
	for i := range newStatus.Conditions {
		if newStatus.Conditions[i].Type == workloadsv1alpha2.RoleInstanceSetEstablished {
			newStatus.Conditions[i] = *persisted
			return
		}
	}
	newStatus.Conditions = append(newStatus.Conditions, *persisted)
}

// legacyEvidenceProvesEstablishment reports whether a set with no persisted
// Progressing classification carries durable historical evidence: RI completion
// latches or fully ready legacy counters. Once any Progressing reason exists,
// the new controller has classified this target and legacy fallback must not
// mint the durable marker.
func legacyEvidenceProvesEstablishment(set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance) bool {
	for _, condition := range set.Status.Conditions {
		if condition.Type == workloadsv1alpha2.RoleInstanceSetProgressing {
			return false
		}
	}
	if anyInstanceCompletedStartup(instances) {
		return true
	}
	return set.Status.Replicas > 0 &&
		set.Status.ReadyReplicas == set.Status.Replicas &&
		set.Status.UpdatedReplicas == set.Status.ExpectedUpdatedReplicas
}

// newProgressingProvesEstablishment reports whether the status about to be
// written proves completion of the current target. Only Converged carries that
// evidence; an activity reason can be the first observation of a changed target
// before the set has ever fully established one.
func newProgressingProvesEstablishment(newStatus *workloadsv1alpha2.RoleInstanceSetStatus, generation int64) bool {
	for _, condition := range newStatus.Conditions {
		if condition.Type == workloadsv1alpha2.RoleInstanceSetProgressing &&
			condition.Status == v1.ConditionFalse &&
			condition.Reason == workloadconstants.ProgressingReasonConverged &&
			condition.ObservedGeneration == generation {
			return true
		}
	}
	return false
}

// ComputeSetProgressingCondition builds the RIS Progressing condition. Blockers outrank
// activity reasons; activity precedence is Creating, Recovering, RoleInstanceUpdated,
// and ScalingUp / ScalingDown; child readiness applies only when no workflow remains.
//
// Restart-budget exhaustion is the lowest-priority Progressing fact. Degraded owns
// the alerting verdict, while Progressing explains why the remaining target cannot
// converge when no operation blocker or activity competes with it.
func ComputeSetProgressingCondition(set *workloadsv1alpha2.RoleInstanceSet, newStatus *workloadsv1alpha2.RoleInstanceSetStatus, instances []*workloadsv1alpha2.RoleInstance, ownBlocker, priorBlocker *SetBlocker) workloadsv1alpha2.RoleInstanceSetCondition {
	condition := workloadsv1alpha2.RoleInstanceSetCondition{
		Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
		Status:             v1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: set.Generation,
	}

	if reason, message := currentSetBlocker(ownBlocker, priorBlocker, instances); reason != "" {
		condition.Reason = reason
		condition.Message = message
		return condition
	}

	target := int32(0)
	if set.Spec.Replicas != nil {
		target = *set.Spec.Replicas
	}
	// Structural progress uses observed required instances, not the compatibility
	// counters: stateful mode fills missing slots with synthetic RoleInstances and
	// updateStatus counts them, which would hide initial creation, scale-up, and
	// missing-instance recovery.
	observedReplicas := int32(len(instances))
	// A still-starting instance keeps the workflow that added it active:
	// KEP-502 holds the activity reason until newly added instances complete
	// startup, instead of collapsing to InstancesNotReady once the objects exist.
	starting := anyInstanceStarting(instances)

	updatePending := updateActive(set, newStatus, instances, observedReplicas, target)

	// Creating is used only during initial set establishment, before the RIS has
	// established RIs for a previous target. Revisions are published on the first
	// reconcile, so a non-empty revision is not evidence of establishment; only a
	// previous convergence is. A zero-replica target is structurally complete at
	// creation and never reports Creating.
	if !setEstablished(set, instances) && (observedReplicas < target || starting) {
		condition.Reason = workloadconstants.ProgressingReasonCreating
		return condition
	}

	// A required RI that does not exist is not Creating once the set is
	// established: when the target did not grow, the missing instance is repair or
	// replacement, not a scale-up. Update-driven replacement is excluded because
	// it remains RoleInstanceUpdated.
	if anyInstanceRecovering(instances) || establishedInstanceMissing(set, instances, observedReplicas, target, updatePending) ||
		(persistedProgressingReason(set) == workloadconstants.ProgressingReasonRecovering && starting) {
		condition.Reason = workloadconstants.ProgressingReasonRecovering
		return condition
	}

	// A paused update is not executing, so it must not mask a concurrent workflow.
	paused := set.Spec.UpdateStrategy.Paused
	// Pausing does not stop updates already dispatched to RoleInstances: the
	// RI controller finishes an in-flight update independently of this flag.
	// Undispatched rollout work is paused; dispatched child updates keep the
	// update workflow active until they complete.
	pausedWithInFlightUpdate := paused && anyInstanceUpdating(instances)
	if updatePending {
		if !paused || pausedWithInFlightUpdate {
			condition.Reason = workloadconstants.ProgressingReasonRoleInstanceUpdated
			return condition
		}
		condition.Message = "update progress is paused"
	} else if paused {
		condition.Message = "update progress is paused"
	}

	switch {
	// Startup keeps ScalingUp active only while the observed count is at or
	// below the target: during a reversed scale (for example three to one,
	// with the third instance still Creating), the still-starting instance is
	// part of the deletion, not a scale-up.
	case observedReplicas < target || (starting && observedReplicas <= target):
		condition.Reason = workloadconstants.ProgressingReasonScalingUp
		return condition
	case observedReplicas > target:
		condition.Reason = workloadconstants.ProgressingReasonScalingDown
		return condition
	}

	if instancesBehindGeneration(instances) {
		// KEP-502: status written for an older RI generation never counts
		// toward completion. Keep this guard ahead of pause and readiness so a
		// just-dispatched target cannot transiently report Converged.
		condition.Reason = workloadconstants.ProgressingReasonRoleInstanceUpdated
		return condition
	}

	if paused && updatePending && !pausedWithInFlightUpdate {
		// A fully paused update with no other workflow is not progress toward the
		// target: all relevant progress is paused.
		condition.Status = v1.ConditionFalse
		condition.Reason = workloadconstants.ProgressingReasonPaused
		return condition
	}

	if exhausted := freshRestartBudgetInstanceNames(instances); len(exhausted) > 0 {
		// Exhaustion is lower-priority than every operation blocker and workflow:
		// a concurrent update, recovery or scale keeps its own reason. It outranks
		// generic readiness only because it names the action that unblocks the set.
		condition.Reason = workloadconstants.ProgressingReasonRestartBudgetExceeded
		condition.Message = restartBudgetMessage(exhausted)
		return condition
	}

	if newStatus.ReadyReplicas < newStatus.Replicas {
		condition.Reason = workloadconstants.ProgressingReasonInstancesNotReady
		// An exhausted instance is not ready. Name it here so that the
		// readiness reason stays actionable; the Degraded condition remains the
		// canonical report of the exhaustion.
		condition.Message = exhaustedInstancesMessage(instances)
		return condition
	}
	if newStatus.AvailableReplicas < newStatus.Replicas {
		// Readiness is satisfied but the minReadySeconds stability window is still
		// running; completion must not be reported before availability.
		condition.Reason = workloadconstants.ProgressingReasonInstancesNotReady
		condition.Message = "instances are ready but have not satisfied minReadySeconds"
		return condition
	}

	condition.Status = v1.ConditionFalse
	condition.Reason = workloadconstants.ProgressingReasonConverged
	return condition
}

// freshRestartBudgetInstanceNames returns the current-generation, non-terminating
// RoleInstances whose Progressing condition reports restart-budget exhaustion.
func freshRestartBudgetInstanceNames(instances []*workloadsv1alpha2.RoleInstance) []string {
	var names []string
	for _, instance := range instances {
		if instance == nil || instance.DeletionTimestamp != nil {
			continue
		}
		if instanceProgressingReason(instance) == workloadsv1alpha2.ReasonGroupRestartBudgetExceeded {
			names = append(names, instance.Name)
		}
	}
	return names
}

// instancesBehindGeneration reports whether any non-terminating RoleInstance
// has not yet recorded status for its current generation. This covers both a
// never-written object and stale status for an older generation: the revision
// label has already moved with the dispatched spec, while the readiness facts
// do not describe the current target. Synthetic (nil) slots and instances being
// deleted carry no current status to wait for.
func instancesBehindGeneration(instances []*workloadsv1alpha2.RoleInstance) bool {
	for _, instance := range instances {
		if instance == nil || instance.DeletionTimestamp != nil {
			continue
		}
		if instance.Status.ObservedGeneration < instance.Generation {
			return true
		}
	}
	return false
}

// setEstablishmentReasons are Progressing reasons that prove the set previously got
// past initial establishment. Blocker reasons are excluded: a blocked fresh set is not
// established, and Creating explicitly denies establishment.
var setEstablishmentReasons = map[string]bool{
	workloadconstants.ProgressingReasonConverged: true,
}

// persistedProgressingReason returns the persisted True-condition Progressing
// reason, or "" when absent. It is the durable record of the workflow that was
// last reported and is used to keep update- and recovery-driven replacement
// attributed to their workflow across intermediate observations. Workflow
// evidence must describe the current target: a True condition written for an
// older generation can misattribute a pure scale-up to an update or recovery
// workflow. Durable establishment is tracked separately and does not require
// the current generation.
func persistedProgressingReason(set *workloadsv1alpha2.RoleInstanceSet) string {
	for _, condition := range set.Status.Conditions {
		if condition.Type == workloadsv1alpha2.RoleInstanceSetProgressing &&
			condition.Status == v1.ConditionTrue && condition.Reason != "" &&
			condition.ObservedGeneration == set.Generation {
			return condition.Reason
		}
	}
	return ""
}

// anyInstanceStarting reports whether any observed instance is still in its
// initial startup: it has never written status, its phase is Creating, or its
// fresh Progressing reason is Creating. Such an instance keeps the workflow
// that created it active until it completes startup.
func anyInstanceStarting(instances []*workloadsv1alpha2.RoleInstance) bool {
	for _, instance := range instances {
		if instance == nil || instance.DeletionTimestamp != nil || instance.Status.RestartBudgetExhausted {
			continue
		}
		// A newly created object that has never written status is still starting;
		// otherwise one status write can briefly report the workflow as complete.
		if instance.Generation > 0 && instance.Status.ObservedGeneration == 0 {
			return true
		}
		if instance.Status.Phase == workloadsv1alpha2.RoleInstancePhaseCreating ||
			instanceProgressingReason(instance) == workloadsv1alpha2.ReasonInstanceCreating {
			return true
		}
	}
	return false
}

// setEstablished reports whether the RoleInstanceSet has established the instances of
// a previous target. Freshly published revisions are not evidence: both modes
// initialize CurrentRevision before any RoleInstance exists, and a ready subset during
// OrderedReady initial creation is not establishment.
func setEstablished(set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance) bool {
	persistedBlocker := false
	for _, condition := range set.Status.Conditions {
		if condition.Type == workloadsv1alpha2.RoleInstanceSetEstablished {
			// Durable establishment evidence, recorded independently of the
			// dominant Progressing reason: a blocker can erase ScalingUp or
			// Recovering while the set is still established, and the readiness
			// counters drop during scale-up.
			return condition.Status == v1.ConditionTrue
		}
		if condition.Type != workloadsv1alpha2.RoleInstanceSetProgressing {
			continue
		}
		if condition.Status == v1.ConditionTrue && isSetBlockerFamily(condition.Reason) {
			persistedBlocker = true
		}
		switch {
		case condition.Reason == workloadconstants.ProgressingReasonCreating:
			// The controller is still establishing this set.
			return false
		case setEstablishmentReasons[condition.Reason]:
			return true
		}
	}
	// Legacy fallback for sets written before this condition existed: every instance
	// of a previous target was updated to the previously expected scope and ready.
	// During initial creation UpdatedReplicas stays below ExpectedUpdatedReplicas, so
	// a partially created set does not qualify.
	//
	// The instances themselves carry durable evidence too: objects written by the
	// previous controller generation already have the readiness latches set. A set
	// that is degraded at upgrade time would otherwise never become established
	// until it has been fully ready once, and its later scale-ups would report
	// Creating. A persisted Creating condition still takes precedence, so initial
	// creation of a fresh set is unaffected by a partially ready instance.
	// A persisted blocker-family Progressing condition, regardless of generation,
	// means the set has already been written by this controller and must not use
	// the legacy latch fallback. Activity conditions such as InstancesNotReady do
	// not carry that evidence and must preserve the upgrade fallback.
	if !persistedBlocker && anyInstanceCompletedStartup(instances) {
		return true
	}
	// Legacy sets written before the durable `Established` condition may have
	// counters but no RI completion latches. Counters classify the historical
	// workflow as a scale-up or replacement, and the durable marker is migrated
	// on the first write so the classification survives counter decay.
	return !persistedBlocker &&
		set.Status.Replicas > 0 &&
		set.Status.ReadyReplicas == set.Status.Replicas &&
		set.Status.UpdatedReplicas == set.Status.ExpectedUpdatedReplicas
}

// anyInstanceCompletedStartup reports whether any observed instance has a
// durable completion latch from its own lifecycle: the phase-completion latch
// or the full-readiness latch.
func anyInstanceCompletedStartup(instances []*workloadsv1alpha2.RoleInstance) bool {
	for _, instance := range instances {
		if instance == nil {
			continue
		}
		if instance.Status.LastPhaseCompleteGeneration != 0 || instance.Status.LastReadyGeneration != 0 {
			return true
		}
	}
	return false
}

// establishedInstanceMissing reports whether an established set lost instances it
// still requires: the target did not grow, no update workflow explains the loss,
// and the observed instance count is below the target. The first status write of a
// shortage lowers the persisted counters, so a persisted Recovering reason also
// proves replacement is in progress and keeps the classification stable instead of
// flipping to ScalingUp on the next observation.
func establishedInstanceMissing(set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance, observedReplicas, target int32, updatePending bool) bool {
	if updatePending || !setEstablished(set, instances) || observedReplicas >= target {
		return false
	}
	if set.Status.Replicas >= target {
		return true
	}
	for _, condition := range set.Status.Conditions {
		if condition.Type == workloadsv1alpha2.RoleInstanceSetProgressing &&
			condition.Status == v1.ConditionTrue &&
			condition.Reason == workloadconstants.ProgressingReasonRecovering {
			return true
		}
	}
	return false
}

// extractOwnSetBlocker returns the highest-priority blocker recorded by this
// controller's own operations as Progressing conditions in newStatus. Scale and
// update failures can both be recorded in one reconcile; they compete through the
// documented family precedence instead of the append order.
func extractOwnSetBlocker(newStatus *workloadsv1alpha2.RoleInstanceSetStatus) *SetBlocker {
	candidates := map[string]string{}
	for _, condition := range newStatus.Conditions {
		if condition.Type != workloadsv1alpha2.RoleInstanceSetProgressing ||
			condition.Status != v1.ConditionTrue || condition.Reason == "" {
			continue
		}
		if isSetBlockerFamily(condition.Reason) {
			if _, exists := candidates[condition.Reason]; !exists {
				candidates[condition.Reason] = condition.Message
			}
		}
	}
	for _, family := range familyPriority {
		if message, ok := candidates[family]; ok {
			return &SetBlocker{Reason: family, Message: message}
		}
	}
	return nil
}

// isSetBlockerFamily reports whether the reason is a current-blocker family reason.
func isSetBlockerFamily(reason string) bool {
	for _, family := range familyPriority {
		if family == reason {
			return true
		}
	}
	return false
}

// priorSetBlocker returns the previously persisted current-generation specific blocker
// family for this controller's own operations, if any. It is used to keep a confirmed
// family when a later same-generation failure cannot be classified. Restart-budget
// exhaustion is not an operation blocker family and is re-observed from children.
func priorSetBlocker(set *workloadsv1alpha2.RoleInstanceSet) *SetBlocker {
	for _, condition := range set.Status.Conditions {
		if condition.Type != workloadsv1alpha2.RoleInstanceSetProgressing ||
			condition.Status != v1.ConditionTrue ||
			condition.ObservedGeneration != set.Generation ||
			condition.Reason == workloadconstants.ProgressingReasonUnclassifiedBlocker ||
			!isSetBlockerFamily(condition.Reason) {
			continue
		}
		return &SetBlocker{Reason: condition.Reason, Message: condition.Message}
	}
	return nil
}

// currentSetBlocker selects the current blocker reason: a confirmed family from this
// controller's own operations, a family mapped from RI Progressing conditions, or a
// prior own-operation family retained when the new failure is unclassified. A
// confirmed blocker family is never replaced by an unclassified error.
func currentSetBlocker(ownBlocker, priorBlocker *SetBlocker, instances []*workloadsv1alpha2.RoleInstance) (string, string) {
	candidates := map[string]string{}
	if ownBlocker != nil && ownBlocker.Reason != "" &&
		ownBlocker.Reason != workloadconstants.ProgressingReasonUnclassifiedBlocker {
		candidates[ownBlocker.Reason] = ownBlocker.Message
	}
	if ownBlocker != nil && ownBlocker.Reason == workloadconstants.ProgressingReasonUnclassifiedBlocker &&
		priorBlocker != nil && priorBlocker.Reason != "" &&
		priorBlocker.Reason != workloadconstants.ProgressingReasonUnclassifiedBlocker {
		// The prior family stays when the new failure cannot be classified; a fresh
		// successful observation of the current target clears it, and an
		// unclassifiable error does not establish that the confirmed family no
		// longer holds. The message records the latest operation error so
		// diagnostics and event deduplication follow the current attempt.
		if _, exists := candidates[priorBlocker.Reason]; !exists {
			candidates[priorBlocker.Reason] = ownBlocker.Message
		}
	}

	for _, instance := range instances {
		if instance == nil || instance.DeletionTimestamp != nil {
			continue
		}
		for _, condition := range instance.Status.Conditions {
			if condition.Type != workloadsv1alpha2.RoleInstanceProgressing || condition.Status != v1.ConditionTrue {
				continue
			}
			// A condition written for an older RoleInstance generation does not
			// describe the current target; a legacy writer omitting
			// observedGeneration does not confirm the current generation either.
			if condition.ObservedGeneration != instance.Generation {
				continue
			}
			if family, ok := instanceReasonFamily[condition.Reason]; ok {
				if _, exists := candidates[family]; !exists {
					candidates[family] = condition.Message
				}
			}
		}
	}

	for _, family := range familyPriority {
		if message, ok := candidates[family]; ok {
			return family, message
		}
	}
	// An unclassified own error is reported only when no specific family is confirmed.
	if ownBlocker != nil && ownBlocker.Reason != "" {
		return ownBlocker.Reason, ownBlocker.Message
	}
	return "", ""
}

// anyActiveInstanceIn reports whether any non-terminating, non-exhausted instance
// is in the given lifecycle phase or reports the matching fresh Progressing reason.
// Exhausted instances wait for explicit recovery and are reported via Degraded.
func anyActiveInstanceIn(instances []*workloadsv1alpha2.RoleInstance, phase workloadsv1alpha2.RoleInstancePhase, reason string) bool {
	for _, instance := range instances {
		if instance == nil || instance.DeletionTimestamp != nil || instance.Status.RestartBudgetExhausted {
			continue
		}
		if instance.Status.Phase == phase || instanceProgressingReason(instance) == reason {
			return true
		}
	}
	return false
}

func anyInstanceRecovering(instances []*workloadsv1alpha2.RoleInstance) bool {
	return anyActiveInstanceIn(instances, workloadsv1alpha2.RoleInstancePhaseRecovering, workloadsv1alpha2.ReasonInstanceRecovering)
}

// anyInstanceUpdating reports whether an instance is executing its own update
// workflow. Pausing the set does not stop work already dispatched to the RI
// controller, so these in-flight updates keep the update workflow active.
func anyInstanceUpdating(instances []*workloadsv1alpha2.RoleInstance) bool {
	return anyActiveInstanceIn(instances, workloadsv1alpha2.RoleInstancePhaseUpdating, workloadsv1alpha2.ReasonInstanceUpdating)
}

// instanceProgressingReason returns the fresh RI Progressing reason for the
// instance's current generation, or "" when the condition is absent or stale.
// RIS aggregates lower-level facts through reason families; it must not parse
// condition messages.
func instanceProgressingReason(instance *workloadsv1alpha2.RoleInstance) string {
	for _, condition := range instance.Status.Conditions {
		if condition.Type != workloadsv1alpha2.RoleInstanceProgressing || condition.Status != v1.ConditionTrue {
			continue
		}
		if condition.ObservedGeneration == instance.Generation {
			return condition.Reason
		}
	}
	return ""
}

// EmitOperationFailureEvent emits an edge-triggered Warning Event for a failed
// RoleInstanceSet operation. Events are diagnostic history; the current blocker fact
// stays in the Progressing condition. The event is emitted only when the failure
// message changes, so repeated identical failures do not drain the event budget or
// trigger the client-go spam filter.
func EmitOperationFailureEvent(recorder record.EventRecorder, set *workloadsv1alpha2.RoleInstanceSet, reason string, err error) {
	for _, condition := range set.Status.Conditions {
		if condition.Type == workloadsv1alpha2.RoleInstanceSetProgressing && condition.Message == err.Error() {
			return
		}
	}
	recorder.Eventf(set, v1.EventTypeWarning, reason, "%v", err)
}

// updateActive reports whether update work remains for the current target: a
// revision rollout in progress, an instance still executing its own update, an
// instance whose current-generation status has not yet been written, or a
// replacement gap that the previously reported update workflow explains.
func updateActive(set *workloadsv1alpha2.RoleInstanceSet, newStatus *workloadsv1alpha2.RoleInstanceSetStatus,
	instances []*workloadsv1alpha2.RoleInstance, observedReplicas, target int32) bool {
	// Outstanding work is derived from the required update scope — the
	// instances below the partition cut that must reach UpdateRevision and be
	// ready — plus replacement and surge cleanup state, not from revision
	// inequality alone. With a non-zero partition the pinned instances
	// deliberately stay on CurrentRevision after the rollout completes, and
	// CurrentRevision is never advanced then, so revision inequality alone
	// would keep the set reporting RoleInstanceUpdated forever.
	if newStatus.UpdateRevision != "" && newStatus.UpdateRevision != newStatus.CurrentRevision {
		if newStatus.UpdatedReplicas < newStatus.ExpectedUpdatedReplicas ||
			newStatus.UpdatedReadyReplicas < newStatus.ExpectedUpdatedReplicas {
			return true
		}
	}
	// Recorded replacement scope with surge retention is still being cleaned
	// up; the state is cleared when its instances converge or the target
	// revision changes.
	if newStatus.RolloutReplacementState != nil {
		return true
	}
	if anyInstanceUpdating(instances) {
		return true
	}
	// Update-driven replacement keeps its workflow reason while replacement
	// instances are missing or still starting, even after the revisions converge:
	// the previously reported RoleInstanceUpdated reason is the durable evidence
	// that the missing instances belong to the rollout rather than to recovery or
	// scale-up.
	if persistedProgressingReason(set) == workloadconstants.ProgressingReasonRoleInstanceUpdated &&
		(observedReplicas < target || anyInstanceStarting(instances) || instancesBehindGeneration(instances)) {
		return true
	}
	return false
}

func preserveSetConditionTransitionTime(
	live []workloadsv1alpha2.RoleInstanceSetCondition,
	conditionType workloadsv1alpha2.RoleInstanceSetConditionType,
	status v1.ConditionStatus,
) metav1.Time {
	if prev := findSetCondition(live, conditionType); prev != nil && prev.Status == status {
		return prev.LastTransitionTime
	}
	return metav1.Now()
}

// InconsistentConditions reports whether two condition lists differ in status, reason,
// message, or observedGeneration, so condition-only changes still trigger a status write.
func InconsistentConditions(oldConditions, newConditions []workloadsv1alpha2.RoleInstanceSetCondition) bool {
	if len(oldConditions) != len(newConditions) {
		return true
	}
	oldMap := make(map[workloadsv1alpha2.RoleInstanceSetConditionType]workloadsv1alpha2.RoleInstanceSetCondition, len(oldConditions))
	for _, condition := range oldConditions {
		oldMap[condition.Type] = condition
	}
	for _, condition := range newConditions {
		old, ok := oldMap[condition.Type]
		if !ok || old.Status != condition.Status || old.Reason != condition.Reason ||
			old.Message != condition.Message || old.ObservedGeneration != condition.ObservedGeneration {
			return true
		}
	}
	return false
}
