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

package statelessmode

import (
	"context"
	"fmt"
	"time"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/controller/history"
	"k8s.io/utils/lru"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/rbgs/pkg/utils/expectations"
	historyutil "sigs.k8s.io/rbgs/pkg/utils/history"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	setprogressing "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/core"
	revisioncontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/revision"
	synccontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/sync"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
	pkgutils "sigs.k8s.io/rbgs/pkg/utils"
	utilclient "sigs.k8s.io/rbgs/pkg/utils/client"
)

func NewReconciler(mgr ctrl.Manager) *ReconcileInstanceSet {
	recorder := mgr.GetEventRecorderFor("instanceset-controller")
	c := utilclient.NewClientWithUserAgent(mgr, "roleinstanceset")
	return &ReconcileInstanceSet{
		Client:                c,
		scheme:                mgr.GetScheme(),
		recorder:              recorder,
		controllerHistory:     historyutil.NewHistory(c),
		statusUpdater:         newStatusUpdater(c, recorder),
		revisionControl:       revisioncontrol.NewRevisionControl(),
		syncControl:           synccontrol.New(c, recorder),
		revisionEqualityCache: lru.New(pkgutils.MaxRevisionEqualityCacheEntries),
	}
}

// ReconcileInstanceSet reconciles a InstanceSet object
type ReconcileInstanceSet struct {
	client.Client
	scheme *runtime.Scheme

	recorder          record.EventRecorder
	controllerHistory history.Interface
	statusUpdater     StatusUpdater
	revisionControl   revisioncontrol.Interface
	syncControl       synccontrol.Interface
	// revisionEqualityCache caches semantic revision equality results to avoid
	// expensive ApplyRevision + getPatch reconstruction on every reconcile.
	revisionEqualityCache *lru.Cache
}

