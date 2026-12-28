package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codex2api/database"
)

// QuotaOptions configures shadow measurement only. Hooks run on the consumer,
// never on a scheduler or response reader. No option authorizes a request.
type QuotaOptions struct {
	// Trusted channel metadata only, not request-supplied aliases. The
	// default is empty until the exact upstream contract has been verified.
	CacheAliases         []QuotaCacheAlias
	QueueSize            int
	Now                  func() time.Time
	Delay, MaxPendingAge time.Duration
	// Prior is a pure estimate, not an event callback. It can be evaluated
	// before other writes in the same batch become visible.
	Prior    func(database.QuotaClass, string) float64
	OnDemand func(database.QuotaDemand)
	OnStart  func(database.QuotaAttempt)
	OnFinish func(database.QuotaCompletion)
	OnSample func(QuotaSample)
}

type QuotaCacheAlias struct {
	Platform, Protocol, Model, Field string
	ResourceVersion                  int64
}

func (o *QuotaObserver) VerifiedCacheAlias(a database.QuotaAttempt, model, field string) bool {
	if o == nil || a.Ref.Source != "provider" || a.ResourceVersion <= 0 || model == "" || model != a.Model {
		return false
	}
	return slices.Contains(o.opts.CacheAliases, QuotaCacheAlias{a.Ref.Platform, a.Protocol, model, field, a.ResourceVersion})
}

type quotaObservationWork struct {
	enqueued time.Time
	event    database.QuotaShadowEvent
	run      func(context.Context) error
	sample   bool
}

type QuotaStats struct {
	Accepted, Dropped, Failed, Unmapped, Incomplete, Ignored uint64
	Samples, MissingSamples                                  uint64
	TimedOut, MissingStart, BatchFallbacks                   uint64
}

func (s QuotaStats) MissingRate() float64 {
	if s.Samples == 0 {
		return 0
	}
	return float64(min(s.MissingSamples, s.Samples)) / float64(s.Samples)
}

type QuotaObserver struct {
	planner                                                  atomic.Pointer[Store]
	db                                                       *database.DB
	opts                                                     QuotaOptions
	now                                                      func() time.Time
	gate                                                     sync.RWMutex
	closed                                                   bool
	queue                                                    chan quotaObservationWork
	done                                                     chan struct{}
	stop                                                     context.CancelFunc
	accepted, dropped, failed, unmapped, incomplete, ignored atomic.Uint64
	samples, missing                                         atomic.Uint64
	timedOut, missingStart, batchFallbacks                   atomic.Uint64
	timingMu                                                 sync.Mutex
	timing                                                   QuotaObserverTimings
	advisories                                               atomic.Pointer[[]database.QuotaAdvisory]
}

func NewQuotaObserver(db *database.DB, opts QuotaOptions) *QuotaObserver {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = 4096
	}
	if opts.Delay <= 0 {
		opts.Delay = 30 * time.Second
	}
	if opts.MaxPendingAge <= 0 {
		opts.MaxPendingAge = 10 * time.Minute
	}
	life, cancel := context.WithCancel(context.Background())
	opts.CacheAliases = slices.Clone(opts.CacheAliases)
	o := &QuotaObserver{db: db, opts: opts, now: opts.Now, queue: make(chan quotaObservationWork, opts.QueueSize), done: make(chan struct{}), stop: cancel}
	go o.consume(life)
	return o
}

func (s *Store) QuotaObserver() *QuotaObserver {
	if s == nil {
		return nil
	}
	return s.quotaObserver.Load()
}

// SetQuotaObserver replaces the old consumer on configuration changes. Only
// the observer owns its queue. A concurrent late submission is counted as lost.
func (s *Store) SetQuotaObserver(o *QuotaObserver) {
	if o != nil {
		o.planner.Store(s)
	}
	if old := s.quotaObserver.Swap(o); old != nil && old != o {
		old.planner.CompareAndSwap(s, nil)
		old.Close()
	}
}

func (o *QuotaObserver) Stats() QuotaStats {
	if o == nil {
		return QuotaStats{}
	}
	return QuotaStats{Accepted: o.accepted.Load(), Dropped: o.dropped.Load(), Failed: o.failed.Load(), Unmapped: o.unmapped.Load(), Incomplete: o.incomplete.Load(), Ignored: o.ignored.Load(), Samples: o.samples.Load(), MissingSamples: o.missing.Load(),
		TimedOut: o.timedOut.Load(), MissingStart: o.missingStart.Load(), BatchFallbacks: o.batchFallbacks.Load()}
}

// Coalesce expired boundaries and overdue P once per subject. These are
// shadow actions only. They never call WHAM, block dispatch or issue credit.
func (o *QuotaObserver) checkAdvisories(ctx context.Context) error {
	return o.readAdvisories(ctx, o.now())
}

func (o *QuotaObserver) readAdvisories(ctx context.Context, at time.Time) error {
	rows, err := o.db.QuotaAdvisories(ctx, at, o.opts.MaxPendingAge)
	if err == nil {
		o.advisories.Store(&rows)
	}
	return err
}

