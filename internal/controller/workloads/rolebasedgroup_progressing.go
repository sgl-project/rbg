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

package workloads

import (
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	intstr "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	gangcommon "sigs.k8s.io/rbgs/pkg/scheduler/common"
	"sigs.k8s.io/rbgs/pkg/utils"
)

// rbgBlockerFamilyPriority is the RBG reporting order from KEP-502. Configuration-family
// blockers rank first because a human must change the spec, referenced configuration, or
// environment. Restart-budget exhaustion is intentionally not an operation blocker family:
// it is reported by Degraded, and by Progressing only after operation blockers, activities,
// and pauses leave the target unable to converge. The order affects reporting only, not
// controller execution order.
var rbgBlockerFamilyPriority = []string{
	constants.ProgressingReasonInvalidSpec,
	constants.ProgressingReasonIncompatibleGangConfig,
	constants.ProgressingReasonSchedulerUnsupported,
	constants.ProgressingReasonPermissionDenied,
	constants.ProgressingReasonAdmissionDenied,
	constants.ProgressingReasonWaitingForQuota,
	constants.ProgressingReasonWaitingForResources,
	constants.ProgressingReasonWaitingForGang,
	constants.ProgressingReasonWaitingForDependencies,
	constants.ProgressingReasonUnclassifiedBlocker,
}

// rbgMessageByteLimit is comfortably below the generated CRD's 32,768-byte
// condition-message limit and leaves room for truncation and diagnostic suffixes.
const rbgMessageByteLimit = 32000

// rbgBlockerOwnReserve is the room rbgBlockerMessage leaves for the controller's own message when
// the two are joined, so the actionable own diagnostic keeps its bytes instead of being crowded
// out by a long role list.
func rbgBlockerOwnReserve(own string) int {
	if own == "" {
		return 0
	}
	return len(rbgBlockerOwnMessageSeparator) + len(own)
}

// rbgBlockerMessage summarises a blocker family over roles, leaving reserve bytes for a message
// appended after it.
func rbgBlockerMessage(family string, roles []string, reserve int) string {
	sorted := sortedCopy(roles)
	if family == constants.ProgressingReasonInvalidSpec {
		// Only InvalidSpec needs its role names rewritten: the preCheck warning gate parses the
		// stored message of this family to tell an unchanged failure from a new one, so a role
		// name that reads like the join separator would replay a warning that did not change.
		// Other families are joined to controller messages as well, but nothing parses their
		// text, so they keep the role names exactly as stored.
		sorted = rbgRoleNamesForSummary(sorted)
	}
	noun := "roles"
	if len(sorted) == 1 {
		noun = "role"
	}
	message := fmt.Sprintf("%s affects %d %s", family, len(sorted), noun)
	// The whole role list fits alongside the message that follows it, so no role is omitted and
	// none of the room belongs to an omission clause. Reserving that room first would drop a role
	// the joined text has space for and spend its bytes on "; and N more" instead, which costs
	// the end of the diagnostic the budget was meant to keep.
	// The shortcut only applies when a message follows the summary. A standalone summary keeps the
	// headroom the sampling path leaves: the caller may append "; observation incomplete" to it
	// when a child read fails, and a summary that fills the budget exactly would lose that
	// diagnostic entirely.
	full := ""
	if len(sorted) > 0 {
		full = message + " " + strings.Join(sorted, ", ")
	}
	if reserve > 0 && full != "" && len(full)+reserve <= rbgMessageByteLimit {
		return full
	}
	budget := max(0, rbgMessageByteLimit-reserve-len(message)-64)
	sampled := 0
	used := 0
	for sampled < len(sorted) {
		candidate := sorted[sampled]
		if sampled > 0 {
			candidate = ", " + candidate
		}
		if used+len(candidate) > budget {
			break
		}
		used += len(candidate)
		sampled++
	}
	if sampled > 0 {
		message += " " + strings.Join(sorted[:sampled], ", ")
	}
	if sampled < len(sorted) {
		message += fmt.Sprintf("; and %d more", len(sorted)-sampled)
	}
	// The omission clause can cost more than the names it replaces, and every byte it adds comes
	// out of the diagnostic that follows. When the complete list is no longer than the form that
	// omits it, the list is the better summary: it keeps the names and costs fewer bytes.
	if full != "" && len(full) <= len(message) {
		return boundConditionMessage(full)
	}
	return boundConditionMessage(message)
}

// rbgRoleNamesForSummary renders role names for the summary without the separator that joins the
// summary to the controller's own message.
//
// The summary is composed from the observed RoleInstanceSets, which report the role name as
// stored, so a name carrying "; " arrives whole. Admission allows such a name, but a short one
// cannot produce a valid child name: the reachable case is a long name whose generated child name
// is truncated before the separator. Rendering the name verbatim then puts a separator inside the
// summary, and once the child blocker clears the boundary search reads the text after it as the
// controller's own segment. The summary is a diagnostic, so the separator inside a name is
// rewritten; the rewrite is lossy, and two role names can render the same.
func rbgRoleNamesForSummary(names []string) []string {
	rendered := make([]string, len(names))
	for i, name := range names {
		rendered[i] = rbgSummarySeparatorRun.ReplaceAllString(name, ";")
	}
	return rendered
}

// rbgSummarySeparatorRun matches the join separator together with the whole run of spaces behind
// its semicolon. One pass consumes a run of any length, which a byte-at-a-time rewrite would not:
// a name holding a hundred thousand spaces would cost that many passes over the name. A name with
// no space behind the semicolon holds no separator and is left as it is.
var rbgSummarySeparatorRun = regexp.MustCompile(`; +`)

func boundConditionMessage(message string) string {
	return boundConditionMessageTo(message, rbgMessageByteLimit)
}

// boundConditionMessageTo bounds message to limit bytes, marking the cut with an ellipsis.
func boundConditionMessageTo(message string, limit int) string {
	if len(message) <= limit {
		return message
	}
	limit -= len(rbgConditionMessageEllipsis)
	runes := []rune(message)
	used := 0
	end := 0
	for end < len(runes) {
		size := utf8.RuneLen(runes[end])
		if used+size > limit {
			break
		}
		used += size
		end++
	}
	return string(runes[:end]) + "..."
}

// rbgActivityPriority is the RBG activity precedence from KEP-502.
var rbgActivityPriority = []string{
	constants.ProgressingReasonCreating,
	constants.ProgressingReasonRecovering,
	constants.ProgressingReasonRoleInstanceSetUpdated,
}

// risReasonToRBG maps RIS Progressing reasons to their RBG aggregates.
var risReasonToRBG = map[string]string{
	constants.ProgressingReasonCreating:              constants.ProgressingReasonCreating,
	constants.ProgressingReasonRecovering:            constants.ProgressingReasonRecovering,
	constants.ProgressingReasonInvalidSpec:           constants.ProgressingReasonInvalidSpec,
	constants.ProgressingReasonRoleInstanceUpdated:   constants.ProgressingReasonRoleInstanceSetUpdated,
	constants.ProgressingReasonRestartBudgetExceeded: constants.ProgressingReasonRestartBudgetExceeded,
	constants.ProgressingReasonScalingUp:             constants.ProgressingReasonRoleInstanceSetUpdated,
	constants.ProgressingReasonScalingDown:           constants.ProgressingReasonRoleInstanceSetUpdated,
	constants.ProgressingReasonPermissionDenied:      constants.ProgressingReasonPermissionDenied,
	constants.ProgressingReasonAdmissionDenied:       constants.ProgressingReasonAdmissionDenied,
	constants.ProgressingReasonWaitingForQuota:       constants.ProgressingReasonWaitingForQuota,
	constants.ProgressingReasonWaitingForResources:   constants.ProgressingReasonWaitingForResources,
	constants.ProgressingReasonUnclassifiedBlocker:   constants.ProgressingReasonUnclassifiedBlocker,
	constants.ProgressingReasonInstancesNotReady:     constants.ProgressingReasonRolesNotReady,
}

