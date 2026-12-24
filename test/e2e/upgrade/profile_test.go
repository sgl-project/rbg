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
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/rbgs/api/workloads/constants"
)

func TestSharedServiceUpgradeRecording(t *testing.T) {
	before := map[string]RBGSnapshot{}
	for _, rbg := range buildFixtures("ns") {
		data, err := json.Marshal(rbg.Spec)
		require.NoError(t, err)
		snap := RBGSnapshot{Kind: kindRBG, Owners: map[string]ownerFacts{}}
		require.NoError(t, json.Unmarshal(data, &snap.Spec))
		for i := range rbg.Spec.Roles {
			snap.Owners["RoleInstanceSet/"+rbg.GetWorkloadName(&rbg.Spec.Roles[i])] = ownerFacts{}
		}
		before[rbg.Name] = snap
	}

	for _, profile := range []*releaseProfile{v070Profile(), v080Profile()} {
		rec := profile.rewrites
		require.NoError(t, rec.recordSharedServiceSpecs("ns", before))
		key := "RoleInstanceSet/" + legacyStrategyRISName()
		old := map[string]any{"updateStrategy": map[string]any{"type": "Recreate"}}
		want := map[string]any{
			"updateStrategy": map[string]any{"type": "RecreatePod"},
			"sharedHeadlessService": map[string]any{
				"name":     sharedServiceName(fxLegacyStrategy, legacyStrategyRole),
				"selector": map[string]any{constants.GroupNameLabelKey: fxLegacyStrategy, constants.RoleNameLabelKey: legacyStrategyRole},
			},
		}
		healed := map[string]any{"updateStrategy": want["updateStrategy"]}
		delegated := map[string]any{"updateStrategy": old["updateStrategy"], "sharedHeadlessService": want["sharedHeadlessService"]}
		require.Empty(t, compareWithExpected(fxLegacyStrategy, key, old, want, rec.specRewrites))
		require.NotEmpty(t, compareWithExpected(fxLegacyStrategy, key, old, healed, rec.specRewrites))
		require.NotEmpty(t, compareWithExpected(fxLegacyStrategy, key, old, delegated, rec.specRewrites))
		require.NotEmpty(t, compareWithExpected(fxLegacyStrategy, key, delegated, want, rec.specRewrites))
		require.Empty(t, compareWithExpected(fxLegacyStrategy, key, want, want, nil))
		drift := runtime.DeepCopyJSON(want)
		drift["sharedHeadlessService"].(map[string]any)["selector"].(map[string]any)[constants.ComponentNameLabelKey] = "leader"
		require.NotEmpty(t, compareWithExpected(fxLegacyStrategy, key, old, drift, rec.specRewrites))
		require.NotEmpty(t, compareWithExpected(fxLegacyStrategy, key, want, drift, nil))
	}
}

func TestExpectedSharedServiceAnnotations(t *testing.T) {
	rbg := buildStandaloneFixture("ns")
	role := &rbg.Spec.Roles[0]
	role.Annotations[constants.RoleSizeAnnotationKey] = "override"
	role.Annotations[constants.ExcludedOrdinalsAnnotationKey] = "1"
	require.Equal(t, []string{"upgrade-e2e/kept"}, expectedSharedServiceSpec(rbg, role).AnnotationKeys)
	require.Nil(t, expectedSharedServiceSpec(rbg, role).Annotations)
	delete(role.Annotations, "upgrade-e2e/kept")
	require.Nil(t, expectedSharedServiceSpec(rbg, role).AnnotationKeys)
}
