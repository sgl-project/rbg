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
	"fmt"
	"reflect"
	"sort"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
	utilclient "sigs.k8s.io/rbgs/pkg/utils/client"
)

// RoleBasedGroupSetReconciler reconciles a RoleBasedGroupSet object
type RoleBasedGroupSetReconciler struct {
	client    client.Client
	apiReader client.Reader
	scheme    *runtime.Scheme
	recorder  record.EventRecorder
}

func NewRoleBasedGroupSetReconciler(mgr ctrl.Manager) *RoleBasedGroupSetReconciler {
	return &RoleBasedGroupSetReconciler{
		client:    utilclient.NewClientWithUserAgent(mgr, "rolebasedgroupset"),
		apiReader: mgr.GetAPIReader(),
		scheme:    mgr.GetScheme(),
		recorder:  mgr.GetEventRecorderFor("rbgset-controller"),
	}
}

// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=rolebasedgroupsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=rolebasedgroupsets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=rolebasedgroupsets/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=clusterengineruntimeprofiles,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=workloads.x-k8s.io,resources=clusterengineruntimeprofiles/status,verbs=get;update;patch

// Reconcile is the main reconciliation logic for RoleBasedGroupSet
func (r *RoleBasedGroupSetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("rbgset", req.NamespacedName)
	ctx = ctrl.LoggerInto(ctx, logger)
	logger.Info("Start to reconcile rbgset")

	// 1. Fetch the RoleBasedGroupSet instance.
	rbgset := &workloadsv1alpha2.RoleBasedGroupSet{}
	if err := r.client.Get(ctx, req.NamespacedName, rbgset); err != nil {
		// Ignore not-found errors, which can happen after an object has been deleted.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !rbgset.DeletionTimestamp.IsZero() {
		logger.Info("rbgset is deleting, skip reconcile")
		return ctrl.Result{}, nil
	}
	if rbgset.Spec.RolloutStrategy != nil {
		return r.reconcileRollingGroupSet(ctx, req.NamespacedName)
	}

	// A template that still names a workload type v0.10.0 cannot reconcile fails admission on every
	// child write, so this set would retry forever with nothing in status to explain it. Record
	// the blocker once per generation and stop converging children; the scale-down below still
	// runs so the set can shrink.
	// The decision reads the informer's copy here, unlike the rolling path, which reads the set
	// live first: both writes this decision leads to re-read the parent, writeFrozenStatus under
	// its UID and generation guard and each frozen delete through recheckGroupSetBeforeFrozenDelete,
	// so a stale copy can change what is reported but not what is deleted.
	frozen, err := r.freezeOnDeprecatedTemplate(ctx, rbgset)
	if err != nil {
		return ctrl.Result{}, err
	}

	// 2. List all child RoleBasedGroup instances currently associated with this RoleBasedGroupSet.
	var rbglist workloadsv1alpha2.RoleBasedGroupList
	selector, _ := labels.Parse(fmt.Sprintf("%s=%s", constants.GroupSetNameLabelKey, rbgset.Name))
	if err := r.client.List(
		ctx, &rbglist, client.InNamespace(rbgset.Namespace), client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		logger.Error(err, "Failed to list child RoleBasedGroups")
		return ctrl.Result{}, err
	}
	// The set and its children come from separate informers, so the cached set can predate the
	// deletion that released an orphan in this listing. This runs while frozen too: the deletes
	// below are permanent then, and they must not run for a parent that was replaced or is being
	// deleted with cascade=orphan. The recheck is read-only, and it only reads when an orphan is
	// in the listing.
	if err := r.recheckGroupSetForListedOrphans(ctx, rbgset, rbglist.Items); err != nil {
		// A set deleted since the listing has no children left to adopt or delete, so the reconcile
		// stops quietly instead of requeueing an object that no longer exists. The guard errors the
		// helper returns for a replaced or deleting parent stay real errors.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// 3. Calculate the difference between the desired state and the current state to determine which RBGs to create or delete.
	existingRBGs, rbgsToDelete, err := r.indexChildren(ctx, rbgset, rbglist.Items, frozen)
	if err != nil {
		return ctrl.Result{}, err
	}

	desiredReplicas := int(*rbgset.Spec.Replicas)

	// Determine which RBGs need to be deleted (e.g., index is out of bounds of desired replicas).
	// This runs before the create list is built because the frozen path returns straight after the
	// scale-down and never creates a child, so building that list for it would be wasted work.
	for index, rbg := range existingRBGs {
		if index >= desiredReplicas {
			rbgsToDelete = append(rbgsToDelete, rbg)
		}
	}

	var rbgsToCreate []*workloadsv1alpha2.RoleBasedGroup
	// Determine which RBGs need to be created.
	if !frozen {
		for i := 0; i < desiredReplicas; i++ {
			if _, exists := existingRBGs[i]; !exists {
				rbg := newRBGForSet(rbgset, i)
				rbgsToCreate = append(rbgsToCreate, rbg)
			}
		}
	}

	// A frozen set that still carries a Rolling condition loses it before the deletes below, which
	// are permanent. The FrozenInvalidSpec marker is the only durable evidence that the stored
	// checkpoint can predate a frozen shrink, so a crash between a delete and a later write would
	// lose the clamp for good. A non-rolling set that never rolled has no condition, and the normal
	// path removes it, so it must not gain one here.
	if frozen {
		if meta.FindStatusCondition(rbgset.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling)) != nil {
			if err := r.markFrozenRollingCondition(ctx, rbgset); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	// 4. Perform operations in optimized order.
	// First, scale down to avoid unnecessary updates on RBGs that will be deleted.
	if len(rbgsToDelete) > 0 {
		// A frozen delete is permanent, and no status-write guard can protect the delete itself, so
		// the parent is read live right before each delete. Steady-state reconciles pay nothing.
		var beforeDelete func() error
		if frozen {
			beforeDelete = func() error { return r.recheckGroupSetBeforeFrozenDelete(ctx, rbgset) }
		}
		logger.Info(
			fmt.Sprintf("Scaling down RoleBasedGroups, %d -> %d", len(existingRBGs), desiredReplicas), "count",
			len(rbgsToDelete),
		)
		if err := r.scaleDown(ctx, rbgsToDelete, beforeDelete); err != nil {
			logger.Error(err, "Failed to scale down")
			return ctrl.Result{}, err
		}
	}

	// A frozen set stops here: the blocker is already on the status and children must not be
	// created or patched for this generation. Deletes above still ran, so the set can shrink, and
	// the counts are refreshed because they have to follow the children even while frozen.
	if frozen {
		// A non-rolling set has no partition to resolve, so zero is the real value, not an unknown one.
		noPartition := int32(0)
		return ctrl.Result{}, r.refreshFrozenSetCounts(ctx, rbgset, &noPartition)
	}

	// Filter out RBGs that are going to be deleted from update candidates
	rbgsToDeleteMap := make(map[string]bool)
	for _, rbg := range rbgsToDelete {
		rbgsToDeleteMap[rbg.Name] = true
	}

	// Check for updates needed on existing RBGs that won't be deleted
	var rbgsToUpdate []*workloadsv1alpha2.RoleBasedGroup
	for _, rbg := range existingRBGs {
		// Skip RBGs that are being deleted
		if rbgsToDeleteMap[rbg.Name] {
			continue
		}
		if r.needsUpdate(rbgset, rbg) {
			rbgsToUpdate = append(rbgsToUpdate, rbg)
		}
	}

	// Then, update existing RBGs that remain
	if len(rbgsToUpdate) > 0 {
		logger.Info("Updating existing RoleBasedGroups", "count", len(rbgsToUpdate))
		if err := r.updateExistingRBGs(ctx, rbgset, rbgsToUpdate); err != nil {
			logger.Error(err, "Failed to update existing RBGs")
			return ctrl.Result{}, err
		}
	}

	// Finally, scale up to create new RBGs
	if len(rbgsToCreate) > 0 {
		logger.Info(
			fmt.Sprintf("Scaling up RoleBasedGroups, %d -> %d", len(existingRBGs), desiredReplicas), "count",
			len(rbgsToCreate),
		)
		if err := r.scaleUp(ctx, rbgset, rbgsToCreate); err != nil {
			logger.Error(err, "Failed to scale up")
			// Returning an error will trigger a requeue.
			return ctrl.Result{}, err
		}
	}

	// 5. Update the status after all operations are complete.
	// After scaling, re-list the children to ensure the status is accurate.
	if err := r.client.List(
		ctx, &rbglist, client.InNamespace(rbgset.Namespace), client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		logger.Error(err, "Failed to re-list child RoleBasedGroups for status update")
		return ctrl.Result{}, err
	}
	r.filterOwnedItems(&rbglist, rbgset)
	if err := r.updateStatus(ctx, rbgset, &rbglist); err != nil {
		logger.Error(err, "Failed to update RoleBasedGroupSet status")
		return ctrl.Result{}, err
	}

	logger.Info("Successfully reconciled rbgset")
	return ctrl.Result{}, nil
}

// freezeOnDeprecatedTemplate records an InvalidSpec blocker on the set when its template still
// names a workload type v0.10.0 cannot reconcile, and reports whether the reconcile has to stop
// converging children. Both admission-rejection classes are covered: a type removed in v0.10.0 and
// a type that is simply unsupported, since either one fails every child write. The warning event is
// gated on the generation, so a permanently invalid object emits it once instead of on every
// backoff retry.
func (r *RoleBasedGroupSetReconciler) freezeOnDeprecatedTemplate(
	ctx context.Context, rbgset *workloadsv1alpha2.RoleBasedGroupSet,
) (bool, error) {
	validationErr := workloadsv1alpha2.ValidateNoDeprecatedWorkloadTypes(
		"spec.groupTemplate.spec.roles", rbgset.Spec.GroupTemplate.Spec.Roles,
	)
	if unsupportedErr := workloadsv1alpha2.ValidateNoUnsupportedWorkloadTypes(
		"spec.groupTemplate.spec.roles", rbgset.Spec.GroupTemplate.Spec.Roles,
	); unsupportedErr != nil {
		validationErr = utilerrors.NewAggregate([]error{validationErr, unsupportedErr})
	}
	if validationErr == nil {
		return false, nil
	}

	logger := log.FromContext(ctx)
	previous := meta.FindStatusCondition(
		rbgset.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetReady),
	)
	alreadyReported := previous != nil &&
		previous.Status == metav1.ConditionFalse &&
		previous.Reason == constants.ProgressingReasonInvalidSpec &&
		previous.ObservedGeneration == rbgset.Generation
	// The write is gated on a real change. A frozen object keeps receiving child events and
	// periodic reconciles, and writeFrozenStatus re-reads the set before writing, so the point of
	// the gate is to skip a no-op status write and the watch event it would feed back, not to
	// dodge a conflict.
	if alreadyReported && rbgset.Status.ObservedGeneration == rbgset.Generation {
		return true, nil
	}

	condition := metav1.Condition{
		Type:               string(workloadsv1alpha2.RoleBasedGroupSetReady),
		Status:             metav1.ConditionFalse,
		Reason:             constants.ProgressingReasonInvalidSpec,
		Message:            validationErr.Error(),
		ObservedGeneration: rbgset.Generation,
	}
	// Retry on a conflict against a fresh read, the way updateRollingGroupSetStatus writes, so a
	// cached copy cannot turn the blocker into backoff.
	// Whether to warn is decided from the object the write actually reads: a child-event
	// reconcile can start before the set informer applies this write, and the cached copy would
	// then emit the once-per-generation warning a second time.
	warn := false
	if err := r.writeFrozenStatus(ctx, rbgset, func(latest *workloadsv1alpha2.RoleBasedGroupSet) bool {
		if current := meta.FindStatusCondition(latest.Status.Conditions, condition.Type); current == nil ||
			current.Status != condition.Status || current.Reason != condition.Reason ||
			current.Message != condition.Message || current.ObservedGeneration != condition.ObservedGeneration {
			warn = true
		}
		changed := meta.SetStatusCondition(&latest.Status.Conditions, condition)
		if latest.Status.ObservedGeneration != latest.Generation {
			latest.Status.ObservedGeneration = latest.Generation
			changed = true
		}
		return changed
	}); err != nil {
		return true, err
	}
	// Emitted only once the blocker is durable: a failed write must not consume the
	// once-per-generation event.
	if warn {
		r.recorder.Event(
			rbgset, corev1.EventTypeWarning, constants.ProgressingReasonInvalidSpec,
			validationErr.Error(),
		)
	}
	logger.Info(
		"RoleBasedGroupSet template names a workload type v0.10.0 cannot reconcile; skipping child convergence",
		"reason", validationErr.Error(),
	)
	return true, nil
}

// refreshFrozenSetCounts republishes a frozen set's child counts. The blocker describes the
// template, not the children, so the counts still have to follow them: this reconcile's own
// scale-down, a garbage collection or a manual child deletion otherwise leaves Status.Replicas
// and Status.ReadyReplicas stale while ObservedGeneration claims the current generation. Only the
// counts and the observed generation are written, so the InvalidSpec Ready condition survives.
func (r *RoleBasedGroupSetReconciler) refreshFrozenSetCounts(
	ctx context.Context, rbgset *workloadsv1alpha2.RoleBasedGroupSet, partition *int32,
) error {
	logger := log.FromContext(ctx)
	owned, err := r.listOwnedGroupSetChildren(ctx, rbgset)
	if err != nil {
		return err
	}

	replicas := int32(len(owned))
	// The counters are child-derived observations too (KEP 455), so a frozen scale-down has to
	// keep them consistent with the children that survive it, not only the totals: a set that
	// shrinks from three replicas to two must not keep reporting three expected updates.
	// The rollout counters only exist for a set that has a stored rollout. updateStatus zeroes
	// them and clears both stored revisions on the non-rolling path, so a set with an empty
	// status.updateRevision never had one and must keep reporting zeros rather than a pending
	// rollout; a set that did store one keeps the per-revision classification below.
	// A stored update revision is the only record of a rollout that reached this set, so it alone
	// decides whether the rollout counters are tracked: with none, the counters are untracked and
	// expectedUpdatedReplicas stays zero rather than being computed from a partition this path never
	// resolved. A set whose strategy was removed while frozen still stores its revision (reachable
	// only with the webhooks off, since admission rejects that spec update), so it keeps publishing
	// the counters until it is repaired and the non-rolling status writer zeroes them and clears the
	// revisions.
	rolloutTracked := rbgset.Status.UpdateRevision != ""
	updateRevision := rbgset.Status.UpdateRevision
	// The classification has to agree with the rolling path, so the stored update revision is read
	// (never written: this path must not create or advance revisions) and groupSetMatchesRevision
	// decides. By the label alone a legacy child with no revision label is indistinguishable from a
	// current one, and a child whose label matches but whose content has drifted would read as
	// updated.
	var update *groupSetRevision
	if rolloutTracked {
		stored, err := r.storedGroupSetRevision(ctx, rbgset, updateRevision)
		switch {
		case err == nil:
			update = stored
		case apierrors.IsNotFound(err):
			// The stored revision is gone, so the label is the only evidence left.
			logger.Info("Stored update ControllerRevision not found, classifying by revision label",
				"revision", updateRevision)
		default:
			return err
		}
	}
	var readyReplicas, currentReplicas, updatedReplicas, updatedReadyReplicas int32
	for i := range owned {
		child := &owned[i]
		// groupSetChildReady, not the bare Ready condition: a terminating child or one that has
		// not observed its generation is not a ready serving replica.
		ready := groupSetChildReady(child)
		if ready {
			readyReplicas++
		}
		if !rolloutTracked {
			continue
		}
		// The same rule indexChildren applies, for the in-range non-terminating ordinals: a child
		// the set keeps with a broken label is classified too, or the rollout counters would fall
		// short of the replica count for a child the set is holding. Surge children and terminating
		// children stay out of these counters, as they do on the rolling path.
		if _, ok := childOrdinalInBudget(rbgset, child, int(*rbgset.Spec.Replicas)); !ok ||
			!child.DeletionTimestamp.IsZero() {
			continue
		}
		// The stored revisions stay untouched while frozen, so the classification reads them as
		// they are.
		matches := child.Labels[constants.GroupSetRevisionLabelKey] == updateRevision
		if update != nil {
			matches = r.groupSetMatchesRevision(child, update)
		}
		if matches {
			updatedReplicas++
			if ready {
				updatedReadyReplicas++
			}
			continue
		}
		currentReplicas++
	}
	// With no resolved partition the expected batch is unknown, so the last known value is kept
	// rather than recomputed from a partition this reconcile never had. A set with no stored
	// rollout has no batch to keep and publishes zero.
	expectedUpdatedReplicas := int32(0)
	if rolloutTracked {
		expectedUpdatedReplicas = rbgset.Status.ExpectedUpdatedReplicas
		if partition != nil {
			expectedUpdatedReplicas = max(int32(0), *rbgset.Spec.Replicas-*partition)
		}
	}
	// The comparison runs against the object the write reads, not the informer's copy: a reconcile
	// that starts before the previous status write is applied would otherwise see a change and
	// write an identical status.
	return r.writeFrozenStatus(ctx, rbgset, func(latest *workloadsv1alpha2.RoleBasedGroupSet) bool {
		if latest.Status.Replicas == replicas && latest.Status.ReadyReplicas == readyReplicas &&
			latest.Status.CurrentReplicas == currentReplicas && latest.Status.UpdatedReplicas == updatedReplicas &&
			latest.Status.UpdatedReadyReplicas == updatedReadyReplicas &&
			latest.Status.ExpectedUpdatedReplicas == expectedUpdatedReplicas &&
			latest.Status.ObservedGeneration == latest.Generation {
			return false
		}
		latest.Status.Replicas = replicas
		latest.Status.ReadyReplicas = readyReplicas
		latest.Status.CurrentReplicas = currentReplicas
		latest.Status.UpdatedReplicas = updatedReplicas
		latest.Status.UpdatedReadyReplicas = updatedReadyReplicas
		latest.Status.ExpectedUpdatedReplicas = expectedUpdatedReplicas
		latest.Status.ObservedGeneration = latest.Generation
		return true
	})
}

// writeFrozenStatus applies mutate to a fresh read of the set under the guard every frozen status
// write shares: the object must still be the one this reconcile read, so a replaced set or one
// whose generation advanced never receives this reconcile's status. mutate reports whether it
// changed anything, and an unchanged status skips the write, so a reconcile that starts before the
// informer applies the previous write cannot bump the resource version with a value-identical
// update and set off another round of events. A conflict retries against a new read, and the
// caller's copy is refreshed from the write so a later write in the same reconcile does not start
// from a stale resource version.
func (r *RoleBasedGroupSetReconciler) writeFrozenStatus(
	ctx context.Context, rbgset *workloadsv1alpha2.RoleBasedGroupSet,
	mutate func(latest *workloadsv1alpha2.RoleBasedGroupSet) bool,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &workloadsv1alpha2.RoleBasedGroupSet{}
		if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(rbgset), latest); err != nil {
			// A deleted set needs no status write, and requeueing it with backoff only repeats the
			// same read.
			return client.IgnoreNotFound(err)
		}
		if latest.UID != rbgset.UID || latest.Generation != rbgset.Generation {
			return fmt.Errorf("RoleBasedGroupSet %s changed during reconciliation", rbgset.Name)
		}
		if !mutate(latest) {
			rbgset.Status = latest.Status
			rbgset.ResourceVersion = latest.ResourceVersion
			return nil
		}
		if err := r.client.Status().Update(ctx, latest); err != nil {
			// The set can be deleted between the read above and this write; requeueing it with
			// backoff would only repeat the same read.
			return client.IgnoreNotFound(err)
		}
		rbgset.Status = latest.Status
		rbgset.ResourceVersion = latest.ResourceVersion
		return nil
	})
}

