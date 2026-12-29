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

package selective_commit

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/discovery"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/revision"
	"sigs.k8s.io/rbgs/pkg/utils"
	wrappers "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// Seed a historical component subdomain with or without a saved delegation.
type legacySetClient struct {
	client.Client
	serviceName string
	delegated   bool
}

func (c legacySetClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if set, ok := obj.(*workloadsv1alpha2.RoleInstanceSet); ok {
		if c.delegated {
			set.Spec.SharedHeadlessService.Name = c.serviceName
		} else {
			set.Spec.SharedHeadlessService = nil
		}
		set.Spec.RoleInstanceTemplate.Components[0].ServiceName = c.serviceName
	}
	return c.Client.Create(ctx, obj, opts...)
}

func TestSharedServiceUpgradeWithImmutableLegacyBinding(t *testing.T) {
	require.NoError(t, workloadsv1alpha2.AddToScheme(clientgoscheme.Scheme))
	c := newEnvtestClient(t)
	ctx := t.Context()
	role := wrappers.BuildStandaloneRole("worker").Obj()
	parent := wrappers.BuildBasicRoleBasedGroup("demo", "default").WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
	require.NoError(t, c.Create(ctx, parent))
	parent.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))

	// A controller running #769 could persist the historical name before the cutover.
	key := client.ObjectKey{Namespace: parent.Namespace, Name: "demo-worker"}
	legacy := legacySetClient{Client: c, serviceName: key.Name, delegated: true}
	old := reconciler.NewRoleInstanceSetReconciler(c.Scheme(), legacy)
	require.NoError(t, old.Reconciler(ctx, parent, &parent.Spec.Roles[0], nil, "stable"))
	before := &workloadsv1alpha2.RoleInstanceSet{}
	require.NoError(t, c.Get(ctx, key, before))
	require.Equal(t, key.Name, before.Spec.SharedHeadlessService.Name)
	require.Equal(t, key.Name, before.Spec.RoleInstanceTemplate.Components[0].ServiceName)
	services := roleinstanceset.NewServiceReconciler(c, c)
	require.NoError(t, services.Reconcile(ctx, before))
	original := &corev1.Service{}
	require.NoError(t, c.Get(ctx, key, original))
	require.True(t, metav1.IsControlledBy(original, before))

	current := client.ObjectKey{Namespace: key.Namespace, Name: "s-demo-worker"}
	r := reconciler.NewRoleInstanceSetReconciler(c.Scheme(), c)
	builder := discovery.NewConfigBuilder(c, parent, nil)
	for range 2 {
		for _, build := range []func(context.Context) ([]byte, error){builder.Build, builder.BuildCompact} {
			data, err := build(ctx)
			require.NoError(t, err)
			require.Contains(t, string(data), "."+current.Name)
			require.NotContains(t, string(data), "."+key.Name)
		}
		err := r.Reconciler(ctx, parent, &parent.Spec.Roles[0], nil, "stable")
		require.True(t, apierrors.IsInvalid(err), "%v", err)
		require.ErrorContains(t, err, "immutable")
		set := &workloadsv1alpha2.RoleInstanceSet{}
		require.NoError(t, c.Get(ctx, key, set))
		require.Equal(t, before.Spec.SharedHeadlessService, set.Spec.SharedHeadlessService)
		require.Equal(t, before.Spec.RoleInstanceTemplate, set.Spec.RoleInstanceTemplate)
		require.NoError(t, services.Reconcile(ctx, set))
		got := &corev1.Service{}
		require.NoError(t, c.Get(ctx, key, got))
		require.Equal(t, original.ResourceVersion, got.ResourceVersion)
		require.True(t, apierrors.IsNotFound(c.Get(ctx, current, &corev1.Service{})))
	}
}

