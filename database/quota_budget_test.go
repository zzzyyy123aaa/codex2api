package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func quotaFormalFixture(t *testing.T, db *DB, at time.Time, subject string, shared bool) (QuotaBudget, QuotaReservation) {
	t.Helper()
	ctx := t.Context()
	id, err := db.InsertAccountWithCredentials(ctx, "budget check", map[string]any{"account_id": subject, "access_token": "synthetic-test"}, "")
	quotaOK(t, err)
	r := QuotaRef{AccountID: id, CredentialGeneration: 1, Source: "legacy", Platform: "codex", Product: "subscription", Identity: admissionDigest("legacy", subject), Workspace: admissionDigest("workspace", subject)}
	k := admissionDigest(r.Source, r.Platform, strconv.FormatInt(id, 10))
	quotaOK(t, db.BindQuotaSubject(ctx, QuotaBinding{SourceKey: k, Source: r.Source, Identity: r.Identity, Workspace: r.Workspace, Subject: subject, Scope: "subscription", Basis: "admin", ValidFrom: at.Add(-time.Hour), Windows: []string{"5h", "long"}}, 0))
	b := QuotaBudget{Subject: subject, Limits: BudgetLimits{Safe: 8, MixRate: 1600, Service: 20 * time.Second}}
	if shared {
		b.Shared = map[string]string{"rpm": "project-a"}
	}
	a := QuotaReservation{Attempt: QuotaAttempt{ID: uuid.NewString(), Subject: subject, LogicalID: uuid.NewString(), Ref: r, Model: "gpt-test", BindingVersion: 1, StartedAt: at}, SourceKey: k, PolicyVersion: 1, Costs: map[string]int64{}, Generations: map[string]string{}}
	for _, d := range []string{"5h", "long", "rpm"} {
		w := BudgetWindow{Dimension: d, Generation: "first", Target: 500, Used: 10, Standard: 50, Last: at, Reset: at.Add(5 * time.Hour), FreshUntil: at.Add(4 * time.Hour)}
		a.Costs[d] = 10
		if d == "rpm" {
			w.HardOnly = true
			w.Target = 11
			a.Costs[d] = 1
		}
		if d == "long" {
			w.Reset = at.Add(7 * 24 * time.Hour)
		}
		b.Windows = append(b.Windows, w)
		a.Generations[d] = w.Generation
	}
	return b, a
}

func quotaFormalState(t *testing.T, db *DB, subject string, active int, pp, rpm int64) QuotaBudget {
	t.Helper()
	b, err := db.QuotaBudget(t.Context(), subject)
	quotaOK(t, err)
	if b.Limits.Active != active {
		t.Fatalf("active=%d want %d", b.Limits.Active, active)
	}
	for _, w := range b.Windows {
		want := pp
		if w.Dimension == "rpm" {
			want = rpm
		}
		if w.Pending != want {
			t.Fatalf("%s pending=%d want=%d", w.Dimension, w.Pending, want)
		}
	}
	return b
}

func quotaFormalPeer(t *testing.T, db *DB, driver string) *DB {
	t.Helper()
	var dsn, schema string
	if driver == "postgres" {
		quotaOK(t, db.conn.QueryRowContext(t.Context(), "SELECT current_schema()").Scan(&schema))
		u, err := url.Parse(os.Getenv("QUOTA_TEST_POSTGRES"))
		quotaOK(t, err)
		query := u.Query()
		query.Set("search_path", schema)
		u.RawQuery = query.Encode()
		dsn = u.String()
	} else {
		quotaOK(t, db.conn.QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&dsn))
	}
	peer, err := New(driver, dsn)
	quotaOK(t, err)
	peer.conn.SetMaxOpenConns(4)
	t.Cleanup(func() { peer.Close() })
	checkQuotaTestSchema(t, peer, schema)
	return peer
}

