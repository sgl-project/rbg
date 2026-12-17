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

package check

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	fakerbgclient "sigs.k8s.io/rbgs/client-go/clientset/versioned/fake"
)

func crd(name string, storedVersions ...string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata": map[string]interface{}{
			"name": name,
		},
	}}
	if storedVersions != nil {
		values := make([]interface{}, 0, len(storedVersions))
		for _, v := range storedVersions {
			values = append(values, v)
		}
		obj.Object["status"] = map[string]interface{}{
			"storedVersions": values,
		}
	}
	return obj
}

func role(name, workloadType string) workloadsv1alpha2.RoleSpec {
	r := workloadsv1alpha2.RoleSpec{Name: name}
	if workloadType != "" {
		r.Annotations = map[string]string{
			constants.RoleWorkloadTypeAnnotationKey: workloadType,
		}
	}
	return r
}

func group(namespace, name string, roles ...workloadsv1alpha2.RoleSpec) *workloadsv1alpha2.RoleBasedGroup {
	return &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       workloadsv1alpha2.RoleBasedGroupSpec{Roles: roles},
	}
}

func groupSet(namespace, name string, roles ...workloadsv1alpha2.RoleSpec) *workloadsv1alpha2.RoleBasedGroupSet {
	return &workloadsv1alpha2.RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
			GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: roles},
			},
		},
	}
}

func newChecker(
	crdObjects []runtime.Object, rbgObjects []runtime.Object, out *bytes.Buffer,
) *cutoffChecker {
	dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), crdObjects...)
	rbgClient := fakerbgclient.NewSimpleClientset(rbgObjects...)
	return &cutoffChecker{
		crds:   dynamicClient.Resource(crdGVR),
		groups: rbgClient.WorkloadsV1alpha2().RoleBasedGroups(""),
		sets:   rbgClient.WorkloadsV1alpha2().RoleBasedGroupSets(""),
		out:    out,
	}
}

func cleanClusterCRDs() []runtime.Object {
	return []runtime.Object{
		crd("clusterengineruntimeprofiles.workloads.x-k8s.io", "v1alpha2"),
		crd("rolebasedgroups.workloads.x-k8s.io", "v1alpha2"),
		crd("rolebasedgroupscalingadapters.workloads.x-k8s.io", "v1alpha2"),
		crd("rolebasedgroupsets.workloads.x-k8s.io", "v1alpha2"),
	}
}

func TestCutoffCheckerPassesOnCleanCluster(t *testing.T) {
	out := &bytes.Buffer{}
	checker := newChecker(cleanClusterCRDs(), []runtime.Object{
		group("default", "clean", role("inference", ""), role("prepare", constants.RoleInstanceSetWorkloadType)),
		groupSet("default", "clean-set", role("inference", constants.RoleInstanceSetWorkloadType)),
	}, out)

	err := checker.run(context.Background())

	require.NoError(t, err)
	assert.Contains(t, out.String(), "cutoff check passed")
}

func TestCutoffCheckerPassesOnFreshInstall(t *testing.T) {
	out := &bytes.Buffer{}
	// No CRDs exist yet: the pre-install hook must pass so CRD installation can run.
	checker := newChecker(nil, nil, out)

	err := checker.run(context.Background())

	require.NoError(t, err)
	assert.Contains(t, out.String(), "cutoff check passed")
}

func TestCutoffCheckerReportsDeprecatedRole(t *testing.T) {
	out := &bytes.Buffer{}
	checker := newChecker(cleanClusterCRDs(), []runtime.Object{
		group("default", "demo", role("inference", constants.StatefulSetWorkloadType)),
	}, out)

	err := checker.run(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "RoleBasedGroup default/demo")
	assert.Contains(t, err.Error(), `role "inference"`)
	assert.Contains(t, err.Error(), constants.StatefulSetWorkloadType)
	assert.Contains(t, err.Error(), migrationDoc)
}

func TestCutoffCheckerReportsSetTemplateDeprecatedRole(t *testing.T) {
	out := &bytes.Buffer{}
	checker := newChecker(cleanClusterCRDs(), []runtime.Object{
		groupSet("default", "demo-set", role("inference", constants.DeploymentWorkloadType)),
	}, out)

	err := checker.run(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "RoleBasedGroupSet default/demo-set")
	assert.Contains(t, err.Error(), constants.DeploymentWorkloadType)
}

func TestCutoffCheckerReportsUnknownRoleSelector(t *testing.T) {
	out := &bytes.Buffer{}
	checker := newChecker(cleanClusterCRDs(), []runtime.Object{
		group("default", "demo", role("inference", "RoleInstanceSet")),
	}, out)

	err := checker.run(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), `"RoleInstanceSet"`)
}

func TestCutoffCheckerReportsV1alpha1StoredVersions(t *testing.T) {
	out := &bytes.Buffer{}
	crdObjects := cleanClusterCRDs()
	crdObjects = append(crdObjects, crd("instancesets.workloads.x-k8s.io", "v1alpha1"))
	// Replace the rolebasedgroups CRD with one that still records v1alpha1.
	for i, obj := range crdObjects {
		if obj.(*unstructured.Unstructured).GetName() == roleBasedGroupCRD {
			crdObjects[i] = crd(roleBasedGroupCRD, "v1alpha1", "v1alpha2")
		}
	}
	checker := newChecker(crdObjects, nil, out)

	err := checker.run(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), roleBasedGroupCRD)
	assert.Contains(t, err.Error(), "status.storedVersions")
	// The removed v1alpha1-only CRD is a separate finding.
	assert.Contains(t, err.Error(), "instancesets.workloads.x-k8s.io")
}

