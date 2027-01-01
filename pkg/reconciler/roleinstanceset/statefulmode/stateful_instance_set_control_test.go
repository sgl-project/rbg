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
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	sigsclient "sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	instancelisters "sigs.k8s.io/rbgs/client-go/listers/workloads/v1alpha2"
	instanceinplace "sigs.k8s.io/rbgs/pkg/inplace/instance/inplaceupdate"
)

func TestTruncateHistoryKeepsLiveInstanceRevision(t *testing.T) {
	limit := int32(0)
	set := &workloadsv1alpha2.RoleInstanceSet{
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			RevisionHistoryLimit: &limit,
		},
	}
	revisions := []*apps.ControllerRevision{
		newStatefulRevision("rev-1", 1),
		newStatefulRevision("rev-2", 2),
		newStatefulRevision("rev-3", 3),
	}
	instances := []*workloadsv1alpha2.RoleInstance{
		{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					apps.ControllerRevisionHashLabelKey: "rev-1",
				},
			},
		},
	}
	history := &fakeStatefulHistory{}
	control := &defaultStatefulInstanceSetControl{controllerHistory: history}

	err := control.truncateHistory(set, instances, revisions, revisions[1], revisions[2])
	if err != nil {
		t.Fatalf("truncateHistory() error = %v", err)
	}

	if len(history.deleted) != 0 {
		t.Fatalf("deleted revisions = %v, want none", history.deleted)
	}
}

func TestTruncateHistoryUsesDefaultLimitWhenRevisionHistoryLimitIsNil(t *testing.T) {
	set := &workloadsv1alpha2.RoleInstanceSet{}
	revisions := make([]*apps.ControllerRevision, 0, 13)
	for i := 1; i <= 13; i++ {
		revisions = append(revisions, newStatefulRevision(fmt.Sprintf("rev-%d", i), int64(i)))
	}

	history := &fakeStatefulHistory{}
	control := &defaultStatefulInstanceSetControl{controllerHistory: history}

	err := control.truncateHistory(set, nil, revisions, revisions[11], revisions[12])
	if err != nil {
		t.Fatalf("truncateHistory() error = %v", err)
	}

	want := []string{"rev-1"}
	if len(history.deleted) != len(want) {
		t.Fatalf("deleted revisions = %v, want %v", history.deleted, want)
	}
	for i := range want {
		if history.deleted[i] != want[i] {
			t.Fatalf("deleted[%d] = %q, want %q", i, history.deleted[i], want[i])
		}
	}
}

func TestReusedSurgeRequiresObservedUpdate(t *testing.T) {
	set := buildSet("surge", 1, nil, nil)
	surge := buildInst(set.Name, 1, testUpdateRev, true, true)
	surge.Generation = 2
	surge.Status.ObservedGeneration = 1
	surge.Spec.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker", Size: ptr.To[int32](1)}}
	surge.Status.ComponentStatuses = []workloadsv1alpha2.RoleInstanceComponentStatus{{Name: "worker", UpdatedReplicas: 1}}
	count := func() int {
		return countAvailableSurge(set, []*workloadsv1alpha2.RoleInstance{nil, surge}, topology{surgeStart: 1, endOrdinal: 2}, testUpdateRev)
	}
	require.Zero(t, count())
	surge.Status.ObservedGeneration = 2
	surge.Status.ComponentStatuses[0].UpdatedReplicas = 0
	require.Zero(t, count())
	surge.Status.ComponentStatuses[0].UpdatedReplicas = 1
	require.Equal(t, 1, count())
}

func TestReplacementWaitsForSharedPort(t *testing.T) {
	set := buildSet("ports", 1, nil, nil)
	set.Spec.UpdateStrategy.Type = workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType
	set.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker"}}
	set.Spec.RoleInstanceTemplate.Components[0].Template.Annotations = map[string]string{
		"rolebasedgroup.workloads.x-k8s.io/port-allocator": `{"allocations":[{"name":"http","env":"HTTP"},{"name":"rpc","scope":"RoleScoped","env":"RPC"}]}`,
	}
	manager := &fakeInstanceObjectManager{}
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(manager, record.NewFakeRecorder(10)),
		inplaceControl:  &fakeInplaceControl{},
	}
	target := buildInst(set.Name, 0, testOldRev, true, true)
	old, next := newStatefulRevision(testOldRev, 1), newStatefulRevision(testUpdateRev, 2)
	apply := func() error {
		_, err := control.applyTargetUpdate(context.Background(), set, &workloadsv1alpha2.RoleInstanceSetStatus{},
			target, old, next, []*apps.ControllerRevision{old, next}, false, false)
		return err
	}
	require.ErrorContains(t, apply(), "worker.rpc")
	require.Empty(t, manager.deleted)
	// A pre-delete hook can drain the target before applyTargetUpdate runs.
	hooked := set.DeepCopy()
	hooked.Spec.UpdateStrategy.Type = workloadsv1alpha2.RecreatePodUpdateStrategyType
	hooked.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceSetLifecycle{
		PreDelete: &workloadsv1alpha2.RoleInstanceSetLifecycleHook{MarkNotReady: true},
	}
	instances := []*workloadsv1alpha2.RoleInstance{target}
	_, err := control.progressUpdate(context.Background(), hooked, &workloadsv1alpha2.RoleInstanceSetStatus{},
		old, next, []*apps.ControllerRevision{old, next}, instances, instances, 0,
		topology{replicas: 1, endOrdinal: 1, surgeStart: 1, maxUnavailable: 1})
	require.ErrorContains(t, err, "worker.rpc")
	require.Empty(t, manager.deleted)
	require.True(t, isHealthy(target))

	set.Annotations = map[string]string{"worker.rpc": "31000"}
	require.NoError(t, apply())
	require.Contains(t, manager.deleted, target.Name)
}

func newStatefulRevision(name string, revision int64) *apps.ControllerRevision {
	return &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Revision:   revision,
	}
}

type fakeStatefulHistory struct {
	deleted []string
}

func (f *fakeStatefulHistory) ListControllerRevisions(metav1.Object, labels.Selector) ([]*apps.ControllerRevision, error) {
	return nil, nil
}

func (f *fakeStatefulHistory) CreateControllerRevision(metav1.Object, *apps.ControllerRevision, *int32) (*apps.ControllerRevision, error) {
	return nil, nil
}

func (f *fakeStatefulHistory) DeleteControllerRevision(revision *apps.ControllerRevision) error {
	f.deleted = append(f.deleted, revision.Name)
	return nil
}

func (f *fakeStatefulHistory) UpdateControllerRevision(*apps.ControllerRevision, int64) (*apps.ControllerRevision, error) {
	return nil, nil
}

func (f *fakeStatefulHistory) AdoptControllerRevision(metav1.Object, schema.GroupVersionKind, *apps.ControllerRevision) (*apps.ControllerRevision, error) {
	return nil, nil
}

func (f *fakeStatefulHistory) ReleaseControllerRevision(metav1.Object, *apps.ControllerRevision) (*apps.ControllerRevision, error) {
	return nil, nil
}

const (
	testOldRev    = "old-rev"
	testUpdateRev = "update-rev"
)

// buildSet constructs a minimal RoleInstanceSet useful for topology /
// progressUpdate tests.
func buildSet(name string, replicas int32, surge, unavail *intstrutil.IntOrString) *workloadsv1alpha2.RoleInstanceSet {
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Replicas: ptr.To(replicas),
		},
	}
	if surge != nil {
		set.Spec.UpdateStrategy.MaxSurge = surge
	}
	if unavail != nil {
		set.Spec.UpdateStrategy.MaxUnavailable = unavail
	}
	return set
}

// buildInst returns a RoleInstance at given ord, revision, and Ready cond.
// `ready=true` sets RoleInstanceReady=True; otherwise condition is False.
// `created=true` sets a UID so isCreated returns true.
func buildInst(setName string, ord int, rev string, ready, created bool) *workloadsv1alpha2.RoleInstance {
	inst := &workloadsv1alpha2.RoleInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%d", setName, ord),
			Namespace: "default",
			Labels: map[string]string{
				apps.ControllerRevisionHashLabelKey: rev,
			},
		},
	}
	if created {
		// Unique per (setName, ord) so the time-gate map (keyed on UID) does
		// not collapse all test instances onto a single entry.
		inst.UID = types.UID(fmt.Sprintf("uid-%s-%d", setName, ord))
	}
	cond := workloadsv1alpha2.RoleInstanceCondition{
		Type:               workloadsv1alpha2.RoleInstanceReady,
		Status:             v1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
	}
	if ready {
		cond.Status = v1.ConditionTrue
	}
	inst.Status.Conditions = []workloadsv1alpha2.RoleInstanceCondition{cond}
	return inst
}

