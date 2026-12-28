package auth

import (
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/codex2api/database"
)

func TestQuotaChannelScores(t *testing.T) {
	metrics := []ChannelMetrics{
		{Subscription: true, P95Millis: 1000, ErrorRate: .1, Migration: 2},
		{CostMinor: 100, Currency: "USD", P95Millis: 100, ErrorRate: .1, Gap: 4},
		{CostMinor: 350, Currency: "CNY", P95Millis: 550, ErrorRate: .2, Gap: 2, Migration: 1},
	}
	original := slices.Clone(metrics)
	rates := map[string]float64{"USD": 7, "CNY": 1}
	for _, tc := range []struct {
		policy ChannelPolicy
		want   []float64
	}{
		{ChannelPolicy{}, []float64{0, 1, 1}},
		{ChannelPolicy{Mode: "subscription"}, []float64{0, 1, 1}},
		{ChannelPolicy{Mode: "cost", Rates: rates}, []float64{0, 1, .5}},
		{ChannelPolicy{Mode: "performance"}, []float64{1, 0, .5}},
		{ChannelPolicy{Mode: "balanced", Rates: rates, Weights: [5]float64{.1, .2, .3, .2, .2}}, []float64{.4, .3, .65}},
		{ChannelPolicy{Mode: "balanced", Weights: [5]float64{0, 0, 1, 0, 0}}, []float64{0, 0, 1}},
	} {
		t.Run("mode_"+tc.policy.Mode, func(t *testing.T) {
			got, err := tc.policy.ChannelScores(metrics)
			if err != nil || !slices.EqualFunc(got, tc.want, func(a, b float64) bool { return math.Abs(a-b) < 1e-12 }) {
				t.Fatalf("scores=%v want=%v err=%v", got, tc.want, err)
			}
			if !slices.Equal(original, metrics) || !maps.Equal(rates, map[string]float64{"USD": 7, "CNY": 1}) {
				t.Fatal("valuation changed native inputs")
			}
		})
	}
	same := []ChannelMetrics{metrics[1], metrics[1], metrics[1]}
	same[2].CostMinor = 50
	scores, err := (ChannelPolicy{Mode: "balanced", Weights: [5]float64{.5, .5}}).ChannelScores(same)
	if err != nil || !slices.Equal(scores, []float64{.5, .5, 0}) {
		t.Fatalf("same currency, constant P95: %v %v", scores, err)
	}
}

func TestQuotaChannelRejectsInvalidEstimates(t *testing.T) {
	mixed := []ChannelMetrics{{CostMinor: 100, Currency: "USD"}, {CostMinor: 70, Currency: "CNY"}}
	for _, policy := range []ChannelPolicy{
		{Mode: "unknown"},
		{Mode: "cost"},
		{Mode: "cost", Rates: map[string]float64{"CNY": 1}},
		{Mode: "cost", Rates: map[string]float64{"CNY": 1, "USD": 0}},
		{Mode: "cost", Rates: map[string]float64{"CNY": 1, "USD": -7}},
		{Mode: "cost", Rates: map[string]float64{"CNY": 1, "USD": math.NaN()}},
		{Mode: "cost", Rates: map[string]float64{"CNY": 1, "USD": math.MaxFloat64}},
		{Mode: "performance"}, // no latency samples
		{Mode: "balanced", Weights: [5]float64{1}},
		{Mode: "balanced", Weights: [5]float64{0, 0, .1, .1, .1}},
		{Mode: "balanced", Weights: [5]float64{0, 0, -.5, 1, .5}},
		{Mode: "balanced", Weights: [5]float64{0, 0, math.NaN()}},
	} {
		if scores, err := policy.ChannelScores(mixed); err == nil || scores != nil {
			t.Fatalf("incomparable metrics got scores %v for %+v", scores, policy)
		}
	}
	for _, m := range []ChannelMetrics{
		{}, {Currency: "USD"}, {Currency: "USD", CostMinor: -1}, {CostMinor: 1},
		{Subscription: true, ErrorRate: 1.01}, {Subscription: true, Gap: -1},
		{Subscription: true, Migration: math.Inf(1)}, {Subscription: true, P95Millis: math.NaN()},
	} {
		if _, err := (ChannelPolicy{Mode: "cost"}).ChannelScores([]ChannelMetrics{m}); err == nil {
			t.Fatalf("accepted metric %+v", m)
		}
	}
}