// childOrdinalInBudget returns the ordinal a child is filed under and whether it is inside limit:
// the ordinal its name was built from, or the index label when the name yields none. ok is false
// when neither places the child inside limit, which is the only case a frozen set deletes it. The
// name wins over the label so a mislabelled in-range child cannot be pushed out of range, and the
// label is the fallback for a name that does not follow the pattern. The frozen filing rule and
// the frozen delete rule differ only in the limit they pass, so both go through this helper.
func childOrdinalInBudget(
	set *workloadsv1alpha2.RoleBasedGroupSet, child *workloadsv1alpha2.RoleBasedGroup, limit int,
) (int, bool) {
	if index, named := groupSetNameOrdinal(set, child); named {
		return index, index >= 0 && index < limit
	}
	if index, err := strconv.Atoi(child.Labels[constants.GroupSetIndexLabelKey]); err == nil &&
		index >= 0 && index < limit {
		return index, true
	}
	return 0, false
}

// indexChildren maps the set's children by their ordinal label and collects the ones that have to
// be deleted because the label is missing or unparsable. An orphan left behind by a cascade=orphan
// deletion is adopted only when the template is valid. A frozen set must neither write nor delete
// orphans while scaling down its owned children.
func (r *RoleBasedGroupSetReconciler) indexChildren(
	ctx context.Context, rbgset *workloadsv1alpha2.RoleBasedGroupSet, items []workloadsv1alpha2.RoleBasedGroup, frozen bool,
) (map[int]*workloadsv1alpha2.RoleBasedGroup, []*workloadsv1alpha2.RoleBasedGroup, error) {
	logger := log.FromContext(ctx)
	existingRBGs := make(map[int]*workloadsv1alpha2.RoleBasedGroup)
	var rbgsToDelete []*workloadsv1alpha2.RoleBasedGroup
	// A frozen set cannot converge a child, because admission rejects the Create that would
	// rebuild one, so it must not delete a child it cannot recreate. It must still be able to
	// shrink, so a child stays only when an ordinal inside the replica range can be found for it.
	// The name decides first: a label that parses to a value the name disagrees with would
	// otherwise file an in-range child at an out-of-range index, where the scale-down in Reconcile
	// deletes it. The label is the fallback, for a child whose name does not follow the pattern.
	// This is the rule deleteOutOfRangeGroupSetChildren applies with repairIdentity=false, against
	// the non-rolling bound: that helper allows replicas+maxSurge, which this path has no rollout
	// budget for.
	frozenIndex := func(rbg *workloadsv1alpha2.RoleBasedGroup) (int, bool) {
		limit := int(*rbgset.Spec.Replicas)
		if index, ok := childOrdinalInBudget(rbgset, rbg, limit); ok {
			return index, true
		}
		// Nothing places this child inside the replica range, and a frozen delete is permanent
		// because admission rejects the Create that would rebuild it. Only a child the name or the
		// label provably places OUT of range is removed for the shrink; one neither can place is
		// preserved until the set is unfrozen, where the converging path can decide again.
		if _, named := groupSetNameOrdinal(rbgset, rbg); named {
			logger.Info("Frozen set drops a child its name places out of range", "rbgName", rbg.Name)
			rbgsToDelete = append(rbgsToDelete, rbg)
			return 0, false
		}
		if _, err := strconv.Atoi(rbg.Labels[constants.GroupSetIndexLabelKey]); err == nil {
			logger.Info("Frozen set drops a child its label places out of range", "rbgName", rbg.Name)
			rbgsToDelete = append(rbgsToDelete, rbg)
			return 0, false
		}
		logger.Info("Frozen set keeps a child neither its name nor its label can place", "rbgName", rbg.Name)
		return 0, false
	}
	for i := range items {
		rbg := &items[i]
		if !r.isOwnedOrAdoptable(rbgset, rbg) || (frozen && !metav1.IsControlledBy(rbg, rbgset)) {
			continue
		}
		if frozen {
			// A child that is already terminating stays out of the delete queue: the frozen deletes
			// use foreground propagation, so it keeps appearing in the listing until GC finishes,
			// and re-queueing it would pay a live parent read and a no-op DELETE on every reconcile.
			if !rbg.DeletionTimestamp.IsZero() {
				continue
			}
			// The frozen paths never adopt, repair or patch a child, so only the filing ordinal
			// matters here.
			if index, keep := frozenIndex(rbg); keep {
				existingRBGs[index] = rbg
			}
			continue
		}
		indexStr, ok := rbg.Labels[constants.GroupSetIndexLabelKey]
		if !ok {
			logger.Info("Found RoleBasedGroup with missing index label, marking for deletion", "rbgName", rbg.Name)
			rbgsToDelete = append(rbgsToDelete, rbg)
			continue
		}
		index, err := strconv.Atoi(indexStr)
		if err != nil {
			logger.Error(
				err, "Failed to parse index label for RoleBasedGroup, marking for deletion", "rbgName", rbg.Name,
			)
			rbgsToDelete = append(rbgsToDelete, rbg)
			continue
		}
		if metav1.GetControllerOfNoCopy(rbg) == nil {
			// Adopt the orphan (e.g. left behind by a cascade=orphan deletion) so
			// that it is garbage-collected together with the Set.
			if err := r.claimGroupSetOrphan(rbgset, rbg); err != nil {
				return nil, nil, err
			}
			if err := r.client.Update(ctx, rbg); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, nil, err
			}
			logger.Info("Adopted orphaned RoleBasedGroup", "rbgName", rbg.Name)
		}
		existingRBGs[index] = rbg
	}
	return existingRBGs, rbgsToDelete, nil
}

