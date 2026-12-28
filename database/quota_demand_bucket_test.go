package database

import (
	"math/rand"
	"strconv"
	"testing"
	"time"
)

func TestQuotaDemandBuckets(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			quotaOK(t, db.migrateQuotaDemandBuckets(ctx))
			from := quotaEpoch.Truncate(time.Hour)
			to := from.Add(time.Hour)
			event := func(id int, kind, ref string) QuotaDemandEvent {
				e := QuotaDemandEvent{At: quotaEpoch, Pool: "pool", Kind: kind, ID: ref, LogicalID: "turn-" + strconv.Itoa(id)}
				if kind == "arrival" {
					e.Model, e.Protocol, e.Scope, e.Binding, e.CostClass = "model", "responses", "42", "free", "high:4"
				}
				return e
			}
			var batch []QuotaDemandEvent
			for i := range 100 {
				batch = append(batch, event(i, "arrival", ""))
				end := event(i, "end", "")
				end.Outcome = "done"
				if i >= 90 {
					end.Outcome = "rejected"
				}
				batch = append(batch, end)
				if i >= 90 {
					continue
				}
				if i < 10 {
					s := event(i, "selection", "choice")
					s.Eligible, s.Hit = true, i < 6
					batch = append(batch, s)
				}
				for n := 0; n < 2; n++ {
					if n == 1 && i >= 5 {
						break
					}
					w := event(i, "write", strconv.Itoa(n))
					f := event(i, "finish", w.ID)
					f.Outcome, f.Cache, f.ServiceMillis = "possible", "missing", 10
					switch {
					case i == 0 && n == 0:
						f.Cache, f.InputTokens, f.CachedTokens = "known", 900, 800
					case i == 1 && n == 0:
						f.Cache, f.InputTokens = "known", 100
					case i == 2 && n == 0:
						f.Cache = "estimated"
					case i == 3 && n == 0:
						f.Cache = "conflict"
					}
					batch = append(batch, w, f)
				}
			}
			rand.New(rand.NewSource(42)).Shuffle(len(batch), func(i, j int) { batch[i], batch[j] = batch[j], batch[i] })
			quotaOK(t, db.RecordQuotaDemandEvents(ctx, batch))
			quotaOK(t, quotaFormalPeer(t, db, driver).RecordQuotaDemandEvents(ctx, batch))
			buckets, err := db.QuotaDemandBuckets(ctx, "pool", from, to)
			quotaOK(t, err)
			if len(buckets) != 1 {
				t.Fatal(buckets)
			}
			b := buckets[0]
			if b.Arrivals != 100 || b.FirstWrites != 90 || b.Writes != 95 || b.ExtraWrites != 5 || b.Rejected != 10 || b.Unsent != 10 || b.Services != 95 || b.ServiceMillis != 950 || b.UnknownWrites != 0 || b.CacheKnown != 2 || b.CacheMissing != 91 || b.CacheEstimated != 1 || b.CacheConflicts != 1 || b.AffinityEligible != 10 || b.AffinityHits != 6 || b.CachedTokens != 800 || b.InputTokens != 1000 {
				t.Fatalf("invalid cohort: %+v", b)
			}
			for _, ratio := range []struct {
				fn   func(QuotaDemandBucket) (float64, bool)
				want float64
			}{{QuotaDemandBucket.AttemptMultiplier, 95.0 / 90}, {QuotaDemandBucket.WritesPerArrival, .95}, {QuotaDemandBucket.AffinityRate, .6}, {QuotaDemandBucket.CacheRate, .8}} {
				if v, ok := ratio.fn(b); !ok || v != ratio.want {
					t.Fatalf("ratio %v/%v want %v", v, ok, ratio.want)
				}
				if _, ok := ratio.fn(QuotaDemandBucket{}); ok {
					t.Fatal("zero denominator is unknown")
				}
			}
			unknown := event(101, "finish", "second")
			unknown.Cache, unknown.Outcome = "missing", "possible"
			late := event(101, "write", "second")
			late.At = to
			other := event(101, "arrival", "")
			other.Scope, other.Binding, other.Subject = "7", "pinned", "account:3"
			cancelled := event(101, "end", "")
			cancelled.Outcome = "cancelled"
			timeout := event(102, "end", "")
			timeout.Outcome = "timeout"
			quotaOK(t, db.RecordQuotaDemandEvents(ctx, []QuotaDemandEvent{late, unknown, cancelled, other, timeout, event(102, "arrival", "")}))
			buckets, err = db.QuotaDemandBuckets(ctx, "pool", from, to)
			quotaOK(t, err)
			if len(buckets) != 2 || buckets[0].Timeouts != 1 || buckets[1].Cancelled != 1 || buckets[1].UnknownWrites != 1 || buckets[1].Unsent != 0 || buckets[1].Writes != 0 {
				t.Fatalf("out of order: %+v", buckets)
			}
			buckets, err = db.QuotaDemandBuckets(ctx, "pool", from, to.Add(time.Hour))
			quotaOK(t, err)
			if len(buckets) != 2 || buckets[1].UnknownWrites != 0 || buckets[1].FirstWrites != 1 || buckets[1].Writes != 1 {
				t.Fatalf("late write: %+v", buckets)
			}
			invalid := event(103, "finish", "invalid")
			invalid.Outcome, invalid.Cache, invalid.CachedTokens = "possible", "known", 2
			quotaWant(t, db.RecordQuotaDemandEvents(ctx, []QuotaDemandEvent{event(103, "arrival", ""), invalid}), ErrQuotaInvalid)
			// Losing both write and finish evidence cannot turn a completed
			// request into a confirmed non-send. A write alone has no tokens.
			done := event(104, "end", "")
			done.Outcome = "done"
			quotaOK(t, db.RecordQuotaDemandEvents(ctx, []QuotaDemandEvent{event(104, "arrival", ""), done, event(105, "arrival", ""), event(105, "write", "only")}))
			buckets, err = db.QuotaDemandBuckets(ctx, "pool", from, to)
			quotaOK(t, err)
			if len(buckets) != 2 || buckets[0].UnknownWrites != 1 || buckets[0].Unsent != 11 || buckets[0].CacheMissing != 92 || buckets[0].InputTokens != 1000 {
				t.Fatalf("dropped events: %+v", buckets)
			}
			quotaOK(t, db.PruneQuotaDemand(ctx, to))
			var count int
			quotaOK(t, db.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM quota_demand_bucket").Scan(&count))
			if count != 1 {
				t.Fatalf("retained %d events", count)
			}
		})
	}
}
