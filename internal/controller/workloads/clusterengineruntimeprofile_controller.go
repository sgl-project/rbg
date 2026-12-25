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
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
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
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils/expectations"
)

const (
	// ReasonEngineRuntimeProfileMutatedWhileReferenced is the warning event
	// the controller emits on a referenced profile whose live generation no
	// longer matches status.referencedGeneration — a spec edit the
	// immutability webhook did not block (absent, misconfigured, or
	// uninstalled). The event fires once per drift, on the Frozen condition's
	// reason flip, not on every reconcile.
	ReasonEngineRuntimeProfileMutatedWhileReferenced = "EngineRuntimeProfileMutatedWhileReferenced"
	ReasonEngineRuntimeLabelBackfillSkipped          = "EngineRuntimeLabelBackfillSkipped"
	ReasonEngineRuntimeLabelBackfillFailed           = "EngineRuntimeLabelBackfillFailed"

	engineRuntimeLabelBackfillRetryLimit = 3
	// engineRuntimeLabelBackfillRetryAfter is the first scheduled retry once an
	// object's label patch has failed engineRuntimeLabelBackfillRetryLimit
	// times. Each further failure doubles it, up to
	// engineRuntimeLabelBackfillMaxRetryAfter.
	engineRuntimeLabelBackfillRetryAfter    = 30 * time.Second
	engineRuntimeLabelBackfillMaxRetryAfter = 5 * time.Minute
	// engineRuntimeLabelDriftRescanAfter delays the rescan after a scan that
	// drift invalidated while it ran.
	engineRuntimeLabelDriftRescanAfter = time.Second
)

// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=clusterengineruntimeprofiles,verbs=get;list;watch
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=clusterengineruntimeprofiles/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=rolebasedgroups,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=rolebasedgroupsets,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// ClusterEngineRuntimeProfileReconciler maintains the KEP-531 reference
// tracking: status.referenceCount, the referencedGeneration baseline and
// the Frozen condition, plus the webhook-bypass detection event. Enforcement
// is the admission webhook's; status is display and detection surface only —
// rendering never consults it, and it is never authoritative.
type ClusterEngineRuntimeProfileReconciler struct {
	client.Client
	Recorder                          record.EventRecorder
	statusExpectations                expectations.ResourceVersionExpectation
	pendingStatusUIDs                 sync.Map // profile name -> UID, for cleanup on deletion or replacement
	warnedEngineRuntimeLabelBackfill  sync.Map
	engineRuntimeLabelBackfillFailure sync.Map
	engineRuntimeLabelBackfillFlight  singleflight.Group
}

type engineRuntimeLabelBackfillKey struct {
	Kind      string
	Namespace string
	Name      string
	UID       string
}

type engineRuntimeLabelBackfillFailureState struct {
	mu         sync.Mutex
	generation int64
	attempts   int
	retryAt    time.Time
	warned     bool
}

func NewClusterEngineRuntimeProfileReconciler(mgr ctrl.Manager) *ClusterEngineRuntimeProfileReconciler {
	return newProfileReconciler(mgr.GetClient(), mgr.GetEventRecorderFor("clusterengineruntimeprofile-controller"))
}

func newProfileReconciler(c client.Client, recorder record.EventRecorder) *ClusterEngineRuntimeProfileReconciler {
	return &ClusterEngineRuntimeProfileReconciler{
		Client:             c,
		Recorder:           recorder,
		statusExpectations: expectations.NewResourceVersionExpectation(),
	}
}

// Only the worker for this name consumes expectations. An informer callback
// could clear one after Get returned a stale snapshot but before we check it.
func (r *ClusterEngineRuntimeProfileReconciler) statusCacheRetryAfter(name string, profile *workloadsv1alpha2.ClusterEngineRuntimeProfile) time.Duration {
	pendingUID, pending := r.pendingStatusUIDs.Load(name)
	if !pending {
		return 0
	}
	uid := pendingUID.(types.UID)
	if profile == nil || profile.UID != uid || !profile.DeletionTimestamp.IsZero() {
		r.statusExpectations.Delete(&metav1.ObjectMeta{UID: uid})
	} else if satisfied, elapsed := r.statusExpectations.IsSatisfied(profile); !satisfied {
		return min(time.Second+elapsed, 30*time.Second)
	}
	r.pendingStatusUIDs.Delete(name)
	return 0
}

