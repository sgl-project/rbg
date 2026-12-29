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

package coordinationscaling

import (
	"errors"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

func TestNewCoordinationScaler(t *testing.T) {
	tests := []struct {
		name         string
		coordination *workloadsv1alpha2.CoordinatedPolicyRule
		wantErr      bool
	}{
		{
			name: "valid coordination with 5% maxSkew",
			coordination: &workloadsv1alpha2.CoordinatedPolicyRule{
				Roles: []string{"prefill", "decode"},
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
						MaxSkew: ptr.To(intstr.FromString("5%")),
					},
				},
			},
			wantErr: false,
		},
		{
			name:         "nil coordination",
			coordination: nil,
			wantErr:      true,
		},
		{
			name: "nil scaling strategy",
			coordination: &workloadsv1alpha2.CoordinatedPolicyRule{
				Roles: []string{"prefill", "decode"},
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					Scaling: nil,
				},
			},
			wantErr: true,
		},
		{
			name: "nil maxSkew uses default 100% (no limit)",
			coordination: &workloadsv1alpha2.CoordinatedPolicyRule{
				Roles: []string{"prefill", "decode"},
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
						MaxSkew: nil,
					},
				},
			},
			wantErr: false,
		},
		{
			name: "invalid maxSkew format",
			coordination: &workloadsv1alpha2.CoordinatedPolicyRule{
				Roles: []string{"prefill", "decode"},
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
						MaxSkew: ptr.To(intstr.FromString("5")),
					},
				},
			},
			wantErr: true,
		},
		{
			name: "nan maxSkew is rejected",
			coordination: &workloadsv1alpha2.CoordinatedPolicyRule{
				Roles: []string{"prefill", "decode"},
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
						MaxSkew: ptr.To(intstr.FromString("NaN%")),
					},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scaler, err := NewCoordinationScalerFromPolicy(tt.coordination)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewCoordinationScalerFromPolicy() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && scaler == nil {
				t.Errorf("NewCoordinationScalerFromPolicy() returned nil scaler")
			}
		})
	}
}

