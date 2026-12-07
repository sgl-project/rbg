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
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

const (
	AnnotationCustomizedActionContainers = "workloads.x-k8s.io/customized-action-containers"
	LabelWarmupAttempt                   = "workloads.x-k8s.io/warmup-attempt"

	CustomizedActionReasonCompleted            = "Completed"
	CustomizedActionReasonContainerExitCode    = "ContainerExitCode"
	CustomizedActionReasonContainerStartFailed = "ContainerStartFailed"
	CustomizedActionReasonImagePullFailed      = "ImagePullFailed"
	CustomizedActionReasonTimeout              = "Timeout"
	CustomizedActionReasonNodeNotSchedulable   = "NodeNotSchedulable"
	CustomizedActionReasonPodFailed            = "PodFailed"
	CustomizedActionReasonGlobalTimeout        = "GlobalTimeoutExceeded"

	ConditionCustomizedActionComplete = "CustomizedActionComplete"
	ConditionCustomizedActionFailed   = "CustomizedActionFailed"

	customizedActionTerminationMessageLimit = 1024
	customizedActionTerminationReasonLimit  = 128
	customizedActionEventMessageLimit       = 1024
	customizedActionSummaryMessageLimit     = 256
	customizedActionResultsMaxItems         = 1024
	customizedActionContainersMaxItems      = 1024
	customizedActionResultsStatusBudget     = 512 * 1024
)

type customizedActionContainerMapping struct {
	PodContainerName string   `json:"podContainerName"`
	ContainerNames   []string `json:"containerNames"`
}

func minimumCustomizedActionTimeout(actions []workloadsv1alpha2.WarmupActions) *int64 {
	var minimum *int64
	for i := range actions {
		customized := actions[i].CustomizedAction
		if customized == nil || customized.TimeoutSeconds == nil {
			continue
		}
		if minimum == nil || *customized.TimeoutSeconds < *minimum {
			value := *customized.TimeoutSeconds
			minimum = &value
		}
	}
	return minimum
}

// warmupPodSettings are the pod-level settings contributed by customized actions
// and applied to the single warmup Pod created for a node.
type warmupPodSettings struct {
	imagePullSecrets             []corev1.LocalObjectReference
	serviceAccountName           string
	securityContext              *corev1.PodSecurityContext
	automountServiceAccountToken *bool
}

// mergeWarmupPodSettings combines the pod-level settings of the actions merged
// onto one node. Pull secrets are unioned by name, preload secrets first, to
// preserve the order rendered before customized action secrets existed. Other
// settings apply to the whole Pod, so explicitly configured values must agree;
// an absent value is not a preference. Security contexts are compared as whole
// values, since merging them field by field could change their meaning.
func mergeWarmupPodSettings(actions []workloadsv1alpha2.WarmupActions) (warmupPodSettings, error) {
	var settings warmupPodSettings
	secretNames := make(map[string]bool)
	for i := range actions {
		if actions[i].ImagePreload == nil {
			continue
		}
		for _, secret := range actions[i].ImagePreload.PullSecrets {
			if secretNames[secret.Name] {
				continue
			}
			secretNames[secret.Name] = true
			settings.imagePullSecrets = append(settings.imagePullSecrets, secret)
		}
	}

	var serviceAccountSet, tokenSet, securityContextSet bool
	for i := range actions {
		if actions[i].CustomizedAction == nil {
			continue
		}
		action := actions[i].CustomizedAction

		for _, secret := range action.ImagePullSecrets {
			if secretNames[secret.Name] {
				continue
			}
			secretNames[secret.Name] = true
			settings.imagePullSecrets = append(settings.imagePullSecrets, secret)
		}
		if action.ServiceAccountName != "" {
			if serviceAccountSet && settings.serviceAccountName != action.ServiceAccountName {
				return warmupPodSettings{}, fmt.Errorf(
					"customizedAction.serviceAccountName conflicts across actions merged into the same Pod")
			}
			settings.serviceAccountName = action.ServiceAccountName
			serviceAccountSet = true
		}
		if action.AutomountServiceAccountToken != nil {
			if tokenSet && *settings.automountServiceAccountToken != *action.AutomountServiceAccountToken {
				return warmupPodSettings{}, fmt.Errorf(
					"customizedAction.automountServiceAccountToken conflicts across actions merged into the same Pod")
			}
			token := *action.AutomountServiceAccountToken
			settings.automountServiceAccountToken = &token
			tokenSet = true
		}
		if action.SecurityContext != nil {
			if securityContextSet &&
				!apiequality.Semantic.DeepEqual(settings.securityContext, action.SecurityContext) {
				return warmupPodSettings{}, fmt.Errorf(
					"customizedAction.securityContext conflicts across actions merged into the same Pod")
			}
			settings.securityContext = action.SecurityContext.DeepCopy()
			securityContextSet = true
		}
	}
	return settings, nil
}

