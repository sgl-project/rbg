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
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	lwsv1 "sigs.k8s.io/lws/api/leaderworkerset/v1"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

var v1alpha1CutoffCRDs = []string{
	"rolebasedgroups.workloads.x-k8s.io",
	"rolebasedgroupsets.workloads.x-k8s.io",
	"rolebasedgroupscalingadapters.workloads.x-k8s.io",
	"clusterengineruntimeprofiles.workloads.x-k8s.io",
}

var removedV1Alpha1OnlyCRDs = []string{
	"instances.workloads.x-k8s.io",
	"instancesets.workloads.x-k8s.io",
}

// CheckV1Alpha1Cutoff is the startup half of the v0.10.0 removal gate. The Helm
// pre-upgrade job runs the same checks before changing CRDs; this check catches
// install paths that skip hooks. It deliberately reads through the API reader so
// an informer cache that has not started cannot make an unsafe cluster look clean.
func CheckV1Alpha1Cutoff(ctx context.Context, reader client.Reader) error {
	errs := make([]error, 0, 4)

	errs = append(errs, checkV1Alpha1StoredVersions(ctx, reader)...)
	errs = append(errs, checkRemovedV1Alpha1OnlyCRDs(ctx, reader)...)
	errs = append(errs, checkInvalidRoles(ctx, reader)...)
	errs = append(errs, checkRBGOwnedDeprecatedWorkloads(ctx, reader)...)

	return kerrors.NewAggregate(errs)
}

func checkV1Alpha1StoredVersions(ctx context.Context, reader client.Reader) []error {
	var errs []error
	for _, name := range v1alpha1CutoffCRDs {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := reader.Get(ctx, client.ObjectKey{Name: name}, crd); err != nil {
			return []error{fmt.Errorf("get CRD %s for the v1alpha1 cutoff check: %w", name, err)}
		}
		if !slices.Equal(crd.Status.StoredVersions, []string{"v1alpha2"}) {
			errs = append(errs, fmt.Errorf(
				"CRD %s still records storedVersions %v; rewrite every object as v1alpha2 and remove v1alpha1 from status.storedVersions before upgrading",
				name, crd.Status.StoredVersions,
			))
		}
		if err := checkCRDVersionServing(crd); err != nil {
			errs = append(errs, fmt.Errorf("CRD %s does not implement the v0.10.0 serving cutoff: %w", name, err))
		}
	}
	return errs
}

func checkCRDVersionServing(crd *apiextensionsv1.CustomResourceDefinition) error {
	v1alpha1, hasV1alpha1 := findCRDVersion(crd, "v1alpha1")
	if hasV1alpha1 && (v1alpha1.Served || v1alpha1.Storage) {
		return fmt.Errorf("v1alpha1 must have served=false and storage=false")
	}

	v1alpha2, hasV1alpha2 := findCRDVersion(crd, "v1alpha2")
	if !hasV1alpha2 || !v1alpha2.Served || !v1alpha2.Storage {
		return fmt.Errorf("v1alpha2 must be the served storage version")
	}
	return nil
}

func findCRDVersion(
	crd *apiextensionsv1.CustomResourceDefinition, version string,
) (apiextensionsv1.CustomResourceDefinitionVersion, bool) {
	for i := range crd.Spec.Versions {
		if crd.Spec.Versions[i].Name == version {
			return crd.Spec.Versions[i], true
		}
	}
	return apiextensionsv1.CustomResourceDefinitionVersion{}, false
}

func checkRemovedV1Alpha1OnlyCRDs(ctx context.Context, reader client.Reader) []error {
	var errs []error
	for _, name := range removedV1Alpha1OnlyCRDs {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		err := reader.Get(ctx, client.ObjectKey{Name: name}, crd)
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return []error{fmt.Errorf("get CRD %s for the v1alpha1 cutoff check: %w", name, err)}
		default:
			errs = append(errs, fmt.Errorf(
				"v1alpha1-only CRD %s still exists; run the v0.10.0 CRD preflight after deleting all of its objects",
				name,
			))
		}
	}
	return errs
}

