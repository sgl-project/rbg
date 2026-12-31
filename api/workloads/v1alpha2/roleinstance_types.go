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

package v1alpha2

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// RoleInstanceSpec defines the desired state of RoleInstance
type RoleInstanceSpec struct {
	// Components is a list of components, each of which specifies a component and the number of replicas and template for RoleInstance that match the component. Component names must be unique.
	// +listType=map
	// +listMapKey=name
	Components []RoleInstanceComponent `json:"components" patchStrategy:"merge" patchMergeKey:"name"`

	// RoleInstanceReadyPolicy specifies the policy for determining if the RoleInstance is ready.
	// Defaults to `AllPodReady`
	// +kubebuilder:default=AllPodReady
	ReadyPolicy RoleInstanceReadyPolicyType `json:"readyPolicy,omitempty"`

	// RestartPolicy defines the restart policy for all pods within the RoleInstance.
	//
	// Deprecated: use RestartPolicyConfig instead. Kept as a string for wire
	// compatibility with v0.7.0, where this field carried the policy directly.
	// +optional
	// +kubebuilder:validation:Enum={None,RecreateRoleInstanceOnPodRestart}
	RestartPolicy RestartPolicyType `json:"restartPolicy,omitempty"`

	// RestartPolicyConfig defines the restart policy and backoff configuration for
	// all pods within the RoleInstance. Its type takes precedence over the
	// deprecated RestartPolicy field.
	// +optional
	RestartPolicyConfig *RestartPolicyConfig `json:"restartPolicyConfig,omitempty"`

	// ReadinessGates is an optional list of PodReadinessGates for the whole RoleInstance.
	ReadinessGates []RoleInstanceReadinessGate `json:"readinessGates,omitempty"`

	// UpdatePolicy is the controller-owned policy snapshot stamped by the
	// owning RoleInstanceSet controller; direct writes are overwritten.
	// When unset, member Pods update in place when possible and recreate
	// only the Pods that cannot be updated in place; under gang scheduling,
	// one such member rebuilds all member Pods of the instance in one batch
	// to keep the podgroup intact. The stateful backend stamps it on
	// creation, and both backends re-stamp it on every propagated spec
	// move.
	// +optional
	UpdatePolicy *RoleInstanceUpdatePolicy `json:"updatePolicy,omitempty"`

	// Lifecycle is the effective KEP-527 RoleInstance lifecycle-hook snapshot.
	// The owning RoleInstanceSet copies the desired configuration here; users
	// must not edit it directly.
	// +optional
	Lifecycle *RoleInstanceLifecycle `json:"lifecycle,omitempty"`
}

// RoleInstanceLifecycle defines instance-level hooks coordinated by the
// RoleInstance controller. Every hook contains only signalLabels and no hook
// changes RoleInstance readiness.
type RoleInstanceLifecycle struct {
	// PreUpdate runs before the first Pod change of an update.
	// +optional
	PreUpdate *RoleInstanceLifecycleHook `json:"preUpdate,omitempty"`

	// PreRecover runs before restoring missing or failed Pods or rebuilding
	// the instance after a container restart, even if all Pods are present.
	// +optional
	PreRecover *RoleInstanceLifecycleHook `json:"preRecover,omitempty"`

	// PostReady runs asynchronously after a controlled operation reaches
	// workload readiness.
	// +optional
	PostReady *RoleInstanceLifecycleHook `json:"postReady,omitempty"`

	// PreDelete runs before final member-Pod deletion.
	// +optional
	PreDelete *RoleInstanceLifecycleHook `json:"preDelete,omitempty"`
}

// RoleInstanceLifecycleHook is one KEP-527 lifecycle hook. The controller
// writes signalLabels when the hook is triggered and an executor removes them
// after success or cancellation.
type RoleInstanceLifecycleHook struct {
	// SignalLabels defines the exact labels used to coordinate this hook.
	// It must contain at least one entry.
	// +kubebuilder:validation:MinProperties=1
	SignalLabels map[string]string `json:"signalLabels"`
}

