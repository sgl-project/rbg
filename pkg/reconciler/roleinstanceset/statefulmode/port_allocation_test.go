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

package statefulmode

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
)

// mustNewVersionedInstance builds an instance for tests whose templates carry no
// port allocator config, so allocation cannot fail.
func mustNewVersionedInstance(t testing.TB, currentSet, updateSet *workloadsv1alpha2.RoleInstanceSet,
	currentRevision, updateRevision string, ordinal, position int) *workloadsv1alpha2.RoleInstance {
	t.Helper()
	instance, err := newVersionedInstance(currentSet, updateSet, currentRevision, updateRevision, ordinal, position)
	require.NoError(t, err)
	return instance
}

func withPortConfig(t *testing.T, set *workloadsv1alpha2.RoleInstanceSet, alloc portallocator.PortAllocation) {
	t.Helper()
	raw, err := json.Marshal(&portallocator.PortAllocatorConfig{Allocations: []portallocator.PortAllocation{alloc}})
	require.NoError(t, err)
	set.Spec.RoleInstanceTemplate.Components[0].Template.Annotations = map[string]string{
		portallocator.PortAllocatorAnnotationKey: string(raw),
	}
}

// withPodScopedPort gives the set's component a PodScoped port, which needs the
// port allocator; it is disabled in these tests, so allocation always fails.
func withPodScopedPort(t *testing.T, set *workloadsv1alpha2.RoleInstanceSet) {
	t.Helper()
	raw, err := json.Marshal(&portallocator.PortAllocatorConfig{
		Allocations: []portallocator.PortAllocation{
			{Name: "http-port", Env: "HTTP_PORT", Scope: portallocator.PodScoped},
		},
	})
	require.NoError(t, err)
	set.Spec.RoleInstanceTemplate.Components[0].Template.Annotations = map[string]string{
		portallocator.PortAllocatorAnnotationKey: string(raw),
	}
}

func TestNewVersionedInstanceReturnsPortAllocationError(t *testing.T) {
	require.False(t, portallocator.IsEnabled())
	set := newRevisionTestSet("nginx:1.0")
	withPodScopedPort(t, set)

	instance, err := newVersionedInstance(set, set, "current-rev", "update-rev", 0, 0)

	require.ErrorIs(t, err, portallocator.ErrPortAllocatorDisabled)
	require.Contains(t, err.Error(), "test-set-0")
	require.Nil(t, instance)
}

// An instance whose PodScoped ports could not be allocated must not be created:
// allocation only runs at creation, so it would never get them. The reconcile
// fails instead and the empty slot is retried.
func TestUpdateStatefulInstanceSetDoesNotCreateInstanceWithoutPorts(t *testing.T) {
	require.False(t, portallocator.IsEnabled())
	h := newRollbackTestHarness(t, "port-alloc", 2, 0, 0)
	withPodScopedPort(t, h.set)
	current, err := newRevision(h.set, 1, ptr.To[int32](0))
	require.NoError(t, err)
	h.set.Status.CurrentRevision, h.set.Status.UpdateRevision = current.Name, current.Name

	_, err = h.control.updateStatefulInstanceSet(context.Background(), h.set, current, current, 0,
		nil, []*apps.ControllerRevision{current})

	require.ErrorIs(t, err, portallocator.ErrPortAllocatorDisabled)
	require.Empty(t, h.objects.created)
}

// A RoleScoped allocation added after the set was created has no port in the
// set annotations; the reconcile must fail with that cause instead of creating
// an instance whose Pods would fail with "port not found".
func TestUpdateStatefulInstanceSetDoesNotCreateInstanceWithoutRoleScopedPort(t *testing.T) {
	h := newRollbackTestHarness(t, "role-port", 2, 0, 0)
	withPortConfig(t, h.set, portallocator.PortAllocation{Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped})
	current, err := newRevision(h.set, 1, ptr.To[int32](0))
	require.NoError(t, err)
	h.set.Status.CurrentRevision, h.set.Status.UpdateRevision = current.Name, current.Name

	_, err = h.control.updateStatefulInstanceSet(context.Background(), h.set, current, current, 0,
		nil, []*apps.ControllerRevision{current})

	require.ErrorIs(t, err, portallocator.ErrRoleScopedPortNotFound)
	require.Empty(t, h.objects.created)
}

