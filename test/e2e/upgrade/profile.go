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
	"fmt"
	"strings"

	"github.com/onsi/ginkgo/v2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/e2e/framework"
)

// releaseProfile is everything the suite needs to know about the release it is
// upgrading FROM. The hop is the same experiment for every supported release --
// install the old release, build a running world on it, upgrade, assert nothing
// moved -- but the releases differ in how they are installed, in what proves the
// upgrade landed, and in what the hop itself is expected to change.
type releaseProfile struct {
	// installValues are the helm --set arguments for the release's OWN values
	// layout. The chart moved every top-level value under controller.* between
	// v0.7.0 and v0.8.0 and has no values schema, so a path from the wrong
	// layout is accepted as an inert key and the chart's defaults silently
	// install instead of the pinned images.
	installValues []string

	// pullSecretPath is the release's OWN value path for image pull secrets
	// (without the [0].name element): v0.7.0 kept imagePullSecrets top-level
	// while v0.8.0 moved it under global. The upgrade already routes
	// RBGS_IMAGE_PULL_SECRET through the CURRENT chart's global path; the
	// from-install needs the release's own path so a cluster whose registry
	// needs authentication does not time out before the upgrade runs.
	pullSecretPath string

	// newBundleMarker is the evidence that the upgrade's CRD bundle really
	// landed: something the new bundle has that the release being upgraded from
	// cannot have. It must be absent right after installFromRelease -- its
	// absence there is also the proof that the fixtures were created against
	// the old schema -- and present once the upgrade ran. An image tag cannot
	// fake it, which is what makes it the marker.
	newBundleMarker bundleMarker

	// prunesRestartPolicyConfig reports whether the release's CRDs drop
	// restartPolicyConfig from a written RoleBasedGroup. It gates the phase-1
	// prune probe: v0.7.0's CRDs predate the field, v0.8.0's already carry it,
	// and no schema change between v0.8.0 and the version under test adds a
	// RoleBasedGroup field a prune probe could watch instead.
	prunesRestartPolicyConfig bool

	// rewrites records what the hop from this release is expected to change.
	// See recordedRewrites.
	rewrites recordedRewrites

	// normalizesStrategyTypeOnWrite is true when the from-release already ships the
	// mutating webhooks that map the v1alpha1 update strategy spellings to the current
	// enum values on write. The strategy fixtures are created through the API, so on
	// such a release they are stored already normalized: there is nothing for the
	// upgrade to heal, and the phase-1 and phase-3 assertions have to expect the
	// normalized values rather than the raw ones. v0.9.0 ships all three defaulters
	// (RoleBasedGroup, RoleBasedGroupSet and RoleInstanceSet); v0.7.0 and v0.8.0 ship
	// none.
	normalizesStrategyTypeOnWrite bool

	// acceptsNewDeprecatedWorkloadRoles reports whether the from-release's admission
	// webhook accepts a role CREATED with a deprecated workload type. v0.9.0 deprecates
	// those types and refuses new uses of them; its compatibility flag only grandfathers
	// roles that already existed, so it cannot be used to seed one on a v0.9.0 install.
	// A leg that refuses them is given a fixture set built only from RoleInstanceSet
	// roles. v0.7.0 and v0.8.0 predate the gate and accept every workload type.
	acceptsNewDeprecatedWorkloadRoles bool

	// exclusiveTopologyFromLabel is the generated selector key in the from-release.
	// Its replacement is allowed to roll only the isolated exclusive-topology fixture.
	exclusiveTopologyFromLabel string
}

// bundleMarker identifies one observable difference between the CRD bundle of the
// release being upgraded from and the bundle the upgrade applies.
type bundleMarker struct {
	// description names the marker in failure messages.
	description string
	// present reports whether the marker currently exists in the cluster. A
	// missing CRD means absent, never an error.
	present func(f *framework.Framework) (bool, error)
}

// fromProfile resolves the profile of the release being upgraded from. An unknown
// tag fails rather than guessing a profile: the values layout and the rewrites
// are release-specific, and a guessed one would either install the wrong images
// or tolerate and require the wrong changes, both vacuously.
func fromProfile() *releaseProfile {
	switch fromGitTag() {
	case "v0.7.0":
		return v070Profile()
	case "v0.8.0":
		return v080Profile()
	case "v0.9.0":
		return v090Profile()
	}
	ginkgo.Fail(fmt.Sprintf(
		"RBGS_FROM_GIT_TAG=%q is not a release this suite can upgrade from; known: %s",
		fromGitTag(), strings.Join(supportedFromTags, ", ")))
	return nil
}