// validateMergedWarmupPodSettings reports, for every target node, whether the
// actions merged onto it can share one Pod. Nodes are visited in name order so
// the reported conflict does not depend on map iteration order.
func validateMergedWarmupPodSettings(desiredNodes map[string][]workloadsv1alpha2.WarmupActions) error {
	nodeNames := make([]string, 0, len(desiredNodes))
	for nodeName := range desiredNodes {
		nodeNames = append(nodeNames, nodeName)
	}
	sort.Strings(nodeNames)
	for _, nodeName := range nodeNames {
		if _, err := mergeWarmupPodSettings(desiredNodes[nodeName]); err != nil {
			return fmt.Errorf("node %q: %w", nodeName, err)
		}
	}
	return nil
}

func customizedActionMappingsFromPod(pod *corev1.Pod) ([]customizedActionContainerMapping, error) {
	raw := pod.Annotations[AnnotationCustomizedActionContainers]
	if raw == "" {
		return nil, nil
	}
	var mappings []customizedActionContainerMapping
	if err := json.Unmarshal([]byte(raw), &mappings); err != nil {
		return nil, fmt.Errorf("decode customized action mappings: %w", err)
	}
	return mappings, nil
}

func evaluateCustomizedActionPod(pod *corev1.Pod) workloadsv1alpha2.CustomizedActionResult {
	result := workloadsv1alpha2.CustomizedActionResult{
		NodeName:       pod.Labels[LabelNodeName],
		PodName:        pod.Name,
		TimeoutSeconds: pod.Spec.ActiveDeadlineSeconds,
	}

	mappings, mappingErr := customizedActionMappingsFromPod(pod)
	if mappingErr != nil || len(mappings) == 0 {
		mappings = fallbackCustomizedActionMappings(pod)
	}

	statuses := make(map[string]corev1.ContainerStatus, len(pod.Status.ContainerStatuses))
	for i := range pod.Status.ContainerStatuses {
		status := pod.Status.ContainerStatuses[i]
		statuses[status.Name] = status
	}

	for _, mapping := range mappings {
		result.Containers = append(result.Containers, evaluateCustomizedActionContainer(mapping, statuses)...)
	}
	result.State, result.Reason, result.Message = aggregateCustomizedActionState(pod, mappings, result.Containers, statuses)
	if result.Message == "" && mappingErr != nil {
		result.Message = mappingErr.Error()
	}
	return result
}

func fallbackCustomizedActionMappings(pod *corev1.Pod) []customizedActionContainerMapping {
	mappings := make([]customizedActionContainerMapping, 0)
	for i := range pod.Spec.Containers {
		name := pod.Spec.Containers[i].Name
		if !strings.HasPrefix(name, "custom-") {
			continue
		}
		mappings = append(mappings, customizedActionContainerMapping{
			PodContainerName: name,
			ContainerNames:   []string{name},
		})
	}
	return mappings
}

