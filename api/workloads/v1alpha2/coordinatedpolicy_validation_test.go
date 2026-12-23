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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func gangPolicy(roles []string, minReplicas map[string]int32) *CoordinatedPolicy {
	return &CoordinatedPolicy{
		Spec: CoordinatedPolicySpec{
			Policies: []CoordinatedPolicyRule{
				{
					Name:  "gang",
					Roles: roles,
					Strategy: CoordinatedPolicyStrategy{
						Scheduling: &SchedulingCoordinationStrategy{
							Gang: &GangSchedulingStrategy{MinReplicas: minReplicas},
						},
					},
				},
			},
		},
	}
}

func TestValidateCoordinatedPolicyGang(t *testing.T) {
	tests := []struct {
		name                     string
		policy                   *CoordinatedPolicy
		perRoleMinimumsSupported bool
		errContains              string
	}{
		{
			name:                     "no scheduling strategy",
			policy:                   &CoordinatedPolicy{Spec: CoordinatedPolicySpec{Policies: []CoordinatedPolicyRule{{Roles: []string{"prefill"}}}}},
			perRoleMinimumsSupported: true,
		},
		{
			name:                     "basic gang without minReplicas is allowed on scheduler-plugins",
			policy:                   gangPolicy([]string{"prefill"}, nil),
			perRoleMinimumsSupported: false,
		},
		{
			name:                     "valid per-role minimums",
			policy:                   gangPolicy([]string{"prefill", "decode"}, map[string]int32{"prefill": 4, "decode": 1}),
			perRoleMinimumsSupported: true,
		},
		{
			name:                     "minReplicas rejected when the scheduler cannot honor them",
			policy:                   gangPolicy([]string{"prefill"}, map[string]int32{"prefill": 2}),
			perRoleMinimumsSupported: false,
			errContains:              "require --scheduler-name=volcano",
		},
		{
			name:                     "role outside the rule scope",
			policy:                   gangPolicy([]string{"prefill"}, map[string]int32{"decode": 1}),
			perRoleMinimumsSupported: true,
			errContains:              "is not listed in this rule's roles",
		},
		{
			name:                     "minReplicas below one",
			policy:                   gangPolicy([]string{"prefill"}, map[string]int32{"prefill": 0}),
			perRoleMinimumsSupported: true,
			errContains:              "must be at least 1",
		},
		{
			// Whether the role exists and whether it has enough replicas depends on the
			// RoleBasedGroup, so both are enforced when the PodGroup is built instead.
			name:                     "role existence and replica bounds are left to the reconciler",
			policy:                   gangPolicy([]string{"router", "decode"}, map[string]int32{"router": 1, "decode": 99}),
			perRoleMinimumsSupported: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCoordinatedPolicyGang(tt.policy, tt.perRoleMinimumsSupported)
			if tt.errContains == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.errContains)
		})
	}
}

func namedGangPolicy(minReplicas map[string]int32) *CoordinatedPolicy {
	policy := gangPolicy([]string{"prefill", "decode"}, minReplicas)
	policy.Name = "rbg"
	policy.Namespace = "default"
	return policy
}

func TestCoordinatedPolicyValidator(t *testing.T) {
	// The validator reads nothing: a policy that no RoleBasedGroup can satisfy yet is
	// admitted, and the reconciler reports it as GangConfigured=False.
	t.Run("replica bounds are not enforced at admission", func(t *testing.T) {
		v := &CoordinatedPolicyValidator{PerRoleGangMinimumsSupported: true}
		policy := namedGangPolicy(map[string]int32{"decode": 99})

		_, err := v.ValidateCreate(context.Background(), policy)
		assert.NoError(t, err)

		_, err = v.ValidateUpdate(context.Background(), policy, policy)
		assert.NoError(t, err)
	})

	t.Run("scheduler capability is enforced", func(t *testing.T) {
		v := &CoordinatedPolicyValidator{PerRoleGangMinimumsSupported: false}
		_, err := v.ValidateCreate(context.Background(), namedGangPolicy(map[string]int32{"decode": 1}))
		assert.ErrorContains(t, err, "require --scheduler-name=volcano")
	})
}

func skewString(s string) *intstr.IntOrString {
	v := intstr.FromString(s)
	return &v
}

func skewInt(i int32) *intstr.IntOrString {
	v := intstr.FromInt32(i)
	return &v
}

