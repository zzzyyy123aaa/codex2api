package database

import (
	"testing"
	"time"
)

func TestQuotaPlanRetireAcrossPublishers(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			peer := quotaFormalPeer(t, db, driver)
			now := quotaEpoch
			db.quotaBudgetClock = func() time.Time { return now }
			peer.quotaBudgetClock = db.quotaBudgetClock
			l, err := db.AcquireQuotaPlanLease(ctx, "pool", "worker", 1, time.Minute)
			quotaOK(t, err)
			stamp, err := db.QuotaPlanStamp(ctx)
			quotaOK(t, err)
			// An input change after Build must not consume the term or advance the head.
			_, err = db.PublishCurrentQuotaPlan(ctx, l, quotaPlanFixture(l, now), "old-"+stamp)
			quotaWant(t, err, ErrQuotaPlanStale)
			p, err := db.PublishCurrentQuotaPlan(ctx, l, quotaPlanFixture(l, now), stamp)
			quotaOK(t, err)
			if p.Version != 1 {
				t.Fatal("partial publication", p.Version)
			}
			future, err := db.AcquireQuotaPlanLease(ctx, "pool", "worker", 1, time.Minute)
			quotaOK(t, err)
			quotaOK(t, peer.RetireQuotaPlan(ctx, "pool", 1))
			_, err = db.NextQuotaPlanSequence(ctx, "pool", 1, 1)
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.QuotaPlanHead(ctx, "pool")
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.CurrentQuotaPlan(ctx, "pool")
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.PublishQuotaPlan(ctx, future, quotaPlanFixture(future, now))
			quotaWant(t, err, ErrQuotaPlanStale)
			l, err = peer.AcquireQuotaPlanLease(ctx, "pool", "replacement", 2, time.Minute)
			quotaOK(t, err)
			quotaOK(t, db.RetireQuotaPlan(ctx, "pool", 1))
			p, err = peer.PublishQuotaPlan(ctx, l, quotaPlanFixture(l, now))
			quotaOK(t, err)
			if p.Version != 2 || p.Term <= future.Term {
				t.Fatal("retirement reset version or term")
			}
			quotaOK(t, db.RetireQuotaPlan(ctx, "pool", 1))
			_, err = db.NextQuotaPlanSequence(ctx, "pool", 2, 2)
			quotaOK(t, err)
			// Timeouts arriving after a same-policy replacement cannot erase
			// either the new lease or the committed replacement.
			now = l.Until
			slow, err := db.AcquireQuotaPlanLease(ctx, "pool", "slow", 2, time.Minute)
			quotaOK(t, err)
			quotaOK(t, peer.RetireQuotaPlan(ctx, "pool", 2))
			current, err := peer.AcquireQuotaPlanLease(ctx, "pool", "fast", 2, time.Minute)
			quotaOK(t, err)
			quotaOK(t, db.RetireQuotaPlanLease(ctx, slow))
			p, err = peer.PublishQuotaPlan(ctx, current, quotaPlanFixture(current, now))
			quotaOK(t, err)
			quotaOK(t, db.RetireQuotaPlanLease(ctx, slow))
			quotaOK(t, peer.RetireQuotaPlanLease(ctx, current))
			_, err = db.NextQuotaPlanSequence(ctx, "pool", p.Version, 2)
			quotaOK(t, err)
			late, err := peer.AcquireQuotaPlanLease(ctx, "pool", "fast", 2, time.Minute)
			quotaOK(t, err)
			quotaOK(t, peer.RetireQuotaPlanLease(ctx, late))
			_, err = db.QuotaPlanHead(ctx, "pool")
			quotaWant(t, err, ErrQuotaPlanStale)
		})
	}
}