func evaluateCustomizedActionContainer(
	mapping customizedActionContainerMapping,
	statuses map[string]corev1.ContainerStatus,
) []workloadsv1alpha2.CustomizedActionContainerResult {
	state := workloadsv1alpha2.CustomizedActionContainerStateWaiting
	var exitCode *int32
	var terminationReason, terminationMessage string
	if status, exists := statuses[mapping.PodContainerName]; exists {
		switch {
		case status.State.Running != nil:
			state = workloadsv1alpha2.CustomizedActionContainerStateRunning
		case status.State.Waiting != nil:
			waiting := status.State.Waiting
			terminationReason = truncateCustomizedActionMessageTo(waiting.Reason, customizedActionTerminationReasonLimit)
			terminationMessage = truncateCustomizedActionMessage(waiting.Message)
		case status.State.Terminated != nil:
			terminated := status.State.Terminated
			exitCode = new(int32)
			*exitCode = terminated.ExitCode
			terminationReason = truncateCustomizedActionMessageTo(terminated.Reason, customizedActionTerminationReasonLimit)
			terminationMessage = truncateCustomizedActionMessage(terminated.Message)
			if terminated.ExitCode == 0 {
				state = workloadsv1alpha2.CustomizedActionContainerStateSucceeded
			} else {
				state = workloadsv1alpha2.CustomizedActionContainerStateFailed
			}
		}
	}

	results := make([]workloadsv1alpha2.CustomizedActionContainerResult, 0, len(mapping.ContainerNames))
	for _, originalName := range mapping.ContainerNames {
		results = append(results, workloadsv1alpha2.CustomizedActionContainerResult{
			ContainerName:      originalName,
			PodContainerName:   mapping.PodContainerName,
			State:              state,
			ExitCode:           exitCode,
			TerminationReason:  terminationReason,
			TerminationMessage: terminationMessage,
		})
	}
	return results
}

func aggregateCustomizedActionState(
	pod *corev1.Pod,
	mappings []customizedActionContainerMapping,
	containers []workloadsv1alpha2.CustomizedActionContainerResult,
	statuses map[string]corev1.ContainerStatus,
) (workloadsv1alpha2.CustomizedActionState, string, string) {
	deadlineExceeded := pod.Status.Reason == "DeadlineExceeded"
	for i := range pod.Status.Conditions {
		condition := pod.Status.Conditions[i]
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse && condition.Reason == corev1.PodReasonUnschedulable {
			return workloadsv1alpha2.CustomizedActionStatePending, CustomizedActionReasonNodeNotSchedulable,
				truncateCustomizedActionMessage(condition.Message)
		}
	}

	allSucceeded := len(containers) > 0
	anyRunning := false
	var failedContainer *workloadsv1alpha2.CustomizedActionContainerResult
	for i := range containers {
		switch containers[i].State {
		case workloadsv1alpha2.CustomizedActionContainerStateFailed:
			allSucceeded = false
			if failedContainer == nil {
				failedContainer = &containers[i]
			}
		case workloadsv1alpha2.CustomizedActionContainerStateSucceeded:
		case workloadsv1alpha2.CustomizedActionContainerStateRunning:
			allSucceeded = false
			anyRunning = true
		default:
			allSucceeded = false
		}
	}
	if allSucceeded {
		return workloadsv1alpha2.CustomizedActionStateSucceeded, CustomizedActionReasonCompleted, ""
	}
	if deadlineExceeded {
		return workloadsv1alpha2.CustomizedActionStateFailed, CustomizedActionReasonTimeout,
			truncateCustomizedActionMessage(pod.Status.Message)
	}
	for i := range containers {
		switch containers[i].TerminationReason {
		case "ContainerCannotRun", "StartError":
			return workloadsv1alpha2.CustomizedActionStateFailed, CustomizedActionReasonContainerStartFailed,
				containers[i].TerminationMessage
		}
	}
	if failedContainer != nil {
		return workloadsv1alpha2.CustomizedActionStateFailed, CustomizedActionReasonContainerExitCode,
			failedContainer.TerminationMessage
	}
	for _, mapping := range mappings {
		status, exists := statuses[mapping.PodContainerName]
		if !exists || status.State.Waiting == nil {
			continue
		}
		waiting := status.State.Waiting
		containerName := mapping.PodContainerName
		if len(mapping.ContainerNames) > 0 {
			containerName = strings.Join(mapping.ContainerNames, ",")
		}
		message := fmt.Sprintf("container=%s", containerName)
		if waiting.Message != "" {
			message += ": " + waiting.Message
		}
		message = truncateCustomizedActionMessage(message)
		state := workloadsv1alpha2.CustomizedActionStatePending
		if pod.Status.Phase == corev1.PodFailed {
			state = workloadsv1alpha2.CustomizedActionStateFailed
		}
		switch waiting.Reason {
		case "ErrImagePull", "ImagePullBackOff":
			return state, CustomizedActionReasonImagePullFailed, message
		case "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
			return state, CustomizedActionReasonContainerStartFailed, message
		}
	}
	if pod.Status.Phase == corev1.PodFailed {
		message := pod.Status.Message
		if message == "" {
			message = pod.Status.Reason
		}
		return workloadsv1alpha2.CustomizedActionStateFailed, CustomizedActionReasonPodFailed,
			truncateCustomizedActionMessage(message)
	}
	if anyRunning {
		return workloadsv1alpha2.CustomizedActionStateRunning, "", ""
	}
	return workloadsv1alpha2.CustomizedActionStatePending, "", ""
}

