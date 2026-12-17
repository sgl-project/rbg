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
	"encoding/json"
	"errors"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	constants "sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	componentdiscovery "sigs.k8s.io/rbgs/pkg/component-discovery"
	podinplaceupdate "sigs.k8s.io/rbgs/pkg/inplace/pod/inplaceupdate"
	portallocator "sigs.k8s.io/rbgs/pkg/port-allocator"
	instancecore "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/core"
	instanceutil "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/utils"
)

// fakeInplaceControl implements inplaceupdate.Interface for testing.
type fakeInplaceControl struct {
	canUpdateInPlace        bool
	updateFn                func(ctx context.Context, pod *v1.Pod, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult
	updatedContainerNamesFn func(ctx context.Context, pod *v1.Pod, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) []string
}

func (f *fakeInplaceControl) CanUpdateInPlace(_ context.Context, _, _ *apps.ControllerRevision, _ *podinplaceupdate.UpdateOptions) bool {
	return f.canUpdateInPlace
}

func (f *fakeInplaceControl) Refresh(_ context.Context, _ *v1.Pod, _ *podinplaceupdate.UpdateOptions) podinplaceupdate.RefreshResult {
	return podinplaceupdate.RefreshResult{}
}

func (f *fakeInplaceControl) Update(ctx context.Context, pod *v1.Pod, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
	if f.updateFn != nil {
		return f.updateFn(ctx, pod, oldRevision, newRevision, opts)
	}
	return podinplaceupdate.UpdateResult{}
}

func (f *fakeInplaceControl) GetUpdatedContainerNames(ctx context.Context, pod *v1.Pod, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) []string {
	if f.updatedContainerNamesFn != nil {
		return f.updatedContainerNamesFn(ctx, pod, oldRevision, newRevision, opts)
	}
	// Default: return all container names from the pod (backward-compatible behavior for existing tests)
	names := make([]string, 0, len(pod.Status.ContainerStatuses))
	for _, cs := range pod.Status.ContainerStatuses {
		names = append(names, cs.Name)
	}
	return names
}

// fakeLifecycleControl implements lifecycle.Interface for testing.
type fakeLifecycleControl struct{}

func (f *fakeLifecycleControl) UpdatePodLifecycle(_ *workloadsv1alpha2.RoleInstance, _ *v1.Pod, _ bool) (bool, *v1.Pod, error) {
	return false, nil, nil
}

func TestUpdatePod(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-instance",
			Namespace: "default",
			UID:       "test-uid",
		},
	}

	tests := []struct {
		name             string
		podRevisionHash  string
		revisionNames    []string
		updateFn         func(ctx context.Context, pod *v1.Pod, oldRevision, newRevision *apps.ControllerRevision, opts *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult
		expectPodDeleted bool
	}{
		{
			name:            "nil oldRevision falls back to recreate",
			podRevisionHash: "nonexistent-revision",
			revisionNames:   []string{"rev-abc123", "rev-def456"},
			updateFn: func(_ context.Context, _ *v1.Pod, _, _ *apps.ControllerRevision, _ *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
				t.Fatal("inplaceControl.Update should not be called when oldRevision is nil")
				return podinplaceupdate.UpdateResult{}
			},
			expectPodDeleted: true,
		},
		{
			name:            "matching revision, in-place update succeeds",
			podRevisionHash: "rev-abc123",
			revisionNames:   []string{"rev-abc123", "rev-def456"},
			updateFn: func(_ context.Context, _ *v1.Pod, oldRevision, _ *apps.ControllerRevision, _ *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
				if oldRevision == nil {
					t.Fatal("oldRevision should not be nil when a matching revision exists")
				}
				return podinplaceupdate.UpdateResult{InPlaceUpdate: true, NewResourceVersion: "999"}
			},
			expectPodDeleted: false,
		},
		{
			name:            "matching revision, in-place not possible falls back to recreate",
			podRevisionHash: "rev-abc123",
			revisionNames:   []string{"rev-abc123", "rev-def456"},
			updateFn: func(_ context.Context, _ *v1.Pod, _ *apps.ControllerRevision, _ *apps.ControllerRevision, _ *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
				return podinplaceupdate.UpdateResult{InPlaceUpdate: false}
			},
			expectPodDeleted: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-pod",
					Namespace:       "default",
					UID:             types.UID(tt.name),
					ResourceVersion: "1",
					Labels: map[string]string{
						apps.ControllerRevisionHashLabelKey: tt.podRevisionHash,
					},
				},
			}
			t.Cleanup(func() {
				instanceutil.ResourceVersionExpectations.Delete(pod)
			})
			updateRevision := &apps.ControllerRevision{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rev-def456",
					Namespace: "default",
				},
			}
			var revisions []*apps.ControllerRevision
			for _, name := range tt.revisionNames {
				revisions = append(revisions, &apps.ControllerRevision{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: "default",
					},
				})
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(pod).
				Build()

			recorder := record.NewFakeRecorder(10)

			ctrl := &realControl{
				Client:           fakeClient,
				inplaceControl:   &fakeInplaceControl{updateFn: tt.updateFn},
				recorder:         recorder,
				lifecycleControl: &fakeLifecycleControl{},
			}

			newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
			newStatus.SetRestartContainerBaselines(map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				pod.Name:  {"main": {RestartCount: 0, ImageID: "v1"}},
				"sibling": {"main": {RestartCount: 2, ImageID: "v1"}},
			})
			_, err := ctrl.updatePod(context.Background(), instance, newStatus, updateRevision, revisions, nil, nil, pod)
			if err != nil {
				t.Fatalf("updatePod returned unexpected error: %v", err)
			}

			if tt.expectPodDeleted {
				if _, ok := newStatus.GetRestartContainerBaselines()[pod.Name]; ok {
					t.Error("recreated Pod must not inherit a zero-count baseline")
				}
				if len(newStatus.RestartContainerBaselines["sibling"]) != 1 || len(newStatus.InPlaceUpdateContainerBaselines["sibling"]) != 1 {
					t.Error("clearing one Pod must preserve both sibling baseline mirrors")
				}
				replacement := pod.DeepCopy()
				replacement.UID = "replacement"
				replacement.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "main", ImageID: "v2", RestartCount: 1}}
				armed := instance.DeepCopy()
				armed.Generation = 1
				armed.Status.ObservedGeneration = 1
				armed.Status.LastReadyGeneration = 1
				armed.Spec.RestartPolicyConfig = &workloadsv1alpha2.RestartPolicyConfig{Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart}
				if !shouldRecreateInstance(armed, []*v1.Pod{replacement}, newStatus.GetRestartContainerBaselines()) {
					t.Error("first crash after replacement must trigger instance recreation")
				}
			}

			// Check if pod was deleted
			gotPod := &v1.Pod{}
			getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), gotPod)
			podDeleted := apierrors.IsNotFound(getErr)
			if getErr != nil && !podDeleted {
				t.Fatalf("unexpected error getting pod: %v", getErr)
			}
			if podDeleted != tt.expectPodDeleted {
				t.Errorf("expected pod deleted=%v, got deleted=%v (err=%v)", tt.expectPodDeleted, podDeleted, getErr)
			}
		})
	}
}

func TestUpdatePodRecreatePolicyRecreates(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-instance",
			Namespace: "default",
			UID:       "test-uid",
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
		},
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-pod",
			Namespace:       "default",
			UID:             "test-pod-uid",
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "rev-abc123",
			},
		},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-def456", Namespace: "default"}}
	revisions := []*apps.ControllerRevision{
		{ObjectMeta: metav1.ObjectMeta{Name: "rev-abc123", Namespace: "default"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "rev-def456", Namespace: "default"}},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		Build()
	ctrl := &realControl{
		Client: fakeClient,
		inplaceControl: &fakeInplaceControl{updateFn: func(_ context.Context, _ *v1.Pod, _, _ *apps.ControllerRevision, _ *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
			t.Fatal("inplaceControl.Update should not be called under the RecreatePod policy")
			return podinplaceupdate.UpdateResult{}
		}},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}

	_, err := ctrl.updatePod(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, updateRevision, revisions, nil, nil, pod)
	if err != nil {
		t.Fatalf("updatePod returned unexpected error: %v", err)
	}
	gotPod := &v1.Pod{}
	getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), gotPod)
	if !apierrors.IsNotFound(getErr) {
		t.Fatalf("expected pod deleted, got err=%v pod=%+v", getErr, gotPod)
	}
}

