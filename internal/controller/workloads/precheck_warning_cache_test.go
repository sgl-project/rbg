/*
Copyright 2025 The RBG Authors.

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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/lru"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/reconciler"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"
)

// TestPreCheckWarningCache covers the identity the cache keys on: one entry per object, the
// batch's own text deciding what "the same failure" means, and eviction bringing a warning
// back rather than losing it.
func TestPreCheckWarningCache(t *testing.T) {
	batch := func(reason, message string) []preCheckEvent {
		return []preCheckEvent{{reason: reason, message: message}}
	}

	t.Run("A A B A emits, skips, emits, emits", func(t *testing.T) {
		var c preCheckWarningCache
		assert.True(t, c.shouldEmit("uid-1", 3, batch(InvalidGangSchedulingAnnotations, "a")))
		assert.False(t, c.shouldEmit("uid-1", 3, batch(InvalidGangSchedulingAnnotations, "a")))
		assert.True(t, c.shouldEmit("uid-1", 3, batch(InvalidRoleTemplates, "b")))
		assert.True(t, c.shouldEmit("uid-1", 3, batch(InvalidGangSchedulingAnnotations, "a")))
	})

	t.Run("a new generation is a new failure", func(t *testing.T) {
		var c preCheckWarningCache
		assert.True(t, c.shouldEmit("uid-1", 3, batch(InvalidGangSchedulingAnnotations, "a")))
		assert.True(t, c.shouldEmit("uid-1", 4, batch(InvalidGangSchedulingAnnotations, "a")))
	})

	t.Run("forget makes the same failure reportable again", func(t *testing.T) {
		var c preCheckWarningCache
		assert.True(t, c.shouldEmit("uid-1", 3, batch(InvalidGangSchedulingAnnotations, "a")))
		c.forget("uid-1")
		assert.True(t, c.shouldEmit("uid-1", 3, batch(InvalidGangSchedulingAnnotations, "a")))
	})

	t.Run("an object without a UID is never suppressed", func(t *testing.T) {
		var c preCheckWarningCache
		assert.True(t, c.shouldEmit("", 3, batch(InvalidGangSchedulingAnnotations, "a")))
		assert.True(t, c.shouldEmit("", 3, batch(InvalidGangSchedulingAnnotations, "a")))
	})

	t.Run("an empty batch never emits", func(t *testing.T) {
		var c preCheckWarningCache
		assert.False(t, c.shouldEmit("uid-1", 3, nil))
	})

	t.Run("field boundaries are part of the identity", func(t *testing.T) {
		var c preCheckWarningCache
		// "ab"+"c" and "a"+"bc" are different batches, and a digest that concatenated
		// without length prefixes would call them equal.
		assert.True(t, c.shouldEmit("uid-1", 1, []preCheckEvent{{reason: "ab", message: "c"}}))
		assert.True(t, c.shouldEmit("uid-1", 1, []preCheckEvent{{reason: "a", message: "bc"}}))
	})

	t.Run("messages that differ only past the condition limit are different failures", func(t *testing.T) {
		var c preCheckWarningCache
		long := strings.Repeat("x", 40000)
		assert.True(t, c.shouldEmit("uid-1", 1, batch(InvalidRoleTemplates, long+"1")))
		assert.True(t, c.shouldEmit("uid-1", 1, batch(InvalidRoleTemplates, long+"2")))
	})

	t.Run("eviction brings a warning back", func(t *testing.T) {
		// The size-one cache is in place before the first entry is recorded, so uid-1 is
		// dropped by eviction when uid-2 arrives rather than by never being stored.
		c := preCheckWarningCache{entries: lru.New(1)}
		assert.True(t, c.shouldEmit("uid-1", 3, batch(InvalidGangSchedulingAnnotations, "a")))
		assert.False(t, c.shouldEmit("uid-1", 3, batch(InvalidGangSchedulingAnnotations, "a")),
			"a resident entry suppresses the repeat")
		assert.True(t, c.shouldEmit("uid-2", 3, batch(InvalidGangSchedulingAnnotations, "a")))
		assert.True(t, c.shouldEmit("uid-1", 3, batch(InvalidGangSchedulingAnnotations, "a")),
			"uid-1 was evicted by uid-2, so its failure must be reported again")
	})
}

// TestReconcileEmitsPreCheckWarningAfterAmbiguousStatusWrite covers a status write that landed
// but reported an error, which a timeout or a reset produces. The blocker is durable, so a gate
// that reads the persisted condition sees it unchanged on the retry and drops the warning for
// good. The warning must still be emitted exactly once: suppression is best effort, losing the
// one emission is not.
func TestReconcileEmitsPreCheckWarningAfterAmbiguousStatusWrite(t *testing.T) {
	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(testScheme))

	rbg := wrappersv2.BuildBasicRoleBasedGroup("ambiguous", "default").WithRoles([]workloadsv1alpha2.RoleSpec{
		wrappersv2.BuildStandaloneRole("worker").WithWorkload("apps/v1", "StatefulSet").Obj(),
	}).Obj()
	rbg.Generation = 4
	rbg.UID = "ambiguous-uid"
	rbg.Annotations = map[string]string{
		constants.GangSchedulingAnnotationKey:             "true",
		constants.RoleInstanceGangSchedulingAnnotationKey: "true",
	}

	var statusPatches int
	fc := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(rbg).WithInterceptorFuncs(interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if subresource == "status" {
				statusPatches++
				if statusPatches == 1 {
					// Commit the write, then report it as failed, as an ambiguous transport
					// error does.
					require.NoError(t, c.SubResource(subresource).Patch(ctx, obj, patch, opts...))
					return apierrors.NewTimeoutError("status write", 1)
				}
			}
			return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		},
	}).Build()

	recorder := record.NewFakeRecorder(20)
	r := &RoleBasedGroupReconciler{
		client: fc, apiReader: fc, scheme: testScheme, recorder: recorder,
		workloadReconciler: make(map[string]reconciler.WorkloadReconciler),
	}
	ctx := context.Background()
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(rbg)}

	_, err := r.Reconcile(ctx, req)
	require.ErrorContains(t, err, "status write")
	require.Empty(t, recorder.Events, "nothing is emitted while the write is unconfirmed")

	_, err = r.Reconcile(ctx, req)
	require.ErrorContains(t, err, "cannot be set simultaneously")
	require.Len(t, recorder.Events, 1, "the retry must emit the warning the ambiguous write withheld")
	assert.True(t, strings.HasPrefix(<-recorder.Events, "Warning "+InvalidGangSchedulingAnnotations))

	// And a further retry of the same failure stays quiet.
	_, err = r.Reconcile(ctx, req)
	require.ErrorContains(t, err, "cannot be set simultaneously")
	assert.Empty(t, recorder.Events)
}