func TestSharedServiceUpgrade(t *testing.T) {
	require.NoError(t, workloadsv1alpha2.AddToScheme(clientgoscheme.Scheme))
	c := newEnvtestClient(t)
	ctx := t.Context()
	const userKey = constants.RBGPrefix + "shared-service"
	for _, name := range []string{"pre", "large", "selective", "migrate", "custom", "large-components"} {
		t.Run(name, func(t *testing.T) {
			bound, other := "s-"+name+"-worker", name+"-worker"
			annotations := map[string]string{}
			if name == "selective" {
				annotations[constants.ExcludedOrdinalsAnnotationKey] = "1"
			}
			if name == "large" || name == "selective" {
				// Leave less space than a serialized delegation in the 256 KiB budget.
				annotations["example.com/data"] = strings.Repeat("x", 256*1024-320)
			}
			annotations[userKey] = fmt.Sprintf(`{"name":%q}`, other)
			role := wrappers.BuildStandaloneRole("worker").WithAnnotations(annotations).Obj()
			if name == "custom" {
				role.Pattern = customServicePattern("")
			}
			if name == "large-components" {
				// Duplicating the role annotation in spec exceeds etcd's default request limit.
				role.Annotations["example.org/config"] = strings.Repeat("x", 230*1024)
				role.Pattern = workloadsv1alpha2.Pattern{CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{}}
				for i := range 6 {
					template := wrappers.BuildBasicPodTemplateSpec()
					template.Annotations = map[string]string{"example.org/config": strings.Repeat("v", 185*1024)}
					role.CustomComponentsPattern.Components = append(role.CustomComponentsPattern.Components,
						workloadsv1alpha2.InstanceComponent{Name: fmt.Sprintf("component-%d", i), Template: template})
				}
			}
			parent := wrappers.BuildBasicRoleBasedGroup(name, "default").WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
			require.NoError(t, c.Create(ctx, parent))
			parent.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
			sync := func(writer client.Client) {
				r := reconciler.NewRoleInstanceSetReconciler(c.Scheme(), writer)
				require.NoError(t, r.Reconciler(ctx, parent, &parent.Spec.Roles[0], nil, "unchanged"))
			}
			get := func() *workloadsv1alpha2.RoleInstanceSet {
				set := &workloadsv1alpha2.RoleInstanceSet{}
				require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: parent.Namespace, Name: parent.GetWorkloadName(&role)}, set))
				return set
			}
			sync(legacySetClient{Client: c, serviceName: bound})
			before := get()
			require.Nil(t, before.Spec.SharedHeadlessService)
			require.Subset(t, before.Annotations, annotations)
			control := revision.NewRevisionControl()
			previous, err := control.NewRevision(before, 1, ptr.To(int32(0)))
			require.NoError(t, err)
			if name == "pre" {
				// Captured from main (427ccf65) for default/pre with the user annotation.
				require.Equal(t, "pre-worker-58f6d84786", previous.Name)
			}

			owner := metav1.NewControllerRef(before, utils.GetRoleInstanceSetGVK())
			owner.Controller = nil
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: bound, Namespace: parent.Namespace, OwnerReferences: []metav1.OwnerReference{*owner},
					Labels: parent.GetCommonLabelsFromRole(&role), Annotations: parent.GetCommonAnnotationsFromRole(&role),
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: corev1.ClusterIPNone, PublishNotReadyAddresses: true,
					Selector: map[string]string{constants.GroupNameLabelKey: name, constants.RoleNameLabelKey: role.Name},
				},
			}
			require.NoError(t, c.Create(ctx, svc, client.FieldOwner(utils.FieldManager)))
			if name != "migrate" {
				require.NoError(t, utils.UpgradeApplyOwnership(ctx, c, svc))
			}
			var version string
			for round := range 2 {
				sync(c)
				after := get()
				require.Equal(t, before.UID, after.UID)
				require.Equal(t, before.Generation+1, after.Generation)
				if version != "" {
					require.Equal(t, version, after.ResourceVersion, "delegation must be idempotent")
				}
				version = after.ResourceVersion
				require.Equal(t, before.Annotations, after.Annotations)
				require.Equal(t, before.Spec.RoleInstanceTemplate, after.Spec.RoleInstanceTemplate)
				require.NotNil(t, after.Spec.SharedHeadlessService)
				require.Equal(t, bound, after.Spec.SharedHeadlessService.Name)
				wantAnnotations := parent.GetCommonAnnotationsFromRole(&role)
				delete(wantAnnotations, constants.RoleSizeAnnotationKey)
				require.Equal(t, slices.Sorted(maps.Keys(wantAnnotations)), after.Spec.SharedHeadlessService.AnnotationKeys)
				require.Empty(t, after.Spec.SharedHeadlessService.Annotations)
				current, err := control.NewRevision(after, 2, ptr.To(int32(0)))
				require.NoError(t, err)
				require.Equal(t, previous.Name, current.Name)
				require.Equal(t, previous.Data.Raw, current.Data.Raw)
				require.NoError(t, roleinstanceset.NewServiceReconciler(c, c).Reconcile(ctx, after))
				got := &corev1.Service{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(svc), got))
				require.Equal(t, svc.UID, got.UID)
				if name == "migrate" && round == 0 {
					require.NotEqual(t, svc.ResourceVersion, got.ResourceVersion)
					require.Equal(t, svc.OwnerReferences, got.OwnerReferences, "migration must preserve the legacy owner")
					svc = got
				}
				require.Equal(t, svc.ResourceVersion, got.ResourceVersion)
				require.Equal(t, parent.GetCommonAnnotationsFromRole(&role), got.Annotations)
				require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: parent.Namespace, Name: other}, &corev1.Service{})))
			}
			if name == "large-components" {
				require.NoError(t, c.Delete(ctx, svc))
				require.NoError(t, roleinstanceset.NewServiceReconciler(c, c).Reconcile(ctx, get()))
				recreated := &corev1.Service{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(svc), recreated))
				require.NotEqual(t, svc.UID, recreated.UID)
				require.Equal(t, svc.Annotations, recreated.Annotations)
			}
			if name == "pre" || name == "custom" {
				set := get()
				set.Spec.SharedHeadlessService.Name = other
				err := c.Update(ctx, set)
				require.True(t, apierrors.IsInvalid(err), "%v", err)
				require.ErrorContains(t, err, "spec.sharedHeadlessService.name")

				// An older controller applies the same target without the delegation.
				set.Spec.SharedHeadlessService = nil
				data, err := json.Marshal(map[string]any{
					"apiVersion": workloadsv1alpha2.GroupVersion.String(), "kind": "RoleInstanceSet",
					"metadata": map[string]any{
						"name": set.Name, "namespace": set.Namespace, "resourceVersion": set.ResourceVersion,
						"labels": set.Labels, "annotations": set.Annotations, "ownerReferences": set.OwnerReferences,
					},
					"spec": set.Spec,
				})
				require.NoError(t, err)
				require.NoError(t, c.Patch(ctx, set, client.RawPatch(types.ApplyPatchType, data), client.FieldOwner(utils.FieldManager), client.ForceOwnership))
				require.Nil(t, get().Spec.SharedHeadlessService)
				sync(c)
				require.Equal(t, bound, get().Spec.SharedHeadlessService.Name)
				require.Equal(t, before.Spec.RoleInstanceTemplate, get().Spec.RoleInstanceTemplate)
			}
		})
	}
}

