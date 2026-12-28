package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codex2api/database"
)

// Enablement is separate from choosing quota_paced. All publishers for a
// pool must use the same version and bump it when changing forecast policy.
type QuotaPlannerOptions struct {
	Managed, Observe            bool
	HorizonHours, RecalcMinutes int
	StressScenarios             []string
	CollectOnly                 bool
	PolicyVersion               int64
	Policy                      ChannelPolicy
	Batches                     []KnownBatch
	ChannelQuote                func(context.Context, database.ProviderRoute, database.ProviderTarget, DemandKey) (ChannelMetrics, map[string]int64, time.Time, error)
}
type planChoice struct {
	version, n int64
	early      bool
}
type quotaPlanning struct {
	s           *Store
	opts        QuotaPlannerOptions
	owner       string
	cancel      context.CancelFunc
	done        chan struct{}
	wake        chan struct{}
	events      chan database.QuotaDemandEvent
	choices     chan planChoice
	closed      atomic.Bool
	queueMu     sync.RWMutex
	epoch       atomic.Uint64
	retired     atomic.Uint64
	expiredTerm atomic.Int64
	buildCancel atomic.Pointer[context.CancelFunc]
	dropped     atomic.Uint64
}

func (p *quotaPlanning) stop() { p.cancel(); <-p.done }
func (s *Store) StartQuotaPlanning(ctx context.Context, opts QuotaPlannerOptions) func() {
	if s == nil || s.db == nil || ctx == nil || ctx.Err() != nil || s.quotaPlanningStopped.Load() || opts.PolicyVersion < 0 {
		return func() {}
	}
	if opts.PolicyVersion == 0 {
		opts.PolicyVersion = 1
	}
	opts.Policy.Rates = maps.Clone(opts.Policy.Rates)
	opts.StressScenarios = append([]string(nil), opts.StressScenarios...)
	opts.Batches = append([]KnownBatch(nil), opts.Batches...)
	ctx, cancel := context.WithCancel(ctx)
	var id [16]byte
	rand.Read(id[:])
	p := &quotaPlanning{s: s, opts: opts, owner: hex.EncodeToString(id[:]), cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1),
		events: make(chan database.QuotaDemandEvent, 4096), choices: make(chan planChoice, 1024)}
	if !s.quotaPlanning.CompareAndSwap(nil, p) {
		cancel()
		return func() {}
	}
	if s.quotaPlanningStopped.Load() {
		cancel()
	}
	go func() {
		defer close(p.done)
		defer s.quotaPlanning.CompareAndSwap(p, nil)
		drained := make(chan struct{})
		go func() { defer close(drained); p.collect(ctx) }()
		if !opts.CollectOnly {
			p.schedule(ctx)
		}
		<-drained
	}()
	return p.stop
}
func (p *quotaPlanning) enabled() bool {
	if p == nil || p.s == nil {
		return false
	}
	if p.opts.Managed && p.s.QuotaPolicyVersion() != p.opts.PolicyVersion {
		return false
	}
	return p.s.QuotaPaced() || p.opts.Observe && p.opts.Managed
}
func (p *quotaPlanning) period() time.Duration {
	if p.opts.RecalcMinutes < 1 {
		return 10 * time.Minute
	}
	return time.Duration(p.opts.RecalcMinutes) * time.Minute
}
func (p *quotaPlanning) horizon() int {
	if p.opts.HorizonHours < 1 {
		return QuotaHorizon
	}
	return min(QuotaHorizon, p.opts.HorizonHours)
}
func (s *Store) QuotaPlanningEnabled() bool {
	if s == nil {
		return false
	}
	p := s.quotaPlanning.Load()
	return p != nil && !p.closed.Load() && !s.quotaPlanningStopped.Load() && (p.opts.CollectOnly || p.enabled())
}
func (s *Store) RecordPlanDemand(e database.QuotaDemandEvent) {
	if !s.QuotaPlanningEnabled() {
		return
	}
	p := s.quotaPlanning.Load()
	if p == nil {
		return
	}
	p.queueMu.RLock()
	defer p.queueMu.RUnlock()
	if p.closed.Load() {
		return
	}
	e.Pool = QuotaPlanPool
	select {
	case p.events <- e:
	default:
		p.drop(1)
	}
}
func (p *quotaPlanning) drop(n int) {
	p.dropped.Add(uint64(n))
	p.s.RecordQuotaDecision(QuotaDecision{Stage: "forecast", Action: "excluded", Reason: "sample_dropped"})
}
func (p *quotaPlanning) collect(ctx context.Context) {
	tick := time.NewTicker(125 * time.Millisecond)
	defer tick.Stop()
	batch := make([]database.QuotaDemandEvent, 0, 128)
	flush := func(limit context.Context) {
		if len(batch) == 0 {
			return
		}
		run, cancel := context.WithTimeout(limit, 3*time.Second)
		if p.s.db.RecordQuotaDemandEvents(run, batch) != nil {
			p.drop(len(batch))
		}
		cancel()
		clear(batch)
		batch = batch[:0]
	}
	save := func(limit context.Context, c planChoice) {
		run, cancel := context.WithTimeout(limit, time.Second)
		if p.s.db.RecordQuotaPlanChoice(run, QuotaPlanPool, c.version, c.n, c.early) != nil {
			p.drop(1)
		}
		cancel()
	}
	for {
		select {
		case <-ctx.Done():
			p.queueMu.Lock()
			p.closed.Store(true)
			p.queueMu.Unlock()
			end, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for len(p.events) > 0 {
				batch = append(batch, <-p.events)
				if len(batch) == cap(batch) {
					flush(end)
				}
			}
			flush(end)
			for len(p.choices) > 0 && end.Err() == nil {
				save(end, <-p.choices)
			}
			// The queue is closed to producers. Account for any choices
			// still buffered when the bounded shutdown drain expires.
			if pending := len(p.choices); pending > 0 {
				p.drop(pending)
			}
			return
		case e := <-p.events:
			batch = append(batch, e)
			if len(batch) == cap(batch) {
				flush(context.Background())
			}
		case c := <-p.choices:
			save(context.Background(), c)
		case <-tick.C:
			flush(context.Background())
		}
	}
}

