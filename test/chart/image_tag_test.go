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

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// TestChartImageTagFallback unsets the image tags. The release script pushes the
// images with a leading v and strips it from appVersion, so the fallback has to
// add it back to name an image that exists.
func TestChartImageTagFallback(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(chartDir(t), "Chart.yaml"))
	require.NoError(t, err)
	var chart struct {
		AppVersion string `json:"appVersion"`
	}
	require.NoError(t, yaml.Unmarshal(data, &chart))
	require.Regexp(t, `^\d`, chart.AppVersion)

	manifest := renderChart(t, "--is-upgrade", "--set",
		"controller.image.tag=,crdUpgrade.image.tag=,podLabelMigration.enabled=true")
	objs := splitObjects(t, manifest)
	cutoffCheck := decodeJob(t, findObject(t, objs, "Job", "rbgs-cutoff-check-"))
	crdUpgrade := decodeJob(t, findObject(t, objs, "Job", "rbgs-crds-upgrade-"))

	const controller, upgrader = "rolebasedgroup/rbgs-controller", "rolebasedgroup/rbgs-upgrade-crd"
	for _, tc := range []struct {
		name       string
		repository string
		pod        corev1.PodSpec
	}{
		{"manager", controller, deploymentFrom(t, manifest, managerDeploymentName).Spec.Template.Spec},
		{"cutoff check", controller, cutoffCheck.Spec.Template.Spec},
		{"pod label migration", controller, jobFrom(t, manifest, "rbgs-pod-label-migration-1").Spec.Template.Spec},
		{"CRD upgrade", upgrader, crdUpgrade.Spec.Template.Spec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Len(t, tc.pod.Containers, 1)
			require.Equal(t, tc.repository+":v"+chart.AppVersion, tc.pod.Containers[0].Image)
		})
	}
}
