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

package workloads

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	lwsv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

func cutoffTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))
	require.NoError(t, lwsv1.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	return scheme
}

func cutoffCRD(name string, storedVersions ...string) *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1alpha1", Served: false, Storage: false},
				{Name: "v1alpha2", Served: true, Storage: true},
			},
		},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{StoredVersions: storedVersions},
	}
}

func cutoffRBGControllerRef() metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: workloadsv1alpha2.GroupVersion.String(),
		Kind:       "RoleBasedGroup",
		Name:       "group",
		UID:        "group-uid",
		Controller: ptr.To(true),
	}
}

func TestCheckV1Alpha1CutoffPassesAfterMigration(t *testing.T) {
	objects := []client.Object{
		cutoffCRD("rolebasedgroups.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("rolebasedgroupsets.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("rolebasedgroupscalingadapters.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("clusterengineruntimeprofiles.workloads.x-k8s.io", "v1alpha2"),
		&workloadsv1alpha2.RoleBasedGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "group", Namespace: "default", UID: "group-uid"},
			Spec:       workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{wrappersv2.BuildStandaloneRole("worker").Obj()}},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "user-deployment", Namespace: "default"},
		},
	}
	c := fake.NewClientBuilder().WithScheme(cutoffTestScheme(t)).WithObjects(objects...).Build()

	require.NoError(t, CheckV1Alpha1Cutoff(context.Background(), c))
}

func TestCheckV1Alpha1CutoffRejectsStaleStoredVersions(t *testing.T) {
	objects := []client.Object{
		cutoffCRD("rolebasedgroups.workloads.x-k8s.io", "v1alpha1", "v1alpha2"),
		cutoffCRD("rolebasedgroupsets.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("rolebasedgroupscalingadapters.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("clusterengineruntimeprofiles.workloads.x-k8s.io", "v1alpha2"),
	}
	c := fake.NewClientBuilder().WithScheme(cutoffTestScheme(t)).WithObjects(objects...).Build()

	err := CheckV1Alpha1Cutoff(context.Background(), c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rolebasedgroups.workloads.x-k8s.io still records storedVersions [v1alpha1 v1alpha2]")
}

func TestCheckV1Alpha1CutoffRejectsServedV1Alpha1(t *testing.T) {
	crd := cutoffCRD("rolebasedgroups.workloads.x-k8s.io", "v1alpha2")
	crd.Spec.Versions[0].Served = true
	objects := []client.Object{
		crd,
		cutoffCRD("rolebasedgroupsets.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("rolebasedgroupscalingadapters.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("clusterengineruntimeprofiles.workloads.x-k8s.io", "v1alpha2"),
	}
	c := fake.NewClientBuilder().WithScheme(cutoffTestScheme(t)).WithObjects(objects...).Build()

	err := CheckV1Alpha1Cutoff(context.Background(), c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "v1alpha1 must have served=false and storage=false")
}

func TestCheckV1Alpha1CutoffRejectsInvalidRoles(t *testing.T) {
	objects := []client.Object{
		cutoffCRD("rolebasedgroups.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("rolebasedgroupsets.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("rolebasedgroupscalingadapters.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("clusterengineruntimeprofiles.workloads.x-k8s.io", "v1alpha2"),
		&workloadsv1alpha2.RoleBasedGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "group", Namespace: "default"},
			Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{{
				Name:        "worker",
				Annotations: map[string]string{constants.RoleWorkloadTypeAnnotationKey: constants.StatefulSetWorkloadType},
			}}},
		},
		&workloadsv1alpha2.RoleBasedGroupSet{
			ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "default"},
			Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
				GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
					Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{{
						Name:        "template-worker",
						Annotations: map[string]string{constants.RoleWorkloadTypeAnnotationKey: constants.DeploymentWorkloadType},
					}}},
				},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(cutoffTestScheme(t)).WithObjects(objects...).Build()

	err := CheckV1Alpha1Cutoff(context.Background(), c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `role "worker" still uses unsupported workload type "apps/v1/StatefulSet"`)
	assert.Contains(t, err.Error(), `role "worker" has no deployment pattern`)
	assert.Contains(t, err.Error(), `template role "template-worker" still uses unsupported workload type "apps/v1/Deployment"`)
	assert.Contains(t, err.Error(), `template role "template-worker" has no deployment pattern`)
}

func TestCheckV1Alpha1CutoffRejectsRemovedCRDsAndOwnedWorkloads(t *testing.T) {
	objects := []client.Object{
		cutoffCRD("rolebasedgroups.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("rolebasedgroupsets.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("rolebasedgroupscalingadapters.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("clusterengineruntimeprofiles.workloads.x-k8s.io", "v1alpha2"),
		cutoffCRD("instances.workloads.x-k8s.io", "v1alpha1"),
		cutoffCRD("leaderworkersets.leaderworkerset.x-k8s.io", "v1"),
		&workloadsv1alpha2.RoleBasedGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "group", Namespace: "default", UID: "group-uid"},
		},
		&appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "legacy", Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{cutoffRBGControllerRef()},
			},
		},
		&lwsv1.LeaderWorkerSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "legacy-lws", Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{cutoffRBGControllerRef()},
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name: "forged-deployment", Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{func() metav1.OwnerReference {
					ref := cutoffRBGControllerRef()
					ref.UID = "forged-uid"
					return ref
				}()},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(cutoffTestScheme(t)).WithObjects(objects...).Build()

	err := CheckV1Alpha1Cutoff(context.Background(), c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "v1alpha1-only CRD instances.workloads.x-k8s.io still exists")
	assert.Contains(t, err.Error(), "RBG-owned deprecated workload default/legacy still exists")
	assert.Contains(t, err.Error(), "RBG-owned deprecated workload default/legacy-lws still exists")
	assert.NotContains(t, err.Error(), "forged-deployment")
}