// withTerminating marks the instance as terminating (DeletionTimestamp set).
func withTerminating(inst *workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.RoleInstance {
	now := metav1.Now()
	inst.DeletionTimestamp = &now
	return inst
}

func TestComputeTopology(t *testing.T) {
	tests := []struct {
		name              string
		set               *workloadsv1alpha2.RoleInstanceSet
		instances         []*workloadsv1alpha2.RoleInstance
		currentRev        string
		updateRev         string
		paused            bool
		expectedActSurge  int
		expectedEndOrd    int
		expectedPartition int
		expectedMaxUnav   int
		expectedMaxSurge  int
		expectedInRollout bool
	}{
		{
			name:              "no rollout: currentRev == updateRev",
			set:               buildSet("s", 4, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0))),
			instances:         []*workloadsv1alpha2.RoleInstance{buildInst("s", 0, testUpdateRev, true, true), buildInst("s", 1, testUpdateRev, true, true), buildInst("s", 2, testUpdateRev, true, true), buildInst("s", 3, testUpdateRev, true, true)},
			currentRev:        testUpdateRev,
			updateRev:         testUpdateRev,
			expectedActSurge:  0,
			expectedEndOrd:    4,
			expectedMaxSurge:  2,
			expectedMaxUnav:   0,
			expectedInRollout: false,
		},
		{
			name: "early rollback: stale base keeps the rollout active",
			set: func() *workloadsv1alpha2.RoleInstanceSet {
				s := buildSet("s", 2, ptr.To(intstrutil.FromInt32(1)), ptr.To(intstrutil.FromInt32(0)))
				return s
			}(),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, "rollback-b", true, true),
				buildInst("s", 1, testUpdateRev, true, true),
			},
			currentRev:        testUpdateRev,
			updateRev:         testUpdateRev,
			expectedActSurge:  1,
			expectedEndOrd:    3,
			expectedMaxSurge:  1,
			expectedMaxUnav:   0,
			expectedInRollout: true,
		},
		{
			name: "no pending rollback: excess surge is not retained",
			set: func() *workloadsv1alpha2.RoleInstanceSet {
				s := buildSet("s", 2, ptr.To(intstrutil.FromInt32(1)), ptr.To(intstrutil.FromInt32(0)))
				return s
			}(),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testUpdateRev, true, true),
				buildInst("s", 1, testUpdateRev, true, true),
				buildInst("s", 2, testUpdateRev, true, true),
			},
			currentRev:        testUpdateRev,
			updateRev:         testUpdateRev,
			expectedActSurge:  0,
			expectedEndOrd:    2,
			expectedMaxSurge:  1,
			expectedMaxUnav:   0,
			expectedInRollout: false,
		},
		{
			name: "paused early rollback: existing surge stays protected",
			set: func() *workloadsv1alpha2.RoleInstanceSet {
				s := buildSet("s", 2, ptr.To(intstrutil.FromInt32(1)), ptr.To(intstrutil.FromInt32(0)))
				s.Spec.UpdateStrategy.Paused = true
				return s
			}(),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, "rollback-b", true, true),
				buildInst("s", 1, testUpdateRev, true, true),
				buildInst("s", 2, testUpdateRev, true, true),
			},
			currentRev:        testUpdateRev,
			updateRev:         testUpdateRev,
			expectedActSurge:  1,
			expectedEndOrd:    3,
			expectedMaxSurge:  1,
			expectedMaxUnav:   0,
			expectedInRollout: false,
		},
		{
			name: "paused with no existing surge: do not allocate new surge",
			set: func() *workloadsv1alpha2.RoleInstanceSet {
				s := buildSet("s", 4, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0)))
				s.Spec.UpdateStrategy.Paused = true
				return s
			}(),
			instances:  []*workloadsv1alpha2.RoleInstance{buildInst("s", 0, testOldRev, true, true), buildInst("s", 1, testOldRev, true, true), buildInst("s", 2, testOldRev, true, true), buildInst("s", 3, testOldRev, true, true)},
			currentRev: testOldRev, updateRev: testUpdateRev,
			expectedActSurge: 0, expectedEndOrd: 4,
			expectedMaxSurge: 2, expectedMaxUnav: 0,
			expectedInRollout: false,
		},
		{
			// Paused mid-rollout while surge already exists: preserve the
			// surge so Phase B does not condemn it. Pod startup is expensive,
			// throwing away surge on pause and re-creating on unpause wastes
			// minutes of GPU time.
			name: "paused mid-rollout: preserve existing surge at updateRev",
			set: func() *workloadsv1alpha2.RoleInstanceSet {
				s := buildSet("s", 4, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0)))
				s.Spec.UpdateStrategy.Paused = true
				return s
			}(),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true), buildInst("s", 1, testOldRev, true, true),
				buildInst("s", 2, testOldRev, true, true), buildInst("s", 3, testOldRev, true, true),
				buildInst("s", 4, testUpdateRev, true, true), buildInst("s", 5, testUpdateRev, true, true),
			},
			currentRev: testOldRev, updateRev: testUpdateRev,
			expectedActSurge: 2, expectedEndOrd: 6,
			expectedMaxSurge: 2, expectedMaxUnav: 0,
			expectedInRollout: false, // paused → rollout phases skipped
		},
		{
			// Paused with stale-rev surge (from a superseded rollout): those
			// surge slots are at a rev that is neither currentRev nor the new
			// updateRev. They are NOT counted by countExistingValidSurge, so
			// activeSurge stays 0 and they get condemned. This is the right
			// call: stale surge is not contributing toward the current target.
			name: "paused mid-rollout: stale-rev surge is NOT preserved",
			set: func() *workloadsv1alpha2.RoleInstanceSet {
				s := buildSet("s", 4, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0)))
				s.Spec.UpdateStrategy.Paused = true
				return s
			}(),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true), buildInst("s", 1, testOldRev, true, true),
				buildInst("s", 2, testOldRev, true, true), buildInst("s", 3, testOldRev, true, true),
				buildInst("s", 4, "stale-rev", true, true), buildInst("s", 5, "stale-rev", true, true),
			},
			currentRev: testOldRev, updateRev: testUpdateRev,
			expectedActSurge: 0, expectedEndOrd: 4,
			expectedMaxSurge: 2, expectedMaxUnav: 0,
			expectedInRollout: false,
		},
		{
			name: "rollout, all healthy old: surge=min(maxSurge, healthyOld-maxUnav)",
			set:  buildSet("s", 4, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0))),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true), buildInst("s", 1, testOldRev, true, true),
				buildInst("s", 2, testOldRev, true, true), buildInst("s", 3, testOldRev, true, true),
			},
			currentRev: testOldRev, updateRev: testUpdateRev,
			expectedActSurge: 2, expectedEndOrd: 6,
			expectedMaxSurge: 2, expectedMaxUnav: 0,
			expectedInRollout: true,
		},
		{
			name: "all unhealthy old → no surge needed (broken instances aren't contributing to availability)",
			set:  buildSet("s", 2, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0))),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, false, true), buildInst("s", 1, testOldRev, false, true),
			},
			currentRev: testOldRev, updateRev: testUpdateRev,
			expectedActSurge: 0, expectedEndOrd: 2,
			expectedMaxSurge: 2, expectedMaxUnav: 0,
			expectedInRollout: true,
		},
		{
			name: "maxUnav covers all: surge=2, unav=2, healthyOld=2 → surge=0",
			set:  buildSet("s", 4, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(2))),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true), buildInst("s", 1, testOldRev, true, true),
				buildInst("s", 2, testOldRev, true, true), buildInst("s", 3, testOldRev, true, true),
			},
			currentRev: testOldRev, updateRev: testUpdateRev,
			expectedActSurge: 2, expectedEndOrd: 6, // healthyOld=4, surgeNeeded=4-2=2
			expectedMaxSurge: 2, expectedMaxUnav: 2,
			expectedInRollout: true,
		},
		{
			name: "partition=2: only [2,4) update; healthyOld counted in range only",
			set: func() *workloadsv1alpha2.RoleInstanceSet {
				s := buildSet("s", 4, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0)))
				s.Spec.UpdateStrategy.Partition = ptr.To(intstrutil.FromInt32(2))
				return s
			}(),
			instances:         []*workloadsv1alpha2.RoleInstance{buildInst("s", 0, testOldRev, true, true), buildInst("s", 1, testOldRev, true, true), buildInst("s", 2, testOldRev, true, true), buildInst("s", 3, testOldRev, true, true)},
			currentRev:        testOldRev,
			updateRev:         testUpdateRev,
			expectedActSurge:  2, // healthyOld in [2,4) = 2
			expectedEndOrd:    6,
			expectedPartition: 2,
			expectedMaxSurge:  2,
			expectedMaxUnav:   0,
			expectedInRollout: true,
		},
		{
			name: "chained rollout: stale-rev surge condemned (existingValidSurge counts updateRev only)",
			// Chained rollout: a previous rollout left base + surge at rev
			// "mid". User pushes a new rev "update" before "mid" finished.
			// existingValidSurge for "update" = 0 (the in-flight surge is at
			// the wrong rev). With healthyOldInBase = 0 here, activeSurge
			// collapses to 0 and the stale surge falls outside endOrdinal so
			// Phase B condemns it.
			set: buildSet("s", 2, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0))),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, "mid-rev", false, true), buildInst("s", 1, "mid-rev", false, true),
				buildInst("s", 2, "mid-rev", true, true), buildInst("s", 3, "mid-rev", true, true),
			},
			currentRev: testOldRev, updateRev: testUpdateRev,
			expectedActSurge: 0, expectedEndOrd: 2, // surge condemned, ords 2,3 will be condemned in Phase B
			expectedMaxSurge: 2, expectedMaxUnav: 0,
			expectedInRollout: true,
		},
		{
			// Partitioned rollout completed: ords [partition, replicas) at
			// updateRev healthy. surgeNeeded=0 and stickiness MUST drop
			// (allBaseAtUpdateRevHealthy=true), otherwise surge would persist
			// forever — currentRevision never advances under partition>0,
			// so the "inRollout=false next reconcile" cleanup path never
			// triggers either.
			name: "partition rollout completed: drop sticky surge so it can be condemned",
			set: func() *workloadsv1alpha2.RoleInstanceSet {
				s := buildSet("s", 4, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0)))
				s.Spec.UpdateStrategy.Partition = ptr.To(intstrutil.FromInt32(2))
				return s
			}(),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true), // below partition, untouched
				buildInst("s", 1, testOldRev, true, true), // below partition, untouched
				func() *workloadsv1alpha2.RoleInstance {
					i := buildInst("s", 2, testUpdateRev, true, true)
					i.Generation = 1
					i.Status.ObservedGeneration = 1
					return i
				}(), // updated, ObservedGen synced
				func() *workloadsv1alpha2.RoleInstance {
					i := buildInst("s", 3, testUpdateRev, true, true)
					i.Generation = 1
					i.Status.ObservedGeneration = 1
					return i
				}(),
				buildInst("s", 4, testUpdateRev, true, true), // surge slot still exists from rollout
				buildInst("s", 5, testUpdateRev, true, true),
			},
			currentRev:        testOldRev,
			updateRev:         testUpdateRev,
			expectedActSurge:  0, // stickiness dropped
			expectedEndOrd:    4,
			expectedPartition: 2,
			expectedMaxSurge:  2,
			expectedMaxUnav:   0,
			expectedInRollout: true,
		},
		{
			// Bug: partition decrease should re-trigger work. After a
			// partition=2 rollout we have ords [0,2) at oldRev, ords [2,4)
			// at updateRev. CurrentRevision stays at oldRev (partition>0
			// guard). User now lowers partition to 1: topology must see ord
			// 1 as old-rev work and allocate surge for it.
			name: "partition decrease: ord at non-updateRev in newly-exposed range triggers surge",
			set: func() *workloadsv1alpha2.RoleInstanceSet {
				s := buildSet("s", 4, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0)))
				s.Spec.UpdateStrategy.Partition = ptr.To(intstrutil.FromInt32(1))
				return s
			}(),
			instances:         []*workloadsv1alpha2.RoleInstance{buildInst("s", 0, testOldRev, true, true), buildInst("s", 1, testOldRev, true, true), buildInst("s", 2, testUpdateRev, true, true), buildInst("s", 3, testUpdateRev, true, true)},
			currentRev:        testOldRev, // not advanced because previous rollout had partition>0
			updateRev:         testUpdateRev,
			expectedActSurge:  1, // healthyOld in [1,4) = 1 (only ord 1)
			expectedEndOrd:    5,
			expectedPartition: 1,
			expectedMaxSurge:  2,
			expectedMaxUnav:   0,
			expectedInRollout: true,
		},
		{
			name: "stickiness: existingValidSurge keeps surge alive even as healthyOld shrinks",
			// 2 base at oldRev (one healthy, one becoming unhealthy mid-rollout) +
			// 2 surge at updateRev healthy. healthyOld = 1. surgeNeeded = 1-0 = 1.
			// existingValidSurge = 2 (healthy at updateRev). activeSurge =
			// max(1, 2) = 2. So we keep surge = 2 even though "need" dropped.
			set: buildSet("s", 2, ptr.To(intstrutil.FromInt32(2)), ptr.To(intstrutil.FromInt32(0))),
			instances: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true), buildInst("s", 1, testOldRev, false, true),
				buildInst("s", 2, testUpdateRev, true, true), buildInst("s", 3, testUpdateRev, true, true),
			},
			currentRev: testOldRev, updateRev: testUpdateRev,
			expectedActSurge: 2, expectedEndOrd: 4,
			expectedMaxSurge: 2, expectedMaxUnav: 0,
			expectedInRollout: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := computeTopology(tt.set, tt.instances, tt.currentRev, tt.updateRev, false)
			if err != nil {
				t.Fatalf("computeTopology() unexpected error: %v", err)
			}
			if got.activeSurge != tt.expectedActSurge {
				t.Errorf("activeSurge = %d, want %d", got.activeSurge, tt.expectedActSurge)
			}
			if got.endOrdinal != tt.expectedEndOrd {
				t.Errorf("endOrdinal = %d, want %d", got.endOrdinal, tt.expectedEndOrd)
			}
			if got.partition != tt.expectedPartition {
				t.Errorf("partition = %d, want %d", got.partition, tt.expectedPartition)
			}
			if got.maxSurge != tt.expectedMaxSurge {
				t.Errorf("maxSurge = %d, want %d", got.maxSurge, tt.expectedMaxSurge)
			}
			if got.maxUnavailable != tt.expectedMaxUnav {
				t.Errorf("maxUnavailable = %d, want %d", got.maxUnavailable, tt.expectedMaxUnav)
			}
			if got.inRollout != tt.expectedInRollout {
				t.Errorf("inRollout = %v, want %v", got.inRollout, tt.expectedInRollout)
			}
		})
	}
}

// fakeInstanceObjectManager records create/delete calls without API.
type fakeInstanceObjectManager struct {
	created      []string
	deleted      []string
	beforeDelete func(*workloadsv1alpha2.RoleInstance) error
}

func (f *fakeInstanceObjectManager) CreateInstance(_ context.Context, instance *workloadsv1alpha2.RoleInstance) error {
	f.created = append(f.created, instance.Name)
	return nil
}
func (f *fakeInstanceObjectManager) GetInstance(_, _ string) (*workloadsv1alpha2.RoleInstance, error) {
	return nil, nil
}
func (f *fakeInstanceObjectManager) UpdateInstance(_ *workloadsv1alpha2.RoleInstance) error {
	return nil
}
func (f *fakeInstanceObjectManager) DeleteInstance(instance *workloadsv1alpha2.RoleInstance, _ ...sigsclient.DeleteOption) error {
	if f.beforeDelete != nil {
		if err := f.beforeDelete(instance); err != nil {
			return err
		}
	}
	f.deleted = append(f.deleted, instance.Name)
	return nil
}

type fakeStatefulStatusUpdater struct {
	persistErr   error
	persistCalls int
}

func (f *fakeStatefulStatusUpdater) UpdateInstanceSetStatus(_ context.Context, set *workloadsv1alpha2.RoleInstanceSet, status *workloadsv1alpha2.RoleInstanceSetStatus) error {
	set.Status = *status.DeepCopy()
	return nil
}

func (f *fakeStatefulStatusUpdater) ReportRevisionError(_ context.Context, _ *workloadsv1alpha2.RoleInstanceSet, _ []*workloadsv1alpha2.RoleInstance, cause error) error {
	return cause
}

func (f *fakeStatefulStatusUpdater) PersistRolloutReplacementState(_ context.Context, set *workloadsv1alpha2.RoleInstanceSet, state *workloadsv1alpha2.RolloutReplacementState) error {
	f.persistCalls++
	if f.persistErr != nil {
		return f.persistErr
	}
	set.Status.RolloutReplacementState = state.DeepCopy()
	return nil
}

// fakeInplaceControl returns CanUpdateInPlace=false by default so progressUpdate
// falls through to delete-and-recreate when the strategy allows fallback.
type fakeInplaceControl struct {
	canUpdateCalls   int
	updateCalls      int
	canUpdateInPlace bool
	beforeUpdate     func()
}

func (f *fakeInplaceControl) CanUpdateInPlace(_, _ *apps.ControllerRevision, _ *instanceinplace.UpdateOptions) bool {
	f.canUpdateCalls++
	return f.canUpdateInPlace
}
func (f *fakeInplaceControl) Update(instance *workloadsv1alpha2.RoleInstance, _, _ *apps.ControllerRevision, opts *instanceinplace.UpdateOptions) instanceinplace.UpdateResult {
	f.updateCalls++
	if f.beforeUpdate != nil {
		f.beforeUpdate()
	}
	for _, fn := range opts.PostPatchSpecFuncs {
		fn(instance)
	}
	return instanceinplace.UpdateResult{InPlaceUpdate: f.canUpdateInPlace}
}
func (f *fakeInplaceControl) Refresh(_ *workloadsv1alpha2.RoleInstance, _ *instanceinplace.UpdateOptions) instanceinplace.RefreshResult {
	return instanceinplace.RefreshResult{}
}

