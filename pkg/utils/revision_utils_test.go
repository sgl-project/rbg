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

package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/lru"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	testutils "sigs.k8s.io/rbgs/test/utils"
)

func TestListRevisions(t *testing.T) {
	// Define test scheme
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)

	// Test parent object
	parent := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sts",
			Namespace: "default",
			UID:       "parent-uid",
		},
	}

	// Test data
	ownedRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "owned-revision",
			Namespace: "default",
			Labels: map[string]string{
				"app": "test",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1",
					Kind:       "StatefulSet",
					Name:       "test-sts",
					UID:        "parent-uid",
					Controller: ptr.To(true),
				},
			},
		},
		Revision: 1,
	}

	unownedRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "unowned-revision",
			Namespace: "default",
			Labels: map[string]string{
				"app": "test",
			},
		},
		Revision: 2,
	}

	differentOwnerRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "different-owner-revision",
			Namespace: "default",
			Labels: map[string]string{
				"app": "test",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1",
					Kind:       "StatefulSet",
					Name:       "other-sts",
					UID:        "other-uid",
					Controller: ptr.To(true),
				},
			},
		},
		Revision: 3,
	}

	wrongNamespaceRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "wrong-namespace-revision",
			Namespace: "other",
			Labels: map[string]string{
				"app": "test",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1",
					Kind:       "StatefulSet",
					Name:       "test-sts",
					UID:        "parent-uid",
					Controller: ptr.To(true),
				},
			},
		},
		Revision: 4,
	}

	differentLabelRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "different-label-revision",
			Namespace: "default",
			Labels: map[string]string{
				"app": "other",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1",
					Kind:       "StatefulSet",
					Name:       "test-sts",
					UID:        "parent-uid",
					Controller: ptr.To(true),
				},
			},
		},
		Revision: 5,
	}

	tests := []struct {
		name          string
		parent        metav1.Object
		selector      labels.Selector
		existingObjs  []runtime.Object
		expectedCount int
		expectErr     bool
	}{
		{
			name:     "list revisions with matching selector and ownership",
			parent:   parent,
			selector: labels.SelectorFromSet(map[string]string{"app": "test"}),
			existingObjs: []runtime.Object{
				ownedRevision,
				unownedRevision,
				differentOwnerRevision,
				wrongNamespaceRevision,
				differentLabelRevision,
			},
			expectedCount: 2, // ownedRevision and unownedRevision
			expectErr:     false,
		},
		{
			name:     "list revisions with no matching labels",
			parent:   parent,
			selector: labels.SelectorFromSet(map[string]string{"app": "nonexistent"}),
			existingObjs: []runtime.Object{
				ownedRevision,
				unownedRevision,
			},
			expectedCount: 0,
			expectErr:     false,
		},
		{
			name:         "list revisions with no existing revisions",
			parent:       parent,
			selector:     labels.SelectorFromSet(map[string]string{"app": "test"}),
			existingObjs: []runtime.Object{
				// No revisions
			},
			expectedCount: 0,
			expectErr:     false,
		},
		{
			name:     "list revisions with nil selector",
			parent:   parent,
			selector: nil,
			existingObjs: []runtime.Object{
				ownedRevision,
				unownedRevision,
			},
			expectedCount: 0, // Nil selector matches nothing
			expectErr:     false,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				// Setup
				client := fake.NewClientBuilder().
					WithScheme(scheme).
					WithRuntimeObjects(tt.existingObjs...).
					Build()

				// Execute
				result, err := ListRevisions(context.Background(), client, tt.parent, tt.selector)

				// Verify
				if tt.expectErr {
					assert.Error(t, err)
					assert.Nil(t, result)
				} else {
					assert.NoError(t, err)
					assert.Len(t, result, tt.expectedCount)

					// Verify that all returned revisions are either owned by parent or unowned
					for _, revision := range result {
						ref := metav1.GetControllerOf(revision)
						// Should be either unowned (nil ref) or owned by parent
						if ref != nil {
							assert.Equal(t, tt.parent.GetUID(), ref.UID)
						}

						// Should match the label selector if it's not nil
						if tt.selector != nil && !tt.selector.Empty() {
							matches := tt.selector.Matches(labels.Set(revision.Labels))
							assert.True(t, matches, "Revision %s should match selector", revision.Name)
						}
					}
				}
			},
		)
	}
}

func TestGetHighestRevision(t *testing.T) {
	// Test data
	revision1 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "revision-1",
		},
		Revision: 1,
	}

	revision5 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "revision-5",
		},
		Revision: 5,
	}

	revision10 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "revision-10",
		},
		Revision: 10,
	}

	tests := []struct {
		name             string
		revisions        []*appsv1.ControllerRevision
		expectedRevision *appsv1.ControllerRevision
	}{
		{
			name:             "empty revisions list",
			revisions:        []*appsv1.ControllerRevision{},
			expectedRevision: nil,
		},
		{
			name:             "nil revisions list",
			revisions:        nil,
			expectedRevision: nil,
		},
		{
			name: "single revision",
			revisions: []*appsv1.ControllerRevision{
				revision5,
			},
			expectedRevision: revision5,
		},
		{
			name: "multiple revisions - find highest",
			revisions: []*appsv1.ControllerRevision{
				revision1,
				revision5,
				revision10,
			},
			expectedRevision: revision10,
		},
		{
			name: "multiple revisions - highest in middle",
			revisions: []*appsv1.ControllerRevision{
				revision1,
				revision10,
				revision5,
			},
			expectedRevision: revision10,
		},
		{
			name: "multiple revisions - duplicate highest",
			revisions: []*appsv1.ControllerRevision{
				revision1,
				revision10,
				revision5,
				revision10,
			},
			expectedRevision: revision10, // Returns one of the highest (the last one encountered)
		},
		{
			name: "all revisions have same value",
			revisions: []*appsv1.ControllerRevision{
				revision5,
				revision5,
				revision5,
			},
			expectedRevision: revision5,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				result := GetHighestRevision(tt.revisions)

				if tt.expectedRevision == nil {
					assert.Nil(t, result)
				} else {
					assert.NotNil(t, result)
					assert.Equal(t, tt.expectedRevision.Revision, result.Revision)
				}
			},
		)
	}
}

