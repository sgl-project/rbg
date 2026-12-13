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

package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
)

func newPortTestSet(t *testing.T, withPodScopedPort bool) *workloadsv1alpha2.RoleInstanceSet {
	t.Helper()
	component := workloadsv1alpha2.RoleInstanceComponent{
		Name: "worker",
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx:1.0"}}},
		},
	}
	if withPodScopedPort {
		raw, err := json.Marshal(&portallocator.PortAllocatorConfig{
			Allocations: []portallocator.PortAllocation{
				{Name: "http-port", Env: "HTTP_PORT", Scope: portallocator.PodScoped},
			},
		})
		require.NoError(t, err)
		component.Template.Annotations = map[string]string{portallocator.PortAllocatorAnnotationKey: string(raw)}
	}
	return &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-set", Namespace: "default", UID: "test-set-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Components: []workloadsv1alpha2.RoleInstanceComponent{component},
				},
			},
		},
	}
}

func TestNewVersionedInstancesWithoutPortConfig(t *testing.T) {
	set := newPortTestSet(t, false)

	instances, err := New(set).NewVersionedInstances(set, set, "rev", "rev", 2, 2, []string{"a", "b"})

	require.NoError(t, err)
	require.Len(t, instances, 2)
}

// A PodScoped port allocation failure must come back to createInstances, which
// does not create the failed instance; an instance created without its ports
// never gets them. createInstances is covered in sync/scale_test.go and the
// surfaced condition and event in statelessmode/reconciler_test.go.
func TestNewVersionedInstancesReturnsPortAllocationError(t *testing.T) {
	require.False(t, portallocator.IsEnabled())
	set := newPortTestSet(t, true)

	for _, tc := range []struct {
		name                     string
		creations, currentCreats int
	}{
		{name: "current revision only", creations: 2, currentCreats: 2},
		{name: "current and update revisions", creations: 2, currentCreats: 1},
		{name: "update revision only", creations: 2, currentCreats: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instances, err := New(set).NewVersionedInstances(set, set, "current-rev", "update-rev",
				tc.creations, tc.currentCreats, []string{"a", "b"})

			require.ErrorIs(t, err, portallocator.ErrPortAllocatorDisabled)
			require.NotContains(t, err.Error(), "test-set-a")
			require.Nil(t, instances)
			// Both revisions fail in the mixed case; the message stays one line.
			require.NotContains(t, err.Error(), "\n")
		})
	}
}

// With a port-free current revision and a port-enabled update revision, the
// current-revision instance is built and the update-revision allocation is the
// one that fails: the current-revision instance is still returned for creation,
// with the update revision's error.
func TestNewVersionedInstancesKeepsCurrentRevisionOnUpdateRevisionPortAllocationError(t *testing.T) {
	require.False(t, portallocator.IsEnabled())
	currentSet := newPortTestSet(t, false)
	updateSet := newPortTestSet(t, true)

	instances, err := New(updateSet).NewVersionedInstances(currentSet, updateSet, "current-rev", "update-rev",
		2, 1, []string{"a", "b"})

	require.ErrorIs(t, err, portallocator.ErrPortAllocatorDisabled)
	require.Contains(t, err.Error(), "revision update-rev")
	require.NotContains(t, err.Error(), "current-rev")
	require.NotContains(t, err.Error(), "test-set-b")
	require.Len(t, instances, 1)
	require.Equal(t, "test-set-a", instances[0].Name)
}

// A RoleScoped allocation missing from the set annotations (declared after the
// set was created) must fail creation with that cause.
func TestNewVersionedInstancesReturnsMissingRoleScopedPortError(t *testing.T) {
	set := newPortTestSet(t, false)
	raw, err := json.Marshal(&portallocator.PortAllocatorConfig{
		Allocations: []portallocator.PortAllocation{
			{Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped},
		},
	})
	require.NoError(t, err)
	set.Spec.RoleInstanceTemplate.Components[0].Template.Annotations = map[string]string{
		portallocator.PortAllocatorAnnotationKey: string(raw),
	}

	instances, err := New(set).NewVersionedInstances(set, set, "rev", "rev", 1, 1, []string{"a"})

	require.ErrorIs(t, err, portallocator.ErrRoleScopedPortNotFound)
	require.Contains(t, err.Error(), portallocator.FormatRoleScopedPortKey("worker", "dist-port"))
	require.Nil(t, instances)
}

// When both revisions fail allocation, both errors are kept, each naming its
// revision and matching errors.Is, and the message stays on one line.
func TestNewVersionedInstancesSummarizesBothRevisionErrors(t *testing.T) {
	require.False(t, portallocator.IsEnabled())
	currentSet := newPortTestSet(t, true)
	updateSet := newPortTestSet(t, false)
	raw, err := json.Marshal(&portallocator.PortAllocatorConfig{
		Allocations: []portallocator.PortAllocation{
			{Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped},
		},
	})
	require.NoError(t, err)
	updateSet.Spec.RoleInstanceTemplate.Components[0].Template.Annotations = map[string]string{
		portallocator.PortAllocatorAnnotationKey: string(raw),
	}

	instances, err := New(updateSet).NewVersionedInstances(currentSet, updateSet, "current-rev", "update-rev",
		2, 1, []string{"a", "b"})

	require.ErrorIs(t, err, portallocator.ErrPortAllocatorDisabled)
	require.ErrorIs(t, err, portallocator.ErrRoleScopedPortNotFound)
	require.NotContains(t, err.Error(), "\n")
	require.Contains(t, err.Error(), "revision current-rev")
	require.Contains(t, err.Error(), "revision update-rev")
	require.Equal(t, 2, strings.Count(err.Error(), "failed to allocate ports"))
	require.Nil(t, instances)
}

// The mirror of the update-revision case: the current revision fails
// allocation and the port-free update revision builds. The update-revision
// instance is still returned for creation, with the current revision's error.
func TestNewVersionedInstancesKeepsUpdateRevisionOnCurrentRevisionPortAllocationError(t *testing.T) {
	currentSet := newPortTestSet(t, false)
	raw, err := json.Marshal(&portallocator.PortAllocatorConfig{
		Allocations: []portallocator.PortAllocation{
			{Name: "dist-port", Env: "DIST_PORT", Scope: portallocator.RoleScoped},
		},
	})
	require.NoError(t, err)
	currentSet.Spec.RoleInstanceTemplate.Components[0].Template.Annotations = map[string]string{
		portallocator.PortAllocatorAnnotationKey: string(raw),
	}
	updateSet := newPortTestSet(t, false)

	instances, err := New(updateSet).NewVersionedInstances(currentSet, updateSet, "current-rev", "update-rev",
		2, 1, []string{"a", "b"})

	require.ErrorIs(t, err, portallocator.ErrRoleScopedPortNotFound)
	require.Contains(t, err.Error(), "revision current-rev")
	require.NotContains(t, err.Error(), "update-rev")
	require.Len(t, instances, 1)
	require.Equal(t, "test-set-b", instances[0].Name)
}