func scalingPolicy(maxSkew *intstr.IntOrString) *CoordinatedPolicy {
	return &CoordinatedPolicy{
		Spec: CoordinatedPolicySpec{
			Policies: []CoordinatedPolicyRule{
				{
					Name:  "scaling",
					Roles: []string{"prefill", "decode"},
					Strategy: CoordinatedPolicyStrategy{
						Scaling: &ScalingCoordinationStrategy{MaxSkew: maxSkew},
					},
				},
			},
		},
	}
}

func TestValidateCoordinatedPolicyScaling(t *testing.T) {
	tests := []struct {
		name        string
		policy      *CoordinatedPolicy
		errContains string
	}{
		{
			name:   "no scaling strategy",
			policy: &CoordinatedPolicy{Spec: CoordinatedPolicySpec{Policies: []CoordinatedPolicyRule{{Roles: []string{"prefill"}}}}},
		},
		{
			name:   "nil maxSkew keeps the default",
			policy: scalingPolicy(nil),
		},
		{
			name:   "percentage maxSkew",
			policy: scalingPolicy(skewString("10%")),
		},
		{
			name:   "zero percent is allowed and still scales",
			policy: scalingPolicy(skewString("0%")),
		},
		{
			name:   "hundred percent is allowed",
			policy: scalingPolicy(skewString("100%")),
		},
		{
			name:        "absolute maxSkew is rejected",
			policy:      scalingPolicy(skewInt(5)),
			errContains: "must be a percentage",
		},
		{
			name:        "string without a percent sign is rejected",
			policy:      scalingPolicy(skewString("5")),
			errContains: "must be a percentage",
		},
		{
			name:        "percentage above one hundred is rejected",
			policy:      scalingPolicy(skewString("150%")),
			errContains: `between "0%" and "100%"`,
		},
		{
			name:        "nan percentage is rejected",
			policy:      scalingPolicy(skewString("NaN%")),
			errContains: "must be a finite number",
		},
		{
			name:        "negative percentage is rejected",
			policy:      scalingPolicy(skewString("-10%")),
			errContains: `between "0%" and "100%"`,
		},
		{
			name:        "unparseable percentage is rejected",
			policy:      scalingPolicy(skewString("abc%")),
			errContains: "must be a percentage",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCoordinatedPolicyScaling(tt.policy)
			if tt.errContains == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.errContains)
			assert.ErrorContains(t, err, "spec.policies[name=scaling].strategy.scaling.maxSkew")
		})
	}
}

// ParseScalingPercentage also runs on every reconcile and its error ends up in
// a Warning event, so it must not echo arbitrarily long input.
func TestParseScalingPercentageErrorIsBounded(t *testing.T) {
	long := strings.Repeat("0", 200000)
	for _, s := range []string{
		long,
		"101." + long + "%",
		"1." + long + "x%",
		"1" + long + "e400%",
		"NaN" + long + "%",
	} {
		_, err := ParseScalingPercentage(s)
		if assert.Error(t, err) {
			assert.LessOrEqual(t, len(err.Error()), 160)
		}
	}
	_, err := ParseScalingPercentage("1." + long + "x%")
	assert.ErrorIs(t, err, strconv.ErrSyntax)
	assert.ErrorContains(t, err, "must be a percentage")
}

// Distinct long values that share the displayed prefix must still produce
// distinct messages, because the update ratchet keys violations by message text.
func TestParseScalingPercentageTruncatedValuesStayDistinct(t *testing.T) {
	zeros := strings.Repeat("0", 28)
	_, errA := ParseScalingPercentage("101." + zeros + "1%")
	_, errB := ParseScalingPercentage("101." + zeros + "2%")
	if assert.Error(t, errA) && assert.Error(t, errB) {
		assert.NotEqual(t, errA.Error(), errB.Error())
	}
}

// The display cut backs off to a rune boundary instead of splitting a multi-byte
// character into \xNN escapes.
func TestParseScalingPercentageTruncatesOnRuneBoundary(t *testing.T) {
	_, err := ParseScalingPercentage("1" + strings.Repeat("中", 20) + "%")
	if assert.Error(t, err) {
		assert.NotContains(t, err.Error(), `\x`)
		assert.Contains(t, err.Error(), `"1中中中中中中中中中中"...`)
	}
}

func TestCoordinatedPolicyValidatorRejectsAbsoluteScalingMaxSkew(t *testing.T) {
	v := &CoordinatedPolicyValidator{PerRoleGangMinimumsSupported: true}
	_, err := v.ValidateCreate(context.Background(), scalingPolicy(skewInt(5)))
	assert.ErrorContains(t, err, "must be a percentage")
}