// RoleInstanceUpdatePolicyType selects how the RoleInstance controller moves
// member Pods to a new target revision.
// +kubebuilder:validation:Enum={InPlaceIfPossible,RecreatePod}
type RoleInstanceUpdatePolicyType string

const (
	// RoleInstanceUpdatePolicyInPlaceIfPossible updates Pods in place when the
	// target change allows it, and recreates only the Pods that cannot be
	// updated in place. Under gang scheduling, one such Pod rebuilds all
	// member Pods of the instance in one batch.
	RoleInstanceUpdatePolicyInPlaceIfPossible RoleInstanceUpdatePolicyType = "InPlaceIfPossible"

	// RoleInstanceUpdatePolicyRecreatePod recreates all member Pods when the
	// RoleInstance moves to a new target revision.
	RoleInstanceUpdatePolicyRecreatePod RoleInstanceUpdatePolicyType = "RecreatePod"
)

// RoleInstanceUpdatePolicy is the update policy snapshot for a RoleInstance.
// It is rendered from the owning RoleInstanceSet update strategy, not from the
// RoleInstanceSet template, so changing the update strategy does not create a
// new RoleInstanceSet ControllerRevision. RecreatePod rollouts on sets that
// use the legacy lifecycle protocol replace the object instead of using this
// snapshot to preserve identity.
type RoleInstanceUpdatePolicy struct {
	// Type selects the Pod update behavior for this RoleInstance.
	// Default is InPlaceIfPossible.
	// +optional
	Type RoleInstanceUpdatePolicyType `json:"type,omitempty"`

	// InPlaceUpdatePolicy configures in-place Pod updates.
	// +optional
	InPlaceUpdatePolicy *RoleInstanceInPlaceUpdatePolicy `json:"inPlaceUpdatePolicy,omitempty"`
}

// RoleInstanceInPlaceUpdatePolicy configures in-place Pod updates.
type RoleInstanceInPlaceUpdatePolicy struct {
	// GracePeriodSeconds is the timespan between setting the Pod status to
	// not-ready and updating container images in the Pod spec. It is only used
	// when Pods are updated in place.
	// +optional
	// +kubebuilder:validation:Minimum=0
	GracePeriodSeconds int32 `json:"gracePeriodSeconds,omitempty"`
}

// RoleInstanceReadinessGate contains the reference to a RoleInstance condition
type RoleInstanceReadinessGate struct {
	// ConditionType refers to a condition in the pod's condition list with matching type.
	ConditionType RoleInstanceConditionType `json:"conditionType"`
}

// GetRestartPolicyConfig returns the restart policy configuration, folding the
// deprecated RestartPolicy string in when RestartPolicyConfig carries no type.
// No default type is applied: an empty type means no instance-level restart, and
// synthesizing RecreateRoleInstanceOnPodRestart here would start recreating the
// RoleInstances of patterns that never opted in.
func (s *RoleInstanceSpec) GetRestartPolicyConfig() RestartPolicyConfig {
	if s == nil {
		return RestartPolicyConfig{}
	}
	return resolveRestartPolicyConfig(s.RestartPolicyConfig, s.RestartPolicy, "")
}

// GetUpdatePolicy returns the effective update policy. A nil policy keeps the
// established behavior: update Pods in place when possible and recreate only
// the Pods that cannot be updated in place.
func (s *RoleInstanceSpec) GetUpdatePolicy() RoleInstanceUpdatePolicy {
	if s == nil || s.UpdatePolicy == nil {
		return RoleInstanceUpdatePolicy{}
	}
	return *s.UpdatePolicy
}

// RecreatesPods reports whether all member Pods must be recreated when the
// RoleInstance moves to a new target revision.
func (p RoleInstanceUpdatePolicy) RecreatesPods() bool {
	return p.Type == RoleInstanceUpdatePolicyRecreatePod
}

