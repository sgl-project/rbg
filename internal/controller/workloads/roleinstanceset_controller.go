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
	"regexp"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	"sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statefulmode"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode"
	"sigs.k8s.io/rbgs/pkg/utils"
)

const sharedServiceMaxRetryDelay = 5 * time.Second

type RoleInstanceSetReconciler struct {
	statelessMode reconcile.Reconciler
	statefulMode  reconcile.Reconciler
	client        client.Client
	apiReader     client.Reader
	recorder      record.EventRecorder
}

func NewRoleInstanceSetReconciler(mgr ctrl.Manager) (*RoleInstanceSetReconciler, error) {
	statefulMode, err := statefulmode.NewReconciler(mgr)
	if err != nil {
		return nil, fmt.Errorf("create stateful-mode RoleInstanceSet reconciler: %w", err)
	}
	return &RoleInstanceSetReconciler{
		statelessMode: statelessmode.NewReconciler(mgr),
		statefulMode:  statefulMode,
		client:        mgr.GetClient(),
		apiReader:     mgr.GetAPIReader(),
		recorder:      mgr.GetEventRecorderFor("roleinstanceset-controller"),
	}, nil
}

// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=roleinstancesets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=roleinstancesets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=roleinstancesets/finalizers,verbs=update
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=roleinstances,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=roleinstances/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;watch;create;update;patch;delete

func (r *RoleInstanceSetReconciler) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	set := &v1alpha2.RoleInstanceSet{}
	if err := r.client.Get(ctx, request.NamespacedName, set); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}
	if set.DeletionTimestamp != nil {
		// KEP-527: a Foreground cascade is the only deletion that can wedge.
		// The drain (gated on the foregroundDeletion finalizer) hands the
		// finalizer-held RoleInstances to the Background path; Background and
		// Orphan deletes keep their requested semantics.
		if err := r.drainPreDeleteInstances(ctx, set); err != nil {
			return reconcile.Result{}, err
		}
	}
	// Validate the only persisted membership record before any cleanup or
	// pattern dispatch can create/delete instances using a dense fallback.
	if err := r.validateCommittedMembership(ctx, set); err != nil {
		return reconcile.Result{}, err
	}

	serviceErr := roleinstanceset.NewServiceReconciler(r.client, r.apiReader).Reconcile(ctx, set)
	result, err := r.reconcileInstances(ctx, request, set)
	if serviceErr == nil {
		return result, err
	}
	// An unowned Service can be invisible to the cache even when it is deleted.
	if err == nil && result.IsZero() && stderrors.Is(serviceErr, roleinstanceset.ErrSharedServiceConflict) {
		result.RequeueAfter = sharedServiceMaxRetryDelay
	}
	// Keep earlier instance retries without delaying Service repair for a long readiness wait.
	if err == nil && !result.IsZero() {
		result.RequeueAfter = min(result.RequeueAfter, sharedServiceMaxRetryDelay)
		ctrl.LoggerFrom(ctx).Error(serviceErr, "Will retry shared Service", "requeueAfter", result.RequeueAfter)
		return result, nil
	}
	return reconcile.Result{}, stderrors.Join(serviceErr, err)
}

func (r *RoleInstanceSetReconciler) reconcileInstances(ctx context.Context, request reconcile.Request, set *v1alpha2.RoleInstanceSet) (reconcile.Result, error) {
	// Sync lifecycle snapshots before any cleanup or pattern dispatch can
	// delete instances: the snapshot is what lets the RoleInstance controller
	// install the reserved preDelete finalizer before deletion starts.
	if err := r.syncRoleInstanceLifecycleSnapshots(ctx, set); err != nil {
		return reconcile.Result{}, err
	}
	// Clean up RoleInstances that belong to a different pattern than the current one.
	// This handles the case where the pattern annotation is changed (stateful ↔ stateless),
	// leaving behind instances from the old pattern that the new reconciler won't manage.
	if requeue, err := r.cleanupStaleInstances(ctx, set); err != nil {
		return reconcile.Result{}, err
	} else if requeue {
		return reconcile.Result{RequeueAfter: time.Second}, nil
	}

	// Dispatch based on the role instance pattern annotation
	pattern := constants.InstancePatternType(set.Annotations[constants.RoleInstancePatternKey])
	switch pattern {
	case constants.StatelessPattern:
		return r.statelessMode.Reconcile(ctx, request)
	case constants.StatefulPattern, "":
		// Empty pattern defaults to stateful mode as the default behavior
		return r.statefulMode.Reconcile(ctx, request)
	default:
		err := fmt.Errorf("unknown role instance pattern %q", pattern)
		r.recorder.Event(set, corev1.EventTypeWarning, "UnknownRoleInstancePattern", err.Error())
		return reconcile.Result{}, err
	}
}

