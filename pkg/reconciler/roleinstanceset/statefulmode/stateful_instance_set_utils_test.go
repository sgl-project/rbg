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

package statefulmode

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// TestNewVersionedInstanceIdentityIsPerOrdinal covers the instances of one set being
// built in a single reconcile: each must carry its own ordinal in its pod template,
// and the set's template must come out of it with no identity at all.
//
// Every instance is built before anything is asserted. Checking one right after
// constructing it would pass even on a shared template, which is only clobbered once
// the next ordinal is built.
func TestNewVersionedInstanceIdentityIsPerOrdinal(t *testing.T) {
	set := newRevisionTestSet("nginx:1.0")

	const replicas = 2
	instances := make([]*workloadsv1alpha2.RoleInstance, replicas)
	for ordinal := range instances {
		instances[ordinal] = newVersionedInstance(set, set, "current-rev", "update-rev", ordinal, ordinal)
	}

	for ordinal, instance := range instances {
		labels := instance.Spec.Components[0].Template.Labels

		wantName := "test-set-" + strconv.Itoa(ordinal)
		if got := labels[apps.StatefulSetPodNameLabel]; got != wantName {
			t.Errorf("ordinal %d: pod template %s is %q, expected %q",
				ordinal, apps.StatefulSetPodNameLabel, got, wantName)
		}
		wantIndex := strconv.Itoa(ordinal)
		if got := labels[constants.RoleInstanceIndexLabelKey]; got != wantIndex {
			t.Errorf("ordinal %d: pod template %s is %q, expected %q",
				ordinal, constants.RoleInstanceIndexLabelKey, got, wantIndex)
		}
	}

	setLabels := set.Spec.RoleInstanceTemplate.Components[0].Template.Labels
	for _, key := range []string{apps.StatefulSetPodNameLabel, constants.RoleInstanceIndexLabelKey} {
		if value, found := setLabels[key]; found {
			t.Errorf("the set's shared template was given %s=%q, which belongs to one ordinal only",
				key, value)
		}
	}
}

func TestRolloutReplacementStateActive(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*workloadsv1alpha2.RoleInstanceSet, *workloadsv1alpha2.RoleInstance)
		active bool
	}{
		{name: "unready replacement", active: true},
		{name: "old revision", active: true, change: func(_ *workloadsv1alpha2.RoleInstanceSet, inst *workloadsv1alpha2.RoleInstance) {
			inst.Labels[apps.ControllerRevisionHashLabelKey] = testOldRev
		}},
		{name: "terminating replacement", active: true, change: func(_ *workloadsv1alpha2.RoleInstanceSet, inst *workloadsv1alpha2.RoleInstance) {
			withTerminating(inst)
		}},
		{name: "generation not observed", active: true, change: func(_ *workloadsv1alpha2.RoleInstanceSet, inst *workloadsv1alpha2.RoleInstance) {
			inst.Status.Conditions[0].Status = "True"
			inst.Generation = 2
		}},
		{name: "replacement converged", change: func(_ *workloadsv1alpha2.RoleInstanceSet, inst *workloadsv1alpha2.RoleInstance) {
			inst.Status.Conditions[0].Status = "True"
			inst.Generation = 2
			inst.Status.ObservedGeneration = 2
		}},
		{name: "revision superseded", change: func(set *workloadsv1alpha2.RoleInstanceSet, _ *workloadsv1alpha2.RoleInstance) {
			set.Status.RolloutReplacementState.UpdateRevision = testOldRev
		}},
		{name: "scale up preserves protection", active: true, change: func(set *workloadsv1alpha2.RoleInstanceSet, _ *workloadsv1alpha2.RoleInstance) {
			set.Spec.Replicas = ptr.To[int32](2)
		}},
		{name: "partition excludes replacement", change: func(set *workloadsv1alpha2.RoleInstanceSet, _ *workloadsv1alpha2.RoleInstance) {
			set.Spec.UpdateStrategy.Partition = ptr.To(intstrutil.FromInt32(1))
		}},
		{name: "pause preserves protection", active: true, change: func(set *workloadsv1alpha2.RoleInstanceSet, _ *workloadsv1alpha2.RoleInstance) {
			set.Spec.UpdateStrategy.Paused = true
			set.Generation++
		}},
		{name: "no state on recreated set", change: func(set *workloadsv1alpha2.RoleInstanceSet, _ *workloadsv1alpha2.RoleInstance) {
			set.UID = "recreated-set"
			set.Status = workloadsv1alpha2.RoleInstanceSetStatus{}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set := buildSet("replacement", 1, nil, nil)
			set.Status.RolloutReplacementState = &workloadsv1alpha2.RolloutReplacementState{UpdateRevision: testUpdateRev, Replicas: 1}
			instance := buildInst(set.Name, 0, testUpdateRev, false, true)
			if tt.change != nil {
				tt.change(set, instance)
			}
			partition, err := computePartition(set)
			if err != nil {
				t.Fatal(err)
			}
			before := set.DeepCopy()
			if got := rolloutReplacementStateActive(set, []*workloadsv1alpha2.RoleInstance{instance}, partition, int(*set.Spec.Replicas), testUpdateRev); got != tt.active {
				t.Fatalf("active=%v, want %v", got, tt.active)
			}
			if !reflect.DeepEqual(set, before) {
				t.Fatal("observation mutated the informer snapshot")
			}
		})
	}
}