func customizedActionNodesFromDesired(
	desiredNodes map[string][]workloadsv1alpha2.WarmupActions,
) map[string]bool {
	nodes := make(map[string]bool, len(desiredNodes))
	for nodeName, actions := range desiredNodes {
		for i := range actions {
			if actions[i].CustomizedAction != nil {
				nodes[nodeName] = true
				break
			}
		}
	}
	return nodes
}

// podHasCustomizedAction reports whether an owned warmup Pod carries a customized
// action. The annotation is authoritative; the generated container-name fallback
// covers Pods created before annotations were added or with unreadable mappings.
func podHasCustomizedAction(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	if pod.Annotations[AnnotationCustomizedActionContainers] != "" {
		return true
	}
	for i := range pod.Spec.Containers {
		if strings.HasPrefix(pod.Spec.Containers[i].Name, "custom-") {
			return true
		}
	}
	return false
}

// customizedActionDiagnosticNodes returns the nodes for which customized-action
// diagnostics should be reported. Desired nodes provide the normal scope, while
// owned Pods and previously recorded results keep diagnostics alive when the target
// collapses mid-run and the current desired-node map becomes empty.
func customizedActionDiagnosticNodes(
	desiredNodes map[string][]workloadsv1alpha2.WarmupActions,
	pods []*corev1.Pod,
	previous []workloadsv1alpha2.CustomizedActionResult,
) map[string]bool {
	nodes := customizedActionNodesFromDesired(desiredNodes)
	for _, pod := range pods {
		if !podHasCustomizedAction(pod) {
			continue
		}
		if nodeName := pod.Labels[LabelNodeName]; nodeName != "" {
			nodes[nodeName] = true
		}
	}
	for i := range previous {
		if previous[i].NodeName != "" {
			nodes[previous[i].NodeName] = true
		}
	}
	return nodes
}

func evaluateCustomizedActionResults(
	desiredNodes map[string][]workloadsv1alpha2.WarmupActions,
	pods []*corev1.Pod,
) []workloadsv1alpha2.CustomizedActionResult {
	return evaluateCustomizedActionResultsForNodes(customizedActionNodesFromDesired(desiredNodes), pods)
}

func evaluateCustomizedActionResultsForNodes(
	customizedNodes map[string]bool,
	pods []*corev1.Pod,
) []workloadsv1alpha2.CustomizedActionResult {
	latestPods := make(map[string]*corev1.Pod)
	for _, pod := range pods {
		nodeName := pod.Labels[LabelNodeName]
		if nodeName == "" || !customizedNodes[nodeName] || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		current := latestPods[nodeName]
		if current == nil || customizedActionPodIsNewer(pod, current) {
			latestPods[nodeName] = pod
		}
	}
	if len(latestPods) == 0 {
		return nil
	}

	results := make([]workloadsv1alpha2.CustomizedActionResult, 0, len(latestPods))
	for _, pod := range latestPods {
		results = append(results, evaluateCustomizedActionPod(pod))
	}
	sort.Slice(results, func(i, j int) bool {
		return results[i].NodeName < results[j].NodeName
	})
	return results
}

