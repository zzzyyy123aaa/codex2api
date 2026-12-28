package database

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrQuotaConflict = errors.New("shadow quota version or identity conflict")
	ErrQuotaInvalid  = errors.New("invalid shadow quota event")
)

// Shadow tables deliberately have no foreign keys/triggers to the legacy
// accounts, billing, scheduler, or OAuth tables. Identities in events are the
// immutable references captured at dispatch, even after a binding is replaced.
func (db *DB) migrateQuotaShadow(ctx context.Context) error {
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, ddl := range []string{
			`CREATE TABLE IF NOT EXISTS quota_shadow_lock (
                kind TEXT NOT NULL, ref TEXT NOT NULL, PRIMARY KEY(kind, ref))`,
			`CREATE TABLE IF NOT EXISTS quota_subject_binding (
                source_key TEXT NOT NULL, version BIGINT NOT NULL, source TEXT NOT NULL,
                registration_id TEXT NOT NULL, identity_ref TEXT NOT NULL, workspace TEXT NOT NULL,
                subject TEXT NOT NULL, basis TEXT NOT NULL, scope TEXT NOT NULL, app_scope TEXT NOT NULL,
                windows TEXT NOT NULL, valid_from BIGINT NOT NULL, valid_until BIGINT NOT NULL,
                PRIMARY KEY(source_key,version))`,
			`CREATE UNIQUE INDEX IF NOT EXISTS quota_binding_open ON quota_subject_binding(source_key) WHERE valid_until=0`,
			`CREATE TABLE IF NOT EXISTS quota_window_observation (
                subject TEXT NOT NULL, window_name TEXT NOT NULL, generation BIGINT NOT NULL,
                version BIGINT NOT NULL, source TEXT NOT NULL, dedup_key TEXT NOT NULL, seq BIGINT NOT NULL,
                observed_at BIGINT NOT NULL, received_at BIGINT NOT NULL, probe_started BIGINT NOT NULL,
                reset_at BIGINT NOT NULL, period_ns BIGINT NOT NULL, used_pp DOUBLE PRECISION NOT NULL,
                confidence DOUBLE PRECISION NOT NULL, coverage TEXT NOT NULL, stable_since BIGINT NOT NULL,
                PRIMARY KEY(subject,window_name,version), UNIQUE(subject,window_name,generation,dedup_key))`,
			`CREATE INDEX IF NOT EXISTS quota_window_history ON quota_window_observation(subject,observed_at)`,
			`CREATE TABLE IF NOT EXISTS quota_shadow_window (
                subject TEXT NOT NULL, window_name TEXT NOT NULL, generation BIGINT NOT NULL, version BIGINT NOT NULL,
                snapshot TEXT NOT NULL, PRIMARY KEY(subject,window_name))`,
			`CREATE TABLE IF NOT EXISTS quota_cost_profile (
                subject TEXT NOT NULL, window_name TEXT NOT NULL, plan_type TEXT NOT NULL,
                model TEXT NOT NULL, effort TEXT NOT NULL, task TEXT NOT NULL, input_bucket BIGINT NOT NULL,
                mean_pp DOUBLE PRECISION NOT NULL, high_pp DOUBLE PRECISION NOT NULL,
                samples BIGINT NOT NULL, confidence DOUBLE PRECISION NOT NULL,
                updated_at BIGINT NOT NULL, version BIGINT NOT NULL,
                PRIMARY KEY(subject,window_name,plan_type,model,effort,task,input_bucket))`,
			`CREATE TABLE IF NOT EXISTS quota_demand (
                logical_id TEXT PRIMARY KEY, model TEXT NOT NULL, effort TEXT NOT NULL, task TEXT NOT NULL,
                input_bucket BIGINT NOT NULL, arrived_at BIGINT NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS quota_demand_time ON quota_demand(arrived_at)`,
			`CREATE TABLE IF NOT EXISTS quota_attempt (
                attempt_id TEXT PRIMARY KEY, logical_id TEXT NOT NULL, subject TEXT NOT NULL, started_at BIGINT NOT NULL,
                finished_at BIGINT NOT NULL DEFAULT 0, event_version BIGINT NOT NULL DEFAULT 0, outcome TEXT NOT NULL DEFAULT '',
                dispatch TEXT NOT NULL, completion TEXT NOT NULL DEFAULT '', shadow BOOLEAN NOT NULL DEFAULT TRUE)`,
			`CREATE INDEX IF NOT EXISTS quota_attempt_logical ON quota_attempt(logical_id)`,
			`CREATE INDEX IF NOT EXISTS quota_attempt_subject ON quota_attempt(subject,started_at)`,
			`CREATE INDEX IF NOT EXISTS quota_attempt_recent ON quota_attempt(started_at DESC,attempt_id)`,
			`CREATE TABLE IF NOT EXISTS quota_attempt_window (
                attempt_id TEXT NOT NULL, subject TEXT NOT NULL, window_name TEXT NOT NULL,
                generation BIGINT NOT NULL, estimated_pp DOUBLE PRECISION NOT NULL,
                completed_pp DOUBLE PRECISION NOT NULL DEFAULT 0, pending_pp DOUBLE PRECISION NOT NULL,
                covered_version BIGINT NOT NULL DEFAULT 0, event_version BIGINT NOT NULL DEFAULT 0,
                shadow BOOLEAN NOT NULL DEFAULT TRUE,
                PRIMARY KEY(attempt_id,window_name,generation), FOREIGN KEY(attempt_id) REFERENCES quota_attempt(attempt_id))`,
			`CREATE INDEX IF NOT EXISTS quota_shadow_pending ON quota_attempt_window(subject,window_name,generation) WHERE covered_version=0`,
			`CREATE TABLE IF NOT EXISTS quota_bill (
                subject TEXT NOT NULL, platform TEXT NOT NULL, event_id TEXT NOT NULL, unit TEXT NOT NULL,
                amount BIGINT NOT NULL, scale BIGINT NOT NULL, batch TEXT NOT NULL,
                occurred_at BIGINT NOT NULL, expires_at BIGINT NOT NULL, external_charge BOOLEAN NOT NULL,
                details TEXT NOT NULL, PRIMARY KEY(subject,platform,event_id))`,
			`CREATE INDEX IF NOT EXISTS quota_bill_time ON quota_bill(subject,unit,occurred_at)`,
			`CREATE INDEX IF NOT EXISTS quota_bill_attempt_lookup ON quota_bill(subject,platform,` + db.quotaBillAttemptExpr() + `) WHERE external_charge=FALSE`,
			`CREATE TABLE IF NOT EXISTS quota_balance (
                subject TEXT NOT NULL, unit TEXT NOT NULL, batch TEXT NOT NULL, balance BIGINT, scale BIGINT NOT NULL,
                observed_at BIGINT NOT NULL, expires_at BIGINT NOT NULL, source TEXT NOT NULL,
                PRIMARY KEY(subject,unit,batch,observed_at))`,
		} {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return err
			}
		}
		return nil
	})
}

// SQLite serializes writers via withWriteTx. PostgreSQL writers first acquire
// this row, including for the first sample when no window exists to lock.
func (db *DB) lockQuota(ctx context.Context, tx *sql.Tx, kind, ref string) error {
	if db.isSQLite() {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO quota_shadow_lock(kind,ref) VALUES($1,$2)
        ON CONFLICT DO NOTHING`, kind, ref); err != nil {
		return err
	}
	var one int
	return tx.QueryRowContext(ctx, `SELECT 1 FROM quota_shadow_lock WHERE kind=$1 AND ref=$2 FOR UPDATE`, kind, ref).Scan(&one)
}

// UTC nanoseconds preserve ordering for events in the same millisecond. A
// missing timestamp uses zero, while the JSON projections preserve exact times.
func quotaNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func quotaTime(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(0, v).UTC()
}

func quotaText(values ...string) bool {
	for _, v := range values {
		if len(v) > 512 || !utf8.ValidString(v) || strings.ContainsAny(v, "\x00\r\n") {
			return false
		}
	}
	return true
}

func quotaPositive(x float64) bool { return x >= 0 && !math.IsInf(x, 0) }
func quotaChanged(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrQuotaConflict
	}
	return nil
}
