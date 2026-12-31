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

package sync

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/rbgs/pkg/utils/expectations"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instanceutil "sigs.k8s.io/rbgs/pkg/inplace/instance"
	"sigs.k8s.io/rbgs/pkg/inplace/instance/inplaceupdate"
	"sigs.k8s.io/rbgs/pkg/inplace/instance/lifecycle"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/core"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
)

const (
	// LengthOfInstanceID is the length of instanceutil-id
	LengthOfInstanceID = 5

	// When batching start, initialBatchSize is the size of the initial batch.
	initialBatchSize = 1
)

// ReconcileBlocked only drains surplus members of a stable revision. A
// specified deletion or a mixed rollout may require replacement capacity.
func (rc *realControl) ReconcileBlocked(set *workloadsv1alpha2.RoleInstanceSet, active []*workloadsv1alpha2.RoleInstance, surplus int) error {
	coreControl := core.New(set)
	if modified, err := rc.refreshInstances(set, coreControl, active); err != nil || modified || surplus == 0 {
		return err
	}
	specified, draining, _ := getPlannedDeletedInstances(set, active)
	if !coreControl.IsReadyToScale() || len(specified) != 0 || len(draining) > surplus {
		return nil
	}
	for _, instance := range active {
		if !utils.EqualToRevisionHash("", instance, set.Status.CurrentRevision) || inplaceupdate.DefaultCheckInPlaceUpdateCompleted(instance) != nil {
			return nil
		}
	}
	if len(draining) == 0 {
		draining = rc.chooseInstancesToDelete(set, surplus, 0, nil, active)
	}
	for _, retained := range DiffInstanceGroups(active, draining) {
		if !IsInstanceAvailable(coreControl, retained, set.Spec.MinReadySeconds) {
			return nil
		}
	}
	_, err := rc.deleteInstances(set, draining)
	return err
}

