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

package roleinstance

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	roleinstancelifecycle "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/lifecycle"
	revisioncontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/revision"
	synccontrol "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/sync"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
	"sigs.k8s.io/rbgs/pkg/utils/fieldindex"
	historyutil "sigs.k8s.io/rbgs/pkg/utils/history"
)

func newLifecycleTestClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	scheme := readinessTestScheme(t)
	require.NoError(t, apps.AddToScheme(scheme))
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&workloadsv1alpha2.RoleInstance{}).
		WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(obj client.Object) []string {
			keys := make([]string, 0, len(obj.GetOwnerReferences()))
			for _, ref := range obj.GetOwnerReferences() {
				keys = append(keys, string(ref.UID))
			}
			return keys
		})
	for _, obj := range objects {
		builder.WithObjects(obj)
	}
	return builder.Build()
}

func newLifecycleTestReconciler(t *testing.T, c client.Client) *reconciler {
	t.Helper()
	recorder := record.NewFakeRecorder(20)
	return &reconciler{
		syncControl: synccontrol.New(c, c, recorder, nil),
		Client:      c,
		apiReader:   c,
		hookControl: roleinstancelifecycle.NewHookControl(c),
		recorder:    recorder,
	}
}

func lifecycleTestPod(instance *workloadsv1alpha2.RoleInstance) *v1.Pod {
	pod := newReadinessTestPod(instance, "router")
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
	return pod
}

func requireLifecycleInstance(t *testing.T, c client.Client, instance *workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.RoleInstance {
	t.Helper()
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(instance), live))
	return live
}

// A deletion retry in Terminating must resume cleanup: replaying preDelete
// would reinstall the released signal labels and block deletion until the
// executor acknowledges a second time.
func TestReconcileLifecycleDeletionResumesTerminatingWithoutReplay(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/drain": "true"},
		},
	}
	instance.Labels = map[string]string{
		constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStateTerminating),
	}
	instance.Annotations = map[string]string{
		constants.RoleInstanceLifecycleHookSignalLabelKeys: "consumer.example/drain",
	}
	instance.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer, "test.rbg.io/hold"}
	instance.DeletionTimestamp = ptr.To(metav1.Now())
	pod := lifecycleTestPod(instance)
	c := newLifecycleTestClient(t, instance, pod)
	r := newLifecycleTestReconciler(t, c)

	blocked, err := r.reconcileLifecycleDeletion(ctx, instance)
	require.NoError(t, err)
	require.False(t, blocked, "Terminating must resume cleanup without waiting for another acknowledgement")

	live := requireLifecycleInstance(t, c, instance)
	require.NotContains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
	require.NotContains(t, live.Labels, "consumer.example/drain")
	require.Equal(t, constants.RoleInstanceHookStateTerminating, roleinstancelifecycle.HookState(live))
	require.Equal(t, workloadsv1alpha2.RoleInstancePhaseTerminating, live.Status.Phase)
	err = c.Get(ctx, client.ObjectKeyFromObject(pod), &v1.Pod{})
	require.Error(t, err, "member Pod must be deleted")
}

// Member Pods are deleted with a UID precondition so a stale cached object
// cannot remove a same-name replacement.
func TestReconcileLifecycleDeletionDeletesPodsWithUIDPrecondition(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/drain": "true"},
		},
	}
	instance.Labels = map[string]string{
		constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStateTerminating),
	}
	instance.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer, "test.rbg.io/hold"}
	instance.DeletionTimestamp = ptr.To(metav1.Now())
	pod := lifecycleTestPod(instance)
	pod.UID = "pod-uid-42"

	foreign := pod.DeepCopy()
	foreign.Name += "-foreign"
	foreign.UID = "foreign-pod"
	foreign.OwnerReferences[0].UID = "another-ri"
	var deletedPreconditions []*metav1.Preconditions
	c := fake.NewClientBuilder().
		WithScheme(readinessTestScheme(t)).
		WithStatusSubresource(&workloadsv1alpha2.RoleInstance{}).
		WithObjects(instance, pod, foreign).
		WithIndex(&v1.Pod{}, fieldindex.IndexNameForOwnerRefUID, func(obj client.Object) []string {
			keys := make([]string, 0, len(obj.GetOwnerReferences()))
			for _, ref := range obj.GetOwnerReferences() {
				keys = append(keys, string(ref.UID))
			}
			return keys
		}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				options := (&client.ListOptions{}).ApplyOptions(opts)
				require.Equal(t, instance.Namespace, options.Namespace)
				if options.FieldSelector == nil {
					require.NotNil(t, options.LabelSelector)
					name, ok := options.LabelSelector.RequiresExactMatch(constants.RoleInstanceNameLabelKey)
					require.True(t, ok)
					require.Equal(t, instance.Name, name)
				}
				return c.List(ctx, list, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleteOptions := &client.DeleteOptions{}
				deleteOptions.ApplyOptions(opts)
				deletedPreconditions = append(deletedPreconditions, deleteOptions.Preconditions)
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()
	r := newLifecycleTestReconciler(t, c)

	blocked, err := r.reconcileLifecycleDeletion(ctx, instance)
	require.NoError(t, err)
	require.False(t, blocked)
	require.Len(t, deletedPreconditions, 1)
	require.NotNil(t, deletedPreconditions[0], "Pod deletion must carry a UID precondition")
	require.NotNil(t, deletedPreconditions[0].UID)
	require.Equal(t, types.UID("pod-uid-42"), *deletedPreconditions[0].UID)
}

// Removing every hook must not leave the reserved
// preDelete finalizer behind: deletion would hang forever on state the
// controller no longer owns.
func TestReconcileLifecycleDeletionRemovesFinalizerWithoutActiveHook(t *testing.T) {
	ctx := context.Background()
	removedHooks := newReadinessTestInstance()
	removedHooks.Status.ObservedGeneration = 1
	removedHooks.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer, "test.rbg.io/hold"}
	removedHooks.DeletionTimestamp = ptr.To(metav1.Now())

	c := newLifecycleTestClient(t, removedHooks)
	r := newLifecycleTestReconciler(t, c)

	blocked, err := r.reconcileLifecycleDeletion(ctx, removedHooks)
	require.NoError(t, err)
	require.False(t, blocked)

	live := requireLifecycleInstance(t, c, removedHooks)
	require.NotContains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
}

// A genuinely new instance must not enter preRecover before its first Pod
// exists: the phase machine immediately classifies it as Creating and the
// next reconcile would bypass the pending hook, leaving a spurious signal.
func TestPrepareLifecycleOperationSkipsPreRecoverForNewInstance(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/update": "blocked"},
		},
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/recover": "true"},
		},
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
	result, err := r.prepareLifecycleOperation(ctx, instance, newStatus, roleInstancePhaseFacts{
		podsPresent: false,
		newInstance: true,
	}, nil)
	require.NoError(t, err)
	require.False(t, result.blocked)
	require.True(t, result.operation)

	live := requireLifecycleInstance(t, c, instance)
	require.NotContains(t, live.Labels, "consumer.example/recover")
	require.Empty(t, roleinstancelifecycle.HookState(live))
}

// A recovery retry in Recovering must resume Pod creation: replaying
// preRecover would reinstall released signal labels and ask the executor to
// acknowledge the same operation again.
func TestPrepareLifecycleOperationResumesRecoveringWithoutReplay(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRecovering
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/recover": "true"},
		},
	}
	instance.Labels = map[string]string{
		constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStateRecovering),
	}
	instance.Annotations = map[string]string{
		constants.RoleInstanceLifecycleHookSignalLabelKeys: "consumer.example/recover",
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
	result, err := r.prepareLifecycleOperation(ctx, instance, newStatus, roleInstancePhaseFacts{
		podsPresent: false,
	}, nil)
	require.NoError(t, err)
	require.False(t, result.blocked)
	require.True(t, result.operation)

	live := requireLifecycleInstance(t, c, instance)
	require.NotContains(t, live.Labels, "consumer.example/recover")
	require.Equal(t, constants.RoleInstanceHookStateRecovering, roleinstancelifecycle.HookState(live))
}

func TestPreRecoverGatesRestartWithAllPodsPresent(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = instance.Generation
	instance.Status.LastReadyGeneration = instance.Generation
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
	instance.Status.CurrentRevision, instance.Status.UpdateRevision = "v1", "v1"
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart}
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/recover": "yes"}},
		PostReady:  &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/register": "yes"}},
	}
	pods := make([]*v1.Pod, 0, len(instance.Spec.Components))
	for _, component := range instance.Spec.Components {
		pod := newReadinessTestPod(instance, component.Name)
		pod.Labels = map[string]string{constants.ComponentNameLabelKey: component.Name, constants.ComponentIDLabelKey: "0"}
		pod.Status.Conditions = append(pod.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
		pods = append(pods, pod)
	}
	pods[0].Status.ContainerStatuses = []v1.ContainerStatus{{Name: "worker", RestartCount: 1}}
	// A postReady acknowledgement can race a kubelet restart. A signal
	// patch must not feed Scale newer restart data than the gate inspected.
	instance.Labels = map[string]string{constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStatePostReady)}
	instance.Annotations = map[string]string{constants.RoleInstanceLifecycleHookSignalLabelKeys: "example.org/register"}
	pods[0].Labels["example.org/register"] = "yes"
	c := newLifecycleTestClient(t, instance, pods[0], pods[1])
	r := newLifecycleTestReconciler(t, c)
	status := instance.Status.DeepCopy()
	cached := []*v1.Pod{pods[0].DeepCopy(), pods[1].DeepCopy()}
	cached[0].Status.ContainerStatuses[0].RestartCount = 0
	oldFacts := r.phaseFacts(instance, status, cached)
	require.False(t, oldFacts.needsRecovery())
	permit, err := r.prepareLifecycleOperation(ctx, instance, status, oldFacts, cached)
	require.NoError(t, err)
	require.False(t, permit.blocked)
	require.NoError(t, r.hookControl.SyncAfterStatus(ctx, instance, instance.Spec.Lifecycle, cached))
	require.False(t, r.phaseFacts(instance, status, cached).needsRecovery(), "gate and Scale must consume the same restart evidence")
	require.NotContains(t, cached[0].Labels, "example.org/register")
	facts := r.phaseFacts(instance, status, pods)
	require.True(t, facts.podsPresent && facts.readySatisfied)
	require.Equal(t, workloadsv1alpha2.RoleInstancePhaseRecovering, nextRoleInstancePhase(instance.Status.Phase, facts))
	require.False(t, phaseCompletionSatisfied(facts, status))
	result, err := r.prepareLifecycleOperation(ctx, instance, status, facts, pods)
	require.NoError(t, err)
	require.True(t, result.blocked)
	require.Equal(t, constants.RoleInstanceHookStatePreRecover, roleinstancelifecycle.HookState(instance))
	require.NoError(t, r.hookControl.SyncAfterStatus(ctx, instance, instance.Spec.Lifecycle, pods))
	for _, pod := range pods {
		require.Equal(t, "yes", pod.Labels["example.org/recover"])
	}

	delete(instance.Labels, "example.org/recover")
	require.NoError(t, c.Update(ctx, instance))
	result, err = r.prepareLifecycleOperation(ctx, instance, status, facts, pods)
	require.NoError(t, err)
	require.False(t, result.blocked)
	require.NoError(t, r.finishLifecycleOperation(ctx, instance, status, facts, result.operation))
	require.Equal(t, constants.RoleInstanceHookStateRecovering, roleinstancelifecycle.HookState(instance))
	require.NotContains(t, instance.Labels, "example.org/register")

	// The existing restart path keeps its original phase semantics without hooks.
	instance.Spec.Lifecycle = nil
	require.False(t, r.phaseFacts(instance, status, pods).needsRecovery())
}