func TestRecordInPlaceUpdateBaselines(t *testing.T) {
	t.Run("records baselines only for updated containers", func(t *testing.T) {
		pod := &v1.Pod{
			// The recorded baseline must pin the incarnation it was captured
			// from, otherwise the foreign-baseline guard silently degrades to
			// the legacy keep rule.
			ObjectMeta: metav1.ObjectMeta{Name: "pod-0", UID: "pod-uid-0"},
			Status: v1.PodStatus{
				ContainerStatuses: []v1.ContainerStatus{
					{Name: "main", RestartCount: 0, ImageID: "img-main-v1"},
					{Name: "sidecar", RestartCount: 3, ImageID: "img-sidecar-v1"},
				},
			},
		}
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
		recordInPlaceUpdateBaselines(pod, newStatus, []string{"main"})

		if newStatus.RestartContainerBaselines == nil || newStatus.InPlaceUpdateContainerBaselines == nil {
			t.Fatal("expected both RestartContainerBaselines and legacy InPlaceUpdateContainerBaselines to be set")
		}
		if newStatus.RestartContainerBaselines["pod-0"]["main"] != newStatus.InPlaceUpdateContainerBaselines["pod-0"]["main"] {
			t.Fatalf("expected dual-written baselines to match, got new=%+v legacy=%+v",
				newStatus.RestartContainerBaselines["pod-0"]["main"], newStatus.InPlaceUpdateContainerBaselines["pod-0"]["main"])
		}
		baselines := newStatus.InPlaceUpdateContainerBaselines["pod-0"]
		if baselines == nil {
			t.Fatal("expected baselines for pod-0")
		}
		if baselines["main"].PodUID != "pod-uid-0" {
			t.Errorf("expected main baseline PodUID=pod-uid-0, got %q", baselines["main"].PodUID)
		}
		if baselines["main"].RestartCount != 0 || baselines["main"].ImageID != "img-main-v1" {
			t.Errorf("expected main baseline={0, img-main-v1}, got %+v", baselines["main"])
		}
		if _, exists := baselines["sidecar"]; exists {
			t.Error("sidecar should NOT be in baselines (not updated)")
		}
	})

	t.Run("records baselines for multiple updated containers", func(t *testing.T) {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
			Status: v1.PodStatus{
				ContainerStatuses: []v1.ContainerStatus{
					{Name: "main", RestartCount: 0, ImageID: "img-main-v1"},
					{Name: "sidecar", RestartCount: 3, ImageID: "img-sidecar-v1"},
				},
			},
		}
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
		recordInPlaceUpdateBaselines(pod, newStatus, []string{"main", "sidecar"})

		baselines := newStatus.InPlaceUpdateContainerBaselines["pod-0"]
		if baselines["main"].RestartCount != 0 {
			t.Errorf("expected main baseline RestartCount=0, got %d", baselines["main"].RestartCount)
		}
		if baselines["sidecar"].RestartCount != 3 {
			t.Errorf("expected sidecar baseline RestartCount=3, got %d", baselines["sidecar"].RestartCount)
		}
	})

	t.Run("no-op when updatedContainers is empty", func(t *testing.T) {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
			Status: v1.PodStatus{
				ContainerStatuses: []v1.ContainerStatus{
					{Name: "main", RestartCount: 1},
				},
			},
		}
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
		recordInPlaceUpdateBaselines(pod, newStatus, nil)

		if newStatus.InPlaceUpdateContainerBaselines != nil {
			t.Error("expected no baselines when updatedContainers is nil")
		}
	})

	t.Run("merges baselines across sequential updates", func(t *testing.T) {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-0"},
			Status: v1.PodStatus{
				ContainerStatuses: []v1.ContainerStatus{
					{Name: "main", RestartCount: 2, ImageID: "img-main-v2"},
					{Name: "sidecar", RestartCount: 0, ImageID: "img-sidecar-v1"},
				},
			},
		}
		// Prior update recorded baseline for "main"
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{
			InPlaceUpdateContainerBaselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 0, ImageID: "img-main-v1"}},
			},
		}
		// Sequential update now targets "sidecar"
		recordInPlaceUpdateBaselines(pod, newStatus, []string{"sidecar"})

		// main's baseline should be preserved from the prior update
		if newStatus.InPlaceUpdateContainerBaselines["pod-0"]["main"].RestartCount != 0 {
			t.Error("main baseline should be preserved from prior update")
		}
		// sidecar's baseline should be newly added
		if newStatus.InPlaceUpdateContainerBaselines["pod-0"]["sidecar"].RestartCount != 0 {
			t.Error("sidecar baseline should be recorded")
		}
	})

	t.Run("preserves baselines for other pods", func(t *testing.T) {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-1"},
			Status: v1.PodStatus{
				ContainerStatuses: []v1.ContainerStatus{
					{Name: "main", RestartCount: 0, ImageID: "img-v1"},
				},
			},
		}
		newStatus := &workloadsv1alpha2.RoleInstanceStatus{
			InPlaceUpdateContainerBaselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
				"pod-0": {"main": {RestartCount: 5, ImageID: "img-v1"}},
			},
		}
		recordInPlaceUpdateBaselines(pod, newStatus, []string{"main"})

		if newStatus.InPlaceUpdateContainerBaselines["pod-0"]["main"].RestartCount != 5 {
			t.Error("baselines for pod-0 should be preserved")
		}
		if newStatus.InPlaceUpdateContainerBaselines["pod-1"]["main"].RestartCount != 0 {
			t.Error("baselines for pod-1 should be recorded")
		}
	})
}

func TestUpdatePodRecordsBaselines(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-instance",
			Namespace: "default",
			UID:       "test-uid",
		},
	}

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-pod",
			Namespace:       "default",
			UID:             "pod-uid",
			ResourceVersion: "1",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "rev-abc123",
			},
		},
		Status: v1.PodStatus{
			ContainerStatuses: []v1.ContainerStatus{
				{Name: "inference", RestartCount: 2},
				{Name: "router", RestartCount: 0},
			},
		},
	}
	t.Cleanup(func() {
		instanceutil.ResourceVersionExpectations.Delete(pod)
	})

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		Build()

	ctrl := &realControl{
		Client: fakeClient,
		inplaceControl: &fakeInplaceControl{
			updateFn: func(_ context.Context, _ *v1.Pod, _, _ *apps.ControllerRevision, _ *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
				return podinplaceupdate.UpdateResult{InPlaceUpdate: true, NewResourceVersion: "999"}
			},
		},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}

	revisions := []*apps.ControllerRevision{
		{ObjectMeta: metav1.ObjectMeta{Name: "rev-abc123", Namespace: "default"}},
	}
	updateRevision := &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "rev-def456", Namespace: "default"},
	}

	newStatus := &workloadsv1alpha2.RoleInstanceStatus{}
	_, err := ctrl.updatePod(context.Background(), instance, newStatus, updateRevision, revisions, nil, nil, pod)
	if err != nil {
		t.Fatalf("updatePod returned unexpected error: %v", err)
	}

	// Verify baselines were recorded
	if newStatus.InPlaceUpdateContainerBaselines == nil {
		t.Fatal("expected baselines to be recorded after successful in-place update")
	}
	baselines := newStatus.InPlaceUpdateContainerBaselines["test-pod"]
	if baselines == nil {
		t.Fatal("expected baselines for test-pod")
	}
	if baselines["inference"].RestartCount != 2 {
		t.Errorf("expected inference baseline RestartCount=2, got %d", baselines["inference"].RestartCount)
	}
	if baselines["router"].RestartCount != 0 {
		t.Errorf("expected router baseline RestartCount=0, got %d", baselines["router"].RestartCount)
	}
	if baselines["inference"].PodUID != "pod-uid" {
		t.Errorf("expected inference baseline PodUID=pod-uid, got %q", baselines["inference"].PodUID)
	}
	if baselines["router"].PodUID != "pod-uid" {
		t.Errorf("expected router baseline PodUID=pod-uid, got %q", baselines["router"].PodUID)
	}
}

