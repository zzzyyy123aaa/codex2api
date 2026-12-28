package database

import (
	"math"
	"math/big"
	"time"
)

// One percentage point is BudgetPP integer units. Non-pp dimensions use
// their own indivisible token, request or currency units. Quoted costs must
// always be rounded up before conversion to the ledger's unit.
const BudgetPP int64 = 1_000_000
const budgetFraction int64 = 1_000_000_000

// BudgetWindow is one generation of one dimension. Zero Pause and Limit
// mean absent. External is a rate per hour. Reserve is the safety margin,
// Pending the sum of charges not yet covered by an observation.
// HardOnly is for non-paced hard limits, e.g. a wallet or a minute counter.
type BudgetWindow struct {
	Dimension, Generation               string
	Target, Pause, Limit                int64
	Used, Pending, Reserve, External    int64
	Balance, Burst, Standard, Remainder int64
	Last, Reset, FreshUntil             time.Time
	HardOnly                            bool
	// WalletScale is the number of ledger units per credit, independent
	// of model tariffs. Only a trusted wallet snapshot supplies this.
	WalletScale int64 `json:",omitempty"`
}

type BudgetLimits struct {
	Safe, Active     int
	MaxRate, MixRate float64 // tasks/hour, zero means no extra bound / use the job rate
	Service          time.Duration
	Utilization      float64
}

type BudgetPreview struct {
	Ready             bool
	Windows           []BudgetWindow
	Reason, Dimension string
	Rate, Weight      float64
	Concurrency       int
	Next              time.Time // zero when a fresh observation or release is needed
	Cost              int64     // quoted units of the limiting dimension
}

func (w BudgetWindow) Remaining() int64 {
	r := w.Target
	if r <= 0 || w.Pause < 0 || w.Limit < 0 {
		return 0
	}
	for _, ceiling := range [...]int64{w.Pause, w.Limit} {
		if ceiling > 0 {
			r = min(r, ceiling)
		}
	}
	// Subtract one term at a time. An overflowing debt must never turn
	// into a positive budget.
	for _, used := range [...]int64{w.Used, w.Pending, w.Reserve} {
		if used < 0 || used >= r {
			return 0
		}
		r -= used
	}
	return r
}

func (w BudgetWindow) Cap() int64 {
	if w.HardOnly {
		return w.Remaining()
	}
	if w.Burst != 0 {
		return max(0, w.Burst)
	}
	if w.Standard > math.MaxInt64/2 {
		return math.MaxInt64
	}
	return max(0, w.Standard) * 2
}

// NewBudgetWindow is only for a trusted new generation. Reopening the DB,
// refreshing a credential or changing policy must never invoke this path.
func NewBudgetWindow(w BudgetWindow, now time.Time) BudgetWindow {
	w.Last, w.Remainder = now, 0
	w.Balance = min(max(0, w.Standard), w.Remaining(), w.Cap())
	if w.HardOnly {
		w.Balance = 0
	}
	return w
}

func (w BudgetWindow) capBalance() BudgetWindow {
	if cap := min(w.Remaining(), w.Cap()); w.Balance >= cap {
		w.Balance, w.Remainder = cap, 0
	}
	return w
}

// Numerical units here are 1e-9 of the ledger's smallest unit. Big integers
// are confined to products of fixed-point quantities and nanoseconds. They
// also handle a negative balance at the full signed range without overflow.
func (w BudgetWindow) fraction() *big.Int {
	v := new(big.Int).Mul(big.NewInt(w.Balance), big.NewInt(budgetFraction))
	return v.Add(v, big.NewInt(w.Remainder))
}

// Return the refill fraction per nanosecond, ((R-B)/T - e/hour).
func (w BudgetWindow) refill() (numer, denom *big.Int) {
	t := big.NewInt(int64(w.Reset.Sub(w.Last)))
	h := big.NewInt(int64(time.Hour))
	numer = new(big.Int).Mul(big.NewInt(w.Remaining()), big.NewInt(budgetFraction))
	numer.Sub(numer, w.fraction()).Mul(numer, h)
	out := new(big.Int).Mul(big.NewInt(w.External), big.NewInt(budgetFraction))
	numer.Sub(numer, out.Mul(out, t))
	return numer, new(big.Int).Mul(t, h)
}

// AdvanceWindow uses the previous state up to the event time. It never
// rolls a generation forward without a trusted new observation.
func AdvanceWindow(w BudgetWindow, now time.Time) BudgetWindow {
	if w.HardOnly {
		return w
	}
	w = w.capBalance()
	if w.Last.IsZero() || w.External < 0 || w.Remainder < 0 || w.Remainder >= budgetFraction {
		return w
	}
	stop := now
	if stop.After(w.Reset) {
		stop = w.Reset
	}
	if stop.After(w.FreshUntil) {
		stop = w.FreshUntil
	}
	if !stop.After(w.Last) {
		return w
	}
	n, d := w.refill()
	if n.Sign() > 0 {
		n.Mul(n, big.NewInt(int64(stop.Sub(w.Last))))
		v := w.fraction()
		v.Add(v, n.Quo(n, d))
		q, r := new(big.Int), new(big.Int)
		q.DivMod(v, big.NewInt(budgetFraction), r)
		w.Balance, w.Remainder = q.Int64(), r.Int64()
	}
	w.Last = stop
	return w.capBalance()
}

