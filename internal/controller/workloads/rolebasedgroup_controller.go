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

package workloads

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	coreapplyv1 "k8s.io/client-go/applyconfigurations/core/v1"
	metaapplyv1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/csaupgrade"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	"sigs.k8s.io/rbgs/api/workloads/ordinals"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	applyconfiguration "sigs.k8s.io/rbgs/client-go/applyconfiguration/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/coordination/coordinationscaling"
	"sigs.k8s.io/rbgs/pkg/dependency"
	"sigs.k8s.io/rbgs/pkg/discovery"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	instancesync "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/sync"
	setprogressing "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
	"sigs.k8s.io/rbgs/pkg/scale"
	"sigs.k8s.io/rbgs/pkg/scheduler"
	gangcommon "sigs.k8s.io/rbgs/pkg/scheduler/common"
	"sigs.k8s.io/rbgs/pkg/utils"
	utilclient "sigs.k8s.io/rbgs/pkg/utils/client"
	schev1alpha1 "sigs.k8s.io/scheduler-plugins/apis/scheduling/v1alpha1"
	"sigs.k8s.io/yaml"
	volcanoschedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
)

// incompatibleGangConfigRequeue is how often a RoleBasedGroup whose gang
// configuration cannot be satisfied is re-examined. CR edits already re-enqueue
// through the watches, so this exists for the changes that do not: a Volcano upgrade
// or a --scheduler-name switch. It is a slow backstop rather than a retry loop.
const incompatibleGangConfigRequeue = 5 * time.Minute

// statusConflictRequeue reports whether a classified status result asks for a requeue. A
// conflict-only status error is not fatal, but it is not nothing either: the value the write
// carries is not persisted, and RBGPredicate ignores status-only changes, so
// nothing retries the write without this requeue.
func statusConflictRequeue(result ctrl.Result) bool {
	return result.Requeue //nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
}

func reconcileStatusError(ctx context.Context, err error) (ctrl.Result, error) {
	if isConflictOnly(err) {
		log.FromContext(ctx).V(1).Info("RBG status apply conflicted with a newer resourceVersion, requeueing")
		return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
	}
	return ctrl.Result{}, err
}

// scalingAdapterLabelBackfillFailureLimit is how many times the scaling adapter
// label patch may fail on one object before a warning event is emitted.
const scalingAdapterLabelBackfillFailureLimit = 3

// scalingAdapterLabelBackfillFailureState counts the failed label patches of one
// RoleBasedGroup. A key is reconciled by one goroutine at a time, so it needs no
// lock of its own.
type scalingAdapterLabelBackfillFailureState struct {
	uid        types.UID
	generation int64
	attempts   int
	warned     bool
}

// readyReasonInvalidExcludedOrdinals is the Ready-specific reason published by
// updateRBGStatus when bypassed excluded-ordinal input is invalid.
const readyReasonInvalidExcludedOrdinals = "InvalidExcludedOrdinals"

// errInvalidRoleSpec marks local role-spec validation failures (dependency
// cycles, invalid excluded ordinals) discovered by the controller when the
// admission webhook was bypassed. KEP-502 reports them through the
// configuration family, not as unclassifiable API-operation errors.
var errInvalidRoleSpec = stderrors.New("invalid role spec")

// errInvalidDiscoverySpec marks persisted discovery configuration that the
// controller cannot safely publish. Like errInvalidRoleSpec, it belongs to the
// KEP-502 configuration family rather than the unclassifiable API-operation
// family.
var errInvalidDiscoverySpec = stderrors.New("invalid discovery spec")

// errOversizedDiscoveryConfig marks a rollback whose legacy enumeration cannot
// fit the API limit. It is the only discovery failure for which reconciliation
// may continue after roles: an existing, correctly owned ConfigMap remains
// mounted while membership is reduced.
var errOversizedDiscoveryConfig = stderrors.New("oversized discovery config")

var (
	runtimeController *builder.TypedBuilder[reconcile.Request]
	watchedWorkload   sync.Map
)

func init() {
	watchedWorkload = sync.Map{}
}

// RoleBasedGroupReconciler reconciles a RoleBasedGroup object
type RoleBasedGroupReconciler struct {
	client             client.Client
	apiReader          client.Reader
	scheme             *runtime.Scheme
	recorder           record.EventRecorder
	workloadReconciler map[string]reconciler.WorkloadReconciler
	reconcilerMu       sync.RWMutex
	gangScheduler      scheduler.GangScheduler
	// NodeBindings is the in-place scheduling binding store, shared with
	// the RoleInstance reconciler. Injected at wire-up time so both consumers
	// operate on the same instance.
	NodeBindings *instancesync.NodeBindingStore
	// revisionEqualityCache caches semantic revision equality results to avoid
	// expensive ApplyRevision + getRBGPatch reconstruction on every reconcile.
	revisionEqualityCache             *lru.Cache
	warnedScalingAdapterLabelBackfill sync.Map
	// scalingAdapterLabelBackfillFailures holds *scalingAdapterLabelBackfillFailureState
	// per object while its label patch keeps failing.
	scalingAdapterLabelBackfillFailures sync.Map
	// coordinationWarnings records the last FailedCalculateRollingUpdate emitted for each RBG,
	// keyed by the object's namespaced name. A policy that stays invalid would otherwise warn
	// on every reconcile, because the error is swallowed and the reconcile succeeds; the entry
	// is dropped as soon as the coordination calculates cleanly again, so it only ever holds
	// the RBGs that are broken right now.
	coordinationWarnings sync.Map
}

func NewRoleBasedGroupReconciler(mgr ctrl.Manager, schedulerName scheduler.SchedulerPluginType, schedulerProfileName string, bindings *instancesync.NodeBindingStore) (*RoleBasedGroupReconciler, error) {
	c := utilclient.NewClientWithUserAgent(mgr, "rolebasedgroup")
	gangScheduler, err := scheduler.NewGangScheduler(schedulerName, c, schedulerProfileName)
	if err != nil {
		return nil, err
	}
	return &RoleBasedGroupReconciler{
		client:                c,
		apiReader:             mgr.GetAPIReader(),
		scheme:                mgr.GetScheme(),
		recorder:              mgr.GetEventRecorderFor("RoleBasedGroup"),
		workloadReconciler:    make(map[string]reconciler.WorkloadReconciler),
		NodeBindings:          bindings,
		revisionEqualityCache: lru.New(utils.MaxRevisionEqualityCacheEntries),
		gangScheduler:         gangScheduler,
	}, nil
}

// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=rolebasedgroups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=rolebasedgroups/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=rolebasedgroups/finalizers,verbs=update
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=coordinatedpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=clusterengineruntimeprofiles,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=clusterengineruntimeprofiles/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=rolebasedgroupscalingadapters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=rolebasedgroupscalingadapters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;get;list;patch;update;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=controllerrevisions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch
// +kubebuilder:rbac:groups=scheduling.x-k8s.io,resources=podgroups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=scheduling.volcano.sh,resources=podgroups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

func (r *RoleBasedGroupReconciler) reconcileScalingAdapterLabel(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) error {
	key := client.ObjectKeyFromObject(rbg)
	enabled := rbg.HasEnabledScalingAdapter()
	value, present := rbg.Labels[constants.HasScalingAdapterLabelKey]
	if present == enabled && (!enabled || value == constants.HasScalingAdapterLabelValue) {
		r.forgetScalingAdapterLabelBackfill(key)
		return nil
	}
	candidate := rbg.DeepCopy()
	workloadsv1alpha2.SetHasScalingAdapterLabel(candidate)
	if metadataBackfillWouldChangeSpec(ctx, rbg) {
		if previous, warned := r.warnedScalingAdapterLabelBackfill.Swap(key, rbg.UID); !warned || previous != rbg.UID {
			if r.recorder != nil {
				r.recorder.Event(rbg, corev1.EventTypeWarning, "ScalingAdapterLabelBackfillSkipped",
					"scaling adapter label repair skipped because the mutating webhook would normalize the stored spec; the label stays missing or stale, so label-filtered discovery can miss or wrongly select this object; explicitly migrate the spec before enabling label-filtered discovery")
			}
		}
		r.scalingAdapterLabelBackfillFailures.Delete(key)
		return nil
	}
	if err := r.client.Patch(ctx, candidate, client.MergeFromWithOptions(rbg, client.MergeFromWithOptimisticLock{})); err != nil {
		if !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			r.warnScalingAdapterLabelBackfillFailure(rbg, err)
		}
		return fmt.Errorf("repair scaling adapter label: %w", err)
	}
	*rbg = *candidate
	r.forgetScalingAdapterLabelBackfill(key)
	return nil
}

func (r *RoleBasedGroupReconciler) forgetScalingAdapterLabelBackfill(key types.NamespacedName) {
	r.warnedScalingAdapterLabelBackfill.Delete(key)
	r.scalingAdapterLabelBackfillFailures.Delete(key)
}

// warnScalingAdapterLabelBackfillFailure emits one warning per object and
// failure streak, once the patch has failed scalingAdapterLabelBackfillFailureLimit
// times. Conflicts are not failures: the conflict requeues the object and the
// patch is retried on the next reconcile. A spec edit starts a new streak.
func (r *RoleBasedGroupReconciler) warnScalingAdapterLabelBackfillFailure(
	rbg *workloadsv1alpha2.RoleBasedGroup, err error,
) {
	key := client.ObjectKeyFromObject(rbg)
	value, _ := r.scalingAdapterLabelBackfillFailures.LoadOrStore(key, &scalingAdapterLabelBackfillFailureState{})
	state := value.(*scalingAdapterLabelBackfillFailureState)
	if state.uid != rbg.UID || state.generation != rbg.Generation {
		*state = scalingAdapterLabelBackfillFailureState{uid: rbg.UID, generation: rbg.Generation}
	}
	state.attempts++
	if state.attempts < scalingAdapterLabelBackfillFailureLimit || state.warned {
		return
	}
	state.warned = true
	if r.recorder != nil {
		r.recorder.Event(rbg, corev1.EventTypeWarning, "ScalingAdapterLabelBackfillFailed",
			fmt.Sprintf("the scaling adapter label repair failed %d times: %v; the object stays unlabeled or stale and label-filtered discovery misses it while workload reconciliation continues; retries continue", state.attempts, err))
	}
}

func (r *RoleBasedGroupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reconcileErr error) {
	logger := log.FromContext(ctx)

	// Fetch the RoleBasedGroup instance
	rbg := &workloadsv1alpha2.RoleBasedGroup{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: req.Name, Namespace: req.Namespace}, rbg); err != nil {
		if apierrors.IsNotFound(err) {
			r.forgetScalingAdapterLabelBackfill(req.NamespacedName)
			// Object not found, might be deleted after reconcile request.
			logger.Info("RoleBasedGroup resource not found. Ignoring since object must be deleted",
				"name", req.Name,
				"namespace", req.Namespace)
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		logger.Error(err, "Failed to get RoleBasedGroup",
			"name", req.Name,
			"namespace", req.Namespace)
		return ctrl.Result{}, err
	}
	if !rbg.DeletionTimestamp.IsZero() {
		r.forgetScalingAdapterLabelBackfill(req.NamespacedName)
		return ctrl.Result{}, nil
	}

	logger = logger.WithValues("rbg", klog.KObj(rbg))
	ctx = ctrl.LoggerInto(ctx, logger)
	logger.Info("Start reconciling")
	start := time.Now()
	defer func() {
		logger.Info("Finished reconciling", "duration", time.Since(start))
	}()

	// Patch before in-memory replica overrides. Other errors do not gate workloads.
	// A conflict means the object changed since it was read, so this reconcile is
	// requeued instead of continuing with a stale spec.
	labelErr := r.reconcileScalingAdapterLabel(ctx, rbg)
	switch {
	case apierrors.IsConflict(labelErr):
		logger.V(1).Info("Scaling adapter label patch conflicted with a newer resourceVersion, requeueing")
		return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
	case apierrors.IsNotFound(labelErr):
		return ctrl.Result{}, client.IgnoreNotFound(labelErr)
	}

	result, reconcileErr = r.reconcile(ctx, rbg)
	if labelErr == nil {
		return result, reconcileErr
	}
	// Returning the label error would drop a workload requeue delay and put the object
	// on the error backoff instead, so it is reported only when the workload schedules
	// no retry. A workload Requeue already uses that backoff.
	if reconcileErr != nil || (result.RequeueAfter == 0 && !result.Requeue) { //nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
		reconcileErr = stderrors.Join(reconcileErr, labelErr)
		return result, reconcileErr
	}
	logger.Error(labelErr, "Scaling adapter label patch failed; it is retried with the workload requeue",
		"requeueAfter", result.RequeueAfter)
	return result, nil
}

func (r *RoleBasedGroupReconciler) reconcile(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) (ctrl.Result, error) {
	if err := r.applyRBGSAReplicasOverride(ctx, rbg); err != nil {
		return ctrl.Result{}, err
	}

	// KEP-502: snapshot the current-generation blocker confirmed at reconcile entry.
	// The normal status path below recomputes the condition from child aggregation,
	// which would otherwise publish an unconfirmed clearing of a controller-owned
	// blocker before the role operations are retried; the snapshot is carried through
	// aggregation and retained when a retry fails with an unclassifiable error.
	entryBlockers := newRBGEntryBlockers(rbg)

	// Step 0: Pre-check validations. Per KEP-502, preflight failures must not skip the
	// generation write: record observedGeneration together with the configuration-family
	// blocker before returning.
	if err := r.preCheck(ctx, rbg); err != nil {
		statusErr := r.reportRBGProgressingBlocker(ctx, rbg, entryBlockers, constants.ProgressingReasonInvalidSpec, err.Error())
		// Leave roles untouched — the spec is invalid — but still free the
		// resources of roles already removed from the spec, mirroring
		// handleIncompatibleGangConfig. A frozen invalid object must not strand
		// RoleInstanceSets owned by deleted roles.
		if cleanupErr := r.cleanup(ctx, rbg); cleanupErr != nil {
			err = stderrors.Join(err, cleanupErr)
		}
		return ctrl.Result{}, stderrors.Join(err, statusErr)
	}

	// Step 1: Process revisions
	expectedRolesRevisionHash, err := r.handleRevisions(ctx, rbg)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Step 2: Reconcile the discovery ConfigMap.
	// This must happen before reconcileRoles to ensure ConfigMap exists before workloads are created.
	discoveryConfigErr := r.reconcileDiscoveryConfigMap(ctx, rbg)
	if discoveryConfigErr != nil {
		r.recorder.Event(rbg, corev1.EventTypeWarning, FailedReconcileDiscoveryConfigMap, discoveryConfigErr.Error())
		// Only the recoverable size-limit case may continue: the old, correctly
		// owned ConfigMap remains mounted while reconciliation reduces membership.
		// Every other failure leaves the volume missing, foreign, or unsafe to
		// render stateful roles against.
		if !stderrors.Is(discoveryConfigErr, errOversizedDiscoveryConfig) ||
			!r.isRecoverableDiscoveryRollback(ctx, rbg) {
			reason := setprogressing.ClassifySetOperationError(discoveryConfigErr)
			if stderrors.Is(discoveryConfigErr, errInvalidDiscoverySpec) ||
				stderrors.Is(discoveryConfigErr, errOversizedDiscoveryConfig) {
				reason = constants.ProgressingReasonInvalidSpec
			}
			if !isConflictOnly(discoveryConfigErr) {
				statusErr := r.reportRBGProgressingBlocker(
					ctx, rbg, entryBlockers, reason, discoveryConfigErr.Error(),
				)
				return ctrl.Result{}, stderrors.Join(discoveryConfigErr, statusErr)
			}
			return ctrl.Result{}, discoveryConfigErr
		}
	}

	// Step 3: Construct role statuses and the independent rollout completion barrier.
	roleStatuses, err := r.constructAndUpdateRoleStatuses(ctx, rbg, expectedRolesRevisionHash, entryBlockers)
	if err != nil {
		return reconcileStatusError(ctx, err)
	}

	// Step 4: Calculate coordination strategies for scaling and rolling update
	// Coordination configuration is now fetched from CoordinatedPolicy CR with the same name/namespace.
	// The gang strategy is resolved first: raising the scaling targets to the gang minimum
	// has to happen before the rolling update strategies are computed, because a role is
	// rendered with its scaling target rather than its spec replicas.
	ctx, gangStrategy, gangErr := gangcommon.ResolveGangStrategy(ctx, r.client, rbg)
	plan, err := r.handleCoordinationStrategies(ctx, rbg, roleStatuses, gangStrategy)
	if err != nil {
		return ctrl.Result{}, err
	}
	scalingTargets, rollingUpdateStrategies := plan.scalingTargets, plan.strategies

	// Step 6: Reconcile PodGroup for gang scheduling.
	if gangErr == nil {
		gangErr = r.reconcilePodGroup(ctx, rbg, gangStrategy)
	}
	// The two gang-failure returns below leave before Step 7, so each joins the carried status
	// error into its own: the aggregate write must not be dropped just because the reconcile
	// stopped early, and the joined error still requeues.
	if gangErr != nil && !gangcommon.IsIncompatibleGangConfig(gangErr) {
		r.recorder.Event(rbg, corev1.EventTypeWarning, FailedReconcilePodGroup, gangErr.Error())
		return ctrl.Result{}, stderrors.Join(gangErr, plan.statusErr)
	}
	if err := r.setGangConfiguredCondition(ctx, rbg, gangStrategy, gangErr); err != nil {
		return reconcileStatusError(ctx, err)
	}
	if gangErr != nil {
		result, incompatibleErr := r.handleIncompatibleGangConfig(ctx, rbg, entryBlockers, gangErr)
		return preferCoordinationRetry(result, plan.requeue), stderrors.Join(incompatibleErr, plan.statusErr)
	}

	if raised := raiseScalingTargetsToGangMinimum(scalingTargets, rbg, gangStrategy); len(raised) > 0 {
		log.FromContext(ctx).V(1).Info("Raised coordinated scaling targets to the gang minimum", "roles", raised)
	}

	// Step 7: Reconcile roles. Even a failed role must not prevent cleanup of
	// workloads removed from the spec.
	// KEP-531: render outcomes are warning events only, never conditions
	// (a status condition is future work); the resolver and the render
	// passes emit their events at the failure site, so the error simply
	// fails the reconcile.
	roleErr := r.reconcileRoles(ctx, rbg, expectedRolesRevisionHash, scalingTargets, rollingUpdateStrategies)
	// KEP-502: report operation failures as blockers without counting conflicts.
	// A coordination status write that failed is reported here rather than from Step 4, so an
	// informational field cannot stop role rendering, gang scheduling or cleanup. finishReconcile
	// joins it the way it joins Step 3's status error.
	statusErr := stderrors.Join(plan.statusErr, r.reportRoleReconcileOutcome(
		ctx, rbg, stderrors.Join(roleErr, discoveryConfigErr),
		roleStatuses, expectedRolesRevisionHash, entryBlockers,
	))

	// Step 8: Cleanup orphaned resources.
	operationErr := stderrors.Join(roleErr, r.cleanup(ctx, rbg), discoveryConfigErr)
	return r.finishReconcile(ctx, rbg, expectedRolesRevisionHash, operationErr, statusErr, plan.requeue)
}