func TestRolloutReplacementStateRangeChanges(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		oldPartition, oldCount int32
		partition, replicas    int
		unreadyOrdinal         int
		missing                bool
		active                 bool
	}{
		{name: "lower partition protects overlapping replacement", oldPartition: 1, oldCount: 3, partition: 0, replicas: 3, unreadyOrdinal: 1, active: true},
		{name: "lower partition conservatively protects newly eligible members", oldPartition: 1, oldCount: 3, partition: 0, replicas: 3, unreadyOrdinal: 0, active: true},
		{name: "raise partition protects overlapping replacement", oldCount: 3, partition: 1, replicas: 3, unreadyOrdinal: 2, active: true},
		{name: "raise partition excludes completed update range", oldCount: 3, partition: 1, replicas: 3, unreadyOrdinal: 0},
		{name: "scale down protects remaining replacement", oldCount: 3, replicas: 2, unreadyOrdinal: 1, active: true},
		{name: "scale down protects missing replacement", oldCount: 3, replicas: 2, unreadyOrdinal: 1, missing: true, active: true},
		{name: "scale down excludes removed replacement", oldCount: 3, replicas: 2, unreadyOrdinal: 2},
		{name: "scale up protects original replacement", oldCount: 2, replicas: 3, unreadyOrdinal: 1, active: true},
		{name: "scale up conservatively protects new members", oldCount: 2, replicas: 3, unreadyOrdinal: 2, active: true},
		{name: "current range above recorded bounds remains protected", oldCount: 2, partition: 2, replicas: 3, unreadyOrdinal: 2, active: true},
		{name: "current range below recorded bounds remains protected", oldPartition: 2, oldCount: 3, replicas: 2, unreadyOrdinal: 0, active: true},
		{name: "scale to zero ends protection", oldCount: 3, unreadyOrdinal: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set := buildSet("scope", int32(tt.replicas), nil, nil)
			set.Status.RolloutReplacementState = &workloadsv1alpha2.RolloutReplacementState{
				UpdateRevision: testUpdateRev,
				Partition:      tt.oldPartition,
				Replicas:       tt.oldCount,
			}
			before := set.DeepCopy()
			instances := make([]*workloadsv1alpha2.RoleInstance, max(tt.replicas, int(tt.oldCount)))
			for ordinal := range instances {
				instances[ordinal] = buildInst(set.Name, ordinal, testUpdateRev, ordinal != tt.unreadyOrdinal, true)
			}
			if tt.missing {
				instances[tt.unreadyOrdinal] = nil
			}
			if got := rolloutReplacementStateActive(set, instances, tt.partition, tt.replicas, testUpdateRev); got != tt.active {
				t.Fatalf("active=%v, want %v", got, tt.active)
			}
			if !reflect.DeepEqual(set, before) {
				t.Fatal("observation changed the persisted replacement scope")
			}
		})
	}
}

func TestReplacementScopeRetainsFormerBaseAsSurgeAfterScaleDown(t *testing.T) {
	set := buildSet("scale-down", 2, ptr.To(intstrutil.FromInt32(1)), ptr.To(intstrutil.FromInt32(0)))
	set.Status.RolloutReplacementState = &workloadsv1alpha2.RolloutReplacementState{UpdateRevision: testUpdateRev, Replicas: 3}
	instances := []*workloadsv1alpha2.RoleInstance{
		buildInst(set.Name, 0, testUpdateRev, true, true),
		buildInst(set.Name, 1, testUpdateRev, false, true),
		buildInst(set.Name, 2, testUpdateRev, true, true),
		buildInst(set.Name, 3, testUpdateRev, true, true),
	}
	active := rolloutReplacementStateActive(set, instances, 0, 2, testUpdateRev)
	topo, err := computeTopology(set, instances, testUpdateRev, testUpdateRev, active)
	if err != nil {
		t.Fatal(err)
	}
	if !topo.inRollout || topo.endOrdinal != 3 {
		t.Fatalf("topology=%+v, want ordinal 2 retained as surge and ordinal 3 condemned", topo)
	}
	instances[1].Status.Conditions[0].Status = "True"
	active = rolloutReplacementStateActive(set, instances, 0, 2, testUpdateRev)
	topo, err = computeTopology(set, instances, testUpdateRev, testUpdateRev, active)
	if err != nil {
		t.Fatal(err)
	}
	if topo.inRollout || topo.endOrdinal != 2 {
		t.Fatalf("topology=%+v, want surge released after remaining replacement is ready", topo)
	}
}

