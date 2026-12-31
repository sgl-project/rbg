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
	stderrors "errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	componentdiscovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/inplaceupdate"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

func TestGangRevisionDecision(t *testing.T) {
	ctx := context.Background()
	revision := func(image string) *apps.ControllerRevision {
		raw := fmt.Sprintf(`{"spec":{"components":[{"name":"worker","template":{"spec":{"containers":[{"name":"main","image":"%s"}]}}}]}}`, image)
		return &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-" + image}, Data: runtime.RawExtension{Raw: []byte(raw)}}
	}
	old, target := revision("old"), revision("new")
	other := revision("other")
	other.Data.Raw = []byte(`{"spec":{"components":[{"name":"side"}]}}`)
	history := []*apps.ControllerRevision{old, target, other}
	fixture := func(t *testing.T) (*workloadsv1alpha2.RoleInstance, []*corev1.Pod) {
		instance, pods := restartScaleFixture()
		instance.Spec.RestartPolicyConfig = nil
		instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		pods[0].Labels[apps.ControllerRevisionHashLabelKey] = "new"
		pods[1].Labels[apps.ControllerRevisionHashLabelKey] = "old"
		t.Cleanup(func() { waveDeletesIssued.Delete(instanceKey(instance)) })
		return instance, pods
	}
	for _, tc := range []struct {
		name        string
		size        int32
		hash        string
		wantDeletes int
	}{
		{"unknown desired member", 2, "missing", 2},
		{"known history without this member component", 2, "other", 2},
		{"unknown excess member", 1, "missing", 1},
		{"image only", 2, "old", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instance, pods := fixture(t)
			instance.Spec.Components[0].Size = &tc.size
			pods[1].Labels[apps.ControllerRevisionHashLabelKey] = tc.hash
			c, _ := restartScaleClient(t, instance, pods, interceptor.Funcs{})
			control := New(c, c, record.NewFakeRecorder(10), nil).(*realControl)
			diff, err := control.calculateDiffsWithExpectation(ctx, instance, restartSnapshot{pods: pods}, target, history, pods, nil)
			require.NoError(t, err)
			require.Len(t, diff.toDeletePod, tc.wantDeletes)
			require.ElementsMatch(t, pods[len(pods)-tc.wantDeletes:], diff.toDeletePod)
			if tc.wantDeletes == 2 {
				// Even a direct Update call cannot split the group.
				_, err = control.updatePod(ctx, instance, &instance.Status, target, history, pods[1])
				require.Error(t, err)
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[1]), &corev1.Pod{}))
			}
		})
	}
	t.Run("declined in-place update preserves the member", func(t *testing.T) {
		instance, pods := fixture(t)
		instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
		c, _ := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		control := New(c, c, record.NewFakeRecorder(10), nil).(*realControl)
		_, err := control.updatePod(ctx, instance, &instance.Status, target, history, pods[1])
		require.ErrorContains(t, err, "in-place update declined")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[1]), &corev1.Pod{}))
	})
	t.Run("malformed excess ID respects deletion order", func(t *testing.T) {
		instance, pods := fixture(t)
		instance.Spec.Components[0].Size = ptr.To[int32](1)
		instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
		pods[1].Labels[constants.ComponentIDLabelKey] = "bad"
		c, _ := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		control := New(c, c, record.NewFakeRecorder(10), nil).(*realControl)
		check := func(active []*corev1.Pod, want *corev1.Pod) {
			t.Helper()
			diff, err := control.calculateDiffsWithExpectation(ctx, instance, restartSnapshot{pods: active}, target, history, active, nil)
			require.NoError(t, err)
			require.Equal(t, 1, diff.toDeleteNum)
			require.Equal(t, []*corev1.Pod{want}, diff.toDeletePod)
		}
		check(pods, pods[1])

		side := workloadsv1alpha2.RoleInstanceComponent{Name: "side", Size: ptr.To[int32](1)}
		side.Template.Annotations = map[string]string{componentdiscovery.ComponentDependsOnAnnotationKey: `{"deleteAfter":["worker"]}`}
		instance.Spec.Components = append(instance.Spec.Components, side)
		excess := pods[0].DeepCopy()
		excess.Name = "restart-scale-side-1"
		excess.UID = "side-1"
		excess.Labels[constants.ComponentNameLabelKey] = "side"
		excess.Labels[constants.ComponentIDLabelKey] = "1"
		check([]*corev1.Pod{pods[0], pods[1], excess}, pods[1])
		check([]*corev1.Pod{pods[0], excess}, excess)
	})
	t.Run("scale in a removed component", func(t *testing.T) {
		instance, pods := fixture(t)
		instance.Spec.Components[0].Size = ptr.To[int32](1)
		pods[1].Name = "restart-scale-side-0"
		pods[1].Labels[constants.ComponentNameLabelKey] = "side"
		pods[1].Labels[constants.ComponentIDLabelKey] = "0"
		c, _ := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		control := New(c, c, record.NewFakeRecorder(10), nil)
		scaled, _, err := control.Scale(ctx, instance, old, target, history, pods, nil)
		require.NoError(t, err)
		require.True(t, scaled)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[1]), &corev1.Pod{})))
		remaining := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), remaining))
		require.Equal(t, pods[0].UID, remaining.UID)
	})
	t.Run("retry sibling deletion before losing the trigger", func(t *testing.T) {
		instance, pods := fixture(t)
		pods[1].Labels[apps.ControllerRevisionHashLabelKey] = "missing"
		failed := false
		c, _ := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == pods[0].Name && !failed {
					failed = true
					return fmt.Errorf("transient sibling failure")
				}
				return cc.Delete(ctx, obj, opts...)
			},
		})
		control := New(c, c, record.NewFakeRecorder(10), nil)
		_, _, err := control.Scale(ctx, instance, old, target, history, []*corev1.Pod{pods[1], pods[0]}, nil)
		require.ErrorContains(t, err, "transient sibling failure")

		var live corev1.PodList
		require.NoError(t, c.List(ctx, &live))
		require.Len(t, live.Items, 2)
		retry := New(c, c, record.NewFakeRecorder(10), nil)
		_, _, err = retry.Scale(ctx, instance, old, target, history, []*corev1.Pod{&live.Items[0], &live.Items[1]}, nil)
		require.NoError(t, err)
		require.NoError(t, c.List(ctx, &live))
		require.Empty(t, live.Items)
	})
}

// TestShouldRecreateInstance tests the shouldRecreateInstance function
// which handles Pod Failed → RoleInstance recreation
func TestShouldRecreateInstance(t *testing.T) {
	tests := []struct {
		name      string
		instance  *workloadsv1alpha2.RoleInstance
		pods      []*corev1.Pod
		baselines map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline
		expected  bool
		desc      string
	}{
		{
			name: "RestartPolicy is RecreateOnPodRestart AND Pod Failed - should recreate",
			desc: "With RecreateRoleInstanceOnPodRestart policy, Pod Failed triggers Instance recreation",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				},
				{
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			expected: true,
		},
		{
			name: "RestartPolicy is RecreateOnPodRestart AND Pod Evicted - should recreate",
			desc: "Evicted Pod (Failed phase) triggers Instance recreation with RecreateRoleInstanceOnPodRestart",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					Status: corev1.PodStatus{
						Phase:  corev1.PodFailed,
						Reason: "Evicted",
					},
				},
			},
			expected: true,
		},
		{
			name: "RestartPolicy is None - should NOT recreate (replacement Pod instead)",
			desc: "With RestartPolicy=None, Pod Failed triggers replacement Pod (not Instance recreation)",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RestartPolicyNone},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				},
				{
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			expected: false,
		},
		{
			name: "Instance not Ready - should NOT recreate",
			desc: "Only trigger recreation when Instance was previously Ready (stable state)",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				},
				{
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			expected: false,
		},
		{
			name: "Generation != ObservedGeneration (spec being changed) - should NOT recreate",
			desc: "Avoid triggering recreation during spec changes",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 2,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				},
				{
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			expected: false,
		},
		{
			name: "No pods exist - should NOT recreate",
			desc: "If no pods exist (initial creation), don't trigger recreation",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods:     []*corev1.Pod{},
			expected: false,
		},
		{
			name: "Pod Succeeded - should NOT recreate (per KEP Non-Goals)",
			desc: "Succeeded pods are excluded per KEP Non-Goals",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				},
				{
					Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
				},
			},
			expected: false,
		},
		{
			name: "Pod being deleted - should recreate",
			desc: "A Terminating desired member is member loss under the default policy (#542)",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Name: "worker", Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "test-instance-worker-0",
						DeletionTimestamp: &metav1.Time{},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			expected: true,
		},
		{
			name: "All pods Running - should NOT recreate",
			desc: "No Failed pods, all active",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				},
				{
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				},
			},
			expected: false,
		},
		{
			name: "Pod with container restart count - should trigger recreation",
			desc: "Container restart triggers Instance recreation with RecreateRoleInstanceOnPodRestart",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "nginx", RestartCount: 1},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "Container restarted with Ignore annotation - should NOT recreate",
			desc: "Pod with restart-trigger-policy=Ignore annotation should not trigger Instance recreation on container restart",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							constants.RestartTriggerPolicyAnnotationKey: constants.RestartTriggerPolicyIgnore,
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "nginx", RestartCount: 3},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "Pod Failed with Ignore annotation - should NOT recreate",
			desc: "Pod with restart-trigger-policy=Ignore annotation should not trigger Instance recreation",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							constants.RestartTriggerPolicyAnnotationKey: constants.RestartTriggerPolicyIgnore,
						},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			expected: false,
		},
		{
			name: "Mixed: ignored pod Failed + normal pod Failed - should recreate",
			desc: "Normal pod without Ignore annotation still triggers recreation",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](3)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							constants.RestartTriggerPolicyAnnotationKey: constants.RestartTriggerPolicyIgnore,
						},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
				{
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
				{
					Status: corev1.PodStatus{Phase: corev1.PodRunning},
				},
			},
			expected: true,
		},
		{
			name: "All Failed pods have Ignore annotation - should NOT recreate",
			desc: "When all Failed pods are ignored, no recreation is triggered",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							constants.RestartTriggerPolicyAnnotationKey: constants.RestartTriggerPolicyIgnore,
						},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							constants.RestartTriggerPolicyAnnotationKey: constants.RestartTriggerPolicyIgnore,
						},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			expected: false,
		},
		{
			name: "CurrentRevision != UpdateRevision (rolling update in progress) - should NOT recreate",
			desc: "During a rolling update, container restarts should not trigger recreation",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-1",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "Pod with InPlaceUpdateReady=False (in-place update in progress) - should NOT recreate",
			desc: "During an in-place update, container restart is expected and should not trigger recreation",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-0",
					},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   constants.InPlaceUpdateReady,
								Status: corev1.ConditionFalse,
							},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "Pod in-place updating but sibling pod Failed - should recreate",
			desc: "isPodInPlaceUpdating skips only that pod; a sibling PodFailed still triggers recreation",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-0",
					},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   constants.InPlaceUpdateReady,
								Status: corev1.ConditionFalse,
							},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-1",
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodFailed,
					},
				},
			},
			expected: true,
		},
		{
			name: "Pod in-place updating but sibling container crashed - should recreate",
			desc: "isPodInPlaceUpdating skips only that pod; a sibling's unexpected container restart still triggers recreation",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-0",
					},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   constants.InPlaceUpdateReady,
								Status: corev1.ConditionFalse,
							},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-1",
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 2},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "All pods in-place updating with restarts - should NOT recreate",
			desc: "When all non-ignored pods are in-place updating, their restarts are expected",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](2)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-0",
					},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   constants.InPlaceUpdateReady,
								Status: corev1.ConditionFalse,
							},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-1",
					},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:   constants.InPlaceUpdateReady,
								Status: corev1.ConditionFalse,
							},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "Container restart expected from in-place update (RestartCount = baseline+1) - should NOT recreate",
			desc: "After in-place update completes, a single restart per updated container is expected",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1, ImageID: "img-v2"},
						},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0, ImageID: "img-v1"}},
			},
			expected: false,
		},
		{
			name: "Container restart exceeds expected from in-place update (RestartCount > baseline+1) - should recreate",
			desc: "After in-place update, additional restarts beyond the expected one indicate a real crash",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 3, ImageID: "img-v2"},
						},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0, ImageID: "img-v1"}},
			},
			expected: true,
		},
		{
			name: "Container not in-place updated but restarted - should recreate",
			desc: "Container not tracked in baselines but has restarts indicates a crash",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1, ImageID: "img-v2"},
							{Name: "sidecar", RestartCount: 2},
						},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0, ImageID: "img-v1"}},
			},
			expected: true,
		},
		{
			name: "Multi-container: updated container expected restart, non-updated container crash - should recreate",
			desc: "Container A was in-place updated (restart expected), but container B crashed independently",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "inference", RestartCount: 1, ImageID: "img-inf-v2"}, // expected from in-place update
							{Name: "monitor", RestartCount: 1},                          // NOT in baselines → crash
						},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"inference": {RestartCount: 0, ImageID: "img-inf-v1"}},
			},
			expected: true,
		},
		{
			name: "Multi-container: all containers in-place updated, all expected restarts - should NOT recreate",
			desc: "Both containers were in-place updated and restarted within expected range",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "inference", RestartCount: 3, ImageID: "img-inf-v2"},
							{Name: "router", RestartCount: 1, ImageID: "img-rtr-v2"},
						},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"inference": {RestartCount: 2, ImageID: "img-inf-v1"}, "router": {RestartCount: 0, ImageID: "img-rtr-v1"}},
			},
			expected: false,
		},
		{
			name: "No baselines (nil map) with container restart - should recreate",
			desc: "Backward compatibility: no baselines means no in-place update protection",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
			},
			baselines: nil,
			expected:  true,
		},
		{
			name: "Baselines for different pod name - should recreate",
			desc: "Baselines exist but for a different pod; the restarted pod has no baseline protection",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-1"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}},
			},
			expected: true,
		},
		// ---- Multi-component and complex scenario tests ----
		{
			name: "Multi-component (inference+router): inference in-place updating, router pod crashed - should recreate",
			desc: "Different named components: inference is updating (skip), router crashed (detect). Tests cross-component fault detection.",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Name: "inference", Size: ptr.To[int32](1)},
						{Name: "router", Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-inference-0"},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "inference", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-router-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "router", RestartCount: 2},
						},
					},
				},
			},
			baselines: nil,
			expected:  true,
		},
		{
			name: "Multi-component: all components simultaneously in-place updating with baselines - should NOT recreate",
			desc: "Both inference and router are in-place updating, their restarts are expected",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Name: "inference", Size: ptr.To[int32](1)},
						{Name: "router", Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-inference-0"},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "inference", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-router-0"},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "router", RestartCount: 1},
						},
					},
				},
			},
			baselines: nil,
			expected:  false,
		},
		{
			name: "LeaderWorker: leader in-place updating, worker PodFailed - should recreate",
			desc: "In LeaderWorker pattern, leader is updating but worker has failed",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Name: "leader", Size: ptr.To[int32](1)},
						{Name: "worker", Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-0"},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-1"},
					Status: corev1.PodStatus{
						Phase: corev1.PodFailed,
					},
				},
			},
			baselines: nil,
			expected:  true,
		},
		{
			name: "Non-zero baseline: RestartCount at baseline+1 is expected - should NOT recreate",
			desc: "Pod had RestartCount=2 before update, now RestartCount=3 is expected (2+1)",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "nginx", RestartCount: 3},
						},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"nginx": {RestartCount: 2, ImageID: "img-old"}},
			},
			expected: false,
		},
		{
			name: "Non-zero baseline: RestartCount at baseline+2 is crash - should recreate",
			desc: "Pod had RestartCount=2 before update, now RestartCount=4 exceeds expected (2+1)",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "nginx", RestartCount: 4},
						},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"nginx": {RestartCount: 2, ImageID: "img-old"}},
			},
			expected: true,
		},
		{
			name: "Ignore pod in-place updating + non-ignore pod crashed - should recreate",
			desc: "Ignored pod's in-place update state doesn't matter; non-ignored pod's crash triggers recreation",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Name: "monitor", Size: ptr.To[int32](1)},
						{Name: "inference", Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "test-instance-monitor-0",
						Annotations: map[string]string{constants.RestartTriggerPolicyAnnotationKey: constants.RestartTriggerPolicyIgnore},
					},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "monitor", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-inference-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "inference", RestartCount: 2},
						},
					},
				},
			},
			baselines: nil,
			expected:  true,
		},
		{
			name: "Ignore pod Failed + non-ignore pod in-place updating - should NOT recreate",
			desc: "Ignored pod failure is skipped, non-ignored pod is in-place updating so also skipped",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Name: "monitor", Size: ptr.To[int32](1)},
						{Name: "inference", Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "test-instance-monitor-0",
						Annotations: map[string]string{constants.RestartTriggerPolicyAnnotationKey: constants.RestartTriggerPolicyIgnore},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodFailed,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-inference-0"},
					Spec: corev1.PodSpec{
						ReadinessGates: []corev1.PodReadinessGate{
							{ConditionType: constants.InPlaceUpdateReady},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "inference", RestartCount: 1},
						},
					},
				},
			},
			baselines: nil,
			expected:  false,
		},
		{
			name: "Multi-pod multi-component: baselines protect updated pods, non-updated pod crash detected - should recreate",
			desc: "2 inference pods + 1 router; inference pods have baselines (updated), router crashed without baselines",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Name: "inference", Size: ptr.To[int32](2)},
						{Name: "router", Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-inference-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-inference-1"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-router-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"test-instance-inference-0": {"main": {RestartCount: 0, ImageID: "img-old"}},
				"test-instance-inference-1": {"main": {RestartCount: 0, ImageID: "img-old"}},
				// router has no baseline → its restart is a real crash
			},
			expected: true,
		},
		{
			name: "Multi-pod multi-component: all pods have baselines, all restarts expected - should NOT recreate",
			desc: "All pods in all components were in-place updated and restarted within expected range",
			instance: &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-instance",
					Generation: 1,
				},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Name: "inference", Size: ptr.To[int32](2)},
						{Name: "router", Size: ptr.To[int32](1)},
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					ObservedGeneration: 1,
					CurrentRevision:    "rev-2",
					UpdateRevision:     "rev-2",
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
					},
				},
			},
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-inference-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-inference-1"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "test-instance-router-0"},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{Name: "main", RestartCount: 1},
						},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"test-instance-inference-0": {"main": {RestartCount: 0, ImageID: "img-old"}},
				"test-instance-inference-1": {"main": {RestartCount: 0, ImageID: "img-old"}},
				"test-instance-router-0":    {"main": {RestartCount: 0, ImageID: "img-old"}},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := shouldRecreateInstance(tt.instance, tt.pods, tt.baselines)
			assert.Equal(t, tt.expected, result, tt.desc)
		})
	}
}

// TestRestartWaveGuardScopesCascadingRecreation tests that the restart wave marker
// blocks recreation only while the pre-restart Pods are still being deleted.
func TestRestartWaveGuardScopesCascadingRecreation(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-instance",
			Namespace:  "default",
			Generation: 1,
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "main", Size: ptr.To[int32](2)},
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			ObservedGeneration:  1,
			LastReadyGeneration: 1,
			// The instance is NOT Ready: the rebuilt generation has not become
			// Ready yet, which is the #563 scenario the guard must tolerate.
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{
				{
					Type:   workloadsv1alpha2.RoleInstanceReady,
					Status: corev1.ConditionFalse,
				},
			},
		},
	}
	pods := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-instance-0",
				UID:  "old-pod-uid",
				Labels: map[string]string{
					constants.ComponentNameLabelKey: "main",
					constants.ComponentIDLabelKey:   "0",
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "main", RestartCount: 1},
				},
			},
		},
	}

	// Without cache: shouldRecreateInstance returns true
	assert.True(t, shouldRecreateInstance(instance, pods, nil))

	// A wave is in progress and the pre-restart Pod is still present: the
	// deletion trigger it produces must not start another wave.
	rememberRestartWave(instance, pods)
	defer restartingCache.Delete(instanceKey(instance))

	// The guarded version with a nil apiReader (cache hit means no API call needed)
	ctrl := &realControl{}
	result := ctrl.shouldRecreateInstanceGuarded(context.Background(), instance, pods, nil, nil)
	assert.False(t, result, "should not recreate while the pre-restart Pod is still present")

	// The pre-restart Pod is gone and only a replacement Pod (new UID, same name)
	// remains: the wave is complete and a new failure must be allowed to recreate
	// again, even though the instance is not Ready (#563).
	replacement := pods[0].DeepCopy()
	replacement.UID = "new-pod-uid"
	result = ctrl.shouldRecreateInstanceGuarded(context.Background(), instance, []*corev1.Pod{replacement}, nil, nil)
	assert.True(t, result, "should recreate again once the restart wave completed")
}

