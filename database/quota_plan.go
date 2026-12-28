package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"
)

var (
	ErrQuotaPlanBusy    = errors.New("quota planner already holds a lease")
	ErrQuotaPlanStale   = errors.New("stale quota plan or publisher")
	ErrQuotaPlanInvalid = errors.New("invalid quota plan")
)

// Live plans are advisory. A missed ten-minute refresh may use the previous
// plan for at most one more interval, even if its forecast covers a full week.
const QuotaPlanMaxAge = 20 * time.Minute

type QuotaPlanLease struct {
	Pool, Owner         string
	Term, PolicyVersion int64
	Until               time.Time
}

type QuotaPlan struct {
	Pool                           string
	Version, Term, PolicyVersion   int64
	InputAt, StartsAt, ExpiresAt   time.Time
	K, NominalMisses, StressMisses int
	Payload                        []byte
	Segments                       []QuotaPlanSegment
}

type QuotaPlanSegment struct {
	Start, End           time.Time
	Demand, Sent, Misses int
	Reason, Dimension    string
	Payload              []byte
}

// Issued includes requests that later failed selection. Only actual choices
// are in the denominator. A skipped sequence never implies a weighted choice.
type QuotaPlanChoiceStats struct {
	Issued, Recorded, Early int64
}

func (s QuotaPlanChoiceStats) EarlyRatio() (float64, bool) {
	if s.Recorded == 0 {
		return 0, false
	}
	return float64(s.Early) / float64(s.Recorded), true
}

func (db *DB) migrateQuotaPlans(ctx context.Context) error {
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, ddl := range []string{
			`CREATE TABLE IF NOT EXISTS quota_plan_lease (
			  pool TEXT PRIMARY KEY, owner TEXT NOT NULL DEFAULT '', term BIGINT NOT NULL DEFAULT 0,
			  policy_version BIGINT NOT NULL DEFAULT 0, lease_until BIGINT NOT NULL DEFAULT 0,
			  published_version BIGINT NOT NULL DEFAULT 0, published_term BIGINT NOT NULL DEFAULT 0,
			  input_at BIGINT NOT NULL DEFAULT 0)`,
			`CREATE TABLE IF NOT EXISTS quota_plan (
			  pool TEXT NOT NULL, version BIGINT NOT NULL, term BIGINT NOT NULL, policy_version BIGINT NOT NULL,
			  input_at BIGINT NOT NULL, starts_at BIGINT NOT NULL, expires_at BIGINT NOT NULL,
			  k INTEGER NOT NULL, nominal_misses BIGINT NOT NULL, stress_misses BIGINT NOT NULL,
			  payload BYTEA, segment_count BIGINT NOT NULL, issued BIGINT NOT NULL DEFAULT 0,
			  PRIMARY KEY(pool,version))`,
			`CREATE INDEX IF NOT EXISTS quota_plan_expiry ON quota_plan(pool,expires_at)`,
			`CREATE TABLE IF NOT EXISTS quota_plan_segment (
			  pool TEXT NOT NULL, version BIGINT NOT NULL, ordinal BIGINT NOT NULL,
			  starts_at BIGINT NOT NULL, ends_at BIGINT NOT NULL, demand BIGINT NOT NULL,
			  sent BIGINT NOT NULL, misses BIGINT NOT NULL, reason TEXT NOT NULL, dimension TEXT NOT NULL,
			  payload BYTEA, PRIMARY KEY(pool,version,ordinal),
			  FOREIGN KEY(pool,version) REFERENCES quota_plan(pool,version) ON DELETE CASCADE)`,
			`CREATE TABLE IF NOT EXISTS quota_plan_choice (
			  pool TEXT NOT NULL, version BIGINT NOT NULL, seq BIGINT NOT NULL, early BOOLEAN NOT NULL,
			  PRIMARY KEY(pool,version,seq),
			  FOREIGN KEY(pool,version) REFERENCES quota_plan(pool,version) ON DELETE CASCADE)`,
		} {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return err
			}
		}
		return nil
	})
}