// Reconcile recomputes the profile's live reference set and writes status
// only on change. The referencedGeneration baseline records the profile's
// metadata.generation on the none-to-referenced transition, never refreshes
// while referenced, and clears when the last reference leaves; a live
// generation that drifts from it is precise evidence of a spec edit made
// while referenced, surfacing as the Frozen condition's drifted reason and a
// one-shot warning event.
func (r *ClusterEngineRuntimeProfileReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	profile := &workloadsv1alpha2.ClusterEngineRuntimeProfile{}
	if err := r.Get(ctx, req.NamespacedName, profile); err != nil {
		if apierrors.IsNotFound(err) {
			r.statusCacheRetryAfter(req.Name, nil)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	statusRetryAfter := r.statusCacheRetryAfter(req.Name, profile)
	// A profile mid-deletion is going away; tracking on a terminating
	// object only races the delete.
	if !profile.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	logger := log.FromContext(ctx).WithValues("clusterengineruntimeprofile", profile.Name)
	ctx = ctrl.LoggerInto(ctx, logger)

	// An RBG or RBGSet event can arrive before our last status write.
	// Status-only updates are filtered, so retry the original request.
	if statusRetryAfter > 0 {
		logger.V(1).Info("Waiting for the profile cache to observe the status write",
			"resourceVersion", profile.ResourceVersion, "requeueAfter", statusRetryAfter)
	} else if err := r.reconcileProfileStatus(ctx, profile); err != nil {
		return ctrl.Result{}, err
	}

	// Removing the last reference may enqueue only this profile, which can
	// disappear before the retry. Repair labels even while status waits.
	result, err := r.backfillHasEngineRuntimesLabels(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if result.RequeueAfter > 0 {
		logger.Info("scheduled engine runtime label backfill retry",
			"requeueAfter", result.RequeueAfter)
	}
	result.RequeueAfter = engineRuntimeLabelBackfillNextRetry(result.RequeueAfter, statusRetryAfter)
	return result, nil
}

func (r *ClusterEngineRuntimeProfileReconciler) reconcileProfileStatus(ctx context.Context, profile *workloadsv1alpha2.ClusterEngineRuntimeProfile) error {
	// The controller is the label's authority during convergence: it scans
	// through the informer cache (no apiserver List cost) and uses the
	// label-independent variant, so reference counting stays correct while
	// pre-label objects are being backfilled.
	refs, err := workloadsv1alpha2.ListAllEngineRuntimeProfileReferences(ctx, r.Client, profile.Name)
	if err != nil {
		return fmt.Errorf("listing engine runtime profile references: %w", err)
	}

	desired := *profile.Status.DeepCopy()
	changed := false

	desired.ReferenceCount = int32(len(refs))
	if desired.ReferenceCount != profile.Status.ReferenceCount {
		changed = true
	}

	mutatedWhileReferenced := false
	if len(refs) > 0 {
		if desired.ReferencedGeneration == 0 {
			desired.ReferencedGeneration = profile.Generation
			changed = true
		}
		reason := workloadsv1alpha2.ReasonReferenced
		message := fmt.Sprintf(
			"%d live reference(s); the profile's spec is frozen while referenced", len(refs))
		if profile.Generation != desired.ReferencedGeneration {
			reason = workloadsv1alpha2.ReasonSpecChangedWhileReferenced
			message = fmt.Sprintf(
				"the spec changed since the baseline was recorded: metadata.generation %d no longer matches the "+
					"referencedGeneration baseline %d — a write the webhook let through, or a legal edit in a "+
					"zero-reference window the controller never observed",
				profile.Generation, desired.ReferencedGeneration)
			// Bypass detection: emit the warning once, on the reason flip from
			// Referenced (or from no condition) into the drifted reason. The
			// signal fires on the spec-change paths the webhook did not block,
			// evidence of the webhook's absence rather than silence; a
			// same-name recreate (a CREATE, not a spec change) is the watch's
			// one blind spot among them.
			previous := apimeta.FindStatusCondition(profile.Status.Conditions, workloadsv1alpha2.FrozenConditionType)
			mutatedWhileReferenced = previous == nil || previous.Reason != workloadsv1alpha2.ReasonSpecChangedWhileReferenced
		}
		if apimeta.SetStatusCondition(&desired.Conditions, metav1.Condition{
			Type:               workloadsv1alpha2.FrozenConditionType,
			Status:             metav1.ConditionTrue,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: profile.Generation,
		}) {
			changed = true
		}
	} else {
		if desired.ReferencedGeneration != 0 {
			desired.ReferencedGeneration = 0
			changed = true
		}
		if apimeta.RemoveStatusCondition(&desired.Conditions, workloadsv1alpha2.FrozenConditionType) {
			changed = true
		}
	}

	if changed {
		profile.Status = desired
		if err := r.Status().Update(ctx, profile); err != nil {
			return fmt.Errorf("updating engine runtime profile status: %w", err)
		}
		r.statusExpectations.Expect(profile)
		r.pendingStatusUIDs.Store(profile.Name, profile.UID)
	}

	if mutatedWhileReferenced {
		r.Recorder.Event(profile, corev1.EventTypeWarning, ReasonEngineRuntimeProfileMutatedWhileReferenced,
			fmt.Sprintf(
				"the spec of referenced engine runtime profile %q changed since the baseline was recorded (generation %d, baseline %d) — a write the webhook did not block or a legal edit in a zero-reference window never observed; check the validating webhook configuration; renders read the drifted spec live",
				profile.Name, profile.Generation, desired.ReferencedGeneration))
	}

	return nil
}

// backfillHasEngineRuntimesLabels converges the has-engine-runtimes label
// onto RoleBasedGroups and RoleBasedGroupSets whose writes predate the
// label (the upgrade path), or bypassed the admission defaulters
// (--enable-webhooks=none). The scan runs on the manager's informer cache;
// only objects whose label state disagrees with their spec are patched, so
// steady state costs one cached List and no writes. Label-only changes to
// has-engine-runtimes deliberately requeue the referenced profiles so a
// bypassed write is repaired.
func (r *ClusterEngineRuntimeProfileReconciler) backfillHasEngineRuntimesLabels(ctx context.Context) (ctrl.Result, error) {
	value, err, _ := r.engineRuntimeLabelBackfillFlight.Do(
		"engine-runtime-label-backfill",
		func() (interface{}, error) {
			return r.runEngineRuntimeLabelBackfill(ctx)
		},
	)
	result, ok := value.(ctrl.Result)
	if !ok {
		result = ctrl.Result{}
	}
	return result, err
}

func (r *ClusterEngineRuntimeProfileReconciler) runEngineRuntimeLabelBackfill(ctx context.Context) (ctrl.Result, error) {
	if workloadsv1alpha2.EngineRuntimeLabelConverged() {
		// Every admitted write maintains the label, so this controller
		// short-circuits while the process-local gate is converged. Bypassed
		// writes can un-converge the gate and trigger a rescan.
		return ctrl.Result{}, nil
	}
	epoch := workloadsv1alpha2.BeginEngineRuntimeLabelScan()
	var allErrs []error
	stuck := false
	var requeueAfter time.Duration
	rbgList := &workloadsv1alpha2.RoleBasedGroupList{}
	if err := r.List(ctx, rbgList); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing rolebasedgroups for engine runtime label backfill: %w", err)
	}
	for i := range rbgList.Items {
		rbg := &rbgList.Items[i]
		outcome, err := r.backfillEngineRuntimeLabel(ctx, rbg)
		if err != nil {
			allErrs = append(allErrs, err)
		}
		stuck = stuck || outcome.stuck
		requeueAfter = engineRuntimeLabelBackfillNextRetry(requeueAfter, outcome.requeueAfter)
	}

	rbgsList := &workloadsv1alpha2.RoleBasedGroupSetList{}
	if err := r.List(ctx, rbgsList); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing rolebasedgroupsets for engine runtime label backfill: %w", err)
	}
	for i := range rbgsList.Items {
		rbgs := &rbgsList.Items[i]
		outcome, err := r.backfillEngineRuntimeLabel(ctx, rbgs)
		if err != nil {
			allErrs = append(allErrs, err)
		}
		stuck = stuck || outcome.stuck
		requeueAfter = engineRuntimeLabelBackfillNextRetry(requeueAfter, outcome.requeueAfter)
	}
	if len(allErrs) > 0 {
		return ctrl.Result{}, utilerrors.NewAggregate(allErrs)
	}
	if workloadsv1alpha2.EngineRuntimeLabelDriftedSince(epoch) {
		// Drift arrived while this scan ran, and the reconcile it enqueued may
		// have joined this scan through the singleflight. Rescan soon instead of
		// leaving the drifted object to another object's backoff, or to an
		// unrelated event when a skipped object schedules no retry. Each object
		// keeps its own retry time.
		return ctrl.Result{RequeueAfter: engineRuntimeLabelBackfillNextRetry(requeueAfter, engineRuntimeLabelDriftRescanAfter)}, nil
	}
	if requeueAfter > 0 {
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}
	if stuck {
		return ctrl.Result{}, nil
	}
	// A clean scan—possibly after successful label patches—with no errors,
	// skipped objects, scheduled retries, or concurrent drift: the scoped
	// admission lookup can take over from the unscoped fallback.
	if !workloadsv1alpha2.CompleteEngineRuntimeLabelScan(epoch) {
		// Drift arrived after the check above; rescan for the same reason.
		return ctrl.Result{RequeueAfter: engineRuntimeLabelDriftRescanAfter}, nil
	}
	return ctrl.Result{}, nil
}

type engineRuntimeLabelBackfillOutcome struct {
	stuck        bool
	requeueAfter time.Duration
}

func (r *ClusterEngineRuntimeProfileReconciler) backfillEngineRuntimeLabel(
	ctx context.Context, obj client.Object,
) (engineRuntimeLabelBackfillOutcome, error) {
	key := engineRuntimeLabelBackfillKeyForObject(obj)
	if engineRuntimeLabelObjectMatches(obj) {
		r.engineRuntimeLabelBackfillFailure.Delete(key)
		r.warnedEngineRuntimeLabelBackfill.Delete(key)
		return engineRuntimeLabelBackfillOutcome{}, nil
	}
	if metadataBackfillWouldChangeSpec(ctx, obj) {
		r.warnEngineRuntimeLabelBackfillSkipped(obj)
		return engineRuntimeLabelBackfillOutcome{stuck: true}, nil
	}

	attempt, retryAfter := r.shouldAttemptEngineRuntimeLabelBackfill(obj, time.Now())
	if !attempt {
		return engineRuntimeLabelBackfillOutcome{stuck: true, requeueAfter: retryAfter}, nil
	}

	base := obj.DeepCopyObject().(client.Object)
	setEngineRuntimeLabelObject(obj)
	if err := r.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		retry, scheduledRetry := r.recordEngineRuntimeLabelBackfillFailure(obj, err, time.Now())
		outcome := engineRuntimeLabelBackfillOutcome{
			stuck:        !apierrors.IsNotFound(err),
			requeueAfter: scheduledRetry,
		}
		if !retry {
			return outcome, nil
		}
		return outcome, fmt.Errorf(
			"backfilling engine runtime label on %s %s/%s: %w",
			engineRuntimeLabelObjectKind(obj), obj.GetNamespace(), obj.GetName(), err)
	}

	r.engineRuntimeLabelBackfillFailure.Delete(key)
	return engineRuntimeLabelBackfillOutcome{}, nil
}