func TestSharedServiceUpgradeWithOtherOwnedName(t *testing.T) {
	require.NoError(t, workloadsv1alpha2.AddToScheme(clientgoscheme.Scheme))
	c := newEnvtestClient(t)
	ctx := t.Context()
	services := roleinstanceset.NewServiceReconciler(c, c)
	for _, name := range []string{"legacy", "current", "both", "custom", "custom-both", "leader"} {
		t.Run(name, func(t *testing.T) {
			role := wrappers.BuildStandaloneRole("worker").Obj()
			switch name {
			case "custom", "custom-both":
				role.Pattern = customServicePattern("")
			case "leader":
				role = wrappers.BuildLeaderWorkerRole("worker").Obj()
			}
			parent := wrappers.BuildBasicRoleBasedGroup(name, "default").WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
			require.NoError(t, c.Create(ctx, parent))
			parent.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
			key := client.ObjectKey{Namespace: parent.Namespace, Name: parent.GetWorkloadName(&role)}
			bound, other := parent.GetServiceName(&role), key.Name
			initial := bound
			if name == "legacy" {
				initial = other
			}
			dispatch := func(writer client.Client) {
				r := reconciler.NewRoleInstanceSetReconciler(c.Scheme(), writer)
				require.NoError(t, r.Reconciler(ctx, parent, &parent.Spec.Roles[0], nil, "stable"))
			}
			dispatch(legacySetClient{Client: c, serviceName: initial})
			before := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, c.Get(ctx, key, before))
			require.Nil(t, before.Spec.SharedHeadlessService)
			owner := metav1.NewControllerRef(before, utils.GetRoleInstanceSetGVK())
			owner.Controller = nil
			create := func(serviceName string) *corev1.Service {
				svc := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: key.Namespace, OwnerReferences: []metav1.OwnerReference{*owner}},
					Spec:       corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone, PublishNotReadyAddresses: true, Selector: parent.GetCommonLabelsFromRole(&role)},
				}
				require.NoError(t, c.Create(ctx, svc, client.FieldOwner(utils.FieldManager)))
				return svc
			}
			leftover := create(other)
			var original *corev1.Service
			if name == "both" || name == "custom-both" {
				original = create(bound)
			}
			builder := discovery.NewConfigBuilder(c, parent, nil)
			checkDNS := func() {
				for _, build := range []func(context.Context) ([]byte, error){builder.Build, builder.BuildCompact} {
					data, err := build(ctx)
					require.NoError(t, err)
					require.Contains(t, string(data), "."+bound)
					require.NotContains(t, string(data), "."+other)
				}
			}
			checkDNS()
			dispatch(c)
			set := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, c.Get(ctx, key, set))
			require.NotNil(t, set.Spec.SharedHeadlessService)
			require.Equal(t, bound, set.Spec.SharedHeadlessService.Name)
			if name == "legacy" {
				require.Equal(t, other, before.Spec.RoleInstanceTemplate.Components[0].ServiceName)
				before.Spec.RoleInstanceTemplate.Components[0].ServiceName = bound
			}
			require.Equal(t, before.Spec.RoleInstanceTemplate, set.Spec.RoleInstanceTemplate)
			if original != nil {
				require.NoError(t, c.Delete(ctx, original))
			}
			checkDNS()
			require.NoError(t, services.Reconcile(ctx, set))
			got := &corev1.Service{}
			require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: bound}, got))
			require.True(t, metav1.IsControlledBy(got, set))
			require.Equal(t, set.Spec.SharedHeadlessService.Selector, got.Spec.Selector)
			dispatch(c)
			checkDNS()
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(leftover), got))
			require.Equal(t, leftover.ResourceVersion, got.ResourceVersion)
		})
	}
}