// QuotaPlanTime uses the same clock as admission, including its isolated
// test clock. PostgreSQL timestamps come from the server, not a planner node.
func (db *DB) QuotaPlanTime(ctx context.Context) (time.Time, error) {
	tx, err := db.quotaPlanSnapshot(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	return db.budgetTime(ctx, tx)
}

func (db *DB) quotaPlanSnapshot(ctx context.Context) (*sql.Tx, error) {
	if db == nil || db.conn == nil {
		return nil, sql.ErrConnDone
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if !db.isSQLite() {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return db.conn.BeginTx(ctx, opts)
}

// AcquireQuotaPlanLease advances the fencing term even on renewal by the
// same owner. A policy change immediately fences out all older publishers.
func (db *DB) AcquireQuotaPlanLease(ctx context.Context, pool, owner string, policyVersion int64, ttl time.Duration) (QuotaPlanLease, error) {
	return db.AcquireConfiguredQuotaPlanLease(ctx, pool, owner, policyVersion, ttl, false)
}

// The pre-policy planner and the first managed revision both use version 1.
// Lock the cluster row before the lease (the same order as SaveQuotaPolicy)
// even when the lease does not exist yet, so a delayed legacy worker cannot
// recreate it after activation or retire the first managed publication.
func (db *DB) checkPlanRevision(ctx context.Context, tx *sql.Tx, pool string, version int64, managed bool) error {
	if pool != "default" {
		return nil
	}
	lock := ""
	if !db.isSQLite() {
		lock = " FOR SHARE"
	}
	p, err := readQuotaPolicy(ctx, tx, lock)
	if err != nil {
		return err
	}
	if managed != (p.Version > 0) || managed && (!p.PlannerEnabled || p.Mode == "off" || p.Version != version) {
		return ErrQuotaPlanStale
	}
	return nil
}
func (db *DB) AcquireConfiguredQuotaPlanLease(ctx context.Context, pool, owner string, policyVersion int64, ttl time.Duration, managed bool) (QuotaPlanLease, error) {
	if pool == "" || owner == "" || !quotaText(pool, owner) || policyVersion < 1 || ttl <= 0 {
		return QuotaPlanLease{}, ErrQuotaPlanInvalid
	}
	var lease QuotaPlanLease
	err := db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.checkPlanRevision(ctx, tx, pool, policyVersion, managed); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO quota_plan_lease(pool) VALUES($1) ON CONFLICT DO NOTHING`, pool); err != nil {
			return err
		}
		var prev QuotaPlanLease
		var until int64
		err := tx.QueryRowContext(ctx, `SELECT owner,term,policy_version,lease_until FROM quota_plan_lease WHERE pool=$1`+db.budgetLock(true), pool).
			Scan(&prev.Owner, &prev.Term, &prev.PolicyVersion, &until)
		if err != nil {
			return err
		}
		now, err := db.budgetTime(ctx, tx)
		if err != nil {
			return err
		}
		if prev.PolicyVersion > policyVersion || prev.Term == math.MaxInt64 {
			return ErrQuotaPlanStale
		}
		if prev.PolicyVersion == policyVersion && prev.Owner != owner && now.Before(quotaTime(until)) {
			return ErrQuotaPlanBusy
		}
		lease = QuotaPlanLease{Pool: pool, Owner: owner, Term: prev.Term + 1, PolicyVersion: policyVersion, Until: now.Add(ttl)}
		if !quotaTime(quotaNanos(lease.Until)).Equal(lease.Until) {
			return ErrQuotaPlanInvalid
		}
		_, err = tx.ExecContext(ctx, `UPDATE quota_plan_lease SET owner=$1,term=$2,policy_version=$3,lease_until=$4 WHERE pool=$5`,
			owner, lease.Term, policyVersion, quotaNanos(lease.Until), pool)
		return err
	})
	if err != nil {
		return QuotaPlanLease{}, err
	}
	return lease, nil
}

func (p QuotaPlan) live(now time.Time) bool {
	return !p.InputAt.After(p.StartsAt) && !now.Before(p.StartsAt) && now.Before(p.ExpiresAt) && now.Sub(p.InputAt) < QuotaPlanMaxAge
}

func (p QuotaPlan) valid() bool {
	switch p.K {
	case 0, 4, 8, 12, 14, 15, 16:
	default:
		return false
	}
	if p.Pool == "" || !quotaText(p.Pool) || p.PolicyVersion <= 0 || p.NominalMisses < 0 || p.StressMisses < 0 ||
		p.InputAt.IsZero() || p.StartsAt.Before(p.InputAt) || !p.ExpiresAt.After(p.StartsAt) ||
		!quotaTime(quotaNanos(p.ExpiresAt)).Equal(p.ExpiresAt) {
		return false
	}
	// Only the first segment is executable. Remaining segments describe
	// the forecast and must never extend the decision's lifetime.
	for i, s := range p.Segments {
		if s.Start.Before(p.InputAt) || !s.End.After(s.Start) || !quotaTime(quotaNanos(s.End)).Equal(s.End) ||
			s.Demand < 0 || s.Sent < 0 || s.Misses < 0 || !quotaText(s.Reason, s.Dimension) {
			return false
		}
		if i == 0 && (p.StartsAt.Before(s.Start) || p.ExpiresAt.After(s.End)) || i > 0 && s.Start.Before(p.Segments[i-1].End) {
			return false
		}
	}
	return true
}

// RetireQuotaPlan fences both the old reader and any unfinished publisher.
// Retain published_version for the next monotone version and historical
// choice statistics. Never let a process on an older policy revoke a newer one.
func (db *DB) RetireQuotaPlan(ctx context.Context, pool string, policy int64) error {
	return db.RetireConfiguredQuotaPlan(ctx, pool, policy, false)
}
func (db *DB) RetireConfiguredQuotaPlan(ctx context.Context, pool string, policy int64, managed bool) error {
	if pool == "" || !quotaText(pool) || policy < 1 {
		return ErrQuotaPlanInvalid
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.checkPlanRevision(ctx, tx, pool, policy, managed); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE quota_plan_lease SET published_term=0,lease_until=0,owner=''
		 WHERE pool=$1 AND policy_version<=$2 AND (published_term<>0 OR lease_until<>0)`, pool, policy)
		return err
	})
}