func engineRuntimeLabelBackfillNextRetry(current, candidate time.Duration) time.Duration {
	if candidate > 0 && (current == 0 || candidate < current) {
		return candidate
	}
	return current
}

// engineRuntimeLabelBackfillRetryDelay returns how long to wait before the next
// label patch after the given number of consecutive failures, once they have
// reached engineRuntimeLabelBackfillRetryLimit. The gate is global, so every
// profile reconcile requeues on the earliest retry; backing off keeps an object
// whose patch keeps failing from requeueing every profile at a short fixed
// interval for as long as it stays unlabeled.
func engineRuntimeLabelBackfillRetryDelay(attempts int) time.Duration {
	delay := engineRuntimeLabelBackfillRetryAfter
	for i := engineRuntimeLabelBackfillRetryLimit; i < attempts && delay < engineRuntimeLabelBackfillMaxRetryAfter; i++ {
		delay *= 2
	}
	return min(delay, engineRuntimeLabelBackfillMaxRetryAfter)
}

// recordEngineRuntimeLabelBackfillFailure records one failed label patch. Before
// the warning threshold it asks the caller to retry with an error; at and after
// the threshold it emits one warning and schedules the next retry, backing off
// up to engineRuntimeLabelBackfillMaxRetryAfter.
func (r *ClusterEngineRuntimeProfileReconciler) recordEngineRuntimeLabelBackfillFailure(
	obj client.Object, err error, now time.Time,
) (bool, time.Duration) {
	if apierrors.IsNotFound(err) {
		r.engineRuntimeLabelBackfillFailure.Delete(engineRuntimeLabelBackfillKeyForObject(obj))
		return false, 0
	}

	key := engineRuntimeLabelBackfillKeyForObject(obj)
	value, _ := r.engineRuntimeLabelBackfillFailure.LoadOrStore(key, &engineRuntimeLabelBackfillFailureState{
		generation: obj.GetGeneration(),
	})
	state, ok := value.(*engineRuntimeLabelBackfillFailureState)
	if !ok {
		return true, 0
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	state.generation = obj.GetGeneration()
	state.attempts++
	if state.attempts < engineRuntimeLabelBackfillRetryLimit {
		return true, 0
	}
	if !state.warned {
		state.warned = true
		if r.Recorder != nil {
			r.Recorder.Event(obj, corev1.EventTypeWarning, ReasonEngineRuntimeLabelBackfillFailed,
				fmt.Sprintf("the engine runtime label backfill failed %d times: %v; the object stays unlabeled, admission keeps the unscoped lookup, and retries continue after %s, doubling up to every %s",
					state.attempts, err, engineRuntimeLabelBackfillRetryAfter, engineRuntimeLabelBackfillMaxRetryAfter))
		}
	}
	retryAfter := engineRuntimeLabelBackfillRetryDelay(state.attempts)
	state.retryAt = now.Add(retryAfter)
	return false, retryAfter
}

// shouldAttemptEngineRuntimeLabelBackfill reports whether the object's retry
// window has elapsed and the next patch may be attempted. A spec change allows
// one attempt at once, so an edit that fixes the failure converges without
// waiting. It keeps the failure count and the warning: scaling an object is a
// spec change too, and an autoscaled object whose patch keeps failing would
// otherwise never back off.
func (r *ClusterEngineRuntimeProfileReconciler) shouldAttemptEngineRuntimeLabelBackfill(
	obj client.Object, now time.Time,
) (bool, time.Duration) {
	key := engineRuntimeLabelBackfillKeyForObject(obj)
	value, loaded := r.engineRuntimeLabelBackfillFailure.Load(key)
	if !loaded {
		return true, 0
	}
	state, ok := value.(*engineRuntimeLabelBackfillFailureState)
	if !ok {
		return true, 0
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if state.generation != obj.GetGeneration() {
		state.generation = obj.GetGeneration()
		state.retryAt = time.Time{}
		return true, 0
	}
	if state.attempts < engineRuntimeLabelBackfillRetryLimit {
		return true, 0
	}
	if now.Before(state.retryAt) {
		return false, state.retryAt.Sub(now)
	}
	return true, 0
}

func engineRuntimeLabelBackfillKeyForObject(obj client.Object) engineRuntimeLabelBackfillKey {
	key := engineRuntimeLabelBackfillKey{
		Namespace: obj.GetNamespace(),
		Name:      obj.GetName(),
		UID:       string(obj.GetUID()),
	}
	key.Kind = engineRuntimeLabelObjectKind(obj)
	return key
}

func engineRuntimeLabelObjectKind(obj client.Object) string {
	switch obj.(type) {
	case *workloadsv1alpha2.RoleBasedGroup:
		return "RoleBasedGroup"
	case *workloadsv1alpha2.RoleBasedGroupSet:
		return "RoleBasedGroupSet"
	default:
		return ""
	}
}

func engineRuntimeLabelObjectMatches(obj client.Object) bool {
	switch typed := obj.(type) {
	case *workloadsv1alpha2.RoleBasedGroup:
		return workloadsv1alpha2.EngineRuntimeLabelMatchesSpec(typed.Labels, &typed.Spec)
	case *workloadsv1alpha2.RoleBasedGroupSet:
		return workloadsv1alpha2.EngineRuntimeLabelMatchesSpec(typed.Labels, &typed.Spec.GroupTemplate.Spec)
	default:
		return false
	}
}

func setEngineRuntimeLabelObject(obj client.Object) {
	switch typed := obj.(type) {
	case *workloadsv1alpha2.RoleBasedGroup:
		workloadsv1alpha2.SetHasEngineRuntimesLabel(typed)
	case *workloadsv1alpha2.RoleBasedGroupSet:
		workloadsv1alpha2.SetRoleBasedGroupSetHasEngineRuntimesLabel(typed)
	}
}

func (r *ClusterEngineRuntimeProfileReconciler) warnEngineRuntimeLabelBackfillSkipped(obj client.Object) {
	if r.Recorder == nil {
		return
	}
	key := engineRuntimeLabelBackfillKeyForObject(obj)
	if _, warned := r.warnedEngineRuntimeLabelBackfill.LoadOrStore(key, struct{}{}); warned {
		return
	}
	r.Recorder.Event(obj, corev1.EventTypeWarning, ReasonEngineRuntimeLabelBackfillSkipped,
		"the engine runtime label backfill skipped this object because the mutating webhook would also normalize its stored spec; touch the object to let the webhook label it")
}

// SetupWithManager registers the controller. The CERP watch carries the
// tracking; the RBG and RBGSet watches enqueue the profiles each object's
// roles reference. Spec-generation changes recompute the count, while
// engine-runtime label changes requeue the backfill after a bypassed write.
func (r *ClusterEngineRuntimeProfileReconciler) SetupWithManager(mgr ctrl.Manager, options controller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(options).
		For(&workloadsv1alpha2.ClusterEngineRuntimeProfile{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&workloadsv1alpha2.RoleBasedGroup{},
			r.engineRuntimeProfileRequestsForRBG(),
			builder.WithPredicates(engineRuntimeLabelOrGenerationChanged())).
		Watches(&workloadsv1alpha2.RoleBasedGroupSet{},
			r.engineRuntimeProfileRequestsForRBGSet(),
			builder.WithPredicates(engineRuntimeLabelOrGenerationChanged())).
		Named("clusterengineruntimeprofile-controller").
		Complete(r)
}

func (r *ClusterEngineRuntimeProfileReconciler) engineRuntimeProfileRequestsForRBG() handler.EventHandler {
	return handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			rbg, ok := e.Object.(*workloadsv1alpha2.RoleBasedGroup)
			if !ok {
				return
			}
			requests := profilesReferencedBy(&rbg.Spec)
			if len(requests) > 0 {
				markEngineRuntimeLabelDrift(rbg.Labels, &rbg.Spec)
			}
			addProfileRequests(q, requests)
		},
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldRBG, oldOK := e.ObjectOld.(*workloadsv1alpha2.RoleBasedGroup)
			newRBG, newOK := e.ObjectNew.(*workloadsv1alpha2.RoleBasedGroup)
			if !oldOK || !newOK {
				return
			}
			oldRequests := profilesReferencedBy(&oldRBG.Spec)
			newRequests := profilesReferencedBy(&newRBG.Spec)
			if len(oldRequests) > 0 || len(newRequests) > 0 {
				markEngineRuntimeLabelDrift(newRBG.Labels, &newRBG.Spec)
			}
			// Enqueue the union so removing the last reference still repairs a
			// stale label left behind by a bypassed write.
			addProfileRequests(q, oldRequests, newRequests)
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			rbg, ok := e.Object.(*workloadsv1alpha2.RoleBasedGroup)
			if !ok {
				return
			}
			r.engineRuntimeLabelBackfillFailure.Delete(engineRuntimeLabelBackfillKeyForObject(rbg))
			r.warnedEngineRuntimeLabelBackfill.Delete(engineRuntimeLabelBackfillKeyForObject(rbg))
			addProfileRequests(q, profilesReferencedBy(&rbg.Spec))
		},
	}
}