func TestDeletePodForUpdateUIDPrecondition(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "test-instance", Namespace: "default", UID: "test-uid"},
	}
	staleSnapshot := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "old-pod-uid",
		},
	}

	// The fake client does not enforce UID preconditions, so intercept the
	// deletes to record the options and simulate a conflict followed by
	// NotFound, as the real API server would for a same-name Pod with a
	// different UID and for an already-deleted incarnation.
	var captured *client.DeleteOptions
	deleteCalls := 0
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				captured = &client.DeleteOptions{}
				for _, opt := range opts {
					opt.ApplyToDelete(captured)
				}
				deleteCalls++
				if deleteCalls == 1 {
					return apierrors.NewConflict(v1.Resource("pods"), obj.GetName(), errors.New("uid mismatch"))
				}
				return apierrors.NewNotFound(v1.Resource("pods"), obj.GetName())
			},
		}).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}

	err := ctrl.deletePodForUpdate(context.Background(), instance, nil, staleSnapshot)
	if err == nil {
		t.Fatal("expected the stale delete to fail instead of removing the replacement Pod")
	}
	if captured == nil || captured.Preconditions == nil || captured.Preconditions.UID == nil {
		t.Fatal("delete must carry the observed Pod UID as a precondition")
	}
	if *captured.Preconditions.UID != staleSnapshot.UID {
		t.Fatalf("delete precondition UID = %q, want %q", *captured.Preconditions.UID, staleSnapshot.UID)
	}

	// A Pod that already disappeared counts as handled.
	err = ctrl.deletePodForUpdate(context.Background(), instance, nil, &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "gone-pod", Namespace: "default", UID: "gone-uid"},
	})
	if err != nil {
		t.Fatalf("deletePodForUpdate for an already-deleted pod returned error: %v", err)
	}
}

func TestDeletePodForUpdateKeepsBaselineUntilDeleteAccepted(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "keep-baseline", Namespace: "default", UID: "keep-baseline-uid"},
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "keep-baseline-main-0",
			Namespace: "default",
			UID:       "keep-baseline-pod-uid",
		},
	}
	deleteCalls := 0
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleteCalls++
				if deleteCalls == 1 {
					return apierrors.NewConflict(v1.Resource("pods"), obj.GetName(), errors.New("transient failure"))
				}
				return apierrors.NewNotFound(v1.Resource("pods"), obj.GetName())
			},
		}).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	newStatus := &workloadsv1alpha2.RoleInstanceStatus{
		InPlaceUpdateContainerBaselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			pod.Name: {"main": {RestartCount: 0, ImageID: "registry/rbg:old"}},
		},
	}

	// A failed delete leaves the old incarnation running; its baseline must
	// survive so a real crash on it is still classified correctly.
	if err := ctrl.deletePodForUpdate(context.Background(), instance, newStatus, pod); err == nil {
		t.Fatal("expected the failed delete to return an error")
	}
	if _, exists := newStatus.InPlaceUpdateContainerBaselines[pod.Name]; !exists {
		t.Fatal("baseline must survive a failed delete while the old Pod incarnation still exists")
	}

	// Once the delete is accepted (here: the Pod is already gone), the
	// replacement is a new incarnation and must not inherit the baseline.
	if err := ctrl.deletePodForUpdate(context.Background(), instance, newStatus, pod); err != nil {
		t.Fatalf("deletePodForUpdate for an already-deleted pod returned error: %v", err)
	}
	if _, exists := newStatus.InPlaceUpdateContainerBaselines[pod.Name]; exists {
		t.Fatal("baseline must be dropped once the old incarnation is gone")
	}
}

func TestUpdateRecreatePodWaitsForOrphanGateComponents(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// leader waits for router through deleteAfter, but the router component
	// was removed from the spec while its old Pod is still terminating.
	dependsOn := `{"deleteAfter":["router"]}`
	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "orphan-gate", Namespace: "default", UID: "orphan-gate-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "leader", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						componentdiscovery.ComponentDependsOnAnnotationKey: dependsOn,
					}},
				}},
			},
		},
	}
	newPod := func(name string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: "rev-old",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
		}
	}
	leaderPod := newPod("orphan-gate-leader-0")
	terminatingRouter := newPod("orphan-gate-router-0")
	now := metav1.Now()
	terminatingRouter.DeletionTimestamp = &now

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(leaderPod).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{leaderPod}, []*v1.Pod{terminatingRouter})
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leaderPod), &v1.Pod{}); getErr != nil {
		t.Fatalf("leader pod must survive while the removed router component still has a terminating Pod: %v", getErr)
	}

	// Once the terminating router Pod is fully gone, the leader is released.
	_, err = ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{leaderPod}, nil)
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if !apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leaderPod), &v1.Pod{})) {
		t.Fatal("leader pod should be deleted after its orphan gate is released")
	}
}

func TestUpdateRecreatePodWaitsForFailedGateComponents(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// router depends on leader, so leader's deletion is gated by router. The
	// router Pod is Failed and non-terminating: inactive, but it still occupies
	// a gate slot until the update wave replaces it.
	dependsOn := `{"startAfter":["leader"]}`
	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "failed-update-gate", Namespace: "default", UID: "failed-update-gate-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "leader", Size: &size},
				{Name: "router", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						componentdiscovery.ComponentDependsOnAnnotationKey: dependsOn,
					}},
				}},
			},
		},
	}
	newPod := func(name string, failed bool) *v1.Pod {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: "rev-old",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
			Status: v1.PodStatus{Phase: v1.PodRunning},
		}
		if failed {
			pod.Status.Phase = v1.PodFailed
		}
		return pod
	}
	leaderPod := newPod("failed-update-gate-leader-0", false)
	failedRouter := newPod("failed-update-gate-router-0", true)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(leaderPod).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	// The leader must not be recreated while the Failed router Pod still
	// exists: DELETE-accepted evidence alone does not release the gate, and a
	// Failed non-terminating Pod is not gone.
	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{leaderPod}, []*v1.Pod{failedRouter})
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leaderPod), &v1.Pod{}); getErr != nil {
		t.Fatalf("leader pod must survive while the router gate Pod is Failed but still present: %v", getErr)
	}
}

func TestUpdateRecreatePodWaitsForActiveOrphanGateComponents(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// leader declares deleteAfter on router, and the router component was
	// removed from the spec while its old Pod is still active (for example the
	// gated orphan deletion is waiting for another blocked scale-in).
	dependsOn := `{"deleteAfter":["router"]}`
	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "active-orphan-gate", Namespace: "default", UID: "active-orphan-gate-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "leader", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						componentdiscovery.ComponentDependsOnAnnotationKey: dependsOn,
					}},
				}},
			},
		},
	}
	newPod := func(name string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: "rev-old",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
		}
	}
	leaderPod := newPod("active-orphan-gate-leader-0")
	activeRouter := newPod("active-orphan-gate-router-0")

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(leaderPod, activeRouter).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	// The router Pod is active but its component no longer exists in the spec;
	// it must still hold leader's deletion gate.
	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{leaderPod, activeRouter}, nil)
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leaderPod), &v1.Pod{}); getErr != nil {
		t.Fatalf("leader pod must survive while the removed router component still has an active Pod: %v", getErr)
	}

	// Once the orphan router Pod is gone, the leader is released.
	_, err = ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{leaderPod}, nil)
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if !apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leaderPod), &v1.Pod{})) {
		t.Fatal("leader pod should be deleted after its orphan gate is released")
	}
}