func TestCoordinatedPolicyValidatorRatchetsStoredViolations(t *testing.T) {
	v := &CoordinatedPolicyValidator{PerRoleGangMinimumsSupported: true}

	// A policy written before this webhook validated scaling maxSkew: the CRD schema
	// is x-kubernetes-int-or-string and the earlier admission only checked gang
	// settings, so an absolute skew is already persisted.
	stored := scalingPolicy(skewInt(5))
	stored.Name = "rbg"
	stored.Namespace = "default"

	t.Run("label-only update of a stored violation is admitted", func(t *testing.T) {
		updated := stored.DeepCopy()
		updated.Labels = map[string]string{"team": "inference"}

		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		assert.NoError(t, err)
	})

	t.Run("repairing a stored violation is admitted", func(t *testing.T) {
		updated := stored.DeepCopy()
		updated.Spec.Policies[0].Strategy.Scaling.MaxSkew = skewString("10%")

		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		assert.NoError(t, err)
	})

	t.Run("a newly introduced violation is rejected", func(t *testing.T) {
		updated := stored.DeepCopy()
		updated.Spec.Policies[0].Strategy.Scaling.MaxSkew = skewString("150%")

		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		assert.ErrorContains(t, err, `between "0%" and "100%"`)
	})

	t.Run("a violation added on a new policy is rejected", func(t *testing.T) {
		updated := stored.DeepCopy()
		updated.Spec.Policies = append(updated.Spec.Policies, CoordinatedPolicyRule{
			Name:  "second",
			Roles: []string{"prefill"},
			Strategy: CoordinatedPolicyStrategy{
				Scaling: &ScalingCoordinationStrategy{MaxSkew: skewString("5")},
			},
		})

		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		assert.ErrorContains(t, err, "spec.policies[name=second].strategy.scaling.maxSkew")
	})

	t.Run("a stored violation repeated on a new policy is rejected", func(t *testing.T) {
		// The stored rule already carries the invalid value; adding a second rule
		// with the same value is still a newly introduced violation, so the key
		// has to include the field path and not only the message text.
		percentStored := scalingPolicy(skewString("150%"))
		percentStored.Name = "rbg"
		percentStored.Namespace = "default"

		updated := percentStored.DeepCopy()
		updated.Spec.Policies = append(updated.Spec.Policies, CoordinatedPolicyRule{
			Name:  "second",
			Roles: []string{"prefill"},
			Strategy: CoordinatedPolicyStrategy{
				Scaling: &ScalingCoordinationStrategy{MaxSkew: skewString("150%")},
			},
		})

		_, err := v.ValidateUpdate(context.Background(), percentStored, updated)
		assert.ErrorContains(t, err, "spec.policies[name=second].strategy.scaling.maxSkew")
	})

	t.Run("a different long violation with the same displayed prefix is rejected", func(t *testing.T) {
		// Rejected values are shown truncated; the message must still identify
		// the whole value, or the ratchet would treat the replacement as the
		// stored violation.
		zeros := strings.Repeat("0", 28)
		longStored := scalingPolicy(skewString("101." + zeros + "1%"))
		longStored.Name = "rbg"
		longStored.Namespace = "default"

		unchanged := longStored.DeepCopy()
		unchanged.Labels = map[string]string{"team": "inference"}
		_, err := v.ValidateUpdate(context.Background(), longStored, unchanged)
		assert.NoError(t, err)

		updated := longStored.DeepCopy()
		updated.Spec.Policies[0].Strategy.Scaling.MaxSkew = skewString("101." + zeros + "2%")
		_, err = v.ValidateUpdate(context.Background(), longStored, updated)
		assert.ErrorContains(t, err, `between "0%" and "100%"`)
	})

	t.Run("deleting a preceding rule keeps the stored violation updatable", func(t *testing.T) {
		// spec.policies is a list-map keyed by name, so an unchanged rule keeps its
		// key when an earlier rule disappears; an index-based key would move it.
		withLeading := scalingPolicy(skewInt(5))
		withLeading.Name = "rbg"
		withLeading.Namespace = "default"
		withLeading.Spec.Policies = append([]CoordinatedPolicyRule{{
			Name:  "leading",
			Roles: []string{"prefill"},
			Strategy: CoordinatedPolicyStrategy{
				Scaling: &ScalingCoordinationStrategy{MaxSkew: skewString("10%")},
			},
		}}, withLeading.Spec.Policies...)

		updated := withLeading.DeepCopy()
		updated.Spec.Policies = updated.Spec.Policies[1:]

		_, err := v.ValidateUpdate(context.Background(), withLeading, updated)
		assert.NoError(t, err)
	})

	t.Run("renaming a rule with a stored violation is rejected", func(t *testing.T) {
		// The name is part of the key, so a renamed rule is compared against a key
		// that was never stored. That is deliberate anti-evasion semantics, and this
		// case keeps a future keying change from turning it into a ratchet bypass.
		updated := stored.DeepCopy()
		updated.Spec.Policies[0].Name = "renamed"

		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		assert.ErrorContains(t, err, "spec.policies[name=renamed].strategy.scaling.maxSkew")
	})

	t.Run("create still rejects the same value", func(t *testing.T) {
		_, err := v.ValidateCreate(context.Background(), stored)
		assert.ErrorContains(t, err, "must be a percentage")
	})

	// The ratchet compares the whole old and new validation output, so it also
	// changes update semantics for gang violations, which used to block every update
	// once stored. These cases pin that behaviour.
	gangStored := gangPolicy([]string{"prefill", "decode"}, map[string]int32{"encoder": 2})
	gangStored.Name = "rbg"
	gangStored.Namespace = "default"

	t.Run("a stored gang violation stays updatable", func(t *testing.T) {
		updated := gangStored.DeepCopy()
		updated.Labels = map[string]string{"team": "inference"}

		_, err := v.ValidateUpdate(context.Background(), gangStored, updated)
		assert.NoError(t, err)
	})

	t.Run("a newly introduced gang violation is rejected", func(t *testing.T) {
		updated := gangStored.DeepCopy()
		updated.Spec.Policies = append(updated.Spec.Policies, CoordinatedPolicyRule{
			Name:  "gang-second",
			Roles: []string{"prefill"},
			Strategy: CoordinatedPolicyStrategy{
				Scheduling: &SchedulingCoordinationStrategy{
					Gang: &GangSchedulingStrategy{MinReplicas: map[string]int32{"prefill": 0}},
				},
			},
		})

		_, err := v.ValidateUpdate(context.Background(), gangStored, updated)
		assert.ErrorContains(t, err,
			"spec.policies[name=gang-second].strategy.scheduling.gang.minReplicas[prefill]: must be at least 1, got 0")
	})

	t.Run("adding an unrelated role keeps the stored violation updatable", func(t *testing.T) {
		// The gang message used to quote the rule's roles slice, so adding a role
		// changed the key of a violation that had not moved.
		updated := gangStored.DeepCopy()
		updated.Spec.Policies[0].Roles = []string{"prefill", "decode", "encoder-extra"}

		_, err := v.ValidateUpdate(context.Background(), gangStored, updated)
		assert.NoError(t, err)
	})

	t.Run("a new gang violation beside a stored scaling violation is reported alone", func(t *testing.T) {
		updated := stored.DeepCopy()
		updated.Spec.Policies = append(updated.Spec.Policies, CoordinatedPolicyRule{
			Name:  "gang-second",
			Roles: []string{"prefill"},
			Strategy: CoordinatedPolicyStrategy{
				Scheduling: &SchedulingCoordinationStrategy{
					Gang: &GangSchedulingStrategy{MinReplicas: map[string]int32{"decode": 2}},
				},
			},
		})

		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		assert.ErrorContains(t, err, "spec.policies[name=gang-second].strategy.scheduling.gang.minReplicas[decode]")
		assert.NotContains(t, err.Error(), "spec.policies[name=scaling]")
	})

	t.Run("a new violation is reported without the stored one beside it", func(t *testing.T) {
		// The scaling check returns a nested aggregate, so ratcheting its aggregate
		// entry would return every scaling violation in the policy, including the one
		// the stored rule is allowed to keep.
		updated := stored.DeepCopy()
		updated.Spec.Policies = append(updated.Spec.Policies, CoordinatedPolicyRule{
			Name:  "second",
			Roles: []string{"prefill"},
			Strategy: CoordinatedPolicyStrategy{
				Scaling: &ScalingCoordinationStrategy{MaxSkew: skewString("150%")},
			},
		})

		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		assert.ErrorContains(t, err, "spec.policies[name=second].strategy.scaling.maxSkew")
		assert.NotContains(t, err.Error(), "spec.policies[name=scaling]")
	})
}

