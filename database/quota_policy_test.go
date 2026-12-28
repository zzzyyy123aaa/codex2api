package database

import (
	"errors"
	"testing"
	"time"
)

func TestQuotaPolicyFirstPlannerFence(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			_, err := db.AcquireQuotaPlanLease(ctx, "default", "legacy", 1, time.Minute)
			quotaOK(t, err)
			p := DefaultQuotaPolicy()
			p.Mode = "observe"
			p.PlannerEnabled = true
			p, err = db.SaveQuotaPolicy(ctx, "round_robin", p, 1)
			quotaOK(t, err)
			if p.Version != 1 {
				t.Fatal(p.Version)
			}
			_, err = db.AcquireQuotaPlanLease(ctx, "default", "legacy", 1, time.Minute)
			quotaWant(t, err, ErrQuotaPlanStale)
			_, err = db.AcquireConfiguredQuotaPlanLease(ctx, "default", "current", 1, time.Minute, true)
			quotaOK(t, err)
			quotaWant(t, db.RetireQuotaPlan(ctx, "default", 1), ErrQuotaPlanStale)
			_, err = db.AcquireConfiguredQuotaPlanLease(ctx, "default", "peer", 1, time.Minute, true)
			quotaWant(t, err, ErrQuotaPlanBusy)
			p.Mode = "off"
			p.PlannerEnabled = false
			p, err = db.SaveQuotaPolicy(ctx, "round_robin", p, 1)
			quotaOK(t, err)
			_, err = db.AcquireConfiguredQuotaPlanLease(ctx, "default", "current", p.Version, time.Minute, true)
			quotaWant(t, err, ErrQuotaPlanStale)
		})
	}
}

func TestQuotaPolicyMissingAndMixedState(t *testing.T) {
	ctx := t.Context()
	db := quotaTestDB(t, "sqlite")
	p := DefaultQuotaPolicy()
	if db.LegacyQuotaAllowed(ctx) {
		t.Fatal("missing settings permitted dispatch")
	}
	p.Mode = "observe"
	p, err := db.SaveQuotaPolicy(ctx, "round_robin", p, 1)
	quotaOK(t, err)
	if !db.LegacyQuotaAllowedAt(ctx, 0) || !db.LegacyQuotaAllowedAt(ctx, p.Version) || db.LegacyQuotaAllowedAt(ctx, p.Version+1) {
		t.Fatal("advisory transition or rollback fence")
	}
	_, err = db.conn.ExecContext(ctx, "UPDATE quota_policy SET version=version+1")
	quotaOK(t, err)
	for _, read := range []func() error{
		func() error { _, err := db.GetSystemSettings(ctx); return err },
		func() error { _, err := db.GetSchedulerRuntimeSettings(ctx); return err },
	} {
		if !errors.Is(read(), ErrQuotaInvalid) {
			t.Fatal("inconsistent settings projection")
		}
	}
	if db.LegacyQuotaAllowedAt(ctx, p.Version) {
		t.Fatal("mixed revision permitted dispatch")
	}
}