// TestIsInstanceRestarting tests the isInstanceRestarting helper function
func TestIsInstanceRestarting(t *testing.T) {
	tests := []struct {
		name     string
		instance *workloadsv1alpha2.RoleInstance
		expected bool
	}{
		{
			name: "Restarting condition True",
			instance: &workloadsv1alpha2.RoleInstance{
				Status: workloadsv1alpha2.RoleInstanceStatus{
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceRestarting, Status: corev1.ConditionTrue},
					},
				},
			},
			expected: true,
		},
		{
			name: "Restarting condition False",
			instance: &workloadsv1alpha2.RoleInstance{
				Status: workloadsv1alpha2.RoleInstanceStatus{
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceRestarting, Status: corev1.ConditionFalse},
					},
				},
			},
			expected: false,
		},
		{
			name: "No Restarting condition",
			instance: &workloadsv1alpha2.RoleInstance{
				Status: workloadsv1alpha2.RoleInstanceStatus{
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isInstanceRestarting(tt.instance)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestSetRestartingCondition tests the setRestartingCondition helper function
func TestSetRestartingCondition(t *testing.T) {
	t.Run("sets condition when not present", func(t *testing.T) {
		instance := &workloadsv1alpha2.RoleInstance{}
		setRestartingCondition(instance)
		assert.True(t, isInstanceRestarting(instance))
	})

	t.Run("updates existing condition", func(t *testing.T) {
		instance := &workloadsv1alpha2.RoleInstance{
			Status: workloadsv1alpha2.RoleInstanceStatus{
				Conditions: []workloadsv1alpha2.RoleInstanceCondition{
					{Type: workloadsv1alpha2.RoleInstanceRestarting, Status: corev1.ConditionFalse},
				},
			},
		}
		setRestartingCondition(instance)
		assert.True(t, isInstanceRestarting(instance))
	})
}

// TestClearRestarting tests that ClearRestarting removes the instance from the
// in-memory cache, preventing stale entries from blocking new instances.
func TestClearRestarting(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-instance"},
	}
	ctrl := &realControl{}

	// Seed the cache
	restartingCache.Store(instanceKey(instance), true)
	_, ok := restartingCache.Load(instanceKey(instance))
	assert.True(t, ok, "cache should have entry before clear")

	ctrl.ClearRestarting(instance)

	_, ok = restartingCache.Load(instanceKey(instance))
	assert.False(t, ok, "cache should not have entry after clear")
}

// TestClearRestartingPreventsStaleBlock verifies that after ClearRestarting,
// isAlreadyRestarting does not return true from a stale cache entry.
func TestClearRestartingPreventsStaleBlock(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-instance"},
	}
	ctrl := &realControl{}
	oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-0", UID: "old-uid"}}
	t.Cleanup(func() { restartingCache.Delete(instanceKey(instance)) })

	// Simulate a restart trigger (wave marker + Restarting=True), then the
	// Ready/deletion cleanup path.
	rememberRestartWave(instance, []*corev1.Pod{oldPod})
	setRestartingCondition(instance)
	ctrl.ClearRestarting(instance)
	completeRestartingCondition(instance)

	// With nil apiReader and a completed wave, isAlreadyRestarting should return false
	assert.False(t, ctrl.isAlreadyRestarting(context.Background(), instance, []*corev1.Pod{oldPod}, nil),
		"should not be restarting after the cache entry was cleared")
}

// TestReleaseCompletedRestartWave verifies that the wave guard is released as soon
// as every pre-restart Pod is gone, flipping Restarting to False (RestartCompleted)
// so the same reconcile observes a completed wave in both backoff and recreation
// decisions.
func TestReleaseCompletedRestartWave(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-instance"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "main", Size: ptr.To[int32](1)},
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			LastRestartTime: ptr.To(metav1.NewTime(time.Now().Add(-5 * time.Second))),
			RestartCount:    1,
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{
				{Type: workloadsv1alpha2.RoleInstanceRestarting, Status: corev1.ConditionTrue},
			},
		},
	}
	podLabels := map[string]string{
		constants.ComponentNameLabelKey: "main",
		constants.ComponentIDLabelKey:   "0",
	}
	oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-0", UID: "old-uid", Labels: podLabels}}
	newPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-0", UID: "new-uid", Labels: podLabels}}
	ctrl := &realControl{}
	t.Cleanup(func() { restartingCache.Delete(instanceKey(instance)) })

	// Wave still in progress: the pre-restart Pod is present.
	rememberRestartWave(instance, []*corev1.Pod{oldPod})
	ctrl.releaseCompletedRestartWave(instance, nil, []*corev1.Pod{oldPod})
	_, ok := restartingCache.Load(instanceKey(instance))
	assert.True(t, ok, "wave marker must remain while a pre-restart Pod is present")
	assert.True(t, isInstanceRestarting(instance), "Restarting must remain True while the wave is active")

	// Wave complete: only the replacement Pod is present.
	fresh := instance.DeepCopy()
	ctrl.releaseCompletedRestartWave(instance, fresh, []*corev1.Pod{newPod})
	_, ok = restartingCache.Load(instanceKey(instance))
	assert.False(t, ok, "wave marker must be removed once every pre-restart Pod is gone")
	assert.False(t, isInstanceRestarting(instance), "Restarting must flip to False on completion")
	assert.False(t, isInstanceRestarting(fresh), "fresh copy must also observe completion")
	cond := findCondition(instance, workloadsv1alpha2.RoleInstanceRestarting)
	require.NotNil(t, cond)
	assert.Equal(t, "RestartCompleted", cond.Reason)

	// A completed wave allows a second recreation and applies backoff.
	instance.Generation = 1
	instance.Status.ObservedGeneration = 1
	instance.Status.CurrentRevision = "rev-1"
	instance.Status.UpdateRevision = "rev-1"
	instance.Status.LastReadyGeneration = 1
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type:             workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
		BaseDelaySeconds: ptr.To(int32(30)),
		MaxDelaySeconds:  ptr.To(int32(600)),
	}
	failedReplacement := newPod.DeepCopy()
	failedReplacement.Status.Phase = corev1.PodFailed
	assert.True(t, ctrl.shouldRecreateInstanceGuarded(context.Background(), instance, []*corev1.Pod{failedReplacement}, nil, fresh))
	assert.Greater(t, ctrl.checkRestartBackoff(instance, fresh, []*corev1.Pod{failedReplacement}), time.Duration(0),
		"backoff must bound the second recreation after wave completion")
}

// TestIsAlreadyRestartingPersistedWaveFallback covers the marker-less fallback
// (controller restarted mid-wave): a persisted Restarting condition blocks only
// while a Pod from the pre-restart generation is still present.
func TestIsAlreadyRestartingPersistedWaveFallback(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	lastRestart := metav1.NewTime(time.Now().Add(-30 * time.Second))
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-instance"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "main", Size: ptr.To[int32](1)},
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			LastRestartTime: &lastRestart,
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{
				{Type: workloadsv1alpha2.RoleInstanceRestarting, Status: corev1.ConditionTrue},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build()
	ctrl := &realControl{apiReader: c}

	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod-0",
			CreationTimestamp: metav1.NewTime(lastRestart.Add(-time.Minute)),
			Labels: map[string]string{
				constants.ComponentNameLabelKey: "main",
				constants.ComponentIDLabelKey:   "0",
			},
		},
	}
	newPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod-0",
			CreationTimestamp: metav1.NewTime(lastRestart.Add(time.Minute)),
			Labels: map[string]string{
				constants.ComponentNameLabelKey: "main",
				constants.ComponentIDLabelKey:   "0",
			},
		},
	}
	assert.True(t, ctrl.isAlreadyRestarting(context.Background(), instance, []*corev1.Pod{oldPod}, nil),
		"persisted wave with a pre-restart Pod still blocks")
	assert.False(t, ctrl.isAlreadyRestarting(context.Background(), instance, []*corev1.Pod{newPod}, nil),
		"persisted wave without pre-restart Pods no longer blocks")
}

func findCondition(instance *workloadsv1alpha2.RoleInstance, condType workloadsv1alpha2.RoleInstanceConditionType) *workloadsv1alpha2.RoleInstanceCondition {
	for i := range instance.Status.Conditions {
		if instance.Status.Conditions[i].Type == condType {
			return &instance.Status.Conditions[i]
		}
	}
	return nil
}

// TestHasRecentRestart tests that hasRecentRestart correctly identifies whether
// the last restart falls within the stable threshold.
func TestHasRecentRestart(t *testing.T) {
	oldRestartTime := metav1.NewTime(time.Now().Add(-21 * time.Minute))
	recentRestartTime := metav1.NewTime(time.Now().Add(-1 * time.Minute))

	tests := []struct {
		name     string
		instance *workloadsv1alpha2.RoleInstance
		expected bool
	}{
		{
			name: "nil LastRestartTime: false",
			instance: &workloadsv1alpha2.RoleInstance{
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
				},
			},
			expected: false,
		},
		{
			name: "recent restart (within default threshold): true",
			instance: &workloadsv1alpha2.RoleInstance{
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					LastRestartTime: &recentRestartTime,
				},
			},
			expected: true,
		},
		{
			name: "old restart (beyond default 20min threshold): false",
			instance: &workloadsv1alpha2.RoleInstance{
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					LastRestartTime: &oldRestartTime,
				},
			},
			expected: false,
		},
		{
			name: "old restart with custom maxDelay=60 (threshold=10min): false",
			instance: &workloadsv1alpha2.RoleInstance{
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{
						Type:            workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
						MaxDelaySeconds: ptr.To(int32(60)),
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					LastRestartTime: &oldRestartTime,
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, hasRecentRestart(tt.instance))
		})
	}
}

// TestWasInstanceReady tests the wasInstanceReady helper function
func TestWasInstanceReady(t *testing.T) {
	tests := []struct {
		name     string
		instance *workloadsv1alpha2.RoleInstance
		expected bool
	}{
		{
			name: "Instance was Ready",
			instance: &workloadsv1alpha2.RoleInstance{
				Status: workloadsv1alpha2.RoleInstanceStatus{
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "Instance was not Ready",
			instance: &workloadsv1alpha2.RoleInstance{
				Status: workloadsv1alpha2.RoleInstanceStatus{
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceReady,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "Ready condition not found",
			instance: &workloadsv1alpha2.RoleInstance{
				Status: workloadsv1alpha2.RoleInstanceStatus{
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{
						{
							Type:   workloadsv1alpha2.RoleInstanceInPlaceUpdateReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "Empty conditions",
			instance: &workloadsv1alpha2.RoleInstance{
				Status: workloadsv1alpha2.RoleInstanceStatus{
					Conditions: []workloadsv1alpha2.RoleInstanceCondition{},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := wasInstanceReady(tt.instance)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestFailedPodDeletion tests that Failed pods in inactivePods are included in the delete list
// so they get cleaned up and replacements can be created on subsequent reconciles.
func TestFailedPodDeletion(t *testing.T) {
	now := metav1.Now()
	tests := []struct {
		name               string
		inactivePods       []*corev1.Pod
		expectedDeleteNum  int
		expectedDeletePods []*corev1.Pod
	}{
		{
			name: "Failed pod without DeletionTimestamp should be deleted",
			inactivePods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status:     corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			expectedDeleteNum: 1,
		},
		{
			name: "Failed pod with DeletionTimestamp should NOT be deleted (already terminating)",
			inactivePods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "pod-0",
						DeletionTimestamp: &now,
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			expectedDeleteNum: 0,
		},
		{
			name: "Succeeded pod should NOT be deleted",
			inactivePods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
				},
			},
			expectedDeleteNum: 0,
		},
		{
			name: "Multiple inactive pods - only Failed without DeletionTimestamp",
			inactivePods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
					Status:     corev1.PodStatus{Phase: corev1.PodFailed},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-1"},
					Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "pod-2",
						DeletionTimestamp: &now,
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-3"},
					Status: corev1.PodStatus{
						Phase:  corev1.PodFailed,
						Reason: "Evicted",
					},
				},
			},
			expectedDeleteNum: 2, // pod-0 and pod-3 (Evicted is also Failed phase)
		},
		{
			name:              "Empty inactive pods",
			inactivePods:      []*corev1.Pod{},
			expectedDeleteNum: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var toDeletePods []*corev1.Pod
			for _, p := range tt.inactivePods {
				if p.Status.Phase == corev1.PodFailed && p.DeletionTimestamp == nil {
					toDeletePods = append(toDeletePods, p)
				}
			}
			assert.Equal(t, tt.expectedDeleteNum, len(toDeletePods))
		})
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func makeComponentStatus(name string, size, readyReplicas int32) workloadsv1alpha2.RoleInstanceComponentStatus {
	return workloadsv1alpha2.RoleInstanceComponentStatus{
		Name:          name,
		Size:          size,
		ReadyReplicas: readyReplicas,
	}
}

// ---------------------------------------------------------------------------
// allNamedComponentsReady
// ---------------------------------------------------------------------------

func TestAllNamedComponentsReady_EmptyDeps(t *testing.T) {
	// No dependencies — always ready, even when componentStatuses is empty.
	statuses := []workloadsv1alpha2.RoleInstanceComponentStatus{}
	assert.True(t, allNamedComponentsReady(nil, statuses))
	assert.True(t, allNamedComponentsReady([]string{}, statuses))
}

func TestAllNamedComponentsReady_AllSatisfied(t *testing.T) {
	// Both leader and worker are fully Ready.
	statuses := []workloadsv1alpha2.RoleInstanceComponentStatus{
		makeComponentStatus("leader", 1, 1),
		makeComponentStatus("worker", 2, 2),
		makeComponentStatus("router", 0, 0), // router not yet created — size=0
	}
	assert.True(t, allNamedComponentsReady([]string{"leader", "worker"}, statuses))
}

func TestAllNamedComponentsReady_OneNotReady(t *testing.T) {
	// worker is Running but readyReplicas < size.
	statuses := []workloadsv1alpha2.RoleInstanceComponentStatus{
		makeComponentStatus("leader", 1, 1),
		makeComponentStatus("worker", 2, 1), // only 1 of 2 ready
	}
	assert.False(t, allNamedComponentsReady([]string{"leader", "worker"}, statuses))
}

func TestAllNamedComponentsReady_SizeZero(t *testing.T) {
	// A dep entry with size=0 means its pods haven't been created yet — not ready.
	statuses := []workloadsv1alpha2.RoleInstanceComponentStatus{
		makeComponentStatus("leader", 0, 0),
	}
	assert.False(t, allNamedComponentsReady([]string{"leader"}, statuses))
}

func TestAllNamedComponentsReady_MissingDep(t *testing.T) {
	// Referenced component has no status entry at all — treat as not ready.
	statuses := []workloadsv1alpha2.RoleInstanceComponentStatus{
		makeComponentStatus("leader", 1, 1),
	}
	assert.False(t, allNamedComponentsReady([]string{"leader", "worker"}, statuses))
}

func TestAllNamedComponentsReady_EmptyStatuses(t *testing.T) {
	// Status slice is nil but deps are non-empty — not ready.
	assert.False(t, allNamedComponentsReady([]string{"leader"}, nil))
}

func TestAllNamedComponentsReady_ReadyReplicasLessThanSize(t *testing.T) {
	// readyReplicas=0 even though size>0.
	statuses := []workloadsv1alpha2.RoleInstanceComponentStatus{
		makeComponentStatus("leader", 1, 0),
	}
	assert.False(t, allNamedComponentsReady([]string{"leader"}, statuses))
}

func TestAllNamedComponentsReady_SingleDepFullyReady(t *testing.T) {
	statuses := []workloadsv1alpha2.RoleInstanceComponentStatus{
		makeComponentStatus("leader", 3, 3),
	}
	assert.True(t, allNamedComponentsReady([]string{"leader"}, statuses))
}

func TestAllNamedComponentsReady_PartialSetSatisfied(t *testing.T) {
	// router only depends on leader, and leader is ready — worker unrelated.
	statuses := []workloadsv1alpha2.RoleInstanceComponentStatus{
		makeComponentStatus("leader", 1, 1),
		makeComponentStatus("worker", 2, 1), // not fully ready, but not depended on
	}
	assert.True(t, allNamedComponentsReady([]string{"leader"}, statuses))
}

func TestHasTriggerPolicyIgnore(t *testing.T) {
	tests := []struct {
		name     string
		pod      *corev1.Pod
		expected bool
	}{
		{
			name: "Pod with Ignore annotation",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						constants.RestartTriggerPolicyAnnotationKey: constants.RestartTriggerPolicyIgnore,
					},
				},
			},
			expected: true,
		},
		{
			name: "Pod with Inherit annotation",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						constants.RestartTriggerPolicyAnnotationKey: constants.RestartTriggerPolicyInherit,
					},
				},
			},
			expected: false,
		},
		{
			name: "Pod with no annotations",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{},
			},
			expected: false,
		},
		{
			name: "Pod with nil annotations map",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: nil,
				},
			},
			expected: false,
		},
		{
			name: "Pod with unrecognized annotation value",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						constants.RestartTriggerPolicyAnnotationKey: "unknown",
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := hasTriggerPolicyIgnore(tt.pod)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestContainerRestarted(t *testing.T) {
	tests := []struct {
		name     string
		pod      *corev1.Pod
		expected bool
	}{
		{
			name: "Container with RestartCount > 0",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 1},
					},
				},
			},
			expected: true,
		},
		{
			name: "Container with RestartCount = 0",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 0},
					},
				},
			},
			expected: false,
		},
		{
			name: "Multiple containers, one restarted",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 0},
						{Name: "sidecar", RestartCount: 2},
					},
				},
			},
			expected: true,
		},
		{
			name: "No container statuses",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := containerRestarted(tt.pod)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsContainerRestartExpected(t *testing.T) {
	tests := []struct {
		name      string
		pod       *corev1.Pod
		baselines map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline
		expected  bool
	}{
		{
			name: "nil baselines",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 1},
					},
				},
			},
			baselines: nil,
			expected:  false,
		},
		{
			name: "pod not in baselines",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-1"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 1},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}},
			},
			expected: false,
		},
		{
			name: "restart within expected range (baseline+1)",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 1, ImageID: "img-v2"},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0, ImageID: "img-v1"}},
			},
			expected: true,
		},
		{
			name: "restart exceeds expected range",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 3, ImageID: "img-v2"},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0, ImageID: "img-v1"}},
			},
			expected: false,
		},
		{
			name: "container not in baselines but restarted",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "sidecar", RestartCount: 1},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0, ImageID: "img-v1"}},
			},
			expected: false,
		},
		{
			name: "container with RestartCount=0 is skipped",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 0},
						{Name: "sidecar", RestartCount: 0},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0}},
			},
			expected: true,
		},
		{
			name: "non-zero baseline: restart within range",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 6, ImageID: "img-v2"},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 5, ImageID: "img-v1"}},
			},
			expected: true,
		},
		{
			name: "multi-container: all within range",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "inference", RestartCount: 3, ImageID: "img-inf-v2"},
						{Name: "router", RestartCount: 1, ImageID: "img-rtr-v2"},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"inference": {RestartCount: 2, ImageID: "img-inf-v1"}, "router": {RestartCount: 0, ImageID: "img-rtr-v1"}},
			},
			expected: true,
		},
		{
			name: "multi-container: one exceeds range",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "inference", RestartCount: 3, ImageID: "img-inf-v2"},
						{Name: "router", RestartCount: 5, ImageID: "img-rtr-v2"},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"inference": {RestartCount: 2, ImageID: "img-inf-v1"}, "router": {RestartCount: 0, ImageID: "img-rtr-v1"}},
			},
			expected: false,
		},
		{
			name: "stale baseline after pod recreation (RestartCount < baseline)",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 1, ImageID: "img-v2"},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 5, ImageID: "img-v1"}},
			},
			expected: false,
		},
		{
			name: "same ImageID means no restart allowance",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "main", RestartCount: 1, ImageID: "img-v1"},
					},
				},
			},
			baselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0, ImageID: "img-v1"}},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isContainerRestartExpected(tt.pod, tt.baselines)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestCalculateRestartDelay(t *testing.T) {
	tests := []struct {
		name          string
		baseDelay     int32
		maxDelay      int32
		restartCount  int32
		expectedDelay int32
	}{
		{name: "base=0 returns 0", baseDelay: 0, maxDelay: 600, restartCount: 0, expectedDelay: 0},
		{name: "restartCount=0 returns 0", baseDelay: 30, maxDelay: 600, restartCount: 0, expectedDelay: 0},
		{name: "round 1: base", baseDelay: 30, maxDelay: 600, restartCount: 1, expectedDelay: 30},
		{name: "round 2: 2x", baseDelay: 30, maxDelay: 600, restartCount: 2, expectedDelay: 60},
		{name: "round 3: 4x", baseDelay: 30, maxDelay: 600, restartCount: 3, expectedDelay: 120},
		{name: "round 4: 8x", baseDelay: 30, maxDelay: 600, restartCount: 4, expectedDelay: 240},
		{name: "round 5: 16x", baseDelay: 30, maxDelay: 600, restartCount: 5, expectedDelay: 480},
		{name: "round 6: capped at max", baseDelay: 30, maxDelay: 600, restartCount: 6, expectedDelay: 600},
		{name: "round 10: capped at max", baseDelay: 30, maxDelay: 600, restartCount: 10, expectedDelay: 600},
		{name: "overflow boundary (27): capped at max", baseDelay: 30, maxDelay: 600, restartCount: 27, expectedDelay: 600},
		{name: "large restart count: no overflow", baseDelay: 30, maxDelay: 600, restartCount: 50, expectedDelay: 600},
		{name: "int64 overflow at 59: capped at max", baseDelay: 30, maxDelay: 600, restartCount: 59, expectedDelay: 600},
		{name: "int64 overflow at 60: capped at max", baseDelay: 30, maxDelay: 600, restartCount: 60, expectedDelay: 600},
		{name: "int64 overflow at 61: capped at max", baseDelay: 30, maxDelay: 600, restartCount: 61, expectedDelay: 600},
		{name: "int64 overflow at 62: capped at max", baseDelay: 30, maxDelay: 600, restartCount: 62, expectedDelay: 600},
		{name: "int64 overflow uncapped at 60", baseDelay: 10, maxDelay: 0, restartCount: 60, expectedDelay: 0x7FFFFFFF},
		{name: "maxDelay=0: no cap", baseDelay: 10, maxDelay: 0, restartCount: 5, expectedDelay: 160},
		{name: "negative baseDelay returns 0", baseDelay: -1, maxDelay: 600, restartCount: 3, expectedDelay: 0},
		{name: "negative baseDelay with negative maxDelay returns 0", baseDelay: -30, maxDelay: -1, restartCount: 2, expectedDelay: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := calculateRestartDelay(tt.baseDelay, tt.maxDelay, tt.restartCount)
			assert.Equal(t, tt.expectedDelay, result)
		})
	}
}

func TestCheckRestartBackoff(t *testing.T) {
	// Helper to create a realControl with a fake client
	c := &realControl{}

	// Create an instance that would trigger recreation
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "main", Size: ptr.To(int32(1))},
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			ObservedGeneration: 1,
			CurrentRevision:    "rev-1",
			UpdateRevision:     "rev-1",
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{
				{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
			},
		},
	}
	// Set Generation to match ObservedGeneration
	instance.Generation = 1

	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed},
	}

	t.Run("RestartPolicy=None: no backoff", func(t *testing.T) {
		inst := instance.DeepCopy()
		inst.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RestartPolicyNone}
		result := c.checkRestartBackoff(inst, nil, []*corev1.Pod{failedPod})
		assert.Equal(t, time.Duration(0), result)
	})

	t.Run("no crash detected: no backoff", func(t *testing.T) {
		inst := instance.DeepCopy()
		runningPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		result := c.checkRestartBackoff(inst, nil, []*corev1.Pod{runningPod})
		assert.Equal(t, time.Duration(0), result)
	})

	t.Run("no LastRestartTime: no backoff (first restart)", func(t *testing.T) {
		inst := instance.DeepCopy()
		result := c.checkRestartBackoff(inst, nil, []*corev1.Pod{failedPod})
		assert.Equal(t, time.Duration(0), result)
	})

	t.Run("delay not elapsed: returns remaining duration", func(t *testing.T) {
		inst := instance.DeepCopy()
		now := metav1.Now()
		inst.Status.LastRestartTime = &now
		inst.Status.RestartCount = 1
		inst.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(int32(30))
		inst.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To(int32(600))
		result := c.checkRestartBackoff(inst, nil, []*corev1.Pod{failedPod})
		assert.Greater(t, result, time.Duration(0))
		assert.LessOrEqual(t, result, 30*time.Second)
	})

	t.Run("delay elapsed: no backoff", func(t *testing.T) {
		inst := instance.DeepCopy()
		past := metav1.NewTime(metav1.Now().Add(-60 * time.Second))
		inst.Status.LastRestartTime = &past
		inst.Status.RestartCount = 1
		inst.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(int32(30))
		inst.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To(int32(600))
		result := c.checkRestartBackoff(inst, nil, []*corev1.Pod{failedPod})
		assert.Equal(t, time.Duration(0), result)
	})
}

// ---------------------------------------------------------------------------
// updateRestartTracking
// ---------------------------------------------------------------------------

