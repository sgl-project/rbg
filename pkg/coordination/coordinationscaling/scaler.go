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
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// CoordinationScaler calculates the target replicas for each role based on coordination scaling strategy.
type CoordinationScaler struct {
	// maxSkew is kept as an exact fraction: progress bounds such as
	// 5/100 + 1% must land on whole replicas without float rounding.
	maxSkew    *big.Rat
	policyRule *workloadsv1alpha2.CoordinatedPolicyRule
}

// RoleScalingState represents the current scaling state of a role.
type RoleScalingState struct {
	RoleName        string
	DesiredReplicas int32
	CurrentReplicas int32
	ScheduledPods   int64 // Non-terminating Pods with nodeName set.
	ExpectedPods    int64 // Pods expected from current replicas.
	ReadyReplicas   int32 // Number of replicas that are ready
}

// NewCoordinationScalerFromPolicy creates a new CoordinationScaler instance from v1alpha2 CoordinatedPolicyRule.
func NewCoordinationScalerFromPolicy(policyRule *workloadsv1alpha2.CoordinatedPolicyRule) (*CoordinationScaler, error) {
	if policyRule == nil || policyRule.Strategy.Scaling == nil {
		return nil, fmt.Errorf("invalid policy configuration: scaling strategy is nil")
	}

	// Use default maxSkew of 100% if not specified (no coordination limit)
	maxSkewStr := "100%"
	if policyRule.Strategy.Scaling.MaxSkew != nil {
		maxSkewStr = policyRule.Strategy.Scaling.MaxSkew.String()
	}

	maxSkew, err := parsePercentage(maxSkewStr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse maxSkew: %w", err)
	}

	return &CoordinationScaler{
		policyRule: policyRule,
		maxSkew:    maxSkew,
	}, nil
}

// CalculateTargetReplicas calculates the target replicas for each role in the coordination.
// It ensures that the deployment progress difference between roles does not exceed maxSkew.
// It also checks the progression strategy to decide if we should proceed to next batch.
func (s *CoordinationScaler) CalculateTargetReplicas(roleStates map[string]RoleScalingState) (map[string]int32, error) {
	if len(roleStates) == 0 {
		return nil, fmt.Errorf("no role states provided")
	}

	// Validate that all roles in coordination are present in roleStates
	roles := s.GetCoordinationRoles()
	for _, roleName := range roles {
		if _, exists := roleStates[roleName]; !exists {
			return nil, fmt.Errorf("role %s not found in roleStates", roleName)
		}
	}

	// Get progression strategy (default to OrderScheduled)
	progression := s.getProgressionType()

	// Check if current batch satisfies progression requirement
	if !s.canProceedToNextBatch(roleStates, progression) {
		// Cannot proceed to next batch yet: hold roles that are still scaling
		// out at their current replicas. Scale-down is not limited by
		// coordinated scaling, so roles at or above their desired replicas
		// still move to desired. Holding them would keep surplus replicas
		// (and the resources they occupy) while the other roles wait, which
		// can keep the pending Pods from ever being scheduled.
		result := make(map[string]int32)
		for _, roleName := range roles {
			state := roleStates[roleName]
			if state.CurrentReplicas >= state.DesiredReplicas {
				result[roleName] = state.DesiredReplicas
			} else {
				result[roleName] = state.CurrentReplicas
			}
		}
		return result, nil
	}

	// Calculate current progress for each role
	roleProgresses := make([]roleProgress, 0, len(roles))
	for _, roleName := range roles {
		state := roleStates[roleName]

		// Calculate progress, handling zero desired replicas (scale down to zero)
		var progress *big.Rat
		if state.DesiredReplicas == 0 {
			// When scaling down to zero, progress is 1.0 if already at zero,
			// otherwise 0.0 indicating scale-down has not completed
			if state.CurrentReplicas == 0 {
				progress = big.NewRat(1, 1)
			} else {
				progress = new(big.Rat)
			}
		} else {
			progress = big.NewRat(int64(state.CurrentReplicas), int64(state.DesiredReplicas))
		}

		roleProgresses = append(roleProgresses, roleProgress{
			roleName:        roleName,
			desiredReplicas: state.DesiredReplicas,
			currentReplicas: state.CurrentReplicas,
			progress:        progress,
		})
	}

	// Sort by progress (ascending) to find the role with minimum progress
	sort.Slice(roleProgresses, func(i, j int) bool {
		return roleProgresses[i].progress.Cmp(roleProgresses[j].progress) < 0
	})

	// Find minimum progress among roles that haven't reached desired replicas
	// Roles that are already at desired replicas should not limit other roles
	minProgress := roleProgresses[0].progress
	for _, rp := range roleProgresses {
		if rp.currentReplicas < rp.desiredReplicas {
			minProgress = rp.progress
			break
		}
	}

	maxAllowedProgress := new(big.Rat).Add(minProgress, s.maxSkew)

	// Calculate target replicas for each role
	result := make(map[string]int32)
	progressed := false
	for _, rp := range roleProgresses {
		// If already at desired replicas, keep it
		if rp.currentReplicas >= rp.desiredReplicas {
			result[rp.roleName] = rp.desiredReplicas
			continue
		}

		// If already at or beyond max allowed progress, keep current
		if rp.progress.Cmp(maxAllowedProgress) >= 0 {
			result[rp.roleName] = rp.currentReplicas
			continue
		}

		// Target ceil(maxAllowedProgress * desired), capped at desired replicas
		targetReplicas := rp.desiredReplicas
		if ceil := ceilReplicas(maxAllowedProgress, rp.desiredReplicas); ceil < int64(targetReplicas) {
			targetReplicas = int32(ceil)
		}

		// Ensure we make progress (at least current + 1, unless already at desired)
		if targetReplicas <= rp.currentReplicas && rp.currentReplicas < rp.desiredReplicas {
			targetReplicas = rp.currentReplicas + 1
		}

		result[rp.roleName] = targetReplicas
		if targetReplicas > rp.currentReplicas {
			progressed = true
		}
	}

	// Guard liveness. A maxSkew of 0 allows no skew at all, so every role sits
	// at or beyond maxAllowedProgress and the loop above holds all of them at
	// their current replicas: the coordination would never make progress again.
	// When nothing advanced in this cycle, advance the roles at the minimum
	// progress by one replica so the laggards catch up one replica at a time
	// instead of the coordination stalling. This step does not try to hold the
	// progress ratios equal, so they can diverge transiently between roles with
	// different desired counts.
	if !progressed {
		for _, rp := range roleProgresses {
			if rp.currentReplicas >= rp.desiredReplicas || rp.progress.Cmp(minProgress) > 0 {
				continue
			}
			result[rp.roleName] = rp.currentReplicas + 1
		}
	}

	return result, nil
}

