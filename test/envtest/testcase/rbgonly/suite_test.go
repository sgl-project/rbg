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

// Package rbgonly runs the group controller against a real API server without the
// RoleInstanceSet controller. The set controller re-stamps a child's observedGeneration and
// re-applies its update strategy, so a state where the group reads a stored partition it did
// not write cannot be held while it runs. Every other suite starts every controller.
package rbgonly

import (
	"context"
	"path/filepath"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	workloadsv1alpha1 "sigs.k8s.io/rbgs/api/workloads/v1alpha1"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instancesync "sigs.k8s.io/rbgs/pkg/reconciler/roleinstance/sync"
	"sigs.k8s.io/rbgs/pkg/utils/fieldindex"
	"sigs.k8s.io/rbgs/test/envtest/testutil"
)

func TestRoleBasedGroupControllerOnly(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "RoleBasedGroup Controller Only Suite")
}

var _ = BeforeSuite(func() {
	testutil.Ctx, testutil.Cancel = context.WithCancel(context.TODO())

	testutil.TestEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	var err error
	testutil.Cfg, err = testutil.TestEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(testutil.Cfg).NotTo(BeNil())

	Expect(workloadsv1alpha1.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(workloadsv1alpha2.AddToScheme(scheme.Scheme)).To(Succeed())

	testutil.K8sClient, err = client.New(testutil.Cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())

	testutil.TestMgr, err = testutil.SetupManager(testutil.Ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(fieldindex.RegisterFieldIndexes(testutil.TestMgr.GetCache())).To(Succeed())

	// Only the group controller: no RoleInstanceSet controller to re-stamp a child or
	// rewrite the partition the test stores.
	Expect(testutil.SetupRBGController(testutil.TestMgr, instancesync.NewNodeBindingStore())).To(Succeed())

	go func() {
		defer GinkgoRecover()
		Expect(testutil.TestMgr.Start(testutil.Ctx)).To(Succeed())
	}()
})

var _ = AfterSuite(func() {
	if testutil.Cancel != nil {
		testutil.Cancel()
	}
	if testutil.TestEnv != nil {
		Expect(testutil.TestEnv.Stop()).To(Succeed())
	}
})