// allRolesUseRoleInstanceSet reports whether the RBG qualifies for the new condition
// model. Mixed-backend RBGs keep the legacy status behavior.
func allRolesUseRoleInstanceSet(rbg *workloadsv1alpha2.RoleBasedGroup) bool {
	for i := range rbg.Spec.Roles {
		if rbg.Spec.Roles[i].GetWorkloadType() != constants.RoleInstanceSetWorkloadType {
			return false
		}
	}
	return true
}

// risObservation carries one role's RoleInstanceSet facts used by the RBG Progressing
// computation.
type risObservation struct {
	// progressing is the RIS Progressing condition, nil when absent.
	progressing *workloadsv1alpha2.RoleInstanceSetCondition

	// degraded is the observed RIS condition; degradationStatus checks its generation.
	degraded *workloadsv1alpha2.RoleInstanceSetCondition

	// generation is the observed RoleInstanceSet generation, used to reject stale
	// conditions that do not describe the child's current target.
	generation int64

	// revisionLabel is the role revision hash the RBG dispatched to this RIS.
	revisionLabel string

	// exists reports whether the RIS object was observed.
	exists bool

	// claimabilityFailure reports that the RIS read failed a deterministic
	// ownership check. The object is known not to be this RBG's child, so it can
	// still be treated as absent for durable role evidence.
	claimabilityFailure bool
}

// rbgEntryBlockers carries the blockers confirmed at reconcile entry. The own
// blocker is controller-owned evidence; the child blocker is a separately
// tracked restart-budget fact that must survive later mutable status writes.
type rbgEntryBlockers struct {
	own   *metav1.Condition
	child *metav1.Condition
}

func newRBGEntryBlockers(rbg *workloadsv1alpha2.RoleBasedGroup) *rbgEntryBlockers {
	return &rbgEntryBlockers{
		own:   rbgEntryOwnBlocker(rbg),
		child: rbgEntryChildBlocker(rbg),
	}
}

// updateRBGWorkloadConditions updates Progressing and Degraded from the same child observations.
// Observation errors affect both conditions (Progressing reports ObservationIncomplete, and Degraded
// turns Unknown unless another owned set confirms exhaustion). apimeta.SetStatusCondition preserves LastTransitionTime when
// the condition status is unchanged. RBG completion is derived from the RBG's own
// target: the dispatched revision label and the role's final update scope, never from a
// child's converged verdict alone, so a coordinated rollout stays Progressing=True
// between steps. It returns the roles whose persisted role status must be preserved as
// prior-establishment evidence for a currently missing RoleInstanceSet.
func (r *RoleBasedGroupReconciler) updateRBGWorkloadConditions(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	expectedRevisions map[string]string,
	facts rbgRuntimeFacts,
	entryBlockers *rbgEntryBlockers,
) map[string]bool {
	if entryBlockers == nil {
		entryBlockers = &rbgEntryBlockers{}
	}
	if !allRolesUseRoleInstanceSet(rbg) {
		// KEP-502 conditions are defined by the all-RoleInstanceSet path. Clear stale
		// conditions if a workload switches back to a legacy backend.
		apimeta.RemoveStatusCondition(&rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
		apimeta.RemoveStatusCondition(&rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
		return nil
	}

	observations, readErr := r.collectRISObservations(ctx, rbg)
	refreshEntryChildBlocker(rbg, observations, readErr, entryBlockers)
	preserved := persistedMissingChildEvidence(rbg, observations)
	r.updateRBGDegradedCondition(rbg, observations, facts)

	if observationErr := stderrors.Join(readErr, facts.observationError()); observationErr != nil {
		// Every RoleInstanceSet was read successfully while an RBG-owned runtime
		// fact failed. The child facts are still current, so they compete through
		// the KEP-502 family precedence; the budget retention below must not mask
		// a confirmed child permission denial.
		if readErr == nil {
			if blocker := currentRBGObservedBlocker(rbg, observations, facts, entryBlockers.own); blocker != nil {
				apimeta.SetStatusCondition(&rbg.Status.Conditions, *blocker)
				return preserved
			}
		}
		// A retained child-derived restart-budget blocker carries the failed-read
		// fact directly. RestartBudgetExceeded is intentionally outside
		// rbgBlockerFamilyPriority, so every confirmed operation blocker outranks
		// the budget fact; retention therefore requires that no own blocker
		// exists. Other observation failures must not fabricate a converged
		// verdict, a blocker, or a cleared waiting fact; retain a confirmed
		// current-generation blocker family or report
		// Unknown(ObservationIncomplete) per KEP-502.
		if entryBlockers.child != nil && entryBlockers.own == nil {
			retained := childDerivedBlockerForObservationFailure(entryBlockers.child, observationErr)
			apimeta.SetStatusCondition(&rbg.Status.Conditions, *retained)
			return preserved
		}
		recordRBGObservationError(rbg, entryBlockers.own, observationErr)
		return preserved
	}

	condition := computeRBGProgressingCondition(rbg, roleStatuses, observations, expectedRevisions, facts, entryBlockers.own, nil)
	condition.Message = boundConditionMessage(condition.Message)
	apimeta.SetStatusCondition(&rbg.Status.Conditions, condition)
	return preserved
}

func persistedMissingChildEvidence(rbg *workloadsv1alpha2.RoleBasedGroup, observations map[string]risObservation) map[string]bool {
	_, recovering := missingChildRoles(rbg, observations)
	preserved := make(map[string]bool, len(recovering))
	for _, role := range recovering {
		preserved[role] = true
	}
	return preserved
}

func setRBGObservationIncomplete(rbg *workloadsv1alpha2.RoleBasedGroup, err error) bool {
	return apimeta.SetStatusCondition(&rbg.Status.Conditions, metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionUnknown,
		Reason:             constants.DegradedReasonObservationIncomplete,
		Message:            boundConditionMessage(err.Error()),
		ObservedGeneration: rbg.Generation,
	})
}

func recordRBGObservationError(rbg *workloadsv1alpha2.RoleBasedGroup, entryBlocker *metav1.Condition, err error) bool {
	if blocker := confirmedRBGBlocker(rbg, entryBlocker); blocker != nil {
		return apimeta.SetStatusCondition(&rbg.Status.Conditions, *blocker)
	}
	return setRBGObservationIncomplete(rbg, err)
}

// currentRBGObservedBlocker returns the highest-priority blocker family that
// the supplied observations confirm. Observation-error paths use it before the
// child-derived restart-budget retention so a confirmed operation blocker keeps
// its Progressing reason when every RoleInstanceSet was read successfully.
func currentRBGObservedBlocker(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	observations map[string]risObservation,
	facts rbgRuntimeFacts,
	entryBlocker *metav1.Condition,
) *metav1.Condition {
	reason, message := rbgCurrentBlocker(observations, facts, entryBlocker, nil)
	if reason == "" {
		return nil
	}
	return &metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            boundConditionMessage(message),
		ObservedGeneration: rbg.Generation,
	}
}

