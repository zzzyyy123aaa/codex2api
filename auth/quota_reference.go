package auth

import (
	"fmt"
	"math"
)

// PreferEarly spreads k earliest-weekly-reset choices over every 16 arrivals.
// n is the zero-based arrival sequence, including requests that timed out.
func PreferEarly(n int64, k int) bool {
	return n >= 0 && k > 0 && k <= 16 && (int(n%16)*k)%16+k >= 16
}

func forecastLevels() []int { return []int{0, 4, 8, 12, 14, 15, 16} }

func betterForecast(nominal, stress, k, bestNominal, bestStress, bestK int) bool {
	if nominal != bestNominal {
		return nominal < bestNominal
	}
	if stress != bestStress {
		return stress < bestStress
	}
	return k < bestK
}

// The offline reference below mirrors simulations/rolling.cjs. Its fixed
// prices, instantaneous confirmations and independent clocks are synthetic.
// Keep its floating-point credit and uncapped SWRR history separate from the
// live ledger and scheduler. All times are integer seconds unless specified.
const (
	referenceHour     = 3600
	referenceDeadline = 30
	referenceEpsilon  = 1e-8
)

type referenceAccount struct {
	remaining [2]int // standard calls, 0.50 pp short and 0.05 pp weekly
	credit    [2]float64
	reset     [2]int
	turns     float64
	served    int
	busyUntil int
}

// Value copies of the pool isolate each lookahead, including in-flight work.
type referencePool struct {
	now      int
	accounts [3]referenceAccount
}

func newReferencePool() referencePool {
	account := func(short, shortHours, weekly, weeklyHours int) referenceAccount {
		return referenceAccount{
			remaining: [2]int{(90 - short) * 2, (85 - weekly) * 20},
			credit:    [2]float64{1, 1},
			reset:     [2]int{shortHours * referenceHour, weeklyHours * referenceHour},
		}
	}
	return referencePool{accounts: [3]referenceAccount{
		account(70, 2, 60, 100), account(72, 3, 37, 48), account(40, 4, 49, 40),
	}}
}

// Hundredths of a percentage point are exact for both reference prices.
func (a *referenceAccount) used(w int) int {
	return [2]int{9000, 8500}[w] - [2]int{50, 5}[w]*a.remaining[w]
}

type referenceReset struct {
	account, window, at, used int
}

func (p *referencePool) advance(at int, log *[]referenceReset) {
	for i := range p.accounts {
		a := &p.accounts[i]
		for w := range a.reset {
			start := p.now
			for a.reset[w] <= at {
				start = a.reset[w]
				if log != nil {
					*log = append(*log, referenceReset{i, w, start, a.used(w)})
				}
				a.remaining[w], a.credit[w] = [2]int{180, 1700}[w], 1
				a.reset[w] += [2]int{5, 168}[w] * referenceHour
			}
			// Unissued credit decreases linearly until the two-call cap binds.
			r, b := float64(a.remaining[w]), a.credit[w]
			fraction := float64(at-start) / float64(a.reset[w]-start)
			a.credit[w] = min(r, 2, b+max(0, r-b)*fraction)
		}
	}
	p.now = at
}

func (p *referencePool) choose(early bool) *referenceAccount {
	var best *referenceAccount
	var total float64
	for i := range p.accounts {
		a := &p.accounts[i]
		if a.busyUntil > p.now || a.remaining[0] < 1 || a.remaining[1] < 1 ||
			a.credit[0]+referenceEpsilon < 1 || a.credit[1]+referenceEpsilon < 1 {
			continue
		}
		if early {
			if best == nil || a.reset[1] < best.reset[1] {
				best = a
			}
			continue
		}
		rate := min(float64(a.remaining[0])/float64(a.reset[0]-p.now),
			float64(a.remaining[1])/float64(a.reset[1]-p.now))
		total += rate
		a.turns += rate
		if best == nil || a.turns > best.turns {
			best = a
		}
	}
	if best != nil && !early {
		best.turns -= total
	}
	return best
}

func (p *referencePool) dispatch(at int, early bool, log *[]referenceReset) (*referenceAccount, int) {
	for wait := 0; wait <= referenceDeadline; wait++ {
		p.advance(at+wait, log)
		a := p.choose(early)
		if a == nil {
			continue
		}
		for w := range a.remaining {
			a.remaining[w]--
			a.credit[w]--
		}
		a.served++
		a.busyUntil = p.now + 20
		return a, wait
	}
	return nil, -1
}

func referenceOffset(j, rate int) int { return (j*referenceHour + rate - 1) / rate }

func (p referencePool) preview(rates []int, k, seq, cutoff int) int {
	start, lost := p.now, 0
	for h, rate := range rates {
		for j := range rate {
			at := start + h*referenceHour + referenceOffset(j, rate)
			_, wait := p.dispatch(at, PreferEarly(int64(seq), k), nil)
			seq++
			if wait < 0 {
				lost++
				if lost >= cutoff {
					return lost
				}
			}
		}
	}
	return lost
}

