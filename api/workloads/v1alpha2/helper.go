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
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// GenerateScalingAdapterName returns the RoleBasedGroupScalingAdapter name for a role.
func GenerateScalingAdapterName(rbgName, roleName string) string {
	return rbgName + "-" + roleName
}

// HasEnabledScalingAdapter reports whether any role of the RoleBasedGroup enables
// its scaling adapter, which is the spec state the has-scaling-adapter label mirrors.
func (rbg *RoleBasedGroup) HasEnabledScalingAdapter() bool {
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		if role.ScalingAdapter != nil && role.ScalingAdapter.Enable {
			return true
		}
	}
	return false
}

// SetHasScalingAdapterLabel sets the has-scaling-adapter label when any role of the
// RoleBasedGroup enables its scaling adapter, and removes it otherwise. The label is
// derived from the spec alone and ignores its current value, so repeated calls are
// idempotent.
func SetHasScalingAdapterLabel(rbg *RoleBasedGroup) {
	if rbg.HasEnabledScalingAdapter() {
		if rbg.Labels == nil {
			rbg.Labels = make(map[string]string)
		}
		rbg.Labels[constants.HasScalingAdapterLabelKey] = constants.HasScalingAdapterLabelValue
		return
	}
	delete(rbg.Labels, constants.HasScalingAdapterLabelKey)
}

// GetCommonLabelsFromRole returns common labels for a role.
func (rbg *RoleBasedGroup) GetCommonLabelsFromRole(role *RoleSpec) map[string]string {
	// Be careful to change these labels.
	// They are used as sts.spec.selector which can not be updated. If changed, may cause all exist rbgs failed.
	return map[string]string{
		constants.GroupNameLabelKey: rbg.Name,
		constants.RoleNameLabelKey:  role.Name,
		constants.GroupUIDLabelKey:  rbg.GenGroupUniqueKey(),
	}
}

// GetCommonAnnotationsFromRole returns common annotations for a role.
// System-managed role annotations (e.g. RoleWorkloadTypeAnnotationKey,
// RoleSizeAnnotationKey) are filtered out to prevent them from leaking
// into downstream workload/Pod metadata or being overridden by user values.
func (rbg *RoleBasedGroup) GetCommonAnnotationsFromRole(role *RoleSpec) map[string]string {
	annotations := map[string]string{
		constants.RoleSizeAnnotationKey: fmt.Sprintf("%d", *role.Replicas),
	}
	// Propagate role annotations, but filter out system-managed keys that
	// must not appear on downstream Pods/STS/Deployments.
	for k, v := range role.Annotations {
		if constants.IsSystemManagedRoleAnnotation(k) {
			continue
		}
		annotations[k] = v
	}
	return annotations
}

// GetGroupSize returns the total number of pods in the group.
func (rbg *RoleBasedGroup) GetGroupSize() int {
	ret := 0
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		ret += int(ComputeSubGroupSize(role)) * int(*role.Replicas)
	}
	return ret
}

// ComputeSubGroupSize returns the number of pods that a single replica of the
// given role produces. This is used for gang scheduling subGroupSize calculation
// and for GetGroupSize().
func ComputeSubGroupSize(role *RoleSpec) int32 {
	if role == nil {
		return 1
	}
	if role.IsLeaderWorkerPattern() {
		lwp := role.GetLeaderWorkerPattern()
		if lwp != nil && lwp.Size != nil {
			return max(*lwp.Size, 1)
		}
		return 1
	}
	if role.GetCustomComponentsPattern() != nil {
		ccp := role.GetCustomComponentsPattern()
		var total int32
		for _, c := range ccp.Components {
			// An omitted size means one pod, matching the GetComponentSize contract
			// the RoleInstanceSet controller uses to build the pods.
			if c.Size == nil {
				total++
				continue
			}
			// The RoleInstance controller creates no Pods for non-positive sizes.
			total += max(*c.Size, 0)
		}
		return total
	}
	// StandalonePattern or unspecified
	return 1
}

// GetWorkloadName returns the workload name for a role.
func (rbg *RoleBasedGroup) GetWorkloadName(role *RoleSpec) string {
	if rbg == nil {
		return ""
	}

	workloadName := fmt.Sprintf("%s-%s", rbg.Name, role.Name)

	// Kubernetes name length is limited to 63 characters
	if len(workloadName) > 63 {
		workloadName = workloadName[:63]
		workloadName = strings.TrimRight(workloadName, "-")
	}
	return workloadName
}

