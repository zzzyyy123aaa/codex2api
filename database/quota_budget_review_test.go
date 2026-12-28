package database

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestQuotaFormalReview(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			db.quotaBudgetClock = func() time.Time { return now }
			t.Run("binding_windows", func(t *testing.T) {
				b, r := quotaFormalFixture(t, db, now, "long-only", false)
				binding, err := db.QuotaBindingAt(ctx, r.SourceKey, now)
				quotaOK(t, err)
				binding.Version++
				binding.ValidFrom = now
				binding.Windows = []string{"long"}
				quotaOK(t, db.BindQuotaSubject(ctx, binding, 1))
				r.Attempt.BindingVersion = binding.Version
				b.Windows[0].Used = b.Windows[0].Target
				quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
				delete(r.Costs, "5h")
				delete(r.Generations, "5h")
				p, err := db.ReserveQuota(ctx, r)
				quotaOK(t, err)
				quotaOK(t, db.BeginQuotaSend(ctx, p))
				s, err := db.QuotaBudget(ctx, b.Subject)
				quotaOK(t, err)
				if s.Windows[0].Pending != 0 || s.Windows[1].Pending != 10 || s.Windows[2].Pending != 1 {
					t.Fatalf("unbound window charged or hard limit omitted: %+v", s.Windows)
				}
				quotaOK(t, db.AbortQuotaUnsent(ctx, p))
				quotaFormalState(t, db, b.Subject, 0, 0, 0)
				delete(r.Costs, "rpm")
				delete(r.Generations, "rpm")
				r.Attempt.ID = uuid.NewString()
				_, err = db.ReserveQuota(ctx, r)
				quotaWant(t, err, ErrQuotaConflict)
			})
			t.Run("misclassified_limits", func(t *testing.T) {
				b, _ := quotaFormalFixture(t, db, now, "hard", false)
				b.Windows[0].HardOnly = true
				quotaWant(t, db.ConfigureQuotaBudget(ctx, b, 0), ErrQuotaInvalid)
				b.Windows[0].HardOnly = false
				b.Windows[2].HardOnly = false
				quotaWant(t, db.ConfigureQuotaBudget(ctx, b, 0), ErrQuotaInvalid)
			})
			for _, change := range []string{"binding", "freshness", "credential"} {
				t.Run("shorter_"+change, func(t *testing.T) {
					b, r := quotaFormalFixture(t, db, now, "shorter-"+change, false)
					end := now.Add(2 * time.Second)
					if change == "credential" {
						quotaOK(t, db.UpdateCredentials(ctx, r.Attempt.Ref.AccountID, map[string]any{"expires_at": end.Format(time.RFC3339Nano)}))
					}
					quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
					p, err := db.ReserveQuota(ctx, r)
					quotaOK(t, err)
					switch change {
					case "binding":
						binding, err := db.QuotaBindingAt(ctx, r.SourceKey, now)
						quotaOK(t, err)
						binding.Version++
						binding.ValidFrom = end
						quotaOK(t, db.BindQuotaSubject(ctx, binding, 1))
					case "freshness":
						now = now.Add(time.Millisecond)
						w := b.Windows[0]
						w.Last, w.FreshUntil = now, end
						quotaOK(t, db.ObserveQuotaWindow(ctx, b.Subject, w, nil))
					case "credential":
						if !p.ExpiresAt.Equal(end) {
							t.Fatalf("lease %s crosses credential expiry %s", p.ExpiresAt, end)
						}
						now = end
					}
					if err = db.BeginQuotaSend(ctx, p); err == nil {
						t.Fatal("send permit outlived authorization or observation")
					}
					quotaOK(t, db.AbortQuotaUnsent(ctx, p))
					quotaFormalState(t, db, b.Subject, 0, 0, 0)
				})
			}
			t.Run("access_only_rotation", func(t *testing.T) {
				b, r := quotaFormalFixture(t, db, now, "access-only", false)
				quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
				p, err := db.ReserveQuota(ctx, r)
				quotaOK(t, err)
				quotaOK(t, db.UpdateCredentials(ctx, r.Attempt.Ref.AccountID, map[string]any{"access_token": "replacement-test"}))
				quotaWant(t, db.BeginQuotaSend(ctx, p), ErrQuotaConflict)
				quotaOK(t, db.AbortQuotaUnsent(ctx, p))
				quotaFormalState(t, db, b.Subject, 0, 0, 0)
			})
			t.Run("hard_tpm", func(t *testing.T) {
				b, r := quotaFormalFixture(t, db, now, "tpm", false)
				w := b.Windows[2]
				w.Dimension, w.Standard, w.Target = "tpm:shared", 200, 1000
				b.Windows = append(b.Windows, w)
				r.Generations[w.Dimension], r.Costs[w.Dimension] = w.Generation, 1
				quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
				_, err := db.ReserveQuota(ctx, r)
				quotaWant(t, err, ErrBudgetDenied)
				r.Costs[w.Dimension] = w.Standard
				p, err := db.ReserveQuota(ctx, r)
				quotaOK(t, err)
				quotaOK(t, db.AbortQuotaUnsent(ctx, p))
			})
			for _, scope := range []string{"account", "plan"} {
				t.Run("models_"+scope, func(t *testing.T) {
					b, r := quotaFormalFixture(t, db, now, "models-"+scope, false)
					id := r.Attempt.Ref.AccountID
					quotaOK(t, db.UpdateCredentials(ctx, id, map[string]any{"plan_type": "plus"}))
					quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
					p, err := db.ReserveQuota(ctx, r)
					quotaOK(t, err)
					if scope == "account" {
						quotaOK(t, db.UpdateCredentials(ctx, id, map[string]any{"models": []string{"other"}}))
					} else {
						_, err = db.conn.ExecContext(ctx, `INSERT INTO system_settings(id,codex_plan_model_allowlists) VALUES(1,'{"plus":["other"]}')
							ON CONFLICT(id) DO UPDATE SET codex_plan_model_allowlists=excluded.codex_plan_model_allowlists`)
						quotaOK(t, err)
					}
					quotaWant(t, db.BeginQuotaSend(ctx, p), ErrBudgetDenied)
					quotaOK(t, db.AbortQuotaUnsent(ctx, p))
					quotaFormalState(t, db, b.Subject, 0, 0, 0)
				})
			}
			t.Run("key_model", func(t *testing.T) {
				b, r := quotaFormalFixture(t, db, now, "key-model", false)
				quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
				rules := []APIKeyModelRequestLimit{{ID: "weekly", Model: r.Attempt.Model, MaxRequests: 1}}
				key, err := db.InsertAPIKeyWithOptions(ctx, APIKeyInput{Name: "test", Key: "synthetic-" + uuid.NewString(), Limits: APIKeyLimits{ModelRequestLimits: rules}})
				quotaOK(t, err)
				r.KeyID, r.KeyModel = key, "unlimited"
				_, err = db.ReserveQuota(ctx, r)
				quotaWant(t, err, ErrQuotaConflict)
				r.KeyModel = r.Attempt.Model
				quotaOK(t, db.UpdateAPIKeyLimits(ctx, key, APIKeyLimits{ModelDeny: []string{r.Attempt.Model}}))
				_, err = db.ReserveQuota(ctx, r)
				quotaWant(t, err, ErrBudgetDenied)
				quotaFormalState(t, db, b.Subject, 0, 0, 0)
			})
		})
	}
}