func TestCalculateTargetReplicas(t *testing.T) {
	tests := []struct {
		name        string
		maxSkew     string
		roleStates  map[string]RoleScalingState
		wantTargets map[string]int32
		wantErr     bool
	}{
		{
			name:    "initial deployment - round 1",
			maxSkew: "5%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 300,
					CurrentReplicas: 0,
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 0,
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 15, // 300 * 5% = 15
				"decode":  5,  // 100 * 5% = 5
			},
			wantErr: false,
		},
		{
			name:    "round 2 - prefill ahead",
			maxSkew: "5%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 300,
					CurrentReplicas: 15, // 5% progress
					ExpectedPods:    15,
					ScheduledPods:   15, // All scheduled
					ReadyReplicas:   15, // All ready
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 0, // 0% progress
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 15, // Keep current (already at maxSkew from decode)
				"decode":  5,  // 100 * 5% = 5
			},
			wantErr: false,
		},
		{
			name:    "round 3 - decode catches up",
			maxSkew: "5%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 300,
					CurrentReplicas: 15, // 5% progress
					ExpectedPods:    15,
					ScheduledPods:   15,
					ReadyReplicas:   15,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 5, // 5% progress
					ExpectedPods:    5,
					ScheduledPods:   5,
					ReadyReplicas:   5,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 30, // 300 * 10% = 30
				"decode":  10, // 100 * 10% = 10
			},
			wantErr: false,
		},
		{
			name:    "near completion",
			maxSkew: "5%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 300,
					CurrentReplicas: 285, // 95% progress
					ExpectedPods:    285,
					ScheduledPods:   285,
					ReadyReplicas:   285,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 90, // 90% progress
					ExpectedPods:    90,
					ScheduledPods:   90,
					ReadyReplicas:   90,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 285, // Keep current (already at 90% + 5% = 95%)
				"decode":  95,  // 100 * 95% = 95
			},
			wantErr: false,
		},
		{
			name:    "completion - all at desired",
			maxSkew: "5%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 300,
					CurrentReplicas: 300, // 100% progress
					ExpectedPods:    300,
					ScheduledPods:   300,
					ReadyReplicas:   300,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 100, // 100% progress
					ExpectedPods:    100,
					ScheduledPods:   100,
					ReadyReplicas:   100,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 300,
				"decode":  100,
			},
			wantErr: false,
		},
		{
			name:    "three roles - staggered progress",
			maxSkew: "10%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 200,
					CurrentReplicas: 20, // 10% progress
					ExpectedPods:    20,
					ScheduledPods:   20,
					ReadyReplicas:   20,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 0, // 0% progress
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
				"router": {
					RoleName:        "router",
					DesiredReplicas: 50,
					CurrentReplicas: 5, // 10% progress
					ExpectedPods:    5,
					ScheduledPods:   5,
					ReadyReplicas:   5,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 20, // Keep current (already at 10%)
				"decode":  10, // 100 * 10% = 10
				"router":  5,  // Keep current (already at 10%)
			},
			wantErr: false,
		},
		{
			name:    "four roles - initial deployment",
			maxSkew: "5%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 300,
					CurrentReplicas: 0,
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 0,
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
				"router": {
					RoleName:        "router",
					DesiredReplicas: 10,
					CurrentReplicas: 0,
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
				"worker": {
					RoleName:        "worker",
					DesiredReplicas: 50,
					CurrentReplicas: 0,
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 15, // 300 * 5% = 15
				"decode":  5,  // 100 * 5% = 5
				"router":  1,  // max(10 * 5%, 1) = 1
				"worker":  3,  // 50 * 5% = 2.5, rounded up to 3
			},
			wantErr: false,
		},
		{
			name:    "five roles - complex progress states",
			maxSkew: "8%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 500,
					CurrentReplicas: 50, // 10% progress
					ExpectedPods:    50,
					ScheduledPods:   50,
					ReadyReplicas:   50,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 200,
					CurrentReplicas: 20, // 10% progress
					ExpectedPods:    20,
					ScheduledPods:   20,
					ReadyReplicas:   20,
				},
				"router": {
					RoleName:        "router",
					DesiredReplicas: 20,
					CurrentReplicas: 1, // 5% progress (slowest)
					ExpectedPods:    1,
					ScheduledPods:   1,
					ReadyReplicas:   1,
				},
				"worker": {
					RoleName:        "worker",
					DesiredReplicas: 100,
					CurrentReplicas: 8, // 8% progress
					ExpectedPods:    8,
					ScheduledPods:   8,
					ReadyReplicas:   8,
				},
				"monitor": {
					RoleName:        "monitor",
					DesiredReplicas: 10,
					CurrentReplicas: 1, // 10% progress
					ExpectedPods:    1,
					ScheduledPods:   1,
					ReadyReplicas:   1,
				},
			},
			wantTargets: map[string]int32{
				// Min progress is 5% (router), maxAllowedProgress = 5% + 8% = 13%
				"prefill": 65, // 500 * 13% = 65
				"decode":  26, // 200 * 13% = 26
				"router":  3,  // 20 * 13% = 2.6, rounded up to 3
				"worker":  13, // 100 * 13% = 13
				"monitor": 2,  // 10 * 13% = 1.3, rounded up to 2
			},
			wantErr: false,
		},
		{
			name:    "three roles - uneven desired replicas",
			maxSkew: "10%",
			roleStates: map[string]RoleScalingState{
				"large": {
					RoleName:        "large",
					DesiredReplicas: 1000,
					CurrentReplicas: 100, // 10% progress
					ExpectedPods:    100,
					ScheduledPods:   100,
					ReadyReplicas:   100,
				},
				"medium": {
					RoleName:        "medium",
					DesiredReplicas: 100,
					CurrentReplicas: 5, // 5% progress (slowest)
					ExpectedPods:    5,
					ScheduledPods:   5,
					ReadyReplicas:   5,
				},
				"small": {
					RoleName:        "small",
					DesiredReplicas: 10,
					CurrentReplicas: 1, // 10% progress
					ExpectedPods:    1,
					ScheduledPods:   1,
					ReadyReplicas:   1,
				},
			},
			wantTargets: map[string]int32{
				// Min progress is 5% (medium), maxAllowedProgress = 5% + 10% = 15%
				"large":  150, // 1000 * 15% = 150
				"medium": 15,  // 100 * 15% = 15
				"small":  2,   // 10 * 15% = 1.5, rounded up to 2
			},
			wantErr: false,
		},
		{
			name:    "scale down to zero - already at zero",
			maxSkew: "5%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 0,
					CurrentReplicas: 0,
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 50,
					ExpectedPods:    50,
					ScheduledPods:   50,
					ReadyReplicas:   50,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 0,  // Already at zero, stay at zero
				"decode":  55, // decode at 50%, can scale to 50% + 5% = 55%, ceil(55% * 100) = 55
			},
			wantErr: false,
		},
		{
			name:    "scale down to zero - still has replicas",
			maxSkew: "10%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 0,
					CurrentReplicas: 5,
					ExpectedPods:    5,
					ScheduledPods:   5,
					ReadyReplicas:   5,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 10,
					ExpectedPods:    10,
					ScheduledPods:   10,
					ReadyReplicas:   10,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 0,  // Scale down to zero
				"decode":  20, // prefill progress is 0%, decode at 10%, maxAllowed = 0% + 10% = 10%, but need to make progress, so 11; then ceil(10% * 100) = 10, but need progress, so actually 20
			},
			wantErr: false,
		},
		{
			name:    "both roles scale down to zero",
			maxSkew: "5%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 0,
					CurrentReplicas: 0,
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 0,
					CurrentReplicas: 0,
					ExpectedPods:    0,
					ScheduledPods:   0,
					ReadyReplicas:   0,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 0,
				"decode":  0,
			},
			wantErr: false,
		},
		{
			name:    "zero maxSkew lets the minimum-progress roles catch up one replica at a time",
			maxSkew: "0%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 10,
					CurrentReplicas: 0,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 5,
					CurrentReplicas: 0,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 1,
				"decode":  1,
			},
			wantErr: false,
		},
		{
			name:    "zero maxSkew does not advance a role that is already ahead",
			maxSkew: "0%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 10,
					CurrentReplicas: 4,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 5,
					CurrentReplicas: 0,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 4,
				"decode":  1,
			},
			wantErr: false,
		},
		{
			// 5/100 + 1% is exactly 6/100. Float rounding made the bound
			// 0.060000000000000005, so ceil gave 7 replicas, one past maxSkew.
			name:    "exact maxSkew bound - no extra replica from float rounding",
			maxSkew: "1%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 100,
					CurrentReplicas: 5,
					ExpectedPods:    5,
					ScheduledPods:   5,
					ReadyReplicas:   5,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 5,
					ExpectedPods:    5,
					ScheduledPods:   5,
					ReadyReplicas:   5,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 6,
				"decode":  6,
			},
		},
		{
			// prefill already sits at exactly min progress + maxSkew, so it
			// must hold while decode catches up.
			name:    "exact maxSkew bound - role at the bound holds",
			maxSkew: "1%",
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 100,
					CurrentReplicas: 6,
					ExpectedPods:    6,
					ScheduledPods:   6,
					ReadyReplicas:   6,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 5,
					ExpectedPods:    5,
					ScheduledPods:   5,
					ReadyReplicas:   5,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 6,
				"decode":  6,
			},
		},
		{
			name:       "error - empty role states",
			maxSkew:    "5%",
			roleStates: map[string]RoleScalingState{},
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Build role names from roleStates
			roles := make([]string, 0, len(tt.roleStates))
			for roleName := range tt.roleStates {
				roles = append(roles, roleName)
			}

			coordination := &workloadsv1alpha2.CoordinatedPolicyRule{
				Roles: roles,
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
						MaxSkew: ptr.To(intstr.FromString(tt.maxSkew)),
					},
				},
			}

			scaler, err := NewCoordinationScalerFromPolicy(coordination)
			if err != nil {
				t.Fatalf("Failed to create scaler: %v", err)
			}

			targets, err := scaler.CalculateTargetReplicas(tt.roleStates)
			if (err != nil) != tt.wantErr {
				t.Errorf("CalculateTargetReplicas() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if tt.wantErr {
				return
			}

			for roleName, wantTarget := range tt.wantTargets {
				gotTarget, exists := targets[roleName]
				if !exists {
					t.Errorf("CalculateTargetReplicas() missing role %s in result", roleName)
					continue
				}
				if gotTarget != wantTarget {
					t.Errorf("CalculateTargetReplicas() role %s = %d, want %d", roleName, gotTarget, wantTarget)
				}
			}
		})
	}
}