// GetServiceName returns the service name for a role.
// Because ServiceName needs to follow DNS naming conventions,
// which do not allow names to start with a number. Therefore, the s- prefix
// is added to the service name to meet this requirement.
func (rbg *RoleBasedGroup) GetServiceName(role *RoleSpec) string {
	svcName := fmt.Sprintf("s-%s-%s", rbg.Name, role.Name)
	if len(svcName) > 63 {
		svcName = svcName[:63]
		// After truncation, trim trailing hyphens (and ensure the name ends with an alphanumeric)
		// to maintain DNS-1123/DNS-1035 validity.
		svcName = strings.TrimRight(svcName, "-")
	}
	return svcName
}

// GetRole returns the RoleSpec for a given role name.
func (rbg *RoleBasedGroup) GetRole(roleName string) (*RoleSpec, error) {
	if roleName == "" {
		return nil, errors.New("roleName cannot be empty")
	}

	for i := range rbg.Spec.Roles {
		if rbg.Spec.Roles[i].Name == roleName {
			return &rbg.Spec.Roles[i], nil
		}
	}
	return nil, fmt.Errorf("role %q not found", roleName)
}

// GetRoleStatus returns the RoleStatus for a given role name.
func (rbg *RoleBasedGroup) GetRoleStatus(roleName string) (status RoleStatus, found bool) {
	if roleName == "" {
		return
	}

	for i := range rbg.Status.RoleStatuses {
		if rbg.Status.RoleStatuses[i].Name == roleName {
			status = rbg.Status.RoleStatuses[i]
			found = true
			break
		}
	}
	return
}

// GetExclusiveKey returns the exclusive key from annotations.
func (rbg *RoleBasedGroup) GetExclusiveKey() (topologyKey string, found bool) {
	topologyKey, found = rbg.Annotations[constants.GroupExclusiveTopologyKey]
	return
}

// GenGroupUniqueKey generates a unique key for the group.
func (rbg *RoleBasedGroup) GenGroupUniqueKey() string {
	return sha1Hash(fmt.Sprintf("%s/%s", rbg.GetNamespace(), rbg.GetName()))
}

// sha1Hash accepts an input string and returns the 40 character SHA1 hash digest of the input string.
func sha1Hash(s string) string {
	h := sha1.New()
	h.Write([]byte(s))
	return hex.EncodeToString(h.Sum(nil))
}

// FindRoleTemplate finds a RoleTemplate by name in the RoleBasedGroup's spec.
// Returns a deep copy of the template if found, or an error if not found.
func (rbg *RoleBasedGroup) FindRoleTemplate(name string) (*RoleTemplate, error) {
	if name == "" {
		return nil, errors.New("template name cannot be empty")
	}

	for i := range rbg.Spec.RoleTemplates {
		if rbg.Spec.RoleTemplates[i].Name == name {
			return rbg.Spec.RoleTemplates[i].DeepCopy(), nil
		}
	}
	return nil, fmt.Errorf("roleTemplate %q not found in spec.roleTemplates", name)
}

// GetKey returns the namespaced name key for the RoleBasedGroup.
func (rbg *RoleBasedGroup) GetKey() string {
	return fmt.Sprintf("%s/%s", rbg.Namespace, rbg.Name)
}

// ========== RoleSpec Pattern Helper Methods ==========

// IsStandalonePattern returns true if the role uses the standalone pattern.
func (r *RoleSpec) IsStandalonePattern() bool {
	return r.StandalonePattern != nil
}

// IsLeaderWorkerPattern returns true if the role uses the leader-worker pattern.
func (r *RoleSpec) IsLeaderWorkerPattern() bool {
	return r.LeaderWorkerPattern != nil
}

// HasPattern reports whether the role carries one of the three deployment
// patterns. The reconcilers' constructor switch dispatches on exactly these
// fields, so this is the presence check that decides whether a role can be
// rendered at all.
func (r *RoleSpec) HasPattern() bool {
	return r.StandalonePattern != nil ||
		r.LeaderWorkerPattern != nil ||
		r.CustomComponentsPattern != nil
}

// GetStandalonePattern returns the StandalonePattern if set, nil otherwise.
func (r *RoleSpec) GetStandalonePattern() *StandalonePattern {
	return r.StandalonePattern
}

// GetLeaderWorkerPattern returns the LeaderWorkerPattern if set, nil otherwise.
func (r *RoleSpec) GetLeaderWorkerPattern() *LeaderWorkerPattern {
	return r.LeaderWorkerPattern
}

