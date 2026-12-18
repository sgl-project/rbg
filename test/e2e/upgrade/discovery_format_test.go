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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/rbgs/api/workloads/constants"
)

// legacyDiscoveryPayload is the pre-KEP-576 form: roles keyed by name, instances enumerated, and
// no apiVersion at all. The absent header is the point of the first case below.
const legacyDiscoveryPayload = `group:
  name: grp
  size: 2
  roles:
    - prefill
    - decode
roles:
  prefill:
    size: 2
    instances:
      - address: 10.0.0.1
      - address: 10.0.0.2
  decode:
    size: 1
    instances:
      - address: 10.0.0.3
`

// compactDiscoveryPayload is the KEP-576 v1 form, which is the only one that names its version.
const compactDiscoveryPayload = `apiVersion: v1
group: grp
roles:
  - name: prefill
    members: 2
    components:
      - name: prefill
        size: 1
        base: grp-prefill-{roleIndex}.grp-prefill
  - name: decode
    members: 1
    components:
      - name: decode
        size: 1
        base: grp-decode-{roleIndex}.grp-decode
`

// TestDiscoverySizesFromPayload_ReadsTheDeclaredFormat covers the reader the phase 3 membership
// and scaling checks go through. The legacy form carries no apiVersion, so an absent header has
// to be read as that form rather than as a mismatch: comparing it against the annotation-derived
// expectation is what broke the v0.7.0 and v0.8.0 set children. The mismatch cases are the other
// half: the counts parse in either format, so only the format itself catches a quiet migration.
func TestDiscoverySizesFromPayload_ReadsTheDeclaredFormat(t *testing.T) {
	for _, tt := range []struct {
		name     string
		payload  string
		declared constants.DiscoveryConfigVersion
		want     map[string]int
		wantErr  string
	}{
		{
			name:     "legacy payload with no header and a legacy declaration",
			payload:  legacyDiscoveryPayload,
			declared: constants.DiscoveryConfigVersionV1Alpha1,
			want:     map[string]int{"prefill": 2, "decode": 1},
		},
		{
			name:     "compact payload that names itself and a compact declaration",
			payload:  compactDiscoveryPayload,
			declared: constants.DiscoveryConfigVersionV1,
			want:     map[string]int{"prefill": 2, "decode": 1},
		},
		{
			name:     "compact payload for an object that declares the legacy form",
			payload:  compactDiscoveryPayload,
			declared: constants.DiscoveryConfigVersionV1Alpha1,
			wantErr:  "declares",
		},
		{
			name:     "legacy payload for an object that declares the compact form",
			payload:  legacyDiscoveryPayload,
			declared: constants.DiscoveryConfigVersionV1,
			wantErr:  "declares",
		},
		{
			// size is the number of serialized address entries, so a role that claims one and
			// carries none describes nothing a consumer could discover.
			name: "legacy payload whose size disagrees with its instances",
			payload: strings.Replace(legacyDiscoveryPayload,
				"    size: 1\n    instances:\n      - address: 10.0.0.3",
				"    size: 1\n    instances: []", 1),
			declared: constants.DiscoveryConfigVersionV1Alpha1,
			wantErr:  "instances",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sizes, err := discoverySizesFromPayload([]byte(tt.payload), tt.declared)
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, sizes)
		})
	}
}