// supportedFromTags lists the releases this suite can upgrade from. The profile switch's
// error message and the tests that keep the switches in step both read it, so a tag added to
// one cannot leave the others behind.
var supportedFromTags = []string{"v0.7.0", "v0.8.0", "v0.9.0"}

// v070Profile is the v0.7.0 -> current hop.
func v070Profile() *releaseProfile {
	rewrites := strategyHealRewrites()

	// KEP 260 flips the default of sharedServiceSelection: v0.7.0 treated an
	// unset field as All, and the current release resolves it to LeaderOnly for
	// RoleInstanceSet leader-worker roles. The controller then patches the
	// selector of the shared Service in place, which drops every worker pod IP
	// from its EndpointSlice without touching a pod.
	// keps/260-leaderonly-service/README.md:251 records this as the breaking
	// case for endpoints and tells affected workloads to set
	// sharedServiceSelection: All.
	//
	// This suite cannot say whether that is the right default, only that it is
	// what the upgrade does. The entry is the fixture's own Service, so a role
	// whose selector is narrowed anywhere else still fails. v0.8.0 already
	// resolves the unset field to LeaderOnly, so its profile records nothing
	// here.
	rewrites.leaderOnlyServices = map[string]bool{sharedServiceName(fxLwp, lwpRole): true}
	rewrites.discoveryConfigChildren = setChildDiscoveryConfigChildren()
	rewrites.discoveryConfigRBGs = setDirectDiscoveryConfigRBGs()

	return &releaseProfile{
		installValues: []string{
			// The v0.7.0 value paths, which are NOT the current ones: every
			// top-level key moved under controller.* afterwards.
			"--set", "image.repository=" + fromRepo(),
			"--set", "image.tag=" + fromTag(),
			"--set", "image.pullPolicy=IfNotPresent",
			"--set", "crdUpgrade.repository=" + fromCRDUpgradeRepo(),
			"--set", "crdUpgrade.tag=" + fromTag(),
			"--set", "crdUpgrade.imagePullPolicy=IfNotPresent",
			"--set", "portAllocator.enabled=true",
		},
		// v0.7.0 keeps imagePullSecrets top-level; both the manager and the
		// crd-upgrade Job template read it.
		pullSecretPath: "imagePullSecrets",
		newBundleMarker: bundleMarker{
			description: "CRD " + warmupCRDName,
			present: func(f *framework.Framework) (bool, error) {
				return crdExists(f, warmupCRDName)
			},
		},
		prunesRestartPolicyConfig:         true,
		normalizesStrategyTypeOnWrite:     false,
		acceptsNewDeprecatedWorkloadRoles: true,
		rewrites:                          rewrites,
		exclusiveTopologyFromLabel:        constants.GroupUniqueHashLabelKey,
	}
}

// v080Profile is the v0.8.0 -> current hop.
func v080Profile() *releaseProfile {
	rewrites := strategyHealRewrites()
	rewrites.discoveryConfigChildren = setChildDiscoveryConfigChildren()
	rewrites.discoveryConfigRBGs = setDirectDiscoveryConfigRBGs()

	return &releaseProfile{
		installValues: []string{
			// v0.8.0 already uses the current controller.* layout. The values
			// are still passed explicitly, because the chart defaults to the
			// images of its own release while the suite pins exact ones.
			"--set", "controller.image.repository=" + fromRepo(),
			"--set", "controller.image.tag=" + fromTag(),
			"--set", "controller.image.pullPolicy=IfNotPresent",
			"--set", "crdUpgrade.image.repository=" + fromCRDUpgradeRepo(),
			"--set", "crdUpgrade.image.tag=" + fromTag(),
			"--set", "crdUpgrade.image.pullPolicy=IfNotPresent",
			"--set", "controller.features.portAllocator.enabled=true",
		},
		pullSecretPath: "global.imagePullSecrets",
		// The warmup CRD already exists in v0.8.0, so it cannot mark this hop.
		// The strategy type enum on the RoleInstanceSet CRD is what the new
		// bundle adds: v0.8.0's CRDs accept any string there.
		newBundleMarker: bundleMarker{
			description: "the update strategy type enum on CRD " + risCRDName,
			present:     risStrategyEnumPresent,
		},
		prunesRestartPolicyConfig:         false,
		normalizesStrategyTypeOnWrite:     false,
		acceptsNewDeprecatedWorkloadRoles: true,
		rewrites:                          rewrites,
		exclusiveTopologyFromLabel:        constants.GroupUniqueHashLabelKey,
	}
}

