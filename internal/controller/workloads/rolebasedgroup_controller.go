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
	risutils "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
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
	expectedRolesRevisionHash, expectedTemplateHashes, err := r.handleRevisions(ctx, rbg)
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
	roleStatuses, children, err := r.constructAndUpdateRoleStatuses(ctx, rbg, expectedRolesRevisionHash, entryBlockers)
	if err != nil {
		return reconcileStatusError(ctx, err)
	}

	// Step 4: Calculate coordination strategies for scaling and rolling update
	// Coordination configuration is now fetched from CoordinatedPolicy CR with the same name/namespace.
	// The gang strategy is resolved first: raising the scaling targets to the gang minimum
	// has to happen before the rolling update strategies are computed, because a role is
	// rendered with its scaling target rather than its spec replicas.
	ctx, gangStrategy, gangErr := gangcommon.ResolveGangStrategy(ctx, r.client, rbg)
	plan, err := r.handleCoordinationStrategies(ctx, rbg, roleStatuses, children, gangStrategy, expectedRolesRevisionHash, expectedTemplateHashes)
	if err != nil {
		return ctrl.Result{}, err
	}
	scalingTargets, rollingUpdateStrategies := plan.scalingTargets, plan.strategies

	// Step 6: Reconcile PodGroup for gang scheduling.
	if gangErr == nil {
		gangErr = r.reconcilePodGroup(ctx, rbg, gangStrategy)
	}
	if gangErr != nil && !gangcommon.IsIncompatibleGangConfig(gangErr) {
		r.recorder.Event(rbg, corev1.EventTypeWarning, FailedReconcilePodGroup, gangErr.Error())
		return ctrl.Result{}, gangErr
	}
	if err := r.setGangConfiguredCondition(ctx, rbg, gangStrategy, gangErr); err != nil {
		return reconcileStatusError(ctx, err)
	}
	if gangErr != nil {
		return r.handleIncompatibleGangConfig(ctx, rbg, entryBlockers, gangErr)
	}

	// Step 7: Reconcile roles. Even a failed role must not prevent cleanup of
	// workloads removed from the spec.
	// KEP-531: render outcomes are warning events only, never conditions
	// (a status condition is future work); the resolver and the render
	// passes emit their events at the failure site, so the error simply
	// fails the reconcile.
	roleErr := r.reconcileRoles(ctx, rbg, expectedRolesRevisionHash, scalingTargets, rollingUpdateStrategies)
	// KEP-502: report operation failures as blockers without counting conflicts. A failed role
	// reconcile is reported here so it cannot stop gang scheduling or orphan cleanup; finishReconcile
	// joins it the way it joins Step 3's status error.
	statusErr := r.reportRoleReconcileOutcome(
		ctx, rbg, stderrors.Join(roleErr, discoveryConfigErr),
		roleStatuses, expectedRolesRevisionHash, entryBlockers,
	)

	// Step 8: Cleanup orphaned resources.
	operationErr := stderrors.Join(roleErr, r.cleanup(ctx, rbg), discoveryConfigErr)
	result, finishErr := r.finishReconcile(ctx, rbg, expectedRolesRevisionHash, operationErr, statusErr)
	if finishErr == nil && result.IsZero() && revisionLabelsPending(children, expectedRolesRevisionHash) {
		// This pass re-rendered a child whose role-revision label was not the one it now writes. That
		// rewrite is a label-only change, and WorkloadPredicate filters those, so nothing would run
		// the pass that can read the repaired label: a role held because the retained history no
		// longer describes its child's revision would stay held for ever. One requeue is enough;
		// once the child carries the expected label the condition is gone.
		result.RequeueAfter = revisionLabelRequeue
	}
	return result, finishErr
}

// revisionLabelRequeue is how long to wait before re-reading a child whose role-revision label this
// pass rewrote. It is long enough for the child update to land and short enough that a held rollout
// resumes in the same round of reconciles.
const revisionLabelRequeue = 2 * time.Second

// revisionLabelsPending reports whether any child still carries a role-revision label other than the
// one this pass writes, which is what makes the pass a label-only change for that child.
func revisionLabelsPending(
	children map[string]*workloadsv1alpha2.RoleInstanceSet,
	expectedHashes map[string]string,
) bool {
	for roleName, hash := range expectedHashes {
		child, ok := children[roleName]
		if !ok || child == nil {
			continue
		}
		if child.GetLabels()[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, roleName)] != hash {
			return true
		}
	}
	return false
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