// RetireQuotaPlanLease is for a computation timeout, not a change to the
// source graph. A delayed worker may retire only its own unfinished term.
func (db *DB) RetireQuotaPlanLease(ctx context.Context, l QuotaPlanLease) error {
	if l.Pool == "" || l.Owner == "" || l.Term < 1 || l.PolicyVersion < 1 || l.Until.IsZero() {
		return ErrQuotaPlanInvalid
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE quota_plan_lease SET published_term=0,lease_until=0,owner=''
		 WHERE pool=$1 AND owner=$2 AND term=$3 AND policy_version=$4 AND lease_until=$5 AND published_term<term`,
			l.Pool, l.Owner, l.Term, l.PolicyVersion, quotaNanos(l.Until))
		return err
	})
}

// PublishQuotaPlan consumes one lease term and returns the committed version.
// The head, segments and counters change in one transaction. No publication
// or sequence number can create a reservation or a permission to send.
func (db *DB) PublishQuotaPlan(ctx context.Context, lease QuotaPlanLease, p QuotaPlan) (QuotaPlan, error) {
	return db.publishQuotaPlan(ctx, lease, p, "")
}

// PublishCurrentQuotaPlan rechecks the source graph in the transaction that
// writes the segments. A change while waiting for the lease row or inserting
// the forecast must roll back the entire head, including its version.
func (db *DB) PublishCurrentQuotaPlan(ctx context.Context, lease QuotaPlanLease, p QuotaPlan, stamp string) (QuotaPlan, error) {
	if stamp == "" {
		return QuotaPlan{}, ErrQuotaPlanInvalid
	}
	return db.publishQuotaPlan(ctx, lease, p, stamp)
}
func (db *DB) publishQuotaPlan(ctx context.Context, lease QuotaPlanLease, p QuotaPlan, stamp string) (QuotaPlan, error) {
	if !p.valid() || len(p.Segments) == 0 || p.Version != 0 || lease.Term <= 0 || lease.Owner == "" || lease.Until.IsZero() ||
		!quotaTime(quotaNanos(lease.Until)).Equal(lease.Until) {
		return QuotaPlan{}, ErrQuotaPlanInvalid
	}
	if p.Pool != lease.Pool || p.PolicyVersion != lease.PolicyVersion || p.Term != 0 && p.Term != lease.Term {
		return QuotaPlan{}, ErrQuotaPlanStale
	}
	p.Term = lease.Term
	err := db.withWriteTx(ctx, func(tx *sql.Tx) error {
		// Updating the head first serializes with takeovers and sequence
		// allocation. On any error the old head remains visible.
		err := tx.QueryRowContext(ctx, `UPDATE quota_plan_lease SET published_version=published_version+1,published_term=term,input_at=$1
		 WHERE pool=$2 AND owner=$3 AND term=$4 AND policy_version=$5 AND lease_until=$6
		 AND published_term<term AND input_at<=$1 AND published_version<9223372036854775807
		 RETURNING published_version`, quotaNanos(p.InputAt), p.Pool, lease.Owner, lease.Term, lease.PolicyVersion, quotaNanos(lease.Until)).Scan(&p.Version)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrQuotaPlanStale
		}
		if err != nil {
			return err
		}
		checkTime := func() error {
			now, err := db.budgetTime(ctx, tx)
			if err != nil {
				return err
			}
			if !now.Before(lease.Until) || !p.live(now) {
				return ErrQuotaPlanStale
			}
			return nil
		}
		if err := checkTime(); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO quota_plan
		 (pool,version,term,policy_version,input_at,starts_at,expires_at,k,nominal_misses,stress_misses,payload,segment_count)
		 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, p.Pool, p.Version, p.Term, p.PolicyVersion, quotaNanos(p.InputAt),
			quotaNanos(p.StartsAt), quotaNanos(p.ExpiresAt), p.K, p.NominalMisses, p.StressMisses, p.Payload, len(p.Segments)); err != nil {
			return err
		}
		for i, s := range p.Segments {
			if _, err := tx.ExecContext(ctx, `INSERT INTO quota_plan_segment
			 (pool,version,ordinal,starts_at,ends_at,demand,sent,misses,reason,dimension,payload)
			 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, p.Pool, p.Version, i, quotaNanos(s.Start), quotaNanos(s.End),
				s.Demand, s.Sent, s.Misses, s.Reason, s.Dimension, s.Payload); err != nil {
				return err
			}
		}
		// Retain the previous forecast week for delayed reports. SQLite
		// installations may have foreign-key cascades disabled.
		cutoff := quotaNanos(p.InputAt.Add(-168 * time.Hour))
		if db.isSQLite() {
			for _, table := range []string{"quota_plan_choice", "quota_plan_segment"} {
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE pool=$1 AND version IN
				 (SELECT version FROM quota_plan WHERE pool=$1 AND expires_at<=$2)`, p.Pool, cutoff); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM quota_plan WHERE pool=$1 AND expires_at<=$2`, p.Pool, cutoff); err != nil {
			return err
		}
		if stamp != "" {
			current, err := db.quotaPlanStamp(ctx, tx)
			if err != nil {
				return err
			}
			if current != stamp {
				return ErrQuotaPlanStale
			}
		}
		return checkTime()
	})
	if err != nil {
		return QuotaPlan{}, err
	}
	return p, nil
}

