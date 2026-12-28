package database

import (
	"context"
	"database/sql"
	"errors"
)

// ObserveQuotaWindow accepts an authoritative snapshot and explicit coverage
// evidence. Last is the trusted observation time. Used is cumulative within
// this generation. No shadow query, heuristic elapsed delay or missing bill
// may be used as proof of coverage.
func (db *DB) ObserveQuotaWindow(ctx context.Context, subject string, next BudgetWindow, covered []string) error {
	if subject == "" || next.Dimension == "" || next.Generation == "" || !quotaText(subject, next.Dimension, next.Generation) ||
		next.Last.IsZero() || next.FreshUntil.IsZero() || next.Reset.IsZero() || next.Used < 0 || next.External < 0 {
		return ErrQuotaInvalid
	}
	return db.budgetWrite(ctx, func(tx *sql.Tx) error {
		s, err := db.budgetSnapshot(ctx, tx, subject, true, nil)
		if err != nil {
			return budgetLookup(err)
		}
		now, err := db.budgetTime(ctx, tx)
		if err != nil {
			return err
		}
		if next.Last.After(now) {
			return ErrQuotaInvalid
		}
		d := next.Dimension
		scope := s.scope(d)
		current, ok := s.rows[d]
		if !ok || current.WalletScale != next.WalletScale {
			return ErrQuotaConflict
		}
		current.BudgetWindow = AdvanceWindow(current.BudgetWindow, next.Last)
		row := current
		old := false
		if current.Generation != next.Generation {
			row, err = db.budgetRow(ctx, tx, scope, d, next.Generation, true)
			switch {
			case err == nil:
				old = true
			case errors.Is(err, sql.ErrNoRows):
				// The new generation must be independently observed *after*
				// the previous reset. An arbitrary new name cannot refill it.
				if next.Last.Before(current.Reset) || !next.Reset.After(next.Last) || !next.FreshUntil.After(next.Last) {
					return ErrQuotaConflict
				}
				row, err = rotateBudget(ctx, tx, current, scope, next)
				if err != nil {
					return err
				}
				current = row
			default:
				return err
			}
		}
		stamp := quotaNanos(next.Last)
		if stamp < row.observed || row.Used > next.Used || !next.Reset.Equal(row.Reset) ||
			stamp == row.observed && (row.Used != next.Used || row.External != next.External || !row.FreshUntil.Equal(next.FreshUntil)) {
			return ErrQuotaConflict
		}
		row.Used, row.FreshUntil, row.External = next.Used, next.FreshUntil, next.External
		row.observed = stamp
		if next.Last.After(row.Last) {
			row.Last = next.Last
		}
		for _, id := range covered {
			var pending, done, began int64
			var gen, risk, state string
			if err := tx.QueryRowContext(ctx, `SELECT d.pending,d.covered_at,d.generation,d.risk_generation,a.state,a.began_at
				FROM quota_reservation_dimension d JOIN quota_reservation a ON d.attempt_id=a.attempt_id
				WHERE d.attempt_id=$1 AND d.scope=$2 AND d.dimension=$3`, id, scope, d).Scan(&pending, &done, &gen, &risk, &state, &began); err != nil {
				return budgetLookup(err)
			}
			if done != 0 {
				continue
			}
			// A bill can arrive after another rollover. A previously observed
			// intermediate generation is eligible only if it could contain the
			// charge. A window ending before this send cannot consume its risk.
			intermediate := old && risk == current.Generation && row.Reset.After(quotaTime(began))
			if (state != quotaUnknown && state != quotaSettled) || began <= 0 || began > stamp ||
				(gen != next.Generation && risk != next.Generation && !intermediate) {
				return ErrQuotaConflict
			}
			owner := &row
			if risk != row.Generation {
				owner = &current
			}
			if risk != owner.Generation || owner.Pending < pending {
				return ErrQuotaConflict
			}
			owner.Pending -= pending
			if err := quotaChanged(tx.ExecContext(ctx, `UPDATE quota_reservation_dimension SET pending=0,covered_at=$1
				WHERE attempt_id=$2 AND scope=$3 AND dimension=$4 AND covered_at=0`, stamp, id, scope, d)); err != nil {
				return err
			}
		}
		row.BudgetWindow = AdvanceWindow(row.BudgetWindow, next.Last)
		if old && len(covered) > 0 {
			if err := current.save(ctx, tx, scope); err != nil {
				return err
			}
		}
		return row.save(ctx, tx, scope)
	})
}

