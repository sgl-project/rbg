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

package workloads

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
)

func newWarmupTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = workloadsv1alpha2.AddToScheme(scheme)
	return scheme
}

func newWarmupReconciler(objs ...runtime.Object) *RoleBasedGroupWarmupReconciler {
	scheme := newWarmupTestScheme()
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(objs...).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroupWarmup{}).
		Build()
	return &RoleBasedGroupWarmupReconciler{
		Client:   fakeClient,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(100),
	}
}

func makeWarmupPod(name, namespace, warmupName, warmupUID, nodeName string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				LabelWarmupName: warmupName,
				LabelWarmupUID:  warmupUID,
				LabelNodeName:   nodeName,
			},
		},
		Status: corev1.PodStatus{
			Phase: phase,
		},
	}
}

func makeWarmupNode(name, hostname string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{corev1.LabelHostname: hostname},
		},
	}
}

// warmupPodFitsNode reports whether the scheduler's node selector and required node
// affinity checks let pod run on node.
func warmupPodFitsNode(t *testing.T, pod *corev1.Pod, node *corev1.Node) bool {
	t.Helper()
	fits, err := nodeaffinity.GetRequiredNodeAffinity(pod).Match(node)
	if err != nil {
		t.Fatalf("match warmup Pod against Node %s: %v", node.Name, err)
	}
	return fits
}

// ==================== buildWarmupPod Tests ====================

func TestBuildWarmupPod_ImagePreload(t *testing.T) {
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test-warmup", Namespace: "default", UID: "uid-123"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			Tolerations: []corev1.Toleration{
				{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
			},
		},
	}

	actions := []workloadsv1alpha2.WarmupActions{
		{
			ImagePreload: &workloadsv1alpha2.ImagePreloadAction{
				Images: []string{"nginx:latest", "redis:7"},
				PullSecrets: []corev1.LocalObjectReference{
					{Name: "registry-secret"},
				},
			},
		},
	}

	pod, _ := r.buildWarmupPod(warmup, "node-1", actions)
	if pod.Labels[constants.ManagedLabelKey] != "true" {
		t.Fatal("created Warmup Pod is missing the managed marker")
	}

	// Verify containers
	if len(pod.Spec.Containers) != 2 {
		t.Fatalf("expected 2 containers, got %d", len(pod.Spec.Containers))
	}
	if pod.Spec.Containers[0].Image != "nginx:latest" {
		t.Errorf("expected image nginx:latest, got %s", pod.Spec.Containers[0].Image)
	}
	if pod.Spec.Containers[1].Image != "redis:7" {
		t.Errorf("expected image redis:7, got %s", pod.Spec.Containers[1].Image)
	}
	if pod.Spec.Containers[0].Command[2] != "exit 0" {
		t.Errorf("expected command 'exit 0', got %v", pod.Spec.Containers[0].Command)
	}
	if pod.Spec.Containers[0].ImagePullPolicy != corev1.PullIfNotPresent {
		t.Errorf("expected PullIfNotPresent, got %s", pod.Spec.Containers[0].ImagePullPolicy)
	}
	// Verify pullSecrets
	if len(pod.Spec.ImagePullSecrets) != 1 || pod.Spec.ImagePullSecrets[0].Name != "registry-secret" {
		t.Errorf("unexpected pull secrets: %v", pod.Spec.ImagePullSecrets)
	}
	// Verify tolerations propagated from spec
	if len(pod.Spec.Tolerations) != 1 || pod.Spec.Tolerations[0].Key != "nvidia.com/gpu" {
		t.Errorf("unexpected tolerations: %v", pod.Spec.Tolerations)
	}
	// Verify the Pod is pinned to node-1: it fits node-1 and no other Node
	if !warmupPodFitsNode(t, pod, makeWarmupNode("node-1", "node-1")) {
		t.Errorf("warmup Pod does not select node-1: nodeSelector %v, affinity %v",
			pod.Spec.NodeSelector, pod.Spec.Affinity)
	}
	if warmupPodFitsNode(t, pod, makeWarmupNode("node-2", "node-2")) {
		t.Errorf("warmup Pod built for node-1 also fits node-2: nodeSelector %v, affinity %v",
			pod.Spec.NodeSelector, pod.Spec.Affinity)
	}
	// Verify restartPolicy
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("expected RestartPolicyNever, got %s", pod.Spec.RestartPolicy)
	}
	// Verify labels
	if pod.Labels[LabelWarmupName] != "test-warmup" {
		t.Errorf("unexpected warmup-name label: %s", pod.Labels[LabelWarmupName])
	}
	if pod.Labels[LabelNodeName] != "node-1" {
		t.Errorf("unexpected node-name label: %s", pod.Labels[LabelNodeName])
	}
}

func TestBuildWarmupPod_ImageDedup(t *testing.T) {
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
	}

	// Two actions from different roles both reference "nginx:latest"
	actions := []workloadsv1alpha2.WarmupActions{
		{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"nginx:latest", "redis:7"}}},
		{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"nginx:latest", "busybox:1"}}},
	}

	pod, _ := r.buildWarmupPod(warmup, "node-1", actions)

	// nginx:latest should be deduplicated
	if len(pod.Spec.Containers) != 3 {
		t.Fatalf("expected 3 containers (nginx + redis + busybox), got %d", len(pod.Spec.Containers))
	}
}

func TestBuildWarmupPod_PullSecretDedup(t *testing.T) {
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
	}

	actions := []workloadsv1alpha2.WarmupActions{
		{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{
			Images:      []string{"img1:v1"},
			PullSecrets: []corev1.LocalObjectReference{{Name: "secret-a"}, {Name: "secret-b"}},
		}},
		{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{
			Images:      []string{"img2:v1"},
			PullSecrets: []corev1.LocalObjectReference{{Name: "secret-a"}, {Name: "secret-c"}},
		}},
	}

	pod, _ := r.buildWarmupPod(warmup, "node-1", actions)

	if len(pod.Spec.ImagePullSecrets) != 3 {
		t.Fatalf("expected 3 pull secrets (a, b, c deduplicated), got %d", len(pod.Spec.ImagePullSecrets))
	}
}

func TestBuildWarmupPod_CustomizedAction(t *testing.T) {
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
	}

	actions := []workloadsv1alpha2.WarmupActions{
		{CustomizedAction: &workloadsv1alpha2.CustomizedAction{
			Containers: []corev1.Container{
				{Name: "user-ctr", Image: "busybox", Command: []string{"echo", "hello"}},
			},
			Volumes: []corev1.Volume{
				{Name: "vol-a", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/tmp/a"}}},
			},
		}},
	}

	pod, _ := r.buildWarmupPod(warmup, "node-1", actions)

	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("expected 1 container, got %d", len(pod.Spec.Containers))
	}
	// Name is overwritten to "custom-0"
	if pod.Spec.Containers[0].Name != "custom-0" {
		t.Errorf("expected container name 'custom-0', got %s", pod.Spec.Containers[0].Name)
	}
	if len(pod.Spec.Volumes) != 1 || pod.Spec.Volumes[0].Name != "vol-a" {
		t.Errorf("unexpected volumes: %v", pod.Spec.Volumes)
	}
}

func TestBuildWarmupPod_VolumeConflict(t *testing.T) {
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
	}

	// Two actions define the same volume name with different specs
	actions := []workloadsv1alpha2.WarmupActions{
		{CustomizedAction: &workloadsv1alpha2.CustomizedAction{
			Containers: []corev1.Container{{Name: "c1", Image: "busybox", Command: []string{"true"}}},
			Volumes:    []corev1.Volume{{Name: "shared", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/mnt/a"}}}},
		}},
		{CustomizedAction: &workloadsv1alpha2.CustomizedAction{
			Containers: []corev1.Container{{Name: "c2", Image: "alpine", Command: []string{"true"}}},
			Volumes:    []corev1.Volume{{Name: "shared", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/mnt/b"}}}},
		}},
	}

	pod, volumeConflict := r.buildWarmupPod(warmup, "node-1", actions)

	if !volumeConflict {
		t.Fatal("expected volume conflict to be detected")
	}
	// First-wins: volume should use /mnt/a
	if len(pod.Spec.Volumes) != 1 {
		t.Fatalf("expected 1 volume (first-wins), got %d", len(pod.Spec.Volumes))
	}
	if pod.Spec.Volumes[0].HostPath.Path != "/mnt/a" {
		t.Errorf("expected first-wins volume path /mnt/a, got %s", pod.Spec.Volumes[0].HostPath.Path)
	}
}

func TestBuildWarmupPod_ContainerHashDedup(t *testing.T) {
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
	}

	// Same container spec with different names should be deduped
	actions := []workloadsv1alpha2.WarmupActions{
		{CustomizedAction: &workloadsv1alpha2.CustomizedAction{
			Containers: []corev1.Container{{Name: "ctr-from-prefill", Image: "busybox", Command: []string{"echo", "warmup"}}},
		}},
		{CustomizedAction: &workloadsv1alpha2.CustomizedAction{
			Containers: []corev1.Container{{Name: "ctr-from-decode", Image: "busybox", Command: []string{"echo", "warmup"}}},
		}},
	}

	pod, _ := r.buildWarmupPod(warmup, "node-1", actions)

	// Same spec (name excluded from hash) → only 1 container
	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("expected 1 container (deduped by hash), got %d", len(pod.Spec.Containers))
	}
}

func TestBuildWarmupPod_MixedImageAndCustom(t *testing.T) {
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
	}

	actions := []workloadsv1alpha2.WarmupActions{
		{
			ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"nginx:latest"}},
			CustomizedAction: &workloadsv1alpha2.CustomizedAction{
				Containers: []corev1.Container{{Name: "custom", Image: "busybox", Command: []string{"sh", "-c", "ls"}}},
			},
		},
	}

	pod, _ := r.buildWarmupPod(warmup, "node-1", actions)

	// 1 image preload + 1 custom
	if len(pod.Spec.Containers) != 2 {
		t.Fatalf("expected 2 containers (1 preload + 1 custom), got %d", len(pod.Spec.Containers))
	}
	if pod.Spec.Containers[0].Name != "image-preload-0" {
		t.Errorf("expected first container name 'image-preload-0', got %s", pod.Spec.Containers[0].Name)
	}
	if pod.Spec.Containers[1].Name != "custom-1" {
		t.Errorf("expected second container name 'custom-1', got %s", pod.Spec.Containers[1].Name)
	}
}

func customWarmupAction(mutate func(*workloadsv1alpha2.CustomizedAction)) workloadsv1alpha2.WarmupActions {
	action := &workloadsv1alpha2.CustomizedAction{
		Containers: []corev1.Container{{Name: "warm", Image: "busybox", Command: []string{"true"}}},
	}
	mutate(action)
	return workloadsv1alpha2.WarmupActions{CustomizedAction: action}
}

func TestMergedWarmupPullSecrets(t *testing.T) {
	tests := []struct {
		name    string
		actions []workloadsv1alpha2.WarmupActions
		want    []string
	}{
		{
			name: "nothing configured",
			actions: []workloadsv1alpha2.WarmupActions{
				{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"nginx:latest"}}},
				customWarmupAction(func(*workloadsv1alpha2.CustomizedAction) {}),
			},
		},
		{
			name: "preload secrets come first, customized secrets are unioned",
			actions: []workloadsv1alpha2.WarmupActions{
				customWarmupAction(func(action *workloadsv1alpha2.CustomizedAction) {
					action.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "custom-b"}, {Name: "shared"}}
				}),
				{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{
					Images:      []string{"nginx:latest"},
					PullSecrets: []corev1.LocalObjectReference{{Name: "preload"}, {Name: "shared"}},
				}},
			},
			want: []string{"preload", "shared", "custom-b"},
		},
		{
			name: "customized only",
			actions: []workloadsv1alpha2.WarmupActions{
				customWarmupAction(func(action *workloadsv1alpha2.CustomizedAction) {
					action.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "custom"}}
				}),
			},
			want: []string{"custom"},
		},
		{
			name: "duplicates within customized actions are collapsed",
			actions: []workloadsv1alpha2.WarmupActions{
				customWarmupAction(func(action *workloadsv1alpha2.CustomizedAction) {
					action.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "custom"}, {Name: "custom"}}
				}),
			},
			want: []string{"custom"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var secretNames []string
			for _, secret := range mergedWarmupPullSecrets(tt.actions) {
				secretNames = append(secretNames, secret.Name)
			}
			if !slices.Equal(secretNames, tt.want) {
				t.Errorf("imagePullSecrets = %v, want %v", secretNames, tt.want)
			}
		})
	}
}

func TestMergedWarmupPullSecretsDoesNotAliasInput(t *testing.T) {
	action := customWarmupAction(func(action *workloadsv1alpha2.CustomizedAction) {
		action.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "custom"}}
	})
	actions := []workloadsv1alpha2.WarmupActions{action}

	secrets := mergedWarmupPullSecrets(actions)
	secrets[0].Name = "changed"

	if action.CustomizedAction.ImagePullSecrets[0].Name != "custom" {
		t.Errorf("imagePullSecrets input was aliased: %v", action.CustomizedAction.ImagePullSecrets)
	}
}

func TestBuildWarmupPod_CustomizedPullSecrets(t *testing.T) {
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
	}
	actions := []workloadsv1alpha2.WarmupActions{
		{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{
			Images:      []string{"nginx:latest"},
			PullSecrets: []corev1.LocalObjectReference{{Name: "preload"}},
		}},
		customWarmupAction(func(action *workloadsv1alpha2.CustomizedAction) {
			action.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "custom"}, {Name: "preload"}}
		}),
	}

	pod, _ := r.buildWarmupPod(warmup, "node-1", actions)
	if len(pod.Spec.ImagePullSecrets) != 2 ||
		pod.Spec.ImagePullSecrets[0].Name != "preload" || pod.Spec.ImagePullSecrets[1].Name != "custom" {
		t.Errorf("unexpected imagePullSecrets: %v", pod.Spec.ImagePullSecrets)
	}
	// The customized containers still land alongside the preload containers.
	if len(pod.Spec.Containers) != 2 || pod.Spec.Containers[1].Name != "custom-1" {
		t.Errorf("unexpected containers: %v", pod.Spec.Containers)
	}
}

func TestBuildWarmupPod_UnsetPullSecretsStayEmpty(t *testing.T) {
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
	}
	actions := []workloadsv1alpha2.WarmupActions{
		customWarmupAction(func(*workloadsv1alpha2.CustomizedAction) {}),
	}

	pod, _ := r.buildWarmupPod(warmup, "node-1", actions)
	if pod.Spec.ImagePullSecrets != nil {
		t.Fatalf("imagePullSecrets = %v, want nil", pod.Spec.ImagePullSecrets)
	}
}

// ==================== computePermanentlyFailedNodes Tests ====================

func TestComputePermanentlyFailedNodes(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	r := newWarmupReconciler()

	tests := []struct {
		name           string
		failedPods     []*corev1.Pod
		backoffLimit   *int32
		expectedFailed map[string]bool
	}{
		{
			name:           "nil backoffLimit returns empty",
			failedPods:     []*corev1.Pod{makeWarmupPod("p1", "ns", "w", "uid", "node-1", corev1.PodFailed)},
			backoffLimit:   nil,
			expectedFailed: map[string]bool{},
		},
		{
			name: "backoffLimit=0, one failure marks node permanently failed",
			failedPods: []*corev1.Pod{
				makeWarmupPod("p1", "ns", "w", "uid", "node-1", corev1.PodFailed),
			},
			backoffLimit:   ptr.To(int32(0)),
			expectedFailed: map[string]bool{"node-1": true},
		},
		{
			name: "backoffLimit=2, node with 3 failures is permanently failed",
			failedPods: []*corev1.Pod{
				makeWarmupPod("p1", "ns", "w", "uid", "node-1", corev1.PodFailed),
				makeWarmupPod("p2", "ns", "w", "uid", "node-1", corev1.PodFailed),
				makeWarmupPod("p3", "ns", "w", "uid", "node-1", corev1.PodFailed),
			},
			backoffLimit:   ptr.To(int32(2)),
			expectedFailed: map[string]bool{"node-1": true},
		},
		{
			name: "backoffLimit=2, node with 2 failures is NOT permanently failed",
			failedPods: []*corev1.Pod{
				makeWarmupPod("p1", "ns", "w", "uid", "node-1", corev1.PodFailed),
				makeWarmupPod("p2", "ns", "w", "uid", "node-1", corev1.PodFailed),
			},
			backoffLimit:   ptr.To(int32(2)),
			expectedFailed: map[string]bool{},
		},
		{
			name: "multiple nodes, some permanently failed",
			failedPods: []*corev1.Pod{
				makeWarmupPod("p1", "ns", "w", "uid", "node-1", corev1.PodFailed),
				makeWarmupPod("p2", "ns", "w", "uid", "node-1", corev1.PodFailed),
				makeWarmupPod("p3", "ns", "w", "uid", "node-2", corev1.PodFailed),
			},
			backoffLimit:   ptr.To(int32(1)),
			expectedFailed: map[string]bool{"node-1": true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := r.computePermanentlyFailedNodes(ctx, tt.failedPods, tt.backoffLimit)
			if len(result) != len(tt.expectedFailed) {
				t.Fatalf("expected %d permanently failed nodes, got %d: %v", len(tt.expectedFailed), len(result), result)
			}
			for node := range tt.expectedFailed {
				if !result[node] {
					t.Errorf("expected node %s to be permanently failed", node)
				}
			}
		})
	}
}

