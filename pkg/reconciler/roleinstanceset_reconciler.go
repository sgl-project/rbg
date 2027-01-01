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

package reconciler

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	metaapplyv1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	workloadsv1alpha2client "sigs.k8s.io/rbgs/client-go/applyconfiguration/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/discovery"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/pkg/scheduler"
	"sigs.k8s.io/rbgs/pkg/scheduler/common"
	"sigs.k8s.io/rbgs/pkg/utils"
)

// jsonPatchPath is the JSON-patch member that carries the pointer an operation acts on.
const (
	jsonPatchPath  = "path"
	jsonPatchValue = "value"
)

type RoleInstanceSetReconciler struct {
	scheme        *runtime.Scheme
	client        client.Client
	apiReader     client.Reader
	gangScheduler scheduler.GangScheduler
	recorder      record.EventRecorder
}

var _ WorkloadReconciler = &RoleInstanceSetReconciler{}

func NewRoleInstanceSetReconciler(scheme *runtime.Scheme, client client.Client) *RoleInstanceSetReconciler {
	return &RoleInstanceSetReconciler{
		scheme:    scheme,
		client:    client,
		apiReader: client,
	}
}

// SetAPIReader supplies uncached reads for conditional membership commitment.
func (r *RoleInstanceSetReconciler) SetAPIReader(reader client.Reader) {
	if reader != nil {
		r.apiReader = reader
	}
}

// SetGangScheduler implements GangSchedulerSetter.
func (r *RoleInstanceSetReconciler) SetGangScheduler(m scheduler.GangScheduler) {
	r.gangScheduler = m
}

// SetRecorder implements RecorderSetter.
func (r *RoleInstanceSetReconciler) SetRecorder(recorder record.EventRecorder) {
	r.recorder = recorder
}

func (r *RoleInstanceSetReconciler) Validate(
	ctx context.Context, role *workloadsv1alpha2.RoleSpec) error {
	logger := log.FromContext(ctx)
	logger.V(1).Info("start to validate role declaration")

	return nil
}

func (r *RoleInstanceSetReconciler) Reconciler(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	rollingUpdateStrategy *workloadsv1alpha2.RollingUpdate, revisionKey string,
) error {
	return r.reconcileRoleInstanceSet(ctx, rbg, role, rollingUpdateStrategy, revisionKey, nil)
}

// ReconcilerFromPlan writes the role's child, but only while that child is still the one the
// strategy was planned from. The plan describes the counts the caller read; the child can
// change between that read and this write, and the write-time preconditions alone do not
// cover that window: they compare against the read made here, not against the read the plan
// was derived from.
//
// A refused plan is not retried here. The plan is shared by every role of the coordination
// rule, so it cannot be recomputed for one role without observing all of them again; the
// caller re-observes and plans again on its retry.
func (r *RoleInstanceSetReconciler) ReconcilerFromPlan(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	rollingUpdateStrategy *workloadsv1alpha2.RollingUpdate, revisionKey string, basis RolloutPlanBasis,
) error {
	return r.reconcileRoleInstanceSet(ctx, rbg, role, rollingUpdateStrategy, revisionKey, &basis)
}

func (r *RoleInstanceSetReconciler) reconcileRoleInstanceSet(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
	rollingUpdateStrategy *workloadsv1alpha2.RollingUpdate, revisionKey string, basis *RolloutPlanBasis,
) error {
	logger := log.FromContext(ctx)
	logger.V(1).Info("start to reconciling roleinstanceset workload")
	if err := workloadsv1alpha2.ValidateRoleExcludedOrdinals(rbg, role); err != nil {
		return err
	}

	rollingStrategy, err := validateRolloutStrategy(role.RolloutStrategy, int(*role.Replicas))
	if err != nil {
		logger.Error(err, "Invalid rollout strategy")
		return err
	}
	role.RolloutStrategy = rollingStrategy

	oldRoleInstanceSet := &workloadsv1alpha2.RoleInstanceSet{}
	// E may already have been removed while a sparse target is still stored.
	// Choose the writer from an uncached read of the committed child record.
	err = r.apiReader.Get(ctx, types.NamespacedName{Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace}, oldRoleInstanceSet)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	// The child the plan was derived from is the only child the plan describes. Check it
	// before anything is written, on every branch below: create, sparse membership and the
	// ordinary apply all write the planned strategy.
	if basis != nil {
		if err := checkRolloutPlanBasis(*basis, oldRoleInstanceSet, err); err != nil {
			return fmt.Errorf("role %s: %w", role.Name, err)
		}
	}
	if err == nil {
		if err := checkWorkloadClaimable(oldRoleInstanceSet, rbg); err != nil {
			return err
		}
	}
	// Feature roles use one conditional writer for the complete child target.
	// They never pass through forced apply: omitting previously owned fields
	// there could remove the committed record or reset replicas to a default.
	if usesSelectiveScaleDown(role, oldRoleInstanceSet) {
		return r.reconcileSelectiveMembership(ctx, rbg, role, rollingUpdateStrategy, revisionKey, basis)
	}

	// Create and conditional merge-patch writes use rbg/Update ownership.
	// Fold that ownership before ordinary SSA so omitted fields can be removed.
	if oldRoleInstanceSet.ResourceVersion != "" {
		if err := r.upgradeRoleInstanceSetOwnership(ctx, oldRoleInstanceSet); err != nil {
			return err
		}
	}

	roleInstanceSetApplyConfig, err := r.constructRoleInstanceSetApplyConfiguration(ctx, rbg, role, rollingUpdateStrategy, revisionKey, oldRoleInstanceSet)
	if err != nil {
		logger.Error(err, "Failed to construct roleInstanceSet apply configuration")
		return err
	}
	if oldRoleInstanceSet.ResourceVersion == "" {
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(roleInstanceSetApplyConfig)
		if err != nil {
			return err
		}
		created := &workloadsv1alpha2.RoleInstanceSet{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj, created); err != nil {
			return fmt.Errorf("convert RoleInstanceSet apply configuration: %w", err)
		}
		// Create-only cannot overwrite a concurrently created sparse target.
		if err := r.createRoleInstanceSet(ctx, created); err != nil {
			return err
		}
		return r.upgradeRoleInstanceSetOwnership(ctx, created)
	}
	// A stale apply must neither overwrite a membership change nor recreate a deleted set.
	roleInstanceSetApplyConfig.WithUID(oldRoleInstanceSet.UID).WithResourceVersion(oldRoleInstanceSet.ResourceVersion)
	roleHashKey := fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)
	if previous := oldRoleInstanceSet.Labels[roleHashKey]; previous != revisionKey {
		logger.Info("RoleInstanceSet revision changed", "old", previous, "new", revisionKey)
	}
	_, err = utils.ApplyObjectConfiguration(ctx, r.client, roleInstanceSetApplyConfig, utils.ApplySpec)
	return err
}