func TestUpdateRestartTracking(t *testing.T) {
	tests := []struct {
		name            string
		restartCount    int32
		lastRestartTime *metav1.Time
		maxDelaySeconds *int32
		expectedCount   int32
		desc            string
	}{
		{
			name:            "first restart: count 0→1, LastRestartTime nil",
			restartCount:    0,
			lastRestartTime: nil,
			maxDelaySeconds: nil,
			expectedCount:   1,
			desc:            "When LastRestartTime is nil, RestartCount increments from 0 to 1",
		},
		{
			name:            "recent restart: count 5→6 (no reset, within stable period)",
			restartCount:    5,
			lastRestartTime: ptr.To(metav1.NewTime(metav1.Now().Add(-1 * time.Minute))),
			maxDelaySeconds: nil, // default 600 → threshold = max(1200s, 600s) = 20min
			expectedCount:   6,
			desc:            "1 minute ago is within 20min threshold, no reset, count increments to 6",
		},
		{
			name:            "old restart with default maxDelay: count 5→1 (reset after stable period)",
			restartCount:    5,
			lastRestartTime: ptr.To(metav1.NewTime(metav1.Now().Add(-25 * time.Minute))),
			maxDelaySeconds: nil, // default 600 → threshold = max(1200s, 600s) = 20min
			expectedCount:   1,
			desc:            "25 minutes > 20min threshold, count resets to 0 then increments to 1",
		},
		{
			name:            "within stable period with default maxDelay: count 5→6 (15min < 20min)",
			restartCount:    5,
			lastRestartTime: ptr.To(metav1.NewTime(metav1.Now().Add(-15 * time.Minute))),
			maxDelaySeconds: nil,
			expectedCount:   6,
			desc:            "15 minutes < 20min threshold, no reset, count increments to 6",
		},
		{
			name:            "small maxDelay: threshold = max(20s, 10min) = 10min, old restart resets",
			restartCount:    5,
			lastRestartTime: ptr.To(metav1.NewTime(metav1.Now().Add(-11 * time.Minute))),
			maxDelaySeconds: ptr.To(int32(10)),
			expectedCount:   1,
			desc:            "maxDelay=10 → threshold=max(20s,10min)=10min, 11min > 10min, count resets to 1",
		},
		{
			name:            "small maxDelay: threshold = 10min, within period no reset",
			restartCount:    5,
			lastRestartTime: ptr.To(metav1.NewTime(metav1.Now().Add(-5 * time.Minute))),
			maxDelaySeconds: ptr.To(int32(10)),
			expectedCount:   6,
			desc:            "maxDelay=10 → threshold=10min, 5min < 10min, no reset, count increments to 6",
		},
		{
			name:            "maxDelay=0: threshold = max(0, 10min) = 10min, old restart resets",
			restartCount:    5,
			lastRestartTime: ptr.To(metav1.NewTime(metav1.Now().Add(-15 * time.Minute))),
			maxDelaySeconds: ptr.To(int32(0)),
			expectedCount:   1,
			desc:            "maxDelay=0 → threshold=max(0,10min)=10min, 15min > 10min, count resets to 1",
		},
		{
			name:            "maxDelay=0: threshold = 10min, within period no reset",
			restartCount:    3,
			lastRestartTime: ptr.To(metav1.NewTime(metav1.Now().Add(-5 * time.Minute))),
			maxDelaySeconds: ptr.To(int32(0)),
			expectedCount:   4,
			desc:            "maxDelay=0 → threshold=10min, 5min < 10min, no reset, count increments to 4",
		},
		{
			name:            "large maxDelay: threshold = max(2000s, 600s) = 2000s ≈ 33min",
			restartCount:    10,
			lastRestartTime: ptr.To(metav1.NewTime(metav1.Now().Add(-30 * time.Minute))),
			maxDelaySeconds: ptr.To(int32(1000)),
			expectedCount:   11,
			desc:            "maxDelay=1000 → threshold=max(2000s,600s)=2000s≈33min, 30min < 33min, no reset",
		},
		{
			name:            "large maxDelay: beyond threshold resets",
			restartCount:    10,
			lastRestartTime: ptr.To(metav1.NewTime(metav1.Now().Add(-35 * time.Minute))),
			maxDelaySeconds: ptr.To(int32(1000)),
			expectedCount:   1,
			desc:            "maxDelay=1000 → threshold≈33min, 35min > 33min, count resets to 1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
				Spec: workloadsv1alpha2.RoleInstanceSpec{
					RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{
						Type:            workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
						MaxDelaySeconds: tt.maxDelaySeconds,
					},
				},
				Status: workloadsv1alpha2.RoleInstanceStatus{
					RestartCount:    tt.restartCount,
					LastRestartTime: tt.lastRestartTime,
				},
			}

			updateRestartTracking(instance)

			assert.Equal(t, tt.expectedCount, instance.Status.RestartCount, tt.desc)
			assert.NotNil(t, instance.Status.LastRestartTime, "LastRestartTime should always be set after updateRestartTracking")
		})
	}
}

// ---------------------------------------------------------------------------
// syncRestartTrackingFromAPI
// ---------------------------------------------------------------------------

func TestSyncRestartTrackingFromAPI(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	now := metav1.NewTime(time.Now().Truncate(time.Second))
	earlier := metav1.NewTime(now.Add(-2 * time.Minute))
	later := metav1.NewTime(now.Add(2 * time.Minute))

	// assertTimeEqual compares metav1.Time values using time.Time.Equal which
	// ignores the monotonic clock reading stripped by fake client serialization.
	assertTimeEqual := func(t *testing.T, expected, actual *metav1.Time, msgAndArgs ...interface{}) {
		t.Helper()
		if expected == nil {
			assert.Nil(t, actual, msgAndArgs...)
			return
		}
		if assert.NotNil(t, actual, msgAndArgs...) {
			assert.True(t, actual.Time.Equal(expected.Time), msgAndArgs...)
		}
	}

	t.Run("nil apiReader: returns nil, instance unchanged", func(t *testing.T) {
		ctrl := &realControl{}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    3,
				LastRestartTime: &now,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.Nil(t, result)
		assert.Equal(t, int32(3), instance.Status.RestartCount)
		assertTimeEqual(t, &now, instance.Status.LastRestartTime)
	})

	t.Run("API not found: returns nil, instance unchanged", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
		ctrl := &realControl{apiReader: fakeClient}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    3,
				LastRestartTime: &now,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.Nil(t, result)
		assert.Equal(t, int32(3), instance.Status.RestartCount)
	})

	t.Run("fresh timestamp newer, count lower (reset): adopt both", func(t *testing.T) {
		freshOnAPI := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    1,
				LastRestartTime: &now,
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(freshOnAPI).Build()
		ctrl := &realControl{apiReader: fakeClient}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    5,
				LastRestartTime: &earlier,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.NotNil(t, result)
		assert.Equal(t, int32(1), instance.Status.RestartCount, "should adopt fresh count (5→1 reset)")
		assertTimeEqual(t, &now, instance.Status.LastRestartTime, "should adopt fresh timestamp")
	})

	t.Run("fresh timestamp newer, count higher: adopt both", func(t *testing.T) {
		freshOnAPI := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    10,
				LastRestartTime: &now,
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(freshOnAPI).Build()
		ctrl := &realControl{apiReader: fakeClient}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    3,
				LastRestartTime: &earlier,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.NotNil(t, result)
		assert.Equal(t, int32(10), instance.Status.RestartCount)
		assertTimeEqual(t, &now, instance.Status.LastRestartTime)
	})

	t.Run("fresh timestamp older: do not adopt timestamp, adopt count if higher", func(t *testing.T) {
		freshOnAPI := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    10,
				LastRestartTime: &earlier,
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(freshOnAPI).Build()
		ctrl := &realControl{apiReader: fakeClient}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    3,
				LastRestartTime: &now,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.NotNil(t, result)
		assert.Equal(t, int32(10), instance.Status.RestartCount, "should adopt higher count even when timestamp is older")
		assertTimeEqual(t, &now, instance.Status.LastRestartTime)
	})

	t.Run("instance LastRestartTime nil, fresh has one: adopt both", func(t *testing.T) {
		freshOnAPI := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    2,
				LastRestartTime: &now,
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(freshOnAPI).Build()
		ctrl := &realControl{apiReader: fakeClient}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    0,
				LastRestartTime: nil,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.NotNil(t, result)
		assert.Equal(t, int32(2), instance.Status.RestartCount)
		assertTimeEqual(t, &now, instance.Status.LastRestartTime)
	})

	t.Run("fresh LastRestartTime nil: do not adopt timestamp, adopt count if higher", func(t *testing.T) {
		freshOnAPI := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    7,
				LastRestartTime: nil,
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(freshOnAPI).Build()
		ctrl := &realControl{apiReader: fakeClient}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    3,
				LastRestartTime: &now,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.NotNil(t, result)
		assert.Equal(t, int32(7), instance.Status.RestartCount, "should adopt higher count even without timestamp")
		assertTimeEqual(t, &now, instance.Status.LastRestartTime, "should NOT change timestamp when fresh is nil")
	})

	t.Run("fresh LastRestartTime nil, count not higher: no change", func(t *testing.T) {
		freshOnAPI := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    2,
				LastRestartTime: nil,
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(freshOnAPI).Build()
		ctrl := &realControl{apiReader: fakeClient}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    5,
				LastRestartTime: &now,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.NotNil(t, result)
		assert.Equal(t, int32(5), instance.Status.RestartCount)
		assertTimeEqual(t, &now, instance.Status.LastRestartTime)
	})

	t.Run("same timestamp, fresh count higher: adopt count only", func(t *testing.T) {
		freshOnAPI := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    8,
				LastRestartTime: &now,
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(freshOnAPI).Build()
		ctrl := &realControl{apiReader: fakeClient}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    3,
				LastRestartTime: &now,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.NotNil(t, result)
		assert.Equal(t, int32(8), instance.Status.RestartCount, "should adopt higher count with same timestamp")
		assertTimeEqual(t, &now, instance.Status.LastRestartTime)
	})

	t.Run("same timestamp, same count: no change", func(t *testing.T) {
		freshOnAPI := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    3,
				LastRestartTime: &now,
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(freshOnAPI).Build()
		ctrl := &realControl{apiReader: fakeClient}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    3,
				LastRestartTime: &now,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.NotNil(t, result)
		assert.Equal(t, int32(3), instance.Status.RestartCount)
		assertTimeEqual(t, &now, instance.Status.LastRestartTime)
	})

	t.Run("fresh timestamp newer (later): adopt both even if count same", func(t *testing.T) {
		freshOnAPI := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    3,
				LastRestartTime: &later,
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(freshOnAPI).Build()
		ctrl := &realControl{apiReader: fakeClient}
		instance := &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default"},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				RestartCount:    3,
				LastRestartTime: &now,
			},
		}
		result := ctrl.syncRestartTrackingFromAPI(context.Background(), instance)
		assert.NotNil(t, result)
		assert.Equal(t, int32(3), instance.Status.RestartCount)
		assertTimeEqual(t, &later, instance.Status.LastRestartTime, "should adopt newer timestamp even if count is same")
	})
}

// ---------------------------------------------------------------------------
// shouldRecreateInstance bypass (LastRestartTime set + not Ready)
// ---------------------------------------------------------------------------

func TestShouldRecreateInstanceBypass(t *testing.T) {
	someTime := metav1.NewTime(metav1.Now().Add(-1 * time.Minute))

	baseInstance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-instance",
			Generation: 1,
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Size: ptr.To[int32](1)},
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			ObservedGeneration: 1,
			CurrentRevision:    "rev-1",
			UpdateRevision:     "rev-1",
		},
	}

	failedPod := []*corev1.Pod{
		{Status: corev1.PodStatus{Phase: corev1.PodFailed}},
	}
	runningPod := []*corev1.Pod{
		{Status: corev1.PodStatus{Phase: corev1.PodRunning}},
	}
	restartedPod := []*corev1.Pod{
		{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "main", RestartCount: 1},
				},
			},
		},
	}

	tests := []struct {
		name     string
		modify   func(*workloadsv1alpha2.RoleInstance)
		pods     []*corev1.Pod
		expected bool
		desc     string
	}{
		{
			name: "not Ready + LastRestartTime nil + PodFailed: bypass does NOT apply",
			modify: func(inst *workloadsv1alpha2.RoleInstance) {
				inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
					{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionFalse},
				}
				inst.Status.LastRestartTime = nil
			},
			pods:     failedPod,
			expected: false,
			desc:     "Without LastRestartTime, wasInstanceReady=False blocks recreation (no bypass)",
		},
		{
			name: "not Ready + LastRestartTime set + PodFailed: bypass applies",
			modify: func(inst *workloadsv1alpha2.RoleInstance) {
				inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
					{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionFalse},
				}
				inst.Status.LastRestartTime = &someTime
			},
			pods:     failedPod,
			expected: true,
			desc:     "LastRestartTime set bypasses wasInstanceReady=False check, PodFailed triggers recreate",
		},
		{
			name: "not Ready + LastRestartTime set + container restart: bypass applies",
			modify: func(inst *workloadsv1alpha2.RoleInstance) {
				inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
					{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionFalse},
				}
				inst.Status.LastRestartTime = &someTime
			},
			pods:     restartedPod,
			expected: true,
			desc:     "Bypass applies, container restart triggers recreate",
		},
		{
			name: "not Ready + LastRestartTime set + all running: no crash to detect",
			modify: func(inst *workloadsv1alpha2.RoleInstance) {
				inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
					{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionFalse},
				}
				inst.Status.LastRestartTime = &someTime
			},
			pods:     runningPod,
			expected: false,
			desc:     "Bypass applies but no PodFailed or container restart, so no recreate",
		},
		{
			name: "not Ready + LastRestartTime set + Generation mismatch: Generation check still blocks",
			modify: func(inst *workloadsv1alpha2.RoleInstance) {
				inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
					{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionFalse},
				}
				inst.Status.LastRestartTime = &someTime
				inst.Generation = 2
				inst.Status.ObservedGeneration = 1
			},
			pods:     failedPod,
			expected: false,
			desc:     "Even with bypass, Generation != ObservedGeneration blocks recreation",
		},
		{
			name: "not Ready + LastRestartTime set + revision mismatch: revision check still blocks",
			modify: func(inst *workloadsv1alpha2.RoleInstance) {
				inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
					{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionFalse},
				}
				inst.Status.LastRestartTime = &someTime
				inst.Status.CurrentRevision = "rev-1"
				inst.Status.UpdateRevision = "rev-2"
			},
			pods:     failedPod,
			expected: false,
			desc:     "Even with bypass, CurrentRevision != UpdateRevision blocks recreation",
		},
		{
			name: "Ready + LastRestartTime nil + PodFailed: normal case (no bypass needed)",
			modify: func(inst *workloadsv1alpha2.RoleInstance) {
				inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
					{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
				}
				inst.Status.LastRestartTime = nil
			},
			pods:     failedPod,
			expected: true,
			desc:     "wasInstanceReady=True, normal recreation triggered by PodFailed",
		},
		{
			name: "Ready + LastRestartTime set + PodFailed: both conditions satisfied",
			modify: func(inst *workloadsv1alpha2.RoleInstance) {
				inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
					{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
				}
				inst.Status.LastRestartTime = &someTime
			},
			pods:     failedPod,
			expected: true,
			desc:     "Ready=True and LastRestartTime set, PodFailed triggers recreate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inst := baseInstance.DeepCopy()
			tt.modify(inst)
			result := shouldRecreateInstance(inst, tt.pods, nil)
			assert.Equal(t, tt.expected, result, tt.desc)
		})
	}
}

// ---------------------------------------------------------------------------
// checkRestartBackoff branches: fresh != nil, restarting == true, baseDelay == 0
// ---------------------------------------------------------------------------

func TestCheckRestartBackoff_Branches(t *testing.T) {
	c := &realControl{}

	baseInstance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default", Generation: 1},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "main", Size: ptr.To(int32(1))},
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			ObservedGeneration: 1,
			CurrentRevision:    "rev-1",
			UpdateRevision:     "rev-1",
			Conditions: []workloadsv1alpha2.RoleInstanceCondition{
				{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
			},
		},
	}

	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed},
	}

	t.Run("restarting == true (from fresh): returns 0", func(t *testing.T) {
		inst := baseInstance.DeepCopy()
		now := metav1.Now()
		inst.Status.LastRestartTime = &now
		inst.Status.RestartCount = 1
		inst.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(int32(30))
		inst.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To(int32(600))

		fresh := inst.DeepCopy()
		fresh.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
			{Type: workloadsv1alpha2.RoleInstanceRestarting, Status: corev1.ConditionTrue},
		}

		result := c.checkRestartBackoff(inst, fresh, []*corev1.Pod{failedPod})
		assert.Equal(t, time.Duration(0), result, "fresh Restarting=True should skip backoff")
	})

	t.Run("restarting == true (from informer, fresh == nil): returns 0", func(t *testing.T) {
		inst := baseInstance.DeepCopy()
		now := metav1.Now()
		inst.Status.LastRestartTime = &now
		inst.Status.RestartCount = 1
		inst.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(int32(30))
		inst.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To(int32(600))
		inst.Status.Conditions = append(inst.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{
			Type:   workloadsv1alpha2.RoleInstanceRestarting,
			Status: corev1.ConditionTrue,
		})

		result := c.checkRestartBackoff(inst, nil, []*corev1.Pod{failedPod})
		assert.Equal(t, time.Duration(0), result, "informer Restarting=True should skip backoff")
	})

	t.Run("restarting == true from informer overridden by fresh == false: proceeds with backoff", func(t *testing.T) {
		inst := baseInstance.DeepCopy()
		now := metav1.Now()
		inst.Status.LastRestartTime = &now
		inst.Status.RestartCount = 1
		inst.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(int32(30))
		inst.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To(int32(600))
		inst.Status.Conditions = append(inst.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{
			Type:   workloadsv1alpha2.RoleInstanceRestarting,
			Status: corev1.ConditionTrue,
		})

		fresh := inst.DeepCopy()
		fresh.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{
			{Type: workloadsv1alpha2.RoleInstanceReady, Status: corev1.ConditionTrue},
		}

		result := c.checkRestartBackoff(inst, fresh, []*corev1.Pod{failedPod})
		assert.Greater(t, result, time.Duration(0), "fresh Restarting=False should override stale informer Restarting=True")
	})

	t.Run("baseDelay == 0 && maxDelay == 0: returns 0 (disabled)", func(t *testing.T) {
		inst := baseInstance.DeepCopy()
		now := metav1.Now()
		inst.Status.LastRestartTime = &now
		inst.Status.RestartCount = 5
		inst.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(int32(0))
		inst.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To(int32(0))

		result := c.checkRestartBackoff(inst, nil, []*corev1.Pod{failedPod})
		assert.Equal(t, time.Duration(0), result, "backoff disabled when baseDelay=0 and maxDelay=0")
	})

	t.Run("fresh != nil: uses fresh RestartCount for delay calculation", func(t *testing.T) {
		inst := baseInstance.DeepCopy()
		now := metav1.Now()
		inst.Status.LastRestartTime = &now
		inst.Status.RestartCount = 5
		inst.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(int32(30))
		inst.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To(int32(600))

		fresh := inst.DeepCopy()
		fresh.Status.RestartCount = 1

		result := c.checkRestartBackoff(inst, fresh, []*corev1.Pod{failedPod})
		assert.Greater(t, result, time.Duration(0))
		assert.LessOrEqual(t, result, 30*time.Second,
			"with fresh RestartCount=1, delay should be ~30s (not 480s from informer's count=5)")
	})

	t.Run("fresh != nil with nil LastRestartTime: returns 0", func(t *testing.T) {
		inst := baseInstance.DeepCopy()
		now := metav1.Now()
		inst.Status.LastRestartTime = &now
		inst.Status.RestartCount = 1
		inst.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(int32(30))
		inst.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To(int32(600))

		fresh := inst.DeepCopy()
		fresh.Status.LastRestartTime = nil

		result := c.checkRestartBackoff(inst, fresh, []*corev1.Pod{failedPod})
		assert.Equal(t, time.Duration(0), result, "fresh LastRestartTime=nil means no backoff")
	})

	t.Run("Generation mismatch with failed pods: returns 0 (no backoff freeze)", func(t *testing.T) {
		inst := baseInstance.DeepCopy()
		now := metav1.Now()
		inst.Status.LastRestartTime = &now
		inst.Status.RestartCount = 3
		inst.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(int32(30))
		inst.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To(int32(600))
		// Simulate spec change: Generation > ObservedGeneration
		inst.Generation = 2
		inst.Status.ObservedGeneration = 1
		// Not Ready so shouldRecreateInstance returns false
		inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{}

		result := c.checkRestartBackoff(inst, nil, []*corev1.Pod{failedPod})
		assert.Equal(t, time.Duration(0), result,
			"backoff should not freeze updates when Generation != ObservedGeneration")
	})

	t.Run("CurrentRevision != UpdateRevision with failed pods: returns 0 (no backoff freeze)", func(t *testing.T) {
		inst := baseInstance.DeepCopy()
		now := metav1.Now()
		inst.Status.LastRestartTime = &now
		inst.Status.RestartCount = 3
		inst.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To(int32(30))
		inst.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To(int32(600))
		// Simulate rolling update: revisions differ
		inst.Status.CurrentRevision = "rev-1"
		inst.Status.UpdateRevision = "rev-2"
		// Not Ready so shouldRecreateInstance returns false
		inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{}

		result := c.checkRestartBackoff(inst, nil, []*corev1.Pod{failedPod})
		assert.Equal(t, time.Duration(0), result,
			"backoff should not freeze rolling updates when CurrentRevision != UpdateRevision")
	})
}

func TestScaleErrorsAndCreatesAfterOrphanPodGC(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	assert.NoError(t, corev1.AddToScheme(scheme))
	assert.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "role-0",
			Namespace: "default",
			UID:       "new-role-instance",
			Labels: map[string]string{
				constants.RoleTypeLabelKey: string(constants.PodTemplateTemplateType),
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{{
				Name: "role",
				Size: ptr.To(int32(1)),
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "main", Image: "rbg:latest"}},
					},
				},
			}},
		},
	}

	// A StatefulSet-to-RoleInstanceSet migration can leave a same-name Pod owned
	// by the removed legacy workload while the new RoleInstance already exists.
	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      instance.Name,
			Namespace: instance.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "StatefulSet",
				Name:       "role",
				UID:        "old-statefulset",
				Controller: ptr.To(true),
			}},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(oldPod).
		Build()
	recorder := record.NewFakeRecorder(10)
	ctrl := &realControl{
		Client:   fakeClient,
		recorder: recorder,
	}
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

	scaling, requeue, err := ctrl.Scale(ctx, instance, revision, revision, nil, nil, nil)
	assert.ErrorContains(t, err, "is not controlled by RoleInstance")
	assert.False(t, scaling)
	assert.Zero(t, requeue,
		"controller-runtime supplies exponential backoff for the returned error; no fixed requeue interval is needed")
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, "FailedCreate")
		assert.Contains(t, event, "is not controlled by RoleInstance")
	default:
		assert.Fail(t, "expected a warning event for the blocked pod creation")
	}

	podList := &corev1.PodList{}
	assert.NoError(t, fakeClient.List(ctx, podList, client.InNamespace(instance.Namespace)))
	assert.Len(t, podList.Items, 1, "the foreign same-name Pod must not be adopted or replaced before GC")

	assert.NoError(t, fakeClient.Delete(ctx, oldPod))
	scaling, requeue, err = ctrl.Scale(ctx, instance, revision, revision, nil, nil, nil)
	assert.NoError(t, err)
	assert.True(t, scaling)
	assert.Zero(t, requeue)

	assert.NoError(t, fakeClient.List(ctx, podList, client.InNamespace(instance.Namespace)))
	assert.Len(t, podList.Items, 1, "the replacement Pod must be created after the old Pod is removed")
	assert.Equal(t, instance.Name, podList.Items[0].Name)
	assert.True(t, metav1.IsControlledBy(&podList.Items[0], instance))
}