// Keep reserved-but-unbegun units on the old generation: their lease cannot
// cross the reset, and abort will never credit the new generation. Move only
// unresolved physical risk. The original generation on each item is immutable.
func rotateBudget(ctx context.Context, tx *sql.Tx, current budgetRow, scope string, next BudgetWindow) (budgetRow, error) {
	var unbegun int64
	const carry = `scope=$1 AND dimension=$2 AND risk_generation=$3 AND covered_at=0 AND pending>0 AND
		attempt_id IN (SELECT attempt_id FROM quota_reservation WHERE state NOT IN ('reserved','aborted'))`
	args := []any{scope, current.Dimension, current.Generation}
	// Carry unitemized opening risk as well. Only positively unbegun
	// reservations can be left behind at the generation boundary.
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(pending),0) FROM quota_reservation_dimension
		WHERE scope=$1 AND dimension=$2 AND risk_generation=$3 AND covered_at=0
		  AND attempt_id IN (SELECT attempt_id FROM quota_reservation WHERE state='reserved')`, args...).Scan(&unbegun); err != nil {
		return budgetRow{}, err
	}
	if unbegun < 0 || unbegun > current.Pending {
		return budgetRow{}, ErrQuotaConflict
	}
	risk := current.Pending - unbegun
	if _, err := tx.ExecContext(ctx, `UPDATE quota_reservation_dimension SET risk_generation=$4 WHERE `+carry, append(args, next.Generation)...); err != nil {
		return budgetRow{}, err
	}
	current.Pending -= risk
	if err := current.save(ctx, tx, scope); err != nil {
		return budgetRow{}, err
	}
	if err := quotaChanged(tx.ExecContext(ctx, `UPDATE quota_window_state SET current_window=FALSE
		WHERE scope=$1 AND dimension=$2 AND generation=$3 AND current_window=TRUE`, args...)); err != nil {
		return budgetRow{}, err
	}
	w := current.BudgetWindow
	w.Generation, w.Reset, w.FreshUntil = next.Generation, next.Reset, next.FreshUntil
	w.Used, w.Pending, w.External = next.Used, risk, next.External
	start := NewBudgetWindow(w, next.Last)
	if !w.HardOnly && w.Balance < 0 {
		// Underestimation does not earn fresh positive credit at reset.
		start.Balance = w.Balance
		start.Remainder = w.Remainder
	}
	return budgetRow{BudgetWindow: start, observed: quotaNanos(next.Last)}, nil
}

// ReconcileQuota is an internal recovery path for a process that has lost
// its permit. It can settle quarantined or unknown sends from trusted usage
// evidence but cannot issue a new permit or release a live writer.
func (db *DB) ReconcileQuota(ctx context.Context, id, eventID string, actual map[string]int64) error {
	if db == nil || db.conn == nil {
		return sql.ErrConnDone
	}
	rec, err := db.reservation(ctx, db.conn, id, false)
	if err != nil {
		return budgetLookup(err)
	}
	if rec.state != quotaUnknown && rec.state != quotaIsolated && rec.state != quotaSettled {
		return ErrQuotaConflict
	}
	return db.SettleQuota(ctx, QuotaPermit{AttemptID: id, Lease: rec.lease, ExpiresAt: quotaTime(rec.until)}, eventID, actual)
}