// preferCoordinationRetry prevents the delayed gang retry from masking a status
// conflict's workqueue retry: controller-runtime gives RequeueAfter precedence.
func preferCoordinationRetry(gangResult ctrl.Result, statusConflict bool) ctrl.Result {
	if statusConflict {
		return ctrl.Result{Requeue: true} //nolint:staticcheck // Use the workqueue's backoff.
	}
	return gangResult
}

func (r *RoleBasedGroupReconciler) handleIncompatibleGangConfig(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, entryBlockers *rbgEntryBlockers, cause error) (ctrl.Result, error) {
	statusErr := r.reportRBGProgressingBlocker(ctx, rbg, entryBlockers, classifyGangIncompatibility(cause), cause.Error())
	// Leave roles untouched without gang protection, but still free resources
	// removed from the spec.
	if err := r.cleanup(ctx, rbg); err != nil {
		return ctrl.Result{}, stderrors.Join(err, statusErr)
	}
	if statusErr != nil {
		return reconcileStatusError(ctx, statusErr)
	}
	return ctrl.Result{RequeueAfter: incompatibleGangConfigRequeue}, nil
}

func (r *RoleBasedGroupReconciler) finishReconcile(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	expectedRolesRevisionHash map[string]string,
	operationErr, statusErr error,
	requeue bool,
) (ctrl.Result, error) {
	if operationErr != nil {
		return ctrl.Result{}, stderrors.Join(operationErr, statusErr)
	}
	if statusErr != nil {
		return reconcileStatusError(ctx, statusErr)
	}
	if err := r.finalizeRolloutStatus(ctx, rbg, expectedRolesRevisionHash); err != nil {
		return reconcileStatusError(ctx, err)
	}

	r.recorder.Event(rbg, corev1.EventTypeNormal, Succeed, "ReconcileSucceed")
	// RoleInstance children can finish without changing their parent's aggregate
	// counts. Recheck the barrier even when no workload status event is emitted.
	request := rbg.Annotations[constants.RolloutRequestAnnotationKey]
	if request != "" && request != rbg.Status.ObservedRolloutRequest {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	if requeue {
		// A coordination status write conflicted earlier in this pass, so the value it carries is
		// not persisted yet, and nothing else enqueues a status-only change.
		return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // RequeueAfter resets the workqueue's backoff.
	}
	return ctrl.Result{}, nil
}

func (r *RoleBasedGroupReconciler) reportRoleReconcileOutcome(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleErr error,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	expectedRolesRevisionHash map[string]string,
	entryBlockers *rbgEntryBlockers,
) error {
	roleFailures := withoutConflicts(roleErr)
	if len(roleFailures) == 0 {
		if (entryBlockers.own == nil && entryBlockers.child == nil) || roleErr != nil {
			return nil
		}
		// The previously blocked role operation succeeded: finalize the condition
		// from a fresh observation without the carried entry blocker, so the
		// confirmed family is cleared by the successful retry instead of persisting.
		// A conflict-only failure is not success: the optimistic-lock retry has
		// not observed the operation outcome, so the entry blocker is retained.
		return r.finalizeRBGProgressingCondition(ctx, rbg, roleStatuses, expectedRolesRevisionHash, entryBlockers)
	}

	roleFailure := stderrors.Join(roleFailures...)
	reason := setprogressing.ClassifySetOperationError(roleFailure)
	if stderrors.Is(roleErr, errInvalidRoleSpec) ||
		stderrors.Is(roleErr, errInvalidDiscoverySpec) ||
		stderrors.Is(roleErr, errOversizedDiscoveryConfig) {
		reason = constants.ProgressingReasonInvalidSpec
	}
	return r.reportRBGProgressingBlocker(ctx, rbg, entryBlockers, reason, roleFailure.Error())
}

func isConflictOnly(err error) bool {
	return err != nil && len(withoutConflicts(err)) == 0
}

// withoutConflicts flattens a joined or aggregated role-reconcile error and
// drops every optimistic-lock conflict constituent. Conflicts are transient
// retries rather than KEP-502 blockers, and one role's conflict must not hide
// another role's quota, permission, or admission failure.
func withoutConflicts(err error) []error {
	var failures []error
	for _, single := range flattenJoinedErrors(err) {
		if !apierrors.IsConflict(single) {
			failures = append(failures, single)
		}
	}
	return failures
}

// flattenJoinedErrors expands joins and Kubernetes aggregates, including wrapped
// ones, while keeping the context of single errors.
func flattenJoinedErrors(err error) []error {
	if err == nil {
		return nil
	}
	for current := err; current != nil; current = stderrors.Unwrap(current) {
		var children []error
		switch aggregate := current.(type) {
		case interface{ Errors() []error }:
			children = aggregate.Errors()
		case interface{ Unwrap() []error }:
			children = aggregate.Unwrap()
		default:
			continue
		}
		out := make([]error, 0, len(children))
		for _, single := range children {
			out = append(out, flattenJoinedErrors(single)...)
		}
		if len(out) > 0 {
			return out
		}
	}
	return []error{err}
}

func (r *RoleBasedGroupReconciler) handleRevisions(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) (map[string]string, error) {
	logger := log.FromContext(ctx)

	currentRevision, err := r.getCurrentRevision(ctx, rbg)
	if err != nil {
		logger.Error(err, "Failed get or create revision")
		return nil, err
	}

	expectedRevision, err := utils.NewRevision(ctx, r.client, rbg, currentRevision)
	if err != nil {
		return nil, err
	}

	if !utils.EqualRevision(currentRevision, expectedRevision) {
		// If raw bytes differ but the revision is semantically equivalent, avoid
		// triggering a spurious revision creation. This handles serialization drift
		// across client-go versions (e.g., "creationTimestamp": null vs omitted).
		if utils.SetMatchesRevision(rbg, expectedRevision, currentRevision, r.revisionEqualityCache) {
			logger.V(4).Info("Revision bytes differ but are semantically equal, skipping creation")
			// Keep using the persisted revision so downstream role hashes stay
			// stable across serializer-only changes.
			expectedRevision = currentRevision
		} else {
			logger.Info("Current revision need to be updated")
			if err := r.client.Create(ctx, expectedRevision); err != nil {
				logger.Error(err, fmt.Sprintf("Failed to create revision %v", expectedRevision))
				r.recorder.Event(rbg, corev1.EventTypeWarning, FailedCreateRevision, "Failed create revision for RoleBasedGroup")
				return nil, err
			} else {
				logger.Info(fmt.Sprintf("Create revision [%s] successfully", expectedRevision.Name))
				r.recorder.Event(rbg, corev1.EventTypeNormal, SucceedCreateRevision, "Successful create revision for RoleBasedGroup")
			}
		}
	}

	expectedRolesRevisionHash, err := utils.GetRolesRevisionHash(expectedRevision)
	if err != nil {
		logger.Error(err, "Failed to get roles revision hash")
		return nil, err
	}
	utils.AddGroupAnnotationsToRoleHashes(rbg, expectedRolesRevisionHash)

	return expectedRolesRevisionHash, nil
}

// recordPreCheckEventf emits a workload-declaration preCheck warning only on
// the first failure for a given generation. A permanently invalid object
// returns an error from every reconcile, so an ungated event would repeat the
// same warning on each retry. The gate keys on the generation, matching the
// edge-triggered InvalidExcludedOrdinals event: a repair or a new generation
// re-enqueues the object and emits again. The other preCheck branches still
// emit their events directly; routing them through this gate is tracked in
// issue #716.
func (r *RoleBasedGroupReconciler) recordPreCheckEventf(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	reason string, message string,
) {
	previous := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupProgressing))
	if previous != nil &&
		previous.Status == metav1.ConditionTrue &&
		previous.Reason == constants.ProgressingReasonInvalidSpec &&
		previous.ObservedGeneration == rbg.Generation {
		return
	}
	r.recorder.Event(rbg, corev1.EventTypeWarning, reason, message)
}

func (r *RoleBasedGroupReconciler) preCheck(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) error {
	logger := log.FromContext(ctx)

	// Validate that group-gang-scheduling and role-instance-gang-scheduling are not both set
	// on the RBG metadata.annotations, as they are mutually exclusive at the RBG level.
	if rbg.Annotations[constants.GangSchedulingAnnotationKey] == "true" &&
		rbg.Annotations[constants.RoleInstanceGangSchedulingAnnotationKey] == "true" {
		err := fmt.Errorf(
			"annotations %q and %q cannot be set simultaneously on the same RoleBasedGroup; "+
				"use %q for group-level gang scheduling, or set %q per role via role.Annotations",
			constants.GangSchedulingAnnotationKey,
			constants.RoleInstanceGangSchedulingAnnotationKey,
			constants.GangSchedulingAnnotationKey,
			constants.RoleInstanceGangSchedulingAnnotationKey,
		)
		r.recorder.Event(rbg, corev1.EventTypeWarning, InvalidGangSchedulingAnnotations, err.Error())
		return err
	}

	// Validate RoleTemplates
	if err := workloadsv1alpha2.ValidateRoleTemplates(rbg); err != nil {
		r.recorder.Event(rbg, corev1.EventTypeWarning, InvalidRoleTemplates, err.Error())
		return errors.Wrap(err, "invalid role templates")
	}

	// Validate template references in roles
	if err := workloadsv1alpha2.ValidateRoleTemplateReferences(rbg); err != nil {
		r.recorder.Event(rbg, corev1.EventTypeWarning, InvalidTemplateRef, err.Error())
		return errors.Wrap(err, "invalid template references")
	}

	// Validate role workload declarations
	var errs []error
	for _, role := range rbg.Spec.Roles {
		roleCtx := log.IntoContext(ctx, logger.WithValues("role", role.Name))
		workloadReconciler, err := r.getOrCreateWorkloadReconciler(roleCtx, role.GetWorkloadSpec())
		if err != nil {
			logger.Error(err, "Failed to create workload reconciler")
			r.recordPreCheckEventf(
				rbg, FailedReconcileWorkload,
				fmt.Sprintf("Failed to validate role %s, err: %v", role.Name, err),
			)
			errs = append(errs, fmt.Errorf("role %s: %w", role.Name, err))
			continue
		}

		if err := workloadReconciler.Validate(roleCtx, &role); err != nil {
			logger.Error(err, "Failed to validate role declaration")
			r.recordPreCheckEventf(
				rbg, FailedReconcileWorkload,
				fmt.Sprintf("Failed to validate role %s declaration, err: %v", role.Name, err),
			)
			errs = append(errs, fmt.Errorf("role %s: %w", role.Name, err))
		}
	}

	return errors.Wrap(kerrors.NewAggregate(errs), "invalid role workload declarations")
}

// discoveryConfigKey is the only data key written to the RBG discovery
// ConfigMap.
const discoveryConfigKey = "config.yaml"

// maxDiscoveryConfigMapBytes is the Kubernetes ConfigMap data limit.
const maxDiscoveryConfigMapBytes = 1 << 20

// legacyMemorySafetyFactor is deliberately loose. The pre-Build estimator is a
// memory guard, not an exact size decision; the serialized value is checked
// exactly after Build.
const legacyMemorySafetyFactor int64 = 16

// discoveryConfigValueWithinLimit reports whether the single data entry fits the
// Kubernetes ConfigMap limit. The API server sums the value bytes and does not
// count the key.
func discoveryConfigValueWithinLimit(value []byte) bool {
	return len(value) <= maxDiscoveryConfigMapBytes
}

// isRecoverableDiscoveryRollback reports whether the RBG can continue to
// reconcile roles after an oversized v1alpha1 build. The retained ConfigMap
// must be this RBG's compact v1 snapshot, its non-membership content must still
// match the current spec, and every effective target ordinal set must be a
// subset of the snapshot; otherwise the mounted discovery data would be stale.
func (r *RoleBasedGroupReconciler) isRecoverableDiscoveryRollback(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
) bool {
	reader := client.Reader(r.client)
	if r.apiReader != nil {
		reader = r.apiReader
	}
	cm := &corev1.ConfigMap{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(rbg), cm); err != nil {
		return false
	}
	owner := metav1.GetControllerOf(cm)
	if owner == nil || owner.UID != rbg.GetUID() {
		return false
	}

	var compact discovery.CompactConfig
	if err := yaml.UnmarshalStrict([]byte(cm.Data[discoveryConfigKey]), &compact); err != nil {
		return false
	}
	if compact.APIVersion != string(constants.DiscoveryConfigVersionV1) || compact.Group != rbg.Name {
		return false
	}

	statefulOnly := statefulOnlyDiscoveryRBG(rbg)
	builder := discovery.NewConfigBuilder(r.client, statefulOnly, nil)
	freshData, err := builder.BuildCompact(ctx)
	if err != nil {
		return false
	}
	var fresh discovery.CompactConfig
	if err := yaml.UnmarshalStrict(freshData, &fresh); err != nil {
		return false
	}
	if !compactDiscoveryNonMembershipEqual(compact, fresh) {
		return false
	}

	pacedRoles, gangMinimums, ok := r.discoveryRollbackTargetConstraints(ctx, reader, rbg)
	if !ok {
		return false
	}

	freshRoles := make(map[string]discovery.CompactRole, len(fresh.Roles))
	for _, role := range fresh.Roles {
		freshRoles[role.Name] = role
	}
	retainedRoles := make(map[string]discovery.CompactRole, len(compact.Roles))
	for _, role := range compact.Roles {
		retainedRoles[role.Name] = role
	}
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		if !workloadsv1alpha2.IsStatefulRole(role) {
			continue
		}
		if _, ok := freshRoles[role.Name]; !ok {
			return false
		}
		retained, ok := retainedRoles[role.Name]
		if !ok {
			return false
		}

		targetReplicas := int(ptr.Deref(role.Replicas, 1))
		if !compactMembershipSubset(targetReplicas, role.Annotations[constants.ExcludedOrdinalsAnnotationKey], retained) {
			return false
		}
		if minimum, covered := gangMinimums[role.Name]; covered &&
			int(minimum) > targetReplicas &&
			!compactMembershipSubset(int(minimum), role.Annotations[constants.ExcludedOrdinalsAnnotationKey], retained) {
			return false
		}
		if pacedRoles[role.Name] &&
			!committedMembershipSubset(ctx, reader, rbg, role, retained) {
			return false
		}
	}
	return true
}

func statefulOnlyDiscoveryRBG(rbg *workloadsv1alpha2.RoleBasedGroup) *workloadsv1alpha2.RoleBasedGroup {
	statefulOnly := rbg.DeepCopy()
	statefulOnly.Spec.Roles = nil
	for i := range rbg.Spec.Roles {
		role := rbg.Spec.Roles[i]
		if workloadsv1alpha2.IsStatefulRole(&role) {
			statefulOnly.Spec.Roles = append(statefulOnly.Spec.Roles, role)
		}
	}
	return statefulOnly
}

// compactDiscoveryNonMembershipEqual compares everything that determines a
// compact address except membership. Membership is handled separately so a
// verified shrink can continue after an oversized rollback.
func compactDiscoveryNonMembershipEqual(retained, fresh discovery.CompactConfig) bool {
	if retained.APIVersion != fresh.APIVersion || retained.Group != fresh.Group ||
		len(retained.Roles) != len(fresh.Roles) {
		return false
	}

	freshRoles := make(map[string]discovery.CompactRole, len(fresh.Roles))
	for _, role := range fresh.Roles {
		freshRoles[role.Name] = role
	}
	for _, retainedRole := range retained.Roles {
		freshRole, ok := freshRoles[retainedRole.Name]
		if !ok ||
			!maps.Equal(retainedRole.Ports, freshRole.Ports) ||
			!slices.Equal(retainedRole.Components, freshRole.Components) {
			return false
		}
	}
	return true
}

func compactMembershipSubset(replicas int, excluded string, retained discovery.CompactRole) bool {
	desired, err := ordinals.Parse(excluded)
	if err != nil {
		return false
	}
	retainedExcluded, err := ordinals.Parse(retained.ExcludedOrdinals)
	if err != nil {
		return false
	}
	subset, err := ordinals.SelectionSubset(
		replicas, desired,
		retained.Members, retainedExcluded,
	)
	return err == nil && subset
}