func TestQuotaChannelAuthorizedOrder(t *testing.T) {
	route := database.ProviderRoute{KeyID: 11, Version: 2, Alias: "provider/auto/channel", Mode: "auto", Enabled: true}
	candidates := map[int64]ProviderCandidate{}
	byID := map[int64]ChannelMetrics{}
	for i, name := range []string{"openai", "openai", "deepseek", "openai", "codex", "openai"} {
		id := int64(i + 1)
		spec := providerSpecs[name]
		p := ProviderProfile{AccountID: id, Version: 1, Enabled: true, Platform: name, Product: spec.product, Region: spec.region, Protocol: spec.protocol, BillingScope: "test", Models: []database.ProviderModel{{Model: "fixture", Stream: true}}}
		tgt := database.ProviderTarget{AccountID: id, Version: p.Version, Product: p.Product, Region: p.Region, Model: "fixture", AllowCrossPlatformFallback: true}
		m := ChannelMetrics{P95Millis: []float64{1, 2, 30, 20, 40, 20}[i], Subscription: name == "codex"}
		if !m.Subscription {
			tgt.Currency, tgt.PaidLimitMinor, tgt.AllowPaidFallback = spec.currency, 100, true
			m.Currency, m.CostMinor = spec.currency, id
		}
		candidates[id] = ProviderCandidate{Resource: p, Denied: id == 1, BudgetBlocked: id == 2}
		byID[id] = m
		route.Targets = append(route.Targets, tgt)
	}
	ranked, events, err := ExplainRoute(route, 11, 0, ProviderBinding{}, ProviderNeeds{}, candidates)
	if err != nil || len(ranked) != 4 || ranked[0].Target.AccountID != 5 || len(events) != 5 || events[0].Reason != "budget_exhausted" {
		t.Fatal("invalid authorized set", ranked, events, err)
	}
	original, originalEvents := slices.Clone(ranked), slices.Clone(events)
	policy := ChannelPolicy{Mode: "performance"}
	for range 100 {
		got, report := policy.orderProviders(ranked, events, byID)
		if len(got) != 4 || len(report) != 5 || report[0] != events[0] {
			t.Fatal("changed the eligibility or disclosed a denied target")
		}
		for i, id := range []int64{4, 6, 3, 5} {
			e := report[i+1]
			if got[i].Target != route.Targets[id-1] || got[i].Reason != "plan_performance" || e.AccountID != id ||
				e.Reason != got[i].Reason || e.RouteVersion != route.Version || (i == 0) != (e.Action == "selected") {
				t.Fatalf("unstable order or mismatched decision: %+v %+v", got, report)
			}
		}
	}
	checkFallback := func(got []ProviderDecision, report []QuotaDecision) {
		t.Helper()
		if !slices.Equal(got, original) || !slices.Equal(report, originalEvents) {
			t.Fatalf("failed to keep deterministic order: %+v %+v", got, report)
		}
	}
	checkFallback(ranked, events)
	checkFallback((ChannelPolicy{Mode: "cost"}).orderProviders(ranked, events, byID))
	for _, m := range []ChannelMetrics{
		{Subscription: true, P95Millis: 1},
		{CostMinor: 1, Currency: "USD", P95Millis: 1},
		{CostMinor: 101, Currency: "CNY", P95Millis: 1},
		{Currency: "CNY", P95Millis: 1},
	} {
		changed := maps.Clone(byID)
		changed[3] = m
		checkFallback(policy.orderProviders(ranked, events, changed))
	}
	delete(byID, 3)
	checkFallback(policy.orderProviders(ranked, events, byID))
	s := &Store{}
	checkFallback(s.OrderPlannedProviders(t.Context(), route, 5, ProviderBinding{}, ranked, events))
	checkFallback(s.OrderPlannedProviders(t.Context(), route, 0, ProviderBinding{AccountID: 5}, ranked, events))
	route.Mode = "manual"
	checkFallback(s.OrderPlannedProviders(t.Context(), route, 0, ProviderBinding{}, ranked, events))
}