func TestListRevisionsAndFindHighestIntegration(t *testing.T) {
	// Integration test for ListRevisions and GetHighestRevision working together
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)

	parent := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sts",
			Namespace: "default",
			UID:       "parent-uid",
		},
	}

	// Revisions with different revision numbers
	revision1 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "revision-1",
			Namespace: "default",
			Labels: map[string]string{
				"app": "test",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1",
					Kind:       "StatefulSet",
					Name:       "test-sts",
					UID:        "parent-uid",
					Controller: ptr.To(true),
				},
			},
		},
		Revision: 1,
	}

	revision3 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "revision-3",
			Namespace: "default",
			Labels: map[string]string{
				"app": "test",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1",
					Kind:       "StatefulSet",
					Name:       "test-sts",
					UID:        "parent-uid",
					Controller: ptr.To(true),
				},
			},
		},
		Revision: 3,
	}

	revision2 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "revision-2",
			Namespace: "default",
			Labels: map[string]string{
				"app": "test",
			},
		}, // Unowned revision
		Revision: 2,
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRuntimeObjects([]runtime.Object{revision1, revision2, revision3}...).
		Build()

	selector := labels.SelectorFromSet(map[string]string{"app": "test"})

	// List revisions
	revisions, err := ListRevisions(context.Background(), client, parent, selector)
	assert.NoError(t, err)
	assert.Len(t, revisions, 3) // All 3 match the criteria

	// Find highest revision
	highest := GetHighestRevision(revisions)
	assert.NotNil(t, highest)
	assert.Equal(t, int64(3), highest.Revision)
	assert.Equal(t, "revision-3", highest.Name)
}

func TestGetPatchAndRestore(t *testing.T) {
	v1 := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name: "role-lws",
		},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "role-sts",
					Replicas: ptr.To(int32(1)),
					Pattern: workloadsv1alpha2.Pattern{
						StandalonePattern: &workloadsv1alpha2.StandalonePattern{
							TemplateSource: workloadsv1alpha2.TemplateSource{
								Template: &v1.PodTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Labels: map[string]string{
											"app": "nginx",
										},
									},
									Spec: v1.PodSpec{
										Containers: []v1.Container{
											{
												Name:  "nginx",
												Image: "1.0.0",
											},
										},
									},
								},
							},
						},
					},
				},
				{
					Name:     "role-lws",
					Replicas: ptr.To(int32(1)),
				},
			},
		},
	}
	patchV1, _ := getRBGPatch(v1)

	v2 := v1.DeepCopy()
	v2.Spec.Roles[0].Replicas = ptr.To(int32(2))
	v2.Spec.Roles[0].StandalonePattern.Template.Spec.Containers[0].Image = "nginx:1.19.0"

	patchV1ControllerRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-rbg-v1",
		},
		Data: runtime.RawExtension{
			Raw: patchV1,
		},
	}
	restoreV1, _ := ApplyRevision(v2, patchV1ControllerRevision)
	assert.Equal(t, v2.Spec.Roles[0].Replicas, restoreV1.Spec.Roles[0].Replicas)
	v1.Spec.Roles[0].Replicas = ptr.To(int32(2))
	assert.True(t, reflect.DeepEqual(v1.Spec.Roles, restoreV1.Spec.Roles))
}

func TestCleanExpiredRevision(t *testing.T) {
	ctx := context.Background()
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg",
			Namespace: "default",
		},
	}

	// Test case 1: Number of revisions does not exceed the limit (<=5)
	t.Run("NoExceedRevisions", func(t *testing.T) {
		var revisions []*appsv1.ControllerRevision
		for i := 0; i < 5; i++ {
			revisions = append(revisions, &appsv1.ControllerRevision{
				ObjectMeta: metav1.ObjectMeta{
					Name:              fmt.Sprintf("rev-%d", i),
					Namespace:         "default",
					CreationTimestamp: metav1.Now(),
					Labels: map[string]string{
						constants.GroupNameLabelKey: "test-rbg",
					},
				},
				Revision: int64(i),
			})
		}

		// Use a fake client that supports delete operations
		fakeClientWithObjects := fake.NewClientBuilder().
			WithRuntimeObjects(func(revs []*appsv1.ControllerRevision) []runtime.Object {
				objs := make([]runtime.Object, len(revs))
				for i, rev := range revs {
					objs[i] = rev
				}
				return objs
			}(revisions)...).
			Build()

		result, err := CleanExpiredRevision(ctx, fakeClientWithObjects, rbg)
		assert.NoError(t, err)
		assert.Len(t, result, 5, "Should retain all revisions")
	})

	// Test case 2: Number of revisions exceeds the limit, need to delete the oldest ones
	t.Run("ExceedRevisions", func(t *testing.T) {
		var revisions []*appsv1.ControllerRevision
		// Create 10 revisions, 5 of which should be deleted
		for i := 0; i < 10; i++ {
			revisions = append(revisions, &appsv1.ControllerRevision{
				ObjectMeta: metav1.ObjectMeta{
					Name:              fmt.Sprintf("rev-%d", i),
					Namespace:         "default",
					CreationTimestamp: metav1.Unix(int64(i), 0), // Created in chronological order
					Labels: map[string]string{
						constants.GroupNameLabelKey: "test-rbg",
					},
				},
				Revision: int64(i),
			})
		}

		// Use a fake client that supports delete operations
		fakeClientWithObjects := fake.NewClientBuilder().
			WithRuntimeObjects(func(revs []*appsv1.ControllerRevision) []runtime.Object {
				objs := make([]runtime.Object, len(revs))
				for i, rev := range revs {
					objs[i] = rev
				}
				return objs
			}(revisions)...).
			Build()

		result, err := CleanExpiredRevision(ctx, fakeClientWithObjects, rbg)
		assert.NoError(t, err)
		assert.Len(t, result, 5, "Should only retain the latest 5 revisions")

		// Verify that the retained revisions are #5-#10
		for i, rev := range result {
			expectedIndex := i + 5
			assert.Equal(t, fmt.Sprintf("rev-%d", expectedIndex), rev.Name)
		}
	})
}

