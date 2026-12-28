package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Per-account thresholds may further restrict a shared subject. Keep the
// recorded credit and policy independent of which credential won selection.
func checkBudgetPreview(b QuotaBudget, r QuotaReservation, now time.Time) BudgetPreview {
	p := PreviewBudget(b.Windows, r.Costs, b.Limits, now)
	if !p.Ready || len(r.Pauses) == 0 {
		return p
	}
	narrow := append([]BudgetWindow(nil), b.Windows...)
	for i, w := range narrow {
		if x := r.Pauses[w.Dimension]; x > 0 && (w.Pause == 0 || x < w.Pause) {
			narrow[i].Pause = x
		}
	}
	limited := PreviewBudget(narrow, r.Costs, b.Limits, now)
	if !limited.Ready {
		return limited
	}
	// A narrower account may not bank refill computed at the wider rate.
	// Preserve the subject's policy and carry only the lesser credit.
	for i, w := range limited.Windows {
		wide := &p.Windows[i]
		if w.Balance < wide.Balance || w.Balance == wide.Balance && w.Remainder < wide.Remainder {
			wide.Balance, wide.Remainder = w.Balance, w.Remainder
		}
	}
	return p
}

// ReserveQuota is the only operation issuing a capability. Even a caller
// repeating an identical request after a lost reply gets no second lease.
// QuotaReservationByID exposes state for reconciliation, never a capability.
func (db *DB) ReserveQuota(ctx context.Context, r QuotaReservation) (QuotaPermit, error) {
	att := r.Attempt
	if att.ID == "" || att.LogicalID == "" || len(att.LogicalID) > 200 || att.Subject == "" ||
		att.BindingVersion <= 0 || att.Ref.CredentialGeneration <= 0 || att.Model == "" || r.SourceKey == "" || r.PolicyVersion <= 0 ||
		r.Limit < 0 || !quotaText("finish:"+att.ID, att.LogicalID, att.Subject, att.Model, r.SourceKey, r.KeyModel, r.PriceVersion) {
		return QuotaPermit{}, ErrQuotaInvalid
	}
	if r.KeyModel == "" {
		r.KeyModel = att.Model
	}
	p := QuotaPermit{AttemptID: att.ID, Lease: uuid.NewString()}
	err := db.permitWrite(ctx, p.AttemptID, func(ctx context.Context, tx *sql.Tx) error {
		policy, err := db.admissionPolicy(ctx, tx, r)
		if err != nil {
			return err
		}
		auth, err := db.authorizeQuota(ctx, tx, &r)
		if err != nil {
			return err
		}
		s, err := db.budgetSnapshot(ctx, tx, att.Subject, true, &auth.binding)
		if err != nil {
			return budgetLookup(err)
		}
		now, err := db.budgetTime(ctx, tx)
		if err != nil {
			return err
		}
		s.QuotaBudget = s.ForBinding(auth.binding)
		policy.limitBudget(&s)
		if err = auth.validate(r, s.QuotaBudget, now); err != nil {
			return err
		}
		if r.Limit > 0 {
			s.Limits.Safe = min(s.Limits.Safe, r.Limit)
		}
		preview := checkBudgetPreview(s.QuotaBudget, r, now)
		if !preview.Ready {
			return ErrBudgetDenied
		}
		p.ExpiresAt = now.Add(QuotaPermitLifetime)
		auth.restrict(p.ExpiresAt)
		auth.restrictWindows(s.Windows)
		p.ExpiresAt = auth.until
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if err := quotaChanged(tx.ExecContext(ctx, `INSERT INTO quota_reservation(attempt_id,lease,subject,logical_id,state,reserved_at,lease_until,request)
			VALUES ($1,$2,$3,$4,'reserved',$5,$6,$7) ON CONFLICT DO NOTHING`, att.ID, p.Lease, att.Subject, att.LogicalID, quotaNanos(now), quotaNanos(p.ExpiresAt), string(raw))); err != nil {
			return err
		}
		if r.KeyID > 0 && len(auth.limits.ModelRequestLimits) != 0 {
			if err := modelRequestQuotaTx(ctx, tx, auth.limits, r.KeyID, att.LogicalID, r.KeyModel, r.Alias, now, att.ID, &p.ExpiresAt); err != nil {
				return err
			}
			if p.ExpiresAt.Before(auth.until) {
				if err := quotaChanged(tx.ExecContext(ctx, `UPDATE quota_reservation SET lease_until=$1 WHERE attempt_id=$2 AND state='reserved'`, quotaNanos(p.ExpiresAt), att.ID)); err != nil {
					return err
				}
			}
		}
		for _, w := range preview.Windows {
			row := s.rows[w.Dimension]
			cost := r.Costs[w.Dimension]
			scope := s.scope(w.Dimension)
			w.Pending += cost
			if !w.HardOnly {
				w.Balance -= cost
			}
			charged := AdvanceWindow(w, now)
			// Preserve per-subject configuration; global overrides are
			// applied while calculating credit, never written as a new prior.
			row.Pending, row.Balance, row.Last, row.Remainder = charged.Pending, charged.Balance, charged.Last, charged.Remainder
			if err := row.save(ctx, tx, scope); err != nil {
				return err
			}
		}
		if err := s.recordDebits(ctx, tx, r); err != nil {
			return err
		}
		return quotaChanged(tx.ExecContext(ctx, `UPDATE quota_subject_state SET active=active+1 WHERE subject=$1 AND active=$2`, att.Subject, s.Limits.Active))
	})
	if err != nil {
		return QuotaPermit{}, err
	}
	return p, nil
}