func TestBlockedScaleInPreservesStatefulMembership(t *testing.T) {
	h := newRollbackTestHarness(t, "blocked", 2, 0, 1)
	h.set.Status.UpdateRevision = ""
	h.set.Annotations = map[string]string{constants.CommittedSkipOrdinalsAnnotationKey: "1"}
	member := func(ordinal int) *workloadsv1alpha2.RoleInstance {
		ri := h.instance(ordinal, h.current.Name, true)
		updateIdentity(h.set, ri)
		return ri
	}
	first, second, extra := member(0), member(2), member(3)
	check := func(instances ...*workloadsv1alpha2.RoleInstance) {
		t.Helper()
		require.NoError(t, h.control.ReconcileBlocked(t.Context(), h.set, instances, 1))
		require.Empty(t, h.objects.created)
	}
	// A spare count alone does not prove the committed ordinals are present.
	check(first, member(1), extra)
	h.assertDeleted(t)
	extra.Labels[apps.ControllerRevisionHashLabelKey] = h.intermediate.Name
	check(first, second, extra)
	h.assertDeleted(t)
	extra = member(3)
	second.Generation++
	check(first, second, extra)
	h.assertDeleted(t)
	second.Status.ObservedGeneration = second.Generation
	second.Status.Conditions[0].Status = v1.ConditionFalse
	check(first, second, extra)
	h.assertDeleted(t)

	second.Status.Conditions[0].Status = v1.ConditionTrue
	h.set.Spec.RoleInstanceTemplate.Lifecycle = &workloadsv1alpha2.RoleInstanceLifecycle{PreDelete: &workloadsv1alpha2.RoleInstanceLifecycleHook{}}
	check(first, second, extra)
	h.assertDeleted(t)
	extra.Finalizers = []string{constants.RoleInstancePreDeleteFinalizer}
	check(first, second, extra)
	h.assertDeleted(t, extra.Name)
}

func TestApplyTargetUpdateShapeChangeFallsBackToReplacement(t *testing.T) {
	oldSet := buildSet("shape-fallback", 1, nil, nil)
	oldSet.Spec.RoleInstanceTemplate.Components = []workloadsv1alpha2.RoleInstanceComponent{{
		Name: "worker",
		Size: ptr.To(int32(1)),
		Template: v1.PodTemplateSpec{Spec: v1.PodSpec{
			Containers: []v1.Container{{Name: "worker", Image: "rbg:v1"}},
		}},
	}}
	updateSet := oldSet.DeepCopy()
	updateSet.Spec.RoleInstanceTemplate.Components[0].Size = ptr.To(int32(2))
	updateSet.Spec.UpdateStrategy.Type = workloadsv1alpha2.RecreatePodUpdateStrategyType

	oldPatch, err := getPatch(oldSet)
	require.NoError(t, err)
	updatePatch, err := getPatch(updateSet)
	require.NoError(t, err)
	currentRevision := &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: testOldRev},
		Data:       runtime.RawExtension{Raw: oldPatch},
	}
	updateRevision := &apps.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: testUpdateRev},
		Data:       runtime.RawExtension{Raw: updatePatch},
	}

	// The production in-place contract rejects a component-shape change inside
	// CalculateSpec, which is what CanUpdateInPlace derives its answer from;
	// the fake below mirrors that answer. Shape detection is therefore owned
	// by the in-place control contract, not duplicated at this call site.
	opts := &instanceinplace.UpdateOptions{}
	opts = instanceinplace.SetOptionsDefaults(opts)
	require.Nil(t, opts.CalculateSpec(currentRevision, updateRevision, opts),
		"the in-place contract must reject a component-shape change")

	target := buildInst("shape-fallback", 0, testOldRev, true, true)
	objectManager := &fakeInstanceObjectManager{}
	inplaceControl := &fakeInplaceControl{canUpdateInPlace: false}
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(objectManager, record.NewFakeRecorder(10)),
		inplaceControl:  inplaceControl,
	}

	transitioned, err := control.applyTargetUpdate(
		context.Background(), updateSet, &workloadsv1alpha2.RoleInstanceSetStatus{},
		target, currentRevision, updateRevision,
		[]*apps.ControllerRevision{currentRevision, updateRevision},
		false, false,
	)
	require.NoError(t, err)
	assert.True(t, transitioned, "a topology revision must transition through the replacement path")
	assert.Zero(t, inplaceControl.updateCalls, "no spec move may run for a component-size change")
	assert.Contains(t, objectManager.deleted, target.Name, "the target must be replaced through the delete path")
}

func TestApplyTargetUpdateReplacesInstanceOnRoleTypeChange(t *testing.T) {
	for _, tt := range []struct{ from, to constants.RoleTemplateType }{
		{constants.ComponentsTemplateType, constants.LeaderWorkerSetTemplateType},
		{constants.LeaderWorkerSetTemplateType, constants.ComponentsTemplateType},
	} {
		t.Run(string(tt.from)+"To"+string(tt.to), func(t *testing.T) {
			set := buildSet("role-change", 1, nil, nil)
			set.Labels = map[string]string{constants.RoleTypeLabelKey: string(tt.to)}
			set.Spec.UpdateStrategy.Type = workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType
			target := buildInst(set.Name, 0, testOldRev, true, true)
			target.Labels[constants.RoleTypeLabelKey] = string(tt.from)
			old, next := newStatefulRevision(testOldRev, 1), newStatefulRevision(testUpdateRev, 2)

			// Both patterns can have one leader and one worker, so the shape check would pass.
			move := &fakeInplaceControl{canUpdateInPlace: true}
			manager := &fakeInstanceObjectManager{}
			control := &defaultStatefulInstanceSetControl{
				instanceControl: NewStatefulInstanceControlFromManager(manager, record.NewFakeRecorder(10)),
				inplaceControl:  move,
			}
			_, err := control.applyTargetUpdate(t.Context(), set, &workloadsv1alpha2.RoleInstanceSetStatus{},
				target, old, next, []*apps.ControllerRevision{old, next}, false, false)
			require.NoError(t, err)
			assert.Zero(t, move.updateCalls)
			assert.Equal(t, []string{target.Name}, manager.deleted)
		})
	}
}

func TestApplyTargetUpdateRecreatePodMovesSpecInPlace(t *testing.T) {
	// A unique set name keeps updateExpectations isolated from other tests
	// that reuse the "s" key.
	set := buildSet("policy-move", 1, nil, nil)
	set.Spec.UpdateStrategy.Type = workloadsv1alpha2.RecreatePodUpdateStrategyType
	target := buildInst("policy-move", 0, testOldRev, true, true)
	objectManager := &fakeInstanceObjectManager{}
	inplaceControl := &fakeInplaceControl{canUpdateInPlace: true}
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(objectManager, record.NewFakeRecorder(10)),
		inplaceControl:  inplaceControl,
	}

	transitioned, err := control.applyTargetUpdate(
		context.Background(), set, &workloadsv1alpha2.RoleInstanceSetStatus{},
		target,
		&apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: testOldRev}},
		&apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: testUpdateRev}},
		[]*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: testOldRev}}},
		false,
		false,
	)
	if err != nil {
		t.Fatalf("applyTargetUpdate() error = %v", err)
	}
	if !transitioned {
		t.Fatal("expected target to transition via spec move")
	}
	if inplaceControl.canUpdateCalls != 1 || inplaceControl.updateCalls != 1 {
		t.Fatalf("expected in-place control called once, got canUpdate=%d update=%d", inplaceControl.canUpdateCalls, inplaceControl.updateCalls)
	}
	if len(objectManager.deleted) != 0 {
		t.Fatalf("expected target not deleted, got %v", objectManager.deleted)
	}
	if target.Spec.GetUpdatePolicy().Type != workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod {
		t.Fatalf("expected RecreatePod policy stamped on instance, got %+v", target.Spec.UpdatePolicy)
	}
}

func TestApplyTargetUpdateLegacyLifecycleRestampsUpdatePolicy(t *testing.T) {
	// Legacy lifecycle keeps RecreatePod on the replacement path, but an
	// InPlaceIfPossible rollout still moves the spec in place. The propagated
	// spec replacement must re-stamp the controller-owned policy snapshot:
	// the revision template does not carry it, so without the re-stamp the
	// snapshot would be silently dropped after the first revision move.
	set := buildSet("legacy-inplace", 1, nil, nil)
	set.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceSetLifecycle{}
	set.Spec.UpdateStrategy.Type = workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType
	set.Spec.UpdateStrategy.InPlaceUpdateStrategy = &workloadsv1alpha2.RoleInstanceSetInPlaceUpdateStrategy{
		GracePeriodSeconds: 30,
	}
	target := buildInst("legacy-inplace", 0, testOldRev, true, true)
	objectManager := &fakeInstanceObjectManager{}
	inplaceControl := &fakeInplaceControl{canUpdateInPlace: true}
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(objectManager, record.NewFakeRecorder(10)),
		inplaceControl:  inplaceControl,
	}

	transitioned, err := control.applyTargetUpdate(
		context.Background(), set, &workloadsv1alpha2.RoleInstanceSetStatus{},
		target,
		&apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: testOldRev}},
		&apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: testUpdateRev}},
		[]*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: testOldRev}}},
		false,
		false,
	)
	if err != nil {
		t.Fatalf("applyTargetUpdate() error = %v", err)
	}
	if !transitioned {
		t.Fatal("expected target to transition via the legacy in-place move")
	}
	if inplaceControl.updateCalls != 1 {
		t.Fatalf("expected in-place update called once, got %d", inplaceControl.updateCalls)
	}
	if len(objectManager.deleted) != 0 {
		t.Fatalf("expected target not deleted, got %v", objectManager.deleted)
	}
	policy := target.Spec.GetUpdatePolicy()
	if policy.Type != workloadsv1alpha2.RoleInstanceUpdatePolicyInPlaceIfPossible {
		t.Fatalf("expected InPlaceIfPossible policy stamped on instance, got %+v", target.Spec.UpdatePolicy)
	}
	if policy.InPlaceUpdatePolicy == nil || policy.InPlaceUpdatePolicy.GracePeriodSeconds != 30 {
		t.Fatalf("expected grace period 30 to survive the legacy spec move, got %+v", target.Spec.UpdatePolicy)
	}
}

func TestApplyTargetUpdateLegacyLifecycleClearsStalePolicy(t *testing.T) {
	// A default strategy renders no policy snapshot, so a directly written
	// stale value must be cleared by the next propagated spec move instead of
	// surviving on the instance.
	set := buildSet("legacy-clear", 1, nil, nil)
	set.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceSetLifecycle{}
	set.Spec.UpdateStrategy.Type = workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType
	target := buildInst("legacy-clear", 0, testOldRev, true, true)
	target.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{
		Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod,
	}
	objectManager := &fakeInstanceObjectManager{}
	inplaceControl := &fakeInplaceControl{canUpdateInPlace: true}
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(objectManager, record.NewFakeRecorder(10)),
		inplaceControl:  inplaceControl,
	}

	_, err := control.applyTargetUpdate(
		context.Background(), set, &workloadsv1alpha2.RoleInstanceSetStatus{},
		target,
		&apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: testOldRev}},
		&apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: testUpdateRev}},
		[]*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: testOldRev}}},
		false,
		false,
	)
	if err != nil {
		t.Fatalf("applyTargetUpdate() error = %v", err)
	}
	if target.Spec.UpdatePolicy != nil {
		t.Fatalf("default strategy must clear a stale directly written policy, got %+v", target.Spec.UpdatePolicy)
	}
}

func TestApplyTargetUpdateLegacyLifecycleKeepsReplacement(t *testing.T) {
	set := buildSet("legacy-replace", 1, nil, nil)
	set.Spec.UpdateStrategy.Type = workloadsv1alpha2.RecreatePodUpdateStrategyType
	set.Spec.Lifecycle = &workloadsv1alpha2.RoleInstanceSetLifecycle{}
	target := buildInst("legacy-replace", 0, testOldRev, true, true)
	objectManager := &fakeInstanceObjectManager{}
	inplaceControl := &fakeInplaceControl{canUpdateInPlace: true}
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(objectManager, record.NewFakeRecorder(10)),
		inplaceControl:  inplaceControl,
	}

	transitioned, err := control.applyTargetUpdate(
		context.Background(), set, &workloadsv1alpha2.RoleInstanceSetStatus{},
		target,
		&apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: testOldRev}},
		&apps.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: testUpdateRev}},
		[]*apps.ControllerRevision{{ObjectMeta: metav1.ObjectMeta{Name: testOldRev}}},
		false,
		false,
	)
	if err != nil {
		t.Fatalf("applyTargetUpdate() error = %v", err)
	}
	if !transitioned {
		t.Fatal("expected target to transition via replacement")
	}
	if inplaceControl.canUpdateCalls != 0 || inplaceControl.updateCalls != 0 {
		t.Fatalf("expected in-place control not called, got canUpdate=%d update=%d", inplaceControl.canUpdateCalls, inplaceControl.updateCalls)
	}
	if len(objectManager.deleted) != 1 || objectManager.deleted[0] != target.Name {
		t.Fatalf("expected target deleted, got %v", objectManager.deleted)
	}
}

func TestEarlyRollbackPersistsBeforeReplacement(t *testing.T) {
	writeErr := errors.New("status write failed")
	deleteErr := errors.New("instance delete failed")
	for _, tt := range []struct {
		name          string
		persistErr    error
		deleteErr     error
		alreadyStored bool
	}{
		{name: "persist before delete"},
		{name: "failed write prevents replacement", persistErr: writeErr},
		{name: "failed delete retains intent", deleteErr: deleteErr},
		{name: "reuse durable intent", alreadyStored: true, persistErr: writeErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set := buildSet("early-rollback", 2, ptr.To(intstrutil.FromInt32(1)), nil)
			set.Spec.UpdateStrategy.Partition = ptr.To(intstrutil.FromInt32(1))
			target := buildInst(set.Name, 1, testOldRev, true, true)
			expected := &workloadsv1alpha2.RolloutReplacementState{UpdateRevision: testUpdateRev, Replicas: 2, Partition: 1}
			status := &workloadsv1alpha2.RoleInstanceSetStatus{}
			if tt.alreadyStored {
				set.Status.RolloutReplacementState = expected.DeepCopy()
				status.RolloutReplacementState = expected.DeepCopy()
			}
			objects := &fakeInstanceObjectManager{beforeDelete: func(_ *workloadsv1alpha2.RoleInstance) error {
				if set.Status.RolloutReplacementState == nil || *set.Status.RolloutReplacementState != *expected {
					t.Fatal("deletion began before replacement intent was persisted")
				}
				return tt.deleteErr
			}}
			inplace := &fakeInplaceControl{}
			control := &defaultStatefulInstanceSetControl{
				instanceControl: NewStatefulInstanceControlFromManager(objects, record.NewFakeRecorder(16)),
				inplaceControl:  inplace,
				statusUpdater:   &fakeStatefulStatusUpdater{persistErr: tt.persistErr},
			}
			revision := newStatefulRevision(testUpdateRev, 1)
			_, err := control.applyTargetUpdate(context.Background(), set, status, target, revision, revision, nil, false, false)
			wantErr := tt.deleteErr
			if !tt.alreadyStored && tt.persistErr != nil {
				wantErr = tt.persistErr
			}
			if !errors.Is(err, wantErr) {
				t.Fatalf("error=%v, want %v", err, wantErr)
			}
			if tt.persistErr != nil && !tt.alreadyStored {
				if len(objects.deleted) != 0 || inplace.canUpdateCalls != 0 || status.RolloutReplacementState != nil {
					t.Fatal("failed persistence allowed replacement work")
				}
			} else if status.RolloutReplacementState == nil || *status.RolloutReplacementState != *expected {
				t.Fatal("replacement intent was lost after persistence")
			}
		})
	}
}

