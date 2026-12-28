package database

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/codex2api/cache"
	"github.com/google/uuid"
)

// Smoke the same dispatch and verification code without claiming shared
// deployment support for SQLite. The single writer uses an in-memory witness.
func TestQuotaRecoveryClusterSmoke(t *testing.T) {
	db := quotaTestDB(t, "sqlite")
	witness := cache.NewMemory(8)
	t.Cleanup(func() { witness.Close() })
	runQuotaRecoveryCluster(t, []quotaRecoveryNode{{db, witness}}, 4, 10)
}

// Three independently connected instances within one test process. Use a
// private PostgreSQL URL and Redis endpoint. Explicit opt-in must fail on a
// missing dependency instead of accidentally reporting a skipped load test.
func TestQuotaRecoveryCluster(t *testing.T) {
	if os.Getenv("QUOTA_TEST_CLUSTER") != "1" {
		t.Skip("set QUOTA_TEST_CLUSTER=1 for the 10,000-turn consistency test")
	}
	addr := os.Getenv("CODEX2API_TEST_REDIS_ADDR")
	if addr == "" || os.Getenv("QUOTA_TEST_POSTGRES") == "" {
		t.Fatal("requires isolated QUOTA_TEST_POSTGRES and CODEX2API_TEST_REDIS_ADDR")
	}
	primary := quotaTestDB(t, "postgres")
	nodes := make([]quotaRecoveryNode, 3)
	for i := range nodes {
		db := primary
		if i != 0 {
			db = quotaFormalPeer(t, primary, "postgres")
		}
		db.conn.SetMaxOpenConns(8)
		witness, err := cache.NewRedis(addr, "", 0, 12)
		quotaOK(t, err)
		t.Cleanup(func() { witness.Close() })
		nodes[i] = quotaRecoveryNode{db, witness}
	}
	runQuotaRecoveryCluster(t, nodes, 100, 100)
}

type quotaRecoveryNode struct {
	db      *DB
	witness cache.TokenCache
}

const quotaTestWrites = "quota-recovery-writes"

func (node quotaRecoveryNode) send(ctx context.Context, run string, r QuotaReservation) error {
	p, err := node.db.ReserveQuota(ctx, r)
	if err != nil {
		return fmt.Errorf("reserve: %w", err)
	}
	if err = node.db.BeginQuotaWrite(ctx, p, "http", "responses"); err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	// The simulated receiver records every write independently of the SQL
	// ledger. The cache is never consulted when deciding whether to send.
	if err = node.witness.IncrRuntimeCounters(ctx, quotaTestWrites, run, map[string]float64{p.AttemptID: 1}, time.Hour); err != nil {
		return fmt.Errorf("receiver: %w", err)
	}
	if err = node.db.MarkQuotaWritten(ctx, p); err != nil {
		return fmt.Errorf("written: %w", err)
	}
	return node.db.SettleQuota(ctx, p, "finish:"+p.AttemptID, r.Costs)
}

type quotaRecoveryLoad struct {
	budget   QuotaBudget
	request  QuotaReservation
	attempts []string
}