// Every dimension has already won its revision CAS. Record the corresponding
// evidence together in the same transaction, checking the full row count even
// when a trigger suppresses just one row. Keep the statement size bounded.
func (s budgetSnapshot) recordDebits(ctx context.Context, tx *sql.Tx, r QuotaReservation) error {
	const insert = `INSERT INTO quota_reservation_dimension
		(attempt_id,scope,dimension,generation,revision,reserved,pending,risk_generation) VALUES `
	for windows := s.Windows; len(windows) > 0; {
		n := min(len(windows), 12)
		var query strings.Builder
		query.WriteString(insert)
		args := make([]any, 1, n*5+1)
		args[0] = r.Attempt.ID
		for i, w := range windows[:n] {
			if i > 0 {
				query.WriteByte(',')
			}
			j := len(args)
			fmt.Fprintf(&query, "($1,$%d,$%d,$%d,$%d,$%d,$%d,$%d)", j+1, j+2, j+3, j+4, j+5, j+5, j+3)
			args = append(args, s.scope(w.Dimension), w.Dimension, w.Generation, s.rows[w.Dimension].revision, r.Costs[w.Dimension])
		}
		result, err := tx.ExecContext(ctx, query.String(), args...)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != int64(n) {
			return ErrQuotaConflict
		}
		windows = windows[n:]
	}
	return nil
}

type quotaRecord struct {
	QuotaReservation
	state, lease             string
	until, activity, written int64
}

func (db *DB) reservation(ctx context.Context, q personalReader, id string, lock bool) (quotaRecord, error) {
	var raw string
	var rec quotaRecord
	err := q.QueryRowContext(ctx, `SELECT request,state,lease,lease_until,activity_until,written_at FROM quota_reservation WHERE attempt_id=$1`+db.budgetLock(lock), id).
		Scan(&raw, &rec.state, &rec.lease, &rec.until, &rec.activity, &rec.written)
	if err != nil {
		return rec, err
	}
	if json.Unmarshal([]byte(raw), &rec.QuotaReservation) != nil || rec.Attempt.ID != id {
		return rec, ErrQuotaInvalid
	}
	return rec, nil
}

func (db *DB) QuotaReservationByID(ctx context.Context, id string) (QuotaReservation, string, error) {
	if db == nil || db.conn == nil {
		return QuotaReservation{}, "", sql.ErrConnDone
	}
	rec, err := db.reservation(ctx, db.conn, id, false)
	return rec.QuotaReservation, rec.state, err
}

func (rec quotaRecord) verify(p QuotaPermit) error {
	if p.Lease == "" || p.Lease != rec.lease || p.AttemptID != rec.Attempt.ID || rec.until != quotaNanos(p.ExpiresAt) {
		return ErrQuotaConflict
	}
	return nil
}