func (r *RoleSpec) GetCustomComponentsPattern() *CustomComponentsPattern {
	return r.CustomComponentsPattern
}

// GetTemplate returns the PodTemplateSpec for this role.
// It checks both StandalonePattern and LeaderWorkerPattern.
func (r *RoleSpec) GetTemplate() *corev1.PodTemplateSpec {
	if r.StandalonePattern != nil {
		return r.StandalonePattern.Template
	}
	if r.LeaderWorkerPattern != nil {
		return r.LeaderWorkerPattern.Template
	}
	return nil
}

// GetTemplateRef returns the TemplateRef for this role.
// It checks both StandalonePattern and LeaderWorkerPattern.
func (r *RoleSpec) GetTemplateRef() *TemplateRef {
	if r.StandalonePattern != nil {
		return r.StandalonePattern.TemplateRef
	}
	if r.LeaderWorkerPattern != nil {
		return r.LeaderWorkerPattern.TemplateRef
	}
	return nil
}

// UsesRoleTemplate returns true if the role uses a RoleTemplate (has templateRef set).
func (r *RoleSpec) UsesRoleTemplate() bool {
	return r.GetTemplateRef() != nil
}

// GetEffectiveTemplateName returns the name of the template this role uses.
// Returns empty string if the role doesn't use a template.
func (r *RoleSpec) GetEffectiveTemplateName() string {
	if ref := r.GetTemplateRef(); ref != nil {
		return ref.Name
	}
	return ""
}

// GetTemplatePatch returns the template patch for this role.
// It checks TemplateRef.Patch in both StandalonePattern and LeaderWorkerPattern.
func (r *RoleSpec) GetTemplatePatch() *runtime.RawExtension {
	if r.StandalonePattern != nil && r.StandalonePattern.TemplateRef != nil {
		return r.StandalonePattern.TemplateRef.Patch
	}
	if r.LeaderWorkerPattern != nil && r.LeaderWorkerPattern.TemplateRef != nil {
		return r.LeaderWorkerPattern.TemplateRef.Patch
	}
	return nil
}

// GetLeaderTemplatePatch returns the leader template patch if using LeaderWorkerPattern.
func (r *RoleSpec) GetLeaderTemplatePatch() *runtime.RawExtension {
	if r.LeaderWorkerPattern == nil {
		return nil
	}
	return r.LeaderWorkerPattern.LeaderTemplatePatch
}

// GetWorkerTemplatePatch returns the worker template patch if using LeaderWorkerPattern.
func (r *RoleSpec) GetWorkerTemplatePatch() *runtime.RawExtension {
	if r.LeaderWorkerPattern == nil {
		return nil
	}
	return r.LeaderWorkerPattern.WorkerTemplatePatch
}

// GetSharedServiceSelection returns the effective shared service selection policy of the role,
// resolved in this order:
//
//   - a role without leaderWorkerPattern, or on any workload type other than RoleInstanceSet,
//     resolves to All. The policy is only supported for RoleInstanceSet + leaderWorkerPattern, and
//     the Pods of other workload types never carry the component-name label, so honouring a stored
//     LeaderOnly would leave the shared Service matching no Pod at all. The CEL rule on RoleSpec
//     already rejects that value at admission, but it cannot protect a cluster whose CRDs lag the
//     controller.
//   - otherwise the stored value, when set.
//   - otherwise LeaderOnly.
func (r *RoleSpec) GetSharedServiceSelection() SharedServiceSelectionPolicy {
	if r == nil || r.LeaderWorkerPattern == nil {
		return SharedServiceSelectionAll
	}
	if r.GetWorkloadType() != constants.RoleInstanceSetWorkloadType {
		return SharedServiceSelectionAll
	}
	if r.LeaderWorkerPattern.SharedServiceSelection != nil {
		return *r.LeaderWorkerPattern.SharedServiceSelection
	}
	return SharedServiceSelectionLeaderOnly
}

// GetRestartPolicyConfig returns the effective RestartPolicyConfig for this role based on its pattern.
// The deprecated RestartPolicy string is folded in when RestartPolicyConfig carries no type, and the
// pattern-specific default type is applied when neither is set.
func (r *RoleSpec) GetRestartPolicyConfig() RestartPolicyConfig {
	if r == nil {
		return RestartPolicyConfig{Type: RestartPolicyNone}
	}
	if lwp := r.LeaderWorkerPattern; lwp != nil {
		return resolveRestartPolicyConfig(lwp.RestartPolicyConfig, lwp.RestartPolicy, RecreateRoleInstanceOnPodRestart)
	}
	if ccp := r.CustomComponentsPattern; ccp != nil {
		return resolveRestartPolicyConfig(ccp.RestartPolicyConfig, ccp.RestartPolicy, RecreateRoleInstanceOnPodRestart)
	}
	// StandalonePattern or no pattern: single pod, no instance-level restart
	return RestartPolicyConfig{Type: RestartPolicyNone}
}

