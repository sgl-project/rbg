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

// Package chart renders the rbgs Helm chart and checks that the v0.10.0
// deprecated-workload cutoff is both no-op for old values and correctly
// permissioned for preflight.
package chart

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const (
	controllerClusterRoleName = "rbgs-controller-role"
	crdUpgradeClusterRoleName = "rbgs-crds-upgrade"
	managerDeploymentName     = "rbgs-controller-manager"
	deprecatedFlag            = "--enable-deprecated-workload-types"

	podLabelMigrationClusterRoleName = "rbgs-pod-label-migration-role"
)

var docSeparator = regexp.MustCompile(`(?m)^---\s*$`)

func chartDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve caller path")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
	dir := filepath.Join(repoRoot, "deploy", "helm", "rbgs")
	if _, err := os.Stat(filepath.Join(dir, "Chart.yaml")); err != nil {
		t.Fatalf("chart not found at %s: %v", dir, err)
	}
	return dir
}

func requireHelm(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("helm is required in CI: %v", err)
		}
		t.Skip("helm not installed; skipping chart render test")
	}
}

func renderChart(t *testing.T, extraArgs ...string) string {
	t.Helper()
	requireHelm(t)
	args := append([]string{"template", "rbgs", chartDir(t)}, extraArgs...)
	cmd := exec.Command("helm", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, stderr.String())
	}
	return string(out)
}

type k8sObject struct {
	kind string
	name string
	raw  string
}

func splitObjects(t *testing.T, manifest string) map[string]k8sObject {
	t.Helper()
	objs := map[string]k8sObject{}
	for _, chunk := range docSeparator.Split(manifest, -1) {
		if strings.TrimSpace(chunk) == "" {
			continue
		}
		var meta struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(chunk), &meta); err != nil {
			t.Fatalf("parse rendered doc: %v\n%s", err, chunk)
		}
		if meta.Kind == "" {
			continue
		}
		var generic interface{}
		if err := yaml.Unmarshal([]byte(chunk), &generic); err != nil {
			t.Fatalf("normalize rendered doc: %v", err)
		}
		norm, err := yaml.Marshal(generic)
		if err != nil {
			t.Fatalf("re-marshal rendered doc: %v", err)
		}
		key := meta.Kind + "/" + meta.Metadata.Name
		objs[key] = k8sObject{kind: meta.Kind, name: meta.Metadata.Name, raw: string(norm)}
	}
	return objs
}

func clusterRole(t *testing.T, manifest, name string) rbacv1.ClusterRole {
	t.Helper()
	obj, ok := splitObjects(t, manifest)["ClusterRole/"+name]
	if !ok {
		t.Fatalf("ClusterRole %q not found in rendered chart", name)
	}
	var role rbacv1.ClusterRole
	if err := yaml.Unmarshal([]byte(obj.raw), &role); err != nil {
		t.Fatalf("unmarshal ClusterRole %q: %v", name, err)
	}
	return role
}