// A failed capacity or rollout read stops role operations. Other readable
// children can still confirm exhaustion without changing the last replica counts.
func (r *RoleBasedGroupReconciler) reportRoleObservationError(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	entryBlockers *rbgEntryBlockers,
	cause error,
) error {
	if entryBlockers == nil {
		entryBlockers = &rbgEntryBlockers{}
	}
	if !allRolesUseRoleInstanceSet(rbg) {
		return cause
	}
	warnOnDegraded := !apimeta.IsStatusConditionTrue(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
	observations, readErr := r.collectRISObservations(ctx, rbg)
	refreshEntryChildBlocker(rbg, observations, readErr, entryBlockers)
	facts := r.observeRuntimeFacts(ctx, rbg)
	degradedChanged := r.updateRBGDegradedCondition(rbg, observations, facts)
	progressChanged := recordRBGObservationError(rbg, entryBlockers.own, cause)
	if entryBlockers.child != nil && entryBlockers.own == nil {
		// This earlier error path stops before the normal status write, but the
		// KEP-502 retention rule is the same: a failed rollout read is not
		// evidence that a child-derived restart-budget fact cleared. When the
		// RoleInstanceSet reads succeeded, the fresh child facts first compete
		// through family precedence so a confirmed higher-priority blocker keeps
		// its Progressing reason instead of being masked by the budget fact.
		var blocker *metav1.Condition
		if readErr == nil {
			blocker = currentRBGObservedBlocker(rbg, observations, facts, nil)
		}
		if blocker != nil {
			progressChanged = apimeta.SetStatusCondition(&rbg.Status.Conditions, *blocker) || progressChanged
		} else if retained := childDerivedBlockerForObservationFailure(entryBlockers.child, cause); retained != nil {
			progressChanged = apimeta.SetStatusCondition(&rbg.Status.Conditions, *retained) || progressChanged
		}
	}
	if degradedChanged || progressChanged || rbg.Status.ObservedGeneration != rbg.Generation {
		rbg.Status.ObservedGeneration = rbg.Generation
		return stderrors.Join(cause, r.applyGroupStatus(ctx, rbg, warnOnDegraded))
	}
	return cause
}

func (observation risObservation) degradationStatus() v1.ConditionStatus {
	condition := observation.degraded
	if observation.exists && condition != nil && condition.ObservedGeneration == observation.generation {
		return condition.Status
	}
	return v1.ConditionUnknown
}

func (r *RoleBasedGroupReconciler) updateRBGDegradedCondition(
	rbg *workloadsv1alpha2.RoleBasedGroup, observations map[string]risObservation, facts rbgRuntimeFacts,
) bool {
	depsNotReady := sets.New(facts.depsNotReady...)
	var degraded, unconfirmed, gatedMissing []string
	confirmedFalse := 0
	for _, role := range rbg.Spec.Roles {
		obs, observed := observations[role.Name]
		switch obs.degradationStatus() {
		case v1.ConditionTrue:
			degraded = append(degraded, role.Name)
		case v1.ConditionFalse:
			confirmedFalse++
		default:
			// A role whose RIS is confirmed absent solely because its dependency gate
			// is unmet has no instances that could exhaust recovery. Read errors and
			// foreign sets are excluded because collectRISObservations omits them.
			if observed && !obs.exists && depsNotReady.Has(role.Name) {
				gatedMissing = append(gatedMissing, role.Name)
				continue
			}
			unconfirmed = append(unconfirmed, role.Name)
		}
	}
	// Promote gated-missing roles back to unconfirmed when no owned set has
	// confirmed clearing: a fully gated RBG with zero confirmations stays Unknown
	// rather than asserting AsExpected.
	if len(degraded) == 0 && len(unconfirmed) == 0 && len(gatedMissing) > 0 && confirmedFalse == 0 {
		unconfirmed = gatedMissing
	}
	condition := metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupDegraded),
		Status:             metav1.ConditionFalse,
		Reason:             constants.DegradedReasonAsExpected,
		Message:            "all roles have automatic group recovery available",
		ObservedGeneration: rbg.Generation,
	}
	switch {
	case len(degraded) > 0:
		sort.Strings(degraded)
		condition.Status = metav1.ConditionTrue
		condition.Reason = constants.ProgressingReasonGroupRestartBudgetExceeded
		condition.Message = fmt.Sprintf("automatic group recovery exhausted for roles %s; annotate the affected RoleInstances with %s=true to recover", utils.SummarizeNames(degraded), constants.RoleInstanceRecoverAnnotationKey)
	case len(unconfirmed) > 0:
		sort.Strings(unconfirmed)
		condition.Status = metav1.ConditionUnknown
		condition.Reason = constants.DegradedReasonObservationIncomplete
		condition.Message = fmt.Sprintf("automatic group recovery state of roles %s is not confirmed", utils.SummarizeNames(unconfirmed))
	}
	return apimeta.SetStatusCondition(&rbg.Status.Conditions, condition)
}

// reportRBGProgressingBlocker records a controller-owned blocker and observedGeneration
// even when reconciliation stops before the normal status path, so preflight failures
// never skip the generation write required by KEP-502.
func (r *RoleBasedGroupReconciler) reportRBGProgressingBlocker(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	entryBlockers *rbgEntryBlockers,
	reason, message string,
) error {
	if entryBlockers == nil {
		entryBlockers = &rbgEntryBlockers{}
	}
	// No allRolesUseRoleInstanceSet guard here: in v0.10 a mixed-backend RBG is
	// exactly the object preCheck freezes, and this is the only status path that
	// runs for it. Skipping the write would leave a frozen object looking healthy
	// in status, violating the generation-write contract above. Both the
	// Progressing blocker and the Degraded condition below are therefore
	// intentionally written on this blocker path even for a mixed-backend RBG,
	// which never carried a KEP-502 condition pair in v0.9. The guard on the
	// normal-path condition computation (updateRBGWorkloadConditions and friends)
	// still keeps the KEP-502 family to the all-RoleInstanceSet reconcile.
	// Ready is the exception: updateRBGStatus owns Ready for all-RoleInstanceSet
	// RBGs with the KEP-502 compatibility semantics (all-replicas-ready plus the
	// InvalidExcludedOrdinals reason), so this path must not rewrite it. A
	// mixed-backend RBG never reaches updateRBGStatus in v0.10, so its historical
	// Ready=True is rewritten here to keep a frozen object from looking healthy to
	// consumers such as RoleBasedGroupSet child aggregation.
	reason, message = retainRBGBlockerFamily(rbg, entryBlockers.own, reason, message)
	condition := metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            boundConditionMessage(message),
		ObservedGeneration: rbg.Generation,
	}
	// The own-operation blocker competes with fresh child blockers through the
	// documented family precedence instead of replacing them: this controller's
	// quota failure must not hide a RoleInstanceSet's current permission denial,
	// and the budget fact must not hide that permission denial either.
	// The historical entry blocker keeps its stricter generation confirmation;
	// the new own-operation failure is a current fact without one.
	// A failed observation keeps a child-derived restart-budget blocker only when
	// the own failure is unclassified or not a known operation-family blocker:
	// an incomplete read is not evidence that the child fact cleared, but a
	// confirmed operation blocker must not be masked by the budget fact.
	warnOnDegraded := !apimeta.IsStatusConditionTrue(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
	observations, readErr := r.collectRISObservations(ctx, rbg)
	refreshEntryChildBlocker(rbg, observations, readErr, entryBlockers)
	var facts rbgRuntimeFacts
	if readErr == nil {
		facts = r.observeRuntimeFacts(ctx, rbg)
	}
	// Restart-budget facts are observed from RoleInstanceSets. A gang or
	// dependency read failure must not preserve a child blocker that the
	// successful RoleInstanceSet reads already show as cleared.
	childBlocker := entryBlockers.child
	if readErr != nil {
		childBlocker = childDerivedBlockerForObservationFailure(entryBlockers.child, readErr)
	}
	takeChildBlocker := childBlocker != nil && (reason == constants.ProgressingReasonUnclassifiedBlocker ||
		!isRBGBlockerFamily(reason))
	r.updateRBGDegradedCondition(rbg, observations, facts)
	if readErr == nil {
		// Fresh RoleInstanceSet observations are available, so the own failure
		// and child blockers compete through family precedence first; the budget
		// fact is kept only when no confirmed blocker-family reason results.
		if computed := computeRBGProgressingCondition(
			rbg, rbg.Status.RoleStatuses, observations, nil, facts,
			entryBlockers.own, &rbgOwnBlocker{reason: reason, message: message},
		); isRBGBlockerFamily(computed.Reason) && computed.Status == metav1.ConditionTrue {
			computed.Message = boundConditionMessage(computed.Message)
			condition = computed
		} else if takeChildBlocker {
			condition = *childBlocker
		}
	} else if takeChildBlocker {
		condition = *childBlocker
	}
	apimeta.SetStatusCondition(&rbg.Status.Conditions, condition)
	if !allRolesUseRoleInstanceSet(rbg) {
		apimeta.SetStatusCondition(&rbg.Status.Conditions, metav1.Condition{
			Type:               string(workloadsv1alpha2.RoleBasedGroupReady),
			Status:             metav1.ConditionFalse,
			Reason:             condition.Reason,
			Message:            fmt.Sprintf("reconciliation is blocked: %s", condition.Message),
			ObservedGeneration: rbg.Generation,
		})
	}
	rbg.Status.ObservedGeneration = rbg.Generation
	return r.applyGroupStatus(ctx, rbg, warnOnDegraded)
}