// GetRestartPolicy returns the effective restart policy for this role based on its pattern.
// StandalonePattern always returns None (single pod, no instance-level restart).
// LeaderWorkerPattern and CustomComponentsPattern default to RecreateRoleInstanceOnPodRestart.
func (r *RoleSpec) GetRestartPolicy() RestartPolicyType {
	return r.GetRestartPolicyConfig().Type
}

// GetRawRestartPolicyType returns the restart policy type without applying
// pattern-specific defaults. Used by v1alpha1 conversion to preserve the
// original (possibly empty) value so that a read-back → update round-trip
// does not change the stored representation or revision hash.
func (r *RoleSpec) GetRawRestartPolicyType() RestartPolicyType {
	if r == nil {
		return ""
	}
	if lwp := r.LeaderWorkerPattern; lwp != nil {
		return resolveRestartPolicyConfig(lwp.RestartPolicyConfig, lwp.RestartPolicy, "").Type
	}
	if ccp := r.CustomComponentsPattern; ccp != nil {
		return resolveRestartPolicyConfig(ccp.RestartPolicyConfig, ccp.RestartPolicy, "").Type
	}
	return ""
}

// GetRawRestartPolicyConfig returns the restart-policy config the role's pattern set,
// or nil when it set none. Unlike the getters above it applies no defaults, so a
// caller can tell a role that configured the block from one that only inherits the
// legacy string and the defaults.
func (r *RoleSpec) GetRawRestartPolicyConfig() *RestartPolicyConfig {
	if r == nil {
		return nil
	}
	if lwp := r.LeaderWorkerPattern; lwp != nil {
		return lwp.RestartPolicyConfig
	}
	if ccp := r.CustomComponentsPattern; ccp != nil {
		return ccp.RestartPolicyConfig
	}
	return nil
}

// Default values for restart policy delay configuration.
const (
	DefaultBaseDelaySeconds int32 = 30
	DefaultMaxDelaySeconds  int32 = 600
)

// GetBaseDelaySeconds returns the configured base delay seconds,
// or the default (30) if not set.
func (r *RoleSpec) GetBaseDelaySeconds() int32 {
	if r == nil {
		return DefaultBaseDelaySeconds
	}
	cfg := r.GetRestartPolicyConfig()
	if cfg.BaseDelaySeconds != nil {
		return *cfg.BaseDelaySeconds
	}
	return DefaultBaseDelaySeconds
}

// GetMaxDelaySeconds returns the configured max delay seconds,
// or the default (600) if not set.
func (r *RoleSpec) GetMaxDelaySeconds() int32 {
	if r == nil {
		return DefaultMaxDelaySeconds
	}
	cfg := r.GetRestartPolicyConfig()
	if cfg.MaxDelaySeconds != nil {
		return *cfg.MaxDelaySeconds
	}
	return DefaultMaxDelaySeconds
}

// GetLeaderWorkerSize returns the size of the leader-worker group.
// Returns nil if not using LeaderWorkerPattern.
func (r *RoleSpec) GetLeaderWorkerSize() *int32 {
	if r.LeaderWorkerPattern == nil {
		return nil
	}
	return r.LeaderWorkerPattern.Size
}

// HasTemplate returns true if the role has either an inline template or a template reference.
func (r *RoleSpec) HasTemplate() bool {
	return r.GetTemplate() != nil || r.GetTemplateRef() != nil
}

// GetResolvedTemplate resolves the base template for a role.
// It handles both templateRef mode (find RoleTemplate and apply patch) and inline template mode.
// Returns a deep-copied PodTemplateSpec to prevent mutations to the original source.
// This method is used by both PodReconciler and RoleInstanceSetReconciler to ensure consistent behavior.
func (r *RoleSpec) GetResolvedTemplate(rbg *RoleBasedGroup) (corev1.PodTemplateSpec, error) {
	if r.UsesRoleTemplate() {
		// Template mode: find template and apply patch
		roleTemplate, err := rbg.FindRoleTemplate(r.GetEffectiveTemplateName())
		if err != nil {
			return corev1.PodTemplateSpec{}, fmt.Errorf("failed to find roleTemplate: %w", err)
		}

		// Get template patch (may be nil)
		templatePatch := r.GetTemplatePatch()

		// Apply strategic merge patch
		merged, err := applyStrategicMergePatch(roleTemplate.Template, templatePatch)
		if err != nil {
			return corev1.PodTemplateSpec{}, fmt.Errorf("failed to apply templatePatch: %w", err)
		}
		return merged, nil
	} else if r.GetTemplate() != nil {
		// Traditional mode: use role.Template directly (return deep copy)
		return *r.GetTemplate().DeepCopy(), nil
	}

	return corev1.PodTemplateSpec{}, fmt.Errorf("role %s has no template or templateRef set", r.Name)
}

