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

package v1alpha2

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// RoleTemplate defines a reusable Pod template that can be referenced by roles.
type RoleTemplate struct {
	// Name is the unique identifier for this template.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Template defines the Pod template specification.
	// +kubebuilder:validation:Required
	Template corev1.PodTemplateSpec `json:"template"`
}

// TemplateRef references a RoleTemplate defined in spec.roleTemplates
// with optional customizations via strategic merge patch.
type TemplateRef struct {
	// Name of the RoleTemplate to reference.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Patch specifies modifications to apply to the referenced template.
	// Uses strategic merge patch semantics.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	Patch *runtime.RawExtension `json:"patch,omitempty"`
}

// RoleBasedGroupSpec defines the desired state of RoleBasedGroup.
type RoleBasedGroupSpec struct {
	// Roles is the set of role specifications.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:Required
	// +patchMergeKey=name
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=name
	Roles []RoleSpec `json:"roles" patchStrategy:"merge" patchMergeKey:"name"`

	// RoleTemplates defines reusable Pod templates that can be referenced by roles.
	// +optional
	// +patchMergeKey=name
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=name
	RoleTemplates []RoleTemplate `json:"roleTemplates,omitempty" patchStrategy:"merge" patchMergeKey:"name"`
}

// RolloutStrategy defines the strategy that the rbg controller
// will use to perform replica updates of role.
type RolloutStrategy struct {
	// Type defines the rollout strategy, it can only be "RollingUpdate" for now.
	// +kubebuilder:validation:Enum={RollingUpdate}
	// +kubebuilder:default=RollingUpdate
	Type RolloutStrategyType `json:"type"`

	// RollingUpdate defines the parameters to be used when type is RollingUpdateStrategyType.
	// +optional
	RollingUpdate *RollingUpdate `json:"rollingUpdate,omitempty"`
}

// RolloutStrategyType defines the strategy type for rollout.
type RolloutStrategyType string

const (
	// RollingUpdateStrategyType - Replace pods one by one.
	RollingUpdateStrategyType RolloutStrategyType = "RollingUpdate"
)

// UpdateStrategyType defines the strategy type for in-place update.
type UpdateStrategyType string

const (
	// RecreatePodUpdateStrategyType - Recreate pods during update.
	RecreatePodUpdateStrategyType UpdateStrategyType = "RecreatePod"

	// InPlaceIfPossibleUpdateStrategyType - Try in-place update first, recreate if not possible.
	InPlaceIfPossibleUpdateStrategyType UpdateStrategyType = "InPlaceIfPossible"

	// InPlaceOnlyUpdateStrategyType - Only use in-place update.
	//
	// Deprecated: InPlaceOnly is not separately implemented and behaves identically
	// to InPlaceIfPossible. Use InPlaceIfPossibleUpdateStrategyType instead.
	InPlaceOnlyUpdateStrategyType UpdateStrategyType = "InPlaceOnly"

	// LegacyRecreateUpdateStrategyType is the v1alpha1 spelling of RecreatePod.
	// Objects written through v1alpha1 before the value was renamed may store it;
	// NormalizeUpdateStrategyType rewrites it to RecreatePodUpdateStrategyType.
	LegacyRecreateUpdateStrategyType UpdateStrategyType = "Recreate"
)

// NormalizeUpdateStrategyType maps legacy and unset values onto their v1alpha2
// equivalents: the empty value means the documented default (InPlaceIfPossible),
// and the v1alpha1 "Recreate" spelling is upgraded to "RecreatePod". Any other
// value passes through unchanged.
func NormalizeUpdateStrategyType(t UpdateStrategyType) UpdateStrategyType {
	switch t {
	case "":
		return InPlaceIfPossibleUpdateStrategyType
	case LegacyRecreateUpdateStrategyType:
		return RecreatePodUpdateStrategyType
	default:
		return t
	}
}