// ErrStaleRolloutPlan marks a strategy that was planned from a child which changed before
// the write. The plan is refused, and the caller observes the children and plans again.
var ErrStaleRolloutPlan = stderrors.New("the rollout plan is stale")

// IsStaleRolloutPlan reports whether err is a plan refused because its child changed.
func IsStaleRolloutPlan(err error) bool { return stderrors.Is(err, ErrStaleRolloutPlan) }

// checkRolloutPlanBasis compares the child a plan was derived from with the child read at
// write time. The plan is refused when that child is gone, was replaced, or has a different
// spec generation, because its counts describe the child the caller observed.
//
// A status-only update bumps the resourceVersion but not the generation, so it leaves the
// plan valid. Absence is part of the comparison: a child that appeared since the plan is as
// stale as one that changed.
func checkRolloutPlanBasis(
	basis RolloutPlanBasis, current *workloadsv1alpha2.RoleInstanceSet, readErr error,
) error {
	switch {
	case apierrors.IsNotFound(readErr):
		return checkRolloutPlanBasisGone(basis)
	case readErr != nil:
		return readErr
	}
	return checkRolloutPlanBasisAgainst(basis, current)
}

// checkRolloutPlanBasisGone is the comparison for a read that found no child.
func checkRolloutPlanBasisGone(basis RolloutPlanBasis) error {
	if basis.UID == "" {
		// There was no child when the plan was made, and there is none now.
		return nil
	}
	return fmt.Errorf("%w: the RoleInstanceSet it was derived from is gone", ErrStaleRolloutPlan)
}

// checkRolloutPlanBasisAgainst compares the plan basis with a child that was read.
func checkRolloutPlanBasisAgainst(basis RolloutPlanBasis, current *workloadsv1alpha2.RoleInstanceSet) error {
	switch {
	case basis.UID != current.UID:
		if basis.UID == "" {
			return fmt.Errorf("%w: the RoleInstanceSet was created after the plan", ErrStaleRolloutPlan)
		}
		return fmt.Errorf("%w: the RoleInstanceSet was replaced", ErrStaleRolloutPlan)
	case basis.Generation != current.Generation:
		return fmt.Errorf("%w: the RoleInstanceSet changed from generation %d to %d",
			ErrStaleRolloutPlan, basis.Generation, current.Generation)
	}
	return nil
}

// Reject an outdated CRD instead of silently pruning spec.sharedHeadlessService.
func (r *RoleInstanceSetReconciler) createRoleInstanceSet(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet) error {
	return r.client.Create(ctx, set, client.FieldOwner(utils.FieldManager), client.FieldValidation(metav1.FieldValidationStrict))
}

