package auth

import (
	"container/heap"
	"context"
	"maps"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/database"
)

func accountPlanKey(id int64) string { return "account:" + strconv.FormatInt(id, 10) }

type PlanInterval struct{ Start, End time.Time }

// PlanRoute is one edge of the authorized graph at the cutoff. A model alias
// and region are resolved BEFORE creating this edge. No substitution can be
// inferred from a similar model name or a shared billing identity.
type PlanRoute struct {
	ID, Priority            int64
	Tier                    int
	Platform, PersonalScope string
	Budget                  database.QuotaBudget
	Costs                   map[string]int64
	Pauses                  map[string]int64
	Metrics                 ChannelMetrics
	PaidAllowed             bool
	Expires                 time.Time
	Offline                 []PlanInterval // zero end means no confirmed recovery (e.g. 429)
}
type ReplayInput struct {
	Managed                 bool
	StressScenarios         []string
	At                      time.Time
	Hours                   int
	PolicyVersion, Sequence int64
	History                 map[int64]float64
	Loads                   []ForecastLoad
	Routes                  map[DemandKey][]PlanRoute
	Policy                  ChannelPolicy
	Stamp                   string
	Channels                []PlanChannels
}
type ReplayResult struct {
	Demand, Sent, Misses int
	Sequence             int64
	History              map[int64]float64
	Traffic, CostMinor   map[string]int64
	Segments             []database.QuotaPlanSegment
}
type replayWindow struct {
	source, value BudgetWindow
	period        time.Duration
	protected     map[time.Time]int64
	releases      []time.Time
	initial       map[*replaySlots]bool
	initialEnd    time.Time
	initialUnits  int64
}
type replaySlots struct {
	active     int
	initialEnd time.Time
	releases   []time.Time
}
type replayEdge struct {
	*PlanRoute
	windows []*replayWindow
	slots   *replaySlots
	ordered bool
}
type replayTurn struct {
	logical        *replayLogical
	retry          *replayTurn
	protectedAt    time.Time
	extra          bool
	at, deadline   time.Time
	group          DemandKey
	service        time.Duration
	segment, index int
	early, started bool
}
type replayLogical struct {
	issued, early bool
	paid          map[*replayWindow]bool
}
type turns []*replayTurn

func (q turns) Len() int      { return len(q) }
func (q turns) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q turns) Less(i, j int) bool {
	a, b := q[i], q[j]
	if !a.at.Equal(b.at) {
		return a.at.Before(b.at)
	}
	if cmp := compareDemand(a.group, b.group); cmp != 0 {
		return cmp < 0
	}
	return a.index < b.index
}
func (q *turns) Push(x any) { *q = append(*q, x.(*replayTurn)) }
func (q *turns) Pop() any   { i := len(*q) - 1; v := (*q)[i]; *q = (*q)[:i]; return v }

func projectionPeriod(w BudgetWindow) time.Duration {
	switch w.Dimension {
	case "5h":
		return 5 * time.Hour
	case "long":
		return 168 * time.Hour
	}
	if strings.HasPrefix(w.Dimension, "rpm") || strings.HasPrefix(w.Dimension, "tpm") {
		return time.Minute
	}
	return 0 // no guessed renewal for credits, unknown products or cash
}
func (w *replayWindow) cycle(at time.Time) time.Time {
	if at.Before(w.source.Reset) || w.period == 0 {
		return w.source.Reset
	}
	return w.source.Reset.Add((at.Sub(w.source.Reset)/w.period + 1) * w.period)
}
func (w *replayWindow) advance(at time.Time) {
	if !at.Before(w.value.Reset) && w.period > 0 {
		reset := w.cycle(at)
		v := w.value
		v.Used, v.Pending = 0, 0
		v.Reset, v.FreshUntil = reset, reset
		w.value = database.NewBudgetWindow(v, reset.Add(-w.period))
	}
	if w.initialUnits > 0 && !at.Before(w.initialEnd) {
		w.value.Pending -= w.initialUnits
		w.initialUnits = 0
	}
	for len(w.releases) > 0 && !at.Before(w.releases[0]) {
		w.value.Pending--
		w.releases = w.releases[1:]
	}
}
func sooner(current, t time.Time) time.Time {
	if !t.IsZero() && (current.IsZero() || t.Before(current)) {
		return t
	}
	return current
}
func addRelease(q []time.Time, t time.Time) []time.Time {
	i, _ := slices.BinarySearchFunc(q, t, time.Time.Compare)
	return slices.Insert(q, i, t)
}