// v090Profile is the v0.9.0 -> current hop.
//
// This is the production hop the v0.10.0 release is expected from: v0.9.0 is the last
// release whose chart still defaults controller.deprecatedWorkloadTypes.enabled to true,
// so its clusters are the population the frozen-deprecated-role contract covers, and it is
// the release doc/migration-v1alpha1-to-v1alpha2.md starts from.
func v090Profile() *releaseProfile {
	// Nothing is recorded, which is the point of this hop.
	//
	// v0.9.0 ships a defaulter for all three kinds that carry the update strategy type --
	// RoleBasedGroup, RoleBasedGroupSet and RoleInstanceSet -- and each maps the v1alpha1
	// spellings ("" and "Recreate") to the current enum values on write. A v0.9.0 cluster
	// therefore holds no stored legacy value for the upgrade to heal, so there is no spec
	// rewrite here: the fixtures are created already normalized, and normalizesStrategyTypeOnWrite
	// tells the phase-1 and phase-3 assertions to expect that. v0.9.0 also backfills the
	// engine-runtime label, generates the exclusive-topology selector from group-uid and
	// already renders the KEP-576 discovery ConfigMap the current way, so none of those are
	// rewrites either.
	//
	// The KEP-260 selector narrowing, the KEP-576 discovery ConfigMap rewrite and the
	// group-unique-hash -> group-uid rename all landed before v0.9.0, so a v0.9.0 cluster
	// upgrading to the version under test must see no rendering change at all.
	rewrites := recordedRewrites{}

	return &releaseProfile{
		installValues: []string{
			// v0.9.0 uses the same controller.* layout as v0.8.0. The values are still
			// passed explicitly, because the chart defaults to the images of its own
			// release while the suite pins exact ones.
			"--set", "controller.image.repository=" + fromRepo(),
			"--set", "controller.image.tag=" + fromTag(),
			"--set", "controller.image.pullPolicy=IfNotPresent",
			"--set", "crdUpgrade.image.repository=" + fromCRDUpgradeRepo(),
			"--set", "crdUpgrade.image.tag=" + fromTag(),
			"--set", "crdUpgrade.image.pullPolicy=IfNotPresent",
			"--set", "controller.features.portAllocator.enabled=true",
		},
		pullSecretPath: "global.imagePullSecrets",
		// v0.9.0's bundle already carries the warmup CRD and the RoleInstanceSet strategy
		// enum, so neither marks this hop. The DEGRADED printer column is what the version
		// under test adds to the RoleBasedGroup CRD, and no v0.9.0 CRD has it.
		newBundleMarker: bundleMarker{
			description: "the DEGRADED printer column on CRD " + rbgCRDName,
			present:     degradedColumnPresent,
		},
		// v0.9.0's CRDs already carry restartPolicyConfig, so there is nothing for the
		// phase-1 prune probe to watch disappear.
		prunesRestartPolicyConfig:     false,
		normalizesStrategyTypeOnWrite: true,
		// v0.9.0's webhook refuses a role created with a deprecated workload type even
		// with controller.deprecatedWorkloadTypes.enabled=true: the flag keeps accepting
		// roles that already used the type before the upgrade, it does not accept a new
		// use. Its fixtures are therefore built only from RoleInstanceSet roles, and the
		// deprecated-type coverage stays on the v0.7.0 and v0.8.0 legs, where the type is
		// still accepted on creation.
		acceptsNewDeprecatedWorkloadRoles: false,
		rewrites:                          rewrites,
		// v0.9.0 already generates the exclusive-topology selector from group-uid.
		exclusiveTopologyFromLabel: constants.GroupUIDLabelKey,
	}
}

