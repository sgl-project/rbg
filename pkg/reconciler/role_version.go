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
	"fmt"
	"strings"

	"github.com/distribution/reference"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2client "sigs.k8s.io/rbgs/client-go/applyconfiguration/workloads/v1alpha2"
)

// Resolve once in the revisioned template, so even a replacement Pod in a held
// partition gets its own version. Only the resolved annotation reaches Pods.
func resolveRoleVersion(t *corev1.PodTemplateSpec) error {
	a := t.Annotations
	version, explicit := a[constants.RoleVersionAnnotationKey]
	source, derived := a[constants.RoleVersionSourceAnnotationKey]
	if !derived {
		if explicit && strings.TrimSpace(version) == "" {
			return fmt.Errorf("role-version must not be empty")
		}
		return nil
	}
	if explicit {
		return fmt.Errorf("role-version and role-version-source are mutually exclusive")
	}
	kind, key, named := strings.Cut(source, ":")
	switch {
	case kind == "image-tag" && (!named || key != ""):
		tag, err := roleImageTag(t.Spec.Containers, key)
		if err != nil {
			return err
		}
		version = tag
	case kind == "annotation" && key != "" && key != constants.RoleVersionSourceAnnotationKey:
		version = a[key]
		if strings.TrimSpace(version) == "" {
			return fmt.Errorf("role-version-source annotation %q is missing or empty", key)
		}
	default:
		return fmt.Errorf("invalid role-version-source %q", source)
	}
	delete(a, constants.RoleVersionSourceAnnotationKey)
	a[constants.RoleVersionAnnotationKey] = version
	return nil
}

func roleImageTag(containers []corev1.Container, name string) (string, error) {
	if name == "" && len(containers) != 1 {
		return "", fmt.Errorf("image-tag requires one container or an explicit container name")
	}
	for _, c := range containers {
		if name != "" && c.Name != name {
			continue
		}
		ref, err := reference.ParseNormalizedNamed(c.Image)
		if err != nil {
			return "", fmt.Errorf("invalid image for container %q: %w", c.Name, err)
		}
		tagged, ok := ref.(reference.Tagged)
		if !ok {
			return "", fmt.Errorf("container %q requires an explicit image tag", c.Name)
		}
		return tagged.Tag(), nil
	}
	return "", fmt.Errorf("role-version-source container %q not found", name)
}

func validateRoleVersions(components []workloadsv1alpha2client.RoleInstanceComponentApplyConfiguration) error {
	for i := 1; i < len(components); i++ {
		if components[i].Template.Annotations[constants.RoleVersionAnnotationKey] != components[0].Template.Annotations[constants.RoleVersionAnnotationKey] {
			return fmt.Errorf("all components must resolve to the same role-version")
		}
	}
	return nil
}
