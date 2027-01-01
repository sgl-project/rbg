/*
Copyright 2026 The RBG Authors.
Copyright 2019 The Kruise Authors.
Copyright 2017 The Kubernetes Authors.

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

package statefulmode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	sigsclient "sigs.k8s.io/controller-runtime/pkg/client"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	roleinstancelisters "sigs.k8s.io/rbgs/client-go/listers/workloads/v1alpha2"
	setprogressing "sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
)

var errRolloutSpecChanged = errors.New("RoleInstanceSet changed while persisting rollout replacement state")

// StatusUpdaterInterface is an interface used to update the RoleInstanceSetStatus associated with a RoleInstanceSet.
// For any use other than testing, clients should create an instance using NewRealStatefulInstanceSetStatusUpdater.
type StatusUpdaterInterface interface {
	// UpdateInstanceSetStatus sets the set's Status to status. Conflicts are retried
	// only while the set UID, generation, and replacement state are unchanged.
	// Otherwise the stale status is discarded for the next reconciliation.
	// Other errors fail without changing the reconcile snapshot.
	UpdateInstanceSetStatus(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet, status *workloadsv1alpha2.RoleInstanceSetStatus) error
	// ReportRevisionError updates only Degraded from the observed instances.
	ReportRevisionError(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance, cause error) error
	// PersistRolloutReplacementState writes replacement intent before destructive
	// work. A stale resource version must fail rather than retry against a new spec.
	PersistRolloutReplacementState(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet, state *workloadsv1alpha2.RolloutReplacementState) error
}

// NewRealStatefulInstanceSetStatusUpdater updates set status using the supplied
// client and setLister. Supply a recorder for Degraded=True warnings; nil disables
// them and is intended for tests only.
func NewRealStatefulInstanceSetStatusUpdater(
	client sigsclient.Client,
	setLister roleinstancelisters.RoleInstanceSetLister, recorder record.EventRecorder,
) StatusUpdaterInterface {
	return &realStatefulInstanceSetStatusUpdater{client: client, setLister: setLister, recorder: recorder}
}

type realStatefulInstanceSetStatusUpdater struct {
	client    sigsclient.Client
	setLister roleinstancelisters.RoleInstanceSetLister
	recorder  record.EventRecorder
}

func (ssu *realStatefulInstanceSetStatusUpdater) ReportRevisionError(ctx context.Context, set *workloadsv1alpha2.RoleInstanceSet, instances []*workloadsv1alpha2.RoleInstance, cause error) error {
	return setprogressing.ReportSetRevisionError(ctx, ssu.client, ssu.recorder, set, instances, cause)
}

func (ssu *realStatefulInstanceSetStatusUpdater) UpdateInstanceSetStatus(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	status *workloadsv1alpha2.RoleInstanceSetStatus) error {
	// Skip status update if the object is being deleted to avoid StorageError
	// caused by precondition failures when the object's UID becomes empty during deletion.
	if set.DeletionTimestamp != nil {
		return nil
	}
	expectedUID, expectedGeneration := set.UID, set.Generation
	expectedReplacementState := set.Status.RolloutReplacementState.DeepCopy()
	observed := set
	// don't wait due to limited number of clients, but backoff after the default number of steps
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		previousConditions := observed.Status.Conditions
		desired := status.DeepCopy()
		setprogressing.PreserveConditionTransitionTimes(previousConditions, desired)
		// RI readiness can flip back before the set informer sees our last
		// write. Status-only set events do not trigger another reconcile.
		if !setprogressing.StatusWritePending(observed) && equality.Semantic.DeepEqual(&observed.Status, desired) {
			if observed != set {
				set.Status = *observed.Status.DeepCopy()
				set.ResourceVersion = observed.ResourceVersion
			}
			return nil
		}
		working := observed.DeepCopy()
		working.Status = *desired
		updateErr := ssu.client.Status().Update(ctx, working)
		setprogressing.RecordStatusWrite(observed, working, updateErr)
		if updateErr == nil {
			setprogressing.EmitSetDegradedEvent(ssu.recorder, working, previousConditions, &working.Status)
			if !equality.Semantic.DeepEqual(expectedReplacementState, working.Status.RolloutReplacementState) {
				rolloutStatusExpectations.Expect(working)
			}
			set.Status = *working.Status.DeepCopy()
			set.ResourceVersion = working.ResourceVersion
			return nil
		}
		if !apierrors.IsConflict(updateErr) {
			return updateErr
		}
		if updated, err := ssu.setLister.RoleInstanceSets(set.Namespace).Get(set.Name); err == nil {
			if updated.UID != expectedUID || updated.Generation != expectedGeneration ||
				!equality.Semantic.DeepEqual(updated.Status.RolloutReplacementState, expectedReplacementState) {
				return nil
			}
			if updated.DeletionTimestamp != nil {
				return nil
			}
			observed = updated
		} else {
			utilruntime.HandleError(fmt.Errorf("error getting updated RoleInstanceSet %s/%s from lister: %v", set.Namespace, set.Name, err))
		}

		return updateErr
	})
}

func (ssu *realStatefulInstanceSetStatusUpdater) PersistRolloutReplacementState(
	ctx context.Context,
	set *workloadsv1alpha2.RoleInstanceSet,
	state *workloadsv1alpha2.RolloutReplacementState,
) error {
	if set.DeletionTimestamp != nil {
		return fmt.Errorf("RoleInstanceSet %s/%s is deleting", set.Namespace, set.Name)
	}
	patch, err := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{"uid": set.UID, "resourceVersion": set.ResourceVersion},
		"status":   map[string]interface{}{"rolloutReplacementState": state},
	})
	if err != nil {
		return err
	}
	// Decode into a fresh object so an outdated CRD pruning the field cannot
	// leave the requested state in memory and masquerade as a successful write.
	updated := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{Name: set.Name, Namespace: set.Namespace}}
	if err := ssu.client.Status().Patch(ctx, updated, sigsclient.RawPatch(types.MergePatchType, patch)); err != nil {
		if apierrors.IsConflict(err) {
			return fmt.Errorf("%w: %w", errRolloutSpecChanged, err)
		}
		return err
	}
	if updated.UID != set.UID || updated.Generation != set.Generation || updated.DeletionTimestamp != nil {
		return fmt.Errorf("%w: %s/%s", errRolloutSpecChanged, set.Namespace, set.Name)
	}
	if !equality.Semantic.DeepEqual(updated.Status.RolloutReplacementState, state) {
		return fmt.Errorf("RoleInstanceSet %s/%s did not persist rolloutReplacementState; upgrade the RoleInstanceSet CRD to match the controller", set.Namespace, set.Name)
	}
	rolloutStatusExpectations.Expect(updated)
	set.ResourceVersion = updated.ResourceVersion
	set.Status.RolloutReplacementState = updated.Status.RolloutReplacementState.DeepCopy()
	return nil
}

var _ StatusUpdaterInterface = &realStatefulInstanceSetStatusUpdater{}