// Invalidation never runs I/O under an account or scheduler lock. During a
// build the generation check fences a reset/change even on the same host.
func (s *Store) InvalidateQuotaPlan(reason string) {
	if s == nil {
		return
	}
	p := s.quotaPlanning.Load()
	if p == nil || p.opts.CollectOnly {
		return
	}
	p.epoch.Add(1)
	if cancel := p.buildCancel.Load(); cancel != nil {
		(*cancel)()
	}
	p.signal()
}
func (p *quotaPlanning) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Never compare a host wall clock against a PostgreSQL timestamp. Block
// this reader immediately, then persist the fence outside scheduler locks.
func (p *quotaPlanning) pending() bool { return p.retired.Load() != p.epoch.Load() }
func (p *quotaPlanning) retire(ctx context.Context) error {
	gen := p.epoch.Load()
	if gen == p.retired.Load() {
		return nil
	}
	run, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := p.s.db.RetireConfiguredQuotaPlan(run, QuotaPlanPool, p.opts.PolicyVersion, p.opts.Managed); err != nil {
		return err
	}
	p.retired.Store(gen)
	return nil
}
func (p *quotaPlanning) schedule(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	var queued bool
	for {
		select {
		case <-ctx.Done():
			_ = p.retire(context.Background())
			return
		case <-p.wake:
			// A sustained burst must not postpone the rebuild indefinitely.
			if !queued {
				queued = true
				_ = p.retire(ctx)
				timer.Reset(time.Second)
			}
			continue
		case <-timer.C:
		}
		queued = false
		if err := p.retire(ctx); err != nil || p.pending() {
			timer.Reset(time.Second)
			continue
		}
		delay := p.period()
		if p.enabled() {
			run, cancel := context.WithTimeout(ctx, time.Minute)
			p.buildCancel.Store(&cancel)
			plan, err := p.recompute(run)
			p.buildCancel.Store(nil)
			cancel()
			if err == nil {
				// Compute the interval on the same database clock as the plan.
				delay = time.Minute
				// A connection-pool stall after publication must not block
				// the loop that drains invalidations and retires shared plans.
				clockCtx, stopClock := context.WithTimeout(ctx, 3*time.Second)
				now, e := p.s.db.QuotaPlanTime(clockCtx)
				stopClock()
				if e == nil {
					delay = max(time.Second, min(plan.InputAt.Add(p.period()).Sub(now), plan.ExpiresAt.Sub(now)))
				}
			} else if errors.Is(err, database.ErrQuotaPlanBusy) {
				delay = time.Minute
			} else if ctx.Err() == nil {
				p.s.RecordQuotaDecision(QuotaDecision{Stage: "forecast", Action: "excluded", Reason: "plan_unavailable"})
				if !errors.Is(err, ErrForecast) {
					delay = time.Minute
				}
			}
		}
		timer.Reset(delay)
	}
}
func (p *quotaPlanning) recompute(ctx context.Context) (_ database.QuotaPlan, resultErr error) {
	var empty database.QuotaPlan
	s := p.s
	epoch := p.epoch.Load()
	if p.pending() {
		return empty, database.ErrQuotaPlanStale
	}
	// The ten-minute schedule belongs to the pool. A follower waking after
	// a busy lease should adopt the winner rather than reset the sequence.
	if head, _, err := s.planHead(ctx); err == nil {
		now, e := s.db.QuotaPlanTime(ctx)
		if e != nil {
			return empty, e
		}
		if now.Before(head.InputAt.Add(p.period())) && now.Before(head.ExpiresAt) && p.epoch.Load() == epoch {
			return head, nil
		}
	}
	lease, err := s.db.AcquireConfiguredQuotaPlanLease(ctx, QuotaPlanPool, p.owner, p.opts.PolicyVersion, 75*time.Second, p.opts.Managed)
	if err != nil {
		return empty, err
	}
	defer func() {
		if !errors.Is(resultErr, context.DeadlineExceeded) && !(resultErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
			return
		}
		// Do not invalidate a different worker that has already taken over.
		// Suppress old plans locally even if the database is unreachable.
		p.expiredTerm.Store(lease.Term)
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if s.db.RetireQuotaPlanLease(cleanup, lease) != nil {
			s.RecordQuotaDecision(QuotaDecision{Stage: "forecast", Action: "excluded", Reason: "retirement_failed"})
		}
	}()
	now, err := s.db.QuotaPlanTime(ctx)
	if err != nil {
		return empty, err
	}
	if err = s.db.PruneQuotaDemand(ctx, now.Add(-15*24*time.Hour)); err != nil {
		return empty, err
	}
	stamp, err := s.db.QuotaPlanStamp(ctx)
	if err != nil {
		return empty, err
	}
	end := now.UTC().Truncate(time.Hour)
	since := end.Add(-8 * 24 * time.Hour)
	history, err := s.db.QuotaDemandBuckets(ctx, QuotaPlanPool, since, end)
	if err != nil {
		return empty, err
	}
	loads, err := ForecastDemand(ForecastInput{At: now, Since: since, Hours: p.horizon(), History: history, Batches: p.opts.Batches})
	if err != nil {
		return empty, err
	}
	if len(loads) == 0 {
		return empty, ErrForecast
	}
	in := ReplayInput{At: now, Hours: p.horizon(), Managed: p.opts.Managed, PolicyVersion: lease.PolicyVersion, Stamp: stamp, Loads: loads, Policy: p.opts.Policy, StressScenarios: p.opts.StressScenarios}
	s.quotaPacer.mu.Lock()
	in.History = maps.Clone(s.quotaPacer.current)
	s.quotaPacer.mu.Unlock()
	if err = s.populatePlanRoutes(ctx, &in, p.opts); err != nil {
		return empty, err
	}
	if !hasPlanCapacity(in) {
		return empty, ErrForecast
	}
	plan, err := Build(ctx, in)
	if err != nil {
		return empty, err
	}
	if epoch != p.epoch.Load() || !p.enabled() {
		return empty, database.ErrQuotaPlanStale
	}
	return s.PublishPlan(ctx, lease, plan)
}
func hasPlanCapacity(in ReplayInput) bool {
	for _, routes := range in.Routes {
		if len(routes) > 0 {
			return true
		}
	}
	return false
}
func (s *Store) PublishPlan(ctx context.Context, lease database.QuotaPlanLease, plan database.QuotaPlan) (database.QuotaPlan, error) {
	var report PlanReport
	err := s.planMetadata(plan, &report)
	if err != nil {
		return database.QuotaPlan{}, err
	}
	return s.db.PublishCurrentQuotaPlan(ctx, lease, plan, report.Stamp)
}
func (s *Store) planMetadata(plan database.QuotaPlan, r *PlanReport) error {
	p := s.quotaPlanning.Load()
	if p == nil || p.opts.CollectOnly || !p.enabled() || p.closed.Load() || s.quotaPlanningStopped.Load() || p.opts.PolicyVersion != plan.PolicyVersion ||
		plan.Pool != QuotaPlanPool || p.pending() || plan.Term > 0 && plan.Term <= p.expiredTerm.Load() || json.Unmarshal(plan.Payload, r) != nil || r.Stamp == "" {
		return database.ErrQuotaPlanStale
	}
	// Configuration drift at equal policy numbers must not silently opt a
	// follower into a different provider order or exchange-rate policy.
	if r.Managed != p.opts.Managed || r.Policy.Mode != p.opts.Policy.Mode || r.Policy.Weights != p.opts.Policy.Weights || !maps.Equal(r.Policy.Rates, p.opts.Policy.Rates) {
		return database.ErrQuotaPlanStale
	}
	return nil
}
func (s *Store) validatePlan(ctx context.Context, plan database.QuotaPlan, r *PlanReport) error {
	return s.checkPlan(ctx, plan, r, true)
}