func (r *RoleBasedGroupReconciler) discoveryRollbackTargetConstraints(
	ctx context.Context,
	reader client.Reader,
	rbg *workloadsv1alpha2.RoleBasedGroup,
) (pacedRoles map[string]bool, gangMinimums map[string]int32, ok bool) {
	policy := &workloadsv1alpha2.CoordinatedPolicy{}
	err := reader.Get(ctx, client.ObjectKeyFromObject(rbg), policy)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, nil, false
		}
		policy = nil
	}
	if policy != nil {
		pacedRoles = make(map[string]bool)
		for _, rule := range policy.Spec.Policies {
			if rule.Strategy.Scaling == nil {
				continue
			}
			for _, roleName := range rule.Roles {
				pacedRoles[roleName] = true
			}
		}
	}

	_, gangStrategy, err := gangcommon.ResolveGangStrategy(ctx, reader, rbg)
	if err != nil {
		return nil, nil, false
	}
	return pacedRoles, gangcommon.GangMinimumReplicas(rbg, gangStrategy), true
}

func committedMembershipSubset(
	ctx context.Context,
	reader client.Reader,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	retained discovery.CompactRole,
) bool {
	set := &workloadsv1alpha2.RoleInstanceSet{}
	err := reader.Get(ctx, types.NamespacedName{
		Namespace: rbg.Namespace,
		Name:      rbg.GetWorkloadName(role),
	}, set)
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		return false
	}
	owner := metav1.GetControllerOf(set)
	if owner == nil || owner.UID != rbg.GetUID() {
		return false
	}

	replicas := int(ptr.Deref(set.Spec.Replicas, 0))
	skips := set.Annotations[constants.CommittedSkipOrdinalsAnnotationKey]
	return compactMembershipSubset(replicas, skips, retained)
}

func (r *RoleBasedGroupReconciler) reconcileDiscoveryConfigMap(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
) error {
	// Validate even for stateless-only RBGs: admission can be bypassed, and a
	// future or invalid version must fail the reconcile instead of being
	// silently interpreted as v1alpha1.
	version := rbg.GetDiscoveryConfigVersion()
	switch version {
	case "", constants.DiscoveryConfigVersionV1Alpha1, constants.DiscoveryConfigVersionV1:
	default:
		return fmt.Errorf(
			"%w: unsupported %s value %q; supported values are v1alpha1 and v1",
			errInvalidDiscoverySpec, constants.DiscoveryConfigVersionAnnotationKey, version,
		)
	}

	if !rbg.HasStatefulRole() {
		return nil
	}

	builder := discovery.NewConfigBuilder(r.client, statefulOnlyDiscoveryRBG(rbg), nil)

	// Select the content version. Existing objects without the annotation keep
	// v1alpha1. Any value other than v1alpha1 and v1 fails the reconcile instead
	// of silently downgrading content, which also keeps an older controller from
	// rewriting content written by a future version.
	selectedVersion := constants.DiscoveryConfigVersionV1Alpha1
	compact := false
	switch version {
	case "", constants.DiscoveryConfigVersionV1Alpha1:
	case constants.DiscoveryConfigVersionV1:
		selectedVersion = version
		compact = true
	}

	var configData []byte
	var err error
	if compact {
		configData, err = builder.BuildCompact(ctx)
	} else {
		if upperBound, estimateErr := builder.LegacySizeUpperBound(ctx); estimateErr != nil {
			return estimateErr
		} else if upperBound > int64(maxDiscoveryConfigMapBytes)*legacyMemorySafetyFactor {
			return fmt.Errorf(
				"%w: estimated legacy discovery materialization is up to %d bytes, exceeding the %d-byte safety guard",
				errOversizedDiscoveryConfig, upperBound, int64(maxDiscoveryConfigMapBytes)*legacyMemorySafetyFactor,
			)
		}
		configData, err = builder.Build(ctx)
	}
	if err != nil {
		return err
	}
	// A rollback whose enumeration no longer fits in a ConfigMap is rejected
	// before the write, so the current content is retained.
	if !discoveryConfigValueWithinLimit(configData) {
		return fmt.Errorf(
			"%w: discovery ConfigMap value for version %s is %d bytes, exceeding the %d-byte limit; requested version %s",
			errOversizedDiscoveryConfig, selectedVersion, len(configData), maxDiscoveryConfigMapBytes, version,
		)
	}

	return r.applyDiscoveryConfigMap(ctx, rbg, configData)
}

// applyDiscoveryConfigMap writes the discovery data without adopting an
// unrelated object that happens to share the RBG's name. The cached object
// settles the common case without any request. A write re-reads through the
// API reader for the ownership check and applies with that read's
// resourceVersion as a precondition, so a replacement in between fails with a
// conflict instead of being merged into.
func (r *RoleBasedGroupReconciler) applyDiscoveryConfigMap(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	configData []byte,
) error {
	key := client.ObjectKeyFromObject(rbg)
	cached := &corev1.ConfigMap{}
	if err := r.client.Get(ctx, key, cached); err == nil {
		if discoveryConfigMapCurrent(cached, rbg, configData) &&
			hasDiscoveryConfigApplyOwnership(cached) {
			return nil
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}

	reader := client.Reader(r.client)
	if r.apiReader != nil {
		reader = r.apiReader
	}

	existing := &corev1.ConfigMap{}
	err := reader.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		// Unlike an apply, a create fails if someone creates the object in between.
		created := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:            rbg.Name,
				Namespace:       rbg.Namespace,
				Labels:          map[string]string{constants.GroupNameLabelKey: rbg.Name},
				OwnerReferences: []metav1.OwnerReference{discoveryConfigOwnerReference(rbg)},
			},
			Data: map[string]string{
				discoveryConfigKey: string(configData),
			},
		}
		if err := r.client.Create(ctx, created, client.FieldOwner(utils.FieldManager)); err != nil {
			return err
		}
		return upgradeDiscoveryConfigMapOwnership(ctx, r.client, created)
	}
	if err != nil {
		return err
	}

	owner := metav1.GetControllerOf(existing)
	if owner == nil && !isAdoptableDiscoveryConfigMap(existing, rbg) {
		return fmt.Errorf(
			"%w: discovery ConfigMap %s/%s is not controlled by RoleBasedGroup %s and is not an ownerless discovery ConfigMap; refusing to adopt it",
			errInvalidDiscoverySpec, existing.Namespace, existing.Name, rbg.Name,
		)
	}
	if owner != nil && owner.UID != rbg.GetUID() {
		return fmt.Errorf(
			"%w: discovery ConfigMap %s/%s is not controlled by RoleBasedGroup %s; refusing to adopt it",
			errInvalidDiscoverySpec, existing.Namespace, existing.Name, rbg.Name,
		)
	}
	if discoveryConfigMapCurrent(existing, rbg, configData) {
		if !hasDiscoveryConfigApplyOwnership(existing) {
			return upgradeDiscoveryConfigMapOwnership(ctx, r.client, existing)
		}
		// The cache was behind.
		return nil
	}

	cmApplyConfig := coreapplyv1.ConfigMap(rbg.Name, rbg.Namespace).
		WithResourceVersion(existing.ResourceVersion).
		WithLabels(map[string]string{constants.GroupNameLabelKey: rbg.Name}).
		WithData(map[string]string{discoveryConfigKey: string(configData)}).
		WithOwnerReferences(
			metaapplyv1.OwnerReference().
				WithAPIVersion(workloadsv1alpha2.GroupVersion.String()).
				WithKind("RoleBasedGroup").
				WithName(rbg.Name).
				WithUID(rbg.GetUID()).
				WithBlockOwnerDeletion(true).
				WithController(true),
		)
	_, err = utils.ApplyObjectConfiguration(ctx, r.client, cmApplyConfig, utils.ApplySpec)
	return err
}

// discoveryConfigMapCurrent reports whether the ConfigMap is controlled by the
// RBG, carries the label the cache selects on, and already holds the content.
func discoveryConfigMapCurrent(cm *corev1.ConfigMap, rbg *workloadsv1alpha2.RoleBasedGroup, configData []byte) bool {
	owner := metav1.GetControllerOf(cm)
	return owner != nil && owner.UID == rbg.GetUID() &&
		cm.Labels[constants.GroupNameLabelKey] == rbg.Name &&
		cm.Data[discoveryConfigKey] == string(configData)
}

// hasDiscoveryConfigApplyOwnership reports whether the ConfigMap has already
// been migrated to the controller's server-side-apply manager.
func hasDiscoveryConfigApplyOwnership(cm *corev1.ConfigMap) bool {
	for _, field := range cm.ManagedFields {
		if field.Manager == utils.FieldManager &&
			field.Operation == metav1.ManagedFieldsOperationApply {
			return true
		}
	}
	return false
}

// upgradeDiscoveryConfigMapOwnership moves the create's Update ownership to
// Apply, as the RoleInstanceSet reconciler does, so that later applies can
// prune fields they stop sending. The helper's patch guards resourceVersion;
// the UID test keeps a same-name replacement from inheriting the migration.
func upgradeDiscoveryConfigMapOwnership(ctx context.Context, c client.Client, cm *corev1.ConfigMap) error {
	patch, err := csaupgrade.UpgradeManagedFieldsPatch(cm, sets.New(utils.FieldManager), utils.FieldManager)
	if err != nil || patch == nil {
		return err
	}
	var operations []map[string]interface{}
	if err := json.Unmarshal(patch, &operations); err != nil {
		return err
	}
	operations = append([]map[string]interface{}{{
		"op": "test", "path": "/metadata/uid", "value": cm.UID,
	}}, operations...)
	if patch, err = json.Marshal(operations); err != nil {
		return err
	}
	return c.Patch(ctx, cm, client.RawPatch(types.JSONPatchType, patch))
}

// isAdoptableDiscoveryConfigMap recognizes the ownerless ConfigMap left behind
// when an RBG is recreated with the same name. A foreign object is not adopted:
// it must carry only discovery data, parse as one of the supported formats, and
// name the same group.
func isAdoptableDiscoveryConfigMap(existing *corev1.ConfigMap, rbg *workloadsv1alpha2.RoleBasedGroup) bool {
	if len(existing.OwnerReferences) != 0 || len(existing.Data) != 1 || len(existing.BinaryData) != 0 {
		return false
	}
	content, ok := existing.Data[discoveryConfigKey]
	if !ok {
		return false
	}

	var compact discovery.CompactConfig
	if err := yaml.UnmarshalStrict([]byte(content), &compact); err == nil &&
		compact.APIVersion == string(constants.DiscoveryConfigVersionV1) &&
		compact.Group == rbg.Name {
		return true
	}

	var legacy discovery.ClusterConfig
	return yaml.UnmarshalStrict([]byte(content), &legacy) == nil &&
		legacy.Group.Name == rbg.Name
}

func discoveryConfigOwnerReference(rbg *workloadsv1alpha2.RoleBasedGroup) metav1.OwnerReference {
	return *metav1.NewControllerRef(
		rbg, workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"),
	)
}

func (r *RoleBasedGroupReconciler) reconcilePodGroup(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	gangStrategy *gangcommon.GangStrategy,
) error {
	if r.gangScheduler == nil {
		return nil
	}

	return r.gangScheduler.ReconcilePodGroup(ctx, rbg, gangStrategy, runtimeController, &watchedWorkload, r.apiReader)
}

func (r *RoleBasedGroupReconciler) reconcileRoles(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	expectedRolesRevisionHash map[string]string,
	scalingTargets map[string]int32,
	rollingUpdateStrategies map[string]workloadsv1alpha2.RollingUpdate,
) error {
	// Process roles in dependency order
	dependencyManager := dependency.NewDefaultDependencyManager(r.scheme, r.client)
	sortedRoles, err := dependencyManager.SortRoles(ctx, rbg)
	if err != nil {
		r.recorder.Event(rbg, corev1.EventTypeWarning, InvalidRoleDependency, err.Error())
		return fmt.Errorf("%w: %w", errInvalidRoleSpec, err)
	}

	// Invalid exclusion input freezes only that role. Keep processing other
	// dependency layers; admission still rejects invalid objects as a whole.
	// errInvalidRoleSpec marks these local spec validation failures so the
	// role-reconcile error is reported as the configuration family instead of an
	// unclassifiable API error.
	var invalidRolesErr error
	for _, roleList := range sortedRoles {
		var errs error

		for _, role := range roleList {
			if err := workloadsv1alpha2.ValidateRoleExcludedOrdinals(rbg, role); err != nil {
				invalidRolesErr = stderrors.Join(invalidRolesErr, fmt.Errorf("%w: %w", errInvalidRoleSpec, err))
				continue
			}
			logger := log.FromContext(ctx)
			roleCtx := log.IntoContext(ctx, logger.WithValues("role", role.Name))

			// Check dependencies first
			ready, err := dependencyManager.CheckDependencyReady(roleCtx, rbg, role)
			if err != nil {
				r.recorder.Event(rbg, corev1.EventTypeWarning, FailedCheckRoleDependency, err.Error())
				return err
			}
			if !ready {
				err := fmt.Errorf("dependencies not met for role '%s'", role.Name)
				r.recorder.Event(rbg, corev1.EventTypeWarning, DependencyNotMet, err.Error())
				return err
			}

			if err := r.reconcileSingleRole(roleCtx, rbg, role, expectedRolesRevisionHash, scalingTargets, rollingUpdateStrategies); err != nil {
				errs = stderrors.Join(errs, err)
				continue
			}
		}

		if errs != nil {
			return errs
		}
	}

	return invalidRolesErr
}

func (r *RoleBasedGroupReconciler) reconcileSingleRole(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	expectedRolesRevisionHash map[string]string,
	scalingTargets map[string]int32,
	rollingUpdateStrategies map[string]workloadsv1alpha2.RollingUpdate,
) error {
	logger := log.FromContext(ctx)

	// Get or create workload reconciler
	reconciler, err := r.getOrCreateWorkloadReconciler(ctx, role.GetWorkloadSpec())
	if err != nil {
		logger.Error(err, "Failed to get workload reconciler")
		r.recorder.Eventf(
			rbg, corev1.EventTypeWarning, FailedReconcileWorkload,
			"Failed to reconcile role %s, err: %v", role.Name, err,
		)
		return err
	}

	// Get rolling update strategy
	var rollingUpdateStrategy *workloadsv1alpha2.RollingUpdate
	if rollout, ok := rollingUpdateStrategies[role.Name]; ok {
		rollingUpdateStrategy = &rollout
	}

	// Apply coordination scaling target replicas if available
	roleToReconcile := role
	if targetReplicas, ok := scalingTargets[role.Name]; ok {
		// Always apply the target replicas from coordination scaling
		// This handles both scale-up scenarios
		roleToReconcile = role.DeepCopy()
		roleToReconcile.Replicas = ptr.To(targetReplicas)
		if role.Replicas != nil && targetReplicas != *role.Replicas {
			logger.Info("Applying coordination scaling", "role", role.Name, "original", *role.Replicas, "target", targetReplicas)
		}
	}

	// Reconcile workload
	if err := reconciler.Reconciler(ctx, rbg, roleToReconcile, rollingUpdateStrategy, expectedRolesRevisionHash[role.Name]); err != nil {
		logger.Error(err, "Failed to reconcile workload")
		r.recorder.Eventf(
			rbg, corev1.EventTypeWarning, FailedReconcileWorkload,
			"Failed to reconcile role %s: %v", role.Name, err,
		)
		return err
	}

	// Reconcile scaling adapter
	if err := r.ReconcileScalingAdapter(ctx, rbg, role); err != nil {
		logger.Error(err, "Failed to reconcile scaling adapter")
		r.recorder.Eventf(
			rbg, corev1.EventTypeWarning, FailedCreateScalingAdapter,
			"Failed to reconcile scaling adapter for role %s: %v", role.Name, err,
		)
		return err
	}

	return nil
}

func (r *RoleBasedGroupReconciler) cleanup(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) error {
	// Delete orphan roles
	if err := r.deleteOrphanRoles(ctx, rbg); err != nil {
		r.recorder.Eventf(
			rbg, corev1.EventTypeWarning, "delete role error",
			"Failed to delete orphan roles for %s: %v", rbg.Name, err,
		)
		return err
	}

	// Delete expired controllerRevision
	if _, err := utils.CleanExpiredRevision(ctx, r.client, rbg); err != nil {
		r.recorder.Eventf(
			rbg, corev1.EventTypeWarning, "delete expired revision error",
			"Failed to delete expired revision for %s: %v", rbg.Name, err,
		)
		return err
	}

	return nil
}

func (r *RoleBasedGroupReconciler) getOrCreateWorkloadReconciler(
	ctx context.Context,
	workloadSpec workloadsv1alpha2.WorkloadSpec,
) (reconciler.WorkloadReconciler, error) {
	workloadType := workloadSpec.String()

	// Fast path: check if reconciler already exists with read lock
	r.reconcilerMu.RLock()
	if rec, ok := r.workloadReconciler[workloadType]; ok {
		r.reconcilerMu.RUnlock()
		return rec, nil
	}
	r.reconcilerMu.RUnlock()

	// Slow path: create reconciler with write lock
	r.reconcilerMu.Lock()
	defer r.reconcilerMu.Unlock()

	// Double-check after acquiring write lock
	if rec, ok := r.workloadReconciler[workloadType]; ok {
		return rec, nil
	}

	// Create new reconciler
	rec, err := reconciler.NewWorkloadReconciler(workloadSpec, r.scheme, r.client)
	if err != nil {
		return nil, err
	}

	// Inject GangScheduler if the reconciler supports it (GangSchedulerSetter).
	if setter, ok := rec.(reconciler.GangSchedulerSetter); ok {
		setter.SetGangScheduler(r.gangScheduler)
	}

	if ris, ok := rec.(*reconciler.RoleInstanceSetReconciler); ok {
		ris.SetAPIReader(r.apiReader)
	}

	// Inject the event recorder if the reconciler supports it (RecorderSetter),
	// for render-time warning events (unaimed container patches, render errors).
	if rs, ok := rec.(reconciler.RecorderSetter); ok {
		rs.SetRecorder(r.recorder)
	}

	// Cache the reconciler
	r.workloadReconciler[workloadType] = rec
	return rec, nil
}

