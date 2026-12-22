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
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

const (
	managerUID        = int64(65532)
	managerScratchVol = "tmp"
)

// assertManagerSecurityContext checks that the manager Pod meets the container
// and seccomp requirements of the Kubernetes restricted pod security standard.
// The security context pins the manager to UID 65532, the user the image
// declares; runAsNonRoot guards against a values override that sets
// runAsUser: 0. The root filesystem is read-only, which is hardening beyond
// the restricted standard, and /tmp is an emptyDir because the webhook cert
// manager writes its TLS files there.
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
	assertHardenedContainerSecurityContext(t, spec.Containers[0])

	c := spec.Containers[0]
	var mount *corev1.VolumeMount
	for i := range c.VolumeMounts {
		if c.VolumeMounts[i].Name == managerScratchVol {
			mount = &c.VolumeMounts[i]
		}
	}
	if mount == nil || mount.MountPath != "/tmp" || mount.ReadOnly {
		t.Errorf("volumeMounts = %+v, want %q writable at /tmp", c.VolumeMounts, managerScratchVol)
	}
}

// assertHardenedContainerSecurityContext checks the container-level security
// context shared by the manager Deployment and the hook Jobs that render the
// same defaults.
func assertHardenedContainerSecurityContext(t *testing.T, c corev1.Container) {
	t.Helper()
	sc := c.SecurityContext
	if sc == nil {
		t.Fatalf("%s container has no securityContext", c.Name)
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
}

func jobFrom(t *testing.T, manifest, name string) batchv1.Job {
	t.Helper()
	obj, ok := splitObjects(t, manifest)["Job/"+name]
	if !ok {
		t.Fatalf("Job %q not found", name)
	}
	var job batchv1.Job
	if err := yaml.Unmarshal([]byte(obj.raw), &job); err != nil {
		t.Fatalf("unmarshal Job: %v", err)
	}
	return job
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

func TestChartManagerRootOverride(t *testing.T) {
	requireHelm(t)
	const root = "controller.securityContext.runAsUser=0"
	for _, values := range []string{
		root,
		root + ",controller.securityContext.runAsNonRoot=true",
		"controller.securityContext.runAsUser=null,controller.podSecurityContext.runAsUser=0",
		root + ",controller.securityContext.runAsNonRoot=null,controller.podSecurityContext.runAsNonRoot=true",
		root + ",controller.podSecurityContext.runAsUser=1000",
	} {
		out, err := exec.Command("helm", "template", "rbgs", chartDir(t), "--is-upgrade", "--set", values).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "controller.securityContext.runAsNonRoot=false") {
			t.Fatalf("expected actionable root conflict for %s, got %v: %s", values, err, out)
		}
	}
	manifest := renderChart(t, "--set", root+",controller.securityContext.runAsNonRoot=false,controller.podSecurityContext.runAsNonRoot=true")
	sc := deploymentFrom(t, manifest, managerDeploymentName).Spec.Template.Spec.Containers[0].SecurityContext
	if sc == nil || sc.RunAsUser == nil || *sc.RunAsUser != 0 || sc.RunAsNonRoot == nil || *sc.RunAsNonRoot {
		t.Fatalf("explicit root override was not preserved: %+v", sc)
	}
	renderChart(t, "--set", "controller.securityContext.runAsUser=null")
	renderChart(t, "--set", "controller.podSecurityContext.runAsUser=0,controller.securityContext.runAsUser=1000")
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

// TestChartPodLabelMigrationSecurityContext checks that the pre-upgrade
// migration hook Job intentionally inherits the hardened
// controller.podSecurityContext and controller.securityContext defaults.
// The migrate CLI writes nothing to the filesystem, so the Job needs no
// writable scratch volume.
func TestChartPodLabelMigrationSecurityContext(t *testing.T) {
	job := jobFrom(t, renderChart(t, "--set", "podLabelMigration.enabled=true"), "rbgs-pod-label-migration-1")
	spec := job.Spec.Template.Spec
	if spec.SecurityContext == nil || spec.SecurityContext.SeccompProfile == nil ||
		spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod securityContext = %+v, want seccompProfile RuntimeDefault", spec.SecurityContext)
	}
	if len(spec.Containers) != 1 {
		t.Fatalf("expected one migrate container, got %d", len(spec.Containers))
	}
	assertHardenedContainerSecurityContext(t, spec.Containers[0])
}

// TestChartCRDUpgradeSecurityContext checks that the CRD upgrader hook Job
// inherits the hardened controller.podSecurityContext and
// controller.securityContext defaults. Its Pod is created before the
// controller's, so without them an install into a namespace that enforces the
// restricted pod security standard fails at this hook.
func TestChartCRDUpgradeSecurityContext(t *testing.T) {
	job := decodeJob(t, findObject(t, splitObjects(t, renderChart(t)), "Job", "rbgs-crds-upgrade-"))
	spec := job.Spec.Template.Spec
	if spec.SecurityContext == nil || spec.SecurityContext.SeccompProfile == nil ||
		spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod securityContext = %+v, want seccompProfile RuntimeDefault", spec.SecurityContext)
	}
	if len(spec.Containers) != 1 {
		t.Fatalf("expected one crd-upgrade container, got %d", len(spec.Containers))
	}
	assertHardenedContainerSecurityContext(t, spec.Containers[0])
}