func TestQuotaPolicyFences(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			now := time.Now().UTC()
			db.quotaBudgetClock = func() time.Time { return now }
			b, r := quotaFormalFixture(t, db, now, "managed", false)
			b.Windows[0].Target = 100 * BudgetPP
			b.Windows[1].Target = 100 * BudgetPP
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			p := DefaultQuotaPolicy()
			p.Mode = "enforce"
			p.Subjects = []string{b.Subject}
			p.Reserve = .01
			p.Burst = 1
			if _, err := db.SaveQuotaPolicy(ctx, "quota_paced", p, 1); err == nil {
				t.Fatal("missing instance accepted")
			}
			quotaOK(t, db.HeartbeatQuotaInstance(ctx, "peer", 0))
			if _, err := db.SaveQuotaPolicy(ctx, "quota_paced", p, 2); err == nil {
				t.Fatal("missing peer accepted")
			}
			_, err := db.conn.ExecContext(ctx, `UPDATE quota_instance_status SET capability=0`)
			quotaOK(t, err)
			if _, err := db.SaveQuotaPolicy(ctx, "quota_paced", p, 1); err == nil {
				t.Fatal("old capability accepted")
			}
			quotaOK(t, db.HeartbeatQuotaInstance(ctx, "peer", 0))
			id := r.Attempt.Ref.AccountID
			override := func(value bool) error {
				return db.UpdateAccountSchedulerMetadata(ctx, id, OptionalNullInt64{}, OptionalNullInt64{}, OptionalBool{}, OptionalInt64Slice{}, OptionalStringSlice{}, OptionalInt64Slice{}, OptionalString{}, map[string]any{"ignore_usage_limit_status_override": value})
			}
			quotaOK(t, override(true))
			var conflict *QuotaPolicyError
			if _, err := db.SaveQuotaPolicy(ctx, "quota_paced", p, 1); !errors.As(err, &conflict) || conflict.Field != "ignore_usage_limit_status_override" {
				t.Fatal("unsafe override accepted", err)
			}
			quotaOK(t, override(false))
			yes, no := true, false
			quotaOK(t, db.UpdateAccountCredit(ctx, id, &yes, nil))
			if _, err := db.SaveQuotaPolicy(ctx, "quota_paced", p, 1); !errors.As(err, &conflict) || conflict.Field != "credit_enabled" {
				t.Fatal("unsafe credits accepted", err)
			}
			quotaOK(t, db.UpdateAccountCredit(ctx, id, &no, nil))
			p, err = db.SaveQuotaPolicy(ctx, "quota_paced", p, 1)
			quotaOK(t, err)
			if !errors.As(override(true), &conflict) || !errors.As(db.UpdateAccountCredit(ctx, id, nil, &yes), &conflict) {
				t.Fatal("override enabled while enforcing")
			}
			if p.Version != 1 || db.LegacyQuotaAllowed(ctx) {
				t.Fatal("wrong revision or legacy bypass")
			}
			full, err := db.GetSystemSettings(ctx)
			quotaOK(t, err)
			if full.SchedulerMode != "quota_paced" || full.QuotaPolicy.Version != 1 {
				t.Fatal("restart lost enforced policy")
			}
			full.SchedulerMode = "fill_first"
			if !errors.Is(db.UpdateSystemSettings(ctx, full), ErrQuotaPolicyVersion) {
				t.Fatal("stale writer rolled back mode")
			}
			for range 100 {
				if _, err := db.ReserveQuota(ctx, r); !errors.Is(err, ErrQuotaConflict) {
					t.Fatal("stale reservation accepted", err)
				}
			}
			state, err := db.QuotaBudget(ctx, b.Subject)
			quotaOK(t, err)
			for _, w := range state.Windows {
				if w.HardOnly {
					continue
				}
				if w.Dimension == "5h" && w.Target != 90*BudgetPP || w.Dimension == "long" && w.Target != 85*BudgetPP || w.Reserve != BudgetPP || w.Burst != w.Standard || !w.FreshUntil.Equal(now.Add(300*time.Second)) {
					t.Fatal("wrong effective ceiling", w.Dimension)
				}
			}
			r.ClusterVersion = p.Version
			permit, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			p.Mode = "off"
			p, err = db.SaveQuotaPolicy(ctx, "round_robin", p, 1)
			quotaOK(t, err)
			if err := db.BeginQuotaSend(ctx, permit); !errors.Is(err, ErrQuotaConflict) {
				t.Fatal("stale begin", err)
			}
			quotaOK(t, db.AbortQuotaUnsent(ctx, permit))
			restored, err := db.QuotaBudget(ctx, b.Subject)
			quotaOK(t, err)
			if restored.Limits.Active != 0 || restored.Windows[0].Target != 100*BudgetPP || restored.Windows[0].Reserve != 0 || restored.Windows[0].Pending != 0 {
				t.Fatal("permanent mutation of subject policy")
			}
			now = now.Add(6 * time.Minute)
			quotaOK(t, db.HeartbeatQuotaInstance(ctx, "peer", p.Version))
			p.Mode = "enforce"
			if _, err := db.SaveQuotaPolicy(ctx, "quota_paced", p, 1); err == nil {
				t.Fatal("stale prior accepted")
			}
		})
	}
}