func (rc *realControl) Scale(
	currentSet *workloadsv1alpha2.RoleInstanceSet,
	updateSet *workloadsv1alpha2.RoleInstanceSet,
	currentRevision string,
	updateRevision string,
	instances []*workloadsv1alpha2.RoleInstance,
) (bool, error) {
	if updateSet.Spec.Replicas == nil {
		return false, fmt.Errorf("spec.Replicas is nil")
	}

	controllerKey := utils.GetControllerKey(updateSet)
	coreControl := core.New(updateSet)
	if !coreControl.IsReadyToScale() {
		klog.Warningf("InstanceSet %s skip scaling for not ready to scale", controllerKey)
		return false, nil
	}

	// 1. manage instances to delete and in preDelete
	instanceSpecifiedToDelete, instanceInPreDelete, numToDelete := getPlannedDeletedInstances(updateSet, instances)
	if modified, err := rc.managePreparingDelete(updateSet, instances, instanceInPreDelete, numToDelete); err != nil || modified {
		return modified, err
	}

	// 2. calculate scale numbers
	diffRes := calculateDiffsWithExpectation(updateSet, instances, currentRevision, updateRevision)
	updatedInstance, notUpdatedInstance := utils.SplitInstancesByRevision(instances, updateRevision)

	if diffRes.scaleNum > 0 && diffRes.scaleNum > diffRes.scaleUpLimit {
		rc.recorder.Event(updateSet, v1.EventTypeWarning, "ScaleUpLimited", fmt.Sprintf("scaleUp is limited because of scaleStrategy.maxUnavailable, limit: %d", diffRes.scaleUpLimit))
	}

	// 3. scale out
	if diffRes.scaleNum > 0 && diffRes.scaleUpLimit > 0 {
		// total number of this creation
		expectedCreations := diffRes.scaleUpLimit
		// lack number of current version
		expectedCurrentCreations := 0
		if diffRes.scaleNumOldRevision > 0 {
			expectedCurrentCreations = diffRes.scaleNumOldRevision
		}

		klog.V(3).Infof("InstanceSet %s begin to scale out %d instances including %d (current rev)",
			controllerKey, expectedCreations, expectedCurrentCreations)

		if diffRes.useSurge > 0 || portallocator.IsEnabled() {
			if err := validateCreationPorts(currentSet, updateSet, expectedCreations, expectedCurrentCreations); err != nil {
				return false, err
			}
		}

		// available instanceutil-id come from free pvc
		availableIDs := getOrGenAvailableIDs(expectedCreations, instances)
		return rc.createInstances(expectedCreations, expectedCurrentCreations,
			currentSet, updateSet, currentRevision, updateRevision, availableIDs.UnsortedList())
	}

	// 4. try to delete instances already in pre-delete
	if len(instanceInPreDelete) > 0 {
		klog.V(3).Infof("InstanceSet %s try to delete instances in preDelete: %v", controllerKey, instanceutil.GetRoleInstanceName(instanceInPreDelete...).UnsortedList())
		if modified, err := rc.deleteInstances(updateSet, instanceInPreDelete); err != nil || modified {
			return modified, err
		}
	}

	// 5. specified delete
	if instancesToDelete := DiffInstanceGroups(instanceSpecifiedToDelete, instanceInPreDelete); len(instancesToDelete) > 0 {
		newInstancesToDelete, oldInstancesToDelete := utils.SplitInstancesByRevision(instancesToDelete, updateRevision)
		klog.V(3).Infof("InstanceSet %s try to delete instances specified. Delete ready limit: %d. instances: %v, %v.",
			controllerKey, diffRes.deleteReadyLimit, instanceutil.GetRoleInstanceName(newInstancesToDelete...).UnsortedList(), instanceutil.GetRoleInstanceName(oldInstancesToDelete...).UnsortedList())

		instancesToDelete = make([]*workloadsv1alpha2.RoleInstance, 0, len(instancesToDelete))
		for _, instance := range newInstancesToDelete {
			if !IsInstanceReady(coreControl, instance) {
				instancesToDelete = append(instancesToDelete, instance)
			} else if diffRes.deleteReadyLimit > 0 {
				instancesToDelete = append(instancesToDelete, instance)
				diffRes.deleteReadyLimit--
			}
		}
		for _, instance := range oldInstancesToDelete {
			if !IsInstanceReady(coreControl, instance) {
				instancesToDelete = append(instancesToDelete, instance)
			} else if diffRes.deleteReadyLimit > 0 {
				instancesToDelete = append(instancesToDelete, instance)
				diffRes.deleteReadyLimit--
			}
		}

		if modified, err := rc.deleteInstances(updateSet, instancesToDelete); err != nil || modified {
			return modified, err
		}
	}

	// 6. scale in
	if diffRes.scaleNum < 0 {
		if numToDelete > 0 {
			klog.V(3).Infof("InstanceSet %s skip to scale in %d for %d to delete, including %d specified and %d preDelete",
				controllerKey, diffRes.scaleNum, numToDelete, len(instanceSpecifiedToDelete), len(instanceInPreDelete))
			return false, nil
		}

		klog.V(3).Infof("InstanceSet %s begin to scale in %d instances including %d (current rev), delete ready limit: %d",
			controllerKey, -diffRes.scaleNum, -diffRes.scaleNumOldRevision, diffRes.deleteReadyLimit)

		instancesPreparingToDelete := rc.chooseInstancesToDelete(updateSet, -diffRes.scaleNum, -diffRes.scaleNumOldRevision, notUpdatedInstance, updatedInstance)
		instancesToDelete := make([]*workloadsv1alpha2.RoleInstance, 0, len(instancesPreparingToDelete))
		for _, instance := range instancesPreparingToDelete {
			if !IsInstanceReady(coreControl, instance) {
				instancesToDelete = append(instancesToDelete, instance)
			} else if diffRes.deleteReadyLimit > 0 {
				instancesToDelete = append(instancesToDelete, instance)
				diffRes.deleteReadyLimit--
			}
		}

		return rc.deleteInstances(updateSet, instancesToDelete)
	}

	return false, nil
}

// A surge can displace a serving member via scale-in without passing through
// updateInstance. Check only revisions from which this batch creates members.
func validateCreationPorts(currentSet, updateSet *workloadsv1alpha2.RoleInstanceSet, total, current int) error {
	if current > 0 {
		if err := portallocator.ValidateReplacementPorts(currentSet); err != nil {
			return err
		}
	}
	if total > current {
		return portallocator.ValidateReplacementPorts(updateSet)
	}
	return nil
}

