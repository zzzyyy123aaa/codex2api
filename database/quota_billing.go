package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"time"
)

// ID is the immutable provider event/line ID, scoped to a billing subject
// and platform, never a downstream key. Amount counts 1/Scale of Unit.
// For example 1500000 at USD scale 1000000 is USD 1.50.
type QuotaBill struct {
	ID, Subject, Platform, Product, Model, Unit, Batch, PriceVersion, Tier string
	AttemptID, BillingScope                                                string
	Amount, InputTokens, CachedTokens, OutputTokens, RouteVersion, Scale   int64
	OccurredAt, ExpiresAt                                                  time.Time
	External                                                               bool
	// A derived whole-attempt line retains the evidence, including unknown
	// quantities irrelevant to its rate card. External lines remain separate.
	Usage             *QuotaUsage `json:",omitempty"`
	CompletionVersion int64       `json:",omitempty"`
}

type QuotaBalance struct {
	Subject, Unit, Batch, Source string
	Scale                        int64
	// Unknown and a verified zero balance are distinct.
	Balance       *int64
	At, ExpiresAt time.Time
}

func (b QuotaBalance) LiveAt(now time.Time, maxAge time.Duration) bool {
	return b.Balance != nil && b.Source == "provider" && maxAge > 0 && !b.At.IsZero() &&
		!now.Before(b.At) && now.Sub(b.At) <= maxAge && (b.ExpiresAt.IsZero() || now.Before(b.ExpiresAt))
}

func quotaUnit(unit string) bool {
	switch unit {
	case "CNY", "USD", "credits", "pp":
		return true
	}
	return false
}

// Historical attempt IDs already live in details. Indexing the same expression
// on each driver also protects pre-upgrade lines without rewriting history.
func (db *DB) quotaBillAttemptExpr() string {
	if db.isSQLite() {
		return "json_extract(details, '$.AttemptID')"
	}
	return "(details::json ->> 'AttemptID')"
}

// The caller holds the subject writer lock (SQLite serializes writers).
// A different event ID must not charge the same complete attempt twice.
func (db *DB) checkPricedAttempt(ctx context.Context, tx *sql.Tx, b QuotaBill) error {
	if b.External || b.AttemptID == "" || b.CompletionVersion <= 0 || b.Usage == nil || !b.Usage.Valid() || !b.Usage.ModelReported {
		return ErrQuotaInvalid
	}
	var dispatch, completion string
	if err := tx.QueryRowContext(ctx, `SELECT dispatch,completion FROM quota_attempt
		WHERE attempt_id=$1 AND subject=$2 AND event_version=$3 AND outcome='billed'`,
		b.AttemptID, b.Subject, b.CompletionVersion).Scan(&dispatch, &completion); err != nil {
		if err == sql.ErrNoRows {
			return ErrQuotaConflict
		}
		return err
	}
	var a QuotaAttempt
	if json.Unmarshal([]byte(dispatch), &a) != nil || a.Ref.Source != "provider" ||
		a.Ref.Platform != b.Platform || a.Ref.Product != b.Product || a.Ref.BillingScope != b.BillingScope ||
		a.RouteVersion != b.RouteVersion || a.Protocol != "" && a.Protocol != b.Usage.Protocol {
		return ErrQuotaConflict
	}
	var c QuotaCompletion
	if json.Unmarshal([]byte(completion), &c) != nil || !c.validUsage() || c.Usage == nil || *c.Usage != *b.Usage ||
		c.Model != b.Model || !c.FinishedAt.Equal(b.OccurredAt) || c.InputTokens != b.InputTokens ||
		c.OutputTokens != b.OutputTokens || c.CachedTokens != b.CachedTokens {
		return ErrQuotaConflict
	}
	var duplicate bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM quota_bill
		WHERE subject=$1 AND platform=$2 AND external_charge=FALSE AND `+db.quotaBillAttemptExpr()+`=$3 AND event_id<>$4)`,
		b.Subject, b.Platform, b.AttemptID, b.ID).Scan(&duplicate)
	if err != nil {
		return err
	}
	if duplicate {
		return ErrQuotaConflict
	}
	return nil
}

func (db *DB) RecordQuotaBill(ctx context.Context, b QuotaBill) error {
	if !quotaUnit(b.Unit) || b.Scale <= 0 || b.ID == "" || b.Subject == "" || b.Platform == "" || b.OccurredAt.IsZero() ||
		b.Amount < 0 || b.InputTokens < 0 || b.CachedTokens < 0 || b.OutputTokens < 0 || b.RouteVersion < 0 ||
		!quotaText(b.ID, b.Subject, b.Platform, b.Product, b.Model, b.Batch, b.PriceVersion, b.Tier, b.AttemptID, b.BillingScope) {
		return ErrQuotaInvalid
	}
	b.OccurredAt, b.ExpiresAt = b.OccurredAt.UTC(), b.ExpiresAt.UTC()
	raw, err := json.Marshal(b)
	if err != nil {
		return ErrQuotaInvalid
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if b.Usage != nil || b.CompletionVersion != 0 || b.AttemptID != "" && !b.External {
			if err := db.lockQuota(ctx, tx, "subject", b.Subject); err != nil {
				return err
			}
			if err := db.checkPricedAttempt(ctx, tx, b); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO quota_bill(subject,platform,event_id,unit,amount,scale,batch,occurred_at,expires_at,external_charge,details)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`,
			b.Subject, b.Platform, b.ID, b.Unit, b.Amount, b.Scale, b.Batch, quotaNanos(b.OccurredAt), quotaNanos(b.ExpiresAt), b.External, string(raw))
		if err = quotaChanged(res, err); err != ErrQuotaConflict {
			return err
		}
		// Identical redelivery is a no-op. Never silently turn a change to
		// the amount, denomination, or accounting scope into a second line.
		var saved string
		if err = tx.QueryRowContext(ctx, `SELECT details FROM quota_bill WHERE subject=$1 AND platform=$2 AND event_id=$3`, b.Subject, b.Platform, b.ID).Scan(&saved); err != nil {
			return err
		}
		if saved != string(raw) {
			return ErrQuotaConflict
		}
		return nil
	})
}