func TestProgressUpdateBudget(t *testing.T) {
	tests := []struct {
		name     string
		replicas []*workloadsv1alpha2.RoleInstance
		topo     topology
		// markStablyUnhealthy, when true, seeds instanceUnhealthySince with a
		// past timestamp for every unhealthy replica in `replicas`, so they
		// satisfy the time gate without the test having to sleep. Tests that
		// want to exercise the cleanup-unhealthy free-delete path set this;
		// tests that exercise the cache-lag protection (transiently mislabeled
		// ready instances must NOT be free-deleted) leave it false so those
		// instances fail the gate and stay protected.
		markStablyUnhealthy bool
		expectedDels        []string // names that MUST be deleted (subset)
		expectNoDelet       []string // names that MUST NOT be deleted
	}{
		{
			// All base healthy old, surge already healthy at updateRev → can update
			// up to maxUnav + availSurge.
			name: "healthy old base, surge ready: budget = maxUnav + availSurge",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testOldRev, true, true),
				buildInst("s", 2, testUpdateRev, true, true),
				buildInst("s", 3, testUpdateRev, true, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 4, surgeStart: 2,
				replicas: 2, partition: 0, maxUnavailable: 0, maxSurge: 2,
				activeSurge: 2, inRollout: true,
			},
			expectedDels: []string{"s-1", "s-0"},
		},
		{
			// All base STABLY unhealthy at oldRev → free-delete eligible
			// (cleanup-unhealthy path; broken instances are not contributing
			// to availability so deleting them does not consume budget).
			name: "stably unhealthy base free-deletes without budget",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, false, true),
				buildInst("s", 1, testOldRev, false, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 2, surgeStart: 2,
				replicas: 2, partition: 0, maxUnavailable: 0, maxSurge: 2,
				activeSurge: 0, inRollout: true,
			},
			markStablyUnhealthy: true,
			expectedDels:        []string{"s-0", "s-1"},
		},
		{
			// Same shape as the prior case but the unhealthy state is FRESH
			// (not stably observed for stableUnhealthyDuration). Time gate
			// must deny the free path; the cost path then blocks on budget=0.
			// Net effect: protect brand-new flapping instances from being
			// deleted.
			name: "freshly unhealthy (not stably): time gate denies free, cost blocks",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, false, true),
				buildInst("s", 1, testOldRev, false, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 2, surgeStart: 2,
				replicas: 2, partition: 0, maxUnavailable: 0, maxSurge: 2,
				activeSurge: 0, inRollout: true,
			},
			markStablyUnhealthy: false,
			expectNoDelet:       []string{"s-0", "s-1"},
		},
		{
			// All healthy old base, no surge, maxUnav=0 → completely blocked.
			name: "maxUnav=0 with no surge buffer blocks all healthy updates",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testOldRev, true, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 2, surgeStart: 2,
				replicas: 2, partition: 0, maxUnavailable: 0, maxSurge: 0,
				activeSurge: 0, inRollout: true,
			},
			expectNoDelet: []string{"s-0", "s-1"},
		},
		{
			// 1 healthy + 1 stably unhealthy base, maxUnav=0, no surge.
			// Stably unhealthy is free; healthy is cost-blocked.
			name: "mixed: stably unhealthy proceeds free, healthy stays",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testOldRev, false, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 2, surgeStart: 2,
				replicas: 2, partition: 0, maxUnavailable: 0, maxSurge: 0,
				activeSurge: 0, inRollout: true,
			},
			markStablyUnhealthy: true,
			expectedDels:        []string{"s-1"},
			expectNoDelet:       []string{"s-0"},
		},
		{
			name: "healthy higher ordinal does not block a stably unhealthy target",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, false, true),
				buildInst("s", 1, testOldRev, true, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 2, surgeStart: 2,
				replicas: 2, partition: 0, maxUnavailable: 1, maxSurge: 0,
				activeSurge: 0, inRollout: true,
			},
			markStablyUnhealthy: true,
			expectedDels:        []string{"s-0"},
			expectNoDelet:       []string{"s-1"},
		},
		{
			// Mid-rollout, base instances at a superseded revision are
			// stably unhealthy (e.g. stuck in CrashLoopBackOff). Free path
			// recovers them so a new updateRev push can make progress
			// without waiting for the stuck rev to "complete".
			name: "stably unhealthy stale-rev base recovers free",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, "mid-rev", false, true),
				buildInst("s", 1, "mid-rev", false, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 2, surgeStart: 2,
				replicas: 2, partition: 0, maxUnavailable: 0, maxSurge: 2,
				activeSurge: 0, inRollout: true,
			},
			markStablyUnhealthy: true,
			expectedDels:        []string{"s-0", "s-1"},
		},
		{
			// Chained rolling update. replicas=4, surge=2. Initial rollout
			// to rev2 created 2 surge at rev2 (ord 4, 5). Before they ready,
			// user pushes rev3. activeSurge stays 2 (need surge for rev3),
			// endOrdinal=6, so the rev2 surge slots are NOT condemned in
			// Phase B. progressUpdate must recycle them by including ord
			// [replicas, endOrdinal) in targets and treating surge updates as
			// free. Otherwise they would stay at rev2 forever.
			name: "chained rollout: stale-rev surge in [replicas, endOrdinal) gets recycled (free)",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testOldRev, true, true),
				buildInst("s", 2, testOldRev, true, true),
				buildInst("s", 3, testOldRev, true, true),
				buildInst("s", 4, "mid-rev", false, true), // stale surge from prior rollout, still creating
				buildInst("s", 5, "mid-rev", false, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 6, surgeStart: 4,
				replicas: 4, partition: 0, maxUnavailable: 0, maxSurge: 2,
				activeSurge: 2, inRollout: true,
			},
			// Stale surge gets deleted (free). Base blocked by budget=0 since
			// no rev3 surge healthy yet. Next reconcile creates fresh surge
			// at the current updateRev.
			expectedDels:  []string{"s-4", "s-5"},
			expectNoDelet: []string{"s-0", "s-1", "s-2", "s-3"},
		},
		{
			// Sibling of above: stale surge healthy. Still gets recycled.
			// Surge updates do not count toward effectiveBudget so even
			// maxUnav=0 + zero rev3-surge does not block them.
			name: "chained rollout: stale-rev surge HEALTHY also gets recycled",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testOldRev, true, true),
				buildInst("s", 2, testOldRev, true, true),
				buildInst("s", 3, testOldRev, true, true),
				buildInst("s", 4, "mid-rev", true, true), // healthy stale surge
				buildInst("s", 5, "mid-rev", true, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 6, surgeStart: 4,
				replicas: 4, partition: 0, maxUnavailable: 0, maxSurge: 2,
				activeSurge: 2, inRollout: true,
			},
			expectedDels:  []string{"s-4", "s-5"},
			expectNoDelet: []string{"s-0", "s-1", "s-2", "s-3"},
		},
		{
			// Cache-lag mislabels a fresh-flapping ready base as unhealthy.
			// markStablyUnhealthy is FALSE so the time gate is not satisfied
			// → free-delete denied → cost path blocks on budget=0. Net
			// effect: ord 1 (which cache says is unhealthy but really just
			// flapped) is NOT deleted.
			name: "fresh cache-lag unhealthy base must NOT free-delete",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testOldRev, false, true), // cache says not ready, but flap is fresh
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 2, surgeStart: 2,
				replicas: 2, partition: 0, maxUnavailable: 0, maxSurge: 0,
				activeSurge: 0, inRollout: true,
			},
			markStablyUnhealthy: false,
			expectNoDelet:       []string{"s-0", "s-1"},
		},
		{
			// Same protection extends to the case where surge is in flight:
			// surge updates remain free (always), but flapping base ord 1
			// must not be free-deleted just because cache says so.
			name: "fresh cache-lag protected even with surge in flight",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testOldRev, false, true),
				buildInst("s", 2, testUpdateRev, false, true),
				buildInst("s", 3, testUpdateRev, false, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 4, surgeStart: 2,
				replicas: 2, partition: 0, maxUnavailable: 0, maxSurge: 2,
				activeSurge: 2, inRollout: true,
			},
			markStablyUnhealthy: false,
			expectNoDelet:       []string{"s-0", "s-1"},
		},
		{
			name: "unhealthy updated base still consumes budget",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testUpdateRev, false, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 2, surgeStart: 2,
				replicas: 2, partition: 0, maxUnavailable: 1, maxSurge: 0,
				activeSurge: 0, inRollout: true,
			},
			markStablyUnhealthy: true,
			expectNoDelet:       []string{"s-0", "s-1"},
		},
		{
			name: "unhealthy base below partition still consumes budget",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, false, true),
				buildInst("s", 1, testOldRev, true, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 2, surgeStart: 2,
				replicas: 2, partition: 1, maxUnavailable: 1, maxSurge: 0,
				activeSurge: 0, inRollout: true,
			},
			markStablyUnhealthy: true,
			expectNoDelet:       []string{"s-0", "s-1"},
		},
		{
			// Partition=2: ord 0,1 below partition stay; only ord 2,3 update.
			name: "partition: instances below partition stay untouched",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testOldRev, true, true),
				buildInst("s", 2, testOldRev, true, true),
				buildInst("s", 3, testOldRev, true, true),
			},
			topo: topology{
				startOrdinal: 0, endOrdinal: 4, surgeStart: 4,
				replicas: 4, partition: 2, maxUnavailable: 1, maxSurge: 0,
				activeSurge: 0, inRollout: true,
			},
			expectedDels:  []string{"s-3"}, // budget=1 → only highest ord
			expectNoDelet: []string{"s-0", "s-1", "s-2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := buildSet("s", int32(tt.topo.replicas), nil, nil)
			// Reset the cross-test global time-gate map so the prior test's
			// observations cannot leak in. Tests opt in to "stably unhealthy"
			// via markStablyUnhealthy below.
			instanceUnhealthySince.Range(func(k, _ interface{}) bool {
				instanceUnhealthySince.Delete(k)
				return true
			})
			if tt.markStablyUnhealthy {
				past := time.Now().Add(-2 * stableUnhealthyDuration)
				for _, inst := range tt.replicas {
					if inst != nil && inst.UID != "" && !isHealthy(inst) {
						setUnhealthySince(set, inst, past)
					}
				}
			}

			fakeOM := &fakeInstanceObjectManager{}
			recorder := record.NewFakeRecorder(64)
			ssc := &defaultStatefulInstanceSetControl{
				instanceControl: NewStatefulInstanceControlFromManager(fakeOM, recorder),
				inplaceControl:  &fakeInplaceControl{},
				statusUpdater:   &fakeStatefulStatusUpdater{},
				recorder:        recorder,
			}

			currentRev := newStatefulRevision(testOldRev, 1)
			updateRev := newStatefulRevision(testUpdateRev, 2)
			revisions := []*apps.ControllerRevision{currentRev, updateRev}
			status := &workloadsv1alpha2.RoleInstanceSetStatus{}

			_, err := ssc.progressUpdate(context.Background(), set, status, currentRev, updateRev, revisions, tt.replicas, tt.replicas, 0, tt.topo)
			if err != nil {
				t.Fatalf("progressUpdate() unexpected error: %v", err)
			}

			deleted := sets.New(fakeOM.deleted...)
			for _, name := range tt.expectedDels {
				if !deleted.Has(name) {
					t.Errorf("expected %q to be deleted, deleted=%v", name, fakeOM.deleted)
				}
			}
			for _, name := range tt.expectNoDelet {
				if deleted.Has(name) {
					t.Errorf("did NOT expect %q to be deleted, deleted=%v", name, fakeOM.deleted)
				}
			}
		})
	}
}