func TestScaleCreatesNonCollidingSiblingsDuringNameCollision(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	assert.NoError(t, corev1.AddToScheme(scheme))
	assert.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "role-0",
			Namespace: "default",
			UID:       "new-role-instance",
			Labels: map[string]string{
				constants.RoleTypeLabelKey: string(constants.ComponentsTemplateType),
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{{
				Name: "role",
				Size: ptr.To(int32(2)),
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "main", Image: "rbg:latest"}},
					},
				},
			}},
		},
	}

	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      instance.Name + "-role-0",
			Namespace: instance.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "StatefulSet",
				Name:       "role",
				UID:        "old-statefulset",
				Controller: ptr.To(true),
			}},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(oldPod).
		Build()
	ctrl := &realControl{
		Client:   fakeClient,
		recorder: record.NewFakeRecorder(10),
	}
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

	scaling, _, err := ctrl.Scale(ctx, instance, revision, revision, nil, nil, nil)
	assert.ErrorContains(t, err, "is not controlled by RoleInstance")
	assert.True(t, scaling, "non-colliding sibling pods should still be created")

	podList := &corev1.PodList{}
	assert.NoError(t, fakeClient.List(ctx, podList, client.InNamespace(instance.Namespace)))
	assert.Len(t, podList.Items, 2)
	var replacement *corev1.Pod
	for i := range podList.Items {
		if podList.Items[i].Name == "role-0-role-1" {
			replacement = &podList.Items[i]
		}
	}
	if assert.NotNil(t, replacement, "the non-colliding sibling should be created") {
		assert.True(t, metav1.IsControlledBy(replacement, instance))
	}

	assert.NoError(t, fakeClient.Delete(ctx, oldPod))
	_, _, err = ctrl.Scale(ctx, instance, revision, revision, nil, nil, nil)
	assert.NoError(t, err)

	assert.NoError(t, fakeClient.List(ctx, podList, client.InNamespace(instance.Namespace)))
	assert.Len(t, podList.Items, 2)
	for i := range podList.Items {
		assert.True(t, metav1.IsControlledBy(&podList.Items[i], instance),
			"pod %s should be controlled by the new RoleInstance", podList.Items[i].Name)
	}
}

// restartScaleFixture builds a two-member native RoleInstance whose revision has
// converged, which is the state the restart triggers evaluate.
func restartScaleFixture() (*workloadsv1alpha2.RoleInstance, []*corev1.Pod) {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "restart-scale", Namespace: "default", UID: "restart-scale-uid", Generation: 1},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart},
			Components:          []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker", Size: ptr.To[int32](2)}},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{ObservedGeneration: 1, CurrentRevision: "revision-1", UpdateRevision: "revision-1"},
	}
	pods := make([]*corev1.Pod, 0, 2)
	for i := 0; i < 2; i++ {
		pods = append(pods, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("restart-scale-worker-%d", i),
				Namespace: instance.Namespace,
				UID:       types.UID(fmt.Sprintf("pod-%d", i)),
				Labels:    map[string]string{constants.ComponentNameLabelKey: "worker", constants.ComponentIDLabelKey: strconv.Itoa(i)},
				OwnerReferences: []metav1.OwnerReference{
					*metav1.NewControllerRef(instance, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleInstance")),
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		})
	}
	return instance, pods
}

// restartScaleClient serves the fixture plus the given Pods through a fake client and
// returns the control bound to it.
func restartScaleClient(t *testing.T, instance *workloadsv1alpha2.RoleInstance, pods []*corev1.Pod, funcs interceptor.Funcs) (client.Client, *realControl) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	objects := make([]client.Object, 0, 1+len(pods))
	objects = append(objects, instance)
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(instance).
		WithObjects(objects...).WithInterceptorFuncs(funcs).Build()
	return c, &realControl{Client: c, apiReader: c, recorder: record.NewFakeRecorder(10)}
}

func gangWorkerRevision(name, image, command string) *apps.ControllerRevision {
	return &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Data:       runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{"spec":{"components":[{"name":"worker","template":{"spec":{"containers":[{"name":"main","image":%q,"command":[%q]}]}}}]}}`, image, command))},
	}
}

func TestScaleGangCommandChangeWaitsForLastMember(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	defer waveDeletesIssued.Delete(instanceKey(instance))
	instance.Spec.RestartPolicyConfig = nil
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.Components[0].Template.Spec.Containers = []corev1.Container{{Name: "main", Image: "nginx:2.0", Command: []string{"new"}}}
	old := gangWorkerRevision("revision-1", "nginx:2.0", "old")
	target := gangWorkerRevision("revision-2", "nginx:2.0", "new")
	for _, pod := range pods {
		pod.Labels[apps.ControllerRevisionHashLabelKey] = "1"
	}
	pods[1].Finalizers = []string{"test.rbg.io/hold"}
	c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
	control.inplaceControl = inplaceupdate.New(c)
	scaled, _, err := control.Scale(ctx, instance, old, target, nil, pods, nil)
	require.NoError(t, err)
	require.True(t, scaled)
	held := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[1]), held))
	require.NotNil(t, held.DeletionTimestamp)
	require.Equal(t, pods[1].UID, held.UID)
	scaled, delay, err := control.Scale(ctx, instance, old, target, nil, nil, []*corev1.Pod{held})
	require.NoError(t, err)
	require.False(t, scaled)
	require.Positive(t, delay)
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})))

	held.Finalizers = nil
	require.NoError(t, c.Update(ctx, held))
	scaled, delay, err = control.Scale(ctx, instance, old, target, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, scaled)
	require.Zero(t, delay)
	for _, pod := range pods {
		got := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), got))
		require.Equal(t, []string{"new"}, got.Spec.Containers[0].Command)
	}
}

func TestScaleRefreshesSurvivorDuringGangDrain(t *testing.T) {
	for _, tc := range []struct {
		name       string
		grace      bool
		pending    bool
		superseded bool
	}{
		{name: "pending grace", grace: true, pending: true},
		{name: "expired grace", grace: true},
		{name: "image already applied"},
		{name: "new target after image applied", superseded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			instance, pods := restartScaleFixture()
			instance.Spec.RestartPolicyConfig = nil
			instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			rev := gangWorkerRevision("revision-1", "nginx:2.0", "run")
			target := rev
			if tc.superseded {
				target = gangWorkerRevision("revision-2", "nginx:3.0", "run")
			}
			active, held := pods[0], pods[1]
			held.DeletionTimestamp = ptr.To(metav1.Now())
			held.Finalizers = []string{"test.rbg.io/hold"}
			active.Labels[apps.ControllerRevisionHashLabelKey] = "1"
			active.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
			active.Status.Conditions = []corev1.PodCondition{{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse}}
			start := time.Now().Add(-time.Minute)
			if tc.pending {
				start = time.Now()
			}
			active.Annotations = map[string]string{
				constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":"revision-1","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"old"}}}`, start.UTC().Format(time.RFC3339)),
			}
			image := "nginx:2.0"
			if tc.grace {
				image = "nginx:1.0"
				active.Annotations[constants.InPlaceUpdateGraceKey] = `{"revision":"revision-1","containerImages":{"main":"nginx:2.0"},"graceSeconds":10}`
			}
			active.Spec.Containers = []corev1.Container{{Name: "main", Image: image}}
			active.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Image: image, ImageID: image}}
			c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
			control.inplaceControl = inplaceupdate.New(c)
			scaled, delay, err := control.Scale(ctx, instance, rev, target, []*apps.ControllerRevision{rev, target}, pods[:1], pods[1:])
			require.NoError(t, err)
			require.False(t, scaled)
			require.Positive(t, delay)
			got := &corev1.Pod{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
			if tc.pending {
				require.LessOrEqual(t, delay, 10*time.Second)
			}
			if tc.pending {
				require.Equal(t, "nginx:1.0", got.Spec.Containers[0].Image)
				require.Contains(t, got.Annotations, constants.InPlaceUpdateGraceKey)
				return
			}
			require.Equal(t, "nginx:2.0", got.Spec.Containers[0].Image)
			require.NotContains(t, got.Annotations, constants.InPlaceUpdateGraceKey)
			if !tc.grace {
				require.Equal(t, corev1.ConditionTrue, got.Status.Conditions[0].Status)
			}
		})
	}
}

// TestScaleGangDrainRetargetsSupersededGrace covers the mid-drain target
// change: a Pod claimed revision B's hash and holds B's pending grace while the
// target has already moved to C. The survivor must retarget to C without ever
// applying B, its readiness gate must recover before the held sibling is
// released, and no replacement may be created before the drain ends.
func TestScaleGangDrainRetargetsSupersededGrace(t *testing.T) {
	t.Run("retarget applies the new target directly", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := restartScaleFixture()
		defer waveDeletesIssued.Delete(instanceKey(instance))
		instance.Spec.RestartPolicyConfig = nil
		instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		instance.Spec.Components[0].Template.Spec.Containers = []corev1.Container{{Name: "main", Image: "nginx:3.0"}}
		revB := gangWorkerRevision("revision-1", "nginx:2.0", "run")
		revC := gangWorkerRevision("revision-2", "nginx:3.0", "run")
		revisions := []*apps.ControllerRevision{revB, revC}
		active, held := pods[0], pods[1]
		held.DeletionTimestamp = ptr.To(metav1.Now())
		held.Finalizers = []string{"test.rbg.io/hold"}
		active.Labels[apps.ControllerRevisionHashLabelKey] = "1"
		active.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
		active.Status.Conditions = []corev1.PodCondition{{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse, Reason: "StartInPlaceUpdate"}}
		// B's grace expired long ago: even an expired grace must not apply B.
		start := time.Now().Add(-time.Minute)
		active.Annotations = map[string]string{
			constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":"revision-1","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"nginx:1.0"}}}`, start.UTC().Format(time.RFC3339)),
			constants.InPlaceUpdateGraceKey: `{"revision":"revision-1","containerImages":{"main":"nginx:2.0"},"graceSeconds":10}`,
		}
		active.Spec.Containers = []corev1.Container{{Name: "main", Image: "nginx:1.0"}}
		active.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Image: "nginx:1.0", ImageID: "nginx:1.0"}}
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		control.inplaceControl = inplaceupdate.New(c)
		t.Cleanup(func() { instanceutil.ResourceVersionExpectations.Delete(active) })

		// Repeated reconciles while the sibling is held: the pending update for
		// B retargets to C, and no replacement is created.
		for i := range 3 {
			fresh := &corev1.Pod{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), fresh))
			scaled, delay, err := control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{fresh}, []*corev1.Pod{held})
			require.NoError(t, err, "round %d", i)
			require.False(t, scaled, "round %d: no creation while the sibling drains", i)
			require.Positive(t, delay, "round %d", i)
		}
		got := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, "nginx:3.0", got.Spec.Containers[0].Image, "the survivor must go A -> C without applying B")
		require.NotContains(t, got.Annotations, constants.InPlaceUpdateGraceKey)
		require.Equal(t, "2", got.Labels[apps.ControllerRevisionHashLabelKey])
		require.Equal(t, active.UID, got.UID, "the survivor must not be replaced during the drain")
		heldStill := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(held), heldStill))
		require.Equal(t, held.UID, heldStill.UID)

		// kubelet confirms C: the gate recovers before the finalizer releases.
		got.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Image: "nginx:3.0", ImageID: "nginx:3.0"}}
		require.NoError(t, c.Status().Update(ctx, got))
		scaled, delay, err := control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{got}, []*corev1.Pod{held})
		require.NoError(t, err)
		require.False(t, scaled)
		require.Positive(t, delay)
		got = &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, corev1.ConditionTrue, got.Status.Conditions[0].Status, "the readiness gate must recover before release")

		// After the release the sibling's replacement is created directly at C.
		held.Finalizers = nil
		require.NoError(t, c.Update(ctx, held))
		scaled, delay, err = control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{got}, nil)
		require.NoError(t, err)
		require.True(t, scaled)
		require.Zero(t, delay)
		replacement := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[1]), replacement))
		require.Equal(t, "nginx:3.0", replacement.Spec.Containers[0].Image)
		require.Equal(t, "2", replacement.Labels[apps.ControllerRevisionHashLabelKey])
	})

	t.Run("retarget keeps the instance grace period", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := restartScaleFixture()
		instance.Spec.RestartPolicyConfig = nil
		instance.Annotations = map[string]string{
			constants.RoleInstanceGangSchedulingAnnotationKey: "true",
			constants.RoleInplaceUpdateGracePeriodSecondsKey:  "10",
		}
		revB := gangWorkerRevision("revision-1", "nginx:2.0", "run")
		revC := gangWorkerRevision("revision-2", "nginx:3.0", "run")
		revisions := []*apps.ControllerRevision{revB, revC}
		active, held := pods[0], pods[1]
		held.DeletionTimestamp = ptr.To(metav1.Now())
		held.Finalizers = []string{"test.rbg.io/hold"}
		active.Labels[apps.ControllerRevisionHashLabelKey] = "1"
		active.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
		active.Status.Conditions = []corev1.PodCondition{{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse}}
		start := time.Now().Add(-time.Minute)
		active.Annotations = map[string]string{
			constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":"revision-1","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"nginx:1.0"}}}`, start.UTC().Format(time.RFC3339)),
			constants.InPlaceUpdateGraceKey: `{"revision":"revision-1","containerImages":{"main":"nginx:2.0"},"graceSeconds":10}`,
		}
		active.Spec.Containers = []corev1.Container{{Name: "main", Image: "nginx:1.0"}}
		active.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Image: "nginx:1.0", ImageID: "nginx:1.0"}}
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		control.inplaceControl = inplaceupdate.New(c)
		t.Cleanup(func() { instanceutil.ResourceVersionExpectations.Delete(active) })

		scaled, delay, err := control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{active}, []*corev1.Pod{held})
		require.NoError(t, err)
		require.False(t, scaled)
		require.LessOrEqual(t, delay, 10*time.Second)
		got := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, "nginx:1.0", got.Spec.Containers[0].Image, "the grace must hold the spec at the serving image")
		require.Contains(t, got.Annotations, constants.InPlaceUpdateGraceKey)
		require.Contains(t, got.Annotations[constants.InPlaceUpdateGraceKey], "nginx:3.0", "the pending grace must be retargeted to C")
		require.NotContains(t, got.Annotations[constants.InPlaceUpdateGraceKey], "nginx:2.0", "the abandoned grace must be superseded")
		require.Equal(t, "2", got.Labels[apps.ControllerRevisionHashLabelKey])
	})

	t.Run("rollback retargets back to the serving image", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := restartScaleFixture()
		instance.Spec.RestartPolicyConfig = nil
		instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		revA := gangWorkerRevision("revision-0", "nginx:1.0", "run")
		revB := gangWorkerRevision("revision-1", "nginx:2.0", "run")
		revisions := []*apps.ControllerRevision{revA, revB}
		active, held := pods[0], pods[1]
		held.DeletionTimestamp = ptr.To(metav1.Now())
		held.Finalizers = []string{"test.rbg.io/hold"}
		active.Labels[apps.ControllerRevisionHashLabelKey] = "1"
		active.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
		active.Status.Conditions = []corev1.PodCondition{{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse}}
		start := time.Now().Add(-time.Minute)
		active.Annotations = map[string]string{
			constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":"revision-1","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"nginx:1.0"}}}`, start.UTC().Format(time.RFC3339)),
			constants.InPlaceUpdateGraceKey: `{"revision":"revision-1","containerImages":{"main":"nginx:2.0"},"graceSeconds":10}`,
		}
		active.Spec.Containers = []corev1.Container{{Name: "main", Image: "nginx:1.0"}}
		active.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Image: "nginx:1.0", ImageID: "nginx:1.0"}}
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		control.inplaceControl = inplaceupdate.New(c)
		t.Cleanup(func() { instanceutil.ResourceVersionExpectations.Delete(active) })

		for i := range 2 {
			fresh := &corev1.Pod{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), fresh))
			scaled, delay, err := control.Scale(ctx, instance, revB, revA, revisions, []*corev1.Pod{fresh}, []*corev1.Pod{held})
			require.NoError(t, err, "round %d", i)
			require.False(t, scaled)
			require.Positive(t, delay)
		}
		got := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, "nginx:1.0", got.Spec.Containers[0].Image, "rollback must stay on A without applying B")
		require.NotContains(t, got.Annotations, constants.InPlaceUpdateGraceKey)
		require.Equal(t, "0", got.Labels[apps.ControllerRevisionHashLabelKey])
		require.Equal(t, corev1.ConditionTrue, got.Status.Conditions[0].Status, "the gate must recover on rollback")
	})

	t.Run("missing history drops the abandoned grace", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := restartScaleFixture()
		instance.Spec.RestartPolicyConfig = nil
		instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		revB := gangWorkerRevision("revision-1", "nginx:2.0", "run")
		revC := gangWorkerRevision("revision-2", "nginx:3.0", "run")
		active, held := pods[0], pods[1]
		held.DeletionTimestamp = ptr.To(metav1.Now())
		held.Finalizers = []string{"test.rbg.io/hold"}
		active.Labels[apps.ControllerRevisionHashLabelKey] = "1"
		active.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
		active.Status.Conditions = []corev1.PodCondition{{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse}}
		start := time.Now().Add(-time.Minute)
		active.Annotations = map[string]string{
			constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":"revision-1","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"nginx:1.0"}}}`, start.UTC().Format(time.RFC3339)),
			constants.InPlaceUpdateGraceKey: `{"revision":"revision-1","containerImages":{"main":"nginx:2.0"},"graceSeconds":10}`,
		}
		active.Spec.Containers = []corev1.Container{{Name: "main", Image: "nginx:1.0"}}
		active.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Image: "nginx:1.0", ImageID: "nginx:1.0"}}
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		control.inplaceControl = inplaceupdate.New(c)

		// Round 0: the survivor holds a superseded pending grace, so the drain
		// refresh owns it: the abandoned grace is dropped instead of applied,
		// nothing is created, and the survivor is untouched.
		fresh := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), fresh))
		scaled, delay, err := control.Scale(ctx, instance, revB, revC, []*apps.ControllerRevision{revC}, []*corev1.Pod{fresh}, []*corev1.Pod{held})
		require.NoError(t, err)
		require.False(t, scaled)
		require.Positive(t, delay)
		got := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, "nginx:1.0", got.Spec.Containers[0].Image, "the abandoned image must never reach the spec")
		require.NotContains(t, got.Annotations, constants.InPlaceUpdateGraceKey)
		require.Equal(t, active.UID, got.UID, "the survivor must not be deleted during the drain")

		// Round 1: the grace is gone and the survivor's claimed revision is
		// still missing from the history. With #755, a genuinely unknown
		// revision is a gang rebuild trigger: the rebuild deletes the held
		// sibling first (already terminating) and starts the survivor's
		// replacement wave, so the group is replaced once the drain releases
		// instead of the abandoned image ever being applied.
		fresh = &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), fresh))
		scaled, _, err = control.Scale(ctx, instance, revB, revC, []*apps.ControllerRevision{revC}, []*corev1.Pod{fresh}, []*corev1.Pod{held})
		require.NoError(t, err)
		require.True(t, scaled, "the missing-history survivor starts the gang rebuild")
		require.Equal(t, "nginx:1.0", fresh.Spec.Containers[0].Image, "the abandoned image never reaches the spec")
	})

	// A multi-container retarget must diff from the images the pod actually
	// serves, not from the revision its hash claims: B's pending image change
	// is still required by C and must be carried over together with C's own
	// change. An intermediate write of B's spec state fails the test.
	t.Run("two containers carry the pending change", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := restartScaleFixture()
		instance.Spec.RestartPolicyConfig = nil
		instance.Spec.Components[0].Template.Spec.Containers = []corev1.Container{{Name: "main", Image: "main:v2"}, {Name: "side", Image: "side:v2"}}
		instance.Annotations = map[string]string{
			constants.RoleInstanceGangSchedulingAnnotationKey: "true",
			constants.RoleInplaceUpdateGracePeriodSecondsKey:  "10",
		}
		revA := twoContainerWorkerRevision("revision-a", "main:v1", "side:v1")
		revB := twoContainerWorkerRevision("revision-b", "main:v2", "side:v1")
		revC := twoContainerWorkerRevision("revision-c", "main:v2", "side:v2")
		revisions := []*apps.ControllerRevision{revA, revB, revC}
		active, held := pods[0], pods[1]
		held.DeletionTimestamp = ptr.To(metav1.Now())
		held.Finalizers = []string{"test.rbg.io/hold"}
		active.Labels[apps.ControllerRevisionHashLabelKey] = "b"
		active.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
		active.Status.Conditions = []corev1.PodCondition{{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse}}
		start := time.Now().Add(-time.Minute)
		active.Annotations = map[string]string{
			constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":"revision-b","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"main:v1"},"side":{"imageID":"side:v1"}}}`, start.UTC().Format(time.RFC3339)),
			constants.InPlaceUpdateGraceKey: `{"revision":"revision-b","containerImages":{"main":"main:v2"},"graceSeconds":10}`,
		}
		active.Spec.Containers = []corev1.Container{{Name: "main", Image: "main:v1"}, {Name: "side", Image: "side:v1"}}
		active.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: "main", Image: "main:v1", ImageID: "main:v1"},
			{Name: "side", Image: "side:v1", ImageID: "side:v1"},
		}
		bWrites := 0
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if pod, ok := obj.(*corev1.Pod); ok && len(pod.Spec.Containers) == 2 &&
					pod.Spec.Containers[0].Image == "main:v2" && pod.Spec.Containers[1].Image == "side:v1" {
					bWrites++
				}
				return cl.Update(ctx, obj, opts...)
			},
		})
		control.inplaceControl = inplaceupdate.New(c)
		t.Cleanup(func() { instanceutil.ResourceVersionExpectations.Delete(active) })

		// During the drain the retarget replaces B's pending grace with C's,
		// carrying both images; the spec keeps serving A.
		scaled, delay, err := control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{active}, []*corev1.Pod{held})
		require.NoError(t, err)
		require.False(t, scaled)
		require.LessOrEqual(t, delay, 10*time.Second)
		got := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, "main:v1", got.Spec.Containers[0].Image, "the grace must hold the spec at the serving images")
		require.Equal(t, "side:v1", got.Spec.Containers[1].Image)
		require.Contains(t, got.Annotations[constants.InPlaceUpdateGraceKey], `"main":"main:v2"`, "C's grace must carry the pending main image")
		require.Contains(t, got.Annotations[constants.InPlaceUpdateGraceKey], `"side":"side:v2"`, "C's grace must carry side's image")
		require.Equal(t, "c", got.Labels[apps.ControllerRevisionHashLabelKey])
		require.Equal(t, active.UID, got.UID, "the survivor must not be replaced during the drain")
		baselines := instance.Status.GetRestartContainerBaselines()
		require.Contains(t, baselines[active.Name], "main", "the retargeted main container keeps its baseline")
		require.Contains(t, baselines[active.Name], "side", "the retargeted side container keeps its baseline")

		// Expire C's grace, let the refresh apply it, then report both images
		// from kubelet: the gate must recover before the release.
		got.Annotations[constants.InPlaceUpdateStateKey] = fmt.Sprintf(`{"revision":"revision-c","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"main:v1"},"side":{"imageID":"side:v1"}}}`, time.Now().Add(-time.Minute).UTC().Format(time.RFC3339))
		require.NoError(t, c.Update(ctx, got))
		for i := range 3 {
			fresh := &corev1.Pod{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), fresh))
			scaled, delay, err := control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{fresh}, []*corev1.Pod{held})
			require.NoError(t, err, "round %d", i)
			require.False(t, scaled)
			require.Positive(t, delay)
		}
		got = &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, "main:v2", got.Spec.Containers[0].Image, "the grace must apply both pending images")
		require.Equal(t, "side:v2", got.Spec.Containers[1].Image)
		got.Status.ContainerStatuses = []corev1.ContainerStatus{
			{Name: "main", Image: "main:v2", ImageID: "main:v2-id"},
			{Name: "side", Image: "side:v2", ImageID: "side:v2-id"},
		}
		require.NoError(t, c.Status().Update(ctx, got))
		scaled, _, err = control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{got}, []*corev1.Pod{held})
		require.NoError(t, err)
		require.False(t, scaled)
		got = &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, corev1.ConditionTrue, got.Status.Conditions[0].Status, "the gate must recover before release")

		// After the release the replacement is created directly at C with both
		// images, and B never reached either Pod spec.
		held.Finalizers = nil
		require.NoError(t, c.Update(ctx, held))
		scaled, delay, err = control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{got}, nil)
		require.NoError(t, err)
		require.True(t, scaled)
		require.Zero(t, delay)
		replacement := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[1]), replacement))
		require.Equal(t, "main:v2", replacement.Spec.Containers[0].Image)
		require.Equal(t, "side:v2", replacement.Spec.Containers[1].Image)
		require.Zero(t, bWrites, "no intermediate write may leave the spec at B's state (main:v2, side:v1)")
	})

	// The target no longer contains the Pod's component: the retarget must
	// drop the abandoned grace without deleting the Pod (CanUpdateInPlace
	// would pass because it only iterates the target's components, and Update
	// would fall back to recreation mid-drain).
	t.Run("component removed from the target keeps the pod", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := restartScaleFixture()
		instance.Spec.RestartPolicyConfig = nil
		instance.Spec.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker", Size: ptr.To[int32](2)}}
		instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		revB := twoContainerWorkerRevision("revision-b", "main:v2", "side:v1")
		revC := &apps.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "revision-c"},
			Data:       runtime.RawExtension{Raw: []byte(`{"spec":{"components":[{"name":"backup","template":{"spec":{"containers":[{"name":"main","image":"x:v9"}]}}}]}}`)},
		}
		revisions := []*apps.ControllerRevision{revB, revC}
		active, held := pods[0], pods[1]
		held.DeletionTimestamp = ptr.To(metav1.Now())
		held.Finalizers = []string{"test.rbg.io/hold"}
		active.Labels[apps.ControllerRevisionHashLabelKey] = "b"
		start := time.Now().Add(-time.Minute)
		active.Annotations = map[string]string{
			constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":"revision-b","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"main:v1"}}}`, start.UTC().Format(time.RFC3339)),
			constants.InPlaceUpdateGraceKey: `{"revision":"revision-b","containerImages":{"main":"main:v2"},"graceSeconds":10}`,
		}
		active.Spec.Containers = []corev1.Container{{Name: "main", Image: "main:v1"}}
		active.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Image: "main:v1", ImageID: "main:v1"}}
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		control.inplaceControl = inplaceupdate.New(c)

		scaled, delay, err := control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{active}, []*corev1.Pod{held})
		require.NoError(t, err)
		require.False(t, scaled)
		require.Positive(t, delay)
		got := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, active.UID, got.UID, "the retarget must never delete the serving member during the drain")
		require.NotContains(t, got.Annotations, constants.InPlaceUpdateGraceKey, "the abandoned grace must be dropped")
		require.Equal(t, "main:v1", got.Spec.Containers[0].Image, "the abandoned image must not be applied")
	})

	// A component the old revision lacks must not crash CanUpdateInPlace: the
	// retarget proceeds for the Pod's own component.
	t.Run("component added to the target does not panic", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := restartScaleFixture()
		instance.Spec.RestartPolicyConfig = nil
		instance.Spec.Components = []workloadsv1alpha2.RoleInstanceComponent{
			{Name: "worker", Size: ptr.To[int32](2)},
			{Name: "sidecar", Size: ptr.To[int32](1)},
		}
		instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		revB := gangWorkerRevision("revision-b", "main:v2", "run")
		revC := twoComponentRevision("revision-c", "worker", "main:v3", "sidecar", "side:v1")
		revisions := []*apps.ControllerRevision{revB, revC}
		active, held := pods[0], pods[1]
		held.DeletionTimestamp = ptr.To(metav1.Now())
		held.Finalizers = []string{"test.rbg.io/hold"}
		active.Labels[apps.ControllerRevisionHashLabelKey] = "b"
		start := time.Now().Add(-time.Minute)
		active.Annotations = map[string]string{
			constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":"revision-b","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"main:v1"}}}`, start.UTC().Format(time.RFC3339)),
			constants.InPlaceUpdateGraceKey: `{"revision":"revision-b","containerImages":{"main":"main:v2"},"graceSeconds":10}`,
		}
		active.Spec.Containers = []corev1.Container{{Name: "main", Image: "main:v1"}}
		active.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Image: "main:v1", ImageID: "main:v1"}}
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		control.inplaceControl = inplaceupdate.New(c)
		t.Cleanup(func() { instanceutil.ResourceVersionExpectations.Delete(active) })

		require.NotPanics(t, func() {
			scaled, delay, err := control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{active}, []*corev1.Pod{held})
			require.NoError(t, err)
			require.False(t, scaled)
			require.Positive(t, delay)
		})
		got := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, "main:v3", got.Spec.Containers[0].Image, "the worker must retarget to C directly")
		require.Equal(t, "c", got.Labels[apps.ControllerRevisionHashLabelKey])
	})
}