// SQLite's budget writer owns the writer lock before the first lookup.
// PostgreSQL must refresh the attempt after locking the subject and windows:
// another process could have begun a send or settled it during the wait.
func (db *DB) lockQuotaRecord(ctx context.Context, tx *sql.Tx, first quotaRecord, p QuotaPermit) (quotaRecord, error) {
	if db.isSQLite() {
		return first, nil
	}
	rec, err := db.reservation(ctx, tx, p.AttemptID, true)
	if err != nil {
		return quotaRecord{}, err
	}
	if rec.verify(p) != nil || rec.Attempt.Subject != first.Attempt.Subject {
		return quotaRecord{}, ErrQuotaConflict
	}
	return rec, nil
}

// Only a successful reserved -> sending CAS authorizes a write. This method
// never reissues a successful response for a previously begun reservation.
func (db *DB) BeginQuotaSend(ctx context.Context, p QuotaPermit) error {
	return db.BeginQuotaWrite(ctx, p, "", "")
}

// BeginQuotaWrite binds transport metadata that was not known at selection.
func (db *DB) BeginQuotaWrite(ctx context.Context, p QuotaPermit, transport, protocol string) error {
	if !quotaText(transport, protocol) {
		return ErrQuotaInvalid
	}
	return db.permitWrite(ctx, p.AttemptID, func(ctx context.Context, tx *sql.Tx) error {
		initial, err := db.reservation(ctx, tx, p.AttemptID, false)
		if err != nil {
			return budgetLookup(err)
		}
		if initial.verify(p) != nil || initial.state != quotaReserved {
			return ErrQuotaConflict
		}
		policy, err := db.admissionPolicy(ctx, tx, initial.QuotaReservation)
		if err != nil {
			return err
		}
		auth, err := db.authorizeQuota(ctx, tx, &initial.QuotaReservation)
		if err != nil {
			return err
		}
		s, err := db.budgetSnapshot(ctx, tx, initial.Attempt.Subject, true, &auth.binding)
		if err != nil {
			return budgetLookup(err)
		}
		rec, err := db.lockQuotaRecord(ctx, tx, initial, p)
		if err != nil {
			return err
		}
		if rec.state != quotaReserved {
			return ErrQuotaConflict
		}
		now, err := db.budgetTime(ctx, tx)
		if err != nil {
			return err
		}
		if !now.Before(p.ExpiresAt) {
			return ErrPermitExpired
		}
		s.QuotaBudget = s.ForBinding(auth.binding)
		policy.limitBudget(&s)
		if err := auth.validate(rec.QuotaReservation, s.QuotaBudget, now); err != nil {
			return err
		}
		auth.restrictWindows(s.Windows)
		if auth.until.Before(p.ExpiresAt) {
			return ErrQuotaConflict
		}
		if s.Limits.Active < 1 || s.Limits.Active > s.Limits.Safe {
			return ErrBudgetDenied
		}
		// Restore our own quoted portion in a private copy. The reserving
		// transaction already consumed it; rechecking the post-debit balance
		// directly would deny the winner of the very last unit.
		for i := range s.Windows {
			w := &s.Windows[i]
			cost := rec.Costs[w.Dimension]
			if cost <= 0 || w.Pending < cost {
				return ErrQuotaConflict
			}
			*w = AdvanceWindow(*w, now)
			w.Pending -= cost
			if !w.HardOnly {
				if w.Balance > math.MaxInt64-cost {
					return ErrQuotaInvalid
				}
				w.Balance += cost
			}
			if w.Remaining() < cost || !w.HardOnly && w.Balance < cost {
				return ErrBudgetDenied
			}
		}
		s.Limits.Active--
		if rec.Limit > 0 {
			s.Limits.Safe = min(s.Limits.Safe, rec.Limit)
		}
		if !checkBudgetPreview(s.QuotaBudget, rec.QuotaReservation, now).Ready {
			return ErrBudgetDenied
		}
		if rec.KeyID > 0 && len(auth.limits.ModelRequestLimits) != 0 {
			if err := modelRequestQuotaTx(ctx, tx, auth.limits, rec.KeyID, rec.Attempt.LogicalID, rec.KeyModel, rec.Alias, now, p.AttemptID, nil); err != nil {
				return err
			}
		}
		if transport != "" {
			if rec.Attempt.Transport != "" && rec.Attempt.Transport != transport {
				return ErrQuotaConflict
			}
			rec.Attempt.Transport = transport
		}
		if protocol != "" {
			if rec.Attempt.Protocol != "" && rec.Attempt.Protocol != protocol {
				return ErrQuotaConflict
			}
			rec.Attempt.Protocol = protocol
		}
		rec.Attempt.StartedAt = now
		raw, err := json.Marshal(rec.QuotaReservation)
		if err != nil {
			return err
		}
		return quotaChanged(tx.ExecContext(ctx, `UPDATE quota_reservation SET state='sending',began_at=$1,heartbeat=$1,activity_until=$2,request=$5
			WHERE attempt_id=$3 AND lease=$4 AND state='reserved' AND lease_until>$1`,
			quotaNanos(now), quotaNanos(now.Add(QuotaActiveLifetime)), p.AttemptID, p.Lease, string(raw)))
	})
}