func TestUpdateStatefulInstanceSetRetriesUnhealthyRollout(t *testing.T) {
	resetInstanceUnhealthySince()
	t.Cleanup(resetInstanceUnhealthySince)

	set := newRevisionTestSet("nginx:1.0")
	set.Spec.Replicas = ptr.To[int32](2)
	set.Spec.PodManagementPolicy = constants.ParallelPodManagement
	set.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": set.Name}}
	set.Spec.UpdateStrategy.MaxSurge = ptr.To(intstrutil.FromInt32(0))
	set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstrutil.FromInt32(2))
	set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].ReadinessProbe = &v1.Probe{
		ProbeHandler: v1.ProbeHandler{Exec: &v1.ExecAction{Command: []string{"true"}}},
	}
	currentRev, err := newRevision(set, 1, ptr.To[int32](0))
	if err != nil {
		t.Fatal(err)
	}
	set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].ReadinessProbe = nil
	updateRev, err := newRevision(set, 2, ptr.To[int32](0))
	if err != nil {
		t.Fatal(err)
	}
	set.Status.CurrentRevision = currentRev.Name
	set.Status.UpdateRevision = updateRev.Name
	instances := []*workloadsv1alpha2.RoleInstance{
		buildInst(set.Name, 0, currentRev.Name, false, true),
		buildInst(set.Name, 1, currentRev.Name, false, true),
	}
	key := getInstanceSetKey(set)
	durationStore.Pop(key)
	t.Cleanup(func() { durationStore.Pop(key) })
	objectManager := &fakeInstanceObjectManager{}
	recorder := record.NewFakeRecorder(64)
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(objectManager, recorder),
		inplaceControl:  &fakeInplaceControl{},
		statusUpdater:   &fakeStatefulStatusUpdater{},
		recorder:        recorder,
	}
	otherSet := buildSet("other", 1, nil, nil)
	otherInstance := buildInst(otherSet.Name, 0, testOldRev, false, true)
	reconcile := func() time.Duration {
		t.Helper()
		// Another set's observation must not restart this rollout's wait.
		observeInstanceHealth(otherSet, []*workloadsv1alpha2.RoleInstance{otherInstance})
		_, err := control.updateStatefulInstanceSet(context.Background(), set, currentRev, updateRev, 0,
			instances, []*apps.ControllerRevision{currentRev, updateRev})
		if err != nil {
			t.Fatal(err)
		}
		return durationStore.Pop(key)
	}
	assertWait := func(wait, upperBound time.Duration) {
		t.Helper()
		if wait <= 0 || wait > upperBound {
			t.Fatalf("retry = %v, want a positive delay of at most %v", wait, upperBound)
		}
		if len(objectManager.deleted) != 0 {
			t.Fatalf("instances deleted before the health window expired: %v", objectManager.deleted)
		}
	}

	// The first pass must protect both instances and request another check.
	assertWait(reconcile(), stableUnhealthyDuration)

	// An unrelated event must not start a new ten-second window.
	firstObserved := time.Now().Add(-6 * time.Second)
	for _, inst := range instances {
		setUnhealthySince(set, inst, firstObserved)
	}
	wait := reconcile()
	assertWait(wait, 4*time.Second)
	if remaining := time.Until(firstObserved.Add(stableUnhealthyDuration)); wait < remaining {
		t.Fatalf("retry = %v, want at least %v", wait, remaining)
	}
	for _, inst := range instances {
		if got, _ := getUnhealthySince(set, inst); got != firstObserved {
			t.Fatalf("first unhealthy observation changed: got %v, want %v", got, firstObserved)
		}
	}
	durationStore.Push(key, time.Second)
	assertWait(reconcile(), time.Second)

	// The highest ordinal recovers, but the lower target still consumes
	// the budget. Its health window must still schedule a retry.
	set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstrutil.FromInt32(1))
	recovered := instances[1]
	recovered.Status.Conditions[0].Status = v1.ConditionTrue
	assertWait(reconcile(), 4*time.Second)
	if _, ok := getUnhealthySince(set, recovered); ok {
		t.Fatalf("healthy instance %s retained its old timer", recovered.Name)
	}
	recovered.Status.Conditions[0].Status = v1.ConditionFalse

	set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstrutil.FromInt32(2))
	// The higher target starts a fresh window; the lower target's earlier
	// deadline must still determine the next retry.
	assertWait(reconcile(), 4*time.Second)
	if got, ok := getUnhealthySince(set, recovered); !ok || got.Equal(firstObserved) {
		t.Fatalf("unhealthy instance %s reused its old timer", recovered.Name)
	}

	for _, inst := range instances {
		setUnhealthySince(set, inst, time.Now().Add(-2*stableUnhealthyDuration))
	}
	if wait := reconcile(); wait != 0 {
		t.Fatalf("expired health windows requested another retry: %v", wait)
	}
	deleted := sets.New(objectManager.deleted...)
	for _, inst := range instances {
		if !deleted.Has(inst.Name) {
			t.Fatalf("rollout did not resume after the health window: deleted %v", objectManager.deleted)
		}
	}
}

func TestProgressUpdateRetriesUnhealthyNonTargets(t *testing.T) {
	resetInstanceUnhealthySince()
	t.Cleanup(resetInstanceUnhealthySince)

	tests := []struct {
		name      string
		replicas  []*workloadsv1alpha2.RoleInstance
		partition int
	}{
		{
			name: "unhealthy instance at update revision requests a retry",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testUpdateRev, false, true),
			},
			partition: 0,
		},
		{
			name: "unhealthy instance below partition requests a retry",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, false, true),
				buildInst("s", 1, testOldRev, true, true),
			},
			partition: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetInstanceUnhealthySince()

			set := buildSet("s", 2, ptr.To(intstrutil.FromInt32(0)), ptr.To(intstrutil.FromInt32(1)))
			key := getInstanceSetKey(set)
			durationStore.Pop(key)
			t.Cleanup(func() { durationStore.Pop(key) })

			objects := &fakeInstanceObjectManager{}
			recorder := record.NewFakeRecorder(64)
			control := &defaultStatefulInstanceSetControl{
				instanceControl: NewStatefulInstanceControlFromManager(objects, recorder),
				inplaceControl:  &fakeInplaceControl{},
				statusUpdater:   &fakeStatefulStatusUpdater{},
				recorder:        recorder,
			}
			status := &workloadsv1alpha2.RoleInstanceSetStatus{}
			topo := topology{
				startOrdinal:   0,
				endOrdinal:     2,
				surgeStart:     2,
				replicas:       2,
				partition:      tt.partition,
				maxUnavailable: 1,
				maxSurge:       0,
				inRollout:      true,
			}

			for _, inst := range tt.replicas {
				if !isHealthy(inst) {
					setUnhealthySince(set, inst, time.Now().Add(-6*time.Second))
				}
			}

			_, err := control.progressUpdate(context.Background(), set, status,
				newStatefulRevision(testOldRev, 1), newStatefulRevision(testUpdateRev, 2),
				nil, tt.replicas, tt.replicas, 0, topo)
			if err != nil {
				t.Fatal(err)
			}
			wait := durationStore.Pop(key)
			if wait <= 0 || wait > 4*time.Second {
				t.Fatalf("retry = %v, want a positive delay of at most 4s", wait)
			}
			if len(objects.deleted) != 0 {
				t.Fatalf("budget-protected instances deleted: %v", objects.deleted)
			}

			for _, inst := range tt.replicas {
				if !isHealthy(inst) {
					setUnhealthySince(set, inst, time.Now().Add(-2*stableUnhealthyDuration))
				}
			}
			_, err = control.progressUpdate(context.Background(), set, status,
				newStatefulRevision(testOldRev, 1), newStatefulRevision(testUpdateRev, 2),
				nil, tt.replicas, tt.replicas, 0, topo)
			if err != nil {
				t.Fatal(err)
			}
			if wait := durationStore.Pop(key); wait != 0 {
				t.Fatalf("expired non-target window requested another retry: %v", wait)
			}
			if len(objects.deleted) != 0 {
				t.Fatalf("unhealthy non-target must still consume budget; deleted %v", objects.deleted)
			}
		})
	}
}

func TestUpdateStatefulInstanceSetOrderedReadyRetriesUnhealthyTarget(t *testing.T) {
	resetInstanceUnhealthySince()
	t.Cleanup(func() {
		resetInstanceUnhealthySince()
	})

	set := newRevisionTestSet("nginx:1.0")
	set.Spec.Replicas = ptr.To[int32](2)
	set.Spec.PodManagementPolicy = constants.OrderedReadyPodManagement
	set.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": set.Name}}
	set.Spec.UpdateStrategy.MaxSurge = ptr.To(intstrutil.FromInt32(0))
	set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstrutil.FromInt32(0))

	currentRev, err := newRevision(set, 1, ptr.To[int32](0))
	if err != nil {
		t.Fatal(err)
	}
	set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
	updateRev, err := newRevision(set, 2, ptr.To[int32](0))
	if err != nil {
		t.Fatal(err)
	}
	set.Status.CurrentRevision = currentRev.Name
	set.Status.UpdateRevision = updateRev.Name

	instances := []*workloadsv1alpha2.RoleInstance{
		buildInst(set.Name, 0, currentRev.Name, false, true),
		buildInst(set.Name, 1, currentRev.Name, true, true),
	}
	key := getInstanceSetKey(set)
	durationStore.Pop(key)
	t.Cleanup(func() { durationStore.Pop(key) })

	objects := &fakeInstanceObjectManager{}
	recorder := record.NewFakeRecorder(64)
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(objects, recorder),
		inplaceControl:  &fakeInplaceControl{},
		statusUpdater:   &fakeStatefulStatusUpdater{},
		recorder:        recorder,
	}
	reconcile := func() time.Duration {
		t.Helper()
		_, err := control.updateStatefulInstanceSet(context.Background(), set, currentRev, updateRev, 0,
			instances, []*apps.ControllerRevision{currentRev, updateRev})
		if err != nil {
			t.Fatal(err)
		}
		return durationStore.Pop(key)
	}

	setUnhealthySince(set, instances[0], time.Now().Add(-6*time.Second))
	if wait := reconcile(); wait <= 0 || wait > 4*time.Second {
		t.Fatalf("retry = %v, want a positive delay of at most 4s", wait)
	}
	if len(objects.deleted) != 0 {
		t.Fatalf("OrderedReady deleted before the health window expired: %v", objects.deleted)
	}

	setUnhealthySince(set, instances[0], time.Now().Add(-2*stableUnhealthyDuration))
	if wait := reconcile(); wait != 0 {
		t.Fatalf("expired OrderedReady health window requested another retry: %v", wait)
	}
	deleted := sets.New(objects.deleted...)
	if !deleted.Has(instances[0].Name) {
		t.Fatalf("OrderedReady rollout did not resume: deleted %v", objects.deleted)
	}
	if deleted.Has(instances[1].Name) {
		t.Fatalf("OrderedReady cleanup updated a later ordinal: deleted %v", objects.deleted)
	}
}

func TestUpdateStatefulInstanceSetResumesEarlyRollback(t *testing.T) {
	resetInstanceUnhealthySince()
	t.Cleanup(func() {
		resetInstanceUnhealthySince()
	})

	set := newRevisionTestSet("nginx:1.0")
	set.Spec.Replicas = ptr.To[int32](2)
	set.Spec.PodManagementPolicy = constants.ParallelPodManagement
	set.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": set.Name}}
	set.Spec.UpdateStrategy.MaxSurge = ptr.To(intstrutil.FromInt32(0))
	set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstrutil.FromInt32(2))

	currentRev, err := newRevision(set, 1, ptr.To[int32](0))
	if err != nil {
		t.Fatal(err)
	}
	set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
	rolledForwardRev, err := newRevision(set, 2, ptr.To[int32](0))
	if err != nil {
		t.Fatal(err)
	}
	set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:1.0"
	updateRev, err := newRevision(set, 3, ptr.To[int32](0))
	if err != nil {
		t.Fatal(err)
	}
	if currentRev.Name != updateRev.Name || currentRev.Name == rolledForwardRev.Name {
		t.Fatalf("rollback revisions = %q, %q, %q; want A, B, A", currentRev.Name, rolledForwardRev.Name, updateRev.Name)
	}
	set.Status.CurrentRevision = currentRev.Name
	set.Status.UpdateRevision = rolledForwardRev.Name

	instances := []*workloadsv1alpha2.RoleInstance{
		buildInst(set.Name, 0, rolledForwardRev.Name, false, true),
		buildInst(set.Name, 1, rolledForwardRev.Name, false, true),
	}
	key := getInstanceSetKey(set)
	durationStore.Pop(key)
	t.Cleanup(func() { durationStore.Pop(key) })

	objects := &fakeInstanceObjectManager{}
	recorder := record.NewFakeRecorder(64)
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(objects, recorder),
		inplaceControl:  &fakeInplaceControl{},
		statusUpdater:   &fakeStatefulStatusUpdater{},
		recorder:        recorder,
	}
	reconcile := func() time.Duration {
		t.Helper()
		_, err := control.updateStatefulInstanceSet(context.Background(), set, currentRev, updateRev, 0,
			instances, []*apps.ControllerRevision{currentRev, rolledForwardRev, updateRev})
		if err != nil {
			t.Fatal(err)
		}
		return durationStore.Pop(key)
	}

	if wait := reconcile(); wait <= 0 || wait > stableUnhealthyDuration {
		t.Fatalf("retry = %v, want a positive delay of at most %v", wait, stableUnhealthyDuration)
	}
	if len(objects.deleted) != 0 {
		t.Fatalf("early rollback deleted instances before the health window: %v", objects.deleted)
	}

	for _, inst := range instances {
		setUnhealthySince(set, inst, time.Now().Add(-2*stableUnhealthyDuration))
	}
	if wait := reconcile(); wait != 0 {
		t.Fatalf("expired early-rollback health windows requested another retry: %v", wait)
	}
	deleted := sets.New(objects.deleted...)
	for _, inst := range instances {
		if !deleted.Has(inst.Name) {
			t.Fatalf("early rollback did not replace stale instance %s: deleted %v", inst.Name, objects.deleted)
		}
	}
}