func rollingUpdatePolicy(ruleName string, rollingUpdate RollingUpdateCoordinationStrategy) *CoordinatedPolicy {
	return &CoordinatedPolicy{
		Spec: CoordinatedPolicySpec{
			Policies: []CoordinatedPolicyRule{
				{
					Name:     ruleName,
					Roles:    []string{"prefill", "decode"},
					Strategy: CoordinatedPolicyStrategy{RollingUpdate: &rollingUpdate},
				},
			},
		},
	}
}

func TestCoordinatedPolicyValidatorRollingUpdate(t *testing.T) {
	v := &CoordinatedPolicyValidator{PerRoleGangMinimumsSupported: true}

	fields := map[string]func(*intstr.IntOrString) RollingUpdateCoordinationStrategy{
		"maxSkew": func(value *intstr.IntOrString) RollingUpdateCoordinationStrategy {
			return RollingUpdateCoordinationStrategy{MaxSkew: value}
		},
		"partition": func(value *intstr.IntOrString) RollingUpdateCoordinationStrategy {
			return RollingUpdateCoordinationStrategy{Partition: value}
		},
		"maxUnavailable": func(value *intstr.IntOrString) RollingUpdateCoordinationStrategy {
			return RollingUpdateCoordinationStrategy{MaxUnavailable: value}
		},
	}
	values := []struct {
		name        string
		value       *intstr.IntOrString
		errContains string
	}{
		{name: "unset"},
		{name: "zero", value: skewInt(0)},
		{name: "integer", value: skewInt(2)},
		{name: "zero percent", value: skewString("0%")},
		{name: "percentage", value: skewString("10%")},
		{name: "full percentage", value: skewString("100%")},
		{name: "negative integer", value: skewInt(-1), errContains: `must not be negative, got "-1"`},
		{name: "negative percentage", value: skewString("-1%"), errContains: `must not be negative, got "-1%"`},
		{name: "quoted integer", value: skewString("1"), errContains: `must be an integer such as 1 or a percentage such as "10%", got "1"`},
		{name: "word", value: skewString("ten"), errContains: `got "ten"`},
		{name: "empty string", value: skewString(""), errContains: `got ""`},
		{name: "padded percentage", value: skewString(" 10%"), errContains: `got " 10%"`},
		{name: "fractional percentage", value: skewString("2.5%"), errContains: `got "2.5%"`},
	}

	for field, build := range fields {
		for _, tt := range values {
			t.Run(field+"/"+tt.name, func(t *testing.T) {
				_, err := v.ValidateCreate(context.Background(), rollingUpdatePolicy("rollout", build(tt.value)))
				if tt.errContains == "" {
					assert.NoError(t, err)
					return
				}
				assert.ErrorContains(t, err, "spec.policies[name=rollout].strategy.rollingUpdate."+field+": ")
				assert.ErrorContains(t, err, tt.errContains)
			})
		}
	}
}