func (rc *realControl) managePreparingDelete(set *workloadsv1alpha2.RoleInstanceSet, instances, instancesInPreDelete []*workloadsv1alpha2.RoleInstance, numToDelete int) (bool, error) {
	// Do not cancel a drain while the configured lifecycle still requires MarkNotReady.
	// Returning directly to Normal can skip the Updated hook if deletion interrupted an update.
	if lifecycle.IsLifecycleMarkRoleInstanceNotReady(set.Spec.Lifecycle) {
		return false, nil
	}

	diff := int(*set.Spec.Replicas) - len(instances) + numToDelete
	var modified bool
	for _, instance := range instancesInPreDelete {
		if diff <= 0 {
			return modified, nil
		}
		if isSpecifiedDelete(set, instance) {
			continue
		}

		klog.V(3).Infof("InstanceSet %s patch instance %s lifecycle from PreparingDelete to Normal",
			utils.GetControllerKey(set), instance.Name)
		// Clear any preDeleteHook hold before dropping the label that identifies it.
		if updated, gotInstance, err := rc.lifecycleControl.UpdateRoleInstanceLifecycle(instance, constants.RoleInstanceLifecycleStateNormal, true); err != nil {
			return modified, err
		} else if updated {
			modified = true
			utils.ResourceVersionExpectations.Expect(gotInstance)
		}
		diff--
	}
	return modified, nil
}

func (rc *realControl) createInstances(
	expectedCreations, expectedCurrentCreations int,
	currentSet, updateSet *workloadsv1alpha2.RoleInstanceSet,
	currentRevision, updateRevision string,
	availableIDs []string,
) (bool, error) {
	// new all instance need to create
	coreControl := core.New(updateSet)
	newInstances, err := coreControl.NewVersionedInstances(currentSet, updateSet, currentRevision, updateRevision,
		expectedCreations, expectedCurrentCreations, availableIDs)
	if err != nil {
		return false, err
	}

	instancesCreationChan := make(chan *workloadsv1alpha2.RoleInstance, len(newInstances))
	for _, p := range newInstances {
		utils.ScaleExpectations.ExpectScale(utils.GetControllerKey(updateSet), expectations.Create, p.Name)
		instancesCreationChan <- p
	}

	var created int64
	successInstanceNames := sync.Map{}
	_, err = utils.DoItSlowly(len(newInstances), initialBatchSize, func() error {
		instance := <-instancesCreationChan

		gs := updateSet
		if utils.EqualToRevisionHash("", instance, currentRevision) {
			gs = currentSet
		}
		lifecycle.SetRoleInstanceLifecycle(constants.RoleInstanceLifecycleStateNormal)(instance)

		var createErr error
		if createErr = rc.createOneInstance(gs, instance); createErr != nil {
			return createErr
		}

		atomic.AddInt64(&created, 1)

		successInstanceNames.Store(instance.Name, struct{}{})
		return nil
	})

	// rollback to ignore failure instance because the informer won't observe these instances.
	for _, instance := range newInstances {
		if _, ok := successInstanceNames.Load(instance.Name); !ok {
			utils.ScaleExpectations.ObserveScale(utils.GetControllerKey(updateSet), expectations.Create, instance.Name)
		}
	}

	if created == 0 {
		return false, err
	}
	return true, err
}

func (rc *realControl) createOneInstance(set *workloadsv1alpha2.RoleInstanceSet, instance *workloadsv1alpha2.RoleInstance) error {
	if err := rc.Create(context.TODO(), instance); err != nil {
		rc.recorder.Eventf(set, v1.EventTypeWarning, "FailedCreate", "failed to create instance: %v, instance: %v", err, utils.DumpJSON(instance))
		return err
	}

	rc.recorder.Eventf(set, v1.EventTypeNormal, "SuccessfulCreate", "succeed to create instance %s", instance.Name)
	return nil
}

func (rc *realControl) deleteInstances(gs *workloadsv1alpha2.RoleInstanceSet, instancesToDelete []*workloadsv1alpha2.RoleInstance) (bool, error) {
	var modified bool
	for _, instance := range instancesToDelete {
		if gs.Spec.Lifecycle != nil && lifecycle.IsRoleInstanceHooked(gs.Spec.Lifecycle.PreDelete, instance) {
			markNotReady := gs.Spec.Lifecycle.PreDelete.MarkNotReady
			if updated, gotInstance, err := rc.lifecycleControl.UpdateRoleInstanceLifecycle(instance, constants.RoleInstanceLifecycleStatePreparingDelete, markNotReady); err != nil {
				return false, err
			} else if updated {
				klog.V(3).Infof("InstanceSet %s scaling update instance %s lifecycle to PreparingDelete",
					utils.GetControllerKey(gs), instance.Name)
				modified = true
				utils.ResourceVersionExpectations.Expect(gotInstance)
			}
			continue
		}

		if gs.Spec.RoleInstanceTemplate.Lifecycle != nil &&
			gs.Spec.RoleInstanceTemplate.Lifecycle.PreDelete != nil &&
			!controllerutil.ContainsFinalizer(instance, constants.RoleInstancePreDeleteFinalizer) {
			// The reserved finalizer is the preDelete enablement window. Deletion
			// cannot start before the RoleInstance controller installs it, or the
			// hook is skipped entirely.
			continue
		}

		utils.ScaleExpectations.ExpectScale(utils.GetControllerKey(gs), expectations.Delete, instance.Name)
		if err := rc.Delete(context.TODO(), instance); err != nil {
			utils.ScaleExpectations.ObserveScale(utils.GetControllerKey(gs), expectations.Delete, instance.Name)
			rc.recorder.Eventf(gs, v1.EventTypeWarning, "FailedDelete", "failed to delete instance %s: %v", instance.Name, err)
			return modified, err
		}
		modified = true
		rc.recorder.Event(gs, v1.EventTypeNormal, "SuccessfulDelete", fmt.Sprintf("succeed to delete instance %s", instance.Name))
	}

	return modified, nil
}

