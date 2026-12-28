package auth

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/codex2api/database"
)

const quotaWriteTimeout = 3 * time.Second

// Wait is summed per queued event. Work is summed per consumer turn,
// including hooks and any retry, without multiplying it by the batch size.
// The periodic advisory check is not an event. Use the monotonic clock so
// an integration's simulated dispatch time cannot affect diagnostics.
type QuotaObserverTimings struct {
	Events, Writes, Batches                          uint64
	TotalQueueWait, MaxQueueWait, TotalWork, MaxWork time.Duration
}

func (o *QuotaObserver) Timings() QuotaObserverTimings {
	if o == nil {
		return QuotaObserverTimings{}
	}
	o.timingMu.Lock()
	defer o.timingMu.Unlock()
	return o.timing
}

func (o *QuotaObserver) recordTiming(at time.Time, queued []time.Time) {
	var wait, peak time.Duration
	elapsed := time.Since(at)
	for _, t := range queued {
		d := at.Sub(t)
		wait += d
		peak = max(peak, d)
	}
	o.timingMu.Lock()
	m := &o.timing
	m.Events += uint64(len(queued))
	m.Writes++
	if len(queued) > 1 {
		m.Batches++
	}
	m.TotalQueueWait += wait
	m.MaxQueueWait = max(m.MaxQueueWait, peak)
	m.TotalWork += elapsed
	m.MaxWork = max(m.MaxWork, elapsed)
	o.timingMu.Unlock()
}

func (o *QuotaObserver) canBatch(work quotaObservationWork) bool {
	if work.run != nil || o.db == nil {
		return false
	}
	e := work.event
	switch {
	case e.Demand != nil:
		return o.opts.OnDemand == nil
	case e.Start != nil:
		// Provider catalog lookup can create a missing binding. Preserve
		// its order with respect to all reads, including other starts.
		return o.opts.OnStart == nil && e.Start.Ref.Source != "provider"
	case e.Finish != nil:
		c := e.Finish
		return o.opts.OnFinish == nil && (c.Version == 0 || c.Version == 1) && c.Outcome != "unsent" && len(c.CostsPP) == 0
	}
	return false
}

// Keep a sole FIFO consumer. A sample, hook, or correction sees all preceding
// writes committed. Never collect past it or hold a transaction while waiting.
func (o *QuotaObserver) consume(life context.Context) {
	defer close(o.done)
	// A read-only minute scan of old pending rows must not stall the FIFO
	// writer. Allow at most one scan and join it before closing the observer.
	var scans sync.WaitGroup
	defer scans.Wait()
	scanning := make(chan struct{}, 1)
	var ticks <-chan time.Time
	if o.db != nil {
		timer := time.NewTicker(time.Minute)
		defer timer.Stop()
		ticks = timer.C
	}
	var batch [database.QuotaShadowBatchLimit]database.QuotaShadowEvent
	var queued [database.QuotaShadowBatchLimit]time.Time
	for {
		var work quotaObservationWork
		select {
		case <-ticks:
			if life.Err() == nil {
				select {
				case scanning <- struct{}{}:
					at := o.now()
					scans.Go(func() {
						defer func() { <-scanning }()
						ctx, cancel := context.WithTimeout(life, quotaWriteTimeout)
						defer cancel()
						o.recordError(o.readAdvisories(ctx, at), false)
					})
				default:
				}
			}
			continue
		case next, ok := <-o.queue:
			if !ok {
				return
			}
			work = next
		}
		batch[0] = work.event
		queued[0] = work.enqueued
		n := 1
		var barrier quotaObservationWork
		collectMore := life.Err() == nil && o.canBatch(work)
		// Only consume available events. Low volume adds no artificial
		// delay and a loaded queue amortizes database round trips.
	collect:
		for collectMore && n < len(batch) {
			select {
			case next, ok := <-o.queue:
				if !ok {
					break collect
				}
				if !o.canBatch(next) {
					barrier = next
					break collect
				}
				batch[n] = next.event
				queued[n] = next.enqueued
				n++
			default:
				break collect
			}
		}
		at := time.Now()
		if n == 1 {
			o.consumeOne(life, work, false)
		} else {
			o.consumeBatch(life, batch[:n])
		}
		o.recordTiming(at, queued[:n])
		clear(batch[:n])
		if !barrier.enqueued.IsZero() {
			at = time.Now()
			o.consumeOne(life, barrier, false)
			o.recordTiming(at, []time.Time{barrier.enqueued})
		}
	}
}

