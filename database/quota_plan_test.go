package database

import (
	"context"
	"database/sql"
	"reflect"
	"testing"
	"time"
)

func quotaPlanFixture(lease QuotaPlanLease, at time.Time) QuotaPlan {
	h := at.Add(time.Hour)
	return QuotaPlan{
		Pool: lease.Pool, PolicyVersion: lease.PolicyVersion, InputAt: at, StartsAt: at, ExpiresAt: at.Add(10 * time.Minute),
		K: 15, NominalMisses: 1, StressMisses: 3, Payload: []byte{0, 0xff, 1},
		Segments: []QuotaPlanSegment{
			{Start: at, End: h, Demand: 30, Sent: 29, Misses: 1, Reason: "reserve", Dimension: "long", Payload: []byte("segment-a")},
			{Start: h, End: at.Add(168 * time.Hour), Demand: 5010, Sent: 5010},
		},
	}
}

func TestQuotaPlanLeases(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			peer := quotaFormalPeer(t, db, driver)
			now := quotaEpoch
			db.quotaBudgetClock = func() time.Time { return now }
			peer.quotaBudgetClock = db.quotaBudgetClock
			owner, other := "planner-a", "planner-b"
			lease, err := peer.AcquireQuotaPlanLease(ctx, "pool", other, 1, time.Second)
			quotaOK(t, err)
			for round := 1; round <= 100; round++ {
				// The first publisher crashed before publishing. Every next
				// acquisition is exactly at expiry, from the other DB pool.
				now = lease.Until
				old := lease
				lease, err = db.AcquireQuotaPlanLease(ctx, "pool", owner, 1, time.Second)
				quotaOK(t, err)
				if lease.Term != old.Term+1 || lease.Owner == old.Owner {
					t.Fatalf("round %d failed takeover: %+v -> %+v", round, old, lease)
				}
				_, err = peer.AcquireQuotaPlanLease(ctx, "pool", other, 1, time.Second)
				quotaWant(t, err, ErrQuotaPlanBusy)
				p := quotaPlanFixture(lease, now)
				p.Payload[0] = byte(round)
				want, err := db.PublishQuotaPlan(ctx, lease, p)
				quotaOK(t, err)
				if want.Term != lease.Term || want.Version != int64(round) {
					t.Fatalf("round %d published term=%d version=%d", round, want.Term, want.Version)
				}
				// Delayed work gets a fresh input time and different contents
				// so rejection cannot rely on an expired input or identical data.
				p.K = 0
				_, err = peer.PublishQuotaPlan(ctx, old, p)
				quotaWant(t, err, ErrQuotaPlanStale)
				_, err = db.PublishQuotaPlan(ctx, lease, p)
				quotaWant(t, err, ErrQuotaPlanStale)
				got, err := peer.CurrentQuotaPlan(ctx, "pool")
				quotaOK(t, err)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("round %d stale overwrite or partial plan: got %+v want %+v", round, got, want)
				}
				db, peer = peer, db
				owner, other = other, owner
			}
			// A newly opened pool and repeat migration preserve both clocks.
			restarted := quotaFormalPeer(t, peer, driver)
			restarted.quotaBudgetClock = db.quotaBudgetClock
			quotaOK(t, restarted.migrateQuotaPlans(ctx))
			now = lease.Until
			next, err := restarted.AcquireQuotaPlanLease(ctx, "pool", owner, 1, time.Minute)
			quotaOK(t, err)
			old, err := restarted.CurrentQuotaPlan(ctx, "pool")
			quotaOK(t, err)
			if old.Version != 100 || old.Term != lease.Term {
				t.Fatalf("takeover invalidated an unexpired plan: %+v", old)
			}
			p, err := restarted.PublishQuotaPlan(ctx, next, quotaPlanFixture(next, now))
			quotaOK(t, err)
			if p.Version != 101 || p.Term != 102 {
				t.Fatalf("restart reset counters: %+v", p)
			}
		})
	}
}