func TestNewRevision(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	ctx := context.Background()
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	rbg := getRBG()

	revision1, err := NewRevision(ctx, client, rbg, nil)
	assert.NoError(t, err)
	assert.NotNil(t, revision1)

	for i := 0; i < 10; i++ {
		revision2, err := NewRevision(ctx, client, rbg, nil)
		assert.NoError(t, err)
		assert.NotNil(t, revision2)

		assert.Equal(t, revision1.Name, revision2.Name)
		assert.Equal(t, revision1.Labels, revision2.Labels)
		assert.Equal(t, revision1.Data.Raw, revision2.Data.Raw)
		assert.Equal(t, revision1.Revision, revision2.Revision)

		assert.Contains(t, revision1.Labels, constants.GroupNameLabelKey)
		assert.Contains(t, revision1.Labels, constants.GroupRevisionLabelKey)
		assert.Equal(t, rbg.Name, revision1.Labels[constants.GroupNameLabelKey])
	}
}

func TestGetRolesRevisionHash(t *testing.T) {
	t.Run("EmptyRevision", func(t *testing.T) {
		revision := &appsv1.ControllerRevision{
			Data: runtime.RawExtension{Raw: []byte{}},
		}

		result, err := GetRolesRevisionHash(revision)
		assert.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("ConsistentHashForSameRoleContent", func(t *testing.T) {
		scheme := runtime.NewScheme()
		_ = workloadsv1alpha2.AddToScheme(scheme)
		_ = appsv1.AddToScheme(scheme)
		ctx := context.Background()
		client := fake.NewClientBuilder().WithScheme(scheme).Build()

		rbg := getRBG()
		revision1, err := NewRevision(ctx, client, rbg, nil)
		assert.NoError(t, err)

		result1, err1 := GetRolesRevisionHash(revision1)
		assert.NoError(t, err1)
		assert.Contains(t, result1, "router")
		assert.Contains(t, result1, "decode")
		assert.Contains(t, result1, "prefill")
		assert.NotEmpty(t, result1["router"])
		assert.NotEmpty(t, result1["decode"])
		assert.NotEmpty(t, result1["prefill"])

		rbgDiff := getRBG()
		rbgDiff.Spec.Roles[0].StandalonePattern.Template.Labels["a"] = "b"
		revisionDiff, err := NewRevision(ctx, client, rbgDiff, nil)
		assert.NoError(t, err)
		resultDiff, err := GetRolesRevisionHash(revisionDiff)
		assert.NoError(t, err)
		assert.NotEqual(t, result1["router"], resultDiff["router"])
		assert.Equal(t, result1["decode"], resultDiff["decode"])
		assert.Equal(t, result1["prefill"], resultDiff["prefill"])

		for i := 0; i < 10; i++ {
			revision2, err2 := NewRevision(ctx, client, rbg, nil)
			assert.NoError(t, err2)
			result2, err2 := GetRolesRevisionHash(revision2)
			assert.NoError(t, err2)
			assert.Equal(t, result1, result2)
		}
	})
}

func TestAddGroupAnnotationsToRoleHashes(t *testing.T) {
	base := map[string]string{"router": "hash-router", "decode": "hash-decode"}
	hashesFor := func(annotations map[string]string) map[string]string {
		hashes := map[string]string{}
		for role, hash := range base {
			hashes[role] = hash
		}
		AddGroupAnnotationsToRoleHashes(&workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Annotations: annotations}}, hashes)
		return hashes
	}

	// Existing workloads keep their revision labels unless a Pod-shaping annotation is set.
	assert.Equal(t, base, hashesFor(nil))
	assert.Equal(t, base, hashesFor(map[string]string{
		"unrelated": "value", constants.GangSchedulingAnnotationKey: "false",
		constants.GangSchedulingVolcanoQueueKey: "queue",
	}))

	zone := hashesFor(map[string]string{constants.GroupExclusiveTopologyKey: "topology.kubernetes.io/zone"})
	host := hashesFor(map[string]string{constants.GroupExclusiveTopologyKey: "kubernetes.io/hostname"})
	gang := hashesFor(map[string]string{constants.GangSchedulingAnnotationKey: "true"})
	both := hashesFor(map[string]string{
		constants.GroupExclusiveTopologyKey: "topology.kubernetes.io/zone", constants.GangSchedulingAnnotationKey: "true",
	})
	variants := []map[string]string{zone, host, gang, both}
	for i, hashes := range variants {
		assert.NotEqual(t, base["router"], hashes["router"])
		assert.NotEqual(t, hashes["router"], hashes["decode"], "roles must keep distinct hashes")
		for _, other := range variants[i+1:] {
			assert.NotEqual(t, hashes["router"], other["router"])
		}
	}
	assert.Equal(t, zone, hashesFor(map[string]string{constants.GroupExclusiveTopologyKey: "topology.kubernetes.io/zone"}))
}