// A terminating set creates nothing, so a failing allocation for its empty
// slots must not error every reconcile until the set is gone.
func TestUpdateStatefulInstanceSetSkipsFillForTerminatingSet(t *testing.T) {
	require.False(t, portallocator.IsEnabled())
	h := newRollbackTestHarness(t, "port-alloc-deleting", 2, 0, 0)
	withPodScopedPort(t, h.set)
	h.set.DeletionTimestamp = ptr.To(metav1.Now())
	current, err := newRevision(h.set, 1, ptr.To[int32](0))
	require.NoError(t, err)
	h.set.Status.CurrentRevision, h.set.Status.UpdateRevision = current.Name, current.Name

	_, err = h.control.updateStatefulInstanceSet(context.Background(), h.set, current, current, 0,
		nil, []*apps.ControllerRevision{current})

	require.NoError(t, err)
	require.Empty(t, h.objects.created)
}

// A failed fill stops creation only: condemned out-of-range instances need no
// ports, so they are still deleted before the allocation error is returned.
func TestUpdateStatefulInstanceSetDeletesCondemnedWhenFillFails(t *testing.T) {
	require.False(t, portallocator.IsEnabled())
	h := newRollbackTestHarness(t, "port-alloc-condemned", 2, 0, 0)
	withPodScopedPort(t, h.set)
	current, err := newRevision(h.set, 1, ptr.To[int32](0))
	require.NoError(t, err)
	h.set.Status.CurrentRevision, h.set.Status.UpdateRevision = current.Name, current.Name
	kept := buildInst(h.set.Name, 0, current.Name, true, true)
	condemned := buildInst(h.set.Name, 3, current.Name, true, true)

	_, err = h.control.updateStatefulInstanceSet(context.Background(), h.set, current, current, 0,
		[]*workloadsv1alpha2.RoleInstance{kept, condemned}, []*apps.ControllerRevision{current})

	require.ErrorIs(t, err, portallocator.ErrPortAllocatorDisabled)
	require.Empty(t, h.objects.created)
	require.Equal(t, []string{condemned.Name}, h.objects.deleted)
}

// The deletion of condemned instances under a fill error keeps OrderedReady's
// gating: healthy condemned instances are deleted highest ordinal first, and an
// unhealthy one that is not the first unhealthy instance blocks the rest.
func TestUpdateStatefulInstanceSetOrderedReadyCondemnedWhenFillFails(t *testing.T) {
	require.False(t, portallocator.IsEnabled())
	for _, tc := range []struct {
		name    string
		ready   bool
		deleted []string
	}{
		{name: "healthy condemned are deleted", ready: true, deleted: []string{"ordered-condemned-4", "ordered-condemned-3"}},
		{name: "unhealthy condemned wait", ready: false, deleted: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRollbackTestHarness(t, "ordered-condemned", 2, 0, 0)
			h.set.Spec.PodManagementPolicy = constants.OrderedReadyPodManagement
			withPodScopedPort(t, h.set)
			current, err := newRevision(h.set, 1, ptr.To[int32](0))
			require.NoError(t, err)
			h.set.Status.CurrentRevision, h.set.Status.UpdateRevision = current.Name, current.Name
			kept := buildInst(h.set.Name, 0, current.Name, true, true)
			condemned3 := buildInst(h.set.Name, 3, current.Name, tc.ready, true)
			condemned4 := buildInst(h.set.Name, 4, current.Name, tc.ready, true)

			_, err = h.control.updateStatefulInstanceSet(context.Background(), h.set, current, current, 0,
				[]*workloadsv1alpha2.RoleInstance{kept, condemned3, condemned4}, []*apps.ControllerRevision{current})

			require.ErrorIs(t, err, portallocator.ErrPortAllocatorDisabled)
			require.Empty(t, h.objects.created)
			require.Equal(t, tc.deleted, h.objects.deleted)
		})
	}
}