// finalizeRBGProgressingCondition recomputes the Progressing condition after the
// role operations succeeded, without carrying the entry blocker. A fresh successful
// observation is what clears a previously confirmed controller-owned blocker family.
func (r *RoleBasedGroupReconciler) finalizeRBGProgressingCondition(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	expectedRevisions map[string]string,
	entryBlockers *rbgEntryBlockers,
) error {
	if !allRolesUseRoleInstanceSet(rbg) {
		return nil
	}
	warnOnDegraded := !apimeta.IsStatusConditionTrue(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
	// Only the child-derived restart-budget fact is carried: the own entry
	// blocker must be cleared by this successful retry.
	childEvidence := &rbgEntryBlockers{
		child: entryBlockers.child,
	}
	// Capture the status before the recompute so an unchanged condition set skips
	// the SSA patch, mirroring updateRBGStatus. During the whole exhaustion window
	// this finalization runs on every successful reconcile, and a level-triggered
	// patch there would only churn the API server.
	oldStatus := *rbg.Status.DeepCopy()
	r.updateRBGWorkloadConditions(ctx, rbg, roleStatuses, expectedRevisions, r.observeRuntimeFacts(ctx, rbg), childEvidence)
	if reflect.DeepEqual(oldStatus, rbg.Status) {
		return nil
	}
	return r.applyGroupStatus(ctx, rbg, warnOnDegraded)
}

// rbgRuntimeFacts carries the RBG-owned runtime facts and their observation
// errors. A read error means the fact is unknown, not false: publishing a
// cleared waiting or dependency fact on a failed read would fabricate an
// observation, contrary to KEP-502's ObservationIncomplete rule.
type rbgRuntimeFacts struct {
	// gangWaiting reports whether the RBG's gang is currently waiting.
	gangWaiting bool
	// gangReadErr is set when the PodGroup could not be read for a reason other
	// than being absent.
	gangReadErr error
	// depsNotReady lists roles whose dependency gate is currently unmet.
	depsNotReady []string
	// depsReadErr is set when a dependency readiness observation failed.
	depsReadErr error
}

// observationError joins the runtime observation errors, or returns nil when
// every fact was observed.
func (facts rbgRuntimeFacts) observationError() error {
	return stderrors.Join(facts.gangReadErr, facts.depsReadErr)
}

// observeRuntimeFacts collects the gang and dependency facts the RBG itself
// observes on every reconcile.
func (r *RoleBasedGroupReconciler) observeRuntimeFacts(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) rbgRuntimeFacts {
	gangWaiting, gangReadErr := r.observeGangWaiting(ctx, rbg)
	depsNotReady, depsReadErr := r.unreadyDependencies(ctx, rbg)
	return rbgRuntimeFacts{
		gangWaiting:  gangWaiting,
		gangReadErr:  gangReadErr,
		depsNotReady: depsNotReady,
		depsReadErr:  depsReadErr,
	}
}

// isRBGBlockerFamily reports whether the reason is a current-blocker family reason
// rather than an activity or child-readiness reason.
func isRBGBlockerFamily(reason string) bool {
	for _, family := range rbgBlockerFamilyPriority {
		if family == reason {
			return true
		}
	}
	return false
}

// isRBGRecomputedBlockerFamily reports whether the family is a blocker fact the
// RBG re-observes on every reconcile from child or runtime state (restart
// budgets, gang waiting, and dependencies). Such facts must not be carried as
// controller-owned entry blockers or retained across unclassified errors: once
// the fresh observation clears, a carried condition would keep reporting the
// family — with an empty role list — instead of letting the status move on. A
// failed observation is the exception: it is not evidence that the child-derived
// restart-budget fact cleared.
func isRBGRecomputedBlockerFamily(reason string) bool {
	return reason == constants.ProgressingReasonRestartBudgetExceeded ||
		reason == constants.ProgressingReasonWaitingForGang ||
		reason == constants.ProgressingReasonWaitingForDependencies
}

// isConfirmedRBGBlocker reports whether condition is a Progressing blocker confirmed
// for the RBG's current generation. Unclassified blockers and recomputed families
// (gang waiting, dependencies) are excluded: the former is not a confirmed family,
// and the latter must be re-observed every reconcile.
func isConfirmedRBGBlocker(rbg *workloadsv1alpha2.RoleBasedGroup, condition *metav1.Condition) bool {
	return condition != nil &&
		condition.Status == metav1.ConditionTrue &&
		condition.ObservedGeneration == rbg.Generation &&
		condition.Reason != constants.ProgressingReasonUnclassifiedBlocker &&
		!isRBGRecomputedBlockerFamily(condition.Reason) &&
		isRBGBlockerFamily(condition.Reason)
}

// confirmedRBGBlocker returns the first confirmed current-generation blocker among
// the entry snapshot and the live Progressing condition. The entry snapshot is
// preferred because the normal status path can already have overwritten status.
func confirmedRBGBlocker(rbg *workloadsv1alpha2.RoleBasedGroup, entryBlocker *metav1.Condition) *metav1.Condition {
	for _, source := range []*metav1.Condition{
		entryBlocker,
		apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing)),
	} {
		if isConfirmedRBGBlocker(rbg, source) {
			return source
		}
	}
	return nil
}

// rbgEntryOwnBlocker snapshots the Progressing blocker confirmed for the RBG's
// current generation at reconcile entry, before the normal status path can
// overwrite it. The snapshot is carried through aggregation and retained when a
// later role operation fails with an unclassifiable error.
func rbgEntryOwnBlocker(rbg *workloadsv1alpha2.RoleBasedGroup) *metav1.Condition {
	if blocker := confirmedRBGBlocker(rbg, nil); blocker != nil {
		return blocker.DeepCopy()
	}
	return nil
}

// retainRBGBlockerFamily keeps a previously confirmed blocker family for the current
// target when the new controller-owned error cannot be classified: an unclassifiable
// error does not establish that the confirmed blocker no longer holds, and the new
// error stays in the message. The entry snapshot is preferred because the normal
// status path can already have overwritten the persisted condition with the child
// aggregation; the current condition remains a fallback for child-reported families.
// A specific new error or a fresh success replaces the prior family.
func retainRBGBlockerFamily(rbg *workloadsv1alpha2.RoleBasedGroup, entryBlocker *metav1.Condition, reason, message string) (string, string) {
	if reason != constants.ProgressingReasonUnclassifiedBlocker {
		return reason, message
	}
	if source := confirmedRBGBlocker(rbg, entryBlocker); source != nil {
		return source.Reason, fmt.Sprintf("%s%s%s",
			stripUnclassifiedSuffix(source.Message), unclassifiedSuffixSeparator, message)
	}
	return reason, message
}