func TestUpdateInPlaceFallbackHonorsDeletionGates(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// router depends on leader, so leader's deletion is gated by router. Both
	// Pods cannot be updated in place, so both fall back to Pod recreation.
	dependsOn := `{"startAfter":["leader"]}`
	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "inplace-gate", Namespace: "default", UID: "inplace-gate-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "leader", Size: &size},
				{Name: "router", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						componentdiscovery.ComponentDependsOnAnnotationKey: dependsOn,
					}},
				}},
			},
		},
	}
	newPod := func(name string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: "rev-old",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
		}
	}
	routerPod := newPod("inplace-gate-router-0")
	leaderPod := newPod("inplace-gate-leader-0")

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(routerPod, leaderPod).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	delay, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{routerPod, leaderPod}, nil)
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if delay != DeletionGateRequeueAfter {
		t.Fatalf("a gated in-place fallback must requeue as a backstop, got %v", delay)
	}

	// The router fallback deletion is allowed; the leader must wait until the
	// router Pod actually disappears, exactly as under the RecreatePod policy.
	routerGone := apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(routerPod), &v1.Pod{}))
	if !routerGone {
		t.Fatal("router pod should fall back to recreation")
	}
	if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leaderPod), &v1.Pod{}); getErr != nil {
		t.Fatalf("leader pod must survive while its deletion gate is held by the in-place fallback: %v", getErr)
	}

	_, err = ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{leaderPod}, nil)
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if !apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leaderPod), &v1.Pod{})) {
		t.Fatal("leader pod should be deleted after its gate is released")
	}
}

func TestUpdateRecreatesPodWithStaleRoleScopedPortValue(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stale-port-0",
			Namespace: "default",
			UID:       "stale-port-0-uid",
			// A remove/re-add cycle re-allocated the role-scoped port at the
			// set level; the propagated spec move copied the new value here.
			Annotations: map[string]string{
				portallocator.FormatRoleScopedPortKey("worker", "http"): "32000",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "worker", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{"allocations":[{"name":"http","scope":"RoleScoped","env":"HTTP_PORT","protocol":"TCP"}]}`,
					}},
				}},
			},
		},
	}
	// The running member Pod already declares the NEW container port but
	// still carries the OLD port value in its env — isolating the env-value
	// check so a missing-port regression cannot mask it. It must be recreated,
	// not in-place updated.
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stale-port-0-worker-0",
			Namespace: "default",
			UID:       "stale-port-pod-uid",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "rev-old",
			},
			Annotations: map[string]string{},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleInstance",
				Name:       instance.Name,
				UID:        instance.UID,
				Controller: ptr.To(true),
			}},
		},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name: "worker",
			Ports: []v1.ContainerPort{{
				ContainerPort: 32000,
				Protocol:      v1.ProtocolTCP,
			}},
			Env: []v1.EnvVar{{Name: "HTTP_PORT", Value: "31000"}},
		}}},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		Build()
	ctrl := &realControl{
		Client: fakeClient,
		inplaceControl: &fakeInplaceControl{updateFn: func(_ context.Context, _ *v1.Pod, _, _ *apps.ControllerRevision, _ *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
			t.Fatal("a Pod carrying the stale port value must be recreated, not updated in place")
			return podinplaceupdate.UpdateResult{}
		}},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{pod}, nil)
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if !apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{})) {
		t.Fatal("the Pod with the stale port value must be recreated so the new env and containerPort reach it")
	}
}

func TestUpdateRecreatesPodMissingAllocatedPorts(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "port-0",
			Namespace: "default",
			UID:       "port-0-uid",
			// The new revision added a role-scoped allocation; the set
			// controller filled the assignment on this instance.
			Annotations: map[string]string{
				portallocator.FormatRoleScopedPortKey("worker", "http"): "32000",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "worker", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{"allocations":[{"name":"http","scope":"RoleScoped","env":"HTTP_PORT","protocol":"TCP"}]}`,
					}},
				}},
			},
		},
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "port-0-worker-0",
			Namespace: "default",
			UID:       "port-pod-uid",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "rev-old",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleInstance",
				Name:       instance.Name,
				UID:        instance.UID,
				Controller: ptr.To(true),
			}},
		},
		Spec: v1.PodSpec{Containers: []v1.Container{{Name: "worker"}}},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		Build()
	ctrl := &realControl{
		Client: fakeClient,
		inplaceControl: &fakeInplaceControl{updateFn: func(_ context.Context, _ *v1.Pod, _, _ *apps.ControllerRevision, _ *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
			t.Fatal("an in-place update must not run for a Pod missing its allocated ports")
			return podinplaceupdate.UpdateResult{}
		}},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{pod}, nil)
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if !apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{})) {
		t.Fatal("pod missing its allocated ports must be recreated, not updated in place")
	}
}

func TestUpdateRecreatesPodAfterRemovedPortAllocation(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	// The old revision assigned two role-scoped allocations; the new spec kept
	// only "metrics". The running Pod still carries the removed allocation's
	// env and containerPort, and an in-place pod update cannot remove them.
	oldInstance := &workloadsv1alpha2.RoleInstance{
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "worker", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{"allocations":[` +
							`{"name":"http","scope":"RoleScoped","env":"HTTP_PORT","protocol":"TCP"},` +
							`{"name":"metrics","scope":"RoleScoped","env":"METRICS_PORT","protocol":"TCP"}]}`,
					}},
				}},
			},
		},
	}
	oldRevisionRaw, err := json.Marshal(oldInstance)
	if err != nil {
		t.Fatalf("failed to marshal the old revision patch: %v", err)
	}
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "removed-port-alloc-0",
			Namespace: "default",
			UID:       "removed-port-alloc-uid",
			Annotations: map[string]string{
				portallocator.FormatRoleScopedPortKey("worker", "metrics"): "32000",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "worker", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{"allocations":[{"name":"metrics","scope":"RoleScoped","env":"METRICS_PORT","protocol":"TCP"}]}`,
					}},
				}},
			},
		},
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "removed-port-alloc-0-worker-0",
			Namespace: "default",
			UID:       "removed-port-alloc-pod-uid",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "rev-old",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleInstance",
				Name:       instance.Name,
				UID:        instance.UID,
				Controller: ptr.To(true),
			}},
		},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name: "worker",
			Ports: []v1.ContainerPort{
				{ContainerPort: 31000, Protocol: v1.ProtocolTCP},
				{ContainerPort: 32000, Protocol: v1.ProtocolTCP},
			},
			Env: []v1.EnvVar{
				{Name: "HTTP_PORT", Value: "31000"},
				{Name: "METRICS_PORT", Value: "32000"},
			},
		}}},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		Build()
	ctrl := &realControl{
		Client: fakeClient,
		inplaceControl: &fakeInplaceControl{updateFn: func(_ context.Context, _ *v1.Pod, _, _ *apps.ControllerRevision, _ *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
			t.Fatal("a Pod carrying a removed allocation must be recreated, not updated in place")
			return podinplaceupdate.UpdateResult{}
		}},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{
		ObjectMeta: metav1.ObjectMeta{Name: "rev-old"},
		Data:       runtime.RawExtension{Raw: oldRevisionRaw},
	}, updateRevision}

	if _, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{pod}, nil); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if !apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{})) {
		t.Fatal("the Pod with the removed allocation's stale env and containerPort must be recreated")
	}
}

func TestUpdateRecreatesPodAfterRemovedPortReference(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	// The old revision injected a referenced peer port env; the new spec
	// removed the reference, leaving the env on the running Pod.
	oldInstance := &workloadsv1alpha2.RoleInstance{
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "worker", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{"references":[{"from":"coordinator.http","env":"COORDINATOR_PORT"}]}`,
					}},
				}},
			},
		},
	}
	oldRevisionRaw, err := json.Marshal(oldInstance)
	if err != nil {
		t.Fatalf("failed to marshal the old revision patch: %v", err)
	}
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "removed-port-ref-0", Namespace: "default", UID: "removed-port-ref-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "worker", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{"allocations":[]}`,
					}},
				}},
			},
		},
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "removed-port-ref-0-worker-0",
			Namespace: "default",
			UID:       "removed-port-ref-pod-uid",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "rev-old",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleInstance",
				Name:       instance.Name,
				UID:        instance.UID,
				Controller: ptr.To(true),
			}},
		},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name: "worker",
			Env:  []v1.EnvVar{{Name: "COORDINATOR_PORT", Value: "31000"}},
		}}},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		Build()
	ctrl := &realControl{
		Client: fakeClient,
		inplaceControl: &fakeInplaceControl{updateFn: func(_ context.Context, _ *v1.Pod, _, _ *apps.ControllerRevision, _ *podinplaceupdate.UpdateOptions) podinplaceupdate.UpdateResult {
			t.Fatal("a Pod carrying a removed reference env must be recreated, not updated in place")
			return podinplaceupdate.UpdateResult{}
		}},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{
		ObjectMeta: metav1.ObjectMeta{Name: "rev-old"},
		Data:       runtime.RawExtension{Raw: oldRevisionRaw},
	}, updateRevision}

	if _, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{pod}, nil); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if !apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{})) {
		t.Fatal("the Pod with the removed reference's stale env must be recreated")
	}
}