// RollingUpdate defines the parameters to be used for RollingUpdateStrategyType.
type RollingUpdate struct {
	// Type indicates the type of the InstanceSetUpdateStrategy.
	// Default is InPlaceIfPossible.
	// Note: InPlaceOnly is deprecated; use InPlaceIfPossible.
	// +kubebuilder:validation:Enum={RecreatePod,InPlaceIfPossible,InPlaceOnly}
	Type UpdateStrategyType `json:"type,omitempty"`

	// Partition indicates the ordinal at which the role should be partitioned for updates.
	// A percentage of replicas rounds up, and the result must be less than replicas (100% is rejected).
	// Set paused to hold every replica.
	// +optional
	// +kubebuilder:default=0
	Partition *intstr.IntOrString `json:"partition,omitempty"`

	// The maximum number of replicas that can be unavailable during the update.
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:default=1
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// The maximum number of replicas that can be scheduled above the original number of replicas.
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:default=0
	MaxSurge *intstr.IntOrString `json:"maxSurge,omitempty"`

	// Paused indicates that the InstanceSet is paused.
	Paused bool `json:"paused,omitempty"`

	// InPlaceUpdateStrategy contains strategies for in-place update.
	InPlaceUpdateStrategy *InPlaceUpdateStrategy `json:"inPlaceUpdateStrategy,omitempty"`
}

// InPlaceUpdateStrategy defines strategies for in-place update.
type InPlaceUpdateStrategy struct {
	// GracePeriodSeconds is the timespan between set Pod status to not-ready and update images in Pod spec.
	GracePeriodSeconds int32 `json:"gracePeriodSeconds,omitempty"`
}

// RestartPolicyType defines the restart policy type.
type RestartPolicyType string

const (
	// RestartPolicyNone - No restart policy.
	RestartPolicyNone RestartPolicyType = "None"

	// RecreateRoleInstanceOnPodRestart - Recreate the role instance on pod restart.
	RecreateRoleInstanceOnPodRestart RestartPolicyType = "RecreateRoleInstanceOnPodRestart"
)

// RestartPolicyActivateAfter controls when the triggers of a recreate policy are
// armed. RestartPolicyType describes what triggers a recreation; this describes
// when those triggers become active.
type RestartPolicyActivateAfter string

const (
	// RestartPolicyActivateAfterReady arms the triggers only once the instance has been
	// Ready at its current generation, so creation and scale-up keep their protection.
	RestartPolicyActivateAfterReady RestartPolicyActivateAfter = "Ready"

	// RestartPolicyActivateAfterCreated arms the triggers as soon as the instance
	// exists, which also covers failures before the instance first becomes Ready.
	RestartPolicyActivateAfterCreated RestartPolicyActivateAfter = "Created"
)

// RestartPolicyConfig groups restart policy type and backoff configuration.
// +kubebuilder:validation:XValidation:rule="!has(self.baseDelaySeconds) || !has(self.maxDelaySeconds) || self.maxDelaySeconds >= self.baseDelaySeconds",message="maxDelaySeconds must be greater than or equal to baseDelaySeconds"
// +kubebuilder:validation:XValidation:rule="!has(self.maxGroupRestarts) || (has(self.type) && self.type != 'None')",message="maxGroupRestarts requires an explicit whole-RoleInstance recreate policy"
type RestartPolicyConfig struct {
	// Type defines the restart policy when pod failures happen.
	// Default is RecreateRoleInstanceOnPodRestart.
	// +kubebuilder:validation:Enum={None,RecreateRoleInstanceOnPodRestart}
	// +optional
	Type RestartPolicyType `json:"type,omitempty"`

	// ActivateAfter controls when the triggers of the recreate policy are armed.
	// Ready (default) arms them once the instance has been Ready at its current
	// generation, so creation and scale-up keep their protection. Created arms them
	// as soon as the instance exists, which also covers failures that happen before
	// the instance first becomes Ready.
	//
	// The default is resolved in the getter rather than with a kubebuilder default:
	// a CRD default would materialize on every existing role that already has a
	// restartPolicyConfig block, rewriting its serialized template and rolling the
	// role on upgrade.
	// +kubebuilder:validation:Enum={Ready,Created}
	// +optional
	ActivateAfter RestartPolicyActivateAfter `json:"activateAfter,omitempty"`

	// BaseDelaySeconds is the base delay between restart attempts (seconds).
	// Subsequent attempts use exponential backoff: delay = min(base * 2^(restartCount-1), maxDelaySeconds).
	// The first recreation after a crash is immediate (no backoff) because LastRestartTime is nil.
	// The first backoff (second recreation) equals baseDelaySeconds, then doubles each round.
	// Default is 30.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=30
	BaseDelaySeconds *int32 `json:"baseDelaySeconds,omitempty"`

	// MaxDelaySeconds caps the exponential backoff delay (seconds).
	// Default is 600.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=600
	MaxDelaySeconds *int32 `json:"maxDelaySeconds,omitempty"`

	// MaxGroupRestarts limits accepted whole-instance rebuilds per topology/Pod-template
	// revision. Native RoleInstanceSet only; unset is unlimited; zero stops on the
	// first eligible fault.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxGroupRestarts *int32 `json:"maxGroupRestarts,omitempty"`
}

