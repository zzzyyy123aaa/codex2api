package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// These tables deliberately share no mutable state with the shadow observer.
// Only the trusted subject binding and the real weekly counters are reused.
func (db *DB) migrateQuotaBudget(ctx context.Context) error {
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`CREATE TABLE IF NOT EXISTS quota_subject_state (
			  subject TEXT PRIMARY KEY, policy_version BIGINT NOT NULL, active BIGINT NOT NULL CHECK(active >= 0),
			  config TEXT NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS quota_window_state (
			  scope TEXT NOT NULL, dimension TEXT NOT NULL, generation TEXT NOT NULL,
			  current_window BOOLEAN NOT NULL, revision BIGINT NOT NULL, observed_at BIGINT NOT NULL,
			  snapshot TEXT NOT NULL, PRIMARY KEY(scope, dimension, generation))`,
			`CREATE UNIQUE INDEX IF NOT EXISTS quota_current_window ON quota_window_state(scope, dimension) WHERE current_window=TRUE`,
			`CREATE TABLE IF NOT EXISTS quota_reservation (
			  attempt_id TEXT PRIMARY KEY, lease TEXT NOT NULL UNIQUE, subject TEXT NOT NULL,
			  logical_id TEXT NOT NULL, state TEXT NOT NULL, reserved_at BIGINT NOT NULL,
			  lease_until BIGINT NOT NULL, began_at BIGINT NOT NULL DEFAULT 0, written_at BIGINT NOT NULL DEFAULT 0, heartbeat BIGINT NOT NULL DEFAULT 0,
			  activity_until BIGINT NOT NULL DEFAULT 0, ended_at BIGINT NOT NULL DEFAULT 0,
			  request TEXT NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS quota_reservation_dimension (
			  attempt_id TEXT NOT NULL REFERENCES quota_reservation(attempt_id), scope TEXT NOT NULL,
			  dimension TEXT NOT NULL, generation TEXT NOT NULL, revision BIGINT NOT NULL,
			  reserved BIGINT NOT NULL CHECK(reserved>0), pending BIGINT NOT NULL CHECK(pending>=0),
			  risk_generation TEXT NOT NULL, covered_at BIGINT NOT NULL DEFAULT 0,
			  PRIMARY KEY(attempt_id, scope, dimension, generation))`,
			`CREATE INDEX IF NOT EXISTS quota_open_reservations ON quota_reservation_dimension(scope,dimension,risk_generation) WHERE covered_at=0`,
			`CREATE TABLE IF NOT EXISTS quota_settlement (
			  event_id TEXT PRIMARY KEY, attempt_id TEXT NOT NULL REFERENCES quota_reservation(attempt_id),
			  outcome TEXT NOT NULL, occurred_at BIGINT NOT NULL, amounts TEXT NOT NULL,
			  UNIQUE(attempt_id,outcome))`,
			`CREATE TABLE IF NOT EXISTS quota_weekly_hold (
			  api_key_id BIGINT NOT NULL, rule_id TEXT NOT NULL, request_id TEXT NOT NULL,
			  attempt_id TEXT NOT NULL REFERENCES quota_reservation(attempt_id), window_start BIGINT NOT NULL,
			  PRIMARY KEY(api_key_id,rule_id,request_id,attempt_id))`,
			`CREATE INDEX IF NOT EXISTS quota_weekly_open ON quota_weekly_hold(api_key_id,rule_id,window_start,request_id)`,
			`CREATE INDEX IF NOT EXISTS quota_weekly_attempt ON quota_weekly_hold(attempt_id)`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		// Existing ledgers can be too large to index within the shared
		// startup timeout. Their old indexes stay usable during upgrade.
		var populated bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM quota_reservation)`).Scan(&populated); err != nil || populated {
			return err
		}
		return db.createQuotaReservationIndexes(ctx, tx)
	})
}

// The admission lock order is key -> account/route/registration -> binding ->
// subject -> sorted shared dimensions -> attempt. A deadlock/serialization
// abort is safe to retry with the same identity. A lost COMMIT reply is not.
func (db *DB) budgetWrite(ctx context.Context, f func(*sql.Tx) error) error {
	if db == nil || db.conn == nil {
		return sql.ErrConnDone
	}
	for n := 0; ; n++ {
		err := db.withWriteTx(ctx, func(tx *sql.Tx) error {
			if db.isSQLite() {
				// Obtain the SQLite writer before taking a read snapshot.
				if _, err := tx.ExecContext(ctx, `UPDATE quota_subject_state SET active=active WHERE FALSE`); err != nil {
					return err
				}
			}
			return f(tx)
		})
		var pg *pgconn.PgError
		if n >= 2 || !errors.As(err, &pg) || (pg.Code != "40P01" && pg.Code != "40001") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(n+1) * 10 * time.Millisecond):
		}
	}
}

func (db *DB) budgetTime(ctx context.Context, tx *sql.Tx) (time.Time, error) {
	if db.quotaBudgetClock != nil {
		return db.quotaBudgetClock().UTC(), nil
	}
	if db.isSQLite() {
		return time.Now().UTC(), nil
	}
	var now time.Time
	err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now)
	return now.UTC(), err
}

func (db *DB) budgetLock(write bool) string {
	if !db.isSQLite() && write {
		return " FOR UPDATE"
	}
	return ""
}

type budgetConfig struct {
	Limits     BudgetLimits
	Dimensions []string
	Shared     map[string]string
}

func (b QuotaBudget) scope(d string) string {
	if s := b.Shared[d]; s != "" {
		return "shared:" + s
	}
	return "subject:" + b.Subject
}

type budgetRow struct {
	BudgetWindow
	revision int64
	observed int64
}

func (db *DB) budgetRow(ctx context.Context, tx *sql.Tx, scope, dim, gen string, write bool) (budgetRow, error) {
	q := `SELECT snapshot,revision,observed_at FROM quota_window_state WHERE scope=$1 AND dimension=$2 AND `
	args := []any{scope, dim}
	if gen == "" {
		q += "current_window=TRUE"
	} else {
		q += "generation=$3"
		args = append(args, gen)
	}
	var r budgetRow
	var raw string
	if err := tx.QueryRowContext(ctx, q+db.budgetLock(write), args...).Scan(&raw, &r.revision, &r.observed); err != nil {
		return r, err
	}
	if json.Unmarshal([]byte(raw), &r.BudgetWindow) != nil || r.Dimension != dim || r.Generation == "" || gen != "" && r.Generation != gen {
		return r, ErrQuotaInvalid
	}
	return r, nil
}

func (r budgetRow) save(ctx context.Context, tx *sql.Tx, scope string) error {
	raw, err := json.Marshal(r.BudgetWindow)
	if err != nil {
		return err
	}
	if r.revision == 0 {
		return quotaChanged(tx.ExecContext(ctx, `INSERT INTO quota_window_state(scope,dimension,generation,snapshot,observed_at,revision,current_window)
		VALUES ($1,$2,$3,$4,$5,1,TRUE) ON CONFLICT DO NOTHING`, scope, r.Dimension, r.Generation, string(raw), r.observed))
	}
	return quotaChanged(tx.ExecContext(ctx, `UPDATE quota_window_state SET snapshot=$1,observed_at=$2,revision=revision+1
		WHERE scope=$3 AND dimension=$4 AND generation=$5 AND revision=$6`, string(raw), r.observed, scope, r.Dimension, r.Generation, r.revision))
}

type budgetSnapshot struct {
	QuotaBudget
	rows map[string]budgetRow
}

func (db *DB) budgetSnapshot(ctx context.Context, tx *sql.Tx, subject string, write bool, binding *QuotaBinding) (budgetSnapshot, error) {
	var raw string
	var version int64
	var active int
	var config budgetConfig
	if err := tx.QueryRowContext(ctx, `SELECT config,policy_version,active FROM quota_subject_state WHERE subject=$1`+db.budgetLock(write), subject).Scan(&raw, &version, &active); err != nil {
		return budgetSnapshot{}, err
	}
	if json.Unmarshal([]byte(raw), &config) != nil || len(config.Dimensions) == 0 {
		return budgetSnapshot{}, ErrQuotaInvalid
	}
	s := budgetSnapshot{QuotaBudget: QuotaBudget{Subject: subject, PolicyVersion: version, Limits: config.Limits, Shared: config.Shared,
		Windows: make([]BudgetWindow, 0, len(config.Dimensions))}, rows: make(map[string]budgetRow, len(config.Dimensions))}
	s.Limits.Active = active
	// Subject-local dimensions all have the same indexed scope. Read them
	// together when the binding covers the whole set. The subject row is
	// already locked, so no other writer can change its configuration.
	local := len(config.Shared) == 0 && len(config.Dimensions) > 1
	if local && binding != nil {
		for _, d := range config.Dimensions {
			if !binding.appliesToBudgetDimension(d) {
				local = false
				break
			}
		}
	}
	if local {
		query := `SELECT dimension,generation,snapshot,revision,observed_at FROM quota_window_state
			WHERE scope=$1 AND current_window=TRUE ORDER BY dimension`
		if !db.isSQLite() {
			query += ` COLLATE "C"`
		}
		rows, err := tx.QueryContext(ctx, query+db.budgetLock(write), "subject:"+subject)
		if err != nil {
			return budgetSnapshot{}, err
		}
		defer rows.Close()
		for rows.Next() {
			var d, gen string
			var r budgetRow
			if err := rows.Scan(&d, &gen, &raw, &r.revision, &r.observed); err != nil {
				return budgetSnapshot{}, err
			}
			if json.Unmarshal([]byte(raw), &r.BudgetWindow) != nil || r.Dimension != d || r.Generation == "" || r.Generation != gen {
				return budgetSnapshot{}, ErrQuotaInvalid
			}
			s.rows[d] = r
		}
		if err := rows.Err(); err != nil {
			return budgetSnapshot{}, err
		}
	}
	for _, d := range config.Dimensions {
		// Reserve and Begin lock only applicable windows, still in sorted
		// order. Reconciliation is independent of any later binding change.
		if binding != nil && !binding.appliesToBudgetDimension(d) {
			continue
		}
		r, ok := s.rows[d]
		if !local {
			var err error
			r, err = db.budgetRow(ctx, tx, s.scope(d), d, "", write)
			if err != nil {
				return budgetSnapshot{}, err
			}
			s.rows[d] = r
		} else if !ok {
			return budgetSnapshot{}, sql.ErrNoRows
		}
		s.Windows = append(s.Windows, r.BudgetWindow)
	}
	return s, nil
}

// QuotaBudget never advances or writes live state. PostgreSQL uses a single
// repeatable snapshot even when a budget spans more than one wallet.
func (db *DB) QuotaBudget(ctx context.Context, subject string) (QuotaBudget, error) {
	if db == nil || db.conn == nil {
		return QuotaBudget{}, sql.ErrConnDone
	}
	// ReadOnly makes modernc issue BEGIN rather than BEGIN IMMEDIATE.
	// A read-only WAL snapshot must not compete for the sole writer.
	opts := &sql.TxOptions{ReadOnly: true}
	if !db.isSQLite() {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := db.conn.BeginTx(ctx, opts)
	if err != nil {
		return QuotaBudget{}, err
	}
	defer tx.Rollback()
	s, err := db.budgetSnapshot(ctx, tx, subject, false, nil)
	if err != nil {
		return QuotaBudget{}, err
	}
	p, err := readQuotaPolicy(ctx, tx, "")
	if err != nil {
		return QuotaBudget{}, err
	}
	if p.AllowsSubject(subject) {
		p.limitBudget(&s)
	}
	return s.QuotaBudget, nil
}

func validBudgetWindow(w BudgetWindow) bool {
	d := w.Dimension
	if strings.HasPrefix(d, "wallet:") {
		// Keep pre-upgrade snapshots readable for reconciliation. A zero
		// scale is rejected separately at configuration and admission.
		if w.WalletScale < 0 {
			return false
		}
	} else if w.WalletScale != 0 {
		return false
	}
	if subscriptionWindow(d) && w.HardOnly || !w.HardOnly && (strings.HasPrefix(d, "rpm") || strings.HasPrefix(d, "tpm") ||
		strings.HasPrefix(d, "requests:") || strings.HasPrefix(d, "concurrency:") || strings.HasPrefix(d, "wallet:") || strings.HasPrefix(d, "spend:")) {
		return false
	}
	return w.Generation != "" && w.Dimension != "" && quotaText(w.Generation, w.Dimension) &&
		w.Target > 0 && w.Pause >= 0 && w.Limit >= 0 && w.Used >= 0 && w.Pending >= 0 && w.Reserve >= 0 && w.External >= 0 &&
		w.Burst >= 0 && (w.HardOnly || w.Standard > 0) && !w.Reset.IsZero() && !w.FreshUntil.IsZero() &&
		w.Reset.UnixNano() > 0 && w.FreshUntil.UnixNano() > 0
}

// ConfigureQuotaBudget provisions a trusted snapshot. Reconfiguration never
// resets balances, changes generation, drops an existing binding, replenishes
// expired samples or erases unresolved charges. Rotation requires Observe.
func (db *DB) ConfigureQuotaBudget(ctx context.Context, b QuotaBudget, expected int64) error {
	if b.Subject == "" || !quotaText(b.Subject) || expected < 0 || expected == math.MaxInt64 || len(b.Windows) == 0 ||
		(b.PolicyVersion != 0 && b.PolicyVersion != expected && b.PolicyVersion != expected+1) || b.Limits.Safe < 0 {
		return ErrQuotaInvalid
	}
	config := budgetConfig{Limits: b.Limits, Shared: b.Shared}
	config.Limits.Active = 0
	windows := map[string]BudgetWindow{}
	for _, w := range b.Windows {
		if !validBudgetWindow(w) || windows[w.Dimension].Dimension != "" ||
			strings.HasPrefix(w.Dimension, "wallet:") && (w.WalletScale <= 0 || len(w.Dimension) == len("wallet:")) {
			return ErrQuotaInvalid
		}
		windows[w.Dimension] = w
		config.Dimensions = append(config.Dimensions, w.Dimension)
	}
	for d, s := range b.Shared {
		if windows[d].Dimension == "" || s == "" || !quotaText(s) {
			return ErrQuotaInvalid
		}
	}
	sort.Strings(config.Dimensions)
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return db.budgetWrite(ctx, func(tx *sql.Tx) error {
		if expected == 0 {
			if err := quotaChanged(tx.ExecContext(ctx, `INSERT INTO quota_subject_state(subject,policy_version,active,config) VALUES($1,1,0,$2) ON CONFLICT DO NOTHING`, b.Subject, string(data))); err != nil {
				return err
			}
		} else {
			var old string
			if err := tx.QueryRowContext(ctx, `SELECT config FROM quota_subject_state WHERE subject=$1 AND policy_version=$2`+db.budgetLock(true), b.Subject, expected).Scan(&old); err != nil {
				return budgetLookup(err)
			}
			var prior budgetConfig
			if json.Unmarshal([]byte(old), &prior) != nil {
				return ErrQuotaInvalid
			}
			for _, d := range prior.Dimensions {
				if windows[d].Dimension == "" || b.Shared[d] != prior.Shared[d] {
					return ErrQuotaConflict
				}
			}
			if err := quotaChanged(tx.ExecContext(ctx, `UPDATE quota_subject_state SET policy_version=$1,config=$2 WHERE subject=$3 AND policy_version=$4`, expected+1, string(data), b.Subject, expected)); err != nil {
				return err
			}
		}
		now, err := db.budgetTime(ctx, tx)
		if err != nil {
			return err
		}
		for _, d := range config.Dimensions {
			w := windows[d]
			scope := b.scope(d)
			r, err := db.budgetRow(ctx, tx, scope, d, "", true)
			if errors.Is(err, sql.ErrNoRows) {
				if w.Last.After(now) || !w.Reset.After(now) || !w.FreshUntil.After(now) {
					return ErrQuotaInvalid
				}
				observed := w.Last
				if observed.IsZero() {
					observed = now
				}
				w.Balance, w.Remainder = 0, 0
				r = budgetRow{BudgetWindow: NewBudgetWindow(w, now), observed: quotaNanos(observed)}
			} else if err != nil {
				return err
			} else {
				if w.Generation != r.Generation || w.HardOnly != r.HardOnly || !w.Reset.Equal(r.Reset) {
					return ErrQuotaConflict
				}
				// A pre-upgrade wallet may be explicitly attested only when
				// no unresolved charge can be reinterpreted in the new unit.
				attest := r.WalletScale != w.WalletScale
				if attest {
					if r.WalletScale != 0 || r.Pending != 0 || w.Used != r.Used {
						return ErrQuotaConflict
					}
					r.WalletScale = w.WalletScale
				}
				// A shared scope cannot be enlarged by adding another account.
				if b.Shared[d] != "" {
					if w.Target != r.Target || w.Pause != r.Pause || w.Limit != r.Limit || w.Reserve != r.Reserve || w.Burst != r.Burst || w.Standard != r.Standard {
						return ErrQuotaConflict
					}
					if attest {
						if err := r.save(ctx, tx, scope); err != nil {
							return err
						}
					}
					continue
				}
				r.BudgetWindow = AdvanceWindow(r.BudgetWindow, now)
				r.Target, r.Pause, r.Limit, r.Reserve = w.Target, w.Pause, w.Limit, w.Reserve
				r.Standard, r.Burst = w.Standard, w.Burst
				r.BudgetWindow = AdvanceWindow(r.BudgetWindow, now)
			}
			if err := r.save(ctx, tx, scope); err != nil {
				return err
			}
		}
		return nil
	})
}

func budgetLookup(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrQuotaConflict
	}
	return err
}