func TestUpdateInvalidLaterOrderedPortConfigKeepsAllOldPods(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	// leader is deleted after router, so router's Pod is processed first.
	// leader's port-allocator config is invalid: validation must fail before
	// router's Pod is deleted, or router's replacement could not be created
	// until the configuration is fixed.
	dependsOn := `{"deleteAfter":["router"]}`
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "late-bad-port", Namespace: "default", UID: "late-bad-port-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "router", Size: &size},
				{Name: "leader", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						componentdiscovery.ComponentDependsOnAnnotationKey: dependsOn,
						portallocator.PortAllocatorAnnotationKey:           `{invalid json}`,
					}},
				}},
			},
		},
	}
	newPod := func(name string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: "rev-old",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
		}
	}
	routerPod := newPod("late-bad-port-router-0")
	leaderPod := newPod("late-bad-port-leader-0")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(routerPod, leaderPod).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{routerPod, leaderPod}, nil)
	if err == nil {
		t.Fatal("the invalid leader port-allocator config must fail the update")
	}
	for _, pod := range []*v1.Pod{routerPod, leaderPod} {
		if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{}); getErr != nil {
			t.Fatalf("no old Pod may be deleted while another component's port config is invalid (%s): %v", pod.Name, getErr)
		}
	}
}

func TestUpdateStaleReferenceTargetFailsClosed(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	// The consumer references target.http, but target no longer declares the
	// allocation: the stale instance annotation key would let new consumer
	// Pods inject an obsolete value, so the update must fail before deleting
	// any member Pod.
	targetConfig := `{"allocations":[{"name":"rpc","env":"RPC_PORT","scope":"PodScoped"}]}`
	referenceConfig := `{"references":[{"from":"stale-ref.target.http","env":"TARGET_PORT"}]}`
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "stale-ref-0", Namespace: "default", UID: "stale-ref-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "target", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: targetConfig,
					}},
				}},
				{Name: "consumer", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: referenceConfig,
					}},
				}},
			},
		},
	}
	newOwnedPod := func(name string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: "rev-old",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
		}
	}
	targetPod := newOwnedPod("stale-ref-0-target-0")
	consumerPod := newOwnedPod("stale-ref-0-consumer-0")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(targetPod, consumerPod).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{targetPod, consumerPod}, nil)
	if err == nil {
		t.Fatal("a reference to a removed allocation must fail the update")
	}
	if !strings.Contains(err.Error(), "no longer declares") {
		t.Fatalf("the error must identify the stale reference target, got %q", err.Error())
	}
	for _, pod := range []*v1.Pod{targetPod, consumerPod} {
		if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{}); getErr != nil {
			t.Fatalf("no old Pod may be deleted while a reference targets a removed allocation (%s): %v", pod.Name, getErr)
		}
	}
}

func TestUpdateInvalidComponentDependencyFailsClosed(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-depends-on", Namespace: "default", UID: "bad-depends-on-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "main", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						componentdiscovery.ComponentDependsOnAnnotationKey: `{invalid json}`,
					}},
				}},
			},
		},
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "bad-depends-on-main-0",
			Namespace: "default",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "rev-old",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleInstance",
				Name:       instance.Name,
				UID:        instance.UID,
				Controller: ptr.To(true),
			}},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	// An unparsable component-depends-on annotation must fail closed instead
	// of falling back to parallel deletion.
	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{pod}, nil)
	if err == nil {
		t.Fatal("an invalid component-depends-on annotation must fail the update")
	}
	if !strings.Contains(err.Error(), "failed to parse component dependencies for update") {
		t.Fatalf("the error must identify the update dependency parse failure, got %q", err.Error())
	}
	if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{}); getErr != nil {
		t.Fatalf("the old Pod must survive while dependencies cannot be parsed: %v", getErr)
	}
}

func TestUpdateRecreatePodInvalidPortConfigKeepsOldPod(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "recreate-bad-port-0", Namespace: "default", UID: "recreate-bad-port-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
			Components: []workloadsv1alpha2.RoleInstanceComponent{{
				Name: "main",
				Size: &size,
				Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{invalid json}`,
					}},
				},
			}},
		},
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "recreate-bad-port-0-main-0",
			Namespace: "default",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "rev-old",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleInstance",
				Name:       instance.Name,
				UID:        instance.UID,
				Controller: ptr.To(true),
			}},
		},
		Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main"}}},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		Build()
	ctrl := &realControl{
		Client:         fakeClient,
		inplaceControl: &fakeInplaceControl{},
		recorder:       record.NewFakeRecorder(10),
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	// The port configuration is invalid: the RecreatePod policy must fail the
	// update before deleting the old Pod, because the replacement could not be
	// created either.
	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{pod}, nil)
	if err == nil {
		t.Fatal("the invalid port-allocator config must fail the update")
	}
	if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{}); getErr != nil {
		t.Fatalf("the old Pod must survive while the port config is invalid: %v", getErr)
	}
}

func TestScaleGangInvalidPortConfigKeepsAllPods(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(2)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gang-bad-config-0",
			Namespace: "default",
			UID:       "gang-bad-config-uid",
			Annotations: map[string]string{
				constants.RoleInstanceGangSchedulingAnnotationKey: "true",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
			Components: []workloadsv1alpha2.RoleInstanceComponent{{
				Name: "main",
				Size: &size,
				Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{invalid json}`,
					}},
					Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main", Image: "rbg:latest"}}},
				},
			}},
		},
	}
	newOwnedPod := func(name, revision string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: instance.Namespace,
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: revision,
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
			Spec:   v1.PodSpec{Containers: []v1.Container{{Name: "main"}}},
			Status: v1.PodStatus{Phase: v1.PodRunning},
		}
	}
	pod0 := newOwnedPod("gang-bad-config-0-main-0", "rev-old")
	pod1 := newOwnedPod("gang-bad-config-0-main-1", "rev-old")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod0, pod1).
		Build()
	ctrl := &realControl{
		Client:         fakeClient,
		apiReader:      fakeClient,
		inplaceControl: &fakeInplaceControl{canUpdateInPlace: true},
		recorder:       record.NewFakeRecorder(10),
	}
	currentRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{currentRevision, updateRevision}

	// The port configuration is invalid: the gang batch must fail before
	// deleting any member Pod, because the replacements could not be created.
	_, _, err := ctrl.Scale(ctx, instance, currentRevision, updateRevision, revisions, []*v1.Pod{pod0, pod1}, nil, &workloadsv1alpha2.RoleInstanceStatus{})
	if err == nil {
		t.Fatal("the invalid port-allocator config must fail the gang batch before any deletion")
	}
	podList := &v1.PodList{}
	if listErr := fakeClient.List(ctx, podList, client.InNamespace(instance.Namespace)); listErr != nil {
		t.Fatalf("failed to list pods: %v", listErr)
	}
	if len(podList.Items) != 2 {
		t.Fatalf("no member Pod may be deleted while the port config is invalid, got %d pods", len(podList.Items))
	}
}