func quotaFormalWinner(t *testing.T, db, peer *DB, r QuotaReservation) QuotaPermit {
	t.Helper()
	ctx := t.Context()
	type claim struct {
		permit QuotaPermit
		err    error
	}
	ready := make(chan struct{})
	claims := make(chan claim, 100)
	for _, handle := range []*DB{db, peer} {
		for range 50 {
			go func() {
				req := r
				req.Attempt.ID = uuid.NewString()
				req.Attempt.LogicalID = uuid.NewString()
				<-ready
				p, err := handle.ReserveQuota(ctx, req)
				claims <- claim{p, err}
			}()
		}
	}
	close(ready)
	var wins int
	var winner QuotaPermit
	var firstErr error
	for range 100 {
		c := <-claims
		if c.err == nil {
			wins++
			winner = c.permit
		} else if !errors.Is(c.err, ErrBudgetDenied) && firstErr == nil {
			firstErr = c.err
		}
	}
	quotaOK(t, firstErr)
	if wins != 1 {
		t.Fatalf("got %d winners", wins)
	}
	return winner
}

func TestQuotaWalletScaleFence(t *testing.T) {
	db := quotaTestDB(t, "sqlite")
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Minute)
	w := BudgetWindow{Dimension: "wallet:batch", HardOnly: true, Generation: "first", Target: 100, Standard: 1, Last: at, FreshUntil: at.Add(time.Hour), Reset: at.Add(time.Hour)}
	b := QuotaBudget{Subject: "first", Limits: BudgetLimits{Safe: 1}, Windows: []BudgetWindow{w}, Shared: map[string]string{w.Dimension: "shared-wallet"}}
	if err := db.ConfigureQuotaBudget(ctx, b, 0); !errors.Is(err, ErrQuotaInvalid) {
		t.Fatalf("missing unit admitted: %v", err)
	}
	b.Windows[0].WalletScale = 100
	quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
	b.Windows[0].WalletScale = 1000
	if err := db.ConfigureQuotaBudget(ctx, b, 1); !errors.Is(err, ErrQuotaConflict) {
		t.Fatalf("wallet scale changed: %v", err)
	}
	if err := db.ObserveQuotaWindow(ctx, b.Subject, b.Windows[0], nil); !errors.Is(err, ErrQuotaConflict) {
		t.Fatalf("wallet observation reinterpreted units: %v", err)
	}
	b.Subject = "second"
	if err := db.ConfigureQuotaBudget(ctx, b, 0); !errors.Is(err, ErrQuotaConflict) {
		t.Fatalf("shared wallet accepted a different unit: %v", err)
	}
	b.Windows[0].WalletScale = 100
	quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
}

// Two independent database/sql pools. SQLite is tested for compatibility
// within one process only. PostgreSQL is the shared deployment authority.
func TestQuotaFormalLastUnit(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := time.Now().UTC().Add(-time.Second)
			b, r := quotaFormalFixture(t, db, now, "pool", false)
			// Exactly one request remains in *each* of short, long and RPM.
			b.Windows[0].Target, b.Windows[1].Target = 20, 20
			db.quotaBudgetClock = func() time.Time { return now }
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			quotaOK(t, db.migrateQuotaBudget(ctx))
			peer := quotaFormalPeer(t, db, driver)
			peer.quotaBudgetClock = db.quotaBudgetClock
			for round := range 100 {
				if !t.Run(fmt.Sprintf("round-%02d", round), func(t *testing.T) {
					winner := quotaFormalWinner(t, db, peer, r)
					quotaFormalState(t, peer, b.Subject, 1, 10, 1)
					quotaOK(t, peer.BeginQuotaSend(ctx, winner))
					quotaOK(t, db.AbortQuotaUnsent(ctx, winner))
					v := quotaFormalState(t, peer, b.Subject, 0, 0, 0)
					if v.Windows[0].Balance != 10 || v.Windows[1].Balance != 10 {
						t.Fatalf("round %d partial debit: %+v", round, v.Windows)
					}
				}) {
					return
				}
			}
		})
	}
}