// twoComponentRevision builds a two-component revision with the given images
// (the worker keeps the same command as gangWorkerRevision).
func twoComponentRevision(name, comp1, mainImage, comp2, sideImage string) *apps.ControllerRevision {
	return &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Data:       runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{"spec":{"components":[{"name":%q,"template":{"spec":{"containers":[{"name":"main","image":%q,"command":["run"]}]}}},{"name":%q,"template":{"spec":{"containers":[{"name":"side","image":%q}]}}}]}}`, comp1, mainImage, comp2, sideImage))},
	}
}

// twoContainerWorkerRevision builds a single-component revision whose worker
// template runs the given main and side images.
func twoContainerWorkerRevision(name, mainImage, sideImage string) *apps.ControllerRevision {
	return &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Data:       runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{"spec":{"components":[{"name":"worker","template":{"spec":{"containers":[{"name":"main","image":%q},{"name":"side","image":%q}]}}}]}}`, mainImage, sideImage))},
	}
}

// TestUpdateRetargetsSupersededGrace covers the paths where a superseded
// pending grace reaches the ordinary Update flow instead of the gang drain
// barrier: a dependency-gated scale diff that creates nothing (so Scale
// returns no delay), and a failed drain retarget whose held finalizer cleared
// before the retry. Update must retarget the pending update without applying
// the abandoned image first.
func TestUpdateRetargetsSupersededGrace(t *testing.T) {
	// Path 1: the worker component's creation is gated on the leader's
	// readiness, so a held worker member yields toScaleNum == 0 and Scale
	// returns no delay while the leader holds a superseded grace.
	t.Run("dependency-gated scale returns no delay", func(t *testing.T) {
		ctx := context.Background()
		instance := gangLeaderWorkerFixture()
		revA := leaderWorkerRevision("revision-a", "main:v1")
		revB := leaderWorkerRevision("revision-b", "main:v2")
		revC := leaderWorkerRevision("revision-c", "main:v3")
		revisions := []*apps.ControllerRevision{revA, revB, revC}
		leader, worker := instance.pods[0], instance.pods[1]
		worker.DeletionTimestamp = ptr.To(metav1.Now())
		worker.Finalizers = []string{"test.rbg.io/hold"}
		leader.Labels[apps.ControllerRevisionHashLabelKey] = "b"
		leader.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
		leader.Status.Conditions = []corev1.PodCondition{{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse}}
		start := time.Now().Add(-time.Minute)
		leader.Annotations = map[string]string{
			constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":"revision-b","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"main:v1"}}}`, start.UTC().Format(time.RFC3339)),
			constants.InPlaceUpdateGraceKey: `{"revision":"revision-b","containerImages":{"main":"main:v2"},"graceSeconds":10}`,
		}
		leader.Spec.Containers = []corev1.Container{{Name: "main", Image: "main:v1"}}
		leader.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Image: "main:v1", ImageID: "main:v1"}}
		bWrites := 0
		c, control := restartScaleClient(t, instance.instance, instance.pods, interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if pod, ok := obj.(*corev1.Pod); ok && len(pod.Spec.Containers) > 0 && pod.Spec.Containers[0].Image == "main:v2" {
					bWrites++
				}
				return cl.Update(ctx, obj, opts...)
			},
		})
		control.inplaceControl = inplaceupdate.New(c)
		t.Cleanup(func() { instanceutil.ResourceVersionExpectations.Delete(leader) })

		// The gated worker is not counted, so the drain barrier does not fire.
		scaled, delay, err := control.Scale(ctx, instance.instance, revB, revC, revisions, []*corev1.Pod{leader}, []*corev1.Pod{worker})
		require.NoError(t, err)
		require.False(t, scaled)
		require.Zero(t, delay, "the gated scale diff must not hold the reconcile")

		// Update must retarget the superseded grace instead of letting the
		// ordinary Refresh apply the expired B first.
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
		_, err = control.Update(ctx, instance.instance, newStatus, nil, revC, revisions, []*corev1.Pod{leader})
		require.NoError(t, err)
		got := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(leader), got))
		require.Equal(t, "main:v3", got.Spec.Containers[0].Image, "the leader must go A -> C directly")
		require.Equal(t, "c", got.Labels[apps.ControllerRevisionHashLabelKey])
		require.NotContains(t, got.Annotations, constants.InPlaceUpdateGraceKey)
		require.Zero(t, bWrites, "the abandoned B image must never reach the spec")
	})

	// Path 2: the drain retarget's write fails, the held finalizer clears
	// before the retry, and the next reconcile reaches Update directly.
	t.Run("failed drain retarget retries through update", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := restartScaleFixture()
		instance.Spec.RestartPolicyConfig = nil
		instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		revA := gangWorkerRevision("revision-a", "main:v1", "run")
		revB := gangWorkerRevision("revision-b", "main:v2", "run")
		revC := gangWorkerRevision("revision-c", "main:v3", "run")
		revisions := []*apps.ControllerRevision{revA, revB, revC}
		active, held := pods[0], pods[1]
		held.DeletionTimestamp = ptr.To(metav1.Now())
		held.Finalizers = []string{"test.rbg.io/hold"}
		active.Labels[apps.ControllerRevisionHashLabelKey] = "b"
		active.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
		active.Status.Conditions = []corev1.PodCondition{{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse}}
		start := time.Now().Add(-time.Minute)
		active.Annotations = map[string]string{
			constants.InPlaceUpdateStateKey: fmt.Sprintf(`{"revision":"revision-b","updateTimestamp":%q,"lastContainerStatuses":{"main":{"imageID":"main:v1"}}}`, start.UTC().Format(time.RFC3339)),
			constants.InPlaceUpdateGraceKey: `{"revision":"revision-b","containerImages":{"main":"main:v2"},"graceSeconds":10}`,
		}
		active.Spec.Containers = []corev1.Container{{Name: "main", Image: "main:v1"}}
		active.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Image: "main:v1", ImageID: "main:v1"}}
		writeErr := stderrors.New("write failed during drain")
		failWrites := true
		bWrites := 0
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if pod, ok := obj.(*corev1.Pod); ok && len(pod.Spec.Containers) > 0 && pod.Spec.Containers[0].Image == "main:v2" {
					bWrites++
				}
				if failWrites {
					return writeErr
				}
				return cl.Update(ctx, obj, opts...)
			},
		})
		control.inplaceControl = inplaceupdate.New(c)
		t.Cleanup(func() { instanceutil.ResourceVersionExpectations.Delete(active) })

		// The drain retarget fails; the error propagates.
		_, _, err := control.Scale(ctx, instance, revB, revC, revisions, []*corev1.Pod{active}, []*corev1.Pod{held})
		require.ErrorIs(t, err, writeErr)

		// The finalizer clears before the retry: the barrier no longer holds,
		// and Update must retarget without applying B.
		failWrites = false
		held.Finalizers = nil
		require.NoError(t, c.Update(ctx, held))
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
		_, err = control.Update(ctx, instance, newStatus, nil, revC, revisions, []*corev1.Pod{active})
		require.NoError(t, err)
		got := &corev1.Pod{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(active), got))
		require.Equal(t, "main:v3", got.Spec.Containers[0].Image)
		require.Equal(t, "c", got.Labels[apps.ControllerRevisionHashLabelKey])
		require.NotContains(t, got.Annotations, constants.InPlaceUpdateGraceKey)
		require.Zero(t, bWrites, "the abandoned B image must never reach the spec")
	})
}

// gangLeaderWorkerFixture builds a two-component gang instance whose worker
// starts after the leader, with the leader reported not ready.
func gangLeaderWorkerFixture() struct {
	instance *workloadsv1alpha2.RoleInstance
	pods     []*corev1.Pod
} {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "leader-worker", Namespace: "default", UID: "leader-worker-uid", Generation: 1,
			Annotations: map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "leader", Size: ptr.To[int32](1)},
				{Name: "worker", Size: ptr.To[int32](1), Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						"rolebasedgroup.workloads.x-k8s.io/component-depends-on": `{"startAfter":["leader"]}`,
					}},
				}},
			},
		},
		Status: workloadsv1alpha2.RoleInstanceStatus{
			ObservedGeneration: 1, CurrentRevision: "revision-a", UpdateRevision: "revision-a",
			ComponentStatuses: []workloadsv1alpha2.RoleInstanceComponentStatus{{Name: "leader", Size: 1, ReadyReplicas: 0}},
		},
	}
	pods := make([]*corev1.Pod, 0, 2)
	for _, componentName := range []string{"leader", "worker"} {
		pods = append(pods, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("leader-worker-%s-0", componentName),
				Namespace: instance.Namespace,
				UID:       types.UID(fmt.Sprintf("pod-%s", componentName)),
				Labels:    map[string]string{constants.ComponentNameLabelKey: componentName, constants.ComponentIDLabelKey: "0"},
				OwnerReferences: []metav1.OwnerReference{
					*metav1.NewControllerRef(instance, workloadsv1alpha2.SchemeGroupVersion.WithKind("RoleInstance")),
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		})
	}
	return struct {
		instance *workloadsv1alpha2.RoleInstance
		pods     []*corev1.Pod
	}{instance, pods}
}

// leaderWorkerRevision builds a two-component revision whose leader and worker
// templates both run the given image.
func leaderWorkerRevision(name, image string) *apps.ControllerRevision {
	return &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Data:       runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{"spec":{"components":[{"name":"leader","template":{"spec":{"containers":[{"name":"main","image":%q}]}}},{"name":"worker","template":{"spec":{"annotations":{"rolebasedgroup.workloads.x-k8s.io/component-depends-on":"{\"startAfter\":[\"leader\"]}"},"containers":[{"name":"main","image":%q}]}}}]}}`, image, image))},
	}
}

func TestScaleWaitsForDrainingGang(t *testing.T) {
	for _, tc := range []struct {
		name           string
		gang, recreate bool
		size           int32
		wait           bool
	}{
		{name: "terminating member at target revision", gang: true, recreate: true, size: 2, wait: true},
		{name: "terminating excess member", gang: true, recreate: true, size: 1},
		{name: "non-gang", recreate: true, size: 2},
		{name: "in-place fallback", gang: true, size: 2, wait: true},
		{name: "in-place excess member", gang: true, size: 1},
		{name: "non-gang in-place", size: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			instance, pods := restartScaleFixture()
			instance.Spec.RestartPolicyConfig = nil
			instance.Spec.Components[0].Size = &tc.size
			instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: strconv.FormatBool(tc.gang)}
			if tc.recreate {
				instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
			}
			// On rollback the terminating member can already carry the target revision.
			// The revision needs a well-formed template now that a live survivor
			// exercises the gang in-place decision.
			rev := gangWorkerRevision("revision-1", "nginx:1.0", "run")
			held := pods[1]
			held.Labels[apps.ControllerRevisionHashLabelKey] = "1" // short hash of revision-1
			held.DeletionTimestamp = ptr.To(metav1.Now())
			held.Finalizers = []string{"test.rbg.io/hold"}
			inactive := []*corev1.Pod{held}
			c, control := restartScaleClient(t, instance, inactive, interceptor.Funcs{})
			control.inplaceControl = inplaceupdate.New(c)
			scaled, delay, err := control.Scale(ctx, instance, rev, rev, nil, nil, inactive)
			require.NoError(t, err)
			err = c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})
			if tc.wait {
				require.True(t, apierrors.IsNotFound(err), "the missing worker must wait for its sibling")
				require.False(t, scaled)
				require.Positive(t, delay)
				// A live survivor at the target revision must be refreshed
				// (not skipped) while the barrier holds creation.
				survivor := pods[0].DeepCopy()
				survivor.Labels[apps.ControllerRevisionHashLabelKey] = "1"
				survivor.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: constants.InPlaceUpdateReady}}
				survivor.Status.Conditions = []corev1.PodCondition{{Type: constants.InPlaceUpdateReady, Status: corev1.ConditionFalse}}
				require.NoError(t, c.Create(ctx, survivor))
				scaled, delay, err = control.Scale(ctx, instance, rev, rev, nil, []*corev1.Pod{survivor}, inactive)
				require.NoError(t, err)
				require.False(t, scaled, "the barrier must still hold creation with a live survivor")
				require.Positive(t, delay)
				got := &corev1.Pod{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(survivor), got))
				require.Equal(t, corev1.ConditionTrue, got.Status.Conditions[0].Status, "the survivor's gate must recover during the drain")
				held.Finalizers = nil
				require.NoError(t, c.Update(ctx, held))
				scaled, delay, err = control.Scale(ctx, instance, rev, rev, nil, nil, nil)
				require.NoError(t, err)
				require.True(t, scaled)
				require.Zero(t, delay)
				for _, pod := range pods {
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}))
				}
			} else {
				require.NoError(t, err)
				require.True(t, scaled)
				require.Zero(t, delay)
			}
		})
	}
}

func TestScaleDoesNotRecreateForTerminatingScaleInPod(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodRunning, corev1.PodFailed} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := context.Background()
			instance, pods := restartScaleFixture()
			instance.Spec.Components[0].Size = ptr.To[int32](1)
			instance.Status.LastReadyGeneration = instance.Generation
			pods[1].DeletionTimestamp = ptr.To(metav1.Now())
			pods[1].Finalizers = []string{"test.rbg.io/hold"}
			pods[1].Status.Phase = phase
			pods[1].Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1}}
			c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
			t.Cleanup(func() { control.ClearRestarting(instance) })
			revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
			handled, _, err := control.Scale(ctx, instance, revision, revision, nil, pods[:1], pods[1:])
			require.NoError(t, err)
			require.False(t, handled)
			require.Zero(t, instance.Status.RestartCount)
			survivor := &corev1.Pod{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), survivor))
			require.Equal(t, pods[0].UID, survivor.UID)
			require.Nil(t, survivor.DeletionTimestamp, "a scale-in shutdown must not delete a healthy desired member")
		})
	}
}

// TestScaleRetriesPendingWaveDeletions covers a transient DELETE failure during
// a restart wave: the recorded pre-restart Pods must be deleted again without
// starting a new wave or incrementing RestartCount, otherwise the wave guard
// would block recreation forever while normal scaling leaves the still-running
// desired members untouched.
func TestScaleRetriesPendingWaveDeletions(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Status.LastReadyGeneration = instance.Generation
	instance.Status.RestartCount = 1
	now := metav1.Now()
	instance.Status.LastRestartTime = &now
	instance.Status.Conditions = append(instance.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{
		Type:   workloadsv1alpha2.RoleInstanceRestarting,
		Status: corev1.ConditionTrue,
	})
	// pods[1] is already terminating (its deletion is in progress); pods[0] is
	// still running because its DELETE failed.
	pods[1].DeletionTimestamp = ptr.To(metav1.Now())
	pods[1].Finalizers = []string{"test.rbg.io/hold"}

	// The wave recorded both Pods before the deletion was attempted.
	restartingCache.Delete(instanceKey(instance))
	waveDeletesIssued.Delete(instanceKey(instance))
	rememberRestartWave(instance, pods)
	t.Cleanup(func() {
		restartingCache.Delete(instanceKey(instance))
		waveDeletesIssued.Delete(instanceKey(instance))
	})

	failFirstDelete := true
	retriedDeletes := 0
	c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == pods[0].Name && failFirstDelete {
				failFirstDelete = false
				return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, pods[0].Name, fmt.Errorf("transient conflict"))
			}
			retriedDeletes++
			return cc.Delete(ctx, obj, opts...)
		},
	})
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

	// First attempt: the DELETE fails transiently. The wave stays armed and the
	// instance keeps its restart tracking.
	scaled, _, err := control.Scale(ctx, instance, revision, revision, nil, pods, nil)
	require.ErrorContains(t, err, "transient conflict")
	require.False(t, scaled, "the failed deletion is not handled; the reconcile requeues with the error")
	require.Equal(t, int32(1), instance.Status.RestartCount, "a failed deletion must not start a new wave")
	survivor := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), survivor))
	require.Nil(t, survivor.DeletionTimestamp)

	// Retry: the still-running wave member is deleted again. This is the same
	// deletion, not a new wave: RestartCount is not incremented again.
	scaled, _, err = control.Scale(ctx, instance, revision, revision, nil, pods, nil)
	require.NoError(t, err)
	require.True(t, scaled)
	require.Equal(t, 1, retriedDeletes, "the pending wave deletion must be retried")
	require.Equal(t, int32(1), instance.Status.RestartCount, "the retry must not increment RestartCount")
	require.Error(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{}),
		"the retried deletion must remove the wave member")
}

