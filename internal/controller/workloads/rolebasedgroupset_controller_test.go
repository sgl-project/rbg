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
	"encoding/json"
	"fmt"
	"testing"

	"strings"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/rbgs/api/workloads/constants"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	wrappersv2 "sigs.k8s.io/rbgs/test/wrappers/v1alpha2"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestRoleBasedGroupSetReconciler_scaleUp tests the scaleUp function.
func TestRoleBasedGroupSetReconciler_scaleUp(t *testing.T) {
	// Setup test scheme
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// Create a RoleBasedGroupSet for testing
	rbgset := &workloadsv1alpha2.RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbgset",
			Namespace: "default",
			UID:       "test-uid",
		},
		Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
			GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{Name: "role-1"},
						{Name: "role-2"},
					},
				},
			},
		},
	}

	tests := []struct {
		name        string
		count       int
		expectError bool
	}{
		{
			name:        "Create 3 RBGs",
			count:       3,
			expectError: false,
		},
		{
			name:        "Create 0 RBGs",
			count:       0,
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				// Create test reconciler with a fake client
				r := &RoleBasedGroupSetReconciler{
					client: fake.NewClientBuilder().WithScheme(scheme).Build(),
					scheme: scheme,
				}

				// The new scaleUp function expects a list of objects to create.
				// We generate this list based on the test case count.
				var rbgsToCreate []*workloadsv1alpha2.RoleBasedGroup
				for i := 0; i < tt.count; i++ {
					rbgsToCreate = append(rbgsToCreate, newRBGForSet(rbgset, i))
				}

				err := r.scaleUp(context.Background(), rbgset, rbgsToCreate)
				if tt.expectError {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}

				// Verify the result by listing the created objects.
				var rbglist workloadsv1alpha2.RoleBasedGroupList
				opts := []client.ListOption{
					client.InNamespace(rbgset.Namespace),
					client.MatchingLabels{constants.GroupSetNameLabelKey: rbgset.Name},
				}
				err = r.client.List(context.Background(), &rbglist, opts...)
				assert.NoError(t, err)
				assert.Equal(t, tt.count, len(rbglist.Items))
			},
		)
	}
}

// TestRoleBasedGroupSetReconciler_scaleDown tests the scaleDown function.
func TestRoleBasedGroupSetReconciler_scaleDown(t *testing.T) {
	// Setup test scheme
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	rbgBase := []workloadsv1alpha2.RoleBasedGroup{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rbg-0",
				Namespace: "default",
				Labels: map[string]string{
					constants.GroupSetNameLabelKey:  "rbgs-test",
					constants.GroupSetIndexLabelKey: "0",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rbg-1",
				Namespace: "default",
				Labels: map[string]string{
					constants.GroupSetNameLabelKey:  "rbgs-test",
					constants.GroupSetIndexLabelKey: "1",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rbg-2",
				Namespace: "default",
				Labels: map[string]string{
					constants.GroupSetNameLabelKey:  "rbgs-test",
					constants.GroupSetIndexLabelKey: "2",
				},
			},
		},
	}

	tests := []struct {
		name                string
		initialRBGs         []workloadsv1alpha2.RoleBasedGroup
		rbgsToDeleteIndices []int // Indices from initialRBGs to delete
		expectedNamesLeft   []string
	}{
		{
			name:                "Delete 2 out of 3 RBGs",
			initialRBGs:         rbgBase,
			rbgsToDeleteIndices: []int{0, 2}, // Delete rbg-1 and rbg-3
			expectedNamesLeft:   []string{"rbg-1"},
		},
		{
			name:                "Delete all RBGs",
			initialRBGs:         rbgBase,
			rbgsToDeleteIndices: []int{0, 1, 2},
			expectedNamesLeft:   []string{},
		},
		{
			name:                "Delete 0 items",
			initialRBGs:         rbgBase,
			rbgsToDeleteIndices: []int{},
			expectedNamesLeft:   []string{"rbg-0", "rbg-1", "rbg-2"},
		},
		{
			name:                "Delete from an empty list",
			initialRBGs:         []workloadsv1alpha2.RoleBasedGroup{},
			rbgsToDeleteIndices: []int{},
			expectedNamesLeft:   []string{},
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				// Prepare initial objects for the fake client
				objs := make([]runtime.Object, len(tt.initialRBGs))
				for i := range tt.initialRBGs {
					objs[i] = &tt.initialRBGs[i]
				}
				r := &RoleBasedGroupSetReconciler{
					client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build(),
				}

				// The new scaleDown function expects an explicit list of objects to delete.
				var rbgsToDelete []*workloadsv1alpha2.RoleBasedGroup
				for _, index := range tt.rbgsToDeleteIndices {
					// We need to pass pointers to copies to avoid issues with loop variables.
					rbgCopy := tt.initialRBGs[index].DeepCopy()
					rbgsToDelete = append(rbgsToDelete, rbgCopy)
				}

				err := r.scaleDown(context.Background(), rbgsToDelete, nil)
				assert.NoError(t, err)

				// Verify the result by listing the remaining objects.
				var leftRbgList workloadsv1alpha2.RoleBasedGroupList
				opts := []client.ListOption{
					client.InNamespace("default"),
					client.MatchingLabels{constants.GroupSetNameLabelKey: "rbgs-test"},
				}
				err = r.client.List(context.Background(), &leftRbgList, opts...)
				assert.NoError(t, err)
				assert.Equal(t, len(tt.expectedNamesLeft), len(leftRbgList.Items))

				// Check if the correct items are left.
				remainingNames := make(map[string]bool)
				for _, rbg := range leftRbgList.Items {
					remainingNames[rbg.Name] = true
				}
				for _, expectedName := range tt.expectedNamesLeft {
					assert.True(
						t, remainingNames[expectedName],
						fmt.Sprintf("Expected RBG %s to remain, but it was deleted", expectedName),
					)
				}
			},
		)
	}
}

// TestRolesEqual_DoesNotMutateInputs proves the normalized comparison keeps the
// caller's RoleSpecs untouched. rolesEqual previously normalized in place through
// the shared *RolloutStrategy/*RollingUpdate pointers, which reached into the
// informer-cache objects being compared; the deep copy added here must prevent that.
func TestRolesEqual_DoesNotMutateInputs(t *testing.T) {
	parent := []workloadsv1alpha2.RoleSpec{
		{
			Name: "role-1",
			RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdate{
					Type: workloadsv1alpha2.LegacyRecreateUpdateStrategyType,
				},
			},
		},
	}
	child := []workloadsv1alpha2.RoleSpec{
		{
			Name: "role-1",
			RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
				RollingUpdate: &workloadsv1alpha2.RollingUpdate{
					Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
				},
			},
		},
	}

	parentBefore := parent[0].RolloutStrategy.RollingUpdate.Type
	childBefore := child[0].RolloutStrategy.RollingUpdate.Type

	r := &RoleBasedGroupSetReconciler{}
	if !r.rolesEqual(parent, child) {
		t.Fatal("legacy vs normalized spellings should compare equal")
	}

	if got := parent[0].RolloutStrategy.RollingUpdate.Type; got != parentBefore {
		t.Errorf("rolesEqual mutated the parent input: got %q, want %q", got, parentBefore)
	}
	if got := child[0].RolloutStrategy.RollingUpdate.Type; got != childBefore {
		t.Errorf("rolesEqual mutated the child input: got %q, want %q", got, childBefore)
	}
}

// TestRoleBasedGroupSetReconciler_needsUpdate tests the needsUpdate method.
func TestRoleBasedGroupSetReconciler_needsUpdate(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	tests := []struct {
		name           string
		rbgset         *workloadsv1alpha2.RoleBasedGroupSet
		rbg            *workloadsv1alpha2.RoleBasedGroup
		expectedUpdate bool
	}{
		{
			name: "RBG needs update - different roles",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-rbgset",
					Namespace: "default",
				},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{
								{Name: "new-role"},
							},
						},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-rbgset",
					Namespace: "default",
					UID:       "test-uid",
				},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{Name: "old-role"},
					},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "RBG needs update - template annotation added",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Annotations: map[string]string{
							"app.io/env": "prod",
						},
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
						},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "RBG needs update - template annotation removed",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
						},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{"app.io/env": "prod"},
				},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "RBG needs update - template label added",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Labels: map[string]string{"tier": "backend"},
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
						},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
					},
				},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "RBG needs update - template label removed",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
						},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
						"tier":                          "backend", // extra label not in template
					},
				},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "RBG no update needed - roles and metadata all match",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Labels:      map[string]string{"tier": "backend"},
						Annotations: map[string]string{"app.io/env": "prod"},
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
						},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
						"tier":                          "backend",
					},
					Annotations: map[string]string{"app.io/env": "prod"},
				},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
				},
			},
			expectedUpdate: false,
		},
		{
			name: "RBG no update needed - empty template metadata",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
						},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
				},
			},
			expectedUpdate: false,
		},

		{
			name: "RBG needs update - strategy type really differs after normalization",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{
								{
									Name: "role-1",
									RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
										RollingUpdate: &workloadsv1alpha2.RollingUpdate{
											Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
										},
									},
								},
							},
						},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{
							Name: "role-1",
							RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
								RollingUpdate: &workloadsv1alpha2.RollingUpdate{
									Type: workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType,
								},
							},
						},
					},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "RBG no update needed - legacy strategy spelling differs only",
			// A pre-webhook RoleBasedGroupSet template can keep the v1alpha1 "Recreate"
			// spelling while its children carry the webhook-normalized "RecreatePod".
			// The normalized comparison must treat that spelling-only delta as equal, or
			// the controller would re-issue child updates forever.
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{
								{
									Name: "role-1",
									RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
										RollingUpdate: &workloadsv1alpha2.RollingUpdate{
											Type: workloadsv1alpha2.LegacyRecreateUpdateStrategyType,
										},
									},
								},
							},
						},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{
							Name: "role-1",
							RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
								RollingUpdate: &workloadsv1alpha2.RollingUpdate{
									Type: workloadsv1alpha2.RecreatePodUpdateStrategyType,
								},
							},
						},
					},
				},
			},
			expectedUpdate: false,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				r := &RoleBasedGroupSetReconciler{}
				result := r.needsUpdate(tt.rbgset, tt.rbg)
				assert.Equal(t, tt.expectedUpdate, result)
			},
		)
	}
}