// Reconcile reads that state of the cluster for a InstanceSet object and makes changes based on the state read
// and what is in the InstanceSet.Spec
func (r *ReconcileInstanceSet) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	// Fetch the requested InstanceSet
	set := &workloadsv1alpha2.RoleInstanceSet{}
	err := r.Get(ctx, request.NamespacedName, set)
	if err != nil {
		if errors.IsNotFound(err) {
			// Object not found, return.  Created objects are automatically garbage collected.
			// For additional cleanup logic use finalizers.
			klog.V(3).Infof("InstanceSet %s has been deleted.", request)
			utils.ScaleExpectations.DeleteExpectations(request.String())
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	return r.ReconcileSet(ctx, set)
}

// ReconcileSet consumes the same snapshot that passed the shared preflight.
func (r *ReconcileInstanceSet) ReconcileSet(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet) (res reconcile.Result, retErr error) {
	request := client.ObjectKeyFromObject(set)
	klog.Infof("Start syncing InstanceSet %s", request.String())
	startTime := time.Now()
	defer func() {
		if retErr == nil {
			if res.RequeueAfter > 0 {
				klog.Infof("Finished syncing InstanceSet %s, cost %v, result: %v", request, time.Since(startTime), res)
			} else {
				klog.Infof("Finished syncing InstanceSet %s, cost %v", request, time.Since(startTime))
			}
		} else {
			klog.Errorf("Failed syncing InstanceSet %s: %v", request, retErr)
		}
		// clean the duration store
		_ = utils.DurationStore.Pop(request.String())
	}()

	// Lifecycle hooks are Stateful-only.
	if set.DeletionTimestamp == nil && workloadsv1alpha2.HasRoleInstanceLifecycleHooks(set.Spec.RoleInstanceTemplate.Lifecycle) {
		return reconcile.Result{RequeueAfter: time.Second}, nil
	}

	setControl := core.New(set)
	if setControl.IsInitializing() {
		klog.V(4).Infof("InstanceSet %s skip reconcile for initializing", request)
		return reconcile.Result{}, nil
	}

	// If scaling expectations have not satisfied yet, just skip this reconcile.
	if scaleSatisfied, unsatisfiedDuration, scaleDirtyData := utils.ScaleExpectations.SatisfiedExpectations(request.String()); !scaleSatisfied {
		if unsatisfiedDuration >= expectations.ExpectationTimeout {
			klog.Warningf("Expectation unsatisfied overtime for %v, scaleDirtyData=%v, overtime=%v", request.String(), scaleDirtyData, unsatisfiedDuration)
			return reconcile.Result{}, nil
		}
		klog.V(4).Infof("Not satisfied scale for %v, scaleDirtyData=%v", request.String(), scaleDirtyData)
		return reconcile.Result{RequeueAfter: expectations.ExpectationTimeout - unsatisfiedDuration}, nil
	}

	// list all active Instance belongs to the set
	selector := setControl.Selector()
	filteredInstances, err := r.getOwnedResource(set, selector)
	if err != nil {
		return reconcile.Result{}, setprogressing.ReportSetDegradedObservationError(ctx, r.Client, set, err)
	}

	// release the Instances ownerRef
	filteredInstances, err = r.claimInstances(set, filteredInstances, selector)
	if err != nil {
		return reconcile.Result{}, setprogressing.ReportSetDegradedObservationError(ctx, r.Client, set, err)
	}

	// Revision failures can still publish Degraded, so check instance freshness first.
	for _, instance := range filteredInstances {
		if satisfied, elapsed := utils.ResourceVersionExpectations.IsSatisfied(instance); !satisfied {
			if elapsed >= expectations.ExpectationTimeout {
				err := fmt.Errorf("timed out waiting for RoleInstance %s resourceVersion to reach the cache", instance.Name)
				return reconcile.Result{}, setprogressing.ReportSetDegradedObservationError(ctx, r.Client, set, err)
			}
			klog.V(4).Infof("Not satisfied resourceVersion for %v, wait for RoleInstance %v updating", request.String(), instance.Name)
			return reconcile.Result{RequeueAfter: expectations.ExpectationTimeout - elapsed}, nil
		}
	}

	// list all revisions and sort them
	revisions, err := r.controllerHistory.ListControllerRevisions(set, selector)
	if err != nil {
		return reconcile.Result{}, setprogressing.ReportSetRevisionError(ctx, r.Client, r.recorder, set, filteredInstances, err)
	}
	history.SortControllerRevisions(revisions)

	// get the current, and update revisions
	currentRevision, updateRevision, collisionCount, err := r.getActiveRevisions(set, revisions)
	if err != nil {
		return reconcile.Result{}, setprogressing.ReportSetRevisionError(ctx, r.Client, r.recorder, set, filteredInstances, err)
	}

	// If resourceVersion expectations have not satisfied yet, just skip this reconcile
	utils.ResourceVersionExpectations.Observe(updateRevision)
	if isSatisfied, unsatisfiedDuration := utils.ResourceVersionExpectations.IsSatisfied(updateRevision); !isSatisfied {
		if unsatisfiedDuration < expectations.ExpectationTimeout {
			klog.V(4).Infof("Not satisfied resourceVersion for %v, wait for updateRevision %v updating", request.String(), updateRevision.Name)
			return reconcile.Result{RequeueAfter: expectations.ExpectationTimeout - unsatisfiedDuration}, nil
		}
		klog.Warningf("Expectation unsatisfied overtime for %v, wait for updateRevision %v updating, timeout=%v", request.String(), updateRevision.Name, unsatisfiedDuration)
		utils.ResourceVersionExpectations.Delete(updateRevision)
	}

	newStatus := workloadsv1alpha2.RoleInstanceSetStatus{
		ObservedGeneration: set.Generation,
		CurrentRevision:    currentRevision.Name,
		UpdateRevision:     updateRevision.Name,
		CollisionCount:     new(int32),
		LabelSelector:      selector.String(),
	}
	*newStatus.CollisionCount = collisionCount

	// scale and update
	syncErr := r.syncInstanceSet(set, &newStatus, currentRevision, updateRevision, revisions, filteredInstances)

	// update new status
	if err = r.statusUpdater.UpdateInstanceSetStatus(set, &newStatus, filteredInstances); err != nil {
		return reconcile.Result{}, err
	}

	if err = r.truncateInstancesToDelete(set, filteredInstances); err != nil {
		klog.Warningf("Failed to truncate instancesToDelete for %s: %v", request, err)
	}

	if err = r.truncateHistory(set, filteredInstances, revisions, currentRevision, updateRevision); err != nil {
		klog.Errorf("Failed to truncate history for %s: %v", request, err)
	}

	if syncErr == nil && set.Spec.MinReadySeconds > 0 && newStatus.AvailableReplicas != newStatus.ReadyReplicas {
		utils.DurationStore.Push(request.String(), time.Second*time.Duration(set.Spec.MinReadySeconds))
	}
	return reconcile.Result{RequeueAfter: utils.DurationStore.Pop(request.String())}, syncErr
}

// ReconcileBlocked uses only members verified by the shared preflight.
func (r *ReconcileInstanceSet) ReconcileBlocked(_ context.Context, set *workloadsv1alpha2.RoleInstanceSet, active []*workloadsv1alpha2.RoleInstance, surplus int) error {
	key := utils.GetControllerKey(set)
	if satisfied, _, _ := utils.ScaleExpectations.SatisfiedExpectations(key); !satisfied {
		return nil
	}
	for _, instance := range active {
		if satisfied, _ := utils.ResourceVersionExpectations.IsSatisfied(instance); !satisfied {
			return nil
		}
	}
	defer utils.DurationStore.Pop(key)
	return r.syncControl.ReconcileBlocked(set, active, surplus)
}

func (r *ReconcileInstanceSet) syncInstanceSet(
	set *workloadsv1alpha2.RoleInstanceSet, newStatus *workloadsv1alpha2.RoleInstanceSetStatus,
	currentRevision, updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision,
	filteredInstances []*workloadsv1alpha2.RoleInstance,
) error {
	if set.DeletionTimestamp != nil {
		return nil
	}

	// get the current and update revisions of the set.
	currentSet, err := r.revisionControl.ApplyRevision(set, currentRevision)
	if err != nil {
		return err
	}
	updateSet, err := r.revisionControl.ApplyRevision(set, updateRevision)
	if err != nil {
		return err
	}

	var scaling bool
	var scaleErr error
	var updateErr error

	scaling, scaleErr = r.syncControl.Scale(currentSet, updateSet, currentRevision.Name, updateRevision.Name, filteredInstances)
	if scaleErr != nil {
		// KEP-502: single operation attempts are Warning Events; the current blocker
		// fact is carried by the Progressing condition. FailedScale/FailedUpdate are
		// no longer written; wholesale status replacement removes stale entries.
		scaleReason := setprogressing.ClassifySetOperationError(scaleErr)
		setprogressing.EmitOperationFailureEvent(r.recorder, set, scaleReason, scaleErr)
		newStatus.Conditions = append(newStatus.Conditions, workloadsv1alpha2.RoleInstanceSetCondition{
			Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
			Status:             v1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
			Reason:             scaleReason,
			Message:            scaleErr.Error(),
		})
		err = scaleErr
	}
	if scaling {
		return scaleErr
	}

	updateErr = r.syncControl.Update(updateSet, currentRevision, updateRevision, revisions, filteredInstances)
	if updateErr != nil {
		updateReason := setprogressing.ClassifySetOperationError(updateErr)
		setprogressing.EmitOperationFailureEvent(r.recorder, set, updateReason, updateErr)
		newStatus.Conditions = append(newStatus.Conditions, workloadsv1alpha2.RoleInstanceSetCondition{
			Type:               workloadsv1alpha2.RoleInstanceSetProgressing,
			Status:             v1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
			Reason:             updateReason,
			Message:            updateErr.Error(),
		})
		if err == nil {
			err = updateErr
		}
	}

	return err
}

func (r *ReconcileInstanceSet) getActiveRevisions(set *workloadsv1alpha2.RoleInstanceSet, revisions []*apps.ControllerRevision) (
	*apps.ControllerRevision, *apps.ControllerRevision, int32, error,
) {
	var currentRevision, updateRevision *apps.ControllerRevision
	revisionCount := len(revisions)

	// Use a local copy of set.Status.CollisionCount to avoid modifying set.Status directly.
	// This copy is returned so the value gets carried over to set.Status in UpdateInstanceSetStatus.
	var collisionCount int32
	if set.Status.CollisionCount != nil {
		collisionCount = *set.Status.CollisionCount
	}

	// create a new revision from the current set
	updateRevision, err := r.revisionControl.NewRevision(set, utils.NextRevision(revisions), &collisionCount)
	if err != nil {
		return nil, nil, collisionCount, err
	}

	// find any equivalent revisions
	equalRevisions := history.FindEqualRevisions(revisions, updateRevision)
	equalCount := len(equalRevisions)

	if equalCount > 0 && history.EqualRevision(revisions[revisionCount-1], equalRevisions[equalCount-1]) {
		// if the equivalent revision is immediately prior the update revision has not changed
		updateRevision = revisions[revisionCount-1]
	} else if equalCount > 0 {
		// if the equivalent revision is not immediately prior we will roll back by incrementing the
		// Revision of the equivalent revision
		updateRevision, err = r.controllerHistory.UpdateControllerRevision(equalRevisions[equalCount-1], updateRevision.Revision)
		if err != nil {
			return nil, nil, collisionCount, err
		}
	} else if revisionCount > 0 && r.revisionControl.SetMatchesRevision(set, updateRevision, revisions[revisionCount-1], r.revisionEqualityCache) {
		// if there is no equivalent revision we check semantic equality before creating a new one.
		// This handles serialization drift across client-go versions (e.g.,
		// "creationTimestamp": null vs omitted) that causes EqualRevision to
		// wrongly return false.
		updateRevision = revisions[revisionCount-1]
	} else {
		// if there is no equivalent revision we create a new one
		updateRevision, err = r.controllerHistory.CreateControllerRevision(set, updateRevision, &collisionCount)
		if err != nil {
			return nil, nil, collisionCount, err
		}
	}

	// attempt to find the revision that corresponds to the current revision
	for i := range revisions {
		if revisions[i].Name == set.Status.CurrentRevision {
			currentRevision = revisions[i]
			break
		}
	}

	// if the current revision is nil we initialize the history by setting it to the update revision
	if currentRevision == nil {
		currentRevision = updateRevision
	}

	return currentRevision, updateRevision, collisionCount, nil
}

func (r *ReconcileInstanceSet) getOwnedResource(set *workloadsv1alpha2.RoleInstanceSet, selector labels.Selector) ([]*workloadsv1alpha2.RoleInstance, error) {
	opts := &client.ListOptions{
		Namespace:     set.Namespace,
		LabelSelector: selector,
	}
	return utils.GetActiveInstance(r.Client, set, opts)
}

// truncateInstancesToDelete truncates any non-live instance names in spec.scaleStrategy.instanceToDelete.
func (r *ReconcileInstanceSet) truncateInstancesToDelete(set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance) error {
	if len(set.Spec.ScaleStrategy.RoleInstanceToDelete) == 0 {
		return nil
	}

	existingInstances := sets.NewString()
	for _, g := range instances {
		existingInstances.Insert(g.Name)
	}

	var newInstancesToDelete []string
	for _, name := range set.Spec.ScaleStrategy.RoleInstanceToDelete {
		if existingInstances.Has(name) {
			newInstancesToDelete = append(newInstancesToDelete, name)
		}
	}

	if len(newInstancesToDelete) == len(set.Spec.ScaleStrategy.RoleInstanceToDelete) {
		return nil
	}

	newSet := set.DeepCopy()
	newSet.Spec.ScaleStrategy.RoleInstanceToDelete = newInstancesToDelete
	return r.Update(context.TODO(), newSet)
}

// truncateHistory truncates any non-live ControllerRevisions in revisions from set's history. The UpdateRevision and
// CurrentRevision in set's Status are considered to be live. Any revisions associated with the Instances in instance are also
// considered to be live. Non-live revisions are deleted, starting with the revision with the lowest Revision, until
// only RevisionHistoryLimit revisions remain. If the returned error is nil the operation was successful. This method
// expects that revisions is sorted when supplied.
func (r *ReconcileInstanceSet) truncateHistory(
	set *workloadsv1alpha2.RoleInstanceSet,
	instances []*workloadsv1alpha2.RoleInstance,
	revisions []*apps.ControllerRevision,
	current *apps.ControllerRevision,
	update *apps.ControllerRevision,
) error {
	live := map[string]bool{}
	for i := range instances {
		live[utils.GetShortHash(instances[i].GetLabels()[apps.ControllerRevisionHashLabelKey])] = true
	}
	historyLimit := workloadsv1alpha2.DefaultRoleInstanceSetRevisionHistoryLimit
	if set.Spec.RevisionHistoryLimit != nil {
		historyLimit = int(*set.Spec.RevisionHistoryLimit)
	}

	return historyutil.TruncateControllerRevisions(
		revisions,
		current,
		update,
		historyLimit,
		func(revisionName string) bool {
			return live[utils.GetShortHash(revisionName)]
		},
		r.controllerHistory.DeleteControllerRevision,
	)
}

func (r *ReconcileInstanceSet) claimInstances(set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance, selector labels.Selector) ([]*workloadsv1alpha2.RoleInstance, error) {
	mgr, err := utils.NewRefManager(r, selector, set, r.scheme)
	if err != nil {
		return nil, err
	}

	selected := make([]metav1.Object, len(instances))
	for i, instance := range instances {
		selected[i] = instance
	}

	claimed, err := mgr.ClaimOwnedObjects(selected)
	if err != nil {
		return nil, err
	}

	claimedInstances := make([]*workloadsv1alpha2.RoleInstance, len(claimed))
	for i, instance := range claimed {
		claimedInstances[i] = instance.(*workloadsv1alpha2.RoleInstance)
	}

	return claimedInstances, nil
}
