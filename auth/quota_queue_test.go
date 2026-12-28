package auth

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/database"
)

// The queue uses a real, disposable SQLite file. Binding is synchronous and
// is not itself part of the event counts under test.
type quotaQueueFixture struct {
	*QuotaObserver
	subject string
	sample  QuotaSample
	closeDB func()
}

func newQuotaQueueFixture(t *testing.T, opts QuotaOptions) quotaQueueFixture {
	t.Helper()
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "queue.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	closeDB := sync.OnceFunc(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(closeDB)
	opts.Now = func() time.Time { return quotaEpoch }
	opts.Prior = func(database.QuotaClass, string) float64 { return .5 }
	o := NewQuotaObserver(db, opts)
	t.Cleanup(o.Close)
	s := quotaSampleAt(quotaEpoch, quotaEpoch.Add(5*time.Hour), 10)
	s.Ref = QuotaCredentialRef(database.CodexBearer{ID: 7, Generation: 1, AccountID: "account", Workspace: "workspace"})
	e := QuotaEvidence{Basis: "verified", Workspace: "workspace", SubscriptionID: "sub", Windows: []string{QuotaShort}, ValidFrom: quotaEpoch.Add(-time.Hour)}
	b, err := ResolveQuotaSubject(s.Ref, e)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.BindSubject(t.Context(), s.Ref, e, 0); err != nil {
		t.Fatal(err)
	}
	return quotaQueueFixture{o, b.Subject, s, closeDB}
}

// Hold the sole consumer before its first write. Enqueueing and caller
// mutations below never depend on sleeps, scheduler ordering or disk speed.
func blockedQuotaQueue(t *testing.T, opts QuotaOptions) (quotaQueueFixture, func()) {
	t.Helper()
	entered, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	opts.OnDemand = func(database.QuotaDemand) { close(entered); <-gate }
	q := newQuotaQueueFixture(t, opts)
	t.Cleanup(release)
	q.RecordDemand(database.QuotaDemand{LogicalID: "logical", Model: "initial"})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("consumer did not start")
	}
	return q, release
}

func (q quotaQueueFixture) checkStats(t *testing.T, want QuotaStats, rate float64) {
	t.Helper()
	got := q.Stats()
	if got != want || got.MissingRate() != rate {
		t.Fatalf("stats=%+v rate=%v, want %+v rate=%v", got, got.MissingRate(), want, rate)
	}
	t.Logf("stats=%+v missing rate=%.2f%%", got, 100*got.MissingRate())
}

