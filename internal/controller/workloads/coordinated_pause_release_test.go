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
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// recordingClient keeps every patch the reconciler writes, so a test can assert what was
// written to a child, not only what the child ended up holding. A pause cleared and restored
// within one reconcile leaves the same final state as a pause never touched, and only the
// writes tell those apart.
type recordingClient struct {
	client.Client
	mu             sync.Mutex
	patches        []string
	trace          []string
	failChildApply bool
	// failPodList makes every Pod List fail, the read the coordination scaler makes.
	failPodList bool
}

func (c *recordingClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if data, err := patch.Data(obj); err == nil {
		c.mu.Lock()
		c.patches = append(c.patches, string(data))
		c.trace = append(c.trace, "patch "+string(data))
		c.mu.Unlock()
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

// Apply is the write the desired strategy takes, so it is recorded and can be made to fail
// the same way a rejected patch is.
func (c *recordingClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if data, err := json.Marshal(obj); err == nil {
		c.mu.Lock()
		c.patches = append(c.patches, string(data))
		c.mu.Unlock()
	}
	if c.failChildApply {
		return fmt.Errorf("the desired strategy write was rejected")
	}
	return c.Client.Apply(ctx, obj, opts...)
}

// List can be made to fail for Pods, which is the read the coordination scaler needs.
func (c *recordingClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.PodList); ok {
		c.mu.Lock()
		c.trace = append(c.trace, "list pods")
		c.mu.Unlock()
		if c.failPodList {
			return fmt.Errorf("injected Pod List failure")
		}
	}
	return c.Client.List(ctx, list, opts...)
}

// ordered returns the writes and the Pod Lists in the order the reconciler made them.
func (c *recordingClient) ordered() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.trace...)
}

func (c *recordingClient) written() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.patches...)
}

// pauseReleaseFixture builds a two-role group under a maxSkew rule with one stateless child
// holding an unparsable partition it has not observed.
type pauseReleaseFixture struct {
	ctx     context.Context
	client  *recordingClient
	r       *RoleBasedGroupReconciler
	request ctrl.Request
}

func newPauseReleaseFixture(
	t *testing.T, requestedPause bool, mutate ...func(*workloadsv1alpha2.RoleBasedGroup),
) *pauseReleaseFixture {
	t.Helper()
	const group, namespace = "group", "default"

	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))

	role := func(name string) workloadsv1alpha2.RoleSpec {
		spec := wrappersv2.BuildStandaloneRole(name).WithReplicas(10).Obj()
		spec.Annotations = map[string]string{
			constants.RoleInstancePatternKey: string(constants.StatelessPattern),
		}
		spec.RolloutStrategy = &workloadsv1alpha2.RolloutStrategy{
			Type: workloadsv1alpha2.RollingUpdateStrategyType,
			RollingUpdate: &workloadsv1alpha2.RollingUpdate{
				Type:           workloadsv1alpha2.RecreatePodUpdateStrategyType,
				MaxUnavailable: ptr.To(intstr.FromInt32(0)),
				MaxSurge:       ptr.To(intstr.FromInt32(1)),
				Paused:         requestedPause,
			},
		}
		return spec
	}
	rbg := wrappersv2.BuildBasicRoleBasedGroup(group, namespace).WithRoles([]workloadsv1alpha2.RoleSpec{
		role("prefill"), role("decode"),
	}).Obj()
	rbg.UID = "group-uid"
	for _, change := range mutate {
		change(rbg)
	}

	policy := &workloadsv1alpha2.CoordinatedPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: group, Namespace: namespace},
		Spec: workloadsv1alpha2.CoordinatedPolicySpec{Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
			Name: "rule", Roles: []string{"prefill", "decode"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdateCoordinationStrategy{
					MaxSkew: ptr.To(intstr.FromInt32(1)),
				},
			},
		}}},
	}

	store := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rbg, policy).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroup{}, &workloadsv1alpha2.RoleInstanceSet{}).Build()
	recorder := &recordingClient{Client: store}
	r := &RoleBasedGroupReconciler{
		client:             recorder,
		apiReader:          store,
		scheme:             scheme,
		recorder:           record.NewFakeRecorder(1000),
		workloadReconciler: map[string]reconciler.WorkloadReconciler{},
	}

	for i := range rbg.Spec.Roles {
		child := &rbg.Spec.Roles[i]
		rec, err := r.getOrCreateWorkloadReconciler(ctx, child.GetWorkloadSpec())
		require.NoError(t, err)
		require.NoError(t, rec.Reconciler(ctx, rbg, child.DeepCopy(),
			&workloadsv1alpha2.RollingUpdate{Partition: ptr.To(intstr.FromInt32(0))}, "new"))
	}

	f := &pauseReleaseFixture{
		ctx: ctx, client: recorder, r: r,
		request: ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rbg)},
	}
	f.setChild(t, "prefill", intstr.FromString("2"), 7, false)
	f.setChild(t, "decode", intstr.FromInt32(3), 4, true)
	return f
}