func TestRoleTemplateUpdatesAffectRevisionAndRoleHash(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	ctx := context.Background()
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	rbg := getRBGWithRoleTemplates()

	revision1, err := NewRevision(ctx, client, rbg, nil)
	assert.NoError(t, err)
	assert.NotNil(t, revision1)

	var raw1 map[string]interface{}
	assert.NoError(t, json.Unmarshal(revision1.Data.Raw, &raw1))
	spec1, ok := raw1["spec"].(map[string]interface{})
	assert.True(t, ok, "revision spec should exist")
	roleTemplates1, ok := spec1["roleTemplates"].([]interface{})
	assert.True(t, ok, "roleTemplates should be persisted in revision payload")
	assert.GreaterOrEqual(t, len(roleTemplates1), 1)

	hashes1, err := GetRolesRevisionHash(revision1)
	assert.NoError(t, err)
	initialHash := hashes1["prefill"]
	assert.NotEmpty(t, initialHash)

	rbg.Spec.RoleTemplates[0].Template.Spec.Containers[0].Image = "nginx:2.0"

	revision2, err := NewRevision(ctx, client, rbg, revision1)
	assert.NoError(t, err)
	assert.NotNil(t, revision2)
	assert.NotEqual(t, revision1.Data.Raw, revision2.Data.Raw, "roleTemplate change should impact revision payload")

	hashes2, err := GetRolesRevisionHash(revision2)
	assert.NoError(t, err)
	assert.NotEqual(t, initialHash, hashes2["prefill"], "role hash should change when referenced template changes")
}