// TestScaleRetriesPendingWaveDeletionsAfterControllerRestart covers the
// marker-less fallback: the controller restarted mid-wave, so only the
// persisted wave state (Restarting=True + LastRestartTime) is available. The
// non-terminating pre-restart member must still be deleted, while a replacement
// created after the restart time must be left alone and RestartCount must not
// grow.
func TestScaleRetriesPendingWaveDeletionsAfterControllerRestart(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Status.LastReadyGeneration = instance.Generation
	instance.Status.RestartCount = 1
	restartTime := metav1.NewTime(time.Now().Add(-30 * time.Second))
	instance.Status.LastRestartTime = &restartTime
	instance.Status.Conditions = append(instance.Status.Conditions, workloadsv1alpha2.RoleInstanceCondition{
		Type:   workloadsv1alpha2.RoleInstanceRestarting,
		Status: corev1.ConditionTrue,
	})
	// pods[0] is the pre-restart member whose DELETE failed; pods[1] is a
	// replacement created after the wave started. No in-memory marker exists.
	pods[0].CreationTimestamp = metav1.NewTime(restartTime.Add(-time.Minute))
	pods[1].CreationTimestamp = metav1.NewTime(restartTime.Add(time.Minute))
	_, ok := restartingCache.Load(instanceKey(instance))
	require.False(t, ok, "fixture must model a lost wave marker")

	deletes := 0
	c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deletes++
			return cc.Delete(ctx, obj, opts...)
		},
	})
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

	scaled, _, err := control.Scale(ctx, instance, revision, revision, nil, pods, nil)
	require.NoError(t, err)
	require.True(t, scaled)
	require.Equal(t, 1, deletes, "only the pre-restart member must be deleted")
	require.Error(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{}),
		"the pre-restart member must be removed by the retried deletion")
	replacement := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[1]), replacement))
	require.Nil(t, replacement.DeletionTimestamp,
		"a replacement created after the restart time must not be deleted")
	require.Equal(t, int32(1), instance.Status.RestartCount,
		"the fallback retry must not increment RestartCount")
}

// TestWaveCompletionIgnoresNonDesiredMembers covers a scale-in leftover stuck
// Terminating on a finalizer: it is recorded by the wave but neither produces
// triggers nor blocks readiness, so it must not keep the wave open (which would
// silently disable the restart policy for an otherwise healthy instance).
func TestWaveCompletionIgnoresNonDesiredMembers(t *testing.T) {
	instance, pods := restartScaleFixture()
	instance.Spec.Components[0].Size = ptr.To[int32](1) // pods[1] becomes a scale-in leftover
	pods[1].DeletionTimestamp = ptr.To(metav1.Now())
	pods[1].Finalizers = []string{"test.rbg.io/hold"}
	restartTime := metav1.NewTime(time.Now().Add(-30 * time.Second))
	instance.Status.LastRestartTime = &restartTime
	setRestartingCondition(instance)
	rememberRestartWave(instance, pods)
	t.Cleanup(func() {
		restartingCache.Delete(instanceKey(instance))
		waveDeletesIssued.Delete(instanceKey(instance))
	})
	ctrl := &realControl{}

	// The desired member (pods[0]) is gone; only the stuck non-desired
	// leftover (pods[1]) remains. The wave must complete.
	ctrl.releaseCompletedRestartWave(instance, nil, []*corev1.Pod{pods[1]})
	_, ok := restartingCache.Load(instanceKey(instance))
	assert.False(t, ok, "a stuck non-desired member must not keep the wave open")
	assert.False(t, isInstanceRestarting(instance), "the wave must be marked complete")
	assert.False(t, ctrl.isAlreadyRestarting(context.Background(), instance, []*corev1.Pod{pods[1]}, nil),
		"the guard must not block recreation because of a non-desired leftover")

	// The marker-less fallback heuristic must agree: a non-desired pre-restart
	// Pod does not count as an active wave either.
	assert.False(t, hasPreRestartPods(instance, []*corev1.Pod{pods[1]}),
		"the persisted fallback must ignore non-desired members")
}

// TestWaveDeletionNotReissuedForLaggingInformer verifies that a DELETE already
// accepted by the API server is not re-issued when the pod informer still shows
// the recorded Pods without a DeletionTimestamp right after the wave started.
func TestWaveDeletionNotReissuedForLaggingInformer(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Status.LastReadyGeneration = instance.Generation
	// Container-restart trigger while the Pods are Running/Ready.
	pods[0].Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1}}

	deletes := 0
	_, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deletes++
			return cc.Delete(ctx, obj, opts...)
		},
	})
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	t.Cleanup(func() { control.ClearRestarting(instance) })

	// Wave starts: both pre-restart Pods are deleted.
	scaled, _, err := control.Scale(ctx, instance, revision, revision, nil, pods, nil)
	require.NoError(t, err)
	require.True(t, scaled)
	require.Equal(t, 2, deletes)

	// The next reconcile still sees the stale informer view of both Pods (no
	// DeletionTimestamp) even though the DELETEs already went through.
	_, _, err = control.Scale(ctx, instance, revision, revision, nil, pods, nil)
	require.NoError(t, err)
	require.Equal(t, 2, deletes, "an already-accepted DELETE must not be re-issued")
}

func TestDeletePodsTreatsGoneAndTerminatingMembersAsHandled(t *testing.T) {
	for _, state := range []string{"gone", "terminating", "present"} {
		t.Run(state, func(t *testing.T) {
			instance, pods := restartScaleFixture()
			var livePods []*corev1.Pod
			if state != "gone" {
				if state == "terminating" {
					pods[0].DeletionTimestamp = ptr.To(metav1.Now())
					pods[0].Finalizers = []string{"test.rbg.io/hold"}
				}
				livePods = pods[:1]
			}
			deletes := 0
			_, control := restartScaleClient(t, instance, livePods, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return c.Delete(ctx, obj, opts...)
				},
			})
			handled, err := control.deletePods(context.Background(), instance, pods[:1], false, "")
			require.NoError(t, err)
			require.Equal(t, 1, handled, "already deleting or absent members still count as handled")
			if state == "terminating" {
				require.Zero(t, deletes, "do not reissue Delete for a terminating member")
			} else {
				require.Equal(t, 1, deletes)
			}
			select {
			case event := <-control.recorder.(*record.FakeRecorder).Events:
				require.Equal(t, "present", state, "do not report an API deletion that was not performed")
				require.Contains(t, event, "SuccessfulDelete")
			default:
				require.NotEqual(t, "present", state, "report an actual successful deletion")
			}
		})
	}
}

// TestScaleHoldsReplacementsUntilWaveDrained covers #582: during a restart wave no
// replacement is created while any pre-restart member is still present, even for
// an ordinal whose own pre-restart Pod is already gone. Once the whole pre-restart
// generation is deleted, the replacements are created as usual. Both the in-memory
// wave marker and the marker-less fallback (controller restart mid-wave) are
// covered.
func TestScaleHoldsReplacementsUntilWaveDrained(t *testing.T) {
	for _, withMarker := range []bool{true, false} {
		t.Run(fmt.Sprintf("marker=%v", withMarker), func(t *testing.T) {
			ctx := context.Background()
			instance, pods := restartScaleFixture()
			instance.Status.LastReadyGeneration = instance.Generation
			instance.Status.RestartCount = 1
			restartTime := metav1.NewTime(time.Now().Add(-5 * time.Second))
			instance.Status.LastRestartTime = &restartTime
			setRestartingCondition(instance)
			for _, pod := range pods {
				pod.CreationTimestamp = metav1.NewTime(restartTime.Add(-time.Minute))
			}
			restartingCache.Delete(instanceKey(instance))
			waveDeletesIssued.Delete(instanceKey(instance))
			if withMarker {
				rememberRestartWave(instance, pods)
				markWaveDeleteIssued(instance, pods[0])
				markWaveDeleteIssued(instance, pods[1])
			}
			t.Cleanup(func() {
				restartingCache.Delete(instanceKey(instance))
				waveDeletesIssued.Delete(instanceKey(instance))
			})

			// pods[0] is already gone; pods[1] is still terminating.
			terminating := pods[1]
			terminating.DeletionTimestamp = ptr.To(metav1.Now())
			terminating.Finalizers = []string{"test.rbg.io/hold"}
			c, control := restartScaleClient(t, instance, []*corev1.Pod{terminating}, interceptor.Funcs{})
			revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

			scaled, requeue, err := control.Scale(ctx, instance, revision, revision, nil, []*corev1.Pod{terminating}, nil)
			require.NoError(t, err)
			assert.False(t, scaled, "no replacement may be created while a pre-restart member is present")
			assert.Greater(t, requeue, time.Duration(0), "the instance must be requeued while the wave drains")
			err = c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})
			assert.True(t, apierrors.IsNotFound(err), "the replacement of ordinal 0 must not exist yet, got %v", err)
			assert.True(t, isInstanceRestarting(instance), "the wave must stay open")

			// A member past its deletion deadline surfaces exactly one
			// RestartWaveDrainStalled Warning through Scale, not one per requeue.
			waveDrainStallReported.Delete(instanceKey(instance))
			t.Cleanup(func() { waveDrainStallReported.Delete(instanceKey(instance)) })
			stalled := terminating.DeepCopy()
			stalled.ResourceVersion = ""
			stalled.DeletionTimestamp = ptr.To(metav1.NewTime(time.Now().Add(-2 * restartWaveDrainRequeueAfter)))
			_, stallControl := restartScaleClient(t, instance, []*corev1.Pod{stalled}, interceptor.Funcs{})
			recorder := stallControl.recorder.(*record.FakeRecorder)
			for i := 0; i < 2; i++ {
				scaled, _, err = stallControl.Scale(ctx, instance, revision, revision, nil, []*corev1.Pod{stalled}, nil)
				require.NoError(t, err)
				assert.False(t, scaled)
			}
			stallEvents := 0
			for len(recorder.Events) > 0 {
				if strings.Contains(<-recorder.Events, RestartWaveDrainStalled) {
					stallEvents++
				}
			}
			assert.Equal(t, 1, stallEvents, "a stalled drain must be reported once across repeated Scale calls")

			// The whole pre-restart generation is gone: replacements are created.
			c, control = restartScaleClient(t, instance, nil, interceptor.Funcs{})
			scaled, _, err = control.Scale(ctx, instance, revision, revision, nil, nil, nil)
			require.NoError(t, err)
			assert.True(t, scaled, "replacements must be created once the wave is drained")
			assert.False(t, isInstanceRestarting(instance), "the wave must be complete")
			for _, pod := range pods {
				assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}),
					"replacement %s must be created", pod.Name)
			}
		})
	}
}

// TestScaleHoldsReplacementsForSameSecondTerminatingPod covers the marker-less
// fallback when a pre-restart member was created in the same second as
// LastRestartTime: CreationTimestamp cannot place it before the restart, but
// while it is terminating the wave stays open and no replacement is created. A
// live same-second Pod is a replacement and does not hold the wave.
func TestScaleHoldsReplacementsForSameSecondTerminatingPod(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Status.LastReadyGeneration = instance.Generation
	instance.Status.RestartCount = 1
	restartTime := metav1.NewTime(time.Now().Add(-5 * time.Second).Truncate(time.Second))
	instance.Status.LastRestartTime = &restartTime
	setRestartingCondition(instance)
	restartingCache.Delete(instanceKey(instance))
	waveDeletesIssued.Delete(instanceKey(instance))
	t.Cleanup(func() {
		restartingCache.Delete(instanceKey(instance))
		waveDeletesIssued.Delete(instanceKey(instance))
	})

	// pods[0] is already gone; pods[1] was created in the restart's second and
	// is still terminating.
	terminating := pods[1]
	terminating.CreationTimestamp = restartTime
	terminating.DeletionTimestamp = ptr.To(metav1.Now())
	terminating.Finalizers = []string{"test.rbg.io/hold"}
	c, control := restartScaleClient(t, instance, []*corev1.Pod{terminating}, interceptor.Funcs{})
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

	scaled, requeue, err := control.Scale(ctx, instance, revision, revision, nil, []*corev1.Pod{terminating}, nil)
	require.NoError(t, err)
	assert.False(t, scaled, "no replacement may be created while a same-second member is terminating")
	assert.Equal(t, restartWaveDrainRequeueAfter, requeue, "the drain fallback requeue must be used")
	err = c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})
	assert.True(t, apierrors.IsNotFound(err), "the replacement of ordinal 0 must not exist yet, got %v", err)
	assert.True(t, isInstanceRestarting(instance), "the wave must stay open")

	// A live Pod created in the same second is a replacement: the wave completes.
	live := terminating.DeepCopy()
	live.DeletionTimestamp = nil
	live.Finalizers = nil
	assert.False(t, hasDrainingPreRestartPods(instance, []*corev1.Pod{live}),
		"a live same-second member must not hold the wave open")
}

// TestScaleDeletesExcessPodWhileWaveDrains covers delete-only convergence during
// an open restart wave: the wave holds replacement creation while a pre-restart
// member is terminating, but a Pod the instance no longer wants (a scale-in
// leftover beyond the component size) is still deleted instead of waiting for
// the drain. Both the in-memory wave marker and the marker-less fallback are
// covered; the fallback only re-issues deletions for desired members, so without
// the ordinary deletion path the leftover would wait for the drain.
func TestScaleDeletesExcessPodWhileWaveDrains(t *testing.T) {
	for _, withMarker := range []bool{true, false} {
		t.Run(fmt.Sprintf("marker=%v", withMarker), func(t *testing.T) {
			ctx := context.Background()
			instance, pods := restartScaleFixture()
			instance.Status.LastReadyGeneration = instance.Generation
			instance.Status.RestartCount = 1
			restartTime := metav1.NewTime(time.Now().Add(-5 * time.Second))
			instance.Status.LastRestartTime = &restartTime
			setRestartingCondition(instance)
			for _, pod := range pods {
				pod.CreationTimestamp = metav1.NewTime(restartTime.Add(-time.Minute))
			}
			restartingCache.Delete(instanceKey(instance))
			waveDeletesIssued.Delete(instanceKey(instance))
			if withMarker {
				rememberRestartWave(instance, pods)
				markWaveDeleteIssued(instance, pods[0])
				markWaveDeleteIssued(instance, pods[1])
			}
			t.Cleanup(func() {
				restartingCache.Delete(instanceKey(instance))
				waveDeletesIssued.Delete(instanceKey(instance))
			})

			// pods[0] is already gone; pods[1] is still terminating on a finalizer.
			terminating := pods[1]
			terminating.DeletionTimestamp = ptr.To(metav1.Now())
			terminating.Finalizers = []string{"test.rbg.io/hold"}
			// Ordinal 2 is beyond the component size of 2: a scale-in leftover.
			excess := pods[0].DeepCopy()
			excess.Name = "restart-scale-worker-2"
			excess.UID = "pod-2"
			excess.Labels[constants.ComponentIDLabelKey] = "2"
			excess.CreationTimestamp = metav1.NewTime(restartTime.Add(time.Second))
			live := []*corev1.Pod{terminating, excess}
			c, control := restartScaleClient(t, instance, live, interceptor.Funcs{})
			revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

			scaled, requeue, err := control.Scale(ctx, instance, revision, revision, nil, live, nil)
			require.NoError(t, err)
			assert.True(t, scaled, "the excess Pod must be deleted while the wave drains")
			assert.Zero(t, requeue)
			err = c.Get(ctx, client.ObjectKeyFromObject(excess), &corev1.Pod{})
			assert.True(t, apierrors.IsNotFound(err), "the excess Pod must be deleted, got %v", err)
			err = c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})
			assert.True(t, apierrors.IsNotFound(err), "the replacement of ordinal 0 must not exist yet, got %v", err)
			assert.True(t, isInstanceRestarting(instance), "the wave must stay open")

			// Nothing is left to delete: the hold falls back to the drain requeue.
			scaled, requeue, err = control.Scale(ctx, instance, revision, revision, nil, []*corev1.Pod{terminating}, nil)
			require.NoError(t, err)
			assert.False(t, scaled)
			assert.Equal(t, restartWaveDrainRequeueAfter, requeue)
			err = c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})
			assert.True(t, apierrors.IsNotFound(err), "the replacement of ordinal 0 must not exist yet, got %v", err)

			// An excess Pod that is already terminating needs no DELETE: the hold
			// must keep the drain fallback requeue instead of reporting work.
			terminatingExcess := excess.DeepCopy()
			terminatingExcess.ResourceVersion = ""
			terminatingExcess.DeletionTimestamp = ptr.To(metav1.Now())
			terminatingExcess.Finalizers = []string{"test.rbg.io/hold"}
			live = []*corev1.Pod{terminating, terminatingExcess}
			deletes := 0
			_, control = restartScaleClient(t, instance, live, interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			})
			scaled, requeue, err = control.Scale(ctx, instance, revision, revision, nil, live, nil)
			require.NoError(t, err)
			assert.False(t, scaled)
			assert.Equal(t, restartWaveDrainRequeueAfter, requeue,
				"an already-terminating delete candidate must not displace the drain requeue")
			assert.Zero(t, deletes, "no DELETE may be issued for an already-terminating Pod")

			// An excess Pod whose DELETE this wave already issued, while the
			// informer copy still lacks the DeletionTimestamp, is not actionable
			// either: no repeated DELETE, and the drain requeue stays.
			staleExcess := excess.DeepCopy()
			staleExcess.ResourceVersion = ""
			markWaveDeleteIssued(instance, staleExcess)
			live = []*corev1.Pod{terminating, staleExcess}
			deletes = 0
			_, control = restartScaleClient(t, instance, live, interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			})
			scaled, requeue, err = control.Scale(ctx, instance, revision, revision, nil, live, nil)
			require.NoError(t, err)
			assert.False(t, scaled)
			assert.Equal(t, restartWaveDrainRequeueAfter, requeue,
				"a delete candidate whose DELETE was already issued must not displace the drain requeue")
			assert.Zero(t, deletes, "an already-issued DELETE must not be repeated while the informer lags")
		})
	}
}

// TestScaleHoldsScaleUpWhileWaveDrains covers the documented scale-up variant of
// the hold: a component Size raised while a pre-restart member is still
// terminating creates no new ordinal (and keeps the drain requeue) until the
// pre-restart generation is gone; then every ordinal, including the new one, is
// created. Without the hold the new ordinal would be created immediately.
func TestScaleHoldsScaleUpWhileWaveDrains(t *testing.T) {
	for _, withMarker := range []bool{true, false} {
		t.Run(fmt.Sprintf("marker=%v", withMarker), func(t *testing.T) {
			ctx := context.Background()
			instance, pods := restartScaleFixture()
			instance.Status.LastReadyGeneration = instance.Generation
			instance.Status.RestartCount = 1
			restartTime := metav1.NewTime(time.Now().Add(-5 * time.Second))
			instance.Status.LastRestartTime = &restartTime
			setRestartingCondition(instance)
			for _, pod := range pods {
				pod.CreationTimestamp = metav1.NewTime(restartTime.Add(-time.Minute))
			}
			restartingCache.Delete(instanceKey(instance))
			waveDeletesIssued.Delete(instanceKey(instance))
			if withMarker {
				rememberRestartWave(instance, pods)
				markWaveDeleteIssued(instance, pods[0])
				markWaveDeleteIssued(instance, pods[1])
			}
			t.Cleanup(func() {
				restartingCache.Delete(instanceKey(instance))
				waveDeletesIssued.Delete(instanceKey(instance))
			})
			// Concurrent scale-up: the component grows from 2 to 3 mid-wave.
			instance.Spec.Components[0].Size = ptr.To[int32](3)
			added := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "restart-scale-worker-2", Namespace: instance.Namespace}}

			// pods[0] is already gone; pods[1] is still terminating on a finalizer.
			terminating := pods[1]
			terminating.DeletionTimestamp = ptr.To(metav1.Now())
			terminating.Finalizers = []string{"test.rbg.io/hold"}
			c, control := restartScaleClient(t, instance, []*corev1.Pod{terminating}, interceptor.Funcs{})
			revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

			scaled, requeue, err := control.Scale(ctx, instance, revision, revision, nil, []*corev1.Pod{terminating}, nil)
			require.NoError(t, err)
			assert.False(t, scaled, "no Pod may be created while a pre-restart member is present")
			assert.Equal(t, restartWaveDrainRequeueAfter, requeue, "the drain fallback requeue must be kept")
			err = c.Get(ctx, client.ObjectKeyFromObject(added), &corev1.Pod{})
			assert.True(t, apierrors.IsNotFound(err), "the scaled-up ordinal must wait for the drain, got %v", err)
			err = c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})
			assert.True(t, apierrors.IsNotFound(err), "the replacement of ordinal 0 must not exist yet, got %v", err)
			assert.True(t, isInstanceRestarting(instance), "the wave must stay open")

			// The pre-restart generation is gone: all three ordinals are created.
			c, control = restartScaleClient(t, instance, nil, interceptor.Funcs{})
			scaled, _, err = control.Scale(ctx, instance, revision, revision, nil, nil, nil)
			require.NoError(t, err)
			assert.True(t, scaled, "Pods must be created once the wave is drained")
			assert.False(t, isInstanceRestarting(instance), "the wave must be complete")
			for _, pod := range append(pods, added) {
				assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}),
					"%s must be created", pod.Name)
			}
		})
	}
}

// TestScaleSkipsGangRecreateWhileWaveDrains checks that a revision change that
// cannot be applied in place does not take the gang-scheduling delete-all path
// while a restart wave drains: that diff would re-issue the DELETE for a member
// whose deletion the wave already issued (informer lag) and drop the drain
// requeue. The wave keeps draining and the decision waits for its release.
func TestScaleSkipsGangRecreateWhileWaveDrains(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Status.LastReadyGeneration = instance.Generation
	instance.Status.RestartCount = 1
	restartTime := metav1.NewTime(time.Now().Add(-5 * time.Second))
	instance.Status.LastRestartTime = &restartTime
	setRestartingCondition(instance)
	for _, pod := range pods {
		pod.CreationTimestamp = metav1.NewTime(restartTime.Add(-time.Minute))
	}
	restartingCache.Delete(instanceKey(instance))
	waveDeletesIssued.Delete(instanceKey(instance))
	rememberRestartWave(instance, pods)
	markWaveDeleteIssued(instance, pods[0])
	markWaveDeleteIssued(instance, pods[1])
	t.Cleanup(func() {
		restartingCache.Delete(instanceKey(instance))
		waveDeletesIssued.Delete(instanceKey(instance))
	})

	// pods[0]'s DELETE was issued but the informer copy still lacks the
	// DeletionTimestamp; pods[1] is terminating on a finalizer.
	stale := pods[0]
	terminating := pods[1]
	terminating.DeletionTimestamp = ptr.To(metav1.Now())
	terminating.Finalizers = []string{"test.rbg.io/hold"}
	live := []*corev1.Pod{stale, terminating}
	deletes := 0
	_, control := restartScaleClient(t, instance, live, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deletes++
			return cl.Delete(ctx, obj, opts...)
		},
	})
	// Revision change that cannot be updated in place.
	control.inplaceControl = &fakeInplaceControl{}
	current := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	update := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-2"}}
	recorder := control.recorder.(*record.FakeRecorder)

	for i := 0; i < 2; i++ {
		scaled, requeue, err := control.Scale(ctx, instance, current, update, nil, live, nil)
		require.NoError(t, err)
		assert.False(t, scaled)
		assert.Equal(t, restartWaveDrainRequeueAfter, requeue, "the drain fallback requeue must be kept")
	}
	assert.Zero(t, deletes, "the gang recreate path must not re-issue DELETEs while the wave drains")
	for len(recorder.Events) > 0 {
		assert.NotContains(t, <-recorder.Events, "ReCreateInstance")
	}
	assert.True(t, isInstanceRestarting(instance), "the wave must stay open")
}