func TestQuotaPlanRacingPublishers(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			peer := quotaFormalPeer(t, db, driver)
			now := quotaEpoch
			db.quotaBudgetClock = func() time.Time { return now }
			peer.quotaBudgetClock = db.quotaBudgetClock
			type result struct {
				lease QuotaPlanLease
				err   error
			}
			for round := 1; round <= 100; round++ {
				ready := make(chan struct{})
				results := make(chan result, 2)
				for id, handle := range map[string]*DB{"planner-a": db, "planner-b": peer} {
					go func() {
						<-ready
						l, err := handle.AcquireQuotaPlanLease(ctx, "pool", id, 1, time.Second)
						results <- result{l, err}
					}()
				}
				close(ready)
				a, b := <-results, <-results
				if a.err != nil {
					a, b = b, a
				}
				quotaOK(t, a.err)
				quotaWant(t, b.err, ErrQuotaPlanBusy)
				if a.lease.Term != int64(round) {
					t.Fatalf("round %d wrong term: %+v", round, a.lease)
				}
				now = a.lease.Until
			}
		})
	}
}

func TestQuotaPlanFences(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			now := quotaEpoch
			db.quotaBudgetClock = func() time.Time { return now }
			got, err := db.QuotaPlanTime(ctx)
			quotaOK(t, err)
			if !got.Equal(now) {
				t.Fatal("wrong planner clock")
			}
			_, err = db.CurrentQuotaPlan(ctx, "pool")
			quotaWant(t, err, sql.ErrNoRows)
			l, err := db.AcquireQuotaPlanLease(ctx, "pool", "planner", 1, time.Minute)
			quotaOK(t, err)
			p := quotaPlanFixture(l, now)
			for _, mutate := range []func(*QuotaPlan){
				func(p *QuotaPlan) { p.K = 10 },
				func(p *QuotaPlan) { p.Version = 9 },
				func(p *QuotaPlan) { p.Segments[1].End = p.Segments[1].Start },
				func(p *QuotaPlan) { p.Segments[1].Start = p.Segments[0].Start },
				func(p *QuotaPlan) { p.ExpiresAt = p.Segments[0].End.Add(time.Nanosecond) },
				func(p *QuotaPlan) { p.NominalMisses = -1 },
			} {
				bad := quotaPlanFixture(l, now)
				mutate(&bad)
				_, err = db.PublishQuotaPlan(ctx, l, bad)
				quotaWant(t, err, ErrQuotaPlanInvalid)
			}
			for _, bad := range []QuotaPlan{quotaPlanFixture(l, now.Add(time.Nanosecond)), quotaPlanFixture(l, now.Add(-time.Hour))} {
				_, err = db.PublishQuotaPlan(ctx, l, bad)
				quotaWant(t, err, ErrQuotaPlanStale)
			}
			committed, err := db.PublishQuotaPlan(ctx, l, p)
			quotaOK(t, err)
			head, err := db.QuotaPlanHead(ctx, p.Pool)
			quotaOK(t, err)
			wantHead := committed
			wantHead.Segments = nil
			if !reflect.DeepEqual(head, wantHead) {
				t.Fatal("live plan head differed from published metadata")
			}
			now = now.Add(time.Second)
			renew, err := db.AcquireQuotaPlanLease(ctx, "pool", "planner", 1, time.Minute)
			quotaOK(t, err)
			_, err = db.PublishQuotaPlan(ctx, renew, quotaPlanFixture(renew, p.InputAt.Add(-time.Second)))
			quotaWant(t, err, ErrQuotaPlanStale)
			// Expiry just before commit must roll back the entire publication,
			// including its version allocation and all segment inserts.
			checks := 0
			db.quotaBudgetClock = func() time.Time {
				checks++
				if checks == 1 {
					return now
				}
				return renew.Until
			}
			_, err = db.PublishQuotaPlan(ctx, renew, quotaPlanFixture(renew, now))
			quotaWant(t, err, ErrQuotaPlanStale)
			now = renew.Until
			db.quotaBudgetClock = func() time.Time { return now }
			remaining, err := db.CurrentQuotaPlan(ctx, "pool")
			quotaOK(t, err)
			if !reflect.DeepEqual(remaining, committed) {
				t.Fatal("rolled back publication changed snapshot")
			}
			remaining.Payload[0]++
			remaining.Segments[0].Payload[0]++
			reload, err := db.CurrentQuotaPlan(ctx, "pool")
			quotaOK(t, err)
			if !reflect.DeepEqual(reload, committed) {
				t.Fatal("reader mutated shared plan")
			}
			first, err := db.AcquireQuotaPlanLease(ctx, "pool", "planner", 1, time.Minute)
			quotaOK(t, err)
			higher, err := db.AcquireQuotaPlanLease(ctx, "pool", "other", 2, time.Minute)
			quotaOK(t, err)
			_, err = db.CurrentQuotaPlan(ctx, "pool")
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.NextQuotaPlanSequence(ctx, "pool", committed.Version, committed.PolicyVersion)
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.AcquireQuotaPlanLease(ctx, "pool", "planner", 1, time.Minute)
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.PublishQuotaPlan(ctx, first, quotaPlanFixture(first, now))
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.PublishQuotaPlan(ctx, higher, quotaPlanFixture(first, now))
			quotaWant(t, err, ErrQuotaPlanStale)
			next, err := db.PublishQuotaPlan(ctx, higher, quotaPlanFixture(higher, now))
			quotaOK(t, err)
			if next.Version != 2 {
				t.Fatal("rolled back version was consumed")
			}
			now = next.ExpiresAt
			_, err = db.QuotaPlanHead(ctx, "pool")
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.CurrentQuotaPlan(ctx, "pool")
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.NextQuotaPlanSequence(ctx, "pool", next.Version, next.PolicyVersion)
			quotaWant(t, err, ErrQuotaPlanStale)
			l, err = db.AcquireQuotaPlanLease(ctx, "pool", "planner", 2, time.Minute)
			quotaOK(t, err)
			p = quotaPlanFixture(l, now)
			p.ExpiresAt = now.Add(time.Hour)
			next, err = db.PublishQuotaPlan(ctx, l, p)
			quotaOK(t, err)
			now = now.Add(QuotaPlanMaxAge)
			_, err = db.CurrentQuotaPlan(ctx, "pool")
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.NextQuotaPlanSequence(ctx, "pool", next.Version, next.PolicyVersion)
			quotaWant(t, err, ErrQuotaPlanStale)
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, err = db.AcquireQuotaPlanLease(cancelled, "pool", "planner", 2, time.Minute)
			quotaWant(t, err, context.Canceled)
		})
	}
}