// GetCoordinationRoles returns the list of roles in this coordination.
func (s *CoordinationScaler) GetCoordinationRoles() []string {
	if s.policyRule != nil {
		return s.policyRule.Roles
	}
	return nil
}

// getProgressionType returns the progression type from policy rule.
func (s *CoordinationScaler) getProgressionType() workloadsv1alpha2.ScalingProgression {
	if s.policyRule != nil && s.policyRule.Strategy.Scaling != nil {
		return s.policyRule.Strategy.Scaling.Progression
	}
	return workloadsv1alpha2.OrderScheduledProgression
}

// canProceedToNextBatch checks if we can proceed to the next batch based on progression strategy.
// It verifies that all roles in the coordination meet the progression requirement.
func (s *CoordinationScaler) canProceedToNextBatch(
	roleStates map[string]RoleScalingState,
	progression workloadsv1alpha2.ScalingProgression,
) bool {
	// Get roles list
	roles := s.GetCoordinationRoles()

	// If all roles are at desired replicas, we're done
	allAtDesired := true
	for _, roleName := range roles {
		state := roleStates[roleName]
		if state.CurrentReplicas < state.DesiredReplicas {
			allAtDesired = false
			break
		}
	}
	if allAtDesired {
		return true
	}

	// Check if current batch meets progression requirement
	for _, roleName := range roles {
		state := roleStates[roleName]

		// Skip if this role is already at desired replicas
		if state.CurrentReplicas >= state.DesiredReplicas {
			continue
		}

		// Skip if this role has no pods yet (initial state)
		if state.CurrentReplicas == 0 {
			continue
		}

		// Check based on progression type
		switch progression {
		case workloadsv1alpha2.OrderScheduledProgression:
			// Wait for the expected Pod count
			if state.ScheduledPods < state.ExpectedPods {
				return false
			}
		case workloadsv1alpha2.OrderReadyProgression:
			// All current replicas must be ready
			if state.ReadyReplicas < state.CurrentReplicas {
				return false
			}
		}
	}

	return true
}

// roleProgress is an internal struct to track role progress.
type roleProgress struct {
	roleName        string
	desiredReplicas int32
	currentReplicas int32
	progress        *big.Rat
}

// ceilReplicas returns ceil(progress * desired) computed exactly.
func ceilReplicas(progress *big.Rat, desired int32) int64 {
	scaled := new(big.Rat).Mul(progress, big.NewRat(int64(desired), 1))
	q, r := new(big.Int).QuoRem(scaled.Num(), scaled.Denom(), new(big.Int))
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	return q.Int64()
}

// maxPercentageNumberLen bounds the number part of a percentage string; a few
// dozen characters is far more precision than a percentage needs.
const maxPercentageNumberLen = 32

// parsePercentage parses a percentage string (e.g., "5%") to an exact fraction (e.g., 1/20).
func parsePercentage(percentStr string) (*big.Rat, error) {
	percentStr = strings.TrimSpace(percentStr)
	if !strings.HasSuffix(percentStr, "%") {
		return nil, fmt.Errorf("percentage string must end with '%%'")
	}

	numStr := strings.TrimSuffix(percentStr, "%")
	// MaxSkew is user-controlled and the scaler is rebuilt on every reconcile;
	// bound the length before big.Rat does work proportional to the digits.
	if len(numStr) > maxPercentageNumberLen {
		return nil, fmt.Errorf("percentage number is longer than %d characters", maxPercentageNumberLen)
	}
	// Keep the ParseFloat gate: it limits the grammar to decimal numbers.
	// big.Rat.SetString alone would also accept fractions such as "50/100".
	if _, err := strconv.ParseFloat(numStr, 64); err != nil {
		return nil, fmt.Errorf("failed to parse percentage number: %w", err)
	}
	// Parse the decimal text exactly; 0.01 has no exact float64 form.
	num, ok := new(big.Rat).SetString(numStr)
	if !ok {
		return nil, fmt.Errorf("failed to parse percentage number %q", numStr)
	}

	if num.Sign() < 0 || num.Cmp(big.NewRat(100, 1)) > 0 {
		return nil, fmt.Errorf("percentage must be between 0 and 100, got %s", numStr)
	}

	return num.Quo(num, big.NewRat(100, 1)), nil
}
