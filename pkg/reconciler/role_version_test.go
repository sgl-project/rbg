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

package reconciler

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	coreapply "k8s.io/client-go/applyconfigurations/core/v1"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	apply "sigs.k8s.io/rbgs/client-go/applyconfiguration/workloads/v1alpha2"
)

func TestResolveRoleVersion(t *testing.T) {
	const version = constants.RoleVersionAnnotationKey
	const source = constants.RoleVersionSourceAnnotationKey
	for _, tc := range []struct {
		name        string
		annotations map[string]string
		image       string
		sidecar     bool
		want        string
		invalid     bool
	}{
		{name: "unset"},
		{name: "explicit", annotations: map[string]string{version: "v1"}, want: "v1"},
		{name: "tag", annotations: map[string]string{source: "image-tag"}, image: "localhost:5000/model:v2", want: "v2"},
		{name: "named", annotations: map[string]string{source: "image-tag:model"}, image: "model:v3", sidecar: true, want: "v3"},
		{name: "annotation", annotations: map[string]string{source: "annotation:example.org/build", "example.org/build": "v4"}, want: "v4"},
		{name: "conflict", annotations: map[string]string{version: "v1", source: "image-tag"}, invalid: true},
		{name: "empty", annotations: map[string]string{version: " "}, invalid: true},
		{name: "unknown", annotations: map[string]string{source: "other"}, invalid: true},
		{name: "untagged", annotations: map[string]string{source: "image-tag"}, image: "localhost:5000/model", invalid: true},
		{name: "ambiguous", annotations: map[string]string{source: "image-tag"}, image: "model:v1", sidecar: true, invalid: true},
		{name: "missing container", annotations: map[string]string{source: "image-tag:missing"}, image: "model:v1", invalid: true},
		{name: "missing annotation", annotations: map[string]string{source: "annotation:missing"}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.PodTemplateSpec{}
			pod.Annotations = tc.annotations
			if tc.sidecar {
				pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "sidecar", Image: "sidecar:v0"})
			}
			pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "model", Image: tc.image})
			before := pod.DeepCopy()
			err := resolveRoleVersion(pod)
			if tc.invalid {
				require.Error(t, err)
				require.Equal(t, before, pod)
				return
			}
			require.NoError(t, err)
			if tc.want == "" {
				require.Equal(t, before, pod)
				return
			}
			delete(before.Annotations, source)
			before.Annotations[version] = tc.want
			require.Equal(t, before, pod)
		})
	}
}

func TestValidateRoleVersions(t *testing.T) {
	component := func(v string) apply.RoleInstanceComponentApplyConfiguration {
		return *apply.RoleInstanceComponent().WithTemplate(coreapply.PodTemplateSpec().WithAnnotations(map[string]string{constants.RoleVersionAnnotationKey: v}))
	}
	components := []apply.RoleInstanceComponentApplyConfiguration{component("v1"), component("v1")}
	require.NoError(t, validateRoleVersions(components))
	components[1] = component("v2")
	require.Error(t, validateRoleVersions(components))
	delete(components[1].Template.Annotations, constants.RoleVersionAnnotationKey)
	require.Error(t, validateRoleVersions(components))
}