func applyRoleLifecycle(lifecycle *workloadsv1alpha2.RoleInstanceLifecycle, labels map[string]string,
	template *workloadsv1alpha2client.RoleInstanceTemplateApplyConfiguration,
) {
	if !workloadsv1alpha2.HasRoleInstanceLifecycleHooks(lifecycle) {
		return
	}
	// Route the RoleInstanceSet validating webhook only to sets that use the
	// new lifecycle feature: the label lands in the same write as the
	// lifecycle configuration, so ordinary writes from an old controller
	// never depend on webhook availability during a mixed version rollout.
	labels[constants.RoleInstanceLifecycleConfiguredLabelKey] = constants.RoleInstanceLifecycleConfiguredLabelValue
	config := workloadsv1alpha2client.RoleInstanceLifecycle()
	if lifecycle.PreUpdate != nil {
		config.WithPreUpdate(workloadsv1alpha2client.RoleInstanceLifecycleHook().WithSignalLabels(lifecycle.PreUpdate.SignalLabels))
	}
	if lifecycle.PreRecover != nil {
		config.WithPreRecover(workloadsv1alpha2client.RoleInstanceLifecycleHook().WithSignalLabels(lifecycle.PreRecover.SignalLabels))
	}
	if lifecycle.PostReady != nil {
		config.WithPostReady(workloadsv1alpha2client.RoleInstanceLifecycleHook().WithSignalLabels(lifecycle.PostReady.SignalLabels))
	}
	if lifecycle.PreDelete != nil {
		config.WithPreDelete(workloadsv1alpha2client.RoleInstanceLifecycleHook().WithSignalLabels(lifecycle.PreDelete.SignalLabels))
	}
	template.WithLifecycle(config)
}

// HoldUpdates pauses a child's updates. The RoleBasedGroup holds a stateless set whose stored
// partition cannot be parsed and whose generation is not observed yet: the set reads such a
// partition as zero, keeps moving members to the new revision without the group counting
// them, and the repair that follows then moves the uncounted ones back. The hold keeps the
// count authoritative until the set observes the generation.
//
// There is no release here. The ordinary strategy write releases the hold together with the
// repaired partition, and keeps a pause the user asked for.
//
// Only the field the group owns is patched, and the patch tests the child's UID so a same-name
// replacement cannot inherit the pause.
func (r *RoleInstanceSetReconciler) HoldUpdates(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet) error {
	if set == nil || set.Spec.UpdateStrategy.Paused {
		return nil
	}
	patch, err := json.Marshal([]map[string]interface{}{
		{"op": "test", jsonPatchPath: "/metadata/uid", jsonPatchValue: set.UID},
		{"op": "add", jsonPatchPath: "/spec/updateStrategy/paused", jsonPatchValue: true},
	})
	if err != nil {
		return err
	}
	updated := set.DeepCopy()
	if err = r.client.Patch(ctx, updated, client.RawPatch(types.JSONPatchType, patch)); err != nil {
		return fmt.Errorf("hold the updates of RoleInstanceSet %s: %w", set.Name, err)
	}
	*set = *updated
	return nil
}

// upgradeRoleInstanceSetOwnership transfers only the controller's main-resource
// Update ownership to Apply. It must run only on the ordinary path, after sparse
// membership has been cleared. The helper's patch guards resourceVersion; also
// guard UID so a same-name replacement cannot inherit the migration.
func (r *RoleInstanceSetReconciler) upgradeRoleInstanceSetOwnership(
	ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet,
) error {
	uid := set.UID
	if err := utils.UpgradeApplyOwnership(ctx, r.client, set); err != nil {
		return err
	}
	if set.UID != uid {
		return apierrors.NewConflict(workloadsv1alpha2.GroupVersion.WithResource("roleinstancesets").GroupResource(),
			set.Name, fmt.Errorf("child identity changed during managed-fields migration"))
	}
	return nil
}

func sharedServiceSelector(groupName string, role *workloadsv1alpha2.RoleSpec) (map[string]string, error) {
	selector := map[string]string{constants.GroupNameLabelKey: groupName, constants.RoleNameLabelKey: role.Name}
	switch role.GetSharedServiceSelection() {
	case workloadsv1alpha2.SharedServiceSelectionLeaderOnly:
		selector[constants.ComponentNameLabelKey] = string(constants.LeaderComponentType)
	case workloadsv1alpha2.SharedServiceSelectionAll:
	default:
		return nil, fmt.Errorf("unknown shared Service selection policy for role %q", role.Name)
	}
	return selector, nil
}

// Reference values already stored on the set. Keep a literal only where a
// set-specific default or allocation would change the role's value.
func sharedServiceAnnotations(role, set map[string]string) ([]string, map[string]string) {
	keys := make([]string, 0, len(role))
	var overrides map[string]string
	for key, value := range role {
		if constants.IsSystemManagedRoleAnnotation(key) {
			continue
		}
		if stored, ok := set[key]; ok && stored == value {
			keys = append(keys, key)
			continue
		}
		if overrides == nil {
			overrides = make(map[string]string)
		}
		overrides[key] = value
	}
	slices.Sort(keys)
	return keys, overrides
}

func restartPolicyConfigRequiresBlock(raw *workloadsv1alpha2.RestartPolicyConfig) bool {
	return raw != nil && (raw.BaseDelaySeconds != nil || raw.MaxDelaySeconds != nil || raw.ActivateAfter != "" || raw.MaxGroupRestarts != nil)
}