func runQuotaRecoveryCluster(t *testing.T, nodes []quotaRecoveryNode, lanes, turns int) {
	t.Helper()
	ctx := t.Context()
	run := uuid.NewString()
	db := nodes[0].db
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		quotaOK(t, nodes[0].witness.DeleteRuntime(cleanup, quotaTestWrites, run))
	})
	// Hold the accounting clock fixed to exclude refill, weekly rollover,
	// and machine speed from this consistency gate.
	at := time.Date(2026, 1, 7, 1, 0, 0, 0, time.UTC)
	now := at
	pol := DefaultQuotaPolicy()
	pol.Mode = "enforce"
	for i, node := range nodes {
		node.db.quotaBudgetClock = func() time.Time { return now }
		quotaOK(t, node.db.HeartbeatQuotaInstance(ctx, fmt.Sprintf("writer-%d", i), 0))
	}
	const contenders = 4
	if lanes%contenders != 0 || turns%10 != 0 {
		t.Fatal("uneven test workload")
	}
	logical := int64(turns * contenders)
	physical := logical + logical/10
	loads := make([]quotaRecoveryLoad, lanes/contenders)
	for i := range loads {
		subject := fmt.Sprintf("load-%02d", i)
		loads[i].budget, loads[i].request = quotaRecoverySubject(t, db, at, subject, physical, logical)
		pol.Subjects = append(pol.Subjects, subject)
	}
	policy, err := db.SaveQuotaPolicy(ctx, "quota_paced", pol, len(nodes))
	quotaOK(t, err)
	for i := range loads {
		loads[i].request.ClusterVersion = policy.Version
	}
	for i, node := range nodes {
		quotaOK(t, node.db.HeartbeatQuotaInstance(ctx, fmt.Sprintf("writer-%d", i), policy.Version))
		if node.db.LegacyQuotaAllowed(ctx) {
			t.Fatal("node still dispatches legacy requests")
		}
	}
	start := make(chan struct{})
	done := make(chan error, lanes)
	for lane := range lanes {
		go func() {
			r := loads[lane/contenders].request
			<-start
			for turn := range turns {
				r.Attempt.LogicalID = fmt.Sprintf("turn-%03d-%03d", lane, turn)
				tries := 1
				if (lane+turn)%10 == 0 {
					tries++
				}
				for attempt := range tries {
					r.Attempt.ID = fmt.Sprintf("%s-%d", r.Attempt.LogicalID, attempt)
					node := nodes[(lane+turn+attempt)%len(nodes)]
					if err := node.send(ctx, run, r); err != nil {
						done <- fmt.Errorf("lane %d turn %d try %d: %w", lane, turn, attempt, err)
						return
					}
				}
			}
			done <- nil
		}()
	}
	close(start)
	var first error
	for range lanes {
		if err := <-done; err != nil && first == nil {
			first = err
		}
	}
	quotaOK(t, first)
	total := physical * int64(len(loads))
	for _, node := range nodes {
		writes, err := node.witness.GetRuntimeCounters(ctx, quotaTestWrites, run)
		quotaOK(t, err)
		if int64(len(writes)) != total {
			t.Fatalf("receiver got %d attempts want %d", len(writes), total)
		}
		for id, n := range writes {
			if n != 1 {
				t.Fatalf("receiver saw %v writes for %s", n, id)
			}
		}
		for lane := range lanes {
			for turn := range turns {
				prefix := fmt.Sprintf("turn-%03d-%03d-", lane, turn)
				if writes[prefix+"0"] != 1 || (writes[prefix+"1"] == 1) != ((lane+turn)%10 == 0) {
					t.Fatalf("receiver mismatch for %s", prefix)
				}
				if node.db == db {
					load := &loads[lane/contenders]
					load.attempts = append(load.attempts, prefix+"0")
					if writes[prefix+"1"] == 1 {
						load.attempts = append(load.attempts, prefix+"1")
					}
				}
			}
		}
	}
	quotaRecoveryCount(t, db, total, "SELECT COUNT(*) FROM quota_reservation")
	quotaRecoveryCount(t, db, total, "SELECT COUNT(*) FROM quota_settlement")
	quotaRecoveryCount(t, db, 2*total, "SELECT COUNT(*) FROM quota_reservation_dimension")
	quotaRecoveryCount(t, db, int64(lanes*turns), "SELECT COUNT(*) FROM api_key_model_request_ledger")
	quotaRecoveryCount(t, db, 0, "SELECT COUNT(*) FROM quota_weekly_hold")
	now = at.Add(time.Minute)
	for i, load := range loads {
		peer := nodes[(i+1)%len(nodes)].db
		load.audit(t, peer, logical, physical, now)
	}
	quotaRecoveryCount(t, db, 2*total, "SELECT COUNT(*) FROM quota_reservation_dimension WHERE covered_at>0 AND pending=0")
	t.Logf("instances=%d concurrent=%d subjects=%d logical=%d retries=%d physical=%d settled=%d covered=%d", len(nodes), lanes, len(loads), lanes*turns, total-int64(lanes*turns), total, total, 2*total)
}

func (load quotaRecoveryLoad) audit(t *testing.T, db *DB, logical, physical int64, now time.Time) {
	t.Helper()
	ctx := t.Context()
	b, r := load.budget, load.request
	if int64(len(load.attempts)) != physical {
		t.Fatal("per-subject physical count mismatch")
	}
	quotaRecoveryCount(t, db, logical, "SELECT used_requests FROM api_key_model_request_counters WHERE api_key_id=$1 AND rule_id='weekly'", r.KeyID)
	// The attempt set is checked against the independent receiver a second
	// time by explicit per-subject, per-window coverage below.
	quotaRecoveryCount(t, db, physical, `SELECT COUNT(*) FROM quota_reservation r
        JOIN quota_settlement s ON s.attempt_id=r.attempt_id AND s.event_id='finish:'||r.attempt_id
        JOIN api_key_model_request_ledger l ON l.request_id=r.logical_id AND l.api_key_id=$2 AND l.rule_id='weekly'
        WHERE r.subject=$1 AND r.state='settled' AND r.began_at>0 AND r.written_at>=r.began_at AND r.ended_at>=r.written_at
          AND r.attempt_id IN (r.logical_id||'-0',r.logical_id||'-1') AND s.outcome='settled' AND s.amounts='{"5h":10,"long":10}'`, b.Subject, r.KeyID)
	quotaRecoveryCount(t, db, 2*physical, `SELECT COUNT(*) FROM quota_reservation_dimension d
        JOIN quota_reservation r ON r.attempt_id=d.attempt_id WHERE r.subject=$1 AND d.scope='subject:'||r.subject
        AND d.dimension IN ('5h','long') AND d.reserved=10 AND d.pending=10 AND d.covered_at=0 AND d.generation='first'`, b.Subject)
	before := quotaFormalState(t, db, b.Subject, 0, physical*10, 0)
	for _, w := range before.Windows {
		if w.Remaining() != 0 || w.Balance != 0 {
			t.Fatal("budget not exhausted exactly")
		}
	}
	if _, err := db.ReserveQuota(ctx, r); err != ErrBudgetDenied {
		t.Fatalf("extra quote got %v", err)
	}
	for _, w := range b.Windows {
		w.Last, w.Used = now, w.Used+physical*10
		quotaOK(t, db.ObserveQuotaWindow(ctx, b.Subject, w, load.attempts))
	}
	after := quotaFormalState(t, db, b.Subject, 0, 0, 0)
	for _, w := range after.Windows {
		if w.Used != w.Target || w.Balance != 0 {
			t.Fatal("coverage changed total cost")
		}
	}
}