type replayGraph struct {
	edges map[DemandKey][]*replayEdge
	cuts  []time.Time
}

// Shared dimensions (e.g. a provider wallet) and local dimensions use the
// ledger's own scope keys. Conflicting snapshots invalidate the entire build.
func prepareReplay(ctx context.Context, in ReplayInput) (replayGraph, error) {
	until := in.At.Add(time.Duration(in.Hours) * time.Hour)
	g := replayGraph{edges: make(map[DemandKey][]*replayEdge)}
	cuts := map[time.Time]bool{}
	cut := func(t time.Time) {
		if t.After(in.At) && t.Before(until) {
			cuts[t.UTC()] = true
		}
	}
	for t := in.At; t.Before(until); t = t.Add(time.Hour) {
		cuts[t.UTC()] = true
	}
	cuts[until.UTC()] = true
	for _, l := range in.Loads {
		cut(l.ScheduledAt)
	}
	windows := map[[2]string]*replayWindow{}
	slots := map[string]*replaySlots{}
	for key, routes := range in.Routes {
		if err := ctx.Err(); err != nil {
			return g, err
		}
		seen := map[int64]bool{}
		// If metrics disagree between cost/feature classes there is no
		// publishable order for this alias. Follow ExplainRoute in that case.
		ordered := true
		if id, provider := strings.CutPrefix(key.Scope, "provider:"); provider && !key.locked() {
			ordered = false
			for _, ch := range in.Channels {
				if ch.Alias == key.Model && strconv.FormatInt(ch.KeyID, 10) == id && len(ch.Metrics) >= 2 {
					ordered = true
					break
				}
			}
		}
		for i := range routes {
			if i%256 == 0 && ctx.Err() != nil {
				return g, ctx.Err()
			}
			r := &routes[i]
			b := r.Budget
			if r.ID < 1 || b.Subject == "" || len(b.Windows) == 0 || len(b.Windows) != len(r.Costs) {
				continue
			}
			if key.Binding == "personal" || r.PersonalScope != "" || strings.HasPrefix(key.Scope, "personal:") {
				if key.Binding != "personal" || !strings.HasPrefix(key.Scope, "personal:") || key.Scope != r.PersonalScope || key.Subject != key.Scope || r.Expires.IsZero() {
					continue
				}
			} else if !pinnedSubject(key, r.ID, b.Subject) {
				continue
			}
			if !r.Expires.IsZero() && !in.At.Before(r.Expires) {
				continue
			}
			if !r.Metrics.Subscription && (!r.PaidAllowed || r.Metrics.CostMinor <= 0 || r.Metrics.Currency == "") {
				continue
			}
			if seen[r.ID] {
				return g, ErrForecast
			}
			seen[r.ID] = true
			if slots[b.Subject] == nil {
				slots[b.Subject] = &replaySlots{active: b.Limits.Active, initialEnd: in.At.Add(b.Limits.Service)}
			} else if slots[b.Subject].active != b.Limits.Active || !slots[b.Subject].initialEnd.Equal(in.At.Add(b.Limits.Service)) {
				return g, ErrForecast
			}
			e := &replayEdge{PlanRoute: r, slots: slots[b.Subject], ordered: ordered}
			valid := true
			wallet := false
			for _, w := range b.Windows {
				d := w.Dimension
				if w.Last.After(in.At) || !w.FreshUntil.After(in.At) || !w.Reset.After(in.At) || r.Costs[d] <= 0 {
					valid = false
					break
				}
				if strings.HasPrefix(d, "spend:") || strings.HasPrefix(d, "wallet:") {
					if r.Metrics.CostMinor != r.Costs[d] || strings.HasPrefix(d, "spend:") && !strings.HasPrefix(d, "spend:"+r.Metrics.Currency+":") || strings.HasPrefix(d, "wallet:") && r.Metrics.Currency != "credits" {
						valid = false
						break
					}
					wallet = true
				}
				scope := b.Shared[d]
				if scope == "" {
					scope = b.Subject
				}
				k := [2]string{scope, d}
				a := windows[k]
				if a == nil {
					a = &replayWindow{source: w, value: w, period: projectionPeriod(w)}
					// Project ongoing probes only for a currently trusted periodic
					// dimension. This never extends the lifetime of the live observation.
					if a.period > 0 {
						a.value.FreshUntil = w.Reset
					}
					windows[k] = a
					cut(a.value.FreshUntil)
					cut(w.Reset)
					if a.period > 0 {
						// Keep near-term minute boundaries. Long-range reports
						// aggregate them hourly, but every attempt still advances
						// through its exact generation in preview.
						last := until
						if a.period < time.Hour {
							last = in.At.Add(time.Hour)
						}
						for t := w.Reset.Add(a.period); t.Before(last); t = t.Add(a.period) {
							cut(t)
						}
					}
				} else if a.source != w {
					return g, ErrForecast
				}
				e.windows = append(e.windows, a)
			}
			if !valid || !r.Metrics.Subscription && !wallet {
				continue
			}
			// A shared concurrency hold ends with the in-flight attempt.
			// Count each subject once across aliases. Retain unmatched
			// pending units and wait for the latest known service end.
			for _, w := range e.windows {
				if !strings.HasPrefix(w.source.Dimension, "concurrency:") || !w.source.HardOnly ||
					b.Limits.Active <= 0 || b.Limits.Service <= 0 || w.initial[e.slots] || w.source.Pending <= 0 {
					continue
				}
				if w.initial == nil {
					w.initial = map[*replaySlots]bool{}
				}
				w.initial[e.slots] = true
				w.initialUnits += min(int64(b.Limits.Active), w.source.Pending-w.initialUnits)
				if e.slots.initialEnd.After(w.initialEnd) {
					w.initialEnd = e.slots.initialEnd
				}
			}
			cut(r.Expires)
			for _, o := range r.Offline {
				cut(o.Start)
				cut(o.End)
			}
			g.edges[key] = append(g.edges[key], e)
		}
		if key.locked() && len(g.edges[key]) > 1 {
			return g, ErrForecast
		}
	}
	g.cuts = slices.SortedFunc(maps.Keys(cuts), time.Time.Compare)
	return g, nil
}