func TestEarlyRollbackKeepsSurgeUntilReplacementIsReady(t *testing.T) {
	for _, policy := range []constants.PodManagementPolicyType{constants.ParallelPodManagement, constants.OrderedReadyPodManagement} {
		for _, tt := range []struct {
			name        string
			terminating bool
			ready       bool
			paused      bool
		}{
			{name: "controller starts replacement", ready: true},
			{name: "observes ready terminating base", terminating: true, ready: true},
			{name: "observes unready terminating base", terminating: true},
			{name: "observes paused terminating base", terminating: true, paused: true},
		} {
			t.Run(string(policy)+"/"+tt.name, func(t *testing.T) {
				resetInstanceUnhealthySince()
				t.Cleanup(func() {
					resetInstanceUnhealthySince()
				})

				set := newRevisionTestSet("nginx:1.0")
				set.Spec.Replicas = ptr.To[int32](1)
				set.Spec.PodManagementPolicy = policy
				set.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": set.Name}}
				set.Spec.UpdateStrategy.MaxSurge = ptr.To(intstrutil.FromInt32(1))
				set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstrutil.FromInt32(0))
				set.Spec.UpdateStrategy.Paused = tt.paused

				currentRev, err := newRevision(set, 1, ptr.To[int32](0))
				if err != nil {
					t.Fatal(err)
				}
				set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
				rolledForwardRev, err := newRevision(set, 2, ptr.To[int32](0))
				if err != nil {
					t.Fatal(err)
				}
				set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:1.0"
				updateRev, err := newRevision(set, 3, ptr.To[int32](0))
				if err != nil {
					t.Fatal(err)
				}
				if currentRev.Name != updateRev.Name || currentRev.Name == rolledForwardRev.Name {
					t.Fatalf("rollback revisions = %q, %q, %q; want A, B, A", currentRev.Name, rolledForwardRev.Name, updateRev.Name)
				}
				set.Status.CurrentRevision = currentRev.Name
				set.Status.UpdateRevision = rolledForwardRev.Name

				objects := &fakeInstanceObjectManager{}
				recorder := record.NewFakeRecorder(64)
				newControl := func() *defaultStatefulInstanceSetControl {
					return &defaultStatefulInstanceSetControl{
						instanceControl: NewStatefulInstanceControlFromManager(objects, recorder),
						inplaceControl:  &fakeInplaceControl{},
						statusUpdater:   &fakeStatefulStatusUpdater{},
						recorder:        recorder,
					}
				}
				control := newControl()
				key := getInstanceSetKey(set)
				durationStore.Pop(key)
				t.Cleanup(func() { durationStore.Pop(key) })
				reconcile := func(instances ...*workloadsv1alpha2.RoleInstance) *workloadsv1alpha2.RoleInstanceSetStatus {
					t.Helper()
					objects.created = nil
					objects.deleted = nil
					status, err := control.updateStatefulInstanceSet(context.Background(), set, currentRev, updateRev, 0,
						instances, []*apps.ControllerRevision{currentRev, rolledForwardRev, updateRev})
					if err != nil {
						t.Fatal(err)
					}
					set.Status = *status.DeepCopy()
					return status
				}

				base := buildInst(set.Name, 0, rolledForwardRev.Name, tt.ready, true)
				surge := buildInst(set.Name, 1, updateRev.Name, true, true)
				if !tt.terminating {
					reconcile(base)
					if len(objects.created) != 1 || objects.created[0] != surge.Name {
						t.Fatalf("created = %v, want one rollback surge instance", objects.created)
					}
					reconcile(base, surge)
					if len(objects.deleted) != 1 || objects.deleted[0] != base.Name {
						t.Fatalf("deleted = %v, want only stale base %s", objects.deleted, base.Name)
					}
				} else {
					withTerminating(base)
					assertTerminatingRollbackPersistenceFailure(t, control, objects, set,
						currentRev, updateRev, []*workloadsv1alpha2.RoleInstance{base, surge},
						[]*apps.ControllerRevision{currentRev, rolledForwardRev, updateRev})
				}

				withTerminating(base)
				reconcile(base, surge)
				if len(objects.deleted) != 0 {
					t.Fatalf("deleted surge while stale base terminated: %v", objects.deleted)
				}
				if set.Status.RolloutReplacementState == nil {
					t.Fatal("terminating base did not persist replacement intent")
				}
				// Simulate a controller restart after the stale base has been deleted.
				// Only the persisted RoleInstanceSet status survives this boundary.
				resetInstanceUnhealthySince()
				set = set.DeepCopy()
				control = newControl()
				reconcile(surge)
				if len(objects.deleted) != 0 || len(objects.created) != 1 || objects.created[0] != base.Name {
					t.Fatalf("restart with missing base: created=%v, deleted=%v", objects.created, objects.deleted)
				}
				replacement := buildInst(set.Name, 0, updateRev.Name, false, true)
				replacement.Generation = 2
				reconcile(replacement, surge)
				if len(objects.deleted) != 0 {
					t.Fatalf("deleted surge before replacement was ready: %v", objects.deleted)
				}
				for _, paused := range []bool{true, false} {
					set.Spec.UpdateStrategy.Paused = paused
					set.Generation++
					reconcile(replacement, surge)
					if len(objects.deleted) != 0 || set.Status.RolloutReplacementState == nil {
						t.Fatalf("pause=%v lost replacement protection: deleted=%v", paused, objects.deleted)
					}
				}
				replacement.Status.Conditions[0].Status = v1.ConditionTrue
				reconcile(replacement, surge)
				if len(objects.deleted) != 0 {
					t.Fatalf("deleted surge before replacement observed its generation: %v", objects.deleted)
				}
				replacement.Status.ObservedGeneration = replacement.Generation
				reconcile(replacement, surge)
				if len(objects.deleted) != 1 || objects.deleted[0] != surge.Name {
					t.Fatalf("deleted = %v, want only completed surge %s", objects.deleted, surge.Name)
				}
				if set.Status.RolloutReplacementState != nil {
					t.Fatalf("completed early rollback retained its replacement signal")
				}
			})
		}
	}
}

// A failed intent write must return before readiness/pause gates or any
// instance work, even when deletion was started externally.
func assertTerminatingRollbackPersistenceFailure(t *testing.T, control *defaultStatefulInstanceSetControl,
	objects *fakeInstanceObjectManager, set *workloadsv1alpha2.RoleInstanceSet,
	currentRevision, updateRevision *apps.ControllerRevision, instances []*workloadsv1alpha2.RoleInstance,
	revisions []*apps.ControllerRevision) {
	t.Helper()
	writeErr := errors.New("status write failed")
	updater := control.statusUpdater.(*fakeStatefulStatusUpdater)
	updater.persistErr = writeErr
	status, err := control.updateStatefulInstanceSet(context.Background(), set, currentRevision, updateRevision, 0,
		instances, revisions)
	if !errors.Is(err, writeErr) {
		t.Fatalf("terminating-base persistence error = %v, want %v", err, writeErr)
	}
	if status.RolloutReplacementState != nil || set.Status.RolloutReplacementState != nil ||
		len(objects.created) != 0 || len(objects.deleted) != 0 {
		t.Fatal("failed persistence changed replacement state or instances")
	}
	updater.persistErr = nil
}

func TestUpdateStatefulInstanceSetScalesDownAfterCancelledRollout(t *testing.T) {
	for _, tt := range []struct {
		name   string
		paused bool
	}{
		{name: "paused before replacement work starts", paused: true},
		{name: "budget-blocked before replacement work starts", paused: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetInstanceUnhealthySince()
			t.Cleanup(func() {
				resetInstanceUnhealthySince()
			})

			set := newRevisionTestSet("nginx:1.0")
			set.Spec.Replicas = ptr.To[int32](2)
			set.Spec.PodManagementPolicy = constants.ParallelPodManagement
			set.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": set.Name}}
			set.Spec.UpdateStrategy.MaxSurge = ptr.To(intstrutil.FromInt32(1))
			set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstrutil.FromInt32(0))
			set.Spec.UpdateStrategy.Paused = tt.paused

			currentRev, err := newRevision(set, 1, ptr.To[int32](0))
			if err != nil {
				t.Fatal(err)
			}
			set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
			rolledForwardRev, err := newRevision(set, 2, ptr.To[int32](0))
			if err != nil {
				t.Fatal(err)
			}
			set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:1.0"
			updateRev, err := newRevision(set, 3, ptr.To[int32](0))
			if err != nil {
				t.Fatal(err)
			}
			if currentRev.Name != updateRev.Name || currentRev.Name == rolledForwardRev.Name {
				t.Fatalf("rollback revisions = %q, %q, %q; want A, B, A", currentRev.Name, rolledForwardRev.Name, updateRev.Name)
			}
			set.Status.CurrentRevision = currentRev.Name
			set.Status.UpdateRevision = rolledForwardRev.Name

			objects := &fakeInstanceObjectManager{}
			recorder := record.NewFakeRecorder(64)
			control := &defaultStatefulInstanceSetControl{
				instanceControl: NewStatefulInstanceControlFromManager(objects, recorder),
				inplaceControl:  &fakeInplaceControl{},
				statusUpdater:   &fakeStatefulStatusUpdater{},
				recorder:        recorder,
			}
			revisions := []*apps.ControllerRevision{currentRev, rolledForwardRev, updateRev}
			baseInstances := []*workloadsv1alpha2.RoleInstance{
				buildInst(set.Name, 0, currentRev.Name, false, true),
				buildInst(set.Name, 1, currentRev.Name, true, true),
			}

			_, err = control.updateStatefulInstanceSet(context.Background(), set, currentRev, rolledForwardRev, 0,
				baseInstances, revisions)
			if err != nil {
				t.Fatal(err)
			}
			if set.Status.RolloutReplacementState != nil {
				t.Fatalf("no replacement work started, but rollback signal was stored")
			}

			instances := baseInstances
			if !tt.paused {
				if len(objects.created) != 1 || objects.created[0] != fmt.Sprintf("%s-2", set.Name) {
					t.Fatalf("created = %v, want one budget-blocking surge instance", objects.created)
				}
				instances = append(append([]*workloadsv1alpha2.RoleInstance{}, baseInstances...),
					buildInst(set.Name, 2, rolledForwardRev.Name, false, true))
			}

			set.Spec.UpdateStrategy.Paused = false
			set.Spec.Replicas = ptr.To[int32](1)
			objects.created = nil
			objects.deleted = nil
			_, err = control.updateStatefulInstanceSet(context.Background(), set, currentRev, updateRev, 0,
				instances, revisions)
			if err != nil {
				t.Fatal(err)
			}

			deleted := sets.New(objects.deleted...)
			if !deleted.Has(fmt.Sprintf("%s-1", set.Name)) {
				t.Fatalf("cancelled rollout did not scale down: deleted=%v", objects.deleted)
			}
			if deleted.Has(fmt.Sprintf("%s-0", set.Name)) {
				t.Fatalf("scale-down deleted the remaining base instance: deleted=%v", objects.deleted)
			}
			if set.Status.RolloutReplacementState != nil {
				t.Fatalf("cancelled rollout retained rollback signal: deleted=%v", objects.deleted)
			}
		})
	}
}

func TestComputeTopologyDoesNotKeepSurgeAfterScaleDown(t *testing.T) {

	set := buildSet("scale-down", 1, ptr.To(intstrutil.FromInt32(1)), ptr.To(intstrutil.FromInt32(0)))
	set.UID = "scale-down-set"
	instances := []*workloadsv1alpha2.RoleInstance{
		buildInst(set.Name, 0, testUpdateRev, false, true),
		buildInst(set.Name, 1, testUpdateRev, true, true),
	}

	topo, err := computeTopology(set, instances, testUpdateRev, testUpdateRev, false)
	if err != nil {
		t.Fatal(err)
	}
	if topo.inRollout {
		t.Fatalf("inRollout = true after scale-down; want false")
	}
	if topo.activeSurge != 0 || topo.endOrdinal != int(*set.Spec.Replicas) {
		t.Fatalf("activeSurge/endOrdinal = %d/%d, want 0/%d", topo.activeSurge, topo.endOrdinal, *set.Spec.Replicas)
	}
}

func TestOrderedReadyRetriesUnhealthyStaleSurge(t *testing.T) {
	resetInstanceUnhealthySince()
	t.Cleanup(func() {
		resetInstanceUnhealthySince()
	})

	set := newRevisionTestSet("nginx:1.0")
	set.Spec.Replicas = ptr.To[int32](2)
	set.Spec.PodManagementPolicy = constants.OrderedReadyPodManagement
	set.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": set.Name}}
	set.Spec.UpdateStrategy.MaxSurge = ptr.To(intstrutil.FromInt32(1))
	set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstrutil.FromInt32(0))

	currentRev, err := newRevision(set, 1, ptr.To[int32](0))
	if err != nil {
		t.Fatal(err)
	}
	set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:2.0"
	midRev, err := newRevision(set, 2, ptr.To[int32](0))
	if err != nil {
		t.Fatal(err)
	}
	set.Spec.RoleInstanceTemplate.Components[0].Template.Spec.Containers[0].Image = "nginx:3.0"
	updateRev, err := newRevision(set, 3, ptr.To[int32](0))
	if err != nil {
		t.Fatal(err)
	}
	set.Status.CurrentRevision = currentRev.Name
	set.Status.UpdateRevision = midRev.Name

	instances := []*workloadsv1alpha2.RoleInstance{
		buildInst(set.Name, 0, currentRev.Name, true, true),
		buildInst(set.Name, 1, currentRev.Name, true, true),
		buildInst(set.Name, 2, midRev.Name, false, true),
	}
	setUnhealthySince(set, instances[2], time.Now().Add(-2*stableUnhealthyDuration))

	objects := &fakeInstanceObjectManager{}
	recorder := record.NewFakeRecorder(64)
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(objects, recorder),
		inplaceControl:  &fakeInplaceControl{},
		statusUpdater:   &fakeStatefulStatusUpdater{},
		recorder:        recorder,
	}
	_, err = control.updateStatefulInstanceSet(context.Background(), set, currentRev, updateRev, 0,
		instances, []*apps.ControllerRevision{currentRev, midRev, updateRev})
	if err != nil {
		t.Fatal(err)
	}

	deleted := sets.New(objects.deleted...)
	if !deleted.Has(instances[2].Name) {
		t.Fatalf("OrderedReady did not recycle stale unhealthy surge: deleted %v", objects.deleted)
	}
	if deleted.Has(instances[0].Name) || deleted.Has(instances[1].Name) {
		t.Fatalf("OrderedReady stale-surge cleanup touched base instances: deleted %v", objects.deleted)
	}
}