func TestQuotaPlanSequences(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			peer := quotaFormalPeer(t, db, driver)
			now := quotaEpoch
			db.quotaBudgetClock = func() time.Time { return now }
			peer.quotaBudgetClock = db.quotaBudgetClock
			publish := func(pool string) QuotaPlan {
				l, err := db.AcquireQuotaPlanLease(ctx, pool, "planner", 1, time.Minute)
				quotaOK(t, err)
				p, err := db.PublishQuotaPlan(ctx, l, quotaPlanFixture(l, now))
				quotaOK(t, err)
				return p
			}
			p := publish("pool")
			stats, err := db.QuotaPlanChoices(ctx, p.Pool, p.Version)
			quotaOK(t, err)
			if _, ok := stats.EarlyRatio(); ok {
				t.Fatal("empty sample must be unknown")
			}
			type result struct {
				n   int64
				err error
			}
			const count = 64
			results := make(chan result, count)
			start := make(chan struct{})
			for i := range count {
				handle := []*DB{db, peer}[i%2]
				go func() {
					<-start
					n, err := handle.NextQuotaPlanSequence(ctx, p.Pool, p.Version, p.PolicyVersion)
					results <- result{n, err}
				}()
			}
			close(start)
			var seen [count]bool
			for range count {
				r := <-results
				quotaOK(t, r.err)
				if r.n < 0 || r.n >= count || seen[r.n] {
					t.Fatalf("repeat or gap at sequence %d", r.n)
				}
				seen[r.n] = true
			}
			now = now.Add(time.Second)
			for _, fresh := range []QuotaPlan{publish("other"), publish("pool")} {
				n, err := peer.NextQuotaPlanSequence(ctx, fresh.Pool, fresh.Version, fresh.PolicyVersion)
				quotaOK(t, err)
				if n != 0 {
					t.Fatal("plan sequences leaked across versions or pools")
				}
			}
			_, err = peer.NextQuotaPlanSequence(ctx, p.Pool, p.Version, p.PolicyVersion)
			quotaWant(t, err, ErrQuotaPlanStale)
			// Old in-flight requests report after replacement. Four requests
			// never selected a candidate. They are excluded from the ratio.
			for i := count - 1; i >= 4; i-- {
				quotaOK(t, peer.RecordQuotaPlanChoice(ctx, p.Pool, p.Version, int64(i), i%3 != 0))
				quotaOK(t, db.RecordQuotaPlanChoice(ctx, p.Pool, p.Version, int64(i), i%3 != 0))
			}
			quotaWant(t, db.RecordQuotaPlanChoice(ctx, p.Pool, p.Version, count, true), ErrQuotaPlanStale)
			quotaWant(t, db.RecordQuotaPlanChoice(ctx, p.Pool, p.Version, 4, false), ErrQuotaPlanStale)
			stats, err = db.QuotaPlanChoices(ctx, p.Pool, p.Version)
			quotaOK(t, err)
			if ratio, ok := stats.EarlyRatio(); !ok || ratio != 2.0/3 || stats.Issued != 64 || stats.Recorded != 60 || stats.Early != 40 {
				t.Fatalf("wrong actual-choice accounting: %+v", stats)
			}
			now = now.Add(169 * time.Hour)
			if publish("pool").Version != 3 {
				t.Fatal("expired records reset version")
			}
			_, err = db.QuotaPlanChoices(ctx, p.Pool, p.Version)
			quotaWant(t, err, sql.ErrNoRows)
			var rows int
			for _, table := range []string{"quota_plan_segment", "quota_plan_choice", "quota_reservation", "quota_window_state"} {
				where := ""
				if table == "quota_plan_segment" || table == "quota_plan_choice" {
					where = " WHERE pool='pool' AND version=1"
				}
				quotaOK(t, db.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+where).Scan(&rows))
				if rows != 0 {
					t.Fatalf("unexpected rows in %s: %d", table, rows)
				}
			}
		})
	}
}