func getRBG() *workloadsv1alpha2.RoleBasedGroup {
	return &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbg",
			Namespace: "default",
			Labels: map[string]string{
				"app":     "test",
				"version": "v1.0.0",
			},
			Annotations: map[string]string{
				"description": "A test RoleBasedGroup with full fields",
				"owner":       "test-team",
			},
		},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "router",
					Replicas: ptr.To(int32(3)),
					Pattern: workloadsv1alpha2.Pattern{
						StandalonePattern: &workloadsv1alpha2.StandalonePattern{
							TemplateSource: workloadsv1alpha2.TemplateSource{
								Template: &v1.PodTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Labels: map[string]string{
											"app": "router",
										},
										Annotations: map[string]string{
											"prometheus.io/scrape": "true",
											"prometheus.io/port":   "8080",
										},
									},
									Spec: v1.PodSpec{
										Containers: []v1.Container{
											{
												Name:  "router",
												Image: "nginx:1.21",
												Ports: []v1.ContainerPort{
													{
														Name:          "http",
														ContainerPort: 80,
														Protocol:      v1.ProtocolTCP,
													},
													{
														Name:          "https",
														ContainerPort: 443,
														Protocol:      v1.ProtocolTCP,
													},
												},
												Env: []v1.EnvVar{
													{
														Name:  "ENV",
														Value: "production",
													},
												},
												Resources: v1.ResourceRequirements{
													Limits: v1.ResourceList{
														v1.ResourceCPU:    resource.MustParse("500m"),
														v1.ResourceMemory: resource.MustParse("128Mi"),
													},
													Requests: v1.ResourceList{
														v1.ResourceCPU:    resource.MustParse("250m"),
														v1.ResourceMemory: resource.MustParse("64Mi"),
													},
												},
											},
										},
										Affinity: &v1.Affinity{
											PodAntiAffinity: &v1.PodAntiAffinity{
												PreferredDuringSchedulingIgnoredDuringExecution: []v1.WeightedPodAffinityTerm{
													{
														Weight: 100,
														PodAffinityTerm: v1.PodAffinityTerm{
															LabelSelector: &metav1.LabelSelector{
																MatchLabels: map[string]string{
																	"app": "router",
																},
															},
															TopologyKey: "kubernetes.io/hostname",
														},
													},
												},
											},
										},
										Tolerations: []v1.Toleration{
											{
												Key:      "dedicated",
												Operator: v1.TolerationOpEqual,
												Value:    "router",
												Effect:   v1.TaintEffectNoSchedule,
											},
										},
									},
								},
							},
						},
					},
				},
				{
					Name:     "decode",
					Replicas: ptr.To(int32(5)),
					Pattern: workloadsv1alpha2.Pattern{
						StandalonePattern: &workloadsv1alpha2.StandalonePattern{
							TemplateSource: workloadsv1alpha2.TemplateSource{
								Template: &v1.PodTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Labels: map[string]string{
											"app":  "decode",
											"tier": "backend",
										},
									},
									Spec: v1.PodSpec{
										Containers: []v1.Container{
											{
												Name:  "decode",
												Image: "busybox:1.35",
												Command: []string{
													"sh",
													"-c",
													"sleep 300",
												},
												Resources: v1.ResourceRequirements{
													Limits: v1.ResourceList{
														v1.ResourceCPU:    resource.MustParse("200m"),
														v1.ResourceMemory: resource.MustParse("64Mi"),
													},
													Requests: v1.ResourceList{
														v1.ResourceCPU:    resource.MustParse("100m"),
														v1.ResourceMemory: resource.MustParse("32Mi"),
													},
												},
											},
										},
										NodeSelector: map[string]string{
											"disktype": "ssd",
										},
									},
								},
							},
						},
					},
				},
				{
					Name:     "prefill",
					Replicas: ptr.To(int32(3)),
					Pattern: workloadsv1alpha2.Pattern{
						StandalonePattern: &workloadsv1alpha2.StandalonePattern{
							TemplateSource: workloadsv1alpha2.TemplateSource{
								Template: &v1.PodTemplateSpec{
									ObjectMeta: metav1.ObjectMeta{
										Labels: map[string]string{
											"app":  "prefill",
											"tier": "backend",
										},
										Annotations: map[string]string{
											"prometheus.io/scrape": "true",
											"prometheus.io/port":   "8080",
										},
									},
									Spec: v1.PodSpec{
										Containers: []v1.Container{
											{
												Name:  "prefill",
												Image: "nginx:1.21",
												Ports: []v1.ContainerPort{
													{
														Name:          "http",
														ContainerPort: 180,
														Protocol:      v1.ProtocolTCP,
													},
													{
														Name:          "https",
														ContainerPort: 1443,
														Protocol:      v1.ProtocolTCP,
													},
												},
												Env: []v1.EnvVar{
													{
														Name:  "ENV",
														Value: "production",
													},
												},
												Resources: v1.ResourceRequirements{
													Limits: v1.ResourceList{
														v1.ResourceCPU:    resource.MustParse("500m"),
														v1.ResourceMemory: resource.MustParse("128Mi"),
													},
													Requests: v1.ResourceList{
														v1.ResourceCPU:    resource.MustParse("250m"),
														v1.ResourceMemory: resource.MustParse("64Mi"),
													},
												},
											},
										},
										Affinity: &v1.Affinity{
											PodAntiAffinity: &v1.PodAntiAffinity{
												PreferredDuringSchedulingIgnoredDuringExecution: []v1.WeightedPodAffinityTerm{
													{
														Weight: 100,
														PodAffinityTerm: v1.PodAffinityTerm{
															LabelSelector: &metav1.LabelSelector{
																MatchLabels: map[string]string{
																	"app": "prefill",
																},
															},
															TopologyKey: "kubernetes.io/hostname",
														},
													},
												},
											},
										},
										Tolerations: []v1.Toleration{
											{
												Key:      "dedicated",
												Operator: v1.TolerationOpEqual,
												Value:    "prefill",
												Effect:   v1.TaintEffectNoSchedule,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func TestSetMatchesRevision(t *testing.T) {
	rbg := getRBG()
	rbg.UID = "test-rbg-uid"
	rbg.Generation = 1

	// Generate the proposed revision patch from the current RBG spec
	proposedPatch, err := getRBGPatch(rbg)
	assert.NoError(t, err)
	proposedRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "proposed-rev", ResourceVersion: "100"},
		Data:       runtime.RawExtension{Raw: proposedPatch},
	}

	t.Run("IdenticalBytes_SemanticallyEqual", func(t *testing.T) {
		cache := lru.New(MaxRevisionEqualityCacheEntries)
		existingRevision := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-rev", ResourceVersion: "200"},
			Data:       runtime.RawExtension{Raw: proposedPatch},
		}
		result := SetMatchesRevision(rbg, proposedRevision, existingRevision, cache)
		assert.True(t, result, "identical patch bytes should be semantically equal")
	})

	t.Run("LegacyCreationTimestamp_SemanticallyEqual", func(t *testing.T) {
		cache := lru.New(MaxRevisionEqualityCacheEntries)
		legacyPatch, err := testutils.WithLegacyCreationTimestamp(proposedPatch)
		require.NoError(t, err)
		assert.NotEqual(t, proposedPatch, legacyPatch, "drift injection must actually change the bytes")

		existingRevision := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-rev", ResourceVersion: "200"},
			Data:       runtime.RawExtension{Raw: legacyPatch},
		}
		result := SetMatchesRevision(rbg, proposedRevision, existingRevision, cache)
		assert.True(t, result, "legacy creationTimestamp serialization should still match semantically")
	})

	t.Run("TrulyDifferentSpec_ReturnsFalse", func(t *testing.T) {
		cache := lru.New(MaxRevisionEqualityCacheEntries)
		differentRbg := getRBG()
		differentRbg.UID = "test-rbg-uid"
		differentRbg.Generation = 1
		differentRbg.Spec.Roles[0].StandalonePattern.Template.Spec.Containers[0].Image = "nginx:999"
		differentPatch, err := getRBGPatch(differentRbg)
		assert.NoError(t, err)
		existingRevision := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-rev", ResourceVersion: "200"},
			Data:       runtime.RawExtension{Raw: differentPatch},
		}
		result := SetMatchesRevision(rbg, proposedRevision, existingRevision, cache)
		assert.False(t, result, "revisions with truly different specs should not match")
	})

	t.Run("CacheHit_SecondCallReturnsTrue", func(t *testing.T) {
		cache := lru.New(MaxRevisionEqualityCacheEntries)
		existingRevision := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-rev", ResourceVersion: "200"},
			Data:       runtime.RawExtension{Raw: proposedPatch},
		}
		result1 := SetMatchesRevision(rbg, proposedRevision, existingRevision, cache)
		assert.True(t, result1)
		result2 := SetMatchesRevision(rbg, proposedRevision, existingRevision, cache)
		assert.True(t, result2)
		assert.Equal(t, 1, cache.Len())
	})

	t.Run("NilExistingRevision_ReturnsFalse", func(t *testing.T) {
		cache := lru.New(MaxRevisionEqualityCacheEntries)
		result := SetMatchesRevision(rbg, proposedRevision, nil, cache)
		assert.False(t, result)
	})

	t.Run("NilProposedRevision_ReturnsFalse", func(t *testing.T) {
		cache := lru.New(MaxRevisionEqualityCacheEntries)
		existingRevision := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-rev", ResourceVersion: "200"},
			Data:       runtime.RawExtension{Raw: proposedPatch},
		}
		result := SetMatchesRevision(rbg, nil, existingRevision, cache)
		assert.False(t, result)
	})

	t.Run("NilCache_ReturnsFalseNoPanic", func(t *testing.T) {
		existingRevision := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-rev", ResourceVersion: "200"},
			Data:       runtime.RawExtension{Raw: proposedPatch},
		}
		result := SetMatchesRevision(rbg, proposedRevision, existingRevision, nil)
		assert.False(t, result)
	})

	t.Run("CorruptedExistingRevision_ReturnsFalse", func(t *testing.T) {
		cache := lru.New(MaxRevisionEqualityCacheEntries)
		existingRevision := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-rev", ResourceVersion: "200"},
			Data:       runtime.RawExtension{Raw: []byte("invalid-json")},
		}
		result := SetMatchesRevision(rbg, proposedRevision, existingRevision, cache)
		assert.False(t, result, "corrupted revision data should return false, not panic")
		assert.Equal(t, 0, cache.Len())
	})
}

