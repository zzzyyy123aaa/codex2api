package auth

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/codex2api/database"
)

var projectionStart = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
var freeDemand = DemandKey{Scope: "1", Model: "gpt-test", Protocol: "responses", CostClass: "high:4", Binding: "free"}

func projectionAccount(id int64, limit int64) PlanRoute {
	at := projectionStart
	w := database.NewBudgetWindow(BudgetWindow{Dimension: "requests:test", Generation: "a", HardOnly: true, Target: limit, Reset: at.Add(200 * time.Hour), FreshUntil: at.Add(200 * time.Hour)}, at)
	return PlanRoute{ID: id, Platform: "sub" + strconv.FormatInt(id, 10), Metrics: ChannelMetrics{Subscription: true},
		Budget: database.QuotaBudget{Subject: accountPlanKey(id), PolicyVersion: 1, Limits: BudgetLimits{Safe: 2, Service: 20 * time.Second}, Windows: []BudgetWindow{w}}, Costs: map[string]int64{w.Dimension: 1}}
}
func projectionInput(n int, routes ...PlanRoute) ReplayInput {
	return ReplayInput{At: projectionStart, Hours: 1, PolicyVersion: 1,
		Routes: map[DemandKey][]PlanRoute{freeDemand: routes}, Loads: []ForecastLoad{{Key: freeDemand, Arrivals: n, Attempts: n}}}
}
func weekAccount(id int64) PlanRoute {
	r := projectionAccount(id, 0)
	r.Costs = map[string]int64{"long": 50_000, "5h": 500_000}
	r.Budget.Windows = nil
	for _, d := range []string{"5h", "long"} {
		period, target := 5*time.Hour, int64(90_000_000)
		if d == "long" {
			period = 168 * time.Hour
			target = 85_000_000
		}
		w := database.NewBudgetWindow(BudgetWindow{Dimension: d, Generation: "v1", Target: target, Standard: r.Costs[d],
			Reset: projectionStart.Add(period), FreshUntil: projectionStart.Add(time.Minute)}, projectionStart)
		r.Budget.Windows = append(r.Budget.Windows, w)
	}
	return r
}

