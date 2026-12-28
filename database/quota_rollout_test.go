package database

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// Apply real policy CAS operations, including rollback with an ambiguous
// in-flight write. The old scheduler is only read here, never used to send.
func TestQuotaRolloutRollback(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := quotaTestDB(t, driver)
			peers := 1
			if driver == "postgres" {
				peers = 3
			}
			now := time.Now().UTC()
			db.quotaBudgetClock = func() time.Time { return now }
			b, r := quotaFormalFixture(t, db, now, "rollout", false)
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			previous := DefaultQuotaPolicy()
			previous.Burst = 1
			previous.RefreshPreflight = true
			const legacy = "remaining_quota"
			policy, err := db.SaveQuotaPolicy(ctx, legacy, previous, peers)
			quotaOK(t, err)
			heartbeat := func() {
				t.Helper()
				for i := range peers {
					quotaOK(t, db.HeartbeatQuotaInstance(ctx, fmt.Sprintf("writer-%d", i), policy.Version))
				}
			}
			save := func(mode string) {
				t.Helper()
				before := policy.Version
				policy, err = db.SaveQuotaPolicy(ctx, mode, policy, peers)
				quotaOK(t, err)
				if policy.Version != before+1 {
					t.Fatal("non-monotonic policy revision")
				}
			}
			policy.Mode = "observe"
			policy.RefreshReplay = true
			policy.Subjects = []string{b.Subject}
			save(legacy)
			heartbeat()
			policy.Mode = "enforce"
			save("quota_paced")
			heartbeat()
			policy.PlannerEnabled = true
			save("quota_paced")
			heartbeat()
			stale := policy.Clone()
			r.ClusterVersion = policy.Version
			permit, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			quotaOK(t, db.BeginQuotaWrite(ctx, permit, "http", "responses"))
			quotaOK(t, db.MarkQuotaWritten(ctx, permit))
			start := time.Now()
			policy.PlannerEnabled = false
			save("quota_paced")
			if db.LegacyQuotaAllowed(ctx) {
				t.Fatal("sort fallback disabled hard limits")
			}
			heartbeat()
			// No additional traffic. Preserve the outstanding debit for reconciliation.
			previous.Version = policy.Version
			policy = previous.Clone()
			save(legacy)
			heartbeat()
			if _, err := db.SaveQuotaPolicy(ctx, "quota_paced", stale, peers); !errors.Is(err, ErrQuotaPolicyVersion) {
				t.Fatal("stale publisher accepted", err)
			}
			if db.LegacyQuotaAllowedAt(ctx, policy.Version+1) {
				t.Fatal("future writer accepted")
			}
			instances, err := db.QuotaInstances(ctx)
			quotaOK(t, err)
			if len(instances) != peers {
				t.Fatal("incomplete writer inventory")
			}
			for _, instance := range instances {
				if instance.Version != policy.Version {
					t.Fatal("stale writer")
				}
			}
			settings, err := db.GetSystemSettings(ctx)
			quotaOK(t, err)
			previous.Version = policy.Version
			if settings.SchedulerMode != legacy || !reflect.DeepEqual(settings.QuotaPolicy, &previous) {
				t.Fatal("partial restore", settings.QuotaPolicy)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Minute {
				t.Fatal("isolation deadline")
			} else {
				t.Logf("configuration rollback and writer checks: %v", elapsed)
			}
			quotaFormalState(t, db, b.Subject, 1, 10, 1)
			if db.AbortQuotaUnsent(ctx, permit) == nil {
				t.Fatal("ambiguous send refunded")
			}
			quotaOK(t, db.SettleQuota(ctx, permit, "late-receipt", r.Costs))
			quotaOK(t, db.SettleQuota(ctx, permit, "late-receipt", r.Costs))
			quotaFormalState(t, db, b.Subject, 0, 10, 1)
		})
	}
}