func (r *ClusterEngineRuntimeProfileReconciler) engineRuntimeProfileRequestsForRBGSet() handler.EventHandler {
	return handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			rbgs, ok := e.Object.(*workloadsv1alpha2.RoleBasedGroupSet)
			if !ok {
				return
			}
			requests := profilesReferencedBy(&rbgs.Spec.GroupTemplate.Spec)
			if len(requests) > 0 {
				markEngineRuntimeLabelDrift(rbgs.Labels, &rbgs.Spec.GroupTemplate.Spec)
			}
			addProfileRequests(q, requests)
		},
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldRBGS, oldOK := e.ObjectOld.(*workloadsv1alpha2.RoleBasedGroupSet)
			newRBGS, newOK := e.ObjectNew.(*workloadsv1alpha2.RoleBasedGroupSet)
			if !oldOK || !newOK {
				return
			}
			oldRequests := profilesReferencedBy(&oldRBGS.Spec.GroupTemplate.Spec)
			newRequests := profilesReferencedBy(&newRBGS.Spec.GroupTemplate.Spec)
			if len(oldRequests) > 0 || len(newRequests) > 0 {
				markEngineRuntimeLabelDrift(newRBGS.Labels, &newRBGS.Spec.GroupTemplate.Spec)
			}
			addProfileRequests(q, oldRequests, newRequests)
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			rbgs, ok := e.Object.(*workloadsv1alpha2.RoleBasedGroupSet)
			if !ok {
				return
			}
			r.engineRuntimeLabelBackfillFailure.Delete(engineRuntimeLabelBackfillKeyForObject(rbgs))
			r.warnedEngineRuntimeLabelBackfill.Delete(engineRuntimeLabelBackfillKeyForObject(rbgs))
			addProfileRequests(q, profilesReferencedBy(&rbgs.Spec.GroupTemplate.Spec))
		},
	}
}