type referenceOptions struct {
	mode                       string // swrr, early or rolling (default)
	horizon, initial, forecast int    // hours, initial prior and fixed forecast override
	stress, activate           int    // additional arrivals/hour, first enabled hour
	seasonal                   bool   // repeat the last 24 completed hours
}

type referencePlan struct {
	hour, rate, k, nominal, stress, baseline int
}

func (c referenceOptions) plan(pool referencePool, past []int, seq int) referencePlan {
	p := referencePlan{hour: len(past), rate: c.initial}
	if c.forecast > 0 {
		p.rate = c.forecast
	} else if len(past) >= 4 {
		total := 0
		for _, n := range past[len(past)-4:] {
			total += n
		}
		p.rate = (total + 2) / 4 // nearest integer, ties up as in Math.round
	}
	switch c.mode {
	case "early":
		p.k = 16
		return p
	case "swrr":
		return p
	}
	rates, high := make([]int, c.horizon), make([]int, c.horizon)
	for i := range rates {
		rates[i] = p.rate
		if c.seasonal && len(past) >= 24 {
			rates[i] = past[len(past)-24+i%24]
		}
		high[i] = min(60, rates[i]+c.stress)
	}
	p.nominal = math.MaxInt - 1
	for _, k := range forecastLevels() {
		missed := pool.preview(rates, k, seq, p.nominal+1)
		if k == 0 {
			p.baseline = missed
		}
		if missed > p.nominal {
			continue
		}
		extra := missed
		if c.stress != 0 {
			extra = pool.preview(high, k, seq, math.MaxInt)
		}
		if betterForecast(missed, extra, k, p.nominal, p.stress, p.k) {
			p.k, p.nominal, p.stress = k, missed, extra
		}
		if missed == 0 && extra == 0 {
			break
		}
	}
	return p
}

type referenceObservation struct {
	minutes int
	rows    [3][3]int // sent, short usage, weekly usage
}

type referenceResult struct {
	offered, sent, lost, delayed, maxWait int
	firstLostHour, lastLostHour           int
	history                               []referenceObservation
	snapshots                             []referencePool
	resets                                []referenceReset
	plans                                 []referencePlan
}

// replayReference takes hourly offered demand. At most 60 arrivals/hour
// guarantees that a 30s wait plus 20s of service ends before the next arrival.
func replayReference(arrivals []int, c referenceOptions) (referenceResult, error) {
	r := referenceResult{firstLostHour: -1, lastLostHour: -1}
	if c.horizon == 0 {
		c.horizon = 168
	}
	if c.initial == 0 {
		c.initial = 30
	}
	if (c.mode != "" && c.mode != "rolling" && c.mode != "early" && c.mode != "swrr") ||
		c.horizon < 1 || c.horizon > 168 || c.initial < 1 || c.initial > 60 ||
		c.forecast < 0 || c.forecast > 60 || c.stress < 0 || c.stress > 60 || c.activate < 0 {
		return r, fmt.Errorf("invalid reference options")
	}
	pool := newReferencePool()
	var k int
	for h := range arrivals {
		start := h * referenceHour
		pool.advance(start, &r.resets)
		if h%4 == 0 {
			plan := c.plan(pool, arrivals[:h:h], r.offered)
			r.plans = append(r.plans, plan)
			k = plan.k
		}
		r.snapshots = append(r.snapshots, pool)
		rate := arrivals[h]
		if rate < 1 || rate > 60 {
			return r, fmt.Errorf("invalid reference demand at hour %d", h)
		}
		j := 0
		for m := 10; m <= 60; m += 10 {
			for j < rate && referenceOffset(j, rate) < m*60 {
				early := h >= c.activate && PreferEarly(int64(r.offered), k)
				a, wait := pool.dispatch(start+referenceOffset(j, rate), early, &r.resets)
				j++
				r.offered++
				if a == nil {
					if r.lost == 0 {
						r.firstLostHour = h
					}
					r.lastLostHour = h
					r.lost++
					continue
				}
				for w := range a.remaining {
					if a.remaining[w] <= 0 || a.credit[w] < -referenceEpsilon {
						return r, fmt.Errorf("reference ceiling or credit violation at second %d, window %d", pool.now, w)
					}
				}
				r.maxWait = max(r.maxWait, wait)
				if wait > 0 {
					r.delayed++
				}
			}
			point := referenceObservation{minutes: h*60 + m}
			for i, a := range pool.accounts {
				point.rows[i] = [3]int{a.served, a.used(0), a.used(1)}
			}
			r.history = append(r.history, point)
		}
	}
	for _, a := range pool.accounts {
		r.sent += a.served
	}
	return r, nil
}

// weeklyUpper uses the reference snapshot's five-decimal credit precision.
// The closed form only applies before any of the weekly resets.
func (p referencePool) weeklyUpper(seconds int) ([3]int, bool) {
	var upper [3]int
	for i, a := range p.accounts {
		left := a.reset[1] - p.now
		if seconds < 0 || seconds >= left {
			return [3]int{}, false
		}
		b := math.Round(a.credit[1]*1e5) / 1e5
		upper[i] = int(math.Floor(b + (float64(a.remaining[1])-b)*float64(seconds)/float64(left) + referenceEpsilon))
	}
	return upper, true
}