// isOwnedOrAdoptable returns true if the child RBG is controlled by the given
// RoleBasedGroupSet (matching UID) or is an orphan that carries this set's
// name label and can be adopted. RBGs controlled by a different UID are
// ignored to prevent a newly-created set from managing leftovers of a
// same-named predecessor that has not been garbage-collected yet.
func (r *RoleBasedGroupSetReconciler) isOwnedOrAdoptable(
	rbgset *workloadsv1alpha2.RoleBasedGroupSet, rbg *workloadsv1alpha2.RoleBasedGroup,
) bool {
	ref := metav1.GetControllerOfNoCopy(rbg)
	if ref == nil {
		return rbg.Labels[constants.GroupSetNameLabelKey] == rbgset.Name
	}
	return ref.UID == rbgset.UID
}

// filterOwnedItems removes items from the list that are not owned by or
// adoptable by the given RoleBasedGroupSet.
func (r *RoleBasedGroupSetReconciler) filterOwnedItems(
	rbglist *workloadsv1alpha2.RoleBasedGroupList, rbgset *workloadsv1alpha2.RoleBasedGroupSet,
) {
	n := 0
	for i := range rbglist.Items {
		if r.isOwnedOrAdoptable(rbgset, &rbglist.Items[i]) {
			rbglist.Items[n] = rbglist.Items[i]
			n++
		}
	}
	rbglist.Items = rbglist.Items[:n]
}