func (r *RoleBasedGroupReconciler) handleRevisions(ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup) (map[string]string, map[string]string, error) {
	logger := log.FromContext(ctx)

	currentRevision, err := r.getCurrentRevision(ctx, rbg)
	if err != nil {
		logger.Error(err, "Failed get or create revision")
		return nil, nil, err
	}

	expectedRevision, err := utils.NewRevision(ctx, r.client, rbg, currentRevision)
	if err != nil {
		return nil, nil, err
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
				return nil, nil, err
			} else {
				logger.Info(fmt.Sprintf("Create revision [%s] successfully", expectedRevision.Name))
				r.recorder.Event(rbg, corev1.EventTypeNormal, SucceedCreateRevision, "Successful create revision for RoleBasedGroup")
			}
		}
	}

	expectedRolesRevisionHash, err := utils.GetRolesRevisionHash(expectedRevision)
	if err != nil {
		logger.Error(err, "Failed to get roles revision hash")
		return nil, nil, err
	}
	utils.AddGroupAnnotationsToRoleHashes(rbg, expectedRolesRevisionHash)

	// The template hashes come from this same revision object rather than from a list: the revision
	// may have just been created, and a list served from the informer cache can still be missing it,
	// which would read a strategy-only edit as a template change and reset the role's progress.
	// A role whose template the projection cannot resolve is not the group's failure: the renderer
	// applies the same patch to the same template and reports the error against that role, so the
	// siblings still reconcile and the cleanup of removed roles still runs. The role is left out of
	// the expected hashes, which withholds its progress credit rather than granting it.
	expectedTemplateHashes, unresolvedTemplates, err := utils.GetRolesTemplateHashPerRole(expectedRevision)
	if err != nil {
		logger.Error(err, "Failed to get roles template hash")
		return nil, nil, err
	}
	for roleName, roleErr := range unresolvedTemplates {
		logger.Error(roleErr, "Failed to project a role's template; the role renders and reports this itself",
			"role", roleName)
	}

	return expectedRolesRevisionHash, expectedTemplateHashes, nil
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
	if rbg.Annotations[constants.GangSchedulingAnnotationKey] == annotationEnabled &&
		rbg.Annotations[constants.RoleInstanceGangSchedulingAnnotationKey] == annotationEnabled {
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
) ([]workloadsv1alpha2.RoleStatus, map[string]*workloadsv1alpha2.RoleInstanceSet, error) {
	roleStatuses := make([]workloadsv1alpha2.RoleStatus, 0, len(rbg.Spec.Roles))
	// children carries the child object read for each role, so the coordination calculation reuses
	// this observation instead of issuing a second uncached read for the same object.
	children := make(map[string]*workloadsv1alpha2.RoleInstanceSet, len(rbg.Spec.Roles))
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
			return nil, nil, err
		}

		roleStatus, err := reconciler.ConstructRoleStatus(roleCtx, rbg, &role)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				r.recorder.Eventf(
					rbg, corev1.EventTypeWarning, FailedReconcileWorkload,
					"Failed to construct role %s status: %v", role.Name, err,
				)
				return nil, nil, r.reportRoleObservationError(ctx, rbg, entryBlockers, err)
			}
		}
		roleStatuses = append(roleStatuses, roleStatus)

		// Capacity status can deliberately retain old counts. Never use those counts
		// to release rollout budget before Step 7 has applied the target workload.
		reader := r.apiReader
		if reader == nil {
			reader = r.client
		}
		child, err := r.roleInstanceSetFor(roleCtx, reader, rbg, &role)
		if err != nil {
			return nil, nil, r.reportRoleObservationError(ctx, rbg, entryBlockers, err)
		}
		children[role.Name] = child
		complete, err := r.roleWorkloadRolloutCompleteWithChild(roleCtx, rbg, &role, child, expectedRolesRevisionHash[role.Name])
		if err != nil {
			return nil, nil, r.reportRoleObservationError(ctx, rbg, entryBlockers, err)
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
		return nil, nil, err
	}

	return roleStatuses, children, nil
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
		WithConditions(toConditionApplyConfigurations(rbg.Status.Conditions)...)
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
	// The policy UID is part of the signature, not just its name and generation: a policy that is
	// deleted and recreated between two reconciles starts again at generation 1, and a signature
	// keyed on the name alone would suppress the recreated policy's first warning.
	signature := coordinationWarningSignature{
		uid: rbg.UID, detail: fmt.Sprintf("%s/%s/%d/%v", policy.Name, policy.UID, policy.Generation, coordinationErr),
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

// clearCoordinationState drops the warning de-duplication entry a deleted CoordinatedPolicy
// leaves behind. Without it a recreated policy that reaches the same failure would match the
// stale signature and lose its first warning event.
func (r *RoleBasedGroupReconciler) clearCoordinationState(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
) error {
	r.clearCoordinationWarning(rbg)
	return nil
}

// handleCoordinationStrategies calculates coordination scaling targets and rolling update strategies.
// It fetches CoordinatedPolicy CR with the same name and namespace as the RBG.

// coordinationPlan is what evaluating the CoordinatedPolicy hands the rest of the reconcile: the
// per-role scaling targets and rolling update strategies to render with.
type coordinationPlan struct {
	scalingTargets map[string]int32
	strategies     map[string]workloadsv1alpha2.RollingUpdate
}

func (r *RoleBasedGroupReconciler) handleCoordinationStrategies(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	children map[string]*workloadsv1alpha2.RoleInstanceSet,
	gangStrategy *gangcommon.GangStrategy,
	expectedHashes map[string]string,
	expectedTemplateHashes map[string]string,
) (coordinationPlan, error) {
	// Fetch CoordinatedPolicy CR with the same name and namespace
	coordinatedPolicy := &workloadsv1alpha2.CoordinatedPolicy{}
	err := r.client.Get(ctx, types.NamespacedName{Name: rbg.Name, Namespace: rbg.Namespace}, coordinatedPolicy)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// No CoordinatedPolicy found, return empty maps. A policy that was deleted leaves
			// its warning entry behind, so clear it here: a recreated policy reaching the same
			// failure would otherwise match the stale signature and lose its first warning.
			if clearErr := r.clearCoordinationState(ctx, rbg); clearErr != nil {
				return coordinationPlan{}, clearErr
			}
			return coordinationPlan{}, nil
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
	rollingUpdateStrategies, err := r.CalculateRollingUpdateForAllCoordination(
		ctx, rbg, coordinatedPolicy, roleStatuses, children, scalingTargets, expectedHashes, expectedTemplateHashes,
	)
	r.recordCoordinationWarning(ctx, rbg, coordinatedPolicy, err)

	return coordinationPlan{
		scalingTargets: scalingTargets,
		strategies:     rollingUpdateStrategies,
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
	children map[string]*workloadsv1alpha2.RoleInstanceSet,
	scalingTargets map[string]int32,
	expectedHashes map[string]string,
	expectedTemplateHashes map[string]string,
) (map[string]workloadsv1alpha2.RollingUpdate, error) {
	if policy == nil {
		return nil, nil
	}

	// A policy that configures only scaling or gang scheduling has no rolling rule that consumes
	// progress. Collecting it anyway costs an uncached child read per role and a scan of the
	// revision history on every reconcile, so the calculation returns before doing any of it.
	if !hasMultiRoleRollingRule(policy) {
		return nil, nil
	}

	// A hold freezes a role at the progress it has made toward the revision about to be
	// rendered. The status counts updated replicas for whatever revision the child last
	// rolled, so it is read against the target revision before it is used as progress: a
	// completed rollout from the previous revision is not progress here.
	// Only a role a skew-bounded rule paces needs its positions read: that is the derivation that
	// cannot place an updated instance from the count alone. Every other role paces on its own budget,
	// where the count is the whole answer, so nothing is listed for it.
	progress := r.progressAtTargetRevision(ctx, rbg, roleStatuses, children, expectedHashes, expectedTemplateHashes,
		rolesCoveredBySkewRules(policy.Spec.Policies))
	targetUpdated := make(map[string]int32, len(progress))
	// A count that is not confirmed for the revision being rendered must not reach the skew
	// calculation. A role still reporting its previous generation's updated replicas otherwise
	// becomes the fastest reference and drives its peers' targets to full, which releases the very
	// holds this round exists to compute. Unconfirmed progress counts as zero here, and every rule
	// that touches such a role is held below until its progress can be observed.
	unobservable := sets.New[string]()
	for roleName, entry := range progress {
		if !entry.known {
			unobservable.Insert(roleName)
			continue
		}
		targetUpdated[roleName] = entry.updated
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
	heldForUnreadablePartition := ruleIndicesTouchingRoles(policy.Spec.Policies, unreadableRoles)
	heldRules := heldForUnreadablePartition.Clone()
	// Unconfirmed progress holds the rules that consume it, which are the ones with a skew bound.
	// A rule that only carries a budget paces each role independently by design, and holding it
	// because a peer's status lags would pin that peer at its observed count for as long as the
	// lag lasts, including while a paused stateful role keeps a surge instance alive.
	unobservableRules := ruleIndicesTouchingRolesWithSkew(policy.Spec.Policies, unobservable)
	heldRules = heldRules.Union(unobservableRules)
	if heldRules.Len() > 0 {
		heldStrategies, holdErr := heldStrategiesForRules(rbg, policy.Spec.Policies, heldRules, targetUpdated, effectivePartitions, scalingTargets)
		if holdErr != nil {
			// A role the hold cannot freeze is reported like any other rule failure, and the
			// strategies it did produce still apply.
			ruleErrors = append(ruleErrors, holdErr)
		}
		strategyRollingUpdate = mergeStrategyRollingUpdate(rbg, heldStrategies, strategyRollingUpdate, scalingTargets)
		// The hold is computed from the rendered count, which on a scale-up leaves room for the new
		// ordinals to be created at the target revision on top of the instances the role already
		// updated. A stateful peer of a held rule has to be frozen the same way the unobservable
		// role is, or the hold releases exactly what it exists to protect.
		// Every held rule gets the freeze as well, not only the ones held for unobservable progress: a
		// rule held for an unreadable partition renders the count-based hold too, and on a scale-up a
		// stateful child creates its new ordinals at the target revision on top of the instances the
		// role already updated. The previous controller aborted before rendering such a rule. This
		// path only widens the hold when the render count is ahead of what the child was observed
		// at; a role that is not being resized keeps the observed mix its rule computed.
		freezeStatefulResizes(rbg, policy.Spec.Policies, unobservableRules, scalingTargets, strategyRollingUpdate, progress)
		// A rule held for an unreadable partition has known progress, so it gets the same treatment a
		// failed band does: the hold is widened to the render count on a scale-up, and the partition
		// the child already renders with is kept once it has caught up. Without it a stateful child
		// creates its new ordinals at the target revision on top of the instances the role already
		// updated, and the hold increases the progress it exists to protect.
		keepFailedBandHolds(rbg, policy.Spec.Policies, heldRules, scalingTargets, strategyRollingUpdate, progress)
	}
	failedRules := sets.New[int]()
	for i := range policy.Spec.Policies {
		if heldRules.Has(i) {
			continue
		}
		policyRule := &policy.Spec.Policies[i]
		strategyByCoord, err := r.calculateRollingUpdateForPolicyRule(
			rbg, policyRule, roleStatuses, targetUpdated, effectivePartitions, scalingTargets, progress,
		)
		if err != nil {
			// The failing rule's roles come back pinned, so the rollout for that rule
			// holds while the rest of the RBG keeps reconciling.
			ruleErrors = append(ruleErrors, err)
			// Every failed rule gets the stateful resize freeze, not only an unreachable band: a
			// stored malformed maxSkew or maxUnavailable returns held strategies through the same
			// path, and on a scale-up a stateful child creates its new ordinals at the target
			// revision on top of the instances the role already updated, doubling the progress the
			// hold exists to protect. The rule cannot advance whatever the failure is, so the freeze
			// is the safe reading for all of them.
			failedRules.Insert(i)
		}
		strategyRollingUpdate = mergeStrategyRollingUpdate(rbg, strategyByCoord, strategyRollingUpdate, scalingTargets)
	}
	if failedRules.Len() > 0 {
		keepFailedBandHolds(rbg, policy.Spec.Policies, failedRules, scalingTargets, strategyRollingUpdate, progress)
	}
	// A rule held while its partition was parsed is not a failed rule, but its roles are in the same
	// position as one: their rollout cannot advance, so a role whose progress is unknown has to keep
	// the partition its child renders with rather than the count-based hold, which a stateless child
	// reads as a licence to roll the instance it already updated back.
	if err := keepUnobservedHolds(rbg, scalingTargets, strategyRollingUpdate, progress, effectivePartitions,
		rolesNeedingHoldRestored(policy.Spec.Policies, failedRules, heldForUnreadablePartition)); err != nil {
		ruleErrors = append(ruleErrors, err)
	}
	if len(ruleErrors) > 0 {
		return strategyRollingUpdate, fmt.Errorf("%d coordinated policy rule(s) could not be applied: %v", len(ruleErrors), ruleErrors)
	}
	return strategyRollingUpdate, nil
}

// hasMultiRoleRollingRule reports whether any rule in the policy coordinates a rolling update
// across more than one role, which is the only case that needs progress toward the target revision.
func hasMultiRoleRollingRule(policy *workloadsv1alpha2.CoordinatedPolicy) bool {
	for i := range policy.Spec.Policies {
		rule := &policy.Spec.Policies[i]
		if rule.Strategy.RollingUpdate != nil && len(rule.Roles) > 1 {
			return true
		}
	}
	return false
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

// templateStableRoleHashes returns, for every role, the role hashes whose generated child template
// matches the template the RBG is about to render. The role hash covers the rollout strategy as
// well, so a strategy-only edit during a hold moves the label without changing what the child
// runs; the hashes collected here are the labels that still describe the same template.
func (r *RoleBasedGroupReconciler) templateStableRoleHashes(
	ctx context.Context, rbg *workloadsv1alpha2.RoleBasedGroup,
	expectedHashes map[string]string, expectedTemplateHashes map[string]string,
) (stable map[string]map[string]bool, seen map[string]map[string]bool, resolved bool) {
	stable = make(map[string]map[string]bool, len(expectedHashes))
	// seen records every label the retained history describes, whether or not its template matches.
	// A label missing from it was evicted rather than compared and found different.
	seen = make(map[string]map[string]bool, len(expectedHashes))
	selector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{
		MatchLabels: map[string]string{constants.GroupNameLabelKey: rbg.Name},
	})
	if err != nil {
		return stable, seen, false
	}
	revisions, err := utils.ListRevisions(ctx, r.client, rbg, selector)
	if err != nil {
		return stable, seen, false
	}
	logger := log.FromContext(ctx)

	type revisionHashes struct {
		// legacy is the hash the group's annotations are not folded into, which is what releases
		// before this one wrote on the child.
		legacy map[string]string
		// decorated is the hash this controller writes, with the group annotations folded in.
		decorated map[string]string
		templates map[string]string
	}
	records := make([]revisionHashes, 0, len(revisions))
	for _, revision := range revisions {
		legacy, hashErr := utils.GetRolesRevisionHash(revision)
		if hashErr != nil {
			continue
		}
		templateHashes, unresolvedTemplates, templateErr := utils.GetRolesTemplateHashPerRole(revision)
		if templateErr != nil {
			continue
		}
		for roleName, roleErr := range unresolvedTemplates {
			// A role the projection cannot resolve is left out of this revision's hashes, so it is
			// never credited as template-stable; the renderer reports the failure against the role.
			logger.Error(roleErr, "Failed to project a retained revision's role template",
				"role", roleName, "revision", revision.Name)
		}
		decorated := make(map[string]string, len(legacy))
		for roleName, hash := range legacy {
			decorated[roleName] = hash
		}
		utils.AddGroupAnnotationsToRoleHashes(rbg, decorated)
		records = append(records, revisionHashes{legacy: legacy, decorated: decorated, templates: templateHashes})
	}

	currentTemplate := expectedTemplateHashes
	if currentTemplate == nil {
		// Callers that have not resolved a revision fall back to reading the history, which is what
		// this function did before the resolved revision was passed in.
		currentTemplate = make(map[string]string, len(expectedHashes))
		for _, record := range records {
			for roleName, hash := range record.decorated {
				if expectedHashes[roleName] == hash {
					currentTemplate[roleName] = record.templates[roleName]
				}
			}
		}
	}

	for _, record := range records {
		for roleName := range record.templates {
			if seen[roleName] == nil {
				seen[roleName] = make(map[string]bool, 2)
			}
			seen[roleName][record.legacy[roleName]] = true
			seen[roleName][record.decorated[roleName]] = true
		}
		for roleName, templateHash := range record.templates {
			current, ok := currentTemplate[roleName]
			if !ok || templateHash != current {
				continue
			}
			if stable[roleName] == nil {
				stable[roleName] = make(map[string]bool, 2)
			}
			// Both forms describe the same template: the legacy one is what a child rendered by an
			// earlier release carries, the decorated one is what this controller writes. Accepting
			// only one of them makes the first upgrade reconcile of an annotated group read a
			// partially updated role as a template change and reset its progress.
			stable[roleName][record.legacy[roleName]] = true
			stable[roleName][record.decorated[roleName]] = true
		}
	}
	return stable, seen, true
}

// injectedSchedulerName returns the schedulerName the gang path writes into every role's pod
// template, when a gang strategy is in force and the plugin injects one.
func (r *RoleBasedGroupReconciler) injectedSchedulerName(gangStrategy *gangcommon.GangStrategy) (string, bool) {
	if r.gangScheduler == nil || gangStrategy == nil {
		return "", false
	}
	return r.gangScheduler.InjectedSchedulerName()
}

// schedulerNameMismatch reports whether a child's pod template carries a schedulerName other than
// the one the gang path writes now. The pod-group markers cannot establish that the scheduling
// fields are unchanged: both plugins inject schedulerName into every role in the group, in-gang or
// not, so a role the gang leaves out has no marker to compare while its schedulerName was injected
// all the same. Switching the plugin, or the profile name scheduler-plugins runs under, leaves a
// decorated child decorated with a stale schedulerName under it.
func schedulerNameMismatch(
	ris *workloadsv1alpha2.RoleInstanceSet,
	injectedScheduler string,
	injectsScheduler bool,
) bool {
	if ris == nil || !injectsScheduler {
		return false
	}
	for _, component := range ris.Spec.RoleInstanceTemplate.Components {
		if component.Template.Spec.SchedulerName != injectedScheduler {
			return true
		}
	}
	return false
}

// decorationMismatch reports whether the child demonstrably renders different decorations from the
// ones the group carries now: a gang decoration that is missing, or an exclusive topology key it no
// longer matches. Unlike decorationsReflected, a child with nothing to inspect is not a mismatch.
// The history scan decorates every retained hash with the current annotations, so a topology key
// that changed leaves the child's label in no retained record at all; this is what tells that case
// apart from a revision cleanup simply evicted, where nothing establishes a change either way.
func decorationMismatch(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	ris *workloadsv1alpha2.RoleInstanceSet,
	gangStrategy *gangcommon.GangStrategy,
	injectedScheduler string,
	injectsScheduler bool,
) bool {
	if ris == nil || len(ris.Spec.RoleInstanceTemplate.Components) == 0 {
		return false
	}
	if schedulerNameMismatch(ris, injectedScheduler, injectsScheduler) {
		return true
	}
	inGang := gangStrategy != nil && gangcommon.RoleInGang(role, gangStrategy)
	supplied := roleSuppliesGangMarker(rbg, role)
	for _, component := range ris.Spec.RoleInstanceTemplate.Components {
		// Both directions: a gang the strategy now requires and the child lacks, and gang fields the
		// renderer injected earlier and the strategy no longer asks for. A marker the role itself
		// declares is the operator's, so it cannot be read as one this controller withdrew. Removing scheduling.gang from
		// the policy leaves the role hash untouched and makes gangStrategy nil, so without the second
		// direction both roles would be credited with the previous template's progress and released
		// together even in serial mode.
		decorated := gangDecorated(component.Template)
		if supplied && decorated {
			continue
		}
		if inGang != decorated {
			return true
		}
	}
	topologyKey, found := rbg.GetExclusiveKey()
	if !found {
		// Removing the annotation is not observable from the child. The group-UID label does not
		// distinguish it: GetCommonLabelsFromRole supplies that label for every role and the Pod
		// renderer propagates it, so a role whose own template carries required pod affinity and
		// anti-affinity looks identical to one whose affinity the exclusive path injected. Treating
		// that as removal would report such a role as changed on every reconcile. The removal case is
		// therefore left to the revision comparison, which is the only evidence available.
		return false
	}
	for _, component := range ris.Spec.RoleInstanceTemplate.Components {
		if component.Template.Annotations[constants.DisableExclusiveKeyAnnotationKey] != "" {
			continue
		}
		if !reconciler.ExclusiveAffinityApplied(component.Template, topologyKey) {
			return true
		}
	}
	return false
}

// roleSuppliesGangMarker reports whether the role's own Pod template declares a pod-group marker.
// Such a marker is the operator's, for a PodGroup this controller does not manage: the renderer
// preserves it whether or not a gang strategy exists, so reading it as one this controller injected
// and then withdrew resets the role's progress on every reconcile and, in a serial rule, lets the
// same role win the tie while its peer never advances.
func roleSuppliesGangMarker(rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec) bool {
	if role == nil {
		return false
	}
	templates := []*corev1.PodTemplateSpec{}
	if role.StandalonePattern != nil {
		templates = append(templates, role.StandalonePattern.Template)
	}
	if role.LeaderWorkerPattern != nil {
		templates = append(templates, role.LeaderWorkerPattern.Template)
	}
	for _, template := range templates {
		if template != nil && gangDecorated(*template) {
			return true
		}
	}
	// A role can carry its template by reference instead of inline, and the renderer preserves the
	// label the referenced template declares. Checking only the inline bodies reads that label as one
	// this controller injected and withdrew, which resets the role's progress on every reconcile: two
	// such roles under serial coordination keep selecting the same one and leave its peer pinned.
	if rbg != nil {
		if resolved, err := role.GetResolvedTemplate(rbg); err == nil && gangDecorated(resolved) {
			return true
		}
	}
	return false
}

// gangDecorationMismatch reports whether the child's gang decoration differs from what the strategy
// asks for, in either direction. It is the check that has to run even when the revision label
// matches: the gang decoration is injected by the scheduler and does not move the role hash, so
// enabling or removing scheduling.gang through the policy leaves the label untouched while what the
// child renders changes. The exclusive topology decoration is deliberately not part of this: it is
// folded into the revision label, so a label match already covers it.
func gangDecorationMismatch(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	ris *workloadsv1alpha2.RoleInstanceSet,
	gangStrategy *gangcommon.GangStrategy,
	injectedScheduler string,
	injectsScheduler bool,
) bool {
	if ris == nil || len(ris.Spec.RoleInstanceTemplate.Components) == 0 {
		return false
	}
	if schedulerNameMismatch(ris, injectedScheduler, injectsScheduler) {
		return true
	}
	inGang := gangStrategy != nil && gangcommon.RoleInGang(role, gangStrategy)
	// A marker the role supplies itself is not evidence either way: it is not this controller's to
	// withdraw, so it cannot show that the child renders a decoration the strategy no longer asks for.
	supplied := roleSuppliesGangMarker(rbg, role)
	for _, component := range ris.Spec.RoleInstanceTemplate.Components {
		decorated := gangDecorated(component.Template)
		if supplied && decorated {
			continue
		}
		if inGang != decorated {
			return true
		}
	}
	return false
}

// roleProgressAtTargetRevision is what one role has confirmed toward the revision the RBG is
// about to render.
type roleProgressAtTargetRevision struct {
	// updated is the number of replicas the child reports as running the target revision.
	updated int32
	// known is false when the child's status does not describe the revision it renders with: the
	// child could not be read, or its status has not caught up with its own generation. Neither
	// establishes that the role has made no progress, and reading either as zero releases a hold
	// that was freezing a partially updated rollout.
	known bool
	// heldPartition is the partition the child renders with right now, which is the hold to keep
	// in place while its progress cannot be observed. It stays an IntOrString: IntValue() parses a
	// percentage as zero, which would write partition 0 and release the pin.
	heldPartition *intstr.IntOrString
	// replicas is the child's own replica count, which a percentage partition resolves against.
	replicas int32
	// updatedPositions holds the committed-membership positions of the instances the child reports
	// at the update revision, when they could be read. The partition selects positions rather than
	// ordinals, and the count alone cannot say which positions the updated instances occupy, so a
	// partially updated role reads them from the instances themselves. Nil when they were not read,
	// in which case the derivation falls back to counting.
	updatedPositions map[int32]bool
}

// progressAtTargetRevision returns each role's progress toward the revision the RBG is about to
// render, which is what a hold freezes. The child's status describes the revision it last rolled,
// not the one in the RBG's spec: after a completed 4/4 rollout, changing the template leaves the
// status at four updated replicas until the child is re-rendered, so reading the count as progress
// would put the hold at zero and let the new template roll in full with no partition. A child that
// does not carry the expected revision label has made no progress toward the target revision, so
// it counts as zero and the role is held at its whole replica count. A child whose status predates
// its own generation, or that cannot be read at all, reports nothing either way: that progress is
// unknown, and the caller keeps the child's current partition rather than recomputing one.
// annotationEnabled is the only value the gang annotations are honoured for. Absent and any other
// value build the same Pods, so the comparison is against this one string rather than a literal.
const annotationEnabled = "true"

// mismatchedChildProgress reports what a child whose role-revision label does not match the one this
// controller writes says about its progress toward the target revision. done is false when the label
// settles nothing and the caller should read the child's counts.
func (r *RoleBasedGroupReconciler) mismatchedChildProgress(
	ctx context.Context,
	scan *deferredTemplateHashScan,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	status workloadsv1alpha2.RoleStatus,
	ris *workloadsv1alpha2.RoleInstanceSet,
	gangStrategy *gangcommon.GangStrategy,
	gangErr error,
) (roleProgressAtTargetRevision, bool) {
	// A child whose label matches neither the role hash nor a hash of the same template is still on
	// the previous template, so it has made no progress toward this one. A child whose template is
	// unchanged but whose role hash moved had only its strategy edited, and its counts are still
	// progress.
	label := ris.GetLabels()[fmt.Sprintf(constants.RoleRevisionLabelKeyFmt, role.Name)]
	injectedScheduler, injectsScheduler := r.injectedSchedulerName(gangStrategy)
	if label == scan.expectedHashes[status.Name] {
		if gangDecorationMismatch(rbg, role, ris, gangStrategy, injectedScheduler, injectsScheduler) {
			// A matching label is not evidence that the decorations are unchanged: enabling gang
			// scheduling through the policy alone leaves the role hash untouched while the scheduler
			// injects new pod-group markers into the child template. Crediting the previous
			// template's progress to the new one lets a follower advance before either role has
			// updated to the newly decorated template.
			return roleProgressAtTargetRevision{known: true}, true
		}
		return roleProgressAtTargetRevision{}, false
	}
	stable, seen, historyResolved := scan.hashes(ctx)
	if historyResolved && decorationMismatch(rbg, role, ris, gangStrategy, injectedScheduler, injectsScheduler) {
		// The child demonstrably lacks the decorations the group carries now: an exclusive topology
		// key changed, or a gang decoration moved. That is a confirmed change to what the child
		// renders rather than a missing revision, and reading it as unknown progress would restore
		// the partition the child already had and open the new template in full behind it.
		return roleProgressAtTargetRevision{known: true}, true
	}
	if !historyResolved || !seen[status.Name][label] {
		if historyResolved && status.UpdatedReplicas >= status.Replicas && status.Replicas > 0 {
			// A settled child whose revision cannot be found has finished the rollout it was rendered
			// for, so there is no partial mix to protect: reading it as unknown would restore its old
			// partition and release the new template in full on the same reconcile, with no
			// coordination. It is held at the whole count instead.
			return roleProgressAtTargetRevision{known: true}, true
		}
		// Nothing establishes that this child's template differs: the history could not be read, or it
		// was read and no longer records this child's label at all. Cleanup keeps only five revisions
		// and runs even while a dependency blocks rendering, so a run of strategy-only edits can evict
		// the revision a partially updated child references. A successful listing is not proof that
		// the source revision survived, and reading its absence as zero progress reverses a rollout
		// that was in flight. The progress is unknown and the hold the child renders with is kept.
		entry := roleProgressAtTargetRevision{replicas: ptr.Deref(ris.Spec.Replicas, ris.Status.Replicas)}
		if partition := ris.Spec.UpdateStrategy.Partition; partition != nil {
			entry.heldPartition = ptr.To(*partition)
		}
		return entry, true
	}
	if !stable[status.Name][label] || !decorationsReflected(rbg, role, ris, gangStrategy, gangErr) {
		return roleProgressAtTargetRevision{known: true}, true
	}
	return roleProgressAtTargetRevision{}, false
}

// deferredTemplateHashScan runs the retained-history scan at most once, and only when a child's label
// does not match what this controller writes: a reconcile where every child already carries its
// expected hash does no listing and no hashing at all. Whether the scan succeeded is reported
// separately, because a history that could not be read is not evidence that the child's template
// differs, and reading it that way releases a hold that is protecting an in-flight rollout.
type deferredTemplateHashScan struct {
	reconciler             *RoleBasedGroupReconciler
	rbg                    *workloadsv1alpha2.RoleBasedGroup
	expectedHashes         map[string]string
	expectedTemplateHashes map[string]string
	stable                 map[string]map[string]bool
	seen                   map[string]map[string]bool
	resolved               bool
}

// hashes reports, for every role, the labels whose template matches the one about to be rendered,
// every label the retained history records at all, and whether the history could be read. The two
// label sets answer different questions: a label the history records with a different template is a
// confirmed template difference, while a label it does not record at all may only mean cleanup
// evicted the revision the child references.
func (s *deferredTemplateHashScan) hashes(ctx context.Context) (map[string]map[string]bool, map[string]map[string]bool, bool) {
	if s.stable == nil && !s.resolved {
		s.stable, s.seen, s.resolved = s.reconciler.templateStableRoleHashes(
			ctx, s.rbg, s.expectedHashes, s.expectedTemplateHashes,
		)
	}
	return s.stable, s.seen, s.resolved
}

func (r *RoleBasedGroupReconciler) progressAtTargetRevision(
	ctx context.Context,
	rbg *workloadsv1alpha2.RoleBasedGroup,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	children map[string]*workloadsv1alpha2.RoleInstanceSet,
	expectedHashes map[string]string,
	expectedTemplateHashes map[string]string,
	positionRoles sets.Set[string],
) map[string]roleProgressAtTargetRevision {
	progress := make(map[string]roleProgressAtTargetRevision, len(roleStatuses))
	if expectedHashes == nil {
		// No revision information was supplied, which only a caller that has not resolved
		// revisions does: the reported counts are all there is to go on.
		for _, status := range roleStatuses {
			progress[status.Name] = roleProgressAtTargetRevision{updated: status.UpdatedReplicas, known: true}
		}
		return progress
	}
	scan := &deferredTemplateHashScan{
		reconciler:             r,
		rbg:                    rbg,
		expectedHashes:         expectedHashes,
		expectedTemplateHashes: expectedTemplateHashes,
	}
	// The gang strategy decides what a gang-enabled role's template carries, so it is resolved once
	// for the whole calculation rather than per role.
	gangStrategy, gangErr := gangcommon.GetGangStrategy(ctx, func() client.Reader {
		if r.apiReader != nil {
			return r.apiReader
		}
		return r.client
	}(), rbg)
	for _, status := range roleStatuses {
		role, err := rbg.GetRole(status.Name)
		if err != nil {
			continue
		}
		reader := r.apiReader
		if reader == nil {
			reader = r.client
		}
		// The caller has usually read this child already while building the role statuses; reusing
		// that observation keeps one reconcile from issuing a second uncached read per role and
		// makes both decisions from the same snapshot of the object.
		ris, observed := children[status.Name]
		if !observed {
			var err error
			ris, err = r.roleInstanceSetFor(ctx, reader, rbg, role)
			if err != nil {
				// The read failed, so nothing is known about this role's progress and there is no
				// rendered partition to preserve either.
				progress[status.Name] = roleProgressAtTargetRevision{}
				continue
			}
		}
		if ris == nil {
			// No child to read: the role has not started the new revision.
			progress[status.Name] = roleProgressAtTargetRevision{known: true}
			continue
		}
		if entry, done := r.mismatchedChildProgress(ctx, scan, rbg, role, status, ris, gangStrategy, gangErr); done {
			progress[status.Name] = entry
			continue
		}
		// The child's own replica count, from its spec, falling back to its own status when the spec
		// does not carry one. The RBG's cached role status is deliberately not used: it can retain
		// the previous capacity while a generation catches up.
		entry := roleProgressAtTargetRevision{replicas: ptr.Deref(ris.Spec.Replicas, ris.Status.Replicas)}
		entry.updated = min(ris.Status.UpdatedReplicas, max(entry.replicas, 0))
		if partition := ris.Spec.UpdateStrategy.Partition; partition != nil {
			entry.heldPartition = ptr.To(*partition)
		}
		if ris.Spec.Replicas != nil && ris.Status.Replicas > *ris.Spec.Replicas {
			// A stateful child counts a surge instance in both Replicas and UpdatedReplicas, while
			// the partition only controls base ordinals. With a surge instance running, the
			// aggregate no longer says how many base members are updated, and deriving a hold from
			// it lets the child replace a base ordinal the hold was meant to protect. The partition
			// the child renders with is kept until the surge is gone.
			progress[status.Name] = entry
			continue
		}
		if ris.Status.ObservedGeneration < ris.Generation {
			// The status still describes the previous generation of this child, so its counts say
			// nothing about the mix the child is moving through.
			progress[status.Name] = entry
			continue
		}
		entry.known = true
		// The clamp uses the live child's own replica count. status.Replicas comes from a separate
		// cached observation that can deliberately retain the previous capacity while a generation
		// catches up, and pairing it with a live updated count derives a looser hold.
		entry.updated = min(ris.Status.UpdatedReplicas, max(entry.replicas, 0))
		// A child that names no update revision is not mid-rollout, so it has no positions to place:
		// its count is the only reading there is and it is the one every earlier release used. The
		// positions decide once the child is rolling, which is the state the count cannot describe.
		if positionRoles.Has(status.Name) && workloadsv1alpha2.IsStatefulRole(role) &&
			ris.Status.UpdateRevision != "" && entry.updated > 0 && entry.updated < entry.replicas {
			// A partially updated stateful child has updated instances both above and below the
			// partition it renders with, and the count alone cannot say which is which: the same
			// count reads as "the ordinals this partition created" or as "instances that updated
			// before the partition moved". The instances say it exactly, and the partition selects
			// committed-membership positions rather than ordinals, so the positions are read here
			// and used when the derivation would otherwise have to guess. The count is only trusted
			// when it agrees with what the instances show.
			positions, ok := r.updatedInstancePositions(ctx, ris)
			if !ok || int32(len(positions)) != entry.updated {
				// The count alone is the reading that over-grants, so this progress is unknown rather
				// than counted: the caller keeps the partition the child renders with and the next
				// reconcile retries the read, instead of granting a boundary the band never allowed on
				// evidence that could not be gathered.
				entry.known = false
				entry.updatedPositions = nil
				progress[status.Name] = entry
				continue
			}
			entry.updatedPositions = positions
		}
		progress[status.Name] = entry
	}
	return progress
}

// updatedInstancePositions returns the committed-membership positions of the child's instances that
// carry its update revision. The child's partition selects positions in committed membership rather
// than ordinals: with a skip in the membership the two diverge, so an ordinal read here would put an
// instance on the wrong side of the boundary and let the derivation grant more than the band allows.
//
// The layout is the child's own: the member list is the replica count with the committed skips
// removed, which is what the child's topology is built from. An instance outside that layout is a
// surge instance, which the caller never reaches (a surging child's progress is left unknown), so it
// is skipped rather than placed.
func (r *RoleBasedGroupReconciler) updatedInstancePositions(
	ctx context.Context, ris *workloadsv1alpha2.RoleInstanceSet,
) (map[int32]bool, bool) {
	if ris == nil || ris.Status.UpdateRevision == "" {
		return nil, false
	}
	replicas := ptr.Deref(ris.Spec.Replicas, ris.Status.Replicas)
	if replicas <= 0 {
		return nil, false
	}
	skips, err := ordinals.Parse(ris.Annotations[constants.CommittedSkipOrdinalsAnnotationKey])
	if err != nil {
		return nil, false
	}
	members, err := skips.Members(int(replicas))
	if err != nil {
		return nil, false
	}
	// The list is scoped to the child and every instance has to be controlled by it: an unscoped
	// list in a namespace with many roles would fetch and decode every instance of every workload
	// there, on every reconcile of every partially updated stateful role.
	listOptions := []client.ListOption{client.InNamespace(ris.Namespace)}
	if ris.Spec.Selector != nil {
		selector, err := metav1.LabelSelectorAsSelector(ris.Spec.Selector)
		if err != nil {
			return nil, false
		}
		listOptions = append(listOptions, client.MatchingLabelsSelector{Selector: selector})
	} else if group, ok := ris.Labels[constants.GroupNameLabelKey]; ok && group != "" {
		// A child without a selector of its own still belongs to one group, which bounds the list
		// the same way for every role of that group.
		listOptions = append(listOptions, client.MatchingLabels{constants.GroupNameLabelKey: group})
	}
	reader := r.apiReader
	if reader == nil {
		reader = r.client
	}
	instances := &workloadsv1alpha2.RoleInstanceList{}
	if err := reader.List(ctx, instances, listOptions...); err != nil {
		return nil, false
	}
	positions := make(map[int32]bool, len(members))
	for i := range instances.Items {
		instance := &instances.Items[i]
		// The owner check is what makes the scoped list safe: a selector shared with another child,
		// or a group label spanning every role of the group, would otherwise contribute instances
		// that are not this child's.
		if !metav1.IsControlledBy(instance, ris) {
			continue
		}
		if !risutils.EqualToRevisionHash("", instance, ris.Status.UpdateRevision) {
			continue
		}
		ordinal, err := strconv.Atoi(instance.Labels[constants.RoleInstanceIndexLabelKey])
		if err != nil {
			continue
		}
		position := sort.SearchInts(members, ordinal)
		if position >= len(members) || members[position] != ordinal {
			continue
		}
		positions[int32(position)] = true
	}
	return positions, true
}

// decorationsReflected reports whether the child's rendered template already carries the effects of
// the group annotations that this controller folds into the role hash. A child rendered by an earlier
// release carries the undecorated hash, and that hash describes the same template only when the
// annotations in effect now were also in effect when the child was rendered. The child's own template
// is the only record of that: an unannotated group that gains the exclusive topology annotation has
// children whose template carries no exclusive affinity, so their counts are not progress toward the
// template the group renders now, and treating them as progress released the hold and rolled the
// whole role at once.
func decorationsReflected(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	role *workloadsv1alpha2.RoleSpec,
	ris *workloadsv1alpha2.RoleInstanceSet,
	gangStrategy *gangcommon.GangStrategy,
	gangErr error,
) bool {
	if ris == nil {
		return false
	}
	// A gang-enabled group changes the scheduler the child renders with and the pod-group marker it
	// carries. A nonempty scheduler name is not evidence on its own: the scheduler-plugins
	// implementation leaves the name untouched when its profile is unset and injects pod-group
	// labels instead, and an explicit name from an unrelated scheduler says nothing about the gang.
	if gangErr != nil {
		return false
	}
	if gangStrategy != nil && gangcommon.RoleInGang(role, gangStrategy) {
		for _, component := range ris.Spec.RoleInstanceTemplate.Components {
			if !gangDecorated(component.Template) {
				return false
			}
		}
	}
	topologyKey, found := rbg.GetExclusiveKey()
	if !found {
		return true
	}
	if len(ris.Spec.RoleInstanceTemplate.Components) == 0 {
		// Nothing rendered to inspect: the template is the only evidence, so its absence is not
		// evidence that the annotation was in effect.
		return false
	}
	for _, component := range ris.Spec.RoleInstanceTemplate.Components {
		// A component can opt out of the exclusive topology affinity, and the renderer honours
		// that, so its absence there is not evidence that the annotation was missing when the
		// child was rendered.
		if component.Template.Annotations[constants.DisableExclusiveKeyAnnotationKey] != "" {
			continue
		}
		if !reconciler.ExclusiveAffinityApplied(component.Template, topologyKey) {
			return false
		}
	}
	return true
}

// gangDecorated reports whether a rendered template carries the pod-group marker the gang scheduler
// injects. Volcano writes it as an annotation, the scheduler-plugins implementations as labels, and
// which one applies depends on the plugin the controller runs with, so either is accepted.
func gangDecorated(template corev1.PodTemplateSpec) bool {
	if template.Annotations[scheduler.VolcanoPodGroupAnnotationKey] != "" {
		return true
	}
	if template.Labels[scheduler.KubePodGroupLabelKey] != "" {
		return true
	}
	return template.Labels[scheduler.KubePodGroupUpstreamLabelKey] != ""
}

// resolvedPartition resolves a partition that may be a percentage into the replica count it pins,
// taking the larger of the two when both are known. A percentage cannot be read with IntValue: it
// parses as zero, which would release the pin the child is holding.
func resolvedPartition(held *intstr.IntOrString, replicas int32) (int32, error) {
	// Both RoleInstanceSet implementations resolve a partition through CalculatePartitionReplicas,
	// which rounds a percentage up but leaves room for one update. Resolving it here with the plain
	// scaled-value helper returns four for "90%" of four where the child renders three, so restoring
	// the hold as a count could roll back the instance the child had already updated.
	parsed, err := utils.CalculatePartitionReplicas(held, ptr.To(max(replicas, 0)))
	if err != nil {
		return 0, err
	}
	return int32(parsed), nil
}

// partitionInput is everything the count-to-partition arithmetic depends on. It exists so the rule
// lives in one place: the serial path, the parallel path, the held paths and the failed-band path
// describe their situation here instead of each computing rendered-minus-target themselves, which is
// how the same defect kept reappearing in a branch that had not been corrected yet.
type partitionInput struct {
	// rendered is the replica count the role will render with.
	rendered int32
	// target is the updated count a skew band allows, when the rule derived one.
	target    int32
	hasTarget bool
	// pin is the partition the role or a rule decided, when there is one.
	pin    int32
	hasPin bool
	// observed is the child's own state; known is false when it could not be read.
	observed roleProgressAtTargetRevision
	// stateful is whether the child keeps ordinals across a resize.
	stateful bool
}

// partitionFor derives the partition a role renders with. The rules it enforces:
//   - the partition stays within [0, rendered];
//   - a target the band derived becomes rendered-minus-target, and a pin is a floor on the result;
//   - a stateful child keeps the ordinals it has already updated even when the new partition moves
//     past them, so those count against the progress the target grants;
//   - a partition a pin decided is left alone, because that is a decision about the role rather than
//     a target derived from a band.
//
// boundarySwitches carries the two readings the maintainer has not settled, so his answer moves a
// constant rather than reopening the derivation. Each field is read where its decision is made;
// the value recorded here is the reading the code takes today, which is the one the tests pin.
type boundarySwitches struct {
	// scaledRoleInBand measures the band for a role scaled in the same round on the count it renders
	// with. False leaves such a role out of the band for that round, so a role whose replica count is
	// moving does not pace its peers until the resize settles.
	scaledRoleInBand bool
	// slowestMustAdvance requires the slowest role itself to advance for a round to count as
	// advancing, rather than accepting any coordinated role advancing in its place. It decides when
	// an unsatisfiable band is reported: true reports one whenever the slowest role cannot move,
	// false only when no coordinated role can.
	slowestMustAdvance bool
}

var boundaryReading = boundarySwitches{scaledRoleInBand: true, slowestMustAdvance: false}

// partitionFor derives the boundary a role renders with.
//
// The invariant: after the round the role has at most `target` instances at the target revision.
// Ordinals at or above the boundary are set to the target revision; ordinals below it keep the
// revision they have, so a stateful child that was already updated below the boundary keeps those
// updates and they count against the target. A stateless child has no positions, so its updated
// instances are the complement of the boundary.
//
// The answer is the smallest boundary that satisfies the target and the pin. When no boundary
// satisfies it - the target is below what the child already carries - the rule is still total: the
// pin stands if there is one, because it is the operator's own decision about how far the role may
// go, and otherwise the role holds at the count it renders with, which adds nothing.
func partitionFor(in partitionInput) int32 {
	rendered := max(in.rendered, 0)
	floor := int32(0)
	if in.hasPin {
		floor = min(max(in.pin, 0), rendered)
	}

	// Unknown progress: the boundary the child renders with is the only evidence there is.
	if !in.observed.known {
		if in.observed.heldPartition != nil && in.observed.replicas > 0 {
			if held, err := resolvedPartition(in.observed.heldPartition, in.observed.replicas); err == nil {
				return min(max(held, floor), rendered)
			}
		}
		return max(rendered, floor)
	}

	if !in.hasTarget {
		// No band target: only the pin and the child's own mix decide.
		if in.observed.heldPartition != nil && in.observed.replicas > 0 {
			if held, err := resolvedPartition(in.observed.heldPartition, in.observed.replicas); err == nil {
				return min(max(max(held, floor), 0), rendered)
			}
		}
		return floor
	}

	target := max(in.target, 0)
	updated := min(max(in.observed.updated, 0), in.observed.replicas)

	// A target that covers every rendered instance is the band saying "all of this role may be at
	// the target revision". The boundary is then the floor, not a count that happens to satisfy the
	// arithmetic: a role that is already fully updated keeps its updated ordinals below the boundary,
	// so the retained term makes a higher boundary look feasible forever. That hold outlives the
	// rollout it was protecting - the child needs partition zero to promote CurrentRevision, and an
	// instance lost below a held partition is recreated from the old revision.
	if target >= rendered {
		return floor
	}

	// The child reports a count of instances at the target revision, not which ordinals they are,
	// so the boundary has to count them without knowing where they sit. The partition the child
	// renders with is the evidence there is: the ordinals at or above it are at the target
	// revision, filled from the top of the range down, which is the order a child rolls in. Any
	// updated instances the count has beyond those were updated before the partition moved, and
	// their positions are not reported at all, so every one of them counts as below the boundary.
	// Reading the count as the top `updated` ordinals regardless of the partition instead credits
	// the boundary with re-creating ordinals that are in fact carried, which lets the next
	// reconcile advance one past the target.
	held := int32(0)
	if in.observed.heldPartition != nil && in.observed.replicas > 0 {
		if resolved, err := resolvedPartition(in.observed.heldPartition, in.observed.replicas); err == nil {
			held = resolved
		}
	}
	held = min(max(held, 0), in.observed.replicas)
	aboveCount := min(updated, in.observed.replicas-held)
	carried := updated - aboveCount
	lowestAbove := in.observed.replicas - aboveCount

	// The child's own instances, when they could be read, settle what the count cannot: which
	// updated instances sit above the boundary the child renders with and which updated before it
	// moved. They are recorded in committed-membership positions, the space the boundary indexes, and
	// they are only used when that layout is the one this derivation measures against and they agree
	// with the count the child reports; otherwise the counting reading below stands.
	exactPositions := in.observed.updatedPositions
	// A scale-up appends members at the end of the layout, so the positions the child reported keep
	// their meaning: dropping them because the replica count moved falls back to counting, which reads
	// the updated instance as the one the old partition created and grants a boundary that lets the
	// new members update on top of it. A scale-down is not covered: positions there can move, and the
	// count is the only reading the merge can stand behind.
	if exactPositions != nil && (in.observed.replicas > rendered || int32(len(exactPositions)) != updated) {
		exactPositions = nil
	}
	updatedBelow := func(boundary int32) int32 {
		count := int32(0)
		for position := range exactPositions {
			if position < boundary {
				count++
			}
		}
		return count
	}

	// updatedAfter is the count the role would have at the target revision after a round at this
	// boundary: the ordinals at or above it, plus the updated ones it leaves below it. It never
	// increases as the boundary rises, because each step down creates one ordinal and can retain at
	// most one more, so the smallest feasible boundary is a binary search rather than a fixpoint or
	// a set of corners that has to anticipate every kink.
	updatedAfter := func(boundary int32) int32 {
		created := max(rendered-boundary, 0)
		if !in.stateful || updated == 0 {
			return created
		}
		if exactPositions != nil {
			return created + updatedBelow(boundary)
		}
		below := min(aboveCount, max(0, min(boundary, in.observed.replicas)-lowestAbove))
		return created + carried + below
	}

	if updatedAfter(rendered) > target {
		// No boundary meets the target: the child already carries more than it allows. Add nothing.
		if in.hasPin {
			return floor
		}
		return rendered
	}
	lo, hi := int32(0), rendered
	for lo < hi {
		mid := lo + (hi-lo)/2
		if updatedAfter(mid) <= target {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return max(lo, floor)
}

// keepUnobservedHolds puts back the partition a role's child renders with when the role's progress
// toward the target revision could not be observed. Recomputing a hold from unknown progress
// releases it: a child that is one instance into a four-replica rollout, held at partition three,
// reads as zero progress while its status catches up, and the recomputed hold at partition four
// rolls that instance back. A role whose child could not be read at all has no partition to
// preserve, so it is reported instead and the reconcile retries.
func keepUnobservedHolds(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	scalingTargets map[string]int32,
	strategies map[string]workloadsv1alpha2.RollingUpdate,
	progress map[string]roleProgressAtTargetRevision,
	configuredPins map[string]int32,
	skewRoles sets.Set[string],
) error {
	var unknown []string
	for roleName, entry := range progress {
		if entry.known {
			continue
		}
		// A role no skew-bounded rule covers paces on its own budget: its unconfirmed progress
		// changes nothing about the strategy it renders, so there is no hold to restore.
		if !skewRoles.Has(roleName) {
			continue
		}
		strategy, coordinated := strategies[roleName]
		if !coordinated {
			continue
		}
		if entry.heldPartition == nil {
			// The child could not be read, so neither its progress nor the partition it renders with
			// is known. Rendering the computed strategy would write a guessed partition, so the role
			// is left without a coordination strategy until the retry can read it.
			delete(strategies, roleName)
			unknown = append(unknown, roleName)
			continue
		}
		held, err := resolvedPartition(entry.heldPartition, entry.replicas)
		if err != nil {
			unknown = append(unknown, roleName)
			continue
		}
		// The child's partition is an absolute ordinal, so it only freezes the same mix at the same
		// replica count. When the role now renders a different count, the same allowance is carried
		// over: restoring the old ordinal would let the scale-up create every new instance at the
		// target revision, which is a release of the hold rather than a freeze.
		if rendered := renderedReplicas(rbg, roleName, scalingTargets); rendered > 0 && rendered != entry.replicas {
			// A stateful child pins ordinals below the partition at the old revision and creates
			// every ordinal at or above it at the target one, so carrying the count over as
			// rendered-minus-updated adds one updated instance per new ordinal: a four-replica role
			// held at partition three that scaled to eight came back with two updated instances
			// where the hold allows one. Freezing the new ordinals keeps the count the hold permits.
			//
			// A stateless child has no ordinals to pin: its calculation selects instances by count,
			// so a full freeze on a scale-down would delete the one updated instance it has. It
			// keeps the allowed updated count instead.
			role, roleErr := rbg.GetRole(roleName)
			if roleErr != nil || workloadsv1alpha2.IsStatefulRole(role) {
				held = rendered
			} else {
				// The allowance the child was granted comes from the partition it renders with, not
				// from its status count: that count is unconfirmed here, which is the whole reason
				// this hold exists. A child held at three of four allows one update, and carrying
				// that allowance to eight replicas allows one there too.
				allowed := max(entry.replicas-held, 0)
				held = max(rendered-allowed, 0)
			}
		}
		// A policy that tightens its pin during a rollout must not be loosened back to the hold the
		// child happens to be at. Only the configured pin counts here: the partition the rule
		// computed for this round is a band target, not an operator instruction.
		if pinned, ok := configuredPins[roleName]; ok && pinned > held {
			held = pinned
		}
		strategy.Partition = ptr.To(intstr.FromInt32(held))
		strategies[roleName] = strategy
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return fmt.Errorf("progress toward the target revision is unknown for role(s) %s and no rendered partition could be read; the reconcile retries", strings.Join(unknown, ", "))
}

// withMergedPin raises a strategy's partition to the merged pin the role and the rules impose.
// A rule partition can be looser than the merged one -- a rule that sets none leaves the role's
// own pin out of it entirely -- so a path that freezes the role has to apply the pin before it
// computes the hold, which keeps the larger of the two. A pin of zero changes nothing.
func withMergedPin(strategy workloadsv1alpha2.RollingUpdate, pin int32) workloadsv1alpha2.RollingUpdate {
	if pin <= 0 {
		return strategy
	}
	current := int32(0)
	if strategy.Partition != nil {
		current = int32(strategy.Partition.IntValue())
	}
	if pin > current {
		strategy.Partition = ptr.To(intstr.FromInt32(pin))
	}
	return strategy
}

// updatedPositionsBelow reports how many of the role's updated instances sit below the boundary the
// child renders with, and whether the positions were read at all. The count alone cannot say this,
// and the hold that keeps a rule frozen depends on it: an updated instance below the boundary is one
// the count-based hold leaves room to update again.
func updatedPositionsBelow(positions map[int32]bool, boundary int32) (int32, bool) {
	if positions == nil {
		return 0, false
	}
	below := int32(0)
	for position := range positions {
		if position < boundary {
			below++
		}
	}
	return below, true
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
	// A larger partition allows fewer updates, so the tighter of the user's pin and the hold wins.
	// Replacing a pin that is what stopped the round with a looser hold would let the role roll
	// instances the user pinned, which is the opposite of holding it.
	hold := holdPartition(replicas, updatedReplicas)
	if strategy.Partition != nil {
		if pinned, err := intstr.GetScaledValueFromIntOrPercent(strategy.Partition, int(replicas), true); err == nil &&
			int32(pinned) > hold {
			return strategy, nil
		}
	}
	strategy.Partition = ptr.To(intstr.FromInt32(hold))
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
	targetUpdated map[string]int32,
	partitions map[string]int32,
	scalingTargets map[string]int32,
) (map[string]workloadsv1alpha2.RollingUpdate, error) {
	var holdErrs []error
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
			// The hold starts from the resolved pin, not from the role's own partition: a rule that
			// names a partition overrides the role's, and a held rule that restored the role's own
			// value would roll a role past the policy the operator wrote.
			if pin, ok := partitions[roleName]; ok {
				strategy.Partition = ptr.To(intstr.FromInt32(min(pin, replicas)))
			}
			if rule.Strategy.RollingUpdate != nil && rule.Strategy.RollingUpdate.MaxUnavailable != nil {
				// The held path renders the same budget the success path would, so it carries the
				// canonical form too. A value the child cannot parse must not be forwarded: a
				// stateful child fails its own topology computation before it updates its observed
				// generation, and the generation lag then sends the rule straight back through this
				// held path with the coordination warning cleared. The role keeps its own valid
				// budget and the parse error is reported with the hold.
				canonical, err := canonicalCountOrPercent(*rule.Strategy.RollingUpdate.MaxUnavailable, "maxUnavailable")
				if err != nil {
					holdErrs = append(holdErrs, fmt.Errorf("role %q: %w", roleName, err))
				} else {
					strategy.MaxUnavailable = ptr.To(canonical)
				}
			}
			heldStrategy, holdErr := holdStrategy(roleName, strategy, replicas, targetUpdated[roleName])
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

// rejectNegativePartition reports a stored partition the admission check would refuse. The
// shared parser clamps a negative value to zero, which would roll the covered roles in full
// with no hold and no warning, so a negative value written while the webhooks were off is
// treated like any other unreadable partition: the caller holds the rule instead.
func rejectNegativePartition(partition *intstr.IntOrString) error {
	if partition == nil {
		return nil
	}
	value := partition.IntVal
	if partition.Type == intstr.String {
		parsed, err := strconv.Atoi(strings.TrimSuffix(partition.StrVal, "%"))
		if err != nil {
			// The grammar is the parser's business; it reports unreadable strings itself.
			return nil
		}
		value = int32(parsed)
	}
	if value < 0 {
		return fmt.Errorf("%q must not be negative", partition.String())
	}
	return nil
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

	// rolePins is each role's own partition, resolved once. It is only a fallback: a rule that
	// names a partition overrides it for the roles that rule lists.
	rolePins := make(map[string]int32)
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
		if role.RolloutStrategy == nil || role.RolloutStrategy.RollingUpdate == nil ||
			role.RolloutStrategy.RollingUpdate.Partition == nil {
			continue
		}
		if err := rejectNegativePartition(role.RolloutStrategy.RollingUpdate.Partition); err != nil {
			unreadable.Insert(role.Name)
			parseErrs = append(parseErrs, fmt.Errorf("role %q: %w", role.Name, err))
			continue
		}
		partition, err := utils.CalculatePartitionReplicas(role.RolloutStrategy.RollingUpdate.Partition, &rendered)
		if err != nil {
			unreadable.Insert(role.Name)
			parseErrs = append(parseErrs, fmt.Errorf("role %q: %w", role.Name, err))
			continue
		}
		rolePins[role.Name] = int32(partition)
	}

	// The fallback is resolved per rule, not once for the role: a rule that omits its partition
	// inherits the role's own, while a rule that names one overrides it. Resolving it once and
	// then taking the maximum loses the inheritance for a role covered by two rules, where one
	// rule omits the partition and the other sets a smaller one: the omitting rule used to keep
	// the role's pin and the merge kept it. Presence is tracked separately from the value, because
	// an explicit zero is a pin too and a missing map entry would read as one.
	partitions := make(map[string]int32)
	pinned := sets.New[string]()
	for i := range policies {
		rule := &policies[i]
		if rule.Strategy.RollingUpdate == nil {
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
			pin := int32(0)
			if rule.Strategy.RollingUpdate.Partition != nil {
				partition, err := utils.CalculatePartitionReplicas(rule.Strategy.RollingUpdate.Partition, &replicas)
				if err != nil {
					// The rule's partition applies to every role it lists, so all of them are
					// unknown, and every rule sharing one of them with this rule is affected.
					unreadable.Insert(rule.Roles...)
					parseErrs = append(parseErrs, fmt.Errorf("coordinated policy %q: %w", rule.Name, err))
					break
				}
				pin = int32(partition)
			} else if own, ok := rolePins[roleName]; ok {
				pin = own
			}
			if !pinned.Has(roleName) || pin > partitions[roleName] {
				partitions[roleName] = pin
				pinned.Insert(roleName)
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

// freezeStatefulResizes pins the observed peers of a held rule at the count they render with. A
// stateful child creates its new ordinals at the target revision, so a hold derived from the count
// allows those on top of the instances the role already updated. The freeze has to last for as long
// as the rule is held, not only for the reconcile that first sees the new count: once the child's
// spec reflects it, the ordinary hold computes the count-based value and doubles the progress the
// freeze was protecting. Stateless children keep the count-based hold, which is what their
// calculation selects on.
//
// Two mechanisms, and the split is deliberate. partitionFor owns the boundary: it derives the
// smallest partition that satisfies a target, reading the child's own counts as evidence. This
// function and keepFailedBandHolds own a different statement - "this rule cannot run" - and their
// contract is blunt on purpose: no new ordinal is created, whatever the child says. Deriving their
// partition instead gives a boundary one or two lower whenever the child's status credits an
// ordinal the derivation can see, which is precision against exactly the evidence these paths
// exist because it cannot be trusted. So the pin stays a pin, and it is not leftover arithmetic.
func freezeStatefulResizes(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policies []workloadsv1alpha2.CoordinatedPolicyRule,
	heldRules sets.Set[int],
	scalingTargets map[string]int32,
	strategies map[string]workloadsv1alpha2.RollingUpdate,
	progress map[string]roleProgressAtTargetRevision,
) {
	for i := range policies {
		if !heldRules.Has(i) {
			continue
		}
		for _, roleName := range policies[i].Roles {
			entry, ok := progress[roleName]
			// Unknown progress is keepUnobservedHolds' case, and it already restores the carry.
			if !ok || !entry.known {
				continue
			}
			rendered := renderedReplicas(rbg, roleName, scalingTargets)
			if rendered <= 0 {
				continue
			}
			role, err := rbg.GetRole(roleName)
			if err != nil || !workloadsv1alpha2.IsStatefulRole(role) {
				continue
			}
			strategy, ok := strategies[roleName]
			if !ok {
				continue
			}
			strategy.Partition = ptr.To(intstr.FromInt32(rendered))
			strategies[roleName] = strategy
		}
	}
}

// keepFailedBandHolds stops a rule whose skew band cannot be satisfied from releasing its stateful
// peers. The hold such a rule renders is derived from the count, and a stateful child creates its
// new ordinals at the target revision, so a scale-up lets the hold itself increase the progress it
// exists to protect: a four-replica role with ordinals two and three updated, scaled to eight, came
// back held at six, which creates ordinals six and seven at the target and moves progress to four
// while the rule reports itself held. Two things follow. While the render count is ahead of the
// count the child was observed at, the role is pinned at the count it renders with. Once the child
// has caught up, the partition it already renders with is kept when it is the tighter of the two,
// so the freeze survives the reconcile that first sees the new count.
//
// This is the pinned half of the split described on freezeStatefulResizes: the derivation owns the
// boundary, this owns "the band cannot be satisfied", and the pin does not read the child's counts
// beyond the count it was observed at, because those counts are what the hold exists to stop
// trusting.
func keepFailedBandHolds(
	rbg *workloadsv1alpha2.RoleBasedGroup,
	policies []workloadsv1alpha2.CoordinatedPolicyRule,
	failedRules sets.Set[int],
	scalingTargets map[string]int32,
	strategies map[string]workloadsv1alpha2.RollingUpdate,
	progress map[string]roleProgressAtTargetRevision,
) {
	for i := range policies {
		if !failedRules.Has(i) {
			continue
		}
		for _, roleName := range policies[i].Roles {
			entry, ok := progress[roleName]
			// Unknown progress is keepUnobservedHolds' case, and a role whose child was never read
			// has no observed count to compare the render count against.
			if !ok || !entry.known || entry.replicas <= 0 {
				continue
			}
			rendered := renderedReplicas(rbg, roleName, scalingTargets)
			if rendered <= 0 {
				continue
			}
			role, err := rbg.GetRole(roleName)
			if err != nil || !workloadsv1alpha2.IsStatefulRole(role) {
				continue
			}
			strategy, ok := strategies[roleName]
			if !ok {
				continue
			}
			held := rendered
			if rendered <= entry.replicas {
				// No new ordinal is created by this reconcile, so the count-based hold stands
				// unless the child already renders a tighter partition than the rule computed.
				if entry.heldPartition == nil {
					continue
				}
				// The count-based hold assumes the updated instances occupy the highest positions, and
				// the child's own instances say when they do not: three updated at positions 3, 4 and 5
				// under partition 7 read as a hold of five, which leaves position 7 eligible and raises
				// the progress this freeze exists to stop as soon as the role resumes. The rule cannot
				// advance at all here, so the stateful role is pinned at its full rendered count.
				if childPartition, err := resolvedPartition(entry.heldPartition, entry.replicas); err == nil {
					if below, known := updatedPositionsBelow(entry.updatedPositions, childPartition); known && below > 0 {
						held = rendered
						strategy.Partition = ptr.To(intstr.FromInt32(held))
						strategies[roleName] = strategy
						continue
					}
				}
				computed, err := resolvedPartition(strategy.Partition, rendered)
				if err != nil {
					continue
				}
				childPartition, err := resolvedPartition(entry.heldPartition, entry.replicas)
				if err != nil || childPartition <= computed {
					continue
				}
				held = childPartition
			}
			strategy.Partition = ptr.To(intstr.FromInt32(held))
			strategies[roleName] = strategy
		}
	}
}

// rolesNeedingHoldRestored returns the roles whose hold has to be restored when their progress could
// not be observed: the roles a skew-bounded rule paces, plus the roles of every rule that failed or
// is being held. A healthy rule with no skew paces its roles on their own budgets and needs nothing,
// but a failed one renders a hold from the count it computed, and a stateless child that has not yet
// observed that partition would otherwise be re-planned from a zero progress and roll the instance it
// already updated back to the previous revision.
func rolesNeedingHoldRestored(
	policies []workloadsv1alpha2.CoordinatedPolicyRule,
	ruleSets ...sets.Set[int],
) sets.Set[string] {
	roles := rolesCoveredBySkewRules(policies)
	for _, ruleSet := range ruleSets {
		for i := range policies {
			if !ruleSet.Has(i) {
				continue
			}
			for _, roleName := range policies[i].Roles {
				roles.Insert(roleName)
			}
		}
	}
	return roles
}

// rolesCoveredBySkewRules returns the roles a rule with a skew bound coordinates. Those are the only
// roles whose progress feeds a decision, so they are the only ones a hold has to protect. A skew rule
// covering a single role is skipped: the strategy calculation ignores it because a band needs a peer
// to compare against, so a hold restored for it would freeze a role no rule paces and keep a
// released partition from taking effect.
func rolesCoveredBySkewRules(policies []workloadsv1alpha2.CoordinatedPolicyRule) sets.Set[string] {
	roles := sets.New[string]()
	for i := range policies {
		rule := &policies[i]
		if rule.Strategy.RollingUpdate == nil || rule.Strategy.RollingUpdate.MaxSkew == nil {
			continue
		}
		if len(rule.Roles) < 2 {
			continue
		}
		roles.Insert(rule.Roles...)
	}
	return roles
}

// ruleIndicesTouchingRolesWithSkew returns the rules that reference any of the roles and that bound
// their progress with a skew, which is the only kind of rule whose result depends on confirmed
// progress across roles.
func ruleIndicesTouchingRolesWithSkew(
	policies []workloadsv1alpha2.CoordinatedPolicyRule,
	roles sets.Set[string],
) sets.Set[int] {
	touching := sets.New[int]()
	if roles.Len() == 0 {
		return touching
	}
	for i := range policies {
		rule := &policies[i]
		if rule.Strategy.RollingUpdate == nil || rule.Strategy.RollingUpdate.MaxSkew == nil {
			continue
		}
		for _, roleName := range rule.Roles {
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
	targetUpdated map[string]int32,
	effectivePartitions map[string]int32,
	scalingTargets map[string]int32,
	progress map[string]roleProgressAtTargetRevision,
) (map[string]workloadsv1alpha2.RollingUpdate, error) {
	if policyRule == nil ||
		policyRule.Strategy.RollingUpdate == nil ||
		len(policyRule.Roles) <= 1 {
		return nil, nil
	}

	// A rule's maxUnavailable is the budget every role in it rolls with. An unreadable or negative
	// value has to fail the rule and hold its roles: the stateless child resolves an unreadable
	// value to 0 and rolls with no budget at all, and the stateful child fails its reconcile, so
	// without the hold the rollout would freeze or stall with no warning.
	// The canonical form is what gets rendered: a quoted count such as "1" is a count, but the
	// child's parser rejects a non-percentage string, so copying the raw value would roll the role
	// with a budget of 0.
	var ruleMaxUnavailable *intstr.IntOrString
	if maxUnavailable := policyRule.Strategy.RollingUpdate.MaxUnavailable; maxUnavailable != nil {
		canonical, err := canonicalCountOrPercent(*maxUnavailable, "maxUnavailable")
		if err != nil {
			heldStrategies, holdErr := heldStrategiesForRules(
				rbg, []workloadsv1alpha2.CoordinatedPolicyRule{*policyRule}, nil, targetUpdated, effectivePartitions, scalingTargets,
			)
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
			if err := rejectNegativePartition(policyRule.Strategy.RollingUpdate.Partition); err != nil {
				return nil, err
			}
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
	nextRollingTarget, err := calculateNextRollingTargetFromPolicy(rbg, policyRule, roleStatuses, targetUpdated, coordinationRoles, maxUpdatedFromPartition, scalingTargets)
	if err != nil {
		// Hold this rule's roles where they are rather than letting them render with no
		// partition, which would roll them in parallel with no skew bound at all. The
		// other rules and the rest of the reconcile carry on.
		heldStrategies := make(map[string]workloadsv1alpha2.RollingUpdate, len(coordinationRoles))
		var holdErrs []error
		// Iterate in sorted order: the joined error becomes the warning signature, and a set's
		// iteration order would make the text differ between reconciles and defeat the dedup.
		roleNames := coordinationRoles.UnsortedList()
		sort.Strings(roleNames)
		for _, roleName := range roleNames {
			rendered := renderedReplicas(rbg, roleName, scalingTargets)
			heldStrategy, holdErr := holdStrategy(
				roleName,
				withMergedPin(strategyRollingUpdate[roleName], min(finalPartitions[roleName], rendered)),
				rendered,
				targetUpdated[roleName],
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
		strategy := strategyRollingUpdate[role.Name]

		// finalPartition is the user-settings target partition that should be respected by any coordination.
		// It is the merged pin: the tightest of the role's own partition and every rule partition
		// covering it, capped at the rendered count.
		rendered := renderedReplicas(rbg, role.Name, scalingTargets)
		if rendered <= 0 {
			continue
		}
		finalPartition := min(finalPartitions[role.Name], rendered)

		updatedTarget, ok := nextRollingTarget[role.Name]
		if !ok {
			// No skew-derived target for this role: the rule sets a partition without a
			// maxSkew, or its band has no targets because fewer than two roles render. The
			// init loop above rendered the raw rule partition, so the merged pin has to be
			// applied here too -- otherwise a role pinned tighter than the rule renders the
			// looser value and rolls past its own pin.
			// The resolved count is written unconditionally. Keeping a raw percentage here because
			// it reads as the same number is wrong: IntValue() reports zero for "25%", while the
			// child resolves that percentage against its own count, and a merge with a rule holding
			// the role compares the two forms as equal and can keep the percentage, which then
			// releases the hold.
			strategy.Partition = ptr.To(intstr.FromInt32(finalPartition))
			strategyRollingUpdate[role.Name] = strategy
			continue
		}

		// stepPartition is the calculated partition based on the maxSkew. It is measured
		// against the replica count the role will render with, so a scaling target below the
		// spec count does not pin the whole role: a partition at or above the rendered count
		// reverses a partially updated rollout instead of pausing it.
		roleSpec, roleErr := rbg.GetRole(role.Name)
		strategy.Partition = ptr.To(intstr.FromInt32(partitionFor(partitionInput{
			rendered:  rendered,
			target:    updatedTarget,
			hasTarget: true,
			pin:       finalPartition,
			hasPin:    finalPartition > 0,
			observed:  progress[role.Name],
			stateful:  roleErr == nil && workloadsv1alpha2.IsStatefulRole(roleSpec),
		})))
		strategyRollingUpdate[role.Name] = strategy
	}
	return strategyRollingUpdate, nil
}

// unreachableBandError reports a skew bound that no coordinated role can advance inside from the
// progress it has observed. It is distinguished from the other ways a rule fails because it is the
// one where the hold has to protect a stateful child from creating new ordinals at the target
// revision, while a malformed or unreadable rule holds at the observed mix.
type unreachableBandError struct {
	detail string
}

func (e *unreachableBandError) Error() string {
	return e.detail
}

func calculateNextRollingTargetFromPolicy(rbg *workloadsv1alpha2.RoleBasedGroup,
	policyRule *workloadsv1alpha2.CoordinatedPolicyRule,
	roleStatuses []workloadsv1alpha2.RoleStatus,
	progress map[string]int32,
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
		if !boundaryReading.scaledRoleInBand {
			// The other reading: a role whose replica count is moving in this round is left out of
			// the band rather than pacing its peers on a count it has not rendered yet.
			if target, scaled := scalingTargets[role.Name]; scaled &&
				(role.Replicas == nil || target != *role.Replicas) {
				continue
			}
		}
		desiredReplicas[role.Name] = rendered
	}
	for _, status := range roleStatuses {
		if !coordinationRoles.Has(status.Name) {
			continue
		}
		readyReplicas[status.Name] = status.ReadyReplicas
	}
	// The band measures progress toward the revision the RBG is about to render, not the count the
	// child last reported for whatever revision it rolled. A completed rollout from the previous
	// revision reads as full progress otherwise, so the skew calculation lets a follower run past a
	// role that has made no progress at all on the new template.
	for roleName := range coordinationRoles {
		updatedReplicas[roleName] = progress[roleName]
	}

	// The band runs over the roles that actually render. Leaving a zero-rendered role in the
	// set is not enough to skip its desired count: the ratio loop would still divide by the
	// missing count, and the tie-break would make it the fastest reference, so the bound would
	// collapse and drop the skew band for every other role in the rule.
	//
	// A rule left with one rendered role gets no skew-derived target, which is what a one-role
	// rule gets: there is no second progress to measure a band against, so nothing bounds the
	// surviving role's step. It still renders with the rule's canonical maxUnavailable, so
	// dropping the band does not change the role's own disruption budget. Coordination is
	// therefore suspended for a two-role rule while the other role is held at zero.
	bandRoles := sets.New[string]()
	for roleName := range desiredReplicas {
		bandRoles.Insert(roleName)
	}

	return calculateNextRollingTarget(policyRule.Strategy.RollingUpdate.MaxSkew, bandRoles, desiredReplicas, updatedReplicas, readyReplicas, maxUpdated, policyRule.Strategy.RollingUpdate.IsParallelAdvanceEnabled())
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
	// The skew target is computed before the role's own partition caps it, and the unreachable-band
	// check below reads this value rather than the capped one: a user partition that pins the role
	// at or below its observed count is a pin, not an unsatisfiable band, and reporting it as one
	// would blame maxSkew for a hold the operator asked for.
	uncappedSlowestTarget := max(min(updatedReplicas[slowestRole]+nextRollingStep, upperLimit), updatedReplicas[slowestRole])
	rollingTarget[slowestRole] = capByPartition(uncappedSlowestTarget, maxUpdated, slowestRole)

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
	// It runs only when the rule opts into parallelAdvance. Without the opt-in a round hands the
	// slowest role and nothing else a new target, which is the pacing every earlier release had.
	// That paces the advance, not the disruption: a replica counts as updated before it is ready,
	// so the next round can hand the next role a target while the previous role's replica is
	// still unavailable, and two roles can each have a replica unavailable at the same time.
	// How far that one role moves is
	// resolved differently for a numeric maxSkew and for the rendered replica basis, and the
	// upgrade notes in doc/features/coordinated-policy.md list those changes.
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

	// A count band can be unreachable from the current state: with maxSkew 50, a 1000 replica
	// role at 100 updated and a 10 replica role at 9 cannot get any closer, because the trailing
	// role can only reach 10 and the bound is measured from the leader's observed count. The
	// bound is a guarantee, so the rollout holds here rather than being released past it: the
	// rule fails with the numbers below, its roles are pinned at their observed mix, and the
	// warning names the policy so the operator can widen maxSkew or change the replica counts.
	//
	// Holding is the behaviour for an integer maxSkew. A percentage keeps the pre-existing
	// reading of the field, which never had a release either; whether percentages should gain
	// one is a separate discussion, so this branch covers both forms.
	anyOtherRoleAdvanced := false
	for role := range coordinationRoles {
		if role != slowestRole && rollingTarget[role] > updatedReplicas[role] {
			anyOtherRoleAdvanced = true
			break
		}
	}
	// Which roles have to advance for the round to count as advancing is the reading the maintainer
	// has not settled. Today any coordinated role advancing is enough; the stricter reading is that
	// the slowest role itself has to move, and a round where only its peers move is reported as an
	// unsatisfiable band instead of being released.
	roundAdvanced := anyOtherRoleAdvanced || uncappedSlowestTarget > updatedReplicas[slowestRole]
	if boundaryReading.slowestMustAdvance {
		roundAdvanced = uncappedSlowestTarget > updatedReplicas[slowestRole]
	}
	if !roundAdvanced &&
		updatedReplicas[slowestRole] < desiredReplicas[slowestRole] {
		return nil, &unreachableBandError{detail: fmt.Sprintf(
			"maxSkew %s cannot be satisfied: %s has %d of %d replicas updated and %s has %d of %d, "+
				"so no coordinated role can advance inside the bound; raise maxSkew or adjust the replica counts",
			maxSkewValue.String(),
			slowestRole, updatedReplicas[slowestRole], desiredReplicas[slowestRole],
			fastestRole, updatedReplicas[fastestRole], desiredReplicas[fastestRole],
		)}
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
		// Both sides carry the role's own maxSurge, since no rule sets one, and the child
		// rounds the winning percentage against it. Resolve the surge here so the comparison
		// uses the child's rounding rather than rounding every percentage up.
		roleStrategy := roleRollingUpdate(rbg, role)
		surgeReplicas, _ := intstr.GetScaledValueFromIntOrPercent(roleStrategy.MaxSurge, replicas, true)
		// A stateful child clamps a negative maxSurge to zero before it resolves its budgets, so a
		// negative value here would compare the two rules under the other rounding rule and let a
		// percentage round down to a tie the child then rounds up past the stricter rule.
		if surgeReplicas < 0 {
			surgeReplicas = 0
		}
		// GetScaledValueFromIntOrPercent reads nil as zero, so comparing the raw fields would
		// let an unset side win and keep the default while a rule asked for less. Resolve both
		// sides to the value the child rolls with before comparing.
		maxUnavailableA := effectiveMaxUnavailable(
			strategyA.MaxUnavailable, roleStrategy.MaxUnavailable, replicas, surgeReplicas,
		)
		maxUnavailableB := effectiveMaxUnavailable(
			strategyB.MaxUnavailable, roleStrategy.MaxUnavailable, replicas, surgeReplicas,
		)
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

// effectiveMaxUnavailable returns how many replicas a budget actually allows unavailable,
// resolved the way the child resolves it, so two rules are compared by what they cost rather
// than by how they are written.
//
// An unset budget is neither "no limit" nor the CRD's 10% fallback. validateRolloutStrategy
// supplies one replica when the role has no rolling update settings of its own, and that runs
// before the coordination override, so one replica is what such a role rolls with; comparing
// against 10% would let a rule asking for five replicas win the merge and raise the effective
// budget from one to five.
//
// A percentage rounds up only when the role cannot surge. Both RoleInstanceSet implementations
// round maxUnavailable down when maxSurge is positive, so on four replicas with a surge of one
// a 10% budget is zero unavailable while a count of one is one: comparing both with roundUp
// would read them as a tie and let rule order decide which one the role rolls with.
//
// An unreadable value is compared as that same one-replica default. A rule's unreadable budget
// holds the rule before its strategy merges, so only a role-level value can arrive here, and the
// child fails its reconcile on it; the merge must not hand the role a looser budget because the
// tighter side could not be parsed.
// effectiveMaxUnavailable returns the Pod budget the child resolves for one side of the merge.
// The comparison stays in int: a percentage large enough to overflow int32 is still a larger
// budget than an explicit count, and narrowing it made the overflowing side negative and win the
// stricter-budget merge.
func effectiveMaxUnavailable(
	budget *intstr.IntOrString, roleBudget *intstr.IntOrString, replicas, surgeReplicas int,
) int {
	resolved := budget
	if resolved == nil {
		resolved = roleBudget
	}
	if resolved == nil {
		return 1
	}
	canonical, err := canonicalCountOrPercent(*resolved, "maxUnavailable")
	if err != nil {
		return 1
	}
	scaled, err := intstr.GetScaledValueFromIntOrPercent(&canonical, replicas, surgeReplicas == 0)
	if err != nil {
		return 1
	}
	return scaled
}

// canonicalMaxSkew turns the quoted numeric form of maxSkew into the count form the
// helpers below understand.
func canonicalMaxSkew(maxSkew intstr.IntOrString) (intstr.IntOrString, error) {
	// A band below one replica is rejected at admission, but a policy stored before that check
	// can still carry one, and refusing it here would freeze a rollout that progressed before
	// the upgrade: a stored "0%" keeps the reading it has always had, where the percentage form
	// gets the whole replica of rounding that lets the slowest role move. A stored count of zero
	// has no such allowance and reports the band as unreachable, which names the value instead of
	// holding silently.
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
	// Admission accepts an arbitrarily large percentage, and with a large role the upper bound can
	// pass MaxInt32, where the conversion to int32 is implementation-defined and can come back
	// negative: a negative bound would look like a band that cannot be reached. Clamp both bounds
	// the way the integer branch does before converting.
	return int32(min(lower, math.MaxInt32)), int32(min(upper, math.MaxInt32)), nil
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