func TestQuotaFormalDelayedCoverage(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := time.Now().UTC()
			db.quotaBudgetClock = func() time.Time { return now }
			b, r := quotaFormalFixture(t, db, now, "late-bill", false)
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			p, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			quotaOK(t, db.BeginQuotaSend(ctx, p))
			w := b.Windows[0]
			rotate := func(generation string) {
				now = w.Reset
				w.Last, w.Reset, w.FreshUntil = now, now.Add(5*time.Hour), now.Add(time.Hour)
				w.Generation, w.Used = generation, 0
				quotaOK(t, db.ObserveQuotaWindow(ctx, b.Subject, w, nil))
			}
			rotate("second")
			now = now.Add(time.Second)
			quotaOK(t, db.SettleQuota(ctx, p, "timeout", nil))
			second := w
			second.Last, second.Used = now, 10
			rotate("third")
			for range 2 {
				quotaOK(t, db.ObserveQuotaWindow(ctx, b.Subject, second, []string{p.AttemptID}))
			}
			state, err := db.QuotaBudget(ctx, b.Subject)
			quotaOK(t, err)
			if s := state.Windows[0]; s.Generation != "third" || s.Pending != 0 || s.Used != 0 || s.Balance != 50 || state.Windows[1].Pending != 10 {
				t.Fatalf("late coverage changed a different generation or dimension: %+v", state.Windows)
			}
		})
	}
}