func TestOrderedReadyCleanupTargetGuards(t *testing.T) {
	resetInstanceUnhealthySince()
	t.Cleanup(resetInstanceUnhealthySince)

	set := buildSet("s", 2, ptr.To(intstrutil.FromInt32(1)), ptr.To(intstrutil.FromInt32(0)))
	set.UID = "ordered-ready-guard-set"
	tests := []struct {
		name       string
		replicas   []*workloadsv1alpha2.RoleInstance
		topo       topology
		targetName string
	}{
		{
			name: "unhealthy instance below partition is not a cleanup target",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, false, true),
				buildInst("s", 1, testOldRev, true, true),
			},
			topo: topology{startOrdinal: 0, endOrdinal: 2, replicas: 2, partition: 1},
		},
		{
			name: "unhealthy instance at update revision is not a cleanup target",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testUpdateRev, false, true),
				buildInst("s", 1, testOldRev, true, true),
			},
			topo: topology{startOrdinal: 0, endOrdinal: 2, replicas: 2, partition: 0},
		},
		{
			name: "healthy predecessor does not hide a later cleanup target",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testOldRev, false, true),
			},
			topo:       topology{startOrdinal: 0, endOrdinal: 2, replicas: 2, partition: 0},
			targetName: "s-1",
		},
		{
			name:     "missing replica is not a cleanup target",
			replicas: []*workloadsv1alpha2.RoleInstance{nil, buildInst("s", 1, testOldRev, false, true)},
			topo:     topology{startOrdinal: 0, endOrdinal: 2, replicas: 2, partition: 0},
		},
		{
			name: "unhealthy stale-revision surge is a cleanup target",
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testOldRev, true, true),
				buildInst("s", 2, "mid-rev", false, true),
			},
			topo:       topology{startOrdinal: 0, endOrdinal: 3, replicas: 2, partition: 0, surgeStart: 2},
			targetName: "s-2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetInstanceUnhealthySince()
			for _, inst := range tt.replicas {
				if inst != nil && !isHealthy(inst) {
					setUnhealthySince(set, inst, time.Now().Add(-2*stableUnhealthyDuration))
				}
			}

			target := orderedReadyCleanupTarget(set, tt.replicas, tt.topo, testUpdateRev)
			if tt.targetName == "" {
				if target != nil {
					t.Fatalf("target = %s, want nil", target.Name)
				}
				return
			}
			if target == nil || target.Name != tt.targetName {
				t.Fatalf("target = %v, want %s", target, tt.targetName)
			}
		})
	}
}

func TestProgressOrderedReadyUnhealthyTargetSkipsPausedRollout(t *testing.T) {
	resetInstanceUnhealthySince()
	t.Cleanup(resetInstanceUnhealthySince)

	set := buildSet("s", 1, ptr.To(intstrutil.FromInt32(0)), ptr.To(intstrutil.FromInt32(0)))
	set.Spec.UpdateStrategy.Paused = true
	target := buildInst("s", 0, testOldRev, false, true)
	setUnhealthySince(set, target, time.Now().Add(-2*stableUnhealthyDuration))

	objects := &fakeInstanceObjectManager{}
	recorder := record.NewFakeRecorder(64)
	control := &defaultStatefulInstanceSetControl{
		instanceControl: NewStatefulInstanceControlFromManager(objects, recorder),
		inplaceControl:  &fakeInplaceControl{},
		statusUpdater:   &fakeStatefulStatusUpdater{},
		recorder:        recorder,
	}
	topo := topology{
		startOrdinal: 0, endOrdinal: 1, surgeStart: 1,
		replicas: 1, partition: 0, inRollout: false,
	}
	err := control.progressOrderedReadyUnhealthyTarget(context.Background(), set, &workloadsv1alpha2.RoleInstanceSetStatus{},
		newStatefulRevision(testOldRev, 1), newStatefulRevision(testUpdateRev, 2),
		nil, []*workloadsv1alpha2.RoleInstance{target}, []*workloadsv1alpha2.RoleInstance{target}, 0, topo)
	if err != nil {
		t.Fatal(err)
	}
	if len(objects.deleted) != 0 {
		t.Fatalf("paused OrderedReady rollout deleted instance: %v", objects.deleted)
	}
}

func TestShouldAdvanceCurrentRevision(t *testing.T) {
	// helper: build set with given prior status fields
	priorStatus := func(updateRev string, updatedReplicas int32) *workloadsv1alpha2.RoleInstanceSet {
		s := buildSet("s", 2, nil, nil)
		s.Status.UpdateRevision = updateRev
		s.Status.UpdatedReplicas = updatedReplicas
		return s
	}
	baseTopo := topology{
		startOrdinal: 0, endOrdinal: 2, surgeStart: 2,
		replicas: 2, partition: 0, inRollout: true,
	}

	tests := []struct {
		name     string
		set      *workloadsv1alpha2.RoleInstanceSet
		replicas []*workloadsv1alpha2.RoleInstance
		topo     topology
		expected bool
	}{
		{
			name:     "happy path: prior status concurrence + observed all green",
			set:      priorStatus(testUpdateRev, 2),
			replicas: []*workloadsv1alpha2.RoleInstance{buildInst("s", 0, testUpdateRev, true, true), buildInst("s", 1, testUpdateRev, true, true)},
			topo:     baseTopo,
			expected: true,
		},
		{
			name:     "prior status had not yet caught up (UpdatedReplicas=0) → don't advance",
			set:      priorStatus(testUpdateRev, 0),
			replicas: []*workloadsv1alpha2.RoleInstance{buildInst("s", 0, testUpdateRev, true, true), buildInst("s", 1, testUpdateRev, true, true)},
			topo:     baseTopo,
			expected: false,
		},
		{
			name:     "prior status had different UpdateRevision → don't advance",
			set:      priorStatus("some-other-rev", 2),
			replicas: []*workloadsv1alpha2.RoleInstance{buildInst("s", 0, testUpdateRev, true, true), buildInst("s", 1, testUpdateRev, true, true)},
			topo:     baseTopo,
			expected: false,
		},
		{
			name:     "observed: one base still at oldRev → don't advance",
			set:      priorStatus(testUpdateRev, 2),
			replicas: []*workloadsv1alpha2.RoleInstance{buildInst("s", 0, testOldRev, true, true), buildInst("s", 1, testUpdateRev, true, true)},
			topo:     baseTopo,
			expected: false,
		},
		{
			name:     "observed: one base unhealthy → don't advance",
			set:      priorStatus(testUpdateRev, 2),
			replicas: []*workloadsv1alpha2.RoleInstance{buildInst("s", 0, testUpdateRev, true, true), buildInst("s", 1, testUpdateRev, false, true)},
			topo:     baseTopo,
			expected: false,
		},
		{
			name: "observed: ObservedGeneration not synced → don't advance (in-place midflight)",
			set:  priorStatus(testUpdateRev, 2),
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testUpdateRev, true, true),
				func() *workloadsv1alpha2.RoleInstance {
					inst := buildInst("s", 1, testUpdateRev, true, true)
					inst.Generation = 2
					inst.Status.ObservedGeneration = 1
					return inst
				}(),
			},
			topo:     baseTopo,
			expected: false,
		},
		{
			name:     "observed: instance terminating → don't advance",
			set:      priorStatus(testUpdateRev, 2),
			replicas: []*workloadsv1alpha2.RoleInstance{buildInst("s", 0, testUpdateRev, true, true), withTerminating(buildInst("s", 1, testUpdateRev, true, true))},
			topo:     baseTopo,
			expected: false,
		},
		{
			name: "not in rollout: never advance (no-op)",
			set:  priorStatus(testUpdateRev, 2),
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testUpdateRev, true, true),
				buildInst("s", 1, testUpdateRev, true, true),
			},
			topo:     topology{startOrdinal: 0, endOrdinal: 2, surgeStart: 2, replicas: 2, partition: 0, inRollout: false},
			expected: false,
		},
		{
			// With partition > 0, the rev semantics is: currentRev = rev of
			// ords below partition (still old), updateRev = rev of ords above.
			// Advancing CurrentRevision to updateRev here would lie about ord
			// 0 — and break later partition decreases (currentRev would equal
			// updateRev so "in rollout" detection would miss them).
			name: "partition > 0: do not advance even when ords above partition are all at updateRev",
			set:  priorStatus(testUpdateRev, 1),
			replicas: []*workloadsv1alpha2.RoleInstance{
				buildInst("s", 0, testOldRev, true, true),
				buildInst("s", 1, testUpdateRev, true, true),
			},
			topo:     topology{startOrdinal: 0, endOrdinal: 2, surgeStart: 2, replicas: 2, partition: 1, inRollout: true},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shouldAdvanceCurrentRevision(tt.set, tt.replicas, testUpdateRev, tt.topo)
			if got != tt.expected {
				t.Errorf("shouldAdvanceCurrentRevision() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func resetInstanceUnhealthySince() {
	instanceUnhealthySince.Range(func(k, _ interface{}) bool {
		instanceUnhealthySince.Delete(k)
		return true
	})
}

func TestObserveInstanceHealthAndIsStablyUnhealthy(t *testing.T) {
	resetInstanceUnhealthySince()
	defer resetInstanceUnhealthySince()

	set := buildSet("s", 2, nil, nil)
	healthy := buildInst("s", 0, testOldRev, true, true)
	unhealthy := buildInst("s", 1, testOldRev, false, true)

	// First observation: nothing is "stably" unhealthy yet — even the
	// unhealthy instance just had its timer started.
	observeInstanceHealth(set, []*workloadsv1alpha2.RoleInstance{healthy, unhealthy})
	if isStablyUnhealthy(set, unhealthy) {
		t.Errorf("just-observed unhealthy must not be stably unhealthy yet")
	}
	if isStablyUnhealthy(set, healthy) {
		t.Errorf("healthy instance must never be stably unhealthy")
	}

	// Backdate the unhealthy timer past the threshold; gate should now fire.
	firstObserved := time.Now().Add(-2 * stableUnhealthyDuration)
	setUnhealthySince(set, unhealthy, firstObserved)
	if !isStablyUnhealthy(set, unhealthy) {
		t.Errorf("unhealthy past threshold must be stably unhealthy")
	}

	// A same-named set in another namespace must not clear this timer,
	// whether its instances are unhealthy, healthy, or absent.
	otherSet := set.DeepCopy()
	otherSet.Namespace = "other"
	otherInstance := unhealthy.DeepCopy()
	otherInstance.Namespace = otherSet.Namespace
	otherInstance.UID = "other-instance"
	otherHealthy := otherInstance.DeepCopy()
	otherHealthy.Status.Conditions[0].Status = v1.ConditionTrue
	for _, instances := range [][]*workloadsv1alpha2.RoleInstance{{otherInstance}, {otherHealthy}, nil} {
		observeInstanceHealth(otherSet, instances)
		if got, _ := getUnhealthySince(set, unhealthy); got != firstObserved {
			t.Fatalf("another namespace changed the unhealthy timer: got %v, want %v", got, firstObserved)
		}
	}

	// Observe instance flipping back to healthy: timer must reset.
	healthyAgain := buildInst("s", 1, testOldRev, true, true)
	healthyAgain.UID = unhealthy.UID
	observeInstanceHealth(set, []*workloadsv1alpha2.RoleInstance{healthyAgain})
	if isStablyUnhealthy(set, healthyAgain) {
		t.Errorf("after observing healthy, gate must reset")
	}
	// Even if a later flip-to-unhealthy comes in, the timer is fresh.
	stillUnhealthy := buildInst("s", 1, testOldRev, false, true)
	stillUnhealthy.UID = unhealthy.UID
	observeInstanceHealth(set, []*workloadsv1alpha2.RoleInstance{stillUnhealthy})
	if isStablyUnhealthy(set, stillUnhealthy) {
		t.Errorf("freshly re-observed unhealthy must not satisfy gate")
	}

	// Disappeared UIDs are garbage-collected from the map.
	observeInstanceHealth(set, nil)
	if _, ok := getUnhealthySince(set, stillUnhealthy); ok {
		t.Errorf("UID no longer present in instances slice should be GC'd from the map")
	}
}

func TestIsStablyUnhealthyEdgeCases(t *testing.T) {
	resetInstanceUnhealthySince()
	defer resetInstanceUnhealthySince()

	set := buildSet("s", 2, nil, nil)
	if isStablyUnhealthy(set, nil) {
		t.Errorf("nil instance must return false")
	}
	noUID := buildInst("s", 0, testOldRev, false, false) // created=false → no UID
	if isStablyUnhealthy(set, noUID) {
		t.Errorf("instance without UID must return false")
	}
	notInMap := buildInst("s", 1, testOldRev, false, true)
	if isStablyUnhealthy(set, notInMap) {
		t.Errorf("instance not yet in the map must return false")
	}
}

func TestInstanceHealthRecreation(t *testing.T) {
	for _, object := range []string{"set", "instance"} {
		t.Run(object, func(t *testing.T) {
			resetInstanceUnhealthySince()
			t.Cleanup(resetInstanceUnhealthySince)
			set := buildSet("s", 1, nil, nil)
			instance := buildInst(set.Name, 0, testOldRev, false, true)
			oldSet, oldInstance := set.DeepCopy(), instance.DeepCopy()
			setUnhealthySince(set, instance, time.Now().Add(-2*stableUnhealthyDuration))
			if object == "set" {
				// A replacement set can adopt an orphan with the same instance UID.
				set.UID = "replacement-set"
			} else {
				instance.UID = "replacement-instance"
			}
			if isStablyUnhealthy(set, instance) {
				t.Fatal("replacement inherited the old unhealthy window")
			}
			if wait, ok := remainingUnhealthyWindow(set, instance); ok || wait != 0 {
				t.Fatal("replacement inherited a retry from the old unhealthy window")
			}

			observeInstanceHealth(set, []*workloadsv1alpha2.RoleInstance{instance})
			if _, ok := getUnhealthySince(oldSet, oldInstance); ok {
				t.Fatal("replacement retained the old timer")
			}
			if _, ok := getUnhealthySince(set, instance); !ok || isStablyUnhealthy(set, instance) {
				t.Fatal("replacement must start a fresh unhealthy window")
			}
		})
	}
}

func TestPruneInstanceHealth(t *testing.T) {
	for _, state := range []string{"live", "deleted", "recreated", "lookup error"} {
		t.Run(state, func(t *testing.T) {
			resetInstanceUnhealthySince()
			t.Cleanup(resetInstanceUnhealthySince)
			set := buildSet("prefill", 1, nil, nil)
			instance := buildInst(set.Name, 0, testOldRev, false, true)
			firstObserved := time.Now().Add(-2 * stableUnhealthyDuration)
			setUnhealthySince(set, instance, firstObserved)
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			if state != "deleted" {
				cachedSet := set.DeepCopy()
				if state == "recreated" {
					cachedSet.UID = "replacement-set"
				}
				if err := indexer.Add(cachedSet); err != nil {
					t.Fatal(err)
				}
			}
			if state == "lookup error" {
				indexer = healthErrorIndexer{Indexer: indexer, err: errors.New("cache lookup failed")}
			}
			controller := &ReconcileStatefulInstanceSet{roleInstanceSetLister: instancelisters.NewRoleInstanceSetLister(indexer)}

			controller.pruneInstanceHealth(time.Now())

			got, exists := getUnhealthySince(set, instance)
			wantPresent := state == "live" || state == "lookup error"
			if exists != wantPresent || (exists && got != firstObserved) {
				t.Fatalf("timer after pruning %s set: exists=%v, got=%v, wantPresent=%v", state, exists, got, wantPresent)
			}
		})
	}
}

func TestPruneInstanceHealthInterval(t *testing.T) {
	for _, state := range []string{"deleted", "recreated"} {
		t.Run(state, func(t *testing.T) {
			resetInstanceUnhealthySince()
			t.Cleanup(resetInstanceUnhealthySince)

			set := buildSet("prefill", 1, nil, nil)
			set.UID = "prefill-set"
			otherSet := set.DeepCopy()
			otherSet.Namespace = "other"
			otherSet.UID = "other-set"
			instance := buildInst(set.Name, 0, testOldRev, false, true)
			now := time.Now()
			firstObserved := now.Add(-2 * stableUnhealthyDuration)
			indexer := &healthCountingIndexer{Indexer: cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)}
			for _, liveSet := range []*workloadsv1alpha2.RoleInstanceSet{set, otherSet} {
				if err := indexer.Add(liveSet); err != nil {
					t.Fatal(err)
				}
				setUnhealthySince(liveSet, instance, firstObserved)
			}
			controller := &ReconcileStatefulInstanceSet{roleInstanceSetLister: instancelisters.NewRoleInstanceSetLister(indexer)}
			controller.pruneInstanceHealth(now)
			if got := indexer.lookups.Load(); got != 2 {
				t.Fatalf("first sweep made %d lookups, want 2", got)
			}

			if state == "deleted" {
				if err := indexer.Delete(set); err != nil {
					t.Fatal(err)
				}
			} else {
				replacement := set.DeepCopy()
				replacement.UID = "replacement-set"
				if err := indexer.Update(replacement); err != nil {
					t.Fatal(err)
				}
			}

			for _, offset := range []time.Duration{0, instanceHealthPruneInterval - time.Nanosecond} {
				controller.pruneInstanceHealth(now.Add(offset))
				if got := indexer.lookups.Load(); got != 2 {
					t.Fatalf("cleanup before interval elapsed made extra lookups: got %d, want 2", got)
				}
			}
			controller.pruneInstanceHealth(now.Add(instanceHealthPruneInterval))
			if got := indexer.lookups.Load(); got != 4 {
				t.Fatalf("cleanup at interval boundary made %d total lookups, want 4", got)
			}
			if _, ok := getUnhealthySince(set, instance); ok {
				t.Fatal("stale unhealthy timer was not reclaimed")
			}
			if got, ok := getUnhealthySince(otherSet, instance); !ok || got != firstObserved {
				t.Fatalf("another set's unhealthy timer changed: got %v, exists=%v", got, ok)
			}
		})
	}
}

func TestPruneInstanceHealthConcurrent(t *testing.T) {
	resetInstanceUnhealthySince()
	t.Cleanup(resetInstanceUnhealthySince)
	set := buildSet("prefill", 1, nil, nil)
	set.UID = "prefill-set"
	lookupStarted := make(chan struct{})
	releaseLookup := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseLookup) })
	indexer := &healthCountingIndexer{
		Indexer: cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil),
		beforeLookup: sync.OnceFunc(func() {
			close(lookupStarted)
			<-releaseLookup
		}),
	}
	if err := indexer.Add(set); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	setUnhealthySince(set, buildInst(set.Name, 0, testOldRev, false, true), now)
	controller := &ReconcileStatefulInstanceSet{roleInstanceSetLister: instancelisters.NewRoleInstanceSetLister(indexer)}
	var workers sync.WaitGroup
	t.Cleanup(func() {
		release()
		workers.Wait()
	})
	workers.Go(func() { controller.pruneInstanceHealth(now) })
	select {
	case <-lookupStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("sweep did not reach the informer lookup")
	}

	// Hold the first sweep inside GetByKey and require other workers to
	// return before releasing it. A blocking Lock would fail this assertion.
	returned := make(chan struct{})
	workers.Go(func() {
		var callers sync.WaitGroup
		for range 32 {
			callers.Go(func() { controller.pruneInstanceHealth(now) })
		}
		callers.Wait()
		close(returned)
	})
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup blocked behind an in-progress sweep")
	}
	if got := indexer.lookups.Load(); got != 1 {
		t.Fatalf("concurrent cleanup made %d lookups while the first sweep was held, want 1", got)
	}

	release()
	workers.Wait()
	if got := indexer.lookups.Load(); got != 1 {
		t.Fatalf("concurrent cleanup made %d lookups, want one sweep with 1 lookup", got)
	}
}

