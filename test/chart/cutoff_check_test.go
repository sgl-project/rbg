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
	"strconv"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const cutoffCheckJobName = "rbgs-cutoff-check"

func decodeJob(t *testing.T, obj k8sObject) *batchv1.Job {
	t.Helper()
	var job batchv1.Job
	if err := yaml.Unmarshal([]byte(obj.raw), &job); err != nil {
		t.Fatalf("decode Job %s: %v", obj.name, err)
	}
	return &job
}

func decodeClusterRole(t *testing.T, obj k8sObject) *rbacv1.ClusterRole {
	t.Helper()
	var role rbacv1.ClusterRole
	if err := yaml.Unmarshal([]byte(obj.raw), &role); err != nil {
		t.Fatalf("decode ClusterRole %s: %v", obj.name, err)
	}
	return &role
}

func hookWeight(t *testing.T, job *batchv1.Job) int {
	t.Helper()
	value, ok := job.Annotations["helm.sh/hook-weight"]
	if !ok {
		t.Fatalf("Job %s has no helm.sh/hook-weight", job.Name)
	}
	weight, err := strconv.Atoi(value)
	if err != nil {
		t.Fatalf("Job %s has non-integer hook weight %q", job.Name, value)
	}
	return weight
}

func findObject(t *testing.T, objs map[string]k8sObject, kind, prefix string) k8sObject {
	t.Helper()
	var found []k8sObject
	for key, obj := range objs {
		if obj.kind == kind && len(obj.name) >= len(prefix) && obj.name[:len(prefix)] == prefix {
			found = append(found, objs[key])
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly one %s named %s*, got %d", kind, prefix, len(found))
	}
	return found[0]
}

func TestCutoffCheckHookRenderedByDefault(t *testing.T) {
	manifest := renderChart(t)
	objs := splitObjects(t, manifest)

	jobObj := findObject(t, objs, "Job", cutoffCheckJobName)
	job := decodeJob(t, jobObj)
	if got := job.Annotations["helm.sh/hook"]; got != "pre-install,pre-upgrade" {
		t.Fatalf("cutoff-check hook annotation = %q, want pre-install,pre-upgrade", got)
	}
	if weight := hookWeight(t, job); weight != -6 {
		t.Fatalf("cutoff-check hook weight = %d, want -6", weight)
	}
	if job.Spec.Template.Spec.ServiceAccountName != cutoffCheckJobName {
		t.Fatalf("cutoff-check serviceAccountName = %q, want %q",
			job.Spec.Template.Spec.ServiceAccountName, cutoffCheckJobName)
	}
	if job.Spec.Template.Spec.RestartPolicy != "Never" {
		t.Fatalf("cutoff-check restartPolicy = %q, want Never", job.Spec.Template.Spec.RestartPolicy)
	}
	if len(job.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("cutoff-check container count = %d, want 1", len(job.Spec.Template.Spec.Containers))
	}
	container := job.Spec.Template.Spec.Containers[0]
	if container.Command[0] != "/kubectl-rbg" {
		t.Fatalf("cutoff-check command = %v, want /kubectl-rbg", container.Command)
	}
	if container.Args[0] != "check" || container.Args[1] != "cutoff" {
		t.Fatalf("cutoff-check args = %v, want [check cutoff ...]", container.Args)
	}

	for _, key := range []string{
		"ClusterRole/" + cutoffCheckJobName,
		"ClusterRoleBinding/" + cutoffCheckJobName,
		"ServiceAccount/" + cutoffCheckJobName,
	} {
		if _, ok := objs[key]; !ok {
			t.Fatalf("%s not rendered", key)
		}
	}
}

func TestCutoffCheckHookRunsBeforeCrdUpgrade(t *testing.T) {
	objs := splitObjects(t, renderChart(t))

	cutoff := decodeJob(t, findObject(t, objs, "Job", cutoffCheckJobName))
	crdUpgrade := decodeJob(t, findObject(t, objs, "Job", "rbgs-crds-upgrade"))
	if hookWeight(t, cutoff) >= hookWeight(t, crdUpgrade) {
		t.Fatalf("cutoff-check weight %d must run before crd-upgrade weight %d",
			hookWeight(t, cutoff), hookWeight(t, crdUpgrade))
	}
}

func TestCutoffCheckHookIndependentOfCrdUpgrade(t *testing.T) {
	objs := splitObjects(t, renderChart(t, "--set", "crdUpgrade.enabled=false"))

	findObject(t, objs, "Job", cutoffCheckJobName)
	if _, ok := objs["ClusterRole/"+cutoffCheckJobName]; !ok {
		t.Fatalf("cutoff-check ClusterRole must render when crdUpgrade is disabled")
	}
	if _, ok := objs["ClusterRole/"+crdUpgradeClusterRoleName]; ok {
		t.Fatalf("crd-upgrade ClusterRole must not render when disabled")
	}
}

func TestCutoffCheckDisabled(t *testing.T) {
	objs := splitObjects(t, renderChart(t, "--set", "cutoffCheck.enabled=false"))

	for _, kind := range []string{"Job", "ClusterRole", "ClusterRoleBinding", "ServiceAccount"} {
		for key, obj := range objs {
			if obj.kind == kind && len(obj.name) >= len(cutoffCheckJobName) &&
				obj.name[:len(cutoffCheckJobName)] == cutoffCheckJobName {
				t.Fatalf("%s rendered while cutoffCheck.enabled=false", key)
			}
		}
	}
}

func TestCutoffCheckClusterRoleIsReadOnly(t *testing.T) {
	objs := splitObjects(t, renderChart(t))

	role := decodeClusterRole(t, objs["ClusterRole/"+cutoffCheckJobName])
	if len(role.Rules) != 2 {
		t.Fatalf("cutoff-check ClusterRole rules = %d, want 2", len(role.Rules))
	}

	var crdRule, listRule *rbacv1.PolicyRule
	for i := range role.Rules {
		switch role.Rules[i].APIGroups[0] {
		case "apiextensions.k8s.io":
			crdRule = &role.Rules[i]
		case "workloads.x-k8s.io":
			listRule = &role.Rules[i]
		}
	}
	if crdRule == nil || listRule == nil {
		t.Fatalf("cutoff-check ClusterRole must have one CRD rule and one workloads rule, got %+v", role.Rules)
	}
	if len(crdRule.Verbs) != 1 || crdRule.Verbs[0] != "get" {
		t.Fatalf("cutoff-check CRD verbs = %v, want [get]", crdRule.Verbs)
	}
	for _, name := range []string{
		"clusterengineruntimeprofiles.workloads.x-k8s.io",
		"instances.workloads.x-k8s.io",
		"instancesets.workloads.x-k8s.io",
		"rolebasedgroups.workloads.x-k8s.io",
		"rolebasedgroupscalingadapters.workloads.x-k8s.io",
		"rolebasedgroupsets.workloads.x-k8s.io",
	} {
		if !containsString(crdRule.ResourceNames, name) {
			t.Fatalf("cutoff-check CRD rule misses resourceName %s", name)
		}
	}
	if len(listRule.Verbs) != 1 || listRule.Verbs[0] != "list" {
		t.Fatalf("cutoff-check workloads verbs = %v, want [list]", listRule.Verbs)
	}
	for _, name := range []string{"rolebasedgroups", "rolebasedgroupsets"} {
		if !containsString(listRule.Resources, name) {
			t.Fatalf("cutoff-check workloads rule misses resource %s", name)
		}
	}
}

func TestCutoffCheckInheritsControllerImagePullSecrets(t *testing.T) {
	objs := splitObjects(t, renderChart(t,
		"--set", "controller.imagePullSecrets[0].name=private-registry",
	))

	job := decodeJob(t, findObject(t, objs, "Job", cutoffCheckJobName))
	if len(job.Spec.Template.Spec.ImagePullSecrets) != 1 ||
		job.Spec.Template.Spec.ImagePullSecrets[0].Name != "private-registry" {
		t.Fatalf("cutoff-check imagePullSecrets = %v, want [private-registry]",
			job.Spec.Template.Spec.ImagePullSecrets)
	}
}

func TestCutoffCheckEmptyImagePullSecretsClearInheritance(t *testing.T) {
	valuesFile := filepath.Join(t.TempDir(), "values.yaml")
	emptyList := "controller:\n  imagePullSecrets:\n    - name: private-registry\ncutoffCheck:\n  imagePullSecrets: []\n"
	if err := os.WriteFile(valuesFile, []byte(emptyList), 0o600); err != nil {
		t.Fatal(err)
	}
	objs := splitObjects(t, renderChart(t, "-f", valuesFile))

	job := decodeJob(t, findObject(t, objs, "Job", cutoffCheckJobName))
	if len(job.Spec.Template.Spec.ImagePullSecrets) != 0 {
		t.Fatalf("cutoff-check imagePullSecrets = %v, want none",
			job.Spec.Template.Spec.ImagePullSecrets)
	}
}

func TestCutoffCheckRendersZeroTTL(t *testing.T) {
	objs := splitObjects(t, renderChart(t, "--set", "cutoffCheck.ttlSecondsAfterFinished=0"))

	job := decodeJob(t, findObject(t, objs, "Job", cutoffCheckJobName))
	if job.Spec.TTLSecondsAfterFinished == nil {
		t.Fatal("cutoff-check Job must render ttlSecondsAfterFinished when it is explicitly 0")
	}
	if *job.Spec.TTLSecondsAfterFinished != 0 {
		t.Fatalf("cutoff-check ttlSecondsAfterFinished = %d, want 0", *job.Spec.TTLSecondsAfterFinished)
	}
}

func TestCutoffCheckDeadlineCoversRetryBudget(t *testing.T) {
	objs := splitObjects(t, renderChart(t))

	job := decodeJob(t, findObject(t, objs, "Job", cutoffCheckJobName))
	deadline := job.Spec.ActiveDeadlineSeconds
	if deadline == nil {
		t.Fatal("cutoff-check Job has no activeDeadlineSeconds")
	}
	timeout, err := time.ParseDuration("2m")
	if err != nil {
		t.Fatal(err)
	}
	backoffLimit := *job.Spec.BackoffLimit
	// The deadline must cover every retry the backoff budget allows, plus
	// scheduling and image pull, so a slow API server surfaces as the CLI
	// check error rather than the opaque Job deadline.
	if *deadline <= int64(timeout.Seconds())*int64(backoffLimit+1) {
		t.Fatalf("cutoff-check activeDeadlineSeconds=%d does not cover timeout=%s x (backoffLimit=%d + 1)",
			*deadline, timeout, backoffLimit)
	}
}

func TestCutoffCheckDefaultSecurityContext(t *testing.T) {
	objs := splitObjects(t, renderChart(t))
	job := decodeJob(t, findObject(t, objs, "Job", cutoffCheckJobName))
	assertHardenedContainerSecurityContext(t, job.Spec.Template.Spec.Containers[0])
}

func TestCutoffCheckInheritsControllerSecurityContexts(t *testing.T) {
	objs := splitObjects(t, renderChart(t,
		"--set", "controller.podSecurityContext.runAsNonRoot=true",
		"--set", "controller.podSecurityContext.seccompProfile.type=RuntimeDefault",
		"--set", "controller.securityContext.runAsUser=1000",
		"--set", "controller.securityContext.allowPrivilegeEscalation=false",
	))

	job := decodeJob(t, findObject(t, objs, "Job", cutoffCheckJobName))
	podSec := job.Spec.Template.Spec.SecurityContext
	if podSec == nil || podSec.RunAsNonRoot == nil || !*podSec.RunAsNonRoot {
		t.Fatalf("cutoff-check pod securityContext = %+v, want runAsNonRoot=true", podSec)
	}
	if podSec.SeccompProfile == nil || podSec.SeccompProfile.Type != "RuntimeDefault" {
		t.Fatalf("cutoff-check pod seccompProfile = %+v, want RuntimeDefault", podSec.SeccompProfile)
	}
	sec := job.Spec.Template.Spec.Containers[0].SecurityContext
	if sec == nil || sec.RunAsUser == nil || *sec.RunAsUser != 1000 {
		t.Fatalf("cutoff-check container securityContext = %+v, want runAsUser=1000", sec)
	}
	if sec.AllowPrivilegeEscalation == nil || *sec.AllowPrivilegeEscalation {
		t.Fatalf("cutoff-check allowPrivilegeEscalation = %+v, want false", sec.AllowPrivilegeEscalation)
	}
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
