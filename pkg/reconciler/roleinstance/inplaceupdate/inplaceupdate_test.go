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

package inplaceupdate

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	componentdiscovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	podinplaceupdate "sigs.k8s.io/rbgs/pkg/inplace/pod/inplaceupdate"
	instancecore "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/core"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/revision"
)

func TestSplitComponentControllerRevisionNilInput(t *testing.T) {
	c := &realControl{}
	_, err := c.splitComponentControllerRevision(nil)
	if err == nil {
		t.Fatal("expected error for nil revision, got nil")
	}
	if !errors.Is(err, ErrNilControllerRevision) {
		t.Fatalf("expected ErrNilControllerRevision, got %v", err)
	}
}

func TestRecreateDeclinesMemberUpdatesOnlyAcrossRevisions(t *testing.T) {
	c := &realControl{}
	opts := &podinplaceupdate.UpdateOptions{ForceRecreate: true}
	old := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "old"}}
	target := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "target"}}
	ctx := context.Background()
	if c.CanUpdateInPlace(ctx, old, target, opts) || !c.CanUpdateInPlace(ctx, target.DeepCopy(), target, opts) {
		t.Fatal("only outdated gang members should trigger a batch rebuild")
	}
	if result := c.Update(ctx, &v1.Pod{}, old, target, opts); result.InPlaceUpdate || result.UpdateErr != nil {
		t.Fatalf("expected ordinary replacement fallback, got %+v", result)
	}
}

func TestComponentDiscoveryUpdate(t *testing.T) {
	const key = componentdiscovery.ComponentDiscoveryAnnotationKey
	const ref = `{"addressRefs":[{"env":"HOST","component":"main"}]}`
	const port = `{"portRefs":[{"env":"PORT","component":"main","portName":"http"}]}`
	for _, tc := range []struct {
		name                       string
		oldConfig, newConfig       string
		changeService, changeImage bool
		wantInPlace                bool
	}{
		{"target service", ref, ref, true, false, false},
		{"target service and peer image", ref, ref, true, true, false},
		{"image only", ref, ref, false, true, true},
		{"add reference", "", ref, false, false, false},
		{"remove reference", ref, "", false, false, false},
		{"change index", ref, `{"addressRefs":[{"env":"HOST","component":"main","index":1}]}`, false, false, false},
		{"equivalent config", ref, `{"addressRefs": [{"component":"main","index":0,"env":"HOST"}]}`, false, false, true},
		{"change port", port, `{"portRefs":[{"env":"PORT","component":"main","portName":"rpc"}]}`, false, false, false},
		{"equivalent port", port, `{"portRefs": [{"portName":"http","component":"main","env":"PORT","index":0}]}`, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ri := &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "ns", Labels: map[string]string{
					constants.RoleTypeLabelKey: string(constants.ComponentsTemplateType),
				}},
				Spec: workloadsv1alpha2.RoleInstanceSpec{Components: []workloadsv1alpha2.RoleInstanceComponent{
					{Name: "main", ServiceName: "target-a", Size: ptr.To(int32(2))},
					{Name: "peer", ServiceName: "external", Template: v1.PodTemplateSpec{Spec: v1.PodSpec{
						Containers: []v1.Container{{Name: "peer", Image: "peer:v1"}},
					}}},
				}},
			}
			ri.Annotations = map[string]string{"main.http": "8080", "main.rpc": "8090"}
			peer := &ri.Spec.Components[1].Template
			if tc.oldConfig != "" {
				peer.Annotations = map[string]string{key: tc.oldConfig}
			}
			revisions := revision.NewRevisionControl()
			old, err := revisions.NewRevision(ri, 1, new(int32))
			require.NoError(t, err)
			pods, err := instancecore.New(ri).NewUpdatePods(old.Name, "peer", []int32{0})
			require.NoError(t, err)
			pod := pods[0]
			require.NoError(t, componentdiscovery.InjectComponentDiscovery(pod, ri))
			oldHash := pod.Labels[apps.ControllerRevisionHashLabelKey]
			require.NotEmpty(t, oldHash)
			if tc.changeService {
				ri.Spec.Components[0].ServiceName = "target-b"
			}
			if tc.changeImage {
				peer.Spec.Containers[0].Image = "peer:v2"
			}
			peer.Annotations = nil
			if tc.newConfig != "" {
				peer.Annotations = map[string]string{key: tc.newConfig}
			}
			target, err := revisions.NewRevision(ri, 2, new(int32))
			require.NoError(t, err)
			client := fake.NewClientBuilder().WithObjects(pod).Build()
			control := New(client)
			opts := instancecore.New(ri).GetUpdateOptions()
			require.Equal(t, tc.wantInPlace, control.CanUpdateInPlace(t.Context(), old, target, opts))
			result := control.Update(t.Context(), pod, old, target, opts)
			require.NoError(t, result.UpdateErr)
			require.Equal(t, tc.wantInPlace, result.InPlaceUpdate)
			live := &v1.Pod{}
			require.NoError(t, client.Get(t.Context(), types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, live))
			require.NotContains(t, live.Annotations, key)
			if !tc.wantInPlace {
				require.Equal(t, oldHash, live.Labels[apps.ControllerRevisionHashLabelKey])
				require.Equal(t, "peer:v1", live.Spec.Containers[0].Image)
			}
		})
	}
}

func TestWorkerUpdateWithLeaderService(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pattern     constants.RoleTemplateType
		newService  string
		wantInPlace bool
	}{
		{"leader address changed", constants.LeaderWorkerSetTemplateType, "new-svc", false},
		{"image only", constants.LeaderWorkerSetTemplateType, "svc", true},
		{"independent custom components", constants.ComponentsTemplateType, "new-svc", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ri := &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "ns", Labels: map[string]string{
					constants.RoleTypeLabelKey: string(tc.pattern),
				}},
				Spec: workloadsv1alpha2.RoleInstanceSpec{Components: []workloadsv1alpha2.RoleInstanceComponent{
					{Name: "leader", ServiceName: "svc"},
					{Name: "worker", Template: v1.PodTemplateSpec{Spec: v1.PodSpec{
						Containers: []v1.Container{{Name: "main", Image: "worker:v1"}},
					}}},
				}},
			}
			revisions := revision.NewRevisionControl()
			old, err := revisions.NewRevision(ri, 1, new(int32))
			require.NoError(t, err)
			workers, err := instancecore.New(ri).NewUpdatePods(old.Name, "worker", []int32{0})
			require.NoError(t, err)
			ri.Spec.Components[0].ServiceName = tc.newService
			if tc.newService == "svc" {
				ri.Spec.Components[1].Template.Spec.Containers[0].Image = "worker:v2"
			}
			target, err := revisions.NewRevision(ri, 2, new(int32))
			require.NoError(t, err)
			control := New(fake.NewClientBuilder().WithObjects(workers[0]).Build())
			result := control.Update(t.Context(), workers[0], old, target, instancecore.New(ri).GetUpdateOptions())
			require.NoError(t, result.UpdateErr)
			require.Equal(t, tc.wantInPlace, result.InPlaceUpdate)
		})
	}
}