func TestQuotaFormalLifecycle(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := time.Now().UTC()
			db.quotaBudgetClock = func() time.Time { return now }
			b, r := quotaFormalFixture(t, db, now, "cycles", false)
			b.Windows[1].Target = 5000 // both windows can repay the 25-unit debt within two hours
			b.Windows[2].Target = 100
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			p, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			for range 10 {
				_, err := db.ReserveQuota(ctx, r)
				quotaWant(t, err, ErrQuotaConflict)
			}
			var wg sync.WaitGroup
			results := make(chan error, 10)
			for range 10 {
				wg.Go(func() { results <- db.BeginQuotaWrite(ctx, p, "http", "responses") })
			}
			wg.Wait()
			close(results)
			var wins int
			for err := range results {
				if err == nil {
					wins++
				} else {
					quotaWant(t, err, ErrQuotaConflict)
				}
			}
			if wins != 1 {
				t.Fatalf("%d successful BeginSend", wins)
			}
			quotaOK(t, db.MarkQuotaWritten(ctx, p))
			quotaWant(t, db.AbortQuotaUnsent(ctx, p), ErrQuotaConflict)
			got, state, err := db.QuotaReservationByID(ctx, p.AttemptID)
			quotaOK(t, err)
			if state != "sending" || got.Attempt.Transport != "http" || got.Attempt.Protocol != "responses" {
				t.Fatalf("state=%s transport=%s", state, got.Attempt.Transport)
			}
			for range 10 {
				quotaOK(t, db.SettleQuota(ctx, p, "result", map[string]int64{"5h": 75, "long": 75}))
				quotaWant(t, db.AbortQuotaUnsent(ctx, p), ErrQuotaConflict)
			}
			quotaWant(t, db.SettleQuota(ctx, p, "result", map[string]int64{"5h": 0}), ErrQuotaConflict)
			rep := quotaFormalState(t, db, b.Subject, 0, 75, 1)
			if rep.Windows[0].Balance != -25 {
				t.Fatalf("missing debt: %+v", rep.Windows[0])
			}
			r.Attempt.ID = uuid.NewString()
			_, err = db.ReserveQuota(ctx, r)
			quotaWant(t, err, ErrBudgetDenied)
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 1))
			if quotaFormalState(t, db, b.Subject, 0, 75, 1).Windows[0].Balance != -25 {
				t.Fatal("policy refilled debt")
			}
			r.PolicyVersion = 2
			now = now.Add(2 * time.Hour)
			for _, w := range b.Windows[:2] {
				w.Last = now
				w.Used = 85
				quotaOK(t, db.ObserveQuotaWindow(ctx, b.Subject, w, []string{p.AttemptID, p.AttemptID}))
			}
			quotaFormalState(t, db, b.Subject, 0, 0, 1)
			p, err = db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			now = now.Add(QuotaPermitLifetime)
			quotaWant(t, db.BeginQuotaSend(ctx, p), ErrPermitExpired)
			quotaOK(t, db.RecoverQuota(ctx, 10))
			for range 10 {
				quotaOK(t, db.AbortQuotaUnsent(ctx, p))
			}
			quotaFormalState(t, db, b.Subject, 0, 0, 1)
			r.Attempt.ID = uuid.NewString()
			p, err = db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			quotaOK(t, db.BeginQuotaSend(ctx, p))
			now = now.Add(QuotaActiveLifetime - time.Second)
			quotaOK(t, db.RenewQuota(ctx, p))
			now = now.Add(2 * time.Second)
			quotaOK(t, db.RecoverQuota(ctx, 10))
			quotaOK(t, db.RenewQuota(ctx, p))
			now = now.Add(QuotaActiveLifetime)
			quotaWant(t, db.RenewQuota(ctx, p), ErrPermitExpired)
			quotaOK(t, db.RecoverQuota(ctx, 10))
			_, state, err = db.QuotaReservationByID(ctx, p.AttemptID)
			quotaOK(t, err)
			if state != "isolated" {
				t.Fatalf("lease loss became %s", state)
			}
			quotaWant(t, db.AbortQuotaUnsent(ctx, p), ErrQuotaConflict)
			quotaFormalState(t, db, b.Subject, 1, 10, 2)
			quotaOK(t, db.ReconcileQuota(ctx, p.AttemptID, "unknown", nil))
			quotaFormalState(t, db, b.Subject, 0, 10, 2)
			quotaOK(t, db.ReconcileQuota(ctx, p.AttemptID, "billed", map[string]int64{"5h": 4, "long": 4}))
			quotaFormalState(t, db, b.Subject, 0, 4, 2)
		})
	}
}