// GetInPlaceUpdateGracePeriodSeconds returns the configured in-place update
// grace period, or zero when no policy or no in-place update policy is set.
func (p RoleInstanceUpdatePolicy) GetInPlaceUpdateGracePeriodSeconds() int32 {
	if p.InPlaceUpdatePolicy == nil {
		return 0
	}
	return p.InPlaceUpdatePolicy.GracePeriodSeconds
}

// GetRestartPolicy returns the effective restart policy type.
func (s *RoleInstanceSpec) GetRestartPolicy() RestartPolicyType {
	return s.GetRestartPolicyConfig().Type
}

// GetBaseDelaySeconds returns the configured base delay or the default (30).
func (s *RoleInstanceSpec) GetBaseDelaySeconds() int32 {
	if s == nil {
		return DefaultBaseDelaySeconds
	}
	if cfg := s.GetRestartPolicyConfig(); cfg.BaseDelaySeconds != nil {
		return *cfg.BaseDelaySeconds
	}
	return DefaultBaseDelaySeconds
}

// GetMaxDelaySeconds returns the configured max delay or the default (600).
func (s *RoleInstanceSpec) GetMaxDelaySeconds() int32 {
	if s == nil {
		return DefaultMaxDelaySeconds
	}
	if cfg := s.GetRestartPolicyConfig(); cfg.MaxDelaySeconds != nil {
		return *cfg.MaxDelaySeconds
	}
	return DefaultMaxDelaySeconds
}

type RoleInstanceReadyPolicyType string

const (
	// RoleInstanceReadyOnAllPodReady means all Pods in the RoleInstance must be ready when RoleInstance Ready
	RoleInstanceReadyOnAllPodReady RoleInstanceReadyPolicyType = "AllPodReady"

	// RoleInstanceReadyPolicyTypeNone means do nothing for Pods
	RoleInstanceReadyPolicyTypeNone RoleInstanceReadyPolicyType = "None"
)

type RoleInstanceComponent struct {
	// Name is the type name of the component.
	Name string `json:"name"`

	// Size is the number of replicas for Pods that match the PodRule.
	Size *int32 `json:"size,omitempty"`

	// ServiceName is the name of the service that governs this RoleInstance Component.
	// This service must exist before the RoleInstance, and is responsible for
	// the network identity of the set. Pods get DNS/hostnames that follow the
	// pattern: pod-specific-string.serviceName.default.svc.cluster.local
	// where "pod-specific-string" is managed by the RoleInstance controller.
	ServiceName string `json:"serviceName,omitempty"`

	// Labels are additional labels merged into every pod of this component at creation time.
	// These are copied from InstanceComponent.Labels during reconciliation and are merged
	// with (and take precedence over) any labels already present in Template.Metadata.Labels.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations are additional annotations merged into every pod of this component at
	// creation time.  These are copied from InstanceComponent.Annotations during reconciliation
	// and are merged with (and take precedence over) any annotations already present in
	// Template.Metadata.Annotations.
	// Controller-directive annotations (component-depends-on, port-allocator,
	// component-discovery) live here.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// Template is the template for the component pods.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	Template corev1.PodTemplateSpec `json:"template"`
}

// PodSchedulingProgress counts distinct Pod slots in the desired components.
type PodSchedulingProgress struct {
	// ExpectedPods includes slots whose Pods have not been created yet.
	// +kubebuilder:validation:Minimum=0
	ExpectedPods int64 `json:"expectedPods"`

	// ScheduledPods counts slots with a non-terminating, controlled Pod assigned to a node.
	// +kubebuilder:validation:Minimum=0
	ScheduledPods int64 `json:"scheduledPods"`
}