func TestCutoffCheckerRestartsListOnceOnExpiredContinue(t *testing.T) {
	out := &bytes.Buffer{}
	rbgClient := fakerbgclient.NewSimpleClientset()
	expired := apierrors.NewResourceExpired("list continuation token expired")
	calls := 0
	rbgClient.PrependReactor("list", "rolebasedgroups", func(_ ktesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls == 1 {
			// First page succeeds and hands back a continuation token.
			list := &workloadsv1alpha2.RoleBasedGroupList{
				ListMeta: metav1.ListMeta{Continue: "expired-token"},
			}
			return true, list, nil
		}
		if calls == 2 {
			// The token's resource version was compacted before page two.
			return true, nil, expired
		}
		// The restart lists from a fresh resource version and completes.
		return false, nil, nil
	})
	checker := &cutoffChecker{
		crds:   dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), crd(roleBasedGroupCRD, "v1alpha2")).Resource(crdGVR),
		groups: rbgClient.WorkloadsV1alpha2().RoleBasedGroups(""),
		sets:   rbgClient.WorkloadsV1alpha2().RoleBasedGroupSets(""),
		out:    out,
	}

	err := checker.run(context.Background())

	require.NoError(t, err)
	assert.GreaterOrEqual(t, calls, 3, "the list must restart from page one after the expired token")
	assert.Contains(t, out.String(), "cutoff check passed")
}

func TestCutoffCheckerRestartDiscardsFindingsFromExpiredWalk(t *testing.T) {
	out := &bytes.Buffer{}
	rbgClient := fakerbgclient.NewSimpleClientset()
	deprecated := group("default", "demo", role("inference", constants.StatefulSetWorkloadType))
	expired := apierrors.NewResourceExpired("list continuation token expired")
	calls := 0
	rbgClient.PrependReactor("list", "rolebasedgroups", func(_ ktesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls == 1 {
			// The first page reports a finding and hands back a token.
			list := &workloadsv1alpha2.RoleBasedGroupList{
				ListMeta: metav1.ListMeta{Continue: "expired-token"},
				Items:    []workloadsv1alpha2.RoleBasedGroup{*deprecated},
			}
			return true, list, nil
		}
		if calls == 2 {
			return true, nil, expired
		}
		// The restart returns the same object again; it must be reported once.
		list := &workloadsv1alpha2.RoleBasedGroupList{
			Items: []workloadsv1alpha2.RoleBasedGroup{*deprecated},
		}
		return true, list, nil
	})
	checker := &cutoffChecker{
		crds:   dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), crd(roleBasedGroupCRD, "v1alpha2")).Resource(crdGVR),
		groups: rbgClient.WorkloadsV1alpha2().RoleBasedGroups(""),
		sets:   rbgClient.WorkloadsV1alpha2().RoleBasedGroupSets(""),
		out:    out,
	}

	err := checker.run(context.Background())

	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(err.Error(), "RoleBasedGroup default/demo"),
		"the restarted walk must replace, not duplicate, findings from the expired walk")
}

func TestCutoffCheckerSetRestartDiscardsFindingsFromExpiredWalk(t *testing.T) {
	out := &bytes.Buffer{}
	rbgClient := fakerbgclient.NewSimpleClientset()
	deprecated := groupSet("default", "demo-set", role("inference", constants.StatefulSetWorkloadType))
	expired := apierrors.NewResourceExpired("list continuation token expired")
	calls := 0
	rbgClient.PrependReactor("list", "rolebasedgroupsets", func(_ ktesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls == 1 {
			// The first page reports a finding and hands back a token.
			list := &workloadsv1alpha2.RoleBasedGroupSetList{
				ListMeta: metav1.ListMeta{Continue: "expired-token"},
				Items:    []workloadsv1alpha2.RoleBasedGroupSet{*deprecated},
			}
			return true, list, nil
		}
		if calls == 2 {
			return true, nil, expired
		}
		// The restart returns the same set again; it must be reported once.
		list := &workloadsv1alpha2.RoleBasedGroupSetList{
			Items: []workloadsv1alpha2.RoleBasedGroupSet{*deprecated},
		}
		return true, list, nil
	})
	checker := &cutoffChecker{
		crds:   dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), crd(roleBasedGroupSetCRD, "v1alpha2")).Resource(crdGVR),
		groups: rbgClient.WorkloadsV1alpha2().RoleBasedGroups(""),
		sets:   rbgClient.WorkloadsV1alpha2().RoleBasedGroupSets(""),
		out:    out,
	}

	err := checker.run(context.Background())

	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(err.Error(), "RoleBasedGroupSet default/demo-set"),
		"the restarted set walk must replace, not duplicate, findings from the expired walk")
}

func TestCutoffCheckerFailsWhenListExpiresTwice(t *testing.T) {
	out := &bytes.Buffer{}
	rbgClient := fakerbgclient.NewSimpleClientset()
	calls := 0
	rbgClient.PrependReactor("list", "rolebasedgroups", func(_ ktesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls%2 == 1 {
			list := &workloadsv1alpha2.RoleBasedGroupList{
				ListMeta: metav1.ListMeta{Continue: "expired-token"},
			}
			return true, list, nil
		}
		return true, nil, apierrors.NewResourceExpired("list continuation token expired")
	})
	checker := &cutoffChecker{
		crds:   dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), crd(roleBasedGroupCRD, "v1alpha2")).Resource(crdGVR),
		groups: rbgClient.WorkloadsV1alpha2().RoleBasedGroups(""),
		sets:   rbgClient.WorkloadsV1alpha2().RoleBasedGroupSets(""),
		out:    out,
	}

	err := checker.run(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "list RoleBasedGroups")
}