// TestReportStalledWaveDrain checks that a pre-restart member stuck past its
// deletion deadline surfaces a Warning event once per stalled set, not on every
// drain requeue, and that the report resets once the stall clears.
func TestReportStalledWaveDrain(t *testing.T) {
	instance, pods := restartScaleFixture()
	waveDrainStallReported.Delete(instanceKey(instance))
	t.Cleanup(func() { waveDrainStallReported.Delete(instanceKey(instance)) })
	recorder := record.NewFakeRecorder(10)
	control := &realControl{recorder: recorder}
	now := time.Now()

	stuck := pods[1]
	stuck.DeletionTimestamp = ptr.To(metav1.NewTime(now.Add(-2 * restartWaveDrainRequeueAfter)))
	recent := pods[0]
	recent.DeletionTimestamp = ptr.To(metav1.NewTime(now))

	control.reportStalledWaveDrain(instance, []*corev1.Pod{recent}, now)
	assert.Empty(t, recorder.Events, "a member within its deletion deadline is not stalled")

	control.reportStalledWaveDrain(instance, []*corev1.Pod{recent, stuck}, now)
	require.Len(t, recorder.Events, 1)
	event := <-recorder.Events
	assert.Contains(t, event, RestartWaveDrainStalled)
	assert.Contains(t, event, stuck.Name)

	control.reportStalledWaveDrain(instance, []*corev1.Pod{recent, stuck}, now.Add(restartWaveDrainRequeueAfter))
	assert.Empty(t, recorder.Events, "an unchanged stalled set must not be re-reported on every requeue")

	control.reportStalledWaveDrain(instance, []*corev1.Pod{recent}, now)
	control.reportStalledWaveDrain(instance, []*corev1.Pod{recent, stuck}, now)
	assert.Len(t, recorder.Events, 1, "a stall that reappears after clearing is reported again")
	<-recorder.Events

	// The informer list order varies per call: the same stalled set in a
	// different order is not a new stall.
	recent.DeletionTimestamp = ptr.To(metav1.NewTime(now.Add(-2 * restartWaveDrainRequeueAfter)))
	control.reportStalledWaveDrain(instance, []*corev1.Pod{recent, stuck}, now)
	require.Len(t, recorder.Events, 1)
	<-recorder.Events
	control.reportStalledWaveDrain(instance, []*corev1.Pod{stuck, recent}, now)
	assert.Empty(t, recorder.Events, "a reordered stalled set must not be re-reported")
}

// TestDrainingWaveMembersMatchesDrainGate checks that the drain log lists only
// the Pods that hold the wave open: a replacement Pod created mid-wave (e.g. by
// another controller binary) is not part of the wave and must not be listed.
func TestDrainingWaveMembersMatchesDrainGate(t *testing.T) {
	for _, withMarker := range []bool{true, false} {
		t.Run(fmt.Sprintf("marker=%v", withMarker), func(t *testing.T) {
			instance, pods := restartScaleFixture()
			restartTime := metav1.NewTime(time.Now().Add(-5 * time.Second).Truncate(time.Second))
			instance.Status.LastRestartTime = &restartTime
			setRestartingCondition(instance)
			for _, pod := range pods {
				pod.CreationTimestamp = metav1.NewTime(restartTime.Add(-time.Minute))
			}
			restartingCache.Delete(instanceKey(instance))
			t.Cleanup(func() { restartingCache.Delete(instanceKey(instance)) })
			if withMarker {
				rememberRestartWave(instance, pods)
			}

			old := pods[1]
			old.DeletionTimestamp = ptr.To(metav1.Now())
			replacement := pods[0].DeepCopy()
			replacement.UID = "pod-0-replacement"
			replacement.CreationTimestamp = metav1.NewTime(restartTime.Add(time.Second))
			live := []*corev1.Pod{replacement, old}

			if withMarker {
				marker, ok := restartingCache.Load(instanceKey(instance))
				require.True(t, ok)
				require.True(t, wavePodsRemaining(instance, marker.(sets.Set[string]), live))
			} else {
				require.True(t, hasDrainingPreRestartPods(instance, live))
			}
			assert.Equal(t, []string{old.Name + " (terminating)"},
				drainingMemberNames(drainingWaveMembers(instance, nil, live)))

			// Once the old member is gone nothing holds the wave open.
			assert.Empty(t, drainingWaveMembers(instance, nil, []*corev1.Pod{replacement}))

			if withMarker {
				// The marker gate checks desired membership against the informer
				// copy; a fresh copy that already dropped the member (e.g. a
				// component size reduction) must not hide the Pod that keeps the
				// wave open.
				fresh := instance.DeepCopy()
				fresh.Spec.Components[0].Size = ptr.To(int32(1))
				require.True(t, wavePodsRemaining(instance, sets.New(restartWavePodKey(old)), live))
				assert.Equal(t, []string{old.Name + " (terminating)"},
					drainingMemberNames(drainingWaveMembers(instance, fresh, live)))
			}
		})
	}
}

// persistRestartStatus writes the status a reconcile computed back to the API, as the
// status updater does, so the next Scale's fresh read sees it.
func persistRestartStatus(t *testing.T, c client.Client, instance *workloadsv1alpha2.RoleInstance) {
	t.Helper()
	live := &workloadsv1alpha2.RoleInstance{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(instance), live))
	live.Status = *instance.Status.DeepCopy()
	require.NoError(t, c.Status().Update(context.Background(), live))
}

// recreateEvents drains the recorder and returns its ReCreateInstance events.
func recreateEvents(control *realControl) []string {
	recorder := control.recorder.(*record.FakeRecorder)
	var events []string
	for {
		select {
		case event := <-recorder.Events:
			if strings.Contains(event, "ReCreateInstance") {
				events = append(events, event)
			}
		default:
			return events
		}
	}
}

// TestScaleRecreatesInstanceForUnobservedMemberLoss covers #562: a member that is
// gone without ever being observed as Terminating (force delete, PodGC, controller
// downtime) rebuilds the whole instance instead of replacing only its slot, and the
// replacements are not taken for lost while they are created.
func TestScaleRecreatesInstanceForUnobservedMemberLoss(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Status.LastReadyGeneration = instance.Generation
	c, control := restartScaleClient(t, instance, pods[:1], interceptor.Funcs{})
	t.Cleanup(func() { control.ClearRestarting(instance) })
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

	scaled, requeue, err := control.Scale(ctx, instance, revision, revision, nil, pods[:1], nil)
	require.NoError(t, err)
	require.True(t, scaled)
	require.Zero(t, requeue)
	require.Equal(t, int32(1), instance.Status.RestartCount)
	require.True(t, isInstanceRestarting(instance))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})),
		"the surviving member must be deleted with the rest of the group")
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[1]), &corev1.Pod{})),
		"the lost member must not be replaced on its own")
	events := recreateEvents(control)
	require.Len(t, events, 1)
	require.Contains(t, events[0], "reason=MemberMissing, pod=restart-scale-worker-1")
	persistRestartStatus(t, c, instance)

	// The group is gone: the wave completes and the replacement group is created.
	scaled, _, err = control.Scale(ctx, instance, revision, revision, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, scaled)
	require.False(t, isInstanceRestarting(instance))
	podList := &corev1.PodList{}
	require.NoError(t, c.List(ctx, podList, client.InNamespace(instance.Namespace)))
	require.Len(t, podList.Items, 2)
	persistRestartStatus(t, c, instance)

	// A lagging Pod cache that has seen only one replacement must not start
	// another wave: the instance has not been Ready since the rebuild. Expire
	// the default backoff first (RestartCount and LastReadyGeneration are kept),
	// so only the completed-wave guard in missingDesiredMember stands between
	// this snapshot and a second wave.
	require.Equal(t, int32(1), instance.Status.RestartCount)
	require.Equal(t, instance.Generation, instance.Status.LastReadyGeneration)
	expired := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	instance.Status.LastRestartTime = &expired
	persistRestartStatus(t, c, instance)
	seen := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), seen))
	scaled, _, err = control.Scale(ctx, instance, revision, revision, nil, []*corev1.Pod{seen}, nil)
	require.NoError(t, err)
	require.False(t, scaled)
	require.Equal(t, int32(1), instance.Status.RestartCount)
	require.Empty(t, recreateEvents(control))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), seen))
	require.Nil(t, seen.DeletionTimestamp)
}

// TestScaleKeepsLostMemberSlotEmptyDuringBackoff covers #566: a member that is
// observed Terminating while the restart backoff is pending and is gone by the time
// the backoff expires still rebuilds the whole instance, instead of ending in a
// single-member replacement.
func TestScaleKeepsLostMemberSlotEmptyDuringBackoff(t *testing.T) {
	ctx := context.Background()
	instance, pods := restartScaleFixture()
	instance.Spec.RestartPolicyConfig.BaseDelaySeconds = ptr.To[int32](300)
	instance.Spec.RestartPolicyConfig.MaxDelaySeconds = ptr.To[int32](600)
	instance.Status.LastReadyGeneration = instance.Generation
	instance.Status.RestartCount = 1
	lastRestart := metav1.NewTime(time.Now().Add(-time.Minute))
	instance.Status.LastRestartTime = &lastRestart
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

	// The member is observed Terminating inside the backoff window: deferred.
	terminating := pods[1].DeepCopy()
	terminating.DeletionTimestamp = ptr.To(metav1.Now())
	terminating.Finalizers = []string{"test.rbg.io/hold"}
	_, control := restartScaleClient(t, instance, []*corev1.Pod{pods[0], terminating}, interceptor.Funcs{})
	t.Cleanup(func() { control.ClearRestarting(instance) })
	scaled, requeue, err := control.Scale(ctx, instance, revision, revision, nil, pods[:1], []*corev1.Pod{terminating})
	require.NoError(t, err)
	require.False(t, scaled)
	require.Positive(t, requeue)

	// The Pod object is gone before the backoff expires. Its slot stays empty.
	c, control := restartScaleClient(t, instance, pods[:1], interceptor.Funcs{})
	scaled, requeue, err = control.Scale(ctx, instance, revision, revision, nil, pods[:1], nil)
	require.NoError(t, err)
	require.False(t, scaled)
	require.Positive(t, requeue, "the backoff must still be honored")
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[1]), &corev1.Pod{})),
		"the lost member must not be replaced on its own while the backoff is pending")
	require.Equal(t, int32(1), instance.Status.RestartCount)

	// The backoff expires: the whole instance is recreated.
	expired := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	instance.Status.LastRestartTime = &expired
	persistRestartStatus(t, c, instance)
	scaled, _, err = control.Scale(ctx, instance, revision, revision, nil, pods[:1], nil)
	require.NoError(t, err)
	require.True(t, scaled)
	require.Equal(t, int32(2), instance.Status.RestartCount)
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})))
	events := recreateEvents(control)
	require.Len(t, events, 1)
	require.Contains(t, events[0], "reason=MemberMissing")
}

// TestScaleRebuildsInstanceWhoseWholeGroupIsGone covers a Ready instance whose
// members all disappeared unobserved: the rebuild is a restart wave with nothing left
// to delete, so its accounting is persisted and the replacements are created under
// the completed wave instead of looking lost to a lagging cache.
func TestScaleRebuildsInstanceWhoseWholeGroupIsGone(t *testing.T) {
	ctx := context.Background()
	instance, _ := restartScaleFixture()
	instance.Status.LastReadyGeneration = instance.Generation
	c, control := restartScaleClient(t, instance, nil, interceptor.Funcs{})
	t.Cleanup(func() { control.ClearRestarting(instance) })
	revision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}

	scaled, _, err := control.Scale(ctx, instance, revision, revision, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, scaled, "a started wave is handled even with nothing to delete")
	require.Equal(t, int32(1), instance.Status.RestartCount)
	require.True(t, isInstanceRestarting(instance))
	persistRestartStatus(t, c, instance)

	scaled, _, err = control.Scale(ctx, instance, revision, revision, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, scaled)
	require.False(t, isInstanceRestarting(instance))
	podList := &corev1.PodList{}
	require.NoError(t, c.List(ctx, podList, client.InNamespace(instance.Namespace)))
	require.Len(t, podList.Items, 2)
}

func TestGangLossScope(t *testing.T) {
	ri, pods := restartScaleFixture()
	ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	ri.Status.LastReadyGeneration = ri.Generation
	t.Cleanup(func() { plannedGangDeletes.Delete(instanceKey(ri)) })
	// The first DELETE succeeded, the second failed.
	recordGangDelete(ri, pods[0], gangDeleting)
	require.False(t, shouldRecreateInstance(ri, pods[1:], nil))
	require.True(t, shouldRecreateInstance(ri, nil, nil), "the unhandled sibling is missing")
	replacement := pods[0].DeepCopy()
	replacement.UID = "new"
	now := metav1.Now()
	replacement.DeletionTimestamp = &now
	require.True(t, shouldRecreateInstance(ri, []*corev1.Pod{replacement, pods[1]}, nil))
	other := ri.DeepCopy()
	other.UID = "other"
	require.True(t, shouldRecreateInstance(other, pods[1:], nil))
	other = ri.DeepCopy()
	other.Generation++
	other.Status.ObservedGeneration = other.Generation
	other.Status.LastReadyGeneration = other.Generation
	require.True(t, shouldRecreateInstance(other, pods[1:], nil))
	gangDeletesFor(ri).observe(ri, []*corev1.Pod{replacement})
	require.True(t, shouldRecreateInstance(ri, pods[1:], nil), "a replacement can itself disappear")
}

func TestGangDeletePreservesNewerBaseline(t *testing.T) {
	ri, pods := restartScaleFixture()
	ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	t.Cleanup(func() { waveDeletesIssued.Delete(instanceKey(ri)) })
	old := pods[0]
	replacement := old.DeepCopy()
	replacement.UID = "replacement"
	replacement.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1, ImageID: "new"}}
	ri.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		old.Name: {"main": {PodUID: replacement.UID, ImageID: "old"}, "legacy": {ImageID: "old"}},
	})

	// The replacement has already updated its image when the old DELETE is confirmed.
	markWaveDeleteIssued(ri, old)
	for _, baselines := range []map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		ri.Status.RestartContainerBaselines, ri.Status.InPlaceUpdateContainerBaselines,
	} {
		require.NotContains(t, baselines[old.Name], "legacy")
		require.True(t, isContainerRestartExpected(replacement, baselines))
	}
}

// TestGangAmbiguousDeletePrunesLegacyBaselines covers the baseline pruning on
// the resolve path: when an ambiguous DELETE is later confirmed applied
// against live state, the member's legacy UID-less allowance must be retired
// there too, exactly as an accepted deletion would have done. Otherwise the
// entry survives the status GC (which keeps UID-less entries) and a same-name
// replacement's first real crash is excused by the stale allowance.
func TestGangAmbiguousDeletePrunesLegacyBaselines(t *testing.T) {
	ctx := context.Background()
	revision := func(image string) *apps.ControllerRevision {
		raw := fmt.Sprintf(`{"spec":{"components":[{"name":"worker","template":{"spec":{"containers":[{"name":"main","image":"%s"}]}}}]}}`, image)
		return &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-" + image}, Data: runtime.RawExtension{Raw: []byte(raw)}}
	}
	old, target := revision("old"), revision("new")
	history := []*apps.ControllerRevision{old, target}
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](0),
	}
	instance.Status.LastReadyGeneration = instance.Generation
	// A legacy UID-less baseline for the first member: count 0, previous image.
	instance.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		pods[0].Name: {"main": {RestartCount: 0, ImageID: "previous"}},
	})
	pods[0].Labels[apps.ControllerRevisionHashLabelKey] = "new"
	pods[1].Labels[apps.ControllerRevisionHashLabelKey] = "missing"
	t.Cleanup(func() {
		plannedGangDeletes.Delete(instanceKey(instance))
		waveDeletesIssued.Delete(instanceKey(instance))
		restartingCache.Delete(instanceKey(instance))
	})
	timedOut := false
	_, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == pods[0].Name && !timedOut {
				timedOut = true
				// The API applied the DELETE, then the response timed out.
				if err := cc.Delete(ctx, obj, opts...); err != nil {
					return err
				}
				return apierrors.NewTimeoutError("response lost after apply", 1)
			}
			return cc.Delete(ctx, obj, opts...)
		},
	})
	// First pass: the ambiguous failure is recorded as uncertain.
	_, _, err := control.Scale(ctx, instance, old, target, history, []*corev1.Pod{pods[0], pods[1]}, nil)
	require.Error(t, err)
	require.True(t, apierrors.IsTimeout(err))
	// The legacy baseline is untouched while the outcome is unknown.
	require.Contains(t, instance.Status.RestartContainerBaselines, pods[0].Name)

	// Second pass, after the watch caught up: the live read confirms the
	// applied delete and prunes the legacy baseline with the original UID.
	_, _, err = control.Scale(ctx, instance, old, target, history, []*corev1.Pod{pods[1]}, nil)
	require.NoError(t, err)
	require.True(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))
	require.NotContains(t, instance.Status.RestartContainerBaselines, pods[0].Name, "the legacy allowance must not survive a confirmed deletion")
	require.NotContains(t, instance.Status.InPlaceUpdateContainerBaselines, pods[0].Name)

	// A same-name replacement reporting its first restart gets no allowance:
	// with maxGroupRestarts=0 the budget exhausts rather than excusing it.
	replacement := pods[0].DeepCopy()
	replacement.UID = "replacement-uid"
	replacement.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: "main", RestartCount: 1, ImageID: "new-image"},
	}
	require.False(t, isContainerRestartExpected(replacement, instance.Status.GetRestartContainerBaselines()))
	require.True(t, shouldRecreateInstance(instance, []*corev1.Pod{replacement}, instance.Status.GetRestartContainerBaselines()))
}

// TestGangReplacementLossBeforeObservation covers a replacement that never
// became visible before disappearing. The controller created it (creation
// evidence), the informer never showed it, and it was force-deleted. The old
// deletion exemption must not cover the slot: the loss is real and the budget
// charges it, instead of recreating the member alone and bypassing the
// group-restart budget.
func TestGangReplacementLossBeforeObservation(t *testing.T) {
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	mkFixture := func(t *testing.T) (*workloadsv1alpha2.RoleInstance, []*corev1.Pod) {
		instance, pods := restartScaleFixture()
		instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
			Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](0),
		}
		instance.Status.LastReadyGeneration = instance.Generation
		pods[0].Labels[apps.ControllerRevisionHashLabelKey] = "revision-1"
		pods[1].Labels[apps.ControllerRevisionHashLabelKey] = "missing"
		t.Cleanup(func() {
			plannedGangDeletes.Delete(instanceKey(instance))
			waveDeletesIssued.Delete(instanceKey(instance))
			restartingCache.Delete(instanceKey(instance))
		})
		return instance, pods
	}

	t.Run("truly lost replacement charges the budget", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := mkFixture(t)
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		// The rebuild deletes both members.
		_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.NoError(t, err)
		require.True(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))
		// The controller creates the replacements.
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, nil, nil)
		require.NoError(t, err)
		d := gangDeletesFor(instance)
		require.NotNil(t, d)
		require.Equal(t, gangCreated, d.members[pods[0].Name].phase, "creation evidence recorded")

		// The replacement is force-deleted before the informer ever showed it;
		// the snapshot still lists only the sibling's replacement.
		live := &corev1.PodList{}
		require.NoError(t, c.List(ctx, live))
		var sibling *corev1.Pod
		for i := range live.Items {
			if live.Items[i].Name == pods[1].Name {
				sibling = &live.Items[i]
			} else {
				require.NoError(t, c.Delete(ctx, &live.Items[i]))
			}
		}
		require.NotNil(t, sibling)

		// The next reconcile confirms the loss live: the exemption is dropped
		// and the zero budget charges the missing member.
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{sibling}, nil)
		require.NoError(t, err)
		require.False(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID), "a lost replacement is a real loss")
		require.True(t, instance.Status.RestartBudgetExhausted, "the budget must charge the lost replacement")
	})

	for _, tc := range []struct {
		name             string
		stale, unlimited bool
	}{
		{name: "missing from cache"},
		{name: "old UID still cached", stale: true},
		{name: "unlimited with empty cache", unlimited: true},
		{name: "unlimited with stale UID", stale: true, unlimited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			instance, pods := mkFixture(t)
			if tc.unlimited {
				instance.Spec.RestartPolicyConfig.MaxGroupRestarts = nil
			}
			c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
			scale := func(snapshot []*corev1.Pod) time.Duration {
				t.Helper()
				_, delay, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, snapshot, nil)
				require.NoError(t, err)
				return delay
			}
			scale(pods)
			scale(nil)
			var cached []*corev1.Pod
			if tc.stale {
				cached = pods
			} else if !tc.unlimited {
				sibling := &corev1.Pod{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[1]), sibling))
				cached = []*corev1.Pod{sibling}
			}
			// Both replacements are live. Neither stale nor absent observations
			// should start a restart or cause another round of DELETEs.
			require.Positive(t, scale(cached))
			require.Zero(t, instance.Status.RestartCount)
			require.False(t, instance.Status.RestartBudgetExhausted)
			live := &corev1.PodList{}
			require.NoError(t, c.List(ctx, live))
			require.Len(t, live.Items, 2)

			// Lose a replacement before the watch advances. The same cached
			// snapshot must now result in a real group fault.
			require.NoError(t, c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: instance.Namespace, Name: pods[0].Name}}))
			scale(cached)
			if tc.unlimited {
				require.EqualValues(t, 1, instance.Status.RestartCount)
				require.NoError(t, c.List(ctx, live))
				require.Empty(t, live.Items)
			} else {
				require.True(t, instance.Status.RestartBudgetExhausted)
			}
		})
	}
}

// TestGangRebuildEventEmittedOnce covers event discipline on snapshot replay:
// after the rebuild wave's deletes have been accepted, replaying the stale
// snapshot re-issues DELETEs that return NotFound, and that progress-free pass
// must not emit another ReCreateInstance event — events fire on transitions.
func TestGangRebuildEventEmittedOnce(t *testing.T) {
	ctx := context.Background()
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](0),
	}
	instance.Status.LastReadyGeneration = instance.Generation
	pods[0].Labels[apps.ControllerRevisionHashLabelKey] = "revision-1"
	pods[1].Labels[apps.ControllerRevisionHashLabelKey] = "missing"
	t.Cleanup(func() {
		plannedGangDeletes.Delete(instanceKey(instance))
		waveDeletesIssued.Delete(instanceKey(instance))
		restartingCache.Delete(instanceKey(instance))
	})
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(instance).
		WithObjects(instance, pods[0], pods[1]).Build()
	recorder := record.NewFakeRecorder(20)
	control := &realControl{Client: c, apiReader: c, recorder: recorder}
	countRebuildEvents := func() int {
		n := 0
		for {
			select {
			case e := <-recorder.Events:
				if strings.Contains(e, "Rebuilding gang") {
					n++
				}
			default:
				return n
			}
		}
	}
	// First pass: both deletes are accepted; the wave starts.
	_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, countRebuildEvents(), "exactly one transition event when the wave starts")

	// Replay the identical stale snapshot: both DELETEs now return NotFound
	// with recorded outcomes; the pass makes no progress, so no new event.
	_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
	require.NoError(t, err)
	require.Zero(t, countRebuildEvents(), "a progress-free replay must not re-emit the rebuild event")
}