func (r *RoleBasedGroupReconciler) constructAndUpdateRoleStatuses(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	expectedRolesRevisionHash map[string]string,
	entryBlockers *rbgEntryBlockers,
) ([]workloadsv1alpha2.RoleStatus, error) {
	roleStatuses := make([]workloadsv1alpha2.RoleStatus, 0, len(rbg.Spec.Roles))
	rolloutComplete := true

	for _, role := range rbg.Spec.Roles {
		logger := log.FromContext(ctx)
		roleCtx := log.IntoContext(ctx, logger.WithValues("role", role.Name))

		reconciler, err := r.getOrCreateWorkloadReconciler(ctx, role.GetWorkloadSpec())
		if err != nil {
			logger.Error(err, "Failed to get workload reconciler")
			r.recorder.Eventf(
				rbg, corev1.EventTypeWarning, FailedReconcileWorkload,
				"Failed to get workload reconciler for role %s, err: %v", role.Name, err,
			)
			return nil, err
		}

		roleStatus, err := reconciler.ConstructRoleStatus(roleCtx, rbg, &role)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				r.recorder.Eventf(
					rbg, corev1.EventTypeWarning, FailedReconcileWorkload,
					"Failed to construct role %s status: %v", role.Name, err,
				)
				return nil, r.reportRoleObservationError(ctx, rbg, entryBlockers, err)
			}
		}
		roleStatuses = append(roleStatuses, roleStatus)

		// Capacity status can deliberately retain old counts. Never use those counts
		// to release rollout budget before Step 7 has applied the target workload.
		complete, err := r.roleWorkloadRolloutComplete(roleCtx, rbg, &role, expectedRolesRevisionHash[role.Name])
		if err != nil {
			return nil, r.reportRoleObservationError(ctx, rbg, entryBlockers, err)
		}
		rolloutComplete = rolloutComplete && complete
	}

	// Publish capacity and rollout completion in the same SSA status patch.
	if err := r.updateRBGStatus(ctx, rbg, roleStatuses, rolloutComplete, expectedRolesRevisionHash, entryBlockers); err != nil {
		if !isConflictOnly(err) {
			r.recorder.Eventf(
				rbg, corev1.EventTypeWarning, FailedUpdateStatus,
				"Failed to update status for %s: %v", rbg.Name, err,
			)
		}
		return nil, err
	}

	return roleStatuses, nil
}

func (r *RoleBasedGroupReconciler) deleteOrphanRoles(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) error {
	errs := make([]error, 0)

	roleInstanceSetRecon := reconciler.NewRoleInstanceSetReconciler(r.scheme, r.client)
	if err := roleInstanceSetRecon.CleanupOrphanedWorkloads(ctx, rbg); err != nil {
		errs = append(errs, err)
	}

	if err := r.CleanupOrphanedScalingAdapters(ctx, rbg); err != nil {
		errs = append(errs, err)
	}

	return kerrors.NewAggregate(errs)
}

func (r *RoleBasedGroupReconciler) updateRBGStatus(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, roleStatuses []workloadsv1alpha2.RoleStatus,
	rolloutComplete bool,
	expectedRolesRevisionHash map[string]string,
	entryBlockers *rbgEntryBlockers,
) error {
	// Capture current status before mutation to avoid unnecessary SSA patches.
	// Since constructAndUpdateRoleStatuses now calls this on every reconcile,
	// comparing old vs new status lets us skip redundant API calls.
	oldStatus := *rbg.Status.DeepCopy()

	// update ready condition
	var rbgReady = true
	statusMap := make(map[string]workloadsv1alpha2.RoleStatus, len(roleStatuses))
	for _, rs := range roleStatuses {
		statusMap[rs.Name] = rs
	}
	for _, role := range rbg.Spec.Roles {
		if rs, ok := statusMap[role.Name]; !ok ||
			role.Replicas == nil ||
			*role.Replicas != rs.Replicas ||
			rs.Replicas != rs.ReadyReplicas {
			rbgReady = false
			break
		}
	}

	var readyCondition metav1.Condition
	if rbgReady {
		readyCondition = metav1.Condition{
			Type:               string(workloadsv1alpha2.RoleBasedGroupReady),
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
			Reason:             "AllRolesReady",
			Message:            "All roles are ready",
		}
	} else {
		readyCondition = metav1.Condition{
			Type:               string(workloadsv1alpha2.RoleBasedGroupReady),
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Now(),
			Reason:             "RoleNotReady",
			Message:            "Not all role ready",
		}
	}
	if err := workloadsv1alpha2.ValidateExcludedOrdinals(rbg); err != nil {
		readyCondition.Status = metav1.ConditionFalse
		readyCondition.Reason = readyReasonInvalidExcludedOrdinals
		readyCondition.Message = err.Error()
		previous := apimeta.FindStatusCondition(oldStatus.Conditions, readyCondition.Type)
		if previous == nil || previous.Reason != readyCondition.Reason || previous.Message != readyCondition.Message || previous.ObservedGeneration != rbg.Generation {
			r.recorder.Event(rbg, corev1.EventTypeWarning, readyCondition.Reason, readyCondition.Message)
		}
	}
	readyCondition.ObservedGeneration = rbg.Generation

	apimeta.SetStatusCondition(&rbg.Status.Conditions, readyCondition)
	rolloutCondition := metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupRollingUpdateInProgress),
		Status:             metav1.ConditionTrue,
		ObservedGeneration: rbg.Generation,
		Reason:             "RolesUpdating",
		Message:            "Waiting for all target role workloads to be updated and ready",
	}
	if rolloutComplete {
		rolloutCondition.Status = metav1.ConditionFalse
		rolloutCondition.Reason = "AllRolesUpdated"
		rolloutCondition.Message = "All target role workloads are updated and ready"
	}
	apimeta.SetStatusCondition(&rbg.Status.Conditions, rolloutCondition)
	rbg.Status.ObservedGeneration = rbg.Generation

	// Record the KEP-502 Progressing condition before the unchanged-status check so
	// condition-only changes still produce an SSA patch.
	preservedEvidence := r.updateRBGWorkloadConditions(ctx, rbg, roleStatuses, expectedRolesRevisionHash, r.observeRuntimeFacts(ctx, rbg), entryBlockers)

	// update role status
	for i := range roleStatuses {
		if preservedEvidence[roleStatuses[i].Name] &&
			roleStatuses[i].Replicas == 0 && roleStatuses[i].ReadyReplicas == 0 && roleStatuses[i].UpdatedReplicas == 0 {
			// Keep the persisted non-zero replica and updated counters for a
			// currently missing RoleInstanceSet: a NotFound lookup yields exactly
			// this zero-valued fresh entry, and overwriting it would destroy the
			// durable prior-establishment evidence that classifies the missing
			// child as Recovering. Readiness is not preserved: consumers treat
			// readyReplicas as a serving fact, and the child no longer exists. The
			// entry is refreshed once the RoleInstanceSet exists again or reports
			// non-zero facts.
			for j := range rbg.Status.RoleStatuses {
				if rbg.Status.RoleStatuses[j].Name == roleStatuses[i].Name {
					rbg.Status.RoleStatuses[j].ReadyReplicas = 0
					break
				}
			}
			continue
		}
		found := false
		for j, oldStatus := range rbg.Status.RoleStatuses {
			// if found, update
			if roleStatuses[i].Name == oldStatus.Name {
				found = true
				rbg.Status.RoleStatuses[j] = roleStatuses[i]
				break
			}
		}
		if !found {
			rbg.Status.RoleStatuses = append(rbg.Status.RoleStatuses, roleStatuses[i])
		}
	}

	// Skip SSA patch if status hasn't changed.
	if reflect.DeepEqual(oldStatus, rbg.Status) {
		log.FromContext(ctx).V(2).Info("RBG status unchanged, skipping SSA patch")
		return nil
	}

	return r.applyGroupStatus(ctx, rbg, !apimeta.IsStatusConditionTrue(oldStatus.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded)))
}

// setGangConfiguredCondition records the outcome of the gang configuration on the RBG
// and emits the warning event only on a transition. Reconciles are driven by workload
// churn as well as by RequeueAfter, so a level-triggered event here would fire at the
// churn rate and drain the object's event budget: the client-go spam filter is keyed on
// object plus event type rather than reason, so it would silence every other warning on
// the same RoleBasedGroup. The condition is the durable surface; the event is the edge.
func (r *RoleBasedGroupReconciler) setGangConfiguredCondition(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	gangStrategy *gangcommon.GangStrategy,
	cause error,
) error {
	conditionType := string(workloadsv1alpha2.RoleBasedGroupGangConfigured)

	var changed bool
	switch {
	case cause != nil:
		changed = apimeta.SetStatusCondition(&rbg.Status.Conditions, metav1.Condition{
			Type:               conditionType,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Now(),
			Reason:             IncompatibleGangConfig,
			Message:            cause.Error(),
			ObservedGeneration: rbg.Generation,
		})
	case gangStrategy == nil:
		// Gang scheduling is off for this RBG; a stale condition would be misleading.
		changed = apimeta.RemoveStatusCondition(&rbg.Status.Conditions, conditionType)
	default:
		changed = apimeta.SetStatusCondition(&rbg.Status.Conditions, metav1.Condition{
			Type:               conditionType,
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
			Reason:             "GangConfigured",
			Message:            "Gang scheduling configuration is satisfiable",
			ObservedGeneration: rbg.Generation,
		})
	}
	if !changed {
		return nil
	}

	if err := r.applyGroupStatus(ctx, rbg, false); err != nil {
		return err
	}
	// Emitted only after the condition is durably recorded, so a failed patch retries
	// both together rather than leaving a warning whose condition never landed.
	if cause != nil {
		r.recorder.Event(rbg, corev1.EventTypeWarning, IncompatibleGangConfig, cause.Error())
	}
	return nil
}

// Guard the whole-status apply with the observed resource version so a stale
// reconcile cannot replay a Degraded transition or clear one written concurrently.
// warnOnExhaustion is true unless Degraded was already True: Unknown->True still warns,
// so a read failure on the reconcile where exhaustion first appears does not drop the
// event. Repeated warnings are deduplicated by the client-go event correlator.
func (r *RoleBasedGroupReconciler) applyGroupStatus(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, warnOnExhaustion bool) error {
	config := toRBGApplyConfigurationForStatus(rbg)
	config.WithResourceVersion(rbg.ResourceVersion)
	updated, err := utils.ApplyObjectConfiguration(ctx, r.client, config, utils.ApplyStatus)
	if err != nil {
		return err
	}
	rbg.ResourceVersion = updated.GetResourceVersion()
	if warnOnExhaustion {
		condition := apimeta.FindStatusCondition(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupDegraded))
		if condition != nil && condition.Status == metav1.ConditionTrue {
			r.recorder.Event(rbg, corev1.EventTypeWarning, condition.Reason, condition.Message)
		}
	}
	return nil
}

func toRBGApplyConfigurationForStatus(rbg *workloadsv1alpha2.RoleBasedGroup) *applyconfiguration.RoleBasedGroupApplyConfiguration {
	if rbg == nil {
		return nil
	}
	gvk := utils.GetRbgGVK()
	status := applyconfiguration.RoleBasedGroupStatus().
		WithObservedGeneration(rbg.Status.ObservedGeneration).
		WithRoleStatuses(toRoleStatusApplyConfiguration(rbg.Status.RoleStatuses)...).
		WithConditions(toConditionApplyConfigurations(rbg.Status.Conditions)...).
		WithCoordinationMaxUnavailablePods(rbg.Status.CoordinationMaxUnavailablePods)
	// Both status writers apply the whole status as one field manager, so omitting the
	// acknowledgement from either would clear it.
	if rbg.Status.ObservedRolloutRequest != "" {
		status.WithObservedRolloutRequest(rbg.Status.ObservedRolloutRequest)
	}
	return applyconfiguration.RoleBasedGroup(rbg.Name, rbg.Namespace).
		WithKind(gvk.Kind).
		WithAPIVersion(gvk.GroupVersion().String()).
		WithStatus(status)
}

func toRoleStatusApplyConfiguration(roleStatus []workloadsv1alpha2.RoleStatus) []*applyconfiguration.RoleStatusApplyConfiguration {
	if roleStatus == nil {
		return []*applyconfiguration.RoleStatusApplyConfiguration{}
	}
	out := make([]*applyconfiguration.RoleStatusApplyConfiguration, 0, len(roleStatus))
	for _, rs := range roleStatus {
		out = append(out, applyconfiguration.RoleStatus().
			WithName(rs.Name).
			WithReplicas(rs.Replicas).
			WithReadyReplicas(rs.ReadyReplicas).
			WithUpdatedReplicas(rs.UpdatedReplicas))
	}
	return out
}

func toConditionApplyConfigurations(conds []metav1.Condition) []*metaapplyv1.ConditionApplyConfiguration {
	out := make([]*metaapplyv1.ConditionApplyConfiguration, 0, len(conds))
	for _, c := range conds {
		out = append(out, metaapplyv1.Condition().
			WithType(c.Type).
			WithStatus(c.Status).
			WithReason(c.Reason).
			WithMessage(c.Message).
			WithObservedGeneration(c.ObservedGeneration).
			WithLastTransitionTime(c.LastTransitionTime))
	}
	return out
}

// buildScalingAdapterLabels merges user-specified labels from scalingAdapter.labels
// with controller-managed labels. Controller labels take precedence.
func buildScalingAdapterLabels(roleSpec *workloadsv1alpha2.RoleSpec, rbgName, roleName string) map[string]string {
	merged := make(map[string]string)
	if roleSpec.ScalingAdapter != nil {
		maps.Copy(merged, roleSpec.ScalingAdapter.Labels)
	}
	merged[constants.GroupNameLabelKey] = rbgName
	merged[constants.RoleNameLabelKey] = roleName
	return merged
}

// applyRBGSAReplicasOverride mutates rbg in-memory so that, for each role
// with a bound RoleBasedGroupScalingAdapter, role.Replicas reflects the
// adapter's spec.replicas. Without this override a client-side merge from
// helm (or any other external mutator) that drops spec.roles[i].replicas
// would let the apiserver fill the field with the CRD default of 1, the
// rest of Reconcile would scale the underlying workload to 1, and pods
// would churn until the adapter controller wrote the correct value back.
//
// Callers that intentionally manage replicas without an autoscaler are
// unaffected: when scalingAdapter.enable is false, when the adapter is not
// yet bound, or when adapter.spec.replicas is nil, the role's own value is
// kept.
func (r *RoleBasedGroupReconciler) applyRBGSAReplicasOverride(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup,
) error {
	logger := log.FromContext(ctx)
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		if !scale.IsScalingAdapterEnable(role) {
			continue
		}
		adapter := &workloadsv1alpha2.RoleBasedGroupScalingAdapter{}
		adapterName := scale.GenerateScalingAdapterName(rbg.Name, role.Name)
		if err := r.client.Get(ctx, types.NamespacedName{
			Namespace: rbg.Namespace, Name: adapterName,
		}, adapter); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("get scaling adapter %s/%s: %w", rbg.Namespace, adapterName, err)
		}
		if !adapter.ContainsRBGOwner(rbg) {
			continue
		}
		if adapter.Status.Phase != constants.AdapterPhaseBound {
			continue
		}
		if adapter.Spec.Replicas == nil {
			continue
		}
		if role.Replicas != nil && *role.Replicas == *adapter.Spec.Replicas {
			continue
		}
		var observed any = "<nil>"
		if role.Replicas != nil {
			observed = *role.Replicas
		}
		logger.Info(
			"Overriding role.Replicas from bound RBGSA",
			"role", role.Name,
			"observed", observed,
			"desired", *adapter.Spec.Replicas,
			"adapter", adapterName,
		)
		r.recorder.Eventf(
			rbg, corev1.EventTypeWarning, ReplicasOverriddenByAdapter,
			"Role %q replicas reset to RBGSA %q (desired=%d, observed=%v); "+
				"external mutator (e.g. helm upgrade) likely dropped spec.roles[].replicas",
			role.Name, adapterName, *adapter.Spec.Replicas, observed,
		)
		role.Replicas = ptr.To(*adapter.Spec.Replicas)
	}
	return nil
}