func TestQuotaFormalWeekly(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := time.Now().UTC()
			b, r := quotaFormalFixture(t, db, now, "weekly", false)
			b.Windows[2].Target = 60
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			rules := []APIKeyModelRequestLimit{{ID: "shared", Model: "gpt-*", MaxRequests: 1}}
			key, err := db.InsertAPIKeyWithOptions(ctx, APIKeyInput{Name: "test", Key: "synthetic-" + uuid.NewString(), Limits: APIKeyLimits{ModelRequestLimits: rules}})
			quotaOK(t, err)
			r.KeyID = key
			peer := quotaFormalPeer(t, db, driver)
			const contenders = 2
			claim := func(same bool) []QuotaPermit {
				t.Helper()
				var permits [contenders]QuotaPermit
				var errs [contenders]error
				start := make(chan struct{})
				var wg sync.WaitGroup
				for i, handle := range []*DB{db, peer} {
					wg.Go(func() {
						req := r
						req.Attempt.ID = uuid.NewString()
						if !same {
							req.Attempt.LogicalID = uuid.NewString()
						}
						<-start
						permits[i], errs[i] = handle.ReserveQuota(ctx, req)
					})
				}
				close(start)
				wg.Wait()
				var won []QuotaPermit
				for i, err := range errs {
					var full *APIKeyModelRequestExhaustion
					if err == nil {
						won = append(won, permits[i])
					} else if !errors.As(err, &full) {
						t.Fatal(err)
					}
				}
				return won
			}
			different := claim(false)
			if len(different) != 1 {
				t.Fatalf("distinct weekly winners: %d", len(different))
			}
			quotaOK(t, db.AbortQuotaUnsent(ctx, different[0]))
			shared := claim(true)
			if len(shared) != 2 {
				t.Fatalf("same logical request got %d holds", len(shared))
			}
			a, c := shared[0], shared[1]
			quotaOK(t, db.AbortQuotaUnsent(ctx, a))
			r.Attempt.ID, r.Attempt.LogicalID = uuid.NewString(), uuid.NewString()
			_, err = db.ReserveQuota(ctx, r)
			var exhausted *APIKeyModelRequestExhaustion
			if !errors.As(err, &exhausted) {
				t.Fatalf("other logical request: %v", err)
			}
			quotaFormalState(t, db, b.Subject, 1, 10, 1)
			quotaOK(t, db.AbortQuotaUnsent(ctx, c))
			quotaFormalState(t, db, b.Subject, 0, 0, 0)
			for i := range 3 {
				r.Attempt.ID = uuid.NewString()
				p, err := db.ReserveQuota(ctx, r)
				quotaOK(t, err)
				quotaOK(t, db.BeginQuotaSend(ctx, p))
				quotaOK(t, db.SettleQuota(ctx, p, fmt.Sprint("charge", i), nil))
			}
			usage, err := db.GetAPIKeyModelRequestUsage(ctx, key, rules, now)
			quotaOK(t, err)
			if len(usage) != 1 || usage[0].Used != 1 {
				t.Fatalf("weekly counts: %+v", usage)
			}
			r.Attempt.ID, r.Attempt.LogicalID = uuid.NewString(), uuid.NewString()
			_, err = db.ReserveQuota(ctx, r)
			if !errors.As(err, &exhausted) {
				t.Fatalf("committed weekly charge bypass: %v", err)
			}
		})
	}
}