// syncRoleInstanceLifecycleSnapshots propagates the desired KEP-527 lifecycle
// configuration to existing RoleInstances without changing the workload
// revision. The patch records the generation it creates in the same write, so
// a lifecycle change never reclassifies the instance as mid-update and never
// bypasses preRecover.
func (r *RoleInstanceSetReconciler) syncRoleInstanceLifecycleSnapshots(ctx context.Context, set *v1alpha2.RoleInstanceSet) error {
	if set.DeletionTimestamp != nil {
		return nil
	}
	desired := set.Spec.RoleInstanceTemplate.Lifecycle
	if HasLifecycleHooks(desired) && !isStatefulPattern(set) {
		// The Alpha scope is Stateful-only. Admission rejects this, but the
		// controller must fail safely when admission is bypassed.
		return fmt.Errorf("spec.roleInstanceTemplate.lifecycle requires the Stateful RoleInstanceSet pattern")
	}
	// Keep the webhook routing label in step with the configuration. The RBG
	// reconciler stamps it for RBG-owned sets; this pass covers standalone
	// RoleInstanceSets, and removes it when the last hook is removed.
	if err := r.syncLifecycleRoutingLabel(ctx, set, HasLifecycleHooks(desired)); err != nil {
		return err
	}
	if HasLifecycleHooks(desired) {
		// Admission validates the same static rules, but the controller must
		// fail safely when admission is bypassed: a standalone set is created
		// before the routing label can land, and --enable-webhooks=none skips
		// admission entirely. Validation must precede snapshot propagation and
		// set-side arming, which write the hook's signal labels directly.
		if err := v1alpha2.ValidateRoleInstanceSetLifecycle(set); err != nil {
			return err
		}
	}
	selector, err := metav1.LabelSelectorAsSelector(set.Spec.Selector)
	if err != nil {
		return err
	}
	instanceList := &v1alpha2.RoleInstanceList{}
	if err := r.client.List(ctx, instanceList,
		client.InNamespace(set.Namespace),
		client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return roleinstanceset.ReportSetDegradedObservationError(ctx, r.client, set, err)
	}
	for i := range instanceList.Items {
		instance := &instanceList.Items[i]
		if !metav1.IsControlledBy(instance, set) {
			continue
		}
		if equality.Semantic.DeepEqual(instance.Spec.Lifecycle, desired) {
			continue
		}
		// Deleting instances are still synced: removing the preDelete hook is
		// the documented way to let a stuck deletion continue, and that
		// configuration change must reach instances already held by the
		// reserved finalizer.
		if err := r.patchLifecycleSnapshot(ctx, instance, desired); err != nil {
			return err
		}
	}
	return nil
}

// syncLifecycleRoutingLabel keeps the controller-set label that scopes the
// RoleInstanceSet validating webhook to lifecycle-configured sets. The write
// is skipped when the label already matches, so sets that never use the
// feature are untouched.
const lifecycleRoutingLabelEnabled = "true"

