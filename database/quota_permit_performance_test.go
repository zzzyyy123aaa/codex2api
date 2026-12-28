package database

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A storage-only diagnostic. Keep all four synchronous durability boundaries
// and use an ordinary Key, a real SQLite file and both subscription windows.
// The full admission performance gate lives in proxy.
func BenchmarkQuotaPermitSQLite(b *testing.B) {
	ctx := b.Context()
	db, err := New("sqlite", filepath.Join(b.TempDir(), "permit.db"), "")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	id, err := db.InsertAccountWithCredentials(ctx, "benchmark", map[string]any{
		"account_id": "permit-fixture", "access_token": "synthetic", "plan_type": "pro",
	}, "")
	if err != nil {
		b.Fatal(err)
	}
	key, err := db.InsertAPIKey(ctx, "benchmark", "synthetic-key")
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC()
	subject := admissionDigest("subject", "permit-fixture")
	ref := QuotaRef{AccountID: id, CredentialGeneration: 1, Source: "legacy", Platform: "codex", Product: "subscription",
		Identity: admissionDigest("legacy", "permit-fixture"), Workspace: admissionDigest("workspace", "permit-fixture")}
	source := admissionDigest(ref.Source, ref.Platform, strconv.FormatInt(id, 10))
	if err := db.BindQuotaSubject(ctx, QuotaBinding{SourceKey: source, Source: ref.Source, Identity: ref.Identity,
		Workspace: ref.Workspace, Subject: subject, Scope: "subscription", Basis: "admin", ValidFrom: now,
		Windows: []string{"5h", "long"}}, 0); err != nil {
		b.Fatal(err)
	}
	budget := QuotaBudget{Subject: subject, Limits: BudgetLimits{Safe: 1}}
	req := QuotaReservation{Attempt: QuotaAttempt{Subject: subject, Ref: ref, Model: "mini", BindingVersion: 1},
		SourceKey: source, PolicyVersion: 1, KeyID: key, Costs: map[string]int64{}, Generations: map[string]string{}}
	for _, d := range []string{"5h", "long"} {
		w := BudgetWindow{Dimension: d, Generation: "first", Target: 100 * BudgetPP, Standard: 1,
			Last: now, Reset: now.Add(time.Hour), FreshUntil: now.Add(time.Hour)}
		budget.Windows = append(budget.Windows, w)
		req.Costs[d], req.Generations[d] = 1, w.Generation
	}
	if err := db.ConfigureQuotaBudget(ctx, budget, 0); err != nil {
		b.Fatal(err)
	}
	var reserve, begin, written, settle time.Duration
	for b.Loop() {
		req.Attempt.ID, req.Attempt.LogicalID = uuid.NewString(), uuid.NewString()
		start := time.Now()
		p, err := db.ReserveQuota(ctx, req)
		if err != nil {
			b.Fatal(err)
		}
		held := time.Now()
		if err := db.BeginQuotaWrite(ctx, p, "http", "responses"); err != nil {
			b.Fatal(err)
		}
		begun := time.Now()
		if err := db.MarkQuotaWritten(ctx, p); err != nil {
			b.Fatal(err)
		}
		marked := time.Now()
		if err := db.SettleQuota(ctx, p, "finish:"+p.AttemptID, nil); err != nil {
			b.Fatal(err)
		}
		reserve += held.Sub(start)
		begin += begun.Sub(held)
		written += marked.Sub(begun)
		settle += time.Since(marked)
	}
	for name, elapsed := range map[string]time.Duration{"reserve": reserve, "begin": begin, "written": written, "settle": settle} {
		b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), name+"-ns/op")
	}
	snapshot, err := db.QuotaBudget(ctx, subject)
	if err != nil || snapshot.Limits.Active != 0 || len(snapshot.Windows) != 2 {
		b.Fatal("invalid terminal budget", err)
	}
	for _, w := range snapshot.Windows {
		if w.Pending != int64(b.N) {
			b.Fatalf("pending=%d, want %d", w.Pending, b.N)
		}
	}
}