func TestQuotaFormalRecoveryFault(t *testing.T) {
	db := quotaTestDB(t, "sqlite")
	ctx := t.Context()
	now := time.Now().UTC()
	db.quotaBudgetClock = func() time.Time { return now }
	b, r := quotaFormalFixture(t, db, now, "recovery", false)
	b.Windows[2].Target = 20
	quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
	for _, id := range []string{"bad", "good"} {
		r.Attempt.ID = id
		_, err := db.ReserveQuota(ctx, r)
		quotaOK(t, err)
	}
	now = now.Add(QuotaPermitLifetime)
	_, err := db.conn.ExecContext(ctx, "CREATE TRIGGER fail_recovery BEFORE INSERT ON quota_settlement WHEN NEW.attempt_id='bad' BEGIN SELECT RAISE(ABORT,'injected'); END")
	quotaOK(t, err)
	if db.RecoverQuota(ctx, 10) == nil {
		t.Fatal("failed recovery was hidden")
	}
	quotaFormalState(t, db, b.Subject, 1, 10, 1)
	_, err = db.conn.ExecContext(ctx, "DROP TRIGGER fail_recovery")
	quotaOK(t, err)
	quotaOK(t, db.RecoverQuota(ctx, 10))
	quotaFormalState(t, db, b.Subject, 0, 0, 0)
}

func TestQuotaFormalWeeklyDeadline(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			end := time.Date(2030, 1, 7, 0, 0, 0, 0, time.UTC)
			now := end.Add(-time.Second)
			db.quotaBudgetClock = func() time.Time { return now }
			b, r := quotaFormalFixture(t, db, now, "week", false)
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			rules := []APIKeyModelRequestLimit{{ID: "weekly", Model: r.Attempt.Model, MaxRequests: 1, Timezone: "UTC", ResetWeekday: 1}}
			key, err := db.InsertAPIKeyWithOptions(ctx, APIKeyInput{Name: "test", Key: "synthetic-" + uuid.NewString(), Limits: APIKeyLimits{ModelRequestLimits: rules}})
			quotaOK(t, err)
			r.KeyID = key
			p, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			if !p.ExpiresAt.Equal(end) {
				t.Fatalf("permit %s exceeds weekly hold %s", p.ExpiresAt, end)
			}
			now = end
			quotaWant(t, db.BeginQuotaSend(ctx, p), ErrPermitExpired)
			quotaOK(t, db.RecoverQuota(ctx, 10))
			quotaFormalState(t, db, b.Subject, 0, 0, 0)
			r.Attempt.ID = uuid.NewString()
			p, err = db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			// A legacy writer may finish the same logical turn during a mode
			// switch. Its ledger entry supersedes all provisional holds.
			hit, err := db.ConsumeAPIKeyModelRequest(ctx, key, r.Attempt.LogicalID, r.Attempt.Model, rules, now)
			quotaOK(t, err)
			if hit != nil {
				t.Fatal(hit)
			}
			quotaOK(t, db.BeginQuotaSend(ctx, p))
			var holds int
			quotaOK(t, db.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM quota_weekly_hold WHERE attempt_id=$1", p.AttemptID).Scan(&holds))
			if holds != 0 {
				t.Fatal("legacy charge left a dangling hold")
			}
			quotaOK(t, db.SettleQuota(ctx, p, "unknown", nil))
		})
	}
}
