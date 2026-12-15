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

// TestWebhookCertAdoptionHookRefusesForeignRelease runs the rendered hook script against a fake
// kubectl. The script's guards are what keep an upgrade from taking over another release's
// Secret, and none of them is exercised by the upgrade e2e, which starts from an untracked
// Secret: without this test the refusal branch could be deleted and every other check would stay
// green.
func TestWebhookCertAdoptionHookRefusesForeignRelease(t *testing.T) {
	objs := splitObjects(t, renderChart(t, "--is-upgrade", "--namespace", "rbgs-system"))
	var job batchv1.Job
	require.NoError(t, yaml.Unmarshal([]byte(objs["Job/rbgs-webhook-cert-adopt"].raw), &job))
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	script := strings.Join(job.Spec.Template.Spec.Containers[0].Args, "\n")

	// The fake kubectl answers the existence check and the ownership read from the environment,
	// and records the label and annotate calls so the test can assert they did not happen.
	const fakeKubectl = `#!/bin/bash
case "$1 $2" in
  "get secret")
    if [ -n "${FAKE_MISSING:-}" ]; then
      echo "Error from server (NotFound): secrets \"$3\" not found" >&2
      exit 1
    fi
    case "$*" in
      *jsonpath*)
        printf '%s' "${FAKE_OWNER_OUT:-}"
        case "$*" in
          *managed-by*) printf '|%s' "${FAKE_MANAGED_BY:-}" ;;
        esac
        exit "${FAKE_OWNER_EXIT:-0}"
        ;;
    esac
    echo "apiVersion: v1"
    exit 0
    ;;
  "label secret"|"annotate secret")
    echo "$*" >> "${FAKE_CALLS}"
    exit 0
    ;;
esac
echo "unexpected kubectl call: $*" >&2
exit 1
`
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte(fakeKubectl), 0o755))

	tests := []struct {
		name      string
		env       []string
		wantExit  int
		wantCalls bool
	}{
		{
			name:      "unowned Secret with no managed-by label is adopted",
			env:       []string{"FAKE_OWNER_OUT=|", "FAKE_MANAGED_BY="},
			wantCalls: true,
		},
		{
			name:      "unowned Secret already labeled for Helm is adopted",
			env:       []string{"FAKE_OWNER_OUT=|", "FAKE_MANAGED_BY=Helm"},
			wantCalls: true,
		},
		{
			name:     "Secret managed by another tool is refused even without release annotations",
			env:      []string{"FAKE_OWNER_OUT=|", "FAKE_MANAGED_BY=kustomize"},
			wantExit: 1,
		},
		{
			name:      "Secret already owned by this release is adopted",
			env:       []string{"FAKE_OWNER_OUT=rbgs|rbgs-system"},
			wantCalls: true,
		},
		{
			// Same release name, different namespace: a release in another namespace owns it,
			// so the namespace half of the guard has to refuse on its own.
			name:     "Secret owned by a same-named release in another namespace is refused",
			env:      []string{"FAKE_OWNER_OUT=rbgs|other-namespace"},
			wantExit: 1,
		},
		{
			name:     "Secret with a namespace annotation but no release name is refused",
			env:      []string{"FAKE_OWNER_OUT=|other-namespace"},
			wantExit: 1,
		},
		{
			name:     "Secret with a release name but no namespace annotation is refused",
			env:      []string{"FAKE_OWNER_OUT=rbgs|"},
			wantExit: 1,
		},
		{
			name:     "Secret owned by another release is refused",
			env:      []string{"FAKE_OWNER_OUT=other|other-namespace"},
			wantExit: 1,
		},
		{
			// The regression this guards: a swallowed read error used to look exactly like an
			// unowned Secret, so the guard was skipped and --overwrite re-parented the Secret.
			name:     "a failed ownership read fails the hook",
			env:      []string{"FAKE_OWNER_OUT=", "FAKE_OWNER_EXIT=1"},
			wantExit: 1,
		},
		{
			name:     "a missing Secret is not an error",
			env:      []string{"FAKE_MISSING=1"},
			wantExit: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			require.NoError(t, os.WriteFile(calls, nil, 0o600))

			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(),
				"PATH="+dir+":"+os.Getenv("PATH"),
				"SECRET_NAME=rbgs-webhook-cert",
				"SECRET_NAMESPACE=rbgs-system",
				"RELEASE_NAME=rbgs",
				"FAKE_CALLS="+calls,
			)
			cmd.Env = append(cmd.Env, tt.env...)
			out, err := cmd.CombinedOutput()

			exitCode := 0
			if err != nil {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr, "output: %s", out)
				exitCode = exitErr.ExitCode()
			}
			require.Equal(t, tt.wantExit, exitCode, "output: %s", out)

			recorded, readErr := os.ReadFile(calls)
			require.NoError(t, readErr)
			if tt.wantCalls {
				require.Contains(t, string(recorded), "label secret", "output: %s", out)
				require.Contains(t, string(recorded), "annotate secret", "output: %s", out)
				return
			}
			require.Empty(t, string(recorded),
				"the hook must not label or annotate a Secret it did not adopt; output: %s", out)
		})
	}
}

// TestWebhookCertAdoptionHookKeepsZeroTTL pins the hasKey check on both hooks' TTL. A
// truthiness check drops an explicitly configured 0, which means "delete the Job immediately",
// so the Job would keep the chart's multi-day default instead. Both Jobs read the same value and
// have to agree on it, so the assertion covers each one.
func TestWebhookCertAdoptionHookKeepsZeroTTL(t *testing.T) {
	objs := splitObjects(t, renderChart(t, "--is-upgrade", "--namespace", "rbgs-system",
		"--set", "crdUpgrade.ttlSecondsAfterFinished=0"))

	checked := 0
	for key, obj := range objs {
		if !strings.HasPrefix(key, "Job/rbgs-webhook-cert-adopt") && !strings.HasPrefix(key, "Job/rbgs-crds-upgrade-") {
			continue
		}
		var job batchv1.Job
		require.NoError(t, yaml.Unmarshal([]byte(obj.raw), &job))
		require.NotNil(t, job.Spec.TTLSecondsAfterFinished, "%s must render an explicit 0, not drop it", key)
		require.Equal(t, int32(0), *job.Spec.TTLSecondsAfterFinished)
		checked++
	}
	require.Equal(t, 2, checked, "both hook Jobs read crdUpgrade.ttlSecondsAfterFinished and must agree on it")
}

// TestWebhookCertAdoptionSurvivesReuseValues covers the first upgrade from a release that
// predates the key: `helm upgrade --reuse-values` renders with the old values, so
// webhookCertAdoption is absent and dereferencing it directly would fail the render.
func TestWebhookCertAdoptionSurvivesReuseValues(t *testing.T) {
	objs := splitObjects(t, renderChart(t, "--is-upgrade", "--namespace", "rbgs-system",
		"--set", "webhookCertAdoption=null"))

	require.Contains(t, objs, "Job/rbgs-webhook-cert-adopt",
		"an absent webhookCertAdoption must still render the adoption hook")
}