// recheckGroupSetBeforeFrozenDelete re-reads the set immediately before a delete that a frozen set
// cannot undo. The cached copy can predate a cascade=orphan deletion, a replacement or a template
// fix, and no status-write guard can protect the delete itself.
func (r *RoleBasedGroupSetReconciler) recheckGroupSetBeforeFrozenDelete(
	ctx context.Context, rbgset *workloadsv1alpha2.RoleBasedGroupSet,
) error {
	fresh := &workloadsv1alpha2.RoleBasedGroupSet{}
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(rbgset), fresh); err != nil {
		// A missing parent is NOT success here. In a cascade=orphan race the old set can be gone
		// before GC strips the child's ownerRef, and the listing still shows an owned child: a nil
		// return would let the irreversible frozen delete remove an orphan that is about to be kept.
		// One requeue is far cheaper than that, so the error stands.
		return err
	}
	if fresh.UID != rbgset.UID || fresh.Generation != rbgset.Generation || !fresh.DeletionTimestamp.IsZero() {
		return fmt.Errorf(
			"cannot delete a child of frozen RoleBasedGroupSet %s/%s: the parent was replaced, advanced or is deleting",
			rbgset.Namespace, rbgset.Name)
	}
	return nil
}

// recheckGroupSetForListedOrphans runs recheckGroupSetForAdoption once if the listing holds an
// orphan of this set, so a listing without one costs no extra read. Unlike the rolling path, which
// only claims orphans that are not terminating, Reconcile writes to every such orphan: it adopts
// one that has an ordinal label, terminating or not, and deletes one whose label is missing or
// invalid.
func (r *RoleBasedGroupSetReconciler) recheckGroupSetForListedOrphans(
	ctx context.Context, rbgset *workloadsv1alpha2.RoleBasedGroupSet, rbgs []workloadsv1alpha2.RoleBasedGroup,
) error {
	for i := range rbgs {
		if metav1.GetControllerOfNoCopy(&rbgs[i]) == nil && r.isOwnedOrAdoptable(rbgset, &rbgs[i]) {
			return r.recheckGroupSetForAdoption(ctx, rbgset, "RoleBasedGroups")
		}
	}
	return nil
}