// ==================== collectPendingNodes Tests ====================

func TestCollectPendingNodes(t *testing.T) {
	tests := []struct {
		name                   string
		desiredNodes           map[string][]workloadsv1alpha2.WarmupActions
		activePods             []*corev1.Pod
		succeededPods          []*corev1.Pod
		permanentlyFailedNodes map[string]bool
		expectedPending        []string
	}{
		{
			name: "all nodes pending when no pods exist",
			desiredNodes: map[string][]workloadsv1alpha2.WarmupActions{
				"node-1": {{}},
				"node-2": {{}},
			},
			activePods:             nil,
			succeededPods:          nil,
			permanentlyFailedNodes: map[string]bool{},
			expectedPending:        []string{"node-1", "node-2"},
		},
		{
			name: "active pod occupies node",
			desiredNodes: map[string][]workloadsv1alpha2.WarmupActions{
				"node-1": {{}},
				"node-2": {{}},
			},
			activePods:             []*corev1.Pod{makeWarmupPod("p1", "ns", "w", "uid", "node-1", corev1.PodRunning)},
			succeededPods:          nil,
			permanentlyFailedNodes: map[string]bool{},
			expectedPending:        []string{"node-2"},
		},
		{
			name: "succeeded pod occupies node",
			desiredNodes: map[string][]workloadsv1alpha2.WarmupActions{
				"node-1": {{}},
				"node-2": {{}},
			},
			activePods:             nil,
			succeededPods:          []*corev1.Pod{makeWarmupPod("p1", "ns", "w", "uid", "node-1", corev1.PodSucceeded)},
			permanentlyFailedNodes: map[string]bool{},
			expectedPending:        []string{"node-2"},
		},
		{
			name: "permanently failed node excluded",
			desiredNodes: map[string][]workloadsv1alpha2.WarmupActions{
				"node-1": {{}},
				"node-2": {{}},
				"node-3": {{}},
			},
			activePods:             nil,
			succeededPods:          nil,
			permanentlyFailedNodes: map[string]bool{"node-2": true},
			expectedPending:        []string{"node-1", "node-3"},
		},
		{
			name: "no pending nodes when all covered",
			desiredNodes: map[string][]workloadsv1alpha2.WarmupActions{
				"node-1": {{}},
				"node-2": {{}},
			},
			activePods:             []*corev1.Pod{makeWarmupPod("p1", "ns", "w", "uid", "node-1", corev1.PodRunning)},
			succeededPods:          []*corev1.Pod{makeWarmupPod("p2", "ns", "w", "uid", "node-2", corev1.PodSucceeded)},
			permanentlyFailedNodes: map[string]bool{},
			expectedPending:        []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := collectPendingNodes(tt.desiredNodes, tt.activePods, tt.succeededPods, tt.permanentlyFailedNodes)
			if len(result) != len(tt.expectedPending) {
				t.Fatalf("expected %d pending nodes, got %d: %v", len(tt.expectedPending), len(result), result)
			}
			// Result is sorted
			for i, node := range tt.expectedPending {
				if result[i] != node {
					t.Errorf("expected pending[%d]=%s, got %s", i, node, result[i])
				}
			}
		})
	}
}

func TestReconcileStampsMonotonicWarmupAttempt(t *testing.T) {
	ctx := context.Background()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "retry-attempt", Namespace: "default", UID: "uid-retry-attempt"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			Policies: &workloadsv1alpha2.WarmupPolicies{BackoffLimitPerNode: ptr.To(int32(2))},
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames: []string{"node-1"},
				WarmupActions: workloadsv1alpha2.WarmupActions{CustomizedAction: &workloadsv1alpha2.CustomizedAction{
					Containers: []corev1.Container{{Name: "check", Image: "busybox"}},
				}},
			},
		},
	}
	failed := makeWarmupPod("retry-attempt-1", warmup.Namespace, warmup.Name, string(warmup.UID), "node-1", corev1.PodFailed)
	failed.Labels["workloads.x-k8s.io/warmup-attempt"] = "1"
	r := newWarmupReconciler(warmup, failed)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(warmup.Namespace)); err != nil {
		t.Fatalf("list pods: %v", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase != corev1.PodFailed {
			if got := pod.Labels["workloads.x-k8s.io/warmup-attempt"]; got != "2" {
				t.Fatalf("expected retry attempt 2, got %q on pod %s", got, pod.Name)
			}
			return
		}
	}
	t.Fatalf("expected a retry pod, got %#v", pods.Items)
}

// ==================== requeueForTimeout Tests ====================

func TestRequeueForTimeout(t *testing.T) {
	r := newWarmupReconciler()
	now := metav1.Now()
	pastTime := metav1.NewTime(now.Add(-5 * time.Minute))

	tests := []struct {
		name           string
		warmup         *workloadsv1alpha2.RoleBasedGroupWarmup
		expectRequeue  bool
		expectMaxDelay bool
	}{
		{
			name: "no policies, no requeue",
			warmup: &workloadsv1alpha2.RoleBasedGroupWarmup{
				Spec:   workloadsv1alpha2.RoleBasedGroupWarmupSpec{},
				Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{StartTime: &now},
			},
			expectRequeue: false,
		},
		{
			name: "no globalTimeout, no requeue",
			warmup: &workloadsv1alpha2.RoleBasedGroupWarmup{
				Spec:   workloadsv1alpha2.RoleBasedGroupWarmupSpec{Policies: &workloadsv1alpha2.WarmupPolicies{}},
				Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{StartTime: &now},
			},
			expectRequeue: false,
		},
		{
			name: "no startTime, no requeue",
			warmup: &workloadsv1alpha2.RoleBasedGroupWarmup{
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					Policies: &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(600))},
				},
				Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{},
			},
			expectRequeue: false,
		},
		{
			name: "completed phase, no requeue",
			warmup: &workloadsv1alpha2.RoleBasedGroupWarmup{
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					Policies: &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(600))},
				},
				Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
					Phase:     workloadsv1alpha2.WarmupJobPhaseCompleted,
					StartTime: &now,
				},
			},
			expectRequeue: false,
		},
		{
			name: "remaining > MaxRequeueDelay, capped at MaxRequeueDelay",
			warmup: &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: now},
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					Policies: &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(86400))}, // 1 day
				},
				Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
					Phase:     workloadsv1alpha2.WarmupJobPhaseRunning,
					StartTime: &now,
				},
			},
			expectRequeue:  true,
			expectMaxDelay: true,
		},
		{
			name: "remaining < MaxRequeueDelay, use actual remaining",
			warmup: &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: pastTime},
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					Policies: &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(600))}, // 10 min
				},
				Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
					Phase:     workloadsv1alpha2.WarmupJobPhaseRunning,
					StartTime: &pastTime, // 5 min ago → 5 min remaining
				},
			},
			expectRequeue:  true,
			expectMaxDelay: false,
		},
		{
			name: "already timed out, no requeue",
			warmup: &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: pastTime},
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					Policies: &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(60))}, // 1 min
				},
				Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
					Phase:     workloadsv1alpha2.WarmupJobPhaseRunning,
					StartTime: &pastTime, // 5 min ago → already timed out
				},
			},
			expectRequeue: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := r.requeueForTimeout(tt.warmup)
			if tt.expectRequeue {
				if result.RequeueAfter == 0 {
					t.Fatal("expected requeue but got zero RequeueAfter")
				}
				if tt.expectMaxDelay && result.RequeueAfter != MaxRequeueDelay {
					t.Errorf("expected MaxRequeueDelay (%v), got %v", MaxRequeueDelay, result.RequeueAfter)
				}
				if !tt.expectMaxDelay && result.RequeueAfter >= MaxRequeueDelay {
					t.Errorf("expected remaining < MaxRequeueDelay, got %v", result.RequeueAfter)
				}
			} else {
				if result.RequeueAfter != 0 {
					t.Errorf("expected no requeue, got RequeueAfter=%v", result.RequeueAfter)
				}
			}
		})
	}
}

// ==================== reconcileFinished (TTL) Tests ====================

func TestReconcileFinished_NoTTL(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
		Spec:       workloadsv1alpha2.RoleBasedGroupWarmupSpec{},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
			Phase: workloadsv1alpha2.WarmupJobPhaseCompleted,
		},
	}
	r := newWarmupReconciler(warmup)

	result, err := r.reconcileFinished(ctx, warmup)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("expected no requeue when TTL not set, got %v", result.RequeueAfter)
	}
}

func TestReconcileFinished_TTLNotExpired(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	completionTime := metav1.NewTime(time.Now().Add(-30 * time.Second))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			Policies: &workloadsv1alpha2.WarmupPolicies{
				TTLSecondsAfterFinished: ptr.To(int32(120)), // 2 minutes
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
			Phase:          workloadsv1alpha2.WarmupJobPhaseCompleted,
			CompletionTime: &completionTime,
		},
	}
	r := newWarmupReconciler(warmup)

	result, err := r.reconcileFinished(ctx, warmup)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// TTL not expired (120s - 30s = ~90s remaining)
	if result.RequeueAfter == 0 {
		t.Fatal("expected requeue when TTL not expired")
	}
	if result.RequeueAfter > 91*time.Second || result.RequeueAfter < 88*time.Second {
		t.Errorf("expected remaining ~90s, got %v", result.RequeueAfter)
	}
}

func TestReconcileFinished_TTLExpired(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	completionTime := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			Policies: &workloadsv1alpha2.WarmupPolicies{
				TTLSecondsAfterFinished: ptr.To(int32(60)), // 1 minute
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
			Phase:          workloadsv1alpha2.WarmupJobPhaseCompleted,
			CompletionTime: &completionTime,
		},
	}
	r := newWarmupReconciler(warmup)

	result, err := r.reconcileFinished(ctx, warmup)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("expected no requeue after deletion, got %v", result.RequeueAfter)
	}

	// Verify CR is deleted
	deleted := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	err = r.Get(ctx, types.NamespacedName{Name: "test", Namespace: "default"}, deleted)
	if err == nil {
		t.Fatal("expected warmup CR to be deleted")
	}
}

// ==================== Reconcile (integration-level) Tests ====================

func TestReconcile_PausedSkipsTerminalPhase(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	paused := true
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			Paused: &paused,
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames:     []string{"node-1"},
				WarmupActions: workloadsv1alpha2.WarmupActions{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"img:v1"}}},
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
			Phase: workloadsv1alpha2.WarmupJobPhaseCompleted,
		},
	}
	r := newWarmupReconciler(warmup)

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "test", Namespace: "default"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Phase should remain Completed (not be overwritten to Paused)
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	_ = r.Get(ctx, types.NamespacedName{Name: "test", Namespace: "default"}, updated)
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Errorf("expected phase Completed (protected), got %s", updated.Status.Phase)
	}
}

func TestReconcile_PausedSetsPhase(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	paused := true
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			Paused: &paused,
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames:     []string{"node-1"},
				WarmupActions: workloadsv1alpha2.WarmupActions{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"img:v1"}}},
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
			Phase: workloadsv1alpha2.WarmupJobPhaseRunning,
		},
	}
	r := newWarmupReconciler(warmup)

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "test", Namespace: "default"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	_ = r.Get(ctx, types.NamespacedName{Name: "test", Namespace: "default"}, updated)
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhasePaused {
		t.Errorf("expected phase Paused, got %s", updated.Status.Phase)
	}
}

func TestReconcile_DesiredZeroCompletesImmediately(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeSelector:  map[string]string{"gpu": "true"},
				WarmupActions: workloadsv1alpha2.WarmupActions{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"img:v1"}}},
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{},
	}
	r := newWarmupReconciler(warmup)

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "test", Namespace: "default"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	_ = r.Get(ctx, types.NamespacedName{Name: "test", Namespace: "default"}, updated)
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Errorf("expected Completed when no nodes match, got %s", updated.Status.Phase)
	}
	if updated.Status.Desired != 0 {
		t.Errorf("expected desired=0, got %d", updated.Status.Desired)
	}
}

func TestReconcile_CreatesPodForTargetNodes(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames:     []string{"node-1", "node-2"},
				WarmupActions: workloadsv1alpha2.WarmupActions{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"nginx:latest"}}},
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{},
	}
	r := newWarmupReconciler(warmup)

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "test", Namespace: "default"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify pods were created
	podList := &corev1.PodList{}
	_ = r.List(ctx, podList)
	if len(podList.Items) != 2 {
		t.Fatalf("expected 2 pods created, got %d", len(podList.Items))
	}

	// Verify status
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	_ = r.Get(ctx, types.NamespacedName{Name: "test", Namespace: "default"}, updated)
	if updated.Status.Desired != 2 {
		t.Errorf("expected desired=2, got %d", updated.Status.Desired)
	}
	if updated.Status.Active != 2 {
		t.Errorf("expected active=2, got %d", updated.Status.Active)
	}
}

func TestReconcile_RespectsParallelism(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			Policies: &workloadsv1alpha2.WarmupPolicies{
				Parallelism: ptr.To(int32(1)),
			},
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames:     []string{"node-1", "node-2", "node-3"},
				WarmupActions: workloadsv1alpha2.WarmupActions{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"nginx:latest"}}},
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{},
	}
	r := newWarmupReconciler(warmup)

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "test", Namespace: "default"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Only 1 pod should be created due to parallelism=1
	podList := &corev1.PodList{}
	_ = r.List(ctx, podList)
	if len(podList.Items) != 1 {
		t.Fatalf("expected 1 pod (parallelism=1), got %d", len(podList.Items))
	}
}

func TestReconcile_InvalidImageFailsWarmup(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid-image", Namespace: "default", UID: "uid-invalid-image"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames: []string{"node-1"},
				WarmupActions: workloadsv1alpha2.WarmupActions{
					ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{""}},
				},
			},
		},
	}
	r := newWarmupReconciler(warmup)

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}, updated); err != nil {
		t.Fatalf("failed to get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("expected Failed phase, got %q", updated.Status.Phase)
	}
	if len(updated.Status.Conditions) == 0 || updated.Status.Conditions[0].Reason != "InvalidWarmupSpec" {
		t.Fatalf("expected InvalidWarmupSpec condition, got %#v", updated.Status.Conditions)
	}

	pods := &corev1.PodList{}
	if err := r.List(ctx, pods); err != nil {
		t.Fatalf("failed to list pods: %v", err)
	}
	if len(pods.Items) != 0 {
		t.Fatalf("invalid warmup should not create pods, got %d", len(pods.Items))
	}
}

func TestReconcile_InvalidTargetNodeNameFailsWarmup(t *testing.T) {
	tests := []struct {
		name     string
		nodeName string
	}{
		{name: "empty", nodeName: ""},
		{name: "underscore and uppercase", nodeName: "Node_1"},
		{name: "longer than 253 characters", nodeName: strings.Repeat("a", 254)},
		// The echoed value is truncated so the condition message stays bounded.
		{name: "very long", nodeName: strings.Repeat("A", 40000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
			warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid-node-name", Namespace: "default", UID: "uid-invalid-node-name"},
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					TargetNodes: &workloadsv1alpha2.TargetNodes{
						NodeNames: []string{"node-1", tt.nodeName},
						WarmupActions: workloadsv1alpha2.WarmupActions{
							ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
						},
					},
				},
			}
			r := newWarmupReconciler(warmup)

			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}}); err != nil {
				t.Fatalf("unexpected reconcile error: %v", err)
			}

			updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
			if err := r.Get(ctx, types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}, updated); err != nil {
				t.Fatalf("failed to get warmup: %v", err)
			}
			if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
				t.Fatalf("expected Failed phase, got %q", updated.Status.Phase)
			}
			if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond == nil || cond.Reason != "InvalidWarmupSpec" ||
				!strings.Contains(cond.Message, "spec.targetNodes.nodeNames[1]") {
				t.Fatalf("expected Failed condition with reason InvalidWarmupSpec naming nodeNames[1], got %#v", updated.Status.Conditions)
			}
			if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); len(cond.Message) > 1024 {
				t.Fatalf("Failed condition message should echo a bounded prefix of the Node name, got %d bytes", len(cond.Message))
			}

			pods := &corev1.PodList{}
			if err := r.List(ctx, pods); err != nil {
				t.Fatalf("failed to list pods: %v", err)
			}
			if len(pods.Items) != 0 {
				t.Fatalf("invalid warmup should not create pods, got %d", len(pods.Items))
			}
		})
	}
}