// strategyHealRewrites is what every supported hop has in common: neither v0.7.0
// nor v0.8.0 normalized the legacy update strategy spellings, so both store them
// verbatim and the upgraded controller heals them the same way.
//
// RoleInstanceSet and RoleInstance generations were both 1 while the reconciler
// rewrote the stored restartPolicy string into restartPolicyConfig. That rewrite
// moved the RoleInstanceSet revision hash and rolled every role on upgrade, and
// the RoleInstance bump was its consequence: only the resulting in-place update
// reached the code that adds the RoleInstanceInPlaceUpdateReady gate. With the
// reconciler no longer touching the template, both kinds are left alone
// entirely, so neither belongs here.
func strategyHealRewrites() recordedRewrites {
	return recordedRewrites{
		// Both supported from-releases store engineRuntimes without the reserved
		// has-engine-runtimes label. The upgraded controller backfills that label on
		// exactly these referencing objects and must not move anything else.
		engineRuntimeLabelPins: map[string]bool{
			fxScaling:          true,
			fxEngineRuntimeSet: true,
		},
		specRewrites: map[string]func(map[string]any) error{
			// The legacy-strategy fixture stores the v1alpha1 spelling "Recreate"
			// of the update strategy type, which the old release copied verbatim
			// into the RoleInstanceSet. The new RoleInstanceSet CRD enum rejects
			// that value, so the mutating webhook heals it to "RecreatePod" on
			// the first write the upgraded controller sends. The heal is a
			// one-off -- the next apply is a no-op.
			"RoleInstanceSet/" + legacyStrategyRISName(): healStoredStrategyType,
			// The legacy-set fixture's child owns its own RoleInstanceSet, which
			// the old release also wrote with the legacy spelling copied verbatim
			// from the template, so it is healed on the upgraded controller's
			// first reconcile too.
			"RoleInstanceSet/" + legacySetChildRISName(): healStoredStrategyType,
			// The same heal reaches the child RoleBasedGroup itself: the RBGS
			// controller re-applies the child from its groupTemplate with the
			// strategy type normalized, so the stored child spec changes on its
			// first reconcile. A top-level RoleBasedGroup has no writer above it,
			// so up-legacy keeps the legacy spelling -- only the child is
			// re-applied.
			"RoleBasedGroup/" + legacySetChildName(): healRoleStrategyTypes,
		},

		// Healing the child's stored spec moved the RBG-layer revision hash, so
		// the controller stamps one new revision for it. The hash moves but no
		// pod does: the RoleInstanceSet layer is repaired in place and its
		// revision is stable, which the RoleInstanceSet entries above assert
		// through content. No revision may be removed, and any count other than
		// one is still reported with its content diff.
		revisionAdds: map[string]int{
			legacySetChildName(): 1,
		},
	}
}

// setChildDiscoveryConfigChildren records the RoleBasedGroupSet children whose
// discovery ConfigMap the upgrade must resume maintaining (#603). KEP-576 removed
// the mode selector, so the observable contract is the ConfigMap itself rather than
// an annotation rewrite.
func setChildDiscoveryConfigChildren() map[string]bool {
	return map[string]bool{
		setChildName(fxSet):         true,
		legacySetChildName():        true,
		setChildName(fxV1alpha1Set): true,
	}
}

// setDirectDiscoveryConfigRBGs records the direct legacy RBGs whose ConfigMap
// must be created by the upgraded controller. The suite runs once for every
// supported from-release, so both hops exercise the same one-hop rewrite.
func setDirectDiscoveryConfigRBGs() map[string]bool {
	return map[string]bool{fxLegacyDiscovery: true}
}

// risStrategyEnumPresent reports whether the RoleInstanceSet CRD constrains
// spec.updateStrategy.type to the v1alpha2 enum. The enum is what the version
// under test adds to that CRD, so its presence marks the new CRD bundle.
func risStrategyEnumPresent(f *framework.Framework) (bool, error) {
	crd := newCRDObject()
	exists, err := crdExists(f, risCRDName)
	if err != nil || !exists {
		return false, err
	}
	if err := f.Client.Get(f.Ctx, clientObjectKey(risCRDName), crd); err != nil {
		return false, err
	}

	versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil || !found {
		return false, err
	}
	for _, item := range versions {
		version, _ := item.(map[string]interface{})
		enum, found, err := unstructured.NestedSlice(
			version, "schema", "openAPIV3Schema", "properties", "spec", "properties",
			"updateStrategy", "properties", "type", "enum")
		if err != nil {
			return false, err
		}
		if !found {
			continue
		}
		for _, value := range enum {
			if value == string(workloadsv1alpha2.RecreatePodUpdateStrategyType) {
				return true, nil
			}
		}
	}
	return false, nil
}

// degradedColumnPresent reports whether the RoleBasedGroup CRD prints the DEGRADED
// column. The column is what the version under test adds to that CRD, and no v0.9.0 CRD
// has it, so its presence marks the new CRD bundle.
func degradedColumnPresent(f *framework.Framework) (bool, error) {
	crd := newCRDObject()
	exists, err := crdExists(f, rbgCRDName)
	if err != nil || !exists {
		return false, err
	}
	if err := f.Client.Get(f.Ctx, clientObjectKey(rbgCRDName), crd); err != nil {
		return false, err
	}

	versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil || !found {
		return false, err
	}
	for _, item := range versions {
		version, _ := item.(map[string]interface{})
		columns, found, err := unstructured.NestedSlice(version, "additionalPrinterColumns")
		if err != nil {
			return false, err
		}
		if !found {
			continue
		}
		for _, column := range columns {
			printerColumn, _ := column.(map[string]interface{})
			if printerColumn["name"] == "DEGRADED" {
				return true, nil
			}
		}
	}
	return false, nil
}