func (o *QuotaObserver) consumeBatch(life context.Context, events []database.QuotaShadowEvent) {
	ctx, cancel := context.WithTimeout(life, quotaWriteTimeout)
	defer cancel()
	keys := make([]database.QuotaBindingLookup, 0, len(events))
	for _, event := range events {
		if a := event.Start; a != nil {
			keys = append(keys, database.QuotaBindingLookup{SourceKey: quotaSourceKey(a.Ref), At: a.StartedAt})
		}
	}
	if len(keys) > 0 {
		snapshots, err := o.db.QuotaStartSnapshots(ctx, keys)
		if err != nil {
			o.recoverBatch(life, events, false, err)
			return
		}
		ready := events[:0]
		for _, event := range events {
			if event.Start != nil {
				snapshot := snapshots[0]
				snapshots = snapshots[1:]
				if err := o.prepareStart(ctx, &event, &snapshot); err != nil {
					o.recordError(err, false)
					continue
				}
			}
			ready = append(ready, event)
		}
		events = ready
	}
	if len(events) > 0 {
		if err := o.db.TryQuotaShadowBatch(ctx, events); err != nil {
			o.recoverBatch(life, events, true, err)
		}
	}
}

// Isolate a replay or a completion whose start was lost. A single bad row
// must not turn the entire backlog into single-row transactions. Split only
// prepared idempotent events, in FIFO order, without rerunning callbacks.
func (o *QuotaObserver) recoverBatch(life context.Context, events []database.QuotaShadowEvent, prepared bool, err error) {
	o.batchFallbacks.Add(1)
	// Limit all recovery work together, including retries of read failures.
	// An unavailable database must not cost a full timeout per queue entry.
	ctx, cancel := context.WithTimeout(life, quotaWriteTimeout)
	defer cancel()
	o.retryBatch(ctx, events, prepared, err)
}

func (o *QuotaObserver) retryBatch(life context.Context, events []database.QuotaShadowEvent, prepared bool, cause error) {
	canSplit := errors.Is(cause, sql.ErrNoRows) || errors.Is(cause, database.ErrQuotaInvalid) || errors.Is(cause, database.ErrQuotaConflict)
	if !prepared || !canSplit || len(events) <= 3 || life.Err() != nil {
		for _, e := range events {
			if errors.Is(life.Err(), context.DeadlineExceeded) {
				o.recordError(life.Err(), e.Finish != nil)
			} else {
				o.consumeOne(life, quotaObservationWork{event: e}, prepared)
			}
		}
		return
	}
	mid := len(events) / 2
	for _, chunk := range [][]database.QuotaShadowEvent{events[:mid], events[mid:]} {
		ctx, cancel := context.WithTimeout(life, quotaWriteTimeout)
		err := o.db.TryQuotaShadowBatch(ctx, chunk)
		cancel()
		if err != nil {
			o.retryBatch(life, chunk, true, err)
		}
	}
}

func (o *QuotaObserver) consumeOne(life context.Context, work quotaObservationWork, prepared bool) {
	if life.Err() != nil {
		o.dropped.Add(1)
		if work.sample {
			o.missing.Add(1)
		}
		return
	}
	ctx, cancel := context.WithTimeout(life, quotaWriteTimeout)
	defer cancel()
	var err error
	e := work.event
	switch {
	case work.run != nil:
		err = work.run(ctx)
	case e.Demand != nil:
		if o.opts.OnDemand != nil {
			o.opts.OnDemand(*e.Demand)
		}
		if o.db != nil {
			err = o.db.RecordQuotaDemand(ctx, *e.Demand)
		}
	case e.Start != nil:
		if o.opts.OnStart != nil {
			o.opts.OnStart(*e.Start)
		}
		if o.db != nil {
			if prepared {
				err = o.db.StartQuotaAttempt(ctx, *e.Start, e.Windows)
			} else {
				err = o.start(ctx, *e.Start)
			}
		}
	case e.Finish != nil:
		if o.opts.OnFinish != nil {
			o.opts.OnFinish(cloneQuotaCompletion(*e.Finish))
		}
		if o.db != nil {
			err = o.db.FinishQuotaAttempt(ctx, *e.Finish)
		}
	}
	o.recordError(err, e.Finish != nil)
}

// Only expose counts. Raw database errors can contain identifiers or values.
func (o *QuotaObserver) recordError(err error, finish bool) {
	switch {
	case err == nil:
	case errors.Is(err, ErrQuotaUnmapped):
		o.unmapped.Add(1)
	default:
		o.failed.Add(1)
		if errors.Is(err, context.DeadlineExceeded) {
			o.timedOut.Add(1)
		}
		if finish && errors.Is(err, sql.ErrNoRows) {
			o.missingStart.Add(1)
		}
	}
}
