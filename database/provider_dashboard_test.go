package database

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestProviderDashboardStorage(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			if !db.DrainBackgroundTasks(30 * time.Second) {
				t.Fatal("initial background migration timed out")
			}
			peer := quotaFormalPeer(t, db, driver)
			key, err := db.InsertAPIKey(ctx, "test", uuid.NewString())
			quotaOK(t, err)
			p, err := db.SaveProviderResource(ctx, ProviderResource{Platform: "deepseek", Product: "api", Region: "cn", BillingScope: "test", Protocol: "responses", Enabled: true, Models: []ProviderModel{{Model: "m", Stream: true}}}, uuid.NewString())
			quotaOK(t, err)
			r, err := db.SaveProviderRoute(ctx, ProviderRoute{KeyID: key, Mode: "auto", Alias: "provider/auto/test", Enabled: true, Targets: []ProviderTarget{{AccountID: p.AccountID, Version: 1, Model: "m", Product: p.Product, Region: p.Region, DailyLimitMinor: 10, MonthlyLimitMinor: 100, PaidLimitMinor: 100, Currency: "CNY"}}})
			quotaOK(t, err)
			at := time.Now().UTC()
			price := ProviderPrice{Platform: p.Platform, Product: p.Product, Model: "m", Unit: "CNY", Source: "operator", Scale: 100, ValidFrom: at, ValidUntil: at.Add(time.Hour), Verified: true, Tiers: []ProviderPriceTier{{Name: "basic", InputPerMillion: 1}}}
			compete := func(task func(*DB) error) {
				t.Helper()
				var wg sync.WaitGroup
				results := make(chan error, 2)
				for _, conn := range []*DB{db, peer} {
					wg.Go(func() { results <- task(conn) })
				}
				wg.Wait()
				a, b := <-results, <-results
				if a != nil && b != nil || a == nil && b == nil || !errors.Is(errors.Join(a, b), ErrProviderConflict) {
					t.Fatalf("CAS: %v %v", a, b)
				}
			}
			compete(func(d *DB) error { _, err := d.SaveProviderPrice(ctx, price); return err })
			card, err := peer.VerifiedProviderPrice(ctx, price, at, false)
			quotaOK(t, err)
			if card.Version != 1 {
				t.Fatal("price version")
			}
			_, err = db.VerifiedProviderPrice(ctx, price, price.ValidUntil, false)
			quotaWant(t, err, sql.ErrNoRows)
			_, err = db.SaveProviderPrice(ctx, card)
			quotaWant(t, err, ErrProviderConflict)
			changes, err := db.ProviderModelDiff(ctx, p, []ProviderModel{{Model: "m"}, {Model: "extra"}})
			quotaOK(t, err)
			if len(changes) != 2 || len(changes[1].Aliases) != 1 || len(changes[1].PriceVersions) != 1 {
				t.Fatal("impact", changes)
			}
			list, n, err := db.ProviderResourcePage(ctx, p.Platform, 10, 0)
			quotaOK(t, err)
			if n != 1 || len(list) != 1 || list[0].AccountID != p.AccountID {
				t.Fatal("resource page")
			}
			for i, result := range []string{"completed", "http_429", "unsent", "stale", "private"} {
				a := QuotaAttempt{ID: uuid.NewString(), LogicalID: uuid.NewString(), Ref: QuotaRef{Source: "provider", AccountID: p.AccountID, Platform: p.Platform}, ResourceVersion: p.Version, StartedAt: at.Add(-time.Second)}
				outcome := "possible"
				switch result {
				case "unsent":
					outcome = "unsent"
				case "stale":
					a.ResourceVersion++
				case "private":
					a.Ref.Source = "personal"
				}
				quotaOK(t, db.StartQuotaAttempt(ctx, a, nil))
				quotaOK(t, db.FinishQuotaAttempt(ctx, QuotaCompletion{ID: a.ID, Outcome: outcome, Result: result, FinishedAt: a.StartedAt.Add(time.Duration((i+1)*10) * time.Millisecond)}))
			}
			health, err := db.ProviderHealthPage(ctx, list, at)
			quotaOK(t, err)
			if h := health[p.AccountID]; h.Samples != 2 || h.Rate == nil || *h.Rate != 0.5 || h.P95 == nil || *h.P95 != 20 {
				t.Fatal("provider health scope, HTTP errors or P95")
			}
			_, err = db.ProviderLatestBalance(ctx, "unknown", "CNY", at)
			quotaWant(t, err, sql.ErrNoRows)
			compete(func(d *DB) error { _, err := d.SaveProviderResource(ctx, p, uuid.NewString()); return err })
			_, n, err = db.ProviderModelHistory(ctx, p.AccountID, 10, 0)
			quotaOK(t, err)
			if n != 2 {
				t.Fatal("model history", n)
			}
			if err := db.CheckProviderRevision(ctx, key, r.Alias, r.Version, r.Targets[0], 1); err == nil {
				t.Fatal("rotated target accepted")
			}
			r.Enabled = false
			compete(func(d *DB) error { _, err := d.SaveProviderRoute(ctx, r); return err })
			_, n, err = db.ProviderAudit(ctx, 10, 0)
			quotaOK(t, err)
			if n != 5 {
				t.Fatal("non-atomic audit", n)
			}
		})
	}
}

