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

// TestFromProfileResolvesEverySupportedRelease checks that every release in the profile table
// resolves through both selectors to the same answer: fromProfile returns a profile and fromTag
// returns that release's pinned image tag. A release the table knows but fromTag does not would
// install the default release's images, which is the failure mode fromTag's own comment warns
// about. The table and supportedFromTags cannot disagree, since the list is derived from it;
// what this test guards is the image-tag side, which is still written by hand.
func TestFromProfileResolvesEverySupportedRelease(t *testing.T) {
	imageTags := map[string]string{
		"v0.7.0": "v0.7.0-888ade7",
		"v0.8.0": "v0.8.0-16705159",
		"v0.9.0": "v0.9.0-f19ec8a4",
	}
	require.Len(t, imageTags, len(supportedFromTags),
		"every supported from-tag needs a pinned image tag here")
	for _, gitTag := range supportedFromTags {
		imageTag, pinned := imageTags[gitTag]
		require.True(t, pinned, "%s is supported but has no pinned image tag", gitTag)
		t.Setenv("RBGS_FROM_GIT_TAG", gitTag)
		t.Setenv("RBGS_FROM_TAG", "")
		require.NotNil(t, fromProfile(), "no profile for %s", gitTag)
		require.Equal(t, imageTag, fromTag(), "image tag for %s", gitTag)
	}
}

// TestV090ProfileRecordsOnlyScalingAdapterLabelBackfill pins what the v0.9.0 hop records.
// v0.9.0 ships the mutating webhooks that normalize every legacy update strategy spelling,
// backfills the engine-runtime label and generates the exclusive-topology selector from
// group-uid, so there is no stored legacy value and no label for the upgrade to heal, and
// the KEP-260, KEP-576 and group-unique-hash rewrites all landed before it. What is left is
// the set children phase 3 observes and the has-scaling-adapter label the upgraded
// controller backfills, because v0.9.0 never sets that label.
func TestV090ProfileRecordsOnlyScalingAdapterLabelBackfill(t *testing.T) {
	t.Setenv("RBGS_FROM_GIT_TAG", "v0.9.0")
	t.Setenv("RBGS_FROM_TAG", "")

	// Resolved through the selector rather than the constructor, so the assertions below describe
	// the profile a v0.9.0 hop actually uses.
	profile := fromProfile()
	require.NotNil(t, profile)
	require.Empty(t, profile.rewrites.specRewrites,
		"v0.9.0's defaulters normalize the strategy type on write, so nothing is healed on upgrade")
	require.Empty(t, profile.rewrites.engineRuntimeLabelPins,
		"v0.9.0 already backfills the has-engine-runtimes label")
	require.Empty(t, profile.rewrites.revisionAdds,
		"nothing on this hop may add a revision")
	require.Empty(t, profile.rewrites.leaderOnlyServices,
		"KEP-260 landed before v0.9.0")
	require.Equal(t,
		map[string]bool{setChildName(fxSet): true, legacySetChildName(): true},
		profile.rewrites.discoveryConfigChildren,
		"this field is the observation list phase 3 iterates, and the legacy set fixture exists on this leg too")
	require.Equal(t, map[string]bool{fxScaling: true}, profile.rewrites.scalingAdapterLabelPins,
		"v0.9.0 does not set the has-scaling-adapter label, so the upgraded controller backfills it")

	require.True(t, profile.normalizesStrategyTypeOnWrite,
		"v0.9.0 stores the normalized strategy type, so the fixtures are created already normalized")
	require.False(t, profile.prunesRestartPolicyConfig,
		"v0.9.0's CRDs already carry restartPolicyConfig")
	require.Equal(t, "global.imagePullSecrets", profile.pullSecretPath)
	require.Equal(t, constants.GroupUIDLabelKey, profile.exclusiveTopologyFromLabel)
	require.Contains(t, profile.installValues, "controller.image.tag=v0.9.0-f19ec8a4")
	require.Contains(t, profile.installValues, "controller.features.portAllocator.enabled=true")
	require.Contains(t, profile.installValues, "controller.replicaCount=1",
		"the chart's two replicas leave the webhook Service routing to a pod that is not listening yet")
	require.Contains(t, profile.newBundleMarker.description, "DEGRADED")
}