// Reserve future non-migratable demand against its exact reset generation.
// This is a private floor on the copy, never a real reservation.
func (g replayGraph) protect(t *replayTurn, delta int64) error {
	es := g.edges[t.group]
	if !t.group.locked() || len(es) != 1 {
		return nil
	}
	e := es[0]
	arrival := t.protectedAt
	if delta > 0 {
		arrival = t.at
		// A known outage may defer this turn into the next generation.
		// Unknown recovery, expired rights and hard limits never renew.
		for {
			before := arrival
			for _, o := range e.Offline {
				if !arrival.Before(o.Start) && (o.End.IsZero() || arrival.Before(o.End)) {
					if o.End.IsZero() {
						return nil
					}
					arrival = o.End
				}
			}
			if arrival.Equal(before) {
				break
			}
		}
		if arrival.After(t.deadline) || !e.Expires.IsZero() && !arrival.Before(e.Expires) {
			return nil
		}
		for _, w := range e.windows {
			if w.period == 0 && (!arrival.Before(w.source.Reset) || !arrival.Before(w.source.FreshUntil)) {
				return nil
			}
		}
		t.protectedAt = arrival
	} else if arrival.IsZero() {
		return nil
	} else {
		t.protectedAt = time.Time{}
	}
	for _, w := range e.windows {
		d := w.source.Dimension
		if strings.HasPrefix(d, "concurrency:") || t.extra && strings.HasPrefix(d, "requests:logical:") {
			continue
		}
		cycle := w.cycle(arrival)
		if w.protected == nil {
			w.protected = map[time.Time]int64{}
		}
		if delta > 0 && w.protected[cycle] > math.MaxInt64-e.Costs[d] {
			return ErrForecast
		}
		w.protected[cycle] += delta * e.Costs[d]
	}
	return nil
}

