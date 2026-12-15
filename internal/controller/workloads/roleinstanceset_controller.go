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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	"sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statefulmode"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode"
	"sigs.k8s.io/rbgs/pkg/utils"
)

type RoleInstanceSetReconciler struct {
	statelessMode reconcile.Reconciler
	statefulMode  reconcile.Reconciler
	client        client.Client
	apiReader     client.Reader
	recorder      record.EventRecorder
	// headlessServiceConflicts remembers the last conflict reported per set
	// (types.NamespacedName -> headlessServiceConflict), so a persistent conflict
	// emits one event per transition instead of one per retry. It is keyed by name,
	// not UID, so the NotFound path of a deleted set can drop its entry.
	headlessServiceConflicts sync.Map
}

// headlessServiceConflict is the last conflict reported for a set. The UID
// tells a set recreated under the same name from the one that was reported.
type headlessServiceConflict struct {
	uid     types.UID
	message string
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
// +kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete

func (r *RoleInstanceSetReconciler) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	set := &v1alpha2.RoleInstanceSet{}
	if err := r.client.Get(ctx, request.NamespacedName, set); err != nil {
		if errors.IsNotFound(err) {
			r.headlessServiceConflicts.Delete(request.NamespacedName)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}
	// Validate the only persisted membership record before any cleanup or
	// pattern dispatch can create/delete instances using a dense fallback.
	if err := r.validateCommittedMembership(ctx, set); err != nil {
		return reconcile.Result{}, err
	}

	// The headless Service comes before the instances: pods created without it
	// would have no resolvable DNS names. It is also checked before the stale
	// instance cleanup below, so a conflict blocks a pattern change instead of
	// deleting the old-pattern instances while their replacements cannot be created.
	if err := r.reconcileHeadlessService(ctx, set); err != nil {
		if stderrors.Is(err, reconciler.ErrHeadlessServiceConflict) {
			// Nothing watches the conflicting Service (it is often outside the
			// filtered Service cache), so poll at a fixed interval instead of
			// relying on the error backoff, which grows to its 1000s cap while a
			// conflict persists and would delay recovery once it is cleared.
			ctrl.LoggerFrom(ctx).Info("Headless Service name is taken by a Service this set does not control; "+
				"instances are not reconciled until it is released", "roleInstanceSet", klog.KObj(set),
				"conflict", err.Error(), "requeueAfter", headlessServiceConflictRequeueAfter)
			if statusErr := r.reportHeadlessServiceConflict(ctx, set, err); statusErr != nil {
				// Keep the fixed poll: the next attempt retries the status write too.
				ctrl.LoggerFrom(ctx).Error(statusErr, "Failed to record the headless Service conflict in status",
					"roleInstanceSet", klog.KObj(set))
			}
			return reconcile.Result{RequeueAfter: headlessServiceConflictRequeueAfter}, nil
		}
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

const (
	invalidCommittedOrdinalsReason = "InvalidCommittedOrdinals"
	headlessServiceConflictReason  = "HeadlessServiceConflict"
)

// headlessServiceConflictRequeueAfter is how often a set whose headless Service
// name is taken by a Service it does not control checks whether the conflict
// has cleared.
const headlessServiceConflictRequeueAfter = 10 * time.Second

// reconcileHeadlessService creates the set's headless Service and keeps it
// controlled by the set. A same-name Service owned by something else is
// reported with a warning event when the conflict starts or changes, and Reconcile
// retries it every headlessServiceConflictRequeueAfter; it is never modified.
func (r *RoleInstanceSetReconciler) reconcileHeadlessService(ctx context.Context, set *v1alpha2.RoleInstanceSet) error {
	key := client.ObjectKeyFromObject(set)
	if set.DeletionTimestamp != nil {
		r.headlessServiceConflicts.Delete(key)
		return nil
	}
	err := reconciler.ReconcileRoleInstanceSetHeadlessService(ctx, r.client, r.apiReader, set)
	switch {
	case stderrors.Is(err, reconciler.ErrHeadlessServiceConflict):
		current := headlessServiceConflict{uid: set.UID, message: err.Error()}
		if last, seen := r.headlessServiceConflicts.Swap(key, current); !seen || last != current {
			r.recorder.Event(set, corev1.EventTypeWarning, headlessServiceConflictReason, err.Error())
		}
	case err == nil:
		r.headlessServiceConflicts.Delete(key)
	}
	return err
}

// reportHeadlessServiceConflict records a headless Service conflict as the set's
// Progressing blocker, the way validateCommittedMembership records an invalid
// committed membership: the conflict stops the reconcile before the pattern
// reconcilers write status, so without it the set status would not say why the
// role is not progressing. The pattern reconcilers replace the condition once the
// conflict clears. The status is written only when the recorded blocker changes.
func (r *RoleInstanceSetReconciler) reportHeadlessServiceConflict(ctx context.Context, set *v1alpha2.RoleInstanceSet, cause error) error {
	blocker := v1alpha2.RoleInstanceSetCondition{
		Type: v1alpha2.RoleInstanceSetProgressing, Status: corev1.ConditionTrue,
		Reason: constants.ProgressingReasonUnclassifiedBlocker, Message: cause.Error(),
		ObservedGeneration: set.Generation, LastTransitionTime: metav1.Now(),
	}
	updated := set.DeepCopy()
	conditions := updated.Status.Conditions[:0]
	for _, condition := range updated.Status.Conditions {
		if condition.Type != v1alpha2.RoleInstanceSetProgressing {
			conditions = append(conditions, condition)
			continue
		}
		if condition.Status == blocker.Status && condition.Reason == blocker.Reason &&
			condition.Message == blocker.Message && condition.ObservedGeneration == blocker.ObservedGeneration &&
			set.Status.ObservedGeneration == set.Generation {
			return nil
		}
		if condition.Status == corev1.ConditionTrue {
			// lastTransitionTime changes only when the condition status changes.
			blocker.LastTransitionTime = condition.LastTransitionTime
		}
	}
	updated.Status.Conditions = append(conditions, blocker)
	updated.Status.ObservedGeneration = set.Generation
	roleinstanceset.SetDegradedObservationIncomplete(set, &updated.Status,
		"cannot observe instances while the headless Service name is taken")
	// An update rather than a merge patch: a set blocked from its first reconcile has
	// no status yet, and its required replica counters must be written with it. The
	// resourceVersion keeps the write optimistic.
	return r.client.Status().Update(ctx, updated)
}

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
		klog.InfoS("Deleting stale RoleInstance from different pattern", "instanceSet", klog.KObj(set), "instance", klog.KObj(instance), "currentPattern", pattern)
		if err := r.client.Delete(ctx, instance); err != nil && !errors.IsNotFound(err) {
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
		Owns(&v1alpha2.RoleInstance{}).
		Owns(&corev1.Service{}).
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
// labels, annotations, finalizers, and deletion timestamp untouched: only the
// controller-written status can have changed.
func onlyStatusChanged(oldSet, newSet *v1alpha2.RoleInstanceSet) bool {
	return oldSet.Generation == newSet.Generation &&
		equality.Semantic.DeepEqual(oldSet.Spec, newSet.Spec) &&
		equality.Semantic.DeepEqual(oldSet.Labels, newSet.Labels) &&
		equality.Semantic.DeepEqual(oldSet.Annotations, newSet.Annotations) &&
		slices.Equal(oldSet.Finalizers, newSet.Finalizers) &&
		equality.Semantic.DeepEqual(oldSet.DeletionTimestamp, newSet.DeletionTimestamp)
}