// resolveRestartPolicyConfig folds the deprecated restartPolicy string into cfg.
// The resolved type is taken from cfg.Type, then legacy, then defaultType.
func resolveRestartPolicyConfig(cfg *RestartPolicyConfig, legacy, defaultType RestartPolicyType) RestartPolicyConfig {
	var resolved RestartPolicyConfig
	if cfg != nil {
		resolved = *cfg
	}
	if resolved.Type != "" {
		return resolved
	}
	if legacy != "" {
		resolved.Type = legacy
		return resolved
	}
	resolved.Type = defaultType
	return resolved
}

// GetActivateAfter returns when the recreate triggers are armed, defaulting to
// Ready. The default is resolved here and not through a CRD default so that
// existing objects keep a byte-identical serialized template.
func (c RestartPolicyConfig) GetActivateAfter() RestartPolicyActivateAfter {
	if c.ActivateAfter == "" {
		return RestartPolicyActivateAfterReady
	}
	return c.ActivateAfter
}

// SharedServiceSelectionPolicy defines the service policy of service per role
type SharedServiceSelectionPolicy string

const (
	// SharedServiceSelectionAll - All pods would be routed to, and every component of the role
	// instance gets a serviceName, so each pod is addressable at <pod-name>.<service-name>
	SharedServiceSelectionAll SharedServiceSelectionPolicy = "All"

	// SharedServiceSelectionLeaderOnly - The headless service would only target at the leaders,
	// and only the leader component gets a serviceName
	SharedServiceSelectionLeaderOnly SharedServiceSelectionPolicy = "LeaderOnly"
)

// RoleSpec defines the specification for a role in the group
// +kubebuilder:validation:XValidation:rule="!(has(self.standalonePattern) && has(self.leaderWorkerPattern))",message="standalonePattern and leaderWorkerPattern are mutually exclusive"
// +kubebuilder:validation:XValidation:rule="!has(self.leaderWorkerPattern) || !has(self.leaderWorkerPattern.sharedServiceSelection) || self.leaderWorkerPattern.sharedServiceSelection != 'LeaderOnly' || !has(self.annotations) || !('rbg.workloads.x-k8s.io/role-workload-type' in self.annotations) || self.annotations['rbg.workloads.x-k8s.io/role-workload-type'] == 'workloads.x-k8s.io/v1alpha2/RoleInstanceSet'",message="leaderWorkerPattern.sharedServiceSelection=LeaderOnly is only supported for RoleInstanceSet + leaderWorkerPattern"
// +kubebuilder:validation:XValidation:rule="((!has(self.leaderWorkerPattern) || !has(self.leaderWorkerPattern.restartPolicyConfig) || !has(self.leaderWorkerPattern.restartPolicyConfig.maxGroupRestarts)) && (!has(self.customComponentsPattern) || !has(self.customComponentsPattern.restartPolicyConfig) || !has(self.customComponentsPattern.restartPolicyConfig.maxGroupRestarts))) || !has(self.annotations) || !('rbg.workloads.x-k8s.io/role-workload-type' in self.annotations) || self.annotations['rbg.workloads.x-k8s.io/role-workload-type'].size() == 0 || self.annotations['rbg.workloads.x-k8s.io/role-workload-type'] == 'workloads.x-k8s.io/v1alpha2/RoleInstanceSet'",message="maxGroupRestarts is only supported for RoleInstanceSet"
// The targetContainers-requires-component rule (with the standalonePattern
// exemption) is enforced in the admission webhook's shared validation
// (ValidateEngineRuntimes), not CEL: a comprehension over the uncapped
// engineRuntimes list at roles[].scope yields an O(n^2) cost estimate
// (uncapped inner list x uncapped roles), which the apiserver's CEL budget
// rejects by more than 100x on every supported version — the KEP-531
// cost-budget remedy. Verified empirically: the RBGSet CRD (which embeds
// roles under both spec.template.roles and groupTemplate.spec.roles)
// cannot even be created with the rule (envtest, kube-apiserver 1.31).
type RoleSpec struct {
	// Unique identifier for the role
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Map of string keys and values that can be used to organize and categorize objects.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations is an unstructured key value map stored with a resource.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	Replicas *int32 `json:"replicas"`

	// RolloutStrategy defines the strategy that will be applied to update replicas.
	// +optional
	RolloutStrategy *RolloutStrategy `json:"rolloutStrategy,omitempty"`

	// Dependencies of the role
	// +optional
	Dependencies []string `json:"dependencies,omitempty"`

	// Pattern defines the deployment pattern for this role (inline).
	// Either standalonePattern or leaderWorkerPattern can be specified, not both.
	// +optional
	Pattern `json:",inline"`

	// +optional
	ServicePorts []corev1.ServicePort `json:"servicePorts,omitempty"`

	// +optional
	EngineRuntimes []EngineRuntime `json:"engineRuntimes,omitempty"`

	// +optional
	ScalingAdapter *ScalingAdapter `json:"scalingAdapter,omitempty"`

	// MinReadySeconds is the minimum number of seconds for which a newly created pod/instance should be ready.
	// +optional
	// +kubebuilder:default=0
	MinReadySeconds int32 `json:"minReadySeconds,omitempty" protobuf:"varint,9,opt,name=minReadySeconds"`

	// PodManagementPolicy controls how RoleInstances are created during initial scale-up.
	// Parallel (default) creates all instances simultaneously.
	// OrderedReady creates instances one by one, waiting for each to be ready.
	// +optional
	// +kubebuilder:default=Parallel
	PodManagementPolicy constants.PodManagementPolicyType `json:"podManagementPolicy,omitempty"`
}

