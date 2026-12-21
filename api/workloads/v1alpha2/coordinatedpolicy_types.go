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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// CoordinatedPolicySpec defines the desired state of CoordinatedPolicy.
type CoordinatedPolicySpec struct {
	// Policies define the coordination policies for roles.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:Required
	// +listType=map
	// +listMapKey=name
	Policies []CoordinatedPolicyRule `json:"policies"`
}

// CoordinatedPolicyRule defines the coordination policy rule for a set of roles.
type CoordinatedPolicyRule struct {
	// Name specifies the name of this policy rule.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Roles specifies the names of the roles that this policy applies to.
	// TODO: Add validation to detect conflicts when the same role appears in multiple policies.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:Required
	Roles []string `json:"roles"`

	// Strategy defines the coordinated strategies for the roles.
	// +kubebuilder:validation:Required
	Strategy CoordinatedPolicyStrategy `json:"strategy"`
}

// CoordinatedPolicyStrategy defines the strategy for coordinated roles.
type CoordinatedPolicyStrategy struct {
	// RollingUpdate defines the coordinated strategy for rolling updates.
	// +optional
	RollingUpdate *RollingUpdateCoordinationStrategy `json:"rollingUpdate,omitempty"`

	// Scaling defines the coordinated strategy for scaling operations.
	// +optional
	Scaling *ScalingCoordinationStrategy `json:"scaling,omitempty"`

	// Scheduling defines the coordinated strategy for scheduling.
	// Currently supports gang scheduling via the `gang` sub-field.
	// Future scheduling coordination strategies may be added.
	// +optional
	Scheduling *SchedulingCoordinationStrategy `json:"scheduling,omitempty"`
}

// SchedulingCoordinationStrategy defines scheduling coordination for roles.
// This is a domain that can hold multiple scheduling coordination strategies.
type SchedulingCoordinationStrategy struct {
	// Gang defines the gang scheduling coordination for roles.
	// When present, gang scheduling is enabled for the RoleBasedGroup.
	//
	// A rule constrains its listed roles via per-role minimums or all-or-nothing.
	//
	// With a non-empty minReplicas map each named role is held to its minimum,
	// and with an empty map the rule is all-or-nothing over its roles. A rule
	// may only name roles listed in its own spec.policies[].roles. Roles covered
	// only by an all-or-nothing rule participate in full; the per-role minimums
	// other rules declare still apply to the roles those rules name.
	//
	// Several policy rules may each declare a gang strategy. All-or-nothing
	// rules cover their listed roles; per-role rules cover the roles named in
	// their minReplicas map. The covered roles are the union across all rules,
	// and minReplicas maps are merged by taking the maximum when the same role
	// appears more than once.
	//
	// When scheduling.gang is not configured (or CoordinatedPolicy does not
	// exist), the controller falls back to checking the legacy annotation
	// rbg.workloads.x-k8s.io/group-gang-scheduling=true for backward compatibility.
	// When neither is set, gang scheduling is disabled.
	//
	// +optional
	Gang *GangSchedulingStrategy `json:"gang,omitempty"`
}

// GangSchedulingStrategy defines gang scheduling parameters per role.
type GangSchedulingStrategy struct {
	// MinReplicas defines the minimum number of replicas per role
	// that must be scheduled together as part of the gang.
	//
	// Keys must name roles that are listed in the enclosing policy rule's
	// `roles` field, and each value must be at least 1. Both are enforced by the
	// CoordinatedPolicy validating webhook rather than by the CRD schema: this field
	// sits inside the unbounded spec.policies array, where the apiserver's cost
	// estimator rejects a CEL rule at over 100x the per-rule budget and the whole CRD
	// then fails to load. Bounding the map alone is not enough; it would also need a
	// maxItems on spec.policies, which would tighten an already released schema.
	//
	// Whether a minimum actually fits the role's replicas is not an admission check,
	// because a policy may be written before the RoleBasedGroup exists and the replicas
	// may later be moved by an autoscaler. It is checked when the PodGroup is built and
	// reported on the RoleBasedGroup as GangConfigured=False.
	//
	// When non-empty, only the roles listed in this map participate in
	// the gang with their respective minimums. Roles absent from this
	// map are excluded from the gang constraint, but their pods still get
	// the gang scheduler's schedulerName so the whole group is placed by
	// one scheduler.
	//
	// Per-role minimums are implemented with the Volcano PodGroup
	// `subGroupPolicy` field and therefore require --scheduler-name=volcano
	// with Volcano >= 1.14. scheduler-plugins supports basic gang only.
	//
	// When the gang field is present but minReplicas is empty (nil), the gang is
	// all-or-nothing over the roles the enclosing policy rule lists, and minMember is
	// their combined pod count.
	//
	// +optional
	// +kubebuilder:validation:Type=object
	MinReplicas map[string]int32 `json:"minReplicas,omitempty"`
}