func getRBGWithRoleTemplates() *workloadsv1alpha2.RoleBasedGroup {
	return &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "template-rbg",
			Namespace: "default",
		},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			RoleTemplates: []workloadsv1alpha2.RoleTemplate{
				{
					Name: "shared",
					Template: v1.PodTemplateSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "app",
									Image: "nginx:1.0",
								},
							},
						},
					},
				},
			},
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name:     "prefill",
					Replicas: ptr.To(int32(1)),
					Pattern: workloadsv1alpha2.Pattern{
						StandalonePattern: &workloadsv1alpha2.StandalonePattern{
							TemplateSource: workloadsv1alpha2.TemplateSource{
								TemplateRef: &workloadsv1alpha2.TemplateRef{
									Name: "shared",
									Patch: &runtime.RawExtension{
										Raw: []byte(`{"spec":{"containers":[{"name":"app","command":["sleep","3600"]}]}}`),
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

// TestGetRolesTemplateHash_ResolvesTheRolePatch covers a role that references a shared roleTemplate
// and overrides one field of it. The child renders the patched template, so editing the shared
// template where the role overrides it changes nothing this role runs. Hashing the raw template
// instead moves the projection, which the coordination reads as a template change: a role at two of
// four updated then counts zero progress and the planner rolls an updated instance back.
func TestGetRolesTemplateHash_ResolvesTheRolePatch(t *testing.T) {
	revisionFor := func(name, sharedImage string) *appsv1.ControllerRevision {
		raw := map[string]interface{}{
			"spec": map[string]interface{}{
				"roles": []interface{}{
					map[string]interface{}{
						"name": "a",
						"standalonePattern": map[string]interface{}{
							"templateRef": map[string]interface{}{
								"name": "shared",
								"patch": map[string]interface{}{
									"spec": map[string]interface{}{"containers": []interface{}{
										map[string]interface{}{"name": "c", "image": "nginx:v2"},
									}},
								},
							},
						},
					},
					map[string]interface{}{
						"name": "b",
						"standalonePattern": map[string]interface{}{
							"templateRef": map[string]interface{}{"name": "shared"},
						},
					},
				},
				"roleTemplates": []interface{}{
					map[string]interface{}{
						"name": "shared",
						"template": map[string]interface{}{
							"spec": map[string]interface{}{"containers": []interface{}{
								map[string]interface{}{"name": "c", "image": sharedImage},
							}},
						},
					},
				},
			},
		}
		data, err := json.Marshal(raw)
		require.NoError(t, err)
		return &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Data:       runtime.RawExtension{Raw: data},
		}
	}

	revisionForWithPatch := func(name, sharedImage, patchImage string) *appsv1.ControllerRevision {
		templateRef := map[string]interface{}{"name": "shared"}
		if patchImage != "" {
			templateRef["patch"] = map[string]interface{}{
				"spec": map[string]interface{}{"containers": []interface{}{
					map[string]interface{}{"name": "c", "image": patchImage},
				}},
			}
		}
		raw := map[string]interface{}{
			"spec": map[string]interface{}{
				"roles": []interface{}{
					map[string]interface{}{
						"name": "a",
						"standalonePattern": map[string]interface{}{
							"templateRef": templateRef,
						},
					},
				},
				"roleTemplates": []interface{}{
					map[string]interface{}{
						"name": "shared",
						"template": map[string]interface{}{
							"spec": map[string]interface{}{"containers": []interface{}{
								map[string]interface{}{"name": "c", "image": sharedImage},
							}},
						},
					},
				},
			},
		}
		data, err := json.Marshal(raw)
		require.NoError(t, err)
		return &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Data:       runtime.RawExtension{Raw: data},
		}
	}

	before, err := GetRolesTemplateHash(revisionFor("grp-1", "nginx:v1"))
	require.NoError(t, err)
	after, err := GetRolesTemplateHash(revisionFor("grp-2", "nginx:v1b"))
	require.NoError(t, err)

	assert.Equal(t, before["a"], after["a"],
		"the role overrides the image, so the shared template edit does not change what it renders")
	assert.NotEqual(t, before["b"], after["b"],
		"the role that does not override the image renders the edit and has to move")

	// The persisted role hash answers a different question: it decides the child's revision label and
	// is what every earlier release wrote, so it keeps hashing the raw shared template and the raw
	// patch. Resolving the patch there would relabel every child that overrides a shared field on
	// controller upgrade, and leave the history scan unable to reconstruct the old label.
	persistedBefore, err := GetRolesRevisionHash(revisionFor("grp-1", "nginx:v1"))
	require.NoError(t, err)
	persistedAfter, err := GetRolesRevisionHash(revisionFor("grp-2", "nginx:v1b"))
	require.NoError(t, err)
	assert.NotEqual(t, persistedBefore["a"], persistedAfter["a"],
		"the persisted role hash covers the raw shared template, which is what earlier releases wrote")

	// A patch that repeats what the shared template already renders changes nothing the child runs,
	// so it must not move the projection either.
	plain, err := GetRolesTemplateHash(revisionForWithPatch("grp-3", "nginx:v1", ""))
	require.NoError(t, err)
	redundant, err := GetRolesTemplateHash(revisionForWithPatch("grp-4", "nginx:v1", "nginx:v1"))
	require.NoError(t, err)
	assert.Equal(t, plain["a"], redundant["a"],
		"a patch that repeats the shared template renders the same workload, so the projection stays")
}

// TestGetRolesTemplateHash_InlineAndReferencedTemplatesAgree covers the two ways a role can carry the
// same template: written into the role, or referenced through the pattern's templateRef. Both render
// the same child template, so a group switched from one form to the other has not changed what the
// child runs: the projection has to hash them the same, while the persisted role hash keeps covering
// the form the role was written in, which is what every earlier release wrote.
func TestGetRolesTemplateHash_InlineAndReferencedTemplatesAgree(t *testing.T) {
	shared := map[string]interface{}{
		"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": "demo"}},
		"spec": map[string]interface{}{"containers": []interface{}{
			map[string]interface{}{"name": "c", "image": "nginx:v1"},
		}},
	}
	revisionFor := func(name string, inline bool) *appsv1.ControllerRevision {
		pattern := map[string]interface{}{}
		if inline {
			pattern["template"] = shared
		} else {
			pattern["templateRef"] = map[string]interface{}{"name": "shared"}
		}
		raw := map[string]interface{}{
			"spec": map[string]interface{}{
				"roles": []interface{}{
					map[string]interface{}{"name": "a", "standalonePattern": pattern},
				},
				"roleTemplates": []interface{}{
					map[string]interface{}{"name": "shared", "template": shared},
				},
			},
		}
		data, err := json.Marshal(raw)
		require.NoError(t, err)
		return &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Data:       runtime.RawExtension{Raw: data},
		}
	}

	inline, err := GetRolesTemplateHash(revisionFor("grp-1", true))
	require.NoError(t, err)
	referenced, err := GetRolesTemplateHash(revisionFor("grp-2", false))
	require.NoError(t, err)
	assert.Equal(t, inline["a"], referenced["a"],
		"both forms render the same child template, so the projection cannot tell them apart")

	persistedInline, err := GetRolesRevisionHash(revisionFor("grp-1", true))
	require.NoError(t, err)
	persistedReferenced, err := GetRolesRevisionHash(revisionFor("grp-2", false))
	require.NoError(t, err)
	assert.Equal(t, "69db8f54c5", persistedInline["a"],
		"the persisted role hash is what earlier releases wrote for an inline template and must not move")
	assert.Equal(t, "77ff94f79b", persistedReferenced["a"],
		"the persisted role hash is what earlier releases wrote for a referenced template and must not move")
}

