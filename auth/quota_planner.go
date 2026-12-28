package auth

import (
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/codex2api/database"
)

type PlanChannels struct {
	KeyID, Version int64
	Alias          string
	Metrics        map[int64]ChannelMetrics
}
type PlanComparison struct {
	K, Nominal, Traffic, Cost, Outage int
}

func (v PlanComparison) stress() int { return v.Traffic + v.Cost + v.Outage }

// The head has no credentials, host identifiers, session keys or raw prompts.
// Keep logical demand separate from attempts for historical error reports.
type PlanReport struct {
	Managed            bool `json:",omitempty"`
	Resets             []PlanReset
	Stamp              string
	Candidates         []PlanComparison
	Channels           []PlanChannels
	Policy             ChannelPolicy
	Traffic, CostMinor map[string]int64
	Arrivals           []int
}

func stressInputs(in ReplayInput) ([3]ReplayInput, error) {
	// Uniform +10% physical traffic, +20% variable cost and loss of the
	// lexicographically first billing subject (including all its aliases).
	up, cost, out := in, in, in
	up.Loads = slices.Clone(in.Loads)
	total, logical := 0, 0
	for _, l := range in.Loads {
		if l.Arrivals < 0 || l.Attempts < l.Arrivals || l.Attempts > 1_000_000-total {
			return [3]ReplayInput{}, ErrForecast
		}
		total += l.Attempts
		logical += l.Arrivals
	}
	// Round +10% once across all logical arrivals, then continue the same
	// counter for retries. Sparse cohorts must not double the pool load.
	extra := func(offset, count int) int {
		return (offset+count+9)/10 - (offset+9)/10
	}
	first, retry := 0, logical
	for j := range up.Loads {
		l := &up.Loads[j]
		n, r := l.Arrivals, l.Attempts-l.Arrivals
		l.Arrivals += extra(first, n)
		l.Attempts = l.Arrivals + r + extra(retry, r)
		first += n
		retry += r
	}
	cost.Routes = map[DemandKey][]PlanRoute{}
	out.Routes = map[DemandKey][]PlanRoute{}
	var failed string
	for _, routes := range in.Routes {
		for _, r := range routes {
			if r.Budget.Subject == "" || !r.Expires.IsZero() && !in.At.Before(r.Expires) {
				continue
			}
			if failed == "" || r.Budget.Subject < failed {
				failed = r.Budget.Subject
			}
		}
	}
	increase := func(n int64) int64 {
		if n <= 0 || n > math.MaxInt64/6*5 {
			return 0
		}
		return n + 1 + (n-1)/5
	}
	for key, routes := range in.Routes {
		for _, r := range routes {
			if r.Budget.Subject != failed {
				out.Routes[key] = append(out.Routes[key], r)
			}
			r.Costs = maps.Clone(r.Costs)
			for _, w := range r.Budget.Windows {
				d := w.Dimension
				if !w.HardOnly || strings.HasPrefix(d, "spend:") || strings.HasPrefix(d, "wallet:") || strings.HasPrefix(d, "tpm") {
					if r.Costs[d] <= 0 {
						continue
					}
					r.Costs[d] = increase(r.Costs[d])
					if r.Costs[d] == 0 {
						return [3]ReplayInput{}, ErrForecast
					}
				}
			}
			if r.Metrics.CostMinor > 0 {
				r.Metrics.CostMinor = increase(r.Metrics.CostMinor)
				if r.Metrics.CostMinor == 0 {
					return [3]ReplayInput{}, ErrForecast
				}
			}
			cost.Routes[key] = append(cost.Routes[key], r)
		}
	}
	return [3]ReplayInput{up, cost, out}, nil
}

// Build searches a finite family, not a claim of global optimality. A timed
// out comparison cannot publish a partially evaluated winner.
func Build(ctx context.Context, in ReplayInput) (database.QuotaPlan, error) {
	var p database.QuotaPlan
	if err := ctx.Err(); err != nil {
		return p, err
	}
	if in.PolicyVersion <= 0 || in.Hours < 1 || in.Hours > QuotaHorizon || len(in.Loads) == 0 {
		return p, ErrForecast
	}
	stress, err := stressInputs(in)
	if err != nil {
		return p, err
	}
	report := PlanReport{Managed: in.Managed, Stamp: in.Stamp, Channels: in.Channels, Policy: in.Policy, Arrivals: make([]int, in.Hours)}
	for _, l := range in.Loads {
		if l.Hour < 0 || l.Hour >= in.Hours || l.Arrivals < 0 || l.Arrivals > l.Attempts {
			return p, ErrForecast
		}
		report.Arrivals[l.Hour] += l.Arrivals
	}
	var best ReplayResult
	var winner PlanComparison
	// Keep all scenarios visible for comparison. Only enabled scenarios
	// influence the tie-break and the published pressure total.
	score := func(v PlanComparison) int {
		if len(in.StressScenarios) == 0 {
			return v.stress()
		}
		sum := 0
		for _, name := range in.StressScenarios {
			switch name {
			case "traffic":
				sum += v.Traffic
			case "cost":
				sum += v.Cost
			case "outage":
				sum += v.Outage
			}
		}
		return sum
	}
	for _, k := range forecastLevels() {
		base, err := Replay(ctx, in, k)
		if err != nil {
			return p, err
		}
		v := PlanComparison{K: k, Nominal: base.Misses}
		for i, field := range []*int{&v.Traffic, &v.Cost, &v.Outage} {
			result, err := Replay(ctx, stress[i], k)
			if err != nil {
				return p, err
			}
			*field = result.Misses
		}
		report.Candidates = append(report.Candidates, v)
		if best.Segments == nil || betterForecast(v.Nominal, score(v), k, winner.Nominal, score(winner), winner.K) {
			best, winner = base, v
		}
	}
	if err := ctx.Err(); err != nil {
		return p, err
	}
	if best.Demand == 0 {
		return p, ErrForecast
	}
	report.Traffic, report.CostMinor = best.Traffic, best.CostMinor
	report.Resets = planResetTimes(in)
	payload, err := json.Marshal(report)
	if err != nil {
		return p, err
	}
	expires := sooner(best.Segments[0].End, in.At.Add(database.QuotaPlanMaxAge))
	return database.QuotaPlan{Pool: QuotaPlanPool, InputAt: in.At, StartsAt: in.At, ExpiresAt: expires, PolicyVersion: in.PolicyVersion,
		K: winner.K, NominalMisses: winner.Nominal, StressMisses: score(winner), Segments: best.Segments, Payload: payload}, nil
}
