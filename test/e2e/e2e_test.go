/*
Copyright 2025 The RBG Authors.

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

package e2e

import (
	"testing"

	testcasev1alpha1 "sigs.k8s.io/rbgs/test/e2e/testcase/v1alpha1"
	testcasev1alpha2 "sigs.k8s.io/rbgs/test/e2e/testcase/v1alpha2"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"sigs.k8s.io/rbgs/test/e2e/framework"
)

func TestE2E(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)

	// A non-nil framework must be available while the spec tree is constructed.
	// The Kubernetes clients are connected lazily in BeforeSuite so Ginkgo dry
	// runs can compute label-filter coverage without a cluster.
	f := framework.NewLazyFramework(true)
	ginkgo.BeforeSuite(
		func() {
			f.BeforeAll()
		},
	)

	ginkgo.AfterSuite(
		func() {
			f.AfterAll()
		},
	)

	ginkgo.AfterEach(
		func() {
			f.AfterEach()
		},
	)

	// Historical v1alpha1 tests are excluded by the default label filter because
	// v0.10.0 no longer serves that endpoint. They remain useful only when running
	// against an older release that still serves v1alpha1.
	ginkgo.Describe(
		"[v1alpha1] Run role based controller e2e tests",
		ginkgo.Label("v1alpha1", "compat"),
		func() {
			testcasev1alpha1.RunRbgControllerTestCases(f)
			testcasev1alpha1.RunControllerRevisionTestCases(f)
			testcasev1alpha1.RunRbgScalingAdapterControllerTestCases(f)
			testcasev1alpha1.RunStandaloneRoleInstanceSetTestCases(f)
			testcasev1alpha1.RunStandaloneRoleInstanceSetDefaultTestCases(f)
			testcasev1alpha1.RunLeaderWorkerRoleInstanceSetTestCases(f)
			testcasev1alpha1.RunRbgSetControllerTestCases(f)
			testcasev1alpha1.RunRoleTemplateTestCases(f)
		},
	)

	ginkgo.Describe(
		"[v1alpha2] Run role based controller e2e tests", func() {
			testcasev1alpha2.RunRbgControllerTestCases(f)
			testcasev1alpha2.RunSharedServiceSelectionTestCases(f)
			testcasev1alpha2.RunControllerRevisionTestCases(f)
			testcasev1alpha2.RunRbgScalingAdapterControllerTestCases(f)
			testcasev1alpha2.RunStandaloneRoleInstanceSetTestCases(f)
			testcasev1alpha2.RunStandaloneRoleInstanceSetStatefulTestCases(f)
			testcasev1alpha2.RunLeaderWorkerRoleInstanceSetTestCases(f)
			testcasev1alpha2.RunRoleInstanceSetWorkloadTestCases(f)
			testcasev1alpha2.RunRbgSetControllerTestCases(f)
			testcasev1alpha2.RunRoleTemplateTestCases(f)
			testcasev1alpha2.RunPortAllocatorTestCases(f)
			testcasev1alpha2.RunInactivePodTestCases(f)
			testcasev1alpha2.RunComponentOrderingTestCases(f)
			testcasev1alpha2.RunStabilityTestCases(f)
			testcasev1alpha2.RunRestartPolicyStabilityTestCases(f)
			testcasev1alpha2.RunRestartPolicyFieldTestCases(f)
			testcasev1alpha2.RunUpdateStrategyTestCases(f)
			testcasev1alpha2.RunCoordinatedPolicyTestCases(f)
			testcasev1alpha2.RunConvergenceTestCases(f)
			testcasev1alpha2.RunInplaceSchedulingTestCases(f)
			testcasev1alpha2.RunWarmupTestCases(f)
			testcasev1alpha2.RunWebhookValidationTestCases(f)
			testcasev1alpha2.RunRBACAndWebhookBootstrapTestCases(f)
			testcasev1alpha2.RunGangSchedulingTestCases(f)
			testcasev1alpha2.RunDiscoveryConfigMapTestCases(f)
			testcasev1alpha2.RunEngineRuntimeTestCases(f)
			// Registers nothing unless RBGS_E2E_ECOSYSTEM=1: the ecosystem
			// scenarios pull private-registry images no kind CI cluster can
			// reach.
			testcasev1alpha2.RunEngineRuntimeEcosystemTestCases(f)
		},
	)

	ginkgo.RunSpecs(t, "run rbg e2e test")
}