func TestValidateWarmupSpecAcceptsValidTargetNodeNames(t *testing.T) {
	spec := workloadsv1alpha2.RoleBasedGroupWarmupSpec{
		TargetNodes: &workloadsv1alpha2.TargetNodes{
			// Names longer than the 63-character label value limit are valid Node names;
			// the tracking label carries a label-safe form of them.
			NodeNames: []string{"node-1", "ip-10-0-1-23.ec2.internal", strings.Repeat("a", 63),
				strings.Repeat("a", 64), strings.Repeat("a", 253)},
			WarmupActions: workloadsv1alpha2.WarmupActions{
				ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
			},
		},
	}
	if err := validateWarmupSpec(spec); err != nil {
		t.Fatalf("valid Node names should pass validation: %v", err)
	}
}

func TestReconcile_InvalidCustomizedContainerImageFailsWarmup(t *testing.T) {
	tests := []struct {
		name  string
		image string
	}{
		{name: "empty", image: ""},
		{name: "whitespace", image: " \t"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
			warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid-custom-image", Namespace: "default", UID: types.UID(tt.name)},
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					TargetNodes: &workloadsv1alpha2.TargetNodes{
						NodeNames: []string{"node-1"},
						WarmupActions: workloadsv1alpha2.WarmupActions{
							CustomizedAction: &workloadsv1alpha2.CustomizedAction{
								Containers: []corev1.Container{{Name: "custom", Image: tt.image}},
							},
						},
					},
				},
			}
			r := newWarmupReconciler(warmup)

			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}}); err != nil {
				t.Fatalf("unexpected reconcile error: %v", err)
			}

			updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
				t.Fatalf("failed to get warmup: %v", err)
			}
			if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
				t.Fatalf("expected Failed phase, got %q", updated.Status.Phase)
			}
			if len(updated.Status.Conditions) == 0 || updated.Status.Conditions[0].Reason != "InvalidWarmupSpec" {
				t.Fatalf("expected InvalidWarmupSpec condition, got %#v", updated.Status.Conditions)
			}

			pods := &corev1.PodList{}
			if err := r.List(ctx, pods); err != nil {
				t.Fatalf("failed to list pods: %v", err)
			}
			if len(pods.Items) != 0 {
				t.Fatalf("invalid warmup should not create pods, got %d", len(pods.Items))
			}
		})
	}
}

