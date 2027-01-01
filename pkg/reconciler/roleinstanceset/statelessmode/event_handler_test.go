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

package statelessmode

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler/roleinstanceset/statelessmode/utils"
	"sigs.k8s.io/rbgs/pkg/utils/expectations"
)

func TestRoleInstanceUpdateRouting(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := &workloadsv1alpha2.RoleInstanceSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "parent", UID: "parent-uid",
		Annotations: map[string]string{constants.RoleInstancePatternKey: string(constants.StatelessPattern)},
	}}
	other := set.DeepCopy()
	other.Name, other.UID = "other", "other-uid"
	handler := NewRoleInstanceEventHandler(fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, other).Build())
	ri := &workloadsv1alpha2.RoleInstance{ObjectMeta: metav1.ObjectMeta{
		Namespace: set.Namespace, Name: "member", ResourceVersion: "1",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, utils.ControllerKind)},
	}}
	update := func(t *testing.T, old, current *workloadsv1alpha2.RoleInstance, want ...string) {
		t.Helper()
		q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		defer q.ShutDown()
		current = current.DeepCopy()
		current.ResourceVersion = "2"
		handler.Update(t.Context(), event.UpdateEvent{ObjectOld: old, ObjectNew: current}, q)
		var got []string
		for q.Len() > 0 {
			req, _ := q.Get()
			got = append(got, req.String())
			q.Done(req)
		}
		require.ElementsMatch(t, want, got)
	}
	parentKey, otherKey := utils.GetControllerKey(set), utils.GetControllerKey(other)
	t.Run("stable owner is handled by Owns", func(t *testing.T) {
		current := ri.DeepCopy()
		current.Status.ObservedGeneration++
		update(t, ri, current)
		current.Labels = utils.GenSelectorLabel(other)
		update(t, ri, current)
	})
	t.Run("owner change", func(t *testing.T) {
		current := ri.DeepCopy()
		current.OwnerReferences[0] = *metav1.NewControllerRef(other, utils.ControllerKind)
		update(t, ri, current, parentKey, otherKey)
	})
	t.Run("orphan and relabel", func(t *testing.T) {
		orphan := ri.DeepCopy()
		orphan.OwnerReferences = nil
		orphan.Labels = utils.GenSelectorLabel(other)
		update(t, ri, orphan, parentKey, otherKey)
		relabeled := orphan.DeepCopy()
		relabeled.Labels = utils.GenSelectorLabel(set)
		update(t, orphan, relabeled, parentKey)
	})
	t.Run("deletion timestamp acknowledges scale down", func(t *testing.T) {
		utils.ScaleExpectations.ExpectScale(parentKey, expectations.Delete, ri.Name)
		t.Cleanup(func() { utils.ScaleExpectations.DeleteExpectations(parentKey) })
		current := ri.DeepCopy()
		now := metav1.Now()
		current.DeletionTimestamp = &now
		update(t, ri, current, parentKey)
		satisfied, _, _ := utils.ScaleExpectations.SatisfiedExpectations(parentKey)
		require.True(t, satisfied)
	})
	t.Run("unserved owner version still resolves by group and kind", func(t *testing.T) {
		old := ri.DeepCopy()
		old.OwnerReferences[0].APIVersion = utils.ControllerKind.Group + "/v1alpha1"
		update(t, old, old.DeepCopy(), parentKey)
	})
}