// CurrentQuotaPlan reads one immutable snapshot. A replacement publisher can
// keep serving the previous plan until its deadline, but a policy bump takes
// effect immediately, even if the new publisher crashes before publishing.
func (db *DB) CurrentQuotaPlan(ctx context.Context, pool string) (QuotaPlan, error) {
	return db.readQuotaPlan(ctx, pool, true)
}

// QuotaPlanHead omits long-range segments for callers interested only in
// the active ordering. It applies the same policy and expiry fences.
func (db *DB) QuotaPlanHead(ctx context.Context, pool string) (QuotaPlan, error) {
	return db.readQuotaPlan(ctx, pool, false)
}

func (db *DB) readQuotaPlan(ctx context.Context, pool string, segments bool) (QuotaPlan, error) {
	tx, err := db.quotaPlanSnapshot(ctx)
	if err != nil {
		return QuotaPlan{}, err
	}
	defer tx.Rollback()
	p := QuotaPlan{Pool: pool}
	var input, start, end, policy, published int64
	var count int
	err = tx.QueryRowContext(ctx, `SELECT p.version,p.term,p.policy_version,p.input_at,p.starts_at,p.expires_at,p.k,
	 p.nominal_misses,p.stress_misses,p.payload,p.segment_count,l.policy_version,l.published_term
	 FROM quota_plan_lease l JOIN quota_plan p ON p.pool=l.pool AND p.version=l.published_version
	 AND p.input_at=l.input_at AND p.term<=l.term WHERE l.pool=$1`, pool).
		Scan(&p.Version, &p.Term, &p.PolicyVersion, &input, &start, &end, &p.K, &p.NominalMisses, &p.StressMisses, &p.Payload, &count, &policy, &published)
	if err != nil {
		return QuotaPlan{}, err
	}
	p.InputAt, p.StartsAt, p.ExpiresAt = quotaTime(input), quotaTime(start), quotaTime(end)
	if p.PolicyVersion != policy || published != p.Term || published <= 0 || count < 1 {
		return QuotaPlan{}, ErrQuotaPlanStale
	}
	if segments {
		if err := p.loadSegments(ctx, tx, count); err != nil {
			return QuotaPlan{}, err
		}
	}
	if !p.valid() {
		return QuotaPlan{}, ErrQuotaPlanInvalid
	}
	now, err := db.budgetTime(ctx, tx)
	if err != nil {
		return QuotaPlan{}, err
	}
	if !p.live(now) {
		return QuotaPlan{}, ErrQuotaPlanStale
	}
	return p, nil
}