func customizedActionPodIsNewer(candidate, current *corev1.Pod) bool {
	candidateAttempt, candidateHasAttempt := warmupPodAttempt(candidate)
	currentAttempt, currentHasAttempt := warmupPodAttempt(current)
	if candidateHasAttempt || currentHasAttempt {
		if candidateHasAttempt != currentHasAttempt {
			return candidateHasAttempt
		}
		if candidateAttempt != currentAttempt {
			return candidateAttempt > currentAttempt
		}
	}
	return candidate.CreationTimestamp.After(current.CreationTimestamp.Time) ||
		(candidate.CreationTimestamp.Equal(&current.CreationTimestamp) && candidate.Name > current.Name)
}

func warmupPodAttempt(pod *corev1.Pod) (int64, bool) {
	raw := pod.Labels[LabelWarmupAttempt]
	attempt, err := strconv.ParseInt(raw, 10, 64)
	return attempt, err == nil && attempt > 0
}

func preserveCustomizedActionResultsForNodes(
	customizedNodes map[string]bool,
	previous, observed []workloadsv1alpha2.CustomizedActionResult,
	pods []*corev1.Pod,
) ([]workloadsv1alpha2.CustomizedActionResult, bool) {
	previousByNode := make(map[string]workloadsv1alpha2.CustomizedActionResult, len(previous))
	for i := range previous {
		previousByNode[previous[i].NodeName] = previous[i]
	}
	podsByName := make(map[string]*corev1.Pod, len(pods))
	for i := range pods {
		podsByName[pods[i].Name] = pods[i]
	}
	results := make([]workloadsv1alpha2.CustomizedActionResult, 0, len(observed)+len(previous))
	preservedPrevious := false
	observedNodes := make(map[string]bool, len(observed))
	for i := range observed {
		result := observed[i]
		observedNodes[result.NodeName] = true
		if old, exists := previousByNode[result.NodeName]; exists && customizedActionObservationRegressed(old, result, podsByName) {
			result = old
			preservedPrevious = true
		}
		results = append(results, result)
	}
	for i := range previous {
		if customizedNodes[previous[i].NodeName] && !observedNodes[previous[i].NodeName] {
			results = append(results, previous[i])
			preservedPrevious = true
		}
	}
	if len(results) == 0 {
		return nil, false
	}
	sort.Slice(results, func(i, j int) bool {
		return results[i].NodeName < results[j].NodeName
	})
	return results, preservedPrevious
}

func customizedActionObservationRegressed(
	previous, observed workloadsv1alpha2.CustomizedActionResult,
	podsByName map[string]*corev1.Pod,
) bool {
	if previous.PodName == observed.PodName {
		return false
	}
	previousPod, previousExists := podsByName[previous.PodName]
	observedPod, observedExists := podsByName[observed.PodName]
	if previousExists && observedExists {
		return !customizedActionPodIsNewer(observedPod, previousPod)
	}
	return observed.State == workloadsv1alpha2.CustomizedActionStateFailed
}