// unclassifiedSuffixSeparator separates a retained blocker's base message from
// the latest unclassified error appended to it.
const unclassifiedSuffixSeparator = "; latest unclassified error: "

// stripUnclassifiedSuffix removes a previously appended latest-error suffix.
// Retention is evaluated against the persisted entry condition, whose message
// already carries the suffix from the previous retry; without stripping it the
// message would grow on every reconcile until the API limit rejects the write.
func stripUnclassifiedSuffix(message string) string {
	if index := strings.Index(message, unclassifiedSuffixSeparator); index >= 0 {
		return message[:index]
	}
	return message
}

// rbgEntryChildBlocker returns a persisted restart-budget fact confirmed for
// the RBG's current generation at reconcile entry. Unlike the own blocker, this
// fact is child-derived and must be tracked separately from the mutable RBG
// condition and controller-owned entry evidence.
func rbgEntryChildBlocker(rbg *workloadsv1alpha2.RoleBasedGroup) *metav1.Condition {
	condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if condition == nil ||
		condition.Status != metav1.ConditionTrue ||
		condition.ObservedGeneration != rbg.Generation ||
		condition.Reason != constants.ProgressingReasonRestartBudgetExceeded {
		return nil
	}
	return condition.DeepCopy()
}

// restartBudgetBlockerFromObservations returns a current child-derived
// restart-budget blocker from successful RoleInstanceSet observations. It is
// tracked separately from runtime facts so a gang or dependency read failure
// cannot discard a child fact that the successful RoleInstanceSet reads confirm.
func restartBudgetBlockerFromObservations(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	observations map[string]risObservation,
) *metav1.Condition {
	var roles []string
	for roleName, observation := range observations {
		if observation.progressing == nil ||
			observation.progressing.Status != v1.ConditionTrue ||
			observation.progressing.ObservedGeneration != observation.generation ||
			observation.progressing.Reason != constants.ProgressingReasonRestartBudgetExceeded {
			continue
		}
		roles = append(roles, roleName)
	}
	if len(roles) == 0 {
		return nil
	}
	return &metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             constants.ProgressingReasonRestartBudgetExceeded,
		Message:            rbgBlockerMessage(constants.ProgressingReasonRestartBudgetExceeded, roles, 0),
		ObservedGeneration: rbg.Generation,
	}
}

// refreshEntryChildBlocker updates the separately tracked child-derived blocker
// from every RoleInstanceSet that could be observed. A claimability rejection is
// evidence that the foreign child does not belong to this RBG, so it clears a
// stale fact when no claimable sibling still reports restart-budget exhaustion.
// When a child is observed, the retained role set narrows to the exhausted roles
// that were successfully observed: an unobserved sibling cannot be reported as
// still exhausted, and a read failure alone is not evidence that it cleared, so
// a read failure with no fresh exhausted roles leaves the prior fact intact.
func refreshEntryChildBlocker(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	observations map[string]risObservation,
	readErr error,
	entryBlockers *rbgEntryBlockers,
) {
	if fresh := restartBudgetBlockerFromObservations(rbg, observations); fresh != nil {
		entryBlockers.child = fresh
		return
	}
	if readErr == nil || allObservationErrorsAreClaimability(readErr) {
		entryBlockers.child = nil
	}
}

func allObservationErrorsAreClaimability(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, constituent := range joined.Unwrap() {
			if !allObservationErrorsAreClaimability(constituent) {
				return false
			}
		}
		return true
	}
	return stderrors.Is(err, reconciler.ErrWorkloadNotClaimable)
}

// observationIncompleteSuffixSeparator separates a retained child-derived
// blocker's base message from the latest observation error appended to it.
const observationIncompleteSuffixSeparator = "; observation incomplete: "

// stripObservationIncompleteSuffix removes a previously appended
// observation-error suffix. Retention is evaluated against the persisted
// condition, whose message already carries the suffix from the previous retry;
// without stripping it the message would grow on every reconcile until the API
// limit rejects the write.
func stripObservationIncompleteSuffix(message string) string {
	if index := strings.Index(message, observationIncompleteSuffixSeparator); index >= 0 {
		return message[:index]
	}
	return message
}

// childDerivedBlockerForObservationFailure returns a persisted restart-budget
// blocker that must survive an incomplete observation. Unlike a controller-owned
// entry blocker, this fact is re-observed from children on every successful
// reconcile; a failed read is therefore not evidence that it cleared.
func childDerivedBlockerForObservationFailure(entryChildBlocker *metav1.Condition, observationErr error) *metav1.Condition {
	if observationErr == nil {
		return nil
	}
	if entryChildBlocker == nil ||
		entryChildBlocker.Status != metav1.ConditionTrue ||
		entryChildBlocker.Reason != constants.ProgressingReasonRestartBudgetExceeded {
		return nil
	}
	retained := entryChildBlocker.DeepCopy()
	retained.LastTransitionTime = metav1.Now()
	retained.Message = boundConditionMessage(fmt.Sprintf("%s%s%v",
		stripObservationIncompleteSuffix(entryChildBlocker.Message), observationIncompleteSuffixSeparator, observationErr))
	return retained
}

// collectRISObservations reads each role's RoleInstanceSet. A missing RIS is a fact
// (child not established or being replaced), not an observation failure; any other read
// error is returned so the caller reports Unknown.
func (r *RoleBasedGroupReconciler) collectRISObservations(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
) (map[string]risObservation, error) {
	result := make(map[string]risObservation, len(rbg.Spec.Roles))
	var readErrs []error
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		observation, err := r.observeRoleInstanceSet(ctx, rbg, role)
		if err != nil {
			readErrs = append(readErrs, fmt.Errorf("observe RoleInstanceSet for role %s: %w", role.Name, err))
			// A deterministic claimability rejection proves that this object is not
			// the RBG's child. Treat it as absent for durable evidence while still
			// reporting the ownership conflict.
			if observation.claimabilityFailure {
				result[role.Name] = observation
			}
			continue
		}
		result[role.Name] = observation
	}
	return result, stderrors.Join(readErrs...)
}

func (r *RoleBasedGroupReconciler) observeRoleInstanceSet(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec) (risObservation, error) {
	set := &workloadsv1alpha2.RoleInstanceSet{}
	key := types.NamespacedName{Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace}
	if err := r.client.Get(ctx, key, set); err != nil {
		if apierrors.IsNotFound(err) {
			return risObservation{}, nil
		}
		return risObservation{}, err
	}
	// An orphan belongs to the group only when it carries the group label, so
	// observation follows the same claimability rule as role reconciliation.
	if err := reconciler.CheckWorkloadClaimable(set, rbg); err != nil {
		return risObservation{exists: false, claimabilityFailure: true}, fmt.Errorf("%s: %w", key, err)
	}
	observation := risObservation{
		exists:        true,
		generation:    set.Generation,
		revisionLabel: set.Labels[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)],
	}
	for i := range set.Status.Conditions {
		condition := &set.Status.Conditions[i]
		switch condition.Type {
		case workloadsv1alpha2.RoleInstanceSetProgressing:
			observation.progressing = condition
		case workloadsv1alpha2.RoleInstanceSetDegraded:
			observation.degraded = condition
		}
	}
	return observation, nil
}

// gangPodGroupGVKs covers both supported gang implementations.
var gangPodGroupGVKs = [][2]string{
	{"scheduling.volcano.sh/v1beta1", "PodGroup"},
	{"scheduling.x-k8s.io/v1alpha1", "PodGroup"},
}