// TestGetRolesTemplateHash_UnmergeablePatchIsAnError covers a role patch the strategic merge cannot
// apply. The renderer applies the same patch to the same template and fails the role for the same
// reason, so the projection must not fall back to the unpatched body: two different unmergeable
// patches would then hash identically and the role would be credited with progress it never made.
func TestGetRolesTemplateHash_UnmergeablePatchIsAnError(t *testing.T) {
	revisionFor := func(patch interface{}) *appsv1.ControllerRevision {
		raw := map[string]interface{}{
			"spec": map[string]interface{}{
				"roles": []interface{}{
					map[string]interface{}{
						"name": "a",
						"standalonePattern": map[string]interface{}{
							"templateRef": map[string]interface{}{
								"name":  "shared",
								"patch": patch,
							},
						},
					},
				},
				"roleTemplates": []interface{}{
					map[string]interface{}{
						"name": "shared",
						"template": map[string]interface{}{
							"spec": map[string]interface{}{"containers": []interface{}{
								map[string]interface{}{"name": "c", "image": "nginx:v1"},
							}},
						},
					},
				},
			},
		}
		data, err := json.Marshal(raw)
		require.NoError(t, err)
		return &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "grp-1", Namespace: "default"},
			Data:       runtime.RawExtension{Raw: data},
		}
	}

	// The patch field is a raw JSON extension, so a body that is not an object is storable and the
	// strategic merge refuses it. Two such patches used to project as the same unpatched template.
	for _, patch := range []interface{}{
		[]interface{}{1, 2},
		"scalar",
	} {
		_, err := GetRolesTemplateHash(revisionFor(patch))
		require.ErrorContains(t, err, "failed to apply roleTemplate patch",
			"a patch the merge cannot apply has to be reported rather than hashed as the unpatched body")
	}
}

