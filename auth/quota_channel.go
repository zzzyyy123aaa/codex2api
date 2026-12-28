package auth

import (
	"cmp"
	"context"
	"math"
	"slices"

	"github.com/codex2api/database"
)

// ChannelMetrics contains estimates for one authorized target. ErrorRate is
// a fraction. CostMinor stays in the target's native currency.
type ChannelMetrics struct {
	CostMinor                            int64
	Currency                             string
	P95Millis, ErrorRate, Gap, Migration float64
	Subscription                         bool
}

type ChannelPolicy struct {
	Mode string
	// In order: marginal cost, P95 first token, error rate, projected
	// shortfall and migration cost. Balanced weights must sum to one.
	Weights [5]float64
	// Common valuation units per native minor unit, for comparison only.
	Rates map[string]float64
}

// ChannelScores returns lower-is-better scores in input order. Normalize
// over the eligible set only. Constant dimensions contribute zero.
func (p ChannelPolicy) ChannelScores(metrics []ChannelMetrics) ([]float64, error) {
	scores := make([]float64, len(metrics))
	var weights [5]float64
	switch p.Mode {
	case "", "subscription":
		for i, m := range metrics {
			if !m.Subscription {
				scores[i] = 1
			}
		}
		return scores, nil
	case "cost":
		weights[0] = 1
	case "performance":
		weights[1] = 1
	case "balanced":
		var total float64
		weights = p.Weights
		for _, w := range weights {
			if !(w >= 0 && w <= 1) {
				return nil, ErrProviderPolicy
			}
			total += w
		}
		if math.Abs(total-1) > 1e-12 {
			return nil, ErrProviderPolicy
		}
	default:
		return nil, ErrProviderPolicy
	}

	// No FX quote is needed to compare costs in the same currency. For
	// mixed currencies require an explicit rate even for the numeraire.
	currency, mixed := "", false
	if weights[0] > 0 {
		for _, m := range metrics {
			if m.Subscription && (m.CostMinor == 0 || m.Currency == "credits") {
				continue
			}
			if m.CostMinor <= 0 || (m.Currency != "USD" && m.Currency != "CNY") {
				return nil, ErrProviderPolicy
			}
			if currency != "" && m.Currency != currency {
				mixed = true
			}
			currency = m.Currency
		}
	}
	values := make([][5]float64, len(metrics))
	var lo, hi [5]float64
	for i, m := range metrics {
		cost := float64(m.CostMinor)
		if m.Subscription && m.Currency == "credits" && cost > 0 {
			// Verified Pass credits have no marginal cash spend. Their
			// hard wallet debit is still recorded in native units.
			cost = 0
		}
		if mixed && cost > 0 {
			cost *= p.Rates[m.Currency]
			if !(cost > 0) {
				return nil, ErrProviderPolicy
			}
		}
		if weights[1] > 0 && m.P95Millis == 0 || m.ErrorRate > 1 {
			return nil, ErrProviderPolicy
		}
		values[i] = [5]float64{cost, m.P95Millis, m.ErrorRate, m.Gap, m.Migration}
		for j, v := range values[i] {
			if !(v >= 0 && v <= math.MaxFloat64) {
				return nil, ErrProviderPolicy
			}
			if i == 0 || v < lo[j] {
				lo[j] = v
			}
			hi[j] = max(hi[j], v)
		}
	}
	for i, row := range values {
		for j, v := range row {
			if hi[j] > lo[j] {
				scores[i] += weights[j] * ((v - lo[j]) / (hi[j] - lo[j]))
			}
		}
	}
	return scores, nil
}

// OrderPlannedProviders can only permute the output of ExplainRoute. Both
// preview and the final pre-send check use the same projection, without
// advancing a cursor or reserving quota.
func (s *Store) OrderPlannedProviders(ctx context.Context, route database.ProviderRoute, pinned int64, binding ProviderBinding, ranked []ProviderDecision, events []QuotaDecision) ([]ProviderDecision, []QuotaDecision) {
	if s == nil || !route.Enabled || route.Mode != "auto" || pinned != 0 || binding.AccountID != 0 || len(ranked) < 2 {
		return ranked, events
	}
	policy, byID, ok := s.channelForecast(ctx, route.KeyID, route.Alias, route.Version)
	if !ok || ctx.Err() != nil {
		return ranked, events
	}
	return policy.orderProviders(ranked, events, byID)
}

func (p ChannelPolicy) orderProviders(ranked []ProviderDecision, events []QuotaDecision, byID map[int64]ChannelMetrics) ([]ProviderDecision, []QuotaDecision) {
	// ExplainRoute already orders subscriptions first and appends all
	// selected/eligible events after the immutable exclusions.
	offset := len(events) - len(ranked)
	if p.Mode == "" || p.Mode == "subscription" || offset < 0 {
		return ranked, events
	}
	metrics := make([]ChannelMetrics, len(ranked))
	order := make([]int, len(ranked))
	for i, d := range ranked {
		m, ok := byID[d.Target.AccountID]
		if !ok || m.Subscription != (d.Reason == "subscription") ||
			(!m.Subscription && (m.Currency != d.Target.Currency || m.CostMinor <= 0 || m.CostMinor > d.Target.PaidLimitMinor)) ||
			(d.Platform == "kilo" && (!m.Subscription || m.Currency != "credits" || m.CostMinor <= 0)) ||
			(d.Platform == "codex" && (!m.Subscription || m.CostMinor != 0)) ||
			events[offset+i].AccountID != d.Target.AccountID {
			return ranked, events
		}
		metrics[i], order[i] = m, i
	}
	scores, err := p.ChannelScores(metrics)
	if err != nil {
		return ranked, events
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(scores[a], scores[b]) })
	out, report := slices.Clone(ranked), slices.Clone(events)
	for i, j := range order {
		out[i] = ranked[j]
		out[i].Reason = "plan_" + p.Mode
		report[offset+i] = events[offset+j]
		report[offset+i].Reason = out[i].Reason
		report[offset+i].Action = events[offset+i].Action
	}
	return out, report
}