func limitCustomizedActionResults(
	results []workloadsv1alpha2.CustomizedActionResult,
) ([]workloadsv1alpha2.CustomizedActionResult, bool) {
	if len(results) == 0 {
		return nil, false
	}

	ordered := append([]workloadsv1alpha2.CustomizedActionResult(nil), results...)
	sort.SliceStable(ordered, func(i, j int) bool {
		leftPriority := customizedActionResultPriority(ordered[i].State)
		rightPriority := customizedActionResultPriority(ordered[j].State)
		if leftPriority != rightPriority {
			return leftPriority < rightPriority
		}
		return ordered[i].NodeName < ordered[j].NodeName
	})

	// Reserve two bytes for the surrounding JSON array brackets. Store a compact
	// summary for each node first so a few detailed failures cannot crowd out all
	// other affected nodes.
	usedBytes := 2
	limited := make([]workloadsv1alpha2.CustomizedActionResult, 0, min(len(ordered), customizedActionResultsMaxItems))
	originals := make([]workloadsv1alpha2.CustomizedActionResult, 0, cap(limited))
	entrySizes := make([]int, 0, cap(limited))
	for i := range ordered {
		if len(limited) == customizedActionResultsMaxItems {
			break
		}
		summary := customizedActionResultSummary(ordered[i])
		encoded, err := json.Marshal(summary)
		if err != nil {
			continue
		}
		entrySize := len(encoded)
		if len(limited) > 0 {
			entrySize++
		}
		if usedBytes+entrySize > customizedActionResultsStatusBudget {
			continue
		}
		limited = append(limited, summary)
		originals = append(originals, ordered[i])
		entrySizes = append(entrySizes, len(encoded))
		usedBytes += entrySize
	}

	// Spend the remaining budget on full detail in priority order.
	for i := range limited {
		if len(originals[i].Containers) > customizedActionContainersMaxItems {
			continue
		}
		encoded, err := json.Marshal(originals[i])
		if err != nil {
			continue
		}
		delta := len(encoded) - entrySizes[i]
		if delta <= 0 || usedBytes+delta > customizedActionResultsStatusBudget {
			continue
		}
		limited[i] = originals[i]
		entrySizes[i] = len(encoded)
		usedBytes += delta
	}

	truncated := len(limited) != len(results)
	if !truncated {
		for i := range limited {
			if !reflect.DeepEqual(limited[i], originals[i]) {
				truncated = true
				break
			}
		}
	}
	sort.Slice(limited, func(i, j int) bool {
		return limited[i].NodeName < limited[j].NodeName
	})
	return limited, truncated
}

func customizedActionResultSummary(result workloadsv1alpha2.CustomizedActionResult) workloadsv1alpha2.CustomizedActionResult {
	result.Containers = nil
	if result.State == workloadsv1alpha2.CustomizedActionStateSucceeded {
		result.Message = ""
	} else {
		result.Message = truncateCustomizedActionMessageTo(result.Message, customizedActionSummaryMessageLimit)
	}
	return result
}

func customizedActionResultPriority(state workloadsv1alpha2.CustomizedActionState) int {
	switch state {
	case workloadsv1alpha2.CustomizedActionStateFailed:
		return 0
	case workloadsv1alpha2.CustomizedActionStateRunning:
		return 1
	case workloadsv1alpha2.CustomizedActionStatePending:
		return 2
	default:
		return 3
	}
}

func truncateCustomizedActionMessage(message string) string {
	return truncateCustomizedActionMessageTo(message, customizedActionTerminationMessageLimit)
}

func truncateCustomizedActionMessageTo(message string, maxBytes int) string {
	if len(message) <= maxBytes {
		return message
	}
	const suffix = "…"
	limit := maxBytes - len(suffix)
	var builder strings.Builder
	for _, r := range message {
		size := utf8.RuneLen(r)
		if builder.Len()+size > limit {
			break
		}
		builder.WriteRune(r)
	}
	builder.WriteString(suffix)
	return builder.String()
}