func (r *RoleInstanceSetReconciler) constructRoleInstanceSetApplyConfiguration(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	rollingUpdateStrategy *workloadsv1alpha2.RollingUpdate,
	revisionKey string,
	old *workloadsv1alpha2.RoleInstanceSet,
) (*workloadsv1alpha2client.RoleInstanceSetApplyConfiguration, error) {
	svcName := rbg.GetServiceName(role)
	selector, err := sharedServiceSelector(rbg.Name, role)
	if err != nil {
		return nil, err
	}
	matchLabels := rbg.GetCommonLabelsFromRole(role)
	roleInstanceSetAnnotation := rbg.GetCommonAnnotationsFromRole(role)

	// set revision label
	roleInstanceSetLabel := maps.Clone(matchLabels)
	roleInstanceSetLabel[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)] = revisionKey

	// When in-place scheduling is enabled for this role, propagate the real
	// RBG UID (Kubernetes object UID) as a label. This enables the node
	// binding store to use a globally unique key that changes on RBG
	// delete/recreate, preventing stale binding inheritance.
	if role.Annotations[constants.RoleInplaceSchedulingAnnotationKey] != "" {
		roleInstanceSetLabel[constants.RBGOwnerUIDLabelKey] = string(rbg.UID)
	}

	// set default instance pattern annotation to Stateful only if not explicitly set in role.Annotations
	if role.Annotations[constants.RoleInstancePatternKey] == "" {
		roleInstanceSetAnnotation[constants.RoleInstancePatternKey] = string(constants.StatefulPattern)
	}

	// Derive the RoleInstance-level gang flag for every role the gang covers.
	// A Volcano subGroup is exactly one RoleInstance, so without this the instance's
	// pods can be recreated non-atomically and drop the subGroup below subGroupSize —
	// the guarantee that subGroupPolicy depends on. An explicit value on the role wins.
	if role.Annotations[constants.RoleInstanceGangSchedulingAnnotationKey] == "" {
		gangStrategy, err := common.GetGangStrategy(ctx, r.client, rbg)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve gang scheduling strategy: %w", err)
		}
		if common.RoleInGang(role, gangStrategy) {
			roleInstanceSetAnnotation[constants.RoleInstanceGangSchedulingAnnotationKey] = "true"
		}
	}

	// 1. construct role instance configuration
	//
	// The template keeps carrying the deprecated restartPolicy string unless the role
	// configures backoff delays or activateAfter, which that string cannot express.
	// Writing restartPolicyConfig unconditionally instead would rewrite the stored
	// template of the roles that only carry the string (every role created by v0.7.0,
	// which has no restartPolicyConfig, and any later role that never configured the
	// block), moving the RoleInstanceSet revision hash and rolling those roles on
	// upgrade with nothing to roll to: RoleInstanceSpec's getters fold the string in
	// and default the delays to these very values.
	roleInstanceTemplateConfig := workloadsv1alpha2client.RoleInstanceTemplate()
	if raw := role.GetRawRestartPolicyConfig(); restartPolicyConfigRequiresBlock(raw) {
		restartPolicyApplyConfig := workloadsv1alpha2client.RestartPolicyConfig().
			WithType(role.GetRestartPolicy()).
			WithBaseDelaySeconds(role.GetBaseDelaySeconds()).
			WithMaxDelaySeconds(role.GetMaxDelaySeconds())
		if raw.ActivateAfter != "" {
			restartPolicyApplyConfig = restartPolicyApplyConfig.WithActivateAfter(raw.ActivateAfter)
		}
		if raw.MaxGroupRestarts != nil {
			restartPolicyApplyConfig.WithMaxGroupRestarts(*raw.MaxGroupRestarts)
		}
		roleInstanceTemplateConfig.WithRestartPolicyConfig(restartPolicyApplyConfig)
	} else {
		roleInstanceTemplateConfig.WithRestartPolicy(role.GetRestartPolicy())
	}
	applyRoleLifecycle(role.Lifecycle, roleInstanceSetLabel, roleInstanceTemplateConfig)
	var constructErr error
	switch {
	case role.GetStandalonePattern() != nil:
		roleInstanceSetLabel[constants.RoleTypeLabelKey] = string(constants.PodTemplateTemplateType)
		constructErr = r.constructRoleInstanceTemplateFromStandalonePattern(ctx, rbg, role, svcName, matchLabels, roleInstanceTemplateConfig)
	case role.GetLeaderWorkerPattern() != nil:
		roleInstanceSetLabel[constants.RoleTypeLabelKey] = string(constants.LeaderWorkerSetTemplateType)
		constructErr = r.constructRoleInstanceTemplateByLeaderWorkerPattern(ctx, rbg, role, svcName, matchLabels, roleInstanceTemplateConfig, old)
	case role.GetCustomComponentsPattern() != nil:
		roleInstanceSetLabel[constants.RoleTypeLabelKey] = string(constants.ComponentsTemplateType)
		constructErr = r.constructRoleInstanceTemplateByCustomComponentsPattern(ctx, rbg, role, svcName, matchLabels, roleInstanceTemplateConfig)

	default:
		constructErr = fmt.Errorf("no valid pattern found for role %s", role.Name)
	}

	if constructErr != nil {
		return nil, constructErr
	}

	// Allocate RoleScoped ports and add to annotations.
	// todo: Move this to RoleInstanceSet mutating webhook. Handle it only when created, not updated
	if portallocator.IsEnabled() {
		if err := allocateRoleScopedPortAnnotations(roleInstanceTemplateConfig.Components, old, roleInstanceSetAnnotation); err != nil {
			return nil, err
		}
	}

	if role.RolloutStrategy != nil && role.RolloutStrategy.RollingUpdate != nil {
		if role.RolloutStrategy.RollingUpdate.InPlaceUpdateStrategy != nil {
			// Propagate grace period as annotation so RoleInstance controller can read it.
			roleInstanceSetAnnotation[constants.RoleInplaceUpdateGracePeriodSecondsKey] = strconv.Itoa(int(role.RolloutStrategy.RollingUpdate.InPlaceUpdateStrategy.GracePeriodSeconds))
		}
	}

	// 2. construct roleinstanceset configuration
	keys, overrides := sharedServiceAnnotations(role.Annotations, roleInstanceSetAnnotation)
	service := workloadsv1alpha2client.SharedHeadlessServiceSpec().
		WithName(svcName).
		WithSelector(selector).
		WithAnnotationKeys(keys...).
		WithAnnotations(overrides)
	roleInstanceSetConfig := workloadsv1alpha2client.RoleInstanceSet(rbg.GetWorkloadName(role), rbg.Namespace).
		WithSpec(
			workloadsv1alpha2client.RoleInstanceSetSpec().
				WithSelector(metaapplyv1.LabelSelector().WithMatchLabels(maps.Clone(matchLabels))).
				WithReplicas(*role.Replicas).
				WithRoleInstanceTemplate(roleInstanceTemplateConfig).
				WithSharedHeadlessService(service).
				WithMinReadySeconds(role.MinReadySeconds).
				WithPodManagementPolicy(role.PodManagementPolicy),
		).
		WithAnnotations(labels.Merge(filteredRoleAnnotations(role.Annotations), roleInstanceSetAnnotation)).
		WithLabels(labels.Merge(maps.Clone(role.Labels), roleInstanceSetLabel)).
		WithOwnerReferences(
			metaapplyv1.OwnerReference().
				WithAPIVersion(rbg.APIVersion).
				WithKind(rbg.Kind).
				WithName(rbg.Name).
				WithUID(rbg.GetUID()).
				WithBlockOwnerDeletion(true).
				WithController(true),
		)

	if role.RolloutStrategy != nil && role.RolloutStrategy.RollingUpdate != nil {
		rollingUpdate := role.RolloutStrategy.RollingUpdate
		// Normalize legacy values ("" and v1alpha1's "Recreate") so objects that
		// predate the CRD enum still work when webhooks are disabled.
		rollingUpdate.Type = workloadsv1alpha2.NormalizeUpdateStrategyType(rollingUpdate.Type)
		updateStrategyConfig := workloadsv1alpha2client.RoleInstanceSetUpdateStrategy().
			WithType(rollingUpdate.Type).
			WithPaused(rollingUpdate.Paused)
		if rollingUpdate.Partition != nil {
			updateStrategyConfig = updateStrategyConfig.WithPartition(*rollingUpdate.Partition)
		}
		if rollingUpdate.MaxUnavailable != nil {
			updateStrategyConfig = updateStrategyConfig.WithMaxUnavailable(*rollingUpdate.MaxUnavailable)
		}
		if rollingUpdate.MaxSurge != nil {
			updateStrategyConfig = updateStrategyConfig.WithMaxSurge(*rollingUpdate.MaxSurge)
		}

		if rollingUpdate.InPlaceUpdateStrategy != nil {
			updateStrategyConfig = updateStrategyConfig.WithInPlaceUpdateStrategy(
				workloadsv1alpha2client.RoleInstanceSetInPlaceUpdateStrategy().WithGracePeriodSeconds(rollingUpdate.InPlaceUpdateStrategy.GracePeriodSeconds),
			)
		}

		roleInstanceSetConfig = roleInstanceSetConfig.WithSpec(
			roleInstanceSetConfig.Spec.WithUpdateStrategy(updateStrategyConfig))
	}

	if rollingUpdateStrategy != nil {
		if roleInstanceSetConfig.Spec.UpdateStrategy == nil {
			roleInstanceSetConfig = roleInstanceSetConfig.WithSpec(
				roleInstanceSetConfig.Spec.WithUpdateStrategy(
					workloadsv1alpha2client.RoleInstanceSetUpdateStrategy(),
				),
			)
		}

		updateStrategy := roleInstanceSetConfig.Spec.UpdateStrategy
		if rollingUpdateStrategy.Partition != nil {
			updateStrategy = updateStrategy.WithPartition(*rollingUpdateStrategy.Partition)
		}
		if rollingUpdateStrategy.MaxUnavailable != nil {
			updateStrategy = updateStrategy.WithMaxUnavailable(*rollingUpdateStrategy.MaxUnavailable)
		}
		roleInstanceSetConfig = roleInstanceSetConfig.WithSpec(
			roleInstanceSetConfig.Spec.WithUpdateStrategy(updateStrategy),
		)
	}

	return roleInstanceSetConfig, nil
}