func customServicePattern(override string) workloadsv1alpha2.Pattern {
	return workloadsv1alpha2.Pattern{CustomComponentsPattern: &workloadsv1alpha2.CustomComponentsPattern{
		Components: []workloadsv1alpha2.InstanceComponent{
			{Name: "main", ServiceName: override, Template: wrappers.BuildBasicPodTemplateSpec()},
			{Name: "peer", Template: wrappers.BuildBasicPodTemplateSpec()},
		},
	}}
}

func TestSharedServiceSurvivesManagedFieldsCompaction(t *testing.T) {
	require.NoError(t, workloadsv1alpha2.AddToScheme(clientgoscheme.Scheme))
	c := newEnvtestClient(t)
	ctx := t.Context()
	adapter := reconciler.NewRoleInstanceSetReconciler(c.Scheme(), c)
	services := roleinstanceset.NewServiceReconciler(c, c)
	for _, name := range []string{"standalone", "custom"} {
		t.Run(name, func(t *testing.T) {
			role := wrappers.BuildStandaloneRole("worker").WithReplicas(2).Obj()
			parent := wrappers.BuildBasicRoleBasedGroup(name, "default").Obj()
			key := client.ObjectKey{Namespace: parent.Namespace, Name: parent.GetWorkloadName(&role)}
			sharedKey := client.ObjectKey{Namespace: parent.Namespace, Name: parent.GetServiceName(&role)}
			firstService := sharedKey.Name
			if name == "custom" {
				firstService = key.Name
				role.Pattern = customServicePattern(key.Name)
			}
			parent.Spec.Roles = []workloadsv1alpha2.RoleSpec{role}
			require.NoError(t, c.Create(ctx, parent))
			parent.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
			legacy := legacySetClient{Client: c, serviceName: firstService}
			old := reconciler.NewRoleInstanceSetReconciler(c.Scheme(), legacy)
			require.NoError(t, old.Reconciler(ctx, parent, &parent.Spec.Roles[0], nil, "stable"))

			// The first selective scale-down adds the binding under rbg/Update
			// while rbg/Apply still owns the unchanged components.
			parent.Spec.Roles[0].Replicas = ptr.To(int32(1))
			parent.Spec.Roles[0].Annotations = map[string]string{constants.ExcludedOrdinalsAnnotationKey: "1"}
			require.NoError(t, c.Update(ctx, parent))
			parent.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
			sync := func() error { return adapter.Reconciler(ctx, parent, &parent.Spec.Roles[0], nil, "stable") }
			require.NoError(t, sync())
			before := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, c.Get(ctx, key, before))
			rbgUpdate := func(e metav1.ManagedFieldsEntry) bool {
				return e.Manager == utils.FieldManager && e.Operation == metav1.ManagedFieldsOperationUpdate
			}
			require.True(t, slices.ContainsFunc(before.ManagedFields, rbgUpdate))
			require.NoError(t, services.Reconcile(ctx, before))
			shared := &corev1.Service{}
			require.NoError(t, c.Get(ctx, sharedKey, shared))
			builder := discovery.NewConfigBuilder(c, parent, nil)
			expected, err := builder.BuildCompact(ctx)
			require.NoError(t, err)

			// Independent metadata updates make the API server merge the oldest
			// Update owners. Use names that sort after rbg for same-second writes.
			after := before.DeepCopy()
			for i := range 12 {
				manager := fmt.Sprintf("writer-%d", i)
				patch := fmt.Sprintf(`{"metadata":{"annotations":{"%s":"value"}}}`, manager)
				require.NoError(t, c.Patch(ctx, after, client.RawPatch(types.MergePatchType, []byte(patch)), client.FieldOwner(manager)))
			}
			require.Equal(t, before.Generation, after.Generation)
			require.Equal(t, before.Spec, after.Spec)
			require.False(t, slices.ContainsFunc(after.ManagedFields, rbgUpdate), "the original Update manager must have been compacted")
			require.NoError(t, c.Delete(ctx, shared))
			actual, err := builder.BuildCompact(ctx)
			require.NoError(t, err)
			require.Equal(t, expected, actual)
			require.NoError(t, services.Reconcile(ctx, after))
			recreated := &corev1.Service{}
			require.NoError(t, c.Get(ctx, sharedKey, recreated))
			require.NotEqual(t, shared.UID, recreated.UID)
			require.True(t, metav1.IsControlledBy(recreated, after))
			require.NoError(t, sync())
			require.NoError(t, c.Get(ctx, key, after))
			require.Equal(t, before.Spec, after.Spec)
		})
	}
}