func (r *RoleBasedGroupReconciler) ReconcileScalingAdapter(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup, roleSpec *workloadsv1alpha2.RoleSpec,
) error {
	logger := log.FromContext(ctx)
	roleName := roleSpec.Name
	roleScalingAdapterName := scale.GenerateScalingAdapterName(rbg.Name, roleName)
	rbgScalingAdapter := &workloadsv1alpha2.RoleBasedGroupScalingAdapter{}
	err := r.client.Get(
		ctx, types.NamespacedName{Name: roleScalingAdapterName, Namespace: rbg.Namespace}, rbgScalingAdapter,
	)
	// scalingAdapter exists
	if err == nil {
		// scalingAdapter is disabled, it must be deleted.
		if !scale.IsScalingAdapterEnable(roleSpec) {
			logger.Info("delete scalingAdapter", "scalingAdapter", rbgScalingAdapter.Name)
			return r.client.Delete(ctx, rbgScalingAdapter)
		}
		if scale.IsScalingAdapterManagedByRBG(rbgScalingAdapter, rbg) {
			// Ensure labels are up to date.
			desiredLabels := buildScalingAdapterLabels(roleSpec, rbg.Name, roleName)
			if !maps.Equal(rbgScalingAdapter.Labels, desiredLabels) {
				logger.Info("updating scalingAdapter labels", "scalingAdapter", rbgScalingAdapter.Name)
				rbgScalingAdapter.Labels = desiredLabels
				return r.client.Update(ctx, rbgScalingAdapter)
			}
			return nil
		}
		// The adapter is an orphan or a leftover of a previous same-named RBG.
		// Replace it so it carries this RBG's owner reference and starts from a
		// clean state instead of inheriting the predecessor's replicas.
		// Use the observed UID as a delete precondition: if the cache is stale and
		// a newer adapter already lives under this name, the API server will reject
		// the delete and the reconcile will retry instead of wiping out the live object.
		logger.Info("recreating scalingAdapter not owned by this RBG", "scalingAdapter", rbgScalingAdapter.Name)
		if err := r.client.Delete(ctx, rbgScalingAdapter, &client.DeleteOptions{
			Preconditions: &metav1.Preconditions{
				UID: &rbgScalingAdapter.UID,
			},
		}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	} else if !apierrors.IsNotFound(err) {
		// failed to check scaling adapter exists
		return err
	}
	if !scale.IsScalingAdapterEnable(roleSpec) {
		return nil
	}

	// scalingAdapter not found
	rbgScalingAdapter = &workloadsv1alpha2.RoleBasedGroupScalingAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleScalingAdapterName,
			Namespace: rbg.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         rbg.APIVersion,
					Kind:               rbg.Kind,
					Name:               rbg.Name,
					UID:                rbg.UID,
					BlockOwnerDeletion: ptr.To(true),
				},
			},
			Labels: buildScalingAdapterLabels(roleSpec, rbg.Name, roleName),
		},
		Spec: workloadsv1alpha2.RoleBasedGroupScalingAdapterSpec{
			ScaleTargetRef: &workloadsv1alpha2.AdapterScaleTargetRef{
				Name: rbg.Name,
				Role: roleName,
			},
		},
	}

	return r.client.Create(ctx, rbgScalingAdapter)
}
func (r *RoleBasedGroupReconciler) getCurrentRevision(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) (*appsv1.ControllerRevision, error) {
	selector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{
		MatchLabels: map[string]string{
			constants.GroupNameLabelKey: rbg.Name,
		},
	})
	if err != nil {
		return nil, err
	}
	revisions, err := utils.ListRevisions(ctx, r.client, rbg, selector)
	if err != nil {
		return nil, err
	}
	revision := utils.GetHighestRevision(revisions)
	return revision, nil
}

func (r *RoleBasedGroupReconciler) CleanupOrphanedScalingAdapters(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup,
) error {
	logger := log.FromContext(ctx)
	// list scalingAdapter managed by rbg
	scalingAdapterList := &workloadsv1alpha2.RoleBasedGroupScalingAdapterList{}
	if err := r.client.List(
		context.Background(), scalingAdapterList, client.InNamespace(rbg.Namespace),
		client.MatchingLabels(
			map[string]string{
				constants.GroupNameLabelKey: rbg.Name,
			},
		),
	); err != nil {
		return err
	}

	for _, scalingAdapter := range scalingAdapterList.Items {
		if !scale.IsScalingAdapterManagedByRBG(&scalingAdapter, rbg) {
			continue
		}
		scaleTargetRef := scalingAdapter.Spec.ScaleTargetRef
		if scaleTargetRef == nil || scaleTargetRef.Name != rbg.Name {
			continue
		}

		found := false
		for _, role := range rbg.Spec.Roles {
			if role.Name == scaleTargetRef.Role {
				found = true
				break
			}
		}
		if !found {
			logger.Info("delete scalingAdapter", "scalingAdapter", scalingAdapter.Name)
			if err := r.client.Delete(ctx, &scalingAdapter); err != nil {
				return fmt.Errorf("delete scalingAdapter %s error: %s", scalingAdapter.Name, err.Error())
			}
		}
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *RoleBasedGroupReconciler) SetupWithManager(mgr ctrl.Manager, options controller.Options) error {
	runtimeController = ctrl.NewControllerManagedBy(mgr).
		WithOptions(options).
		For(&workloadsv1alpha2.RoleBasedGroup{}, builder.WithPredicates(RBGPredicate())).
		Owns(&workloadsv1alpha2.RoleInstanceSet{}, builder.WithPredicates(WorkloadPredicate())).
		Owns(&corev1.Service{}).
		Owns(&corev1.ConfigMap{}, builder.WithPredicates(discoveryConfigMapPredicate())).
		Owns(&workloadsv1alpha2.RoleBasedGroupScalingAdapter{}, builder.MatchEveryOwner, builder.WithPredicates(RBGScalingAdapterPredicate())).
		Watches(&workloadsv1alpha2.RoleBasedGroup{}, handler.Funcs{
			// CreateFunc, UpdateFunc, GenericFunc are intentionally nil (no-op).
			// .For() already handles reconcile enqueue for those event types.
			// This Watches exists solely for the DeleteFunc side-effect below.
			//
			// Clean up in-place scheduling bindings when an RBG is deleted.
			// We don't enqueue a reconcile here — .For() already does that.
			// This handler exists purely for the side-effect of freeing
			// in-memory bindings using the UID (which is only available
			// from the delete event, not from a subsequent Get).
			DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				if e.Object != nil {
					r.forgetDeletedRBG(e.Object)
				}
			},
		}).
		Watches(&workloadsv1alpha2.CoordinatedPolicy{}, handler.EnqueueRequestsFromMapFunc(
			// A CoordinatedPolicy is matched to its RBG by identical namespace/name, so
			// changing or deleting one must reconcile that RBG. Without this the PodGroup
			// keeps a stale minMember/subGroupPolicy until an unrelated RBG event fires.
			func(_ context.Context, obj client.Object) []reconcile.Request {
				return []reconcile.Request{
					{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}},
				}
			},
		), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("workloads-rolebasedgroup")

	err := utils.CheckCrdExists(r.apiReader, scheduler.KubePodGroupCrdName)
	if err == nil {
		watchedWorkload.LoadOrStore(scheduler.KubePodGroupCrdName, struct{}{})
		runtimeController.Owns(&schev1alpha1.PodGroup{})
	}
	err = utils.CheckCrdExists(r.apiReader, scheduler.VolcanoPodGroupCrdName)
	if err == nil {
		watchedWorkload.LoadOrStore(scheduler.VolcanoPodGroupCrdName, struct{}{})
		runtimeController.Owns(&volcanoschedulingv1beta1.PodGroup{})
	}

	return runtimeController.Complete(r)
}

// CheckCrdExists checks if the specified Custom Resource Definition (CRD) exists in the Kubernetes cluster.
func (r *RoleBasedGroupReconciler) CheckCrdExists() error {
	crds := []string{
		"rolebasedgroups.workloads.x-k8s.io",
		"clusterengineruntimeprofiles.workloads.x-k8s.io",
		// Read on every reconcile and watched in SetupWithManager, so its absence
		// would fail the watch registration rather than degrade gracefully.
		"coordinatedpolicies.workloads.x-k8s.io",
	}

	for _, crd := range crds {
		if err := utils.CheckCrdExists(r.apiReader, crd); err != nil {
			return err
		}
	}
	return nil
}

// raiseScalingTargetsToGangMinimum lifts every coordinated scaling target that sits
// below the replica count its gang needs, and returns the role names it changed, sorted.
//
// Coordination scaling paces a role up in batches bounded by maxSkew and will not start
// the next batch until the current replicas are Scheduled or Ready. A gang-covered role
// held below its gang minimum reaches neither: the PodGroup withholds scheduling until
// the whole gang can be placed at once. So scaling waits for a readiness that gang
// scheduling is withholding, and gang scheduling waits for replicas that scaling will
// not create — the group stays Pending forever with no error to point at.
//
// The gang minimum wins because it is the harder constraint. Exceeding maxSkew only
// loosens how gradually a role ramps, while starving the gang blocks the group outright.
//
// Only roles already present in targets are touched: it holds exactly the roles a
// CoordinatedPolicy paces, and every other role runs at its desired replicas, which is
// never below its gang minimum.
func raiseScalingTargetsToGangMinimum(
	targets map[string]int32,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	gangStrategy *gangcommon.GangStrategy,
) []string {
	if len(targets) == 0 || gangStrategy == nil {
		return nil
	}

	raised := make([]string, 0, len(targets))
	for roleName, minimum := range gangcommon.GangMinimumReplicas(rbg, gangStrategy) {
		if target, paced := targets[roleName]; !paced || target >= minimum {
			continue
		}
		targets[roleName] = minimum
		raised = append(raised, roleName)
	}
	sort.Strings(raised)
	return raised
}

type coordinationWarningSignature struct {
	uid    types.UID
	detail string
}

// clearCoordinationWarning removes only the signature of the supplied object. A
// delete notification must not clear the signature of a same-name replacement.
func (r *RoleBasedGroupReconciler) clearCoordinationWarning(obj client.Object) {
	key := client.ObjectKeyFromObject(obj)
	if last, ok := r.coordinationWarnings.Load(key); ok && last.(coordinationWarningSignature).uid == obj.GetUID() {
		r.coordinationWarnings.CompareAndDelete(key, last)
	}
}

// forgetDeletedRBG drops the warning and node bindings scoped to the deleted UID.
func (r *RoleBasedGroupReconciler) forgetDeletedRBG(obj client.Object) {
	r.clearCoordinationWarning(obj)
	if r.NodeBindings != nil {
		r.NodeBindings.EvictByUID(string(obj.GetUID()))
	}
}

// recordCoordinationWarning emits the FailedCalculateRollingUpdate warning once per distinct
// failure, not once per reconcile. The error is swallowed so the reconcile can continue with
// the per-rule hold, which means any watch-driven reconcile repeats it, and an event stream
// that repeats the same message crowds out the events that carry new information. The
// signature is the policy, its generation and the error, so a spec change or a different
// failure warns again; repeats are logged at V(1). A nil error clears the entry.
func (r *RoleBasedGroupReconciler) recordCoordinationWarning(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policy *workloadsv1alpha2.CoordinatedPolicy,
	coordinationErr error,
) {
	key := types.NamespacedName{Name: rbg.Name, Namespace: rbg.Namespace}
	if coordinationErr == nil {
		r.clearCoordinationWarning(rbg)
		return
	}

	// A late reconcile of a deleted object can still store a signature; its
	// UID prevents that signature from suppressing a same-name replacement.
	signature := coordinationWarningSignature{
		uid: rbg.UID, detail: fmt.Sprintf("%s/%d/%v", policy.Name, policy.Generation, coordinationErr),
	}
	if last, seen := r.coordinationWarnings.Load(key); seen && last == signature {
		ctrl.LoggerFrom(ctx).V(1).Info("Coordinated rolling update still failing with the same error",
			"policy", policy.Name, "error", coordinationErr)
		return
	}
	r.recorder.Eventf(
		rbg, corev1.EventTypeWarning, FailedCalculateRollingUpdate,
		"Failed to apply coordinated rolling update for %s: %v", rbg.Name, coordinationErr,
	)
	r.coordinationWarnings.Store(key, signature)
}

// recordCoordinationMaxUnavailablePods persists the aggregate a coordination can take down at
// once. The value is computed in Step 4 with the coordination strategies, after the role-status
// apply in Step 3 has already run,
// so it is written here: on a stable RBG neither the reconcile-outcome report nor the rollout
// finalizer writes status, and the value would otherwise never leave memory. The write only
// happens when the value changes, so a steady RBG does not patch its status every reconcile.
func (r *RoleBasedGroupReconciler) recordCoordinationMaxUnavailablePods(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	aggregate int32,
) error {
	if rbg.Status.CoordinationMaxUnavailablePods == aggregate {
		return nil
	}
	rbg.Status.CoordinationMaxUnavailablePods = aggregate
	return r.applyGroupStatus(ctx, rbg, false)
}

// clearCoordinationState drops what a deleted CoordinatedPolicy leaves behind: the recorded
// aggregate and the warning de-duplication entry. Without it a non-zero aggregate persisted
// during a rollout stays on the RBG for the life of the object, and a recreated policy that
// reaches the same failure would match the stale signature and lose its first warning event.
func (r *RoleBasedGroupReconciler) clearCoordinationState(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
) error {
	r.clearCoordinationWarning(rbg)
	return r.recordCoordinationMaxUnavailablePods(ctx, rbg, 0)
}

// handleCoordinationStrategies calculates coordination scaling targets and rolling update strategies.
// It fetches CoordinatedPolicy CR with the same name and namespace as the RBG.

// coordinationPlan is what evaluating the CoordinatedPolicy hands the rest of the reconcile: the
// per-role scaling targets and rolling update strategies to render with, whether a status
// conflict asks for a requeue, and the error a status write produced. The status error is
// carried in the plan rather than returned, because the aggregate it belongs to is an
// informational field and failing to persist it must not abort before role rendering, gang
// scheduling and orphan cleanup. Only a failure that has to stop the reconcile is returned.
type coordinationPlan struct {
	scalingTargets map[string]int32
	strategies     map[string]workloadsv1alpha2.RollingUpdate
	requeue        bool
	statusErr      error
}

func (r *RoleBasedGroupReconciler) handleCoordinationStrategies(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	gangStrategy *gangcommon.GangStrategy,
) (coordinationPlan, error) {
	// Fetch CoordinatedPolicy CR with the same name and namespace
	coordinatedPolicy := &workloadsv1alpha2.CoordinatedPolicy{}
	err := r.client.Get(ctx, types.NamespacedName{Name: rbg.Name, Namespace: rbg.Namespace}, coordinatedPolicy)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// No CoordinatedPolicy found, return empty maps. A policy that was deleted leaves
			// its aggregate and its warning entry behind, so clear both here: nothing else on a
			// healthy RBG writes that field, and a stale non-zero value would contradict the
			// field's contract that it is zero when no policy applies.
			clearResult, clearErr := reconcileStatusError(ctx, r.clearCoordinationState(ctx, rbg))
			return coordinationPlan{requeue: statusConflictRequeue(clearResult), statusErr: clearErr}, nil
		}
		return coordinationPlan{}, err
	}

	// Calculate target replicas for coordination scaling
	scalingTargets, err := r.CalculateScalingForAllCoordination(ctx, rbg, coordinatedPolicy, roleStatuses)
	if err != nil {
		r.recorder.Eventf(
			rbg, corev1.EventTypeWarning, FailedCalculateScaling,
			"Failed to calculate scaling targets for %s: %v", rbg.Name, err,
		)
		// This path returns before the recording call below, so a value persisted by an earlier
		// reconcile would survive an edit that removed parallelAdvance or lowered maxUnavailable.
		// Nothing else on a healthy RBG writes the field, so clear it rather than leave a number
		// that no longer describes the policy.
		if clearErr := r.recordCoordinationMaxUnavailablePods(ctx, rbg, 0); clearErr != nil {
			// Report the scaling failure the caller acts on rather than the status write: the
			// error return already requeues with backoff, and the next pass clears the field
			// again, so a conflict here must not hide the original cause.
			ctrl.LoggerFrom(ctx).V(1).Info("Could not clear the recorded coordination aggregate", "error", clearErr.Error())
		}
		return coordinationPlan{}, err
	}

	// Raise the scaling targets to the gang minimum before the rolling update strategies
	// are computed: reconcileRoles renders each role with its scaling target, so a held
	// partition has to be derived from that count, not from the spec replicas.
	if raised := raiseScalingTargetsToGangMinimum(scalingTargets, rbg, gangStrategy); len(raised) > 0 {
		ctrl.LoggerFrom(ctx).V(1).Info("Raised coordinated scaling targets to the gang minimum", "roles", raised)
	}

	// Calculate the rolling update strategy for all coordination specifications. A rule
	// whose maxSkew cannot be read comes back with its own roles pinned, so the strategies
	// are still usable: emit a warning naming the policy and keep reconciling rather than
	// aborting the whole RBG, which would also stop role rendering, gang scheduling and
	// cleanup for roles the policy does not cover.
	rollingUpdateStrategies, err := r.CalculateRollingUpdateForAllCoordination(ctx, rbg, coordinatedPolicy, roleStatuses, scalingTargets)
	r.recordCoordinationWarning(ctx, rbg, coordinatedPolicy, err)

	// Parallel advance is opt-in per rule, so the aggregate a coordination can take down at
	// once exists only for the rules that enable it. Record the resolved number in status so
	// an operator can read what the policy allows instead of deriving it from percentages and
	// replica counts. Rules that keep the default are not summed: they roll one role at a time.
	//
	// This runs after Step 3's status apply, and on a healthy RBG no later writer runs, so the
	// value is persisted here rather than waiting for one that may never come.
	aggregateResult, aggregateErr := reconcileStatusError(ctx, r.recordCoordinationMaxUnavailablePods(ctx, rbg, coordinationMaxUnavailablePods(rbg, coordinatedPolicy, rollingUpdateStrategies, scalingTargets)))

	// A plain status conflict is not a reason to abort before role rendering, gang scheduling
	// and cleanup, so the reconcile continues and carries the requeue to the caller. Without
	// that requeue nothing retries the write and the recorded value stays stale. A real write
	// error is carried the same way, and finishReconcile reports it after the roles are done.
	return coordinationPlan{
		scalingTargets: scalingTargets,
		strategies:     rollingUpdateStrategies,
		requeue:        statusConflictRequeue(aggregateResult),
		statusErr:      aggregateErr,
	}, nil
}