func TestQuotaReplayIsolatedChannelsAndPersonal(t *testing.T) {
	paid := projectionAccount(2, 21)
	paid.Metrics = ChannelMetrics{CostMinor: 7, Currency: "CNY"}
	paid.PaidAllowed = true
	paid.Platform = "deepseek"
	paid.Budget.Windows[0].Dimension = "spend:CNY:key"
	paid.Costs = map[string]int64{"spend:CNY:key": 7}
	wallet := projectionAccount(3, 10)
	wallet.Platform = "kilo"
	wallet.Expires = projectionStart.Add(30 * time.Minute)
	wallet.Budget.Windows[0].Dimension = "wallet:pass"
	wallet.Costs = map[string]int64{"wallet:pass": 1}
	wallet.Metrics = ChannelMetrics{Subscription: true, CostMinor: 1, Currency: "credits"}
	sub := projectionAccount(1, 1)
	denied := paid
	denied.PaidAllowed = false
	unknown := paid
	unknown.Budget.Windows = nil
	alias := sub
	alias.ID = 4
	unavailable := sub
	unavailable.Offline = []PlanInterval{{Start: projectionStart}}
	long := weekAccount(5)
	long.Budget.Windows = long.Budget.Windows[1:]
	long.Costs = map[string]int64{"long": 50000}
	personal := sub
	personal.PersonalScope = "personal:a"
	personal.Expires = projectionStart.Add(time.Hour)
	personalCase := func(scope string) ReplayInput {
		k := freeDemand
		k.Binding = "personal"
		k.Scope = scope
		k.Subject = scope
		in := projectionInput(2)
		in.Loads[0].Key = k
		in.Routes[k] = []PlanRoute{personal, paid}
		return in
	}
	handoff := personalCase("personal:a")
	handoff.Routes[handoff.Loads[0].Key][0].Expires = projectionStart
	for _, tc := range []struct {
		name     string
		in       ReplayInput
		want     int
		currency string
		cost     int64
	}{
		{"gap", projectionInput(5, paid, sub), 4, "deepseek/CNY", 21},
		{"unknown-wallet", projectionInput(3, unknown, sub), 1, "", 0},
		{"kilo-expiry", projectionInput(4, wallet), 2, "kilo/credits", 2},
		{"no-paid", projectionInput(4, denied, sub), 1, "", 0},
		{"alias", projectionInput(4, sub, alias), 1, "", 0},
		{"handoff", handoff, 0, "", 0}, {"switch", personalCase("personal:b"), 0, "", 0},
		{"selected", personalCase("personal:a"), 1, "", 0},
		{"unknown-429", projectionInput(4, unavailable), 0, "", 0},
		{"no-short", projectionInput(4, long), 4, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var first ReplayResult
			for i := 0; i < 100; i++ {
				got, err := Replay(t.Context(), tc.in, 16)
				if err != nil || got.Sent != tc.want || got.Demand != got.Sent+got.Misses || got.CostMinor[tc.currency] != tc.cost || tc.cost == 0 && len(got.CostMinor) != 0 {
					t.Fatalf("iteration %d: %+v %v", i, got, err)
				}
				if i == 0 {
					first = got
				} else if !reflect.DeepEqual(got, first) {
					t.Fatal("nondeterministic")
				}
			}
		})
	}
}
func TestQuotaReplayFloorsSharedAndBound(t *testing.T) {
	a, b := projectionAccount(1, 1), projectionAccount(2, 5)
	key := freeDemand
	key.Binding = "strict"
	key.Subject = accountPlanKey(1)
	in := projectionInput(1, a, b)
	in.Hours = 2
	in.Loads = append(in.Loads, ForecastLoad{Key: key, Hour: 1, Arrivals: 1, Attempts: 1})
	in.Routes[key] = []PlanRoute{a, b}
	r, err := Replay(t.Context(), in, 0)
	if err != nil || r.Sent != 2 || r.Traffic[a.Platform] != 1 || r.Segments[1].Reason != "bound" {
		t.Fatal(r, err)
	}
	// Two local subjects cannot duplicate the same hard application ceiling.
	a.Budget.Shared = map[string]string{"requests:test": "app"}
	b.Budget.Shared = a.Budget.Shared
	b.Budget.Windows[0].Target = 1
	in = projectionInput(2, a, b)
	r, err = Replay(t.Context(), in, 0)
	if err != nil || r.Sent != 1 || a.Budget.Windows[0].Pending != 0 {
		t.Fatal(r, err)
	}
	b.Budget.Windows[0].Generation = "b"
	if _, err = Replay(t.Context(), in, 0); !errors.Is(err, ErrForecast) {
		t.Fatal(err)
	}
}
func TestQuotaReplayDeadlinesAndCopies(t *testing.T) {
	for _, wait := range []time.Duration{30 * time.Second, 30*time.Second + time.Nanosecond} {
		route := projectionAccount(1, 5)
		route.Offline = []PlanInterval{{Start: projectionStart, End: projectionStart.Add(wait)}}
		in := projectionInput(1, route)
		in.Sequence = 15
		in.History = map[int64]float64{1: 4}
		r, err := Replay(t.Context(), in, 8)
		if err != nil || r.Sequence != 16 || len(r.Segments) != 2 || (r.Sent == 1) != (wait == 30*time.Second) || in.History[1] != 4 {
			t.Fatal(r, err)
		}
	}
	r := projectionAccount(1, 9)
	r.Budget.Limits = BudgetLimits{Active: 1, Safe: 1, Service: 31 * time.Second}
	got, err := Replay(t.Context(), projectionInput(1, r), 0)
	if err != nil || got.Misses != 1 || got.Segments[0].Reason != "capacity" {
		t.Fatal(got, err)
	}
	r = weekAccount(1)
	r.Budget.Windows[0].FreshUntil = projectionStart
	got, err = Replay(t.Context(), projectionInput(1, r), 0)
	if err != nil || got.Sent != 0 {
		t.Fatal(got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = Replay(ctx, projectionInput(1, r), 0); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestQuotaReplayLogicalRetryDeadline(t *testing.T) {
	for _, tc := range []struct {
		name          string
		wait, service time.Duration
		sent          int
	}{
		{"at-deadline", 10 * time.Second, 20 * time.Second, 2},
		{"past-deadline", 10 * time.Second, 20*time.Second + time.Nanosecond, 1},
		{"no-first-send", 31 * time.Second, time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := projectionAccount(1, 3)
			a.Offline = []PlanInterval{{Start: projectionStart, End: projectionStart.Add(tc.wait)}}
			// A retry needs another physical unit but no new logical unit.
			w := a.Budget.Windows[0]
			w.Dimension, w.Target = "requests:logical:one", 1
			a.Budget.Windows = append(a.Budget.Windows, w)
			a.Costs[w.Dimension] = 1
			in := projectionInput(1, a)
			in.Loads[0].Attempts, in.Loads[0].Service = 3, tc.service
			r, err := Replay(t.Context(), in, 8)
			if err != nil || r.Sent != tc.sent || r.Demand != 3 || r.Misses != 3-tc.sent || r.Sequence != 1 ||
				r.Segments[0].Demand != 3 || r.Segments[0].Misses != r.Misses {
				t.Fatal(r, err)
			}
		})
	}
}

func TestQuotaReplayBoundGenerationAndOffline(t *testing.T) {
	for _, tc := range []struct {
		name      string
		recover   time.Duration
		wantBound int64
	}{
		{"after-reset", 20 * time.Second, 2},
		{"out-of-time", 31 * time.Second, 1},
		{"unknown", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := projectionAccount(1, 1)
			a.Budget.Windows[0].Dimension = "rpm:shared"
			a.Budget.Windows[0].Reset = projectionStart.Add(10 * time.Second)
			a.Costs = map[string]int64{"rpm:shared": 1}
			a.Budget.Shared = map[string]string{"rpm:shared": "shared"}
			alias := a
			alias.ID, alias.Platform, alias.Budget.Subject = 2, "other", "alias"
			locked := freeDemand
			locked.Binding, locked.Subject = "strict", accountPlanKey(1)
			a.Offline = []PlanInterval{{Start: projectionStart}}
			if tc.recover > 0 {
				a.Offline[0].End = projectionStart.Add(tc.recover)
			}
			in := projectionInput(1, alias)
			in.Routes[locked] = []PlanRoute{a}
			in.Loads = append(in.Loads, ForecastLoad{Key: locked, Arrivals: 1, Attempts: 1})
			// The free turn uses this minute's budget, the locked turn
			// protects only next minute if it can actually recover.
			got, err := Replay(t.Context(), in, 0)
			if err != nil || got.Traffic[alias.Platform] != 1 || int64(got.Sent) != tc.wantBound || got.Sequence != 1 {
				t.Fatal(got, err)
			}
		})
	}
}

func TestQuotaReplayWakeAcrossIndependentReset(t *testing.T) {
	r := weekAccount(1)
	short, long := &r.Budget.Windows[0], &r.Budget.Windows[1]
	short.Reset = projectionStart.Add(10 * time.Second)
	long.Reset, long.Balance = projectionStart.Add(40*time.Second), 0
	long.Target = 2 * r.Costs["long"] // credit arrives at 20s, after the short reset
	got, err := Replay(t.Context(), projectionInput(1, r), 0)
	if err != nil || got.Sent != 1 {
		t.Fatal(got, err)
	}
}

func TestQuotaReplaySharedActiveHolds(t *testing.T) {
	for _, pending := range []int64{1, 2} {
		a := projectionAccount(1, pending)
		a.Budget.Limits.Active = 1
		a.Budget.Windows[0].Dimension = "concurrency:app"
		a.Budget.Windows[0].Pending = pending
		a.Budget.Shared = map[string]string{"concurrency:app": "app"}
		a.Costs = map[string]int64{"concurrency:app": 1}
		alias := a
		alias.ID = 2
		in := projectionInput(2, a, alias)
		in.Loads[0].ScheduledAt = projectionStart
		// Only one active hold is attributable to this subject. The
		// other, if present, cannot be released by another alias.
		got, err := Replay(t.Context(), in, 0)
		if err != nil || got.Sent != 1 || got.Misses != 1 || a.Budget.Windows[0].Pending != pending {
			t.Fatal(got, err)
		}
	}
}

func TestQuotaReplayMixedWindowFallsBackToWeighted(t *testing.T) {
	a, b := weekAccount(1), projectionAccount(2, 3)
	got, err := Replay(t.Context(), projectionInput(1, a, b), 16)
	if err != nil || got.Traffic[a.Platform] != 1 || got.Segments[0].Reason != "weighted" || len(got.History) != 2 {
		t.Fatal(got, err)
	}
}

func TestQuotaReplayPublishedChannelOrder(t *testing.T) {
	a, b := projectionAccount(1, 3), projectionAccount(2, 3)
	a.Metrics.P95Millis, b.Metrics.P95Millis = 100, 1
	key := freeDemand
	key.Scope, key.Model = "provider:1", "provider/auto/test"
	in := projectionInput(1)
	in.Policy.Mode = "performance"
	in.Loads[0].Key = key
	in.Routes[key] = []PlanRoute{a, b}
	// Missing class consensus means there is no published override.
	got, err := Replay(t.Context(), in, 0)
	if err != nil || got.Traffic[a.Platform] != 1 || got.Sequence != 0 {
		t.Fatal(got, err)
	}
	in.Channels = []PlanChannels{{KeyID: 1, Alias: key.Model, Version: 1, Metrics: map[int64]ChannelMetrics{1: a.Metrics, 2: b.Metrics}}}
	got, err = Replay(t.Context(), in, 0)
	if err != nil || got.Traffic[b.Platform] != 1 || got.Sequence != 0 {
		t.Fatal(got, err)
	}
}
