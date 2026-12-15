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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// TestWebhookCertAdoptionHook pins what the adoption hook renders and what the Secret it
// adopts carries. The hook is what lets an upgrade take over a Secret an earlier release's
// controller created, so a render that loses its annotations or its ServiceAccount would break
// the first upgrade from every released chart.
func TestWebhookCertAdoptionHook(t *testing.T) {
	objs := splitObjects(t, renderChart(t, "--is-upgrade", "--namespace", "rbgs-system"))

	for _, key := range []string{
		"ServiceAccount/rbgs-webhook-cert-adopt",
		"Role/rbgs-webhook-cert-adopt",
		"RoleBinding/rbgs-webhook-cert-adopt",
		"Job/rbgs-webhook-cert-adopt",
	} {
		require.Contains(t, objs, key, "the adoption hook must render %s", key)
	}

	var job batchv1.Job
	require.NoError(t, yaml.Unmarshal([]byte(objs["Job/rbgs-webhook-cert-adopt"].raw), &job))
	require.Equal(t, "pre-install,pre-upgrade", job.Annotations["helm.sh/hook"])
	require.Equal(t, "-6", job.Annotations["helm.sh/hook-weight"],
		"the adoption hook runs before the CRD upgrader, so a failure aborts before the CRD mutation")
	require.Contains(t, job.Annotations["helm.sh/hook-delete-policy"], "before-hook-creation")
	require.Equal(t, "rbgs-webhook-cert-adopt", job.Spec.Template.Spec.ServiceAccountName)
	require.Len(t, job.Spec.Template.Spec.Containers, 1)

	// The script has to tell a missing Secret from a failure to read it: exiting 0 on an API
	// error would let the upgrade fail later on Helm's ownership check instead.
	script := strings.Join(job.Spec.Template.Spec.Containers[0].Args, "\n")
	require.Contains(t, script, "(NotFound)", "only a missing Secret means there is nothing to adopt")
	require.Contains(t, script, `kubectl label secret "${SECRET_NAME}"`)
	require.Contains(t, script, `kubectl annotate secret "${SECRET_NAME}"`)

	// The supporting objects need their own hook annotations and weights: without them Helm
	// installs them with the release, after the Job that needs them has already run.
	for _, key := range []string{
		"ServiceAccount/rbgs-webhook-cert-adopt",
		"Role/rbgs-webhook-cert-adopt",
		"RoleBinding/rbgs-webhook-cert-adopt",
	} {
		var meta struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(objs[key].raw), &meta))
		require.Equal(t, "pre-install,pre-upgrade", meta.Metadata.Annotations["helm.sh/hook"],
			"%s must be a hook, not a release resource", key)
		require.Contains(t, []string{"-8", "-7"}, meta.Metadata.Annotations["helm.sh/hook-weight"],
			"%s must run before the CRD upgrader's -5 and -4", key)
	}

	var binding rbacv1.RoleBinding
	require.NoError(t, yaml.Unmarshal([]byte(objs["RoleBinding/rbgs-webhook-cert-adopt"].raw), &binding))
	require.Equal(t, "Role", binding.RoleRef.Kind)
	require.Equal(t, "rbgs-webhook-cert-adopt", binding.RoleRef.Name)
	require.Len(t, binding.Subjects, 1)
	require.Equal(t, "rbgs-webhook-cert-adopt", binding.Subjects[0].Name)

	var role rbacv1.Role
	require.NoError(t, yaml.Unmarshal([]byte(objs["Role/rbgs-webhook-cert-adopt"].raw), &role))
	require.Len(t, role.Rules, 1)
	require.ElementsMatch(t, []string{"get", "patch"}, role.Rules[0].Verbs,
		"label and annotate are PATCHes, so the hook needs no update verb")
	require.Equal(t, []string{"rbgs-webhook-cert"}, role.Rules[0].ResourceNames)

	var secret corev1.Secret
	require.NoError(t, yaml.Unmarshal([]byte(objs["Secret/rbgs-webhook-cert"].raw), &secret))
	require.Equal(t, "keep", secret.Annotations["helm.sh/resource-policy"],
		"a rollback or a downgrade must not delete the CA and the serving certificate")
	require.Empty(t, secret.Data, "the install creates the Secret empty and the controller fills it")
}

// TestWebhookCertAdoptionDisabled pins the toggle: with it off the release renders no hook
// objects, which is what a cluster that disables the CRD upgrader and does not mirror its image
// needs, while the Secret itself still ships.
func TestWebhookCertAdoptionDisabled(t *testing.T) {
	objs := splitObjects(t, renderChart(t, "--is-upgrade", "--set", "webhookCertAdoption.enabled=false"))
	for key := range objs {
		require.NotContains(t, key, "webhook-cert-adopt", "the disabled toggle must render no hook objects")
	}
	require.Contains(t, objs, "Secret/rbgs-webhook-cert")
}

// TestWebhookCertAdoptionIndependentOfCRDUpgrader pins the default the chart guideline asks for:
// turning the CRD upgrader off is how manual CRD management is done, and the first upgrade still
// needs the Secret adopted, so the hook renders anyway. A regression back to a coupled default
// would leave that documented upgrade path with no adoption at all.
func TestWebhookCertAdoptionIndependentOfCRDUpgrader(t *testing.T) {
	objs := splitObjects(t, renderChart(t, "--is-upgrade", "--set", "crdUpgrade.enabled=false"))
	for _, key := range []string{
		"ServiceAccount/rbgs-webhook-cert-adopt",
		"Role/rbgs-webhook-cert-adopt",
		"RoleBinding/rbgs-webhook-cert-adopt",
		"Job/rbgs-webhook-cert-adopt",
		"Secret/rbgs-webhook-cert",
	} {
		require.Contains(t, objs, key, "the adoption hook must render %s with the CRD upgrader off", key)
	}
	for key, want := range map[string]string{
		"ServiceAccount/rbgs-webhook-cert-adopt": "-8",
		"Role/rbgs-webhook-cert-adopt":           "-8",
		"RoleBinding/rbgs-webhook-cert-adopt":    "-7",
		"Job/rbgs-webhook-cert-adopt":            "-6",
	} {
		var meta struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(objs[key].raw), &meta))
		require.Equal(t, want, meta.Metadata.Annotations["helm.sh/hook-weight"],
			"%s must run before the CRD upgrader's -5 and -4", key)
	}
}