func (s *Store) checkPlan(ctx context.Context, plan database.QuotaPlan, r *PlanReport, invalidate bool) error {
	p := s.quotaPlanning.Load()
	if p == nil {
		return database.ErrQuotaPlanStale
	}
	epoch := p.epoch.Load()
	if err := s.planMetadata(plan, r); err != nil {
		return err
	}
	stamp, err := s.db.QuotaPlanStamp(ctx)
	if err != nil {
		return err
	}
	if stamp != r.Stamp {
		// Do not cancel a replacement that is already reading new inputs.
		if invalidate && p.buildCancel.Load() == nil {
			p.signal()
		}
		return database.ErrQuotaPlanStale
	}
	if s.quotaPlanning.Load() != p || p.closed.Load() || epoch != p.epoch.Load() || !p.enabled() {
		return database.ErrQuotaPlanStale
	}
	return ctx.Err()
}
func (s *Store) CurrentPlan(ctx context.Context) (database.QuotaPlan, error) {
	if !s.QuotaPlanningEnabled() {
		return database.QuotaPlan{}, database.ErrQuotaPlanStale
	}
	p := s.quotaPlanning.Load()
	if p == nil || p.pending() {
		return database.QuotaPlan{}, database.ErrQuotaPlanStale
	}
	epoch := p.epoch.Load()
	plan, err := s.db.CurrentQuotaPlan(ctx, QuotaPlanPool)
	if p.epoch.Load() != epoch || p != s.quotaPlanning.Load() {
		return database.QuotaPlan{}, database.ErrQuotaPlanStale
	}
	if err == nil {
		err = s.checkPlan(ctx, plan, &PlanReport{}, false)
	}
	if err != nil {
		return database.QuotaPlan{}, err
	}
	return plan, nil
}