func updateCustomizedActionConditions(
	conditions *[]metav1.Condition,
	generation int64,
	results []workloadsv1alpha2.CustomizedActionResult,
	permanentlyFailedNodes map[string]bool,
	globallyTimedOut bool,
	desiredCustomizedActionNodes int,
) {
	if desiredCustomizedActionNodes == 0 || (len(results) == 0 && !globallyTimedOut) {
		apimeta.RemoveStatusCondition(conditions, ConditionCustomizedActionComplete)
		apimeta.RemoveStatusCondition(conditions, ConditionCustomizedActionFailed)
		return
	}

	var terminalFailure *workloadsv1alpha2.CustomizedActionResult
	for i := range results {
		if permanentlyFailedNodes[results[i].NodeName] && results[i].State == workloadsv1alpha2.CustomizedActionStateFailed {
			terminalFailure = &results[i]
			break
		}
	}
	allSucceeded := len(results) == desiredCustomizedActionNodes
	for i := range results {
		if results[i].State != workloadsv1alpha2.CustomizedActionStateSucceeded {
			allSucceeded = false
			break
		}
	}
	if allSucceeded {
		apimeta.RemoveStatusCondition(conditions, ConditionCustomizedActionFailed)
		apimeta.SetStatusCondition(conditions, metav1.Condition{
			Type:               ConditionCustomizedActionComplete,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: generation,
			Reason:             "AllActionsSucceeded",
			Message:            "All customized actions completed successfully",
		})
		return
	}
	if globallyTimedOut || terminalFailure != nil {
		apimeta.RemoveStatusCondition(conditions, ConditionCustomizedActionComplete)
		reason := CustomizedActionReasonGlobalTimeout
		message := "Customized action execution was terminated by the global timeout"
		if terminalFailure != nil && !globallyTimedOut {
			reason = terminalFailure.Reason
			message = terminalFailure.Message
			if message == "" {
				message = fmt.Sprintf("Customized action permanently failed on node %s", terminalFailure.NodeName)
			}
		}
		apimeta.SetStatusCondition(conditions, metav1.Condition{
			Type:               ConditionCustomizedActionFailed,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: generation,
			Reason:             reason,
			Message:            message,
		})
		return
	}

	apimeta.RemoveStatusCondition(conditions, ConditionCustomizedActionComplete)
	apimeta.RemoveStatusCondition(conditions, ConditionCustomizedActionFailed)
}

func recordCustomizedActionEvents(
	recorder record.EventRecorder,
	warmup *workloadsv1alpha2.RoleBasedGroupWarmup,
	oldResults, newResults []workloadsv1alpha2.CustomizedActionResult,
) {
	oldByNode := make(map[string]workloadsv1alpha2.CustomizedActionResult, len(oldResults))
	for i := range oldResults {
		oldByNode[oldResults[i].NodeName] = oldResults[i]
	}
	for i := range newResults {
		result := newResults[i]
		if old, exists := oldByNode[result.NodeName]; exists &&
			old.PodName == result.PodName && old.State == result.State && old.Reason == result.Reason {
			continue
		}

		message := result.Message
		if message == "" {
			message = fmt.Sprintf("Customized action on node %s is %s", result.NodeName, result.State)
		}
		switch {
		case result.State == workloadsv1alpha2.CustomizedActionStateSucceeded:
			eventMessage := truncateCustomizedActionMessageTo(
				fmt.Sprintf("node=%s, pod=%s: %s", result.NodeName, result.PodName, message),
				customizedActionEventMessageLimit,
			)
			recorder.Event(warmup, corev1.EventTypeNormal, "CustomizedActionCompleted", eventMessage)
		case result.State == workloadsv1alpha2.CustomizedActionStateFailed,
			result.Reason == CustomizedActionReasonImagePullFailed,
			result.Reason == CustomizedActionReasonContainerStartFailed,
			result.Reason == CustomizedActionReasonNodeNotSchedulable:
			reason := result.Reason
			if reason == "" {
				reason = CustomizedActionReasonPodFailed
			}
			eventMessage := truncateCustomizedActionMessageTo(
				fmt.Sprintf("node=%s, pod=%s: %s", result.NodeName, result.PodName, message),
				customizedActionEventMessageLimit,
			)
			recorder.Event(warmup, corev1.EventTypeWarning, reason, eventMessage)
		}
	}
}

func recordDisplacedCustomizedActionFailures(
	recorder record.EventRecorder,
	warmup *workloadsv1alpha2.RoleBasedGroupWarmup,
	previous, beforeCreate, afterCreate []workloadsv1alpha2.CustomizedActionResult,
) {
	afterByNode := make(map[string]workloadsv1alpha2.CustomizedActionResult, len(afterCreate))
	for i := range afterCreate {
		afterByNode[afterCreate[i].NodeName] = afterCreate[i]
	}
	for i := range beforeCreate {
		failed := beforeCreate[i]
		if failed.State != workloadsv1alpha2.CustomizedActionStateFailed {
			continue
		}
		if latest, exists := afterByNode[failed.NodeName]; exists && latest.PodName == failed.PodName {
			continue
		}
		recordCustomizedActionEvents(recorder, warmup, previous, []workloadsv1alpha2.CustomizedActionResult{failed})
	}
}