func (p *QuotaPlan) loadSegments(ctx context.Context, tx *sql.Tx, count int) error {
	rows, err := tx.QueryContext(ctx, `SELECT ordinal,starts_at,ends_at,demand,sent,misses,reason,dimension,payload
	 FROM quota_plan_segment WHERE pool=$1 AND version=$2 ORDER BY ordinal`, p.Pool, p.Version)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var s QuotaPlanSegment
		var ordinal int
		var start, end int64
		if err := rows.Scan(&ordinal, &start, &end, &s.Demand, &s.Sent, &s.Misses, &s.Reason, &s.Dimension, &s.Payload); err != nil {
			return err
		}
		if ordinal != len(p.Segments) {
			return ErrQuotaPlanInvalid
		}
		s.Start, s.End = quotaTime(start), quotaTime(end)
		p.Segments = append(p.Segments, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != len(p.Segments) {
		return ErrQuotaPlanInvalid
	}
	return nil
}

// NextQuotaPlanSequence atomically issues the pool's zero-based ordinal.
// The row lock is shared with publication. Recheck time after any lock wait.
func (db *DB) NextQuotaPlanSequence(ctx context.Context, pool string, version, policyVersion int64) (int64, error) {
	var issued int64
	err := db.withWriteTx(ctx, func(tx *sql.Tx) error {
		var term int64
		err := tx.QueryRowContext(ctx, `SELECT published_term FROM quota_plan_lease
		 WHERE pool=$1 AND published_version=$2 AND policy_version=$3 AND published_term>0 AND term>=published_term`+db.budgetLock(true),
			pool, version, policyVersion).Scan(&term)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrQuotaPlanStale
		}
		if err != nil {
			return err
		}
		var input, start, end int64
		err = tx.QueryRowContext(ctx, `UPDATE quota_plan SET issued=issued+1 WHERE pool=$1 AND version=$2
		 AND policy_version=$3 AND term=$4 AND issued<9223372036854775807 RETURNING issued,input_at,starts_at,expires_at`,
			pool, version, policyVersion, term).Scan(&issued, &input, &start, &end)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrQuotaPlanStale
		}
		if err != nil {
			return err
		}
		now, err := db.budgetTime(ctx, tx)
		if err != nil {
			return err
		}
		p := QuotaPlan{InputAt: quotaTime(input), StartsAt: quotaTime(start), ExpiresAt: quotaTime(end)}
		if !p.live(now) {
			return ErrQuotaPlanStale
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return issued - 1, nil
}

// RecordQuotaPlanChoice accepts out-of-order completion of issued sequences.
// A retry may confirm the same choice. Contradictory reports cannot change it.
func (db *DB) RecordQuotaPlanChoice(ctx context.Context, pool string, version, sequence int64, early bool) error {
	if sequence < 0 {
		return ErrQuotaPlanInvalid
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		var seq int64
		err := tx.QueryRowContext(ctx, `INSERT INTO quota_plan_choice(pool,version,seq,early)
		 SELECT pool, version, $3, $4 FROM quota_plan WHERE pool=$1 AND version=$2 AND issued>$3
		 ON CONFLICT(pool,version,seq) DO UPDATE SET early=excluded.early
		 WHERE quota_plan_choice.early=excluded.early RETURNING seq`, pool, version, sequence, early).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrQuotaPlanStale
		}
		return err
	})
}