func TestRoleBasedGroupPreCheckRejectsDeprecatedWorkloadType(t *testing.T) {
	rbg := wrappersv2.BuildBasicRoleBasedGroup("group", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{
			wrappersv2.BuildStandaloneRole("worker").
				WithAnnotations(map[string]string{constants.RoleWorkloadTypeAnnotationKey: constants.StatefulSetWorkloadType}).
				Obj(),
		}).Obj()
	r := &RoleBasedGroupReconciler{recorder: record.NewFakeRecorder(10)}

	err := r.preCheck(context.Background(), rbg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `role "worker" uses deprecated workload type "apps/v1/StatefulSet"`)
	assert.Contains(t, err.Error(), `migrate the role to "workloads.x-k8s.io/v1alpha2/RoleInstanceSet"`)
}

func TestRoleBasedGroupPreCheckRejectsUnsupportedWorkloadType(t *testing.T) {
	rbg := wrappersv2.BuildBasicRoleBasedGroup("group", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{
			wrappersv2.BuildStandaloneRole("worker").
				WithAnnotations(map[string]string{constants.RoleWorkloadTypeAnnotationKey: "apps/v1/DaemonSet"}).
				Obj(),
		}).Obj()
	r := &RoleBasedGroupReconciler{recorder: record.NewFakeRecorder(10)}

	err := r.preCheck(context.Background(), rbg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `role "worker" uses unsupported workload type "apps/v1/DaemonSet"`)
	assert.Contains(t, err.Error(), `only "workloads.x-k8s.io/v1alpha2/RoleInstanceSet" is accepted`)
}

func TestRoleBasedGroupPreCheckRejectsPatternlessRole(t *testing.T) {
	role := wrappersv2.BuildStandaloneRole("worker").Obj()
	role.Pattern = workloadsv1alpha2.Pattern{}
	rbg := wrappersv2.BuildBasicRoleBasedGroup("group", "default").
		WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
	r := &RoleBasedGroupReconciler{recorder: record.NewFakeRecorder(10)}

	err := r.preCheck(context.Background(), rbg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `role "worker" has no deployment pattern`)
}
