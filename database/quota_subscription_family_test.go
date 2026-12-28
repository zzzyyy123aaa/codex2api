package database

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestQuotaSubscriptionFamilies(t *testing.T) {
	const spark = "gpt-5.3-codex-spark"
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := time.Now().UTC()
			db.quotaBudgetClock = func() time.Time { return now }
			b, ordinary := quotaFormalFixture(t, db, now, "families", true)
			extra := b.Windows[0]
			extra.Dimension, extra.Generation = "spark", "independent"
			b.Windows = append(b.Windows, extra)
			b.Windows[2].Target = 12 // two requests across both families
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			bind, err := db.QuotaBindingAt(ctx, ordinary.SourceKey, now)
			quotaOK(t, err)
			special := ordinary
			special.Attempt.ID, special.Attempt.LogicalID, special.Attempt.Model = "special", "turn-special", spark
			special.Costs = map[string]int64{"spark": 7, "rpm": 1}
			special.Generations = map[string]string{"spark": extra.Generation, "rpm": "first"}
			// A budget row alone must never stand in for confirmed entitlement.
			if _, err := db.ReserveQuota(ctx, special); !errors.Is(err, ErrBudgetDenied) {
				t.Fatalf("unbound Spark: %v", err)
			}
			bind.Windows = []string{"5h", "long", "spark"}
			bind.ValidFrom, bind.Version = now, 2
			quotaOK(t, db.BindQuotaSubject(ctx, bind, 1))
			ordinary.Attempt.BindingVersion, special.Attempt.BindingVersion = 2, 2

			for _, r := range []QuotaReservation{special, ordinary} {
				view := bind.ForModel(r.Attempt.Model)
				quote, _, err := db.QuotaQuoteSnapshot(ctx, view)
				quotaOK(t, err)
				if len(quote.Windows) != len(r.Costs) {
					t.Fatal("wrong quote dimensions")
				}
				for _, w := range quote.Windows {
					if r.Costs[w.Dimension] <= 0 {
						t.Fatal("subscription family or shared scope changed")
					}
				}
				wrong := r
				if r.Attempt.Model == spark {
					wrong.Costs, wrong.Generations = ordinary.Costs, ordinary.Generations
				} else {
					wrong.Costs, wrong.Generations = special.Costs, special.Generations
				}
				if _, err := db.ReserveQuota(ctx, wrong); err == nil {
					t.Fatal("forged window set won a permit")
				}
				p, err := db.ReserveQuota(ctx, r)
				quotaOK(t, err)
				quotaOK(t, db.BeginQuotaWrite(ctx, p, "http", "responses"))
				quotaOK(t, db.MarkQuotaWritten(ctx, p))
				quotaOK(t, db.SettleQuota(ctx, p, "finish:"+p.AttemptID, nil))
			}
			if !reflect.DeepEqual(bind.Windows, []string{"5h", "long", "spark"}) {
				t.Fatal("filtered shared binding in place")
			}
			live, err := db.QuotaBudget(ctx, b.Subject)
			quotaOK(t, err)
			want := map[string]int64{"5h": 10, "long": 10, "spark": 7, "rpm": 2}
			if len(live.Windows) != len(want) || live.Limits.Active != 0 {
				t.Fatal("window or active slot leak")
			}
			for _, w := range live.Windows {
				if w.Pending != want[w.Dimension] {
					t.Fatalf("%s pending=%d want=%d", w.Dimension, w.Pending, want[w.Dimension])
				}
			}
			ordinary.Attempt.ID, special.Attempt.ID = "another", "another-special"
			for _, r := range []QuotaReservation{ordinary, special} {
				if _, err := db.ReserveQuota(ctx, r); !errors.Is(err, ErrBudgetDenied) {
					t.Fatalf("shared RPM bypass: %v", err)
				}
			}
		})
	}
}

func TestQuotaSubscriptionFamilyProjection(t *testing.T) {
	for _, src := range []string{"personal", "legacy"} {
		b := QuotaBinding{Source: src, Subject: "sub", Windows: []string{"long", "spark"}}
		if got := b.ForModel(" GPT-5.3-CODEX-SPARK "); !reflect.DeepEqual(got.Windows, []string{"spark"}) {
			t.Fatal(src, "Spark missing")
		}
		if got := b.ForModel("standard"); !reflect.DeepEqual(got.Windows, []string{"long"}) {
			t.Fatal(src, "invented short window")
		}
		b.Windows = []string{"spark"}
		if got := b.ForModel("standard"); len(got.Windows) != 0 {
			t.Fatal(src, "normal model borrowed Spark")
		}
	}
	provider := QuotaBinding{Source: "provider", Subject: "wallet"}
	if got := provider.ForModel("gpt-5.3-codex-spark"); !reflect.DeepEqual(got, provider) {
		t.Fatal("provider binding changed")
	}
}
