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
)

func TestGangSchedulingName(t *testing.T) {
	const plugins = "--scheduler-name=scheduler-plugins"
	const volcano = "--scheduler-name=volcano"
	for _, tc := range []struct {
		name   string
		values string
		want   []string
	}{
		{"default", "{}", []string{plugins}},
		{"volcano", `{"name":"volcano"}`, []string{volcano}},
		{"custom profile", `{"name":"custom"}`, []string{plugins, "--scheduler-profile-name=custom"}},
		{"literal profile", `{"name":"scheduler-plugins"}`, []string{plugins, "--scheduler-profile-name=scheduler-plugins"}},
		{"legacy default", `{"schedulerName":"scheduler-plugins","schedulerProfileName":""}`, []string{plugins}},
		{"legacy volcano", `{"schedulerName":"volcano"}`, []string{volcano}},
		{"legacy profile", `{"schedulerProfileName":"custom"}`, []string{plugins, "--scheduler-profile-name=custom"}},
		{"override inherited backend", `{"schedulerName":"volcano","name":"custom"}`, []string{plugins, "--scheduler-profile-name=custom"}},
		{"clear inherited profile", `{"schedulerProfileName":"old","name":""}`, []string{plugins}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := renderChart(t, "--is-upgrade", "--set-json", "controller.features.gangScheduling="+tc.values)
			deploy := deploymentFrom(t, manifest, managerDeploymentName)
			var got []string
			for _, arg := range deploy.Spec.Template.Spec.Containers[0].Args {
				if strings.HasPrefix(arg, "--scheduler-") {
					got = append(got, arg)
				}
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// TestRenderChartIgnoresHelmWarnings puts a helm wrapper first on PATH that prints
// the warning helm 3 writes to stderr for a group-readable kubeconfig, then runs the
// real helm. renderChart must still return a manifest stream that parses.
func TestRenderChartIgnoresHelmWarnings(t *testing.T) {
	requireHelm(t)
	helm, err := exec.LookPath("helm")
	require.NoError(t, err)

	dir := t.TempDir()
	quotedHelm := "'" + strings.ReplaceAll(helm, "'", "'\\''") + "'"
	wrapper := "#!/bin/sh\n" +
		"echo 'WARNING: Kubernetes configuration file is group-readable. This is insecure. Location: /tmp/kubeconfig' >&2\n" +
		"exec " + quotedHelm + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "helm"), []byte(wrapper), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	objs := splitObjects(t, renderChart(t))
	require.Contains(t, objs, "Deployment/"+managerDeploymentName)
}