// GetWorkloadType returns the workload type for this role.
// It reads from the annotation if set, otherwise returns the default (RoleInstanceSet).
// Format: "apiVersion/kind" e.g., "apps/v1/StatefulSet"
// Note: apiVersion may contain "/" (e.g. "leaderworkerset.x-k8s.io/v1"), so parsing
// must use strings.LastIndex to correctly split the last "/" as the apiVersion/kind delimiter.
func (r *RoleSpec) GetWorkloadType() string {
	if r == nil {
		return constants.RoleInstanceSetWorkloadType
	}
	if r.Annotations != nil {
		if wt := r.Annotations[constants.RoleWorkloadTypeAnnotationKey]; wt != "" {
			return wt
		}
	}
	return constants.RoleInstanceSetWorkloadType // default
}

// GetWorkloadSpec returns WorkloadSpec based on annotation or default.
func (r *RoleSpec) GetWorkloadSpec() WorkloadSpec {
	wt := r.GetWorkloadType()
	// Parse "apiVersion/kind" format.
	// Use LastIndex because apiVersion itself contains "/" (e.g. "apps/v1").
	idx := strings.LastIndex(wt, "/")
	if idx > 0 {
		return WorkloadSpec{
			APIVersion: wt[:idx],
			Kind:       wt[idx+1:],
		}
	}
	// Fallback: derive default from the canonical constant to avoid drift.
	defaultWT := constants.RoleInstanceSetWorkloadType
	idx = strings.LastIndex(defaultWT, "/")
	if idx > 0 {
		return WorkloadSpec{
			APIVersion: defaultWT[:idx],
			Kind:       defaultWT[idx+1:],
		}
	}
	// Defensive fallback if the default constant is ever malformed.
	return WorkloadSpec{}
}

// Pattern defines the deployment pattern for a role.
// Only one of standalonePattern or leaderWorkerPattern can be specified.
type Pattern struct {
	// StandalonePattern defines a single-pod pattern.
	// +optional
	StandalonePattern *StandalonePattern `json:"standalonePattern,omitempty"`

	// LeaderWorkerPattern defines a multi-pod pattern with leader and workers.
	// +optional
	LeaderWorkerPattern *LeaderWorkerPattern `json:"leaderWorkerPattern,omitempty"`

	// CustomComponentsPattern defines a pattern with custom components.
	// +optional
	CustomComponentsPattern *CustomComponentsPattern `json:"customComponentsPattern,omitempty"`
}