// RoleInstanceStatus defines the observed state of RoleInstance
type RoleInstanceStatus struct {
	// ObservedGeneration is the most recent generation observed for this RoleInstance. It corresponds to the
	// RoleInstance's generation, which is updated on mutation by the API Server.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// SchedulingProgress reports Pod bindings for observedGeneration. Absence means unknown.
	// +optional
	SchedulingProgress *PodSchedulingProgress `json:"schedulingProgress,omitempty"`

	// Phase is the optional instance-level lifecycle phase. It records the stage the
	// instance has entered, is not a readiness or success verdict, is not copied by
	// parent controllers, and is not used as the lifecycle-hook protocol.
	// +optional
	Phase RoleInstancePhase `json:"phase,omitempty"`

	// Conditions track the condition of the RoleInstance
	Conditions []RoleInstanceCondition `json:"conditions,omitempty"`

	// ComponentStatuses is a list of RoleInstanceComponentStatus, each of which specifies the status of a component.
	ComponentStatuses []RoleInstanceComponentStatus `json:"componentStatuses,omitempty"`

	// LabelSelector of a RoleInstance is a label query over Pods that should match the RoleInstance.
	LabelSelector string `json:"labelSelector,omitempty"`

	// CurrentRevision is a hash value that changes when the spec is changed.
	CurrentRevision string `json:"currentRevision,omitempty"`

	// UpdateRevision is a hash value that changes when the spec is changed.
	UpdateRevision string `json:"updateRevision,omitempty"`

	// CollisionCount is the count of hash collisions for the RoleInstanceSet. The RoleInstanceSet controller
	// uses this field as a collision avoidance mechanism when it needs to create the name for the
	// newest ControllerRevision.
	CollisionCount *int32 `json:"collisionCount,omitempty"`

	// RestartContainerBaselines records per-container restart baselines (pod to
	// container) for expected in-place update or pre-Ready restarts. Authoritative
	// over InPlaceUpdateContainerBaselines.
	// +optional
	RestartContainerBaselines map[string]map[string]ContainerUpdateBaseline `json:"restartContainerBaselines,omitempty"`

	// InPlaceUpdateContainerBaselines is a legacy mirror of RestartContainerBaselines,
	// dual-written for rollback compatibility. Deprecated: Use RestartContainerBaselines instead.
	// +optional
	InPlaceUpdateContainerBaselines map[string]map[string]ContainerUpdateBaseline `json:"inPlaceUpdateContainerBaselines,omitempty"`

	// RestartCount tracks the number of times the restart policy has triggered
	// a full RoleInstance recreation.
	// +optional
	RestartCount int32 `json:"restartCount,omitempty"`

	// LastRestartTime is the timestamp of the most recent restart-policy-triggered
	// recreation. Used to compute exponential backoff between restart attempts.
	// +optional
	LastRestartTime *metav1.Time `json:"lastRestartTime,omitempty"`

	// LastReadyGeneration is the metadata.generation at which the instance was last
	// observed Ready. It persists "the instance was stable on the spec it is running"
	// independently of the current Ready condition, which a fault flips to False
	// before the restart signal becomes visible.
	//
	// Starting at 0 means "never Ready at any recorded generation", so upgraded
	// objects keep today's behavior until their next Ready.
	// +optional
	LastReadyGeneration int64 `json:"lastReadyGeneration,omitempty"`

	// GroupRestartCount is the durable number of accepted group rebuilds in
	// GroupRestartRevision. Unlike RestartCount it never resets after a quiet period.
	// +optional
	// +kubebuilder:validation:Minimum=0
	GroupRestartCount int32 `json:"groupRestartCount,omitempty"`

	// GroupRestartRevision identifies component topology and Pod templates,
	// including sizes, but not policy or budget configuration.
	// +optional
	GroupRestartRevision string `json:"groupRestartRevision,omitempty"`

	// RestartBudgetExhausted suppresses creation and updates until explicit recovery
	// or a new Pod-template revision, even if the budget is changed or removed.
	// +optional
	RestartBudgetExhausted bool `json:"restartBudgetExhausted,omitempty"`

	// LastPhaseCompleteGeneration is the metadata.generation whose target the
	// phase machine last confirmed complete. Completion uses only
	// controller-observed workload readiness — runtime readiness plus the
	// controller-owned in-place update gate — so externally owned readiness
	// gates cannot keep the phase in Updating after the work has converged.
	// It is deliberately independent of LastReadyGeneration, which latches
	// full serving readiness including external gates.
	//
	// Starting at 0 means "never completed at a recorded generation"; upgraded
	// objects fall back to LastReadyGeneration until the next completion.
	// +optional
	LastPhaseCompleteGeneration int64 `json:"lastPhaseCompleteGeneration,omitempty"`
}

