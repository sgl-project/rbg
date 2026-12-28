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
	"maps"
	"os"
	"slices"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/test/e2e/framework"
)

// releaseProfile is everything the suite needs to know about the release it is
// upgrading FROM. The hop is the same experiment for every supported release --
// install the old release, build a running world of v1alpha2 RoleInstanceSet
// objects, upgrade, assert nothing moved -- but the releases differ in how they
// are installed, in what proves the upgrade landed, and in what the hop itself is
// expected to change.
type releaseProfile struct {
	// installValues are the Helm --set arguments for the release's OWN values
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

	// warmupNodeNameHop reports whether the release has the Warmup API and
	// stores unvalidated nodeNames strings that become InvalidWarmupSpec on
	// upgrade (see warmup_node_name.go). v0.7.0 has no Warmup API.
	warmupNodeNameHop bool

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
	}
	ginkgo.Fail(fmt.Sprintf(
		"RBGS_FROM_GIT_TAG=%q is not a release this suite can upgrade from; known: v0.7.0, v0.8.0",
		fromGitTag()))
	return nil
}

// Published chart images may predate sharedHeadlessService. Source builds must install
// the new schema, even if the apiserver would silently prune a missing field.
func targetHasSharedServiceSpec(f *framework.Framework) bool {
	crd := &apiextv1.CustomResourceDefinition{}
	gomega.Expect(f.Client.Get(f.Ctx, clientObjectKey(risCRDName), crd)).To(gomega.Succeed())
	for _, version := range crd.Spec.Versions {
		if version.Name != workloadsv1alpha2.GroupVersion.Version {
			continue
		}
		gomega.Expect(version.Schema).NotTo(gomega.BeNil())
		gomega.Expect(version.Schema.OpenAPIV3Schema).NotTo(gomega.BeNil())
		_, found := version.Schema.OpenAPIV3Schema.Properties["spec"].Properties["sharedHeadlessService"]
		if os.Getenv("RBGS_TO_TAG") != "" {
			gomega.Expect(found).To(gomega.BeTrue(), "source CRD bundle lacks RoleInstanceSet.spec.sharedHeadlessService")
		}
		return found
	}
	ginkgo.Fail("RoleInstanceSet CRD lacks v1alpha2")
	return false
}

func expectedSharedServiceSpec(rbg *workloadsv1alpha2.RoleBasedGroup, role *workloadsv1alpha2.RoleSpec) *workloadsv1alpha2.SharedHeadlessServiceSpec {
	selector := map[string]string{constants.GroupNameLabelKey: rbg.Name, constants.RoleNameLabelKey: role.Name}
	if role.GetSharedServiceSelection() == workloadsv1alpha2.SharedServiceSelectionLeaderOnly {
		selector[constants.ComponentNameLabelKey] = string(constants.LeaderComponentType)
	}
	annotations := rbg.GetCommonAnnotationsFromRole(role)
	delete(annotations, constants.RoleSizeAnnotationKey)
	return &workloadsv1alpha2.SharedHeadlessServiceSpec{
		Name:           rbg.GetServiceName(role),
		Selector:       selector,
		AnnotationKeys: slices.Sorted(maps.Keys(annotations)),
	}
}

// Both supported upgrades add the Service spec to existing RoleInstanceSets.
// Two sets also need the legacy strategy repair.
func (rec recordedRewrites) recordSharedServiceSpecs(namespace string, before map[string]RBGSnapshot) error {
	for name, snap := range before {
		if snap.Kind != kindRBG {
			continue
		}
		rbg := &workloadsv1alpha2.RoleBasedGroup{}
		rbg.Namespace, rbg.Name = namespace, name
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(snap.Spec, &rbg.Spec); err != nil {
			return fmt.Errorf("reading pre-upgrade roles of %s: %w", name, err)
		}
		for i := range rbg.Spec.Roles {
			role := &rbg.Spec.Roles[i]
			key := "RoleInstanceSet/" + rbg.GetWorkloadName(role)
			if _, exists := snap.Owners[key]; !exists {
				return fmt.Errorf("missing pre-upgrade %s", key)
			}
			want, err := runtime.DefaultUnstructuredConverter.ToUnstructured(expectedSharedServiceSpec(rbg, role))
			if err != nil {
				return err
			}
			previous := rec.specRewrites[key]
			rec.specRewrites[key] = func(spec map[string]any) error {
				if _, found := spec["sharedHeadlessService"]; found {
					return fmt.Errorf("sharedHeadlessService already present before upgrade")
				}
				spec["sharedHeadlessService"] = want
				if previous != nil {
					return previous(spec)
				}
				return nil
			}
		}
	}
	return nil
}

// Both releases store legacy strategy values. Only the named objects below
// may change when the upgraded controller reconciles them.
func strategyHealRewrites() recordedRewrites {
	return recordedRewrites{
		discoveryConfigChildren: map[string]bool{setChildName(fxSet): true, legacySetChildName(): true},
		// Both supported from-releases store engineRuntimes without the reserved
		// has-engine-runtimes label. The upgraded controller backfills that label on
		// exactly these referencing objects and must not move anything else.
		engineRuntimeLabelPins: map[string]bool{
			fxScaling:          true,
			fxEngineRuntimeSet: true,
		},
		scalingAdapterLabelPins: map[string]bool{fxScaling: true},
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

func v070Profile() *releaseProfile {
	// KEP 260 flips the default of sharedServiceSelection: v0.7.0 treated an
	// unset field as All, and the current release resolves it to LeaderOnly for
	// RoleInstanceSet leader-worker roles. The controller then patches the
	// selector of the shared Service in place, which drops every worker pod IP
	// from its EndpointSlice without touching a pod.
	// keps/260-leaderonly-service/README.md:251 records this as the breaking
	// case for endpoints and tells affected workloads to set
	// sharedServiceSelection: All.
	//
	// Both leader-worker fixtures leave the field unset, so both shared Services
	// are narrowed. The entries are the fixtures' own Services, so a role whose
	// selector is narrowed anywhere else still fails. v0.8.0 already resolves the
	// unset field to LeaderOnly, so its profile records nothing here.
	rewrites := strategyHealRewrites()
	rewrites.leaderOnlyServices = map[string]bool{
		sharedServiceName(fxLws, lwsRole): true,
		sharedServiceName(fxLwp, lwpRole): true,
	}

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
		prunesRestartPolicyConfig:  true,
		rewrites:                   rewrites,
		exclusiveTopologyFromLabel: constants.GroupUniqueHashLabelKey,
	}
}

// v080Profile is the v0.8.0 -> current hop.
func v080Profile() *releaseProfile {
	rewrites := strategyHealRewrites()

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
			// v0.8.0 defaults to two manager replicas without a readiness probe on
			// the webhook port, so the Service routes to both pods while one of them
			// is still not listening: the serving probe passes, and a later create
			// that kube-proxy routes to the other pod gets connection refused. One
			// replica makes the Service's endpoints all-or-nothing, which is what
			// the probe below actually waits for.
			"--set", "controller.replicaCount=1",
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
		prunesRestartPolicyConfig:  false,
		warmupNodeNameHop:          true,
		rewrites:                   rewrites,
		exclusiveTopologyFromLabel: constants.GroupUniqueHashLabelKey,
	}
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