// scaleUp concurrently creates a given set of RoleBasedGroup instances.
func (r *RoleBasedGroupSetReconciler) scaleUp(
	ctx context.Context, rbgset *workloadsv1alpha2.RoleBasedGroupSet, rbgsToCreate []*workloadsv1alpha2.RoleBasedGroup,
) error {
	logger := log.FromContext(ctx)
	// TODO: we need to enhance it by following the way:
	// https://github.com/openkruise/kruise/blob/master/pkg/controller/statefulset/stateful_set_control.go#L478
	allErrs := make([]error, 0, len(rbgsToCreate))
	for _, rbg := range rbgsToCreate {
		// Set the owner reference.
		if err := controllerutil.SetControllerReference(rbgset, rbg, r.scheme); err != nil {
			allErrs = append(allErrs, fmt.Errorf("failed to set controller reference for rbg %s: %w", rbg.Name, err))
			continue
		}

		// Already created not need to continue
		got := &workloadsv1alpha2.RoleBasedGroup{}
		if err := r.client.Get(
			ctx, types.NamespacedName{Name: rbg.Name, Namespace: rbg.Namespace}, got,
		); err == nil {
			if ref := metav1.GetControllerOfNoCopy(got); ref != nil && ref.UID != rbgset.UID {
				logger.Info("Skipping RoleBasedGroup controlled by a different RoleBasedGroupSet",
					"name", rbg.Name, "foreignUID", ref.UID)
			}
			continue
		}

		if err := r.client.Create(ctx, rbg); err != nil {
			// If it already exists, ignore the error. This ensures idempotency,
			// e.g., if the previous reconcile was interrupted after a successful creation.
			if !apierrors.IsAlreadyExists(err) {
				allErrs = append(allErrs, fmt.Errorf("failed to create RoleBasedGroup %s: %w", rbg.Name, err))
			} else {
				logger.V(1).Info("RoleBasedGroup has been created", "name", rbg.Name)
			}
		} else {
			logger.Info("Successfully created RoleBasedGroup", "name", rbg.Name)
		}

	}

	// Aggregate all errors.
	return utilerrors.NewAggregate(allErrs)
}

// scaleDown concurrently deletes a given set of RoleBasedGroup instances.
func (r *RoleBasedGroupSetReconciler) scaleDown(
	ctx context.Context, rbgsToDelete []*workloadsv1alpha2.RoleBasedGroup, beforeDelete func() error,
) error {
	logger := log.FromContext(ctx)
	allErrs := make([]error, 0, len(rbgsToDelete))
	for _, rbg := range rbgsToDelete {
		var opts []client.DeleteOption
		if beforeDelete != nil {
			// A frozen delete is permanent and the parent can advance between deletes, so the
			// caller's guard runs immediately before each one.
			if err := beforeDelete(); err != nil {
				return utilerrors.NewAggregate(append(allErrs, err))
			}
			// A frozen set cannot recreate a child, so the delete has to hit the object this
			// reconcile listed: a child deleted and recreated, or re-homed, under the same name in
			// between must not be removed. The rolling path guards its deletes the same way.
			opts = append(opts,
				client.PropagationPolicy(metav1.DeletePropagationForeground),
				client.Preconditions{UID: &rbg.UID, ResourceVersion: &rbg.ResourceVersion})
		}
		if err := r.client.Delete(ctx, rbg, opts...); err != nil {
			// If the resource is not found, it's considered a success, ensuring idempotency.
			if apierrors.IsNotFound(err) {
				continue
			}
			// Only the frozen caller sends preconditions, so only it can see a conflict that means
			// "this is not the child that was listed". Leaving that child in place is the safe
			// outcome for a set that cannot recreate it.
			if beforeDelete != nil && apierrors.IsConflict(err) {
				logger.Info("Frozen scale-down skipped a RoleBasedGroup that changed since the listing",
					"name", rbg.Name)
				continue
			}
			allErrs = append(allErrs, fmt.Errorf("failed to delete RoleBasedGroup %s: %w", rbg.Name, err))
			continue
		}
		logger.Info("Successfully deleted RoleBasedGroup", "name", rbg.Name)
	}

	return utilerrors.NewAggregate(allErrs)
}