// TemplateSource defines either an inline template or a reference to a RoleTemplate.
// Only one of its members may be specified.
// +kubebuilder:validation:XValidation:rule="!(has(self.template) && has(self.templateRef))",message="template and templateRef are mutually exclusive"
type TemplateSource struct {
	// Template defines the Pod template specification inline.
	// +optional
	Template *corev1.PodTemplateSpec `json:"template,omitempty"`

	// TemplateRef references a RoleTemplate from spec.roleTemplates with optional patch.
	// +optional
	TemplateRef *TemplateRef `json:"templateRef,omitempty"`
}

// StandalonePattern defines the standalone deployment pattern (single pod per replica).
type StandalonePattern struct {
	// TemplateSource defines the Pod template source, either inline or via reference.
	// +optional
	TemplateSource `json:",inline"`
}

// LeaderWorkerPattern defines the leader-worker deployment pattern (multiple pods per replica).
type LeaderWorkerPattern struct {
	// Size is the total number of pods in each group.
	// The minimum is 1 which represents the leader.
	// +optional
	// +kubebuilder:default=1
	Size *int32 `json:"size,omitempty"`

	// TemplateSource defines the Pod template source, either inline or via reference.
	// +optional
	TemplateSource `json:",inline"`

	// LeaderTemplatePatch indicates patching for the leader template.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	LeaderTemplatePatch *runtime.RawExtension `json:"leaderTemplatePatch,omitempty"`

	// WorkerTemplatePatch indicates patching for the worker template.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	WorkerTemplatePatch *runtime.RawExtension `json:"workerTemplatePatch,omitempty"`

	// SharedServiceSelection indicates the service policy of the role. When unset, a RoleInstanceSet
	// role resolves to LeaderOnly and any other workload type resolves to All. Switching the policy
	// changes pod hostname/subdomain, which are immutable fields, so it triggers a rolling
	// replacement of the role instances.
	//
	// The default is applied by the controller rather than by a CRD default: CRD defaulting runs
	// before validation, so a stored LeaderOnly would be rejected by the RoleSpec validation rule on
	// every role that uses another workload type. See RoleSpec GetSharedServiceSelection.
	// +optional
	// +kubebuilder:validation:Enum=All;LeaderOnly
	SharedServiceSelection *SharedServiceSelectionPolicy `json:"sharedServiceSelection,omitempty"`

	// RestartPolicy defines the restart policy when pod failures happen.
	//
	// Deprecated: use RestartPolicyConfig instead. Kept as a string for wire
	// compatibility with v0.7.0, where this field carried the policy directly.
	// +optional
	// +kubebuilder:validation:Enum={None,RecreateRoleInstanceOnPodRestart}
	RestartPolicy RestartPolicyType `json:"restartPolicy,omitempty"`

	// RestartPolicyConfig defines the restart policy and backoff configuration.
	// Its type takes precedence over the deprecated RestartPolicy field.
	// +optional
	RestartPolicyConfig *RestartPolicyConfig `json:"restartPolicyConfig,omitempty"`
}

type CustomComponentsPattern struct {
	// Components describe the components that will be created. Component names must be unique.
	// +optional
	// +listType=map
	// +listMapKey=name
	Components []InstanceComponent `json:"components,omitempty"`

	// RestartPolicy defines the restart policy when pod failures happen.
	//
	// Deprecated: use RestartPolicyConfig instead. Kept as a string for wire
	// compatibility with v0.7.0, where this field carried the policy directly.
	// +optional
	// +kubebuilder:validation:Enum={None,RecreateRoleInstanceOnPodRestart}
	RestartPolicy RestartPolicyType `json:"restartPolicy,omitempty"`

	// RestartPolicyConfig defines the restart policy and backoff configuration.
	// Its type takes precedence over the deprecated RestartPolicy field.
	// +optional
	RestartPolicyConfig *RestartPolicyConfig `json:"restartPolicyConfig,omitempty"`
}

