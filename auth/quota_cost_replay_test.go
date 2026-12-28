package auth

import (
	"math"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/codex2api/database"
)

// Synthetic diagnostic only. Use the arrival/retry/rejection pattern of the
// proxy A/B test, with an independent clock and known pp labels. Quote before
// learning each interval. Withhold the final snapshot to leave visible P.
func TestQuotaCostShadowReplay10000(t *testing.T) {
	type diagnostic struct {
		under             []float64
		absolute, pending float64
	}
	classes := [3]database.QuotaClass{}
	for i, task := range []string{"responses", "chat", "compact"} {
		classes[i] = quotaClassForTest()
		classes[i].Task = task
	}
	for _, window := range []struct {
		name    string
		scale   float64
		minutes int
	}{
		{"5h", 1, 300}, {"weekly", 0.2, 7 * 24 * 60},
	} {
		t.Run(window.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(20261225))
			start := time.Unix(1_700_000_000, 0).UTC()
			var est QuotaEstimator
			var stats [3]diagnostic
			sent, refused := 0, 0
			for minute := 0; minute < 1000; minute++ {
				at := start.Add(time.Duration(minute) * time.Minute)
				gen := int64(minute/window.minutes + 1)
				if gen != est.Generation {
					if err := est.ResetGeneration(gen, at); err != nil {
						t.Fatal(err)
					}
				}
				counts := make(map[database.QuotaClass]int64)
				var delta float64
				for i := minute*10 + 1; i <= minute*10+10; i++ {
					if i%10 == 0 {
						refused++
						continue
					}
					j := i % 3
					c := classes[j]
					unit := [3]float64{0.003, 0.002, 0.001}[j] * window.scale
					q := est.Quote(c, 1.25*unit)
					if !(q.HighPP > 0) || q.UpdatedAt.After(at) {
						t.Fatal("invalid quote or future leakage")
					}
					n := 1
					if i%10 == 1 {
						n++
					}
					for range n {
						amount := unit
						if i > 5000 {
							amount *= 2
						}
						if rng.Intn(100) < 3 {
							amount *= 1.5
						}
						b := &stats[j]
						b.absolute += math.Abs(q.HighPP - amount)
						b.under = append(b.under, max(0, amount-q.HighPP))
						if minute == 999 {
							b.pending += q.HighPP
						}
						sent++
						delta += amount
						counts[c]++
					}
				}
				if minute != 999 {
					quotaCostStep(t, &est, time.Minute, delta, 0, 0, counts)
				}
			}
			if sent != 10000 || refused != 1000 {
				t.Fatal("attempt accounting mismatch")
			}
			end := start.Add(1000 * time.Minute)
			for j, c := range classes {
				b := stats[j]
				slices.Sort(b.under)
				n := len(b.under)
				q := est.Quote(c, 0)
				if n == 0 || q.Samples == 0 || q.HighPP <= 0 || b.pending <= 0 || !q.UpdatedAt.Before(end) || q.UpdatedAt.Before(start) {
					t.Fatal("missing or invalid shadow diagnostics", c.Task, n, q.Samples)
				}
				t.Logf("%s attempts=%d MAE=%.8fpp under_p99=%.8fpp age=%s pending=%.8fpp", c.Task, n, b.absolute/float64(n), b.under[(n*99-1)/100], end.Sub(q.UpdatedAt), b.pending)
			}
		})
	}
}