// applyStrategicMergePatch applies a strategic merge patch to a PodTemplateSpec.
// If the patch is nil or empty, returns a deep copy of the base template.
// This ensures the returned value is always independent of the source.
func applyStrategicMergePatch(base corev1.PodTemplateSpec, patch *runtime.RawExtension) (corev1.PodTemplateSpec, error) {
	// Always return a deep copy to ensure isolation
	result := *base.DeepCopy()

	if patch == nil || len(patch.Raw) == 0 {
		return result, nil
	}

	// For non-empty patches, we need to apply the patch
	// Since strategic merge patch requires the patch bytes, we marshal and unmarshal
	baseBytes, err := json.Marshal(result)
	if err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("failed to marshal base template: %w", err)
	}

	mergedBytes, err := strategicpatch.StrategicMergePatch(baseBytes, patch.Raw, &corev1.PodTemplateSpec{})
	if err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("failed to merge patch: %w", err)
	}

	merged := &corev1.PodTemplateSpec{}
	if err := json.Unmarshal(mergedBytes, merged); err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("failed to unmarshal merged template: %w", err)
	}

	return *merged, nil
}

// GetDiscoveryConfigVersion returns the discovery ConfigMap content version.
// A missing annotation means v1alpha1 for objects created before KEP-576.
func (rbg *RoleBasedGroup) GetDiscoveryConfigVersion() constants.DiscoveryConfigVersion {
	if rbg == nil || rbg.Annotations == nil {
		return ""
	}
	return constants.DiscoveryConfigVersion(rbg.Annotations[constants.DiscoveryConfigVersionAnnotationKey])
}

// SetDiscoveryConfigVersion sets the discovery ConfigMap content version.
func (rbg *RoleBasedGroup) SetDiscoveryConfigVersion(version constants.DiscoveryConfigVersion) {
	if rbg == nil {
		return
	}
	if rbg.Annotations == nil {
		rbg.Annotations = make(map[string]string)
	}
	rbg.Annotations[constants.DiscoveryConfigVersionAnnotationKey] = string(version)
}

// ContainsRBGOwner checks if the RoleBasedGroupScalingAdapter has the given RBG as owner.
func (rbgsa *RoleBasedGroupScalingAdapter) ContainsRBGOwner(rbg *RoleBasedGroup) bool {
	for _, owner := range rbgsa.OwnerReferences {
		if owner.UID == rbg.UID {
			return true
		}
	}
	return false
}

// HasStatefulRole returns true if the RBG has at least one stateful role.
func (rbg *RoleBasedGroup) HasStatefulRole() bool {
	if rbg == nil {
		return false
	}
	for i := range rbg.Spec.Roles {
		if IsStatefulRole(&rbg.Spec.Roles[i]) {
			return true
		}
	}
	return false
}

// GetRoleTemplateType returns the RoleTemplateType for this RoleInstance.
// In v1alpha2, RoleInstance always uses Components pattern by default.
func (instance *RoleInstance) GetRoleTemplateType() constants.RoleTemplateType {
	if t, ok := instance.Labels[constants.RoleTypeLabelKey]; ok {
		return constants.RoleTemplateType(t)
	}
	return constants.ComponentsTemplateType
}

// IsStatefulRole checks if a role is stateful.
func IsStatefulRole(role *RoleSpec) bool {
	if role == nil {
		return false
	}
	switch role.GetWorkloadType() {
	case constants.DeploymentWorkloadType:
		return false
	case constants.StatefulSetWorkloadType, constants.LeaderWorkerSetWorkloadType, "":
		return true
	case constants.RoleInstanceSetWorkloadType:
		pattern := constants.InstancePatternType(role.Annotations[constants.RoleInstancePatternKey])
		return pattern != constants.StatelessPattern
	default:
		// Keep unknown kinds conservative and stateful by default.
		return true
	}
}
