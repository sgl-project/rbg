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
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

func TestNewPodsMarkedWithoutTemplateChanges(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{Name: "instance", Namespace: "ns"}, Spec: workloadsv1alpha2.RoleInstanceSpec{
		Components: []workloadsv1alpha2.RoleInstanceComponent{{Name: "main", Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test"}}}}}},
	}}
	before := instance.DeepCopy()
	pods, err := New(instance).NewUpdatePods("revision", "main", []int32{0})
	require.NoError(t, err)
	require.Len(t, pods, 1)
	require.Equal(t, "true", pods[0].Labels[constants.ManagedLabelKey])
	require.Equal(t, before, instance)
}

func TestNewUpdatePodsInjectsLeaderAddress(t *testing.T) {
	ref := corev1.EnvVar{Name: "MASTER_ADDR", Value: "$(RBG_LWP_LEADER_ADDRESS)"}
	legacy := corev1.EnvVar{Name: constants.EnvRBGLeaderAddress, Value: "$(RBG_ROLE_INSTANCE_NAME)-0.old-svc.ns"}
	want := corev1.EnvVar{Name: constants.EnvRBGLeaderAddress, Value: "demo-2-0.legacy-svc.ns"}
	template := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "main"},
		{Name: "sidecar"},
	}}}
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-2", Namespace: "ns", Labels: map[string]string{
			constants.RoleTypeLabelKey: string(constants.LeaderWorkerSetTemplateType),
		}},
		Spec: workloadsv1alpha2.RoleInstanceSpec{Components: []workloadsv1alpha2.RoleInstanceComponent{
			{Name: "worker", Template: template},
			{Name: "leader", ServiceName: "legacy-svc", Template: template},
		}},
	}
	for _, tc := range []struct {
		name string
		env  []corev1.EnvVar
	}{
		{"new template", []corev1.EnvVar{ref}},
		{"legacy template", []corev1.EnvVar{legacy, ref}},
		{"duplicate overrides", []corev1.EnvVar{
			ref, legacy, {Name: constants.EnvRBGLeaderAddress, ValueFrom: &corev1.EnvVarSource{}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ri := instance.DeepCopy()
			for i := range ri.Spec.Components {
				ri.Spec.Components[i].Template.Spec.Containers[0].Env = tc.env
			}
			before := ri.DeepCopy()
			for _, component := range ri.Spec.Components {
				pods, err := New(ri).NewUpdatePods("rev-abc", component.Name, []int32{0})
				require.NoError(t, err)
				require.Len(t, pods, 1)
				pod := pods[0]
				require.Equal(t, []corev1.EnvVar{want, ref}, pod.Spec.Containers[0].Env)
				require.Equal(t, []corev1.EnvVar{want}, pod.Spec.Containers[1].Env)
				require.Equal(t, component.ServiceName, pod.Spec.Subdomain)
				require.Equal(t, "abc", pod.Labels[appsv1.ControllerRevisionHashLabelKey])
			}
			require.Equal(t, before, ri)
		})
	}
}

func TestNewUpdatePodsSkipsLeaderAddressForCustomComponents(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "ns"},
		Spec: workloadsv1alpha2.RoleInstanceSpec{Components: []workloadsv1alpha2.RoleInstanceComponent{{
			Name: "leader", ServiceName: "svc", Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
			},
		}}},
	}
	pods, err := New(instance).NewUpdatePods("rev", "leader", []int32{0})
	require.NoError(t, err)
	require.Empty(t, pods[0].Spec.Containers[0].Env)
}

func TestGetUpdateOptionsReadsGracePeriodAnnotation(t *testing.T) {
	tests := []struct {
		name                string
		annotations         map[string]string
		expectedGracePeriod int32
	}{
		{
			name: "valid grace period annotation",
			annotations: map[string]string{
				constants.RoleInplaceUpdateGracePeriodSecondsKey: "30",
			},
			expectedGracePeriod: 30,
		},
		{
			name: "maximum int32 is accepted",
			annotations: map[string]string{
				constants.RoleInplaceUpdateGracePeriodSecondsKey: "2147483647",
			},
			expectedGracePeriod: 2147483647,
		},
		{
			name: "above int32 range is ignored",
			annotations: map[string]string{
				constants.RoleInplaceUpdateGracePeriodSecondsKey: "2147483648",
			},
			expectedGracePeriod: 0,
		},
		{
			name: "overflow that would wrap to one is ignored",
			annotations: map[string]string{
				constants.RoleInplaceUpdateGracePeriodSecondsKey: "4294967297",
			},
			expectedGracePeriod: 0,
		},
		{
			name: "negative duration is ignored",
			annotations: map[string]string{
				constants.RoleInplaceUpdateGracePeriodSecondsKey: "-1",
			},
			expectedGracePeriod: 0,
		},
		{
			name:                "annotation absent uses default",
			annotations:         nil,
			expectedGracePeriod: 0,
		},
		{
			name: "non-numeric annotation is ignored",
			annotations: map[string]string{
				constants.RoleInplaceUpdateGracePeriodSecondsKey: "invalid",
			},
			expectedGracePeriod: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := &workloadsv1alpha2.RoleInstance{}
			instance.Annotations = tt.annotations

			opts := New(instance).GetUpdateOptions()
			if opts.GracePeriodSeconds != tt.expectedGracePeriod {
				t.Fatalf("GracePeriodSeconds = %d, want %d", opts.GracePeriodSeconds, tt.expectedGracePeriod)
			}
		})
	}
}

func TestGetUpdateOptionsPrefersSpecPolicyOverAnnotation(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				constants.RoleInplaceUpdateGracePeriodSecondsKey: "30",
			},
		},
		Spec: workloadsv1alpha2.RoleInstanceSpec{
			UpdatePolicy: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				InPlaceUpdatePolicy: &workloadsv1alpha2.RoleInstanceInPlaceUpdatePolicy{
					GracePeriodSeconds: 60,
				},
			},
		},
	}

	opts := New(instance).GetUpdateOptions()
	require.Equal(t, int32(60), opts.GracePeriodSeconds)

	instance.Spec.UpdatePolicy = nil
	opts = New(instance).GetUpdateOptions()
	require.Equal(t, int32(30), opts.GracePeriodSeconds,
		"instances written before the spec field existed keep honoring the annotation")
}

func TestRecreateIsOptIn(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{}
	require.False(t, New(instance).GetUpdateOptions().ForceRecreate)
	instance.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	require.True(t, New(instance).GetUpdateOptions().ForceRecreate)
}
