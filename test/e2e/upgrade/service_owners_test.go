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

package upgrade

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServiceOwnersProblem(t *testing.T) {
	legacy := serviceFacts{Owners: []string{"RoleInstanceSet/up-worker"}}
	takenOver := serviceFacts{Controller: "RoleInstanceSet/up-worker"}

	tests := []struct {
		name          string
		before, after serviceFacts
		takeover      bool
		wantProblem   bool
	}{
		{name: "unchanged without takeover", before: legacy, after: legacy},
		{name: "controller flag without takeover", before: legacy, after: takenOver, wantProblem: true},
		{name: "recorded takeover", before: legacy, after: takenOver, takeover: true},
		{name: "recorded takeover that did not happen", before: legacy, after: legacy, takeover: true, wantProblem: true},
		{
			name: "takeover by another set", before: legacy, takeover: true, wantProblem: true,
			after: serviceFacts{Controller: "RoleInstanceSet/other"},
		},
		{
			name: "takeover that also drops another owner", takeover: true, wantProblem: true,
			before: serviceFacts{Owners: []string{"ConfigMap/keep", "RoleInstanceSet/up-worker"}},
			after:  takenOver,
		},
		{
			name: "takeover keeping another owner", takeover: true,
			before: serviceFacts{Owners: []string{"ConfigMap/keep", "RoleInstanceSet/up-worker"}},
			after:  serviceFacts{Controller: "RoleInstanceSet/up-worker", Owners: []string{"ConfigMap/keep"}},
		},
		{
			name: "service owned by another kind is left alone", takeover: true,
			before: serviceFacts{Owners: []string{"StatefulSet/frozen"}},
			after:  serviceFacts{Owners: []string{"StatefulSet/frozen"}},
		},
		{
			name: "service that already had a controller", takeover: true, wantProblem: true,
			before: serviceFacts{Controller: "StatefulSet/sts", Owners: []string{"RoleInstanceSet/up-worker"}},
			after:  takenOver,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			problem := serviceOwnersProblem(tt.before, tt.after, tt.takeover)
			if tt.wantProblem {
				require.NotEmpty(t, problem)
			} else {
				require.Empty(t, problem)
			}
		})
	}
}