// GetRestartContainerBaselines returns the effective per-container restart
// baselines. RestartContainerBaselines is authoritative when populated; the
// legacy InPlaceUpdateContainerBaselines serves as a fallback during upgrades.
func (s *RoleInstanceStatus) GetRestartContainerBaselines() map[string]map[string]ContainerUpdateBaseline {
	if s == nil {
		return nil
	}
	if len(s.RestartContainerBaselines) > 0 {
		return s.RestartContainerBaselines
	}
	return s.InPlaceUpdateContainerBaselines
}

// SetRestartContainerBaselines dual-writes baselines to both
// RestartContainerBaselines and the legacy InPlaceUpdateContainerBaselines so
// both newer and rolled-back controllers see the same restart allowances.
// Passing nil or an empty map clears both fields.
func (s *RoleInstanceStatus) SetRestartContainerBaselines(baselines map[string]map[string]ContainerUpdateBaseline) {
	if s == nil {
		return
	}
	if len(baselines) == 0 {
		s.RestartContainerBaselines = nil
		s.InPlaceUpdateContainerBaselines = nil
		return
	}
	s.RestartContainerBaselines = cloneContainerBaselines(baselines)
	s.InPlaceUpdateContainerBaselines = cloneContainerBaselines(baselines)
}

func cloneContainerBaselines(src map[string]map[string]ContainerUpdateBaseline) map[string]map[string]ContainerUpdateBaseline {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]map[string]ContainerUpdateBaseline, len(src))
	for podName, containers := range src {
		if len(containers) == 0 {
			continue
		}
		cCopy := make(map[string]ContainerUpdateBaseline, len(containers))
		for cName, b := range containers {
			cCopy[cName] = b
		}
		dst[podName] = cCopy
	}
	if len(dst) == 0 {
		return nil
	}
	return dst
}

// ContainerUpdateBaseline records a container's baseline state for ignoring
// expected restarts from in-place image updates or pre-Ready startup.
type ContainerUpdateBaseline struct {
	// RestartCount is the container's baseline RestartCount (pre-update or first-Ready).
	RestartCount int32 `json:"restartCount"`
	// ImageID is the container's baseline ImageID; a later image change grants +1 restart.
	ImageID string `json:"imageID,omitempty"`
	// PodUID identifies the Pod incarnation the baseline was recorded for;
	// an empty value marks a baseline recorded before this field existed and
	// keeps the legacy keep behavior. The baseline is name-keyed, so a
	// recreated Pod with the same name must not inherit the previous
	// incarnation's expected-restart allowance.
	// +optional
	PodUID types.UID `json:"podUID,omitempty"`
}

type RoleInstanceComponentStatus struct {
	// Name is the type name of the component.
	Name string `json:"name"`

	// Size is the number of Pod for RoleInstance that match the component.
	Size int32 `json:"size"`

	// ReadyReplicas is the number of ready Pod for RoleInstance that match the component.
	ReadyReplicas int32 `json:"readyReplicas"`

	// UpdatedReplicas is the number of updated Pod for RoleInstance that match the component.
	UpdatedReplicas int32 `json:"updatedReplicas"`

	// ScheduledReplicas is the number of scheduled Pod for RoleInstance that match the component.
	ScheduledReplicas int32 `json:"scheduledReplicas"`

	// AvailableReplicas is the number of available Pod for RoleInstance that match the component.
	AvailableReplicas int32 `json:"availableReplicas"`

	// UpdatedReadyReplicas is the number of updated and ready Pod for RoleInstance that match the component.
	UpdatedReadyReplicas int32 `json:"updatedReadyReplicas"`
}

