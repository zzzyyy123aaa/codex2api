package auth

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func BenchmarkQuotaPreview(b *testing.B) {
	for _, n := range []int{1, 100} {
		b.Run(fmt.Sprintf("subjects-%d", n), func(b *testing.B) {
			at := time.Unix(1_700_000_000, 0)
			limits := BudgetLimits{Safe: 4, Service: 100 * time.Millisecond}
			costs := map[string]int64{"5h": BudgetPP, "long": BudgetPP}
			windows := make([][]BudgetWindow, n)
			for i := range windows {
				windows[i] = []BudgetWindow{pacedWindow("5h", at, 5, 36000), pacedWindow("long", at, 168, 36000)}
			}
			b.ReportAllocs()
			for b.Loop() {
				for _, w := range windows {
					if !Preview(w, costs, limits, at.Add(50*time.Millisecond)).Ready {
						b.Fatal("unexpected denial")
					}
				}
			}
		})
	}
}

func TestQuotaRolloutEngines(t *testing.T) {
	for _, engine := range []string{"legacy", "shadow", "indexed"} {
		for _, mode := range []string{"round_robin", "fill_first", "remaining_quota", "reset_5h_first", "quota_paced"} {
			t.Run(engine+"/"+mode, func(t *testing.T) {
				s := newPacedStore(4)
				s.SetSchedulerEngine(engine)
				s.SetSchedulerMode(mode)
				if s.GetSchedulerMode() != mode {
					t.Fatal("silent fallback")
				}
				reserves, previews := 0, 0
				s.SetQuotaSelection(&QuotaSelection{
					Preview: func(context.Context, *Account) (BudgetPreview, error) {
						previews++
						return BudgetPreview{Ready: true, Weight: 1, Concurrency: 1}, nil
					},
					Reserve: func(context.Context, *Account) (func(), error) { reserves++; return func() {}, nil },
				})
				for range 20 {
					a := s.Next()
					if a == nil {
						t.Fatal("empty candidate")
					}
					s.Release(a)
				}
				if mode == "quota_paced" {
					if reserves != 20 || previews < 20 {
						t.Fatalf("preview/reserve %d/%d", previews, reserves)
					}
				} else if previews != 0 || reserves != 0 {
					t.Fatal("legacy mode used enforcement callbacks")
				}
			})
		}
	}
}

// A single FIFO in virtual time, with the actual fixed-point two-window
// preview. This isolates credit starvation from network/service latency.
func TestQuotaRolloutOverload(t *testing.T) {
	const seconds = 1800
	const bound = 320
	const deadline = 30 * time.Second
	const cost = BudgetPP
	for _, rps := range []int{5, 10, 15} {
		t.Run(fmt.Sprintf("%d-per-second", rps), func(t *testing.T) {
			start := time.Unix(1_700_000_000, 0)
			now := start
			w := []BudgetWindow{pacedWindow("5h", start, 5, 36000), pacedWindow("long", start, 168, 36000)}
			prices := map[string]int64{"5h": cost, "long": cost}
			limits := BudgetLimits{Safe: 2, Service: 100 * time.Millisecond}
			queue := make([]time.Time, 0, bound)
			total := rps * seconds
			var arrived, sent, expired, rejected, peak, wakes int
			var longest time.Duration
			for arrived < total || len(queue) > 0 {
				var next time.Time
				if arrived < total {
					next = start.Add(time.Second * time.Duration(arrived) / time.Duration(rps))
				}
				if next.Equal(now) {
					arrived++
					if len(queue) >= bound {
						rejected++
					} else {
						queue = append(queue, now)
					}
					peak = max(peak, len(queue))
					continue
				}
				for len(queue) > 0 {
					age := now.Sub(queue[0])
					longest = max(age, longest)
					if age >= deadline {
						expired++
						queue = queue[1:]
						continue
					}
					p := Preview(w, prices, limits, now)
					if !p.Ready {
						if !p.Next.After(now) {
							t.Fatalf("non-advancing credit wake: %s", p.Reason)
						}
						wake := p.Next
						if expiry := queue[0].Add(deadline); expiry.Before(wake) {
							wake = expiry
						}
						if next.IsZero() || wake.Before(next) {
							next = wake
						}
						break
					}
					w = p.Windows
					for i := range w {
						w[i].Balance -= cost
						w[i].Pending += cost
						if w[i].Balance < 0 {
							t.Fatal("overspend")
						}
					}
					sent++
					queue = queue[1:]
				}
				if arrived != sent+expired+rejected+len(queue) || peak > bound || longest > deadline {
					t.Fatal("queue invariant")
				}
				if next.IsZero() {
					break
				}
				wakes++
				if !next.After(now) || wakes > 4*total {
					t.Fatal("busy polling")
				}
				now = next
			}
			t.Logf("arrived=%d sent=%d expired=%d rejected=%d peak=%d max_wait=%s wakes=%d", arrived, sent, expired, rejected, peak, longest, wakes)
			if arrived != total || sent+expired+rejected != total || rps <= 10 && sent != total || rps == 15 && (sent < 17999 || sent > 18301 || rejected == 0 || expired == 0) {
				t.Fatal("unexpected terminal counts")
			}
		})
	}
}
