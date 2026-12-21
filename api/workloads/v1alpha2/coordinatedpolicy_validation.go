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
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// ValidateCoordinatedPolicyGang validates every scheduling.gang strategy in the policy.
//
// Only self-contained rules are checked here. Whether a role exists and whether its
// replica count can satisfy the minimum depend on the RoleBasedGroup, and a policy is
// allowed to describe a workload that does not exist yet or that is temporarily too
// small; those rules are enforced when the PodGroup is built, and surface as a
// GangConfigured=False condition on the RoleBasedGroup.
//
// perRoleMinimumsSupported reports whether the configured scheduler can honor
// minReplicas at all. Only Volcano implements it, via the PodGroup subGroupPolicy
// field, so rejecting it here surfaces a wrong --scheduler-name immediately instead
// of at reconcile time. It does not cover every failure: a Volcano too old to have
// subGroupPolicy, or a role not backed by a RoleInstanceSet, is only detected when
// the PodGroup is built.
func ValidateCoordinatedPolicyGang(
	policy *CoordinatedPolicy,
	perRoleMinimumsSupported bool,
) error {
	var allErrs []error

	for i := range policy.Spec.Policies {
		rule := &policy.Spec.Policies[i]
		if rule.Strategy.Scheduling == nil || rule.Strategy.Scheduling.Gang == nil {
			continue
		}
		gang := rule.Strategy.Scheduling.Gang
		if len(gang.MinReplicas) == 0 {
			continue
		}

		path := fmt.Sprintf("spec.policies[name=%s].strategy.scheduling.gang.minReplicas", rule.Name)
		if !perRoleMinimumsSupported {
			allErrs = append(allErrs, fmt.Errorf(
				"%s: per-role gang minimums require --scheduler-name=volcano with Volcano >= 1.14; "+
					"omit minReplicas for basic whole-group gang scheduling", path))
			continue
		}

		scope := make(map[string]struct{}, len(rule.Roles))
		for _, roleName := range rule.Roles {
			scope[roleName] = struct{}{}
		}

		for _, roleName := range sortedKeys(gang.MinReplicas) {
			minReplicas := gang.MinReplicas[roleName]
			if _, inScope := scope[roleName]; !inScope {
				allErrs = append(allErrs, fmt.Errorf(
					"%s[%s]: role is not listed in this rule's roles, so the minimum would be silently ignored",
					path, roleName))
				continue
			}
			if minReplicas < 1 {
				allErrs = append(allErrs, fmt.Errorf(
					"%s[%s]: must be at least 1, got %d", path, roleName, minReplicas))
			}
		}
	}

	return utilerrors.NewAggregate(allErrs)
}

// sortedKeys returns the map keys in a stable order so that admission errors for
// a multi-role minReplicas map do not shuffle between requests.
func sortedKeys(m map[string]int32) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ValidateCoordinatedPolicyScaling validates every scaling strategy in the policy.
//
// Scaling maxSkew is a skew between the scaling progress of the roles in a rule,
// and the scaler resolves it as a percentage:
// coordinationscaling.NewCoordinationScalerFromPolicy accepts a number followed by
// "%" that strconv.ParseFloat can read, between 0% and 100%, and rejects everything
// else. The accepted grammar is ParseFloat's, so it includes hexadecimal
// floating-point literals such as "0x1p-1%", not only decimal numbers. The field is
// an IntOrString, so an absolute value such as 5 passes schema validation and then
// fails every reconcile with "failed to create coordination scaler", which leaves
// the roles uncoordinated with no admission-time signal. Rejecting it here turns
// that into one clear error at the point the policy is written.
//
// The percentage grammar itself lives in ParseScalingPercentage, which the
// coordination scaler also calls at reconcile time, so admission and the scaler
// accept exactly the same strings.
func ValidateCoordinatedPolicyScaling(policy *CoordinatedPolicy) error {
	var allErrs []error

	for i := range policy.Spec.Policies {
		rule := &policy.Spec.Policies[i]
		if rule.Strategy.Scaling == nil || rule.Strategy.Scaling.MaxSkew == nil {
			continue
		}

		path := fmt.Sprintf("spec.policies[name=%s].strategy.scaling.maxSkew", rule.Name)
		if err := validateScalingPercentage(rule.Strategy.Scaling.MaxSkew); err != nil {
			allErrs = append(allErrs, fmt.Errorf("%s: %s", path, err))
		}
	}

	return utilerrors.NewAggregate(allErrs)
}

