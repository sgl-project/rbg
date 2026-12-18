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

package workloads

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	workloadsv1alpha2 "sigs.k8s.io/rbgs/api/workloads/v1alpha2"
	"sigs.k8s.io/rbgs/pkg/utils"
)

// rollingUpdateGrammarCorpus is the set of edge cases both parsers have to read the same way:
// plain and quoted counts, whitespace padding, signs, percentages, the Go hex-float form the
// percentage grammar accepts, empty and malformed strings, and the int32 boundaries.
func rollingUpdateGrammarCorpus() []intstr.IntOrString {
	return []intstr.IntOrString{
		intstr.FromInt32(0), intstr.FromInt32(5), intstr.FromInt32(-1),
		intstr.FromString("0"), intstr.FromString("5"), intstr.FromString(" 5"),
		intstr.FromString("5 "), intstr.FromString("-1"), intstr.FromString("+5"),
		intstr.FromString("10%"), intstr.FromString("0%"), intstr.FromString("100%"),
		intstr.FromString("150%"), intstr.FromString("-10%"), intstr.FromString("1.5%"),
		intstr.FromString("0x1p-2%"), intstr.FromString(""), intstr.FromString("%"),
		intstr.FromString("abc"), intstr.FromString("2147483647"),
		intstr.FromString("2147483648"), intstr.FromString("1%%"),
	}
}

// rollingPolicyWith builds a one-rule policy carrying the value in the named rolling-update
// field, which is what the admission validator reads.
func rollingPolicyWith(field string, value intstr.IntOrString) *workloadsv1alpha2.CoordinatedPolicy {
	rolling := &workloadsv1alpha2.RollingUpdateCoordinationStrategy{}
	switch field {
	case "maxSkew":
		rolling.MaxSkew = &value
	case "maxUnavailable":
		rolling.MaxUnavailable = &value
	case "partition":
		rolling.Partition = &value
	}
	return &workloadsv1alpha2.CoordinatedPolicy{Spec: workloadsv1alpha2.CoordinatedPolicySpec{
		Policies: []workloadsv1alpha2.CoordinatedPolicyRule{{
			Name: "grammar", Roles: []string{"a", "b"},
			Strategy: workloadsv1alpha2.CoordinatedPolicyStrategy{RollingUpdate: rolling},
		}},
	}}
}

// isNegativeValue reports whether the value is written with a sign. The partition validator
// checks the sign before the parser's clamp, so negatives are the one documented difference.
func isNegativeValue(value intstr.IntOrString) bool {
	if value.Type == intstr.Int {
		return value.IntVal < 0
	}
	return strings.HasPrefix(value.StrVal, "-")
}

// TestRollingUpdateGrammar_AdmissionMatchesTheReconciler cross-checks the admission validators
// against the reconciler's parsers on one corpus. The two implementations are hand-maintained
// copies, and the comments in api/workloads/v1alpha2 promise they read a value exactly the same
// way; without this test only a matching edit keeps that true.
// isZeroPercent reports whether the value is a percentage that resolves to a zero band.
func isZeroPercent(value intstr.IntOrString) bool {
	if value.Type != intstr.String {
		return false
	}
	parsed, err := strconv.Atoi(strings.TrimSuffix(value.StrVal, "%"))
	return err == nil && parsed == 0
}

func TestRollingUpdateGrammar_AdmissionMatchesTheReconciler(t *testing.T) {
	for _, value := range rollingUpdateGrammarCorpus() {
		// maxSkew, maxUnavailable and partition all read the same count grammar in the
		// validator, so each one gets the whole corpus.
		t.Run("maxSkew/"+value.String(), func(t *testing.T) {
			// maxSkew is the one field with a range rule on top of the grammar: admission rejects
			// a band narrower than one replica, because a new one can only hold the rule. The
			// reconciler deliberately reads a stored one instead of refusing it: a policy written
			// before that rule existed would otherwise freeze a rollout that used to progress, so
			// the two sides agree on the grammar and differ only on the range.
			admissionErr := workloadsv1alpha2.ValidateCoordinatedPolicyRollingUpdate(rollingPolicyWith("maxSkew", value))
			_, canonicalErr := canonicalMaxSkew(value)
			if value.Type == intstr.Int && value.IntVal >= 0 && value.IntVal < 1 {
				require.Error(t, admissionErr, "admission must reject a band narrower than one replica")
				require.NoError(t, canonicalErr, "a stored count below one has to stay readable")
				return
			}
			if value.Type == intstr.String && isZeroPercent(value) {
				require.Error(t, admissionErr, "admission must reject a zero band")
				require.NoError(t, canonicalErr, "a stored zero band has to stay readable")
				return
			}
			require.Equal(t, canonicalErr == nil, admissionErr == nil,
				"admission and canonicalMaxSkew must agree: admission=%v reconciler=%v", admissionErr, canonicalErr)
		})

		t.Run("maxUnavailable/"+value.String(), func(t *testing.T) {
			admissionErr := workloadsv1alpha2.ValidateCoordinatedPolicyRollingUpdate(rollingPolicyWith("maxUnavailable", value))
			_, canonicalErr := canonicalCountOrPercent(value, "maxUnavailable")
			require.Equal(t, canonicalErr == nil, admissionErr == nil,
				"admission and canonicalCountOrPercent must agree: admission=%v reconciler=%v", admissionErr, canonicalErr)
		})

		t.Run("partition/"+value.String(), func(t *testing.T) {
			admissionErr := workloadsv1alpha2.ValidateCoordinatedPolicyRollingUpdate(rollingPolicyWith("partition", value))
			_, parserErr := utils.CalculatePartitionReplicas(&value, ptr.To(int32(4)))
			if isNegativeValue(value) {
				require.Error(t, admissionErr, "the partition validator rejects a negative value before the parser clamps it")
				return
			}
			require.Equal(t, parserErr == nil, admissionErr == nil,
				"admission and CalculatePartitionReplicas must agree: admission=%v parser=%v", admissionErr, parserErr)
		})
	}
}