// updateStatus updates the status of the RoleBasedGroupSet.
func (r *RoleBasedGroupSetReconciler) updateStatus(
	ctx context.Context, rbgset *workloadsv1alpha2.RoleBasedGroupSet, rbglist *workloadsv1alpha2.RoleBasedGroupList,
) error {
	logger := log.FromContext(ctx)

	// Create a deep copy of the status to modify.
	newStatus := *rbgset.Status.DeepCopy()
	newStatus.ObservedGeneration = rbgset.Generation
	newStatus.CurrentRevision = ""
	newStatus.UpdateRevision = ""
	newStatus.CurrentReplicas = 0
	newStatus.UpdatedReplicas = 0
	newStatus.UpdatedReadyReplicas = 0
	newStatus.ExpectedUpdatedReplicas = 0
	meta.RemoveStatusCondition(&newStatus.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))
	newStatus.Replicas = int32(len(rbglist.Items))

	// Calculate the number of ready replicas.
	readyReplicas := 0
	for _, rbg := range rbglist.Items {
		if meta.IsStatusConditionTrue(rbg.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupReady)) {
			readyReplicas++
		}
	}
	newStatus.ReadyReplicas = int32(readyReplicas)

	// Update the Condition.
	desiredReplicas := *rbgset.Spec.Replicas
	var condition metav1.Condition
	if newStatus.ReadyReplicas >= desiredReplicas {
		condition = metav1.Condition{
			Type:               string(workloadsv1alpha2.RoleBasedGroupSetReady),
			Status:             metav1.ConditionTrue,
			Reason:             "AllReplicasReady",
			Message:            "All RoleBasedGroup replicas are ready.",
			ObservedGeneration: rbgset.Generation,
			LastTransitionTime: metav1.Now(),
		}
	} else {
		condition = metav1.Condition{
			Type:               string(workloadsv1alpha2.RoleBasedGroupSetReady),
			Status:             metav1.ConditionFalse,
			Reason:             "ReplicasNotReady",
			ObservedGeneration: rbgset.Generation,
			Message: fmt.Sprintf(
				"Waiting for replicas to be ready (%d/%d)", newStatus.ReadyReplicas, desiredReplicas,
			),
			LastTransitionTime: metav1.Now(),
		}
	}
	// Use apimeta.SetStatusCondition to safely set or update the condition. It correctly handles the LastTransitionTime.
	meta.SetStatusCondition(&newStatus.Conditions, condition)

	// Only update the status if it has changed to avoid unnecessary API calls.
	if reflect.DeepEqual(rbgset.Status, newStatus) {
		return nil
	}

	// Use RetryOnConflict to handle potential conflicts during status updates.
	return retry.RetryOnConflict(
		retry.DefaultRetry, func() error {
			// On each retry, get the latest version of the rbgset object.
			latestRBGSet := &workloadsv1alpha2.RoleBasedGroupSet{}
			if err := r.client.Get(
				ctx, types.NamespacedName{Name: rbgset.Name, Namespace: rbgset.Namespace}, latestRBGSet,
			); err != nil {
				return err
			}

			// Apply the status changes to the latest object.
			latestRBGSet.Status = newStatus

			err := r.client.Status().Update(ctx, latestRBGSet)
			if err == nil {
				logger.Info(
					"Successfully updated RoleBasedGroupSet status",
					"replicas", newStatus.Replicas, "readyReplicas", newStatus.ReadyReplicas,
				)
			}
			return err
		},
	)
}

// rolesEqual compares two role slices by sorting them by name first.
func (r *RoleBasedGroupSetReconciler) rolesEqual(
	roles1, roles2 []workloadsv1alpha2.RoleSpec,
) bool {
	if len(roles1) != len(roles2) {
		return false
	}

	// Deep copies keep the caller's roles untouched: `copy` alone would still share
	// the *RolloutStrategy/*RollingUpdate pointers, and normalizing through them would
	// mutate the cached RoleBasedGroup/RoleBasedGroupSet objects being compared.
	sortedRoles1 := deepCopyRoles(roles1)
	sortedRoles2 := deepCopyRoles(roles2)

	// Sort both slices by role name
	sort.Slice(
		sortedRoles1, func(i, j int) bool {
			return sortedRoles1[i].Name < sortedRoles1[j].Name
		},
	)
	sort.Slice(
		sortedRoles2, func(i, j int) bool {
			return sortedRoles2[i].Name < sortedRoles2[j].Name
		},
	)

	// Normalize legacy update-strategy type values before comparing. The RBGS
	// defaulter only runs on RoleBasedGroupSet spec writes, so a stored template can
	// keep the v1alpha1 "Recreate" spelling while children carry the
	// webhook-normalized "RecreatePod"; comparing the normalized forms keeps such a
	// spelling-only delta from being read as a real change, which would re-issue
	// child updates forever.
	normalizeRolloutUpdateTypes(sortedRoles1)
	normalizeRolloutUpdateTypes(sortedRoles2)

	// Compare the sorted slices
	return apiequality.Semantic.DeepEqual(sortedRoles1, sortedRoles2)
}

// roleTemplatesEqual compares role templates by name. Sorting copies rather than the
// inputs keeps the informer-cache slices in their original order; the elements are only
// read, so a shallow copy is enough.
func roleTemplatesEqual(templates1, templates2 []workloadsv1alpha2.RoleTemplate) bool {
	if len(templates1) != len(templates2) {
		return false
	}
	sorted1 := append([]workloadsv1alpha2.RoleTemplate(nil), templates1...)
	sorted2 := append([]workloadsv1alpha2.RoleTemplate(nil), templates2...)
	sort.Slice(sorted1, func(i, j int) bool { return sorted1[i].Name < sorted1[j].Name })
	sort.Slice(sorted2, func(i, j int) bool { return sorted2[i].Name < sorted2[j].Name })
	return apiequality.Semantic.DeepEqual(sorted1, sorted2)
}

// deepCopyRoles returns a deep copy of roles so callers can sort, normalize and
// compare without mutating the source RoleSpecs (which share *RolloutStrategy /
// *RollingUpdate pointers with the informer-cache objects they came from).
func deepCopyRoles(roles []workloadsv1alpha2.RoleSpec) []workloadsv1alpha2.RoleSpec {
	out := make([]workloadsv1alpha2.RoleSpec, len(roles))
	for i := range roles {
		roles[i].DeepCopyInto(&out[i])
	}
	return out
}

// normalizeRolloutUpdateTypes rewrites legacy and empty update-strategy type
// values on each role in place. Callers must pass a slice they own (rolesEqual and
// normalizedGroupTemplateRoles both operate on deep copies), so no caller's input
// object is mutated.
func normalizeRolloutUpdateTypes(roles []workloadsv1alpha2.RoleSpec) {
	for i := range roles {
		ru := roles[i].RolloutStrategy
		if ru == nil || ru.RollingUpdate == nil {
			continue
		}
		roles[i].RolloutStrategy.RollingUpdate.Type = workloadsv1alpha2.NormalizeUpdateStrategyType(
			ru.RollingUpdate.Type,
		)
	}
}

// normalizedGroupTemplateRoles returns a deep copy of the set's GroupTemplate roles
// with legacy update-strategy type values normalized. Children must be created and
// updated from this form: the RBGS defaulter only fires on RoleBasedGroupSet spec
// writes, so a legacy value stored before the enum was introduced is never healed on
// the parent itself, and copying it verbatim into a child would fail CRD enum
// validation on clusters with webhooks disabled, or leave the child's normalized
// value diverging from the parent forever where webhooks are enabled.
func normalizedGroupTemplateRoles(rbgset *workloadsv1alpha2.RoleBasedGroupSet) []workloadsv1alpha2.RoleSpec {
	roles := deepCopyRoles(rbgset.Spec.GroupTemplate.Spec.Roles)
	normalizeRolloutUpdateTypes(roles)
	return roles
}