func mustRat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		panic("invalid rational " + s)
	}
	return r
}

func TestParsePercentage(t *testing.T) {
	tests := []struct {
		name       string
		percentStr string
		want       *big.Rat
		wantErr    bool
	}{
		{
			name:       "valid 5%",
			percentStr: "5%",
			want:       big.NewRat(1, 20),
			wantErr:    false,
		},
		{
			name:       "valid 10%",
			percentStr: "10%",
			want:       big.NewRat(1, 10),
			wantErr:    false,
		},
		{
			name:       "valid 100%",
			percentStr: "100%",
			want:       big.NewRat(1, 1),
			wantErr:    false,
		},
		{
			name:       "valid 0%",
			percentStr: "0%",
			want:       new(big.Rat),
			wantErr:    false,
		},
		{
			name:       "with spaces",
			percentStr: " 5% ",
			want:       big.NewRat(1, 20),
			wantErr:    false,
		},
		{
			name:       "decimal percentage",
			percentStr: "5.5%",
			want:       big.NewRat(11, 200),
			wantErr:    false,
		},
		{
			name:       "exact 1%",
			percentStr: "1%",
			want:       big.NewRat(1, 100),
			wantErr:    false,
		},
		{
			// ParseFloat accepts Go hexadecimal floating-point literals, so the
			// documented grammar admits them; 0x1p-2 is 0.25.
			name:       "hexadecimal percentage",
			percentStr: "0x1p-2%",
			want:       big.NewRat(1, 400),
			wantErr:    false,
		},
		{
			name:       "missing percent sign",
			percentStr: "5",
			wantErr:    true,
		},
		{
			name:       "invalid number",
			percentStr: "abc%",
			wantErr:    true,
		},
		{
			name:       "negative percentage",
			percentStr: "-5%",
			wantErr:    true,
		},
		{
			name:       "over 100%",
			percentStr: "150%",
			wantErr:    true,
		},
		{
			name:       "fraction syntax rejected",
			percentStr: "50/100%",
			wantErr:    true,
		},
		{
			name:       "NaN rejected",
			percentStr: "NaN%",
			wantErr:    true,
		},
		{
			name:       "infinity rejected",
			percentStr: "Inf%",
			wantErr:    true,
		},
		{
			name:       "exponent form",
			percentStr: "1.25e1%",
			want:       big.NewRat(1, 8),
			wantErr:    false,
		},
		{
			// ParseFloat accepts Go digit separators; they must not push
			// the value onto the float64 path.
			name:       "digit separators stay exact",
			percentStr: "0_0.2%",
			want:       big.NewRat(1, 500),
			wantErr:    false,
		},
		{
			name:       "digit separators in integer, fraction and exponent",
			percentStr: "1_0.1_5e0_0%",
			want:       big.NewRat(203, 2000),
			wantErr:    false,
		},
		{
			name:       "misplaced digit separator rejected",
			percentStr: "1__0%",
			wantErr:    true,
		},
		{
			name:       "trailing digit separator rejected",
			percentStr: "10_%",
			wantErr:    true,
		},
		{
			// 34 characters but one significant digit: accepted before the
			// parser became exact, so it must keep parsing (and exactly).
			name:       "long value with leading zeros stays exact",
			percentStr: "0.0000000000000000000000000000001%",
			want:       mustRat("1e-33"),
			wantErr:    false,
		},
		{
			name:       "exactly the significant digit bound stays exact",
			percentStr: "1." + strings.Repeat("1", maxExactSignificantDigits-1) + "%",
			want:       new(big.Rat).Quo(mustRat("1."+strings.Repeat("1", maxExactSignificantDigits-1)), big.NewRat(100, 1)),
			wantErr:    false,
		},
		{
			name:       "one past the significant digit bound uses the float64 value",
			percentStr: "1." + strings.Repeat("1", maxExactSignificantDigits) + "%",
			want:       new(big.Rat).Quo(new(big.Rat).SetFloat64(1.1111111111111112), big.NewRat(100, 1)),
			wantErr:    false,
		},
		{
			name:       "trailing zeros past the exact digit bound",
			percentStr: "12.5" + strings.Repeat("0", maxExactSignificantDigits) + "%",
			want:       big.NewRat(1, 8),
			wantErr:    false,
		},
		{
			// Too many significant digits to parse exactly at a bounded
			// cost: falls back to the float64 value instead of failing.
			name:       "many significant digits use the float64 value",
			percentStr: "1." + strings.Repeat("1", 200000) + "%",
			want:       new(big.Rat).Quo(new(big.Rat).SetFloat64(1.1111111111111112), big.NewRat(100, 1)),
			wantErr:    false,
		},
		{
			name:       "huge negative exponent uses the float64 value",
			percentStr: "5e-1000000%",
			want:       new(big.Rat),
			wantErr:    false,
		},
		{
			// One significant digit but an effective exponent past the
			// bound: the leading zeros must not reach big.Rat. The exact
			// value would be nonzero; the float64 value underflows to 0.
			name:       "long run of leading zeros uses the float64 value",
			percentStr: "0." + strings.Repeat("0", maxExactExponent+1) + "1%",
			want:       new(big.Rat),
			wantErr:    false,
		},
		{
			name:       "200k leading zeros use the float64 value",
			percentStr: "0." + strings.Repeat("0", 200000) + "1%",
			want:       new(big.Rat),
			wantErr:    false,
		},
		{
			name:       "leading zeros right at the exponent bound stay exact",
			percentStr: "0." + strings.Repeat("0", maxExactExponent-1) + "1%",
			want:       new(big.Rat).Quo(mustRat("1e-"+strconv.Itoa(maxExactExponent)), big.NewRat(100, 1)),
			wantErr:    false,
		},
		{
			// Trailing zeros are not significant: 0.2% stays exact instead
			// of taking the float64 value (slightly above 2/1000).
			name:       "trailing zeros past the digit bound stay exact",
			percentStr: "0.2" + strings.Repeat("0", 40) + "%",
			want:       big.NewRat(1, 500),
			wantErr:    false,
		},
		{
			name:       "integer trailing zeros offset by exponent stay exact",
			percentStr: "1" + strings.Repeat("0", 40) + "e-40%",
			want:       big.NewRat(1, 100),
			wantErr:    false,
		},
		{
			name:       "hex float keeps parsing through the float64 path",
			percentStr: "0x1p-2%",
			want:       big.NewRat(1, 400),
			wantErr:    false,
		},
		{
			name:       "just over 100 within float64 rounding clamps to 100",
			percentStr: "100.00000000000000001%",
			want:       big.NewRat(1, 1),
			wantErr:    false,
		},
		{
			name:       "tiny negative within float64 rounding clamps to 0",
			percentStr: "-1e-400%",
			want:       new(big.Rat),
			wantErr:    false,
		},
		{
			name:       "beyond float64 range rejected",
			percentStr: "1e400%",
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parsePercentage(tt.percentStr)
			if (err != nil) != tt.wantErr {
				t.Errorf("parsePercentage() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && got.Cmp(tt.want) != 0 {
				t.Errorf("parsePercentage() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The scaler is rebuilt on every reconcile and the error ends up in a Warning
// event, so it must not echo arbitrarily long input.
func TestParsePercentageErrorIsBounded(t *testing.T) {
	long := strings.Repeat("0", 200000)
	tests := []struct {
		name       string
		percentStr string
		wantIs     error
	}{
		{name: "out of 0-100 range", percentStr: "101." + long + "%"},
		{name: "syntax error", percentStr: "1." + long + "x%", wantIs: strconv.ErrSyntax},
		{name: "beyond float64 range", percentStr: "1" + long + "e400%", wantIs: strconv.ErrRange},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parsePercentage(tt.percentStr)
			if err == nil {
				t.Fatal("parsePercentage() expected an error")
			}
			if len(err.Error()) > 200 {
				t.Errorf("parsePercentage() error is %d bytes, want a bounded message", len(err.Error()))
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("parsePercentage() error = %v, want it to wrap %v", err, tt.wantIs)
			}
		})
	}
}

// With the float64 value of 0.2% the bound for desired=1000 at 50 replicas is
// 52.000000000000005 and rounds up to 53; the exact fraction gives 52, even
// when the stored value carries more trailing zeros than the digit bound or
// uses Go digit separators.
func TestCalculateTargetReplicasTrailingZerosExact(t *testing.T) {
	for _, maxSkew := range []string{"0.2" + strings.Repeat("0", 40) + "%", "0_0.2%"} {
		t.Run(maxSkew, func(t *testing.T) {
			testCalculateTargetReplicasExactPointTwoPercent(t, maxSkew)
		})
	}
}

func testCalculateTargetReplicasExactPointTwoPercent(t *testing.T, maxSkew string) {
	t.Helper()
	coordination := &workloadsv1alpha2.CoordinatedPolicyRule{
		Roles: []string{"prefill", "decode"},
		Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
			Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
				MaxSkew:     ptr.To(intstr.FromString(maxSkew)),
				Progression: workloadsv1alpha2.OrderScheduledProgression,
			},
		},
	}
	scaler, err := NewCoordinationScalerFromPolicy(coordination)
	if err != nil {
		t.Fatalf("Failed to create scaler: %v", err)
	}
	roleStates := map[string]RoleScalingState{}
	for _, roleName := range coordination.Roles {
		roleStates[roleName] = RoleScalingState{
			RoleName:        roleName,
			DesiredReplicas: 1000,
			CurrentReplicas: 50,
			ExpectedPods:    50,
			ScheduledPods:   50,
			ReadyReplicas:   50,
		}
	}
	got, err := scaler.CalculateTargetReplicas(roleStates)
	if err != nil {
		t.Fatalf("CalculateTargetReplicas() error = %v", err)
	}
	for _, roleName := range coordination.Roles {
		if got[roleName] != 52 {
			t.Errorf("CalculateTargetReplicas() role %s = %d, want 52", roleName, got[roleName])
		}
	}
}

func TestProgressionStrategy(t *testing.T) {
	tests := []struct {
		name        string
		maxSkew     string
		progression workloadsv1alpha2.ScalingProgression
		roleStates  map[string]RoleScalingState
		wantTargets map[string]int32
		wantErr     bool
	}{
		{
			name:    "default progression waits for missing batch status while allowing scale-down",
			maxSkew: "50%",
			roleStates: map[string]RoleScalingState{
				"prefill": {RoleName: "prefill", DesiredReplicas: 4, CurrentReplicas: 2, SchedulingUnknown: true},
				"decode":  {RoleName: "decode", DesiredReplicas: 4, CurrentReplicas: 2, ExpectedPods: 8, ScheduledPods: 8},
				"router":  {RoleName: "router", DesiredReplicas: 1, CurrentReplicas: 2, SchedulingUnknown: true},
			},
			wantTargets: map[string]int32{"prefill": 2, "decode": 2, "router": 1},
		},
		{
			name:        "OrderScheduled - wait for scheduling",
			maxSkew:     "5%",
			progression: workloadsv1alpha2.OrderScheduledProgression,
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 300,
					CurrentReplicas: 15,
					ExpectedPods:    15,
					ScheduledPods:   10, // Not all scheduled yet
					ReadyReplicas:   10,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 5,
					ExpectedPods:    5,
					ScheduledPods:   5, // All scheduled
					ReadyReplicas:   5,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 15, // Keep current (waiting for scheduling)
				"decode":  5,  // Keep current (waiting for prefill)
			},
			wantErr: false,
		},
		{
			name:        "OrderScheduled - all scheduled, proceed",
			maxSkew:     "5%",
			progression: workloadsv1alpha2.OrderScheduledProgression,
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 300,
					CurrentReplicas: 15,
					ExpectedPods:    15,
					ScheduledPods:   15, // All scheduled
					ReadyReplicas:   10, // Not all ready (but OK for OrderScheduled)
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 5,
					ExpectedPods:    5,
					ScheduledPods:   5,
					ReadyReplicas:   5,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 30, // Proceed to next batch: 300 * 10% = 30
				"decode":  10, // Proceed to next batch: 100 * 10% = 10
			},
			wantErr: false,
		},
		{
			name:        "OrderReady - wait for ready",
			maxSkew:     "5%",
			progression: workloadsv1alpha2.OrderReadyProgression,
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 300,
					CurrentReplicas: 15,
					ExpectedPods:    15,
					ScheduledPods:   15, // All scheduled
					ReadyReplicas:   10, // Not all ready yet
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 5,
					ExpectedPods:    5,
					ScheduledPods:   5,
					ReadyReplicas:   5,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 15, // Keep current (waiting for ready)
				"decode":  5,  // Keep current (waiting for prefill)
			},
			wantErr: false,
		},
		{
			name:        "OrderReady - all ready, proceed",
			maxSkew:     "5%",
			progression: workloadsv1alpha2.OrderReadyProgression,
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 300,
					CurrentReplicas: 15,
					ExpectedPods:    15,
					ScheduledPods:   15,
					ReadyReplicas:   15, // All ready
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 100,
					CurrentReplicas: 5,
					ExpectedPods:    5,
					ScheduledPods:   5,
					ReadyReplicas:   5,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 30, // Proceed to next batch
				"decode":  10, // Proceed to next batch
			},
			wantErr: false,
		},
		{
			name:        "OrderScheduled - waiting for scheduling does not hold scale-down",
			maxSkew:     "50%",
			progression: workloadsv1alpha2.OrderScheduledProgression,
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 4,
					CurrentReplicas: 8, // Scaling down
					ExpectedPods:    8,
					ScheduledPods:   8,
					ReadyReplicas:   8,
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 6,
					CurrentReplicas: 4,
					ExpectedPods:    4,
					ScheduledPods:   2, // Waiting for resources
					ReadyReplicas:   2,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 4, // Scale-down is not limited by coordinated scaling
				"decode":  4, // Keep current (waiting for scheduling)
			},
			wantErr: false,
		},
		{
			name:        "OrderReady - waiting for ready does not hold scale-down",
			maxSkew:     "50%",
			progression: workloadsv1alpha2.OrderReadyProgression,
			roleStates: map[string]RoleScalingState{
				"prefill": {
					RoleName:        "prefill",
					DesiredReplicas: 6,
					CurrentReplicas: 4,
					ExpectedPods:    4,
					ScheduledPods:   4,
					ReadyReplicas:   3, // Not all ready yet
				},
				"decode": {
					RoleName:        "decode",
					DesiredReplicas: 0,
					CurrentReplicas: 3, // Scaling down to zero
					ExpectedPods:    3,
					ScheduledPods:   3,
					ReadyReplicas:   3,
				},
				"router": {
					RoleName:        "router",
					DesiredReplicas: 2,
					CurrentReplicas: 2, // Already at desired
					ExpectedPods:    2,
					ScheduledPods:   2,
					ReadyReplicas:   2,
				},
			},
			wantTargets: map[string]int32{
				"prefill": 4, // Keep current (waiting for ready)
				"decode":  0, // Scale-down is not limited by coordinated scaling
				"router":  2, // Keep desired
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Build role names from roleStates
			roles := make([]string, 0, len(tt.roleStates))
			for roleName := range tt.roleStates {
				roles = append(roles, roleName)
			}

			coordination := &workloadsv1alpha2.CoordinatedPolicyRule{
				Roles: roles,
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
						MaxSkew:     ptr.To(intstr.FromString(tt.maxSkew)),
						Progression: tt.progression,
					},
				},
			}

			scaler, err := NewCoordinationScalerFromPolicy(coordination)
			if err != nil {
				t.Fatalf("Failed to create scaler: %v", err)
			}

			targets, err := scaler.CalculateTargetReplicas(tt.roleStates)
			if (err != nil) != tt.wantErr {
				t.Errorf("CalculateTargetReplicas() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if tt.wantErr {
				return
			}

			for roleName, wantTarget := range tt.wantTargets {
				gotTarget, exists := targets[roleName]
				if !exists {
					t.Errorf("CalculateTargetReplicas() missing role %s in result", roleName)
					continue
				}
				if gotTarget != wantTarget {
					t.Errorf("CalculateTargetReplicas() role %s = %d, want %d", roleName, gotTarget, wantTarget)
				}
			}
		})
	}
}