func (db *DB) updateActiveQuota(ctx context.Context, p QuotaPermit, written bool) error {
	return db.permitWrite(ctx, p.AttemptID, func(ctx context.Context, tx *sql.Tx) error {
		// SQLite has already acquired the writer. Record positive evidence
		// and verify the persisted request in a single statement. A bad
		// request rolls the write back. A CAS miss still needs the normal
		// duplicate, expiry and conflict checks below. PostgreSQL needs a
		// fresh clock reading after waiting for the attempt row lock.
		if db.isSQLite() && written && p.Lease != "" {
			now, err := db.budgetTime(ctx, tx)
			if err != nil {
				return err
			}
			var raw string
			err = tx.QueryRowContext(ctx, `UPDATE quota_reservation SET written_at=$1
				WHERE attempt_id=$2 AND lease=$3 AND lease_until=$4 AND state='sending'
				AND activity_until>$1 AND written_at=0 RETURNING request`,
				quotaNanos(now), p.AttemptID, p.Lease, quotaNanos(p.ExpiresAt)).Scan(&raw)
			if err == nil {
				var request QuotaReservation
				if json.Unmarshal([]byte(raw), &request) != nil || request.Attempt.ID != p.AttemptID {
					return ErrQuotaInvalid
				}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		rec, err := db.reservation(ctx, tx, p.AttemptID, true)
		if err != nil {
			return budgetLookup(err)
		}
		if rec.verify(p) != nil || rec.state != quotaSending {
			return ErrQuotaConflict
		}
		now, err := db.budgetTime(ctx, tx)
		if err != nil {
			return err
		}
		if quotaNanos(now) >= rec.activity {
			return ErrPermitExpired
		}
		if written {
			if rec.written != 0 {
				return nil
			}
			return quotaChanged(tx.ExecContext(ctx, `UPDATE quota_reservation SET written_at=$1 WHERE attempt_id=$2 AND state='sending' AND written_at=0`, quotaNanos(now), p.AttemptID))
		}
		return quotaChanged(tx.ExecContext(ctx, `UPDATE quota_reservation SET heartbeat=$1,activity_until=$2 WHERE attempt_id=$3 AND state='sending'`,
			quotaNanos(now), quotaNanos(now.Add(QuotaActiveLifetime)), p.AttemptID))
	})
}

// MarkQuotaWritten persists positive write evidence outside transport locks.
// Missing evidence is never itself grounds for returning credit.
func (db *DB) MarkQuotaWritten(ctx context.Context, p QuotaPermit) error {
	return db.updateActiveQuota(ctx, p, true)
}

func (db *DB) RenewQuota(ctx context.Context, p QuotaPermit) error {
	return db.updateActiveQuota(ctx, p, false)
}

// AbortQuotaUnsent is for affirmative proof that this attempt did not write.
// A failure after BeginSend must otherwise use an unknown settlement.
func (db *DB) AbortQuotaUnsent(ctx context.Context, p QuotaPermit) error {
	return db.closeQuota(ctx, p, "abort:"+p.AttemptID, nil, true, false)
}

// SettleQuota is idempotent by event. Missing amounts stay reserved; explicit
// zero needs trusted no-charge evidence. A nil map preserves the full risk and
// allows one future reconciliation with a distinct settlement ID.
func (db *DB) SettleQuota(ctx context.Context, p QuotaPermit, eventID string, actual map[string]int64) error {
	return db.closeQuota(ctx, p, eventID, actual, false, false)
}

func (db *DB) settlementBudget(ctx context.Context, tx *sql.Tx, rec quotaRecord, outcome string) (budgetSnapshot, error) {
	// Unknown usage leaves every charge and its original risk generation
	// untouched. Only the active slot is released. A shared concurrency
	// dimension is also a slot, and still requires the full ordered locks.
	if outcome == quotaUnknown {
		releaseSlot := false
		for d := range rec.Costs {
			if strings.HasPrefix(d, "concurrency:") {
				releaseSlot = true
				break
			}
		}
		if !releaseSlot {
			var s budgetSnapshot
			s.Subject = rec.Attempt.Subject
			err := tx.QueryRowContext(ctx, `SELECT active FROM quota_subject_state WHERE subject=$1`+db.budgetLock(true), s.Subject).Scan(&s.Limits.Active)
			return s, err
		}
	}
	return db.budgetSnapshot(ctx, tx, rec.Attempt.Subject, true, nil)
}

func (db *DB) closeQuota(ctx context.Context, p QuotaPermit, eventID string, actual map[string]int64, abort, recovering bool) error {
	if eventID == "" || !quotaText(eventID) {
		return ErrQuotaInvalid
	}
	encoded, err := json.Marshal(actual)
	if err != nil {
		return err
	}
	outcome := quotaSettled
	if abort {
		outcome = quotaAborted
	} else if actual == nil {
		outcome = quotaUnknown
	}
	return db.permitWrite(ctx, p.AttemptID, func(ctx context.Context, tx *sql.Tx) error {
		initial, err := db.reservation(ctx, tx, p.AttemptID, false)
		if err != nil {
			return budgetLookup(err)
		}
		if err := initial.verify(p); err != nil {
			return err
		}
		s, err := db.settlementBudget(ctx, tx, initial, outcome)
		if err != nil {
			return err
		}
		rec, err := db.lockQuotaRecord(ctx, tx, initial, p)
		if err != nil {
			return err
		}
		now, err := db.budgetTime(ctx, tx)
		if err != nil {
			return err
		}
		if recovering && (rec.state != quotaReserved || now.Before(p.ExpiresAt)) {
			return nil
		}
		// A first close and its state transition commit atomically. Only
		// terminal states can be an idempotent replay. Fresh attempts still
		// have to win both uniqueness constraints at the insert below.
		if rec.state == quotaUnknown || rec.state == quotaSettled || rec.state == quotaAborted {
			var oldID, oldAmounts string
			err = tx.QueryRowContext(ctx, `SELECT attempt_id,amounts FROM quota_settlement WHERE event_id=$1 AND outcome=$2`, eventID, outcome).Scan(&oldID, &oldAmounts)
			if err == nil {
				if oldID == p.AttemptID && oldAmounts == string(encoded) {
					return nil
				}
				return ErrQuotaConflict
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if abort {
			if rec.state == quotaAborted {
				return nil
			}
			if rec.state != quotaReserved && rec.state != quotaSending || rec.written != 0 {
				return ErrQuotaConflict
			}
		} else if rec.state != quotaSending && rec.state != quotaIsolated && !(rec.state == quotaUnknown && actual != nil) {
			return ErrQuotaConflict
		}
		for d, v := range actual {
			if v < 0 || rec.Costs[d] <= 0 {
				return ErrQuotaInvalid
			}
		}
		if err := quotaChanged(tx.ExecContext(ctx, `INSERT INTO quota_settlement(event_id,attempt_id,outcome,occurred_at,amounts)
			VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, eventID, p.AttemptID, outcome, quotaNanos(now), string(encoded))); err != nil {
			return err
		}
		if abort && rec.KeyID > 0 {
			if _, err = tx.ExecContext(ctx, `DELETE FROM quota_weekly_hold WHERE attempt_id=$1`, p.AttemptID); err != nil {
				return err
			}
		}
		for _, w := range s.Windows {
			if rec.Costs[w.Dimension] <= 0 {
				continue
			}
			next, known := actual[w.Dimension]
			// Shared external concurrency, like subject activity, ends with
			// the attempt even if the monetary outcome remains unknown.
			if strings.HasPrefix(w.Dimension, "concurrency:") && w.HardOnly {
				next, known = 0, true
			}
			if !abort && !known {
				continue
			}
			if err := db.adjustQuota(ctx, tx, s, rec, w.Dimension, next, now); err != nil {
				return err
			}
		}
		if rec.state != quotaUnknown {
			if err := quotaChanged(tx.ExecContext(ctx, `UPDATE quota_subject_state SET active=active-1 WHERE subject=$1 AND active>0`, s.Subject)); err != nil {
				return err
			}
		}
		return quotaChanged(tx.ExecContext(ctx, `UPDATE quota_reservation SET state=$1,ended_at=$2 WHERE attempt_id=$3 AND state=$4`,
			outcome, quotaNanos(now), p.AttemptID, rec.state))
	})
}

func (db *DB) adjustQuota(ctx context.Context, tx *sql.Tx, s budgetSnapshot, rec quotaRecord, d string, amount int64, now time.Time) error {
	id, gen, scope := rec.Attempt.ID, rec.Generations[d], s.scope(d)
	var prev, covered int64
	var risk string
	if err := tx.QueryRowContext(ctx, `SELECT pending,risk_generation,covered_at FROM quota_reservation_dimension
		WHERE attempt_id=$1 AND scope=$2 AND dimension=$3 AND generation=$4`+db.budgetLock(true), id, scope, d, gen).Scan(&prev, &risk, &covered); err != nil {
		return err
	}
	if covered != 0 {
		return nil
	}
	row := s.rows[d]
	if risk != row.Generation {
		// A reservation that was never begun is not carried over the reset.
		var err error
		row, err = db.budgetRow(ctx, tx, scope, d, risk, true)
		if err != nil {
			return err
		}
	}
	row.BudgetWindow = AdvanceWindow(row.BudgetWindow, now)
	delta := amount - prev
	if row.Pending < prev || delta > 0 && row.Pending > math.MaxInt64-delta {
		return ErrQuotaInvalid
	}
	row.Pending += delta
	if !row.HardOnly && (gen == risk || delta > 0) {
		if delta > 0 && row.Balance < math.MinInt64+delta || delta < 0 && row.Balance > math.MaxInt64+delta {
			return ErrQuotaInvalid
		}
		row.Balance -= delta
	}
	row.BudgetWindow = AdvanceWindow(row.BudgetWindow, now)
	if err := row.save(ctx, tx, scope); err != nil {
		return err
	}
	return quotaChanged(tx.ExecContext(ctx, `UPDATE quota_reservation_dimension SET pending=$1 WHERE attempt_id=$2 AND scope=$3 AND dimension=$4 AND generation=$5 AND covered_at=0`, amount, id, scope, d, gen))
}

const quotaExpiryScan = `SELECT attempt_id,lease,lease_until,state FROM quota_reservation WHERE
	(state='reserved' AND lease_until<=$1) OR (state='sending' AND activity_until<=$1)
	ORDER BY attempt_id LIMIT $2`

// RecoverQuota can safely undo expired reservations. Loss of an active lease
// instead quarantines the slot and full risk until explicit reconciliation.
// The database clock is re-read in each CAS to fence late heartbeats.
func (db *DB) RecoverQuota(ctx context.Context, limit int) error {
	if db == nil || db.conn == nil {
		return sql.ErrConnDone
	}
	if limit <= 0 || limit > 1000 {
		return ErrQuotaInvalid
	}
	var expired []QuotaPermit
	err := db.budgetWrite(ctx, func(tx *sql.Tx) error {
		expired = nil
		now, err := db.budgetTime(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, quotaExpiryScan, quotaNanos(now), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		var isolate []string
		for rows.Next() {
			var p QuotaPermit
			var until int64
			var state string
			if err := rows.Scan(&p.AttemptID, &p.Lease, &until, &state); err != nil {
				return err
			}
			p.ExpiresAt = quotaTime(until)
			if state == quotaSending {
				isolate = append(isolate, p.AttemptID)
			} else {
				expired = append(expired, p)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range isolate {
			if _, err := tx.ExecContext(ctx, `UPDATE quota_reservation SET state='isolated' WHERE attempt_id=$1 AND state='sending' AND activity_until<=$2`, id, quotaNanos(now)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// One corrupt row must not strand the remaining healthy reservations.
	var failures []error
	for _, p := range expired {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := db.closeQuota(ctx, p, "abort:"+p.AttemptID, nil, true, true); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
