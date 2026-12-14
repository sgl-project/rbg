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

package upgrade

import (
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// TestFromProfileResolvesEverySupportedRelease keeps the profile switch, the image-tag
// switch and the supported-source documentation in step. A tag the switch knows but
// fromTag does not would install the default release's images, which is the failure mode
// fromTag's own comment warns about.
func TestFromProfileResolvesEverySupportedRelease(t *testing.T) {
	imageTags := map[string]string{
		"v0.7.0": "v0.7.0-888ade7",
		"v0.8.0": "v0.8.0-16705159",
		"v0.9.0": "v0.9.0-f19ec8a4",
	}
	for gitTag, imageTag := range imageTags {
		t.Setenv("RBGS_FROM_GIT_TAG", gitTag)
		t.Setenv("RBGS_FROM_TAG", "")
		require.NotNil(t, fromProfile(), "no profile for %s", gitTag)
		require.Equal(t, imageTag, fromTag(), "image tag for %s", gitTag)
	}
}

// TestV090ProfileRecordsOnlyTheRISStrategyHeal pins what the v0.9.0 hop expects to change.
// v0.9.0 already backfills the engine-runtime label and heals a set child's legacy strategy
// type, so the only rewrite left is the RoleInstanceSet written for a directly stored
// RoleBasedGroup, and no revision may be added.
func TestV090ProfileRecordsOnlyTheRISStrategyHeal(t *testing.T) {
	t.Setenv("RBGS_FROM_GIT_TAG", "v0.9.0")
	t.Setenv("RBGS_FROM_TAG", "")

	profile := v090Profile()
	require.Empty(t, profile.rewrites.engineRuntimeLabelPins,
		"v0.9.0 already backfills the has-engine-runtimes label")
	require.Empty(t, profile.rewrites.revisionAdds,
		"nothing on this hop may add a revision")
	require.Empty(t, profile.rewrites.leaderOnlyServices,
		"KEP-260 landed before v0.9.0")
	require.Empty(t, profile.rewrites.discoveryConfigChildren)
	require.Empty(t, profile.rewrites.discoveryConfigRBGs)
	require.Len(t, profile.rewrites.specRewrites, 1,
		"the only recorded spec rewrite is the RoleInstanceSet the upgraded webhook heals")
	require.Contains(t, profile.rewrites.specRewrites,
		"RoleInstanceSet/"+legacyStrategyRISName())

	require.False(t, profile.prunesRestartPolicyConfig,
		"v0.9.0's CRDs already carry restartPolicyConfig")
	require.Equal(t, "global.imagePullSecrets", profile.pullSecretPath)
	require.Equal(t, constants.GroupUIDLabelKey, profile.exclusiveTopologyFromLabel)
	require.Contains(t, profile.installValues, "controller.image.tag=v0.9.0-f19ec8a4")
	require.Contains(t, profile.installValues, "controller.features.portAllocator.enabled=true")
	require.Contains(t, profile.newBundleMarker.description, "DEGRADED")
}