func TestScaleGangStaleReferenceTargetKeepsAllPods(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	targetConfig := `{"allocations":[{"name":"rpc","env":"RPC_PORT","scope":"PodScoped"}]}`
	referenceConfig := `{"references":[{"from":"gang-stale-ref.target.http","env":"TARGET_PORT"}]}`
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gang-stale-ref-0",
			Namespace: "default",
			UID:       "gang-stale-ref-uid",
			Annotations: map[string]string{
				constants.RoleInstanceGangSchedulingAnnotationKey: "true",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "target", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: targetConfig,
					}},
				}},
				{Name: "consumer", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: referenceConfig,
					}},
				}},
			},
		},
	}
	newOwnedPod := func(name, revision string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: instance.Namespace,
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: revision,
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
			Spec:   v1.PodSpec{Containers: []v1.Container{{Name: "main"}}},
			Status: v1.PodStatus{Phase: v1.PodRunning},
		}
	}
	targetPod := newOwnedPod("gang-stale-ref-0-target-0", "rev-old")
	consumerPod := newOwnedPod("gang-stale-ref-0-consumer-0", "rev-old")
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(targetPod, consumerPod).
		Build()
	ctrl := &realControl{
		Client:         fakeClient,
		apiReader:      fakeClient,
		inplaceControl: &fakeInplaceControl{canUpdateInPlace: true},
		recorder:       record.NewFakeRecorder(10),
	}
	currentRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{currentRevision, updateRevision}

	_, _, err := ctrl.Scale(ctx, instance, currentRevision, updateRevision, revisions, []*v1.Pod{targetPod, consumerPod}, nil, &workloadsv1alpha2.RoleInstanceStatus{})
	if err == nil {
		t.Fatal("a reference to a removed allocation must fail the gang batch before any deletion")
	}
	if !strings.Contains(err.Error(), "no longer declares") {
		t.Fatalf("the error must identify the stale reference target, got %q", err.Error())
	}
	podList := &v1.PodList{}
	if listErr := fakeClient.List(ctx, podList, client.InNamespace(instance.Namespace)); listErr != nil {
		t.Fatalf("failed to list pods: %v", listErr)
	}
	if len(podList.Items) != 2 {
		t.Fatalf("no member Pod may be deleted while a reference targets a removed allocation, got %d pods", len(podList.Items))
	}
}

func TestScaleStaleReferenceBlocksRestartRecreation(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	newRestartInstance := func(targetPortName string) *workloadsv1alpha2.RoleInstance {
		return &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "stale-restart-0",
				Namespace: "default",
				UID:       "stale-restart-uid",
				// The reference target carries its allocated pod-scoped value;
				// a resolvable reference implies an allocated port.
				Annotations: map[string]string{"stale-restart-0-target-0.http": "31000"},
				Generation:  1,
			},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				RestartPolicyConfig: &workloadsv1alpha2.RestartPolicyConfig{
					Type: workloadsv1alpha2.RecreateRoleInstanceOnPodRestart,
				},
				Components: []workloadsv1alpha2.RoleInstanceComponent{
					{Name: "target", Size: &size, Template: v1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
							portallocator.PortAllocatorAnnotationKey: `{"allocations":[{"name":"` + targetPortName + `","env":"TARGET_PORT","scope":"PodScoped"}]}`,
						}},
					}},
					{Name: "consumer", Size: &size, Template: v1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
							portallocator.PortAllocatorAnnotationKey: `{"references":[{"from":"stale-restart-0.target.http","env":"TARGET_PORT"}]}`,
						}},
					}},
				},
			},
			Status: workloadsv1alpha2.RoleInstanceStatus{
				ObservedGeneration: 1,
				Conditions: []workloadsv1alpha2.RoleInstanceCondition{{
					Type:   workloadsv1alpha2.RoleInstanceReady,
					Status: v1.ConditionTrue,
				}},
			},
		}
	}
	newOwnedPod := func(name string, phase v1.PodPhase) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       "stale-restart-0",
					UID:        "stale-restart-uid",
					Controller: ptr.To(true),
				}},
			},
			Spec:   v1.PodSpec{Containers: []v1.Container{{Name: "main"}}},
			Status: v1.PodStatus{Phase: phase},
		}
	}
	currentRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{currentRevision, updateRevision}

	// Control: the reference is resolvable, so the restart-policy trigger
	// owns the diff and deletes the member Pods.
	instance := newRestartInstance("http")
	targetPod := newOwnedPod("stale-restart-0-target-0", v1.PodRunning)
	failedPod := newOwnedPod("stale-restart-0-consumer-0", v1.PodFailed)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance, targetPod, failedPod).Build()
	ctrl := &realControl{Client: fakeClient, apiReader: fakeClient, inplaceControl: &fakeInplaceControl{}, recorder: record.NewFakeRecorder(10)}
	_, _, err := ctrl.Scale(ctx, instance, currentRevision, updateRevision, revisions, []*v1.Pod{targetPod}, []*v1.Pod{failedPod}, &workloadsv1alpha2.RoleInstanceStatus{})
	if err != nil {
		t.Fatalf("resolvable reference must not block restart recreation: %v", err)
	}
	if getErr := fakeClient.Get(ctx, client.ObjectKeyFromObject(targetPod), &v1.Pod{}); getErr == nil {
		t.Fatal("the control case must prove the restart path deletes member Pods")
	}

	// A stale reference must fail closed before the restart policy deletes
	// the member Pods: the replacements would inject the stale value from
	// the unpruned instance annotation.
	instance = newRestartInstance("rpc")
	targetPod = newOwnedPod("stale-restart-0-target-0", v1.PodRunning)
	failedPod = newOwnedPod("stale-restart-0-consumer-0", v1.PodFailed)
	fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance, targetPod, failedPod).Build()
	ctrl = &realControl{Client: fakeClient, apiReader: fakeClient, inplaceControl: &fakeInplaceControl{}, recorder: record.NewFakeRecorder(10)}
	_, _, err = ctrl.Scale(ctx, instance, currentRevision, updateRevision, revisions, []*v1.Pod{targetPod}, []*v1.Pod{failedPod}, &workloadsv1alpha2.RoleInstanceStatus{})
	if err == nil {
		t.Fatal("a stale reference must block restart-policy recreation")
	}
	if !strings.Contains(err.Error(), "no longer declares") {
		t.Fatalf("the error must identify the stale reference target, got %q", err.Error())
	}
	for _, pod := range []*v1.Pod{targetPod, failedPod} {
		if getErr := fakeClient.Get(ctx, client.ObjectKeyFromObject(pod), &v1.Pod{}); getErr != nil {
			t.Fatalf("no member Pod may be deleted while a reference targets a removed allocation (%s): %v", pod.Name, getErr)
		}
	}

	// A target component scaled to size 0 can never provide the referenced
	// pod-scoped port: the restart path must fail closed before deleting the
	// still-healthy member Pods, rather than failing later in createPods.
	instance = newRestartInstance("http")
	zero := int32(0)
	instance.Spec.Components[0].Size = &zero
	targetPod = newOwnedPod("stale-restart-0-target-0", v1.PodRunning)
	failedPod = newOwnedPod("stale-restart-0-consumer-0", v1.PodFailed)
	fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(instance, targetPod, failedPod).Build()
	ctrl = &realControl{Client: fakeClient, apiReader: fakeClient, inplaceControl: &fakeInplaceControl{}, recorder: record.NewFakeRecorder(10)}
	_, _, err = ctrl.Scale(ctx, instance, currentRevision, updateRevision, revisions, []*v1.Pod{targetPod}, []*v1.Pod{failedPod}, &workloadsv1alpha2.RoleInstanceStatus{})
	if err == nil {
		t.Fatal("a size-0 reference target must block restart-policy recreation")
	}
	if !strings.Contains(err.Error(), "with size 0") {
		t.Fatalf("the error must identify the size-0 reference target, got %q", err.Error())
	}
	for _, pod := range []*v1.Pod{targetPod, failedPod} {
		if getErr := fakeClient.Get(ctx, client.ObjectKeyFromObject(pod), &v1.Pod{}); getErr != nil {
			t.Fatalf("no member Pod may be deleted while a reference targets a size-0 component (%s): %v", pod.Name, getErr)
		}
	}
}