func TestValidateWarmupActionsExecutionFields(t *testing.T) {
	tests := []struct {
		name    string
		action  workloadsv1alpha2.WarmupActions
		wantErr string
	}{
		{
			name: "zero timeout",
			action: workloadsv1alpha2.WarmupActions{CustomizedAction: &workloadsv1alpha2.CustomizedAction{
				Containers:     []corev1.Container{{Name: "check", Image: "busybox"}},
				TimeoutSeconds: ptr.To(int64(0)),
			}},
			wantErr: "timeoutSeconds must be greater than 0",
		},
		{
			name: "unsupported completion policy",
			action: workloadsv1alpha2.WarmupActions{CustomizedAction: &workloadsv1alpha2.CustomizedAction{
				Containers:       []corev1.Container{{Name: "check", Image: "busybox"}},
				CompletionPolicy: workloadsv1alpha2.CustomizedActionCompletionPolicy("AnySucceeded"),
			}},
			wantErr: "unsupported completionPolicy",
		},
		{
			name: "legacy empty policy",
			action: workloadsv1alpha2.WarmupActions{CustomizedAction: &workloadsv1alpha2.CustomizedAction{
				Containers: []corev1.Container{{Name: "check", Image: "busybox"}},
			}},
		},
		{
			name: "all succeeded",
			action: workloadsv1alpha2.WarmupActions{CustomizedAction: &workloadsv1alpha2.CustomizedAction{
				Containers:       []corev1.Container{{Name: "check", Image: "busybox"}},
				TimeoutSeconds:   ptr.To(int64(30)),
				CompletionPolicy: workloadsv1alpha2.CustomizedActionCompletionPolicyAllSucceeded,
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateWarmupActions("spec.targetNodes", tt.action)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestValidateWarmupSpecReportsDeterministicTargetPath(t *testing.T) {
	tests := []struct {
		name       string
		spec       workloadsv1alpha2.RoleBasedGroupWarmupSpec
		wantTarget string
	}{
		{
			name: "target nodes",
			spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
				TargetNodes: &workloadsv1alpha2.TargetNodes{
					WarmupActions: workloadsv1alpha2.WarmupActions{
						ImagePreload: &workloadsv1alpha2.ImagePreloadAction{},
					},
				},
			},
			wantTarget: "spec.targetNodes",
		},
		{
			name: "sorted rbg roles",
			spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
				TargetRoleBasedGroup: &workloadsv1alpha2.TargetRoleBasedGroup{
					Roles: map[string]workloadsv1alpha2.WarmupActions{
						"zeta":  {ImagePreload: &workloadsv1alpha2.ImagePreloadAction{}},
						"alpha": {ImagePreload: &workloadsv1alpha2.ImagePreloadAction{}},
					},
				},
			},
			wantTarget: `spec.targetRoleBasedGroup.roles["alpha"]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateWarmupSpec(tt.spec)
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !strings.Contains(err.Error(), tt.wantTarget) {
				t.Fatalf("expected target path %q in error, got %q", tt.wantTarget, err)
			}
		})
	}
}

func TestReconcile_PropagatesPodCreateError(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "create-error", Namespace: "default", UID: "uid-create-error"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames:     []string{"node-1"},
				WarmupActions: workloadsv1alpha2.WarmupActions{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}}},
			},
		},
	}
	createErr := errors.New("injected pod create failure")
	scheme := newWarmupTestScheme()
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(warmup).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroupWarmup{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.Pod); ok {
					return createErr
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	r := &RoleBasedGroupWarmupReconciler{Client: fakeClient, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if !errors.Is(err, createErr) {
		t.Fatalf("expected Pod create error to be propagated, got %v", err)
	}
}

func TestReconcile_PropagatesOwnerReferenceError(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "owner-reference-error", Namespace: "default", UID: "uid-owner-reference-error"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames:     []string{"node-1"},
				WarmupActions: workloadsv1alpha2.WarmupActions{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}}},
			},
		},
	}
	r := newWarmupReconciler(warmup)
	r.Scheme = runtime.NewScheme()

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err == nil || !strings.Contains(err.Error(), "set owner reference") {
		t.Fatalf("expected owner-reference error to be propagated, got %v", err)
	}
}

// Superseded by TestReconcile_MissingTargetRBGRecoversWhenCreatedLater and
// TestReconcile_MissingTargetRBGFailsAfterGlobalTimeout: a missing target is no
// longer an immediate terminal failure.
func TestReconcile_MissingTargetRBGDoesNotFailImmediately(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-rbg", Namespace: "default", UID: "uid-missing-rbg"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetRoleBasedGroup: &workloadsv1alpha2.TargetRoleBasedGroup{
				Name: "does-not-exist",
				Roles: map[string]workloadsv1alpha2.WarmupActions{
					"worker": {ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}}},
				},
			},
		},
	}
	r := newWarmupReconciler(warmup)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}})
	if err != nil {
		t.Fatalf("missing target should wait without reconcile error: %v", err)
	}
	if result.RequeueAfter != TargetWaitRequeuePeriod {
		t.Fatalf("missing target should requeue after %s, got %#v", TargetWaitRequeuePeriod, result)
	}

	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}, updated); err != nil {
		t.Fatalf("failed to get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseRunning {
		t.Fatalf("expected Running phase while waiting, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond != nil {
		t.Fatalf("must not record a terminal Failed condition while waiting, got %#v", cond)
	}
}

func TestReconcile_InvalidLegacyActionsFailBeforeNodeDiscovery(t *testing.T) {
	tests := []struct {
		name    string
		actions workloadsv1alpha2.WarmupActions
	}{
		{
			name: "empty image list",
			actions: workloadsv1alpha2.WarmupActions{
				ImagePreload: &workloadsv1alpha2.ImagePreloadAction{},
			},
		},
		{
			name: "empty customized containers",
			actions: workloadsv1alpha2.WarmupActions{
				CustomizedAction: &workloadsv1alpha2.CustomizedAction{},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
			warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid-legacy", Namespace: "default", UID: types.UID(tt.name)},
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					TargetNodes: &workloadsv1alpha2.TargetNodes{
						NodeSelector:  map[string]string{"does-not-exist": "true"},
						WarmupActions: tt.actions,
					},
				},
			}
			r := newWarmupReconciler(warmup)

			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}}); err != nil {
				t.Fatalf("unexpected reconcile error: %v", err)
			}

			updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
			if err := r.Get(ctx, types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}, updated); err != nil {
				t.Fatalf("failed to get warmup: %v", err)
			}
			if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
				t.Fatalf("expected Failed phase, got %q", updated.Status.Phase)
			}
			if len(updated.Status.Conditions) == 0 || updated.Status.Conditions[0].Reason != "InvalidWarmupSpec" {
				t.Fatalf("expected InvalidWarmupSpec condition, got %#v", updated.Status.Conditions)
			}
		})
	}
}

func TestReconcile_InvalidSpecCleansUpExistingPods(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid-update", Namespace: "default", UID: "uid-invalid-update"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames: []string{"node-1"},
				WarmupActions: workloadsv1alpha2.WarmupActions{
					ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{" "}},
				},
			},
		},
	}
	activePod := makeWarmupPod("invalid-update-node-1", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodRunning)
	r := newWarmupReconciler(warmup, activePod)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, types.NamespacedName{Name: warmup.Name, Namespace: warmup.Namespace}, updated); err != nil {
		t.Fatalf("failed to get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed || updated.Status.Active != 0 {
		t.Fatalf("expected Failed with no active pods, got phase=%q active=%d", updated.Status.Phase, updated.Status.Active)
	}
	if err := r.Get(ctx, types.NamespacedName{Name: activePod.Name, Namespace: activePod.Namespace}, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected active warmup pod to be deleted, got err=%v", err)
	}
}

func roleTargetPod(name, rbgName, roleName, nodeName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				constants.GroupNameLabelKey: rbgName,
				constants.RoleNameLabelKey:  roleName,
			},
		},
		Spec:   corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func targetRBGWithRoles(name string, roles ...string) *workloadsv1alpha2.RoleBasedGroup {
	specs := make([]workloadsv1alpha2.RoleSpec, 0, len(roles))
	for _, role := range roles {
		specs = append(specs, workloadsv1alpha2.RoleSpec{Name: role, Replicas: ptr.To(int32(1))})
	}
	return &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       workloadsv1alpha2.RoleBasedGroupSpec{Roles: specs},
	}
}

func TestReconcile_MergesPullSecretsAcrossRoles(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "merged-pull-secrets", Namespace: "default", UID: "uid-merged-pull-secrets"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetRoleBasedGroup: &workloadsv1alpha2.TargetRoleBasedGroup{
				Name: "merged-secrets-rbg",
				Roles: map[string]workloadsv1alpha2.WarmupActions{
					"prefill": {ImagePreload: &workloadsv1alpha2.ImagePreloadAction{
						Images:      []string{"busybox:1.36"},
						PullSecrets: []corev1.LocalObjectReference{{Name: "preload-secret"}},
					}},
					"decode": customWarmupAction(func(action *workloadsv1alpha2.CustomizedAction) {
						action.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "custom-secret"}}
					}),
				},
			},
		},
	}
	r := newWarmupReconciler(warmup,
		targetRBGWithRoles("merged-secrets-rbg", "prefill", "decode"),
		roleTargetPod("merged-secrets-rbg-prefill-0", "merged-secrets-rbg", "prefill", "node-1"),
		roleTargetPod("merged-secrets-rbg-decode-0", "merged-secrets-rbg", "decode", "node-1"),
	)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase == workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("pull secrets must merge instead of failing: %#v", updated.Status.Conditions)
	}

	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	if len(pods.Items) != 1 {
		t.Fatalf("expected one merged warmup pod, got %d", len(pods.Items))
	}
	secretNames := make([]string, 0, len(pods.Items[0].Spec.ImagePullSecrets))
	for _, secret := range pods.Items[0].Spec.ImagePullSecrets {
		secretNames = append(secretNames, secret.Name)
	}
	if !slices.Equal(secretNames, []string{"preload-secret", "custom-secret"}) {
		t.Fatalf("unexpected merged pull secrets: %v", secretNames)
	}
}

// TestGetDesiredNodes_MergesRoleActionsInRoleNameOrder pins the order in which
// roles sharing a node contribute their actions. buildWarmupPod merges them
// first-wins, so when two roles define the same volume name differently the
// winner must not depend on map iteration order: otherwise a retry or a
// controller restart can build the Pod for the same node with another volume.
func TestGetDesiredNodes_MergesRoleActionsInRoleNameOrder(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	roles := []string{"decode", "prefill", "router", "scheduler"}
	roleActions := make(map[string]workloadsv1alpha2.WarmupActions, len(roles))
	targetPods := make([]corev1.Pod, 0, len(roles))
	for _, role := range roles {
		hostPath := "/mnt/" + role
		roleActions[role] = customWarmupAction(func(action *workloadsv1alpha2.CustomizedAction) {
			action.Containers[0].Name = "warm-" + role
			action.Containers[0].Command = []string{"echo", role}
			action.Volumes = []corev1.Volume{{
				Name:         "model",
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: hostPath}},
			}}
		})
		targetPods = append(targetPods, *roleTargetPod("ordered-rbg-"+role+"-0", "ordered-rbg", role, "node-1"))
	}
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "ordered", Namespace: "default", UID: "uid-ordered"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetRoleBasedGroup: &workloadsv1alpha2.TargetRoleBasedGroup{Name: "ordered-rbg", Roles: roleActions},
		},
	}
	r := newWarmupReconciler()

	for i := 0; i < 64; i++ {
		desired, err := r.getDesiredNodesToWarmup(ctx, *warmup, targetPods)
		if err != nil {
			t.Fatalf("getDesiredNodesToWarmup: %v", err)
		}
		actions := desired["node-1"]
		if len(actions) != len(roles) {
			t.Fatalf("expected %d merged actions on node-1, got %d", len(roles), len(actions))
		}
		got := make([]string, 0, len(actions))
		for _, action := range actions {
			got = append(got, action.CustomizedAction.Containers[0].Name)
		}
		want := []string{"warm-decode", "warm-prefill", "warm-router", "warm-scheduler"}
		if !slices.Equal(got, want) {
			t.Fatalf("iteration %d: actions merged in order %v, want role-name order %v", i, got, want)
		}

		// Each conflicting volume emits a warning event; use a fresh recorder so
		// the buffered fake recorder never blocks.
		r.Recorder = record.NewFakeRecorder(len(roles))
		pod, conflict := r.buildWarmupPod(warmup, "node-1", actions)
		if !conflict {
			t.Fatalf("iteration %d: expected a volume conflict", i)
		}
		if len(pod.Spec.Volumes) != 1 || pod.Spec.Volumes[0].HostPath.Path != "/mnt/decode" {
			t.Fatalf("iteration %d: expected the first role by name to win the volume, got %#v", i, pod.Spec.Volumes)
		}
	}
}

func TestGetDesiredNodes_UsesAPIReaderAfterCachedRBGMiss(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "cached-miss", Namespace: "default", UID: "uid-cached-miss"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetRoleBasedGroup: &workloadsv1alpha2.TargetRoleBasedGroup{
				Name: "target-rbg",
				Roles: map[string]workloadsv1alpha2.WarmupActions{
					"worker": {ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}}},
				},
			},
		},
	}
	rbg := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Name: "target-rbg", Namespace: "default"}}
	targetPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "target-rbg-worker-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "target-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: "node-1"},
	}
	scheme := newWarmupTestScheme()
	cachedClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(warmup).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok && key.Name == rbg.Name {
					return apierrors.NewNotFound(workloadsv1alpha2.GroupVersion.WithResource("rolebasedgroups").GroupResource(), key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(rbg, targetPod).Build()
	r := &RoleBasedGroupWarmupReconciler{Client: cachedClient, apiReader: apiClient, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}

	targetRBG, targetPods, err := r.getTargetRoleBasedGroupState(ctx, *warmup)
	if err != nil {
		t.Fatalf("cached miss should fall back to API reader: %v", err)
	}
	if targetRBG == nil || targetRBG.Name != rbg.Name {
		t.Fatalf("expected target RBG from API reader, got %#v", targetRBG)
	}
	desired, err := r.getDesiredNodesToWarmup(ctx, *warmup, targetPods)
	if err != nil {
		t.Fatalf("cached miss should fall back to API reader: %v", err)
	}
	if len(desired) != 1 || len(desired["node-1"]) != 1 {
		t.Fatalf("expected actions for node-1, got %#v", desired)
	}
}

// ==================== Target readiness / ordering regression tests ====================

func warmupTargetRBGSpec(name string) workloadsv1alpha2.RoleBasedGroupWarmupSpec {
	return workloadsv1alpha2.RoleBasedGroupWarmupSpec{
		TargetRoleBasedGroup: &workloadsv1alpha2.TargetRoleBasedGroup{
			Name: name,
			Roles: map[string]workloadsv1alpha2.WarmupActions{
				"worker": {ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}}},
			},
		},
	}
}

func targetRBGWithWorkerRole(name string, replicas int32) *workloadsv1alpha2.RoleBasedGroup {
	return &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "worker", Replicas: ptr.To(replicas)},
			},
		},
	}
}

func makeTargetPod(name, rbgName, nodeName string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels: map[string]string{
				constants.GroupNameLabelKey: rbgName,
				constants.RoleNameLabelKey:  "worker",
			},
		},
		Spec:   corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// A target RoleBasedGroup created after the Warmup must be picked up instead of
// permanently failing the one-shot Warmup.
func TestReconcile_MissingTargetRBGRecoversWhenCreatedLater(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "late-target", Namespace: "default", UID: "uid-late-target"},
		Spec:       warmupTargetRBGSpec("late-rbg"),
	}
	r := newWarmupReconciler(warmup)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if result.RequeueAfter == 0 {
		t.Fatalf("missing target should requeue while waiting, got %#v", result)
	}

	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseRunning {
		t.Fatalf("expected Running while waiting for target, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != "RoleBasedGroupNotFound" {
		t.Fatalf("expected TargetReady=False/RoleBasedGroupNotFound, got %#v", updated.Status.Conditions)
	}

	// The target appears; the Warmup must now proceed.
	rbg := targetRBGWithWorkerRole("late-rbg", 1)
	targetPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "late-rbg-worker-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "late-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: "node-1"},
	}
	if err := r.Create(ctx, rbg); err != nil {
		t.Fatalf("create rbg: %v", err)
	}
	if err := r.Create(ctx, targetPod); err != nil {
		t.Fatalf("create target pod: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("reconcile after target created: %v", err)
	}

	after := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), after); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if after.Status.Phase == workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("warmup must recover once the target exists, got %q (%#v)", after.Status.Phase, after.Status.Conditions)
	}
	if cond := apimeta.FindStatusCondition(after.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionTrue {
		t.Fatalf("expected TargetReady=True after target exists, got %#v", after.Status.Conditions)
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	if len(pods.Items) != 1 {
		t.Fatalf("expected 1 warmup pod once target is ready, got %d", len(pods.Items))
	}
}

// A partially scheduled selected role must not start a warmup for only the bound node.
func TestReconcile_PartiallyScheduledSelectedRoleWaits(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "partial-scheduling", Namespace: "default", UID: "uid-partial-scheduling"},
		Spec:       warmupTargetRBGSpec("partial-scheduling-rbg"),
	}
	rbg := targetRBGWithWorkerRole("partial-scheduling-rbg", 2)
	boundPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "partial-scheduling-worker-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "partial-scheduling-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: "node-0"},
	}
	pendingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "partial-scheduling-worker-1", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "partial-scheduling-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: ""},
	}
	r := newWarmupReconciler(warmup, rbg, boundPod, pendingPod)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("reconcile with partially scheduled role: %v", err)
	}
	if result.RequeueAfter == 0 {
		t.Fatalf("expected requeue while selected target Pod is unscheduled, got %#v", result)
	}

	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseRunning {
		t.Fatalf("expected Running while selected target Pod is unscheduled, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != "TargetPodsNotScheduled" {
		t.Fatalf("expected TargetReady=False/TargetPodsNotScheduled, got %#v", updated.Status.Conditions)
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	if len(pods.Items) != 0 {
		t.Fatalf("no warmup Pod should be created while a selected target Pod is unscheduled, got %d", len(pods.Items))
	}

	scheduled := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(pendingPod), scheduled); err != nil {
		t.Fatalf("get pending target pod: %v", err)
	}
	scheduled.Spec.NodeName = "node-1"
	if err := r.Update(ctx, scheduled); err != nil {
		t.Fatalf("schedule pending target pod: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("reconcile after scheduling: %v", err)
	}

	after := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), after); err != nil {
		t.Fatalf("get warmup after scheduling: %v", err)
	}
	if after.Status.Desired != 2 {
		t.Fatalf("expected desired=2 after both target Pods are scheduled, got %d (conditions=%#v)", after.Status.Desired, after.Status.Conditions)
	}
	pods = &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods after scheduling: %v", err)
	}
	if len(pods.Items) != 2 {
		t.Fatalf("expected 2 warmup Pods after target is ready, got %d", len(pods.Items))
	}
}

// A pending Pod in an unselected role must not prevent a Warmup whose selected role
// has no Pods from completing with NoNodesMatched.
func TestReconcile_UnselectedPendingRoleDoesNotBlock(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "unselected-role", Namespace: "default", UID: "uid-unselected-role"},
		Spec:       warmupTargetRBGSpec("unselected-role-rbg"),
	}
	rbg := targetRBGWithWorkerRole("unselected-role-rbg", 0)
	pendingRouter := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "unselected-role-router-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "unselected-role-rbg", constants.RoleNameLabelKey: "router"},
		},
		Spec: corev1.PodSpec{NodeName: ""},
	}
	r := newWarmupReconciler(warmup, rbg, pendingRouter)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("reconcile with pending unselected role: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Fatalf("pending unselected role should not cause a requeue, got %#v", result)
	}

	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Fatalf("expected Completed when selected role has no Pods, got %q (conditions=%#v)",
			updated.Status.Phase, updated.Status.Conditions)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Complete"); cond == nil || cond.Reason != "NoNodesMatched" {
		t.Fatalf("expected Complete/NoNodesMatched, got %#v", updated.Status.Conditions)
	}
}

// A lingering missing target must still fail terminally when globalTimeoutSeconds lapses.
func TestReconcile_MissingTargetRBGFailsAfterGlobalTimeout(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{
			Name: "late-target-timeout", Namespace: "default", UID: "uid-late-timeout",
			// Make the (creation-time) deadline already expired.
			CreationTimestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
		},
		Spec: warmupTargetRBGSpec("never-rbg"),
	}
	warmup.Spec.Policies = &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(60))}
	r := newWarmupReconciler(warmup)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Fatalf("expired wait should not requeue, got %#v", result)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("expected Failed after global timeout, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond == nil || cond.Reason != "InvalidTarget" {
		t.Fatalf("expected Failed/InvalidTarget, got %#v", updated.Status.Conditions)
	}
}

// A newly created RBG whose controller has not created its Pods yet must wait: the
// expected Pod count comes from the RBG spec, not from the Pod snapshot.
func TestReconcile_ExpectedTargetPodsNotCreatedWaits(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "pods-not-created", Namespace: "default", UID: "uid-pods-not-created"},
		Spec:       warmupTargetRBGSpec("not-created-rbg"),
	}
	r := newWarmupReconciler(warmup, targetRBGWithWorkerRole("not-created-rbg", 1))

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if result.RequeueAfter != TargetWaitRequeuePeriod {
		t.Fatalf("expected target-wait requeue, got %#v", result)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase == workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Fatalf("expected Pods must not allow NoNodesMatched, got %#v", updated.Status.Conditions)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != "TargetPodsNotScheduled" {
		t.Fatalf("expected TargetReady=False/TargetPodsNotScheduled, got %#v", updated.Status.Conditions)
	}
}

// Pending selected target Pods must fail terminally when the creation-anchored global
// timeout has already lapsed.
func TestReconcile_PendingTargetPodsFailAfterGlobalTimeout(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pending-timeout", Namespace: "default", UID: "uid-pending-timeout",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
		},
		Spec: warmupTargetRBGSpec("timeout-rbg"),
	}
	warmup.Spec.Policies = &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(60))}
	pendingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "timeout-rbg-worker-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "timeout-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: ""},
	}
	r := newWarmupReconciler(warmup, targetRBGWithWorkerRole("timeout-rbg", 1), pendingPod)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("expected Failed after global timeout, got %q", updated.Status.Phase)
	}
	cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed")
	if cond == nil || cond.Reason != "GlobalTimeoutExceeded" ||
		!strings.Contains(cond.Message, "waiting for 1 selected target Pod") {
		t.Fatalf("expected Failed/GlobalTimeoutExceeded waiting for target Pod, got %#v", updated.Status.Conditions)
	}
}

// If the target RBG is deleted after the Warmup's Pods succeeded, the Warmup must
// still reach a terminal phase instead of being stranded in Running forever.
func TestReconcile_TargetDeletedMidRunCompletes(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "deleted-mid-run", Namespace: "default", UID: "uid-deleted-mid-run"},
		Spec:       warmupTargetRBGSpec("deleted-mid-run-rbg"),
	}
	succeededPod := makeWarmupPod("deleted-mid-run-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodSucceeded)
	r := newWarmupReconciler(warmup, succeededPod)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Fatalf("fully warmed job must complete after target deletion, got %q (%#v)",
			updated.Status.Phase, updated.Status.Conditions)
	}
	if updated.Status.Succeeded != 1 || updated.Status.Active != 0 {
		t.Fatalf("terminal counters must be recorded, got active=%d succeeded=%d",
			updated.Status.Active, updated.Status.Succeeded)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionUnknown || cond.Reason != "RoleBasedGroupNotFound" {
		t.Fatalf("a terminal job must not pair Complete=True with TargetReady=False, got %#v",
			updated.Status.Conditions)
	}
}

// A newly pending selected target Pod after warmup Pods exist must not block
// completion of the nodes that were already warmed.
func TestReconcile_MidWarmupPendingTargetPodDoesNotBlockCompletion(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "mid-run-pending", Namespace: "default", UID: "uid-mid-run-pending"},
		Spec:       warmupTargetRBGSpec("mid-run-rbg"),
	}
	succeededPod := makeWarmupPod("mid-run-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodSucceeded)
	scheduledTarget := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mid-run-rbg-worker-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "mid-run-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: "node-1"},
	}
	pendingTarget := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mid-run-rbg-worker-1", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "mid-run-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: ""},
	}
	r := newWarmupReconciler(warmup, succeededPod, targetRBGWithWorkerRole("mid-run-rbg", 2), scheduledTarget, pendingTarget)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted || updated.Status.Succeeded != 1 {
		t.Fatalf("warmed nodes must complete despite a pending target Pod, got phase=%q succeeded=%d conditions=%#v",
			updated.Status.Phase, updated.Status.Succeeded, updated.Status.Conditions)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Fatalf("TargetReady should remain False while a target Pod is pending, got %#v", updated.Status.Conditions)
	}
}

// The run-phase global timeout is anchored at creation, not restarted by
// status.startTime when the first Pod is created.
func TestReconcile_GlobalTimeoutAnchoredAtCreationDuringRun(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	now := time.Now()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{
			Name: "creation-timeout", Namespace: "default", UID: "uid-creation-timeout",
			CreationTimestamp: metav1.NewTime(now.Add(-120 * time.Second)),
		},
		Spec: warmupTargetRBGSpec("creation-timeout-rbg"),
	}
	warmup.Spec.Policies = &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(60))}
	warmup.Status.StartTime = ptr.To(metav1.NewTime(now.Add(-30 * time.Second)))
	warmup.Status.Phase = workloadsv1alpha2.WarmupJobPhaseRunning
	activePod := makeWarmupPod("creation-timeout-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodRunning)
	scheduledTarget := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "creation-timeout-worker-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "creation-timeout-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: "node-1"},
	}
	r := newWarmupReconciler(warmup, activePod, targetRBGWithWorkerRole("creation-timeout-rbg", 1), scheduledTarget)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("expected Failed after creation-anchored timeout, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond == nil || cond.Reason != "GlobalTimeoutExceeded" {
		t.Fatalf("expected Failed/GlobalTimeoutExceeded, got %#v", updated.Status.Conditions)
	}
}

// A short global timeout must be enforced by the next requeue, not delayed by the
// default ten-second target poll.
func TestTargetWaitRequeueAfterExpiredBudgetSchedulesReconcile(t *testing.T) {
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "expired-requeue",
			Namespace:         "default",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-2 * time.Second)),
		},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			Policies: &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(1))},
		},
	}

	if got := targetWaitRequeueAfter(warmup); got <= 0 {
		t.Fatalf("expected a positive requeue after the deadline expires, got %v", got)
	}
}

func TestShouldWatchTargetRBGsWhenCRDIsMissing(t *testing.T) {
	scheme := newWarmupTestScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add apiextensions scheme: %v", err)
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &RoleBasedGroupWarmupReconciler{Client: fakeClient, apiReader: fakeClient}

	got, err := r.shouldWatchTargetRBGs()
	if err != nil {
		t.Fatalf("missing RBG CRD must be tolerated: %v", err)
	}
	if got {
		t.Fatal("expected no RoleBasedGroup watch when the CRD is absent")
	}
}

func TestShouldWatchTargetRBGsWhenCRDIsEstablished(t *testing.T) {
	scheme := newWarmupTestScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add apiextensions scheme: %v", err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: utils.RbgCRDName},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{
			Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{{
				Type:   apiextensionsv1.Established,
				Status: apiextensionsv1.ConditionTrue,
			}},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(crd).Build()
	r := &RoleBasedGroupWarmupReconciler{Client: fakeClient, apiReader: fakeClient}

	got, err := r.shouldWatchTargetRBGs()
	if err != nil {
		t.Fatalf("established RBG CRD should allow the watch: %v", err)
	}
	if !got {
		t.Fatal("expected the RoleBasedGroup watch to be enabled")
	}
}

func TestReconcile_TargetWaitRequeueHonorsGlobalTimeout(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{
			Name: "short-deadline", Namespace: "default", UID: "uid-short-deadline",
			// Leave a comfortable sub-10s margin so test scheduling or clock rounding
			// cannot turn the intended "deadline still active" case into an expired one.
			CreationTimestamp: metav1.NewTime(time.Now().Add(-55 * time.Second)),
		},
		Spec: warmupTargetRBGSpec("short-deadline-rbg"),
	}
	warmup.Spec.Policies = &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(60))}
	r := newWarmupReconciler(warmup)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if result.RequeueAfter <= 0 || result.RequeueAfter >= TargetWaitRequeuePeriod {
		t.Fatalf("requeue should honor the remaining timeout, got %s", result.RequeueAfter)
	}
}

// An existing target RBG whose Pods are not scheduled yet must not be reported as a
// successful (but empty) warmup.
func TestReconcile_UnscheduledTargetPodsWaitInsteadOfCompleting(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "unscheduled", Namespace: "default", UID: "uid-unscheduled"},
		Spec:       warmupTargetRBGSpec("pending-rbg"),
	}
	rbg := targetRBGWithWorkerRole("pending-rbg", 1)
	pendingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pending-rbg-worker-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "pending-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: ""}, // not scheduled yet
	}
	r := newWarmupReconciler(warmup, rbg, pendingPod)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase == workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Fatalf("unscheduled target Pods must not complete the warmup (desired=%d, conditions=%#v)",
			updated.Status.Desired, updated.Status.Conditions)
	}
	if result.RequeueAfter == 0 {
		t.Fatalf("expected requeue while waiting for Pods to schedule, got %#v", result)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != "TargetPodsNotScheduled" {
		t.Fatalf("expected TargetReady=False/TargetPodsNotScheduled, got %#v", updated.Status.Conditions)
	}

	// Once the Pod is scheduled the warmup proceeds normally.
	scheduled := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(pendingPod), scheduled); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	scheduled.Spec.NodeName = "node-1"
	if err := r.Update(ctx, scheduled); err != nil {
		t.Fatalf("schedule pod: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("reconcile after scheduling: %v", err)
	}
	after := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), after); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if after.Status.Desired != 1 {
		t.Fatalf("expected desired=1 after Pod scheduled, got %d (conditions=%#v)", after.Status.Desired, after.Status.Conditions)
	}
}

// Surplus scheduled Pods in one selected role must not satisfy another role's
// expected Pod count. Readiness deficits are therefore computed per role.
func TestReconcile_CrossRoleSurplusDoesNotMaskPendingTargetPod(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "cross-role-surplus", Namespace: "default", UID: "uid-cross-role-surplus"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetRoleBasedGroup: &workloadsv1alpha2.TargetRoleBasedGroup{
				Name: "cross-role-rbg",
				Roles: map[string]workloadsv1alpha2.WarmupActions{
					"router": {ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}}},
					"worker": {ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}}},
				},
			},
		},
	}
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "cross-role-rbg", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{Name: "router", Replicas: ptr.To(int32(1))},
				{Name: "worker", Replicas: ptr.To(int32(1))},
			},
		},
	}
	targetPod := func(name, role, nodeName string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels:    map[string]string{constants.GroupNameLabelKey: "cross-role-rbg", constants.RoleNameLabelKey: role},
			},
			Spec: corev1.PodSpec{NodeName: nodeName},
		}
	}
	r := newWarmupReconciler(
		warmup,
		rbg,
		targetPod("cross-role-router-0", "router", "node-1"),
		targetPod("cross-role-router-1", "router", "node-2"),
		targetPod("cross-role-worker-0", "worker", ""),
	)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase == workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Fatalf("a Pending worker Pod must not be masked by surplus router Pods (conditions=%#v)",
			updated.Status.Conditions)
	}
	if result.RequeueAfter != TargetWaitRequeuePeriod {
		t.Fatalf("expected a target-wait requeue, got %#v", result)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != "TargetPodsNotScheduled" {
		t.Fatalf("expected TargetReady=False/TargetPodsNotScheduled, got %#v", updated.Status.Conditions)
	}

	warmupPods := &corev1.PodList{}
	if err := r.List(ctx, warmupPods,
		client.InNamespace(warmup.Namespace),
		client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup Pods: %v", err)
	}
	if len(warmupPods.Items) != 0 {
		t.Fatalf("no warmup Pod should start while a selected role is not ready, got %d", len(warmupPods.Items))
	}
}

// An existing target RBG with no Pods at all for the requested roles still completes
// immediately with NoNodesMatched (no Pods to wait for).
func TestReconcile_TargetRBGWithNoPodsCompletesNoNodesMatched(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "empty-target", Namespace: "default", UID: "uid-empty-target"},
		Spec:       warmupTargetRBGSpec("empty-rbg"),
	}
	rbg := targetRBGWithWorkerRole("empty-rbg", 0)
	r := newWarmupReconciler(warmup, rbg)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Fatalf("no Pods to wait for, should not requeue, got %#v", result)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Fatalf("expected Completed, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Complete"); cond == nil || cond.Reason != "NoNodesMatched" {
		t.Fatalf("expected Complete/NoNodesMatched, got %#v", updated.Status.Conditions)
	}
}

// A Warmup whose customizedAction containers cannot be represented in a Pod must be
// rejected by validation and never reach Pod creation.
func TestReconcile_InvalidCustomizedContainerGapIsClosed(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	for name, image := range map[string]string{"empty": "", "whitespace": " \t"} {
		t.Run(name, func(t *testing.T) {
			warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{Name: "gap-" + name, Namespace: "default", UID: types.UID(name)},
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					TargetNodes: &workloadsv1alpha2.TargetNodes{
						NodeNames: []string{"node-1"},
						WarmupActions: workloadsv1alpha2.WarmupActions{
							CustomizedAction: &workloadsv1alpha2.CustomizedAction{
								Containers: []corev1.Container{{Name: "c1", Image: image}},
							},
						},
					},
				},
			}
			r := newWarmupReconciler(warmup)
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
				t.Fatalf("unexpected reconcile error: %v", err)
			}
			updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
				t.Fatalf("get warmup: %v", err)
			}
			if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
				t.Fatalf("expected Failed, got %q", updated.Status.Phase)
			}
			if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond == nil || cond.Reason != "InvalidWarmupSpec" {
				t.Fatalf("expected Failed/InvalidWarmupSpec, got %#v", updated.Status.Conditions)
			}
			pods := &corev1.PodList{}
			if err := r.List(ctx, pods); err != nil {
				t.Fatalf("list pods: %v", err)
			}
			if len(pods.Items) != 0 {
				t.Fatalf("no Pod must be created for an invalid image, got %d", len(pods.Items))
			}
		})
	}
}

// A target deleted mid-run while a warmup Pod is still active must not complete:
// Completed is terminal and only drives TTL cleanup, so completing here would
// misreport the in-flight job and could GC its still-running Pod.
func TestReconcile_TargetDeletedMidRunWithActivePodsStaysRunning(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "deleted-active", Namespace: "default", UID: "uid-deleted-active"},
		Spec:       warmupTargetRBGSpec("deleted-active-rbg"),
		Status:     workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning},
	}
	activePod := makeWarmupPod("deleted-active-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodRunning)
	r := newWarmupReconciler(warmup, activePod)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseRunning {
		t.Fatalf("in-flight warmup must stay Running after target deletion, got %q (conditions=%#v)",
			updated.Status.Phase, updated.Status.Conditions)
	}
	if updated.Status.Active != 1 {
		t.Fatalf("active counter must keep accounting the running Pod, got %d", updated.Status.Active)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionUnknown || cond.Reason != "RoleBasedGroupNotFound" {
		t.Fatalf("expected TargetReady=Unknown/RoleBasedGroupNotFound after a started target disappears, got %#v",
			updated.Status.Conditions)
	}

	// Once the Pod itself becomes terminal the job completes with its counters.
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(activePod), pod); err != nil {
		t.Fatalf("get warmup pod: %v", err)
	}
	pod.Status.Phase = corev1.PodSucceeded
	if err := r.Status().Update(ctx, pod); err != nil {
		t.Fatalf("succeed warmup pod: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("reconcile after pod success: %v", err)
	}
	final := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), final); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if final.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Fatalf("warmup must complete once its Pods are terminal, got %q", final.Status.Phase)
	}
	if final.Status.Succeeded != 1 || final.Status.Active != 0 {
		t.Fatalf("terminal counters must be recorded, got active=%d succeeded=%d",
			final.Status.Active, final.Status.Succeeded)
	}
}

// A mid-run scheduling gap (eviction, node drain, recreate rollout) collapses the
// desired node set; the warmup must keep waiting for its running Pods instead of
// reporting Completed/NoNodesMatched.
func TestReconcile_AllTargetPodsUnscheduledMidRunStaysRunning(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "eviction-gap", Namespace: "default", UID: "uid-eviction-gap"},
		Spec:       warmupTargetRBGSpec("eviction-gap-rbg"),
		Status:     workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning},
	}
	activePod := makeWarmupPod("eviction-gap-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodRunning)
	unscheduledTarget := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "eviction-gap-worker-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "eviction-gap-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: ""},
	}
	r := newWarmupReconciler(warmup, activePod, targetRBGWithWorkerRole("eviction-gap-rbg", 1), unscheduledTarget)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase == workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Fatalf("a mid-run scheduling gap must not complete the warmup (conditions=%#v)", updated.Status.Conditions)
	}
	if updated.Status.Active != 1 {
		t.Fatalf("active counter must keep accounting the running Pod, got %d", updated.Status.Active)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != "TargetPodsNotScheduled" {
		t.Fatalf("expected TargetReady=False/TargetPodsNotScheduled, got %#v", updated.Status.Conditions)
	}
}

// A mid-run all-unscheduled gap with a retryable failed Pod must stay Running and
// keep polling; it is not a NoNodesMatched success.
func TestReconcile_MidRunTargetGapWithFailedPodWaits(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	started := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "gap-failed", Namespace: "default", UID: "uid-gap-failed"},
		Spec:       warmupTargetRBGSpec("gap-failed-rbg"),
		Status:     workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning, StartTime: &started},
	}
	failed := makeWarmupPod("gap-failed-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodFailed)
	r := newWarmupReconciler(warmup, failed,
		targetRBGWithWorkerRole("gap-failed-rbg", 1),
		makeTargetPod("gap-failed-worker-0", "gap-failed-rbg", "", corev1.PodPending))

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseRunning || result.RequeueAfter == 0 {
		t.Fatalf("expected Running with a target-wait requeue, got phase=%q requeue=%s",
			updated.Status.Phase, result.RequeueAfter)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Complete"); cond != nil && cond.Reason == "NoNodesMatched" {
		t.Fatalf("a Warmup that already attempted a Pod must not complete as NoNodesMatched: %#v", updated.Status.Conditions)
	}
}

// The same gap past the global deadline must fail, not bypass the timeout through
// an empty desired set.
func TestReconcile_MidRunTargetGapFailsAfterGlobalTimeout(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	created := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "gap-timeout",
			Namespace:         "default",
			UID:               "uid-gap-timeout",
			CreationTimestamp: created,
		},
		Spec:   warmupTargetRBGSpec("gap-timeout-rbg"),
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning, StartTime: &created},
	}
	warmup.Spec.Policies = &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(60))}
	failed := makeWarmupPod("gap-timeout-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodFailed)
	r := newWarmupReconciler(warmup, failed,
		targetRBGWithWorkerRole("gap-timeout-rbg", 1),
		makeTargetPod("gap-timeout-worker-0", "gap-timeout-rbg", "", corev1.PodPending))

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("expected Failed after the global deadline, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond == nil || cond.Reason != "GlobalTimeoutExceeded" {
		t.Fatalf("expected Failed/GlobalTimeoutExceeded, got %#v", updated.Status.Conditions)
	}
}

// A replacement target Pod must be picked up after the desired set collapsed, and
// its new node must be warmed.
func TestReconcile_MidRunTargetGapWaitsAndWarmsReplacementNode(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	started := metav1.NewTime(time.Now().Add(-5 * time.Minute).Truncate(time.Second))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "gap-replacement", Namespace: "default", UID: "uid-gap-replacement"},
		Spec:       warmupTargetRBGSpec("gap-replacement-rbg"),
		Status:     workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning, StartTime: &started},
	}
	succeeded := makeWarmupPod("gap-replacement-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodSucceeded)
	rbg := targetRBGWithWorkerRole("gap-replacement-rbg", 1)
	targetPod := makeTargetPod("gap-replacement-worker-0", "gap-replacement-rbg", "", corev1.PodPending)
	r := newWarmupReconciler(warmup, succeeded, rbg, targetPod)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseRunning || result.RequeueAfter == 0 {
		t.Fatalf("expected Running with a target-wait requeue, got phase=%q requeue=%s",
			updated.Status.Phase, result.RequeueAfter)
	}
	if updated.Status.StartTime == nil || !updated.Status.StartTime.Time.Equal(started.Time) {
		t.Fatalf("startTime must be preserved, was %v now %v", started, updated.Status.StartTime)
	}

	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(targetPod), pod); err != nil {
		t.Fatalf("get target pod: %v", err)
	}
	pod.Spec.NodeName = "node-2"
	if err := r.Update(ctx, pod); err != nil {
		t.Fatalf("schedule replacement target pod: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("reconcile after replacement scheduled: %v", err)
	}

	replacementWarmupPods := &corev1.PodList{}
	if err := r.List(ctx, replacementWarmupPods,
		client.InNamespace("default"),
		client.MatchingLabels{LabelWarmupName: warmup.Name, LabelNodeName: "node-2"}); err != nil {
		t.Fatalf("list replacement warmup pods: %v", err)
	}
	if len(replacementWarmupPods.Items) != 1 {
		t.Fatalf("expected one warmup Pod for the replacement node, got %d", len(replacementWarmupPods.Items))
	}
}

// A collapsed desired set applies the same maxFailedNodes tolerance as a non-empty
// desired set. Retryable failures are final there because there is no target node on
// which to retry, but they do not fail the job unless they exceed the tolerance.
func TestUpdateEmptyDesiredPhaseOmitsZeroFailedToleranceMessage(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "settle-message", Namespace: "default", UID: "uid-settle-message"},
	}
	newStatus := &workloadsv1alpha2.RoleBasedGroupWarmupStatus{
		Phase:     workloadsv1alpha2.WarmupJobPhaseRunning,
		Succeeded: 1,
		Failed:    0,
	}
	r := newWarmupReconciler(warmup)

	r.updateEmptyDesiredPhase(ctx, warmup, newStatus, 0, 0, true, targetObservation{})
	cond := apimeta.FindStatusCondition(newStatus.Conditions, ConditionComplete)
	if cond == nil {
		t.Fatalf("expected Complete condition, got %#v", newStatus.Conditions)
	}
	if strings.Contains(cond.Message, "0 node(s) failed within tolerance") {
		t.Fatalf("zero-failure message should omit the tolerance clause: %q", cond.Message)
	}
	if !strings.Contains(cond.Message, "1 node(s) warmed up") {
		t.Fatalf("unexpected completion message: %q", cond.Message)
	}
}

func TestReconcile_CollapsedDesiredSetHonorsMaxFailedNodes(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))

	tests := []struct {
		name            string
		targetExists    bool
		policies        *workloadsv1alpha2.WarmupPolicies
		wantCompleted   bool
		wantFailedCount int32
	}{
		{
			name:            "unset maxFailedNodes tolerates the failed attempt",
			policies:        nil,
			wantCompleted:   true,
			wantFailedCount: 1,
		},
		{
			name:         "failure within maxFailedNodes tolerates the failed attempt",
			targetExists: true,
			policies: &workloadsv1alpha2.WarmupPolicies{
				BackoffLimitPerNode: ptr.To(int32(2)),
				MaxFailedNodes:      ptr.To(int32(1)),
			},
			wantCompleted:   true,
			wantFailedCount: 1,
		},
		{
			name: "failure exceeding maxFailedNodes fails",
			policies: &workloadsv1alpha2.WarmupPolicies{
				BackoffLimitPerNode: ptr.To(int32(2)),
				MaxFailedNodes:      ptr.To(int32(0)),
			},
			wantCompleted:   false,
			wantFailedCount: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			started := metav1.NewTime(time.Now().Add(-5 * time.Minute))
			warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      strings.ToLower(strings.ReplaceAll(tc.name, " ", "-")),
					Namespace: "default",
					UID:       types.UID("uid-" + strings.ToLower(strings.ReplaceAll(tc.name, " ", "-"))),
				},
				Spec:   warmupTargetRBGSpec("collapsed-rbg"),
				Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning, StartTime: &started},
			}
			warmup.Spec.Policies = tc.policies
			failed := makeWarmupPod("collapsed-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodFailed)
			objs := []runtime.Object{warmup, failed}
			if tc.targetExists {
				objs = append(objs, targetRBGWithWorkerRole("collapsed-rbg", 0))
			}
			r := newWarmupReconciler(objs...)

			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
				t.Fatalf("unexpected reconcile error: %v", err)
			}
			updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
				t.Fatalf("get warmup: %v", err)
			}
			if tc.wantCompleted {
				if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted {
					t.Fatalf("failure within tolerance must complete, got %q (conditions=%#v)",
						updated.Status.Phase, updated.Status.Conditions)
				}
				cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionComplete)
				if cond == nil || cond.Reason != "WarmupCompleted" {
					t.Fatalf("expected Complete/WarmupCompleted, got %#v", updated.Status.Conditions)
				}
			} else {
				if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
					t.Fatalf("failure beyond tolerance must fail, got %q (conditions=%#v)",
						updated.Status.Phase, updated.Status.Conditions)
				}
				cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionFailed)
				if cond == nil || cond.Reason != "MaxFailedNodesExceeded" {
					t.Fatalf("expected Failed/MaxFailedNodesExceeded, got %#v", updated.Status.Conditions)
				}
			}
			if updated.Status.Failed != tc.wantFailedCount {
				t.Fatalf("expected failed=%d, got %d", tc.wantFailedCount, updated.Status.Failed)
			}
		})
	}
}

// A target deleted after full success completes, but with a truthful reason and a
// preserved startTime.
func TestReconcile_TargetDeletedAfterSuccessKeepsStartTimeAndReason(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	started := metav1.NewTime(time.Now().Add(-10 * time.Minute).Truncate(time.Second))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "deleted-success", Namespace: "default", UID: "uid-deleted-success"},
		Spec:       warmupTargetRBGSpec("deleted-success-rbg"),
		Status:     workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning, StartTime: &started},
	}
	succeeded := makeWarmupPod("deleted-success-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodSucceeded)
	r := newWarmupReconciler(warmup, succeeded)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted {
		t.Fatalf("expected Completed after target deletion, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Complete"); cond == nil || cond.Reason != "WarmupCompleted" {
		t.Fatalf("expected Complete/WarmupCompleted, got %#v", updated.Status.Conditions)
	}
	if targetReady := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); targetReady == nil ||
		targetReady.Status != metav1.ConditionUnknown || targetReady.Reason != "RoleBasedGroupNotFound" {
		t.Fatalf("expected terminal TargetReady=Unknown/RoleBasedGroupNotFound, got %#v", updated.Status.Conditions)
	}
	if updated.Status.StartTime == nil || !updated.Status.StartTime.Time.Equal(started.Time) {
		t.Fatalf("startTime must be preserved, was %v now %v", started, updated.Status.StartTime)
	}
}

// A TargetReady transition that does not coincide with a counter change must
// still be persisted.
func TestReconcile_TargetReadyTransitionPersistsWithoutCounterChange(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "condition-only", Namespace: "default", UID: "uid-condition-only"},
		Spec:       warmupTargetRBGSpec("condition-only-rbg"),
		Status:     workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning},
	}
	active := makeWarmupPod("condition-only-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodRunning)
	rbg := targetRBGWithWorkerRole("condition-only-rbg", 1)
	r := newWarmupReconciler(warmup, active, rbg,
		makeTargetPod("condition-only-worker-0", "condition-only-rbg", "node-1", corev1.PodRunning))

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	first := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), first); err != nil {
		t.Fatalf("get initial warmup: %v", err)
	}
	if cond := apimeta.FindStatusCondition(first.Status.Conditions, ConditionTargetReady); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("precondition: expected persisted TargetReady=True, got %#v", first.Status.Conditions)
	}

	currentRBG := &workloadsv1alpha2.RoleBasedGroup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(rbg), currentRBG); err != nil {
		t.Fatalf("get RBG: %v", err)
	}
	currentRBG.Spec.Roles[0].Replicas = ptr.To(int32(2))
	if err := r.Update(ctx, currentRBG); err != nil {
		t.Fatalf("scale target RBG: %v", err)
	}
	if err := r.Create(ctx, makeTargetPod("condition-only-worker-1", "condition-only-rbg", "", corev1.PodPending)); err != nil {
		t.Fatalf("create pending target pod: %v", err)
	}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("reconcile after scale-up: %v", err)
	}
	second := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), second); err != nil {
		t.Fatalf("get warmup after scale-up: %v", err)
	}
	if cond := apimeta.FindStatusCondition(second.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != "TargetPodsNotScheduled" {
		t.Fatalf("expected persisted TargetReady=False/TargetPodsNotScheduled, got %#v", second.Status.Conditions)
	}
}

// A terminal target Pod with a node assignment is not a live scheduled Pod and
// must not satisfy readiness while its replacement is Pending.
func TestReconcile_TerminalTargetPodDoesNotCountAsScheduled(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "terminal-target", Namespace: "default", UID: "uid-terminal-target"},
		Spec:       warmupTargetRBGSpec("terminal-target-rbg"),
	}
	evicted := makeTargetPod("terminal-target-worker-old", "terminal-target-rbg", "node-1", corev1.PodFailed)
	evicted.Status.Reason = "Evicted"
	r := newWarmupReconciler(warmup,
		targetRBGWithWorkerRole("terminal-target-rbg", 1),
		evicted,
		makeTargetPod("terminal-target-worker-new", "terminal-target-rbg", "", corev1.PodPending))

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseRunning || result.RequeueAfter == 0 {
		t.Fatalf("expected Running while the replacement target Pod is Pending, got phase=%q requeue=%s",
			updated.Status.Phase, result.RequeueAfter)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != "TargetPodsNotScheduled" {
		t.Fatalf("expected TargetReady=False/TargetPodsNotScheduled, got %#v", updated.Status.Conditions)
	}
	warmupPods := &corev1.PodList{}
	if err := r.List(ctx, warmupPods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	if len(warmupPods.Items) != 0 {
		t.Fatalf("no warmup Pod should be created for an evicted target Pod, got %d", len(warmupPods.Items))
	}
}

// A stale terminal Pod for a replaced node must not satisfy the current desired
// set and thereby bypass an expired global timeout.
func TestReconcile_StaleTerminalNodeDoesNotBypassGlobalTimeout(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{
			Name: "stale-terminal", Namespace: "default", UID: "uid-stale-terminal",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
		},
		Spec: warmupTargetRBGSpec("stale-terminal-rbg"),
	}
	warmup.Spec.Policies = &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(60))}
	// The target rescheduled from node-1 to node-2; only the stale warmup Pod for
	// node-1 remains, node-2 was never warmed.
	staleSucceeded := makeWarmupPod("stale-terminal-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodSucceeded)
	scheduledTarget := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "stale-terminal-worker-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "stale-terminal-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: "node-2"},
	}
	r := newWarmupReconciler(warmup, staleSucceeded, targetRBGWithWorkerRole("stale-terminal-rbg", 1), scheduledTarget)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("expired timeout must fail instead of completing via a stale node, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond == nil || cond.Reason != "GlobalTimeoutExceeded" {
		t.Fatalf("expected Failed/GlobalTimeoutExceeded, got %#v", updated.Status.Conditions)
	}
}

// An active Pod on a node that left the desired set must still trip the global
// timeout safety net: the Pod is deleted and the job fails, instead of being
// stranded in Running forever with an orphan Pod.
func TestReconcile_ActivePodOutsideDesiredSetFailsOnGlobalTimeout(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{
			Name: "orphan-active", Namespace: "default", UID: "uid-orphan-active",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
		},
		Spec: warmupTargetRBGSpec("orphan-active-rbg"),
	}
	warmup.Spec.Policies = &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(60))}
	// node-2 is desired and terminal; node-1 left the desired set but its warmup
	// Pod is stuck active (e.g. ImagePullBackOff).
	succeeded := makeWarmupPod("orphan-active-succeeded", "default", warmup.Name, string(warmup.UID), "node-2", corev1.PodSucceeded)
	stuck := makeWarmupPod("orphan-active-stuck", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodRunning)
	scheduledTarget := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "orphan-active-worker-0", Namespace: "default",
			Labels: map[string]string{constants.GroupNameLabelKey: "orphan-active-rbg", constants.RoleNameLabelKey: "worker"},
		},
		Spec: corev1.PodSpec{NodeName: "node-2"},
	}
	r := newWarmupReconciler(warmup, succeeded, stuck, targetRBGWithWorkerRole("orphan-active-rbg", 1), scheduledTarget)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("expired timeout must fail and clean up the orphan Pod, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond == nil || cond.Reason != "GlobalTimeoutExceeded" {
		t.Fatalf("expected Failed/GlobalTimeoutExceeded, got %#v", updated.Status.Conditions)
	}
	err := r.Get(ctx, client.ObjectKeyFromObject(stuck), &corev1.Pod{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("orphan active Pod must be deleted on global timeout, got err=%v", err)
	}
}

// boundScalingAdapter returns a bound RoleBasedGroupScalingAdapter owned by rbg
// with the given effective replicas.
func boundScalingAdapter(rbg *workloadsv1alpha2.RoleBasedGroup, roleName string, replicas int32) *workloadsv1alpha2.RoleBasedGroupScalingAdapter {
	return &workloadsv1alpha2.RoleBasedGroupScalingAdapter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workloadsv1alpha2.GenerateScalingAdapterName(rbg.Name, roleName),
			Namespace: rbg.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: workloadsv1alpha2.GroupVersion.String(),
				Kind:       "RoleBasedGroup",
				Name:       rbg.Name,
				UID:        rbg.UID,
			}},
		},
		Spec: workloadsv1alpha2.RoleBasedGroupScalingAdapterSpec{
			Replicas: ptr.To(replicas),
		},
		Status: workloadsv1alpha2.RoleBasedGroupScalingAdapterStatus{
			Phase: constants.AdapterPhaseBound,
		},
	}
}

func targetRBGWithScalingAdapterWorker(name, namespace string, replicas int32, uid types.UID) *workloadsv1alpha2.RoleBasedGroup {
	rbg := targetRBGWithWorkerRole(name, replicas)
	rbg.Namespace = namespace
	rbg.UID = uid
	rbg.Spec.Roles[0].ScalingAdapter = &workloadsv1alpha2.ScalingAdapter{Enable: true}
	return rbg
}

// The expected target Pod count must honor a bound ScalingAdapter's effective
// replicas instead of the possibly stale persisted role replicas.
func TestReconcile_ScalingAdapterReplicasGateExpectedTargetPods(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))

	t.Run("scaled to zero completes with no expected Pods", func(t *testing.T) {
		warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
			ObjectMeta: metav1.ObjectMeta{Name: "adapter-zero", Namespace: "default", UID: "uid-adapter-zero"},
			Spec:       warmupTargetRBGSpec("adapter-zero-rbg"),
		}
		rbg := targetRBGWithScalingAdapterWorker("adapter-zero-rbg", "default", 1, "uid-adapter-zero-rbg")
		r := newWarmupReconciler(warmup, rbg, boundScalingAdapter(rbg, "worker", 0))

		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
			t.Fatalf("unexpected reconcile error: %v", err)
		}
		updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
			t.Fatalf("get warmup: %v", err)
		}
		if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted {
			t.Fatalf("a scaled-to-zero target has no expected Pods and must complete, got %q (conditions=%#v)",
				updated.Status.Phase, updated.Status.Conditions)
		}
	})

	t.Run("scaled up waits for every expected Pod", func(t *testing.T) {
		warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
			ObjectMeta: metav1.ObjectMeta{Name: "adapter-up", Namespace: "default", UID: "uid-adapter-up"},
			Spec:       warmupTargetRBGSpec("adapter-up-rbg"),
		}
		rbg := targetRBGWithScalingAdapterWorker("adapter-up-rbg", "default", 1, "uid-adapter-up-rbg")
		onlyScheduled := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "adapter-up-worker-0", Namespace: "default",
				Labels: map[string]string{constants.GroupNameLabelKey: "adapter-up-rbg", constants.RoleNameLabelKey: "worker"},
			},
			Spec: corev1.PodSpec{NodeName: "node-1"},
		}
		r := newWarmupReconciler(warmup, rbg, boundScalingAdapter(rbg, "worker", 2), onlyScheduled)

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
		if err != nil {
			t.Fatalf("unexpected reconcile error: %v", err)
		}
		updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
			t.Fatalf("get warmup: %v", err)
		}
		if updated.Status.Phase == workloadsv1alpha2.WarmupJobPhaseCompleted {
			t.Fatalf("one of two expected Pods is still missing, must not complete (conditions=%#v)", updated.Status.Conditions)
		}
		if result.RequeueAfter == 0 {
			t.Fatalf("expected a requeue while waiting for the scaled-up target Pod, got %#v", result)
		}
		if cond := apimeta.FindStatusCondition(updated.Status.Conditions, ConditionTargetReady); cond == nil ||
			cond.Status != metav1.ConditionFalse || cond.Reason != "TargetPodsNotScheduled" {
			t.Fatalf("expected TargetReady=False/TargetPodsNotScheduled, got %#v", updated.Status.Conditions)
		}
	})

	t.Run("unbound adapter falls back to persisted replicas", func(t *testing.T) {
		warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
			ObjectMeta: metav1.ObjectMeta{Name: "adapter-unbound", Namespace: "default", UID: "uid-adapter-unbound"},
			Spec:       warmupTargetRBGSpec("adapter-unbound-rbg"),
		}
		rbg := targetRBGWithScalingAdapterWorker("adapter-unbound-rbg", "default", 1, "uid-adapter-unbound-rbg")
		adapter := boundScalingAdapter(rbg, "worker", 0)
		adapter.Status.Phase = constants.AdapterPhaseNotBound
		r := newWarmupReconciler(warmup, rbg, adapter)

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)})
		if err != nil {
			t.Fatalf("unexpected reconcile error: %v", err)
		}
		updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
			t.Fatalf("get warmup: %v", err)
		}
		if updated.Status.Phase == workloadsv1alpha2.WarmupJobPhaseCompleted {
			t.Fatalf("an unbound adapter must not lower the expected Pod count (conditions=%#v)", updated.Status.Conditions)
		}
		if result.RequeueAfter == 0 {
			t.Fatalf("expected a requeue while waiting for the persisted replica count, got %#v", result)
		}
	})
}

// A stuck in-flight Pod together with a vanished target must still trip the
// global timeout safety net instead of becoming an unkillable Running zombie.
func TestReconcile_TargetDeletedMidRunWithActivePodsFailsAfterGlobalTimeout(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{
			Name: "deleted-timeout", Namespace: "default", UID: "uid-deleted-timeout",
			CreationTimestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
		},
		Spec:   warmupTargetRBGSpec("deleted-timeout-rbg"),
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning},
	}
	warmup.Spec.Policies = &workloadsv1alpha2.WarmupPolicies{GlobalTimeoutSeconds: ptr.To(int64(60))}
	stuck := makeWarmupPod("deleted-timeout-pod", "default", warmup.Name, string(warmup.UID), "node-1", corev1.PodRunning)
	r := newWarmupReconciler(warmup, stuck)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(warmup), updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("expired timeout must fail an in-flight warmup with no target, got %q", updated.Status.Phase)
	}
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond == nil || cond.Reason != "GlobalTimeoutExceeded" {
		t.Fatalf("expected Failed/GlobalTimeoutExceeded, got %#v", updated.Status.Conditions)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(stuck), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("running Pod must be deleted when the timeout fails the job, got err=%v", err)
	}
}

// A warmup Pod targets a Node by its object name, which is not always the value of the
// Node's kubernetes.io/hostname label (kubelet --hostname-override, or cloud providers
// that name Nodes after their private DNS name). The Pod must land on the Node it was
// built for, and only on that Node.
func TestBuildWarmupPod_PinsNodeByNameNotHostnameLabel(t *testing.T) {
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test-warmup", Namespace: "default", UID: "uid-123"},
	}
	actions := []workloadsv1alpha2.WarmupActions{
		{ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"nginx:latest"}}},
	}

	target := makeWarmupNode("ip-10-0-0-7.ec2.internal", "ip-10-0-0-7")
	// Another Node whose hostname label happens to equal the target's Node name.
	impostor := makeWarmupNode("worker-2", "ip-10-0-0-7.ec2.internal")

	pod, _ := r.buildWarmupPod(warmup, target.Name, actions)
	if !warmupPodFitsNode(t, pod, target) {
		t.Errorf("warmup Pod built for Node %q cannot schedule onto it: nodeSelector %v, affinity %v",
			target.Name, pod.Spec.NodeSelector, pod.Spec.Affinity)
	}
	if warmupPodFitsNode(t, pod, impostor) {
		t.Errorf("warmup Pod built for Node %q can schedule onto Node %q", target.Name, impostor.Name)
	}
}

func TestNodeNameLabelValue(t *testing.T) {
	short := strings.Repeat("a", 63)
	if got := nodeNameLabelValue(short); got != short {
		t.Fatalf("a Node name that is a valid label value must be used as is, got %q", got)
	}
	// Two long names that share the kept prefix must still get distinct labels.
	longA := strings.Repeat("a", 60) + ".region-1.compute.internal"
	longB := strings.Repeat("a", 60) + ".region-2.compute.internal"
	maxName := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)
	if len(maxName) != 253 {
		t.Fatalf("test setup: expected a 253-character name, got %d", len(maxName))
	}
	seen := map[string]string{}
	for _, name := range []string{longA, longB, maxName, strings.Repeat("a", 46) + "-.-" + strings.Repeat("b", 20)} {
		got := nodeNameLabelValue(name)
		if errs := validation.IsValidLabelValue(got); len(errs) > 0 {
			t.Fatalf("label value %q for Node %q is invalid: %v", got, name, errs)
		}
		if got != nodeNameLabelValue(name) {
			t.Fatalf("label value for Node %q is not deterministic", name)
		}
		if prev, ok := seen[got]; ok {
			t.Fatalf("Nodes %q and %q share the label value %q", prev, name, got)
		}
		seen[got] = name
	}
}

// Node names of 64 to 253 characters are valid and reach the controller through
// targetNodes.nodeSelector and targetRoleBasedGroup as well as nodeNames. The warmup
// Pod must still be created (the tracking label is capped at 63 characters), pinned
// to the full Node name, and the Node must count as occupied on the next reconcile.
func TestReconcile_LongNodeNameCreatesPodWithLabelSafeTracking(t *testing.T) {
	longName := strings.Repeat("n", 60) + ".long-node.compute.internal"
	images := workloadsv1alpha2.WarmupActions{
		ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
	}
	tests := []struct {
		name  string
		spec  workloadsv1alpha2.RoleBasedGroupWarmupSpec
		extra []runtime.Object
	}{
		{
			name: "nodeNames",
			spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
				TargetNodes: &workloadsv1alpha2.TargetNodes{NodeNames: []string{longName}, WarmupActions: images},
			},
		},
		{
			name: "nodeSelector",
			spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
				TargetNodes: &workloadsv1alpha2.TargetNodes{
					NodeSelector:  map[string]string{"gpu": "true"},
					WarmupActions: images,
				},
			},
			extra: []runtime.Object{&corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: longName, Labels: map[string]string{"gpu": "true"},
			}}},
		},
		{
			name:  "targetRoleBasedGroup",
			spec:  warmupTargetRBGSpec("long-node-rbg"),
			extra: []runtime.Object{targetRBGWithWorkerRole("long-node-rbg", 1), makeTargetPod("long-node-rbg-worker-0", "long-node-rbg", longName, corev1.PodRunning)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
			warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{Name: "long-node", Namespace: "default", UID: "uid-long-node"},
				Spec:       tt.spec,
			}
			r := newWarmupReconciler(append([]runtime.Object{warmup}, tt.extra...)...)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}
			for i := 0; i < 2; i++ {
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatalf("reconcile %d: %v", i, err)
				}
			}

			updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
			if err := r.Get(ctx, req.NamespacedName, updated); err != nil {
				t.Fatalf("get warmup: %v", err)
			}
			if updated.Status.Phase == workloadsv1alpha2.WarmupJobPhaseFailed {
				t.Fatalf("a long valid Node name must not fail the Warmup: %#v", updated.Status.Conditions)
			}
			pods := &corev1.PodList{}
			if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
				t.Fatalf("list warmup pods: %v", err)
			}
			if len(pods.Items) != 1 {
				t.Fatalf("expected exactly 1 warmup Pod across two reconciles, got %d", len(pods.Items))
			}
			pod := &pods.Items[0]
			if errs := validation.IsValidLabelValue(pod.Labels[LabelNodeName]); len(errs) > 0 {
				t.Fatalf("node-name label %q is not a valid label value: %v", pod.Labels[LabelNodeName], errs)
			}
			if got := warmupPodNodeName(pod); got != longName {
				t.Fatalf("warmup Pod tracks Node %q, want %q", got, longName)
			}
			if !warmupPodFitsNode(t, pod, makeWarmupNode(longName, "other-host")) {
				t.Fatalf("warmup Pod is not pinned to Node %q: affinity %v", longName, pod.Spec.Affinity)
			}
		})
	}
}

// Pods created by earlier controllers carry only the label, holding the full Node name.
func TestWarmupPodNodeNameFallsBackToLabel(t *testing.T) {
	pod := makeWarmupPod("old", "default", "w", "uid", "node-1", corev1.PodRunning)
	if got := warmupPodNodeName(pod); got != "node-1" {
		t.Fatalf("expected the label value for a Pod without the annotation, got %q", got)
	}
}

// One-hop migration: a warmup Pod an earlier controller pinned with nodeSelector
// kubernetes.io/hostname is replaced when it is not bound to the Node it tracks, and
// left alone once it runs on that Node.
func TestReconcile_ReplacesLegacyHostnamePinnedPods(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-pin", Namespace: "default", UID: "uid-legacy-pin"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames: []string{"node-pending", "node-wrong", "node-bound"},
				WarmupActions: workloadsv1alpha2.WarmupActions{
					ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
				},
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning},
	}
	legacy := func(name, nodeName, boundTo string, phase corev1.PodPhase) *corev1.Pod {
		pod := makeWarmupPod(name, "default", warmup.Name, string(warmup.UID), nodeName, phase)
		pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: nodeName}
		pod.Spec.NodeName = boundTo
		return pod
	}
	pending := legacy("legacy-pending", "node-pending", "", corev1.PodPending)
	// Another Node carries the hostname label value "node-wrong".
	wrong := legacy("legacy-wrong", "node-wrong", "node-other", corev1.PodRunning)
	bound := legacy("legacy-bound", "node-bound", "node-bound", corev1.PodRunning)
	r := newWarmupReconciler(warmup, pending, wrong, bound)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	for _, gone := range []string{pending.Name, wrong.Name} {
		err := r.Get(ctx, types.NamespacedName{Name: gone, Namespace: "default"}, &corev1.Pod{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("legacy Pod %s not bound to its Node must be deleted, got err=%v", gone, err)
		}
	}
	if err := r.Get(ctx, types.NamespacedName{Name: bound.Name, Namespace: "default"}, &corev1.Pod{}); err != nil {
		t.Fatalf("legacy Pod already bound to its own Node must be kept: %v", err)
	}

	// The reconcile that deleted legacy Pods creates no replacement; the next one,
	// driven by the Pod watch, does.
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	if len(pods.Items) != 1 || pods.Items[0].Name != bound.Name {
		t.Fatalf("the migration reconcile must not create replacements, got %d Pods", len(pods.Items))
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}

	pods = &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	replacements := map[string]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Name == bound.Name {
			continue
		}
		if legacyHostnamePinned(pod) {
			t.Fatalf("replacement Pod %s still uses the hostname selector", pod.Name)
		}
		replacements[warmupPodNodeName(pod)] = true
	}
	if len(replacements) != 2 || !replacements["node-pending"] || !replacements["node-wrong"] {
		t.Fatalf("expected replacement Pods for node-pending and node-wrong, got %v", replacements)
	}
}

// A legacy hostname-pinned Pod that reached Succeeded or Failed on another Node did
// its work on the wrong Node. It is migrated like an active one: deleted, not counted
// for the Node it tracks (so a multi-node Warmup cannot complete without warming
// that Node, and the failure does not use up backoffLimitPerNode), and replaced.
// The same holds for a deleted legacy Pod that reaches a terminal phase while it is
// still terminating.
func TestReconcile_TerminalWrongBoundLegacyPodsAreNotCounted(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-terminal", Namespace: "default", UID: "uid-legacy-terminal"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames: []string{"node-succeeded", "node-failed", "node-term-succeeded", "node-term-failed", "node-running"},
				WarmupActions: workloadsv1alpha2.WarmupActions{
					ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
				},
			},
			Policies: &workloadsv1alpha2.WarmupPolicies{BackoffLimitPerNode: ptr.To[int32](0), MaxFailedNodes: ptr.To[int32](0)},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning},
	}
	legacy := func(name, nodeName string, phase corev1.PodPhase, terminating bool) *corev1.Pod {
		pod := makeWarmupPod(name, "default", warmup.Name, string(warmup.UID), nodeName, phase)
		pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: nodeName}
		// Another Node carries the hostname label value.
		pod.Spec.NodeName = "node-other"
		if terminating {
			pod.DeletionTimestamp = ptr.To(metav1.Now())
			pod.Finalizers = []string{"test/hold"}
		}
		return pod
	}
	succeeded := legacy("legacy-succeeded", "node-succeeded", corev1.PodSucceeded, false)
	failed := legacy("legacy-failed", "node-failed", corev1.PodFailed, false)
	termSucceeded := legacy("legacy-term-succeeded", "node-term-succeeded", corev1.PodSucceeded, true)
	termFailed := legacy("legacy-term-failed", "node-term-failed", corev1.PodFailed, true)
	running := makeWarmupPod("running", "default", warmup.Name, string(warmup.UID), "node-running", corev1.PodRunning)
	running.Spec.NodeName = "node-running"
	r := newWarmupReconciler(warmup, succeeded, failed, termSucceeded, termFailed, running)
	recorder := r.Recorder.(*record.FakeRecorder)

	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}
	// The first reconcile deletes the two legacy Pods; the second creates the replacements.
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}

	for _, gone := range []string{succeeded.Name, failed.Name} {
		err := r.Get(ctx, types.NamespacedName{Name: gone, Namespace: "default"}, &corev1.Pod{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("terminal legacy Pod %s bound to another Node must be deleted, got err=%v", gone, err)
		}
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase == workloadsv1alpha2.WarmupJobPhaseCompleted || updated.Status.Phase == workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("wrong-Node results must not finish the Warmup, got phase %s: %#v", updated.Status.Phase, updated.Status.Conditions)
	}
	if updated.Status.Succeeded != 0 || updated.Status.Failed != 0 {
		t.Fatalf("wrong-Node results must not be counted, got succeeded=%d failed=%d", updated.Status.Succeeded, updated.Status.Failed)
	}

	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	replacements := map[string]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !legacyHostnamePinned(pod) && pod.Name != running.Name {
			replacements[warmupPodNodeName(pod)] = true
		}
	}
	for _, node := range []string{"node-succeeded", "node-failed", "node-term-succeeded", "node-term-failed"} {
		if !replacements[node] {
			t.Fatalf("expected a replacement Pod for %s, got %v", node, replacements)
		}
	}

	replaced := 0
	for done := false; !done; {
		select {
		case ev := <-recorder.Events:
			if strings.Contains(ev, "ReplacedLegacyPod") {
				replaced++
			}
		default:
			done = true
		}
	}
	if replaced != 2 {
		t.Fatalf("expected ReplacedLegacyPod only for the two Pods deleted here, got %d", replaced)
	}
}

// A reconcile against a stale cache sees a migrated Pod as not yet deleted. The
// delete is conditioned on the observed resourceVersion, so the Pod is not deleted
// again: the Conflict is returned so the delete is retried with a fresh observation,
// which sees the Pod terminating and does not delete it again. ReplacedLegacyPod is
// recorded once.
func TestReplaceLegacyHostnamePinnedPods_StaleCacheRecordsOneEvent(t *testing.T) {
	ctx := context.Background()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-stale", Namespace: "default", UID: "uid-legacy-stale"},
	}
	pod := makeWarmupPod("legacy", "default", warmup.Name, string(warmup.UID), "node-a", corev1.PodRunning)
	pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: "node-a"}
	pod.Spec.NodeName = "node-other"
	// A kubelet-managed Pod stays until the kubelet confirms termination.
	pod.Finalizers = []string{"test/hold"}
	r := newWarmupReconciler(warmup, pod)
	recorder := r.Recorder.(*record.FakeRecorder)
	stale := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(pod), stale); err != nil {
		t.Fatalf("get pod: %v", err)
	}

	active, _, _, deleted, err := r.replaceLegacyHostnamePinnedPods(ctx, warmup, []*corev1.Pod{stale.DeepCopy()}, nil, nil)
	if err != nil || !deleted || len(active) != 0 {
		t.Fatalf("first pass: err=%v deleted=%v active=%d, want nil, true, 0", err, deleted, len(active))
	}
	// Stale second pass: the precondition fails and the Conflict is returned for a retry.
	_, _, _, deleted, err = r.replaceLegacyHostnamePinnedPods(ctx, warmup, []*corev1.Pod{stale.DeepCopy()}, nil, nil)
	if !apierrors.IsConflict(err) || deleted {
		t.Fatalf("stale pass: err=%v deleted=%v, want a Conflict and no delete", err, deleted)
	}
	// The retry observes the Pod terminating and does not delete it again. It is
	// still Running in its grace period, so it stays active and holds its Node.
	fresh := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(pod), fresh); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	active, _, _, deleted, err = r.replaceLegacyHostnamePinnedPods(ctx, warmup, []*corev1.Pod{fresh}, nil, nil)
	if err != nil || deleted || len(active) != 1 {
		t.Fatalf("retry: err=%v deleted=%v active=%d, want nil, false, 1", err, deleted, len(active))
	}
	if n := len(recorder.Events); n != 1 {
		t.Fatalf("expected one ReplacedLegacyPod event across the stale pass and its retry, got %d", n)
	}
}

// A stale cache can list a wrong-bound legacy Pod the API server has already
// deleted, so the migration delete returns NotFound while the Pod's DELETE event is
// still pending. That reconcile must not create the replacement: the reconcile the
// pending event enqueues could run before the replacement's create is observed and
// create a second Pod for the Node. No ReplacedLegacyPod event is recorded, since
// nothing was deleted here; once the cache catches up the replacement is created.
func TestReconcile_LegacyPodDeleteNotFoundDefersReplacement(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-notfound", Namespace: "default", UID: "uid-legacy-notfound"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames: []string{"node-a"},
				WarmupActions: workloadsv1alpha2.WarmupActions{
					ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
				},
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning},
	}
	pod := makeWarmupPod("legacy", "default", warmup.Name, string(warmup.UID), "node-a", corev1.PodRunning)
	pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: "node-a"}
	pod.Spec.NodeName = "node-other"
	cacheCaughtUp := false
	scheme := newWarmupTestScheme()
	// The fake client stands in for the stale cache: the Pod is still listed, but
	// the API server answers its delete with NotFound.
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects(warmup, pod).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroupWarmup{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == pod.Name && !cacheCaughtUp {
					return apierrors.NewNotFound(corev1.Resource("pods"), pod.Name)
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	recorder := record.NewFakeRecorder(10)
	r := &RoleBasedGroupWarmupReconciler{Client: fakeClient, Scheme: scheme, Recorder: recorder}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	if len(pods.Items) != 1 || pods.Items[0].Name != pod.Name {
		t.Fatalf("a NotFound migration delete must not create a replacement in the same reconcile, got %d Pods", len(pods.Items))
	}
	if n := len(recorder.Events); n != 0 {
		t.Fatalf("expected no ReplacedLegacyPod event for a Pod this reconcile did not delete, got %d", n)
	}

	// The DELETE event arrives: the cache no longer lists the Pod.
	cacheCaughtUp = true
	if err := fakeClient.Delete(ctx, pod); err != nil {
		t.Fatalf("remove pod from the cache: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	pods = &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	if len(pods.Items) != 1 || legacyHostnamePinned(&pods.Items[0]) || warmupPodNodeName(&pods.Items[0]) != "node-a" {
		t.Fatalf("expected one replacement Pod for node-a after the cache caught up, got %d Pods", len(pods.Items))
	}
}

// A Conflict on the migration delete (for example after a kubelet status write)
// does not drop a live wrong-bound Pod: the reconcile returns the error, the Pod
// is kept, and no replacement is created until the delete is retried.
func TestReconcile_LegacyPodDeleteConflictIsRetried(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-conflict", Namespace: "default", UID: "uid-legacy-conflict"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames: []string{"node-a"},
				WarmupActions: workloadsv1alpha2.WarmupActions{
					ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
				},
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning},
	}
	pod := makeWarmupPod("legacy", "default", warmup.Name, string(warmup.UID), "node-a", corev1.PodRunning)
	pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: "node-a"}
	pod.Spec.NodeName = "node-other"
	r := newWarmupReconciler(warmup, pod)
	stale := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(pod), stale); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	// A status write bumps resourceVersion after the observation.
	live := stale.DeepCopy()
	live.Status.Message = "kubelet update"
	if err := r.Status().Update(ctx, live); err != nil {
		t.Fatalf("status update: %v", err)
	}

	active, _, _, deleted, err := r.replaceLegacyHostnamePinnedPods(ctx, warmup, []*corev1.Pod{stale}, nil, nil)
	if !apierrors.IsConflict(err) || deleted {
		t.Fatalf("got err=%v deleted=%v, want a Conflict and no delete", err, deleted)
	}
	if len(active) != 1 {
		t.Fatalf("on error the observed Pods are returned unchanged, got %d active", len(active))
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}); err != nil {
		t.Fatalf("the live legacy Pod must be kept until the retry: %v", err)
	}
}

// After an upgrade, a Warmup with one invalid nodeNames entry and a Succeeded legacy
// Pod that ran on the wrong Node for a valid entry fails with InvalidWarmupSpec; the
// migration runs first, so that Pod is deleted and its result is not counted.
func TestReconcile_InvalidSpecMigratesWrongBoundLegacyPods(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-invalid", Namespace: "default", UID: "uid-legacy-invalid"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames: []string{"node-a", "Node_1"},
				WarmupActions: workloadsv1alpha2.WarmupActions{
					ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
				},
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning},
	}
	pod := makeWarmupPod("legacy-succeeded", "default", warmup.Name, string(warmup.UID), "node-a", corev1.PodSucceeded)
	pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: "node-a"}
	pod.Spec.NodeName = "node-other"
	r := newWarmupReconciler(warmup, pod)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
		t.Fatalf("expected Failed, got %s", updated.Status.Phase)
	}
	invalid := false
	for _, cond := range updated.Status.Conditions {
		invalid = invalid || cond.Reason == "InvalidWarmupSpec"
	}
	if !invalid {
		t.Fatalf("expected an InvalidWarmupSpec condition, got %#v", updated.Status.Conditions)
	}
	if updated.Status.Succeeded != 0 {
		t.Fatalf("a wrong-Node result must not be counted, got succeeded=%d", updated.Status.Succeeded)
	}
	err := r.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("the wrong-bound legacy Pod must be deleted, got err=%v", err)
	}
}

// makeLongNodeWarmupPod builds a warmup Pod the current controller would create for a
// Node whose name does not fit a label value: the label holds the hashed form and the
// annotation the full name.
func makeLongNodeWarmupPod(name string, warmup *workloadsv1alpha2.RoleBasedGroupWarmup, nodeName string,
	phase corev1.PodPhase, attempt string) *corev1.Pod {
	pod := makeWarmupPod(name, warmup.Namespace, warmup.Name, string(warmup.UID), nodeNameLabelValue(nodeName), phase)
	pod.Annotations = map[string]string{AnnotationNodeName: nodeName}
	pod.Labels[LabelWarmupAttempt] = attempt
	pod.Spec.Affinity = warmupNodeAffinity(nodeName)
	pod.Spec.NodeName = nodeName
	return pod
}

// Retry and terminal accounting must key on the full Node name from the annotation,
// not on the hashed label value, for a Node name longer than 63 characters.
func TestReconcile_LongNodeNameRetryAndCompletionKeyOnFullName(t *testing.T) {
	longName := strings.Repeat("n", 60) + ".long-node.compute.internal"
	if nodeNameLabelValue(longName) == longName {
		t.Fatalf("test Node name %q must not fit a label value", longName)
	}
	newWarmup := func(name string) *workloadsv1alpha2.RoleBasedGroupWarmup {
		return &workloadsv1alpha2.RoleBasedGroupWarmup{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name)},
			Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
				Policies: &workloadsv1alpha2.WarmupPolicies{BackoffLimitPerNode: ptr.To(int32(2))},
				TargetNodes: &workloadsv1alpha2.TargetNodes{
					NodeNames: []string{longName},
					WarmupActions: workloadsv1alpha2.WarmupActions{
						ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
					},
				},
			},
			Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: workloadsv1alpha2.WarmupJobPhaseRunning},
		}
	}

	t.Run("failed pod is retried as attempt 2 on the full Node", func(t *testing.T) {
		ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
		warmup := newWarmup("long-retry")
		failed := makeLongNodeWarmupPod("long-retry-1", warmup, longName, corev1.PodFailed, "1")
		r := newWarmupReconciler(warmup, failed)
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}
		for i := 0; i < 2; i++ {
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("reconcile %d: %v", i, err)
			}
		}

		pods := &corev1.PodList{}
		if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
			t.Fatalf("list warmup pods: %v", err)
		}
		var retries []*corev1.Pod
		for i := range pods.Items {
			if pods.Items[i].Name != failed.Name {
				retries = append(retries, &pods.Items[i])
			}
		}
		if len(retries) != 1 {
			t.Fatalf("expected exactly 1 retry Pod across two reconciles, got %d", len(retries))
		}
		retry := retries[0]
		if got := retry.Labels[LabelWarmupAttempt]; got != "2" {
			t.Fatalf("expected retry attempt 2 for the full Node name, got %q", got)
		}
		if got := warmupPodNodeName(retry); got != longName {
			t.Fatalf("retry Pod tracks Node %q, want %q", got, longName)
		}
		if !warmupPodFitsNode(t, retry, makeWarmupNode(longName, "other-host")) {
			t.Fatalf("retry Pod is not pinned to Node %q: affinity %v", longName, retry.Spec.Affinity)
		}
		updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		if err := r.Get(ctx, req.NamespacedName, updated); err != nil {
			t.Fatalf("get warmup: %v", err)
		}
		if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseRunning {
			t.Fatalf("a retryable failure must keep the Warmup Running, got %s", updated.Status.Phase)
		}
	})

	t.Run("succeeded pod completes the Warmup for the full Node", func(t *testing.T) {
		ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
		warmup := newWarmup("long-done")
		succeeded := makeLongNodeWarmupPod("long-done-1", warmup, longName, corev1.PodSucceeded, "1")
		r := newWarmupReconciler(warmup, succeeded)
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}
		for i := 0; i < 2; i++ {
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("reconcile %d: %v", i, err)
			}
		}

		updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
		if err := r.Get(ctx, req.NamespacedName, updated); err != nil {
			t.Fatalf("get warmup: %v", err)
		}
		if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseCompleted {
			t.Fatalf("expected Completed, got %s (%#v)", updated.Status.Phase, updated.Status.Conditions)
		}
		if updated.Status.Succeeded != 1 || updated.Status.Failed != 0 || updated.Status.Active != 0 {
			t.Fatalf("expected succeeded=1 failed=0 active=0, got succeeded=%d failed=%d active=%d",
				updated.Status.Succeeded, updated.Status.Failed, updated.Status.Active)
		}
		pods := &corev1.PodList{}
		if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
			t.Fatalf("list warmup pods: %v", err)
		}
		if len(pods.Items) != 1 {
			t.Fatalf("a warmed Node must not get another Pod, got %d Pods", len(pods.Items))
		}
	})
}

// nodeNames validation and the legacy-Pod migration only run for a non-terminal,
// unpaused Warmup: a Paused Warmup with an invalid entry fails once resumed, and a
// Completed or Failed Warmup is neither re-validated nor has its Pods migrated.
func TestReconcile_InvalidNodeNameValidationRespectsPhaseGating(t *testing.T) {
	tests := []struct {
		name  string
		phase workloadsv1alpha2.WarmupJobPhase
		pause bool
	}{
		{name: "paused fails after resume", phase: workloadsv1alpha2.WarmupJobPhaseRunning, pause: true},
		{name: "completed stays terminal", phase: workloadsv1alpha2.WarmupJobPhaseCompleted},
		{name: "failed stays terminal", phase: workloadsv1alpha2.WarmupJobPhaseFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
			warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
				ObjectMeta: metav1.ObjectMeta{Name: "gated", Namespace: "default", UID: "uid-gated"},
				Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
					Paused: ptr.To(tt.pause),
					TargetNodes: &workloadsv1alpha2.TargetNodes{
						NodeNames: []string{"node-a", "Node_1"},
						WarmupActions: workloadsv1alpha2.WarmupActions{
							ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
						},
					},
				},
				Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{Phase: tt.phase},
			}
			// A wrong-bound legacy Pod the migration would delete on a live Warmup.
			legacy := makeWarmupPod("gated-legacy", "default", warmup.Name, string(warmup.UID), "node-a", corev1.PodSucceeded)
			legacy.Spec.NodeSelector = map[string]string{corev1.LabelHostname: "node-a"}
			legacy.Spec.NodeName = "node-other"
			r := newWarmupReconciler(warmup, legacy)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}

			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
			if err := r.Get(ctx, req.NamespacedName, updated); err != nil {
				t.Fatalf("get warmup: %v", err)
			}
			want := tt.phase
			if tt.pause {
				want = workloadsv1alpha2.WarmupJobPhasePaused
			}
			if updated.Status.Phase != want {
				t.Fatalf("expected phase %s, got %s (%#v)", want, updated.Status.Phase, updated.Status.Conditions)
			}
			if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond != nil {
				t.Fatalf("the invalid entry must not be reported in phase %s, got %#v", want, cond)
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(legacy), &corev1.Pod{}); err != nil {
				t.Fatalf("the legacy Pod must be left alone in phase %s: %v", want, err)
			}
			if !tt.pause {
				return
			}

			updated.Spec.Paused = ptr.To(false)
			if err := r.Update(ctx, updated); err != nil {
				t.Fatalf("unpause: %v", err)
			}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("reconcile after resume: %v", err)
			}
			if err := r.Get(ctx, req.NamespacedName, updated); err != nil {
				t.Fatalf("get warmup: %v", err)
			}
			if updated.Status.Phase != workloadsv1alpha2.WarmupJobPhaseFailed {
				t.Fatalf("expected Failed after resume, got %s", updated.Status.Phase)
			}
			if cond := apimeta.FindStatusCondition(updated.Status.Conditions, "Failed"); cond == nil ||
				cond.Reason != "InvalidWarmupSpec" || !strings.Contains(cond.Message, "spec.targetNodes.nodeNames[1]") {
				t.Fatalf("expected Failed/InvalidWarmupSpec naming nodeNames[1], got %#v", updated.Status.Conditions)
			}
			err := r.Get(ctx, client.ObjectKeyFromObject(legacy), &corev1.Pod{})
			if !apierrors.IsNotFound(err) {
				t.Fatalf("the wrong-bound legacy Pod must be deleted once resumed, got err=%v", err)
			}
		})
	}
}

// A wrong-bound legacy Pod that was deleted while Running stays terminating for its
// grace period and may still run. It keeps its Node occupied and counts against
// parallelism and Status.Active until it is gone; only then is the replacement
// created. A CustomizedActionResult recorded from it is dropped from status.
func TestReconcile_TerminatingWrongBoundLegacyPodHoldsItsSlot(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-grace", Namespace: "default", UID: "uid-legacy-grace"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames: []string{"node-a", "node-b"},
				WarmupActions: workloadsv1alpha2.WarmupActions{
					ImagePreload: &workloadsv1alpha2.ImagePreloadAction{Images: []string{"busybox:1.36"}},
				},
			},
			Policies: &workloadsv1alpha2.WarmupPolicies{Parallelism: ptr.To[int32](1)},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
			Phase: workloadsv1alpha2.WarmupJobPhaseRunning,
			CustomizedActionResults: []workloadsv1alpha2.CustomizedActionResult{{
				NodeName: "node-a", PodName: "legacy", State: workloadsv1alpha2.CustomizedActionStateSucceeded,
			}},
		},
	}
	pod := makeWarmupPod("legacy", "default", warmup.Name, string(warmup.UID), "node-a", corev1.PodRunning)
	pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: "node-a"}
	pod.Spec.NodeName = "node-other"
	// The finalizer stands in for the grace period of an already deleted Pod.
	pod.DeletionTimestamp = ptr.To(metav1.Now())
	pod.Finalizers = []string{"test/grace"}
	r := newWarmupReconciler(warmup, pod)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}

	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	if len(pods.Items) != 1 || pods.Items[0].Name != pod.Name {
		t.Fatalf("a terminating wrong-bound Pod must hold the only parallelism slot, got %d Pods", len(pods.Items))
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if updated.Status.Active != 1 {
		t.Fatalf("expected the terminating Pod to be counted as active, got active=%d", updated.Status.Active)
	}
	if len(updated.Status.CustomizedActionResults) != 0 {
		t.Fatalf("a result recorded from a wrong-bound Pod must be dropped, got %#v", updated.Status.CustomizedActionResults)
	}

	// The grace period ends and the Pod is gone.
	current := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(pod), current); err != nil {
		t.Fatalf("get legacy pod: %v", err)
	}
	current.Finalizers = nil
	if err := r.Update(ctx, current); err != nil {
		t.Fatalf("release legacy pod: %v", err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile after the Pod is gone: %v", err)
	}
	pods = &corev1.PodList{}
	if err := r.List(ctx, pods, client.MatchingLabels{LabelWarmupName: warmup.Name}); err != nil {
		t.Fatalf("list warmup pods: %v", err)
	}
	if len(pods.Items) != 1 || legacyHostnamePinned(&pods.Items[0]) || warmupPodNodeName(&pods.Items[0]) != "node-a" {
		t.Fatalf("expected one replacement Pod for node-a once the legacy Pod is gone, got %d Pods", len(pods.Items))
	}
}

// A wrong-bound legacy Pod deleted in the migration reconcile takes its recorded
// CustomizedActionResult with it, even though that reconcile returns before the
// regular status update.
func TestReconcile_LegacyMigrationDropsWrongNodeCustomizedActionResult(t *testing.T) {
	ctx := ctrl.LoggerInto(context.Background(), zap.New(zap.UseDevMode(true)))
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-result", Namespace: "default", UID: "uid-legacy-result"},
		Spec: workloadsv1alpha2.RoleBasedGroupWarmupSpec{
			TargetNodes: &workloadsv1alpha2.TargetNodes{
				NodeNames:     []string{"node-b"},
				WarmupActions: customWarmupAction(func(*workloadsv1alpha2.CustomizedAction) {}),
			},
		},
		Status: workloadsv1alpha2.RoleBasedGroupWarmupStatus{
			Phase: workloadsv1alpha2.WarmupJobPhaseRunning,
			CustomizedActionResults: []workloadsv1alpha2.CustomizedActionResult{
				{NodeName: "node-a", PodName: "legacy", State: workloadsv1alpha2.CustomizedActionStateSucceeded},
				{NodeName: "node-b", PodName: "kept", State: workloadsv1alpha2.CustomizedActionStateRunning},
			},
		},
	}
	// node-a left the desired set, so no replacement will ever report for it.
	pod := makeWarmupPod("legacy", "default", warmup.Name, string(warmup.UID), "node-a", corev1.PodSucceeded)
	pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: "node-a"}
	pod.Spec.NodeName = "node-other"
	r := newWarmupReconciler(warmup, pod)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(warmup)}

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected the wrong-bound legacy Pod to be deleted, got err=%v", err)
	}
	updated := &workloadsv1alpha2.RoleBasedGroupWarmup{}
	if err := r.Get(ctx, req.NamespacedName, updated); err != nil {
		t.Fatalf("get warmup: %v", err)
	}
	if got := updated.Status.CustomizedActionResults; len(got) != 1 || got[0].PodName != "kept" {
		t.Fatalf("expected only the result of the unrelated Pod to remain, got %#v", got)
	}
}

// buildWarmupPod merges the customized-action mapping into the annotations that
// already carry AnnotationNodeName, so both survive for a Node name too long to be
// a label value, and diagnostics key on the full Node name.
func TestBuildWarmupPod_CustomizedActionKeepsFullNodeNameForLongNodeName(t *testing.T) {
	longName := strings.Repeat("n", 60) + ".long-node.compute.internal"
	r := newWarmupReconciler()
	warmup := &workloadsv1alpha2.RoleBasedGroupWarmup{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "uid-1"},
	}
	pod, _ := r.buildWarmupPod(warmup, longName, []workloadsv1alpha2.WarmupActions{
		customWarmupAction(func(*workloadsv1alpha2.CustomizedAction) {}),
	})

	if got := pod.Annotations[AnnotationNodeName]; got != longName {
		t.Fatalf("expected %s=%q, got %q", AnnotationNodeName, longName, got)
	}
	if pod.Annotations[AnnotationCustomizedActionContainers] == "" {
		t.Fatalf("expected the %s annotation next to %s, got %v",
			AnnotationCustomizedActionContainers, AnnotationNodeName, pod.Annotations)
	}
	if pod.Labels[LabelNodeName] == longName {
		t.Fatalf("expected a hashed label value for a %d-character Node name", len(longName))
	}
	if got := warmupPodNodeName(pod); got != longName {
		t.Fatalf("warmupPodNodeName = %q, want %q", got, longName)
	}
	if got := evaluateCustomizedActionPod(pod).NodeName; got != longName {
		t.Fatalf("evaluateCustomizedActionPod reports Node %q, want %q", got, longName)
	}
}