func TestProviderDashboardPeriodCeilings(t *testing.T) {
	if (ProviderTarget{PaidLimitMinor: 1 << 53}).ValidSpendLimits() {
		t.Fatal("unsafe JSON paid ceiling")
	}
	v := ProviderTarget{Currency: "CNY", PaidLimitMinor: 100, DailyLimitMinor: 10, MonthlyLimitMinor: 100}
	windows := []BudgetWindow{{Dimension: "spend:CNY:day", Target: 10}, {Dimension: "spend:CNY:month", Target: 100}}
	if !v.AllowsSpendWindows(windows) || v.AllowsSpendWindows(windows[:1]) || v.AllowsSpendWindows(windows[1:]) {
		t.Fatal("missing limit")
	}
	windows[0].Target++
	if v.AllowsSpendWindows(windows) {
		t.Fatal("excessive daily ceiling")
	}
	windows[0].Target--
	windows[1].Target++
	if v.AllowsSpendWindows(windows) {
		t.Fatal("excessive monthly ceiling")
	}
}

func TestProviderDashboardTariffSnapshot(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			now := quotaEpoch
			db.quotaBudgetClock = func() time.Time { return now }
			initial := quotaPlanTestStamp(t, db)
			price := ProviderPrice{Platform: "deepseek", Product: "api", Model: "safe", Unit: "CNY", Scale: 100, Source: "fixture", ValidFrom: now, ValidUntil: now.Add(time.Hour), Tiers: []ProviderPriceTier{{Name: "base", InputPerMillion: 100}}}
			draft, err := db.SaveProviderPrice(ctx, price)
			quotaOK(t, err)
			if quotaPlanTestStamp(t, db) != initial {
				t.Fatal("draft altered plan")
			}
			draft.Verified = true
			active, err := db.SaveProviderPrice(ctx, draft)
			quotaOK(t, err)
			if quotaPlanTestStamp(t, db) == initial {
				t.Fatal("active tariff missing in topology")
			}
			bad := active
			bad.Version++
			raw, err := json.Marshal(bad)
			quotaOK(t, err)
			_, err = db.conn.ExecContext(ctx, `UPDATE provider_price_card SET card=$1 WHERE model=$2 AND verified=TRUE`, string(raw), active.Model)
			quotaOK(t, err)
			_, err = db.VerifiedProviderPrice(ctx, active, now, false)
			quotaWant(t, err, ErrProviderConflict)
			now = active.ValidUntil
			if quotaPlanTestStamp(t, db) != initial {
				t.Fatal("expired card affected plan")
			}
		})
	}
}

func TestProviderDashboardTombstone(t *testing.T) {
	db := quotaTestDB(t, "sqlite")
	ctx := t.Context()
	key, err := db.InsertAPIKey(ctx, "review", uuid.NewString())
	quotaOK(t, err)
	p, err := db.SaveProviderResource(ctx, ProviderResource{Platform: "openai", Product: "api", Region: "global", Protocol: "responses", BillingScope: "test", Enabled: true, Models: []ProviderModel{{Model: "m", Stream: true}}}, uuid.NewString())
	quotaOK(t, err)
	target := ProviderTarget{AccountID: p.AccountID, Version: 1, Model: "m", Product: p.Product, Region: p.Region, Currency: "USD", PaidLimitMinor: 1}
	r, err := db.SaveProviderRoute(ctx, ProviderRoute{KeyID: key, Mode: "auto", Alias: "provider/auto/test", Enabled: true, Targets: []ProviderTarget{target}})
	quotaOK(t, err)
	_, err = db.conn.ExecContext(ctx, "UPDATE accounts SET deleted_at=CURRENT_TIMESTAMP WHERE id=$1", p.AccountID)
	quotaOK(t, err)
	_, err = db.ProviderResource(ctx, p.AccountID)
	quotaWant(t, err, sql.ErrNoRows)
	_, err = db.SaveProviderResource(ctx, p, uuid.NewString())
	quotaWant(t, err, sql.ErrNoRows)
	_, err = db.SaveProviderRoute(ctx, r)
	quotaWant(t, err, ErrProviderConflict)
	quotaWant(t, db.CheckProviderRevision(ctx, key, r.Alias, r.Version, target, 1), sql.ErrNoRows)
	r.Enabled = false
	_, err = db.SaveProviderRoute(ctx, r)
	quotaOK(t, err)
}