func TestPreUpdateGatesPodWorkAndResumesAcrossRetries(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Status.CurrentRevision = "v1"
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"example.org/drain": "yes", "example.org/save": "yes"},
		},
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"example.org/recover": "yes"},
		},
	}
	pod := lifecycleTestPod(instance)
	c := newLifecycleTestClient(t, instance, pod)
	status := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "v1", UpdateRevision: "v2"}
	prepare := func(blocked bool, pods ...*v1.Pod) *workloadsv1alpha2.RoleInstance {
		t.Helper()
		live := requireLifecycleInstance(t, c, instance)
		r := newLifecycleTestReconciler(t, c)
		result, err := r.prepareLifecycleOperation(ctx, live, status,
			roleInstancePhaseFacts{updateActive: true, podsPresent: len(pods) > 0}, pods)
		require.NoError(t, err)
		require.Equal(t, blocked, result.blocked)
		require.NoError(t, r.hookControl.SyncAfterStatus(ctx, live, live.Spec.Lifecycle, pods))
		require.True(t, result.operation)
		return requireLifecycleInstance(t, c, instance)
	}

	live := prepare(true, pod)
	require.Equal(t, constants.RoleInstanceHookStatePreUpdate, roleinstancelifecycle.HookState(live))
	require.Equal(t, "yes", live.Labels["example.org/drain"])
	require.Equal(t, "yes", pod.Labels["example.org/save"])
	delete(live.Labels, "example.org/drain")
	require.NoError(t, c.Update(ctx, live))

	// A newer target during drain must not reinstall an acknowledged signal.
	status.UpdateRevision = "v3"
	live = prepare(true, pod)
	require.NotContains(t, live.Labels, "example.org/drain")
	require.NotContains(t, pod.Labels, "example.org/drain")
	require.Equal(t, "yes", live.Labels["example.org/save"])
	delete(live.Labels, "example.org/save")
	require.NoError(t, c.Update(ctx, live))

	live = prepare(false, pod)
	require.Equal(t, constants.RoleInstanceHookStateUpdating, roleinstancelifecycle.HookState(live))
	require.NotContains(t, pod.Labels, "example.org/save")
	require.NotContains(t, live.Annotations, constants.RoleInstanceLifecycleHookSignalLabelKeys)

	// Pod loss after a partial rebuild remains part of the same update.
	status.UpdateRevision = "v4"
	live = prepare(false)
	require.Equal(t, constants.RoleInstanceHookStateUpdating, roleinstancelifecycle.HookState(live))
	require.NotContains(t, live.Labels, "example.org/recover")
	require.NotContains(t, live.Labels, "example.org/drain")
}

func TestUpdateInterruptsRecoveryAndPostReady(t *testing.T) {
	for _, previous := range []constants.RoleInstanceLifecycleHookStateType{
		constants.RoleInstanceHookStatePreRecover, constants.RoleInstanceHookStatePostReady,
	} {
		for _, withHook := range []bool{true, false} {
			name := string(previous) + "WithoutPreUpdate"
			if withHook {
				name = string(previous) + "WithPreUpdate"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				instance := newReadinessTestInstance()
				instance.Status.ObservedGeneration = 1
				instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRecovering
				instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
					PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/recover": "yes"}},
					PostReady:  &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/register": "yes"}},
				}
				if withHook {
					instance.Spec.Lifecycle.PreUpdate = &workloadsv1alpha2.RoleInstanceLifecycleHook{
						SignalLabels: map[string]string{"example.org/update": "yes"},
					}
				}
				hook := instance.Spec.Lifecycle.PreRecover
				if previous == constants.RoleInstanceHookStatePostReady {
					instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
					hook = instance.Spec.Lifecycle.PostReady
				}
				pod := lifecycleTestPod(instance)
				pods := []*v1.Pod{pod}
				c := newLifecycleTestClient(t, instance, pod)
				r := newLifecycleTestReconciler(t, c)
				require.NoError(t, r.hookControl.PublishHook(ctx, instance, previous, hook))
				require.NoError(t, r.hookControl.SyncRuntimeLabels(ctx, instance, instance.Spec.Lifecycle, pods))

				status := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "v1", UpdateRevision: "v2"}
				result, err := r.prepareLifecycleOperation(ctx, instance, status, roleInstancePhaseFacts{updateActive: true}, pods)
				require.NoError(t, err)
				require.Equal(t, withHook, result.blocked)
				require.NoError(t, r.hookControl.SyncAfterStatus(ctx, instance, instance.Spec.Lifecycle, pods))
				live := requireLifecycleInstance(t, c, instance)
				for key := range hook.SignalLabels {
					require.NotContains(t, live.Labels, key)
					require.NotContains(t, pod.Labels, key)
				}
				if withHook {
					require.Equal(t, constants.RoleInstanceHookStatePreUpdate, roleinstancelifecycle.HookState(live))
					require.Equal(t, "yes", pod.Labels["example.org/update"])
				} else {
					require.Equal(t, constants.RoleInstanceHookStateUpdating, roleinstancelifecycle.HookState(live))
				}
			})
		}
	}
}

func TestPreUpdateCancelledOnRevertBeforePodMutation(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 2
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseUpdating
	instance.Status.CurrentRevision = "v1"
	instance.Status.UpdateRevision = "v2"
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/register": "yes"}},
		PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/update": "yes"}},
	}
	pod := lifecycleTestPod(instance)
	pods := []*v1.Pod{pod}
	c := newLifecycleTestClient(t, instance, pod)
	r := newLifecycleTestReconciler(t, c)
	require.NoError(t, r.hookControl.PublishHook(ctx, instance, constants.RoleInstanceHookStatePreUpdate, instance.Spec.Lifecycle.PreUpdate))
	require.NoError(t, r.hookControl.SyncRuntimeLabels(ctx, instance, instance.Spec.Lifecycle, pods))

	// Rollback validation temporarily blanks currentRevision in the new status.
	status := &workloadsv1alpha2.RoleInstanceStatus{UpdateRevision: "v1"}
	result, err := r.prepareLifecycleOperation(ctx, instance, status,
		roleInstancePhaseFacts{updateActive: true, podsPresent: true}, pods)
	require.NoError(t, err)
	require.False(t, result.blocked)
	require.False(t, result.operation)
	status.CurrentRevision = "v1"
	require.NoError(t, r.finishLifecycleOperation(ctx, instance, status,
		roleInstancePhaseFacts{podsPresent: true, readySatisfied: true}, result.operation))
	require.NoError(t, r.hookControl.SyncAfterStatus(ctx, instance, instance.Spec.Lifecycle, pods))
	live := requireLifecycleInstance(t, c, instance)
	require.Empty(t, roleinstancelifecycle.HookState(live))
	require.NotContains(t, live.Labels, "example.org/update")
	require.NotContains(t, pod.Labels, "example.org/update")

	// Retarget before the reverted Pod is ready. Updating alone must not
	// carry authorization from the canceled v2 request into v3.
	require.Equal(t, workloadsv1alpha2.RoleInstancePhaseUpdating, live.Status.Phase)
	status.UpdateRevision = "v3"
	result, err = r.prepareLifecycleOperation(ctx, live, status, roleInstancePhaseFacts{updateActive: true, podsPresent: true}, pods)
	require.NoError(t, err)
	require.True(t, result.blocked)
	require.Equal(t, "yes", live.Labels["example.org/update"])
}

func TestPreUpdateRevertWithMissingPodWaitsForRecovery(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Generation = 3
	instance.Status = workloadsv1alpha2.RoleInstanceStatus{
		Phase:           workloadsv1alpha2.RoleInstancePhaseUpdating,
		CurrentRevision: "v1", UpdateRevision: "v2",
		LastPhaseCompleteGeneration: 1, ObservedGeneration: 2,
	}
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreUpdate:  &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/update": "yes"}},
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/restore": "yes"}},
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)
	require.NoError(t, r.hookControl.PublishHook(ctx, instance, constants.RoleInstanceHookStatePreUpdate, instance.Spec.Lifecycle.PreUpdate))

	// The original revision is still serving when the update is canceled.
	// Neither the first rollback check nor a later reconcile may re-arm it.
	for i := 0; i < 2; i++ {
		status := &workloadsv1alpha2.RoleInstanceStatus{UpdateRevision: "v1", ObservedGeneration: 3, LastPhaseCompleteGeneration: 1}
		facts := r.phaseFacts(instance, status, nil)
		result, err := r.prepareLifecycleOperation(ctx, instance, status, facts, nil)
		require.NoError(t, err)
		require.True(t, result.blocked)
		setOperationPhase(instance, status, facts)
		require.Equal(t, workloadsv1alpha2.RoleInstancePhaseRecovering, status.Phase)
		require.Equal(t, "v1", status.CurrentRevision)
		require.Equal(t, constants.RoleInstanceHookStatePreRecover, roleinstancelifecycle.HookState(instance))
		require.NotContains(t, instance.Labels, "example.org/update")
		require.Equal(t, "yes", instance.Labels["example.org/restore"])
		instance.Status = *status
	}
}