// needsUpdate checks if a child RBG needs to be updated based on changes in the parent RBGSet.
func (r *RoleBasedGroupSetReconciler) needsUpdate(
	rbgset *workloadsv1alpha2.RoleBasedGroupSet, rbg *workloadsv1alpha2.RoleBasedGroup,
) bool {
	// Check if the template spec has changed using order-insensitive comparison
	if !r.rolesEqual(rbg.Spec.Roles, rbgset.Spec.GroupTemplate.Spec.Roles) {
		return true
	}
	// A child that still stores a legacy update-strategy type must be
	// rewritten once even when the template compares equal after normalization:
	// re-applying the child from the normalized template is the recorded one-hop
	// heal of spellings stored before the CRD enum existed. KEP-576 stopped
	// treating a missing discovery-config annotation as drift, so this heal needs
	// its own trigger instead of riding on that write.
	if r.needsUpdateStrategyTypeHeal(rbg) {
		return true
	}
	if !roleTemplatesEqual(rbg.Spec.RoleTemplates, rbgset.Spec.GroupTemplate.Spec.RoleTemplates) {
		return true
	}

	// Check if labels from the template need to be propagated
	if r.needsTemplateLabelUpdate(rbgset, rbg) {
		return true
	}

	// Check if annotations from the template need to be propagated
	return r.needsTemplateAnnotationUpdate(rbgset, rbg)
}

// needsUpdateStrategyTypeHeal reports whether any role stored on the child carries
// a legacy update-strategy type that NormalizeUpdateStrategyType would rewrite.
// An unset type is not a legacy spelling: v0.7.0 and v0.8.0 stored typeless
// rollingUpdate blocks and the v1alpha2 enum accepts an absent field, so such a
// child has nothing to heal and must not be rewritten. The
// rewrite happens through updateExistingRBGs, which replaces the child's roles
// with the normalized template roles, so after one write the check is false and
// the child stays untouched again.
func (r *RoleBasedGroupSetReconciler) needsUpdateStrategyTypeHeal(
	rbg *workloadsv1alpha2.RoleBasedGroup,
) bool {
	for i := range rbg.Spec.Roles {
		ru := rbg.Spec.Roles[i].RolloutStrategy
		if ru == nil || ru.RollingUpdate == nil {
			continue
		}
		if t := ru.RollingUpdate.Type; t != "" && t != workloadsv1alpha2.NormalizeUpdateStrategyType(t) {
			return true
		}
	}
	return false
}

// needsTemplateLabelUpdate checks if the RBG labels need to be updated to
// match GroupTemplate.Labels. System-managed labels are excluded from the
// comparison; engine-runtime and scaling-adapter markers are derived from the
// child's own spec rather than copied from the set template.
func (r *RoleBasedGroupSetReconciler) needsTemplateLabelUpdate(
	rbgset *workloadsv1alpha2.RoleBasedGroupSet, rbg *workloadsv1alpha2.RoleBasedGroup,
) bool {
	templateLabels := rbgset.Spec.GroupTemplate.Labels
	for k, v := range templateLabels {
		if k == constants.HasEngineRuntimesLabelKey || k == constants.HasScalingAdapterLabelKey {
			continue
		}
		if rbg.Labels[k] != v {
			return true
		}
	}
	// Check if any template label was removed from the template but still exists on RBG
	for k := range rbg.Labels {
		// Skip system-managed labels. Engine-runtime and scaling-adapter markers
		// are derived from the child's own spec, so they are not template-owned
		// and must not be treated as divergence.
		if k == constants.GroupSetNameLabelKey || k == constants.GroupSetIndexLabelKey ||
			k == constants.HasEngineRuntimesLabelKey || k == constants.HasScalingAdapterLabelKey {
			continue
		}
		if _, exists := templateLabels[k]; !exists {
			return true
		}
	}
	return false
}

// needsTemplateAnnotationUpdate checks if the RBG annotations need to be updated to match Template.Annotations.
func (r *RoleBasedGroupSetReconciler) needsTemplateAnnotationUpdate(
	rbgset *workloadsv1alpha2.RoleBasedGroupSet, rbg *workloadsv1alpha2.RoleBasedGroup,
) bool {
	templateAnnotations := rbgset.Spec.GroupTemplate.Annotations
	for k, v := range templateAnnotations {
		// Template-owned keys use the dedicated comparison below, which
		// applies the v1alpha1 default for an unset or empty template value.
		if k == constants.RolloutRequestAnnotationKey || templateOwnedAnnotationKeys[k] {
			continue
		}
		if value, exists := rbg.Annotations[k]; !exists || value != v {
			return true
		}
	}
	// Absence from the template must not erase child-side compatibility or controller state.
	// Template-owned keys (such as the discovery-config-version) intentionally
	// fall through to the template-owned comparison below, which also handles
	// a template that no longer sets the key.
	for k := range rbg.Annotations {
		if systemManagedAnnotationKeys[k] || templateOwnedAnnotationKeys[k] {
			continue
		}
		if _, exists := templateAnnotations[k]; !exists {
			return true
		}
	}
	for key := range templateOwnedAnnotationKeys {
		_, templatePresent := templateAnnotations[key]
		_, childPresent := rbg.Annotations[key]
		if !templatePresent && !childPresent {
			continue
		}
		if rbg.Annotations[key] != desiredDiscoveryConfigVersion(templateAnnotations) {
			return true
		}
	}
	return false
}