// Never load the week of segments in the selector. Missing, incomplete or
// stale metadata only loses a preference. Reserve and Permit remain mandatory.
func (s *Store) planHead(ctx context.Context) (database.QuotaPlan, PlanReport, error) {
	var report PlanReport
	if !s.QuotaPlanningEnabled() {
		return database.QuotaPlan{}, report, sql.ErrNoRows
	}
	p := s.quotaPlanning.Load()
	if p == nil || p.pending() {
		return database.QuotaPlan{}, report, database.ErrQuotaPlanStale
	}
	epoch := p.epoch.Load()
	plan, err := s.db.QuotaPlanHead(ctx, QuotaPlanPool)
	if p.epoch.Load() != epoch || p != s.quotaPlanning.Load() {
		return database.QuotaPlan{}, report, database.ErrQuotaPlanStale
	}
	if err == nil {
		err = s.validatePlan(ctx, plan, &report)
	}
	return plan, report, err
}
func (s *Store) channelForecast(ctx context.Context, keyID int64, alias string, version int64) (ChannelPolicy, map[int64]ChannelMetrics, bool) {
	if s != nil && s.QuotaPaced() && s.QuotaPlanningEnabled() {
		run, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_, r, err := s.planHead(run)
		if err == nil {
			for _, c := range r.Channels {
				if c.KeyID == keyID && c.Alias == alias && c.Version == version {
					return r.Policy, c.Metrics, true
				}
			}
		}
	}
	return ChannelPolicy{}, nil, false
}