func getPlannedDeletedInstances(gs *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance) ([]*workloadsv1alpha2.RoleInstance, []*workloadsv1alpha2.RoleInstance, int) {
	var specifiedToDelete []*workloadsv1alpha2.RoleInstance
	var inPreDelete []*workloadsv1alpha2.RoleInstance
	names := sets.NewString()
	for _, instance := range instances {
		if isSpecifiedDelete(gs, instance) {
			names.Insert(instance.Name)
			specifiedToDelete = append(specifiedToDelete, instance)
		}
		if lifecycle.GetRoleInstanceLifecycleState(instance) == constants.RoleInstanceLifecycleStatePreparingDelete {
			names.Insert(instance.Name)
			inPreDelete = append(inPreDelete, instance)
		}
	}
	return specifiedToDelete, inPreDelete, names.Len()
}

// Get available IDs, if the a PVC exists but the corresponding instance does not exist, then reusing the ID, i.e., reuse the pvc.
// If there is not enough existing available IDs, then generate ID using rand utility.
// More details: if template changes more than container image, controller will delete instances during update, and
// it will keep the pvc to reuse.
func getOrGenAvailableIDs(num int, instances []*workloadsv1alpha2.RoleInstance) sets.Set[string] {
	existingIDs := sets.New[string]()
	availableIDs := sets.New[string]()

	for _, instance := range instances {
		if id := instance.Labels[constants.RoleInstanceIDLabelKey]; len(id) > 0 {
			existingIDs.Insert(id)
			availableIDs.Delete(id)
		}
	}

	retIDs := sets.New[string]()
	for i := 0; i < num; i++ {
		id := getOrGenInstanceID(existingIDs, availableIDs)
		retIDs.Insert(id)
	}

	return retIDs
}

func getOrGenInstanceID(existingIDs, availableIDs sets.Set[string]) string {
	id, _ := availableIDs.PopAny()
	if len(id) == 0 {
		for {
			id = rand.String(LengthOfInstanceID)
			if !existingIDs.Has(id) {
				break
			}
		}
	}
	return id
}

func (rc *realControl) chooseInstancesToDelete(set *workloadsv1alpha2.RoleInstanceSet, totalDiff int, currentRevDiff int, notUpdatedInstances, updatedInstances []*workloadsv1alpha2.RoleInstance) []*workloadsv1alpha2.RoleInstance {
	coreControl := core.New(set)
	choose := func(instances []*workloadsv1alpha2.RoleInstance, diff int) []*workloadsv1alpha2.RoleInstance {
		// No need to sort instances if we are about to delete all of them.
		if diff < len(instances) {
			sort.Sort(utils.ActiveInstancesAvailableRank{
				Instances: instances,
				AvailableFunc: func(instance *workloadsv1alpha2.RoleInstance) bool {
					return IsInstanceAvailable(coreControl, instance, set.Spec.MinReadySeconds)
				},
			})
		} else if diff > len(instances) {
			klog.Warningf("InstanceSet %s Diff > len(instances) in chooseInstancesToDelete func which is not expected.", utils.GetControllerKey(set))
			return instances
		}
		return instances[:diff]
	}

	var instancesToDelete []*workloadsv1alpha2.RoleInstance
	if currentRevDiff >= totalDiff {
		instancesToDelete = choose(notUpdatedInstances, totalDiff)
	} else if currentRevDiff > 0 {
		instancesToDelete = choose(notUpdatedInstances, currentRevDiff)
		instancesToDelete = append(instancesToDelete, choose(updatedInstances, totalDiff-currentRevDiff)...)
	} else {
		instancesToDelete = choose(updatedInstances, totalDiff)
	}

	return instancesToDelete
}