func (r *RoleInstanceSetReconciler) constructRoleInstanceTemplateByCustomComponentsPattern(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	svcName string,
	matchLabels map[string]string,
	roleInstanceTemplateConfig *workloadsv1alpha2client.RoleInstanceTemplateApplyConfiguration,
) error {
	podReconciler := NewPodReconciler(r.scheme, r.client)
	podReconciler.SetGangScheduler(r.gangScheduler)
	podReconciler.SetRecorder(r.recorder)
	engineRuntimePlan, err := discovery.ResolveEngineRuntimes(ctx, r.client, r.recorder, rbg, role)
	if err != nil {
		return err
	}
	for _, component := range role.GetCustomComponentsPattern().Components {
		// Deep-copy the pod template and merge component-level labels/annotations into it.
		// This allows users to set controller-directive annotations (e.g. component-depends-on,
		// port-allocator, component-discovery) at the component level instead of inside
		// template.metadata, keeping the pod spec clean.
		tpl := *component.Template.DeepCopy()
		if len(component.Annotations) > 0 {
			if tpl.Annotations == nil {
				tpl.Annotations = make(map[string]string, len(component.Annotations))
			}
			for k, v := range component.Annotations {
				tpl.Annotations[k] = v
			}
		}
		if len(component.Labels) > 0 {
			if tpl.Labels == nil {
				tpl.Labels = make(map[string]string, len(component.Labels))
			}
			for k, v := range component.Labels {
				tpl.Labels[k] = v
			}
		}

		podReconciler.SetEngineRuntimePlan(component.Name, engineRuntimePlan)
		podReconciler.EnableEngineRuntimePositionGate()
		podTemplateApplyConfiguration, err := podReconciler.ConstructPodTemplateSpecApplyConfiguration(
			ctx, rbg, role, maps.Clone(matchLabels), tpl)
		if err != nil {
			return err
		}
		componentService := component.ServiceName
		if componentService == "" {
			componentService = svcName
		}
		roleInstanceTemplateConfig.
			WithComponents(workloadsv1alpha2client.RoleInstanceComponent().
				WithName(component.Name).
				WithServiceName(componentService).
				WithSize(ptr.Deref(component.Size, 1)).
				WithAnnotations(component.Annotations).
				WithLabels(component.Labels).
				WithTemplate(podTemplateApplyConfiguration.WithLabels(map[string]string{
					constants.ComponentSizeLabelKey: fmt.Sprintf("%d", ptr.Deref(component.Size, 1)),
				})))
	}
	return nil
}