// TestGetRolesTemplateHash_ResolvesComponentPatches covers a leader-worker role: the projection
// hashes the leader and worker templates the child renders, so a shared base edit that both
// component patches override leaves every rendered template identical and must not move the
// projection. Hashing the base alone would read that edit as a template change, reset a partially
// updated role's progress and hand it a partition that rolls instances back.
func TestGetRolesTemplateHash_ResolvesComponentPatches(t *testing.T) {
	imagePatch := func(image string) map[string]interface{} {
		return map[string]interface{}{
			"spec": map[string]interface{}{"containers": []interface{}{
				map[string]interface{}{"name": "c", "image": image},
			}},
		}
	}
	// leader and worker patches may be empty, which leaves that component rendering the base.
	revisionFor := func(name, sharedImage, leaderImage, workerImage string) *appsv1.ControllerRevision {
		pattern := map[string]interface{}{
			"size":        int64(2),
			"templateRef": map[string]interface{}{"name": "shared"},
		}
		if leaderImage != "" {
			pattern["leaderTemplatePatch"] = imagePatch(leaderImage)
		}
		if workerImage != "" {
			pattern["workerTemplatePatch"] = imagePatch(workerImage)
		}
		raw := map[string]interface{}{
			"spec": map[string]interface{}{
				"roles": []interface{}{
					map[string]interface{}{"name": "lw", "leaderWorkerPattern": pattern},
				},
				"roleTemplates": []interface{}{
					map[string]interface{}{
						"name": "shared",
						"template": map[string]interface{}{
							"spec": map[string]interface{}{"containers": []interface{}{
								map[string]interface{}{"name": "c", "image": sharedImage},
							}},
						},
					},
				},
			},
		}
		data, err := json.Marshal(raw)
		require.NoError(t, err)
		return &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Data:       runtime.RawExtension{Raw: data},
		}
	}

	// Both components override the image, so the shared edit reaches nothing the child runs.
	before, err := GetRolesTemplateHash(revisionFor("grp-1", "nginx:v1", "nginx:leader", "nginx:worker"))
	require.NoError(t, err)
	after, err := GetRolesTemplateHash(revisionFor("grp-2", "nginx:v1b", "nginx:leader", "nginx:worker"))
	require.NoError(t, err)
	assert.Equal(t, before["lw"], after["lw"],
		"both component patches override the image, so the shared edit does not change what either component renders")

	// The persisted role hash keeps the raw base and the raw patches, which is what earlier releases
	// wrote and what the child's revision label was built from.
	persistedBefore, err := GetRolesRevisionHash(revisionFor("grp-1", "nginx:v1", "nginx:leader", "nginx:worker"))
	require.NoError(t, err)
	persistedAfter, err := GetRolesRevisionHash(revisionFor("grp-2", "nginx:v1b", "nginx:leader", "nginx:worker"))
	require.NoError(t, err)
	assert.NotEqual(t, persistedBefore["lw"], persistedAfter["lw"],
		"the persisted role hash covers the raw shared template, which is what earlier releases wrote")

	// With only the leader patched, the worker still renders the shared image, so the same edit has
	// to move the projection.
	partialBefore, err := GetRolesTemplateHash(revisionFor("grp-3", "nginx:v1", "nginx:leader", ""))
	require.NoError(t, err)
	partialAfter, err := GetRolesTemplateHash(revisionFor("grp-4", "nginx:v1b", "nginx:leader", ""))
	require.NoError(t, err)
	assert.NotEqual(t, partialBefore["lw"], partialAfter["lw"],
		"the worker renders the shared image, so editing it changes what the child runs")

	// A patch that only repeats what the base template already renders changes nothing either
	// component runs, so adding the first component patch must not move the projection: the raw
	// patches are resolved into the hashed templates rather than hashed themselves.
	absent, err := GetRolesTemplateHash(revisionFor("grp-7", "nginx:v1", "", ""))
	require.NoError(t, err)
	redundantLeader, err := GetRolesTemplateHash(revisionFor("grp-8", "nginx:v1", "nginx:v1", ""))
	require.NoError(t, err)
	assert.Equal(t, absent["lw"], redundantLeader["lw"],
		"a leader patch that repeats the shared image renders the same leader template, so the projection stays")
	redundantBoth, err := GetRolesTemplateHash(revisionFor("grp-9", "nginx:v1", "nginx:v1", "nginx:v1"))
	require.NoError(t, err)
	assert.Equal(t, absent["lw"], redundantBoth["lw"],
		"both components still render the shared image, so the projection stays")

	// Editing a component patch changes what that component renders, so the projection moves.
	patched, err := GetRolesTemplateHash(revisionFor("grp-5", "nginx:v1", "nginx:leader", "nginx:worker"))
	require.NoError(t, err)
	repatched, err := GetRolesTemplateHash(revisionFor("grp-6", "nginx:v1", "nginx:leader-2", "nginx:worker"))
	require.NoError(t, err)
	assert.NotEqual(t, patched["lw"], repatched["lw"],
		"the leader patch decides what the leader renders, so editing it moves the projection")
}

// TestGetRolesTemplateHashPerRole_UnmergeablePatchStaysWithItsRole covers a projection that cannot
// resolve one role's template. The failure has to stay with that role: the renderer applies the
// same patch to the same template and reports the error against the role, so the sibling roles must
// still get their hashes instead of the whole group failing on one role's patch.
func TestGetRolesTemplateHashPerRole_UnmergeablePatchStaysWithItsRole(t *testing.T) {
	raw := map[string]interface{}{
		"spec": map[string]interface{}{
			"roles": []interface{}{
				map[string]interface{}{
					"name": "broken",
					"standalonePattern": map[string]interface{}{
						"templateRef": map[string]interface{}{
							"name": "shared",
							// A container entry without the name merge key: strategic merge cannot
							// place it, and the renderer fails this role for the same reason.
							"patch": map[string]interface{}{
								"spec": map[string]interface{}{"containers": []interface{}{
									map[string]interface{}{"image": "nginx:v2"},
								}},
							},
						},
					},
				},
				map[string]interface{}{
					"name": "sibling",
					"standalonePattern": map[string]interface{}{
						"templateRef": map[string]interface{}{"name": "shared"},
					},
				},
			},
			"roleTemplates": []interface{}{
				map[string]interface{}{
					"name": "shared",
					"template": map[string]interface{}{
						"spec": map[string]interface{}{"containers": []interface{}{
							map[string]interface{}{"name": "c", "image": "nginx:v1"},
						}},
					},
				},
			},
		},
	}
	data, err := json.Marshal(raw)
	require.NoError(t, err)
	revision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "grp-1", Namespace: "default"},
		Data:       runtime.RawExtension{Raw: data},
	}

	hashes, roleErrs, err := GetRolesTemplateHashPerRole(revision)
	require.NoError(t, err, "one unmergeable role patch is not a group-wide failure")
	require.Error(t, roleErrs["broken"], "the unmergeable role has to report its own failure")
	require.NotEmpty(t, hashes["sibling"], "the sibling has to keep its projection")
	require.NotContains(t, hashes, "broken", "a role the projection could not resolve has no hash")

	// The all-or-nothing form still reports the failure, so callers that treat the projection as a
	// single value do not silently accept a group with an unresolved role.
	_, err = GetRolesTemplateHash(revision)
	require.Error(t, err)
	require.Contains(t, err.Error(), `role "broken"`)
}