func TestRoleBasedGroupSetReconciler_NeedsUpdateEmptyRoleTemplates(t *testing.T) {
	for _, tt := range []struct {
		name     string
		template string
	}{
		{name: "env", template: `{"spec":{"containers":[{"name":"worker","image":"test:v1","env":[]}]}}`},
		{name: "nodeSelector", template: `{"spec":{"nodeSelector":{}}}`},
		{name: "tolerations", template: `{"spec":{"tolerations":[]}}`},
		{name: "labels", template: `{"metadata":{"labels":{}}}`},
		{name: "annotations", template: `{"metadata":{"annotations":{}}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set := &workloadsv1alpha2.RoleBasedGroupSet{}
			set.Spec.GroupTemplate.Spec.RoleTemplates = []workloadsv1alpha2.RoleTemplate{{
				Name: "worker",
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "worker", Image: "test:v1"}},
				}},
			}}
			require.NoError(t, json.Unmarshal([]byte(tt.template), &set.Spec.GroupTemplate.Spec.RoleTemplates[0].Template))
			original := set.DeepCopy()
			data, err := json.Marshal(newRBGForSet(set, 0))
			require.NoError(t, err)
			child := &workloadsv1alpha2.RoleBasedGroup{}
			require.NoError(t, json.Unmarshal(data, child))
			require.NotEqual(t, set.Spec.GroupTemplate.Spec.RoleTemplates, child.Spec.RoleTemplates,
				"the JSON round trip must omit the explicit empty collection")

			r := &RoleBasedGroupSetReconciler{}
			assert.False(t, r.needsUpdate(set, child))
			assert.Equal(t, original, set, "comparison must not mutate the template")
			child.Spec.RoleTemplates[0].Template.Spec.Containers[0].Image = "test:v2"
			assert.True(t, r.needsUpdate(set, child), "real template changes must still require an update")
		})
	}
}

func TestRoleBasedGroupSetReconciler_NeedsUpdateRoleTemplateOrder(t *testing.T) {
	set := &workloadsv1alpha2.RoleBasedGroupSet{}
	set.Spec.GroupTemplate.Spec.RoleTemplates = []workloadsv1alpha2.RoleTemplate{
		{Name: "prefill", Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "worker", Image: "test:v1"}},
		}}},
		{Name: "decode", Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "worker", Image: "test:v2"}},
		}}},
	}
	child := newRBGForSet(set, 0)
	child.Spec.RoleTemplates[0], child.Spec.RoleTemplates[1] = child.Spec.RoleTemplates[1], child.Spec.RoleTemplates[0]
	setBefore, childBefore := set.DeepCopy(), child.DeepCopy()

	r := &RoleBasedGroupSetReconciler{}
	assert.False(t, r.needsUpdate(set, child), "template order must not read as a change")
	assert.Equal(t, setBefore, set, "comparison must not reorder the template")
	assert.Equal(t, childBefore, child, "comparison must not reorder the child")

	child.Spec.RoleTemplates[0].Template.Spec.Containers[0].Image = "test:v3"
	assert.True(t, r.needsUpdate(set, child), "real template changes must still require an update")
}

// TestRoleBasedGroupSetReconciler_needsTemplateAnnotationUpdate tests the needsTemplateAnnotationUpdate method.
func TestRoleBasedGroupSetReconciler_needsTemplateAnnotationUpdate(t *testing.T) {
	tests := []struct {
		name           string
		rbgset         *workloadsv1alpha2.RoleBasedGroupSet
		rbg            *workloadsv1alpha2.RoleBasedGroup
		expectedUpdate bool
	}{
		{
			name: "RBG has annotation, template doesn't",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{"app.io/env": "prod"},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "Template has annotation, RBG doesn't",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Annotations: map[string]string{"app.io/env": "prod"},
					},
				},
			},
			rbg:            &workloadsv1alpha2.RoleBasedGroup{},
			expectedUpdate: true,
		},
		{
			name: "Different annotation values",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Annotations: map[string]string{"app.io/env": "prod"},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{"app.io/env": "staging"},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "Same annotation values",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Annotations: map[string]string{"app.io/env": "prod"},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{"app.io/env": "prod"},
				},
			},
			expectedUpdate: false,
		},
		{
			name: "Both empty",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{},
				},
			},
			rbg:            &workloadsv1alpha2.RoleBasedGroup{},
			expectedUpdate: false,
		},
		{
			name: "RBG carries a controller-owned annotation the template lacks",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{constants.DiscoveryConfigModeAnnotationKey: "refine"},
				},
			},
			expectedUpdate: false,
		},
		{
			name: "RBG carries a template-owned annotation the template lacks",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{constants.DiscoveryConfigVersionAnnotationKey: "v1"},
				},
			},
			expectedUpdate: true,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				r := &RoleBasedGroupSetReconciler{}
				result := r.needsTemplateAnnotationUpdate(tt.rbgset, tt.rbg)
				assert.Equal(t, tt.expectedUpdate, result)
			},
		)
	}
}

// TestRoleBasedGroupSetReconciler_needsTemplateLabelUpdate tests the needsTemplateLabelUpdate method.
func TestRoleBasedGroupSetReconciler_needsTemplateLabelUpdate(t *testing.T) {
	tests := []struct {
		name           string
		rbgset         *workloadsv1alpha2.RoleBasedGroupSet
		rbg            *workloadsv1alpha2.RoleBasedGroup
		expectedUpdate bool
	}{
		{
			name: "RBG has extra non-system label not in template",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
						"tier":                          "backend",
					},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "Template has label, RBG doesn't",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Labels: map[string]string{"tier": "backend"},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
					},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "Different label values",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Labels: map[string]string{"tier": "frontend"},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
						"tier":                          "backend",
					},
				},
			},
			expectedUpdate: true,
		},
		{
			name: "Labels match, system labels ignored in comparison",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Labels: map[string]string{"tier": "backend"},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
						"tier":                          "backend",
					},
				},
			},
			expectedUpdate: false,
		},
		{
			name: "System labels only, no template labels",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
					},
				},
			},
			expectedUpdate: false,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				r := &RoleBasedGroupSetReconciler{}
				result := r.needsTemplateLabelUpdate(tt.rbgset, tt.rbg)
				assert.Equal(t, tt.expectedUpdate, result)
			},
		)
	}
}

// TestNewRBGForSet_MetadataPropagation tests that newRBGForSet correctly propagates
// groupTemplate.labels and groupTemplate.annotations to the child RBG.
func TestNewRBGForSet_MetadataPropagation(t *testing.T) {
	tests := []struct {
		name                string
		rbgset              *workloadsv1alpha2.RoleBasedGroupSet
		index               int
		expectedLabels      map[string]string
		expectedAnnotations map[string]string
	}{
		{
			name: "Template labels and annotations are propagated",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset", Namespace: "default"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Labels:      map[string]string{"tier": "backend", "env": "prod"},
						Annotations: map[string]string{"app.io/config": "v1"},
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
						},
					},
				},
			},
			index: 2,
			expectedLabels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "2",
				"tier":                          "backend",
				"env":                           "prod",
			},
			expectedAnnotations: map[string]string{
				"app.io/config": "v1",
				constants.DiscoveryConfigVersionAnnotationKey: string(constants.DiscoveryConfigVersionV1Alpha1),
			},
		},
		{
			name: "Empty template metadata produces system labels and the historical discovery version",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset", Namespace: "default"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
						},
					},
				},
			},
			index: 0,
			expectedLabels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "0",
			},
			expectedAnnotations: map[string]string{
				constants.DiscoveryConfigVersionAnnotationKey: string(constants.DiscoveryConfigVersionV1Alpha1),
			},
		},
		{
			name: "Template label does not override system-managed labels",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset", Namespace: "default"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						// Attempting to override a system label via template is ignored
						// because system labels are written after template labels.
						Labels: map[string]string{
							constants.GroupSetIndexLabelKey: "99",
							"tier":                          "backend",
						},
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{
							Roles: []workloadsv1alpha2.RoleSpec{{Name: "role-1"}},
						},
					},
				},
			},
			index: 1,
			expectedLabels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "1", // system label wins, index is 1 not 99
				"tier":                          "backend",
			},
			expectedAnnotations: map[string]string{
				constants.DiscoveryConfigVersionAnnotationKey: string(constants.DiscoveryConfigVersionV1Alpha1),
			},
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				rbg := newRBGForSet(tt.rbgset, tt.index)
				assert.Equal(t, tt.expectedLabels, rbg.Labels)
				assert.Equal(t, tt.expectedAnnotations, rbg.Annotations)
				assert.Equal(
					t,
					fmt.Sprintf("%s-%d", tt.rbgset.Name, tt.index),
					rbg.Name,
				)
				assert.Equal(t, tt.rbgset.Namespace, rbg.Namespace)
			},
		)
	}
}

// TestNewRBGForSet_NormalizesLegacyStrategyType proves a child RBG built from a
// legacy template never carries a value the v1alpha2 CRD enum rejects, even when
// webhooks are disabled (and therefore the RBGS defaulter never ran on the stored
// template).
func TestNewRBGForSet_NormalizesLegacyStrategyType(t *testing.T) {
	rbgset := &workloadsv1alpha2.RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
			GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{
							Name: "role-1",
							RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
								RollingUpdate: &workloadsv1alpha2.RollingUpdate{
									Type: workloadsv1alpha2.LegacyRecreateUpdateStrategyType,
								},
							},
						},
						{
							Name: "role-2",
							RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
								RollingUpdate: &workloadsv1alpha2.RollingUpdate{
									Type: workloadsv1alpha2.UpdateStrategyType(""),
								},
							},
						},
						{
							Name: "role-3",
							RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
								RollingUpdate: &workloadsv1alpha2.RollingUpdate{
									// Deprecated value that must still pass through unchanged.
									Type: workloadsv1alpha2.UpdateStrategyType("InPlaceOnly"),
								},
							},
						},
					},
				},
			},
		},
	}

	rbg := newRBGForSet(rbgset, 0)
	got := rbg.Spec.Roles
	if len(got) != 3 {
		t.Fatalf("expected 3 roles, got %d", len(got))
	}
	if got[0].RolloutStrategy.RollingUpdate.Type != workloadsv1alpha2.RecreatePodUpdateStrategyType {
		t.Errorf("legacy Recreate not normalized: got %q", got[0].RolloutStrategy.RollingUpdate.Type)
	}
	if got[1].RolloutStrategy.RollingUpdate.Type != workloadsv1alpha2.InPlaceIfPossibleUpdateStrategyType {
		t.Errorf("empty type not defaulted: got %q", got[1].RolloutStrategy.RollingUpdate.Type)
	}
	if got[2].RolloutStrategy.RollingUpdate.Type != workloadsv1alpha2.UpdateStrategyType("InPlaceOnly") {
		t.Errorf("valid type was changed: got %q", got[2].RolloutStrategy.RollingUpdate.Type)
	}

	// Building the child must not mutate the parent template.
	if parentType := rbgset.Spec.GroupTemplate.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type; parentType != workloadsv1alpha2.LegacyRecreateUpdateStrategyType {
		t.Errorf("parent template was mutated: got %q", parentType)
	}
	if parentType := rbgset.Spec.GroupTemplate.Spec.Roles[1].RolloutStrategy.RollingUpdate.Type; parentType != workloadsv1alpha2.UpdateStrategyType("") {
		t.Errorf("parent template was mutated: got %q", parentType)
	}
}

// TestRoleBasedGroupSetReconciler_updateExistingRBGs_NormalizesLegacyStrategy
// drives the update path (not just newRBGForSet) with a legacy template and proves
// the child is stored with the normalized strategy type, so a pre-webhook template
// cannot poison an updated child even when webhooks are disabled.
func TestRoleBasedGroupSetReconciler_updateExistingRBGs_NormalizesLegacyStrategy(t *testing.T) {
	s := runtime.NewScheme()
	if err := workloadsv1alpha2.AddToScheme(s); err != nil {
		t.Fatal(err)
	}

	const (
		ns        = "default"
		setName   = "test-rbgset"
		childName = "test-rbgset-0"
	)
	rbgset := &workloadsv1alpha2.RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: setName, Namespace: ns},
		Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
			GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{
							Name: "role-1",
							RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
								RollingUpdate: &workloadsv1alpha2.RollingUpdate{
									Type: workloadsv1alpha2.LegacyRecreateUpdateStrategyType,
								},
							},
						},
					},
				},
			},
		},
	}
	child := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      childName,
			Namespace: ns,
			Labels: map[string]string{
				constants.GroupSetNameLabelKey:  setName,
				constants.GroupSetIndexLabelKey: "0",
			},
		},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{
			Roles: []workloadsv1alpha2.RoleSpec{
				{
					Name: "role-1",
					RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
						RollingUpdate: &workloadsv1alpha2.RollingUpdate{
							Type: workloadsv1alpha2.LegacyRecreateUpdateStrategyType,
						},
					},
				},
			},
		},
	}

	r := &RoleBasedGroupSetReconciler{
		client: fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(child).Build(),
	}
	if err := r.updateExistingRBGs(context.Background(), rbgset, []*workloadsv1alpha2.RoleBasedGroup{child}); err != nil {
		t.Fatalf("updateExistingRBGs: %v", err)
	}

	stored := &workloadsv1alpha2.RoleBasedGroup{}
	if err := r.client.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: childName}, stored); err != nil {
		t.Fatalf("get child: %v", err)
	}
	if got := stored.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type; got != workloadsv1alpha2.RecreatePodUpdateStrategyType {
		t.Errorf("child stored with legacy type: got %q, want %q", got, workloadsv1alpha2.RecreatePodUpdateStrategyType)
	}
	// The parent template must be left untouched.
	if got := rbgset.Spec.GroupTemplate.Spec.Roles[0].RolloutStrategy.RollingUpdate.Type; got != workloadsv1alpha2.LegacyRecreateUpdateStrategyType {
		t.Errorf("parent template was mutated: got %q", got)
	}
}

// TestRoleBasedGroupSetReconciler_needsUpdate_HealsStoredLegacyStrategy proves
// the update gate still fires when the only difference between child and template
// is the stored legacy update-strategy spelling. KEP-576 made a missing
// discovery-config annotation non-diverging, which removed the incidental write
// that used to heal such children; without this gate a v0.7.0/v0.8.0 set child
// keeps the pre-enum spelling forever and the recorded one-hop upgrade migration
// never runs.
func TestRoleBasedGroupSetReconciler_needsUpdate_HealsStoredLegacyStrategy(t *testing.T) {
	legacyTemplate := &workloadsv1alpha2.RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
			GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{
						{
							Name: "role-1",
							RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
								RollingUpdate: &workloadsv1alpha2.RollingUpdate{
									Type: workloadsv1alpha2.LegacyRecreateUpdateStrategyType,
								},
							},
						},
					},
				},
			},
		},
	}
	newChild := func(strategyType workloadsv1alpha2.UpdateStrategyType) *workloadsv1alpha2.RoleBasedGroup {
		return &workloadsv1alpha2.RoleBasedGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-rbgset-0",
				Namespace: "default",
				Labels: map[string]string{
					constants.GroupSetNameLabelKey:  "test-rbgset",
					constants.GroupSetIndexLabelKey: "0",
				},
			},
			Spec: workloadsv1alpha2.RoleBasedGroupSpec{
				Roles: []workloadsv1alpha2.RoleSpec{
					{
						Name: "role-1",
						RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
							RollingUpdate: &workloadsv1alpha2.RollingUpdate{
								Type: strategyType,
							},
						},
					},
				},
			},
		}
	}
	r := &RoleBasedGroupSetReconciler{}

	if !r.needsUpdate(legacyTemplate, newChild(workloadsv1alpha2.LegacyRecreateUpdateStrategyType)) {
		t.Error("child with the stored legacy spelling was not selected for the one-time heal")
	}
	if r.needsUpdate(legacyTemplate, newChild(workloadsv1alpha2.RecreatePodUpdateStrategyType)) {
		t.Error("child with the normalized spelling keeps being selected for updates")
	}
}

// TestRoleBasedGroupSetReconciler_needsUpdate_LeavesUnsetStrategyTypeAlone covers a
// child whose rollingUpdate block has no type, the shape v0.8.0 stored for a role
// such as rollingUpdate: {maxUnavailable: 1}. An unset type is not a legacy
// spelling, so the update-strategy heal must not select the child for a rewrite.
func TestRoleBasedGroupSetReconciler_needsUpdate_LeavesUnsetStrategyTypeAlone(t *testing.T) {
	role := workloadsv1alpha2.RoleSpec{
		Name: "role-1",
		RolloutStrategy: &workloadsv1alpha2.RolloutStrategy{
			RollingUpdate: &workloadsv1alpha2.RollingUpdate{},
		},
	}
	rbgset := &workloadsv1alpha2.RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset", Namespace: "default"},
		Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
			GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{*role.DeepCopy()}},
			},
		},
	}
	child := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbgset-0",
			Namespace: "default",
			Labels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "0",
			},
		},
		Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{*role.DeepCopy()}},
	}
	r := &RoleBasedGroupSetReconciler{}
	if r.needsUpdateStrategyTypeHeal(child) {
		t.Error("child with an unset strategy type was selected for the update-strategy heal")
	}
	if r.needsUpdate(rbgset, child) {
		t.Error("child with an unset strategy type was selected for a rewrite")
	}
}

// TestSyncRBGMetadata tests the syncRBGMetadata method.
func TestSyncRBGMetadata(t *testing.T) {
	tests := []struct {
		name                string
		rbgset              *workloadsv1alpha2.RoleBasedGroupSet
		rbg                 *workloadsv1alpha2.RoleBasedGroup
		expectedLabels      map[string]string
		expectedAnnotations map[string]string
	}{
		{
			name: "Syncs template labels and annotations, preserves system labels",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Labels:      map[string]string{"tier": "backend"},
						Annotations: map[string]string{"app.io/env": "prod"},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "1",
						"old-label":                     "old-value",
					},
					Annotations: map[string]string{"old-annotation": "old-value"},
				},
			},
			expectedLabels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "1",
				"tier":                          "backend",
			},
			expectedAnnotations: map[string]string{"app.io/env": "prod"},
		},
		{
			name: "Clears annotations when template has none",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
					},
					Annotations: map[string]string{"stale-annotation": "value"},
				},
			},
			expectedLabels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "0",
			},
			expectedAnnotations: nil,
		},
		{
			name: "Removes extra non-system labels not in template",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Labels: map[string]string{"env": "prod"},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
						"stale-label":                   "old",
					},
				},
			},
			expectedLabels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "0",
				"env":                           "prod",
			},
			expectedAnnotations: nil,
		},
		{
			name: "Preserves controller-owned annotations while clearing the rest",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Annotations: map[string]string{"app.io/env": "prod"},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
					},
					Annotations: map[string]string{
						constants.DiscoveryConfigModeAnnotationKey: "refine",
						"stale-annotation":                         "value",
					},
				},
			},
			expectedLabels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "0",
			},
			expectedAnnotations: map[string]string{
				constants.DiscoveryConfigModeAnnotationKey: "refine",
				"app.io/env": "prod",
			},
		},
		{
			name: "Keeps a controller-owned annotation when the template has none",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
					},
					Annotations: map[string]string{constants.DiscoveryConfigModeAnnotationKey: "legacy"},
				},
			},
			expectedLabels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "0",
			},
			expectedAnnotations: map[string]string{constants.DiscoveryConfigModeAnnotationKey: "legacy"},
		},
		{
			name: "Returns a template-owned annotation to v1alpha1 when the template lacks it",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
					},
					Annotations: map[string]string{constants.DiscoveryConfigVersionAnnotationKey: "v1"},
				},
			},
			expectedLabels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "0",
			},
			expectedAnnotations: map[string]string{
				constants.DiscoveryConfigVersionAnnotationKey: string(constants.DiscoveryConfigVersionV1Alpha1),
			},
		},
		{
			name: "Overwrites a direct child edit of a template-owned annotation",
			rbgset: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset"},
				Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
					GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Annotations: map[string]string{
							constants.DiscoveryConfigVersionAnnotationKey: "v1",
							"app.io/env": "prod",
						},
					},
				},
			},
			rbg: &workloadsv1alpha2.RoleBasedGroup{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						constants.GroupSetNameLabelKey:  "test-rbgset",
						constants.GroupSetIndexLabelKey: "0",
					},
					Annotations: map[string]string{
						constants.DiscoveryConfigVersionAnnotationKey: "v1alpha1",
					},
				},
			},
			expectedLabels: map[string]string{
				constants.GroupSetNameLabelKey:  "test-rbgset",
				constants.GroupSetIndexLabelKey: "0",
			},
			expectedAnnotations: map[string]string{
				constants.DiscoveryConfigVersionAnnotationKey: "v1",
				"app.io/env": "prod",
			},
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				r := &RoleBasedGroupSetReconciler{}
				r.syncRBGMetadata(tt.rbgset, tt.rbg)
				assert.Equal(t, tt.expectedLabels, tt.rbg.Labels)
				assert.Equal(t, tt.expectedAnnotations, tt.rbg.Annotations)
			},
		)
	}
}

// TestRoleBasedGroupSetReconciler_Reconcile_OptimizedOrder tests the optimized operation order.
// This test verifies that when both role changes and replica reduction occur,
// the controller deletes excess RBGs first, then updates remaining ones.
func TestRoleBasedGroupSetReconciler_Reconcile_OptimizedOrder(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	// Setup: 4 RBGs with old role, scale down to 2 with new role and updated metadata
	initialRBGSet := &workloadsv1alpha2.RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rbgset",
			Namespace: "default",
		},
		Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
			Replicas: ptr.To(int32(2)), // Reduced from 4 to 2
			GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
				Labels:      map[string]string{"env": "prod"},
				Annotations: map[string]string{constants.GroupExclusiveTopologyKey: "new-exclusive"},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{
					Roles: []workloadsv1alpha2.RoleSpec{{Name: "new-role"}},
				},
			},
		},
	}

	// Create 4 existing RBGs with old role and stale metadata
	existingRBGs := []runtime.Object{initialRBGSet}
	for i := 0; i < 4; i++ {
		rbg := &workloadsv1alpha2.RoleBasedGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("test-rbgset-%d", i),
				Namespace: "default",
				Labels: map[string]string{
					constants.GroupSetNameLabelKey:  "test-rbgset",
					constants.GroupSetIndexLabelKey: fmt.Sprintf("%d", i),
				},
				Annotations: map[string]string{
					constants.GroupExclusiveTopologyKey: "old-exclusive",
				},
			},
			Spec: workloadsv1alpha2.RoleBasedGroupSpec{
				Roles: []workloadsv1alpha2.RoleSpec{{Name: "old-role"}},
			},
		}
		existingRBGs = append(existingRBGs, rbg)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithRuntimeObjects(existingRBGs...).
		WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroupSet{}).Build()
	r := &RoleBasedGroupSetReconciler{client: c, apiReader: c, scheme: scheme}

	// Run reconcile
	_, err := r.Reconcile(
		context.TODO(), ctrl.Request{
			NamespacedName: types.NamespacedName{
				Namespace: "default",
				Name:      "test-rbgset",
			},
		},
	)
	assert.NoError(t, err)

	// Verify results: should have exactly 2 RBGs
	var rbgList workloadsv1alpha2.RoleBasedGroupList
	err = r.client.List(
		context.Background(), &rbgList,
		client.InNamespace("default"),
		client.MatchingLabels{constants.GroupSetNameLabelKey: "test-rbgset"},
	)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(rbgList.Items))

	// Verify remaining RBGs have updated roles, labels, and annotations from groupTemplate
	for _, rbg := range rbgList.Items {
		assert.Equal(t, "new-role", rbg.Spec.Roles[0].Name)
		// Template annotation should be propagated
		assert.Equal(t, "new-exclusive", rbg.Annotations[constants.GroupExclusiveTopologyKey])
		// Template label should be propagated
		assert.Equal(t, "prod", rbg.Labels["env"])
		// System labels must be preserved
		assert.Equal(t, "test-rbgset", rbg.Labels[constants.GroupSetNameLabelKey])
		index := rbg.Labels[constants.GroupSetIndexLabelKey]
		assert.True(t, index == "0" || index == "1")
	}
}

// TestRoleBasedGroupSetReconciler_Reconcile_StatusUpdate tests the status update logic within the Reconcile loop.
func TestRoleBasedGroupSetReconciler_Reconcile_StatusUpdate(t *testing.T) {
	// Setup test scheme
	scheme := runtime.NewScheme()
	_ = workloadsv1alpha2.AddToScheme(scheme)

	tests := []struct {
		name                string
		initialRBGSet       *workloadsv1alpha2.RoleBasedGroupSet
		rbgList             []workloadsv1alpha2.RoleBasedGroup
		expectReady         bool
		expectReplicas      int32
		expectReadyReplicas int32
		expectedReason      string
		expectedMessagePart string
	}{
		{
			name: "All RBGs ready, replicas match spec",
			initialRBGSet: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset", Namespace: "default"},
				Spec:       workloadsv1alpha2.RoleBasedGroupSetSpec{Replicas: ptr.To(int32(2))},
			},
			rbgList: []workloadsv1alpha2.RoleBasedGroup{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "rbg-0",
						Namespace: "default",
						Labels: map[string]string{
							constants.GroupSetNameLabelKey:  "test-rbgset",
							constants.GroupSetIndexLabelKey: "0",
						},
					},
					Status: workloadsv1alpha2.RoleBasedGroupStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(workloadsv1alpha2.RoleBasedGroupReady),
								Status: metav1.ConditionTrue,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "rbg-1",
						Namespace: "default",
						Labels: map[string]string{
							constants.GroupSetNameLabelKey:  "test-rbgset",
							constants.GroupSetIndexLabelKey: "1",
						},
					},
					Status: workloadsv1alpha2.RoleBasedGroupStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(workloadsv1alpha2.RoleBasedGroupReady),
								Status: metav1.ConditionTrue,
							},
						},
					},
				},
			},
			expectReady:         true,
			expectReplicas:      2,
			expectReadyReplicas: 2,
			expectedReason:      "AllReplicasReady",
			expectedMessagePart: "All RoleBasedGroup replicas are ready.",
		},
		{
			name: "Partial RBGs ready",
			initialRBGSet: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset", Namespace: "default"},
				Spec:       workloadsv1alpha2.RoleBasedGroupSetSpec{Replicas: ptr.To(int32(2))},
			},
			rbgList: []workloadsv1alpha2.RoleBasedGroup{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "rbg-0",
						Namespace: "default",
						Labels: map[string]string{
							constants.GroupSetNameLabelKey:  "test-rbgset",
							constants.GroupSetIndexLabelKey: "0",
						},
					},
					Status: workloadsv1alpha2.RoleBasedGroupStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(workloadsv1alpha2.RoleBasedGroupReady),
								Status: metav1.ConditionTrue,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "rbg-1",
						Namespace: "default",
						Labels: map[string]string{
							constants.GroupSetNameLabelKey:  "test-rbgset",
							constants.GroupSetIndexLabelKey: "1",
						},
					},
					Status: workloadsv1alpha2.RoleBasedGroupStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(workloadsv1alpha2.RoleBasedGroupReady),
								Status: metav1.ConditionFalse,
							},
						},
					},
				},
			},
			expectReady:         false,
			expectReplicas:      2,
			expectReadyReplicas: 1,
			expectedReason:      "ReplicasNotReady",
			expectedMessagePart: "Waiting for replicas to be ready (1/2)",
		},
		{
			name: "No RBGs ready",
			initialRBGSet: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset", Namespace: "default"},
				Spec:       workloadsv1alpha2.RoleBasedGroupSetSpec{Replicas: ptr.To(int32(1))},
			},
			rbgList: []workloadsv1alpha2.RoleBasedGroup{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "rbg-0",
						Namespace: "default",
						Labels: map[string]string{
							constants.GroupSetNameLabelKey:  "test-rbgset",
							constants.GroupSetIndexLabelKey: "0",
						},
					},
					Status: workloadsv1alpha2.RoleBasedGroupStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(workloadsv1alpha2.RoleBasedGroupReady),
								Status: metav1.ConditionFalse,
							},
						},
					},
				},
			},
			expectReady:         false,
			expectReplicas:      1,
			expectReadyReplicas: 0,
			expectedReason:      "ReplicasNotReady",
			expectedMessagePart: "Waiting for replicas to be ready (0/1)",
		},
		{
			name: "Empty RBG list with zero replicas spec",
			initialRBGSet: &workloadsv1alpha2.RoleBasedGroupSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-rbgset", Namespace: "default"},
				Spec:       workloadsv1alpha2.RoleBasedGroupSetSpec{Replicas: ptr.To(int32(0))},
			},
			rbgList:             []workloadsv1alpha2.RoleBasedGroup{},
			expectReady:         true, // 0 ready >= 0 desired, so it's considered ready.
			expectReplicas:      0,
			expectReadyReplicas: 0,
			expectedReason:      "AllReplicasReady",
			expectedMessagePart: "All RoleBasedGroup replicas are ready.",
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				// Prepare all objects for the fake client.
				objs := []runtime.Object{tt.initialRBGSet}
				for i := range tt.rbgList {
					objs = append(objs, &tt.rbgList[i])
				}

				// Configure the fake client to provide a status subresource for the CRD.
				c := fake.NewClientBuilder().WithScheme(scheme).
					WithRuntimeObjects(objs...).
					WithStatusSubresource(&workloadsv1alpha2.RoleBasedGroupSet{}).Build()
				r := &RoleBasedGroupSetReconciler{client: c, apiReader: c, scheme: scheme}

				// Run the full reconcile loop. Since replicas in spec match the number of existing
				// objects, no scaling will occur, and it will proceed to status update.
				_, err := r.Reconcile(
					context.TODO(), ctrl.Request{
						NamespacedName: types.NamespacedName{
							Namespace: tt.initialRBGSet.Namespace,
							Name:      tt.initialRBGSet.Name,
						},
					},
				)
				// We expect a RequeueAfter, so we don't assert a nil error, just no *real* error.
				assert.True(t, err == nil || err.Error() == "", "Reconcile returned an unexpected error: %v", err)

				// Fetch the updated RBGSet to check its status.
				updatedRBGSet := &workloadsv1alpha2.RoleBasedGroupSet{}
				err = r.client.Get(
					context.Background(), types.NamespacedName{
						Name:      tt.initialRBGSet.Name,
						Namespace: tt.initialRBGSet.Namespace,
					}, updatedRBGSet,
				)
				assert.NoError(t, err)

				// Verify status fields
				assert.Equal(t, tt.expectReplicas, updatedRBGSet.Status.Replicas)
				assert.Equal(t, tt.expectReadyReplicas, updatedRBGSet.Status.ReadyReplicas)

				// Verify condition
				assert.NotEmpty(t, updatedRBGSet.Status.Conditions, "Status conditions should not be empty")
				condition := updatedRBGSet.Status.Conditions[0]
				assert.Equal(t, string(workloadsv1alpha2.RoleBasedGroupSetReady), condition.Type)
				assert.Equal(t, tt.expectedReason, condition.Reason)
				assert.Contains(t, condition.Message, tt.expectedMessagePart)

				if tt.expectReady {
					assert.Equal(t, metav1.ConditionTrue, condition.Status)
				} else {
					assert.Equal(t, metav1.ConditionFalse, condition.Status)
				}
			},
		)
	}
}

func TestRoleBasedGroupSetReconciler_ScalingAdapterLabelNotDivergence(t *testing.T) {
	const key = "rbg.workloads.x-k8s.io/has-scaling-adapter"
	r := &RoleBasedGroupSetReconciler{}
	for _, tt := range []struct {
		name     string
		template map[string]string
		child    map[string]string
	}{
		{name: "unlabeled disabled", template: nil, child: nil},
		{name: "child backfill", child: map[string]string{key: "true"}},
		{name: "spoofed template", template: map[string]string{key: "false"}, child: map[string]string{key: "true"}},
		{name: "spoofed template without child marker", template: map[string]string{key: "true"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set := &workloadsv1alpha2.RoleBasedGroupSet{Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
				GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{Labels: tt.template},
			}}
			child := &workloadsv1alpha2.RoleBasedGroup{ObjectMeta: metav1.ObjectMeta{Labels: tt.child}}
			beforeSet, beforeChild := set.DeepCopy(), child.DeepCopy()
			assert.False(t, r.needsTemplateLabelUpdate(set, child), "marker is not template-owned")
			assert.False(t, r.needsUpdate(set, child), "marker maintenance must not trigger a child spec update")
			assert.Equal(t, beforeSet, set)
			assert.Equal(t, beforeChild, child)

			set.Spec.GroupTemplate.Labels = map[string]string{"user-label": "new"}
			assert.True(t, r.needsTemplateLabelUpdate(set, child), "ordinary template labels must still converge")
			set.Spec.GroupTemplate.Labels = nil
			child.Labels = map[string]string{"user-label": "removed"}
			assert.True(t, r.needsTemplateLabelUpdate(set, child), "ordinary removed labels must still converge")
		})
	}
}

func TestRoleBasedGroupSetReconciler_ScalingAdapterLabelMetadata(t *testing.T) {
	const key = "rbg.workloads.x-k8s.io/has-scaling-adapter"
	for _, tt := range []struct {
		name    string
		adapter *workloadsv1alpha2.ScalingAdapter
		want    string
	}{
		{name: "nil adapter"},
		{name: "disabled adapter", adapter: &workloadsv1alpha2.ScalingAdapter{Enable: false}},
		{name: "enabled adapter", adapter: &workloadsv1alpha2.ScalingAdapter{Enable: true}, want: "true"},
	} {
		for _, spoof := range []string{"", "true", "false"} {
			t.Run(tt.name+"/template-marker="+spoof, func(t *testing.T) {
				set := &workloadsv1alpha2.RoleBasedGroupSet{
					ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "ns"},
					Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
						Labels:      map[string]string{"user-label": "kept"},
						Annotations: map[string]string{"user-annotation": "kept"},
						Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{
							{Name: "first", EngineRuntimes: []workloadsv1alpha2.EngineRuntime{{ProfileName: "ik"}}},
							{Name: "second", ScalingAdapter: tt.adapter},
						}},
					}},
				}
				if spoof != "" {
					set.Spec.GroupTemplate.Labels[key] = spoof
				}
				beforeSet := set.DeepCopy()
				child := newRBGForSet(set, 3)
				assert.Equal(t, tt.want, child.Labels[key], "creation derives the marker from any enabled role")
				if tt.want == "" {
					assert.NotContains(t, child.Labels, key)
				}
				assert.Equal(t, beforeSet, set, "creation must not stamp the parent or its template")
				assert.Equal(t, set.Spec.GroupTemplate.Spec, child.Spec, "marker must not enter the child spec")

				// The live template has advanced, but metadata sync must use the child's actual spec.
				set.Spec.GroupTemplate.Spec.Roles[1].ScalingAdapter = &workloadsv1alpha2.ScalingAdapter{Enable: tt.want == ""}
				child.Labels[key] = "stale"
				child.Annotations[constants.RolloutRequestAnnotationKey] = "7"
				child.Finalizers = []string{"foreign.example/keep"}
				child.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "foreign", UID: "foreign"}}
				beforeChild := child.DeepCopy()
				beforeSet = set.DeepCopy()
				r := &RoleBasedGroupSetReconciler{}
				r.syncRBGMetadata(set, child)
				assert.Equal(t, tt.want, child.Labels[key], "sync derives the marker from the child, not the live parent")
				if tt.want == "" {
					assert.NotContains(t, child.Labels, key, "disabled children must lose stale or spoofed markers")
				}
				assert.Equal(t, "set", child.Labels[constants.GroupSetNameLabelKey])
				assert.Equal(t, "3", child.Labels[constants.GroupSetIndexLabelKey])
				assert.Equal(t, "true", child.Labels[constants.HasEngineRuntimesLabelKey])
				assert.Equal(t, "kept", child.Labels["user-label"])
				assert.Equal(t, beforeChild.Annotations, child.Annotations)
				assert.Equal(t, beforeChild.Finalizers, child.Finalizers)
				assert.Equal(t, beforeChild.OwnerReferences, child.OwnerReferences)
				assert.Equal(t, beforeChild.Spec, child.Spec)
				assert.Equal(t, beforeSet, set)
				converged := child.DeepCopy()
				r.syncRBGMetadata(set, child)
				assert.Equal(t, converged, child, "metadata sync must converge")
			})
		}
	}
}

func TestRoleBasedGroupSetReconciler_ScalingAdapterLabelSpecUpdate(t *testing.T) {
	const key = "rbg.workloads.x-k8s.io/has-scaling-adapter"
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			set := revisionTestRollingSet(1, &groupSetRevision{template: revisionTestTemplate(nil)})
			set.Spec.GroupTemplate.Spec.Roles[0].ScalingAdapter = &workloadsv1alpha2.ScalingAdapter{Enable: enabled}
			set.Spec.GroupTemplate.Labels = map[string]string{key: "spoofed", "user-label": "kept"}
			child := newRBGForSet(set, 0)
			child.Spec.Roles[0].ScalingAdapter.Enable = !enabled
			child.Labels[key] = "stale"
			child.Annotations[constants.RolloutRequestAnnotationKey] = "7"
			r, _ := revisionTestRollingReconciler(t, set, child)
			require.NoError(t, r.updateExistingRBGs(context.Background(), set, []*workloadsv1alpha2.RoleBasedGroup{child}))
			got := revisionTestGetChild(t, r, set, 0)
			assert.Equal(t, set.Spec.GroupTemplate.Spec, got.Spec)
			if enabled {
				assert.Equal(t, "true", got.Labels[key], "stamp after replacing the child spec")
			} else {
				assert.NotContains(t, got.Labels, key, "remove after replacing the child spec")
			}
			assert.Equal(t, "kept", got.Labels["user-label"])
			assert.Equal(t, child.Annotations, got.Annotations)
		})
	}
}

// TestRoleBasedGroupSetReconciler_EngineRuntimeLabelNotDivergence pins the
// has-engine-runtimes label as system-managed: a child whose roles reference
// an engine runtime profile carries the label (stamped by the admission
// defaulters), and the set controller must neither treat it as template
// divergence nor strip it when syncing metadata — otherwise every reconcile
// fights the defaulters in an update loop (#597).
func TestRoleBasedGroupSetReconciler_EngineRuntimeLabelNotDivergence(t *testing.T) {
	r := &RoleBasedGroupSetReconciler{}
	rbgset := &workloadsv1alpha2.RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "ns"},
		Spec: workloadsv1alpha2.RoleBasedGroupSetSpec{
			GroupTemplate: workloadsv1alpha2.RoleBasedGroupTemplateSpec{
				Labels: map[string]string{"user-label-from-template": "kept"},
				Spec: workloadsv1alpha2.RoleBasedGroupSpec{Roles: []workloadsv1alpha2.RoleSpec{{
					Name:           "worker",
					EngineRuntimes: []workloadsv1alpha2.EngineRuntime{{ProfileName: "ik"}},
				}}},
			},
		},
	}
	rbg := &workloadsv1alpha2.RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "set-0",
			Namespace: "ns",
			Labels: map[string]string{
				constants.GroupSetNameLabelKey:      "set",
				constants.GroupSetIndexLabelKey:     "0",
				constants.HasEngineRuntimesLabelKey: "true",
				"user-label-from-template":          "kept",
			},
		},
		Spec: rbgset.Spec.GroupTemplate.Spec,
	}

	assert.False(t, r.needsTemplateLabelUpdate(rbgset, rbg),
		"the has-engine-runtimes label must not count as template divergence")

	r.syncRBGMetadata(rbgset, rbg)
	assert.Equal(t, "true", rbg.Labels[constants.HasEngineRuntimesLabelKey],
		"syncRBGMetadata must preserve the engine-runtime reference label")
	assert.Equal(t, "kept", rbg.Labels["user-label-from-template"],
		"template labels keep their exact-match behavior")

	// A fresh child is stamped on creation, like the admission defaulters do.
	fresh := newRBGForSet(rbgset, 0)
	assert.Equal(t, "true", fresh.Labels[constants.HasEngineRuntimesLabelKey],
		"newRBGForSet must stamp the engine-runtime reference label")

	rbgset.Spec.GroupTemplate.Labels[constants.HasEngineRuntimesLabelKey] = "user-value"
	assert.False(t, r.needsTemplateLabelUpdate(rbgset, rbg),
		"a user-supplied reserved label must not fight the system-managed value")
	r.syncRBGMetadata(rbgset, rbg)
	assert.Equal(t, constants.HasEngineRuntimesLabelValue, rbg.Labels[constants.HasEngineRuntimesLabelKey],
		"syncRBGMetadata must derive the reserved label from the child spec")
}

func TestRoleBasedGroupSetReconciler_FreezesTemplateWithDeprecatedWorkloadType(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	// A stored set whose template still names a workload type removed in v0.10.0: every child
	// write fails admission, so the reconciler has to report a blocker and stop converging.
	rbgset := wrappersv2.BuildBasicRoleBasedGroupSet("test-set", "default").Obj()
	rbgset.Generation = 4
	rbgset.Spec.GroupTemplate.Spec.Roles = []workloadsv1alpha2.RoleSpec{
		{
			Name: "worker",
			Annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: constants.StatefulSetWorkloadType,
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(rbgset).
		WithStatusSubresource(rbgset).
		Build()
	recorder := record.NewFakeRecorder(20)
	r := &RoleBasedGroupSetReconciler{
		client:    fakeClient,
		apiReader: fakeClient,
		scheme:    testScheme,
		recorder:  recorder,
	}

	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-set", Namespace: "default"}}
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "test-set", Namespace: "default"}, got))
	cond := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetReady))
	require.NotNil(t, cond, "the frozen set must carry a Ready condition explaining the blocker")
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, constants.ProgressingReasonInvalidSpec, cond.Reason)
	assert.Equal(t, int64(4), cond.ObservedGeneration)
	assert.Contains(t, cond.Message, "removed in v0.10.0")

	// The warning is gated on the generation, so two reconciles emit it once.
	count := 0
	for draining := true; draining; {
		select {
		case event := <-recorder.Events:
			if strings.Contains(event, constants.ProgressingReasonInvalidSpec) {
				count++
			}
		default:
			draining = false
		}
	}
	assert.Equal(t, 1, count, "the blocker warning must be emitted once per generation")

	// The suppression is per generation, not per object: a new generation on a still-invalid
	// template is a new blocker to report, and dropping the ObservedGeneration comparison would
	// mute it while the two reconciles above still passed.
	bumped := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, bumped))
	bumped.Generation = rbgset.Generation + 1
	require.NoError(t, fakeClient.Update(ctx, bumped))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	count = 0
	for draining := true; draining; {
		select {
		case event := <-recorder.Events:
			if strings.Contains(event, constants.ProgressingReasonInvalidSpec) {
				count++
			}
		default:
			draining = false
		}
	}
	assert.Equal(t, 1, count, "a generation advance on a still-invalid template must warn again")

	var children workloadsv1alpha2.RoleBasedGroupList
	require.NoError(t, fakeClient.List(ctx, &children, client.InNamespace("default")))
	assert.Empty(t, children.Items, "a frozen set must not create child RoleBasedGroups")
}

// TestRoleBasedGroupSetReconciler_DeletedSetStopsQuietly covers the four places this PR
// returns client.IgnoreNotFound for a set that no longer exists: the two orphan rechecks and
// the two writes in writeFrozenStatus. Each is a read or a write a deleted set gains nothing
// from repeating, so the reconcile stops instead of requeueing an object that is gone with
// backoff. The guards that decide whether a delete may run return a real error and are pinned
// by FrozenDeleteAbortsWhenTheParentIsGone.
func TestRoleBasedGroupSetReconciler_DeletedSetStopsQuietly(t *testing.T) {
	newScheme := func() *runtime.Scheme {
		scheme := runtime.NewScheme()
		require.NoError(t, clientgoscheme.AddToScheme(scheme))
		require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
		return scheme
	}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	key := types.NamespacedName{Name: "frozen", Namespace: "default"}
	// orphanFor is the listing entry that makes the recheck read the live set: a child of this
	// set with no controller, which is what a cascade=orphan deletion leaves behind.
	orphanFor := func(set *workloadsv1alpha2.RoleBasedGroupSet) *workloadsv1alpha2.RoleBasedGroup {
		orphan := frozenTestChild(set, "frozen-0")
		orphan.UID = "orphan-uid"
		orphan.OwnerReferences = nil
		orphan.Labels = map[string]string{constants.GroupSetNameLabelKey: set.Name}
		return orphan
	}

	reconcileWithTheSetDeletedDuringTheListing := func(t *testing.T, rolling bool) {
		t.Helper()
		scheme := newScheme()
		set := frozenTestSet("frozen", 7)
		if rolling {
			// A stored strategy takes the rolling path; the frozen template keeps it on the
			// frozen branch of that path.
			set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{
				Type: workloadsv1alpha2.RecreateStrategyType, Partition: ptr.To(intstr.FromInt(1)),
			}
		} else {
			// A valid template takes the non-rolling path.
			set.Spec.GroupTemplate.Spec.Roles[0].Annotations[constants.RoleWorkloadTypeAnnotationKey] =
				constants.RoleInstanceSetWorkloadType
		}

		var fc client.WithWatch
		deleted := false
		fc = fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, orphanFor(set)).WithStatusSubresource(set).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*workloadsv1alpha2.RoleBasedGroupList); ok && !deleted {
						deleted = true
						require.NoError(t, fc.Delete(ctx, set))
					}
					return c.List(ctx, list, opts...)
				},
			}).Build()

		r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		require.NoError(t, err, "a set deleted between the listing and the recheck must stop quietly")
		require.True(t, deleted, "the set has to be gone before the recheck runs")
	}

	t.Run("the non-rolling orphan recheck", func(t *testing.T) {
		reconcileWithTheSetDeletedDuringTheListing(t, false)
	})

	t.Run("the frozen rolling orphan recheck", func(t *testing.T) {
		reconcileWithTheSetDeletedDuringTheListing(t, true)
	})

	t.Run("the frozen status read", func(t *testing.T) {
		scheme := newScheme()
		set := frozenTestSet("frozen", 7)
		fc := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(set).Build()
		r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
		require.NoError(t, r.writeFrozenStatus(ctx, set, func(*workloadsv1alpha2.RoleBasedGroupSet) bool {
			return true
		}), "a set that is already gone has no status to write")
	})

	t.Run("the frozen status write", func(t *testing.T) {
		scheme := newScheme()
		set := frozenTestSet("frozen", 7)
		var fc client.WithWatch
		fc = fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).WithStatusSubresource(set).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if err := fc.Delete(ctx, obj); err != nil {
						return err
					}
					return c.SubResource(subresource).Update(ctx, obj, opts...)
				},
			}).Build()
		r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
		require.NoError(t, r.writeFrozenStatus(ctx, set, func(*workloadsv1alpha2.RoleBasedGroupSet) bool {
			return true
		}), "a set deleted between the read and the status write must stop quietly")
	})
}


func TestRoleBasedGroupSetReconciler_FrozenSetDoesNotPatchExistingChild(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	rbgset := wrappersv2.BuildBasicRoleBasedGroupSet("test-set", "default").Obj()
	rbgset.UID = "test-uid"
	rbgset.Generation = 5
	rbgset.Spec.GroupTemplate.Spec.Roles = []workloadsv1alpha2.RoleSpec{
		{
			Name: "worker",
			Annotations: map[string]string{
				constants.RoleWorkloadTypeAnnotationKey: constants.StatefulSetWorkloadType,
			},
		},
	}

	// An existing child that has drifted from the template: a converging reconcile would patch it.
	child := newRBGForSet(rbgset, 0)
	child.UID = "child-uid"
	child.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "workloads.x-k8s.io/v1alpha2",
		Kind:       "RoleBasedGroupSet",
		Name:       rbgset.Name,
		UID:        rbgset.UID,
		Controller: ptr.To(true),
	}}
	require.NotEmpty(t, child.Spec.Roles)
	child.Spec.Roles[0].Name = "stale-role-name"

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(rbgset, child).
		WithStatusSubresource(rbgset).
		Build()
	recorder := record.NewFakeRecorder(20)
	r := &RoleBasedGroupSetReconciler{
		client:    fakeClient,
		apiReader: fakeClient,
		scheme:    testScheme,
		recorder:  recorder,
	}

	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-set", Namespace: "default"}}
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: child.Name, Namespace: "default"}, got))
	require.NotEmpty(t, got.Spec.Roles)
	assert.Equal(t, "stale-role-name", got.Spec.Roles[0].Name,
		"a frozen set must not patch an existing child for that generation")
}

func TestRoleBasedGroupSetReconciler_FrozenChildren(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rolling   bool
		orphan    bool
		scaleDown bool
	}{
		{name: "rolling skips all child writes", rolling: true},
		{name: "non-rolling leaves the orphan alone", orphan: true},
		{name: "non-rolling can scale down owned children alongside an orphan", orphan: true, scaleDown: true},
		{name: "rolling can scale down owned children while frozen", rolling: true, scaleDown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
			set := wrappersv2.BuildBasicRoleBasedGroupSet("frozen", "default").Obj()
			set.UID, set.Generation = "set-uid", 7
			set.Spec.Replicas = ptr.To(int32(2))
			set.Spec.GroupTemplate.Spec.Roles = []workloadsv1alpha2.RoleSpec{{
				Name: "worker", Annotations: map[string]string{
					constants.RoleWorkloadTypeAnnotationKey: constants.StatefulSetWorkloadType,
				},
			}}
			if tc.rolling {
				set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{Type: workloadsv1alpha2.RecreateStrategyType}
			}
			child := newRBGForSet(set, 0)
			child.UID = "base-uid"
			child.OwnerReferences = []metav1.OwnerReference{{UID: set.UID, Controller: ptr.To(true)}}
			child.Spec.Roles[0].Name = "unchanged"
			if tc.orphan {
				child.OwnerReferences = nil
			}
			objects := []client.Object{set, child}
			extra := newRBGForSet(set, 2)
			extra.UID = "extra-uid"
			extra.OwnerReferences = []metav1.OwnerReference{{UID: set.UID, Controller: ptr.To(true)}}
			if tc.scaleDown {
				objects = append(objects, extra)
			}
			writes := 0
			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(set).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok {
							writes++
							return fmt.Errorf("unexpected child create")
						}
						return c.Create(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if _, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok {
							writes++
							return fmt.Errorf("unexpected child update")
						}
						return c.Update(ctx, obj, opts...)
					},
				}).Build()
			r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
			ctx := context.Background()
			key := client.ObjectKeyFromObject(set)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			require.Zero(t, writes)
			require.NoError(t, fc.Get(ctx, key, set))
			cond := meta.FindStatusCondition(set.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetReady))
			require.NotNil(t, cond)
			require.Equal(t, constants.ProgressingReasonInvalidSpec, cond.Reason)
			require.EqualValues(t, 7, set.Status.ObservedGeneration)
			require.NoError(t, fc.Get(ctx, client.ObjectKeyFromObject(child), child))
			require.Equal(t, "unchanged", child.Spec.Roles[0].Name)
			if tc.orphan {
				require.Nil(t, metav1.GetControllerOf(child))
			}
			if tc.scaleDown {
				require.True(t, apierrors.IsNotFound(fc.Get(ctx, client.ObjectKeyFromObject(extra), extra)))
			}
		})
	}
}

func TestRoleBasedGroupSetReconciler_FrozenSetRefreshesChildCounts(t *testing.T) {
	testScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(testScheme)
	_ = workloadsv1alpha2.AddToScheme(testScheme)

	rbgset := wrappersv2.BuildBasicRoleBasedGroupSet("test-set", "default").Obj()
	rbgset.UID = "test-uid"
	rbgset.Generation = 5
	rbgset.Spec.GroupTemplate.Spec.Roles = []workloadsv1alpha2.RoleSpec{{
		Name:        "worker",
		Annotations: map[string]string{constants.RoleWorkloadTypeAnnotationKey: constants.StatefulSetWorkloadType},
	}}

	child := newRBGForSet(rbgset, 0)
	child.UID = "child-uid"
	child.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "workloads.x-k8s.io/v1alpha2", Kind: "RoleBasedGroupSet",
		Name: rbgset.Name, UID: rbgset.UID, Controller: ptr.To(true),
	}}
	meta.SetStatusCondition(&child.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupReady), Status: metav1.ConditionTrue, Reason: "AllReplicasReady",
	})

	fakeClient := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(rbgset, child).
		WithStatusSubresource(rbgset, child).
		Build()
	r := &RoleBasedGroupSetReconciler{
		client: fakeClient, apiReader: fakeClient, scheme: testScheme, recorder: record.NewFakeRecorder(20),
	}

	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "test-set", Namespace: "default"}}
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	key := types.NamespacedName{Name: "test-set", Namespace: "default"}
	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fakeClient.Get(ctx, key, got))
	assert.Equal(t, int32(1), got.Status.Replicas, "a frozen set still reports the child it has")
	assert.Equal(t, int32(1), got.Status.ReadyReplicas, "and the child that is ready")
	cond := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetReady))
	require.NotNil(t, cond, "refreshing the counts must keep the blocker")
	assert.Equal(t, constants.ProgressingReasonInvalidSpec, cond.Reason)

	// A child deleted out from under the frozen set must not leave stale counts behind.
	require.NoError(t, fakeClient.Delete(ctx, child))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(ctx, key, got))
	assert.Equal(t, int32(0), got.Status.Replicas, "the count follows the children after a deletion")
	assert.Equal(t, int32(0), got.Status.ReadyReplicas)
}

// frozenTestSet builds a stored set whose template names a removed workload type.
func frozenTestSet(name string, generation int64) *workloadsv1alpha2.RoleBasedGroupSet {
	set := wrappersv2.BuildBasicRoleBasedGroupSet(name, "default").Obj()
	set.UID, set.Generation = "set-uid", generation
	set.Spec.Replicas = ptr.To(int32(2))
	set.Spec.GroupTemplate.Spec.Roles = []workloadsv1alpha2.RoleSpec{{
		Name: "worker",
		Annotations: map[string]string{
			constants.RoleWorkloadTypeAnnotationKey: constants.StatefulSetWorkloadType,
		},
	}}
	return set
}

func frozenTestChild(set *workloadsv1alpha2.RoleBasedGroupSet, name string) *workloadsv1alpha2.RoleBasedGroup {
	child := newRBGForSet(set, 0)
	child.Name, child.UID = name, types.UID(name+"-uid")
	child.OwnerReferences = []metav1.OwnerReference{{UID: set.UID, Controller: ptr.To(true)}}
	return child
}

func TestRoleBasedGroupSetReconciler_FrozenFreezeWriteIsChangeGated(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)

	statusWrites, conflicts := 0, 1
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if subresource != "status" {
					return c.SubResource(subresource).Update(ctx, obj, opts...)
				}
				statusWrites++
				if conflicts > 0 {
					conflicts--
					return apierrors.NewConflict(workloadsv1alpha2.GroupVersion.WithResource("rolebasedgroupsets").GroupResource(), obj.GetName(), fmt.Errorf("stale resourceVersion"))
				}
				return c.SubResource(subresource).Update(ctx, obj, opts...)
			},
		}).Build()
	recorder := record.NewFakeRecorder(20)
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: recorder}

	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}}
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err, "a status conflict must be retried, not surfaced as an error")
	firstWrites := statusWrites
	require.GreaterOrEqual(t, firstWrites, 2, "the conflict retries the freeze write")

	// A second reconcile of the unchanged object must not write again, and must not re-emit.
	for range 2 {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.Equal(t, firstWrites, statusWrites, "an unchanged frozen set must not patch its status on every retry")

	count := 0
	for len(recorder.Events) > 0 {
		if strings.Contains(<-recorder.Events, constants.ProgressingReasonInvalidSpec) {
			count++
		}
	}
	require.Equal(t, 1, count, "the blocker warning is emitted once per generation")
}

func TestRoleBasedGroupSetReconciler_FrozenCountsIgnoreOrphansAndStaleChildren(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)

	// An orphan carries the set's labels but no owner, and the frozen path refuses to adopt it.
	orphan := frozenTestChild(set, "orphan")
	orphan.OwnerReferences = nil
	// An owned child that reports Ready=True for an older generation is not a ready replica.
	stale := frozenTestChild(set, "stale")
	stale.Generation = 3
	meta.SetStatusCondition(&stale.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupReady), Status: metav1.ConditionTrue,
		Reason: "AllReplicasReady", ObservedGeneration: 2,
	})
	stale.Status.ObservedGeneration = 2

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, orphan, stale).
		WithStatusSubresource(set, stale).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}

	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	assert.Equal(t, int32(1), got.Status.Replicas, "the orphan the frozen path will not adopt is not one of the set's children")
	assert.Equal(t, int32(0), got.Status.ReadyReplicas, "a child that has not observed its generation is not ready")
}

func TestRoleBasedGroupSetReconciler_FrozenRollingSetClearsTheRollingCondition(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{Type: workloadsv1alpha2.RecreateStrategyType}
	// The set was mid-rollout when the upgrade landed.
	meta.SetStatusCondition(&set.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupSetRolling), Status: metav1.ConditionTrue,
		Reason: "RolloutInProgress", Message: "Updating RoleBasedGroups to revision old",
		ObservedGeneration: 6,
	})
	set.Status.CurrentRevision, set.Status.UpdateRevision = "old", "new"
	set.Status.ExpectedUpdatedReplicas = 2

	child := frozenTestChild(set, "child")
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, child).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}

	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	rolling := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))
	require.NotNil(t, rolling)
	assert.Equal(t, metav1.ConditionFalse, rolling.Status, "a frozen set is not rolling")
	assert.Equal(t, "FrozenInvalidSpec", rolling.Reason)
	ready := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetReady))
	require.NotNil(t, ready)
	assert.Equal(t, constants.ProgressingReasonInvalidSpec, ready.Reason, "the blocker stays")
}

func TestRoleBasedGroupSetReconciler_FrozenSetKeepsChildWithUnparsableIndex(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))

	// An owned child whose index label does not parse, but whose name is the in-range set-0. A
	// converging reconcile repairs the label; a frozen one must leave it alone, because admission
	// would refuse to recreate it and the serving child would be gone for good.
	child := frozenTestChild(set, "frozen-0")
	child.Labels[constants.GroupSetIndexLabelKey] = "not-a-number"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, child).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}

	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroup{}
	err = fc.Get(ctx, types.NamespacedName{Name: "frozen-0", Namespace: "default"}, got)
	require.NoError(t, err, "a frozen set must not delete a child it cannot recreate")
	require.Nil(t, got.DeletionTimestamp)

	children := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, children))
	assert.Equal(t, int32(1), children.Status.Replicas, "the preserved child is still counted")
}

func TestRoleBasedGroupSetReconciler_FrozenNonRollingSetReplacesTheRollingCondition(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	// Stored progress from before the rollout strategy was dropped.
	meta.SetStatusCondition(&set.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupSetRolling), Status: metav1.ConditionTrue,
		Reason: "RolloutInProgress", Message: "Updating RoleBasedGroups to revision old",
	})

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	rolling := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))
	require.NotNil(t, rolling)
	assert.Equal(t, metav1.ConditionFalse, rolling.Status, "a frozen set is not rolling")
	assert.Equal(t, "FrozenInvalidSpec", rolling.Reason)
}

func TestRoleBasedGroupSetReconciler_FrozenSetDropsOutOfRangeBrokenLabelChild(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))

	// Named set-2, so its name cannot be placed in a one-replica range, and its label is broken.
	// The frozen path deletes it: admission would refuse to recreate it and the set must shrink.
	outOfRange := frozenTestChild(set, "frozen-2")
	outOfRange.Labels[constants.GroupSetIndexLabelKey] = "not-a-number"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, outOfRange).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroup{}
	err = fc.Get(ctx, types.NamespacedName{Name: "frozen-2", Namespace: "default"}, got)
	require.True(t, apierrors.IsNotFound(err) || !got.DeletionTimestamp.IsZero(),
		"a child the name cannot place in range is deleted even while frozen, got %v", err)

	setGot := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, setGot))
	assert.LessOrEqual(t, setGot.Status.Replicas, *set.Spec.Replicas, "the frozen count must not exceed the replica count")
}

func TestRoleBasedGroupSetReconciler_FrozenRollingWriteRefusesAnAdvancedGeneration(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	stored := frozenTestSet("frozen", 8)
	stored.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{Type: workloadsv1alpha2.RecreateStrategyType}

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).WithStatusSubresource(stored).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))

	// The reconcile's copy predates the template fix that advanced the stored generation.
	stale := stored.DeepCopy()
	stale.Generation = 7
	err := r.markFrozenRollingCondition(ctx, stale)
	require.ErrorContains(t, err, "changed during reconciliation",
		"the frozen write must not stamp the old generation onto a newer object")

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	require.Nil(t, meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling)),
		"nothing may be written for the stale reconcile")
}

func TestRoleBasedGroupSetReconciler_FrozenSetCountersFollowSurvivingChildren(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(2))
	set.Status.UpdateRevision = "rev-new"
	set.Status.ExpectedUpdatedReplicas = 3

	updated := frozenTestChild(set, "frozen-0")
	updated.Labels[constants.GroupSetIndexLabelKey] = "0"
	updated.Labels[constants.GroupSetRevisionLabelKey] = "rev-new"
	meta.SetStatusCondition(&updated.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupReady), Status: metav1.ConditionTrue, Reason: "AllReplicasReady",
	})
	current := frozenTestChild(set, "frozen-1")
	current.Labels[constants.GroupSetIndexLabelKey] = "1"
	current.Labels[constants.GroupSetRevisionLabelKey] = "rev-old"
	surplus := frozenTestChild(set, "frozen-2")
	surplus.Labels[constants.GroupSetIndexLabelKey] = "2"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, updated, current, surplus).
		WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	assert.Equal(t, int32(2), got.Status.Replicas)
	assert.Equal(t, int32(1), got.Status.CurrentReplicas)
	assert.Equal(t, int32(1), got.Status.UpdatedReplicas)
	assert.Equal(t, int32(1), got.Status.UpdatedReadyReplicas)
	assert.Equal(t, int32(2), got.Status.ExpectedUpdatedReplicas,
		"the expected batch follows the surviving replica count, not the pre-scale-down one")
	assert.Equal(t, int32(2), got.Status.CurrentReplicas+got.Status.UpdatedReplicas,
		"the per-revision counters cannot exceed the surviving children")
}

func TestRoleBasedGroupSetReconciler_FrozenNonRollingSetKeepsTheRolloutCountersZero(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(2))

	// A set with no rollout strategy and no stored update revision: updateStatus zeroes the
	// rollout counters on the normal path, so the frozen path must not publish them either.
	child := frozenTestChild(set, "frozen-0")
	child.Labels[constants.GroupSetIndexLabelKey] = "0"
	child.Labels[constants.GroupSetRevisionLabelKey] = "some-revision"
	meta.SetStatusCondition(&child.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupReady), Status: metav1.ConditionTrue, Reason: "AllReplicasReady",
	})

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, child).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	assert.Equal(t, int32(1), got.Status.Replicas, "the totals still follow the children")
	assert.Equal(t, int32(1), got.Status.ReadyReplicas)
	assert.Zero(t, got.Status.CurrentReplicas, "a set with no stored rollout reports no rollout counters")
	assert.Zero(t, got.Status.UpdatedReplicas)
	assert.Zero(t, got.Status.UpdatedReadyReplicas)
	assert.Zero(t, got.Status.ExpectedUpdatedReplicas)
}

func TestRoleBasedGroupSetReconciler_FrozenSetKeepsChildWithWrongParsableIndex(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(2))

	// The name says ordinal 0, which is in range; the label parses to 5, which is not. Filing the
	// child under the label would hand it to the scale-down loop, and admission would refuse to
	// recreate it while frozen, so the ordinal the name was built from has to decide.
	child := frozenTestChild(set, "frozen-0")
	child.Labels[constants.GroupSetIndexLabelKey] = "5"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, child).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen-0", Namespace: "default"}, got),
		"a frozen set must not delete a child whose name places it in range")
	assert.Nil(t, got.DeletionTimestamp)
	assert.Equal(t, "5", got.Labels[constants.GroupSetIndexLabelKey],
		"a frozen set does not repair the label it cannot rewrite")

	setGot := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, setGot))
	assert.Equal(t, int32(1), setGot.Status.Replicas, "the preserved child is still counted")
}

func TestRoleBasedGroupSetReconciler_FrozenRollingSetPreservesABrokenIndexLabelChild(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(2))
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{Type: workloadsv1alpha2.RecreateStrategyType}

	// An in-range child with no index label. The frozen rolling path reaches
	// deleteOutOfRangeGroupSetChildren with repairIdentity=false, which has to preserve it: the
	// label cannot be restored while frozen, and a delete would be permanent.
	child := frozenTestChild(set, "frozen-0")
	delete(child.Labels, constants.GroupSetIndexLabelKey)

	patches := 0
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, child).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok {
					patches++
					return fmt.Errorf("unexpected child patch")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)
	require.Zero(t, patches, "a frozen rolling set must not rewrite a child's labels")

	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen-0", Namespace: "default"}, got),
		"a frozen rolling set must not delete a child it cannot recreate")
	assert.Nil(t, got.DeletionTimestamp)
	_, labelled := got.Labels[constants.GroupSetIndexLabelKey]
	assert.False(t, labelled, "the broken label is left as it is while frozen")

	setGot := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, setGot))
	assert.Equal(t, int32(1), setGot.Status.Replicas, "the preserved child is still counted")
}

func TestRoleBasedGroupSetReconciler_FrozenSetResumesWhenTheTemplateIsFixed(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))
	child := frozenTestChild(set, "frozen-0")
	child.Labels[constants.GroupSetIndexLabelKey] = "0"
	child.Spec.Roles[0].Name = "unchanged"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, child).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	key := types.NamespacedName{Name: "frozen", Namespace: "default"}

	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	frozenSet := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, frozenSet))
	ready := meta.FindStatusCondition(frozenSet.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetReady))
	require.NotNil(t, ready)
	require.Equal(t, constants.ProgressingReasonInvalidSpec, ready.Reason)

	// Repair the template to a workload type that exists, the way the KEP's resume path expects.
	repaired := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, repaired))
	repaired.Spec.GroupTemplate.Spec.Roles[0].Annotations[constants.RoleWorkloadTypeAnnotationKey] =
		constants.RoleInstanceSetWorkloadType
	repaired.Generation = set.Generation + 1
	require.NoError(t, fc.Update(ctx, repaired))

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)

	resumed := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, resumed))
	ready = meta.FindStatusCondition(resumed.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetReady))
	require.NotNil(t, ready)
	assert.NotEqual(t, constants.ProgressingReasonInvalidSpec, ready.Reason,
		"the blocker has to clear once the template names a supported workload type")
	assert.EqualValues(t, resumed.Generation, ready.ObservedGeneration,
		"the resumed condition has to describe the generation it was written for")
	assert.Nil(t, meta.FindStatusCondition(resumed.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling)),
		"the non-rolling path leaves no Rolling condition behind")

	// The resume converges children again: the template write reaches the child.
	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen-0", Namespace: "default"}, got))
	assert.Equal(t, "worker", got.Spec.Roles[0].Name, "the child follows the repaired template again")
	assert.Equal(t, constants.RoleInstanceSetWorkloadType,
		got.Spec.Roles[0].Annotations[constants.RoleWorkloadTypeAnnotationKey])
}

func TestRoleBasedGroupSetReconciler_FrozenSetDropsAnOutOfRangeNameWithAnInRangeLabel(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))

	// Named set-2, which the name places outside a one-replica range, but labelled 0. The name
	// decides, so the frozen scale-down still deletes it; taking the label would keep an
	// out-of-range child alive and let it collide with the real index-0 child.
	outOfRange := frozenTestChild(set, "frozen-2")
	outOfRange.Labels[constants.GroupSetIndexLabelKey] = "0"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, outOfRange).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroup{}
	err = fc.Get(ctx, types.NamespacedName{Name: "frozen-2", Namespace: "default"}, got)
	require.True(t, apierrors.IsNotFound(err) || !got.DeletionTimestamp.IsZero(),
		"a child the name places out of range is deleted even while frozen, got %v", err)

	setGot := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, setGot))
	assert.LessOrEqual(t, setGot.Status.Replicas, *set.Spec.Replicas, "the frozen count must not exceed the replica count")
}

func TestRoleBasedGroupSetReconciler_FrozenCountsClassifyUnlabelledChildrenByContent(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(2))
	// A pre-v0.10 set: the stored revisions predate the revision labels its children carry today.
	set.Status.CurrentRevision = "rbgs-old"
	set.Status.UpdateRevision = "rbgs-update"

	template := normalizedGroupSetTemplate(set.Spec.GroupTemplate.DeepCopy())
	data, err := json.Marshal(template)
	require.NoError(t, err)
	updateRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "rbgs-update", Namespace: "default"},
		Data:       runtime.RawExtension{Raw: data},
	}
	// The controller owns the revisions it stores, and only an owned revision may classify the
	// frozen counters by content.
	require.NoError(t, controllerutil.SetControllerReference(set, updateRevision, scheme))

	// Both children carry no revision label. The rolling classifier treats that as unknown and
	// compares content, so the frozen counter has to do the same: the child that still runs the
	// stored update template is updated, the drifted one is current.
	matches := frozenTestChild(set, "frozen-0")
	delete(matches.Labels, constants.GroupSetRevisionLabelKey)
	drifted := frozenTestChild(set, "frozen-1")
	drifted.Labels[constants.GroupSetIndexLabelKey] = "1"
	delete(drifted.Labels, constants.GroupSetRevisionLabelKey)
	drifted.Spec.Roles[0].Name = "drifted"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, updateRevision, matches, drifted).
		WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	assert.Equal(t, int32(2), got.Status.Replicas)
	assert.Equal(t, int32(1), got.Status.UpdatedReplicas,
		"an unlabelled child whose content matches the stored update revision counts as updated")
	assert.Equal(t, int32(1), got.Status.CurrentReplicas,
		"a drifted child counts as current, as it does on the rolling path")
	assert.Equal(t, int32(2), got.Status.ExpectedUpdatedReplicas)
}

func TestRoleBasedGroupSetReconciler_FrozenSetRechecksAListedOrphanBeforeDeleting(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(2))
	// The blocker is already recorded for this generation, so the freeze write returns early and
	// the orphan recheck is the first read of the set in this reconcile.
	set.Status.ObservedGeneration = 7
	meta.SetStatusCondition(&set.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupSetReady), Status: metav1.ConditionFalse,
		Reason: constants.ProgressingReasonInvalidSpec, Message: "workload type was removed in v0.10.0",
		ObservedGeneration: 7,
	})

	// A released orphan sits in the same listing as an owned out-of-range child. A frozen set does
	// not adopt the orphan, but the listing still says the parent may have been replaced or
	// deleted with cascade=orphan, and the delete below is permanent.
	orphan := frozenTestChild(set, "orphan")
	orphan.OwnerReferences = nil
	outOfRange := frozenTestChild(set, "frozen-3")
	outOfRange.Labels[constants.GroupSetIndexLabelKey] = "3"

	setGets := 0
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, orphan, outOfRange).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if live, ok := obj.(*workloadsv1alpha2.RoleBasedGroupSet); ok {
					if err := c.Get(ctx, key, live, opts...); err != nil {
						return err
					}
					setGets++
					if setGets > 1 {
						live.UID = "replaced-uid"
					}
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.ErrorContains(t, err, "parent was replaced or is deleting",
		"the frozen path must re-read the set before it deletes anything")

	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen-3", Namespace: "default"}, got),
		"no delete may run for a parent that was replaced")
}

func TestRoleBasedGroupSetReconciler_FrozenRollingSetKeepsANoncanonicalChildInsideTheBudget(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(2))
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{Type: workloadsv1alpha2.RecreateStrategyType}

	// Owned and labelled 0, but the name does not follow the set's pattern, so only the label
	// places it inside the budget. A frozen set cannot recreate what it deletes.
	child := frozenTestChild(set, "legacy-rbg")
	child.Labels[constants.GroupSetIndexLabelKey] = "0"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, child).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "legacy-rbg", Namespace: "default"}, got),
		"the frozen rolling path must keep a child its label places inside the budget")
	assert.Nil(t, got.DeletionTimestamp)
}

func TestRoleBasedGroupSetReconciler_FrozenCountsIncludeAPreservedBrokenLabelChild(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(2))
	set.Status.UpdateRevision = "rbgs-update"

	template := normalizedGroupSetTemplate(set.Spec.GroupTemplate.DeepCopy())
	data, err := json.Marshal(template)
	require.NoError(t, err)
	updateRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "rbgs-update", Namespace: "default"},
		Data:       runtime.RawExtension{Raw: data},
	}

	// The set keeps this child (its name places it at ordinal 0) but its label says 5, so the
	// classification has to use the same rule indexChildren does or the child is counted in
	// replicas and dropped from the rollout counters.
	child := frozenTestChild(set, "frozen-0")
	child.Labels[constants.GroupSetIndexLabelKey] = "5"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, updateRevision, child).
		WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	assert.Equal(t, int32(1), got.Status.Replicas)
	assert.Equal(t, int32(1), got.Status.CurrentReplicas+got.Status.UpdatedReplicas,
		"a preserved child is classified, not dropped from the rollout counters")
}

func TestRoleBasedGroupSetReconciler_FrozenDeleteReadsTheParentLiveFirst(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rolling bool
	}{
		{name: "non-rolling"},
		{name: "rolling", rolling: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
			set := frozenTestSet("frozen", 7)
			set.Spec.Replicas = ptr.To(int32(1))
			if tc.rolling {
				set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{
					Type: workloadsv1alpha2.RecreateStrategyType,
				}
			}
			// The blocker is already recorded, so the frozen status write does not read the set and
			// the pre-delete recheck is the only read after the reconcile's own.
			set.Status.ObservedGeneration = 7
			meta.SetStatusCondition(&set.Status.Conditions, metav1.Condition{
				Type: string(workloadsv1alpha2.RoleBasedGroupSetReady), Status: metav1.ConditionFalse,
				Reason: constants.ProgressingReasonInvalidSpec, Message: "workload type was removed in v0.10.0",
				ObservedGeneration: 7,
			})
			outOfRange := frozenTestChild(set, "frozen-2")
			outOfRange.Labels[constants.GroupSetIndexLabelKey] = "2"

			// The divergence only shows on a set read that happens after the child listing, which
			// is where the guard has to be: the parent is being deleted with cascade=orphan while
			// this reconcile still holds the copy it listed the children from.
			listed := false
			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, outOfRange).WithStatusSubresource(set).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						err := c.List(ctx, list, opts...)
						if _, ok := list.(*workloadsv1alpha2.RoleBasedGroupList); ok {
							listed = true
						}
						return err
					},
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if live, ok := obj.(*workloadsv1alpha2.RoleBasedGroupSet); ok {
							if err := c.Get(ctx, key, live, opts...); err != nil {
								return err
							}
							if listed {
								now := metav1.Now()
								live.DeletionTimestamp = &now
							}
							return nil
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
			ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
			require.ErrorContains(t, err, "the parent was replaced, advanced or is deleting",
				"a frozen delete has to be preceded by a live read of the parent")

			got := &workloadsv1alpha2.RoleBasedGroup{}
			require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen-2", Namespace: "default"}, got),
				"nothing may be deleted for a parent that is going away")
		})
	}
}

func TestRoleBasedGroupSetReconciler_FrozenDeleteUsesPreconditions(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))
	outOfRange := frozenTestChild(set, "frozen-2")
	outOfRange.Labels[constants.GroupSetIndexLabelKey] = "2"

	var preconditions *client.Preconditions
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, outOfRange).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok {
					for _, opt := range opts {
						if p, ok := opt.(client.Preconditions); ok {
							captured := p
							preconditions = &captured
						}
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	require.NotNil(t, preconditions, "a frozen delete must carry preconditions")
	require.NotNil(t, preconditions.UID)
	assert.Equal(t, outOfRange.UID, *preconditions.UID,
		"the delete must be pinned to the child this reconcile listed")
	require.NotNil(t, preconditions.ResourceVersion)
	assert.Equal(t, outOfRange.ResourceVersion, *preconditions.ResourceVersion)
}

func TestRoleBasedGroupSetReconciler_FrozenRollingScaleDownSkipsAChangedChild(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{Type: workloadsv1alpha2.RecreateStrategyType}

	// Two out-of-range children. The first one changed after the listing, so its delete fails its
	// precondition; the second still has to go, and the status writes still have to run.
	changed := frozenTestChild(set, "frozen-1")
	changed.Labels[constants.GroupSetIndexLabelKey] = "1"
	other := frozenTestChild(set, "frozen-2")
	other.Labels[constants.GroupSetIndexLabelKey] = "2"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, changed, other).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if rbg, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok && rbg.Name == "frozen-1" {
					return apierrors.NewConflict(workloadsv1alpha2.GroupVersion.WithResource("rolebasedgroups").GroupResource(), rbg.Name, nil)
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err, "a changed child is skipped, not fatal, while frozen")

	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen-1", Namespace: "default"}, got),
		"the child that changed after the listing is left alone")
	err = fc.Get(ctx, types.NamespacedName{Name: "frozen-2", Namespace: "default"}, got)
	require.True(t, apierrors.IsNotFound(err) || !got.DeletionTimestamp.IsZero(),
		"the rest of the shrink still runs, got %v", err)

	setGot := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, setGot))
	rolling := meta.FindStatusCondition(setGot.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))
	require.NotNil(t, rolling, "the frozen condition is still written when one child is skipped")
	assert.Equal(t, "FrozenInvalidSpec", rolling.Reason)
}

func TestRoleBasedGroupSetReconciler_FillMissingBaseOrdinalsKeepsNormalRevisionSelection(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("normal", 7)
	set.Spec.GroupTemplate.Spec.Roles[0].Annotations[constants.RoleWorkloadTypeAnnotationKey] =
		constants.RoleInstanceSetWorkloadType
	set.Spec.Replicas = ptr.To(int32(3))
	set.Annotations = map[string]string{groupSetReplicasAnnotation: "3"}

	// Ordinals 0 and 1 exist and the checkpoint counts three, so ordinal 2 is a replacement for a
	// group that existed before, not new scale-out: a set that was never frozen keeps rebuilding it
	// at the current revision.
	existing := map[int]*workloadsv1alpha2.RoleBasedGroup{}
	for index := 0; index < 2; index++ {
		child := frozenTestChild(set, fmt.Sprintf("normal-%d", index))
		child.Labels[constants.GroupSetIndexLabelKey] = fmt.Sprint(index)
		existing[index] = child
	}
	current := &groupSetRevision{name: "rbgs-current", template: set.Spec.GroupTemplate.DeepCopy()}
	update := &groupSetRevision{name: "rbgs-update", template: set.Spec.GroupTemplate.DeepCopy()}

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.fillMissingGroupSetBaseOrdinals(ctx, set, existing, 3, groupSetRolloutLimits{partition: 3}, current, update, 10)
	require.NoError(t, err)

	created := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "normal-2", Namespace: "default"}, created))
	assert.Equal(t, "rbgs-current", created.Labels[constants.GroupSetRevisionLabelKey],
		"a missing below-partition ordinal on a set that was never frozen is a replacement at the current revision")
}

func TestRoleBasedGroupSetReconciler_FrozenCheckpointClampSurvivesAnEarlyReturn(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{
		Type: workloadsv1alpha2.RecreateStrategyType, Partition: ptr.To(intstr.FromInt(3)),
	}
	set.Status.CurrentRevision = "rbgs-current"
	set.Annotations = map[string]string{groupSetReplicasAnnotation: "3"}

	data, err := json.Marshal(normalizedGroupSetTemplate(set.Spec.GroupTemplate.DeepCopy()))
	require.NoError(t, err)
	currentRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "rbgs-current", Namespace: "default"},
		Data:       runtime.RawExtension{Raw: data},
	}
	require.NoError(t, controllerutil.SetControllerReference(set, currentRevision, scheme))
	objects := []client.Object{set, currentRevision}
	for index := 0; index < 3; index++ {
		child := frozenTestChild(set, fmt.Sprintf("frozen-%d", index))
		child.Labels[constants.GroupSetIndexLabelKey] = fmt.Sprint(index)
		child.Labels[constants.GroupSetRevisionLabelKey] = "rbgs-current"
		objects = append(objects, child)
	}

	// The template is repaired first, with the replica count left where the freeze left it, so this
	// reconcile is the one that records the clamp. The status write after the clamp fails once, which
	// returns before the base can be filled: the clamp has to be stored by then, or the next
	// reconcile sees no evidence of the freeze and rebuilds the ordinals at the old current revision.
	failStatus := false
	failCreate := true
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if subresource == "status" && failStatus {
					failStatus = false
					return apierrors.NewInternalError(fmt.Errorf("transient status failure"))
				}
				return c.SubResource(subresource).Update(ctx, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if rbg, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok && rbg.Name == "frozen-1" && failCreate {
					failCreate = false
					return apierrors.NewInternalError(fmt.Errorf("transient create failure"))
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	key := types.NamespacedName{Name: "frozen", Namespace: "default"}

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err, "the frozen reconcile must not need a write that admission rejects")

	repaired := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, repaired))
	repaired.Spec.GroupTemplate.Spec.Roles[0].Annotations[constants.RoleWorkloadTypeAnnotationKey] =
		constants.RoleInstanceSetWorkloadType
	repaired.Generation = set.Generation + 1
	require.NoError(t, fc.Update(ctx, repaired))

	failStatus = true
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.Error(t, err, "the status failure ends this reconcile before the base is filled")

	clamped := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, clamped))
	assert.Equal(t, "1", clamped.Annotations[groupSetReplicasAnnotation],
		"the clamp has to be stored before the reconcile can return early")

	// Scale-out comes next, as its own update, and the create of the first new ordinal fails.
	clamped.Spec.Replicas = ptr.To(int32(3))
	clamped.Generation++
	require.NoError(t, fc.Update(ctx, clamped))

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.Error(t, err, "the create failure ends this reconcile before the base is filled")

	regrown := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, regrown))
	assert.Equal(t, "1", regrown.Annotations[groupSetReplicasAnnotation],
		"the clamp has to survive the early return")

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	regrown = &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, regrown))
	for index := 1; index <= 2; index++ {
		child := &workloadsv1alpha2.RoleBasedGroup{}
		require.NoError(t, fc.Get(ctx, types.NamespacedName{
			Name: fmt.Sprintf("frozen-%d", index), Namespace: "default",
		}, child), "the regrow has to recreate ordinal %d", index)
		assert.Equal(t, regrown.Status.UpdateRevision, child.Labels[constants.GroupSetRevisionLabelKey],
			"the clamp has to survive the early return, so a regrown ordinal is still new scale-out")
	}
}

func TestRoleBasedGroupSetReconciler_UnresolvableStrategyKeepsTheExpectedBatch(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(4))
	// The partition resolves; the field after it does not, so the strategy never resolved as a
	// whole and the reconcile has no partition to publish an expected batch from.
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{
		Type:      workloadsv1alpha2.RecreateStrategyType,
		Partition: ptr.To(intstr.FromInt(2)),
		MaxSurge:  ptr.To(intstr.FromString("not-a-number")),
	}
	set.Status.UpdateRevision = "rbgs-update"
	set.Status.ExpectedUpdatedReplicas = 2

	children := make([]client.Object, 0, 2)
	for index := 0; index < 2; index++ {
		child := frozenTestChild(set, fmt.Sprintf("frozen-%d", index))
		child.Labels[constants.GroupSetIndexLabelKey] = fmt.Sprint(index)
		children = append(children, child)
	}
	objects := append([]client.Object{set}, children...)

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.Error(t, err)

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	assert.Equal(t, int32(2), got.Status.Replicas, "the counts still follow the children")
	assert.Equal(t, int32(2), got.Status.ExpectedUpdatedReplicas,
		"with no resolved partition the last known expected batch is kept, not recomputed as spec.replicas")
	assert.EqualValues(t, got.Generation, got.Status.ObservedGeneration)
}

func TestRoleBasedGroupSetReconciler_FrozenNonRollingMarkerPrecedesTheDeletes(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.RolloutStrategy = nil
	set.Spec.Replicas = ptr.To(int32(1))
	// Stored progress from before the rollout strategy was dropped: the frozen path replaces it.
	meta.SetStatusCondition(&set.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupSetRolling), Status: metav1.ConditionTrue,
		Reason: "RolloutInProgress", Message: "Updating RoleBasedGroups to revision old",
	})
	outOfRange := frozenTestChild(set, "frozen-2")
	outOfRange.Labels[constants.GroupSetIndexLabelKey] = "2"

	// The permanent delete fails, so this reconcile returns before anything after the scale-down
	// could run. The marker has to be durable already: it is the only evidence that the stored
	// checkpoint can predate a frozen shrink.
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, outOfRange).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if rbg, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok && rbg.Name == "frozen-2" {
					return apierrors.NewInternalError(fmt.Errorf("transient delete failure"))
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.Error(t, err, "the delete failure ends this reconcile")

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	rolling := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))
	require.NotNil(t, rolling)
	assert.Equal(t, metav1.ConditionFalse, rolling.Status,
		"the frozen marker has to be written before the permanent deletes, not after them")
	assert.Equal(t, constants.RollingFrozenInvalidSpec, rolling.Reason)
}

func TestRoleBasedGroupSetReconciler_FrozenSetKeepsAChildNothingCanPlace(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))

	// An owned child from an older naming scheme with no usable index label. Nothing proves it out
	// of range, and the frozen path cannot rebuild a child it deletes, so it has to survive.
	unplaceable := frozenTestChild(set, "legacy-worker")
	delete(unplaceable.Labels, constants.GroupSetIndexLabelKey)

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, unplaceable).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "legacy-worker", Namespace: "default"}, got),
		"a child neither its name nor its label can place must not be deleted while frozen")
	require.Nil(t, got.DeletionTimestamp)

	setGot := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, setGot))
	assert.Equal(t, int32(1), setGot.Status.Replicas, "the preserved child is still counted")
}

func TestRoleBasedGroupSetReconciler_UnsupportedWorkloadTypeFreezesTheSet(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))
	// Admission rejects this class on every child write too, so a set that stores it has the same
	// problem as one storing a removed type: no blocker, and a write that fails forever.
	set.Spec.GroupTemplate.Spec.Roles[0].Annotations[constants.RoleWorkloadTypeAnnotationKey] = "apps/v1/DaemonSet"
	child := frozenTestChild(set, "frozen-0")
	child.Labels[constants.GroupSetIndexLabelKey] = "0"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, child).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	ready := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetReady))
	require.NotNil(t, ready, "an unsupported workload type has to be reported on the set")
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, constants.ProgressingReasonInvalidSpec, ready.Reason)
	assert.Contains(t, ready.Message, "not supported")
	assert.EqualValues(t, got.Generation, got.Status.ObservedGeneration)
	assert.Equal(t, int32(1), got.Status.Replicas, "the counts still follow the child")
}

func TestRoleBasedGroupSetReconciler_FrozenDeleteAbortsWhenTheParentIsGone(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.RolloutStrategy = nil
	set.Spec.Replicas = ptr.To(int32(1))
	outOfRange := frozenTestChild(set, "frozen-2")
	outOfRange.Labels[constants.GroupSetIndexLabelKey] = "2"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, outOfRange).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))

	// The set is deleted between the cached read and the guard that runs just before the delete,
	// which is what the live re-read sees.
	gone := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, gone))
	require.NoError(t, fc.Delete(ctx, gone))

	// In a cascade=orphan race the old set is gone before GC strips the child's ownerRef, so the
	// listing above still shows an owned child. Treating the missing parent as success would let the
	// irreversible delete remove an orphan that is about to be kept, so the guard has to fail.
	err := r.recheckGroupSetBeforeFrozenDelete(ctx, set)
	require.True(t, apierrors.IsNotFound(err), "a missing parent must abort the frozen delete, got %v", err)
	survivor := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen-2", Namespace: "default"}, survivor),
		"the owned child must survive a parent that vanished mid-reconcile")
}

func TestRoleBasedGroupSetReconciler_FrozenScaleDownSkipsATerminatingChild(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.RolloutStrategy = nil
	set.Spec.Replicas = ptr.To(int32(1))
	// The child this path deleted last time is still in the listing until its foreground deletion
	// completes, so the next reconcile must not queue it again.
	terminating := frozenTestChild(set, "frozen-2")
	terminating.Labels[constants.GroupSetIndexLabelKey] = "2"
	deletedAt := metav1.Now()
	terminating.DeletionTimestamp = &deletedAt
	terminating.Finalizers = []string{"foregroundDeletion"}

	deletes := 0
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, terminating).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok {
					deletes++
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)
	assert.Zero(t, deletes, "a child that is already terminating must not be deleted again")
}

func TestRoleBasedGroupSetReconciler_FrozenCheckpointClampCountsAPreservedBrokenLabelChild(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{
		Type: workloadsv1alpha2.RecreateStrategyType, Partition: ptr.To(intstr.FromInt(3)),
	}
	set.Status.CurrentRevision = "rbgs-current"
	set.Annotations = map[string]string{groupSetReplicasAnnotation: "3"}

	data, err := json.Marshal(normalizedGroupSetTemplate(set.Spec.GroupTemplate.DeepCopy()))
	require.NoError(t, err)
	currentRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "rbgs-current", Namespace: "default"},
		Data:       runtime.RawExtension{Raw: data},
	}
	require.NoError(t, controllerutil.SetControllerReference(set, currentRevision, scheme))
	objects := []client.Object{set, currentRevision}
	// The survivor is the child the frozen path deliberately preserves: an in-range name with an
	// index label that does not parse. The clamp has to count it, or the checkpoint keeps counting
	// the ordinals the shrink removed and the regrow rebuilds them at the current revision.
	preserved := frozenTestChild(set, "frozen-0")
	preserved.Labels[constants.GroupSetIndexLabelKey] = "not-a-number"
	preserved.Labels[constants.GroupSetRevisionLabelKey] = "rbgs-current"
	objects = append(objects, preserved)
	for index := 1; index <= 2; index++ {
		child := frozenTestChild(set, fmt.Sprintf("frozen-%d", index))
		child.Labels[constants.GroupSetIndexLabelKey] = fmt.Sprint(index)
		child.Labels[constants.GroupSetRevisionLabelKey] = "rbgs-current"
		objects = append(objects, child)
	}

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	key := types.NamespacedName{Name: "frozen", Namespace: "default"}

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err, "the frozen reconcile must leave the preserved child alone")
	stillThere := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen-0", Namespace: "default"}, stillThere))

	repaired := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, repaired))
	repaired.Spec.GroupTemplate.Spec.Roles[0].Annotations[constants.RoleWorkloadTypeAnnotationKey] =
		constants.RoleInstanceSetWorkloadType
	repaired.Generation = set.Generation + 1
	require.NoError(t, fc.Update(ctx, repaired))

	// This reconcile repairs the preserved label and records the clamp. The checkpoint was above the
	// replica count the freeze shrank from, so the shrink is proven and the ordinals it removed stop
	// counting as base ordinals.
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	clamped := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, clamped))
	assert.Equal(t, "1", clamped.Annotations[groupSetReplicasAnnotation],
		"a preserved broken-label child is a base ordinal the clamp has to count")

	// Scale-out comes as its own update, so the clamp is stored before the fill runs.
	clamped.Spec.Replicas = ptr.To(int32(3))
	clamped.Generation++
	require.NoError(t, fc.Update(ctx, clamped))

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	regrown := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, regrown))
	for index := 1; index <= 2; index++ {
		child := &workloadsv1alpha2.RoleBasedGroup{}
		require.NoError(t, fc.Get(ctx, types.NamespacedName{
			Name: fmt.Sprintf("frozen-%d", index), Namespace: "default",
		}, child), "the regrow has to recreate ordinal %d", index)
		assert.Equal(t, regrown.Status.UpdateRevision, child.Labels[constants.GroupSetRevisionLabelKey],
			"ordinals the freeze removed are new scale-out, so they are built at the update revision")
	}
}

func TestRoleBasedGroupSetReconciler_FrozenNonRollingScaleDownSkipsAChangedChild(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	// No rollout strategy: this is the non-rolling path, whose scale-down carries its own
	// conflict handling rather than the rolling one.
	set := frozenTestSet("frozen", 7)
	set.Spec.RolloutStrategy = nil
	set.Spec.Replicas = ptr.To(int32(1))
	changed := frozenTestChild(set, "frozen-1")
	changed.Labels[constants.GroupSetIndexLabelKey] = "1"
	other := frozenTestChild(set, "frozen-2")
	other.Labels[constants.GroupSetIndexLabelKey] = "2"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, changed, other).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if rbg, ok := obj.(*workloadsv1alpha2.RoleBasedGroup); ok && rbg.Name == "frozen-1" {
					return apierrors.NewConflict(workloadsv1alpha2.GroupVersion.WithResource("rolebasedgroups").GroupResource(), rbg.Name, nil)
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err, "a changed child is skipped, not fatal, while frozen")

	got := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen-1", Namespace: "default"}, got),
		"the child that changed after the listing is left alone")
	err = fc.Get(ctx, types.NamespacedName{Name: "frozen-2", Namespace: "default"}, got)
	require.True(t, apierrors.IsNotFound(err) || !got.DeletionTimestamp.IsZero(),
		"the rest of the shrink still runs, got %v", err)

	setGot := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, setGot))
	assert.Equal(t, int32(1), setGot.Status.Replicas,
		"the frozen status is still written after a skipped delete")
	assert.EqualValues(t, setGot.Generation, setGot.Status.ObservedGeneration)
	assert.Nil(t, meta.FindStatusCondition(setGot.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling)),
		"a non-rolling set that never rolled must not gain a Rolling condition")
}

func TestRoleBasedGroupSetReconciler_FrozenCountsIgnoreAnUnusableStoredRevision(t *testing.T) {
	for _, tc := range []struct {
		name   string
		owned  bool
		broken bool
	}{
		{name: "a foreign revision is not trusted"},
		{name: "an unreadable owned revision falls back to the label", owned: true, broken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
			set := frozenTestSet("frozen", 7)
			set.Spec.Replicas = ptr.To(int32(2))
			set.Status.UpdateRevision = "rbgs-update"

			// A same-namespace revision under the stored name that either belongs to another set or
			// carries a payload this controller cannot read.
			revision := &appsv1.ControllerRevision{
				ObjectMeta: metav1.ObjectMeta{Name: "rbgs-update", Namespace: "default"},
			}
			if tc.broken {
				revision.Data = runtime.RawExtension{Raw: []byte(`{"spec":{"roles":"not-a-list"}}`)}
			} else {
				data, err := json.Marshal(&workloadsv1alpha2.RoleBasedGroupTemplateSpec{})
				require.NoError(t, err)
				revision.Data = runtime.RawExtension{Raw: data}
			}
			if tc.owned {
				require.NoError(t, controllerutil.SetControllerReference(set, revision, scheme))
			}
			objects := []client.Object{set, revision}
			for index := 0; index < 2; index++ {
				child := frozenTestChild(set, fmt.Sprintf("frozen-%d", index))
				child.Labels[constants.GroupSetIndexLabelKey] = fmt.Sprint(index)
				child.Labels[constants.GroupSetRevisionLabelKey] = "rbgs-update"
				objects = append(objects, child)
			}

			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(set).Build()
			r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
			ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
			require.NoError(t, err, "an unusable stored revision must not fail the frozen status refresh")

			got := &workloadsv1alpha2.RoleBasedGroupSet{}
			require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
			assert.Equal(t, int32(2), got.Status.Replicas)
			assert.Equal(t, int32(2), got.Status.UpdatedReplicas,
				"with no usable stored revision the revision label is the only evidence")
		})
	}
}

func TestRoleBasedGroupSetReconciler_FrozenSetMarksRollingWhenTheStoredStrategyIsInvalid(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))
	// Reachable with the webhooks off: a stored strategy the reconciler cannot resolve.
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{Type: "Unsupported"}
	meta.SetStatusCondition(&set.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupSetRolling), Status: metav1.ConditionTrue,
		Reason: "RolloutInProgress", Message: "Updating RoleBasedGroups to revision old",
	})

	// A child the set keeps: its count still has to reach the status, because this reconcile is the
	// only writer that runs while the stored strategy stays unresolvable.
	child := frozenTestChild(set, "frozen-0")
	child.Labels[constants.GroupSetIndexLabelKey] = "0"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, child).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.ErrorContains(t, err, "unsupported RoleBasedGroupSet rollout strategy")

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
	rolling := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))
	require.NotNil(t, rolling)
	assert.Equal(t, metav1.ConditionFalse, rolling.Status)
	assert.Equal(t, "FrozenInvalidSpec", rolling.Reason,
		"a frozen set must not keep Rolling=True next to Ready=False/InvalidSpec")
	assert.Equal(t, int32(1), got.Status.Replicas,
		"the counts have to follow the children even when the stored strategy cannot be resolved")
	assert.EqualValues(t, got.Generation, got.Status.ObservedGeneration,
		"the status must not claim the current generation without having read the children")
}

func TestRoleBasedGroupSetReconciler_RepairedSetReplacesTheTemplateBlockerWhenTheStrategyIsInvalid(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("repaired", 8)
	// The template was repaired, so nothing freezes this set any more; the stored strategy is
	// still unresolvable (webhooks off), which is the only thing blocking the rollout now.
	set.Spec.GroupTemplate.Spec.Roles[0].Annotations[constants.RoleWorkloadTypeAnnotationKey] =
		constants.RoleInstanceSetWorkloadType
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{Type: "Unsupported"}
	// A checkpoint of three against a set whose frozen scale-down left one child: the clamp can
	// only be recorded while the FrozenInvalidSpec marker below is still the evidence for it.
	set.Annotations = map[string]string{groupSetReplicasAnnotation: "3"}
	// What the last frozen reconcile left behind: a blocker about a template that has since been
	// repaired, and a Rolling condition describing a freeze that was lifted.
	meta.SetStatusCondition(&set.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupSetReady), Status: metav1.ConditionFalse,
		Reason:  constants.ProgressingReasonInvalidSpec,
		Message: "spec.groupTemplate.spec.roles[0]: workload type removed in v0.10.0",
	})
	meta.SetStatusCondition(&set.Status.Conditions, metav1.Condition{
		Type: string(workloadsv1alpha2.RoleBasedGroupSetRolling), Status: metav1.ConditionFalse,
		Reason:  constants.RollingFrozenInvalidSpec,
		Message: "Rollout is frozen: the group template names a workload type v0.10.0 cannot reconcile.",
	})
	child := frozenTestChild(set, "repaired-0")
	child.Labels[constants.GroupSetIndexLabelKey] = "0"

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set, child).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "repaired", Namespace: "default"}})
	require.ErrorContains(t, err, "unsupported RoleBasedGroupSet rollout strategy")

	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "repaired", Namespace: "default"}, got))
	ready := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetReady))
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Contains(t, ready.Message, "unsupported RoleBasedGroupSet rollout strategy",
		"the blocker has to describe the strategy that still blocks the rollout, not the repaired template")
	rolling := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))
	require.NotNil(t, rolling)
	assert.Equal(t, metav1.ConditionFalse, rolling.Status)
	assert.NotEqual(t, constants.RollingFrozenInvalidSpec, rolling.Reason,
		"a repaired template must not keep a condition that claims the set is still frozen")
	assert.Equal(t, int32(1), got.Status.Replicas,
		"the counts have to follow the children even when the stored strategy cannot be resolved")
	assert.EqualValues(t, got.Generation, got.Status.ObservedGeneration)
	assert.Equal(t, "1", got.Annotations[groupSetReplicasAnnotation],
		"the clamp has to be recorded before the frozen marker is replaced, or every later reconcile reads the stale count as a real one")
}

func TestRoleBasedGroupSetReconciler_FrozenDeletePreservesAChildNothingCanPlace(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	// A stored strategy puts the set on the rolling path, whose frozen delete is the one that has to
	// prove a child out of range before removing it.
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{
		Type: workloadsv1alpha2.RecreateStrategyType, Partition: ptr.To(intstr.FromInt(1)),
	}
	set.Spec.Replicas = ptr.To(int32(1))

	// Proven out of range by its name and its label: the frozen scale-down has to remove it.
	proven := frozenTestChild(set, "frozen-2")
	proven.Labels[constants.GroupSetIndexLabelKey] = "2"
	// Neither the name nor the label places this one, and a frozen delete cannot be undone, so it
	// has to be kept until the set is unfrozen.
	nameless := frozenTestChild(set, "frozen-unplaced")
	delete(nameless.Labels, constants.GroupSetIndexLabelKey)
	// The same, with a label that does not parse.
	labelless := frozenTestChild(set, "frozen-other")
	labelless.Labels[constants.GroupSetIndexLabelKey] = "not-a-number"
	// The survivor the set keeps on any reading.
	kept := frozenTestChild(set, "frozen-0")
	kept.Labels[constants.GroupSetIndexLabelKey] = "0"

	fc := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(set, proven, nameless, labelless, kept).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "frozen", Namespace: "default"}})
	require.NoError(t, err)

	gone := &workloadsv1alpha2.RoleBasedGroup{}
	assert.True(t, apierrors.IsNotFound(fc.Get(ctx, types.NamespacedName{Name: "frozen-2", Namespace: "default"}, gone)),
		"a child the name and the label both place out of range must still be deleted")
	for _, name := range []string{"frozen-unplaced", "frozen-other", "frozen-0"} {
		survivor := &workloadsv1alpha2.RoleBasedGroup{}
		assert.NoError(t, fc.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, survivor),
			"a frozen set must not permanently delete a child nothing can place out of range: %s", name)
	}
}

func TestRoleBasedGroupSetReconciler_FrozenCheckpointDoesNotFollowAChildThatLeftWithoutAShrink(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(3))
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{
		Type: workloadsv1alpha2.RecreateStrategyType, Partition: ptr.To(intstr.FromInt(3)),
	}
	// Nothing was shrunk: the checkpoint matches the replica count, and the partition is the whole
	// set, so ordinal 2 is a base ordinal that has to be rebuilt at the current revision.
	set.Annotations = map[string]string{groupSetReplicasAnnotation: "3"}
	set.Status.CurrentRevision = "rbgs-current"

	data, err := json.Marshal(normalizedGroupSetTemplate(set.Spec.GroupTemplate.DeepCopy()))
	require.NoError(t, err)
	currentRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "rbgs-current", Namespace: "default"},
		Data:       runtime.RawExtension{Raw: data},
	}
	require.NoError(t, controllerutil.SetControllerReference(set, currentRevision, scheme))
	objects := make([]client.Object, 0, 4)
	objects = append(objects, set, currentRevision)
	for _, index := range []int{0, 1} {
		child := frozenTestChild(set, fmt.Sprintf("frozen-%d", index))
		child.Labels[constants.GroupSetIndexLabelKey] = fmt.Sprint(index)
		child.Labels[constants.GroupSetRevisionLabelKey] = "rbgs-current"
		objects = append(objects, child)
	}

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(set).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	key := types.NamespacedName{Name: "frozen", Namespace: "default"}
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)

	// Ordinal 2 left while the template was invalid and nothing shrank: the set keeps its replica
	// count, so the child went without this controller removing it.
	got := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, got))
	require.Equal(t, "3", got.Annotations[groupSetReplicasAnnotation])

	got.Spec.GroupTemplate.Spec.Roles[0].Annotations[constants.RoleWorkloadTypeAnnotationKey] =
		constants.RoleInstanceSetWorkloadType
	got.Generation = set.Generation + 1
	require.NoError(t, fc.Update(ctx, got))

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)

	after := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, after))
	assert.Equal(t, "3", after.Annotations[groupSetReplicasAnnotation],
		"a child that left while the set was frozen is not evidence that the set shrank")
	rebuilt := &workloadsv1alpha2.RoleBasedGroup{}
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen-2", Namespace: "default"}, rebuilt))
	assert.Equal(t, "rbgs-current", rebuilt.Labels[constants.GroupSetRevisionLabelKey],
		"a missing base ordinal below the partition is rebuilt at the current revision")
}

func TestRoleBasedGroupSetReconciler_FrozenRollingConditionReplacesTerminalReasons(t *testing.T) {
	for _, reason := range []string{"RolloutComplete", "PartitionComplete"} {
		t.Run(reason, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
			set := frozenTestSet("frozen", 7)
			// A set frozen right after a rollout finished: the stored condition reports success, which
			// must not survive next to Ready=False/InvalidSpec.
			meta.SetStatusCondition(&set.Status.Conditions, metav1.Condition{
				Type: string(workloadsv1alpha2.RoleBasedGroupSetRolling), Status: metav1.ConditionTrue,
				Reason: reason, Message: "rollout finished",
			})

			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).WithStatusSubresource(set).Build()
			r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
			ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
			require.NoError(t, r.markFrozenRollingCondition(ctx, set))

			got := &workloadsv1alpha2.RoleBasedGroupSet{}
			require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: "frozen", Namespace: "default"}, got))
			rolling := meta.FindStatusCondition(got.Status.Conditions, string(workloadsv1alpha2.RoleBasedGroupSetRolling))
			require.NotNil(t, rolling)
			assert.Equal(t, metav1.ConditionFalse, rolling.Status)
			assert.Equal(t, constants.RollingFrozenInvalidSpec, rolling.Reason,
				"a terminal reason must not survive the freeze")
		})
	}
}

func TestChildOrdinalInBudget(t *testing.T) {
	set := frozenTestSet("frozen", 7)
	for _, tc := range []struct {
		name      string
		childName string
		label     *string
		limit     int
		wantIndex int
		wantOK    bool
	}{
		{name: "the name decides over a wrong label", childName: "frozen-1", label: ptr.To("5"), limit: 2, wantIndex: 1, wantOK: true},
		{name: "a name out of range is not rescued by its label", childName: "frozen-3", label: ptr.To("0"), limit: 2, wantIndex: 3, wantOK: false},
		{name: "the label is the fallback when the name has no ordinal", childName: "legacy-rbg", label: ptr.To("1"), limit: 2, wantIndex: 1, wantOK: true},
		{name: "neither places the child", childName: "legacy-rbg", label: nil, limit: 2, wantIndex: 0, wantOK: false},
		{name: "a label on the limit is out of budget", childName: "legacy-rbg", label: ptr.To("2"), limit: 2, wantIndex: 0, wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := frozenTestChild(set, tc.childName)
			if tc.label == nil {
				delete(child.Labels, constants.GroupSetIndexLabelKey)
			} else {
				child.Labels[constants.GroupSetIndexLabelKey] = *tc.label
			}
			index, ok := childOrdinalInBudget(set, child, tc.limit)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantIndex, index)
		})
	}
}

func TestRoleBasedGroupSetReconciler_FrozenShrinkThenRegrowUsesTheUpdateRevision(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, workloadsv1alpha2.AddToScheme(scheme))
	set := frozenTestSet("frozen", 7)
	set.Spec.Replicas = ptr.To(int32(1))
	set.Spec.RolloutStrategy = &workloadsv1alpha2.GroupSetRolloutStrategy{
		Type: workloadsv1alpha2.RecreateStrategyType, Partition: ptr.To(intstr.FromInt(3)),
	}
	set.Status.CurrentRevision = "rbgs-current"
	set.Annotations = map[string]string{groupSetReplicasAnnotation: "3"}

	currentTemplate := normalizedGroupSetTemplate(set.Spec.GroupTemplate.DeepCopy())
	data, err := json.Marshal(currentTemplate)
	require.NoError(t, err)
	currentRevision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "rbgs-current", Namespace: "default"},
		Data:       runtime.RawExtension{Raw: data},
	}
	require.NoError(t, controllerutil.SetControllerReference(set, currentRevision, scheme))
	children := make([]client.Object, 0, 3)
	for index := 0; index < 3; index++ {
		child := frozenTestChild(set, fmt.Sprintf("frozen-%d", index))
		child.Labels[constants.GroupSetIndexLabelKey] = fmt.Sprint(index)
		child.Labels[constants.GroupSetRevisionLabelKey] = "rbgs-current"
		children = append(children, child)
	}
	objects := append([]client.Object{set, currentRevision}, children...)

	// Admission as the cluster runs it: every update or patch of the set's main resource goes
	// through the same validator the webhook installs, and it rejects any write while the template
	// names a removed workload type. A frozen path that needs such a write cannot converge.
	admissionDenials := 0
	validate := func(ctx context.Context, obj client.Object) error {
		live, ok := obj.(*workloadsv1alpha2.RoleBasedGroupSet)
		if !ok {
			return nil
		}
		if _, err := (&workloadsv1alpha2.RoleBasedGroupSetValidator{}).ValidateUpdate(ctx, live.DeepCopy(), live); err != nil {
			admissionDenials++
			return err
		}
		return nil
	}
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(set).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if err := validate(ctx, obj); err != nil {
					return err
				}
				return c.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := validate(ctx, obj); err != nil {
					return err
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &RoleBasedGroupSetReconciler{client: fc, apiReader: fc, scheme: scheme, recorder: record.NewFakeRecorder(20)}
	ctx := ctrl.LoggerInto(context.TODO(), zap.New().WithValues("env", "unit-test"))
	key := types.NamespacedName{Name: "frozen", Namespace: "default"}

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err, "a frozen reconcile must not need a write that admission rejects")

	shrunk := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, shrunk))
	assert.Equal(t, "3", shrunk.Annotations[groupSetReplicasAnnotation],
		"the frozen path leaves the checkpoint alone rather than patching the set's main resource")

	// Repair the template and regrow. The ordinals the freeze removed are new scale-out, so they
	// have to be built at the update revision rather than at the stored current one and then rolled.
	repaired := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, repaired))
	repaired.Spec.GroupTemplate.Spec.Roles[0].Annotations[constants.RoleWorkloadTypeAnnotationKey] =
		constants.RoleInstanceSetWorkloadType
	repaired.Generation = set.Generation + 1
	require.NoError(t, fc.Update(ctx, repaired))

	// The first reconcile after the repair records the clamp: the checkpoint was above the replica
	// count the freeze shrank from, which is the evidence that this controller removed the ordinals.
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	clamped := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, clamped))
	require.Equal(t, "1", clamped.Annotations[groupSetReplicasAnnotation])

	clamped.Spec.Replicas = ptr.To(int32(3))
	clamped.Generation++
	require.NoError(t, fc.Update(ctx, clamped))

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)

	regrown := &workloadsv1alpha2.RoleBasedGroupSet{}
	require.NoError(t, fc.Get(ctx, key, regrown))
	require.NotEmpty(t, regrown.Status.UpdateRevision)
	for index := 1; index <= 2; index++ {
		child := &workloadsv1alpha2.RoleBasedGroup{}
		require.NoError(t, fc.Get(ctx, types.NamespacedName{
			Name: fmt.Sprintf("frozen-%d", index), Namespace: "default",
		}, child), "the regrow has to recreate ordinal %d", index)
		assert.Equal(t, regrown.Status.UpdateRevision, child.Labels[constants.GroupSetRevisionLabelKey],
			"a regrown ordinal is new scale-out, so it must not be created at the old current revision")
	}
}