// setChild writes the child's stored partition and the progress it reports. Seven of ten
// members are on the new revision, which is not half and not the replica count, so a repair
// that guessed either of those is visible.
func (f *pauseReleaseFixture) setChild(t *testing.T, role string, partition intstr.IntOrString, updated int32, observed bool) {
	t.Helper()
	ris := &workloadsv1alpha2.RoleInstanceSet{}
	require.NoError(t, f.client.Get(f.ctx, client.ObjectKey{Namespace: "default", Name: "group-" + role}, ris))
	ris.Generation++
	ris.Spec.UpdateStrategy.Partition = &partition
	ris.UID = types.UID("ris-" + role)
	if ris.Annotations == nil {
		ris.Annotations = map[string]string{}
	}
	ris.Annotations[constants.RoleInstancePatternKey] = string(constants.StatelessPattern)
	require.NoError(t, f.client.Update(f.ctx, ris))
	ris.Status = workloadsv1alpha2.RoleInstanceSetStatus{
		ObservedGeneration: ris.Generation, Replicas: 10, ReadyReplicas: 10, UpdatedReplicas: updated,
	}
	if !observed {
		ris.Status.ObservedGeneration--
	}
	require.NoError(t, f.client.Status().Update(f.ctx, ris))
}

func (f *pauseReleaseFixture) observe(t *testing.T, role string) {
	t.Helper()
	ris := &workloadsv1alpha2.RoleInstanceSet{}
	require.NoError(t, f.client.Get(f.ctx, client.ObjectKey{Namespace: "default", Name: "group-" + role}, ris))
	ris.Status.ObservedGeneration = ris.Generation
	require.NoError(t, f.client.Status().Update(f.ctx, ris))
}

func (f *pauseReleaseFixture) child(t *testing.T, role string) *workloadsv1alpha2.RoleInstanceSet {
	t.Helper()
	ris := &workloadsv1alpha2.RoleInstanceSet{}
	require.NoError(t, f.client.Get(f.ctx, client.ObjectKey{Namespace: "default", Name: "group-" + role}, ris))
	return ris
}

// TestRequestedPauseIsNeverCleared pins that the group does not clear a pause the user asked
// for. The group's hold and the user's request are the same field, so a release patch of the
// group's own would clear the user's pause and leave the child free to move members until the
// desired strategy was written again.
func TestRequestedPauseIsNeverCleared(t *testing.T) {
	f := newPauseReleaseFixture(t, true)

	_, err := f.r.Reconcile(f.ctx, f.request)
	require.ErrorContains(t, err, "not parsable", "the unobserved child defers the role")
	require.True(t, f.child(t, "prefill").Spec.UpdateStrategy.Paused, "the child is held meanwhile")

	f.observe(t, "prefill")
	_, err = f.r.Reconcile(f.ctx, f.request)
	require.NoError(t, err)

	prefill := f.child(t, "prefill")
	assert.True(t, prefill.Spec.UpdateStrategy.Paused,
		"the user's pause must survive the group's hold and its release")

	for _, written := range f.client.written() {
		assert.NotContains(t, written, `"value":false`,
			"the group must never write the pause off while the user asked for it: %s", written)
		assert.False(t, strings.Contains(written, `"paused":false`),
			"the group must never write the pause off while the user asked for it: %s", written)
	}
}