// observeGangWaiting reports whether the gang is waiting from runtime gang-scheduling
// state. The observation is gated on the RBG's gang strategy: RBGs without gang
// scheduling make no PodGroup requests at all, because each unstructured lookup
// would otherwise be two uncached API-server round trips on every status
// computation. A missing PodGroup before its first reconcile is not a waiting
// fact, and a same-name PodGroup that is not controlled by this RBG is never
// this RBG's fact.
func (r *RoleBasedGroupReconciler) observeGangWaiting(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) (bool, error) {
	if r.apiReader == nil {
		// No gang observation is available; do not report a waiting fact.
		return false, nil
	}
	strategy, err := gangcommon.GetGangStrategy(ctx, r.client, rbg)
	if err != nil {
		// A CoordinatedPolicy read failure cannot determine whether gang
		// scheduling applies at all. Reporting not-waiting would fabricate a
		// cleared fact while the reconcile later aborts on the same error, so
		// the observation is reported as incomplete instead.
		return false, err
	}
	if strategy == nil {
		// Gang scheduling is not enabled: a fact, not an error.
		return false, nil
	}
	for _, gvk := range gangPodGroupGVKs {
		podGroup := &unstructured.Unstructured{}
		podGroup.SetAPIVersion(gvk[0])
		podGroup.SetKind(gvk[1])
		if err := r.apiReader.Get(ctx, types.NamespacedName{Name: rbg.Name, Namespace: rbg.Namespace}, podGroup); err != nil {
			if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
				// This backend has no PodGroup for the RBG: a fact, not an
				// observation failure.
				continue
			}
			// A read failure cannot confirm either waiting or not-waiting.
			// Returning the error lets the caller report ObservationIncomplete
			// instead of fabricating a cleared waiting fact.
			return false, err
		}
		if !podGroupControlledByRBG(podGroup, rbg) {
			continue
		}
		return podGroupWaiting(podGroup), nil
	}
	return false, nil
}

// podGroupControlledByRBG reports whether the PodGroup carries this RBG's controller
// reference. Both supported gang implementations create PodGroups with one.
func podGroupControlledByRBG(podGroup *unstructured.Unstructured, rbg *workloadsv1alpha2.RoleBasedGroup) bool {
	references, ok, _ := unstructured.NestedSlice(podGroup.Object, "metadata", "ownerReferences")
	if !ok {
		return false
	}
	for _, reference := range references {
		entry, ok := reference.(map[string]interface{})
		if !ok {
			continue
		}
		controller, _, _ := unstructured.NestedBool(entry, "controller")
		uid, _, _ := unstructured.NestedString(entry, "uid")
		if controller && uid == string(rbg.UID) {
			return true
		}
	}
	return false
}

// podGroupWaiting classifies gang waiting from the runtime facts. The phase is
// evaluated first: Volcano never clears a written Unschedulable condition — once
// the gang fits, the plugin writes Scheduled=True instead, and Volcano itself
// only trusts Unschedulable while its transitionID matches the current
// scheduling session. A group that is Running, already Scheduling
// (scheduler-plugins), in a terminal phase, or has no phase is therefore not
// waiting regardless of leftover conditions. Pending waits for admission and
// Unknown means part of the gang cannot be scheduled. While the group is still
// Inqueue, an Unschedulable=True condition means the gang cannot currently be
// filled.
func podGroupWaiting(podGroup *unstructured.Unstructured) bool {
	phase, _, _ := unstructured.NestedString(podGroup.Object, "status", "phase")
	switch phase {
	case "Pending", "Unknown":
		return true
	case "Inqueue":
		conditions, ok, _ := unstructured.NestedSlice(podGroup.Object, "status", "conditions")
		if ok {
			for _, raw := range conditions {
				condition, valid := raw.(map[string]interface{})
				if !valid {
					continue
				}
				conditionType, _, _ := unstructured.NestedString(condition, "type")
				status, _, _ := unstructured.NestedString(condition, "status")
				if conditionType == "Unschedulable" && status == "True" {
					return true
				}
			}
		}
		return false
	default:
		return false
	}
}

// classifyGangIncompatibility distinguishes missing scheduler capability from an
// unsatisfiable gang configuration.
func classifyGangIncompatibility(err error) string {
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "not support") || strings.Contains(message, "unsupported") ||
		strings.Contains(message, "does not support") {
		return constants.ProgressingReasonSchedulerUnsupported
	}
	return constants.ProgressingReasonIncompatibleGangConfig
}

// unreadyDependencies returns role names whose dependencies fail the same readiness
// gate the reconciler uses for execution (CheckWorkloadReady over the dispatched
// child replicas, including the maxSkew coordination exception). Reusing the
// execution predicate keeps the reported blocker from disagreeing with the gate
// during coordinated rollouts. Dependencies are declared in the RBG spec and cross
// roles, so RIS cannot observe them. Read failures other than NotFound are
// returned: an unobserved dependency gate is unknown, not ready.
func (r *RoleBasedGroupReconciler) unreadyDependencies(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) ([]string, error) {
	var notReady []string
	var observationErrs []error
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		if len(role.Dependencies) == 0 {
			continue
		}
		for _, dependency := range role.Dependencies {
			depRole, err := rbg.GetRole(dependency)
			if err != nil {
				// The dependency role is declared in the spec; a lookup failure means
				// the gate itself cannot be satisfied.
				notReady = append(notReady, role.Name)
				break
			}
			workloadReconciler, err := r.getOrCreateWorkloadReconciler(ctx, depRole.GetWorkloadSpec())
			if err != nil {
				// An observation error must not fabricate a ready or blocked fact.
				observationErrs = append(observationErrs, fmt.Errorf("observe dependency %s for role %s: %w", dependency, role.Name, err))
				continue
			}
			ready, err := workloadReconciler.CheckWorkloadReady(ctx, rbg, depRole)
			if err != nil {
				if apierrors.IsNotFound(err) {
					// A missing dependency child is a fact: the dependency is not ready.
					notReady = append(notReady, role.Name)
					break
				}
				// An observation error must not fabricate a ready or blocked fact.
				observationErrs = append(observationErrs, fmt.Errorf("check dependency %s for role %s: %w", dependency, role.Name, err))
				continue
			}
			if !ready {
				notReady = append(notReady, role.Name)
				break
			}
		}
	}
	sort.Strings(notReady)
	return notReady, stderrors.Join(observationErrs...)
}

// computeRBGProgressingCondition builds the single RBG Progressing condition.
func computeRBGProgressingCondition(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	observations map[string]risObservation,
	expectedRevisions map[string]string,
	facts rbgRuntimeFacts,
	entryBlocker *metav1.Condition,
	ownBlocker *rbgOwnBlocker,
) metav1.Condition {
	condition := metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupProgressing),
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: rbg.Generation,
	}

	blockerReason, blockerMessage := rbgCurrentBlocker(observations, facts, entryBlocker, ownBlocker)
	if blockerReason != "" {
		condition.Reason = blockerReason
		condition.Message = blockerMessage
		return condition
	}

	if reason, message := rbgCurrentActivity(rbg, observations); reason != "" {
		condition.Reason = reason
		condition.Message = message
		return condition
	}

	if allRoleProgressPaused(observations) {
		condition.Status = metav1.ConditionFalse
		condition.Reason = constants.ProgressingReasonPaused
		condition.Message = "all role progress is paused"
		return condition
	}

	if restartBudget := restartBudgetBlockerFromObservations(rbg, observations); restartBudget != nil {
		// Exhaustion explains why the remaining target cannot converge, but it is the
		// lowest-priority Progressing fact: operation blockers, concurrent rollouts,
		// and active workflows keep their own reason. Degraded remains the alerting
		// condition for this fact.
		condition.Reason = restartBudget.Reason
		condition.Message = restartBudget.Message
		return condition
	}

	if reason, message := rbgChildReadiness(rbg, roleStatuses); reason != "" {
		condition.Reason = reason
		condition.Message = message
		return condition
	}

	// RBG completion is computed from the RBG's own target: every role's dispatched
	// revision label matches the expected revision, the RIS reports Converged at its
	// scope, and the role reached the final update scope. A coordinated rollout between
	// steps fails the update-scope check, so RBG stays Progressing=True.
	if !rbgOwnTargetComplete(rbg, roleStatuses, observations, expectedRevisions) {
		condition.Reason = constants.ProgressingReasonRoleInstanceSetUpdated
		return condition
	}

	condition.Status = metav1.ConditionFalse
	condition.Reason = constants.ProgressingReasonConverged
	return condition
}