func TestCoordinatedPolicyValidatorRatchetsStoredRollingUpdateViolations(t *testing.T) {
	v := &CoordinatedPolicyValidator{PerRoleGangMinimumsSupported: true}

	// A policy written before the webhook validated rolling update values.
	stored := rollingUpdatePolicy("rollout", RollingUpdateCoordinationStrategy{MaxUnavailable: skewString("1")})

	t.Run("label-only update is admitted", func(t *testing.T) {
		updated := stored.DeepCopy()
		updated.Labels = map[string]string{"team": "inference"}
		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		assert.NoError(t, err)
	})

	t.Run("repair is admitted", func(t *testing.T) {
		updated := stored.DeepCopy()
		updated.Spec.Policies[0].Strategy.RollingUpdate.MaxUnavailable = skewInt(1)
		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		assert.NoError(t, err)
	})

	t.Run("the same value in another field is rejected on its own", func(t *testing.T) {
		updated := stored.DeepCopy()
		updated.Spec.Policies[0].Strategy.RollingUpdate.MaxSkew = skewString("1")
		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		require.ErrorContains(t, err, "rollingUpdate.maxSkew")
		assert.NotContains(t, err.Error(), "rollingUpdate.maxUnavailable")
	})

	t.Run("the same value in another rule is rejected", func(t *testing.T) {
		updated := stored.DeepCopy()
		second := updated.Spec.Policies[0].DeepCopy()
		second.Name = "second"
		updated.Spec.Policies = append(updated.Spec.Policies, *second)
		_, err := v.ValidateUpdate(context.Background(), stored, updated)
		require.ErrorContains(t, err, "spec.policies[name=second]")
		assert.NotContains(t, err.Error(), "spec.policies[name=rollout]")
	})
}
