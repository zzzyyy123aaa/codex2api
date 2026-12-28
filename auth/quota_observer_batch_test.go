package auth

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/database"
)

// Hold a sample on the consumer while building a deterministic burst. The
// next batch must see the committed sample, and a later sample must observe
// every preceding completion. No scheduling or wall-time threshold is used.
func startQuotaBurst(t *testing.T) (quotaQueueFixture, func()) {
	t.Helper()
	entered, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	block := sync.OnceFunc(func() { close(entered); <-gate })
	q := newQuotaQueueFixture(t, QuotaOptions{OnSample: func(QuotaSample) { block() }})
	t.Cleanup(release)
	q.RecordObservation(q.sample)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("observer did not start")
	}
	return q, release
}

func TestQuotaObserverBatch(t *testing.T) {
	t.Run("drain-and-coverage", func(t *testing.T) {
		q, release := startQuotaBurst(t)
		const count = 1000
		for i := range count {
			id := fmt.Sprintf("attempt-%d", i)
			q.RecordDemand(database.QuotaDemand{LogicalID: id, Model: "m"})
			q.StartAttempt(database.QuotaAttempt{ID: id, LogicalID: id, Ref: q.sample.Ref, Model: "m", Protocol: "responses", StartedAt: quotaEpoch.Add(time.Minute)})
			u := quotaTestUsageEvidence()
			q.FinishAttempt(database.QuotaCompletion{ID: id, Outcome: "possible", Model: "actual", FinishedAt: quotaEpoch.Add(2 * time.Minute), Usage: &u,
				InputTokens: u.Input.Value, CachedTokens: u.Cached.Value, OutputTokens: u.Output.Value, ReasoningTokens: u.Reasoning.Value})
			u.Cached.Value++
		}
		s := quotaSampleAt(quotaEpoch.Add(3*time.Minute), q.sample.ResetAt, 11)
		s.Ref = q.sample.Ref
		s.CoveredIDs = []string{"attempt-1", "attempt-999"}
		q.RecordObservation(s)
		start := time.Now()
		release()
		q.Close()
		stats := q.Stats()
		times := q.Timings()
		t.Logf("drain=%s stats=%+v times=%+v", time.Since(start), stats, times)
		if stats != (QuotaStats{Accepted: count*3 + 2, Samples: 2}) || times.Events != stats.Accepted || times.Batches < 2 || times.Writes >= times.Events {
			t.Fatal("batching failed, lost events, or retried a valid operation")
		}
		windows, err := q.db.QuotaPendingFor(t.Context(), q.subject, QuotaShort)
		if err != nil || len(windows) != count-2 {
			t.Fatalf("pending=%d err=%v", len(windows), err)
		}
		for _, w := range windows {
			if w.FinishedAt.IsZero() || w.Version != 1 || w.PendingPP <= 0 || w.AttemptID == "attempt-1" || w.AttemptID == "attempt-999" {
				t.Fatal("invalid window")
			}
		}
		for _, id := range s.CoveredIDs {
			a, c, err := q.db.QuotaAttemptByID(t.Context(), id)
			if err != nil || a.Subject != q.subject || c.Usage == nil || *c.Usage != quotaTestUsageEvidence() {
				t.Fatal("dispatch identity or completion snapshot changed", err)
			}
			d, err := q.db.QuotaDemandByID(t.Context(), id)
			if err != nil || d.Model != "m" {
				t.Fatal("lost demand", err)
			}
		}
	})
	t.Run("invalid-and-replayed", func(t *testing.T) {
		q, release := startQuotaBurst(t)
		q.RecordDemand(database.QuotaDemand{LogicalID: "first"})
		a := database.QuotaAttempt{ID: "attempt", LogicalID: "first", Ref: q.sample.Ref, StartedAt: quotaEpoch.Add(time.Minute)}
		q.StartAttempt(a)
		q.FinishAttempt(database.QuotaCompletion{ID: "missing", Outcome: "possible", FinishedAt: quotaEpoch.Add(time.Minute)})
		c := database.QuotaCompletion{ID: a.ID, Outcome: "possible", FinishedAt: quotaEpoch.Add(2 * time.Minute)}
		q.FinishAttempt(c)
		q.StartAttempt(a)
		q.FinishAttempt(c)
		q.RecordDemand(database.QuotaDemand{LogicalID: "bad\nrecord"})
		q.RecordDemand(database.QuotaDemand{LogicalID: "last"})
		c.Version, c.Outcome, c.CostsPP = 2, "billed", map[string]float64{QuotaShort: .75}
		q.FinishAttempt(c)
		release()
		q.Close()
		q.checkStats(t, QuotaStats{Accepted: 10, Samples: 1, Failed: 2, MissingStart: 1, BatchFallbacks: 1}, 0)
		for _, id := range []string{"first", "last"} {
			if _, err := q.db.QuotaDemandByID(t.Context(), id); err != nil {
				t.Fatal("valid neighbor lost", err)
			}
		}
		rows, err := q.db.QuotaAttemptWindows(t.Context(), a.ID)
		if err != nil || len(rows) != 1 || rows[0].Version != 2 || rows[0].PendingPP != .75 {
			t.Fatal("replay or correction lost", err)
		}
	})
	t.Run("binding-at-attempt", func(t *testing.T) {
		q, release := startQuotaBurst(t)
		at := quotaEpoch.Add(2 * time.Minute)
		e := QuotaEvidence{Basis: "verified", SubscriptionID: "other", Workspace: "workspace", ValidFrom: at}
		if err := q.BindSubject(t.Context(), q.sample.Ref, e, 1); err != nil {
			t.Fatal(err)
		}
		b, err := ResolveQuotaSubject(q.sample.Ref, e)
		if err != nil {
			t.Fatal(err)
		}
		a := database.QuotaAttempt{ID: "new", LogicalID: "request", Ref: q.sample.Ref, StartedAt: at}
		q.StartAttempt(a)
		a.ID, a.StartedAt = "old", at.Add(-1)
		q.StartAttempt(a)
		a.ID, a.Ref.Workspace, a.Subject, a.BindingVersion = "stale", "wrong", "forged", 2
		q.StartAttempt(a)
		release()
		q.Close()
		q.checkStats(t, QuotaStats{Accepted: 4, Samples: 1, Unmapped: 1}, 0)
		for _, v := range []struct {
			id, subject string
			version     int64
		}{{"new", b.Subject, 2}, {"old", q.subject, 1}, {"stale", "", 0}} {
			got, _, err := q.db.QuotaAttemptByID(t.Context(), v.id)
			if err != nil || got.Subject != v.subject || got.BindingVersion != v.version {
				t.Fatal("dispatch used another identity", v.id, err)
			}
		}
	})
}