func hasVerb(role rbacv1.ClusterRole, apiGroup, resource, verb string) bool {
	for _, rule := range role.Rules {
		if !contains(rule.APIGroups, apiGroup) || !contains(rule.Resources, resource) {
			continue
		}
		if contains(rule.Verbs, verb) {
			return true
		}
	}
	return false
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func managerFlag(t *testing.T, manifest string) string {
	t.Helper()
	obj, ok := splitObjects(t, manifest)["Deployment/"+managerDeploymentName]
	if !ok {
		t.Fatalf("Deployment %q not found in rendered chart", managerDeploymentName)
	}
	var deploy appsv1.Deployment
	if err := yaml.Unmarshal([]byte(obj.raw), &deploy); err != nil {
		t.Fatalf("unmarshal Deployment: %v", err)
	}
	for _, container := range deploy.Spec.Template.Spec.Containers {
		for _, arg := range container.Args {
			if strings.HasPrefix(arg, deprecatedFlag+"=") {
				return strings.TrimPrefix(arg, deprecatedFlag+"=")
			}
		}
	}
	return ""
}

func TestDeprecatedWorkloadFlagIsNotRendered(t *testing.T) {
	// v0.10.0 removed the flag entirely; old values files keep rendering because
	// Helm ignores unknown values, and the manager must not receive the flag.
	manifest := renderChart(t, "--set", "controller.deprecatedWorkloadTypes.enabled=true")
	if got := managerFlag(t, manifest); got != "" {
		t.Fatalf("manager still renders %s in v0.10.0: value=%q", deprecatedFlag, got)
	}
}

func TestLegacyDeprecatedWorkloadValueIsIgnored(t *testing.T) {
	// v0.10.0 removed controller.deprecatedWorkloadTypes. Helm ignores unknown
	// values, so old values files must render byte-identical manifests; in
	// particular the value must not strip the controller's read-only RBAC.
	defaultManifest := renderChart(t)
	legacyManifest := renderChart(t, "--set", "controller.deprecatedWorkloadTypes.enabled=false")
	if defaultManifest != legacyManifest {
		t.Error("the removed controller.deprecatedWorkloadTypes value changed the rendered chart")
	}
}

func TestCRDUpgradeRoleOmitsRemovedV1Alpha1OnlyCRDs(t *testing.T) {
	// The v1alpha1-only Instance/InstanceSet types are gone, so no install path
	// can create their CRDs; the hook ClusterRole must not name them.
	role := clusterRole(t, renderChart(t), crdUpgradeClusterRoleName)
	for _, crd := range []string{
		"instances.workloads.x-k8s.io",
		"instancesets.workloads.x-k8s.io",
	} {
		for _, rule := range role.Rules {
			if contains(rule.ResourceNames, crd) {
				t.Errorf("CRD upgrade role still grants access to removed CRD %s", crd)
			}
		}
	}
}

func TestControllerRoleHasNoDeprecatedWorkloadWriteAccess(t *testing.T) {
	role := clusterRole(t, renderChart(t), controllerClusterRoleName)
	// Secure metrics RBAC: the controller needs SubjectAccessReview/TokenReview
	// for authenticated metrics authorization. This assertion was dropped during
	// the v0.10.0 role rewrite; keep it as its regression guard.
	for _, tc := range []struct {
		apiGroup string
		resource string
	}{
		{apiGroup: "authentication.k8s.io", resource: "tokenreviews"},
		{apiGroup: "authorization.k8s.io", resource: "subjectaccessreviews"},
	} {
		if !hasVerb(role, tc.apiGroup, tc.resource, "create") {
			t.Errorf("controller role lacks create for %s/%s", tc.apiGroup, tc.resource)
		}
	}
	// v0.10.0 stopped reading the deprecated backings from the controller. Even
	// read-only access is gone: the only remaining scanner is the opt-in
	// pod-label-migration hook, which carries its own ClusterRole below.
	for _, tc := range []struct {
		apiGroup string
		resource string
	}{
		{apiGroup: "apps", resource: "deployments"},
		{apiGroup: "apps", resource: "statefulsets"},
		{apiGroup: "leaderworkerset.x-k8s.io", resource: "leaderworkersets"},
	} {
		for _, verb := range []string{"get", "list", "create", "update", "patch", "delete", "watch"} {
			if hasVerb(role, tc.apiGroup, tc.resource, verb) {
				t.Errorf("controller role must not retain %s on %s/%s", verb, tc.apiGroup, tc.resource)
			}
		}
	}
	for _, resource := range []string{"instances", "instancesets"} {
		for _, verb := range []string{"get", "list", "create", "update", "patch", "delete", "watch"} {
			if hasVerb(role, "workloads.x-k8s.io", resource, verb) {
				t.Errorf("controller role must not retain %s on workloads.x-k8s.io/%s", verb, resource)
			}
		}
	}
	// v0.10.0 removed the CoordinatedPolicy migration writer, so the controller
	// only reads policies for coordination lookups and the watch that maps a
	// policy back to its RoleBasedGroup.
	if !hasVerb(role, "workloads.x-k8s.io", "coordinatedpolicies", "get") ||
		!hasVerb(role, "workloads.x-k8s.io", "coordinatedpolicies", "list") ||
		!hasVerb(role, "workloads.x-k8s.io", "coordinatedpolicies", "watch") {
		t.Error("controller role lacks get/list/watch for coordinatedpolicies")
	}
	for _, verb := range []string{"create", "update", "patch", "delete"} {
		if hasVerb(role, "workloads.x-k8s.io", "coordinatedpolicies", verb) {
			t.Errorf("controller role must not retain %s on coordinatedpolicies", verb)
		}
	}
	if hasVerb(role, "workloads.x-k8s.io", "coordinatedpolicies/status", "get") ||
		hasVerb(role, "workloads.x-k8s.io", "coordinatedpolicies/status", "update") ||
		hasVerb(role, "workloads.x-k8s.io", "coordinatedpolicies/status", "patch") {
		t.Error("controller role must not retain any coordinatedpolicies/status access")
	}
}

func TestPodLabelMigrationRoleIsOptIn(t *testing.T) {
	// The default render must not grant legacy-workload reads to anyone: the
	// controller no longer needs them, and a cluster that never opted into the
	// migration hook should not receive the permissions either.
	if _, ok := splitObjects(t, renderChart(t))["ClusterRole/"+podLabelMigrationClusterRoleName]; ok {
		t.Fatalf("ClusterRole %q must not be rendered by default", podLabelMigrationClusterRoleName)
	}

	manifest := renderChart(t, "--set", "podLabelMigration.enabled=true")
	role := clusterRole(t, manifest, podLabelMigrationClusterRoleName)
	for _, tc := range []struct {
		apiGroup string
		resource string
	}{
		{apiGroup: "apps", resource: "deployments"},
		{apiGroup: "apps", resource: "statefulsets"},
		{apiGroup: "leaderworkerset.x-k8s.io", resource: "leaderworkersets"},
	} {
		if !hasVerb(role, tc.apiGroup, tc.resource, "get") || !hasVerb(role, tc.apiGroup, tc.resource, "list") {
			t.Errorf("pod-label-migration role lacks get/list for %s/%s", tc.apiGroup, tc.resource)
		}
		for _, verb := range []string{"create", "update", "patch", "delete", "watch"} {
			if hasVerb(role, tc.apiGroup, tc.resource, verb) {
				t.Errorf("pod-label-migration role must not grant %s on %s/%s", verb, tc.apiGroup, tc.resource)
			}
		}
	}
}

func TestRemovedV1Alpha1OnlyCRDsAreNotInstalled(t *testing.T) {
	root := filepath.Clean(filepath.Join(chartDir(t), "../../.."))
	for _, file := range []string{
		"workloads.x-k8s.io_instances.yaml",
		"workloads.x-k8s.io_instancesets.yaml",
	} {
		if _, err := os.Stat(filepath.Join(root, "config", "crd", "bases", file)); !os.IsNotExist(err) {
			t.Errorf("removed v1alpha1-only CRD manifest still exists: %s (stat err=%v)", file, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "deploy", "kubectl", "manifests.yaml"))
	if err != nil {
		t.Fatalf("read deploy/kubectl/manifests.yaml: %v", err)
	}
	manifest := string(data)
	for _, crd := range []string{
		"instances.workloads.x-k8s.io",
		"instancesets.workloads.x-k8s.io",
	} {
		if strings.Contains(manifest, "name: "+crd) {
			t.Errorf("removed CRD %s is present in deploy/kubectl/manifests.yaml", crd)
		}
	}
}
