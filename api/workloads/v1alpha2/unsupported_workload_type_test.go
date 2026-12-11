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

package v1alpha2

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"sigs.k8s.io/rbgs/api/workloads/constants"
)

var unsupportedWorkloadTypes = []string{
	"workloads.x-k8s.io/v1alpha2/InstanceSet",
	"apps/v1/DaemonSet",
	"apps/v1/Statefulset",
	constants.InstanceWorkloadType,
	"RoleInstanceSet",
}

func roleWithWorkloadType(name, workloadType string) RoleSpec {
	role := RoleSpec{
		Name:     name,
		Replicas: ptr.To(int32(1)),
		Pattern: Pattern{
			StandalonePattern: &StandalonePattern{
				TemplateSource: TemplateSource{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "nginx"}}},
					},
				},
			},
		},
	}
	if workloadType != "" {
		role.Annotations = map[string]string{constants.RoleWorkloadTypeAnnotationKey: workloadType}
	}
	return role
}

func patternedRole(name string) RoleSpec {
	return roleWithWorkloadType(name, "")
}

func rbgWithRoles(roles ...RoleSpec) *RoleBasedGroup {
	return &RoleBasedGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: "default"},
		Spec:       RoleBasedGroupSpec{Roles: roles},
	}
}

func rbgSetWithRoles(roles ...RoleSpec) *RoleBasedGroupSet {
	return &RoleBasedGroupSet{
		ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: "default", UID: "set-uid"},
		Spec: RoleBasedGroupSetSpec{
			Replicas:      ptr.To(int32(1)),
			GroupTemplate: RoleBasedGroupTemplateSpec{Spec: RoleBasedGroupSpec{Roles: roles}},
		},
	}
}

func TestIsReconcilableWorkloadType(t *testing.T) {
	assert.True(t, IsReconcilableWorkloadType(constants.RoleInstanceSetWorkloadType))

	for _, workloadType := range append(
		unsupportedWorkloadTypes,
		constants.DeploymentWorkloadType,
		constants.StatefulSetWorkloadType,
		constants.LeaderWorkerSetWorkloadType,
		constants.InstanceSetWorkloadType,
	) {
		assert.False(t, IsReconcilableWorkloadType(workloadType), workloadType)
	}
}

func TestValidatorsRejectUnsupportedWorkloadTypes(t *testing.T) {
	ctx := context.Background()

	for _, workloadType := range unsupportedWorkloadTypes {
		t.Run(workloadType, func(t *testing.T) {
			role := roleWithWorkloadType("worker", workloadType)
			validator := &RoleBasedGroupValidator{
				Client: fake.NewClientBuilder().WithScheme(validatorScheme(t)).Build(),
			}
			_, err := validator.ValidateCreate(ctx, rbgWithRoles(role))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "workload type "+strconv.Quote(workloadType))

			_, err = validator.ValidateUpdate(
				ctx,
				rbgWithRoles(role),
				rbgWithRoles(role),
			)
			require.Error(t, err, "a stored unsupported selector is no longer exempt")
			assert.Contains(t, err.Error(), "workload type "+strconv.Quote(workloadType))

			setValidator := &RoleBasedGroupSetValidator{}
			_, err = setValidator.ValidateCreate(ctx, rbgSetWithRoles(role))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "workload type "+strconv.Quote(workloadType))

			_, err = setValidator.ValidateUpdate(
				ctx,
				rbgSetWithRoles(role),
				rbgSetWithRoles(role),
			)
			require.Error(t, err, "a stored unsupported set template is no longer exempt")
			assert.Contains(t, err.Error(), "workload type "+strconv.Quote(workloadType))
		})
	}
}

func TestValidatorsAcceptRoleInstanceSet(t *testing.T) {
	ctx := context.Background()
	role := roleWithWorkloadType("worker", constants.RoleInstanceSetWorkloadType)

	validator := &RoleBasedGroupValidator{
		Client: fake.NewClientBuilder().WithScheme(validatorScheme(t)).Build(),
	}
	_, err := validator.ValidateCreate(ctx, rbgWithRoles(role))
	require.NoError(t, err)

	setValidator := &RoleBasedGroupSetValidator{}
	_, err = setValidator.ValidateCreate(ctx, rbgSetWithRoles(role))
	require.NoError(t, err)
}
