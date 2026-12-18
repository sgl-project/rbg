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

// TestV090ProfileRecordsNoRewrites pins that the v0.9.0 hop expects nothing to change.
// v0.9.0 ships the mutating webhooks that normalize every legacy update strategy spelling,
// backfills the engine-runtime label and generates the exclusive-topology selector from
// group-uid, so there is no stored legacy value and no label for the upgrade to heal. The
// KEP-260, KEP-576 and group-unique-hash rewrites all landed before it.
func TestV090ProfileRecordsNoRewrites(t *testing.T) {
	t.Setenv("RBGS_FROM_GIT_TAG", "v0.9.0")
	t.Setenv("RBGS_FROM_TAG", "")

	profile := v090Profile()
	require.Empty(t, profile.rewrites.specRewrites,
		"v0.9.0's defaulters normalize the strategy type on write, so nothing is healed on upgrade")
	require.Empty(t, profile.rewrites.engineRuntimeLabelPins,
		"v0.9.0 already backfills the has-engine-runtimes label")
	require.Empty(t, profile.rewrites.revisionAdds,
		"nothing on this hop may add a revision")
	require.Empty(t, profile.rewrites.leaderOnlyServices,
		"KEP-260 landed before v0.9.0")
	require.Empty(t, profile.rewrites.discoveryConfigChildren)
	require.Empty(t, profile.rewrites.discoveryConfigRBGs)

	require.True(t, profile.normalizesStrategyTypeOnWrite,
		"v0.9.0 stores the normalized strategy type, so the fixtures are created already normalized")
	require.False(t, profile.prunesRestartPolicyConfig,
		"v0.9.0's CRDs already carry restartPolicyConfig")
	require.Equal(t, "global.imagePullSecrets", profile.pullSecretPath)
	require.Equal(t, constants.GroupUIDLabelKey, profile.exclusiveTopologyFromLabel)
	require.Contains(t, profile.installValues, "controller.image.tag=v0.9.0-f19ec8a4")
	require.Contains(t, profile.installValues, "controller.features.portAllocator.enabled=true")
	require.Contains(t, profile.newBundleMarker.description, "DEGRADED")
}

// TestV090FixturesUseOnlyRoleInstanceSet pins the invariant the v0.9.0 leg depends on:
// that release's webhook refuses a role created with a deprecated workload type, even
// with controller.deprecatedWorkloadTypes.enabled=true, because the flag only
// grandfathers roles that already existed. A fixture that selects a deprecated type
// therefore cannot be created on a v0.9.0 install at all, and phase 1 fails on the
// first one with "workload type is deprecated; new uses are not accepted".
//
// The other two legs keep the deprecated-type fixtures: their releases predate the gate,
// which is the coverage this suite exists to keep.
func TestV090FixturesUseOnlyRoleInstanceSet(t *testing.T) {
	t.Setenv("RBGS_FROM_GIT_TAG", "v0.9.0")
	t.Setenv("RBGS_FROM_TAG", "")

	const roleInstanceSet = "workloads.x-k8s.io/v1alpha2/RoleInstanceSet"

	profile := v090Profile()
	require.False(t, profile.acceptsNewDeprecatedWorkloadRoles,
		"v0.9.0 refuses a role created with a deprecated workload type")

	fixtures := buildFixtures("upgrade-e2e", profile)
	for _, rbg := range fixtures {
		for i := range rbg.Spec.Roles {
			workload := rbg.Spec.Roles[i].Annotations[constants.RoleWorkloadTypeAnnotationKey]
			require.Contains(t, []string{"", roleInstanceSet}, workload,
				"%s/%s would be refused on a v0.9.0 install", rbg.Name, rbg.Spec.Roles[i].Name)
		}
	}
	// The deprecated-type fixtures must be gone, not merely relabelled: a RoleInstanceSet
	// fixture under the Deployment fixture's name would keep passing this test while
	// silently dropping the coverage its name promises.
	for _, name := range []string{fxDeploy, fxSts, fxLws} {
		for _, rbg := range fixtures {
			require.NotEqual(t, name, rbg.Name, "%s is a deprecated-type fixture and cannot exist on this leg", name)
		}
	}

	// The v1alpha1 fixtures go through the conversion webhook, which carries the same
	// admission gate, so their roles must not select a deprecated type either.
	v1alpha1Roles := append(
		buildV1alpha1Fixture("upgrade-e2e", profile).Spec.Roles,
		buildV1alpha1SetFixture("upgrade-e2e", profile).Spec.Template.Roles...,
	)
	require.NotEmpty(t, v1alpha1Roles)
	for _, role := range v1alpha1Roles {
		require.Equal(t, "RoleInstanceSet", role.Workload.Kind,
			"v1alpha1 role %s would be refused on a v0.9.0 install", role.Name)
	}
}

// TestEarlierFixturesKeepDeprecatedWorkloads is the other half of the switch: the
// v0.7.0 and v0.8.0 legs must still create the deprecated-type fixtures, because that is
// where "a role the old release created keeps working across the upgrade" is observed.
func TestEarlierFixturesKeepDeprecatedWorkloads(t *testing.T) {
	for _, tc := range []struct {
		gitTag  string
		profile func() *releaseProfile
	}{
		{"v0.7.0", v070Profile},
		{"v0.8.0", v080Profile},
	} {
		t.Run(tc.gitTag, func(t *testing.T) {
			t.Setenv("RBGS_FROM_GIT_TAG", tc.gitTag)
			t.Setenv("RBGS_FROM_TAG", "")

			profile := tc.profile()
			require.True(t, profile.acceptsNewDeprecatedWorkloadRoles,
				"%s predates the admission gate", tc.gitTag)

			names := make(map[string]bool)
			for _, rbg := range buildFixtures("upgrade-e2e", profile) {
				names[rbg.Name] = true
			}
			for _, name := range []string{fxDeploy, fxSts, fxLws} {
				require.True(t, names[name], "%s is missing from the %s fixture set", name, tc.gitTag)
			}

			roles := buildV1alpha1Fixture("upgrade-e2e", profile).Spec.Roles
			require.Len(t, roles, 2)
			require.Equal(t, "StatefulSet", roles[0].Workload.Kind)
			require.Equal(t, "LeaderWorkerSet", roles[1].Workload.Kind)
		})
	}
}