// TestFailedStrategyWriteKeepsTheHold pins the other half: the hold is released by the desired
// strategy write, so a write that fails after coordination leaves the child held rather than
// free. Nothing else may release it in between.
func TestFailedStrategyWriteKeepsTheHold(t *testing.T) {
	f := newPauseReleaseFixture(t, false)

	_, err := f.r.Reconcile(f.ctx, f.request)
	require.ErrorContains(t, err, "not parsable")
	require.True(t, f.child(t, "prefill").Spec.UpdateStrategy.Paused, "the child is held")

	f.observe(t, "prefill")
	f.client.failChildApply = true
	_, err = f.r.Reconcile(f.ctx, f.request)
	require.Error(t, err, "the strategy write fails after coordination")

	assert.True(t, f.child(t, "prefill").Spec.UpdateStrategy.Paused,
		"a failed strategy write must leave the child held, not free")
}

// TestHoldIsWrittenBeforeADependencyBlocksTheRole pins when the hold is written. The child
// reads its unparsable partition as zero and keeps updating, so the hold cannot wait for the
// role's turn in the dependency order: a dependency that is not ready ends the reconcile
// before the role is reached. The hold is written when the child is classified, and the
// ordinary write of the role stays blocked behind the dependency.
func TestHoldIsWrittenBeforeADependencyBlocksTheRole(t *testing.T) {
	f := newPauseReleaseFixture(t, false, func(rbg *workloadsv1alpha2.RoleBasedGroup) {
		// The gate has no ready replica, so prefill's dependency is never met.
		rbg.Spec.Roles = append(rbg.Spec.Roles, wrappersv2.BuildStandaloneRole("gate").WithReplicas(1).Obj())
		rbg.Spec.Roles[0].Dependencies = []string{"gate"}
	})
	before := f.child(t, "prefill")
	require.False(t, before.Spec.UpdateStrategy.Paused)
	written := len(f.client.written())

	_, err := f.r.Reconcile(f.ctx, f.request)
	require.ErrorContains(t, err, "dependencies not met for role 'prefill'",
		"the reconcile must end at the dependency, not at the deferral")

	prefill := f.child(t, "prefill")
	assert.True(t, prefill.Spec.UpdateStrategy.Paused, "the child must be held although its role was never reached")
	assert.Equal(t, "2", prefill.Spec.UpdateStrategy.Partition.String(),
		"the ordinary write of the role must stay blocked behind the dependency")

	// Exactly one write reached the child, and it is the hold.
	var toPrefill []string
	for _, patch := range f.client.written()[written:] {
		if strings.Contains(patch, `"name":"group-prefill"`) || strings.Contains(patch, "/spec/updateStrategy/paused") {
			toPrefill = append(toPrefill, patch)
		}
	}
	require.Len(t, toPrefill, 1, "writes to the child: %v", toPrefill)
	assert.JSONEq(t,
		`[{"op":"test","path":"/metadata/uid","value":"ris-prefill"},{"op":"add","path":"/spec/updateStrategy/paused","value":true}]`,
		toPrefill[0])
}

// TestHoldIsWrittenBeforeAnEarlierTierFails is the same question with a different ending:
// the writes of the tier before the role fail, so the roles of its own tier are never
// visited at all. A hold written anywhere inside the walk over the roles would be skipped.
func TestHoldIsWrittenBeforeAnEarlierTierFails(t *testing.T) {
	f := newPauseReleaseFixture(t, false, func(rbg *workloadsv1alpha2.RoleBasedGroup) {
		gate := wrappersv2.BuildStandaloneRole("gate").WithReplicas(1).Obj()
		rbg.Spec.Roles = append(rbg.Spec.Roles, gate)
		rbg.Spec.Roles[0].Dependencies = []string{"gate"}
	})
	require.False(t, f.child(t, "prefill").Spec.UpdateStrategy.Paused)

	f.client.failChildApply = true
	_, err := f.r.Reconcile(f.ctx, f.request)
	require.ErrorContains(t, err, "the desired strategy write was rejected")
	require.NotContains(t, err.Error(), "dependencies not met", "the reconcile must end before prefill's tier")

	assert.True(t, f.child(t, "prefill").Spec.UpdateStrategy.Paused,
		"the child must be held although its tier was never visited")
}