func TestScaleStaleReferenceBlocksFailedPodCleanup(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	newInstance := func(targetPortName string) *workloadsv1alpha2.RoleInstance {
		return &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "stale-failed-0",
				Namespace: "default",
				UID:       "stale-failed-uid",
				// The reference target carries its allocated pod-scoped value;
				// a resolvable reference implies an allocated port.
				Annotations: map[string]string{"stale-failed-0-target-0.http": "31000"},
			},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				Components: []workloadsv1alpha2.RoleInstanceComponent{
					{Name: "target", Size: &size, Template: v1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
							portallocator.PortAllocatorAnnotationKey: `{"allocations":[{"name":"` + targetPortName + `","env":"TARGET_PORT","scope":"PodScoped"}]}`,
						}},
					}},
					{Name: "consumer", Size: &size, Template: v1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
							portallocator.PortAllocatorAnnotationKey: `{"references":[{"from":"stale-failed-0.target.http","env":"TARGET_PORT"}]}`,
						}},
					}},
				},
			},
		}
	}
	newOwnedPod := func(name, revision string, phase v1.PodPhase) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: revision,
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       "stale-failed-0",
					UID:        "stale-failed-uid",
					Controller: ptr.To(true),
				}},
			},
			Spec:   v1.PodSpec{Containers: []v1.Container{{Name: "main"}}},
			Status: v1.PodStatus{Phase: phase},
		}
	}
	currentRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{currentRevision, updateRevision}

	// Control: the failed outdated Pod is cleaned up when the reference is
	// resolvable.
	instance := newInstance("http")
	activePod := newOwnedPod("stale-failed-0-target-0", "rev-old", v1.PodRunning)
	failedPod := newOwnedPod("stale-failed-0-consumer-0", "rev-old", v1.PodFailed)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(activePod, failedPod).Build()
	ctrl := &realControl{Client: fakeClient, apiReader: fakeClient, inplaceControl: &fakeInplaceControl{}, recorder: record.NewFakeRecorder(10)}
	_, _, err := ctrl.Scale(ctx, instance, currentRevision, updateRevision, revisions, []*v1.Pod{activePod}, []*v1.Pod{failedPod}, &workloadsv1alpha2.RoleInstanceStatus{})
	if err != nil {
		t.Fatalf("resolvable reference must not block failed-Pod cleanup: %v", err)
	}
	if getErr := fakeClient.Get(ctx, client.ObjectKeyFromObject(failedPod), &v1.Pod{}); getErr == nil {
		t.Fatal("the control case must prove the failed Pod is cleaned up")
	}

	// A stale reference must fail closed before the failed outdated Pod is
	// deleted: its replacement would inject the stale annotation value.
	instance = newInstance("rpc")
	activePod = newOwnedPod("stale-failed-0-target-0", "rev-old", v1.PodRunning)
	failedPod = newOwnedPod("stale-failed-0-consumer-0", "rev-old", v1.PodFailed)
	fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(activePod, failedPod).Build()
	ctrl = &realControl{Client: fakeClient, apiReader: fakeClient, inplaceControl: &fakeInplaceControl{}, recorder: record.NewFakeRecorder(10)}
	_, _, err = ctrl.Scale(ctx, instance, currentRevision, updateRevision, revisions, []*v1.Pod{activePod}, []*v1.Pod{failedPod}, &workloadsv1alpha2.RoleInstanceStatus{})
	if err == nil {
		t.Fatal("a stale reference must block failed-Pod cleanup")
	}
	if !strings.Contains(err.Error(), "no longer declares") {
		t.Fatalf("the error must identify the stale reference target, got %q", err.Error())
	}
	for _, pod := range []*v1.Pod{activePod, failedPod} {
		if getErr := fakeClient.Get(ctx, client.ObjectKeyFromObject(pod), &v1.Pod{}); getErr != nil {
			t.Fatalf("no Pod may be deleted while a reference targets a removed allocation (%s): %v", pod.Name, getErr)
		}
	}
}

func TestScaleGangStaleReferenceFailsClosedAtTargetRevision(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gang-steady-0",
			Namespace: "default",
			UID:       "gang-steady-uid",
			Annotations: map[string]string{
				constants.RoleInstanceGangSchedulingAnnotationKey: "true",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "target", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{"allocations":[{"name":"rpc","env":"RPC_PORT","scope":"PodScoped"}]}`,
					}},
				}},
				{Name: "consumer", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{"references":[{"from":"gang-steady-0.target.http","env":"TARGET_PORT"}]}`,
					}},
				}},
			},
		},
	}
	newOwnedPod := func(name, revision string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: revision,
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
			Spec:   v1.PodSpec{Containers: []v1.Container{{Name: "main"}}},
			Status: v1.PodStatus{Phase: v1.PodRunning},
		}
	}
	targetPod := newOwnedPod("gang-steady-0-target-0", "rev-new")
	consumerPod := newOwnedPod("gang-steady-0-consumer-0", "rev-new")
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(targetPod, consumerPod).Build()
	ctrl := &realControl{Client: fakeClient, apiReader: fakeClient, inplaceControl: &fakeInplaceControl{}, recorder: record.NewFakeRecorder(10)}
	currentRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{currentRevision, updateRevision}

	// Pin the fail-closed semantics: the target spec is invalid, so Scale
	// keeps reporting the blocker even when every member is already at the
	// target revision and no batch would be selected. This state cannot be
	// produced through controller flows once every deletion/creation path is
	// validated; the persistent error is the defensive contract.
	_, _, err := ctrl.Scale(ctx, instance, currentRevision, updateRevision, revisions, []*v1.Pod{targetPod, consumerPod}, nil, &workloadsv1alpha2.RoleInstanceStatus{})
	if err == nil {
		t.Fatal("an invalid reference in the target spec must stay a blocker at the target revision")
	}
	if !strings.Contains(err.Error(), "no longer declares") {
		t.Fatalf("the error must identify the stale reference target, got %q", err.Error())
	}
	podList := &v1.PodList{}
	if listErr := fakeClient.List(ctx, podList, client.InNamespace(instance.Namespace)); listErr != nil {
		t.Fatalf("failed to list pods: %v", listErr)
	}
	if len(podList.Items) != 2 {
		t.Fatalf("no member Pod may be deleted, got %d pods", len(podList.Items))
	}
}

func TestUpdateRecoversAfterRollbackFromStaleReference(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	newInstance := func(targetConfig string) *workloadsv1alpha2.RoleInstance {
		return &workloadsv1alpha2.RoleInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rollback-stale-0",
				Namespace: "default",
				UID:       "rollback-stale-uid",
				// The reference target carries its allocated pod-scoped value;
				// a resolvable reference implies an allocated port.
				Annotations: map[string]string{"rollback-stale-0-target-0.http": "31000"},
			},
			Spec: workloadsv1alpha2.RoleInstanceSpec{
				UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
					Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
				},
				Components: []workloadsv1alpha2.RoleInstanceComponent{
					{Name: "target", Size: &size, Template: v1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
							portallocator.PortAllocatorAnnotationKey: targetConfig,
						}},
					}},
					{Name: "consumer", Size: &size, Template: v1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
							portallocator.PortAllocatorAnnotationKey: `{"references":[{"from":"rollback-stale-0.target.http","env":"TARGET_PORT"}]}`,
						}},
					}},
				},
			},
		}
	}
	newOwnedPod := func(name, revision string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: revision,
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       "rollback-stale-0",
					UID:        "rollback-stale-uid",
					Controller: ptr.To(true),
				}},
			},
		}
	}
	targetPod := newOwnedPod("rollback-stale-0-target-0", "rev-old")
	consumerPod := newOwnedPod("rollback-stale-0-consumer-0", "rev-old")
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(targetPod, consumerPod).Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	oldRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}
	badRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-bad"}}
	revisions := []*apps.ControllerRevision{oldRevision, badRevision}

	// The invalid update revision fails closed without deleting any member.
	instance := newInstance(`{"allocations":[{"name":"rpc","env":"RPC_PORT","scope":"PodScoped"}]}`)
	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, badRevision, revisions, []*v1.Pod{targetPod, consumerPod}, nil)
	if err == nil {
		t.Fatal("the stale reference must fail the update revision")
	}

	// Rolling the target back to the valid revision unblocks the rollout:
	// validation passes and the already-converged member Pods need no work.
	instance = newInstance(`{"allocations":[{"name":"http","env":"TARGET_PORT","scope":"PodScoped"}]}`)
	_, err = ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, oldRevision, revisions, []*v1.Pod{targetPod, consumerPod}, nil)
	if err != nil {
		t.Fatalf("rolling back to a valid revision must unblock the rollout: %v", err)
	}
	for _, pod := range []*v1.Pod{targetPod, consumerPod} {
		if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{}); getErr != nil {
			t.Fatalf("rollback recovery must not delete converged member Pods (%s): %v", pod.Name, getErr)
		}
	}
}