// RoleInstanceConditionType is type for RoleInstance conditions.
type RoleInstanceConditionType string

const (
	// RoleInstanceDegraded indicates that automatic group recovery is exhausted.
	RoleInstanceDegraded RoleInstanceConditionType = "Degraded"

	// RoleInstanceReady corresponding condition status was set to "False" by multiple writers,
	// the condition status will be considered as "True" only when all these writers
	// set it to "True".
	RoleInstanceReady RoleInstanceConditionType = "RoleInstanceReady"

	// RoleInstanceInPlaceUpdateReady indicates RoleInstance inplace update
	RoleInstanceInPlaceUpdateReady RoleInstanceConditionType = "RoleInstanceInPlaceUpdateReady"

	// RoleInstanceCustomReady indicates the expectation of customized ready state.
	RoleInstanceCustomReady RoleInstanceConditionType = "RoleInstanceCustomReady"

	// RoleInstanceAllPodsReady indicates all pods in the RoleInstance are ready.
	RoleInstanceAllPodsReady RoleInstanceConditionType = "RoleInstanceAllPodsReady"

	// RoleInstanceFailedScale indicates RoleInstance controller failed to create or delete pods.
	RoleInstanceFailedScale RoleInstanceConditionType = "FailedScale"

	// RoleInstanceFailedUpdate indicates RoleInstance controller failed to update pods.
	RoleInstanceFailedUpdate RoleInstanceConditionType = "FailedUpdate"

	// RoleInstanceRestarting indicates the instance is being recreated due to restart policy.
	// While this condition is True, further restart-policy recreations are suppressed to
	// prevent cascading restart loops.
	RoleInstanceRestarting RoleInstanceConditionType = "Restarting"

	// RoleInstanceProgressing reports current progress toward the instance target or the
	// current blocker. It is not a readiness gate.
	RoleInstanceProgressing RoleInstanceConditionType = "Progressing"
)

// RoleInstancePhase is the instance-level lifecycle phase of a RoleInstance.
// +kubebuilder:validation:Enum={Creating,Running,Updating,Recovering,Terminating}
type RoleInstancePhase string

const (
	// RoleInstancePhaseCreating means the instance is initially establishing the target
	// Pods for each component and waiting for readyPolicy to be satisfied. External
	// readiness gates do not gate this phase.
	RoleInstancePhaseCreating RoleInstancePhase = "Creating"

	// RoleInstancePhaseRunning means the instance-level target is steady after startup,
	// an update, or recovery completes. Readiness may still be false.
	RoleInstancePhaseRunning RoleInstancePhase = "Running"

	// RoleInstancePhaseUpdating means an identified component spec, template, or revision
	// update is in progress, including in-place updates and Pod replacements.
	RoleInstancePhaseUpdating RoleInstancePhase = "Updating"

	// RoleInstancePhaseRecovering means independent recreation or replacement of required
	// Pods is in progress outside an update.
	RoleInstancePhaseRecovering RoleInstancePhase = "Recovering"

	// RoleInstancePhaseTerminating means preDelete coordination and final member-Pod
	// cleanup are in progress.
	RoleInstancePhaseTerminating RoleInstancePhase = "Terminating"
)