func TestCustomSharedServiceBinding(t *testing.T) {
	require.NoError(t, workloadsv1alpha2.AddToScheme(clientgoscheme.Scheme))
	c := newEnvtestClient(t)
	ctx := t.Context()
	r := reconciler.NewRoleInstanceSetReconciler(c.Scheme(), c)
	services := roleinstanceset.NewServiceReconciler(c, c)
	for _, name := range []string{"standalone", "leader-worker", "override-first", "peer-first", "only-override", "missing", "missing-only", "selective", "rebind"} {
		t.Run(name, func(t *testing.T) {
			role := wrappers.BuildStandaloneRole("worker").Obj()
			role.Pattern = customServicePattern(name + "-worker")
			components := role.CustomComponentsPattern.Components
			switch name {
			case "selective":
				role.Annotations = map[string]string{constants.ExcludedOrdinalsAnnotationKey: "1"}
			case "standalone", "only-override", "missing-only":
				role.CustomComponentsPattern.Components = components[:1]
			case "peer-first":
				components[0], components[1] = components[1], components[0]
			}
			parent := wrappers.BuildBasicRoleBasedGroup(name, "default").WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
			require.NoError(t, c.Create(ctx, parent))
			parent.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
			key := client.ObjectKey{Namespace: parent.Namespace, Name: parent.GetWorkloadName(&role)}
			external := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec:       corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
			}
			require.NoError(t, c.Create(ctx, external))
			require.NoError(t, r.Reconciler(ctx, parent, &parent.Spec.Roles[0], nil, "old"))
			set := &workloadsv1alpha2.RoleInstanceSet{}
			require.NoError(t, c.Get(ctx, key, set))
			require.NotNil(t, set.Spec.SharedHeadlessService)
			require.NoError(t, services.Reconcile(ctx, set))
			shared := &corev1.Service{}
			sharedKey := client.ObjectKey{Namespace: parent.Namespace, Name: parent.GetServiceName(&role)}
			require.NoError(t, c.Get(ctx, sharedKey, shared))

			if name == "rebind" {
				// An override does not transfer ownership, even after explicit re-delegation.
				saved := set.Spec.SharedHeadlessService
				set.Spec.SharedHeadlessService = nil
				require.NoError(t, c.Update(ctx, set))
				saved.Name = key.Name
				set.Spec.SharedHeadlessService = saved
				require.NoError(t, c.Update(ctx, set))
				err := r.Reconciler(ctx, parent, &parent.Spec.Roles[0], nil, "new")
				require.True(t, apierrors.IsInvalid(err), "%v", err)
				require.ErrorContains(t, err, "immutable")
				builder := discovery.NewConfigBuilder(c, parent, nil)
				for _, build := range []func(context.Context) ([]byte, error){builder.Build, builder.BuildCompact} {
					data, err := build(ctx)
					require.NoError(t, err)
					require.Contains(t, string(data), "."+sharedKey.Name)
					require.Contains(t, string(data), "."+external.Name)
				}
				require.ErrorIs(t, services.Reconcile(ctx, set), roleinstanceset.ErrSharedServiceConflict)
				got := &corev1.Service{}
				require.NoError(t, c.Get(ctx, key, got))
				require.Equal(t, external.ResourceVersion, got.ResourceVersion)
				require.NoError(t, c.Get(ctx, sharedKey, got))
				require.Equal(t, shared.ResourceVersion, got.ResourceVersion)
				return
			}
			old := parent.DeepCopy()
			next := &parent.Spec.Roles[0]
			switch name {
			case "standalone", "selective":
				*next = wrappers.BuildStandaloneRole(role.Name).WithAnnotations(role.Annotations).Obj()
			case "leader-worker":
				*next = wrappers.BuildLeaderWorkerRole(role.Name).Obj()
			default:
				// Simulate a pre-delegation set as the user removes the override.
				set.Spec.SharedHeadlessService = nil
				require.NoError(t, c.Update(ctx, set))
				shared.OwnerReferences[0].Controller = nil
				require.NoError(t, c.Update(ctx, shared))
				for i := range next.CustomComponentsPattern.Components {
					next.CustomComponentsPattern.Components[i].ServiceName = ""
				}
			}
			_, err := (&workloadsv1alpha2.RoleBasedGroupValidator{Client: c}).ValidateUpdate(ctx, old, parent)
			require.NoError(t, err)
			require.NoError(t, c.Update(ctx, parent))
			parent.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
			missing := name == "missing" || name == "missing-only"
			if missing || set.Spec.SharedHeadlessService != nil {
				require.NoError(t, c.Delete(ctx, shared))
			}
			builder := discovery.NewConfigBuilder(c, parent, nil)
			for _, build := range []func(context.Context) ([]byte, error){builder.Build, builder.BuildCompact} {
				data, err := build(ctx)
				require.NoError(t, err)
				require.Contains(t, string(data), "."+sharedKey.Name)
				require.NotContains(t, string(data), "."+external.Name)
			}
			if set.Spec.SharedHeadlessService != nil {
				require.NoError(t, services.Reconcile(ctx, set), "repair the previous delegation before dispatch")
				require.NoError(t, c.Get(ctx, sharedKey, shared))
				require.True(t, metav1.IsControlledBy(shared, set))
			}
			require.NoError(t, r.Reconciler(ctx, parent, &parent.Spec.Roles[0], nil, "new"))
			require.NoError(t, c.Get(ctx, key, set))
			require.NotNil(t, set.Spec.SharedHeadlessService)
			require.Equal(t, sharedKey.Name, set.Spec.SharedHeadlessService.Name)
			bindings := make(map[string]string)
			for _, component := range set.Spec.RoleInstanceTemplate.Components {
				bindings[component.Name] = component.ServiceName
			}
			switch name {
			case "standalone", "selective":
				require.Equal(t, map[string]string{"worker": sharedKey.Name}, bindings)
			case "leader-worker":
				require.Equal(t, map[string]string{"leader": sharedKey.Name, "worker": ""}, bindings)
			case "only-override", "missing-only":
				require.Equal(t, map[string]string{"main": sharedKey.Name}, bindings)
			default:
				require.Equal(t, map[string]string{"main": sharedKey.Name, "peer": sharedKey.Name}, bindings)
			}
			require.NoError(t, services.Reconcile(ctx, set))
			got := &corev1.Service{}
			require.NoError(t, c.Get(ctx, sharedKey, got))
			if missing {
				require.NotEqual(t, shared.UID, got.UID)
				require.True(t, metav1.IsControlledBy(got, set))
			} else {
				require.Equal(t, shared.UID, got.UID)
			}
			require.NoError(t, c.Get(ctx, key, got))
			require.Equal(t, external.ResourceVersion, got.ResourceVersion)
		})
	}
}

