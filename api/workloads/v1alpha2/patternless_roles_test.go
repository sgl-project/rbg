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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"sigs.k8s.io/rbgs/api/workloads/constants"
)

func TestValidatorsRejectPatternlessRoles(t *testing.T) {
	ctx := context.Background()
	role := roleWithWorkloadType("worker", "")
	role.Pattern = Pattern{}

	validator := &RoleBasedGroupValidator{
		Client: newFakeValidatorClient(t),
	}
	_, err := validator.ValidateCreate(ctx, rbgWithRoles(role))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no deployment pattern is set")

	_, err = validator.ValidateUpdate(
		ctx,
		rbgWithRoles(role),
		rbgWithRoles(role),
	)
	require.Error(t, err, "a stored pattern-less role is no longer exempt")
	assert.Contains(t, err.Error(), "no deployment pattern is set")

	setValidator := &RoleBasedGroupSetValidator{}
	_, err = setValidator.ValidateCreate(ctx, rbgSetWithRoles(role))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no deployment pattern is set")

	_, err = setValidator.ValidateUpdate(
		ctx,
		rbgSetWithRoles(role),
		rbgSetWithRoles(role),
	)
	require.Error(t, err, "a stored pattern-less set template is no longer exempt")
	assert.Contains(t, err.Error(), "no deployment pattern is set")
}

func TestValidatorsAcceptEveryPattern(t *testing.T) {
	ctx := context.Background()
	roles := make([]RoleSpec, 0, 3)
	roles = append(roles,
		roleWithWorkloadType("standalone", constants.RoleInstanceSetWorkloadType),
	)

	leaderWorker := roleWithWorkloadType("leaderworker", constants.RoleInstanceSetWorkloadType)
	leaderWorker.Pattern = Pattern{
		LeaderWorkerPattern: &LeaderWorkerPattern{
			TemplateSource: TemplateSource{},
		},
	}
	roles = append(roles, leaderWorker)

	components := roleWithWorkloadType("components", constants.RoleInstanceSetWorkloadType)
	components.Pattern = Pattern{
		CustomComponentsPattern: &CustomComponentsPattern{},
	}
	roles = append(roles, components)

	validator := &RoleBasedGroupValidator{Client: newFakeValidatorClient(t)}
	_, err := validator.ValidateCreate(ctx, rbgWithRoles(roles...))
	require.NoError(t, err)

	setValidator := &RoleBasedGroupSetValidator{}
	_, err = setValidator.ValidateCreate(ctx, rbgSetWithRoles(roles...))
	require.NoError(t, err)
}