// CalculateScalingForAllCoordination calculates target replicas for each role based on CoordinatedPolicy scaling strategies.
func (r *RoleBasedGroupReconciler) CalculateScalingForAllCoordination(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policy *workloadsv1alpha2.CoordinatedPolicy,
	roleStatuses []workloadsv1alpha2.RoleStatus,
) (map[string]int32, error) {
	logger := log.FromContext(ctx)
	if rbg == nil || policy == nil {
		return nil, nil
	}

	result := make(map[string]int32)
	processedRoles := make(map[string]bool)

	for _, policyRule := range policy.Spec.Policies {
		// Skip if no scaling strategy
		if policyRule.Strategy.Scaling == nil {
			logger.V(2).Info("Skipping policy rule without scaling strategy", "roles", policyRule.Roles)
			continue
		}

		maxSkewStr := "100%"
		if policyRule.Strategy.Scaling.MaxSkew != nil {
			maxSkewStr = policyRule.Strategy.Scaling.MaxSkew.String()
		}
		logger.V(1).Info("Processing coordination scaling", "roles", policyRule.Roles, "maxSkew", maxSkewStr)

		// Create scaler
		scaler, err := coordinationscaling.NewCoordinationScalerFromPolicy(&policyRule)
		if err != nil {
			return nil, fmt.Errorf("failed to create coordination scaler: %w", err)
		}

		// Build role states for this coordination
		roleStates := make(map[string]coordinationscaling.RoleScalingState)
		for _, roleName := range policyRule.Roles {
			// Get desired replicas from spec
			desired := utils.GetRoleReplicasV2(rbg, roleName)

			// Get current and ready replicas from status
			var current, ready int32
			for _, status := range roleStatuses {
				if status.Name == roleName {
					current = status.Replicas
					ready = status.ReadyReplicas
					break
				}
			}

			// Count scheduled Pods and the Pods expected from the current replicas.
			scheduled, expected, err := r.getPodSchedulingCounts(ctx, rbg, roleName, current)
			if err != nil {
				return nil, fmt.Errorf("failed to query Pod scheduling counts for role %s: %w", roleName, err)
			}

			roleStates[roleName] = coordinationscaling.RoleScalingState{
				RoleName:        roleName,
				DesiredReplicas: desired,
				CurrentReplicas: current,
				ScheduledPods:   scheduled,
				ExpectedPods:    expected,
				ReadyReplicas:   ready,
			}
		}

		// Calculate target replicas
		targets, err := scaler.CalculateTargetReplicas(roleStates)
		if err != nil {
			return nil, fmt.Errorf("failed to calculate target replicas: %w", err)
		}

		// Merge results, taking the minimum target for roles in multiple coordinations
		for roleName, target := range targets {
			if processedRoles[roleName] {
				// Role already processed by another coordination, take minimum
				if existing := result[roleName]; target < existing {
					logger.V(1).Info("Taking minimum target for role in multiple coordinations", "role", roleName, "previous", existing, "new", target)
					result[roleName] = target
				}
			} else {
				result[roleName] = target
				processedRoles[roleName] = true
			}
		}
	}

	return result, nil
}

// getPodSchedulingCounts returns scheduled Pods and the expected Pod count for the
// current replicas. The expectation includes Pods that have not been created yet.
func (r *RoleBasedGroupReconciler) getPodSchedulingCounts(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleName string,
	currentReplicas int32,
) (scheduledPods, expectedPods int64, err error) {
	role, err := rbg.GetRole(roleName)
	if err != nil {
		// A separate policy may still reference a role removed from the RBG.
		return 0, 0, nil
	}
	podsPerReplica := workloadsv1alpha2.ComputeSubGroupSize(role)
	expectedPods = int64(currentReplicas) * int64(podsPerReplica)
	if expectedPods == 0 {
		return 0, 0, nil
	}

	podList := &corev1.PodList{}
	labelSelector := client.MatchingLabels{
		constants.GroupNameLabelKey: rbg.Name,
		constants.RoleNameLabelKey:  roleName,
	}
	if err := r.client.List(ctx, podList, client.InNamespace(rbg.Namespace), labelSelector); err != nil {
		return 0, 0, err
	}

	for _, pod := range podList.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		if pod.Spec.NodeName != "" {
			scheduledPods++
		}
	}
	return scheduledPods, expectedPods, nil
}

// CalculateRollingUpdateForAllCoordination calculates rolling update strategies for all coordination policies.
func (r *RoleBasedGroupReconciler) CalculateRollingUpdateForAllCoordination(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policy *workloadsv1alpha2.CoordinatedPolicy,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	scalingTargets map[string]int32,
) (map[string]workloadsv1alpha2.RollingUpdate, error) {
	if policy == nil {
		return nil, nil
	}

	// Every rule's partition can pin a role, and mergeStrategyRollingUpdate keeps the
	// larger of two partitions, so the release decision inside one rule has to see the
	// ceiling the other rules impose. Without this, a rule can plan an advance that the
	// merge then takes away, and the state repeats for ever.
	effectivePartitions, unreadableRoles, parseErr := effectiveRolePartitions(rbg, policy.Spec.Policies, scalingTargets)

	var strategyRollingUpdate map[string]workloadsv1alpha2.RollingUpdate
	var ruleErrors []error
	if parseErr != nil {
		ruleErrors = append(ruleErrors, parseErr)
	}
	// A partition we cannot read must hold the coordinated roles where it is applied, not
	// drop their partitions: the caller keeps the strategies and emits a warning, so
	// returning nothing would render every role with no coordination partition and let the
	// rollout run unbounded on each role's own limiter. The hold covers the rules that
	// reference the unreadable roles only, because those are the rules whose merged
	// partition is unknown; freezing a rule that shares no role with them would stop a
	// rollout this error does not affect.
	heldRules := ruleIndicesTouchingRoles(policy.Spec.Policies, unreadableRoles)
	if heldRules.Len() > 0 {
		heldStrategies, holdErr := heldStrategiesForRules(rbg, policy.Spec.Policies, heldRules, roleStatuses, scalingTargets)
		if holdErr != nil {
			// A role the hold cannot freeze is reported like any other rule failure, and the
			// strategies it did produce still apply.
			ruleErrors = append(ruleErrors, holdErr)
		}
		strategyRollingUpdate = mergeStrategyRollingUpdate(rbg, heldStrategies, strategyRollingUpdate, scalingTargets)
	}
	for i := range policy.Spec.Policies {
		if heldRules.Has(i) {
			continue
		}
		policyRule := &policy.Spec.Policies[i]
		strategyByCoord, err := r.calculateRollingUpdateForPolicyRule(rbg, policyRule, roleStatuses, effectivePartitions, scalingTargets)
		if err != nil {
			// The failing rule's roles come back pinned, so the rollout for that rule
			// holds while the rest of the RBG keeps reconciling.
			ruleErrors = append(ruleErrors, err)
		}
		strategyRollingUpdate = mergeStrategyRollingUpdate(rbg, strategyByCoord, strategyRollingUpdate, scalingTargets)
	}
	if len(ruleErrors) > 0 {
		return strategyRollingUpdate, fmt.Errorf("%d coordinated policy rule(s) could not be applied: %v", len(ruleErrors), ruleErrors)
	}
	return strategyRollingUpdate, nil
}

// renderedReplicas returns the replica count a role will actually be rendered with. The
// reconciler substitutes the coordinated scaling target for the spec replicas, and the gang
// minimum can raise that target further, so a held partition has to be derived from this
// count: using the spec replicas while the workload renders at the target lets extra
// replicas roll, or rolls an updated one back.
func renderedReplicas(rbg *workloadsv1alpha2.RoleBasedGroup, roleName string, scalingTargets map[string]int32) int32 {
	if replicas, ok := scalingTargets[roleName]; ok {
		return replicas
	}
	return utils.GetRoleReplicasV2(rbg, roleName)
}

// holdPartition returns the partition that freezes a role where it is. Pinning a role at
// its full replica count does not pause a partially updated rollout, it reverses it: the
// stateless RoleInstanceSet sync compares the old and new revision counts against
// partition and replicas-partition, so 4 replicas with 3 old and 1 updated at partition 4
// gives an update diff of -1 and targets the current revision, replacing the instance that
// was already updated. Partitioning at replicas minus the observed updated count leaves
// both diffs at zero, so nothing moves.
func holdPartition(replicas, updatedReplicas int32) int32 {
	return max(replicas-updatedReplicas, 0)
}

// holdStrategy keeps a role's strategy and forces the partition that freezes it at its
// observed mix. Both paths that cannot read a coordinated configuration hold their roles this
// way, so they share one helper rather than each writing the partition themselves.
//
// A role whose observed updated count is above the count it now renders with cannot be held:
// the partition that freezes it would have to be negative, and holdPartition's clamp to zero
// would let the child update every remaining old instance instead of freezing the rule. That
// case is reported by the caller, which leaves the role out of the strategies: the role then
// falls back to its own rolling update strategy and the rule reports why, rather than rendering
// as if it had been pinned.
func holdStrategy(
	roleName string,
	strategy workloadsv1alpha2.RollingUpdate,
	replicas, updatedReplicas int32,
) (workloadsv1alpha2.RollingUpdate, error) {
	if replicas <= 0 {
		return strategy, nil
	}
	if updatedReplicas > replicas {
		return strategy, fmt.Errorf(
			"role %q reports %d updated replicas but renders %d, so it cannot be held",
			roleName, updatedReplicas, replicas,
		)
	}
	strategy.Partition = ptr.To(intstr.FromInt32(holdPartition(replicas, updatedReplicas)))
	return strategy, nil
}

// heldStrategiesForRules freezes every coordinated role at its observed mix, so a rule
// whose configuration cannot be read holds its rollout instead of rendering an unpartitioned
// one. The role's own rolling update settings are kept, with two fields replaced: the
// partition is forced to the observed mix, and maxUnavailable is taken from the rule when the
// rule sets one, matching the success path, so the held path's disruption budget is the same
// budget the rule asked for.
func heldStrategiesForRules(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policies []workloadsv1alpha2.CoordinatedPolicyRule,
	only sets.Set[int],
	roleStatuses []workloadsv1alpha2.RoleStatus,
	scalingTargets map[string]int32,
) (map[string]workloadsv1alpha2.RollingUpdate, error) {
	var holdErrs []error
	updatedReplicas := make(map[string]int32, len(roleStatuses))
	for _, status := range roleStatuses {
		updatedReplicas[status.Name] = status.UpdatedReplicas
	}

	held := make(map[string]workloadsv1alpha2.RollingUpdate)
	for i := range policies {
		if only != nil && !only.Has(i) {
			continue
		}
		rule := &policies[i]
		if rule.Strategy.RollingUpdate == nil {
			continue
		}
		// A rule that lists one role returns no strategy on the success path, so it must not
		// pin one here either: freezing an independent solo rule because another rule's
		// configuration cannot be read would stop a rollout this coordination does not control.
		if len(rule.Roles) <= 1 {
			continue
		}
		heldForRule := make(map[string]workloadsv1alpha2.RollingUpdate, len(rule.Roles))
		for _, roleName := range rule.Roles {
			replicas := renderedReplicas(rbg, roleName, scalingTargets)
			if replicas <= 0 {
				continue
			}
			strategy := roleRollingUpdate(rbg, roleName)
			if rule.Strategy.RollingUpdate != nil && rule.Strategy.RollingUpdate.MaxUnavailable != nil {
				strategy.MaxUnavailable = rule.Strategy.RollingUpdate.MaxUnavailable
				// The held path renders the same budget the success path would, so it carries the
				// canonical form too. An unreadable value keeps the raw field: the rule is already
				// failing here and the warning names it.
				if canonical, err := canonicalCountOrPercent(*rule.Strategy.RollingUpdate.MaxUnavailable, "maxUnavailable"); err == nil {
					strategy.MaxUnavailable = ptr.To(canonical)
				}
			}
			heldStrategy, holdErr := holdStrategy(roleName, strategy, replicas, updatedReplicas[roleName])
			if holdErr != nil {
				holdErrs = append(holdErrs, holdErr)
				continue
			}
			heldForRule[roleName] = heldStrategy
		}
		held = mergeStrategyRollingUpdate(rbg, heldForRule, held, scalingTargets)
	}
	return held, stderrors.Join(holdErrs...)
}

// effectiveRolePartitions returns the partition that applies to each coordinated role once
// every rule is merged, which is the largest partition any rule sets for that role. A
// percentage resolves against the replica count the role will render with, so the partition
// and the ceiling the release decision derives from it share one replica basis.
func effectiveRolePartitions(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policies []workloadsv1alpha2.CoordinatedPolicyRule,
	scalingTargets map[string]int32,
) (map[string]int32, sets.Set[string], error) {
	// unreadable collects the roles whose partition could not be resolved. The caller holds
	// the rules that reference them, so the parse error stays scoped to those rules instead
	// of freezing every coordinated role in the RBG.
	unreadable := sets.New[string]()
	var parseErrs []error
	rollingRoles := sets.New[string]()
	for i := range policies {
		// A rule with one role returns no strategy from calculateRollingUpdateForPolicyRule,
		// so the merge never sees it and it renders nothing. Counting its partition here would
		// pin the role through a rule that does not apply, which is not what the rule asks for.
		if policies[i].Strategy.RollingUpdate != nil && len(policies[i].Roles) > 1 {
			rollingRoles.Insert(policies[i].Roles...)
		}
	}

	partitions := make(map[string]int32)
	for _, role := range rbg.Spec.Roles {
		if !rollingRoles.Has(role.Name) {
			continue
		}
		// The count comes from renderedReplicas rather than role.Replicas so a role that omits
		// spec.replicas (default 1) keeps the pin it sets: skipping it here left no entry, and
		// the step partition then overwrote the user's partition for that role.
		rendered := renderedReplicas(rbg, role.Name, scalingTargets)
		if rendered <= 0 {
			continue
		}
		if role.RolloutStrategy != nil && role.RolloutStrategy.RollingUpdate != nil &&
			role.RolloutStrategy.RollingUpdate.Partition != nil {
			partition, err := utils.CalculatePartitionReplicas(role.RolloutStrategy.RollingUpdate.Partition, &rendered)
			if err != nil {
				unreadable.Insert(role.Name)
				parseErrs = append(parseErrs, fmt.Errorf("role %q: %w", role.Name, err))
				continue
			}
			if int32(partition) > partitions[role.Name] {
				partitions[role.Name] = int32(partition)
			}
		}
	}
	for i := range policies {
		rule := &policies[i]
		if rule.Strategy.RollingUpdate == nil || rule.Strategy.RollingUpdate.Partition == nil {
			continue
		}
		if len(rule.Roles) <= 1 {
			continue
		}
		for _, roleName := range rule.Roles {
			replicas := renderedReplicas(rbg, roleName, scalingTargets)
			if replicas <= 0 {
				continue
			}
			partition, err := utils.CalculatePartitionReplicas(rule.Strategy.RollingUpdate.Partition, &replicas)
			if err != nil {
				// The rule's partition applies to every role it lists, so all of them are
				// unknown, and every rule sharing one of them with this rule is affected.
				unreadable.Insert(rule.Roles...)
				parseErrs = append(parseErrs, fmt.Errorf("coordinated policy %q: %w", rule.Name, err))
				break
			}
			if int32(partition) > partitions[roleName] {
				partitions[roleName] = int32(partition)
			}
		}
	}
	return partitions, unreadable, stderrors.Join(parseErrs...)
}

// ruleIndicesTouchingRoles returns the rules that reference any of the given roles. A rule
// whose merged partition depends on an unreadable one has to be held, and so does every
// rule that shares a role with it, because the merge keeps the larger partition.
func ruleIndicesTouchingRoles(
	policies []workloadsv1alpha2.CoordinatedPolicyRule,
	roles sets.Set[string],
) sets.Set[int] {
	touching := sets.New[int]()
	if roles.Len() == 0 {
		return touching
	}
	for i := range policies {
		for _, roleName := range policies[i].Roles {
			if roles.Has(roleName) {
				touching.Insert(i)
				break
			}
		}
	}
	return touching
}