func newIndependentServiceEnvtest(t *testing.T) (client.Client, *workloadsv1alpha2.RoleInstanceSet) {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	crd := filepath.Join(filepath.Dir(file), "../../../../config/crd/bases/workloads.x-k8s.io_roleinstancesets.yaml")
	c := startEnvtest(t, &envtest.Environment{CRDDirectoryPaths: []string{crd}, ErrorIfCRDPathMissing: true})
	ctx := t.Context()
	identity := map[string]string{
		constants.GroupNameLabelKey: "example",
		constants.RoleNameLabelKey:  "worker",
		constants.GroupUIDLabelKey:  "example-uid",
	}
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "independent", Namespace: "default", Labels: identity,
			Annotations: map[string]string{"example.org/shared": "copied", "example.org/private": "set-only"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "example.org/v1", Kind: "Workload", Name: "parent", UID: "parent-uid", Controller: ptr.To(true),
			}},
		},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: identity},
			SharedHeadlessService: &workloadsv1alpha2.SharedHeadlessServiceSpec{
				Name:           "custom-dns",
				Selector:       map[string]string{constants.GroupNameLabelKey: "example", constants.RoleNameLabelKey: "worker"},
				AnnotationKeys: []string{"example.org/shared"},
				Annotations:    map[string]string{"example.org/empty": ""},
			},
		},
	}
	set.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "main", ServiceName: "user-managed"}}
	require.NoError(t, c.Create(ctx, set, client.FieldOwner("example-controller")))
	return c, set
}

