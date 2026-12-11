package workloads

import (
	"fmt"
	"math"
	"testing"

	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/rbgs/pkg/utils"
)

func TestZZTraceParallelRollout(t *testing.T) {
	shapes := []struct {
		name    string
		maxSkew string
		desired map[string]int32
	}{
		{"10/5 @10%", "10%", map[string]int32{"prefill": 10, "decode": 5}},
		{"20/10 @10%", "10%", map[string]int32{"prefill": 20, "decode": 10}},
		{"7/5/3 @1%", "1%", map[string]int32{"prefill": 7, "decode": 5, "encoder": 3}},
	}
	for _, sh := range shapes {
		roles := sets.New[string]()
		updated := map[string]int32{}
		for r := range sh.desired {
			roles.Insert(r)
			updated[r] = 0
		}
		maxSkewValue, _ := utils.ParseIntStrAsNonZero(intstr.FromString(sh.maxSkew), 10000)
		bias := 0
		for _, rep := range sh.desired {
			if b := int(math.Ceil(10000.0 / float64(rep))); b > bias {
				bias = b
			}
		}
		t.Logf("=== %s", sh.name)
		for round := 1; round <= 40; round++ {
			target := calculateNextRollingTarget(&sh.maxSkew, roles, sh.desired, updated, sh.desired)
			for r, v := range target {
				if v > sh.desired[r] {
					t.Fatalf("%s round %d: %s target %d exceeds desired %d", sh.name, round, r, v, sh.desired[r])
				}
				updated[r] = v
			}
			fast, slow := getFastestAndSlowestRole(roles, sh.desired, updated)
			skew := int(math.Ceil(10000.0 * (float64(updated[fast])/float64(sh.desired[fast]) - float64(updated[slow])/float64(sh.desired[slow]))))
			t.Logf("  round %2d updated=%v fast=%s slow=%s skew=%d allowed=%d", round, updated, fast, slow, skew, bias+int(maxSkewValue))
			if skew > bias+int(maxSkewValue) {
				t.Fatalf("%s round %d skew %d exceeds allowed %d", sh.name, round, skew, bias+int(maxSkewValue))
			}
			done := true
			for r, rep := range sh.desired {
				if updated[r] < rep {
					done = false
				}
			}
			if done {
				t.Logf("  converged after %d rounds", round)
				break
			}
		}
	}
	_ = fmt.Sprint("")
}
