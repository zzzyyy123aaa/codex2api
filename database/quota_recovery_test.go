package database

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The schema belongs to the parent. Each session owns and fully closes its
// DBs before the next session re-runs production startup and migrations.
func quotaRestartStore(t *testing.T, driver string) func(*testing.T) *DB {
	t.Helper()
	dsn, schema := filepath.Join(t.TempDir(), "restart.db"), ""
	if driver == "postgres" {
		raw := os.Getenv("QUOTA_TEST_POSTGRES")
		if raw == "" {
			t.Skip("requires isolated QUOTA_TEST_POSTGRES")
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
			t.Fatal("expected isolated PostgreSQL URL")
		}
		schema = "restart_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		owner, err := sql.Open("pgx", raw)
		quotaOK(t, err)
		t.Cleanup(func() { owner.Close() })
		_, err = owner.ExecContext(t.Context(), "CREATE SCHEMA "+quotePostgresIdent(schema))
		quotaOK(t, err)
		t.Cleanup(func() {
			_, err := owner.Exec("DROP SCHEMA " + quotePostgresIdent(schema) + " CASCADE")
			quotaOK(t, err)
		})
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		dsn = u.String()
	}
	return func(t *testing.T) *DB {
		t.Helper()
		db, err := New(driver, dsn)
		quotaOK(t, err)
		db.conn.SetMaxOpenConns(4)
		t.Cleanup(func() { quotaOK(t, db.Close()) })
		checkQuotaTestSchema(t, db, schema)
		return db
	}
}

// Exactly two windows with a finite number of equal quotes and no headroom.
// A retry needs a new pair of quotes, but keeps the original logical ID.
func quotaRecoverySubject(t *testing.T, db *DB, at time.Time, subject string, quotes, logical int64) (QuotaBudget, QuotaReservation) {
	t.Helper()
	b, r := quotaFormalFixture(t, db, at, subject, false)
	b.Windows = b.Windows[:2]
	delete(r.Generations, "rpm")
	delete(r.Costs, "rpm")
	for i := range b.Windows {
		w := &b.Windows[i]
		w.Standard = quotes * r.Costs[w.Dimension]
		w.Target = w.Used + w.Standard
	}
	quotaOK(t, db.ConfigureQuotaBudget(t.Context(), b, 0))
	key, err := db.InsertAPIKeyWithOptions(t.Context(), APIKeyInput{Name: "recovery", Key: "synthetic-" + uuid.NewString(), Limits: APIKeyLimits{ModelRequestLimits: []APIKeyModelRequestLimit{{ID: "weekly", Model: "gpt-*", MaxRequests: logical}}}})
	quotaOK(t, err)
	r.KeyID = key
	return b, r
}

func quotaRecoveryCount(t *testing.T, db *DB, want int64, query string, args ...any) {
	t.Helper()
	var got int64
	quotaOK(t, db.conn.QueryRowContext(t.Context(), query, args...).Scan(&got))
	if got != want {
		t.Fatalf("got %d want %d for %s", got, want, query)
	}
}

func quotaCompete(a, b *DB, f func(*DB) error) (error, error) {
	start := make(chan struct{})
	result := make(chan error, 2)
	for _, db := range []*DB{a, b} {
		go func() { <-start; result <- f(db) }()
	}
	close(start)
	return <-result, <-result
}

// A simulated process exit drops caller state at committed SQL boundaries.
// This tests re-opening durable stores, not OS power loss or WAL corruption.
func TestQuotaCrashRecovery(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			open := quotaRestartStore(t, driver)
			const rounds = 20
			at := time.Date(2026, 1, 7, 1, 0, 0, 0, time.UTC)
			var lost quotaLostSession
			for round := 0; round <= rounds; round++ {
				if !t.Run(fmt.Sprintf("session-%02d", round), func(t *testing.T) {
					db, peer := open(t), open(t)
					now := at
					db.quotaBudgetClock = func() time.Time { return now }
					peer.quotaBudgetClock = db.quotaBudgetClock
					if round > 0 {
						lost.recover(t, db, peer, round, &now)
						at = now.Add(time.Hour)
						now = at
					}
					if round < rounds {
						lost = interruptQuotaSession(t, db, peer, round, at)
					}
				}) {
					return
				}
			}
			// Verify the old scheduling mode after a final cold start.
			db := open(t)
			settings, err := db.GetSystemSettings(t.Context())
			quotaOK(t, err)
			if settings.SchedulerMode != "round_robin" || settings.QuotaPolicy == nil || settings.QuotaPolicy.Mode != "off" || settings.QuotaPolicy.Version != rounds*2 || !db.LegacyQuotaAllowed(t.Context()) {
				t.Fatal("rollback did not survive migration")
			}
			quotaRecoveryCount(t, db, 0, "SELECT COUNT(*) FROM quota_subject_state WHERE active<>0")
			quotaRecoveryCount(t, db, 0, "SELECT COUNT(*) FROM quota_weekly_hold")
			quotaRecoveryCount(t, db, 3*rounds, "SELECT COUNT(*) FROM quota_reservation WHERE state='settled'")
			quotaRecoveryCount(t, db, rounds, "SELECT COUNT(*) FROM quota_reservation WHERE state='aborted'")
			quotaRecoveryCount(t, db, 6*rounds, "SELECT COUNT(*) FROM quota_reservation_dimension WHERE pending=0 AND covered_at>0")
			quotaRecoveryCount(t, db, 3*rounds, "SELECT COUNT(*) FROM api_key_model_request_ledger")
		})
	}
}