// Keep the floor on the generation in which a bound attempt could
// actually start. A delayed first send shifts its dependent retries too.
func (g replayGraph) reschedule(t *replayTurn, at time.Time) error {
	if !t.group.locked() || len(g.edges[t.group]) != 1 {
		t.at = at
		return nil
	}
	service := t.service
	if service == 0 {
		service = g.edges[t.group][0].Budget.Limits.Service
	}
	for ; t != nil; t = t.retry {
		if err := g.protect(t, -1); err != nil {
			return err
		}
		t.at = at
		if err := g.protect(t, 1); err != nil {
			return err
		}
		at = t.protectedAt
		if at.IsZero() {
			at = t.deadline.Add(time.Nanosecond)
		} else {
			at = at.Add(service)
		}
	}
	return nil
}

type replayChoice struct {
	edge    *replayEdge
	preview BudgetPreview
	reset   time.Time
	early   bool
}

func weekReset(ws []BudgetWindow) time.Time {
	for _, w := range ws {
		if w.Dimension == "long" && !w.HardOnly {
			return w.Reset
		}
	}
	return time.Time{}
}

// projectedRate is a ranking shortcut only. Most of a large pool has
// ample credit and no in-flight work. For zero-external
// windows prove credit with an integer lower bound (ignore positive
// remainder) and compute the same rational weight as Preview. Anything
// ambiguous takes the full path. The winner ALWAYS goes through Preview.
func projectedRate(ws []BudgetWindow, costs map[string]int64, l BudgetLimits, now time.Time) float64 {
	if len(ws) != 2 || ws[0].Dimension == ws[1].Dimension || l.Active != 0 || l.Safe < 1 || l.Service < 0 ||
		l.MaxRate != 0 || l.MixRate != 0 || !(l.Utilization >= 0 && l.Utilization <= 1) {
		return 0
	}
	weight := math.Inf(1)
	for _, w := range ws {
		if w.HardOnly || w.External != 0 || w.Generation == "" || w.Dimension == "" || w.Standard <= 0 || w.Burst < 0 ||
			w.Last.IsZero() || now.Before(w.Last) || !now.Before(w.FreshUntil) || !now.Before(w.Reset) ||
			w.Remainder < 0 || w.Remainder >= 1_000_000_000 || w.Balance < 0 {
			return 0
		}
		cost, left := costs[w.Dimension], w.Remaining()
		if cost <= 0 || cost > left || cost > w.Cap() {
			return 0
		}
		if w.Balance < cost {
			hi, lo := bits.Mul64(uint64(left-w.Balance), uint64(now.Sub(w.Last)))
			nh, nl := bits.Mul64(uint64(cost-w.Balance), uint64(w.Reset.Sub(w.Last)))
			if hi < nh || hi == nh && lo < nl {
				return 0
			}
		}
		d := int64(w.Reset.Sub(now))
		h := int64(time.Hour)
		// Reduce the rational before converting. Only use a single correctly
		// rounded division when both integer operands are exactly representable.
		if h%cost == 0 {
			h /= cost
			cost = 1
		} else if d%int64(time.Second) == 0 {
			d /= int64(time.Second)
			h = 3600
		}
		if left > (1<<53)/h || cost > (1<<53)/d {
			return 0
		}
		weight = min(weight, float64(left*h)/float64(cost*d))
	}
	return weight
}
func (e *replayEdge) preview(t *replayTurn, buf []BudgetWindow, rankOnly bool) BudgetPreview {
	now := t.at
	if !e.Expires.IsZero() && !now.Before(e.Expires) {
		return BudgetPreview{Reason: "expired"}
	}
	for _, o := range e.Offline {
		if !now.Before(o.Start) && (o.End.IsZero() || now.Before(o.End)) {
			return BudgetPreview{Reason: "cooldown", Next: o.End}
		}
	}
	s := e.slots
	for len(s.releases) > 0 && !now.Before(s.releases[0]) {
		s.releases = s.releases[1:]
	}
	limits := e.Budget.Limits
	limits.Active = len(s.releases)
	var next time.Time
	if len(s.releases) > 0 {
		next = s.releases[0]
	}
	if s.active > 0 && (limits.Service == 0 || now.Before(s.initialEnd)) {
		limits.Active += s.active
		if limits.Service > 0 {
			next = sooner(next, s.initialEnd)
		}
	}
	for _, w := range e.windows {
		w.advance(now)
		v := w.value
		if t.logical.paid[w] {
			// Restore this turn's own unit for Preview only. Other turns'
			// pending charges remain visible and commit skips the duplicate.
			v.Pending -= e.Costs[v.Dimension]
		}
		if pause := e.Pauses[v.Dimension]; pause > 0 && (v.Pause == 0 || v.Pause > pause) {
			v.Pause = pause
		}
		if !t.group.locked() && w.protected[v.Reset] > v.Remaining()-e.Costs[v.Dimension] && w.protected[v.Reset] > 0 {
			return BudgetPreview{Reason: "protected", Dimension: v.Dimension, Next: v.Reset}
		}
		buf = append(buf, v)
	}
	if rankOnly {
		if weight := projectedRate(buf, e.Costs, limits, now); weight > 0 {
			return BudgetPreview{Ready: true, Weight: weight}
		}
	}
	p := Preview(buf, e.Costs, limits, now)
	if !p.Ready {
		if p.Reason == "capacity" {
			p.Next = next
		}
		for _, w := range e.windows {
			// Preview clears Next when *any* other window rolls before
			// the credit would arrive. Re-evaluate at that reset first.
			if w.period > 0 {
				p.Next = sooner(p.Next, w.value.Reset)
			}
			if p.Dimension == w.value.Dimension && len(w.releases) > 0 {
				p.Next = sooner(p.Next, w.releases[0])
			}
			if p.Dimension == w.value.Dimension && w.initialUnits > 0 {
				p.Next = sooner(p.Next, w.initialEnd)
			}
		}
	}
	return p
}
func (c replayChoice) commit(t *replayTurn) time.Time {
	e := c.edge
	service := t.service
	if service == 0 {
		service = e.Budget.Limits.Service
	}
	end := t.at.Add(service)
	e.slots.releases = addRelease(e.slots.releases, end)
	for i, v := range c.preview.Windows {
		w := e.windows[i]
		if t.logical.paid[w] {
			continue
		}
		if strings.HasPrefix(v.Dimension, "requests:logical:") {
			if t.logical.paid == nil {
				t.logical.paid = map[*replayWindow]bool{}
			}
			t.logical.paid[w] = true
		}
		cost := e.Costs[v.Dimension]
		v.Pause = w.source.Pause
		if !v.HardOnly {
			v.Balance -= cost
		}
		v.Pending += cost
		if strings.HasPrefix(v.Dimension, "concurrency:") {
			w.releases = addRelease(w.releases, end)
		}
		w.value = v
	}
	return end
}