func (o *QuotaObserver) Advisories() []database.QuotaAdvisory {
	if o == nil {
		return nil
	}
	if p := o.advisories.Load(); p != nil {
		return slices.Clone(*p)
	}
	return nil
}
func (o *QuotaObserver) Close() {
	if o == nil {
		return
	}
	o.gate.Lock()
	if !o.closed {
		o.closed = true
		close(o.queue)
	}
	o.gate.Unlock()
	// A failed database cannot keep normal shutdown waiting for a full queue
	// times the per-event deadline. Accepted events normally drain in order.
	timer := time.AfterFunc(30*time.Second, o.stop)
	<-o.done
	timer.Stop()
	o.stop()
}
func (o *QuotaObserver) submit(work quotaObservationWork) bool {
	o.gate.RLock()
	defer o.gate.RUnlock()
	if !o.closed {
		work.enqueued = time.Now()
		select {
		case o.queue <- work:
			o.accepted.Add(1)
			return true
		default:
		}
	}
	o.dropped.Add(1)
	return false
}

func (o *QuotaObserver) RecordDemand(d database.QuotaDemand) {
	if o == nil {
		return
	}
	if d.ArrivedAt.IsZero() {
		d.ArrivedAt = o.now()
	}
	o.submit(quotaObservationWork{event: database.QuotaShadowEvent{Demand: &d}})
}

func (o *QuotaObserver) StartAttempt(a database.QuotaAttempt) {
	if o == nil {
		return
	}
	if a.StartedAt.IsZero() {
		a.StartedAt = o.now()
	}
	o.submit(quotaObservationWork{event: database.QuotaShadowEvent{Start: &a}})
}

func (o *QuotaObserver) start(ctx context.Context, a database.QuotaAttempt) error {
	e := database.QuotaShadowEvent{Start: &a}
	if err := o.prepareStart(ctx, &e, nil); err != nil {
		return err
	}
	return o.db.StartQuotaAttempt(ctx, a, e.Windows)
}

// A snapshot is private to a bounded batch. Provider catalog bindings may
// require a write and are always resolved on the ordered single-event path.
func (o *QuotaObserver) prepareStart(ctx context.Context, e *database.QuotaShadowEvent, snapshot *database.QuotaStartSnapshot) error {
	a := e.Start
	a.Subject, a.BindingVersion, a.AppScope = "", 0, ""
	var b database.QuotaBinding
	var err error
	if snapshot == nil {
		b, err = o.binding(ctx, a.Ref, a.StartedAt)
	} else {
		b, err = checkedQuotaBinding(a.Ref, snapshot.Binding)
	}
	if errors.Is(err, ErrQuotaUnmapped) {
		o.unmapped.Add(1)
		return nil
	}
	if err != nil {
		return err
	}
	a.Subject, a.BindingVersion, a.AppScope = b.Subject, b.Version, b.AppScope
	var pending []database.QuotaPending
	for _, window := range b.ForModel(a.Model).Windows {
		var state database.QuotaWindow
		var err error
		if snapshot == nil {
			state, err = o.db.QuotaWindowState(ctx, b.Subject, window)
		} else if w, ok := snapshot.Windows[window]; ok {
			state = w
		} else {
			err = sql.ErrNoRows
		}
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (!state.ResetAt.After(a.StartedAt) || state.ObservedAt.After(a.StartedAt))) {
			o.incomplete.Add(1)
			continue
		}
		if err != nil {
			return err
		}
		var est QuotaEstimator
		if len(state.Estimator) > 0 && json.Unmarshal(state.Estimator, &est) != nil {
			return ErrQuotaInterval
		}
		var prior float64
		if o.opts.Prior != nil {
			prior = o.opts.Prior(a.Class(), window)
		}
		q := est.Quote(a.Class(), prior)
		if q.HighPP <= 0 {
			o.incomplete.Add(1)
		}
		pending = append(pending, database.QuotaPending{AttemptID: a.ID, Subject: b.Subject, Window: window, Generation: state.Generation,
			EstimatedPP: q.HighPP, PendingPP: q.HighPP, StartedAt: a.StartedAt, Class: a.Class()})
	}
	e.Windows = pending
	return nil
}

func cloneQuotaCompletion(c database.QuotaCompletion) database.QuotaCompletion {
	c.CostsPP = maps.Clone(c.CostsPP)
	if c.Usage != nil {
		u := *c.Usage
		c.Usage = &u
	}
	return c
}

func (o *QuotaObserver) FinishAttempt(c database.QuotaCompletion) {
	if o == nil {
		return
	}
	if c.FinishedAt.IsZero() {
		c.FinishedAt = o.now()
	}
	c = cloneQuotaCompletion(c)
	o.submit(quotaObservationWork{event: database.QuotaShadowEvent{Finish: &c}})
}

// RecordObservation is called only after the existing source accepted its
// snapshot. The shadow worker never writes credentials or scheduling state.
func (o *QuotaObserver) RecordObservation(s QuotaSample) {
	if o == nil {
		return
	}
	if s.ReceivedAt.IsZero() {
		s.ReceivedAt = o.now()
	}
	s.CoveredIDs = slices.Clone(s.CoveredIDs)
	o.samples.Add(1)
	if !o.submit(quotaObservationWork{sample: true, run: func(ctx context.Context) error {
		if o.opts.OnSample != nil {
			copy := s
			copy.CoveredIDs = slices.Clone(s.CoveredIDs)
			o.opts.OnSample(copy)
		}
		if !s.valid() {
			o.incomplete.Add(1)
			o.missing.Add(1)
			return nil
		}
		if o.db == nil {
			return nil
		}
		err := o.apply(ctx, s)
		if err != nil {
			o.missing.Add(1)
		}
		return err
	}}) {
		o.missing.Add(1)
	}
}
