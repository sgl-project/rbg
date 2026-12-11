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

// Package apicompat is a standalone e2e suite for the v0.10.0 v1alpha1 cutoff.
//
// It cannot live in the main test/e2e suite: the historical v1alpha1-labelled specs
// cannot run against an unserved v1alpha1 endpoint. So this is its own go-test
// entrypoint with its own Kind cluster in CI.
//
// Because the validating webhook is cluster-scoped, the assertions only make sense
// against a release actually enforcing the cutoff. A BeforeSuite preflight fails fast
// with setup instructions when the four dual-version CRDs still serve v1alpha1,
// rather than letting every spec fail with a confusing "webhook accepted a
// Deployment" error.
package apicompat

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/test/e2e/framework"
)

const (
	managerDeploymentName = "rbgs-controller-manager"
	// removedFlag was the v0.9 compatibility flag; v0.10.0 deletes it, and the
	// manager rejects it on startup, so the rendered Deployment must not carry it.
	removedFlag = "--enable-deprecated-workload-types"
	// deprecatedRejectionSubstring is the stable part of the validator's error for a
	// role that uses a deprecated workload type (see
	// api/workloads/v1alpha2/rolebasedgroup_validation.go).
	deprecatedRejectionSubstring = "was removed in v0.10.0"
)

// f is the shared framework for the suite, wired up in TestV1Alpha1Cutoff.
var f *framework.Framework

// controllerNamespace is where the chart installed the controller. Defaults to the
// chart's rbgs-system; override with RBGS_NAMESPACE.
func controllerNamespace() string {
	if ns := os.Getenv("RBGS_NAMESPACE"); ns != "" {
		return ns
	}
	return "rbgs-system"
}

func TestV1Alpha1Cutoff(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)

	f = framework.NewFramework(true)

	ginkgo.BeforeSuite(func() {
		preflightRequireCutoff(f)
		f.BeforeAll()
	})
	ginkgo.AfterSuite(func() {
		f.AfterAll()
	})
	ginkgo.AfterEach(func() {
		f.AfterEach()
	})

	ginkgo.Describe(
		"[deprecated-disabled] v0.10.0 deprecated workload cutoff",
		func() {
			RunDeprecatedDisabledTestCases(f)
		},
	)

	ginkgo.RunSpecs(t, "run rbg v1alpha1-cutoff e2e test")
}

// preflightRequireCutoff verifies the release under test really enforces the
// v0.10.0 cutoff by checking the four dual-version CRDs directly: their
// v1alpha1 endpoints must stop serving while v1alpha2 serves and stores. The
// v1alpha1-only Instance and InstanceSet CRDs intentionally outlive an upgrade
// and keep serving v1alpha1 until they are removed manually, so group-wide
// discovery cannot be the preflight assertion here. On any mismatch it aborts
// the whole suite with instructions for preparing a conforming environment, so
// a run against an older release produces one actionable message instead of a
// wall of misleading spec failures.
func preflightRequireCutoff(f *framework.Framework) {
	for _, name := range []string{
		"rolebasedgroups.workloads.x-k8s.io",
		"rolebasedgroupsets.workloads.x-k8s.io",
		"rolebasedgroupscalingadapters.workloads.x-k8s.io",
		"clusterengineruntimeprofiles.workloads.x-k8s.io",
	} {
		crd := &apiextv1.CustomResourceDefinition{}
		if err := f.Client.Get(f.Ctx, client.ObjectKey{Name: name}, crd); err != nil {
			ginkgo.Fail(prepInstructions(fmt.Sprintf("could not read CRD %s: %v", name, err)))
			return
		}
		findVersion := func(version string) *apiextv1.CustomResourceDefinitionVersion {
			for i := range crd.Spec.Versions {
				if crd.Spec.Versions[i].Name == version {
					return &crd.Spec.Versions[i]
				}
			}
			return nil
		}
		v1alpha1 := findVersion("v1alpha1")
		if v1alpha1 == nil {
			ginkgo.Fail(prepInstructions(
				fmt.Sprintf("CRD %s lost its v1alpha1 version; is this a v0.10.0 bundle?", name)))
			return
		}
		if v1alpha1.Served {
			ginkgo.Fail(prepInstructions(fmt.Sprintf(
				"CRD %s still serves v1alpha1; the release predates the v0.10.0 cutoff", name)))
			return
		}
		v1alpha2 := findVersion("v1alpha2")
		if v1alpha2 == nil || !v1alpha2.Served {
			ginkgo.Fail(prepInstructions(fmt.Sprintf(
				"CRD %s does not serve v1alpha2; is RBG installed?", name)))
			return
		}
	}
}

// prepInstructions wraps a diagnosis with the steps to prepare a conforming cluster.
func prepInstructions(reason string) string {
	return fmt.Sprintf(`this suite requires a v0.10.0 cluster where the rbgs chart no longer serves
workloads.x-k8s.io/v1alpha1, but the precondition was not met:

  %s

Prepare the environment before running this suite (adjust names/tags as needed):

  # 1. a cluster with the RBG CRDs + LeaderWorkerSet CRDs installed
  # 2. install the chart (v0.10.0 serves only v1alpha2):
  helm upgrade --install rbgs deploy/helm/rbgs \
    --create-namespace --namespace %s \
    --wait

  # 3. point KUBECONFIG at that cluster and run:
  go test ./test/e2e/apicompat/ -v -ginkgo.v

If the controller runs in a different namespace, set RBGS_NAMESPACE to it.

NOTE: v0.10.0 serves only workloads.x-k8s.io/v1alpha2. Use a throwaway cluster.`,
		reason, controllerNamespace())
}

// ctx is a convenience accessor used by the spec file.
func ctx() context.Context { return f.Ctx }

// containsRejection reports whether err is a validator rejection for a deprecated
// workload type.
func containsRejection(err error) bool {
	return err != nil && strings.Contains(err.Error(), deprecatedRejectionSubstring)
}