func TestUpdateGangInvalidPortConfigSurfacesErrorWithoutDeletion(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gang-bad-port-0",
			Namespace: "default",
			UID:       "gang-bad-port-uid",
			Annotations: map[string]string{
				constants.RoleInstanceGangSchedulingAnnotationKey: "true",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			Components: []workloadsv1alpha2.RoleInstanceComponent{{
				Name: "main",
				Size: &size,
				Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						portallocator.PortAllocatorAnnotationKey: `{invalid json}`,
					}},
				},
			}},
		},
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gang-bad-port-0-main-0",
			Namespace: "default",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "rev-old",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleInstance",
				Name:       instance.Name,
				UID:        instance.UID,
				Controller: ptr.To(true),
			}},
		},
		Spec: v1.PodSpec{Containers: []v1.Container{{Name: "main"}}},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		Build()
	ctrl := &realControl{
		Client:         fakeClient,
		inplaceControl: &fakeInplaceControl{canUpdateInPlace: true},
		recorder:       record.NewFakeRecorder(10),
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	// The gang diff fails on the invalid port config before selecting any
	// batch, so no member Pod is deleted.
	gangDiff, gangErr := ctrl.gangBatchRecreateDiff(context.Background(), instance, instancecore.New(instance),
		revisions[0], updateRevision, revisions, []*v1.Pod{pod}, nil)
	if gangErr == nil {
		t.Fatal("the invalid port-allocator config must fail the gang diff before any deletion")
	}
	if gangDiff != nil {
		t.Fatalf("an invalid port config must not start a gang batch, got %+v", gangDiff)
	}
	_, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{pod}, nil)
	if err == nil {
		t.Fatal("the invalid port-allocator config must surface an error")
	}
	if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{}); getErr != nil {
		t.Fatalf("no member Pod may be deleted while the port config is invalid: %v", getErr)
	}
}

func TestUpdateDropsStaleBaselineForTerminatingOutdatedPod(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "stale-baseline-0", Namespace: "default", UID: "stale-baseline-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "main", Size: &size},
			},
		},
	}
	newPod := func(name string, terminating bool) *v1.Pod {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: "rev-old",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
		}
		if terminating {
			now := metav1.Now()
			pod.DeletionTimestamp = &now
		}
		return pod
	}
	activePod := newPod("stale-baseline-0-main-0", false)
	terminatingPod := newPod("stale-baseline-0-main-0", true)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(activePod).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	// The persisted baseline survived a failed status write or a controller
	// restart after the old incarnation's DELETE was accepted. The terminating
	// old Pod is still visible, so the scan must drop the baseline from the
	// status under construction even without a new delete.
	newStatus := &workloadsv1alpha2.RoleInstanceStatus{
		InPlaceUpdateContainerBaselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			terminatingPod.Name: {"main": {RestartCount: 0, ImageID: "registry/rbg:old"}},
		},
	}
	_, err := ctrl.Update(context.Background(), instance, newStatus, nil, updateRevision, revisions, []*v1.Pod{activePod}, []*v1.Pod{terminatingPod})
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if _, exists := newStatus.InPlaceUpdateContainerBaselines[terminatingPod.Name]; exists {
		t.Fatal("the terminating old incarnation's baseline must be dropped from observation")
	}
}

func TestUpdateRecreatePodClearsInPlaceUpdateBaselines(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "baseline-0", Namespace: "default", UID: "baseline-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "main", Size: &size},
			},
		},
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "baseline-0-main-0",
			Namespace: "default",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: "rev-old",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
				Kind:       "RoleInstance",
				Name:       instance.Name,
				UID:        instance.UID,
				Controller: ptr.To(true),
			}},
		},
	}
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	newStatus := &workloadsv1alpha2.RoleInstanceStatus{
		// Recorded by an earlier in-place update of the same pod name. The
		// recreated Pod is a new incarnation and must not inherit it.
		InPlaceUpdateContainerBaselines: map[string]map[string]workloadsv1alpha2.ContainerUpdateBaseline{
			pod.Name: {
				"main": {RestartCount: 0, ImageID: "registry/rbg:old"},
			},
		},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	_, err := ctrl.Update(context.Background(), instance, newStatus, nil, updateRevision, revisions, []*v1.Pod{pod}, nil)
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if !apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{})) {
		t.Fatal("member pod should be deleted under RecreatePod")
	}
	if _, exists := newStatus.InPlaceUpdateContainerBaselines[pod.Name]; exists {
		t.Fatalf("in-place update baseline for the recreated pod must be dropped, got %+v", newStatus.InPlaceUpdateContainerBaselines[pod.Name])
	}
}

func TestUpdateRecreatePodWaitsForDeletionGates(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = apps.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// router depends on leader, so leader's deletion is gated by router.
	dependsOn := `{"startAfter":["leader"]}`
	size := int32(1)
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "dep-0", Namespace: "default", UID: "dep-uid"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
			Components: []workloadsv1alpha2.RoleInstanceComponent{
				{Name: "leader", Size: &size},
				{Name: "router", Size: &size, Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						componentdiscovery.ComponentDependsOnAnnotationKey: dependsOn,
					}},
				}},
			},
		},
	}
	newPod := func(name string, terminating bool) *v1.Pod {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: "rev-old",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: workloadsv1alpha2.SchemeGroupVersion.String(),
					Kind:       "RoleInstance",
					Name:       instance.Name,
					UID:        instance.UID,
					Controller: ptr.To(true),
				}},
			},
		}
		if terminating {
			now := metav1.Now()
			pod.DeletionTimestamp = &now
		}
		return pod
	}
	routerPod := newPod("dep-0-router-0", false)
	leaderPod := newPod("dep-0-leader-0", false)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(routerPod, leaderPod).
		Build()
	ctrl := &realControl{
		Client:           fakeClient,
		inplaceControl:   &fakeInplaceControl{},
		recorder:         record.NewFakeRecorder(10),
		lifecycleControl: &fakeLifecycleControl{},
	}
	updateRevision := &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev-new"}}
	revisions := []*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: "rev-old"}}, updateRevision}

	delay, err := ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{routerPod, leaderPod}, nil)
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if delay != DeletionGateRequeueAfter {
		t.Fatalf("a gated RecreatePod component must requeue as a backstop, got %v", delay)
	}

	// Only the router (the dependent) may be deleted in the first pass; leader
	// waits for the router Pod to actually disappear.
	routerGone := apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(routerPod), &v1.Pod{}))
	if !routerGone {
		t.Fatal("router pod should be deleted first")
	}
	liveLeader := &v1.Pod{}
	if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leaderPod), liveLeader); getErr != nil {
		t.Fatalf("leader pod must survive while its deletion gate is held: %v", getErr)
	}

	// A router Pod that is still terminating (classified inactive by
	// IsPodActive) must keep the leader's deletion gate closed: DELETE being
	// accepted is not enough, the Pod must actually disappear.
	terminatingRouter := newPod("dep-0-router-0", true)
	_, err = ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{liveLeader}, []*v1.Pod{terminatingRouter})
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if getErr := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leaderPod), &v1.Pod{}); getErr != nil {
		t.Fatalf("leader pod must survive while the terminating router pod still exists: %v", getErr)
	}

	// Once the router Pod is fully gone, the next pass releases the leader.
	_, err = ctrl.Update(context.Background(), instance, &workloadsv1alpha2.RoleInstanceStatus{}, nil, updateRevision, revisions, []*v1.Pod{liveLeader}, nil)
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if !apierrors.IsNotFound(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(leaderPod), &v1.Pod{})) {
		t.Fatal("leader pod should be deleted after its gate is released")
	}
}