// ValidateCoordinatedPolicyRollingUpdate validates every rolling update strategy in the policy.
//
// A rolling update value is a replica count or a percentage. The reconciler canonicalises both
// again at reconcile time as a fail-safe: a value it cannot read holds the rule and emits a
// Warning. The repo convention is to reject the value where it is written and keep the
// controller as the backstop, so a policy carrying maxSkew: "abc" or -5 fails admission instead
// of surfacing later as a held rule.
//
// The grammar is the reconciler's canonicalCountOrPercent exactly, including its refusal of
// whitespace padding. The child parses the raw string it is rendered with and does not trim, so
// a lenient check here would admit " 5" and still leave the child at a budget of zero.
func ValidateCoordinatedPolicyRollingUpdate(policy *CoordinatedPolicy) error {
	var allErrs []error

	for i := range policy.Spec.Policies {
		rule := &policy.Spec.Policies[i]
		rolling := rule.Strategy.RollingUpdate
		if rolling == nil {
			continue
		}

		for _, field := range []struct {
			name  string
			value *intstr.IntOrString
		}{
			{name: "maxSkew", value: rolling.MaxSkew},
			{name: "maxUnavailable", value: rolling.MaxUnavailable},
		} {
			if field.value == nil {
				continue
			}
			path := fmt.Sprintf("spec.policies[name=%s].strategy.rollingUpdate.%s", rule.Name, field.name)
			if err := validateCountOrPercent(*field.value); err != nil {
				allErrs = append(allErrs, fmt.Errorf("%s: %s", path, err))
			}
		}
		if rolling.MaxSkew != nil {
			// A band narrower than one replica can never advance: every round would find the
			// slowest role unable to move inside the bound, and the rule would be held for as long
			// as the value stands. Reject it here rather than surface it as a held rule later.
			if err := validatePositiveMaxSkew(*rolling.MaxSkew); err != nil {
				path := fmt.Sprintf("spec.policies[name=%s].strategy.rollingUpdate.maxSkew", rule.Name)
				// The path is part of the message rather than a wrapped prefix: the update ratchet
				// compares violations by their leaf text, and a wrapped error would be unwrapped to
				// the bare cause, letting the same violation be introduced on another rule.
				allErrs = append(allErrs, fmt.Errorf("%s: %s", path, err))
			}
		}
		if rolling.Partition != nil {
			path := fmt.Sprintf("spec.policies[name=%s].strategy.rollingUpdate.partition", rule.Name)
			if err := validateRollingUpdatePartition(rolling.Partition); err != nil {
				allErrs = append(allErrs, fmt.Errorf("%s: %s", path, err))
			}
		}
	}

	return utilerrors.NewAggregate(allErrs)
}

// validatePositiveMaxSkew rejects a maxSkew that cannot bound a band of at least one replica. A
// count below 1 and a percentage that resolves to zero both produce a zero-width band, which the
// controller can only hold: the slowest role never has room to advance, so every round fails with
// "maxSkew cannot be satisfied" and the rule stays held for as long as the value stands. A
// negative value is left to the grammar check, which already rejects it, so a single field
// produces a single message.
func validatePositiveMaxSkew(maxSkew intstr.IntOrString) error {
	value := maxSkew.IntVal
	if maxSkew.Type == intstr.String {
		parsed, err := strconv.Atoi(strings.TrimSuffix(maxSkew.StrVal, "%"))
		if err != nil {
			// The grammar check already reported this value; a second message would only repeat it.
			return nil
		}
		value = int32(parsed)
	}
	if value < 0 {
		// The grammar check already reported a negative value; the range check owns only the
		// values it can add something to, so one bad field yields one message.
		return nil
	}
	if value < 1 {
		return fmt.Errorf("%q must be at least 1: a narrower band cannot let any role advance", maxSkew.String())
	}
	return nil
}

// validateRollingUpdatePartition follows CalculatePartitionReplicas' input grammar
// but checks the sign before its scaling and clamp. That parser accepts integer
// fields and percent strings, not quoted counts.
func validateRollingUpdatePartition(partition *intstr.IntOrString) error {
	if _, err := intstr.GetScaledValueFromIntOrPercent(partition, 0, true); err != nil {
		// The parser's message does not carry the value, so two different malformed partitions
		// produced the same leaf text and the ratchet could not tell them apart.
		return fmt.Errorf("%s is not a valid partition: %s", quoteBounded(partition.String()), err)
	}
	value := int(partition.IntVal)
	if partition.Type == intstr.String {
		// The shared parser has already confirmed the suffix and the integer.
		value, _ = strconv.Atoi(strings.TrimSuffix(partition.StrVal, "%"))
	}
	if value < 0 {
		return fmt.Errorf("%q must not be negative", partition.String())
	}
	return nil
}