// TestCalculateTargetReplicasZeroMaxSkewConverges feeds each reconcile result
// back in as the next CurrentReplicas and asserts that a coordination with
// maxSkew "0%" keeps making progress until every role reaches its desired
// replicas. The stall shows up on the first reconcile in these states, which
// the single-step cases already cover; feeding each result back in also catches
// a future regression that advances once and then stops.
func TestCalculateTargetReplicasZeroMaxSkewConverges(t *testing.T) {
	tests := []struct {
		name      string
		roles     []string
		desired   map[string]int32
		current   map[string]int32
		wantFirst map[string]int32
	}{
		{
			name:      "both roles start at zero",
			roles:     []string{"prefill", "decode"},
			desired:   map[string]int32{"prefill": 10, "decode": 5},
			current:   map[string]int32{"prefill": 0, "decode": 0},
			wantFirst: map[string]int32{"prefill": 1, "decode": 1},
		},
		{
			name:      "uneven start lets decode catch up before prefill advances again",
			roles:     []string{"prefill", "decode"},
			desired:   map[string]int32{"prefill": 10, "decode": 5},
			current:   map[string]int32{"prefill": 4, "decode": 0},
			wantFirst: map[string]int32{"prefill": 4, "decode": 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			coordination := &workloadsv1alpha2.CoordinatedPolicyRule{
				Roles: tt.roles,
				Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{
					Scaling: &workloadsv1alpha2.ScalingCoordinationStrategy{
						MaxSkew:     ptr.To(intstr.FromString("0%")),
						Progression: workloadsv1alpha2.OrderScheduledProgression,
					},
				},
			}

			scaler, err := NewCoordinationScalerFromPolicy(coordination)
			if err != nil {
				t.Fatalf("Failed to create scaler: %v", err)
			}

			current := make(map[string]int32, len(tt.roles))
			for _, roleName := range tt.roles {
				current[roleName] = tt.current[roleName]
			}

			// Bound the walk so a stall fails the test instead of hanging it.
			// With the minimum-progress roles catching up one replica at a time,
			// a role advances at least one replica per cycle, so the total number
			// of desired replicas is a safe upper bound.
			maxReconciles := len(tt.roles)
			for _, desired := range tt.desired {
				maxReconciles += int(desired)
			}

			for i := 0; i < maxReconciles; i++ {
				// The progression gate is satisfied: every pod the current
				// replicas expect has been scheduled, so the scaler is free to
				// advance instead of waiting on the previous batch.
				roleStates := make(map[string]RoleScalingState, len(tt.roles))
				for _, roleName := range tt.roles {
					roleStates[roleName] = RoleScalingState{
						RoleName:        roleName,
						DesiredReplicas: tt.desired[roleName],
						CurrentReplicas: current[roleName],
						ExpectedPods:    int64(current[roleName]),
						ScheduledPods:   int64(current[roleName]),
						ReadyReplicas:   current[roleName],
					}
				}

				targets, err := scaler.CalculateTargetReplicas(roleStates)
				if err != nil {
					t.Fatalf("reconcile %d: CalculateTargetReplicas() error = %v", i, err)
				}

				if i == 0 {
					for roleName, want := range tt.wantFirst {
						if got := targets[roleName]; got != want {
							t.Errorf("first reconcile: role %s = %d, want %d", roleName, got, want)
						}
					}
				}

				advanced := false
				for _, roleName := range tt.roles {
					got := targets[roleName]
					if got < current[roleName] {
						t.Errorf("reconcile %d: role %s scaled back from %d to %d while scaling out", i, roleName, current[roleName], got)
					}
					if got > tt.desired[roleName] {
						t.Errorf("reconcile %d: role %s overshot desired replicas: got %d, want at most %d", i, roleName, got, tt.desired[roleName])
					}
					if got > current[roleName] {
						advanced = true
					}
					current[roleName] = got
				}

				allAtDesired := true
				for _, roleName := range tt.roles {
					if current[roleName] < tt.desired[roleName] {
						allAtDesired = false
						break
					}
				}
				if allAtDesired {
					return
				}
				if !advanced {
					t.Fatalf("stalled at %v after reconcile %d: maxSkew \"0%%\" must let the minimum-progress roles catch up one replica at a time", current, i)
				}
			}

			t.Fatalf("did not converge within %d reconciles: current %v, desired %v", maxReconciles, current, tt.desired)
		})
	}
}
