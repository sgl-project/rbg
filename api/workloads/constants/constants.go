/*
Copyright 2025 The RBG Authors.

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

package constants

// Unified prefix
const (
	ControllerName = "rbg-controller"
	RBGPrefix      = "rbg.workloads.x-k8s.io/"
)

// HasEngineRuntimesLabelKey marks a RoleBasedGroup or the top-level
// RoleBasedGroupSet object whose roles carry at least one engineRuntimes
// entry.
// The ClusterEngineRuntimeProfile admission webhook uses it to scope its
// live reference Lists to referencing objects instead of the whole cluster
// (KEP-531 Profile Mutability); the admission defaulters and the profile
// controller keep it in sync with the spec.
const HasEngineRuntimesLabelKey = RBGPrefix + "has-engine-runtimes"

// HasEngineRuntimesLabelValue is the value carried by objects that reference
// at least one engine runtime profile.
const HasEngineRuntimesLabelValue = "true"

// HasScalingAdapterLabelKey marks a RoleBasedGroup whose roles enable at least
// one scaling adapter, so that consumers can narrow their List/Watch requests.
// The RoleBasedGroup controllers derive it from the spec; it is excluded from
// revision hashes and is not propagated to workload or Pod templates.
const HasScalingAdapterLabelKey = RBGPrefix + "has-scaling-adapter"

// HasScalingAdapterLabelValue is the value carried by objects that enable a
// scaling adapter.
const HasScalingAdapterLabelValue = "true"

// ========== Enum Types ==========

// InstancePatternType defines supported organization patterns
type InstancePatternType string

const (
	// StatelessPattern represents stateless (unordered) topology pattern
	StatelessPattern InstancePatternType = "Stateless"

	// StatefulPattern represents stateful (ordered) topology pattern
	StatefulPattern InstancePatternType = "Stateful"
)

// PodManagementPolicyType controls how pods are created during initial scale-up,
// when replacing pods on nodes, or when scaling down.
// +kubebuilder:validation:Enum={OrderedReady,Parallel}
type PodManagementPolicyType string

const (
	// OrderedReadyPodManagement creates and deletes pods in order, waiting for each
	// to be ready before creating the next one.
	OrderedReadyPodManagement PodManagementPolicyType = "OrderedReady"

	// ParallelPodManagement creates and deletes pods simultaneously without waiting
	// for pods to be ready. This is the default policy.
	ParallelPodManagement PodManagementPolicyType = "Parallel"
)

// RoleTemplateType defines supported role template types
type RoleTemplateType string

const (
	// ComponentsTemplateType represents template is constructed from role.components field
	ComponentsTemplateType RoleTemplateType = "Components"

	// LeaderWorkerSetTemplateType represents template is constructed from role.leaderWorkerSet field
	LeaderWorkerSetTemplateType RoleTemplateType = "LeaderWorkerSet"

	// PodTemplateTemplateType represents template is constructed from role.template field
	PodTemplateTemplateType RoleTemplateType = "PodTemplate"
)

// RoleInstanceLifecycleStateType defines the lifecycle state of a RoleInstance
type RoleInstanceLifecycleStateType string

// RoleInstanceLifecycleHookStateType is the runtime state of the KEP-527
// RoleInstance lifecycle-hook protocol.
type RoleInstanceLifecycleHookStateType string

const (
	// RoleInstanceLifecycleHookStateKey records the active KEP-527
	// RoleInstance lifecycle-hook phase. It is distinct from the legacy
	// RoleInstanceSet lifecycle-state key.
	RoleInstanceLifecycleHookStateKey = RBGPrefix + "role-instance-hook-state"

	// RoleInstanceLifecycleHookSignalLabelKeys records the comma-separated
	// signal-label keys that may still have runtime labels or Pod mirrors
	// written by the KEP-527 protocol.
	RoleInstanceLifecycleHookSignalLabelKeys = RBGPrefix + "role-instance-hook-signal-label-keys"

	// RoleInstancePreDeleteFinalizer holds a RoleInstance while its preDelete
	// hook and final Pod cleanup are in progress.
	RoleInstancePreDeleteFinalizer = RBGPrefix + "role-instance-pre-delete"

	// RoleInstancePreDeleteGuardLabelKey marks a RoleInstance as holding the
	// reserved preDelete finalizer. The RI DELETE webhook selects on this
	// label so only preDelete-armed RIs route to it, keeping ordinary deletes
	// independent of webhook availability.
	RoleInstancePreDeleteGuardLabelKey = RBGPrefix + "role-instance-pre-delete-armed"
	// RoleInstanceLifecycleConfiguredLabelKey routes the RoleInstanceSet
	// validating webhook to sets that configure lifecycle hooks. The new
	// controller writes it together with the lifecycle configuration, so
	// ordinary writes never depend on webhook availability during a mixed
	// version rollout.
	RoleInstanceLifecycleConfiguredLabelKey   = RBGPrefix + "role-instance-lifecycle-configured"
	RoleInstanceLifecycleConfiguredLabelValue = "true"
)

const (
	// RoleInstanceHookStatePreUpdate blocks the first workload change of an update.
	RoleInstanceHookStatePreUpdate RoleInstanceLifecycleHookStateType = "PreUpdate"
	// RoleInstanceHookStateUpdating records an authorized update, with or without preUpdate.
	RoleInstanceHookStateUpdating RoleInstanceLifecycleHookStateType = "Updating"
	// RoleInstanceHookStatePreRecover blocks workload recovery.
	RoleInstanceHookStatePreRecover RoleInstanceLifecycleHookStateType = "PreRecover"
	// RoleInstanceHookStateRecovering records an authorized recovery, with or without preRecover.
	RoleInstanceHookStateRecovering RoleInstanceLifecycleHookStateType = "Recovering"
	// RoleInstanceHookStatePostReady runs asynchronously after workload readiness.
	RoleInstanceHookStatePostReady RoleInstanceLifecycleHookStateType = "PostReady"
	// RoleInstanceHookStatePreDelete blocks final member Pod deletion.
	RoleInstanceHookStatePreDelete RoleInstanceLifecycleHookStateType = "PreDelete"
	// RoleInstanceHookStateTerminating records that preDelete was released.
	RoleInstanceHookStateTerminating RoleInstanceLifecycleHookStateType = "Terminating"
)

// Progressing reason constants shared by RoleInstanceSet and RoleBasedGroup (KEP-502).
// RIS maps RoleInstance reason families to these canonical reasons; RBG uses the same
// family names plus its own aggregates.
const (
	// ProgressingReasonRoleInstanceUpdated reports child RoleInstances are being updated
	// (RIS scope, strategy-agnostic).
	ProgressingReasonRoleInstanceUpdated = "RoleInstanceUpdated"

	// ProgressingReasonRoleInstanceSetUpdated reports child RoleInstanceSets are converging
	// (RBG aggregate, covering updates and scaling).
	ProgressingReasonRoleInstanceSetUpdated = "RoleInstanceSetUpdated"

	// ProgressingReasonScalingUp reports scale-up is incomplete.
	ProgressingReasonScalingUp = "ScalingUp"

	// ProgressingReasonScalingDown reports scale-down is incomplete.
	ProgressingReasonScalingDown = "ScalingDown"

	// ProgressingReasonInstancesNotReady reports no active RIS workflow while target
	// instances are not ready.
	ProgressingReasonInstancesNotReady = "InstancesNotReady"

	// ProgressingReasonRolesNotReady reports no active RBG workflow while target roles
	// are not ready.
	ProgressingReasonRolesNotReady = "RolesNotReady"

	// ProgressingReasonInvalidSpec reports a persisted invalid spec.
	ProgressingReasonInvalidSpec = "InvalidSpec"

	// ProgressingReasonSchedulerUnsupported reports a missing scheduler capability.
	ProgressingReasonSchedulerUnsupported = "SchedulerUnsupported"

	// ProgressingReasonRestartBudgetExceeded reports the RIS/RBG restart-budget
	// blocker family: a child RoleInstance's group restart budget is exhausted,
	// so creation or updates are suppressed until explicit recovery or a new
	// target revision.
	ProgressingReasonRestartBudgetExceeded = "RestartBudgetExceeded"

	// ProgressingReasonIncompatibleGangConfig reports an unsatisfiable gang combination.
	ProgressingReasonIncompatibleGangConfig = "IncompatibleGangConfig"

	// ProgressingReasonPermissionDenied reports an operation is blocked by RBAC.
	ProgressingReasonPermissionDenied = "PermissionDenied"

	// ProgressingReasonAdmissionDenied reports an operation is rejected by admission.
	ProgressingReasonAdmissionDenied = "AdmissionDenied"

	// ProgressingReasonWaitingForQuota reports an operation is blocked by resource quota.
	ProgressingReasonWaitingForQuota = "WaitingForQuota"

	// ProgressingReasonWaitingForResources reports insufficient resources.
	ProgressingReasonWaitingForResources = "WaitingForResources"

	// ProgressingReasonWaitingForGang reports gang scheduling preconditions are unmet.
	ProgressingReasonWaitingForGang = "WaitingForGang"

	// ProgressingReasonWaitingForDependencies reports role dependencies are not ready.
	ProgressingReasonWaitingForDependencies = "WaitingForDependencies"

	// ProgressingReasonUnclassifiedBlocker reports an error whose family cannot be
	// determined yet.
	ProgressingReasonUnclassifiedBlocker = "UnclassifiedBlocker"

	// ProgressingReasonConverged reports the current target is complete.
	ProgressingReasonConverged = "Converged"

	// ProgressingReasonPaused reports that all relevant progress for the current
	// target is paused. Pausing updates alone does not produce this reason while
	// another workflow is still progressing.
	ProgressingReasonPaused = "Paused"

	// ProgressingReasonCreating reports initial establishment is in progress.
	ProgressingReasonCreating = "Creating"

	// ProgressingReasonRecovering reports repair or replacement of an established
	// resource is in progress.
	ProgressingReasonRecovering = "Recovering"

	// ProgressingReasonGroupRestartBudgetExceeded reports that automatic group
	// recovery is blocked until explicit recovery or a new topology or Pod-template revision.
	// It must stay identical to workloadsv1alpha2.ReasonGroupRestartBudgetExceeded.
	// The versioned API package imports this package, so an alias would create an
	// import cycle.
	ProgressingReasonGroupRestartBudgetExceeded = "GroupRestartBudgetExceeded"

	// DegradedReasonAsExpected reports that no degraded condition is currently active.
	DegradedReasonAsExpected = "AsExpected"

	// DegradedReasonObservationIncomplete reports that a current observation could
	// not confirm the fact a condition needs. Degraded uses it when a child's
	// degradation state is unconfirmed. Progressing uses the same reason when an
	// observation failure must not be reported as converged, blocked, or cleared.
	DegradedReasonObservationIncomplete = "ObservationIncomplete"
)

const (
	RoleInstanceLifecycleStateNormal          RoleInstanceLifecycleStateType = "Normal"
	RoleInstanceLifecycleStatePreparingUpdate RoleInstanceLifecycleStateType = "PreparingUpdate"
	RoleInstanceLifecycleStateUpdating        RoleInstanceLifecycleStateType = "Updating"
	RoleInstanceLifecycleStateUpdated         RoleInstanceLifecycleStateType = "Updated"
	RoleInstanceLifecycleStatePreparingDelete RoleInstanceLifecycleStateType = "PreparingDelete"
)

type ComponentType string

const (
	LeaderComponentType ComponentType = "leader"
	WorkerComponentType ComponentType = "worker"
)

// ========== Compatibility Helper Functions ==========

// GetLabelValue retrieves label value with backward compatibility support for old keys
func GetLabelValue(labels map[string]string, newKey, oldKey string) string {
	if v, ok := labels[newKey]; ok {
		return v
	}
	return labels[oldKey]
}

// GetAnnotationValue retrieves annotation value with backward compatibility support for old keys
func GetAnnotationValue(annotations map[string]string, newKey, oldKey string) string {
	if v, ok := annotations[newKey]; ok {
		return v
	}
	return annotations[oldKey]
}

// AdapterPhase defines the phase of a ScalingAdapter
type AdapterPhase string

const (
	AdapterPhaseNone     AdapterPhase = ""
	AdapterPhaseNotBound AdapterPhase = "NotBound"
	AdapterPhaseBound    AdapterPhase = "Bound"
)

// ========== Discovery Config Version ==========

// DiscoveryConfigVersion selects the serialized content of the RBG discovery
// ConfigMap. A missing annotation means v1alpha1 for existing objects; the
// mutating webhook defaults new objects to v1.
type DiscoveryConfigVersion string

const (
	// DiscoveryConfigVersionV1Alpha1 is the full per-instance enumeration. It
	// has no apiVersion marker in the serialized content.
	DiscoveryConfigVersionV1Alpha1 DiscoveryConfigVersion = "v1alpha1"

	// DiscoveryConfigVersionV1 is the compact format defined by KEP-576. Its
	// serialized content starts with apiVersion: v1.
	DiscoveryConfigVersionV1 DiscoveryConfigVersion = "v1"
)