// validateCountOrPercent rejects any rolling update value the reconciler would treat as
// unreadable, in the same grammar and with the same messages.
func validateCountOrPercent(value intstr.IntOrString) error {
	if value.Type != intstr.String {
		if value.IntVal < 0 {
			return fmt.Errorf("%q must not be negative", value.String())
		}
		return nil
	}

	raw := value.StrVal
	if parsed, err := strconv.ParseInt(raw, 10, 32); err == nil {
		if parsed < 0 {
			return fmt.Errorf("%q must not be negative", raw)
		}
		return nil
	}
	if strings.HasSuffix(raw, "%") {
		percent, err := strconv.ParseInt(strings.TrimSuffix(raw, "%"), 10, 32)
		if err != nil {
			return fmt.Errorf("%q is not a percentage", raw)
		}
		if percent < 0 {
			return fmt.Errorf("%q must not be negative", raw)
		}
		return nil
	}
	return fmt.Errorf("%q is neither a replica count nor a percentage", raw)
}

// validateScalingPercentage rejects any maxSkew the scaling scaler would refuse at
// reconcile time.
func validateScalingPercentage(maxSkew *intstr.IntOrString) error {
	if maxSkew.Type != intstr.String {
		return fmt.Errorf("must be a percentage such as \"10%%\", got %s: an absolute skew is not supported for scaling progress",
			maxSkew.String())
	}

	_, err := ParseScalingPercentage(maxSkew.StrVal)
	return err
}

// ParseScalingPercentage parses the percentage form of a scaling maxSkew: a number
// followed by "%", between 0% and 100%, returned as a fraction between 0 and 1.
// Everything else is rejected, including an absolute number, a missing percent
// sign, and non-finite values such as "NaN%" and "Inf%".
//
// The number is whatever strconv.ParseFloat accepts, which is a Go floating-point
// literal: hexadecimal forms such as "0x1p-1%" (0.5%) and underscore separators are
// admitted too. The check is on the parsed value, so the grammar is wider than a
// decimal number and is stated as such rather than as a narrower claim.
//
// It lives here rather than next to the scaler because
// pkg/coordination/coordinationscaling imports this package, so the scaler cannot be
// imported back. The scaler calls it at reconcile time, which keeps admission and
// the scaler on one grammar instead of two copies that drift apart.
func ParseScalingPercentage(percentStr string) (float64, error) {
	value := strings.TrimSpace(percentStr)
	if !strings.HasSuffix(value, "%") {
		return 0, fmt.Errorf("must be a percentage such as \"10%%\", got %s", quoteBounded(percentStr))
	}

	number, err := strconv.ParseFloat(strings.TrimSuffix(value, "%"), 64)
	if err != nil {
		// A *strconv.NumError quotes the whole input; wrap only its
		// ErrSyntax/ErrRange cause so the message stays bounded.
		var numErr *strconv.NumError
		if errors.As(err, &numErr) {
			err = numErr.Err
		}
		return 0, fmt.Errorf("must be a percentage such as \"10%%\", got %s: %w", quoteBounded(percentStr), err)
	}
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, fmt.Errorf("must be a finite number, got %s", quoteBounded(percentStr))
	}
	if number < 0 || number > 100 {
		return 0, fmt.Errorf("must be between \"0%%\" and \"100%%\", got %s", quoteBounded(percentStr))
	}

	return number / 100.0, nil
}

// maxQuotedPercentageBytes caps how much of a rejected maxSkew is echoed back.
// The scaler calls ParseScalingPercentage on every reconcile and its error ends
// up in a Warning event, so the message must not grow with the input.
const maxQuotedPercentageBytes = 32

// quoteBounded quotes s, truncated to at most maxQuotedPercentageBytes when it is
// longer. The cut backs off to a rune boundary so a multi-byte character is not
// rendered as dangling \xNN escapes.
//
// A truncated value also carries a short digest of the whole value. The
// CoordinatedPolicy update ratchet keys stored violations by message text, so two
// different invalid values that share the same prefix must still produce
// different messages; otherwise one could replace the other as if it were the
// already stored violation.
func quoteBounded(s string) string {
	if len(s) <= maxQuotedPercentageBytes {
		return strconv.Quote(s)
	}
	cut := maxQuotedPercentageBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%s... (sha256:%x)", strconv.Quote(s[:cut]), sum[:8])
}