func chooseProjection(policy ChannelPolicy, choices []replayChoice, early, provider bool, history map[int64]float64) replayChoice {
	if provider && !choices[0].edge.ordered {
		return choices[0]
	}
	// Normalize only the candidates in the highest eligible priority/tier.
	metrics := make([]ChannelMetrics, len(choices))
	for i, c := range choices {
		metrics[i] = c.edge.Metrics
	}
	scores, err := policy.ChannelScores(metrics)
	if err != nil {
		scores, _ = (ChannelPolicy{}).ChannelScores(metrics)
	}
	best := slices.Min(scores)
	var first replayChoice
	layer := make([]QuotaWeight, 0, len(choices))
	for i, c := range choices {
		if scores[i] != best {
			continue
		}
		if provider {
			return c
		} // stable ExplainRoute order for equal scores
		if c.reset.IsZero() {
			early = false
			first = replayChoice{}
		}
		layer = append(layer, QuotaWeight{ID: c.edge.ID, Weight: c.preview.Weight})
		if early && !c.reset.IsZero() && (first.edge == nil || c.reset.Before(first.reset) || c.reset.Equal(first.reset) && c.edge.ID < first.edge.ID) {
			first = c
		}
	}
	if first.edge != nil {
		first.early = true
		return first
	}
	id, next := SelectReady(layer, history, 0)
	maps.Copy(history, next)
	for _, c := range choices {
		if c.edge.ID == id {
			return c
		}
	}
	return replayChoice{}
}