func TestIndependentServiceDelegation(t *testing.T) {
	c, set := newIndependentServiceEnvtest(t)
	ctx := t.Context()
	services := roleinstanceset.NewServiceReconciler(c, c)
	require.NoError(t, services.Reconcile(ctx, set))
	key := client.ObjectKey{Namespace: set.Namespace, Name: "custom-dns"}
	old := &corev1.Service{}
	require.NoError(t, c.Get(ctx, key, old))
	require.True(t, metav1.IsControlledBy(old, set))
	require.Equal(t, set.Spec.SharedHeadlessService.Selector, old.Spec.Selector)
	require.Equal(t, map[string]string{
		"example.org/shared": "copied", "example.org/empty": "", constants.RoleSizeAnnotationKey: "1",
	}, old.Annotations)
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: set.Namespace, Name: "user-managed"}, &corev1.Service{})))

	change := set.DeepCopy()
	change.Spec.SharedHeadlessService.Name = "other-dns"
	err := c.Update(ctx, change)
	require.True(t, apierrors.IsInvalid(err), "%v", err)
	require.ErrorContains(t, err, "spec.sharedHeadlessService.name")

	// After revocation, a new delegation manages only the newly named Service.
	old.OwnerReferences[0].Controller = nil
	old.Labels = nil
	require.NoError(t, c.Update(ctx, old))
	saved := set.Spec.SharedHeadlessService
	set.Spec.SharedHeadlessService = nil
	require.NoError(t, c.Update(ctx, set))
	require.NoError(t, services.Reconcile(ctx, set))
	saved.Name = "other-dns"
	set.Spec.SharedHeadlessService = saved
	require.NoError(t, c.Update(ctx, set))
	require.NoError(t, services.Reconcile(ctx, set))
	got := &corev1.Service{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: set.Namespace, Name: "other-dns"}, got))
	require.True(t, metav1.IsControlledBy(got, set))
	require.NoError(t, c.Get(ctx, key, got))
	require.Equal(t, old.ResourceVersion, got.ResourceVersion)
}

type serviceWriteClient struct {
	client.Client
	beforeWrite func()
}

func (c serviceWriteClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.beforeWrite()
	return c.Client.Create(ctx, obj, opts...)
}

func (c serviceWriteClient) Apply(ctx context.Context, obj apiruntime.ApplyConfiguration, opts ...client.ApplyOption) error {
	c.beforeWrite()
	return c.Client.Apply(ctx, obj, opts...)
}