// Removing the legacy address from an existing template changes its revision.
// Preserve it only for the same component and container, before positional env patches.
func legacyLeaderAddresses(old *workloadsv1alpha2.RoleInstanceSet, componentType constants.ComponentType) map[string]corev1.EnvVar {
	if old == nil {
		return nil
	}
	var containers []corev1.Container
	for i := range old.Spec.RoleInstanceTemplate.Components {
		component := &old.Spec.RoleInstanceTemplate.Components[i]
		if component.Name == string(componentType) {
			// A label-only repair must retain the address in an existing leader/worker template.
			if old.Labels[constants.RoleTypeLabelKey] != string(constants.LeaderWorkerSetTemplateType) &&
				component.Template.Labels[constants.ComponentNameLabelKey] != component.Name {
				return nil
			}
			containers = component.Template.Spec.Containers
			break
		}
	}
	const prefix = "$(" + constants.EnvRBGRoleInstanceName + ")-0."
	addresses := make(map[string]corev1.EnvVar)
	for _, container := range containers {
		for _, env := range container.Env {
			if env.Name == constants.EnvRBGLeaderAddress && strings.HasPrefix(env.Value, prefix) {
				addresses[container.Name] = env
			}
		}
	}
	return addresses
}

func (r *RoleInstanceSetReconciler) constructRoleInstanceTemplateByLeaderWorkerPattern(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	svcName string,
	matchLabels map[string]string,
	roleInstanceTemplateConfig *workloadsv1alpha2client.RoleInstanceTemplateApplyConfiguration,
	old *workloadsv1alpha2.RoleInstanceSet,
) error {
	logger := log.FromContext(ctx)
	lwp := role.GetLeaderWorkerPattern()
	if lwp == nil {
		return fmt.Errorf("leaderWorkerPattern is nil")
	}

	engineRuntimePlan, err := discovery.ResolveEngineRuntimes(ctx, r.client, r.recorder, rbg, role)
	if err != nil {
		return err
	}

	// Resolve baseTemplate using shared helper (supports both templateRef and inline template)
	baseTemplate, err := role.GetResolvedTemplate(rbg)
	if err != nil {
		logger.Error(err, "failed to resolve base template", "rbg", keyOfRbg(rbg))
		return err
	}

	// Handle nil patches by using empty RawExtension
	var leaderPatch, workerPatch runtime.RawExtension
	if lwp.LeaderTemplatePatch != nil {
		leaderPatch = *lwp.LeaderTemplatePatch
	}
	if lwp.WorkerTemplatePatch != nil {
		workerPatch = *lwp.WorkerTemplatePatch
	}

	leaderTemp, err := applyStrategicMergePatch(*baseTemplate.DeepCopy(), leaderPatch)
	if err != nil {
		logger.Error(err, "patch leader podTemplate failed", "rbg", keyOfRbg(rbg))
		return err
	}

	leaderPodReconciler := NewPodReconciler(r.scheme, r.client)
	leaderPodReconciler.legacyLeaderAddresses = legacyLeaderAddresses(old, constants.LeaderComponentType)
	leaderPodReconciler.SetGangScheduler(r.gangScheduler)
	leaderPodReconciler.SetRecorder(r.recorder)
	leaderPodReconciler.SetEngineRuntimePlan(string(constants.LeaderComponentType), engineRuntimePlan)
	leaderPodReconciler.EnableEngineRuntimePositionGate()
	leaderPodReconciler.SetInjectors([]string{configInjector, commonEnvInjector, lwpEnvInjector})
	leaderTemplateApplyCfg, err := leaderPodReconciler.ConstructPodTemplateSpecApplyConfiguration(
		ctx, rbg, role, matchLabels, leaderTemp,
	)
	if err != nil {
		logger.Error(err, "patch Construct PodTemplateSpecApplyConfiguration failed", "rbg", keyOfRbg(rbg))
		return err
	}

	// workerTemplate
	workerTemp, err := applyStrategicMergePatch(*baseTemplate.DeepCopy(), workerPatch)
	if err != nil {
		logger.Error(err, "patch worker podTemplate failed", "rbg", keyOfRbg(rbg))
		return err
	}

	workerPodReconciler := NewPodReconciler(r.scheme, r.client)
	workerPodReconciler.legacyLeaderAddresses = legacyLeaderAddresses(old, constants.WorkerComponentType)
	workerPodReconciler.SetGangScheduler(r.gangScheduler)
	workerPodReconciler.SetRecorder(r.recorder)
	workerPodReconciler.SetEngineRuntimePlan(string(constants.WorkerComponentType), engineRuntimePlan)
	workerPodReconciler.EnableEngineRuntimePositionGate()
	workerPodReconciler.SetInjectors([]string{configInjector, commonEnvInjector, lwpEnvInjector})
	workerTemplateApplyCfg, err := workerPodReconciler.ConstructPodTemplateSpecApplyConfiguration(
		ctx, rbg, role, matchLabels, workerTemp,
	)
	if err != nil {
		logger.Error(err, "patch Construct PodTemplateSpecApplyConfiguration failed", "rbg", keyOfRbg(rbg))
		return err
	}

	workerSize := utils.NonZeroValue(*lwp.Size - 1)
	workerComponentConfig := workloadsv1alpha2client.RoleInstanceComponent().
		WithName(string(constants.WorkerComponentType)).
		WithSize(workerSize).
		WithTemplate(workerTemplateApplyCfg.WithLabels(map[string]string{
			constants.ComponentNameLabelKey: string(constants.WorkerComponentType),
			constants.ComponentSizeLabelKey: fmt.Sprintf("%d", *lwp.Size),
		}))
	// Under the All policy the shared headless service exposes every component, so the worker
	// component also needs a serviceName: that is what gives its pods a network identity
	// (hostname/subdomain) and makes them resolvable through the service.
	if role.GetSharedServiceSelection() == workloadsv1alpha2.SharedServiceSelectionAll {
		workerComponentConfig = workerComponentConfig.WithServiceName(svcName)
	}

	roleInstanceTemplateConfig.
		WithComponents(
			workloadsv1alpha2client.RoleInstanceComponent().
				WithName(string(constants.LeaderComponentType)).
				WithServiceName(svcName).
				WithSize(1).
				WithTemplate(leaderTemplateApplyCfg.WithLabels(map[string]string{
					constants.ComponentNameLabelKey: string(constants.LeaderComponentType),
					constants.ComponentSizeLabelKey: fmt.Sprintf("%d", *lwp.Size),
				})),
			workerComponentConfig,
		)
	return nil
}