func checkInvalidRoles(ctx context.Context, reader client.Reader) []error {
	var errs []error

	groups := &workloadsv1alpha2.RoleBasedGroupList{}
	if err := reader.List(ctx, groups); err != nil {
		return []error{fmt.Errorf("list RoleBasedGroups for the v1alpha1 cutoff check: %w", err)}
	}
	for i := range groups.Items {
		rbg := &groups.Items[i]
		for j := range rbg.Spec.Roles {
			role := &rbg.Spec.Roles[j]
			if workloadType := role.GetWorkloadType(); !workloadsv1alpha2.IsReconcilableWorkloadType(workloadType) {
				errs = append(errs, fmt.Errorf(
					"RoleBasedGroup %s/%s role %q still uses unsupported workload type %q",
					rbg.Namespace, rbg.Name, role.Name, workloadType,
				))
			}
			if !role.HasPattern() {
				errs = append(errs, fmt.Errorf(
					"RoleBasedGroup %s/%s role %q has no deployment pattern",
					rbg.Namespace, rbg.Name, role.Name,
				))
			}
		}
	}

	sets := &workloadsv1alpha2.RoleBasedGroupSetList{}
	if err := reader.List(ctx, sets); err != nil {
		return append(errs, fmt.Errorf("list RoleBasedGroupSets for the v1alpha1 cutoff check: %w", err))
	}
	for i := range sets.Items {
		set := &sets.Items[i]
		roles := set.Spec.GroupTemplate.Spec.Roles
		for j := range roles {
			role := &roles[j]
			if workloadType := role.GetWorkloadType(); !workloadsv1alpha2.IsReconcilableWorkloadType(workloadType) {
				errs = append(errs, fmt.Errorf(
					"RoleBasedGroupSet %s/%s template role %q still uses unsupported workload type %q",
					set.Namespace, set.Name, role.Name, workloadType,
				))
			}
			if !role.HasPattern() {
				errs = append(errs, fmt.Errorf(
					"RoleBasedGroupSet %s/%s template role %q has no deployment pattern",
					set.Namespace, set.Name, role.Name,
				))
			}
		}
	}
	return errs
}

func checkRBGOwnedDeprecatedWorkloads(ctx context.Context, reader client.Reader) []error {
	var errs []error
	rbgOwners := map[string]types.UID{}
	groups := &workloadsv1alpha2.RoleBasedGroupList{}
	if err := reader.List(ctx, groups); err != nil {
		return []error{fmt.Errorf("list RoleBasedGroups to validate workload owners: %w", err)}
	}
	for i := range groups.Items {
		rbg := &groups.Items[i]
		rbgOwners[rbg.Namespace+"/"+rbg.Name] = rbg.UID
	}

	deployments := &appsv1.DeploymentList{}
	if err := reader.List(ctx, deployments); err != nil {
		return []error{fmt.Errorf("list Deployments for the v1alpha1 cutoff check: %w", err)}
	}
	for i := range deployments.Items {
		if hasRBGControllerOwner(&deployments.Items[i], rbgOwners) {
			errs = append(errs, deprecatedWorkloadOwnerError(&deployments.Items[i]))
		}
	}

	statefulSets := &appsv1.StatefulSetList{}
	if err := reader.List(ctx, statefulSets); err != nil {
		return append(errs, fmt.Errorf("list StatefulSets for the v1alpha1 cutoff check: %w", err))
	}
	for i := range statefulSets.Items {
		if hasRBGControllerOwner(&statefulSets.Items[i], rbgOwners) {
			errs = append(errs, deprecatedWorkloadOwnerError(&statefulSets.Items[i]))
		}
	}

	lwsCRD := &apiextensionsv1.CustomResourceDefinition{}
	err := reader.Get(ctx, client.ObjectKey{Name: "leaderworkersets.leaderworkerset.x-k8s.io"}, lwsCRD)
	switch {
	case apierrors.IsNotFound(err):
		return errs
	case err != nil:
		return append(errs, fmt.Errorf("get the LeaderWorkerSet CRD for the v1alpha1 cutoff check: %w", err))
	}

	leaderWorkerSets := &lwsv1.LeaderWorkerSetList{}
	if err := reader.List(ctx, leaderWorkerSets); err != nil {
		return append(errs, fmt.Errorf("list LeaderWorkerSets for the v1alpha1 cutoff check: %w", err))
	}
	for i := range leaderWorkerSets.Items {
		if hasRBGControllerOwner(&leaderWorkerSets.Items[i], rbgOwners) {
			errs = append(errs, deprecatedWorkloadOwnerError(&leaderWorkerSets.Items[i]))
		}
	}
	return errs
}

func deprecatedWorkloadOwnerError(item metav1.Object) error {
	return fmt.Errorf(
		"RBG-owned deprecated workload %s/%s still exists; delete it after migrating its role to %q",
		item.GetNamespace(), item.GetName(), constants.RoleInstanceSetWorkloadType,
	)
}

func hasRBGControllerOwner(obj metav1.Object, owners map[string]types.UID) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind != "RoleBasedGroup" || ref.Controller == nil || !*ref.Controller {
			continue
		}
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err == nil && gv.Group == workloadsv1alpha2.GroupVersion.Group {
			if uid, ok := owners[obj.GetNamespace()+"/"+ref.Name]; ok && uid == ref.UID {
				return true
			}
		}
	}
	return false
}