func quotaCostChanged(prev, next database.QuotaWindow) bool {
	if prev.Generation != next.Generation {
		return true
	}
	for _, v := range next.Profiles {
		if v.Samples <= 0 || v.Confidence <= 0 || v.HighPP <= 0 {
			continue
		}
		var old float64
		for _, u := range prev.Profiles {
			if u.Class == v.Class {
				old = u.HighPP
				break
			}
		}
		if v.HighPP >= 1.25*old || v.HighPP <= 0.75*old {
			return true
		}
	}
	return false
}

// A request may wait and select again after a collision or a safe retry.
// Issuance is once per logical turn. Reading the current plan and checking
// eligibility are repeated on every attempt, even for a reused sequence.
type QuotaPlanTurn struct {
	once       sync.Once
	version, n int64
	recorded   atomic.Bool
}
type planOrder struct {
	epoch      uint64
	turn       *QuotaPlanTurn
	p          *quotaPlanning
	views      map[int64]BudgetPreview
	version, n int64
	early      bool
}

func (s *Store) planOrder(ctx context.Context, views map[int64]BudgetPreview, turn *QuotaPlanTurn) *planOrder {
	run, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	return s.readPlanOrder(run, views, turn)
}

func (s *Store) readPlanOrder(run context.Context, views map[int64]BudgetPreview, turn *QuotaPlanTurn) *planOrder {
	p := s.quotaPlanning.Load()
	if p == nil || p.opts.CollectOnly || p.opts.Observe {
		return nil
	}
	config := s.activeQuotaPolicy()
	o := &planOrder{p: p, views: views, early: config == nil || config.Fallback == "early_reset", epoch: p.epoch.Load()}
	if run.Err() != nil {
		return o
	}
	plan, _, err := s.planHead(run)
	if err != nil {
		return o
	}
	if turn == nil {
		turn = &QuotaPlanTurn{}
	}
	turn.once.Do(func() {
		if n, e := s.db.NextQuotaPlanSequence(run, QuotaPlanPool, plan.Version, plan.PolicyVersion); e == nil {
			turn.version = plan.Version
			turn.n = n
		}
	})
	if turn.version != plan.Version || p.pending() || p.closed.Load() || p != s.quotaPlanning.Load() || p.epoch.Load() != o.epoch || plan.Term <= p.expiredTerm.Load() || run.Err() != nil {
		return o
	}
	o.turn = turn
	o.n = turn.n
	o.version = plan.Version
	o.early = PreferEarly(turn.n, plan.K)
	return o
}
func hasQuotaMember(layer []QuotaWeight, id int64) bool {
	for _, c := range layer {
		if c.ID == id {
			return true
		}
	}
	return false
}
func (o *planOrder) earliest(layer []QuotaWeight) int64 {
	if o == nil || !o.early && o.epoch == o.p.epoch.Load() {
		return 0
	}
	if o.epoch != o.p.epoch.Load() && o.p.s != nil && o.p.s.QuotaPolicy().Fallback == "weighted" {
		return 0
	}
	var id int64
	var first time.Time
	for _, c := range layer {
		reset := weekReset(o.views[c.ID].Windows)
		if reset.IsZero() {
			return 0
		}
		if id == 0 || reset.Before(first) || reset.Equal(first) && c.ID < id {
			first = reset
			id = c.ID
		}
	}
	return id
}
func (o *planOrder) record(id int64, early bool) {
	if o == nil || o.version == 0 || id <= 0 || o.p.epoch.Load() != o.epoch || !o.turn.recorded.CompareAndSwap(false, true) {
		return
	}
	p := o.p
	p.queueMu.RLock()
	defer p.queueMu.RUnlock()
	if p.closed.Load() {
		return
	}
	select {
	case p.choices <- planChoice{o.version, o.n, early}:
	default:
		p.drop(1)
	}
}