func (r *RoleInstanceSetReconciler) constructRoleInstanceTemplateFromStandalonePattern(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	svcName string,
	matchLabels map[string]string,
	roleInstanceTemplateConfig *workloadsv1alpha2client.RoleInstanceTemplateApplyConfiguration,
) error {
	engineRuntimePlan, err := discovery.ResolveEngineRuntimes(ctx, r.client, r.recorder, rbg, role)
	if err != nil {
		return err
	}

	podReconciler := NewPodReconciler(r.scheme, r.client)
	podReconciler.SetGangScheduler(r.gangScheduler)
	podReconciler.SetRecorder(r.recorder)
	// A standalonePattern role's single component is named after the role
	// (KEP-173), so the plan keys by role.Name and component: <role name>
	// resolves to it.
	podReconciler.SetEngineRuntimePlan(role.Name, engineRuntimePlan)
	podReconciler.EnableEngineRuntimePositionGate()
	podTemplateApplyConfiguration, err := podReconciler.ConstructPodTemplateSpecApplyConfiguration(
		ctx, rbg, role, maps.Clone(matchLabels),
	)
	if err != nil {
		return err
	}

	roleInstanceTemplateConfig.
		WithComponents(workloadsv1alpha2client.RoleInstanceComponent().
			WithName(role.Name).
			WithServiceName(svcName).
			WithTemplate(podTemplateApplyConfiguration.WithLabels(map[string]string{
				constants.ComponentSizeLabelKey: "1",
			})).
			WithSize(1))
	return nil
}

