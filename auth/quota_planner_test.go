package auth

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/codex2api/database"
	"runtime"
	"testing"
	"time"
)

func TestQuotaForecastCausalityAndRejectedDemand(t *testing.T) {
	at := projectionStart
	f := ForecastInput{At: at, Since: at.Add(-8 * 24 * time.Hour), Regression: true, Fixture: freeDemand, Hours: 168}
	loads, err := ForecastDemand(f)
	if err != nil || len(loads) != 168 || loads[0].Arrivals != 30 {
		t.Fatal(err, len(loads))
	}
	b := database.QuotaDemandBucket{Scope: freeDemand.Scope, Model: freeDemand.Model, Protocol: freeDemand.Protocol, CostClass: freeDemand.CostClass, Binding: "free", Arrivals: 100, FirstWrites: 90, Writes: 95, Services: 90, ServiceMillis: 1800000}
	for i := 1; i <= 4; i++ {
		b.Hour = at.Add(-time.Duration(i) * time.Hour)
		f.History = append(f.History, b)
	}
	b.Hour = at
	b.Arrivals = 100000
	f.History = append(f.History, b)
	f.Batches = []KnownBatch{{Key: freeDemand, Start: at, KnownAt: at.Add(time.Nanosecond), Count: 100}}
	loads, err = ForecastDemand(f)
	if err != nil || len(loads) != 168 || loads[0].Attempts != 106 || loads[0].Arrivals != 100 || loads[0].Service != 20*time.Second {
		t.Fatal(err, len(loads))
	}
	f.Regression = false
	b.Hour = at.Add(-168 * time.Hour)
	b.Arrivals = 200
	f.History = append(f.History, b)
	f.Batches[0].KnownAt = at
	loads, err = ForecastDemand(f)
	if err != nil || len(loads) != 169 || loads[0].Arrivals != 150 || loads[1].Arrivals != 100 || loads[168].Arrivals != 100 || !loads[168].ScheduledAt.Equal(at) {
		t.Fatal(err, len(loads))
	}
	f.History = nil
	f.Batches = nil
	loads, err = ForecastDemand(f)
	if err != nil || len(loads) != 0 {
		t.Fatal("unexpected production prior")
	}
}
func TestQuotaPlanComparisons(t *testing.T) {
	in := projectionInput(4, projectionAccount(1, 3), projectionAccount(2, 1))
	p, err := Build(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	var r PlanReport
	if err = json.Unmarshal(p.Payload, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Candidates) != 7 || p.K != 0 || p.NominalMisses != 0 || r.Candidates[0] != (PlanComparison{K: 0, Traffic: 1, Outage: 3}) || p.StressMisses != 4 ||
		r.Candidates[6].K != 16 || len(r.Arrivals) != 1 || r.Arrivals[0] != 4 {
		t.Fatal(p.K, r)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = Build(ctx, in); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestQuotaForecastBatchRoundingAndRelativeHour(t *testing.T) {
	end := projectionStart
	at := end.Add(45 * time.Minute)
	b := database.QuotaDemandBucket{Scope: freeDemand.Scope, Model: freeDemand.Model, Protocol: freeDemand.Protocol,
		CostClass: freeDemand.CostClass, Binding: "free", Hour: end.Add(-8 * 24 * time.Hour), Arrivals: 90, FirstWrites: 90, Writes: 95}
	f := ForecastInput{At: at, Since: b.Hour, Hours: 1, History: []database.QuotaDemandBucket{b}}
	for j := 0; j < 90; j++ {
		f.Batches = append(f.Batches, KnownBatch{Key: freeDemand, KnownAt: at, Start: at.Add(time.Duration(j) * time.Second), Count: 1})
	}
	loads, err := ForecastDemand(f)
	var logical, physical int
	for _, l := range loads {
		logical += l.Arrivals
		physical += l.Attempts
	}
	if err != nil || logical != 90 || physical != 95 {
		t.Fatal(err, logical, physical)
	}
	f.Batches = nil
	b.Arrivals, b.FirstWrites, b.Writes = 8, 8, 8
	b.Hour = end.Add(-168 * time.Hour)
	f.History = []database.QuotaDemandBucket{b}
	b.Hour, b.Arrivals = end.Add(-167*time.Hour), 24
	f.History = append(f.History, b)
	loads, err = ForecastDemand(f)
	// One quarter of 8 and three quarters of 24, averaged with recent zero.
	if err != nil || len(loads) != 1 || loads[0].Arrivals != 10 {
		t.Fatal(err, loads)
	}
}

func TestQuotaPlanSparseStress(t *testing.T) {
	in := projectionInput(1, projectionAccount(1, 100))
	in.Hours = 20
	for i := 1; i < 20; i++ {
		in.Loads = append(in.Loads, ForecastLoad{Key: freeDemand, Hour: i, Arrivals: 1, Attempts: 1 + i%2})
	}
	stress, err := stressInputs(in)
	if err != nil {
		t.Fatal(err)
	}
	var logical, physical int
	for i, l := range stress[0].Loads {
		if l.Attempts < l.Arrivals || l.Attempts < in.Loads[i].Attempts || l.Arrivals < in.Loads[i].Arrivals {
			t.Fatal("stress dropped demand", l)
		}
		logical += l.Arrivals
		physical += l.Attempts
	}
	if logical != 22 || physical != 33 || in.Loads[0].Arrivals != 1 {
		t.Fatal(logical, physical)
	}
}
func TestQuotaPlanRollover(t *testing.T) {
	a := weekAccount(1)
	b := weekAccount(2)
	a.Budget.Windows[1].Reset = projectionStart.Add(10 * time.Hour)
	b.Budget.Windows[1].Reset = projectionStart.Add(time.Hour)
	in := projectionInput(1, a, b)
	r, err := Replay(t.Context(), in, 16)
	if err != nil || r.Traffic[b.Platform] != 1 || r.Segments[0].Reason != "early_reset" {
		t.Fatal(r, err)
	}
	a.Budget.Windows[0].Reset = projectionStart.Add(10 * time.Second)
	a.Budget.Windows[0].Used = a.Budget.Windows[0].Target
	in = projectionInput(1, a)
	p, err := Build(t.Context(), in)
	if err != nil || !p.ExpiresAt.Equal(a.Budget.Windows[0].Reset) || p.NominalMisses != 0 || len(p.Segments) != 2 {
		t.Fatal(err, p.K, p.NominalMisses)
	}
}
func BenchmarkQuotaPlan100(b *testing.B) {
	var routes []PlanRoute
	for i := 1; i <= 100; i++ {
		routes = append(routes, weekAccount(int64(i)))
	}
	in := projectionInput(30, routes...)
	in.Hours = 168
	for i := 1; i < 168; i++ {
		l := in.Loads[0]
		l.Hour = i
		in.Loads = append(in.Loads, l)
	}
	runtime.GC()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		start := time.Now()
		p, err := Build(b.Context(), in)
		if err != nil || len(p.Segments) != 168 || p.NominalMisses != 0 {
			b.Fatalf("plan %v segments %d misses %d", err, len(p.Segments), p.NominalMisses)
		}
		b.Log("duration", time.Since(start))
	}
}