// Replay processes original arrivals and delayed attempts in chronological
// order. A retry retains its sequence, cohort and absolute 30 second deadline.
func Replay(ctx context.Context, in ReplayInput, k int) (ReplayResult, error) {
	var res ReplayResult
	if in.At.IsZero() || in.Hours < 1 || in.Hours > QuotaHorizon || in.Sequence < 0 || in.Sequence > math.MaxInt64-1_000_000 || !slices.Contains(forecastLevels(), k) {
		return res, ErrForecast
	}
	g, err := prepareReplay(ctx, in)
	if err != nil {
		return res, err
	}
	res.Sequence = in.Sequence
	res.History = map[int64]float64{}
	maps.Copy(res.History, in.History)
	res.Traffic = map[string]int64{}
	res.CostMinor = map[string]int64{}
	for i, t := range g.cuts[1:] {
		res.Segments = append(res.Segments, database.QuotaPlanSegment{Start: g.cuts[i], End: t, Reason: "idle"})
	}
	var q turns
	for _, l := range in.Loads {
		if l.Hour < 0 || l.Hour >= in.Hours || l.Arrivals < 0 || l.Attempts < l.Arrivals || l.Attempts > 1_000_000-res.Demand || l.Service < 0 {
			return res, ErrForecast
		}
		base := in.At.Add(time.Duration(l.Hour) * time.Hour)
		if l.Arrivals == 0 && l.Attempts != 0 {
			return res, ErrForecast
		}
		previous := -1
		var logical *replayLogical
		var tail *replayTurn
		for j := 0; j < l.Attempts; j++ {
			if j%256 == 0 && ctx.Err() != nil {
				return res, ctx.Err()
			}
			ordinal := int(int64(j) * int64(l.Arrivals) / int64(l.Attempts))
			at := base.Add(time.Duration(ordinal) * time.Hour / time.Duration(l.Arrivals))
			if !l.ScheduledAt.IsZero() {
				if l.ScheduledAt.Before(base) || !l.ScheduledAt.Before(base.Add(time.Hour)) {
					return res, ErrForecast
				}
				at = l.ScheduledAt
			}
			extra := ordinal == previous
			if !extra {
				logical = &replayLogical{}
				previous = ordinal
			}
			idx, _ := slices.BinarySearchFunc(g.cuts, at, time.Time.Compare)
			if g.cuts[idx].After(at) {
				idx--
			}
			t := &replayTurn{at: at, deadline: at.Add(30 * time.Second), group: l.Key, service: l.Service, segment: idx, index: res.Demand}
			t.logical, t.extra = logical, extra
			if extra {
				tail.retry = t
			} else {
				q = append(q, t)
			}
			tail = t
			res.Demand++
			res.Segments[idx].Demand++
		}
	}
	for _, t := range q {
		if err := g.reschedule(t, t.at); err != nil {
			return res, err
		}
	}
	heap.Init(&q)
	var choices []replayChoice
	var buf [8]BudgetWindow
	for len(q) > 0 {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		t := heap.Pop(&q).(*replayTurn)
		seg := &res.Segments[t.segment]
		if !t.started {
			t.started = true
			if !t.group.locked() && !strings.HasPrefix(t.group.Scope, "provider:") && !t.logical.issued {
				t.logical.issued = true
				t.logical.early = PreferEarly(res.Sequence, k)
				res.Sequence++
			}
			t.early = t.logical.early
		}
		choices = choices[:0]
		blocked := BudgetPreview{Reason: "no_eligible_route"}
		var wake time.Time
		for _, e := range g.edges[t.group] {
			p := e.preview(t, buf[:0], true)
			if !p.Ready {
				if wake.IsZero() || !p.Next.IsZero() && p.Next.Before(wake) {
					blocked = p
				}
				if p.Next.After(t.at) {
					wake = sooner(wake, p.Next)
				}
				continue
			}
			if len(choices) > 0 {
				b := choices[0].edge
				if e.Priority < b.Priority || e.Priority == b.Priority && e.Tier < b.Tier {
					continue
				}
				if e.Priority > b.Priority || e.Tier > b.Tier {
					choices = choices[:0]
				}
			}
			var reset time.Time
			for _, w := range e.windows {
				if w.value.Dimension == "long" && !w.value.HardOnly {
					reset = w.value.Reset
				}
			}
			choices = append(choices, replayChoice{edge: e, preview: p, reset: reset})
		}
		if len(choices) == 0 && !wake.IsZero() && !wake.After(t.deadline) {
			if err := g.reschedule(t, wake); err != nil {
				return res, err
			}
			heap.Push(&q, t)
			continue
		}
		if err := g.protect(t, -1); err != nil {
			return res, err
		}
		miss := func(first *replayTurn, reason, dimension string) error {
			for pending := first; pending != nil; pending = pending.retry {
				if err := g.protect(pending, -1); err != nil {
					return err
				}
				res.Misses++
				seg.Misses++
			}
			seg.Reason, seg.Dimension = reason, dimension
			return nil
		}
		if len(choices) == 0 {
			if err := miss(t, blocked.Reason, blocked.Dimension); err != nil {
				return res, err
			}
			continue
		}
		c := chooseProjection(in.Policy, choices, t.early, strings.HasPrefix(t.group.Scope, "provider:"), res.History)
		if c.edge == nil {
			return res, ErrForecast
		}
		if c.preview.Windows == nil {
			check := c.edge.preview(t, buf[:0], false)
			if !check.Ready || check.Weight != c.preview.Weight {
				return res, ErrForecast
			}
			c.preview = check
		}
		end := c.commit(t)
		if next := t.retry; next != nil {
			// Retries are conditional on the preceding physical send and
			// completion. They cannot extend the original selection budget.
			if end.After(t.deadline) {
				if err := miss(next, "retry_deadline", ""); err != nil {
					return res, err
				}
			} else {
				next.at = end
				heap.Push(&q, next)
			}
		}
		res.Sent++
		seg.Sent++
		if seg.Misses == 0 {
			seg.Dimension = c.preview.Dimension
			seg.Reason = "weighted"
			if t.group.locked() {
				seg.Reason = "bound"
			} else if c.early {
				seg.Reason = "early_reset"
			}
		}
		r := c.edge
		res.Traffic[r.Platform]++
		if m := r.Metrics; m.CostMinor > 0 {
			key := r.Platform + "/" + m.Currency
			if res.CostMinor[key] > math.MaxInt64-m.CostMinor {
				return res, ErrForecast
			}
			res.CostMinor[key] += m.CostMinor
		}
	}
	return res, nil
}