// TestHoldIsWrittenBeforeScalingFails is the review case: the classification and the holds
// must run before the scaling query, because a scaling failure returns from the reconcile.
// A child with an unparsable partition must still be held, and the partition left alone.
func TestHoldIsWrittenBeforeScalingFails(t *testing.T) {
	f := newPauseReleaseFixture(t, false)

	// Give the policy a scaling strategy so the scaler runs, and make its Pod List fail.
	policy := &workloadsv1alpha2.CoordinatedPolicy{}
	require.NoError(t, f.client.Get(f.ctx, client.ObjectKey{Namespace: "default", Name: "group"}, policy))
	policy.Spec.Policies[0].Strategy.Scaling = &workloadsv1alpha2.ScalingCoordinationStrategy{
		MaxSkew: ptr.To(intstr.FromString("10%")),
	}
	require.NoError(t, f.client.Update(f.ctx, policy))

	before := f.child(t, "prefill")
	require.False(t, before.Spec.UpdateStrategy.Paused)
	require.Equal(t, int32(10), before.Status.Replicas, "the fixture must report current replicas")
	partition := before.Spec.UpdateStrategy.Partition.String()
	written := len(f.client.written())
	traced := len(f.client.ordered())

	f.client.failPodList = true
	_, err := f.r.Reconcile(f.ctx, f.request)
	require.ErrorContains(t, err, "failed to query Pod scheduling counts")

	prefill := f.child(t, "prefill")
	assert.True(t, prefill.Spec.UpdateStrategy.Paused,
		"the hold must be written before the scaling query can fail")
	assert.Equal(t, partition, prefill.Spec.UpdateStrategy.Partition.String(),
		"the unparsable partition must be left untouched by the hold")

	// This filter counts patches that carry the pause path, not every write to the child:
	// status writes go through the status subresource and are not part of it.
	var toPrefill []string
	for _, patch := range f.client.written()[written:] {
		if strings.Contains(patch, "/spec/updateStrategy/paused") {
			toPrefill = append(toPrefill, patch)
		}
	}
	require.Len(t, toPrefill, 1, "writes to the child: %v", toPrefill)
	assert.JSONEq(t,
		`[{"op":"test","path":"/metadata/uid","value":"ris-prefill"},{"op":"add","path":"/spec/updateStrategy/paused","value":true}]`,
		toPrefill[0])

	// Final state alone would also pass an implementation that ran scaling first and wrote
	// the hold while unwinding its error, so the order itself is asserted: the hold patch
	// must appear in the trace before the Pod List that fails.
	// Only the reconcile's own trace is examined, from the baseline taken just before it, so
	// setup that later adds a Pod List or a hold cannot make the order assertion lie.
	reconcileTrace := f.client.ordered()[traced:]
	holdAt, listAt := -1, -1
	for i, entry := range reconcileTrace {
		if holdAt < 0 && strings.Contains(entry, "/spec/updateStrategy/paused") {
			holdAt = i
		}
		if listAt < 0 && entry == "list pods" {
			listAt = i
		}
	}
	require.NotEqual(t, -1, holdAt, "the hold must be in the reconcile trace: %v", reconcileTrace)
	require.NotEqual(t, -1, listAt, "the scaler's Pod List must be in the reconcile trace: %v", reconcileTrace)
	assert.Less(t, holdAt, listAt,
		"the hold must be written before the Pod List that can fail: %v", reconcileTrace)
}
