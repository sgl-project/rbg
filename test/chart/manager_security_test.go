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

package chart

import (
	"os"
	"path/filepath"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	managerUID        = int64(65532)
	managerScratchVol = "tmp"
)

// assertManagerSecurityContext checks that the manager Pod meets the container
// and seccomp requirements of the Kubernetes restricted pod security standard.
// The manager image already runs as UID 65532; runAsNonRoot is also a runtime
// guard so an image that regresses to root fails to start. The root filesystem
// is read-only, and /tmp is an emptyDir because the webhook cert manager writes
// its TLS files there.
func assertManagerSecurityContext(t *testing.T, deploy appsv1.Deployment) {
	t.Helper()
	spec := deploy.Spec.Template.Spec
	if spec.SecurityContext == nil || spec.SecurityContext.SeccompProfile == nil ||
		spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod securityContext = %+v, want seccompProfile RuntimeDefault", spec.SecurityContext)
	}

	var scratch *corev1.Volume
	for i := range spec.Volumes {
		if spec.Volumes[i].Name == managerScratchVol {
			scratch = &spec.Volumes[i]
		}
	}
	if scratch == nil || scratch.EmptyDir == nil {
		t.Errorf("pod volumes = %+v, want an emptyDir named %q for the read-only root filesystem",
			spec.Volumes, managerScratchVol)
	}

	if len(spec.Containers) != 1 {
		t.Fatalf("expected one manager container, got %d", len(spec.Containers))
	}
	c := spec.Containers[0]

	sc := c.SecurityContext
	if sc == nil {
		t.Fatalf("manager container has no securityContext")
	}
	if sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
		t.Errorf("runAsNonRoot = %+v, want true", sc.RunAsNonRoot)
	}
	if sc.RunAsUser == nil || *sc.RunAsUser != managerUID {
		t.Errorf("runAsUser = %+v, want %d", sc.RunAsUser, managerUID)
	}
	if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Errorf("allowPrivilegeEscalation = %+v, want false", sc.AllowPrivilegeEscalation)
	}
	if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Errorf("readOnlyRootFilesystem = %+v, want true", sc.ReadOnlyRootFilesystem)
	}
	if sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		t.Errorf("capabilities = %+v, want drop [ALL]", sc.Capabilities)
	}

	var mount *corev1.VolumeMount
	for i := range c.VolumeMounts {
		if c.VolumeMounts[i].Name == managerScratchVol {
			mount = &c.VolumeMounts[i]
		}
	}
	if mount == nil || mount.MountPath != "/tmp" {
		t.Errorf("volumeMounts = %+v, want %q mounted at /tmp", c.VolumeMounts, managerScratchVol)
	}
}

// TestChartManagerSecurityContext covers the Helm install path.
func TestChartManagerSecurityContext(t *testing.T) {
	assertManagerSecurityContext(t, deploymentFrom(t, renderChart(t), managerDeploymentName))
}

// TestKustomizeManagerSecurityContext covers the kustomize base that
// deploy/kubectl/manifests.yaml is built from, so the two install paths stay in step.
func TestKustomizeManagerSecurityContext(t *testing.T) {
	path := filepath.Join(chartDir(t), "..", "..", "..", "config", "manager", "manager.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	assertManagerSecurityContext(t, deploymentFrom(t, string(raw), "controller-manager"))
}

// TestChartManagerSecurityContextOverride checks that values still win over the
// hardened defaults, so an install that must relax one field can do so.
func TestChartManagerSecurityContextOverride(t *testing.T) {
	manifest := renderChart(t, "--set", "controller.securityContext.readOnlyRootFilesystem=false")
	c := deploymentFrom(t, manifest, managerDeploymentName).Spec.Template.Spec.Containers[0]
	if c.SecurityContext == nil || c.SecurityContext.ReadOnlyRootFilesystem == nil ||
		*c.SecurityContext.ReadOnlyRootFilesystem {
		t.Errorf("readOnlyRootFilesystem from values = %+v, want false", c.SecurityContext)
	}
}