// A fill error only leaves the failing slot empty. Here the update revision
// declares a RoleScoped port the set never allocated, so the slot at or above
// partition fails, while the slots below partition use the port-free current
// revision and are still created. Status counts only instances that exist.
func TestUpdateStatefulInstanceSetCreatesFilledSlotsWhenFillFails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		policy  constants.PodManagementPolicyType
		created []string
	}{
		{name: "parallel creates every filled slot", policy: constants.ParallelPodManagement,
			created: []string{"partial-fill-0", "partial-fill-1"}},
		{name: "ordered ready creates the next filled slot", policy: constants.OrderedReadyPodManagement,
			created: []string{"partial-fill-0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRollbackTestHarness(t, "partial-fill", 3, 2, 0)
			h.set.Spec.PodManagementPolicy = tc.policy
			current, err := newRevision(h.set, 1, ptr.To[int32](0))
			require.NoError(t, err)
			withPortConfig(t, h.set, portallocator.PortAllocation{Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped})
			update, err := newRevision(h.set, 2, ptr.To[int32](0))
			require.NoError(t, err)
			require.NotEqual(t, current.Name, update.Name)
			h.set.Status.CurrentRevision, h.set.Status.UpdateRevision = current.Name, update.Name

			status, err := h.control.updateStatefulInstanceSet(context.Background(), h.set, current, update, 0,
				nil, []*apps.ControllerRevision{current, update})

			require.ErrorIs(t, err, portallocator.ErrRoleScopedPortNotFound)
			require.Contains(t, err.Error(), "partial-fill-2")
			require.Equal(t, tc.created, h.objects.created)
			require.Equal(t, int32(len(tc.created)), status.Replicas)
			require.Equal(t, int32(len(tc.created)), status.CurrentReplicas)
		})
	}
}

// A set-wide allocation failure fails every empty slot the same way. The error
// keeps the first failure and counts the rest instead of growing one line per
// slot, so the Progressing message and Warning event stay bounded on scale-up.
func TestUpdateStatefulInstanceSetSummarizesSetWideFillFailure(t *testing.T) {
	require.False(t, portallocator.IsEnabled())
	h := newRollbackTestHarness(t, "port-alloc-many", 50, 0, 0)
	withPodScopedPort(t, h.set)
	current, err := newRevision(h.set, 1, ptr.To[int32](0))
	require.NoError(t, err)
	h.set.Status.CurrentRevision, h.set.Status.UpdateRevision = current.Name, current.Name

	_, err = h.control.updateStatefulInstanceSet(context.Background(), h.set, current, current, 0,
		nil, []*apps.ControllerRevision{current})

	require.ErrorIs(t, err, portallocator.ErrPortAllocatorDisabled)
	require.Empty(t, h.objects.created)
	require.Equal(t, 1, strings.Count(err.Error(), portallocator.ErrPortAllocatorDisabled.Error()))
	require.Contains(t, err.Error(), "and 49 more empty slots failed port allocation")
	require.NotContains(t, err.Error(), "\n")
}

// The allocation failure reaches operators through performUpdate: the status
// write carries a Progressing condition with the cause, and a Warning event fires.
func TestPerformUpdateSurfacesPortAllocationFailure(t *testing.T) {
	require.False(t, portallocator.IsEnabled())
	h := newRollbackTestHarness(t, "port-alloc-surface", 1, 0, 0)
	withPodScopedPort(t, h.set)
	current, err := newRevision(h.set, 1, ptr.To[int32](0))
	require.NoError(t, err)
	h.set.Status.CurrentRevision, h.set.Status.UpdateRevision = current.Name, current.Name

	_, _, err = h.control.performUpdate(context.Background(), h.set, nil, []*apps.ControllerRevision{current})

	require.ErrorIs(t, err, portallocator.ErrPortAllocatorDisabled)
	require.Empty(t, h.objects.created)
	var progressing *workloadsv1alpha2.RoleInstanceSetCondition
	for i := range h.set.Status.Conditions {
		if h.set.Status.Conditions[i].Type == workloadsv1alpha2.RoleInstanceSetProgressing {
			progressing = &h.set.Status.Conditions[i]
		}
	}
	require.NotNil(t, progressing)
	require.Equal(t, corev1.ConditionTrue, progressing.Status)
	require.Contains(t, progressing.Message, portallocator.ErrPortAllocatorDisabled.Error())
	recorder := h.control.recorder.(*record.FakeRecorder)
	require.NotEmpty(t, recorder.Events)
	require.Contains(t, <-recorder.Events, corev1.EventTypeWarning)
}