func (r *RoleInstanceSetReconciler) syncLifecycleRoutingLabel(
	ctx context.Context,
	set *v1alpha2.RoleInstanceSet,
	configured bool,
) error {
	want := ""
	if configured {
		want = lifecycleRoutingLabelEnabled
	}
	if set.Labels[constants.RoleInstanceLifecycleConfiguredLabelKey] == want {
		return nil
	}
	base := set.DeepCopy()
	if want == "" {
		delete(set.Labels, constants.RoleInstanceLifecycleConfiguredLabelKey)
	} else {
		if set.Labels == nil {
			set.Labels = make(map[string]string)
		}
		set.Labels[constants.RoleInstanceLifecycleConfiguredLabelKey] = want
	}
	return r.client.Patch(ctx, set,
		client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// patchLifecycleSnapshot writes the lifecycle spec and the generation marker
// in one optimistic-lock patch. The apiserver bumps metadata.generation by
// exactly one for a spec-changing write applied at the pinned resource
// version, so the predicted generation is exact; a conflict means a
// concurrent write landed first, and the retry recomputes from fresh state.
func (r *RoleInstanceSetReconciler) patchLifecycleSnapshot(
	ctx context.Context,
	instance *v1alpha2.RoleInstance,
	desired *v1alpha2.RoleInstanceLifecycle,
) error {
	for attempt := 0; ; attempt++ {
		base := instance.DeepCopy()
		instance.Spec.Lifecycle = desired.DeepCopy()
		if instance.Annotations == nil {
			instance.Annotations = make(map[string]string)
		}
		instance.Annotations[constants.RoleInstanceLifecycleSnapshotGenerationAnnotationKey] =
			strconv.FormatInt(base.Generation+1, 10)
		err := r.client.Patch(ctx, instance,
			client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
		if err == nil {
			return nil
		}
		if !apierrors.IsConflict(err) || attempt >= 5 {
			return err
		}
		latest := &v1alpha2.RoleInstance{}
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(instance), latest); err != nil {
			return err
		}
		*instance = *latest
		// A concurrent writer may have applied the lifecycle spec while this
		// patch was in flight. The retry would then be annotation-only: the
		// spec is unchanged so metadata.generation is not bumped, but the
		// marker is still written as base.Generation+1. The next real spec
		// write would reach exactly that generation and be misclassified as
		// a lifecycle snapshot, so return without patching instead.
		if equality.Semantic.DeepEqual(instance.Spec.Lifecycle, desired) {
			return nil
		}
	}
}

// hasLifecycleHooks reports whether any KEP-527 hook is configured.
func HasLifecycleHooks(lifecycle *v1alpha2.RoleInstanceLifecycle) bool {
	return v1alpha2.HasRoleInstanceLifecycleHooks(lifecycle)
}

// isStatefulPattern reports whether the set uses the Stateful pattern.
func isStatefulPattern(set *v1alpha2.RoleInstanceSet) bool {
	if set == nil {
		return false
	}
	pattern := constants.InstancePatternType(set.Annotations[constants.RoleInstancePatternKey])
	return pattern == "" || pattern == constants.StatefulPattern
}

const invalidCommittedOrdinalsReason = "InvalidCommittedOrdinals"

func (r *RoleInstanceSetReconciler) validateCommittedMembership(ctx context.Context, set *v1alpha2.RoleInstanceSet) error {
	var validationErr error
	if set.Annotations[constants.CommittedSkipOrdinalsAnnotationKey] != "" {
		if set.Annotations[constants.RoleInstancePatternKey] == string(constants.StatelessPattern) {
			validationErr = fmt.Errorf("committed skip ordinals require Stateful mode")
		} else {
			_, validationErr = set.CommittedOrdinals()
		}
	}
	// KEP-502: the invalid committed-ordinals blocker is reported through the
	// Progressing condition with a configuration-family reason; the legacy
	// FailedScale marker is dropped on the first write after upgrade.
	if validationErr != nil && committedMembershipBlockerReported(set, validationErr) {
		return validationErr
	}
	updated := set.DeepCopy()
	conditions := updated.Status.Conditions[:0]
	var priorProgressing *v1alpha2.RoleInstanceSetCondition
	for _, condition := range updated.Status.Conditions {
		// Drop the legacy FailedScale marker and clear this validation's Progressing
		// blocker once the committed ordinals become valid again.
		if condition.Type == v1alpha2.RoleInstanceSetConditionFailedScale && condition.Reason == invalidCommittedOrdinalsReason {
			continue
		}
		if condition.Type == v1alpha2.RoleInstanceSetProgressing {
			if validationErr != nil {
				// The configuration-family blocker outranks every other Progressing
				// fact. Replace the existing entry instead of appending a second one
				// that would make readers pick a stale verdict.
				if priorProgressing == nil {
					prior := condition
					priorProgressing = &prior
				}
				continue
			}
			if condition.Reason == constants.ProgressingReasonInvalidSpec {
				continue
			}
		}
		conditions = append(conditions, condition)
	}
	updated.Status.Conditions = conditions
	if validationErr != nil {
		r.recorder.Event(set, corev1.EventTypeWarning, invalidCommittedOrdinalsReason, validationErr.Error())
		// The controller returns before the normal status path, so the overall
		// observedGeneration must advance here: KEP-502 requires the preflight
		// blocker to record that it describes the current generation.
		updated.Status.ObservedGeneration = set.Generation
		blocker := v1alpha2.RoleInstanceSetCondition{
			Type: v1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
			Reason: constants.ProgressingReasonInvalidSpec, Message: validationErr.Error(),
			ObservedGeneration: set.Generation, LastTransitionTime: metav1.Now(),
		}
		if priorProgressing != nil && priorProgressing.Status == corev1.ConditionTrue {
			// lastTransitionTime changes only when the condition status changes.
			blocker.LastTransitionTime = priorProgressing.LastTransitionTime
		}
		updated.Status.Conditions = append(updated.Status.Conditions, blocker)
		roleinstanceset.SetDegradedObservationIncomplete(set, &updated.Status, "cannot confirm recovery state with invalid committed membership")
	}
	if len(updated.Status.Conditions) != len(set.Status.Conditions) || validationErr != nil {
		if err := r.client.Status().Patch(ctx, updated, client.MergeFromWithOptions(set, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	return validationErr
}

func committedMembershipBlockerReported(set *v1alpha2.RoleInstanceSet, cause error) bool {
	var progressing, degraded bool
	for _, condition := range set.Status.Conditions {
		if condition.ObservedGeneration != set.Generation {
			continue
		}
		switch condition.Type {
		case v1alpha2.RoleInstanceSetProgressing:
			progressing = condition.Status == corev1.ConditionTrue && condition.Reason == constants.ProgressingReasonInvalidSpec && condition.Message == cause.Error()
		case v1alpha2.RoleInstanceSetDegraded:
			degraded = (condition.Status == corev1.ConditionUnknown && condition.Reason == constants.DegradedReasonObservationIncomplete) ||
				(condition.Status == corev1.ConditionTrue && condition.Reason == constants.ProgressingReasonGroupRestartBudgetExceeded)
		}
	}
	return progressing && degraded && set.Status.ObservedGeneration == set.Generation
}

// cleanupStaleInstances lists all RoleInstances owned by the set and deletes those
// that don't belong to the current pattern. Returns true if any instance was deleted
// (caller should requeue to wait for deletion and let the new reconciler create fresh instances).
// drainPreDeleteInstances starts deletion for every owned RoleInstance that
// holds the reserved preDelete finalizer but is not deleting yet. It runs only
// for a Foreground cascade of the set (the foregroundDeletion finalizer), the
// one case that can wedge: GC then sends Foreground deletes down to the RIs,
// which the RI guard rejects for armed instances. Background cascades are
// accepted by the guard and drain on their own; an Orphan delete deliberately
// keeps the children, so this must not delete anything for it. The delete
// uses Background propagation and a UID precondition: the GC skips items that
// are already deleting without Foreground, so the drains run undisturbed while
// the Foreground cascade above the set completes only after them.
func (r *RoleInstanceSetReconciler) drainPreDeleteInstances(ctx context.Context, set *v1alpha2.RoleInstanceSet) error {
	if set.DeletionTimestamp == nil ||
		!controllerutil.ContainsFinalizer(set, metav1.FinalizerDeleteDependents) {
		return nil
	}
	selector, err := metav1.LabelSelectorAsSelector(set.Spec.Selector)
	if err != nil {
		return err
	}
	instanceList := &v1alpha2.RoleInstanceList{}
	if err := r.client.List(ctx, instanceList,
		client.InNamespace(set.Namespace),
		client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return err
	}
	background := metav1.DeletePropagationBackground
	for i := range instanceList.Items {
		instance := &instanceList.Items[i]
		if !metav1.IsControlledBy(instance, set) ||
			instance.DeletionTimestamp != nil ||
			!controllerutil.ContainsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) {
			continue
		}
		klog.InfoS("Deleting preDelete-held RoleInstance with background propagation",
			"instanceSet", klog.KObj(set), "instance", klog.KObj(instance))
		if err := r.client.Delete(ctx, instance,
			&client.DeleteOptions{
				PropagationPolicy: &background,
				Preconditions:     &metav1.Preconditions{UID: &instance.UID},
			}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (r *RoleInstanceSetReconciler) cleanupStaleInstances(ctx context.Context, set *v1alpha2.RoleInstanceSet) (bool, error) {
	selector, err := metav1.LabelSelectorAsSelector(set.Spec.Selector)
	if err != nil {
		return false, err
	}

	instanceList := &v1alpha2.RoleInstanceList{}
	if err := r.client.List(ctx, instanceList,
		client.InNamespace(set.Namespace),
		client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return false, roleinstanceset.ReportSetDegradedObservationError(ctx, r.client, set, err)
	}

	pattern := constants.InstancePatternType(set.Annotations[constants.RoleInstancePatternKey])
	var deleted bool
	for i := range instanceList.Items {
		instance := &instanceList.Items[i]
		if !metav1.IsControlledBy(instance, set) {
			continue
		}
		if instanceBelongsToPattern(instance, set, pattern) {
			continue
		}
		if set.Spec.RoleInstanceTemplate.Lifecycle != nil &&
			set.Spec.RoleInstanceTemplate.Lifecycle.PreDelete != nil &&
			!controllerutil.ContainsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) {
			// Deletion beginning before the reserved finalizer is installed
			// would skip the preDelete hook entirely. Wait for the RoleInstance
			// controller to install it before this instance is deleted.
			continue
		}
		klog.InfoS("Deleting stale RoleInstance from different pattern", "instanceSet", klog.KObj(set), "instance", klog.KObj(instance), "currentPattern", pattern)
		// Finalizer-held RIs are deleted with Background propagation and a UID
		// precondition, so any Foreground cascade above completes only after
		// the preDelete drain.
		deleteOptions := []client.DeleteOption{}
		if controllerutil.ContainsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) {
			background := metav1.DeletePropagationBackground
			deleteOptions = append(deleteOptions,
				&client.DeleteOptions{
					PropagationPolicy: &background,
					Preconditions:     &metav1.Preconditions{UID: &instance.UID},
				})
		}
		if err := r.client.Delete(ctx, instance, deleteOptions...); err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
		deleted = true
	}
	return deleted, nil
}

// statefulInstanceNameRegex extracts the parent name and ordinal from a stateful instance name.
var statefulInstanceNameRegex = regexp.MustCompile(`^(.*)-(\d+)$`)

// instanceBelongsToPattern returns true if the instance was created by the given pattern.
func instanceBelongsToPattern(instance *v1alpha2.RoleInstance, set *v1alpha2.RoleInstanceSet, pattern constants.InstancePatternType) bool {
	switch pattern {
	case constants.StatelessPattern:
		return instance.Labels[constants.RoleInstanceOwnerLabelKey] == string(set.UID)
	case constants.StatefulPattern, "":
		// Stateful instances follow the ordinal naming pattern: {setName}-{ordinal}
		subMatch := statefulInstanceNameRegex.FindStringSubmatch(instance.Name)
		return len(subMatch) == 3 && subMatch[1] == set.Name
	default:
		return true
	}
}

func (r *RoleInstanceSetReconciler) CheckCrdExists() error {
	crds := []string{
		"roleinstancesets.workloads.x-k8s.io",
	}

	for _, crd := range crds {
		if err := utils.CheckCrdExists(r.apiReader, crd); err != nil {
			return err
		}
	}
	return nil
}

func (r *RoleInstanceSetReconciler) SetupWithManager(mgr ctrl.Manager, options controller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(options).
		For(&v1alpha2.RoleInstanceSet{}, builder.WithPredicates(roleInstanceSetOwnStatusPredicate())).
		// Older Services reference the set without the controller bit.
		Owns(&corev1.Service{}, builder.MatchEveryOwner).
		Owns(&v1alpha2.RoleInstance{}).
		Watches(&v1alpha2.RoleInstance{}, statelessmode.NewRoleInstanceEventHandler(mgr.GetClient())).
		Complete(r)
}

// roleInstanceSetOwnStatusPredicate ignores update events where only the set's
// own status changed. The controller writes that status itself: without the
// filter, every status write immediately re-enqueues the set, which turns each
// blocked-operation retry into a hot loop that skips error backoff (a quota
// failure whose message contains a freshly generated RoleInstance name changes
// the message on every attempt). Spec, generation, metadata, and deletion
// changes still enqueue.
func roleInstanceSetOwnStatusPredicate() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSet, oldOK := e.ObjectOld.(*v1alpha2.RoleInstanceSet)
			newSet, newOK := e.ObjectNew.(*v1alpha2.RoleInstanceSet)
			if !oldOK || !newOK {
				return true
			}
			return !onlyStatusChanged(oldSet, newSet)
		},
	}
}

// onlyStatusChanged reports whether an update left the spec, generation,
// labels, annotations, owners, finalizers, and deletion timestamp untouched: only the
// controller-written status can have changed.
func onlyStatusChanged(oldSet, newSet *v1alpha2.RoleInstanceSet) bool {
	return oldSet.Generation == newSet.Generation &&
		equality.Semantic.DeepEqual(oldSet.Spec, newSet.Spec) &&
		equality.Semantic.DeepEqual(oldSet.Labels, newSet.Labels) &&
		equality.Semantic.DeepEqual(oldSet.Annotations, newSet.Annotations) &&
		equality.Semantic.DeepEqual(oldSet.OwnerReferences, newSet.OwnerReferences) &&
		slices.Equal(oldSet.Finalizers, newSet.Finalizers) &&
		equality.Semantic.DeepEqual(oldSet.DeletionTimestamp, newSet.DeletionTimestamp)
}