// A generation created by a lifecycle snapshot sync is not a spec-driven
// workload update: the phase machine must classify the instance as recovering
// and enter preRecover, not the update branch.
func TestPrepareLifecycleOperationIgnoresLifecycleOnlyGenerationBump(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Status.LastPhaseCompleteGeneration = 1
	instance.Generation = 2
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/recover": "true"},
		},
	}
	instance.Annotations = map[string]string{
		constants.RoleInstanceLifecycleSnapshotGenerationAnnotationKey: "1:2",
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
	result, err := r.prepareLifecycleOperation(ctx, instance, newStatus, roleInstancePhaseFacts{
		podsPresent: false,
	}, nil)
	require.NoError(t, err)
	require.True(t, result.blocked, "the lifecycle-only bump must classify as recovery, not update")
	require.True(t, result.operation)

	live := requireLifecycleInstance(t, c, instance)
	require.Equal(t, constants.RoleInstanceHookStatePreRecover, roleinstancelifecycle.HookState(live))
	require.Contains(t, live.Labels, "consumer.example/recover")
}

// History cleanup is independent of Pod mirrors: a persistently denied Pod
// mirror patch must not stop unused ControllerRevisions from being truncated,
// and the retry keeps the earlier of the workload and mirror deadlines.
func TestMirrorFailureStillTruncatesHistory(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Spec.Components = ri.Spec.Components[:1]
	ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	ri.Generation = 2
	ri.Status = workloadsv1alpha2.RoleInstanceStatus{
		ObservedGeneration:          2,
		LastPhaseCompleteGeneration: 1,
		Phase:                       workloadsv1alpha2.RoleInstancePhaseUpdating,
	}
	ri.Labels = map[string]string{constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStateUpdating)}
	ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/register": "yes"}},
	}
	revisions := revisioncontrol.NewRevisionControl()
	rev, err := revisions.NewRevision(ri, 7, new(int32))
	require.NoError(t, err)
	rev.Namespace = ri.Namespace
	ri.Status.CurrentRevision, ri.Status.UpdateRevision = rev.Name, rev.Name

	objects := []client.Object{ri, rev}
	for i := 1; i <= 6; i++ {
		unused := &apps.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("unused-%d", i),
				Namespace: ri.Namespace,
				Labels:    instanceutil.GetSelectorMatchLabels(ri.Name),
				OwnerReferences: []metav1.OwnerReference{
					*metav1.NewControllerRef(ri, workloadsv1alpha2.GroupVersion.WithKind("RoleInstance")),
				},
			},
			Revision: int64(i),
			Data:     runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{"unused":%d}`, i))},
		}
		objects = append(objects, unused)
	}
	pod := lifecycleTestPod(ri)
	pod.UID = "original"
	pod.Labels[constants.ComponentNameLabelKey] = "router"
	pod.Labels[constants.ComponentIDLabelKey] = "0"
	instanceutil.WriteRevisionHash(pod, rev.Name)
	pod.Status.Conditions = append(pod.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
	objects = append(objects, pod)

	c := interceptor.NewClient(newLifecycleTestClient(t, objects...), interceptor.Funcs{
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*v1.Pod); ok {
				return apierrors.NewForbidden(v1.Resource("pods"), obj.GetName(), nil)
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	})
	r := newLifecycleTestReconciler(t, c)
	r.scheme = c.Scheme()
	defer r.syncControl.ClearRestarting(ri)
	r.revisionControl = revisions
	r.controllerHistory = historyutil.NewHistory(c)
	r.statusUpdater = newStatusUpdater(c, c)
	r.revisionEqualityCache = lru.New(32)

	result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ri)})
	require.NoError(t, err, "a mirror-only failure must schedule the retry deadline instead of returning an error")
	require.Equal(t, lifecycleHookRequeue, result.RequeueAfter)
	// Six unused revisions exceed the five-entry limit: one must be removed even
	// though the mirror patch failed.
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: ri.Namespace, Name: "unused-1"}, &apps.ControllerRevision{})),
		"history cleanup must run despite the denied mirror")
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: ri.Namespace, Name: "unused-2"}, &apps.ControllerRevision{}))

	// A repeated mirror denial keeps scheduling the same deadline with a nil error.
	result, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ri)})
	require.NoError(t, err)
	require.Equal(t, lifecycleHookRequeue, result.RequeueAfter)
}

// A conflict persisting the preUpdate/preRecover grant must stop before Scale
// and Update: the original Pods stay unchanged until a successful retry.
func TestHookGrantPersistConflictKeepsPodsUnchanged(t *testing.T) {
	for _, mode := range []string{"updating", "recovering"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			ri.Spec.Components = ri.Spec.Components[:1]
			ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			revisions := revisioncontrol.NewRevisionControl()
			objects := []client.Object{ri}

			if mode == "updating" {
				ri.Generation = 2
				ri.Status.ObservedGeneration = 1
				ri.Status.LastPhaseCompleteGeneration = 1
				ri.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
				ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
					PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/update": "yes"}},
				}
				oldRI := ri.DeepCopy()
				oldRI.Spec.Components[0].Template.Annotations = map[string]string{"version": "v1"}
				currentRev, err := revisions.NewRevision(oldRI, 1, new(int32))
				require.NoError(t, err)
				currentRev.Namespace = ri.Namespace
				ri.Spec.Components[0].Template.Annotations = map[string]string{"version": "v2"}
				updateRev, err := revisions.NewRevision(ri, 2, new(int32))
				require.NoError(t, err)
				updateRev.Namespace = ri.Namespace
				require.NotEqual(t, currentRev.Name, updateRev.Name)
				ri.Status.CurrentRevision, ri.Status.UpdateRevision = currentRev.Name, currentRev.Name
				// The preUpdate hook was armed and its signal released by the executor.
				ri.Labels = map[string]string{constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStatePreUpdate)}
				ri.Annotations = map[string]string{constants.RoleInstanceLifecycleHookSignalLabelKeys: "example.org/update"}
				pod := lifecycleTestPod(ri)
				pod.UID = "original"
				pod.Labels[constants.ComponentNameLabelKey] = "router"
				pod.Labels[constants.ComponentIDLabelKey] = "0"
				instanceutil.WriteRevisionHash(pod, currentRev.Name)
				pod.Status.Conditions = append(pod.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
				objects = append(objects, currentRev, updateRev, pod)
			} else {
				ri.Generation = 1
				ri.Status.ObservedGeneration = 1
				ri.Status.LastPhaseCompleteGeneration = 1
				ri.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
				ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
					PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/recover": "yes"}},
				}
				rev, err := revisions.NewRevision(ri, 1, new(int32))
				require.NoError(t, err)
				rev.Namespace = ri.Namespace
				ri.Status.CurrentRevision, ri.Status.UpdateRevision = rev.Name, rev.Name
				ri.Labels = map[string]string{constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStatePreRecover)}
				ri.Annotations = map[string]string{constants.RoleInstanceLifecycleHookSignalLabelKeys: "example.org/recover"}
				objects = append(objects, rev)
			}

			conflict := true
			c := interceptor.NewClient(newLifecycleTestClient(t, objects...), interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if target, ok := obj.(*workloadsv1alpha2.RoleInstance); ok && conflict &&
						(roleinstancelifecycle.HookState(target) == constants.RoleInstanceHookStateUpdating ||
							roleinstancelifecycle.HookState(target) == constants.RoleInstanceHookStateRecovering) {
						return apierrors.NewConflict(v1.Resource("roleinstances"), target.Name, nil)
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			})
			r := newLifecycleTestReconciler(t, c)
			r.scheme = c.Scheme()
			defer r.syncControl.ClearRestarting(ri)
			r.revisionControl = revisions
			r.controllerHistory = historyutil.NewHistory(c)
			r.statusUpdater = newStatusUpdater(c, c)
			r.revisionEqualityCache = lru.New(32)
			key := client.ObjectKeyFromObject(ri)
			step := func() (reconcile.Result, error) {
				return r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			}
			var original *v1.Pod
			var podList v1.PodList
			require.NoError(t, c.List(ctx, &podList))
			if mode == "updating" {
				require.Len(t, podList.Items, 1, "test setup expects one member Pod")
				original = podList.Items[0].DeepCopy()
			} else {
				require.Empty(t, podList.Items)
			}

			_, err := step()
			require.True(t, apierrors.IsConflict(err), "grant persist conflict must propagate: %v", err)
			live := requireLifecycleInstance(t, c, ri)
			if mode == "updating" {
				require.Equal(t, constants.RoleInstanceHookStatePreUpdate, roleinstancelifecycle.HookState(live))
				var after v1.Pod
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(original), &after))
				require.Equal(t, original.UID, after.UID, "the member Pod must stay unchanged on a grant conflict")
				require.Equal(t, original.Labels[apps.ControllerRevisionHashLabelKey], after.Labels[apps.ControllerRevisionHashLabelKey])
			} else {
				require.Equal(t, constants.RoleInstanceHookStatePreRecover, roleinstancelifecycle.HookState(live))
				var pods v1.PodList
				require.NoError(t, c.List(ctx, &pods))
				require.Empty(t, pods.Items, "no member Pod may be created on a grant conflict")
			}

			conflict = false
			_, err = step()
			require.NoError(t, err)
			live = requireLifecycleInstance(t, c, ri)
			var pods v1.PodList
			require.NoError(t, c.List(ctx, &pods))
			if mode == "updating" {
				require.Equal(t, constants.RoleInstanceHookStateUpdating, roleinstancelifecycle.HookState(live))
				// The retry applied the update: the original member is deleted or replaced.
				var after v1.Pod
				readErr := c.Get(ctx, client.ObjectKeyFromObject(original), &after)
				if readErr == nil {
					require.True(t, after.UID != original.UID ||
						after.Labels[apps.ControllerRevisionHashLabelKey] != original.Labels[apps.ControllerRevisionHashLabelKey],
						"the original Pod must be changed after a successful retry")
				} else {
					require.True(t, apierrors.IsNotFound(readErr), "unexpected pod read error: %v", readErr)
					require.Empty(t, pods.Items)
				}
			} else {
				require.Equal(t, constants.RoleInstanceHookStateRecovering, roleinstancelifecycle.HookState(live))
				require.Len(t, pods.Items, 1, "the missing member is recreated after a successful retry")
			}
		})
	}
}

// A late-enabled update that is no longer the target must not inherit the
// missing-member skip: a reverted target is recovery and still enters preRecover.
func TestLateUnconfirmedUpdateDoesNotCoverCanceledTarget(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Generation = 3
	ri.Annotations = map[string]string{constants.RoleInstanceLifecycleSnapshotGenerationAnnotationKey: "2:3"}
	ri.Status = workloadsv1alpha2.RoleInstanceStatus{
		Phase:                       workloadsv1alpha2.RoleInstancePhaseUpdating,
		ObservedGeneration:          2,
		CurrentRevision:             "v2",
		UpdateRevision:              "v2",
		LastPhaseCompleteGeneration: 1,
	}
	ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/recover": "yes"}},
		PostReady:  &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/register": "yes"}},
	}
	c := newLifecycleTestClient(t, ri)
	r := newLifecycleTestReconciler(t, c)

	reverted := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "v1", UpdateRevision: "v1"}
	result, err := r.prepareLifecycleOperation(ctx, ri, reverted, roleInstancePhaseFacts{podsPresent: false}, nil)
	require.NoError(t, err)
	require.True(t, result.blocked, "a canceled update must still gate recovery with preRecover")
	require.Equal(t, constants.RoleInstanceHookStatePreRecover, roleinstancelifecycle.HookState(ri))
	require.Equal(t, "yes", ri.Labels["example.org/recover"])
}

func TestRepeatedLifecycleSnapshotsPreserveRecoveryUntilWorkloadChanges(t *testing.T) {
	instance := newReadinessTestInstance()
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRecovering
	instance.Status.LastPhaseCompleteGeneration = 1
	instance.Status.ObservedGeneration = 1
	instance.Status.CurrentRevision, instance.Status.UpdateRevision = "v1", "v1"
	instance.Generation = 3
	instance.Annotations = map[string]string{constants.RoleInstanceLifecycleSnapshotGenerationAnnotationKey: "1:3"}
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/recover": "yes"}},
		PreUpdate:  &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/update": "yes"}},
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)
	ctx := context.Background()
	status := &workloadsv1alpha2.RoleInstanceStatus{UpdateRevision: "v1"}
	for _, current := range []string{"v1", ""} {
		status.CurrentRevision = current
		facts := r.phaseFacts(instance, status, nil)
		require.Equal(t, workloadsv1alpha2.RoleInstancePhaseRecovering, nextRoleInstancePhase(instance.Status.Phase, facts))
		result, err := r.prepareLifecycleOperation(ctx, instance, status, facts, nil)
		require.NoError(t, err)
		require.True(t, result.blocked)
		require.Equal(t, constants.RoleInstanceHookStatePreRecover, roleinstancelifecycle.HookState(instance))
	}

	status.UpdateRevision = "v2"
	facts := r.phaseFacts(instance, status, nil)
	require.Equal(t, workloadsv1alpha2.RoleInstancePhaseUpdating, nextRoleInstancePhase(instance.Status.Phase, facts))
	result, err := r.prepareLifecycleOperation(ctx, instance, status, facts, nil)
	require.NoError(t, err)
	require.True(t, result.blocked)
	require.Equal(t, constants.RoleInstanceHookStatePreUpdate, roleinstancelifecycle.HookState(instance))
	require.NotContains(t, instance.Labels, "example.org/recover")
}

// When no hooks remain configured, reconciliation must remove stale protocol
// labels, the hook-state label, and the preDelete finalizer instead of
// skipping cleanup entirely.
func TestPrepareLifecycleOperationCleansStaleLifecycleState(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Labels = map[string]string{
		constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStatePreUpdate),
		"consumer.example/update":                   "blocked",
	}
	instance.Annotations = map[string]string{
		constants.RoleInstanceLifecycleHookSignalLabelKeys: "consumer.example/update",
	}
	instance.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer}
	pod := lifecycleTestPod(instance)
	pod.Labels["consumer.example/update"] = "blocked"
	c := newLifecycleTestClient(t, instance, pod)
	r := newLifecycleTestReconciler(t, c)

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
	_, err := r.prepareLifecycleOperation(ctx, instance, newStatus, roleInstancePhaseFacts{
		podsPresent: false,
	}, []*v1.Pod{pod})
	require.NoError(t, err)

	require.NoError(t, r.hookControl.SyncAfterStatus(ctx, instance, instance.Spec.Lifecycle, []*v1.Pod{pod}))
	live := requireLifecycleInstance(t, c, instance)
	require.NotContains(t, live.Labels, "consumer.example/update")
	require.Empty(t, roleinstancelifecycle.HookState(live))
	require.NotContains(t, live.Annotations, constants.RoleInstanceLifecycleHookSignalLabelKeys)
	require.NotContains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
	storedPod := &v1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), storedPod))
	require.NotContains(t, storedPod.Labels, "consumer.example/update")
}

// A controlled operation that reaches readiness with postReady configured
// enters the asynchronous hook: the state label is armed and the signal labels
// are mirrored to the workload Pod.
func TestFinishLifecycleOperationEntersPostReady(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/ready": "true"},
		},
	}
	pod := lifecycleTestPod(instance)
	c := newLifecycleTestClient(t, instance, pod)
	r := newLifecycleTestReconciler(t, c)

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{
		UpdateRevision:  "rev-1",
		CurrentRevision: "rev-1",
	}
	err := r.finishLifecycleOperation(ctx, instance, newStatus, roleInstancePhaseFacts{
		podsPresent:    true,
		readySatisfied: true,
	}, true)
	require.NoError(t, err)

	live := requireLifecycleInstance(t, c, instance)
	require.Equal(t, constants.RoleInstanceHookStatePostReady, roleinstancelifecycle.HookState(live))
	require.Equal(t, "true", live.Labels["consumer.example/ready"])
	require.NoError(t, r.hookControl.SyncAfterStatus(ctx, live, live.Spec.Lifecycle, []*v1.Pod{pod}))
	storedPod := &v1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), storedPod))
	require.Equal(t, "true", storedPod.Labels["consumer.example/ready"])
}

// An armed preUpdate must survive a stale observation of readiness.
func TestFinishLifecycleOperationDefersPostReadyBehindArmedPreUpdate(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/update": "blocked"},
		},
		PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/ready": "true"},
		},
	}
	instance.Labels = map[string]string{
		constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStatePreUpdate),
		"consumer.example/update":                   "blocked",
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{
		UpdateRevision:  "rev-1",
		CurrentRevision: "rev-1",
	}
	err := r.finishLifecycleOperation(ctx, instance, newStatus, roleInstancePhaseFacts{
		podsPresent:    true,
		readySatisfied: true,
	}, true)
	require.NoError(t, err)

	live := requireLifecycleInstance(t, c, instance)
	require.Equal(t, constants.RoleInstanceHookStatePreUpdate, roleinstancelifecycle.HookState(live))
	require.NotContains(t, live.Labels, "consumer.example/ready")
}

// Without postReady, resolving a controlled operation clears the grant state
// so a cancelled or already-applied update cannot linger forever.
func TestFinishLifecycleOperationClearsStateWithoutPostReadyHook(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/recover": "true"},
		},
	}
	instance.Labels = map[string]string{
		constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStateUpdating),
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{
		UpdateRevision:  "rev-1",
		CurrentRevision: "rev-1",
	}
	err := r.finishLifecycleOperation(ctx, instance, newStatus, roleInstancePhaseFacts{
		podsPresent:    true,
		readySatisfied: true,
	}, false)
	require.NoError(t, err)

	live := requireLifecycleInstance(t, c, instance)
	require.Empty(t, roleinstancelifecycle.HookState(live))
}

// A steady, already-ready instance with no observed operation must not enter
// postReady on every reconcile; the hook fires on transitions only.
func TestFinishLifecycleOperationSkipsSteadyReadyInstance(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/ready": "true"},
		},
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{
		UpdateRevision:  "rev-1",
		CurrentRevision: "rev-1",
	}
	err := r.finishLifecycleOperation(ctx, instance, newStatus, roleInstancePhaseFacts{
		podsPresent:    true,
		readySatisfied: true,
	}, false)
	require.NoError(t, err)

	live := requireLifecycleInstance(t, c, instance)
	require.Empty(t, roleinstancelifecycle.HookState(live))
}

// After the postReady executor removes the signal label, reconciliation
// clears the asynchronous state instead of re-arming it on every pass.
func TestSyncAfterStatusCleansReleasedSignal(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/ready": "true"},
		},
	}
	instance.Labels = map[string]string{
		constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStatePostReady),
	}
	instance.Annotations = map[string]string{
		constants.RoleInstanceLifecycleHookSignalLabelKeys: "consumer.example/ready",
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
	_, err := r.prepareLifecycleOperation(ctx, instance, newStatus, roleInstancePhaseFacts{
		podsPresent: true,
	}, nil)
	require.NoError(t, err)

	require.NoError(t, r.hookControl.SyncAfterStatus(ctx, instance, instance.Spec.Lifecycle, nil))
	live := requireLifecycleInstance(t, c, instance)
	require.Empty(t, roleinstancelifecycle.HookState(live))
	require.NotContains(t, live.Annotations, constants.RoleInstanceLifecycleHookSignalLabelKeys)
}

// A state whose owning hook was removed from the configuration is stale even
// when other hooks remain: it must be cleared before the remaining protocol
// can proceed, instead of blocking the instance forever.
func TestPrepareLifecycleOperationClearsStaleStateWhenOwningHookRemoved(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/recover": "true"},
		},
	}
	instance.Labels = map[string]string{
		constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStatePreUpdate),
		"consumer.example/update":                   "blocked",
	}
	instance.Annotations = map[string]string{
		constants.RoleInstanceLifecycleHookSignalLabelKeys: "consumer.example/update",
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
	_, err := r.prepareLifecycleOperation(ctx, instance, newStatus, roleInstancePhaseFacts{
		podsPresent: false,
	}, nil)
	require.NoError(t, err)

	live := requireLifecycleInstance(t, c, instance)
	require.NotContains(t, live.Labels, "consumer.example/update")
	require.Equal(t, constants.RoleInstanceHookStatePreRecover, roleinstancelifecycle.HookState(live))
	require.Contains(t, live.Labels, "consumer.example/recover")
}

// The controller must fail safely when admission is bypassed: an invalid
// snapshot neither executes the protocol nor counts as hook removal. Existing
// state and deletion protection stay until the snapshot is repaired or the
// hooks are validly removed.
func TestReconcileInvalidLifecyclePreservesProtection(t *testing.T) {
	const drain = "consumer.example/drain"
	for _, tc := range []struct {
		name     string
		deleting bool
		signals  map[string]string
		wantErr  string
	}{
		{"reserved key", false, map[string]string{constants.RBGPrefix + "fake-state": "Terminating"}, "reserved prefix"},
		{"invalid value during deletion", true, map[string]string{drain: strings.Repeat("x", 64)}, "invalid value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			instance := newReadinessTestInstance()
			instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
				PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: tc.signals},
			}
			instance.Labels = map[string]string{drain: "true"}
			instance.Annotations = map[string]string{constants.RoleInstanceLifecycleHookSignalLabelKeys: drain}
			instance.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer, "test.rbg.io/hold"}
			if tc.deleting {
				instance.DeletionTimestamp = ptr.To(metav1.Now())
				instance.Labels[constants.RoleInstanceLifecycleHookStateKey] = string(constants.RoleInstanceHookStatePreDelete)
			} else {
				instance.Labels[constants.RoleInstanceLifecycleHookStateKey] = string(constants.RoleInstanceHookStatePreUpdate)
			}
			pod := lifecycleTestPod(instance)
			pod.Labels[drain] = "true"
			c := newLifecycleTestClient(t, instance, pod)
			r := newLifecycleTestReconciler(t, c)
			r.scheme = c.Scheme()
			r.revisionControl = revisioncontrol.NewRevisionControl()
			r.controllerHistory = historyutil.NewHistory(c)
			r.statusUpdater = newStatusUpdater(c, c)
			r.revisionEqualityCache = lru.New(32)
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(instance)}
			for range 2 {
				_, err := r.Reconcile(ctx, req)
				live := requireLifecycleInstance(t, c, instance)
				require.Equal(t, instance.Finalizers, live.Finalizers)
				require.Equal(t, instance.Labels, live.Labels)
				require.Equal(t, instance.Annotations, live.Annotations)
				require.ErrorContains(t, err, tc.wantErr)
				member := &v1.Pod{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), member))
				require.Equal(t, "true", member.Labels[drain])
				require.Nil(t, member.DeletionTimestamp)
			}
			events := r.recorder.(*record.FakeRecorder).Events
			require.Len(t, events, 1)
			require.Contains(t, <-events, "Warning InvalidLifecycle ")
			if !tc.deleting {
				return
			}

			// Repair resumes the pending drain. Only acknowledgement releases deletion.
			live := requireLifecycleInstance(t, c, instance)
			live.Spec.Lifecycle.PreDelete.SignalLabels[drain] = "true"
			require.NoError(t, c.Update(ctx, live))
			result, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.Equal(t, lifecycleHookRequeue, result.RequeueAfter)
			live = requireLifecycleInstance(t, c, instance)
			require.Equal(t, instance.Finalizers, live.Finalizers)
			require.Equal(t, "true", live.Labels[drain])
			delete(live.Labels, drain)
			require.NoError(t, c.Update(ctx, live))
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.Equal(t, []string{"test.rbg.io/hold"}, requireLifecycleInstance(t, c, instance).Finalizers)
		})
	}
}

// A lifecycle-only generation bump is only masked when the pre-snapshot
// generation was phase-confirmed; an in-flight workload update must not be
// misclassified as recovery.
func TestLifecycleOnlyGenerationBumpRequiresConfirmedGeneration(t *testing.T) {
	confirmed := newReadinessTestInstance()
	confirmed.Generation = 2
	confirmed.Status.ObservedGeneration = 1
	confirmed.Status.LastPhaseCompleteGeneration = 1
	confirmed.Annotations = map[string]string{
		constants.RoleInstanceLifecycleSnapshotGenerationAnnotationKey: "1:2",
	}
	require.True(t, lifecycleOnlyGenerationBump(confirmed))

	inFlight := confirmed.DeepCopy()
	inFlight.Status.LastPhaseCompleteGeneration = 0
	require.False(t, lifecycleOnlyGenerationBump(inFlight))
}

// A stale phase can survive a failed status write after publishing postReady.
func TestFinishLifecycleOperationDoesNotRearmReleasedPostReadyOnStalePhase(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseUpdating
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{
			SignalLabels: map[string]string{"consumer.example/ready": "true"},
		},
	}
	instance.Labels = map[string]string{
		constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStatePostReady),
	}
	instance.Annotations = map[string]string{
		constants.RoleInstanceLifecycleHookSignalLabelKeys: "consumer.example/ready",
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)

	facts := roleInstancePhaseFacts{podsPresent: true, readySatisfied: true}
	newStatus := &workloadsv1alpha2.RoleInstanceStatus{
		UpdateRevision:  "rev-1",
		CurrentRevision: "rev-1",
	}
	// Keep the receipt until Running is persisted, even after acknowledgement.
	result, err := r.prepareLifecycleOperation(ctx, instance, newStatus, facts, nil)
	require.NoError(t, err)
	newStatus.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
	err = r.finishLifecycleOperation(ctx, instance, newStatus, facts, result.operation)
	require.NoError(t, err)

	live := requireLifecycleInstance(t, c, instance)
	require.Equal(t, constants.RoleInstanceHookStatePostReady, roleinstancelifecycle.HookState(live))
	require.NotContains(t, live.Labels, "consumer.example/ready")
	live.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
	require.NoError(t, r.hookControl.SyncAfterStatus(ctx, live, live.Spec.Lifecycle, nil))
	require.Empty(t, roleinstancelifecycle.HookState(requireLifecycleInstance(t, c, instance)))
}

func TestRecoverySurvivesLostPhaseWriteWithoutPreRecover(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Status.ObservedGeneration = 1
	instance.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/register": "yes"}},
	}
	c := newLifecycleTestClient(t, instance)
	r := newLifecycleTestReconciler(t, c)
	status := &workloadsv1alpha2.RoleInstanceStatus{CurrentRevision: "v1", UpdateRevision: "v1"}
	result, err := r.prepareLifecycleOperation(ctx, instance, status, roleInstancePhaseFacts{}, nil)
	require.NoError(t, err)
	require.False(t, result.blocked)
	// The controller recreated the Pod but crashed before persisting Recovering.
	live := requireLifecycleInstance(t, c, instance)
	r = newLifecycleTestReconciler(t, c)
	facts := roleInstancePhaseFacts{podsPresent: true, readySatisfied: true}
	result, err = r.prepareLifecycleOperation(ctx, live, status, facts, nil)
	require.NoError(t, err)
	require.NoError(t, r.finishLifecycleOperation(ctx, live, status, facts, result.operation))
	require.Equal(t, "yes", requireLifecycleInstance(t, c, instance).Labels["example.org/register"])
}

func TestPreDeleteWaitsForPodFinalizers(t *testing.T) {
	for _, drift := range []string{"before observation", "during deletion"} {
		t.Run(drift, func(t *testing.T) {
			ctx := context.Background()
			instance := newReadinessTestInstance()
			instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
				PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/drain": "yes"}},
			}
			instance.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer, "test.rbg.io/hold"}
			instance.DeletionTimestamp = ptr.To(metav1.Now())
			pod := lifecycleTestPod(instance)
			if drift == "before observation" {
				delete(pod.Labels, constants.RoleInstanceNameLabelKey)
			}
			pod.Finalizers = []string{"test.rbg.io/hold"}
			c := interceptor.NewClient(newLifecycleTestClient(t, instance, pod), interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if drift == "during deletion" {
						live := &v1.Pod{}
						require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(obj), live))
						delete(live.Labels, constants.RoleInstanceNameLabelKey)
						require.NoError(t, cl.Update(ctx, live))
					}
					return cl.Delete(ctx, obj, opts...)
				},
			})
			r := newLifecycleTestReconciler(t, c)
			for i := 0; i < 2; i++ {
				blocked, err := r.reconcileLifecycleDeletion(ctx, instance)
				require.NoError(t, err)
				require.True(t, blocked)
				instance = requireLifecycleInstance(t, c, instance)
				require.Equal(t, constants.RoleInstanceHookStatePreDelete, roleinstancelifecycle.HookState(instance))
				require.Equal(t, "yes", instance.Labels["example.org/drain"])
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
				require.Nil(t, pod.DeletionTimestamp)
			}
			delete(instance.Labels, "example.org/drain")
			require.NoError(t, c.Update(ctx, instance))
			blocked, err := r.reconcileLifecycleDeletion(ctx, instance)
			require.NoError(t, err)
			require.True(t, blocked)
			live := requireLifecycleInstance(t, c, instance)
			require.Contains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
			require.Equal(t, constants.RoleInstanceHookStateTerminating, roleinstancelifecycle.HookState(live))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			require.NotNil(t, pod.DeletionTimestamp)
			pod.Finalizers = nil
			require.NoError(t, c.Update(ctx, pod))
			blocked, err = r.reconcileLifecycleDeletion(ctx, live)
			require.NoError(t, err)
			require.False(t, blocked)
			require.NotContains(t, requireLifecycleInstance(t, c, instance).Finalizers, constants.RoleInstancePreDeleteFinalizer)
		})
	}
}

func TestRejectUnknownHookStateBeforePodWork(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		instance := newReadinessTestInstance()
		instance.Labels = map[string]string{constants.RoleInstanceLifecycleHookStateKey: "Unexpected"}
		if deleting {
			instance.DeletionTimestamp = ptr.To(metav1.Now())
			instance.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer}
		}
		c := newLifecycleTestClient(t, instance)
		r := newLifecycleTestReconciler(t, c)
		for i := 0; i < 2; i++ {
			_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(instance)})
			require.ErrorContains(t, err, "Unexpected")
		}
		require.Len(t, r.recorder.(*record.FakeRecorder).Events, 1)
		require.Equal(t, instance.Labels, requireLifecycleInstance(t, c, instance).Labels)
	}
}

func TestPreDeleteReleasesRestartBudgetRetentionAfterGrant(t *testing.T) {
	ctx := context.Background()
	instance := newReadinessTestInstance()
	instance.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/drain": "yes"}},
	}
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](0)}
	instance.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer, constants.GroupRestartBudgetCleanupFinalizer, "test.rbg.io/hold"}
	instance.DeletionTimestamp = ptr.To(metav1.Now())
	instance.Status.RestartBudgetExhausted = true
	pod := lifecycleTestPod(instance)
	pod.Finalizers = []string{constants.GroupRestartBudgetCleanupFinalizer}
	pod.Labels["example.org/old"] = "yes"
	instance.Annotations = map[string]string{constants.RoleInstanceLifecycleHookSignalLabelKeys: "example.org/old"}
	pod.DeletionTimestamp = ptr.To(metav1.Now())
	c := newLifecycleTestClient(t, instance, pod)
	r := newLifecycleTestReconciler(t, c)
	step := func() *workloadsv1alpha2.RoleInstance {
		t.Helper()
		_, err := r.reconcileDeletingInstance(ctx, requireLifecycleInstance(t, c, instance))
		require.NoError(t, err)
		return requireLifecycleInstance(t, c, instance)
	}
	live := step()
	require.Equal(t, constants.RoleInstanceHookStatePreDelete, roleinstancelifecycle.HookState(live))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.Contains(t, pod.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
	require.NotContains(t, pod.Labels, "example.org/old")
	delete(live.Labels, "example.org/drain")
	require.NoError(t, c.Update(ctx, live))
	for i := 0; i < 3; i++ {
		live = step()
	}
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), pod)))
	require.NotContains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
	require.NotContains(t, live.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
	require.True(t, live.Status.RestartBudgetExhausted)
}

func TestLifecycleFirstObservationAndInterruptedCompletion(t *testing.T) {
	for _, scenario := range []string{"initial snapshot", "corrected initial target", "mirror denied", "missing previous revision", "update completed", "late postReady", "late postReady missing member", "completed generation", "already running", "recovery completed", "lost Running write"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			ri.Spec.Components = ri.Spec.Components[:1]
			ri.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			hook := func(key string) *workloadsv1alpha2.RoleInstanceLifecycleHook {
				return &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{key: "yes"}}
			}
			ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PreUpdate: hook("example.org/update"), PreRecover: hook("example.org/recover"), PostReady: hook("example.org/register")}
			revisions := revisioncontrol.NewRevisionControl()
			rev, err := revisions.NewRevision(ri, 1, new(int32))
			require.NoError(t, err)
			rev.Namespace = ri.Namespace
			objects := []client.Object{ri, rev}
			switch scenario {
			case "initial snapshot", "corrected initial target":
				ri.Generation = 2
				if scenario == "initial snapshot" {
					ri.Annotations = map[string]string{constants.RoleInstanceLifecycleSnapshotGenerationAnnotationKey: "1:2"}
				}
			case "update completed", "late postReady", "late postReady missing member", "completed generation", "already running", "recovery completed", "missing previous revision", "mirror denied":
				ri.Generation = 2
				ri.Status.ObservedGeneration = 2
				ri.Status.CurrentRevision, ri.Status.UpdateRevision = rev.Name, rev.Name
				ri.Status.LastPhaseCompleteGeneration = 1
				ri.Status.Phase = workloadsv1alpha2.RoleInstancePhaseUpdating
				ri.Labels = map[string]string{constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStateUpdating)}
				if scenario == "late postReady" || scenario == "late postReady missing member" || scenario == "already running" || scenario == "completed generation" {
					if scenario == "completed generation" {
						ri.Status.LastPhaseCompleteGeneration = 2
					}
					if scenario == "already running" {
						ri.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
						ri.Status.LastPhaseCompleteGeneration = 2
					}
					ri.Labels = nil
					ri.Generation = 3
					ri.Annotations = map[string]string{constants.RoleInstanceLifecycleSnapshotGenerationAnnotationKey: "2:3"}
					ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PostReady: hook("example.org/register")}
				}
				if scenario == "late postReady missing member" {
					ri.Spec.Lifecycle.PreRecover = hook("example.org/recover")
				}
				if scenario == "recovery completed" {
					ri.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRecovering
					ri.Labels[constants.RoleInstanceLifecycleHookStateKey] = string(constants.RoleInstanceHookStateRecovering)
				}
				if scenario != "late postReady missing member" {
					pod := lifecycleTestPod(ri)
					pod.UID = "original"
					pod.Labels[constants.ComponentNameLabelKey] = "router"
					pod.Labels[constants.ComponentIDLabelKey] = "0"
					instanceutil.WriteRevisionHash(pod, rev.Name)
					if scenario == "missing previous revision" {
						// Only the new revision remains in the history cache. The old
						// member must survive until the pending update is authorized.
						ri.Spec.UpdatePolicy = nil
						ri.Status.CurrentRevision = "old"
						instanceutil.WriteRevisionHash(pod, "old")
						ri.Labels = map[string]string{constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStatePreUpdate), "example.org/update": "yes"}
						ri.Annotations = map[string]string{constants.RoleInstanceLifecycleHookSignalLabelKeys: "example.org/update"}
					}
					pod.Status.Conditions = append(pod.Status.Conditions, v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
					objects = append(objects, pod)
				}
			case "lost Running write":
				// postReady reached the RI, but its Pod disappeared before
				// signal mirroring and the Running status write could finish.
				ri.Status.ObservedGeneration = 1
				ri.Status.CurrentRevision, ri.Status.UpdateRevision = rev.Name, rev.Name
				ri.Status.Phase = workloadsv1alpha2.RoleInstancePhaseCreating
				ri.Labels = map[string]string{constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStatePostReady), "example.org/register": "yes"}
				ri.Annotations = map[string]string{constants.RoleInstanceLifecycleHookSignalLabelKeys: "example.org/register"}
			}
			c := newLifecycleTestClient(t, objects...)
			denied := 0
			if scenario == "mirror denied" {
				c = interceptor.NewClient(c, interceptor.Funcs{Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*v1.Pod); ok && denied < 2 {
						denied++
						return apierrors.NewForbidden(v1.Resource("pods"), obj.GetName(), nil)
					}
					return cl.Patch(ctx, obj, patch, opts...)
				}})
			}
			r := newLifecycleTestReconciler(t, c)
			r.scheme = c.Scheme()
			defer r.syncControl.ClearRestarting(ri)
			r.revisionControl = revisions
			r.controllerHistory = historyutil.NewHistory(c)
			r.statusUpdater = newStatusUpdater(c, c)
			r.revisionEqualityCache = lru.New(32)
			step := func() *workloadsv1alpha2.RoleInstance {
				t.Helper()
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ri)})
				require.NoError(t, err)

				return requireLifecycleInstance(t, c, ri)
			}
			if scenario == "mirror denied" {
				for i := 0; i < 2; i++ {
					result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ri)})
					require.NoError(t, err, "a mirror-only failure schedules a retry deadline instead of an error")
					require.Equal(t, lifecycleHookRequeue, result.RequeueAfter)
					live := requireLifecycleInstance(t, c, ri)
					require.Equal(t, workloadsv1alpha2.RoleInstancePhaseRunning, live.Status.Phase)
					assertReadinessTestConditions(t, &live.Status, v1.ConditionTrue)
					require.Equal(t, "yes", live.Labels["example.org/register"])
				}
				step()
				pod := lifecycleTestPod(ri)
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
				require.Equal(t, "yes", pod.Labels["example.org/register"])
				return
			}
			live := step()
			switch scenario {
			case "initial snapshot", "corrected initial target":
				require.Equal(t, workloadsv1alpha2.RoleInstancePhaseCreating, live.Status.Phase)
				require.Empty(t, roleinstancelifecycle.HookState(step()))
			case "already running", "completed generation":
				require.NotContains(t, live.Labels, "example.org/register")
				require.NotContains(t, step().Labels, "example.org/register")
			case "update completed", "late postReady", "recovery completed":
				require.Equal(t, "yes", live.Labels["example.org/register"])
				require.Equal(t, workloadsv1alpha2.RoleInstancePhaseRunning, live.Status.Phase)
				delete(live.Labels, "example.org/register")
				require.NoError(t, c.Update(ctx, live))
				require.NotContains(t, step().Labels, "example.org/register")
				require.NotContains(t, step().Labels, "example.org/register")
			case "late postReady missing member":
				// The update started without hooks. Its missing member belongs to
				// that update: no preRecover barrier, and the member is recreated.
				require.NotContains(t, live.Labels, "example.org/recover")
				require.NotEqual(t, constants.RoleInstanceHookStatePreRecover, roleinstancelifecycle.HookState(live))
				require.Equal(t, workloadsv1alpha2.RoleInstancePhaseUpdating, live.Status.Phase)
				var pods v1.PodList
				require.NoError(t, c.List(ctx, &pods))
				require.Len(t, pods.Items, 1)
				// Once the recreated member is ready, the late-enabled postReady fires.
				recreated := pods.Items[0].DeepCopy()
				recreated.Status.Phase = v1.PodRunning
				recreated.Status.Conditions = append(recreated.Status.Conditions,
					v1.PodCondition{Type: v1.ContainersReady, Status: v1.ConditionTrue})
				require.NoError(t, c.Status().Update(ctx, recreated))
				live = step()
				require.Equal(t, "yes", live.Labels["example.org/register"])
				require.Equal(t, workloadsv1alpha2.RoleInstancePhaseRunning, live.Status.Phase)
			case "missing previous revision":
				key := client.ObjectKeyFromObject(lifecycleTestPod(ri))
				for i := 0; i < 2; i++ {
					var pod v1.Pod
					require.NoError(t, c.Get(ctx, key, &pod))
					require.Nil(t, pod.DeletionTimestamp)
					require.Equal(t, "old", live.Status.CurrentRevision)
					require.Equal(t, "yes", live.Labels["example.org/update"])
					live = step()
				}
				delete(live.Labels, "example.org/update")
				require.NoError(t, c.Update(ctx, live))
				step()
				require.True(t, apierrors.IsNotFound(c.Get(ctx, key, &v1.Pod{})))
			case "lost Running write":
				require.Equal(t, "yes", live.Labels["example.org/recover"])
				require.Equal(t, workloadsv1alpha2.RoleInstancePhaseRecovering, live.Status.Phase)
				require.NotContains(t, live.Labels, "example.org/register")
				require.Equal(t, "yes", step().Labels["example.org/recover"])
				var pods v1.PodList
				require.NoError(t, c.List(ctx, &pods))
				require.Empty(t, pods.Items)
			}
		})
	}
}

func TestRepairPartiallyAcknowledgedMirror(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	hook := &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/a": "yes", "example.org/b": "yes"}}
	ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PreUpdate: hook}
	ri.Spec.Lifecycle.PreDelete = &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/delete": "yes"}}
	pod := lifecycleTestPod(ri)
	c := newLifecycleTestClient(t, ri, pod)
	ri = requireLifecycleInstance(t, c, ri)
	control := roleinstancelifecycle.NewHookControl(c)
	pods := []*v1.Pod{pod}
	require.NoError(t, control.PublishHook(ctx, ri, constants.RoleInstanceHookStatePreUpdate, hook))
	require.NoError(t, control.SyncRuntimeLabels(ctx, ri, ri.Spec.Lifecycle, pods))
	delete(ri.Labels, "example.org/a")
	require.NoError(t, c.Update(ctx, ri))
	require.NoError(t, control.SyncRuntimeLabels(ctx, ri, ri.Spec.Lifecycle, pods))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.NotContains(t, pod.Labels, "example.org/a")
	pod.Labels["example.org/a"] = "yes"
	require.NoError(t, c.Update(ctx, pod))
	require.NoError(t, control.SyncRuntimeLabels(ctx, ri, ri.Spec.Lifecycle, pods))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.NotContains(t, pod.Labels, "example.org/a")
	require.Equal(t, "yes", pod.Labels["example.org/b"])
	pod.Labels["example.org/a"] = "yes"
	require.NoError(t, c.Update(ctx, pod))
	require.NoError(t, control.PublishHook(ctx, ri, constants.RoleInstanceHookStatePreDelete, ri.Spec.Lifecycle.PreDelete))
	require.NoError(t, control.SyncRuntimeLabels(ctx, ri, ri.Spec.Lifecycle, pods))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.NotContains(t, pod.Labels, "example.org/a")
	require.NotContains(t, pod.Labels, "example.org/b")
	require.Equal(t, "yes", pod.Labels["example.org/delete"])
}

func TestPendingSignalsRetireOnReconfiguration(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	hook := &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/a": "yes", "example.org/b": "yes", "example.org/c": "yes"}}
	ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PreUpdate: hook}
	pod := lifecycleTestPod(ri)
	c := newLifecycleTestClient(t, ri, pod)
	ri = requireLifecycleInstance(t, c, ri)
	control := roleinstancelifecycle.NewHookControl(c)
	pods := []*v1.Pod{pod}
	require.NoError(t, control.PublishHook(ctx, ri, constants.RoleInstanceHookStatePreUpdate, hook))
	require.NoError(t, control.SyncRuntimeLabels(ctx, ri, ri.Spec.Lifecycle, pods))
	ri.Spec.Lifecycle.PreUpdate.SignalLabels["example.org/a"] = "new"
	delete(ri.Spec.Lifecycle.PreUpdate.SignalLabels, "example.org/c")
	ri.Spec.Lifecycle.PreDelete = &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/c": "yes"}}
	require.NoError(t, c.Update(ctx, ri))
	require.NoError(t, control.SyncRuntimeLabels(ctx, ri, ri.Spec.Lifecycle, pods))
	for _, key := range []string{"example.org/a", "example.org/c"} {
		require.NotContains(t, ri.Labels, key)
		require.NotContains(t, pod.Labels, key)
	}
	require.Equal(t, "yes", pod.Labels["example.org/b"])
	require.False(t, roleinstancelifecycle.HookReleased(ri, ri.Spec.Lifecycle.PreUpdate))
}

func TestRecoveryCanSupersedeFailedPostReadyMirror(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled", "other hook only", "preRecover"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			ri.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
			ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PostReady: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/ready": "yes"}}}
			pod := lifecycleTestPod(ri)
			pod.Labels["example.org/ready"] = "yes"
			denied := true
			c := interceptor.NewClient(newLifecycleTestClient(t, ri, pod), interceptor.Funcs{Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*v1.Pod); ok && denied {
					return apierrors.NewForbidden(v1.Resource("pods"), obj.GetName(), nil)
				}
				return cl.Patch(ctx, obj, patch, opts...)
			}})
			r := newLifecycleTestReconciler(t, c)
			ri = requireLifecycleInstance(t, c, ri)
			require.NoError(t, r.hookControl.PublishHook(ctx, ri, constants.RoleInstanceHookStatePostReady, ri.Spec.Lifecycle.PostReady))
			want := constants.RoleInstanceHookStateRecovering
			switch mode {
			case "disabled":
				ri.Spec.Lifecycle = nil
				want = ""
			case "preRecover":
				ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PreRecover: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/recover": "yes"}}}
			case "other hook only":
				ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/update": "yes"}}}
			}
			require.NoError(t, c.Update(ctx, ri))
			pods := []*v1.Pod{pod}
			for i := 0; i < 2; i++ {
				result, err := r.prepareLifecycleOperation(ctx, ri, ri.Status.DeepCopy(), roleInstancePhaseFacts{podsPresent: false}, pods)
				require.NoError(t, err)
				if mode == "preRecover" && i == 0 {
					require.True(t, result.blocked)
					require.Equal(t, constants.RoleInstanceHookStatePreRecover, roleinstancelifecycle.HookState(ri))
					require.Equal(t, "yes", ri.Labels["example.org/recover"])
					require.True(t, apierrors.IsForbidden(r.hookControl.SyncAfterStatus(ctx, ri, ri.Spec.Lifecycle, pods)))
					delete(ri.Labels, "example.org/recover")
					require.NoError(t, c.Update(ctx, ri))
					continue
				}
				require.False(t, result.blocked)
				require.Equal(t, want, roleinstancelifecycle.HookState(ri))
				require.True(t, apierrors.IsForbidden(r.hookControl.SyncAfterStatus(ctx, ri, ri.Spec.Lifecycle, pods)))
				ri = requireLifecycleInstance(t, c, ri)
				require.NotEmpty(t, ri.Annotations[constants.RoleInstanceLifecycleHookSignalLabelKeys])
			}
			denied = false
			require.NoError(t, r.hookControl.SyncAfterStatus(ctx, ri, ri.Spec.Lifecycle, pods))
			require.NotContains(t, pod.Labels, "example.org/ready")
			require.NotContains(t, ri.Annotations, constants.RoleInstanceLifecycleHookSignalLabelKeys)
		})
	}
}

func TestLifecyclePodFailureIsolation(t *testing.T) {
	for _, operation := range []string{"mirror", "delete"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
				PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/drain": "yes"}},
			}
			ri.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer, "test.rbg.io/hold"}
			ri.DeletionTimestamp = ptr.To(metav1.Now())
			if operation == "delete" {
				ri.Labels = map[string]string{constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStateTerminating)}
			}
			a, b := lifecycleTestPod(ri), lifecycleTestPod(ri)
			b.Name += "-second"
			a.UID, b.UID = "first", "second"
			attempts := 0
			rejectFirst := func(obj client.Object) error {
				attempts++
				if attempts == 1 {
					return apierrors.NewForbidden(v1.Resource("pods"), obj.GetName(), nil)
				}
				return nil
			}
			c := interceptor.NewClient(newLifecycleTestClient(t, ri, a, b), interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*v1.Pod); ok {
						if err := rejectFirst(obj); err != nil {
							return err
						}
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if err := rejectFirst(obj); err != nil {
						return err
					}
					return cl.Delete(ctx, obj, opts...)
				},
			})
			r := newLifecycleTestReconciler(t, c)
			ri = requireLifecycleInstance(t, c, ri)
			blocked, err := r.reconcileLifecycleDeletion(ctx, ri)
			require.Error(t, err)
			require.True(t, blocked)
			require.Equal(t, 2, attempts)
			live := requireLifecycleInstance(t, c, ri)
			require.Contains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
			var pods v1.PodList
			require.NoError(t, c.List(ctx, &pods))
			if operation == "mirror" {
				require.Equal(t, workloadsv1alpha2.RoleInstancePhaseTerminating, live.Status.Phase)
				require.NotEmpty(t, live.Annotations[constants.RoleInstanceLifecycleHookSignalLabelKeys])
				require.Len(t, pods.Items, 2)
				require.NotEqual(t, pods.Items[0].Labels["example.org/drain"], pods.Items[1].Labels["example.org/drain"])
			} else {
				require.Len(t, pods.Items, 1)
			}
			blocked, err = r.reconcileLifecycleDeletion(ctx, live)
			require.NoError(t, err)
			require.Equal(t, operation == "mirror", blocked)
			require.NoError(t, c.List(ctx, &pods))
			if operation == "mirror" {
				require.Len(t, pods.Items, 2)
				for _, pod := range pods.Items {
					require.Equal(t, "yes", pod.Labels["example.org/drain"])
				}
			} else {
				require.Empty(t, pods.Items)
			}
		})
	}
}

func TestGrantedDeleteDoesNotDependOnPodPatch(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/drain": "yes"}}}
	ri.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer, "test.rbg.io/hold"}
	ri.DeletionTimestamp = ptr.To(metav1.Now())
	pod := lifecycleTestPod(ri)
	c := interceptor.NewClient(newLifecycleTestClient(t, ri, pod), interceptor.Funcs{Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if _, ok := obj.(*v1.Pod); ok {
			return apierrors.NewForbidden(v1.Resource("pods"), obj.GetName(), nil)
		}
		return cl.Patch(ctx, obj, patch, opts...)
	}})
	r := newLifecycleTestReconciler(t, c)
	blocked, err := r.reconcileLifecycleDeletion(ctx, requireLifecycleInstance(t, c, ri))
	require.Error(t, err)
	require.True(t, blocked)
	ri = requireLifecycleInstance(t, c, ri)
	require.Equal(t, "yes", ri.Labels["example.org/drain"])
	delete(ri.Labels, "example.org/drain")
	require.NoError(t, c.Update(ctx, ri))
	blocked, err = r.reconcileLifecycleDeletion(ctx, ri)
	require.NoError(t, err)
	require.False(t, blocked)
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), pod)))
	live := requireLifecycleInstance(t, c, ri)
	require.NotContains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
	require.NotContains(t, live.Annotations, constants.RoleInstanceLifecycleHookSignalLabelKeys)
}

func TestStaleTerminatingRetryPreservesReplacement(t *testing.T) {
	replacement := newReadinessTestInstance()
	replacement.ResourceVersion = "20"
	replacement.UID = "new"
	replacement.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/drain": "yes"}},
	}
	replacement.Status.Phase = workloadsv1alpha2.RoleInstancePhaseCreating
	replacement.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer}
	c := newLifecycleTestClient(t, replacement)
	r := newLifecycleTestReconciler(t, c)

	// The API has replaced the RI while the cache still holds the old grant
	// and its Terminating status write has not succeeded.
	stale := replacement.DeepCopy()
	stale.UID = "old"
	stale.Status.Phase = workloadsv1alpha2.RoleInstancePhaseRunning
	stale.ResourceVersion = "10"
	stale.DeletionTimestamp = ptr.To(metav1.Now())
	stale.Labels = map[string]string{constants.RoleInstanceLifecycleHookStateKey: string(constants.RoleInstanceHookStateTerminating)}
	_, err := r.reconcileLifecycleDeletion(context.Background(), stale)
	live := requireLifecycleInstance(t, c, replacement)
	require.Equal(t, workloadsv1alpha2.RoleInstancePhaseCreating, live.Status.Phase)
	require.Contains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
	require.True(t, apierrors.IsConflict(err), "%v", err)
}

func TestDeletingInstanceCleanup(t *testing.T) {
	for _, scenario := range []string{"label drift", "delete denied", "grant conflict", "hook disabled", "budget retry"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			ri := newReadinessTestInstance()
			ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"example.org/drain": "yes"}}}
			ri.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer, "test.rbg.io/hold"}
			ri.DeletionTimestamp = ptr.To(metav1.Now())
			peer := lifecycleTestPod(ri)
			peer.UID = "peer"
			if scenario != "hook disabled" {
				ri.Status.RestartBudgetExhausted = true
				ri.Finalizers = append(ri.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
				peer.Finalizers = []string{constants.GroupRestartBudgetCleanupFinalizer}
			}
			if scenario == "label drift" || scenario == "budget retry" {
				delete(peer.Labels, constants.RoleInstanceNameLabelKey)
				peer.DeletionTimestamp = ptr.To(metav1.Now())
			}
			objects := []client.Object{ri, peer}
			if scenario == "delete denied" {
				other := peer.DeepCopy()
				other.Name += "-blocked"
				other.UID = "blocked"
				objects = append(objects, other)
			}
			inject := false
			c := interceptor.NewClient(newLifecycleTestClient(t, objects...), interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if inject && obj.GetUID() == "blocked" {
						return apierrors.NewForbidden(v1.Resource("pods"), obj.GetName(), nil)
					}
					return cl.Delete(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if inject {
						switch target := obj.(type) {
						case *v1.Pod:
							if scenario == "hook disabled" || (scenario == "budget retry" && len(target.Finalizers) == 0) {
								return apierrors.NewForbidden(v1.Resource("pods"), target.Name, nil)
							}
						case *workloadsv1alpha2.RoleInstance:
							if scenario == "grant conflict" && roleinstancelifecycle.HookState(target) == constants.RoleInstanceHookStateTerminating {
								return apierrors.NewConflict(v1.Resource("roleinstances"), target.Name, nil)
							}
						}
					}
					return cl.Patch(ctx, obj, patch, opts...)
				}})
			r := newLifecycleTestReconciler(t, c)
			var result reconcile.Result
			step := func() error {
				var err error
				result, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ri)})
				return err
			}
			require.NoError(t, step())
			live := requireLifecycleInstance(t, c, ri)
			require.Equal(t, "yes", live.Labels["example.org/drain"])
			if scenario == "hook disabled" || scenario == "budget retry" {
				live.Spec.Lifecycle = nil
			} else {
				delete(live.Labels, "example.org/drain")
			}
			require.NoError(t, c.Update(ctx, live))
			inject = true
			for i := 0; i < 2; i++ {
				err := step()
				live = requireLifecycleInstance(t, c, ri)
				var pod v1.Pod
				readErr := c.Get(ctx, client.ObjectKeyFromObject(peer), &pod)
				switch scenario {
				case "grant conflict":
					require.True(t, apierrors.IsConflict(err))
					require.Equal(t, constants.RoleInstanceHookStatePreDelete, roleinstancelifecycle.HookState(live))
					require.NoError(t, readErr)
					require.Nil(t, pod.DeletionTimestamp)
					require.Contains(t, pod.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
					require.Contains(t, live.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
				case "delete denied":
					require.ErrorContains(t, err, "forbidden")
					require.Contains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
					require.True(t, apierrors.IsNotFound(readErr), "the writable peer must finish deletion")
				case "label drift":
					require.NoError(t, err)
					require.True(t, apierrors.IsNotFound(readErr), "retention must be released despite a missing label")
				case "budget retry":
					require.ErrorContains(t, err, "forbidden")
					require.NotContains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
					require.Contains(t, live.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
					require.NoError(t, readErr)
					require.Contains(t, pod.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
					// Re-enabling preDelete on the deleting RI cannot restore the
					// reserved finalizer. The owner-indexed drifted member must still
					// hold the RI's last budget finalizer until the Pod can be released.
					if live.Spec.Lifecycle == nil {
						live.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
							PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{
								SignalLabels: map[string]string{"example.org/drain": "yes"},
							},
						}
						require.NoError(t, c.Update(ctx, live))
					}
					err = step()
					live = requireLifecycleInstance(t, c, ri)
					require.ErrorContains(t, err, "forbidden")
					require.Contains(t, live.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(peer), &v1.Pod{}))
				case "hook disabled":
					require.NoError(t, err)
					require.Equal(t, lifecycleHookRequeue, result.RequeueAfter)
					require.Empty(t, roleinstancelifecycle.HookState(live))
					require.NotContains(t, live.Labels, "example.org/drain")
					require.NotContains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
					require.NoError(t, readErr)
					require.Equal(t, "yes", pod.Labels["example.org/drain"])
				}
			}
			inject = false
			require.NoError(t, step())
			require.NoError(t, step())
			require.Zero(t, result.RequeueAfter)
			live = requireLifecycleInstance(t, c, ri)
			require.NotContains(t, live.Finalizers, constants.RoleInstancePreDeleteFinalizer)
			require.NotContains(t, live.Finalizers, constants.GroupRestartBudgetCleanupFinalizer)
			require.NotContains(t, live.Annotations, constants.RoleInstanceLifecycleHookSignalLabelKeys)
			if scenario == "budget retry" {
				require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(peer), &v1.Pod{})))
			}
		})
	}
}

func TestSyncConfiguredSignalsWithoutRecord(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	hook := func(key string) *workloadsv1alpha2.RoleInstanceLifecycleHook {
		return &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{key: "yes"}}
	}
	ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreUpdate: hook("drain"), PreRecover: hook("recover"), PostReady: hook("ready"), PreDelete: hook("delete"),
	}
	ri.Labels = map[string]string{"ready": "", "recover": "current"}
	pod := lifecycleTestPod(ri)
	pod.Labels["recover"] = "old"
	pod.Labels["drain"] = "yes"
	pod.Labels["app"] = "keep"
	patches := 0
	c := interceptor.NewClient(newLifecycleTestClient(t, ri, pod), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	control := roleinstancelifecycle.NewHookControl(c)
	sync := func() {
		t.Helper()
		require.NoError(t, control.SyncAfterStatus(ctx, ri, ri.Spec.Lifecycle, []*v1.Pod{pod}))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	}
	sync()
	require.NotContains(t, pod.Labels, "drain")
	require.Contains(t, pod.Labels, "ready")
	require.Empty(t, pod.Labels["ready"])
	require.Equal(t, "current", pod.Labels["recover"])
	require.Equal(t, "keep", pod.Labels["app"])
	require.NotContains(t, ri.Annotations, constants.RoleInstanceLifecycleHookSignalLabelKeys)
	sync()
	require.Equal(t, 1, patches, "one batched repair and no writes once converged")

	// A later Pod event must still be repaired without any active hook.
	pod.Labels["delete"] = "yes"
	require.NoError(t, c.Update(ctx, pod))
	sync()
	require.NotContains(t, pod.Labels, "delete")
	require.Equal(t, 2, patches)
}

func TestFastPostReadyAckBeforePodWatch(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Spec.Components[0].Labels = map[string]string{"route": "normal"}
	hook := &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"route": "register"}}
	ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PostReady: hook}
	pod := lifecycleTestPod(ri)
	pod.Labels[constants.ComponentNameLabelKey] = "router"
	pod.Labels["route"] = "normal"
	stale := pod.DeepCopy()
	c := newLifecycleTestClient(t, ri, pod)
	ri = requireLifecycleInstance(t, c, ri)
	control := roleinstancelifecycle.NewHookControl(c)
	require.NoError(t, control.PublishHook(ctx, ri, constants.RoleInstanceHookStatePostReady, hook))
	require.NoError(t, control.SyncAfterStatus(ctx, ri, ri.Spec.Lifecycle, []*v1.Pod{pod}))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.Equal(t, "register", pod.Labels["route"])

	delete(ri.Labels, "route")
	require.NoError(t, c.Update(ctx, ri))
	require.NoError(t, control.SyncAfterStatus(ctx, ri, ri.Spec.Lifecycle, []*v1.Pod{stale}))
	require.Empty(t, roleinstancelifecycle.HookState(ri))
	require.NotContains(t, ri.Annotations, constants.RoleInstanceLifecycleHookSignalLabelKeys)

	// The Pod watch catches up after the signal record and hook state are gone.
	require.NoError(t, control.SyncAfterStatus(ctx, ri, ri.Spec.Lifecycle, []*v1.Pod{pod}))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.Equal(t, "normal", pod.Labels["route"])
}

func TestSyncConfiguredSignalsWithRetiredKey(t *testing.T) {
	ctx := context.Background()
	ri := newReadinessTestInstance()
	ri.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{
		PreUpdate: &workloadsv1alpha2.RoleInstanceLifecycleHook{SignalLabels: map[string]string{"new": "yes"}},
	}
	ri.Labels = map[string]string{"old": "yes", "new": "yes"}
	ri.Annotations = map[string]string{constants.RoleInstanceLifecycleHookSignalLabelKeys: "old"}
	pod := lifecycleTestPod(ri)
	pod.Labels["old"] = "yes"
	c := newLifecycleTestClient(t, ri, pod)
	ri = requireLifecycleInstance(t, c, ri)
	control := roleinstancelifecycle.NewHookControl(c)
	require.NoError(t, control.SyncRuntimeLabels(ctx, ri, ri.Spec.Lifecycle, []*v1.Pod{pod}))
	ri = requireLifecycleInstance(t, c, ri)
	require.NotContains(t, ri.Labels, "old")
	require.NotContains(t, ri.Annotations, constants.RoleInstanceLifecycleHookSignalLabelKeys)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.NotContains(t, pod.Labels, "old")
	require.Equal(t, "yes", pod.Labels["new"])

	// A spec admitted without validation must not take over a member identity label.
	ri.Spec.Lifecycle.PreUpdate.SignalLabels = map[string]string{constants.RoleInstanceNameLabelKey: "invalid"}
	require.ErrorContains(t, control.SyncRuntimeLabels(ctx, ri, ri.Spec.Lifecycle, []*v1.Pod{pod}), "reserved prefix")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	require.Equal(t, ri.Name, pod.Labels[constants.RoleInstanceNameLabelKey])
}
