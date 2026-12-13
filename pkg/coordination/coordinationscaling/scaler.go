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
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"

	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
)

// CoordinationScaler calculates the target replicas for each role based on coordination scaling strategy.
type CoordinationScaler struct {
	// maxSkew is kept as an exact fraction: progress bounds such as
	// 5/100 + 1% must land on whole replicas without float rounding. The one
	// exception is a value too long to convert exactly at a bounded cost (see
	// exactDecimal); it keeps the float64 value the parser always used.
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
		targetReplicas := int32(min(ceilReplicas(maxAllowedProgress, rp.desiredReplicas), int64(rp.desiredReplicas)))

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

// maxExactSignificantDigits and maxExactExponent bound the decimal values
// parsePercentage converts exactly. MaxSkew is user-controlled and the scaler
// is rebuilt on every reconcile, so big.Rat must not do work proportional to an
// arbitrary digit count or exponent. Both bounds apply to the value, not the
// text: leading and trailing zeros do not count as digits, and the exponent is
// the effective one after the decimal point shift (so "0.001" is 1e-3).
// Values beyond these bounds still parse; they use their float64 value, as the
// parser did before it became exact.
const (
	maxExactSignificantDigits = 32
	maxExactExponent          = 400
)

// parsePercentage parses a percentage string (e.g., "5%") to an exact fraction (e.g., 1/20).
//
// strconv.ParseFloat still decides which strings parse and the 0-100 range,
// as it did before the parser became exact, so values main accepted keep
// parsing. The one deliberate exception is "NaN%": main accepted it because
// NaN fails both range comparisons, and the scaler then converted
// ceil(NaN * desired) to int32, which is platform dependent in Go. A NaN skew
// never had a defined meaning, so it is now an error instead.
func parsePercentage(percentStr string) (*big.Rat, error) {
	percentStr = strings.TrimSpace(percentStr)
	if !strings.HasSuffix(percentStr, "%") {
		return nil, fmt.Errorf("percentage string must end with '%%'")
	}

	numStr := strings.TrimSuffix(percentStr, "%")
	// ParseFloat stays the compatibility gate: it accepts what main accepted
	// (including hex floats, which exactDecimal leaves to the float64 path,
	// and Go-style digit separators such as "0_0.2") and rejects forms
	// big.Rat.SetString alone would take, such as "50/100". Inf and NaN pass
	// ParseFloat but are rejected by the range check below.
	f, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		// A *strconv.NumError quotes the whole input; wrap only its
		// ErrSyntax/ErrRange cause so the error stays short.
		var numErr *strconv.NumError
		if errors.As(err, &numErr) {
			err = numErr.Err
		}
		return nil, fmt.Errorf("failed to parse percentage number: %w", err)
	}
	if math.IsNaN(f) || f < 0 || f > 100 {
		// Format the parsed value, not numStr, so the error (and the event
		// it ends up in) stays short for arbitrarily long input.
		return nil, fmt.Errorf("percentage must be between 0 and 100, got %g", f)
	}

	// Parse the decimal text exactly when that is cheap; 0.01 has no exact
	// float64 form.
	// ParseFloat has already validated where any '_' separators sit, so
	// dropping them leaves the same number in plain decimal form.
	num := exactDecimal(strings.ReplaceAll(numStr, "_", ""))
	if num == nil {
		num = new(big.Rat).SetFloat64(f)
	}
	// A value within float64 rounding of a bound, such as
	// "100.00000000000000001", passed the range check as the bound itself.
	hundred := big.NewRat(100, 1)
	if num.Sign() < 0 {
		num.SetInt64(0)
	} else if num.Cmp(hundred) > 0 {
		num.Set(hundred)
	}

	return num.Quo(num, hundred), nil
}

// exactDecimal parses s exactly when it is a plain decimal (optional sign,
// digits with an optional '.', optional e/E exponent) whose value has at most
// maxExactSignificantDigits significant digits and an effective exponent
// within maxExactExponent. It returns nil for any other input. The value is
// built from the significant digits alone, so the big.Rat work is bounded no
// matter how many leading or trailing zeros s carries.
func exactDecimal(s string) *big.Rat {
	mantissa := s
	exp := 0
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		e, err := strconv.Atoi(s[i+1:])
		// The decimal point shift below is at most len(s), so an explicit
		// exponent beyond this can never land within maxExactExponent.
		if err != nil || e > maxExactExponent+len(s) || e < -maxExactExponent-len(s) {
			return nil
		}
		exp = e
		mantissa = s[:i]
	}
	neg := false
	if mantissa != "" && (mantissa[0] == '+' || mantissa[0] == '-') {
		neg = mantissa[0] == '-'
		mantissa = mantissa[1:]
	}
	intPart, fracPart, _ := strings.Cut(mantissa, ".")
	digits := intPart + fracPart
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return nil
	}
	// value = digits * 10^(exp - len(fracPart))
	exp -= len(fracPart)
	sig := strings.TrimLeft(digits, "0")
	if sig == "" {
		return new(big.Rat)
	}
	trimmed := strings.TrimRight(sig, "0")
	exp += len(sig) - len(trimmed)
	sig = trimmed
	if len(sig) > maxExactSignificantDigits || exp > maxExactExponent || exp < -maxExactExponent {
		return nil
	}

	n, ok := new(big.Int).SetString(sig, 10)
	if !ok {
		return nil
	}
	if neg {
		n.Neg(n)
	}
	absExp := exp
	if absExp < 0 {
		absExp = -absExp
	}
	pow := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(absExp)), nil)
	if exp >= 0 {
		return new(big.Rat).SetInt(n.Mul(n, pow))
	}
	return new(big.Rat).SetFrac(n, pow)
}