func (db *DB) QuotaPlanChoices(ctx context.Context, pool string, version int64) (QuotaPlanChoiceStats, error) {
	if db == nil || db.conn == nil {
		return QuotaPlanChoiceStats{}, sql.ErrConnDone
	}
	var s QuotaPlanChoiceStats
	err := db.conn.QueryRowContext(ctx, `SELECT p.issued,COUNT(c.seq),COUNT(CASE WHEN c.early THEN 1 END)
	 FROM quota_plan p LEFT JOIN quota_plan_choice c ON c.pool=p.pool AND c.version=p.version
	 WHERE p.pool=$1 AND p.version=$2 GROUP BY p.issued`, pool, version).Scan(&s.Issued, &s.Recorded, &s.Early)
	return s, err
}

// QuotaPlanArrivalError compares logical arrivals in an input-relative hour.
// A positive Delta means the forecast underestimated observed demand.
type QuotaPlanArrivalError struct {
	Hour                    int
	Start, End              time.Time
	Forecast, Actual, Delta int64
}

// QuotaPlanArrivalErrors includes replaced and expired plans still within
// retention. Recompute against the recorded evidence so delayed arrival
// events count once. Exclude the incomplete hour even if it has events.
func (db *DB) QuotaPlanArrivalErrors(ctx context.Context, pool string, version int64) ([]QuotaPlanArrivalError, error) {
	tx, err := db.quotaPlanSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var raw []byte
	var input int64
	err = tx.QueryRowContext(ctx, `SELECT input_at,payload FROM quota_plan WHERE pool=$1 AND version=$2`, pool, version).Scan(&input, &raw)
	if err != nil {
		return nil, err
	}
	var report struct{ Arrivals []int64 }
	if json.Unmarshal(raw, &report) != nil || len(report.Arrivals) == 0 || len(report.Arrivals) > 168 {
		return nil, ErrQuotaPlanInvalid
	}
	for _, v := range report.Arrivals {
		if v < 0 {
			return nil, ErrQuotaPlanInvalid
		}
	}
	now, err := db.budgetTime(ctx, tx)
	if err != nil {
		return nil, err
	}
	start := quotaTime(input)
	if start.IsZero() || now.Before(start) {
		return nil, ErrQuotaPlanStale
	}
	n := min(len(report.Arrivals), int(now.Sub(start)/time.Hour))
	if n == 0 {
		return nil, nil
	}
	out := make([]QuotaPlanArrivalError, n)
	end := start
	for i := range out {
		out[i] = QuotaPlanArrivalError{Hour: i, Start: end, End: end.Add(time.Hour), Forecast: report.Arrivals[i], Delta: -report.Arrivals[i]}
		end = out[i].End
	}
	// Narrow the partial (pool,hour_ns) index to at most 169 UTC buckets.
	// Use integer nanoseconds for exact half-open, non-UTC-aligned cuts.
	rows, err := tx.QueryContext(ctx, `SELECT (at_ns-$2)/3600000000000,COUNT(*) FROM quota_demand_bucket
	  WHERE pool=$1 AND kind='arrival' AND at_ns>=$2 AND at_ns<$3 AND hour_ns>=$4 AND hour_ns<=$5
	  GROUP BY 1`, pool, input, quotaNanos(end), quotaNanos(start.Truncate(time.Hour)), quotaNanos(end.Add(-time.Nanosecond).Truncate(time.Hour)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var actual int64
		if err := rows.Scan(&i, &actual); err != nil {
			return nil, err
		}
		if i < 0 || i >= n {
			return nil, ErrQuotaPlanInvalid
		}
		out[i].Actual = actual
		out[i].Delta = actual - out[i].Forecast
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