func (r *RoleInstanceSetReconciler) ConstructRoleStatus(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
) (workloadsv1alpha2.RoleStatus, error) {
	roleInstanceSet := &workloadsv1alpha2.RoleInstanceSet{}
	if err := r.client.Get(
		ctx, types.NamespacedName{Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace}, roleInstanceSet,
	); err != nil {
		return workloadsv1alpha2.RoleStatus{Name: role.Name}, err
	}
	if checkWorkloadClaimable(roleInstanceSet, rbg) != nil {
		return workloadsv1alpha2.RoleStatus{Name: role.Name}, nil
	}
	return ConstructWorkloadRoleStatus(ctx, rbg, role,
		roleInstanceSet.Status.Replicas, roleInstanceSet.Status.ReadyReplicas, roleInstanceSet.Status.UpdatedReplicas,
		roleInstanceSet.Generation, roleInstanceSet.Status.ObservedGeneration), nil
}

// templateMatches reports whether set already carries the instance template that role renders to.
// The template is stored without a schema, so the API server does not default or prune it.
func (r *RoleInstanceSetReconciler) templateMatches(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	set *workloadsv1alpha2.RoleInstanceSet,
) (bool, error) {
	config, err := r.constructRoleInstanceSetApplyConfiguration(ctx, rbg, role.DeepCopy(), nil, "", set)
	if err != nil {
		return false, err
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(config)
	if err != nil {
		return false, err
	}
	desired := &workloadsv1alpha2.RoleInstanceSet{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj, desired); err != nil {
		return false, err
	}
	return apiequality.Semantic.DeepEqual(desired.Spec.RoleInstanceTemplate, set.Spec.RoleInstanceTemplate), nil
}

func (r *RoleInstanceSetReconciler) CheckWorkloadReady(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec,
) (bool, error) {
	roleInstanceSet := &workloadsv1alpha2.RoleInstanceSet{}
	if err := r.client.Get(
		ctx, types.NamespacedName{Name: rbg.GetWorkloadName(role), Namespace: rbg.Namespace}, roleInstanceSet,
	); err != nil {
		return false, err
	}
	if checkWorkloadClaimable(roleInstanceSet, rbg) != nil {
		return false, nil
	}

	inRollout := !roleInstanceSet.Spec.UpdateStrategy.Paused &&
		roleInstanceSet.Status.CurrentRevision != "" &&
		roleInstanceSet.Status.UpdateRevision != "" &&
		roleInstanceSet.Status.CurrentRevision != roleInstanceSet.Status.UpdateRevision &&
		(roleInstanceSet.Status.UpdatedReplicas < roleInstanceSet.Status.ExpectedUpdatedReplicas ||
			roleInstanceSet.Status.UpdatedReadyReplicas < roleInstanceSet.Status.ExpectedUpdatedReplicas)
	return checkWorkloadReady(ctx, r.client, rbg, role.Name, inRollout,
		roleInstanceSet.Status.ReadyReplicas, roleInstanceSet.Spec.Replicas)
}

func (r *RoleInstanceSetReconciler) CleanupOrphanedWorkloads(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup,
) error {
	return CleanupOrphanedRoleInstanceSets(ctx, r.client, rbg)
}

// allocateRoleScopedPortAnnotations allocates or copies RoleScoped port annotations for all components.
// This function should only be called when the port allocator is enabled.
func allocateRoleScopedPortAnnotations(
	components []workloadsv1alpha2client.RoleInstanceComponentApplyConfiguration,
	old *workloadsv1alpha2.RoleInstanceSet,
	annotations map[string]string,
) error {
	for _, component := range components {
		if !portallocator.HasPortAllocatorConfigFromAnnotations(component.Template.Annotations) {
			continue
		}

		config, err := portallocator.ParsePortAllocatorConfigFromAnnotations(component.Template.Annotations)
		if err != nil {
			return fmt.Errorf("failed to parse port allocator config for component %s: %w", *component.Name, err)
		}

		needCreate := old.Name == ""
		if needCreate {
			// Allocate RoleScoped ports for this component.
			portAnnotations, err := portallocator.AllocateRoleScopedPorts(config, *component.Name)
			if err != nil {
				return fmt.Errorf("failed to allocate role-scoped ports for component %s: %w", *component.Name, err)
			}
			for k, v := range portAnnotations {
				annotations[k] = v
			}
		} else {
			// Directly copy from old roleInstanceSet annotations to avoid reallocating.
			portAnnotations := portallocator.CollectRoleScopedPortsFromInstanceSet(old.Annotations, *component.Name, config)
			for k, v := range portAnnotations {
				annotations[k] = v
			}
		}
	}
	return nil
}