func TestSharedServiceReplacementBeforeWrite(t *testing.T) {
	for _, operation := range []string{"create", "apply"} {
		t.Run(operation, func(t *testing.T) {
			c, set := newIndependentServiceEnvtest(t)
			ctx := t.Context()
			key := client.ObjectKey{Namespace: set.Namespace, Name: set.Spec.SharedHeadlessService.Name}
			owned := &corev1.Service{}
			if operation == "apply" {
				require.NoError(t, roleinstanceset.NewServiceReconciler(c, c).Reconcile(ctx, set))
				require.NoError(t, c.Get(ctx, key, owned))
				require.True(t, metav1.IsControlledBy(owned, set))
				owned.Spec.Selector = map[string]string{"app": "drifted"}
				require.NoError(t, c.Update(ctx, owned))
			}

			// A non-controller owner allows an unguarded apply to take over the Service.
			foreign := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: key.Name, Namespace: key.Namespace,
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: workloadsv1alpha2.GroupVersion.String(), Kind: "RoleInstanceSet", Name: "other", UID: "other-uid",
					}},
					Labels:      map[string]string{"app": "other"},
					Annotations: map[string]string{"example.org/shared": "other"},
				},
				Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone, Selector: map[string]string{"app": "other"}},
			}
			writer := serviceWriteClient{Client: c, beforeWrite: func() {
				if operation == "apply" {
					require.NoError(t, c.Delete(ctx, owned))
				}
				require.NoError(t, c.Create(ctx, foreign))
			}}
			err := roleinstanceset.NewServiceReconciler(writer, c).Reconcile(ctx, set)
			require.NotEmpty(t, foreign.UID, "expected a Service write attempt")
			require.NotEqual(t, owned.UID, foreign.UID)
			got := &corev1.Service{}
			require.NoError(t, c.Get(ctx, key, got))
			require.Equal(t, foreign, got)
			if operation == "create" {
				require.True(t, apierrors.IsAlreadyExists(err), "%v", err)
			} else {
				require.True(t, apierrors.IsConflict(err), "%v", err)
			}
		})
	}
}

func TestSharedServiceRequiresUpdatedCRD(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../../../config/crd/bases")
	options := envtest.CRDInstallOptions{Paths: []string{dir}, ErrorIfPathMissing: true}
	require.NoError(t, envtest.ReadCRDFiles(&options))
	for _, crd := range options.CRDs {
		if crd.Spec.Names.Kind == "RoleInstanceSet" {
			for _, v := range crd.Spec.Versions {
				fields := v.Schema.OpenAPIV3Schema.Properties["spec"].Properties
				require.Contains(t, fields, "sharedHeadlessService")
				delete(fields, "sharedHeadlessService")
			}
		}
	}
	c := startEnvtest(t, &envtest.Environment{CRDs: options.CRDs})
	for _, name := range []string{"ordinary", "selective"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			role := wrappers.BuildStandaloneRole("worker").Obj()
			if name == "selective" {
				role.Annotations = map[string]string{constants.ExcludedOrdinalsAnnotationKey: "1"}
			}
			parent := wrappers.BuildBasicRoleBasedGroup(name, "default").WithRoles([]workloadsv1alpha2.RoleSpec{role}).Obj()
			require.NoError(t, c.Create(ctx, parent))
			parent.SetGroupVersionKind(workloadsv1alpha2.GroupVersion.WithKind("RoleBasedGroup"))
			r := reconciler.NewRoleInstanceSetReconciler(c.Scheme(), c)
			sync := func() error { return r.Reconciler(ctx, parent, &parent.Spec.Roles[0], nil, "stable") }
			key := client.ObjectKey{Namespace: parent.Namespace, Name: parent.GetWorkloadName(&role)}
			require.ErrorContains(t, sync(), "spec.sharedHeadlessService")
			got := &workloadsv1alpha2.RoleInstanceSet{}
			require.True(t, apierrors.IsNotFound(c.Get(ctx, key, got)))

			// An update must not overwrite an existing set with a pruned target either.
			old := &workloadsv1alpha2.RoleInstanceSet{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: parent.GetCommonLabelsFromRole(&role)},
				Spec:       workloadsv1alpha2.RoleInstanceSetSpec{Replicas: ptr.To(int32(1))},
			}
			require.NoError(t, c.Create(ctx, old))
			require.ErrorContains(t, sync(), "spec.sharedHeadlessService")
			require.NoError(t, c.Get(ctx, key, got))
			require.Equal(t, old.ResourceVersion, got.ResourceVersion)
			require.Equal(t, old.Spec, got.Spec)
		})
	}
}