func rbgCurrentBlocker(
	observations map[string]risObservation,
	facts rbgRuntimeFacts,
	entryBlocker *metav1.Condition,
	ownBlocker *rbgOwnBlocker,
) (string, string) {
	// All current blockers, including RBG-owned gang and dependency facts, compete
	// through the KEP-502 family precedence: gang and dependencies rank below
	// permission, admission, quota, and resources blockers.
	// RBG does not probe Pod-level errors itself.
	byFamily := make(map[string][]string)
	if facts.gangWaiting {
		byFamily[constants.ProgressingReasonWaitingForGang] = []string{}
	}
	if len(facts.depsNotReady) > 0 {
		byFamily[constants.ProgressingReasonWaitingForDependencies] = append(
			byFamily[constants.ProgressingReasonWaitingForDependencies], facts.depsNotReady...)
	}
	entryMessages := map[string]string{}
	if entryBlocker != nil && entryBlocker.Status == metav1.ConditionTrue &&
		entryBlocker.Reason != "" && entryBlocker.Reason != constants.ProgressingReasonUnclassifiedBlocker &&
		!isRBGRecomputedBlockerFamily(entryBlocker.Reason) &&
		isRBGBlockerFamily(entryBlocker.Reason) {
		// A controller-owned blocker confirmed for the current target is carried
		// until the role operation itself is retried later in this reconcile; the
		// child aggregation alone must not publish an unconfirmed clearing.
		if _, exists := byFamily[entryBlocker.Reason]; !exists {
			byFamily[entryBlocker.Reason] = []string{}
		}
		entryMessages[entryBlocker.Reason] = entryBlocker.Message
	}
	// A controller-owned operation failure observed in this reconcile is a
	// current fact: it competes by family even before it is persisted as a
	// condition, so a lower-priority own failure cannot replace a fresh
	// higher-priority child blocker.
	ownMessages := map[string]string{}
	if ownBlocker != nil && ownBlocker.reason != "" && isRBGBlockerFamily(ownBlocker.reason) {
		if _, exists := byFamily[ownBlocker.reason]; !exists {
			byFamily[ownBlocker.reason] = []string{}
		}
		ownMessages[ownBlocker.reason] = ownBlocker.message
	}
	for roleName, observation := range observations {
		if observation.progressing == nil || observation.progressing.Status != v1.ConditionTrue {
			continue
		}
		if observation.progressing.ObservedGeneration != observation.generation {
			// A condition written for an older RIS generation does not describe the
			// current target, and a legacy writer omitting observedGeneration does
			// not confirm the current generation.
			continue
		}
		mapped, ok := risReasonToRBG[observation.progressing.Reason]
		if !ok {
			continue
		}
		switch mapped {
		case constants.ProgressingReasonInvalidSpec,
			constants.ProgressingReasonPermissionDenied,
			constants.ProgressingReasonAdmissionDenied,
			constants.ProgressingReasonWaitingForQuota,
			constants.ProgressingReasonWaitingForResources,
			constants.ProgressingReasonUnclassifiedBlocker:
			byFamily[mapped] = append(byFamily[mapped], roleName)
		}
	}
	for _, family := range rbgBlockerFamilyPriority {
		if roles, ok := byFamily[family]; ok {
			if family == constants.ProgressingReasonWaitingForGang {
				return family, "gang scheduling preconditions are not satisfied"
			}
			if family == constants.ProgressingReasonWaitingForDependencies {
				return family, fmt.Sprintf("dependencies for roles %s are not ready", strings.Join(sortedCopy(roles), ", "))
			}
			if len(roles) == 0 {
				if message := ownMessages[family]; message != "" {
					return family, message
				}
				if message := entryMessages[family]; message != "" {
					return family, message
				}
			}
			own := ownMessages[family]
			message := rbgBlockerMessage(family, roles, rbgBlockerOwnReserve(own))
			if own != "" {
				// The own message is joined whole and only the combined text is bounded, so the
				// summary gives up room first and the controller's own diagnostic keeps every byte
				// the budget allows. A combined text that still does not fit is cut at the tail,
				// which costs the end of the own message; the warning gate compares the stored
				// condition with the previous one, so the cut costs text but does not make the
				// warning repeat.
				return family, boundConditionMessage(message + rbgBlockerOwnMessageSeparator + own)
			}
			return family, message
		}
	}
	return "", ""
}

// rbgBlockerOwnMessageSeparator joins the aggregated child blocker to the controller's
// own message.
const rbgBlockerOwnMessageSeparator = "; "

// rbgConditionMessageEllipsis marks a message boundConditionMessage cut short.
const rbgConditionMessageEllipsis = "..."

// rbgBlockerMessageCarriesOwnMessage reports whether a stored blocker message carries the
// controller's own message: as the whole text, in its bounded form, or as the tail
// rbgCurrentBlocker appends to the child aggregate. It sits next to that composition so a
// change to the join cannot leave a reader behind.
//
// The preCheck warning gate uses it to tell "the same failure" from "a new failure" while
// the child part of the message moves underneath: a RoleInstanceSet read that fails turns
// the aggregated message into the bare own message, and a child role list that shrinks
// changes the aggregate, but neither changes the preCheck error.
//
// The joined form is bounded as one message, so an own text long enough to fill the budget is
// cut inside itself and carries neither whole form. What survives is the start of the own
// message, as many bytes as the summary prefix left: the comparison for that case is against
// that budget, not against the whole failure. Without it a single oversized blocker whose
// child part flips between the aggregate and the bare error would replay its warning on every
// flip, which is the case the gate exists for.
func rbgBlockerMessageCarriesOwnMessage(stored, own string) bool {
	if stored == own || stored == boundConditionMessage(own) {
		return true
	}
	// Both joined forms are only meaningful for text that starts with the child summary the
	// writer produces. A bare validation error can carry separators of its own, and reading one
	// of those as the join extracts a fragment of the error that a different failure can happen
	// to start with, which would suppress a genuinely new warning.
	if !rbgBlockerChildSummary(stored) {
		return false
	}
	// The controller-owned segment has to be the whole own message, not a suffix of it: an own
	// error can end with text that a later failure produces exactly, and a suffix match would
	// take that for the join and suppress the new warning.
	if boundary := rbgBlockerOwnBoundary(stored); boundary >= 0 && stored[boundary:] == own {
		return true
	}
	// Only a text that was cut at the budget proves the summary prefix was the only thing in
	// front of the own segment; a shorter text could have been cut anywhere.
	if !strings.HasSuffix(stored, rbgConditionMessageEllipsis) ||
		len(stored) <= rbgMessageByteLimit-utf8.UTFMax {
		return false
	}
	body := strings.TrimSuffix(stored, rbgConditionMessageEllipsis)
	boundary := rbgBlockerOwnBoundary(body)
	if boundary < 0 {
		return false
	}
	tail := body[boundary:]
	return tail != "" && strings.HasPrefix(own, tail)
}

// rbgBlockerChildSummary reports whether text starts with the child-aggregated summary the writer
// produces: a known blocker family, then " affects ".
func rbgBlockerChildSummary(text string) bool {
	for _, family := range rbgBlockerFamilyPriority {
		if strings.HasPrefix(text, family+" affects ") {
			return true
		}
	}
	return false
}

