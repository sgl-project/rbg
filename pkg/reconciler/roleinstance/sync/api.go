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
	"sync"
	"time"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/inplaceupdate"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/lifecycle"
)

type Interface interface {
	Scale(ctx context.Context, updateInstance *workloadsv1alpha2.RoleInstance, currentRevision, updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision, pods []*v1.Pod, inactivePods []*v1.Pod, newStatus *workloadsv1alpha2.RoleInstanceStatus) (bool, time.Duration, error)
	Update(ctx context.Context, instance *workloadsv1alpha2.RoleInstance, newStatus *workloadsv1alpha2.RoleInstanceStatus, currentRevision, updateRevision *apps.ControllerRevision, revisions []*apps.ControllerRevision, pods []*v1.Pod, inactivePods []*v1.Pod) (time.Duration, error)
	// ClearRestarting removes the instance from the in-memory restarting caches.
	// Called when the instance transitions to Ready with no wave in progress,
	// or when it is deleted.
	ClearRestarting(instance *workloadsv1alpha2.RoleInstance)
	// CleanupRestartBudget releases retained Pod objects during RI teardown.
	CleanupRestartBudget(ctx context.Context, instance *workloadsv1alpha2.RoleInstance) error
}

type budgetObservationKey struct{}

type budgetObservation struct {
	checked          bool
	uid              types.UID
	generation       int64
	selectedRevision string
	fresh            *workloadsv1alpha2.RoleInstance
	blocked          bool
	err              error
}

// WithBudgetObservation scopes live budget reads to one Scale -> Update
// reconcile. It deliberately carries no state across reconciles.
func WithBudgetObservation(ctx context.Context) context.Context {
	return context.WithValue(ctx, budgetObservationKey{}, &budgetObservation{})
}

func budgetObservationFrom(ctx context.Context) *budgetObservation {
	observation, _ := ctx.Value(budgetObservationKey{}).(*budgetObservation)
	return observation
}

// restartingCache tracks the original Pod UIDs in an active group-restart wave.
// The same wave is used by budgeted and unbudgeted restart policies.
var restartingCache sync.Map

// waveDeletesIssued tracks deletes accepted for UIDs in an active wave, avoiding
// duplicate DELETEs while the Pod informer catches up. Cleared with the wave.
var waveDeletesIssued sync.Map

type realControl struct {
	// statusForBaseline carries the status under construction into the
	// restart-budget wave path so resumed wave deletions clear baselines.
	// It is set by Scale/Update before calling reconcileRestartBudgetOnce.
	statusForBaseline *workloadsv1alpha2.RoleInstanceStatus
	client.Client
	apiReader        client.Reader
	inplaceControl   inplaceupdate.Interface
	recorder         record.EventRecorder
	lifecycleControl lifecycle.Interface
	bindings         *NodeBindingStore
}

func New(c client.Client, apiReader client.Reader, recorder record.EventRecorder, bindings *NodeBindingStore) Interface {
	return &realControl{
		Client:           c,
		apiReader:        apiReader,
		inplaceControl:   inplaceupdate.New(c),
		lifecycleControl: lifecycle.New(c),
		recorder:         recorder,
		bindings:         bindings,
	}
}