// TestStatefulPartitionPercentRoundsUp pins a percentage partition to the
// rounding the API documents ("rounding up"), which the stateless mode and the
// RoleBasedGroup controller already use. Rounding down held back fewer old
// instances than asked for: "10%" of 5 resolved to 0 and updated all of them.
func TestStatefulPartitionPercentRoundsUp(t *testing.T) {
	for _, tt := range []struct {
		replicas  int32
		partition intstrutil.IntOrString
		want      int
	}{
		{replicas: 5, partition: intstrutil.FromString("10%"), want: 1},
		{replicas: 3, partition: intstrutil.FromString("50%"), want: 2},
		{replicas: 4, partition: intstrutil.FromString("50%"), want: 2},
		{replicas: 3, partition: intstrutil.FromString("0%"), want: 0},
		{replicas: 3, partition: intstrutil.FromString("99%"), want: 2},
		{replicas: 3, partition: intstrutil.FromString("100%"), want: 3},
		{replicas: 3, partition: intstrutil.FromInt32(2), want: 2},
		{replicas: 3, partition: intstrutil.FromInt32(7), want: 3},
	} {
		t.Run(fmt.Sprintf("%s of %d", tt.partition.String(), tt.replicas), func(t *testing.T) {
			set := newRevisionTestSet("nginx:1.0")
			set.Spec.Replicas = ptr.To(tt.replicas)
			set.Spec.UpdateStrategy.Partition = ptr.To(tt.partition)

			got, err := computePartition(set)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("computePartition = %d, want %d", got, tt.want)
			}

			for position := 0; position < int(tt.replicas); position++ {
				instance := newVersionedInstance(set, set, "current-rev", "update-rev", position, position)
				want := "update-rev"
				if position < tt.want {
					want = "current-rev"
				}
				if rev := instance.Labels[apps.ControllerRevisionHashLabelKey]; rev != want {
					t.Errorf("position %d built at revision %q, want %q", position, rev, want)
				}
			}
		})
	}
}

func TestInstanceUpdatePolicyFromStrategy(t *testing.T) {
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
			got := instanceUpdatePolicyFromStrategy(tt.strategy)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("instanceUpdatePolicyFromStrategy() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRevisionChangesComponentShape(t *testing.T) {
	// Each entry is "name" or "name:size"; duplicated names are valid input
	// for the comparison even though the API rejects them.
	template := func(entries []string) workloadsv1alpha2.RoleInstanceTemplate {
		components := make([]workloadsv1alpha2.RoleInstanceComponent, 0, len(entries))
		for _, entry := range entries {
			name, size, _ := strings.Cut(entry, ":")
			if size == "" {
				size = "1"
			}
			parsed, err := strconv.Atoi(size)
			require.NoError(t, err)
			s := int32(parsed)
			components = append(components, workloadsv1alpha2.RoleInstanceComponent{Name: name, Size: &s})
		}
		return workloadsv1alpha2.RoleInstanceTemplate{
			RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{Components: components},
		}
	}
	makeRev := func(t *testing.T, tmpl workloadsv1alpha2.RoleInstanceTemplate) *apps.ControllerRevision {
		data, err := json.Marshal(map[string]any{
			"spec": map[string]any{
				"roleInstanceTemplate": tmpl,
			},
		})
		require.NoError(t, err)
		return &apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: "rev"}, Data: runtime.RawExtension{Raw: data}}
	}

	tests := []struct {
		name          string
		oldComponents []string
		newComponents []string
		want          bool
	}{
		{name: "same shape", oldComponents: []string{"a"}, newComponents: []string{"a"}, want: false},
		{name: "size change", oldComponents: []string{"a:1"}, newComponents: []string{"a:2"}, want: true},
		{name: "component added", oldComponents: []string{"a"}, newComponents: []string{"a", "b"}, want: true},
		{name: "component removed", oldComponents: []string{"a", "b"}, newComponents: []string{"a"}, want: true},
		{name: "duplicated new name replacing a component", oldComponents: []string{"a", "b"}, newComponents: []string{"a", "a"}, want: true},
		{name: "duplicated old name", oldComponents: []string{"a", "a"}, newComponents: []string{"a", "b"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var oldRev, newRev *apps.ControllerRevision
			if tt.oldComponents != nil {
				oldRev = makeRev(t, template(tt.oldComponents))
			}
			newRev = makeRev(t, template(tt.newComponents))
			if got := revisionChangesComponentShape(oldRev, newRev); got != tt.want {
				t.Fatalf("revisionChangesComponentShape() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSyncSetOwnedInstanceAnnotations(t *testing.T) {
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

	syncSetOwnedInstanceAnnotations(instance, set)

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
