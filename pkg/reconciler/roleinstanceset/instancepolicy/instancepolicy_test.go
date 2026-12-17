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

func TestSyncUpdatePolicyAnnotation(t *testing.T) {
	stamp := &workloadsv1alpha2.RoleInstanceUpdatePolicy{
		Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
	}
	graceOnly := &workloadsv1alpha2.RoleInstanceUpdatePolicy{
		Type:                workloadsv1alpha2.RoleInstanceUpdatePolicyInPlaceIfPossible,
		InPlaceUpdatePolicy: &workloadsv1alpha2.RoleInstanceInPlaceUpdatePolicy{GracePeriodSeconds: 30},
	}

	t.Run("recreate policy stamps the carrier", func(t *testing.T) {
		instance := &workloadsv1alpha2.RoleInstance{}
		SyncUpdatePolicyAnnotation(instance, stamp)
		if got := instance.Annotations[constants.RoleInstanceUpdatePolicyAnnotationKey]; got != "RecreatePod" {
			t.Fatalf("carrier annotation = %q, want RecreatePod", got)
		}
	})

	t.Run("non-recreate policies remove the carrier", func(t *testing.T) {
		for _, policy := range []*workloadsv1alpha2.RoleInstanceUpdatePolicy{graceOnly, nil} {
			instance := &workloadsv1alpha2.RoleInstance{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
					constants.RoleInstanceUpdatePolicyAnnotationKey: "RecreatePod",
				}},
			}
			SyncUpdatePolicyAnnotation(instance, policy)
			if _, exists := instance.Annotations[constants.RoleInstanceUpdatePolicyAnnotationKey]; exists {
				t.Fatalf("carrier annotation must be removed for policy %+v", policy)
			}
		}
	})
}

func TestEffectiveUpdatePolicy(t *testing.T) {
	specPolicy := &workloadsv1alpha2.RoleInstanceUpdatePolicy{
		Type:                workloadsv1alpha2.RoleInstanceUpdatePolicyInPlaceIfPossible,
		InPlaceUpdatePolicy: &workloadsv1alpha2.RoleInstanceInPlaceUpdatePolicy{GracePeriodSeconds: 30},
	}
	carrierInstance := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			constants.RoleInstanceUpdatePolicyAnnotationKey: "RecreatePod",
		}},
	}

	t.Run("spec snapshot wins", func(t *testing.T) {
		instance := carrierInstance.DeepCopy()
		instance.Spec.UpdatePolicy = specPolicy
		if got := EffectiveUpdatePolicy(instance); !reflect.DeepEqual(got, *specPolicy) {
			t.Fatalf("effective policy = %+v, want %+v", got, *specPolicy)
		}
	})

	t.Run("annotation carrier covers a pruned spec field", func(t *testing.T) {
		if got := EffectiveUpdatePolicy(carrierInstance); !got.RecreatesPods() {
			t.Fatalf("carrier must restore the RecreatePod behavior, got %+v", got)
		}
	})

	t.Run("empty object keeps the default", func(t *testing.T) {
		if got := EffectiveUpdatePolicy(&workloadsv1alpha2.RoleInstance{}); got.Type != "" && got.RecreatesPods() {
			t.Fatalf("empty instance must keep the default behavior, got %+v", got)
		}
	})
}

func TestSyncStrategyGraceAnnotation(t *testing.T) {
	grace := int32(30)

	t.Run("stamps the strategy grace period", func(t *testing.T) {
		instance := &workloadsv1alpha2.RoleInstance{}
		SyncStrategyGraceAnnotation(instance, &workloadsv1alpha2.RoleInstanceSetUpdateStrategy{
			InPlaceUpdateStrategy: &workloadsv1alpha2.RoleInstanceSetInPlaceUpdateStrategy{GracePeriodSeconds: grace},
		})
		if got := instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey]; got != "30" {
			t.Fatalf("grace annotation = %q, want 30", got)
		}
	})

	t.Run("direct set without strategy grace keeps the set-owned value", func(t *testing.T) {
		instance := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			constants.RoleInplaceUpdateGracePeriodSecondsKey: "45",
		}}}
		SyncStrategyGraceAnnotation(instance, &workloadsv1alpha2.RoleInstanceSetUpdateStrategy{})
		if got := instance.Annotations[constants.RoleInplaceUpdateGracePeriodSecondsKey]; got != "45" {
			t.Fatalf("an RBG-rendered set annotation must never be removed, got %q", got)
		}
	})

	t.Run("nil strategy is a no-op", func(t *testing.T) {
		instance := &workloadsv1alpha2.RoleInstance{}
		SyncStrategyGraceAnnotation(instance, nil)
		if len(instance.Annotations) != 0 {
			t.Fatalf("nil strategy must not stamp anything, got %v", instance.Annotations)
		}
	})
}