func TestQuotaPlanArrivalErrors(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			now := quotaEpoch // Deliberately not on a UTC hour.
			db.quotaBudgetClock = func() time.Time { return now }
			publish := func(payload string) QuotaPlan {
				l, err := db.AcquireQuotaPlanLease(ctx, "pool", "planner", 1, time.Minute)
				quotaOK(t, err)
				p := quotaPlanFixture(l, now)
				p.Payload = []byte(payload)
				p, err = db.PublishQuotaPlan(ctx, l, p)
				quotaOK(t, err)
				return p
			}
			p := publish(`{"Arrivals":[1,3,2,1]}`)
			event := func(id string, offset time.Duration) QuotaDemandEvent {
				return QuotaDemandEvent{Pool: p.Pool, LogicalID: id, Kind: "arrival", At: p.InputAt.Add(offset),
					Model: "demo", Protocol: "responses", Binding: "free", Scope: "scope"}
			}
			other := event("other", time.Second)
			other.Pool = "other"
			write := event("one", time.Second)
			write.Kind, write.ID = "write", "attempt"
			rejected := event("three", time.Hour)
			rejected.Kind, rejected.Outcome = "end", "rejected"
			batch := []QuotaDemandEvent{
				event("before", -time.Nanosecond), event("one", 0), event("one", 0), write, other,
				event("two", time.Hour-time.Nanosecond), event("three", time.Hour), rejected,
				event("four", 3*time.Hour), event("after", 4*time.Hour),
			}
			quotaOK(t, db.RecordQuotaDemandEvents(ctx, batch))
			read := func() []QuotaPlanArrivalError {
				got, err := db.QuotaPlanArrivalErrors(ctx, p.Pool, p.Version)
				quotaOK(t, err)
				return got
			}
			now = p.InputAt.Add(time.Hour - time.Nanosecond)
			if len(read()) != 0 {
				t.Fatal("incomplete first hour included")
			}
			bad := publish(`{"Arrivals":[-1]}`)
			_, err := db.QuotaPlanArrivalErrors(ctx, p.Pool, bad.Version)
			quotaWant(t, err, ErrQuotaPlanInvalid)
			_, err = db.QuotaPlanArrivalErrors(ctx, "other", p.Version)
			quotaWant(t, err, sql.ErrNoRows)
			now = p.InputAt.Add(3 * time.Hour)
			if got := read(); len(got) != 3 {
				t.Fatalf("expected only three completed hours, got %v", got)
			}
			now = p.InputAt.Add(169 * time.Hour)
			got := read()
			if len(got) != 4 {
				t.Fatalf("history exceeded the forecast horizon or is truncated: %v", got)
			}
			for i, actual := range []int64{2, 1, 0, 1} {
				start := p.InputAt.Add(time.Duration(i) * time.Hour)
				v := got[i]
				forecast := []int64{1, 3, 2, 1}[i]
				if v.Hour != i || !v.Start.Equal(start) || !v.End.Equal(start.Add(time.Hour)) || v.Actual != actual || v.Forecast != forecast || v.Delta != actual-forecast {
					t.Fatalf("bad relative-hour comparison: %+v", v)
				}
			}
			quotaOK(t, db.RecordQuotaDemandEvent(ctx, event("late", 2*time.Hour)))
			if read()[2].Actual != 1 {
				t.Fatal("late evidence lost")
			}
		})
	}
}
