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

package instancepolicy

import (
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

func TestRenderUpdatePolicy(t *testing.T) {
	grace := int32(30)
	tests := []struct {
		name     string
		strategy *workloadsv1alpha2.RoleInstanceSetUpdateStrategy
		want     *workloadsv1alpha2.RoleInstanceUpdatePolicy
	}{
		{
			name:     "nil strategy keeps the policy unset",
			strategy: nil,
			want:     nil,
		},
		{
			name:     "default strategy keeps the policy unset",
			strategy: &workloadsv1alpha2.RoleInstanceSetUpdateStrategy{},
			want:     nil,
		},
		{
			name:     "RecreatePod stamps the recreate policy",
			strategy: &workloadsv1alpha2.RoleInstanceSetUpdateStrategy{Type: workloadsv1alpha2.RecreatePodUpdateStrategyType},
			want: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
			},
		},
		{
			name: "grace period stamps the in-place policy",
			strategy: &workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type:                  workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType,
				InPlaceUpdateStrategy: &workloadsv1alpha2.RoleInstanceSetInPlaceUpdateStrategy{GracePeriodSeconds: grace},
			},
			want: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type:                workloadsv1alpha2.RoleInstanceUpdatePolicyInPlaceIfPossible,
				InPlaceUpdatePolicy: &workloadsv1alpha2.RoleInstanceInPlaceUpdatePolicy{GracePeriodSeconds: grace},
			},
		},
		{
			name: "RecreatePod with grace period carries both",
			strategy: &workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
				Type:                  workloadsv1alpha2.RecreatePodUpdateStrategyType,
				InPlaceUpdateStrategy: &workloadsv1alpha2.RoleInstanceSetInPlaceUpdateStrategy{GracePeriodSeconds: grace},
			},
			want: &workloadsv1alpha2.RoleInstanceUpdatePolicy{
				Type:                workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
				InPlaceUpdatePolicy: &workloadsv1alpha2.RoleInstanceInPlaceUpdatePolicy{GracePeriodSeconds: grace},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RenderUpdatePolicy(tt.strategy)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("RenderUpdatePolicy() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSyncSetOwnedAnnotations(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
		Name:      "s-0",
		Namespace: "default",
		Annotations: map[string]string{
			constants.RoleInstanceGangSchedulingAnnotationKey: "true",
			constants.RoleInplaceUpdateGracePeriodSecondsKey:  "30",
			"user-annotation": "keep",
		},
	}}
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Name:      "s",
		Namespace: "default",
		Annotations: map[string]string{
			constants.RoleInplaceSchedulingAnnotationKey: "true",
		},
	}}

	SyncSetOwnedAnnotations(instance, set)

	if instance.Annotations[constants.RoleInstanceGangSchedulingAnnotationKey] != "" {
		t.Fatal("annotation removed from the set must be removed from the instance")
	}
	if instance.Annotations[constants.RoleInplaceSchedulingAnnotationKey] != "true" {
		t.Fatal("annotation present on the set must be copied to the instance")
	}
	if instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey] != "" {
		t.Fatal("grace-period annotation removed from the set must be removed from the instance")
	}
	if instance.Annotations["user-annotation"] != "keep" {
		t.Fatal("annotations outside the set-owned set must be preserved")
	}
}

func TestSyncOwnerUIDLabel(t *testing.T) {
	instance := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
		Name:      "s-0",
		Namespace: "default",
		Labels: map[string]string{
			"user-label":                  "keep",
			constants.RBGOwnerUIDLabelKey: "rbg-old",
		},
	}}
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Name:      "s",
		Namespace: "default",
		Labels: map[string]string{
			constants.RBGOwnerUIDLabelKey: "rbg-uid-1",
		},
	}}

	SyncOwnerUIDLabel(instance, set)

	if instance.Labels[constants.RBGOwnerUIDLabelKey] != "rbg-uid-1" {
		t.Fatal("the owner-UID label present on the set must be copied to the instance")
	}
	if instance.Labels["user-label"] != "keep" {
		t.Fatal("labels outside the set-owned set must be preserved")
	}

	set.Labels = nil
	SyncOwnerUIDLabel(instance, set)
	if _, ok := instance.Labels[constants.RBGOwnerUIDLabelKey]; ok {
		t.Fatal("the owner-UID label removed from the set must be removed from the instance")
	}
}

func TestCanReuseForUpdate(t *testing.T) {
	set := &workloadsv1alpha2.RoleInstanceSet{}
	instance := &workloadsv1alpha2.RoleInstance{}
	instance.Labels = map[string]string{constants.RoleTypeLabelKey: string(constants.ComponentsTemplateType)}
	if !CanReuseForUpdate(set, instance) {
		t.Fatal("an absent role type defaults to Components")
	}
	set.Spec.UpdateStrategy.Type = workloadsv1alpha2.RecreatePodUpdateStrategyType
	set.Labels = map[string]string{constants.RoleTypeLabelKey: string(constants.PodTemplateTemplateType)}
	if CanReuseForUpdate(set, instance) {
		t.Fatal("a different Pod naming scheme requires replacement even for one worker")
	}
	instance.Labels = set.Labels
	set.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceSetLifecycle{}
	if CanReuseForUpdate(set, instance) {
		t.Fatal("RecreatePod with lifecycle hooks requires replacement")
	}
	set.Spec.UpdateStrategy.Type = workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType
	if !CanReuseForUpdate(set, instance) {
		t.Fatal("InPlaceIfPossible supports lifecycle hooks")
	}
}