func (r *RoleBasedGroupReconciler) calculateRollingUpdateForPolicyRule(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policyRule *workloadsv1alpha2.CoordinatedPolicyRule,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	effectivePartitions map[string]int32,
	scalingTargets map[string]int32,
) (map[string]workloadsv1alpha2.RollingUpdate, error) {
	if policyRule == nil ||
		policyRule.Strategy.RollingUpdate == nil ||
		len(policyRule.Roles) <= 1 {
		return nil, nil
	}

	// A rule's maxUnavailable is the budget every role in it rolls with, and it also feeds the
	// aggregate recorded in status. An unreadable or negative value has to fail the rule and hold
	// its roles: the stateless child resolves an unreadable value to 0 and rolls with no budget at
	// all, and the stateful child fails its reconcile, so without the hold the rollout would
	// freeze or stall with no warning while the aggregate counted a number the child never uses.
	// The canonical form is what gets rendered: a quoted count such as "1" is a count, but the
	// child's parser rejects a non-percentage string, so copying the raw value would roll it with
	// a budget of 0 while the aggregate in status counted 1.
	var ruleMaxUnavailable *intstr.IntOrString
	if maxUnavailable := policyRule.Strategy.RollingUpdate.MaxUnavailable; maxUnavailable != nil {
		canonical, err := canonicalCountOrPercent(*maxUnavailable, "maxUnavailable")
		if err != nil {
			heldStrategies, holdErr := heldStrategiesForRules(rbg, []workloadsv1alpha2.CoordinatedPolicyRule{*policyRule}, nil, roleStatuses, scalingTargets)
			return heldStrategies, fmt.Errorf("coordinated policy %q: %w", policyRule.Name, stderrors.Join(err, holdErr))
		}
		ruleMaxUnavailable = ptr.To(canonical)
	}

	// The roles that are under controlled by this coordination.
	coordinationRoles := sets.New[string]()
	for _, role := range policyRule.Roles {
		if replicas := utils.GetRoleReplicasV2(rbg, role); replicas > 0 {
			coordinationRoles.Insert(role)
		}
	}

	// finalPartitions holds the user-set partition per role, and maxUpdatedFromPartition
	// how far that partition lets each role be updated. The release decision inside
	// calculateNextRollingTarget needs the second map: a follower pinned by a partition
	// keeps a planned target above its observed count without ever reaching it.
	finalPartitions := make(map[string]int32, len(coordinationRoles))
	maxUpdatedFromPartition := make(map[string]int32, len(coordinationRoles))

	if effectivePartitions == nil {
		partitions, _, err := effectiveRolePartitions(rbg, []workloadsv1alpha2.CoordinatedPolicyRule{*policyRule}, scalingTargets)
		if err != nil {
			// The rule's own roles are the ones the error scopes to, so the whole rule holds.
			return nil, err
		}
		effectivePartitions = partitions
	}
	for roleName := range coordinationRoles {
		// The role renders at the coordinated scaling target, so the ceiling the release
		// decision uses is derived from that count: spec replicas minus the partition lets
		// the release wait for progress the rendered workload cannot make.
		rendered := renderedReplicas(rbg, roleName, scalingTargets)
		partition := effectivePartitions[roleName]
		if rendered > 0 {
			partition = min(partition, rendered)
			maxUpdatedFromPartition[roleName] = max(rendered-partition, 0)
		}
		finalPartitions[roleName] = partition
	}

	// Initialize the maxUnavailable and partition.
	strategyRollingUpdate := make(map[string]workloadsv1alpha2.RollingUpdate, len(rbg.Spec.Roles))
	for _, role := range rbg.Spec.Roles {
		if !coordinationRoles.Has(role.Name) {
			continue
		}
		strategy := workloadsv1alpha2.RollingUpdate{}
		if role.RolloutStrategy != nil && role.RolloutStrategy.RollingUpdate != nil {
			strategy = *(role.RolloutStrategy.RollingUpdate.DeepCopy())
		}
		if ruleMaxUnavailable != nil {
			strategy.MaxUnavailable = ruleMaxUnavailable
		}
		if policyRule.Strategy.RollingUpdate.Partition != nil {
			rendered := renderedReplicas(rbg, role.Name, scalingTargets)
			partition, err := utils.CalculatePartitionReplicas(policyRule.Strategy.RollingUpdate.Partition, &rendered)
			if err != nil {
				return nil, err
			}
			strategy.Partition = ptr.To(intstr.FromInt32(int32(partition)))
		}
		strategyRollingUpdate[role.Name] = strategy
	}

	// Calculate the next rolling target based on maxSkew.
	nextRollingTarget, err := calculateNextRollingTargetFromPolicy(rbg, policyRule, roleStatuses, coordinationRoles, maxUpdatedFromPartition, scalingTargets)
	if err != nil {
		// Hold this rule's roles where they are rather than letting them render with no
		// partition, which would roll them in parallel with no skew bound at all. The
		// other rules and the rest of the reconcile carry on.
		updatedReplicas := make(map[string]int32, len(roleStatuses))
		for _, status := range roleStatuses {
			updatedReplicas[status.Name] = status.UpdatedReplicas
		}
		heldStrategies := make(map[string]workloadsv1alpha2.RollingUpdate, len(coordinationRoles))
		var holdErrs []error
		// Iterate in sorted order: the joined error becomes the warning signature, and a set's
		// iteration order would make the text differ between reconciles and defeat the dedup.
		roleNames := coordinationRoles.UnsortedList()
		sort.Strings(roleNames)
		for _, roleName := range roleNames {
			heldStrategy, holdErr := holdStrategy(
				roleName,
				strategyRollingUpdate[roleName],
				renderedReplicas(rbg, roleName, scalingTargets),
				updatedReplicas[roleName],
			)
			if holdErr != nil {
				holdErrs = append(holdErrs, holdErr)
				continue
			}
			heldStrategies[roleName] = heldStrategy
		}
		return heldStrategies, fmt.Errorf("coordinated policy %q: %w", policyRule.Name, stderrors.Join(append([]error{err}, holdErrs...)...))
	}

	// Calculate the partition based one the next rolling target.
	for _, role := range rbg.Spec.Roles {
		if !coordinationRoles.Has(role.Name) {
			continue
		}
		updatedTarget, ok := nextRollingTarget[role.Name]
		if !ok {
			continue
		}
		strategy := strategyRollingUpdate[role.Name]

		// finalPartition is the user-settings target partition that should be respected by any coordination.
		finalPartition := finalPartitions[role.Name]

		// stepPartition is the calculated partition based on the maxSkew. It is measured
		// against the replica count the role will render with, so a scaling target below the
		// spec count does not pin the whole role: a partition at or above the rendered count
		// reverses a partially updated rollout instead of pausing it.
		rendered := renderedReplicas(rbg, role.Name, scalingTargets)
		if rendered <= 0 {
			continue
		}
		stepPartition := max(rendered-updatedTarget, 0)
		strategy.Partition = ptr.To(intstr.FromInt32(min(max(stepPartition, finalPartition), rendered)))
		strategyRollingUpdate[role.Name] = strategy
	}
	return strategyRollingUpdate, nil
}

func calculateNextRollingTargetFromPolicy(rbg *workloadsv1alpha2.RoleBasedGroup,
	policyRule *workloadsv1alpha2.CoordinatedPolicyRule,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	coordinationRoles sets.Set[string],
	maxUpdated map[string]int32,
	scalingTargets map[string]int32,
) (map[string]int32, error) {
	// single role no need coordination for skew, just return
	if policyRule.Strategy.RollingUpdate == nil ||
		policyRule.Strategy.RollingUpdate.MaxSkew == nil ||
		len(policyRule.Roles) <= 1 {
		return nil, nil
	}

	var (
		desiredReplicas = make(map[string]int32, len(policyRule.Roles))
		updatedReplicas = make(map[string]int32, len(policyRule.Roles))
		readyReplicas   = make(map[string]int32, len(policyRule.Roles))
	)

	// initialize the desired & updated replicas of each role
	for _, role := range rbg.Spec.Roles {
		if !coordinationRoles.Has(role.Name) {
			continue
		}
		// The band is a share of what the role renders with, so the desired count has to be
		// the rendered count: against spec replicas a scaling target below spec resolves the
		// follower bound to more replicas than the role runs and lets it roll in full.
		rendered := renderedReplicas(rbg, role.Name, scalingTargets)
		if rendered <= 0 {
			// Coordinated scaling can hold a role at zero. A zero desired count divides to NaN
			// in getFastestAndSlowestRole, which makes the slowest-role pick depend on map
			// iteration order, so such a role takes no part in the band at all.
			continue
		}
		desiredReplicas[role.Name] = rendered
	}
	for _, status := range roleStatuses {
		if !coordinationRoles.Has(status.Name) {
			continue
		}
		readyReplicas[status.Name] = status.ReadyReplicas
		updatedReplicas[status.Name] = status.UpdatedReplicas
	}

	// The band runs over the roles that actually render. Leaving a zero-rendered role in the
	// set is not enough to skip its desired count: the ratio loop would still divide by the
	// missing count, and the tie-break would make it the fastest reference, so the bound would
	// collapse and drop the skew band for every other role in the rule.
	//
	// A rule left with one rendered role gets no skew-derived target, which is what a one-role
	// rule gets: there is no second progress to measure a band against, so nothing bounds the
	// surviving role's step. It still renders with the rule's canonical maxUnavailable, and that
	// budget is what feeds the reported aggregate, so dropping the band does not change the
	// rule's blast radius. Coordination is therefore suspended for a two-role rule while the
	// other role is held at zero.
	bandRoles := sets.New[string]()
	for roleName := range desiredReplicas {
		bandRoles.Insert(roleName)
	}

	return calculateNextRollingTarget(policyRule.Strategy.RollingUpdate.MaxSkew, bandRoles, desiredReplicas, updatedReplicas, readyReplicas, maxUpdated, policyRule.Strategy.RollingUpdate.ParallelAdvance)
}

func calculateNextRollingTarget(
	maxSkew *intstr.IntOrString,
	coordinationRoles sets.Set[string],
	desiredReplicas, updatedReplicas, readyReplicas, maxUpdated map[string]int32,
	parallelAdvance bool,
) (map[string]int32, error) {

	// Get the fastest and slowest role in this coordination roles, to ensure the skew between them is not larger than maxSkew.
	fastestRole, slowestRole := getFastestAndSlowestRole(coordinationRoles, desiredReplicas, updatedReplicas)
	if fastestRole == "" || slowestRole == "" {
		return nil, nil
	}

	// Initialize the rolling target for each role.
	rollingTarget := make(map[string]int32, coordinationRoles.Len())
	for role := range coordinationRoles {
		rollingTarget[role] = updatedReplicas[role]
	}

	// maxSkew arrives as the API type, so the helpers below take it as it is: an
	// absolute value stays a replica count and a percentage stays a percentage. A quoted
	// number is a replica count too, and anything unparseable stops the round rather than
	// resolving to zero.
	maxSkewValue, err := canonicalMaxSkew(*maxSkew)
	if err != nil {
		return nil, err
	}

	// Get the max skew with absolute value, we assume the maxSkew must >= 1 so that cannot block the entire upgrade.
	maxSkewReplicas, err := utils.ParseIntStrAsNonZero(maxSkewValue, desiredReplicas[slowestRole])
	if err != nil {
		return nil, err
	}

	// The following codes calculate the next rolling target step for the slowest role under the constraint of maxSkew condition.
	// We choose the fastest role as the reference, so we can get the balance threshold between the fastest and the slowest.
	lowerBound, upperBound, err := calculateCoordinationUpdatedReplicasBound(maxSkewValue, updatedReplicas[fastestRole], desiredReplicas[fastestRole], desiredReplicas[slowestRole])
	if err != nil {
		return nil, err
	}
	balanceThreshold := (lowerBound + upperBound + 1) >> 1
	distance2Balance := max(balanceThreshold-updatedReplicas[slowestRole], 0)

	// Due to the synchronization between rbg and workloads, the rbg may not get the least updatedReplicas correctly here.
	// We add maxSkew/2 to the next rolling step to make sure the skew is not too large.
	nextRollingStep := max(distance2Balance, maxSkewReplicas>>1)
	if nextRollingStep == 0 && updatedReplicas[slowestRole] < desiredReplicas[slowestRole] {
		nextRollingStep = 1
	}

	// If balance reached and the fastest role is ready, we add 1 to the next rolling step to make sure the slowest role is updated.
	if readyReplicas[fastestRole] == desiredReplicas[fastestRole] {
		nextRollingStep = max(nextRollingStep, 1)
	}

	// The next rolling target = current rolling target + next rolling step.
	// `upperBound + 1` is used for limiting the maximum rolling steps in some corner cases,
	// and covers the rounding the percentage form does to whole replicas. An integer
	// maxSkew is an exact replica count, so it gets no extra replica.
	upperLimit := upperBound + 1
	if maxSkewValue.Type == intstr.Int {
		upperLimit = upperBound
	}
	// The slowest role is the one behind by progress ratio, which can still be ahead by
	// count: with 1000 and 10 desired replicas, 100 updated is 10% and 9 updated is 90%.
	// The bound is measured from the fastest role, so it can sit below what the slowest
	// role already reached, and a target below that would roll the role backwards and
	// then hold every other role at its current count. The skew bound never moves a target
	// backwards; a partition the user raises mid-rollout still can, because capByPartition
	// applies the new pin below the observed count and the role then rolls updated instances
	// back to honor it.
	rollingTarget[slowestRole] = max(min(updatedReplicas[slowestRole]+nextRollingStep, upperLimit), updatedReplicas[slowestRole])
	rollingTarget[slowestRole] = capByPartition(rollingTarget[slowestRole], maxUpdated, slowestRole)

	// Advance every other role to the highest replica count the skew still allows
	// against the slowest role's observed progress. Advancing only the slowest
	// role costs up to one reconcile per replica in the coordination, since a
	// round can move it by a single replica; the roles ahead of it can move in the
	// same round as long as the progress difference stays inside maxSkew.
	//
	// The bound uses the slowest role's updatedReplicas, not its target for this
	// round, so a slowest role whose workload has not progressed still holds the
	// others back: maxSkew has to constrain observed progress, not the plan.
	//
	// Because every coordinated role advances in the same round, each role's own
	// maxUnavailable applies concurrently: the aggregate that can be unavailable at
	// once is the sum of each role's resolved maxUnavailable, not a single budget for
	// the coordination. doc/features/coordinated-policy.md states that for operators.
	// The loop runs even when the slowest role itself cannot move: its bound is measured
	// from that role's observed count, so a role that is behind by count can catch up
	// without taking the others past the skew.
	//
	// It runs only when the rule opts into parallelAdvance. Without the opt-in a round moves the
	// slowest role and nothing else, so the aggregate disruption stays one role's maxUnavailable
	// at a time. That is the pacing every earlier release had, but this release does change how
	// partitions, ceilings and the release are resolved for a policy that never sets the field:
	// the upgrade notes in doc/features/coordinated-policy.md list those changes.
	if parallelAdvance {
		for role := range coordinationRoles {
			if role == slowestRole || updatedReplicas[role] >= desiredReplicas[role] {
				continue
			}
			_, roleUpper, err := calculateCoordinationUpdatedReplicasBound(
				maxSkewValue, updatedReplicas[slowestRole],
				desiredReplicas[slowestRole], desiredReplicas[role])
			if err != nil {
				return nil, err
			}
			roleUpper = capByPartition(roleUpper, maxUpdated, role)
			if roleUpper > rollingTarget[role] {
				rollingTarget[role] = min(roleUpper, desiredReplicas[role])
			}
		}
	}

	// A count band can be unreachable from the current state: with 50 replicas of skew, a
	// 1000 replica role at 100 is 91 pods ahead of a 10 replica role at 9, and the
	// trailing role can only reach 10, so waiting can never close the gap. Release the
	// slowest role once no other role advances this round, which counts both a role
	// already at its desired replicas and a role held by its own ceiling as not
	// advancing. Waiting only for "every other role is at desired" is not enough with
	// three roles: prefill at 100 of 1000, encoder at 200 of 400 and decode at 9 of 10
	// leaves prefill held at 100 by its band from decode and encoder held at 200 by its
	// ceiling from prefill's observed count, and once decode reaches 10 neither of them
	// can move, because each ceiling is measured from the other's observed count.
	// The comparison is against this round's target, not against whether a role could move if
	// the band let it: a role held by the band from the slowest role's observed count has
	// progress of its own but no reachable target, and treating it as advancing keeps the
	// three-role case above stuck for ever. In default mode no follower moves in a round, so
	// this branch fires as soon as the slowest role is blocked; that is the documented
	// default-mode reading, and the release is what lets such a rollout finish at all.
	anyOtherRoleAdvanced := false
	for role := range coordinationRoles {
		if role != slowestRole && rollingTarget[role] > updatedReplicas[role] {
			anyOtherRoleAdvanced = true
			break
		}
	}
	// The release is not gated on parallelAdvance: a role pinned by its own partition can never
	// advance, in either mode, so the slowest role has to be let through or the rollout stops
	// for good. That does change default-mode pacing for objects that never set the field, which
	// test/e2e/upgrade/profile.go records as an accepted interpretation change, with
	// Test_calculateNextRollingTarget_DefaultModeNeverMovesBackwards pinning the floor that goes
	// with it.
	if !anyOtherRoleAdvanced &&
		rollingTarget[slowestRole] == updatedReplicas[slowestRole] &&
		updatedReplicas[slowestRole] < desiredReplicas[slowestRole] {
		rollingTarget[slowestRole] = min(updatedReplicas[slowestRole]+nextRollingStep, desiredReplicas[slowestRole])
		rollingTarget[slowestRole] = capByPartition(rollingTarget[slowestRole], maxUpdated, slowestRole)
	}
	return rollingTarget, nil
}

func getFastestAndSlowestRole(coordinationRoles sets.Set[string], desiredReplicas, updatedReplicas map[string]int32) (string, string) {
	if coordinationRoles.Len() <= 1 {
		return "", ""
	}
	rollingRatio := make(map[string]float64, coordinationRoles.Len())
	for role := range coordinationRoles {
		roleUpdatedRatio := float64(updatedReplicas[role]) / float64(desiredReplicas[role])
		rollingRatio[role] = roleUpdatedRatio
	}
	roles := coordinationRoles.UnsortedList()
	sort.Slice(roles, func(i, j int) bool {
		if utils.ABSFloat64(rollingRatio[roles[i]]-rollingRatio[roles[j]]) > 1e-6 {
			return rollingRatio[roles[i]] < rollingRatio[roles[j]]
		}
		if desiredReplicas[roles[i]] != desiredReplicas[roles[j]] {
			return desiredReplicas[roles[i]] > desiredReplicas[roles[j]]
		}
		// Equal progress and equal size would otherwise leave the pick to map iteration order,
		// and the pacing decision with it: two roles that start a rollout together are exactly
		// this case.
		return roles[i] < roles[j]
	})
	return roles[coordinationRoles.Len()-1], roles[0]
}