// RollingUpdateCoordinationStrategy defines the coordination parameters for rolling updates.
type RollingUpdateCoordinationStrategy struct {
	// MaxSkew bounds a follower's progress against the slowest role's observed count. A number
	// is a replica count, a percentage a share of a role's replicas; the bound is per role, not
	// a cap on the spread.
	//
	// The pacing below only applies when this field is set: a rule without a maxSkew has no band
	// to pace against, so every role advances on its own budget in either mode.
	//
	// By default only the slowest role advances in a round, which is the pacing every earlier
	// release had. With ParallelAdvance set, followers advance in the same round as the slowest
	// role, so the spread between two roles can exceed maxSkew. A replica is a RoleInstance, so
	// an absolute value equals a pod count only when each replica owns one Pod.
	//
	// The bound is a guarantee: a rollout whose remaining skew cannot be reached from the current
	// state holds instead of being released past it. The rule reports that maxSkew cannot be
	// satisfied together with the counts it compared, and the coordinated roles stay at their
	// observed mix until maxSkew or the replica counts change. Admission requires a positive value,
	// because a band of zero gives the roles nothing to advance into. A percentage already stored
	// below that requirement keeps the reading it always had: the percentage rounding allowance
	// still lets such a rule advance rather than freezing a rollout an operator cannot correct
	// without an edit.
	// +optional
	// +kubebuilder:validation:XIntOrString
	MaxSkew *intstr.IntOrString `json:"maxSkew,omitempty"`

	// Partition indicates the ordinal at which the roles should be partitioned for updates.
	// Can be an absolute number or a percentage.
	// +optional
	// +kubebuilder:validation:XIntOrString
	Partition *intstr.IntOrString `json:"partition,omitempty"`

	// MaxUnavailable is the maximum number of replicas that can be unavailable during the update.
	// Can be an absolute number or a percentage.
	// +optional
	// +kubebuilder:validation:XIntOrString
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// ParallelAdvance lets roles advance together within maxSkew, and only changes pacing when
	// maxSkew is set; without a band every role already advances on its own budget. Off by
	// default.
	//
	// Off keeps the pacing every earlier release had: only the slowest role advances in a
	// round. A rule without maxSkew accepts the flag and is unchanged by it, rather than
	// rejecting the combination.
	//
	// Roles that advance together each apply their own maxUnavailable in the same round, so
	// the aggregate a coordination can take down at once is the sum of the per-role budgets
	// rather than one role's. doc/features/coordinated-policy.md states how they add up.
	// +optional
	ParallelAdvance *bool `json:"parallelAdvance,omitempty"`
}

// IsParallelAdvanceEnabled reports whether the rule advances roles together. An unset field is the
// off case, and an explicit false survives a typed round trip because the field is a pointer.
func (in *RollingUpdateCoordinationStrategy) IsParallelAdvanceEnabled() bool {
	return in != nil && in.ParallelAdvance != nil && *in.ParallelAdvance
}

// ScalingCoordinationStrategy defines the coordination parameters for scaling.
type ScalingCoordinationStrategy struct {
	// MaxSkew is the maximum skew allowed between roles' scaling progress. A
	// percentage like "10%" (0-100%) parsed by strconv.ParseFloat, hex included.
	// Rejected on write; stored values stay updatable.
	// +optional
	// +kubebuilder:validation:XIntOrString
	MaxSkew *intstr.IntOrString `json:"maxSkew,omitempty"`

	// Progression defines the order in which replicas are scheduled during scaling.
	// +optional
	// +kubebuilder:validation:Enum={OrderScheduled,OrderReady}
	// +kubebuilder:default=OrderScheduled
	Progression ScalingProgression `json:"progression,omitempty"`
}

// ScalingProgression defines the progression type for scaling.
type ScalingProgression string

const (
	// OrderScheduledProgression scales replicas in order based on scheduling status.
	OrderScheduledProgression ScalingProgression = "OrderScheduled"

	// OrderReadyProgression scales replicas in order based on readiness.
	OrderReadyProgression ScalingProgression = "OrderReady"
)

// CoordinatedPolicyStatus defines the observed state of CoordinatedPolicy.
type CoordinatedPolicyStatus struct {
	// ObservedGeneration is the generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions track the condition of the CoordinatedPolicy.
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:resource:shortName={cpolicy}

// CoordinatedPolicy is the Schema for the coordinatedpolicies API.
// It defines coordination policies for rolling updates and scaling across multiple roles.
type CoordinatedPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CoordinatedPolicySpec   `json:"spec,omitempty"`
	Status CoordinatedPolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// CoordinatedPolicyList contains a list of CoordinatedPolicy.
type CoordinatedPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CoordinatedPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&CoordinatedPolicy{}, &CoordinatedPolicyList{})
}