type WorkloadSpec struct {
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/v[0-9]+((alpha|beta)[0-9]+)?$`
	// +kubebuilder:default="workloads.x-k8s.io/v1alpha2"
	APIVersion string `json:"apiVersion"`

	// +optional
	// +kubebuilder:default="RoleInstanceSet"
	Kind string `json:"kind"`
}

func (w *WorkloadSpec) String() string {
	return fmt.Sprintf("%s/%s", w.APIVersion, w.Kind)
}

// EngineRuntime references one ClusterEngineRuntimeProfile, carrying the
// role's targeting: where its pod-level fragments apply (component) and
// the reference's container surface, organized per container
// (targetContainers) — each entry the consent to the profile's
// containerPatches at that container and the carrier of the role's own
// extraPatches for it.
type EngineRuntime struct {
	// ProfileName specifies the name of the ClusterEngineRuntimeProfile
	// applied to this role, resolved at render time. The field keeps the
	// published schema: required, no minLength.
	ProfileName string `json:"profileName"`

	// Component names the one component of the role's pattern this
	// reference operates on — `leader`/`worker` under
	// leaderWorkerPattern, a declared component name under
	// customComponentsPattern, the role's own name under
	// standalonePattern; under standalonePattern any other name is a
	// render error. Absent, the reference keeps the pattern's default
	// component set: the leader only under leaderWorkerPattern, every
	// declared component under customComponentsPattern, the single
	// role-named component under standalonePattern. A role consumes the
	// same profile in several components through several references with
	// the same profileName. targetContainers requires this field, except
	// under standalonePattern where the pattern's one component is the
	// only possible target, so the patch dimensions always operate on the
	// one named component.
	// Deliberately unmarked beyond MinLength: the source vocabulary
	// (RoleSpec.Name, InstanceComponent.Name) is unmarked, so a bound
	// here stricter than the fields it references would refuse writable
	// values; the render-time position gate resolves the name.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	Component string `json:"component,omitempty"`

	// TargetContainers organizes the reference's container surface per
	// container: one entry per container the reference touches, keyed
	// by name — role-declared or profile-declared. Listing a name is
	// the consent: at a role-declared container the profile's
	// containerPatches fire, and the entry's extraPatches carry the
	// role's own rules for it, landing after the profile's; at a
	// profile-declared container the entry fires just its own
	// extraPatches — a publisher's rules never land around its own
	// sidecar's command. Absent, the profile's
	// patches fire nowhere — a warning event is emitted when the
	// profile declares containerPatches, including when the entries
	// name only profile-declared containers. The map list rejects a
	// container listed twice. Requires component, except under
	// standalonePattern.
	//
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=name
	TargetContainers []EngineRuntimeTargetContainer `json:"targetContainers,omitempty"`

	// Containers is the legacy role-customization channel: env and args
	// from full corev1.Container objects appended into profile-declared
	// containers within the reference's component, every other field
	// silently ignored. Superseded by containerPatches and
	// targetContainers[].extraPatches; retained for compatibility, same
	// merge and same call sites.
	// +optional
	Containers []corev1.Container `json:"containers,omitempty"`

	// Retained exactly as published on main: optional and inert. No
	// semantics are attached; removed at the next API version boundary.
	//
	// +optional
	InjectContainers []string `json:"injectContainers,omitempty"`
}

// EngineRuntimeTargetContainer is one entry of an EngineRuntime's
// targetContainers list: the consent to the profile's containerPatches at
// the named container and the carrier of the role's own patches for it,
// which land after the profile's (D8).
type EngineRuntimeTargetContainer struct {
	// Name is the rendered container this entry addresses —
	// role-declared or profile-declared, containers and init containers
	// alike. A name the role's own template also declares resolves to
	// the role-owned container; a name injected only by a different
	// reference or profile is a render error.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// ExtraPatches are the role's RFC 6902 patch rules for the entry's
	// container, applied in list order after the profile's
	// containerPatches — what the role writes lands where it is written
	// (D10). See ContainerPatch.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	ExtraPatches []ContainerPatch `json:"extraPatches,omitempty"`
}

type InstanceComponent struct {
	// Name is the type name of the component.
	Name string `json:"name"`

	// Size is the number of replicas for Pods that match the PodRule.
	Size *int32 `json:"size,omitempty"`

	// ServiceName is the name of the service that governs this Instance Component.
	ServiceName string `json:"serviceName,omitempty"`

	// Labels are additional labels merged into every pod of this component at creation time.
	// They are merged with (and take precedence over) any labels already present in
	// Template.Metadata.Labels.  Controller-directive labels can be placed here to keep
	// the template.spec clean.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations are additional annotations merged into every pod of this component at
	// creation time.  They are merged with (and take precedence over) any annotations
	// already present in Template.Metadata.Annotations.
	// Controller-directive annotations such as component-depends-on, port-allocator, and
	// component-discovery should be placed here rather than inside template.metadata.annotations.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// Template is the template for the component pods.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	Template corev1.PodTemplateSpec `json:"template"`
}

type ScalingAdapter struct {
	// Enable indicates whether the ScalingAdapter is enabled for the Role.
	// +optional
	// +kubebuilder:default=false
	Enable bool `json:"enable,omitempty"`

	// Labels are additional labels to apply to the auto-created
	// RoleBasedGroupScalingAdapter resource. Controller-managed labels
	// (group-name, role-name) take precedence and cannot be overridden.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// RoleBasedGroupStatus defines the observed state of RoleBasedGroup.
type RoleBasedGroupStatus struct {
	// The generation observed by the controller
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions track the condition of the RBG
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Status of individual roles
	RoleStatuses []RoleStatus `json:"roleStatuses,omitempty"`

	// ObservedRolloutRequest is the rbg.workloads.x-k8s.io/rollout-request annotation value of the
	// object for which every role workload was last verified as rolled out.
	// +optional
	ObservedRolloutRequest string `json:"observedRolloutRequest,omitempty"`

	// CoordinationMaxUnavailablePods is the number of pods that can be unavailable at once
	// across the roles coordinated by a rule that enables parallelAdvance: the sum of each
	// role's resolved maxUnavailable. Zero when no rule enables parallelAdvance, which is the
	// default, or when no CoordinatedPolicy applies.
	// +optional
	CoordinationMaxUnavailablePods int32 `json:"coordinationMaxUnavailablePods,omitempty"`
}

// RoleStatus shows the current state of a specific role
type RoleStatus struct {
	// Name of the role
	Name string `json:"name"`

	// Number of ready replicas
	ReadyReplicas int32 `json:"readyReplicas"`

	// Total number of desired replicas
	Replicas int32 `json:"replicas"`

	// Total number of updated replicas
	UpdatedReplicas int32 `json:"updatedReplicas"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="READY",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="DEGRADED",type="string",JSONPath=".status.conditions[?(@.type=='Degraded')].status",description="Whether automatic recovery is exhausted"
// +kubebuilder:printcolumn:name="PROGRESSING",type="string",JSONPath=".status.conditions[?(@.type=='Progressing')].reason",description="Current progress or blocker reason"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:resource:shortName={rbg}

// RoleBasedGroup is the Schema for the rolebasedgroups API.
type RoleBasedGroup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RoleBasedGroupSpec   `json:"spec,omitempty"`
	Status RoleBasedGroupStatus `json:"status,omitempty"`
}