func TestQuotaFormalPermitEvidence(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			db.quotaBudgetClock = func() time.Time { return now }
			b, r := quotaFormalFixture(t, db, now, "permit-evidence", false)
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			p, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			quotaOK(t, db.BeginQuotaSend(ctx, p))
			stale := p
			stale.ExpiresAt = p.ExpiresAt.Add(time.Nanosecond)
			quotaWant(t, db.MarkQuotaWritten(ctx, stale), ErrQuotaConflict)
			quotaWant(t, db.RenewQuota(ctx, stale), ErrQuotaConflict)
			quotaWant(t, db.SettleQuota(ctx, stale, "unknown", nil), ErrQuotaConflict)
			quotaOK(t, db.MarkQuotaWritten(ctx, p))
			first := now
			now = now.Add(time.Second)
			quotaOK(t, db.MarkQuotaWritten(ctx, p))
			quotaOK(t, db.RenewQuota(ctx, p))
			rec, err := db.reservation(ctx, db.conn, p.AttemptID, false)
			quotaOK(t, err)
			if rec.written != quotaNanos(first) || rec.activity != quotaNanos(now.Add(QuotaActiveLifetime)) {
				t.Fatal("repeated mark replaced evidence or failed renewal")
			}
			now = now.Add(QuotaActiveLifetime)
			quotaWant(t, db.RenewQuota(ctx, p), ErrPermitExpired)
			quotaWant(t, db.MarkQuotaWritten(ctx, p), ErrPermitExpired)
			quotaOK(t, db.SettleQuota(ctx, p, "unknown", nil))
			quotaOK(t, db.SettleQuota(ctx, p, "unknown", nil))
			quotaWant(t, db.SettleQuota(ctx, p, "different", nil), ErrQuotaConflict)
			quotaWant(t, db.SettleQuota(ctx, p, "unknown", map[string]int64{"5h": 0}), ErrQuotaConflict)
			quotaFormalState(t, db, b.Subject, 0, 10, 1)
		})
	}
}

func TestQuotaFormalPostgresKeyLocks(t *testing.T) {
	db := quotaTestDB(t, "postgres")
	ctx := t.Context()
	b, r := quotaFormalFixture(t, db, time.Now().UTC(), "key-lock", false)
	quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
	var err error
	r.KeyID, err = db.InsertAPIKey(ctx, "lock", "synthetic-lock")
	quotaOK(t, err)
	// One admission holds a shared lock. An unrestricted Key can still
	// authorize other requests, but any concurrent edit must wait.
	tx, err := db.conn.BeginTx(ctx, nil)
	quotaOK(t, err)
	defer tx.Rollback()
	quotaOK(t, db.lockBudgetKey(ctx, tx, &r, &admissionAuth{}))
	window, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	p, err := db.ReserveQuota(window, r)
	quotaOK(t, err)
	quotaOK(t, db.BeginQuotaSend(window, p))
	other, err := db.conn.BeginTx(ctx, nil)
	quotaOK(t, err)
	defer other.Rollback()
	var id int64
	err = other.QueryRowContext(ctx, "SELECT id FROM api_keys WHERE id=$1 FOR UPDATE NOWAIT", r.KeyID).Scan(&id)
	var pg interface{ SQLState() string }
	if !errors.As(err, &pg) || pg.SQLState() != "55P03" {
		t.Fatalf("Key modification not fenced: %v", err)
	}
	quotaOK(t, tx.Rollback())
	quotaOK(t, db.AbortQuotaUnsent(ctx, p))
}

func TestQuotaFormalDimensionInsertRollback(t *testing.T) {
	db := quotaTestDB(t, "sqlite")
	ctx := t.Context()
	b, r := quotaFormalFixture(t, db, time.Now().UTC(), "wide-budget", false)
	for i := range 12 {
		w := b.Windows[2]
		w.Dimension = "requests:" + strconv.Itoa(i)
		b.Windows = append(b.Windows, w)
		r.Costs[w.Dimension], r.Generations[w.Dimension] = 1, w.Generation
	}
	quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
	// Suppress the final row of the second multi-row insert without
	// returning a SQL error. Even the first insert must roll back.
	_, err := db.conn.ExecContext(ctx, `CREATE TRIGGER omit_dimension BEFORE INSERT ON quota_reservation_dimension
		WHEN NEW.dimension='rpm' BEGIN SELECT RAISE(IGNORE); END`)
	quotaOK(t, err)
	_, err = db.ReserveQuota(ctx, r)
	quotaWant(t, err, ErrQuotaConflict)
	quotaFormalState(t, db, b.Subject, 0, 0, 0)
	quotaRecoveryCount(t, db, 0, "SELECT COUNT(*) FROM quota_reservation")
	quotaRecoveryCount(t, db, 0, "SELECT COUNT(*) FROM quota_reservation_dimension")
	_, err = db.conn.ExecContext(ctx, "DROP TRIGGER omit_dimension")
	quotaOK(t, err)
	p, err := db.ReserveQuota(ctx, r)
	quotaOK(t, err)
	quotaRecoveryCount(t, db, int64(len(b.Windows)), "SELECT COUNT(*) FROM quota_reservation_dimension")
	quotaOK(t, db.AbortQuotaUnsent(ctx, p))
	quotaFormalState(t, db, b.Subject, 0, 0, 0)
}