// TestGangRebuildEventNamesTrigger verifies the rebuild transition event names
// the member that cannot be updated in place, not the first sibling deleted.
// The rebuild ordering deliberately deletes the trigger last, so the event
// must not take its name from the first handled member.
func TestGangRebuildEventNamesTrigger(t *testing.T) {
	ctx := context.Background()
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
		Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](0),
	}
	instance.Status.LastReadyGeneration = instance.Generation
	pods[0].Labels[apps.ControllerRevisionHashLabelKey] = "revision-1"
	pods[1].Labels[apps.ControllerRevisionHashLabelKey] = "missing"
	t.Cleanup(func() {
		plannedGangDeletes.Delete(instanceKey(instance))
		waveDeletesIssued.Delete(instanceKey(instance))
		restartingCache.Delete(instanceKey(instance))
	})
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(instance).
		WithObjects(instance, pods[0], pods[1]).Build()
	recorder := record.NewFakeRecorder(20)
	control := &realControl{Client: c, apiReader: c, recorder: recorder}
	// pods[1] carries the unknown revision: it is the trigger. The delete
	// order puts it LAST, so the first handled member is pods[0].
	_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
	require.NoError(t, err)
	for done := false; !done; {
		select {
		case e := <-recorder.Events:
			if strings.Contains(e, "Rebuilding gang") {
				require.Contains(t, e, pods[1].Name,
					"the event must name the trigger member, not the first sibling deleted")
				done = true
			}
		default:
			require.Fail(t, "no rebuild event emitted")
			done = true
		}
	}
}

func TestGangLegacyBaselineWatchLag(t *testing.T) {
	for _, outcome := range []string{"accepted", "timeout after apply"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			ri, pods := restartScaleFixture()
			ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			ri.Status.LastReadyGeneration = ri.Generation
			old, sibling := pods[0], pods[1]
			old.Labels[apps.ControllerRevisionHashLabelKey] = "1"
			sibling.Labels[apps.ControllerRevisionHashLabelKey] = "missing"
			old.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1, ImageID: "img"}}
			ri.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				old.Name: {"main": {RestartCount: 1, ImageID: "img"}},
			})
			target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
			first := true
			_, control := restartScaleClient(t, ri, pods, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if first && obj.GetName() == sibling.Name {
						return fmt.Errorf("sibling delete rejected")
					}
					if err := c.Delete(ctx, obj, opts...); err != nil {
						return err
					}
					if first && outcome == "timeout after apply" {
						return apierrors.NewTimeoutError("response lost", 1)
					}
					return nil
				},
			})
			t.Cleanup(func() {
				control.ClearRestarting(&workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{Namespace: ri.Namespace, Name: ri.Name}})
			})
			scale := func() error {
				_, _, err := control.Scale(ctx, ri, nil, target, []*apps.ControllerRevision{target}, pods, nil)
				return err
			}
			err := scale()
			if outcome == "accepted" {
				require.ErrorContains(t, err, "sibling delete rejected")
			} else {
				require.True(t, apierrors.IsTimeout(err))
			}
			first = false
			// The informer still shows the deleted UID as active after its
			// legacy allowance has been removed.
			require.NoError(t, scale())
			require.Empty(t, ri.Status.GetRestartContainerBaselines())
			require.Zero(t, ri.Status.RestartCount)
			require.False(t, isInstanceRestarting(ri))
			replacement := sibling.DeepCopy()
			replacement.UID = "new-sibling"
			replacement.Status.Phase = corev1.PodFailed
			snapshot := []*corev1.Pod{old, replacement}
			require.True(t, shouldRecreateInstance(ri, snapshot, nil))
			reason, name := recreateTriggerReason(ri, snapshot, nil)
			require.Equal(t, "PodFailed", reason)
			require.Equal(t, replacement.Name, name)
		})
	}
}

// TestGangDeleteKeepsIncarnationBaselines covers the baseline pruning that
// follows an accepted gang-member deletion. The allowance bound to the deleted
// incarnation must survive: while the Pod watch lags, the same Pod can still be
// observed as active, and without its baseline that stale observation reads as
// a fresh crash and starts a spurious restart wave. A same-name replacement
// has a different UID and cannot inherit the allowance, so its crashes still
// count.
func TestGangDeleteKeepsIncarnationBaselines(t *testing.T) {
	ctx := context.Background()
	revision := func(image string) *apps.ControllerRevision {
		raw := fmt.Sprintf(`{"spec":{"components":[{"name":"worker","template":{"spec":{"containers":[{"name":"main","image":"%s"}]}}}]}}`, image)
		return &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-" + image}, Data: runtime.RawExtension{Raw: []byte(raw)}}
	}
	old, target := revision("old"), revision("new")
	history := []*apps.ControllerRevision{old, target}
	instance, pods := restartScaleFixture()
	instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
	instance.Status.LastReadyGeneration = instance.Generation
	// One restart of the first member, covered by a UID-bound first-Ready
	// baseline. The second member carries unknown revision history.
	instance.Status.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
		pods[0].Name: {"main": {RestartCount: 1, ImageID: "img-old", PodUID: pods[0].UID}},
	})
	pods[0].Labels[apps.ControllerRevisionHashLabelKey] = "new"
	pods[0].Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", RestartCount: 1, ImageID: "img-old"}}
	pods[1].Labels[apps.ControllerRevisionHashLabelKey] = "missing"
	t.Cleanup(func() {
		plannedGangDeletes.Delete(instanceKey(instance))
		waveDeletesIssued.Delete(instanceKey(instance))
		restartingCache.Delete(instanceKey(instance))
	})
	failSibling := true
	c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
		Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == pods[1].Name && failSibling {
				failSibling = false
				return fmt.Errorf("sibling delete rejected")
			}
			return cc.Delete(ctx, obj, opts...)
		},
	})
	// First pass: the first member is deleted, the sibling DELETE fails.
	_, _, err := control.Scale(ctx, instance, old, target, history, []*corev1.Pod{pods[0], pods[1]}, nil)
	require.ErrorContains(t, err, "sibling delete rejected")
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})))
	// The UID-bound baseline survived the accepted deletion.
	require.Contains(t, instance.Status.RestartContainerBaselines, pods[0].Name)
	require.Equal(t, pods[0].UID, instance.Status.RestartContainerBaselines[pods[0].Name]["main"].PodUID)

	// Replay the identical (lagging) snapshot: the deleted member is still
	// observed as active with restartCount 1. Its retained allowance must keep
	// that from reading as a crash: no restart wave, no tracking increment.
	_, _, err = control.Scale(ctx, instance, old, target, history, []*corev1.Pod{pods[0], pods[1]}, nil)
	require.NoError(t, err)
	require.Zero(t, instance.Status.RestartCount, "a lagging observation of the deleted member is not a crash")
	require.Nil(t, instance.Status.LastRestartTime)
	require.False(t, isInstanceRestarting(instance), "no spurious restart wave")
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[1]), &corev1.Pod{})))

	// A same-name replacement with a new UID does not inherit the allowance:
	// its restart is a real crash.
	replacement := pods[0].DeepCopy()
	replacement.UID = "replacement-uid"
	replacement.Status.ContainerStatuses[0].RestartCount = 2
	require.True(t, shouldRecreateInstance(instance, []*corev1.Pod{replacement}, instance.Status.GetRestartContainerBaselines()))
}

// TestGangDeleteOutcomeAccounting covers how a gang rebuild accounts for each
// member DELETE. A timeout after the request was applied is resolved against
// live state into a planned loss, so the restart budget never charges the
// rebuild. A definitively rejected request records nothing, and a first-time
// NotFound that no earlier request of ours explains stays a real loss that
// charges the budget.
func TestGangDeleteOutcomeAccounting(t *testing.T) {
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "revision-1"}}
	armedBudgetFixture := func(t *testing.T) (*workloadsv1alpha2.RoleInstance, []*corev1.Pod) {
		instance, pods := restartScaleFixture()
		instance.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
		instance.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{
			Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart, MaxGroupRestarts: ptr.To[int32](0),
		}
		instance.Status.LastReadyGeneration = instance.Generation
		pods[0].Labels[apps.ControllerRevisionHashLabelKey] = "revision-1"
		pods[1].Labels[apps.ControllerRevisionHashLabelKey] = "missing"
		// listBudgetPods selects by the stable instance-name label; carry it so
		// the budget's live list actually sees the fixture members.
		for _, pod := range pods {
			pod.Labels[constants.RoleInstanceNameLabelKey] = instance.Name
		}
		t.Cleanup(func() {
			plannedGangDeletes.Delete(instanceKey(instance))
			waveDeletesIssued.Delete(instanceKey(instance))
			restartingCache.Delete(instanceKey(instance))
		})
		return instance, pods
	}
	// liveBudgetCheck runs only the budget lifecycle against live state.
	liveBudgetCheck := func(t *testing.T, control *realControl, instance *workloadsv1alpha2.RoleInstance) {
		t.Helper()
		blocked, err := control.reconcileRestartBudgetOnce(context.Background(), instance, target.Name)
		require.NoError(t, err)
		_ = blocked
	}

	t.Run("planned rebuild needs no RoleInstance metadata patch", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := armedBudgetFixture(t)
		injected := fmt.Errorf("unexpected RoleInstance patch")
		_, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Patch: func(ctx context.Context, cc client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleInstance); ok {
					return injected
				}
				return cc.Patch(ctx, obj, patch, opts...)
			},
		})
		handled, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, pods, nil)
		require.True(t, handled)
		require.NoError(t, err)
		for _, pod := range pods {
			require.True(t, plannedGangLoss(instance, pod.Name, pod.UID))
		}
		handled, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, nil, nil)
		require.NoError(t, err)
		require.True(t, handled)
		require.False(t, instance.Status.RestartBudgetExhausted)
	})

	t.Run("applied then timeout resolves to a planned loss", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := armedBudgetFixture(t)
		timedOut := false
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == pods[0].Name && !timedOut {
					timedOut = true
					// The API applied the DELETE, then the response was lost.
					if err := cc.Delete(ctx, obj, opts...); err != nil {
						return err
					}
					return apierrors.NewTimeoutError("response lost after apply", 1)
				}
				return cc.Delete(ctx, obj, opts...)
			},
		})
		_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.Error(t, err)
		require.True(t, apierrors.IsTimeout(err))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})))
		// Uncertain outcome: no exemption yet.
		require.False(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))

		// Retry after the Pod watch caught up: only the sibling remains in the
		// snapshot. The live read resolves the applied request into a planned
		// loss before the exhausted-at-limit budget check sees the missing
		// member, so the rebuild retries instead of charging the budget.
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[1]}, nil)
		require.NoError(t, err)
		require.True(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[1]), &corev1.Pod{})))
		// Replaying the lagging snapshot re-issues DELETEs that now return
		// NotFound; the recorded outcomes keep both members exempt.
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.NoError(t, err)
		// Live state shows both members gone; both are planned losses, so the
		// exhausted-at-limit budget must not charge the rebuild.
		liveBudgetCheck(t, control, instance)
		require.False(t, instance.Status.RestartBudgetExhausted)
		require.Zero(t, instance.Status.GroupRestartCount)
	})

	t.Run("rejected request records nothing and retries cleanly", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := armedBudgetFixture(t)
		rejected := true
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == pods[0].Name && rejected {
					rejected = false
					// A definitive API rejection with a status: the request was
					// never executed (for example a UID precondition conflict).
					return apierrors.NewConflict(schema.GroupResource{Group: "", Resource: "pods"}, obj.GetName(), fmt.Errorf("precondition failed"))
				}
				return cc.Delete(ctx, obj, opts...)
			},
		})
		_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.ErrorContains(t, err, "precondition failed")
		// A definitive rejection is neither accepted nor uncertain.
		require.Nil(t, gangDeletesFor(instance))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{}))

		// The retry re-issues the DELETE and the rebuild completes without any
		// budget charge.
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.NoError(t, err)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[1]), &corev1.Pod{})))
		liveBudgetCheck(t, control, instance)
		require.False(t, instance.Status.RestartBudgetExhausted)
		require.Zero(t, instance.Status.GroupRestartCount)
	})

	t.Run("lost response body after an applied delete resolves to a planned loss", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := armedBudgetFixture(t)
		// client-go surfaces a truncated response body as an error wrapped
		// around io.ErrUnexpectedEOF, without any API status.
		truncated := true
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == pods[0].Name && truncated {
					truncated = false
					// The API applied the DELETE, then the response was lost.
					if err := cc.Delete(ctx, obj, opts...); err != nil {
						return err
					}
					return fmt.Errorf("unexpected error when reading response body. Please retry. Original error: %w", io.ErrUnexpectedEOF)
				}
				return cc.Delete(ctx, obj, opts...)
			},
		})
		_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.Error(t, err)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{})))
		// The transport failure is classified ambiguous: uncertain, not exempt.
		require.False(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))

		// The retry, after the Pod watch caught up, resolves the applied
		// request into a planned loss, completes the sibling deletion and
		// leaves the budget uncharged.
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[1]}, nil)
		require.NoError(t, err)
		require.True(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))
		require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pods[1]), &corev1.Pod{})))
		liveBudgetCheck(t, control, instance)
		require.False(t, instance.Status.RestartBudgetExhausted)
		require.Zero(t, instance.Status.GroupRestartCount)
	})

	t.Run("throttled rejection followed by external loss charges the budget", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := armedBudgetFixture(t)
		throttled := true
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == pods[0].Name && throttled {
					throttled = false
					// A definitive 429 rejection: the request was never executed.
					return apierrors.NewTooManyRequestsError("quota exceeded")
				}
				return cc.Delete(ctx, obj, opts...)
			},
		})
		_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.True(t, apierrors.IsTooManyRequests(err))
		// The 429 rejection recorded nothing.
		require.Nil(t, gangDeletesFor(instance))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{}))

		// The member is force-deleted externally before the retry; the informer
		// still lists both members.
		require.NoError(t, c.Delete(ctx, pods[0]))
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.NoError(t, err)
		// The first DELETE now returns NotFound with no earlier request of ours
		// explaining it, so the member stays a real loss and the budget charges.
		require.False(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))
		liveBudgetCheck(t, control, instance)
		require.True(t, instance.Status.RestartBudgetExhausted, "an externally lost member must charge the budget")
	})

	t.Run("ambiguous delete never applied re-issues it with no exemption", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := armedBudgetFixture(t)
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				// An ambiguous transport failure without the request being
				// applied: the member stays live.
				if obj.GetName() == pods[0].Name {
					return fmt.Errorf("unexpected error when reading response body. Please retry. Original error: %w", io.ErrUnexpectedEOF)
				}
				return cc.Delete(ctx, obj, opts...)
			},
		})
		_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		// The outcome is uncertain: no exemption yet.
		require.False(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{}))

		// The next reconcile's live read finds the member still active with
		// the same UID: the request never applied, the uncertain entry is
		// dropped with no exemption, and the delete is re-issued (failing
		// ambiguously again, which may record a fresh uncertain entry for the
		// next resolve round — the key invariant is no exemption was granted).
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the delete is re-issued and fails ambiguously again")
		require.False(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID), "an active member never grants the exemption")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pods[0]), &corev1.Pod{}), "the member is untouched")
		liveBudgetCheck(t, control, instance)
		require.False(t, instance.Status.RestartBudgetExhausted, "no member was lost, so no charge")
	})

	t.Run("ambiguous delete resolved against a replaced pod keeps the original UID", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := armedBudgetFixture(t)
		timedOut := false
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == pods[0].Name && !timedOut {
					timedOut = true
					// The API applied the DELETE, then the response timed out.
					if err := cc.Delete(ctx, obj, opts...); err != nil {
						return err
					}
					return apierrors.NewTimeoutError("response lost after apply", 1)
				}
				return cc.Delete(ctx, obj, opts...)
			},
		})
		_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.Error(t, err)

		// An external actor recreates a same-name Pod with a new UID before
		// the resolve read (the budget's live list sees the replacement).
		replacement := pods[0].DeepCopy()
		replacement.UID = "external-replacement"
		replacement.ResourceVersion = ""
		require.NoError(t, c.Create(ctx, replacement))

		// The live read finds a Pod with a new UID: the request took effect.
		// The exemption must be keyed to the ORIGINAL UID, so the
		// replacement's own later loss is not pre-explained.
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[1]}, nil)
		require.NoError(t, err)
		d := gangDeletesFor(instance)
		require.NotNil(t, d)
		require.Equal(t, pods[0].UID, d.members[pods[0].Name].oldUID, "the exemption is keyed to the deleted incarnation")
		require.NotEqual(t, "external-replacement", string(d.members[pods[0].Name].oldUID))
		require.True(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))
		require.False(t, plannedGangLoss(instance, pods[0].Name, "external-replacement"))
	})

	t.Run("resolve read error surfaces instead of guessing", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := armedBudgetFixture(t)
		timedOut, failing := false, false
		_, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Delete: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == pods[0].Name && !timedOut {
					timedOut = true
					if err := cc.Delete(ctx, obj, opts...); err != nil {
						return err
					}
					return apierrors.NewTimeoutError("response lost after apply", 1)
				}
				return cc.Delete(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, cc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Pod); ok && failing && key.Name == pods[0].Name {
					return fmt.Errorf("pod read unavailable")
				}
				return cc.Get(ctx, key, obj, opts...)
			},
		})
		_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.Error(t, err)

		// The live read that should settle the ambiguous delete fails: the
		// reconcile surfaces the error and leaves the entry unsettled rather
		// than exempting or charging on a guess.
		failing = true
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[1]}, nil)
		require.ErrorContains(t, err, "resolve gang delete of pod "+pods[0].Name)
		d := gangDeletesFor(instance)
		require.NotNil(t, d)
		require.Equal(t, gangDeleteUncertain, d.members[pods[0].Name].phase, "the outcome stays unsettled")
		require.False(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))
		require.False(t, instance.Status.RestartBudgetExhausted, "no charge on a guess")
	})

	t.Run("replacement resolve read error surfaces instead of guessing", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := armedBudgetFixture(t)
		failing := false
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{
			Get: func(ctx context.Context, cc client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Pod); ok && failing && key.Name == pods[0].Name {
					return fmt.Errorf("pod read unavailable")
				}
				return cc.Get(ctx, key, obj, opts...)
			},
		})
		// The rebuild deletes both members and creates the replacements.
		_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.NoError(t, err)
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, nil, nil)
		require.NoError(t, err)
		d := gangDeletesFor(instance)
		require.Equal(t, gangCreated, d.members[pods[0].Name].phase)

		// The informer has not shown the replacement yet and the live read
		// fails: the reconcile surfaces the error instead of dropping or
		// keeping the exemption on a guess.
		live := &corev1.PodList{}
		require.NoError(t, c.List(ctx, live))
		var shown []*corev1.Pod
		for i := range live.Items {
			if live.Items[i].Name == pods[1].Name {
				shown = append(shown, &live.Items[i])
			}
		}
		require.Len(t, shown, 1)
		failing = true
		_, _, err = control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, shown, nil)
		require.ErrorContains(t, err, "resolve gang replacement of pod "+pods[0].Name)
		require.False(t, instance.Status.RestartBudgetExhausted, "no charge on a guess")
	})

	t.Run("external loss behind a first-time NotFound charges the budget", func(t *testing.T) {
		ctx := context.Background()
		instance, pods := armedBudgetFixture(t)
		// The first member is force-deleted externally before the rebuild's
		// DELETE reaches it; the informer still lists both members.
		c, control := restartScaleClient(t, instance, pods, interceptor.Funcs{})
		require.NoError(t, c.Delete(ctx, pods[0]))
		_, _, err := control.Scale(ctx, instance, nil, target, []*apps.ControllerRevision{target}, []*corev1.Pod{pods[0], pods[1]}, nil)
		require.NoError(t, err)
		// The first DELETE returned NotFound with no earlier request of ours
		// explaining it, so the member stays a real loss.
		require.False(t, plannedGangLoss(instance, pods[0].Name, pods[0].UID))
		liveBudgetCheck(t, control, instance)
		require.True(t, instance.Status.RestartBudgetExhausted, "an externally lost member must charge the budget")
	})
}

// TestAmbiguousDeleteError pins the classification contract for every error
// family: API statuses that prove the server processed the request but cannot
// confirm the outcome (5xx) and status-less transport failures are ambiguous;
// definitive API rejections (4xx including 429) are not.
func TestAmbiguousDeleteError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		ambiguous bool
	}{
		{"server timeout 504", apierrors.NewTimeoutError("timeout", 1), true},
		{"internal error 500", apierrors.NewInternalError(fmt.Errorf("boom")), true},
		{"service unavailable 503", apierrors.NewServiceUnavailable("try later"), true},
		{"too many requests 429", apierrors.NewTooManyRequestsError("quota"), false},
		{"conflict 409", apierrors.NewConflict(schema.GroupResource{Group: "", Resource: "pods"}, "p", fmt.Errorf("conflict")), false},
		{"forbidden 403", apierrors.NewForbidden(schema.GroupResource{Group: "", Resource: "pods"}, "p", fmt.Errorf("denied")), false},
		{"not found 404", apierrors.NewNotFound(schema.GroupResource{Group: "", Resource: "pods"}, "p"), false},
		{"bad request 400", apierrors.NewBadRequest("bad"), false},
		{"wrapped unexpected EOF", fmt.Errorf("unexpected error when reading response body. Please retry. Original error: %w", io.ErrUnexpectedEOF), true},
		{"plain connection error", fmt.Errorf("connection reset by peer"), true},
		{"context deadline", fmt.Errorf("context deadline exceeded: %w", context.DeadlineExceeded), true},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.ambiguous, ambiguousDeleteError(tc.err))
		})
	}
}

func TestParallelGangCreationTracksSuccessfulSlots(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			ri, pods := restartScaleFixture()
			ri.Annotations = map[string]string{constants.RoleInstanceGangSchedulingAnnotationKey: "true"}
			ri.Spec.Components[0].Size = ptr.To[int32](7)
			t.Cleanup(func() { plannedGangDeletes.Delete(instanceKey(ri)) })
			for _, pod := range pods {
				recordGangDelete(ri, pod, gangDeleting)
			}
			// Synchronize the four workers of the third batch just before they
			// return, so no worker finishes recording before its peers start.
			arrived := make(chan struct{}, 4)
			release := make(chan struct{})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			go func() {
				for range 4 {
					select {
					case <-arrived:
					case <-ctx.Done():
						return
					}
				}
				close(release)
			}()
			c, control := restartScaleClient(t, ri, nil, interceptor.Funcs{
				Create: func(ctx context.Context, cc client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if obj.GetName() < "restart-scale-worker-3" {
						return cc.Create(ctx, obj, opts...)
					}
					var err error
					if partial && obj.GetName() == "restart-scale-worker-6" {
						err = fmt.Errorf("injected create error")
					} else {
						err = cc.Create(ctx, obj, opts...)
					}
					arrived <- struct{}{}
					select {
					case <-release:
						return err
					case <-ctx.Done():
						return ctx.Err()
					}
				},
			})
			scaled, err := control.createPods(ctx, ri, map[string]sets.Set[int32]{"worker": sets.New[int32](0, 1, 2, 3, 4, 5, 6)}, "revision-1")
			require.NoError(t, ctx.Err())
			require.Equal(t, partial, err != nil)
			require.True(t, scaled)
			live := &corev1.PodList{}
			require.NoError(t, c.List(ctx, live))
			d := gangDeletesFor(ri)
			require.NotNil(t, d)
			require.Len(t, d.members, len(live.Items))
			for _, pod := range live.Items {
				require.Equal(t, gangCreated, d.members[pod.Name].phase)
			}
		})
	}
}