// updateExistingRBGs updates existing RoleBasedGroup instances to match the current template.
func (r *RoleBasedGroupSetReconciler) updateExistingRBGs(
	ctx context.Context, rbgset *workloadsv1alpha2.RoleBasedGroupSet, rbgsToUpdate []*workloadsv1alpha2.RoleBasedGroup,
) error {
	logger := log.FromContext(ctx)
	allErrs := make([]error, 0, len(rbgsToUpdate))

	for _, rbg := range rbgsToUpdate {

		// Use retry mechanism to handle potential conflicts
		err := retry.RetryOnConflict(
			retry.DefaultRetry, func() error {
				// Get the latest version of the RBG
				latestRBG := &workloadsv1alpha2.RoleBasedGroup{}
				if err := r.client.Get(
					ctx, types.NamespacedName{
						Name:      rbg.Name,
						Namespace: rbg.Namespace,
					}, latestRBG,
				); err != nil {
					return err
				}
				base := latestRBG.DeepCopy()

				// Update the spec from template, normalizing legacy update-strategy type
				// values so a pre-webhook legacy template cannot poison the child.
				latestRBG.Spec = *rbgset.Spec.GroupTemplate.Spec.DeepCopy()
				latestRBG.Spec.Roles = normalizedGroupTemplateRoles(rbgset)

				// Sync labels and annotations from the template
				r.syncRBGMetadata(rbgset, latestRBG)

				return r.client.Patch(ctx, latestRBG,
					client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
			},
		)

		if err != nil {
			allErrs = append(allErrs,
				fmt.Errorf("failed to update RoleBasedGroup %s: %w", rbg.Name, err))
		} else {
			logger.Info("Successfully updated RoleBasedGroup", "name", rbg.Name)
		}

	}

	// Aggregate all concurrent errors
	return utilerrors.NewAggregate(allErrs)
}

// syncRBGMetadata syncs the labels and annotations from GroupTemplate to
// the child RBG. System-managed labels are preserved or recomputed rather
// than copied from the template.
func (r *RoleBasedGroupSetReconciler) syncRBGMetadata(
	rbgset *workloadsv1alpha2.RoleBasedGroupSet, rbg *workloadsv1alpha2.RoleBasedGroup,
) {
	// Sync labels: merge template labels first, then overwrite with system-managed labels
	// to ensure system labels cannot be overridden by template labels.
	newLabels := make(map[string]string, len(rbgset.Spec.GroupTemplate.Labels)+2)
	for k, v := range rbgset.Spec.GroupTemplate.Labels {
		newLabels[k] = v
	}
	newLabels[constants.GroupSetNameLabelKey] = rbgset.Name
	newLabels[constants.GroupSetIndexLabelKey] = rbg.Labels[constants.GroupSetIndexLabelKey]
	rbg.Labels = newLabels
	// The has-engine-runtimes label is derived from the child's own spec, so
	// it survives the whole-label replace instead of flapping against the
	// admission defaulters and the profile controller's backfill.
	workloadsv1alpha2.SetHasEngineRuntimesLabel(rbg)
	// Derive the marker from the spec about to be written, as the RBG controller would.
	workloadsv1alpha2.SetHasScalingAdapterLabel(rbg)

	// Sync annotations: keys the controllers own are carried over from the child, template
	// annotations are applied over them, and anything else is removed.
	// Template-owned keys converge separately below: a template value
	// overwrites a direct child edit, and a template without the key returns
	// the child to v1alpha1.
	originalAnnotations := rbg.Annotations
	newAnnotations := make(map[string]string, len(rbg.Annotations)+len(rbgset.Spec.GroupTemplate.Annotations))
	for k, v := range rbg.Annotations {
		if systemManagedAnnotationKeys[k] {
			newAnnotations[k] = v
		}
	}
	for k, v := range rbgset.Spec.GroupTemplate.Annotations {
		if k != constants.RolloutRequestAnnotationKey {
			newAnnotations[k] = v
		}
	}
	for key := range templateOwnedAnnotationKeys {
		_, templatePresent := rbgset.Spec.GroupTemplate.Annotations[key]
		_, childPresent := originalAnnotations[key]
		// Keep the implicit v1alpha1 content implicit for legacy children;
		// converge only when the template or the child already carries the key.
		if templatePresent || childPresent {
			newAnnotations[key] = desiredDiscoveryConfigVersion(rbgset.Spec.GroupTemplate.Annotations)
		}
	}
	if len(newAnnotations) == 0 {
		rbg.Annotations = nil
	} else {
		rbg.Annotations = newAnnotations
	}
}

// newRBGForSet creates a new RoleBasedGroup object based on the set's template.
func newRBGForSet(rbgset *workloadsv1alpha2.RoleBasedGroupSet, index int) *workloadsv1alpha2.RoleBasedGroup {
	// Merge template labels first, then overwrite with system-managed labels to ensure
	// system labels cannot be overridden by template labels.
	rbgLabels := make(map[string]string, len(rbgset.Spec.GroupTemplate.Labels)+2)
	for k, v := range rbgset.Spec.GroupTemplate.Labels {
		rbgLabels[k] = v
	}
	rbgLabels[constants.GroupSetNameLabelKey] = rbgset.Name
	rbgLabels[constants.GroupSetIndexLabelKey] = fmt.Sprintf("%d", index)

	// Copy annotations from the template.
	var rbgAnnotations map[string]string
	if len(rbgset.Spec.GroupTemplate.Annotations) > 0 {
		rbgAnnotations = make(map[string]string, len(rbgset.Spec.GroupTemplate.Annotations))
		for k, v := range rbgset.Spec.GroupTemplate.Annotations {
			if k != constants.RolloutRequestAnnotationKey {
				rbgAnnotations[k] = v
			}
		}
	}

	spec := rbgset.Spec.GroupTemplate.Spec.DeepCopy()
	spec.Roles = normalizedGroupTemplateRoles(rbgset)
	// Materialize the effective discovery version before Create so the child
	// does not fall back to the webhook's v1 default when the set predates
	// KEP-576 or explicitly opted out.
	rbgAnnotations = withChildDiscoveryConfigVersion(rbgAnnotations, rbgset.Spec.GroupTemplate.Annotations)
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   rbgset.Namespace,
			Name:        fmt.Sprintf("%s-%d", rbgset.Name, index),
			Labels:      rbgLabels,
			Annotations: rbgAnnotations,
			// The OwnerReference will be set in the scaleUp function.
		},
		Spec: *spec,
	}
	// Stamp the engine-runtime reference marker the same way the admission
	// defaulters do, so a fresh child is selectable from its first write.
	workloadsv1alpha2.SetHasEngineRuntimesLabel(rbg)
	// The scaling-adapter marker is not stamped by admission: it is derived from
	// the template spec here so a fresh child is selectable from its first write.
	workloadsv1alpha2.SetHasScalingAdapterLabel(rbg)
	return rbg
}

// withChildDiscoveryConfigVersion returns child annotations carrying the
// template-owned discovery-config-version. The template value wins; a set
// without the key keeps its children on the historical v1alpha1 content.
func withChildDiscoveryConfigVersion(
	annotations map[string]string,
	templateAnnotations map[string]string,
) map[string]string {
	version := desiredDiscoveryConfigVersion(templateAnnotations)
	if annotations == nil {
		annotations = make(map[string]string, 1)
	}
	annotations[constants.DiscoveryConfigVersionAnnotationKey] = version
	return annotations
}

// desiredDiscoveryConfigVersion returns the child value for the
// template-owned discovery-config-version key: the template value, or the
// historical v1alpha1 default when the template does not set it.
func desiredDiscoveryConfigVersion(templateAnnotations map[string]string) string {
	if version := templateAnnotations[constants.DiscoveryConfigVersionAnnotationKey]; version != "" {
		return version
	}
	return string(constants.DiscoveryConfigVersionV1Alpha1)
}

func groupSetForOrphanRBG(_ context.Context, obj client.Object) []reconcile.Request {
	if metav1.GetControllerOfNoCopy(obj) != nil {
		return nil
	}
	name := obj.GetLabels()[constants.GroupSetNameLabelKey]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *RoleBasedGroupSetReconciler) SetupWithManager(mgr ctrl.Manager, options controller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(options).
		For(&workloadsv1alpha2.RoleBasedGroupSet{}).
		Owns(&workloadsv1alpha2.RoleBasedGroup{}).
		Watches(&workloadsv1alpha2.RoleBasedGroup{}, handler.EnqueueRequestsFromMapFunc(groupSetForOrphanRBG)).
		Named("rbgset-controller").
		Complete(r)
}

// CheckCrdExists checks if the specified Custom Resource Definition (CRD) exists in the Kubernetes cluster.
func (r *RoleBasedGroupSetReconciler) CheckCrdExists() error {
	return utils.CheckCrdExists(r.apiReader, "rolebasedgroupsets.workloads.x-k8s.io")
}