// coordinationMaxUnavailablePods is the number of pods that can be unavailable at once for a
// coordination whose rules enable parallelAdvance: the sum, over those rules, of each role's
// resolved maxUnavailable. It is the number doc/features/coordinated-policy.md describes, and
// it is only meaningful for the rules that actually roll their roles together, so a rule that
// keeps the default contributes nothing. A role resolves against the count it renders with, and
// a role that sets no maxUnavailable anywhere resolves to the RoleInstanceSet default the child
// itself would use, so the number matches what the children actually roll with. An unreadable
// maxUnavailable resolves to that default here rather than being left out: the reconciler holds
// the rule before it renders, so this is only read for a policy whose values it can parse, and
// counting the default keeps the sum consistent with resolvedMaxUnavailable.
//
// mergedStrategies is the map CalculateRollingUpdateForAllCoordination returns, so the reported
// number reads the same merge the renderer applies. Deriving it here from the rules instead was a
// second implementation of that merge, and every divergence between the two showed up as a wrong
// number in status.
func coordinationMaxUnavailablePods(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policy *workloadsv1alpha2.CoordinatedPolicy,
	mergedStrategies map[string]workloadsv1alpha2.RollingUpdate,
	scalingTargets map[string]int32,
) int32 {
	if rbg == nil || policy == nil {
		return 0
	}
	// Only roles that a rule with parallelAdvance rolls together contribute. A rule that keeps
	// the default pacing advances one role per round, so the field reports the opt-in blast
	// radius only: two default rules that each advance one role in the same round can still take
	// Pods down concurrently while this number reads 0. Counting them here would report a number
	// the opt-in does not describe, so the field's documentation states the scope instead.
	covered := sets.New[string]()
	for i := range policy.Spec.Policies {
		rule := &policy.Spec.Policies[i]
		if rule.Strategy.RollingUpdate == nil || !rule.Strategy.RollingUpdate.ParallelAdvance || len(rule.Roles) <= 1 {
			continue
		}
		covered.Insert(rule.Roles...)
	}

	var total int64
	for roleName := range covered {
		replicas := renderedReplicas(rbg, roleName, scalingTargets)
		if replicas <= 0 {
			continue
		}
		// Resolve the value from the strategy the child actually renders, which is the merge of
		// every rule naming the role and keeps the smaller maxUnavailable. Reading the parallel
		// rule alone would report a role's parallel allowance while a sequential rule sharing it
		// is what caps the rollout. A covered role the renderer returned no strategy for falls
		// back to the role's own settings, which is what the child renders then.
		strategy, ok := mergedStrategies[roleName]
		if !ok {
			strategy = roleRollingUpdate(rbg, roleName)
		}
		// Resolve the value through the same helper the merge uses, so an unset maxUnavailable is
		// the RoleInstanceSet default the child falls back to and an unreadable or negative one
		// does not silently contribute zero or subtract from the total. Skipping the role would
		// report 0 for a child that can take 10% down.
		resolved := resolvedMaxUnavailable(strategy.MaxUnavailable)
		maxUnavailable := &resolved
		// The child rounds a percentage maxUnavailable up only when it has no surge allowance
		// (see calculateDiffsWithExpectation), so mirror that: always rounding up here would
		// report 2 where a child with maxSurge allows 1.
		// The two children read a negative allowance differently. The stateful child clamps it to
		// zero, then rounds up and floors the budget to one instance, while the stateless child
		// keeps the negative value, rounds down and has no floor. Only a zero allowance rounds up
		// for both, so a negative one follows the pattern of the role it belongs to.
		roundUp := true
		if strategy.MaxSurge != nil {
			surge, surgeErr := intstr.GetScaledValueFromIntOrPercent(strategy.MaxSurge, int(replicas), true)
			if surgeErr == nil {
				roundUp = surge == 0 || (surge < 0 && roleIsStateful(rbg, roleName))
			}
		}
		value, err := intstr.GetScaledValueFromIntOrPercent(maxUnavailable, int(replicas), roundUp)
		if err != nil {
			continue
		}
		// A role cannot take down more Pods than it renders, and admission accepts counts close
		// to the int32 limit, so clamp the instance budget to the rendered count before it turns
		// into Pods. The field is a Pod count, and a leader-worker or custom-components replica
		// renders several Pods, so an instance count under-reports the blast radius of those
		// roles. The sum is accumulated in int64 and clamped on the way out: two roles at
		// maxUnavailable 2000000000 would otherwise wrap the field to a wrong or negative number.
		instances := int32(min(value, int(replicas)))
		total += coordinationRolePodBudget(rbg, roleName, instances, roundUp)
	}
	if total > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(total)
}

// roleIsStateful reports whether the named role renders a stateful RoleInstanceSet. A role the
// spec does not name is not treated as stateful here.
func roleIsStateful(rbg *workloadsv1alpha2.RoleBasedGroup, roleName string) bool {
	for i := range rbg.Spec.Roles {
		if rbg.Spec.Roles[i].Name == roleName {
			return workloadsv1alpha2.IsStatefulRole(&rbg.Spec.Roles[i])
		}
	}
	return false
}

// coordinationRolePodBudget applies the stateful child's no-surge floor, then
// converts the resolved instance budget to Pods. Stateless roles keep their
// resolved budget, including zero.
func coordinationRolePodBudget(rbg *workloadsv1alpha2.RoleBasedGroup, roleName string, instances int32, noSurge bool) int64 {
	for i := range rbg.Spec.Roles {
		role := &rbg.Spec.Roles[i]
		if role.Name != roleName {
			continue
		}
		if noSurge && workloadsv1alpha2.IsStatefulRole(role) {
			instances = max(instances, 1)
		}
		// The product is computed in int64: a schema-valid role can render two billion
		// instances, and multiplying that by a leader-worker size in int32 wraps negative
		// before the caller's clamp can see it.
		return int64(instances) * int64(max(workloadsv1alpha2.ComputeSubGroupSize(role), 1))
	}
	return int64(instances)
}

// roleRollingUpdate returns a copy of the role's own rolling update strategy, which is what
// every rule starts from before it applies its own maxUnavailable.
func roleRollingUpdate(rbg *workloadsv1alpha2.RoleBasedGroup, roleName string) workloadsv1alpha2.RollingUpdate {
	strategy := workloadsv1alpha2.RollingUpdate{}
	for _, role := range rbg.Spec.Roles {
		if role.Name == roleName && role.RolloutStrategy != nil && role.RolloutStrategy.RollingUpdate != nil {
			strategy = *(role.RolloutStrategy.RollingUpdate.DeepCopy())
			break
		}
	}
	return strategy
}

// mergeStrategyRollingUpdate merges the strategies of two coordination rules,
// keeping the smaller maxUnavailable and the larger partition for a role both
// rules control. Values are scaled against the role's replicas, so an integer
// and a percentage compare by the number of replicas they stand for. An unset
// maxUnavailable is not "no limit": it compares as the RoleInstanceSet default
// the child falls back to, so a rule that asks for less still wins the merge.
func mergeStrategyRollingUpdate(rbg *workloadsv1alpha2.RoleBasedGroup,
	strategiesA, strategiesB map[string]workloadsv1alpha2.RollingUpdate,
	scalingTargets map[string]int32) map[string]workloadsv1alpha2.RollingUpdate {
	merged := make(map[string]workloadsv1alpha2.RollingUpdate, len(strategiesA))
	for role, strategyA := range strategiesA {
		merged[role] = strategyA
	}
	for role, strategyB := range strategiesB {
		strategyA, ok := merged[role]
		if !ok {
			merged[role] = strategyB
			continue
		}
		// The rules resolved their partitions against the count the role renders with, so the
		// comparison between two of them has to use that same basis: against spec replicas a
		// scaling target below spec can keep a partition the rendered count would not.
		replicas := int(renderedReplicas(rbg, role, scalingTargets))
		// GetScaledValueFromIntOrPercent reads nil as zero, so comparing the raw fields would
		// let an unset side win and keep the default while a rule asked for less. Resolve both
		// sides to the value the child rolls with before comparing.
		resolvedA, resolvedB := resolvedMaxUnavailable(strategyA.MaxUnavailable), resolvedMaxUnavailable(strategyB.MaxUnavailable)
		maxUnavailableA, _ := intstr.GetScaledValueFromIntOrPercent(&resolvedA, replicas, true)
		maxUnavailableB, _ := intstr.GetScaledValueFromIntOrPercent(&resolvedB, replicas, true)
		if maxUnavailableA > maxUnavailableB {
			strategyA.MaxUnavailable = strategyB.MaxUnavailable
		}

		partitionA, partitionB := 0, 0
		if strategyA.Partition != nil {
			partitionA, _ = intstr.GetScaledValueFromIntOrPercent(strategyA.Partition, replicas, true)
		}
		if strategyB.Partition != nil {
			partitionB, _ = intstr.GetScaledValueFromIntOrPercent(strategyB.Partition, replicas, true)
		}
		if partitionA < partitionB {
			strategyA.Partition = strategyB.Partition
		}
		merged[role] = strategyA
	}
	return merged
}

// capByPartition limits a target to what the role's user-set partition actually lets it
// reach. The caller keeps the larger of the computed step partition and the user's
// partition, so a role pinned by the user never gets past desired minus that partition;
// planning past it would keep the release decision waiting on progress that can never
// happen. A nil map means no partition is set for any role.
func capByPartition(target int32, maxUpdated map[string]int32, role string) int32 {
	ceiling, ok := maxUpdated[role]
	if !ok {
		return target
	}
	return min(target, ceiling)
}

// resolvedMaxUnavailable is the value to compare a role's budget with. An unset maxUnavailable is
// the RoleInstanceSet default the child falls back to, not "no limit":
// GetScaledValueFromIntOrPercent reads nil as zero, so comparing the raw field would let an unset
// side win. A set-but-unreadable value is compared as that same default even though the child
// resolves one it cannot parse to zero, because a rule's unreadable maxUnavailable holds the rule
// before its strategy merges and only a role-level value can arrive here.
func resolvedMaxUnavailable(maxUnavailable *intstr.IntOrString) intstr.IntOrString {
	if maxUnavailable != nil {
		if resolved, err := canonicalCountOrPercent(*maxUnavailable, "maxUnavailable"); err == nil {
			return resolved
		}
	}
	return intstr.FromString(workloadsv1alpha2.DefaultRoleInstanceSetMaxUnavailable)
}

// canonicalMaxSkew turns the quoted numeric form of maxSkew into the count form the
// helpers below understand.
func canonicalMaxSkew(maxSkew intstr.IntOrString) (intstr.IntOrString, error) {
	return canonicalCountOrPercent(maxSkew, "maxSkew")
}

// canonicalCountOrPercent turns the quoted numeric form of a coordination value into the form
// the helpers below understand. The CRD accepts a count as an IntOrString string, and the
// percentage path rejects a string without a percent sign, so without this the value silently
// resolved to zero. A quoted percentage stays a percentage, and anything else, including a
// negative count, is an error rather than a silent zero.
//
// The value is parsed exactly as written, with no trimming. The raw string is what gets
// rendered into the child, and the child does not trim either: the stateless child drops the
// parse error and rolls with a budget of 0, and the stateful child fails its reconcile. A
// padded value such as " 5" therefore has to fail here, where the rule is held and the warning
// names it, rather than pass a lenient check and freeze the rollout silently.
func canonicalCountOrPercent(value intstr.IntOrString, field string) (intstr.IntOrString, error) {
	if value.Type != intstr.String {
		if value.Type == intstr.Int && value.IntVal < 0 {
			return value, fmt.Errorf("%s %q must not be negative", field, value.String())
		}
		return value, nil
	}
	raw := value.StrVal
	if parsed, err := strconv.ParseInt(raw, 10, 32); err == nil {
		if parsed < 0 {
			return value, fmt.Errorf("%s %q must not be negative", field, value.StrVal)
		}
		return intstr.FromInt32(int32(parsed)), nil
	}
	if strings.HasSuffix(raw, "%") {
		percent, err := strconv.ParseInt(strings.TrimSuffix(raw, "%"), 10, 32)
		if err != nil {
			return value, fmt.Errorf("%s %q is not a percentage", field, value.StrVal)
		}
		if percent < 0 {
			return value, fmt.Errorf("%s %q must not be negative", field, value.StrVal)
		}
		return intstr.FromString(raw), nil
	}
	return value, fmt.Errorf("%s %q is neither a replica count nor a percentage", field, value.StrVal)
}

// calculateCoordinationUpdatedReplicasBound calculate the updated replicas bound for the request role based on the reference role.
// An absolute maxSkew is a replica count, so it bounds the difference in updated replicas
// directly. A percentage is relative to each role's own desired replicas, and for that
// form the bound is derived as follows:
// Explanation:
// a = updated replicas of the given reference role
// x = updated replicas of the role we want to calculate
// b = desired replicas of the given reference role
// d = desired replicas of the role we want to calculate
// s = allowed percentage max-skew
//
// So we should have the following condition and result:
// a/b - x/d <= s/100
// x/d - a/b <= s/100
// => (100*a*d - s*b*d) / (100*b) <= x <= (100*a*d + s*b*d) / (100*b)
func calculateCoordinationUpdatedReplicasBound(maxSkew intstr.IntOrString, refUpdated, refDesired, requestDesired int32) (int32, int32, error) {
	if refDesired == 0 {
		return 0, 0, nil
	}

	// An absolute maxSkew is a count of updated replicas, not a share of the desired replicas: the
	// request role may sit at most that many updated replicas ahead of or behind the
	// reference role, whatever the two roles' desired counts are.
	if maxSkew.Type == intstr.Int {
		skew := int64(max(maxSkew.IntVal, 0))
		lower := max(int64(refUpdated)-skew, 0)
		// Clamp before the cast: a maxSkew near math.MaxInt32 would wrap to a negative
		// int32 and silently stop followers advancing on a band that should be unbounded.
		upper := min(int64(refUpdated)+skew, math.MaxInt32)
		return int32(lower), int32(upper), nil
	}

	// We present maxSkew as a percentage using fraction, e.g., 10/100 for 10%.
	maxSkewPercent, err := intstr.GetScaledValueFromIntOrPercent(&maxSkew, 100, true)
	if err != nil {
		return 0, 0, fmt.Errorf("resolve maxSkew %q: %w", maxSkew.String(), err)
	}

	// using int64 to avoid overflow and to maintain precision
	a := int64(refUpdated)
	b := int64(refDesired)
	d := int64(requestDesired)
	s := int64(maxSkewPercent)

	// handle the case where `A % B != 0`, we use rounding to the nearest integer to get the result.
	lower := math.Round(float64(max(100*a*d-s*b*d, 0)) / float64(100*b))
	upper := math.Round(float64(max(s*b*d+100*a*d, 0)) / float64(100*b))
	return int32(lower), int32(upper), nil
}

// DiscoveryConfigMapPredicate enqueues only ConfigMap deletion. Creation and
// updates are produced by the RBG reconciler itself, so enqueueing them would
// create unnecessary feedback. Deletion is the event the controller otherwise
// cannot observe after an RBG has settled.
func discoveryConfigMapPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool {
			return false
		},
		UpdateFunc: func(event.UpdateEvent) bool {
			return false
		},
		DeleteFunc: func(event.DeleteEvent) bool {
			return true
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}

func RBGPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			_, ok := e.Object.(*workloadsv1alpha2.RoleBasedGroup)
			if ok {
				ctrl.Log.Info("enqueue: rbg create event", "rbg", klog.KObj(e.Object))
				return true
			}
			return false
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRbg, ok1 := e.ObjectOld.(*workloadsv1alpha2.RoleBasedGroup)
			newRbg, ok2 := e.ObjectNew.(*workloadsv1alpha2.RoleBasedGroup)
			if ok1 && ok2 {
				if !reflect.DeepEqual(oldRbg.Spec, newRbg.Spec) ||
					!reflect.DeepEqual(oldRbg.Annotations, newRbg.Annotations) ||
					!reflect.DeepEqual(oldRbg.Labels, newRbg.Labels) {
					ctrl.Log.Info("enqueue: rbg update event", "rbg", klog.KObj(e.ObjectOld))
					return true
				}
			}
			return false
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			_, ok := e.Object.(*workloadsv1alpha2.RoleBasedGroup)
			if ok {
				ctrl.Log.Info("enqueue: rbg delete event", "rbg", klog.KObj(e.Object))
				return true
			}
			return false
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
	}
}

func WorkloadPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			// ignore workload create event
			return false
		},
		UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
			ctrl.Log.V(1).Info(
				fmt.Sprintf(
					"enter workload.onUpdateFunc, %s/%s, type: %T",
					e.ObjectNew.GetNamespace(), e.ObjectNew.GetName(), e.ObjectNew,
				),
			)
			// Defensive check for nil objects
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}

			targetGVK := utils.GetRbgGVK()
			oldOwned := hasValidOwnerRef(e.ObjectOld, targetGVK)
			newOwned := hasValidOwnerRef(e.ObjectNew, targetGVK)
			if _, ok := e.ObjectNew.(*workloadsv1alpha2.RoleInstanceSet); ok && (oldOwned || newOwned) {
				// Ownership is an input to RBG's status aggregation. Enqueue
				// adoption and release even if the RIS spec and status are unchanged.
				if !reflect.DeepEqual(metav1.GetControllerOfNoCopy(e.ObjectOld), metav1.GetControllerOfNoCopy(e.ObjectNew)) {
					return true
				}
			}
			if !oldOwned || !newOwned {
				return false
			}

			// Check if the workload needs to be reconciled
			equal, err := reconciler.WorkloadEqual(e.ObjectOld, e.ObjectNew)
			if err != nil {
				ctrl.Log.Info(
					"enqueue: workload update event",
					"rbg", klog.KObj(e.ObjectOld), "diff", err.Error(),
				)
			}
			return !equal
		},
		DeleteFunc: func(e event.TypedDeleteEvent[client.Object]) bool {
			// Ignore objects without valid OwnerReferences
			if e.Object == nil || !hasValidOwnerRef(e.Object, utils.GetRbgGVK()) {
				return false
			}

			ctrl.Log.Info("enqueue: workload delete event", "rbg", klog.KObj(e.Object))
			return true
		},
		GenericFunc: func(e event.TypedGenericEvent[client.Object]) bool {
			return false
		},
	}
}

// hasValidOwnerRef checks if the object has valid OwnerReferences matching target GVK
// Returns true only when:
// 1. Object has non-empty OwnerReferences
// 2. At least one OwnerReference matches target GroupVersionKind
func hasValidOwnerRef(obj client.Object, targetGVK schema.GroupVersionKind) bool {
	refs := obj.GetOwnerReferences()
	if len(refs) == 0 {
		return false
	}
	return utils.CheckOwnerReference(refs, targetGVK)
}