func TestQuotaFormalIsolation(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			db := quotaTestDB(t, driver)
			ctx := t.Context()
			now := time.Now().UTC()
			db.quotaBudgetClock = func() time.Time { return now }
			b, r := quotaFormalFixture(t, db, now, "isolation", false)
			quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
			p, err := db.ReserveQuota(ctx, r)
			quotaOK(t, err)
			quotaOK(t, db.BeginQuotaSend(ctx, p))
			quotaOK(t, db.SettleQuota(ctx, p, "missing", nil))
			quotaOK(t, db.StartQuotaAttempt(ctx, r.Attempt, []QuotaPending{{Window: "5h", Generation: 1, EstimatedPP: 1}, {Window: "long", Generation: 1, EstimatedPP: 2}}))
			now = now.Add(time.Second)
			quotaOK(t, db.withWriteTx(ctx, func(tx *sql.Tx) error {
				return coverQuotaAttempts(ctx, tx, QuotaWindow{Window: "5h", Subject: b.Subject, Version: 2, Generation: 1, ObservedAt: now}, []string{p.AttemptID})
			}))
			quotaFormalState(t, db, b.Subject, 0, 10, 1)
			w := b.Windows[1]
			w.Last = now
			w.Used += 10
			quotaOK(t, db.ObserveQuotaWindow(ctx, b.Subject, w, []string{p.AttemptID}))
			rows, err := db.QuotaPendingFor(ctx, b.Subject, "long")
			quotaOK(t, err)
			if len(rows) != 1 || rows[0].PendingPP != 2 {
				t.Fatalf("shadow modified: %+v", rows)
			}
			short := b.Windows[0]
			now = short.Reset
			short.Last = now
			short.Generation = "second"
			short.Reset = now.Add(5 * time.Hour)
			short.FreshUntil = now.Add(time.Hour)
			short.Used = 0
			quotaOK(t, db.ObserveQuotaWindow(ctx, b.Subject, short, nil))
			v, err := db.QuotaBudget(ctx, b.Subject)
			quotaOK(t, err)
			if v.Windows[0].Pending != 10 || v.Windows[0].Balance != 50 || v.Windows[1].Pending != 0 {
				t.Fatalf("rotation risk: %+v", v.Windows)
			}
			// A late positive no-charge adjustment can clear carried risk
			// but may not refill the new generation's bucket.
			quotaOK(t, db.SettleQuota(ctx, p, "bill", map[string]int64{"5h": 0}))
			v = quotaFormalState(t, db, b.Subject, 0, 0, 1)
			if v.Windows[0].Balance != 50 {
				t.Fatal("cross-generation refund")
			}
		})
	}
}

func TestQuotaFormalSharedAndFaults(t *testing.T) {
	db := quotaTestDB(t, "sqlite")
	ctx := t.Context()
	now := time.Now().UTC()
	b, r := quotaFormalFixture(t, db, now, "shared-a", true)
	other, r2 := quotaFormalFixture(t, db, now, "shared-b", true)
	quotaOK(t, db.ConfigureQuotaBudget(ctx, b, 0))
	quotaOK(t, db.ConfigureQuotaBudget(ctx, other, 0))
	first, err := db.ReserveQuota(ctx, r)
	quotaOK(t, err)
	_, err = db.ReserveQuota(ctx, r2)
	quotaWant(t, err, ErrBudgetDenied)
	quotaFormalState(t, db, other.Subject, 0, 0, 1)
	_, err = db.conn.ExecContext(ctx, "UPDATE accounts SET credential_generation=credential_generation+1 WHERE id=$1", r.Attempt.Ref.AccountID)
	quotaOK(t, err)
	quotaWant(t, db.BeginQuotaSend(ctx, first), ErrQuotaConflict)
	quotaOK(t, db.AbortQuotaUnsent(ctx, first))
	_, err = db.conn.ExecContext(ctx, `CREATE TRIGGER quota_injected_fault BEFORE UPDATE ON quota_window_state WHEN OLD.dimension='long' BEGIN SELECT RAISE(ABORT,'injected'); END`)
	quotaOK(t, err)
	if _, err = db.ReserveQuota(ctx, r2); err == nil {
		t.Fatal("injected failure ignored")
	}
	quotaFormalState(t, db, other.Subject, 0, 0, 0)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = db.ReserveQuota(cancelled, r2); err == nil {
		t.Fatal("cancelled reservation")
	}
	quotaFormalState(t, db, other.Subject, 0, 0, 0)
}
