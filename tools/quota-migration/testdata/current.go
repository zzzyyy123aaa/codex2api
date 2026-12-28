package main

import (
	"context"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

// Identity and workspace are synthetic. Recompute the expected subject from
// these inputs on every read, independently of the restored reservation.
const workspace = "migration-fixture"

func binding(at time.Time) (database.QuotaRef, database.QuotaBinding, error) {
	ref := auth.QuotaCredentialRef(database.CodexBearer{ID: 2, Generation: 1, AccountID: workspace, Workspace: workspace})
	b, err := auth.ResolveQuotaSubject(ref, auth.QuotaEvidence{
		Basis: "admin", SubscriptionID: "migration", Workspace: workspace,
		ValidFrom: at, Windows: []string{"5h", "long"},
	})
	return ref, b, err
}

// Persist one outstanding writer and one unknown bill. Neither the previous
// scheduler nor the restored copy ever receives real requests.
func createDebt(ctx context.Context, db *database.DB, p database.QuotaPolicy) bool {
	id, err := db.InsertAccountWithCredentials(ctx, "ledger", map[string]any{"account_id": workspace, "access_token": "inert-fixture"}, "")
	if err != nil || id != 2 {
		return false
	}
	at := time.Now().UTC().Add(-time.Second)
	ref, b, err := binding(at)
	if err != nil || db.BindQuotaSubject(ctx, b, 0) != nil {
		return false
	}
	budget := database.QuotaBudget{Subject: b.Subject, Limits: database.BudgetLimits{Safe: 2, MixRate: 1600, Service: 20 * time.Second}}
	for _, d := range b.Windows {
		duration := 5 * time.Hour
		if d == "long" {
			duration = 168 * time.Hour
		}
		budget.Windows = append(budget.Windows, database.BudgetWindow{Dimension: d, Generation: "before-backup", Target: 30, Used: 10, Standard: 20, Last: at, FreshUntil: at.Add(time.Hour), Reset: at.Add(duration)})
	}
	if db.ConfigureQuotaBudget(ctx, budget, 0) != nil || db.HeartbeatQuotaInstance(ctx, "migration", p.Version) != nil {
		return false
	}
	p.Mode, p.Subjects = "enforce", []string{b.Subject}
	p, err = db.SaveQuotaPolicy(ctx, "quota_paced", p, 1)
	if err != nil || p.Version != 2 {
		return false
	}
	for _, state := range []string{"sending", "unknown"} {
		id := "debt-" + state
		permit, err := db.ReserveQuota(ctx, database.QuotaReservation{
			Attempt:   database.QuotaAttempt{ID: id, LogicalID: "turn-" + state, Subject: b.Subject, Ref: ref, BindingVersion: 1, Model: "gpt-test", StartedAt: at},
			SourceKey: b.SourceKey, PolicyVersion: 1, ClusterVersion: p.Version,
			Costs: map[string]int64{"5h": 5, "long": 8}, Generations: map[string]string{"5h": "before-backup", "long": "before-backup"},
		})
		if err != nil || db.BeginQuotaWrite(ctx, permit, "http", "responses") != nil || db.MarkQuotaWritten(ctx, permit) != nil {
			return false
		}
		if state == "unknown" && db.SettleQuota(ctx, permit, "lost-receipt", nil) != nil {
			return false
		}
	}
	return verifyDebt(ctx, db)
}

func verifyDebt(ctx context.Context, db *database.DB) bool {
	_, b, err := binding(time.Time{})
	if err != nil {
		return false
	}
	budget, err := db.QuotaBudget(ctx, b.Subject)
	if err != nil || budget.PolicyVersion != 1 || budget.Limits.Active != 1 || len(budget.Windows) != 2 {
		return false
	}
	for i, d := range []string{"5h", "long"} {
		w := budget.Windows[i]
		pending := []int64{10, 16}[i]
		if w.Dimension != d || w.Generation != "before-backup" || w.Used != 10 || w.Target != 30 || w.Pending != pending || w.Balance != 20-pending {
			return false
		}
	}
	for _, want := range []string{"sending", "unknown"} {
		r, state, err := db.QuotaReservationByID(ctx, "debt-"+want)
		if err != nil || state != want || r.ClusterVersion != 2 || r.PolicyVersion != 1 || r.Attempt.LogicalID != "turn-"+want || r.Attempt.Subject != b.Subject || r.SourceKey != b.SourceKey || r.Costs["5h"] != 5 || r.Costs["long"] != 8 {
			return false
		}
	}
	return true
}

func init() {
	checkPolicy = func(ctx context.Context, db *database.DB, phase string) bool {
		p, err := db.GetQuotaPolicy(ctx)
		if err != nil {
			return false
		}
		switch phase {
		case "upgrade":
			if p.Version != 0 || p.Mode != "off" {
				return false
			}
			p.Mode = "observe"
			p.RefreshPreflight = true
			p, err = db.SaveQuotaPolicy(ctx, "fill_first", p, 1)
			return err == nil && p.Version == 1 && createDebt(ctx, db, p)
		case "rollback":
			if p.Version != 2 || p.Mode != "enforce" || !p.RefreshPreflight || !verifyDebt(ctx, db) {
				return false
			}
			p.Mode = "off"
			p.Subjects = []string{}
			p.RefreshPreflight = false
			p, err = db.SaveQuotaPolicy(ctx, "fill_first", p, 1)
			if err != nil {
				return false
			}
		case "read":
		default:
			return false
		}
		return p.Version == 3 && p.Mode == "off" && !p.RefreshPreflight && verifyDebt(ctx, db)
	}
}