type RoleBasedGroupConditionType string

// These are built-in conditions of a RBG.
const (
	// RoleBasedGroupReady means the rbg is available.
	RoleBasedGroupReady RoleBasedGroupConditionType = "Ready"

	// RoleBasedGroupDegraded indicates that automatic recovery is exhausted for
	// one or more current-generation RoleInstanceSets.
	RoleBasedGroupDegraded RoleBasedGroupConditionType = "Degraded"

	// RoleBasedGroupProgressing means rbg is progressing.
	RoleBasedGroupProgressing RoleBasedGroupConditionType = "Progressing"

	// RoleBasedGroupRollingUpdateInProgress means rbg is performing a rolling update.
	RoleBasedGroupRollingUpdateInProgress RoleBasedGroupConditionType = "RollingUpdateInProgress"

	// RoleBasedGroupGangConfigured means the gang scheduling configuration resolved
	// for this rbg can be satisfied by the current roles and scheduler. The condition
	// is absent when gang scheduling is disabled.
	RoleBasedGroupGangConfigured RoleBasedGroupConditionType = "GangConfigured"
)

// +kubebuilder:object:root=true

// RoleBasedGroupList contains a list of RoleBasedGroup.
type RoleBasedGroupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RoleBasedGroup `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RoleBasedGroup{}, &RoleBasedGroupList{})
}
