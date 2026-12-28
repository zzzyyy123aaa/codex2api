package database

import (
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestQuotaShadowBatch(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			at := quotaEpoch.Add(time.Minute)
			w := quotaWindowFixture("second", 1, 25)
			quotaOK(t, db.ReconcileWindow(ctx, w, 0, nil))
			b := QuotaBinding{SourceKey: "key", Source: "legacy", Identity: "fingerprint", Workspace: "workspace", Subject: "first", ValidFrom: quotaEpoch, Windows: []string{w.Window}}
			quotaOK(t, db.BindQuotaSubject(ctx, b, 0))
			b.Subject, b.ValidFrom = w.Subject, at
			quotaOK(t, db.BindQuotaSubject(ctx, b, 1))
			snapshots, err := db.QuotaStartSnapshots(ctx, []QuotaBindingLookup{{"key", at}, {"key", at.Add(-1)}, {"missing", at}, {"key", at}})
			quotaOK(t, err)
			if len(snapshots) != 4 || snapshots[0].Binding.Subject != w.Subject || snapshots[0].Binding.Version != 2 ||
				snapshots[1].Binding.Subject != "first" || snapshots[1].Binding.Version != 1 || snapshots[2].Binding.Version != 0 ||
				snapshots[3].Windows[w.Window].UsedPP != 25 || len(snapshots[1].Windows) != 0 {
				t.Fatal("binding interval or window projection changed")
			}

			d := QuotaDemand{LogicalID: "request", ArrivedAt: at, Model: "first"}
			replay := d
			replay.Model = "other"
			a := QuotaAttempt{ID: "new", LogicalID: d.LogicalID, Subject: w.Subject, Protocol: "responses", StartedAt: at}
			prior := a
			prior.ID, prior.Subject = "prior", "first"
			windows := []QuotaPending{{Window: "5h", Generation: 1, EstimatedPP: .5}, {Window: "long", Generation: 1, EstimatedPP: .1}}
			quotaOK(t, db.StartQuotaAttempt(ctx, prior, windows))
			missing := QuotaCount{State: "missing"}
			u := QuotaUsage{Schema: 1, Protocol: "responses", ModelReported: true, Input: missing, Cached: missing, Output: missing, Reasoning: missing, Total: missing}
			c := QuotaCompletion{ID: a.ID, Model: "reported", Usage: &u, Outcome: "possible", FinishedAt: at.Add(time.Second)}
			earlier := c
			earlier.ID = prior.ID
			events := []QuotaShadowEvent{{Demand: &d}, {Finish: &earlier}, {Start: &a, Windows: windows}, {Demand: &replay}, {Finish: &c}}
			// A late conditional failure must roll back the new rows and any other
			// completion in the UPDATE, regardless of the driver's execution order.
			c.FinishedAt = at.Add(-1)
			quotaWant(t, db.TryQuotaShadowBatch(ctx, events), ErrQuotaConflict)
			_, err = db.QuotaDemandByID(ctx, d.LogicalID)
			quotaWant(t, err, sql.ErrNoRows)
			_, _, err = db.QuotaAttemptByID(ctx, a.ID)
			quotaWant(t, err, sql.ErrNoRows)
			_, saved, err := db.QuotaAttemptByID(ctx, prior.ID)
			quotaOK(t, err)
			if saved.Version != 0 {
				t.Fatal("partial completion")
			}
			c.FinishedAt = at.Add(time.Second)
			u.Protocol = "chat"
			quotaWant(t, db.TryQuotaShadowBatch(ctx, events), ErrQuotaInvalid)
			u.Protocol = "responses"
			quotaOK(t, db.TryQuotaShadowBatch(ctx, events))
			got, err := db.QuotaDemandByID(ctx, d.LogicalID)
			quotaOK(t, err)
			if got.Model != d.Model {
				t.Fatal("first demand overwritten")
			}
			for _, start := range []QuotaAttempt{prior, a} {
				got, c, err := db.QuotaAttemptByID(ctx, start.ID)
				quotaOK(t, err)
				if got != start || c.Version != 1 || c.Usage == nil || *c.Usage != u {
					t.Fatal("dispatch or usage changed")
				}
				ps, err := db.QuotaAttemptWindows(ctx, start.ID)
				quotaOK(t, err)
				if len(ps) != 2 || ps[0].Version != 1 || ps[1].Version != 1 || ps[0].PendingPP != .5 || ps[1].PendingPP != .1 {
					t.Fatal("missing dual-window projection")
				}
			}
			quotaWant(t, db.TryQuotaShadowBatch(ctx, events), ErrQuotaConflict)
			correction := c
			correction.Version, correction.Outcome, correction.CostsPP = 2, "billed", map[string]float64{"5h": .7}
			quotaOK(t, db.FinishQuotaAttempt(ctx, correction))
			quotaWant(t, db.TryQuotaShadowBatch(ctx, []QuotaShadowEvent{{Finish: &c}}), ErrQuotaConflict)
			quotaAssertP(t, db, a.ID, "5h", .7, false)

			// Opposite subject orders must be safe on independent connections.
			var wg sync.WaitGroup
			for i := range 4 {
				wg.Go(func() {
					var events []QuotaShadowEvent
					for j := range QuotaShadowBatchLimit {
						start := a
						start.ID = fmt.Sprintf("worker-%d-%d", i, j)
						start.Subject = fmt.Sprintf("shared-%d", j%4)
						events = append(events, QuotaShadowEvent{Start: &start, Windows: windows})
					}
					if i%2 == 1 {
						slices.Reverse(events)
					}
					if err := db.TryQuotaShadowBatch(ctx, events); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			var count int
			quotaOK(t, db.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM quota_attempt_window").Scan(&count))
			if count != 4+8*QuotaShadowBatchLimit {
				t.Fatalf("windows=%d", count)
			}
		})
	}
}