// RoleInstance Progressing reasons. Reason strings are scoped to the object that owns
// the condition; RIS and RBG map these families to their canonical reasons.
const (
	// ReasonInstanceConverged reports the instance target is complete.
	ReasonInstanceConverged = "Converged"

	// ReasonInstanceCreating reports initial creation is in progress.
	ReasonInstanceCreating = "Creating"

	// ReasonInstanceUpdating reports an instance update is in progress.
	ReasonInstanceUpdating = "Updating"

	// ReasonInstanceRecovering reports independent recovery is in progress.
	ReasonInstanceRecovering = "Recovering"

	// ReasonInstancePodsNotReady reports no active workflow while target Pods are not ready.
	ReasonInstancePodsNotReady = "PodsNotReady"

	// ReasonPodCreateQuotaExceeded reports Pod creation is blocked by resource quota.
	ReasonPodCreateQuotaExceeded = "PodCreateQuotaExceeded"

	// ReasonPodUpdateQuotaExceeded reports Pod updates are blocked by resource quota.
	ReasonPodUpdateQuotaExceeded = "PodUpdateQuotaExceeded"

	// ReasonPodCreateForbidden reports Pod creation is blocked by RBAC.
	ReasonPodCreateForbidden = "PodCreateForbidden"

	// ReasonPodUpdateForbidden reports Pod updates are blocked by RBAC.
	ReasonPodUpdateForbidden = "PodUpdateForbidden"

	// ReasonPodAdmissionRejected reports a Pod operation is rejected by admission.
	ReasonPodAdmissionRejected = "PodAdmissionRejected"

	// ReasonInstanceInsufficientResources reports insufficient resources for Pod scheduling.
	ReasonInstanceInsufficientResources = "InsufficientResources"

	// ReasonGroupRestartBudgetExceeded reports that the group restart budget is
	// exhausted and automatic recovery is suppressed. This is the canonical
	// spelling; constants.ProgressingReasonGroupRestartBudgetExceeded documents
	// the same value for the status-reason family.
	ReasonGroupRestartBudgetExceeded = "GroupRestartBudgetExceeded"

	// ReasonPodOperationUnclassified reports an operation failure whose family cannot be
	// determined yet.
	ReasonPodOperationUnclassified = "PodOperationUnclassified"

	// ReasonPodRecreateRace reports that a Pod operation is waiting for a
	// same-name Pod from a previous incarnation of this instance to be removed
	// by garbage collection. It is not a current blocker: RIS and RBG do not map
	// it to a blocker family, and the marker exists so the retry stays visible
	// and identical Warning Events are deduplicated.
	ReasonPodRecreateRace = "PodRecreateRace"
)

// RoleInstanceCondition describes the state of a RoleInstance at a certain point.
type RoleInstanceCondition struct {
	// Type of RoleInstance condition.
	Type RoleInstanceConditionType `json:"type"`

	// Status of the condition, one of True, False, Unknown.
	Status corev1.ConditionStatus `json:"status"`

	// Last time the condition transitioned from one status to another.
	LastTransitionTime metav1.Time `json:"lastTransitionTime,omitempty"`

	// The reason for the condition's last transition.
	Reason string `json:"reason,omitempty"`

	// A human readable message indicating details about the transition.
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the generation of this RoleInstance to which the fact applies.
	// Its absence does not confirm the current generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +genclient
// +k8s:openapi-gen=true
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=rins,path=roleinstances,scope=Namespaced
// +kubebuilder:printcolumn:name="READY",type="string",JSONPath=".status.conditions[?(@.type=='RoleInstanceReady')].status",description="Overall readiness status"
// +kubebuilder:printcolumn:name="DEGRADED",type="string",JSONPath=".status.conditions[?(@.type=='Degraded')].status",description="Whether automatic recovery is exhausted"
// +kubebuilder:printcolumn:name="PHASE",type="string",JSONPath=".status.phase",description="Instance-level lifecycle phase"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp",description="CreationTimestamp is a timestamp representing the server time when this object was created. It is not guaranteed to be set in happens-before order across separate operations. Clients may not set this value. It is represented in RFC3339 form and is in UTC."

// RoleInstance is the Schema for the roleinstances API
type RoleInstance struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RoleInstanceSpec   `json:"spec,omitempty"`
	Status RoleInstanceStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// RoleInstanceList contains a list of RoleInstance
type RoleInstanceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RoleInstance `json:"items"`
}

type RoleInstanceTemplate struct {
	RoleInstanceSpec `json:",inline"`
}

func init() {
	SchemeBuilder.Register(&RoleInstance{}, &RoleInstanceList{})
}