func (w BudgetWindow) nextCredit(cost int64) time.Time {
	n, d := w.refill()
	if n.Sign() <= 0 || d.Sign() <= 0 {
		return time.Time{}
	}
	gap := new(big.Int).Mul(big.NewInt(cost), big.NewInt(budgetFraction))
	gap.Sub(gap, w.fraction()).Mul(gap, d)
	// ceil to the first nanosecond at which the full quote is covered.
	gap.Add(gap, n).Sub(gap, big.NewInt(1)).Quo(gap, n)
	if !gap.IsInt64() {
		return time.Time{}
	}
	next := w.Last.Add(time.Duration(gap.Int64()))
	if !next.Before(w.Reset) || !next.Before(w.FreshUntil) {
		return time.Time{}
	}
	return next
}

// Subtract the external rate before converting to a floating-point weight.
// For example, 11 units over 11 minutes minus 60/hour must be exactly zero
// even when the duration in fractional hours rounds down.
func (w BudgetWindow) sustainableRate(left, cost int64, now time.Time) float64 {
	t := big.NewInt(int64(w.Reset.Sub(now)))
	n := new(big.Int).Mul(big.NewInt(left), big.NewInt(int64(time.Hour)))
	n.Sub(n, new(big.Int).Mul(big.NewInt(w.External), t))
	if n.Sign() <= 0 {
		return 0
	}
	d := new(big.Int).Mul(t, big.NewInt(cost))
	rate, _ := new(big.Rat).SetFrac(n, d).Float64()
	return rate
}

// PreviewBudget is shared by the read path and the locked recheck. No
// caller-owned map or window is mutated and no reservation is created.
func PreviewBudget(windows []BudgetWindow, costs map[string]int64, limits BudgetLimits, now time.Time) BudgetPreview {
	p := BudgetPreview{Windows: make([]BudgetWindow, len(windows)), Reason: "unavailable"}
	if len(windows) == 0 || len(windows) != len(costs) || now.IsZero() {
		p.Reason = "quote_missing"
		return p
	}
	if limits.Safe <= 0 || limits.Active < 0 || limits.Service < 0 ||
		!(limits.Utilization >= 0 && limits.Utilization <= 1) ||
		!(limits.MaxRate >= 0 && limits.MaxRate < math.Inf(1)) ||
		!(limits.MixRate >= 0 && limits.MixRate < math.Inf(1)) {
		p.Reason = "capacity"
		return p
	}
	slowest := math.Inf(1)
	seen := make(map[string]bool, len(windows))
	blocked := false
	unknown := false
	block := func(w BudgetWindow, reason string, next time.Time) {
		if !blocked || !unknown && (next.IsZero() || next.After(p.Next)) {
			p.Dimension, p.Cost, p.Reason, p.Next = w.Dimension, costs[w.Dimension], reason, next
		}
		blocked = true
		unknown = unknown || next.IsZero()
	}
	for i, w := range windows {
		cost := costs[w.Dimension]
		if w.Dimension == "" || seen[w.Dimension] || cost <= 0 {
			block(w, "quote_missing", time.Time{})
			continue
		}
		seen[w.Dimension] = true
		if w.Generation == "" || w.Last.IsZero() || now.Before(w.Last) ||
			!now.Before(w.Reset) || !now.Before(w.FreshUntil) {
			block(w, "observation_stale", time.Time{})
			continue
		}
		if w.External < 0 || w.Remainder < 0 || w.Remainder >= budgetFraction ||
			w.Used < 0 || w.Pending < 0 || w.Reserve < 0 || w.Pause < 0 || w.Limit < 0 ||
			!w.HardOnly && (w.Standard <= 0 || w.Burst < 0) {
			block(w, "usage_conflict", time.Time{})
			continue
		}
		w = AdvanceWindow(w, now)
		p.Windows[i] = w
		left := w.Remaining()
		if left < cost {
			block(w, "budget_exhausted", time.Time{})
			continue
		}
		if w.HardOnly {
			continue
		}
		if cost > w.Cap() {
			block(w, "burst_exceeded", time.Time{})
			continue
		}
		rate := w.sustainableRate(left, cost, now)
		if !(rate > 0) {
			block(w, "rate_zero", time.Time{})
			slowest = 0
			continue
		}
		if rate < slowest {
			slowest = rate
			if !blocked {
				p.Dimension, p.Cost = w.Dimension, cost
			}
		}
		if w.Balance < cost {
			block(w, "credit_wait", w.nextCredit(cost))
		}
	}
	if limits.MaxRate > 0 {
		slowest = min(slowest, limits.MaxRate)
	}
	if math.IsInf(slowest, 1) {
		// A hard-only subject is limited by the configured cap. Its unit
		// weight does not pretend wallet units are tasks per hour.
		p.Weight = 1
		p.Concurrency = limits.Safe
	} else if slowest > 0 {
		p.Rate, p.Weight = slowest, slowest
		rate := slowest
		if limits.MixRate > 0 {
			rate = limits.MixRate
			if limits.MaxRate > 0 {
				rate = min(rate, limits.MaxRate)
			}
		}
		rho := limits.Utilization
		if rho == 0 {
			rho = 0.8
		}
		c := max(1.0, math.Ceil(rate*limits.Service.Hours()/rho))
		p.Concurrency = limits.Safe
		if c < float64(limits.Safe) {
			p.Concurrency = int(c)
		}
	}
	if blocked {
		// The quoted time must be feasible for every dimension, including
		// a currently ready wallet or a window whose evidence expires first.
		if !p.Next.IsZero() {
			for _, w := range p.Windows {
				if !p.Next.Before(w.FreshUntil) || !p.Next.Before(w.Reset) {
					p.Next = time.Time{}
					break
				}
			}
		}
		return p
	}
	if limits.Active >= p.Concurrency {
		p.Reason = "capacity"
		return p
	}
	p.Ready, p.Reason = true, "ready"
	return p
}