type quotaLostSession struct {
	old                                 *DB
	budget                              QuotaBudget
	request                             QuotaReservation
	reserved, begun, written, committed QuotaPermit
}

func interruptQuotaSession(t *testing.T, db, peer *DB, round int, at time.Time) quotaLostSession {
	t.Helper()
	ctx := t.Context()
	b, r := quotaRecoverySubject(t, db, at, fmt.Sprintf("restart-%d", round), 5, 5)
	policy := DefaultQuotaPolicy()
	policy.Version = int64(2 * round)
	policy.Mode, policy.Subjects = "enforce", []string{b.Subject}
	quotaOK(t, db.HeartbeatQuotaInstance(ctx, "writer", policy.Version))
	p, err := db.SaveQuotaPolicy(ctx, "quota_paced", policy, 1)
	quotaOK(t, err)
	r.ClusterVersion = p.Version
	reserve := func() QuotaPermit {
		req := r
		req.Attempt.ID, req.Attempt.LogicalID = uuid.NewString(), uuid.NewString()
		permit, err := db.ReserveQuota(ctx, req)
		quotaOK(t, err)
		return permit
	}
	lost := quotaLostSession{db, b, r, reserve(), reserve(), reserve(), reserve()}
	quotaOK(t, peer.BeginQuotaWrite(ctx, lost.begun, "http", "responses"))
	// Race two dispatchers for one capability. One winner permits one write.
	a, c := quotaCompete(db, peer, func(d *DB) error { return d.BeginQuotaWrite(ctx, lost.written, "http", "responses") })
	if a == nil {
		a, c = c, a
	}
	quotaOK(t, c)
	quotaWant(t, a, ErrQuotaConflict)
	quotaOK(t, db.MarkQuotaWritten(ctx, lost.written))
	quotaOK(t, db.BeginQuotaWrite(ctx, lost.committed, "http", "responses"))
	quotaOK(t, db.MarkQuotaWritten(ctx, lost.committed))
	quotaOK(t, db.SettleQuota(ctx, lost.committed, "finish:"+lost.committed.AttemptID, r.Costs))
	quotaFormalState(t, peer, b.Subject, 3, 40, 0)
	return lost
}