// rbgBlockerOwnBoundary returns the index just past the separator that joins the child summary to
// the controller's own message, or -1 when the text carries none.
//
// It cannot simply take the first separator. The summary is a family and a list of role names,
// and when the own message fills the budget the role names do not fit: the writer states them as
// "; and N more" instead, which is a separator of its own. The own message can carry separators
// too, because a validation error echoes an annotation value verbatim. The join is therefore the
// first separator that is not followed by the omitted-role clause.
func rbgBlockerOwnBoundary(body string) int {
	from := 0
	for from < len(body) {
		idx := strings.Index(body[from:], rbgBlockerOwnMessageSeparator)
		if idx < 0 {
			return -1
		}
		boundary := from + idx + len(rbgBlockerOwnMessageSeparator)
		if !rbgOmittedRolesClause.MatchString(body[boundary:]) {
			return boundary
		}
		from = boundary
	}
	return -1
}

// rbgOmittedRolesClause matches the summary's statement about the roles that did not fit.
var rbgOmittedRolesClause = regexp.MustCompile(`^and [0-9]+ more`)

// rbgOwnBlocker carries a controller-owned operation failure observed in this
// reconcile. Unlike the entry blocker it is a current fact, so it needs no
// generation confirmation to compete in the blocker precedence.
type rbgOwnBlocker struct {
	reason  string
	message string
}

func rbgCurrentActivity(rbg *workloadsv1alpha2.RoleBasedGroup, observations map[string]risObservation) (string, string) {
	creating, recovering := missingChildRoles(rbg, observations)

	for _, activity := range rbgActivityPriority {
		var roles []string
		var roleDetails []string
		switch activity {
		case constants.ProgressingReasonCreating:
			roles = creating
		case constants.ProgressingReasonRecovering:
			roles = recovering
		}
		// RIS-reported activity aggregates with the RBG-owned classification: an RIS
		// that exists but is still establishing or recovering reports its own reason.
		for roleName, observation := range observations {
			if observation.progressing == nil || observation.progressing.Status != v1.ConditionTrue {
				continue
			}
			if observation.progressing.ObservedGeneration != observation.generation {
				continue
			}
			if mapped, ok := risReasonToRBG[observation.progressing.Reason]; ok && mapped == activity {
				roles = append(roles, roleName)
			}
		}
		if len(roles) > 0 {
			for _, role := range sortedCopy(roles) {
				roleDetails = append(roleDetails, describeRoleActivity(role, observations, activity))
			}
			return activity, fmt.Sprintf("%s in roles %s", activity, strings.Join(roleDetails, ", "))
		}
	}
	return "", ""
}

// describeRoleActivity names the role and, when the RIS reports a concrete workflow
// reason, the role's activity, so the message describes every concurrent activity
// for humans without becoming a machine interface.
func describeRoleActivity(roleName string, observations map[string]risObservation, aggregate string) string {
	observation, ok := observations[roleName]
	if !ok || observation.progressing == nil {
		return roleName
	}
	reason := observation.progressing.Reason
	if reason == "" || reason == aggregate {
		return roleName
	}
	return fmt.Sprintf("%s (%s)", roleName, reason)
}

// allRoleProgressPaused reports whether every role's RoleInstanceSet is observed and
// paused or converged, with at least one role paused. It runs only after the blocker
// and activity checks, so a role that is still recovering, updating, or scaling keeps
// the overall condition True.
func allRoleProgressPaused(observations map[string]risObservation) bool {
	paused := false
	for _, observation := range observations {
		if !observation.exists || observation.progressing == nil {
			return false
		}
		if observation.progressing.ObservedGeneration != observation.generation {
			// A stale child condition must not publish Paused for the current target.
			return false
		}
		switch {
		case observation.progressing.Reason == constants.ProgressingReasonPaused &&
			observation.progressing.Status == v1.ConditionFalse:
			paused = true
		case observation.progressing.Status == v1.ConditionFalse &&
			observation.progressing.Reason == constants.ProgressingReasonConverged:
		default:
			return false
		}
	}
	return paused
}

// missingChildRoles classifies required RIS objects that do not exist. It reads the
// persisted rbg.Status.RoleStatuses rather than the freshly constructed statuses: a
// missing RIS yields a fresh zero-valued entry, while the persisted non-zero counters
// are the durable evidence that the child was previously established and is now being
// replaced. Zero or absent persisted evidence maps to Creating.
func missingChildRoles(rbg *workloadsv1alpha2.RoleBasedGroup, observations map[string]risObservation) (creating, recovering []string) {
	statusMap := make(map[string]workloadsv1alpha2.RoleStatus, len(rbg.Status.RoleStatuses))
	for _, roleStatus := range rbg.Status.RoleStatuses {
		statusMap[roleStatus.Name] = roleStatus
	}
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		observation, ok := observations[role.Name]
		if !ok || observation.exists {
			continue
		}
		roleStatus := statusMap[role.Name]
		if roleStatus.Replicas > 0 || roleStatus.ReadyReplicas > 0 || roleStatus.UpdatedReplicas > 0 {
			recovering = append(recovering, role.Name)
		} else {
			creating = append(creating, role.Name)
		}
	}
	return creating, recovering
}

// rbgOwnTargetComplete reports whether the RBG's own target is complete: every role's
// dispatched revision matches, every RIS reports Converged, and every role reached the
// final update scope required by its own rollout strategy.
func rbgOwnTargetComplete(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	observations map[string]risObservation,
	expectedRevisions map[string]string,
) bool {
	statusMap := make(map[string]workloadsv1alpha2.RoleStatus, len(roleStatuses))
	for _, roleStatus := range roleStatuses {
		statusMap[roleStatus.Name] = roleStatus
	}
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		roleStatus, ok := statusMap[role.Name]
		if !ok || role.Replicas == nil {
			return false
		}
		observation, ok := observations[role.Name]
		if !ok || !observation.exists {
			return false
		}
		if expected, found := expectedRevisions[role.Name]; found && observation.revisionLabel != expected {
			return false
		}
		if observation.progressing == nil || observation.progressing.Status != v1.ConditionFalse ||
			observation.progressing.Reason != constants.ProgressingReasonConverged ||
			observation.progressing.ObservedGeneration != observation.generation {
			return false
		}
		if roleStatus.Replicas != *role.Replicas || roleStatus.ReadyReplicas != roleStatus.Replicas {
			return false
		}
		finalPartition := int32(0)
		if role.RolloutStrategy != nil && role.RolloutStrategy.RollingUpdate != nil && role.RolloutStrategy.RollingUpdate.Partition != nil {
			if value, err := intstr.GetScaledValueFromIntOrPercent(role.RolloutStrategy.RollingUpdate.Partition, int(*role.Replicas), true); err == nil {
				finalPartition = int32(value)
			}
		}
		if roleStatus.UpdatedReplicas < *role.Replicas-finalPartition {
			return false
		}
	}
	return true
}

func rbgChildReadiness(rbg *workloadsv1alpha2.RoleBasedGroup, roleStatuses []workloadsv1alpha2.RoleStatus) (string, string) {
	statusMap := make(map[string]workloadsv1alpha2.RoleStatus, len(roleStatuses))
	for _, roleStatus := range roleStatuses {
		statusMap[roleStatus.Name] = roleStatus
	}
	var notReady []string
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		roleStatus, ok := statusMap[role.Name]
		if !ok || role.Replicas == nil || *role.Replicas != roleStatus.Replicas || roleStatus.Replicas != roleStatus.ReadyReplicas {
			notReady = append(notReady, role.Name)
		}
	}
	if len(notReady) == 0 {
		return "", ""
	}
	return constants.ProgressingReasonRolesNotReady,
		fmt.Sprintf("roles %s are not ready", strings.Join(notReady, ", "))
}

func sortedCopy(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}