func addProfileRequests(
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
	requests ...[]reconcile.Request,
) {
	seen := make(map[reconcile.Request]struct{})
	for _, group := range requests {
		for _, request := range group {
			if _, ok := seen[request]; ok {
				continue
			}
			seen[request] = struct{}{}
			q.Add(request)
		}
	}
}

// markEngineRuntimeLabelDrift un-converges the gate before the queued
// profile reconcile runs, so a bypassed label-only write cannot hide behind
// an already-converged gate. Callers invoke it only for events that enqueue at
// least one profile request; the startup scanner owns no-reference label
// mismatches.
func markEngineRuntimeLabelDrift(labels map[string]string, spec *workloadsv1alpha2.RoleBasedGroupSpec) {
	if !workloadsv1alpha2.EngineRuntimeLabelMatchesSpec(labels, spec) {
		workloadsv1alpha2.MarkEngineRuntimeLabelDrift()
	}
}

func engineRuntimeLabelOrGenerationChanged() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetLabels()[constants.HasEngineRuntimesLabelKey] !=
					e.ObjectNew.GetLabels()[constants.HasEngineRuntimesLabelKey]
			},
		},
	)
}

func profilesReferencedBy(spec *workloadsv1alpha2.RoleBasedGroupSpec) []reconcile.Request {
	var requests []reconcile.Request
	seen := make(map[string]struct{})
	for i := range spec.Roles {
		for _, er := range spec.Roles[i].EngineRuntimes {
			if er.ProfileName == "" {
				continue
			}
			if _, dup := seen[er.ProfileName]; dup {
				continue
			}
			seen[er.ProfileName] = struct{}{}
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: er.ProfileName}})
		}
	}
	return requests
}