func (s quotaLostSession) recover(t *testing.T, db, peer *DB, round int, now *time.Time) {
	t.Helper()
	ctx := t.Context()
	at := *now
	subject := s.budget.Subject
	if p, err := s.old.ReserveQuota(ctx, s.request); err == nil || p.Lease != "" {
		t.Fatal("closed database issued credit")
	}
	settings, err := db.GetSystemSettings(ctx)
	quotaOK(t, err)
	if settings.SchedulerMode != "quota_paced" || settings.QuotaPolicy == nil || settings.QuotaPolicy.Version != s.request.ClusterVersion || db.LegacyQuotaAllowed(ctx) {
		t.Fatal("enforced revision lost on restart")
	}
	quotaFormalState(t, db, subject, 3, 40, 0)
	quotaRecoveryCount(t, db, 1, "SELECT COUNT(*) FROM quota_weekly_hold")
	quotaRecoveryCount(t, db, 3, "SELECT used_requests FROM api_key_model_request_counters WHERE api_key_id=$1", s.request.KeyID)
	// The original settlement committed but its acknowledgement was lost.
	quotaOK(t, peer.SettleQuota(ctx, s.committed, "finish:"+s.committed.AttemptID, s.request.Costs))
	quotaWant(t, db.SettleQuota(ctx, s.committed, "different:"+s.committed.AttemptID, s.request.Costs), ErrQuotaConflict)
	quotaWant(t, db.BeginQuotaSend(ctx, s.committed), ErrQuotaConflict)
	quotaWant(t, peer.AbortQuotaUnsent(ctx, s.written), ErrQuotaConflict)
	quotaWant(t, db.ReconcileQuota(ctx, s.begun.AttemptID, "too-early", nil), ErrQuotaConflict)
	*now = at.Add(QuotaActiveLifetime)
	quotaWant(t, db.BeginQuotaSend(ctx, s.reserved), ErrPermitExpired)
	quotaWant(t, peer.RenewQuota(ctx, s.written), ErrPermitExpired)
	a, b := quotaCompete(db, peer, func(d *DB) error { return d.RecoverQuota(ctx, 100) })
	quotaOK(t, a)
	quotaOK(t, b)
	quotaFormalState(t, peer, subject, 2, 30, 0)
	for p, want := range map[QuotaPermit]string{s.reserved: quotaAborted, s.begun: quotaIsolated, s.written: quotaIsolated, s.committed: quotaSettled} {
		_, state, err := db.QuotaReservationByID(ctx, p.AttemptID)
		quotaOK(t, err)
		if state != want {
			t.Fatalf("state=%s want=%s", state, want)
		}
		quotaWant(t, peer.BeginQuotaSend(ctx, p), ErrQuotaConflict)
	}
	// Roll back while two physical outcomes remain uncertain. Settlements
	// must continue even though this revision can no longer mint credit.
	off := DefaultQuotaPolicy()
	off.Version = s.request.ClusterVersion
	_, err = db.SaveQuotaPolicy(ctx, "round_robin", off, 1)
	quotaOK(t, err)
	_, err = peer.ReserveQuota(ctx, s.request)
	quotaWant(t, err, ErrQuotaConflict)
	for _, p := range []QuotaPermit{s.begun, s.written} {
		quotaOK(t, peer.ReconcileQuota(ctx, p.AttemptID, "unknown:"+p.AttemptID, nil))
	}
	quotaFormalState(t, db, subject, 0, 30, 0)
	*now = at.Add(5 * time.Hour)
	short, long := s.budget.Windows[0], s.budget.Windows[1]
	next := short
	next.Generation, next.Last, next.Reset, next.FreshUntil, next.Used = "second", *now, now.Add(5*time.Hour), now.Add(time.Hour), 0
	quotaOK(t, db.ObserveQuotaWindow(ctx, subject, next, nil))
	before := quotaFormalState(t, peer, subject, 0, 30, 0)
	bill := map[string]int64{"5h": 8, "long": 8}
	ids := []string{s.begun.AttemptID, s.written.AttemptID, s.committed.AttemptID}
	rng := rand.New(rand.NewPCG(61, uint64(round)))
	rng.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
	for _, id := range ids {
		amount := s.request.Costs
		if id == s.written.AttemptID {
			amount = bill
		}
		quotaOK(t, peer.ReconcileQuota(ctx, id, "finish:"+id, amount))
	}
	after := quotaFormalState(t, db, subject, 0, 28, 0)
	if after.Windows[0].Generation != "second" || after.Windows[0].Balance != before.Windows[0].Balance {
		t.Fatal("old refund credited the new generation")
	}
	short.Last, long.Last = at.Add(time.Minute), at.Add(time.Minute)
	short.Used += 28
	long.Used += 28
	quotaOK(t, peer.ObserveQuotaWindow(ctx, subject, short, ids))
	quotaOK(t, db.ObserveQuotaWindow(ctx, subject, short, ids))
	partial, err := db.QuotaBudget(ctx, subject)
	quotaOK(t, err)
	if partial.Windows[0].Pending != 0 || partial.Windows[1].Pending != 28 {
		t.Fatal("old short-window evidence leaked across dimensions")
	}
	quotaOK(t, db.ObserveQuotaWindow(ctx, subject, long, ids))
	quotaOK(t, peer.RecoverQuota(ctx, 100))
	final := quotaFormalState(t, db, subject, 0, 0, 0)
	if final.Windows[0].Balance != before.Windows[0].Balance || final.Windows[1].Used != long.Used {
		t.Fatal("late evidence minted credit or changed the bill")
	}
	quotaRecoveryCount(t, db, 0, "SELECT COUNT(*) FROM quota_weekly_hold")
	quotaRecoveryCount(t, db, 3, "SELECT used_requests FROM api_key_model_request_counters WHERE api_key_id=$1", s.request.KeyID)
}