func (db *DB) QuotaBills(ctx context.Context, subject, unit string) ([]QuotaBill, error) {
	if !quotaUnit(unit) || subject == "" {
		return nil, ErrQuotaInvalid
	}
	rows, err := db.conn.QueryContext(ctx, `SELECT details FROM quota_bill WHERE subject=$1 AND unit=$2
        ORDER BY occurred_at,platform,event_id`, subject, unit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaBill
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var b QuotaBill
		if json.Unmarshal([]byte(raw), &b) != nil {
			return nil, ErrQuotaInvalid
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Totals are only meaningful within the same unit, precision and wallet
// batch. External charges remain distinct from gateway-attributable costs.
type QuotaBillTotal struct {
	Unit, Batch   string
	Scale, Amount int64
	External      bool
}

func (db *DB) QuotaBillTotals(ctx context.Context, subject string) ([]QuotaBillTotal, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT unit,batch,scale,external_charge,amount FROM quota_bill WHERE subject=$1
        ORDER BY unit,batch,scale,external_charge`, subject)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var totals []QuotaBillTotal
	for rows.Next() {
		var b QuotaBillTotal
		if err = rows.Scan(&b.Unit, &b.Batch, &b.Scale, &b.External, &b.Amount); err != nil {
			return nil, err
		}
		if len(totals) > 0 {
			t := &totals[len(totals)-1]
			if t.Unit == b.Unit && t.Batch == b.Batch && t.Scale == b.Scale && t.External == b.External {
				if b.Amount > math.MaxInt64-t.Amount {
					return nil, ErrQuotaInvalid
				}
				t.Amount += b.Amount
				continue
			}
		}
		totals = append(totals, b)
	}
	return totals, rows.Err()
}

func (db *DB) RecordQuotaBalance(ctx context.Context, b QuotaBalance) error {
	if !quotaUnit(b.Unit) || b.Subject == "" || b.Source == "" || b.Scale <= 0 || b.At.IsZero() ||
		!quotaText(b.Subject, b.Batch, b.Source) {
		return ErrQuotaInvalid
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO quota_balance(subject,unit,batch,balance,scale,observed_at,expires_at,source)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`,
			b.Subject, b.Unit, b.Batch, b.Balance, b.Scale, quotaNanos(b.At), quotaNanos(b.ExpiresAt), b.Source)
		if err = quotaChanged(res, err); err != ErrQuotaConflict {
			return err
		}
		old, err := quotaBalanceAt(ctx, tx, b.Subject, b.Unit, b.Batch, b.At)
		if err != nil {
			return err
		}
		if old.Scale != b.Scale || old.Source != b.Source || !old.ExpiresAt.Equal(b.ExpiresAt) ||
			(old.Balance == nil) != (b.Balance == nil) || (old.Balance != nil && *old.Balance != *b.Balance) {
			return ErrQuotaConflict
		}
		return nil
	})
}

func (db *DB) QuotaBalanceAt(ctx context.Context, subject, unit, batch string, at time.Time) (QuotaBalance, error) {
	return quotaBalanceAt(ctx, db.conn, subject, unit, batch, at)
}

type quotaReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func quotaBalanceAt(ctx context.Context, q quotaReader, subject, unit, batch string, at time.Time) (QuotaBalance, error) {
	var observed, expires int64
	b := QuotaBalance{Subject: subject, Unit: unit, Batch: batch}
	err := q.QueryRowContext(ctx, `SELECT balance,scale,observed_at,expires_at,source FROM quota_balance
        WHERE subject=$1 AND unit=$2 AND batch=$3 AND observed_at<=$4 ORDER BY observed_at DESC LIMIT 1`,
		subject, unit, batch, quotaNanos(at)).Scan(&b.Balance, &b.Scale, &observed, &expires, &b.Source)
	b.At, b.ExpiresAt = quotaTime(observed), quotaTime(expires)
	return b, err
}