func TestQuotaQueueSQLite(t *testing.T) {
	t.Run("drain-and-snapshots", func(t *testing.T) {
		original := quotaTestUsageEvidence()
		var sawCompletion, sawCoverage bool
		q, release := blockedQuotaQueue(t, QuotaOptions{
			QueueSize: 4,
			OnFinish: func(c database.QuotaCompletion) {
				sawCompletion = c.Usage != nil && *c.Usage == original && c.CostsPP[QuotaShort] == .7
				if c.Usage != nil {
					c.Usage.Cached.Value = 300
				}
				if c.CostsPP != nil {
					c.CostsPP[QuotaShort] = .3
				}
			},
			OnSample: func(s QuotaSample) {
				if len(s.CoveredIDs) > 0 {
					sawCoverage = s.CoveredIDs[0] == "attempt"
					s.CoveredIDs[0] = "hook"
				}
			},
		})
		q.RecordObservation(q.sample)
		a := database.QuotaAttempt{ID: "attempt", LogicalID: "logical", Ref: q.sample.Ref, Protocol: "responses", Model: "requested", StartedAt: quotaEpoch.Add(time.Minute)}
		q.StartAttempt(a)
		u := original
		c := database.QuotaCompletion{ID: a.ID, Version: 1, Outcome: "billed", Model: "actual", FinishedAt: quotaEpoch.Add(2 * time.Minute),
			Usage: &u, InputTokens: u.Input.Value, CachedTokens: u.Cached.Value, OutputTokens: u.Output.Value, ReasoningTokens: u.Reasoning.Value,
			CostsPP: map[string]float64{QuotaShort: .7}}
		q.FinishAttempt(c)
		s := quotaSampleAt(quotaEpoch.Add(3*time.Minute), q.sample.ResetAt, 11)
		s.Ref = q.sample.Ref
		s.CoveredIDs = []string{a.ID}
		q.RecordObservation(s)
		// Mutate every caller-owned reference before permitting any write.
		c.Usage.Cached.Value = 400
		c.CostsPP[QuotaShort] = .4
		s.CoveredIDs[0] = "caller"
		release()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(q.Close)
		}
		wg.Wait()
		q.checkStats(t, QuotaStats{Accepted: 5, Samples: 2}, 0)
		if !sawCompletion || !sawCoverage {
			t.Fatal("callback observed caller mutations")
		}
		d, err := q.db.QuotaDemandByID(t.Context(), a.LogicalID)
		if err != nil || d.Model != "initial" {
			t.Fatal("demand not drained", err)
		}
		dispatch, got, err := q.db.QuotaAttemptByID(t.Context(), a.ID)
		if err != nil || dispatch.Subject != q.subject || got.Usage == nil || *got.Usage != original || got.CostsPP[QuotaShort] != .7 {
			t.Fatal("callback or caller changed the persisted snapshot", err)
		}
		rows, err := q.db.QuotaAttemptWindows(t.Context(), a.ID)
		if err != nil || len(rows) != 1 || rows[0].CompletedPP != .7 || !rows[0].Covered || rows[0].PendingPP != 0 {
			t.Fatalf("coverage snapshot changed: %+v %v", rows, err)
		}
		w, err := q.db.QuotaWindowState(t.Context(), q.subject, QuotaShort)
		if err != nil || w.Version != 2 || w.UsedPP != 11 {
			t.Fatal("window not drained", err)
		}
	})
	t.Run("full", func(t *testing.T) {
		q, release := blockedQuotaQueue(t, QuotaOptions{QueueSize: 1})
		q.RecordObservation(q.sample)
		next := quotaSampleAt(quotaEpoch.Add(time.Minute), q.sample.ResetAt, 12)
		next.Ref = q.sample.Ref
		q.RecordObservation(next)
		q.StartAttempt(database.QuotaAttempt{ID: "dropped", LogicalID: "logical", Ref: q.sample.Ref})
		release()
		q.Close()
		q.checkStats(t, QuotaStats{Accepted: 2, Dropped: 2, Samples: 2, MissingSamples: 1}, .5)
		w, err := q.db.QuotaWindowState(t.Context(), q.subject, QuotaShort)
		if err != nil || w.Version != 1 || w.UsedPP != 10 {
			t.Fatal("full queue changed persisted window", err)
		}
		if _, _, err := q.db.QuotaAttemptByID(t.Context(), "dropped"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("dropped attempt was persisted", err)
		}
	})
	t.Run("after-close", func(t *testing.T) {
		q := newQuotaQueueFixture(t, QuotaOptions{QueueSize: 1})
		q.Close()
		q.RecordObservation(q.sample)
		q.RecordDemand(database.QuotaDemand{LogicalID: "late"})
		q.checkStats(t, QuotaStats{Dropped: 2, Samples: 1, MissingSamples: 1}, 1)
		if _, err := q.db.QuotaWindowState(t.Context(), q.subject, QuotaShort); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("late sample was persisted", err)
		}
	})
	t.Run("forced-stop", func(t *testing.T) {
		q, release := blockedQuotaQueue(t, QuotaOptions{QueueSize: 2})
		q.RecordObservation(q.sample)
		q.StartAttempt(database.QuotaAttempt{ID: "abandoned", LogicalID: "logical", Ref: q.sample.Ref})
		// Invoke the same cancellation as the shutdown timer. The in-flight
		// demand fails, while two accepted, unstarted items become drops.
		q.stop()
		release()
		q.Close()
		q.checkStats(t, QuotaStats{Accepted: 3, Dropped: 2, Failed: 1, Samples: 1, MissingSamples: 1}, 1)
		if _, err := q.db.QuotaDemandByID(t.Context(), "logical"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("cancelled demand was persisted", err)
		}
		if _, err := q.db.QuotaWindowState(t.Context(), q.subject, QuotaShort); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("abandoned sample was persisted", err)
		}
	})
	t.Run("storage-failure", func(t *testing.T) {
		q := newQuotaQueueFixture(t, QuotaOptions{QueueSize: 1})
		q.closeDB()
		q.RecordObservation(q.sample)
		q.Close()
		q.checkStats(t, QuotaStats{Accepted: 1, Failed: 1, Samples: 1, MissingSamples: 1}, 1)
	})
	t.Run("unmapped", func(t *testing.T) {
		q := newQuotaQueueFixture(t, QuotaOptions{QueueSize: 2})
		s := q.sample
		s.Ref.AccountID++
		q.StartAttempt(database.QuotaAttempt{ID: "unmapped", LogicalID: "logical", Ref: s.Ref})
		q.RecordObservation(s)
		q.Close()
		q.checkStats(t, QuotaStats{Accepted: 2, Unmapped: 2, Samples: 1, MissingSamples: 1}, 1)
		a, _, err := q.db.QuotaAttemptByID(t.Context(), "unmapped")
		if err != nil || a.Subject != "" || a.BindingVersion != 0 {
			t.Fatal("unmapped dispatch was lost or assigned", err)
		}
		if _, err := q.db.QuotaWindowState(t.Context(), q.subject, QuotaShort); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("unmapped sample changed another subject", err)
		}
	})
	t.Run("invalid-and-duplicate", func(t *testing.T) {
		q := newQuotaQueueFixture(t, QuotaOptions{QueueSize: 3})
		q.RecordObservation(q.sample)
		q.RecordObservation(q.sample)
		invalid := q.sample
		invalid.HasUsage = false
		q.RecordObservation(invalid)
		q.Close()
		q.checkStats(t, QuotaStats{Accepted: 3, Incomplete: 1, Ignored: 1, Samples: 3, MissingSamples: 1}, 1.0/3)
		w, err := q.db.QuotaWindowState(t.Context(), q.subject, QuotaShort)
		if err != nil || w.Version != 1 {
			t.Fatal("duplicate changed window", err)
		}
	})
}