func BenchmarkPruneInstanceHealth(b *testing.B) {
	for _, count := range []int{100, 10000} {
		b.Run(fmt.Sprintf("instances=%d", count), func(b *testing.B) {
			resetInstanceUnhealthySince()
			b.Cleanup(resetInstanceUnhealthySince)
			set := buildSet("prefill", int32(count), nil, nil)
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
			if err := indexer.Add(set); err != nil {
				b.Fatal(err)
			}
			instances := make([]*workloadsv1alpha2.RoleInstance, 0, count)
			for i := range count {
				instances = append(instances, buildInst(set.Name, i, testOldRev, false, true))
			}
			observeInstanceHealth(set, instances)
			for _, sweep := range []bool{false, true} {
				b.Run(fmt.Sprintf("sweep=%t", sweep), func(b *testing.B) {
					controller := &ReconcileStatefulInstanceSet{roleInstanceSetLister: instancelisters.NewRoleInstanceSetLister(indexer)}
					now := time.Now()
					controller.pruneInstanceHealth(now)
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						if sweep {
							now = now.Add(instanceHealthPruneInterval)
						}
						controller.pruneInstanceHealth(now)
					}
				})
			}
		})
	}
}

type healthCountingIndexer struct {
	cache.Indexer
	lookups      atomic.Int32
	beforeLookup func()
}

func (i *healthCountingIndexer) GetByKey(key string) (interface{}, bool, error) {
	i.lookups.Add(1)
	if i.beforeLookup != nil {
		i.beforeLookup()
	}
	return i.Indexer.GetByKey(key)
}

type healthErrorIndexer struct {
	cache.Indexer
	err error
}

func (i healthErrorIndexer) GetByKey(string) (interface{}, bool, error) {
	return nil, false, i.err
}

func TestComputeMaxUnavailable_RoundsUpWhenMaxSurgeIsZero(t *testing.T) {
	set := buildSet("s", 3, ptr.To(intstrutil.FromInt32(0)), ptr.To(intstrutil.FromString("30%")))

	got, err := computeMaxUnavailable(set, 0)

	if err != nil {
		t.Fatalf("computeMaxUnavailable() error = %v", err)
	}
	if got != 1 {
		t.Fatalf("computeMaxUnavailable() = %d, want 1", got)
	}
}

// TestNewVersionedInstanceDoesNotShareComponentTemplateLabels guards against a
// regression where newVersionedInstance shallow-copied RoleInstanceSpec from the
// template. Because Components is a slice, every instance shared the same
// Template.Labels map, so injectIdentityLabelsIntoComponents overwrote the
// identity labels of previously built instances: all pods ended up carrying the
// last instance's ordinal and pod-name.
func TestNewVersionedInstanceDoesNotShareComponentTemplateLabels(t *testing.T) {
	set := &workloadsv1alpha2.RoleInstanceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "role-a", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleInstanceSetSpec{
			Replicas: ptr.To(int32(3)),
			RoleInstanceTemplate: workloadsv1alpha2.RoleInstanceTemplate{
				RoleInstanceSpec: workloadsv1alpha2.RoleInstanceSpec{
					Components: []workloadsv1alpha2.RoleInstanceComponent{
						{Name: "c", Size: ptr.To(int32(1))},
					},
				},
			},
		},
	}

	// Build every instance first, then assert: the bug only shows up once a
	// later instance has overwritten the shared map of an earlier one.
	instances := make([]*workloadsv1alpha2.RoleInstance, 0, 3)
	for ord := 0; ord < 3; ord++ {
		instances = append(instances, newVersionedInstance(set, set, "rev-1", "rev-1", ord, ord))
	}

	for ord, inst := range instances {
		gotIdx := inst.Spec.Components[0].Template.Labels[constants.RoleInstanceIndexLabelKey]
		if gotIdx != fmt.Sprintf("%d", ord) {
			t.Errorf("instance %d: component template %s = %q, want %q",
				ord, constants.RoleInstanceIndexLabelKey, gotIdx, fmt.Sprintf("%d", ord))
		}
		gotName := inst.Spec.Components[0].Template.Labels[apps.StatefulSetPodNameLabel]
		if gotName != inst.Name {
			t.Errorf("instance %d: component template %s = %q, want %q",
				ord, apps.StatefulSetPodNameLabel, gotName, inst.Name)
		}
	}
}

func TestRecreateUpdatedReadyWaitsForMembers(t *testing.T) {
	h := newRollbackTestHarness(t, "recreate-ready", 1, 0, 1)
	h.set.Status.UpdatedReplicas = 1
	target := h.intermediate
	moved := h.instance(0, target.Name, true)
	withSurge := []*workloadsv1alpha2.RoleInstance{moved, h.instance(1, target.Name, true)}
	moved.Generation = 2
	moved.Status.ObservedGeneration = 1
	moved.Spec.UpdatePolicy = &workloadsv1alpha2.RoleInstanceUpdatePolicy{Type: workloadsv1alpha2.RoleInstanceUpdatePolicyRecreatePod}
	moved.Spec.Components = []workloadsv1alpha2.RoleInstanceComponent{{Name: "worker"}}
	moved.Status.ComponentStatuses = []workloadsv1alpha2.RoleInstanceComponentStatus{{Name: "worker", Size: 1, ReadyReplicas: 1, UpdatedReplicas: 1}}
	status := &workloadsv1alpha2.RoleInstanceSetStatus{CurrentRevision: h.current.Name, UpdateRevision: target.Name}
	check := func(want int32) {
		t.Helper()
		CountReplicas(status, 0, []*workloadsv1alpha2.RoleInstance{moved})
		require.EqualValues(t, 1, status.UpdatedReplicas)
		require.Equal(t, want, status.UpdatedReadyReplicas)
		topo, err := computeTopology(h.set, withSurge, h.current.Name, target.Name, false)
		require.NoError(t, err)
		require.Equal(t, 1-int(want), topo.activeSurge)
		require.Equal(t, want == 1, shouldAdvanceCurrentRevision(h.set, withSurge, target.Name, topo))
	}
	check(0)
	moved.Status.ObservedGeneration = 2
	moved.Status.ComponentStatuses[0].UpdatedReplicas = 0
	check(0)
	moved.Status.ComponentStatuses[0].UpdatedReplicas = 1
	check(1)
}

func TestResumeReadyRevisionAfterBlockedPortPlan(t *testing.T) {
	h := newRollbackTestHarness(t, "resume-after-port-block", 1, 0, 0)
	h.set.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstrutil.FromInt32(1))
	h.set.Status.UpdateRevision = ""
	instance := h.instance(0, h.intermediate.Name, true)
	reconcile := func() time.Duration {
		status, err := h.control.updateStatefulInstanceSet(context.Background(), h.set, h.current, h.intermediate, 0,
			[]*workloadsv1alpha2.RoleInstance{instance}, []*apps.ControllerRevision{h.current, h.intermediate})
		require.NoError(t, err)
		h.set.Status = *status.DeepCopy()
		return durationStore.Pop(getInstanceSetKey(h.set))
	}

	wait := reconcile()
	require.Equal(t, h.current.Name, h.set.Status.CurrentRevision)
	require.Equal(t, h.intermediate.Name, h.set.Status.UpdateRevision)
	require.EqualValues(t, 1, h.set.Status.UpdatedReadyReplicas)
	require.Positive(t, wait)
	require.Zero(t, reconcile())
	require.Equal(t, h.intermediate.Name, h.set.Status.CurrentRevision)
	require.Empty(t, h.objects.deleted)
	require.Empty(t, h.objects.created)
}
