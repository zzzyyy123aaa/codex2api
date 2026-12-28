package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// BindQuotaSubject preserves the previous half-open validity interval. An
// old completion resolves through its dispatch record, never a current mapping.
func (db *DB) BindQuotaSubject(ctx context.Context, b QuotaBinding, expectedVersion int64) error {
	if b.SourceKey == "" || b.Source == "" || b.ValidFrom.IsZero() || expectedVersion < 0 ||
		(!b.ValidUntil.IsZero() && !b.ValidUntil.After(b.ValidFrom)) ||
		!quotaText(b.SourceKey, b.Source, b.RegistrationID, b.Identity, b.Workspace, b.Subject, b.Scope, b.AppScope, b.Basis) ||
		!quotaText(b.Windows...) {
		return ErrQuotaInvalid
	}
	if b.Version != 0 && b.Version != expectedVersion+1 {
		return ErrQuotaConflict
	}
	win, err := json.Marshal(b.Windows)
	if err != nil {
		return ErrQuotaInvalid
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.lockQuota(ctx, tx, "binding", b.SourceKey); err != nil {
			return err
		}
		var version, from, until int64
		err := tx.QueryRowContext(ctx, `SELECT version,valid_from,valid_until FROM quota_subject_binding
            WHERE source_key=$1 ORDER BY version DESC LIMIT 1`, b.SourceKey).Scan(&version, &from, &until)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		start := quotaNanos(b.ValidFrom)
		if version != expectedVersion || (version > 0 && start < from) {
			return ErrQuotaConflict
		}
		if version > 0 && (until == 0 || until > start) {
			if err = quotaChanged(tx.ExecContext(ctx, `UPDATE quota_subject_binding SET valid_until=$1
                WHERE source_key=$2 AND version=$3`, start, b.SourceKey, version)); err != nil {
				return err
			}
		}
		return quotaChanged(tx.ExecContext(ctx, `INSERT INTO quota_subject_binding(source_key,version,source,registration_id,
            identity_ref,workspace,subject,basis,scope,app_scope,windows,valid_from,valid_until)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT DO NOTHING`,
			b.SourceKey, version+1, b.Source, b.RegistrationID, b.Identity, b.Workspace, b.Subject, b.Basis, b.Scope, b.AppScope,
			string(win), start, quotaNanos(b.ValidUntil)))
	})
}

func (db *DB) QuotaBindingAt(ctx context.Context, sourceKey string, at time.Time) (QuotaBinding, error) {
	b := QuotaBinding{SourceKey: sourceKey}
	var from, until int64
	var win string
	err := db.conn.QueryRowContext(ctx, `SELECT version,source,registration_id,identity_ref,workspace,subject,basis,scope,app_scope,windows,
        valid_from,valid_until FROM quota_subject_binding WHERE source_key=$1 AND valid_from<=$2 AND
        (valid_until=0 OR valid_until>$2) ORDER BY version DESC LIMIT 1`, sourceKey, quotaNanos(at)).
		Scan(&b.Version, &b.Source, &b.RegistrationID, &b.Identity, &b.Workspace, &b.Subject, &b.Basis, &b.Scope, &b.AppScope, &win, &from, &until)
	if err != nil {
		return QuotaBinding{}, err
	}
	b.ValidFrom, b.ValidUntil = quotaTime(from), quotaTime(until)
	if json.Unmarshal([]byte(win), &b.Windows) != nil {
		return QuotaBinding{}, ErrQuotaInvalid
	}
	return b, nil
}

func (d QuotaDemand) valid() bool {
	return d.LogicalID != "" && !d.ArrivedAt.IsZero() && quotaText(d.LogicalID, d.Model, d.Task, d.Effort)
}

func (db *DB) RecordQuotaDemand(ctx context.Context, d QuotaDemand) error {
	if !d.valid() {
		return ErrQuotaInvalid
	}
	return db.withSQLiteWriteLock(ctx, func() error {
		_, err := db.conn.ExecContext(ctx, `INSERT INTO quota_demand(logical_id,model,effort,task,input_bucket,arrived_at)
            VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(logical_id) DO NOTHING`,
			d.LogicalID, d.Model, d.Effort, d.Task, d.InputBucket, quotaNanos(d.ArrivedAt))
		return err
	})
}

func (db *DB) QuotaDemandByID(ctx context.Context, id string) (QuotaDemand, error) {
	d := QuotaDemand{LogicalID: id}
	var when int64
	err := db.conn.QueryRowContext(ctx, `SELECT model,effort,task,input_bucket,arrived_at FROM quota_demand WHERE logical_id=$1`, id).
		Scan(&d.Model, &d.Effort, &d.Task, &d.InputBucket, &when)
	d.ArrivedAt = quotaTime(when)
	return d, err
}

func (a QuotaAttempt) dispatchJSON(windows []QuotaPending) (string, error) {
	if a.ID == "" || a.LogicalID == "" || a.StartedAt.IsZero() || a.ResourceVersion < 0 ||
		(a.Protocol != "" && !validQuotaProtocol(a.Protocol)) || !quotaText(a.ID, a.LogicalID, a.Plan, a.Model, a.Effort, a.Task, a.Subject,
		a.Transport, a.AppScope, a.Ref.Source, a.Ref.RegistrationID, a.Ref.Platform, a.Ref.Product, a.Ref.BillingScope, a.Ref.Identity, a.Ref.Workspace) {
		return "", ErrQuotaInvalid
	}
	seen := map[string]bool{}
	for _, w := range windows {
		if w.Window == "" || seen[w.Window] || w.Generation <= 0 || !quotaText(w.Window) || !quotaPositive(w.EstimatedPP) ||
			a.Subject == "" || (w.AttemptID != "" && w.AttemptID != a.ID) || (w.Subject != "" && w.Subject != a.Subject) {
			return "", ErrQuotaInvalid
		}
		seen[w.Window] = true
	}
	a.StartedAt = a.StartedAt.UTC()
	raw, err := json.Marshal(a)
	if err != nil {
		return "", ErrQuotaInvalid
	}
	return string(raw), nil
}

func (db *DB) StartQuotaAttempt(ctx context.Context, a QuotaAttempt, windows []QuotaPending) error {
	raw, err := a.dispatchJSON(windows)
	if err != nil {
		return err
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if a.Subject != "" {
			if err := db.lockQuota(ctx, tx, "subject", a.Subject); err != nil {
				return err
			}
		}
		err := quotaChanged(tx.ExecContext(ctx, `INSERT INTO quota_attempt(attempt_id,logical_id,subject,started_at,dispatch)
            VALUES($1,$2,$3,$4,$5) ON CONFLICT(attempt_id) DO NOTHING`, a.ID, a.LogicalID, a.Subject, quotaNanos(a.StartedAt), raw))
		if err == ErrQuotaConflict {
			var saved string
			if err := tx.QueryRowContext(ctx, `SELECT dispatch FROM quota_attempt WHERE attempt_id=$1`, a.ID).Scan(&saved); err != nil {
				return err
			}
			if saved != raw {
				return ErrQuotaConflict
			}
			return nil // A retry must never reopen or reassign a pending window.
		}
		if err != nil {
			return err
		}
		for _, w := range windows {
			_, err = tx.ExecContext(ctx, `INSERT INTO quota_attempt_window(attempt_id,subject,window_name,generation,estimated_pp,pending_pp)
                VALUES($1,$2,$3,$4,$5,$6)`, a.ID, a.Subject, w.Window, w.Generation, w.EstimatedPP, w.EstimatedPP)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (db *DB) QuotaAttemptByID(ctx context.Context, id string) (QuotaAttempt, QuotaCompletion, error) {
	var start, finish string
	var a QuotaAttempt
	var c QuotaCompletion
	err := db.conn.QueryRowContext(ctx, `SELECT dispatch,completion FROM quota_attempt WHERE attempt_id=$1`, id).Scan(&start, &finish)
	if err != nil {
		return a, c, err
	}
	if json.Unmarshal([]byte(start), &a) != nil || (finish != "" && json.Unmarshal([]byte(finish), &c) != nil) {
		return QuotaAttempt{}, QuotaCompletion{}, ErrQuotaInvalid
	}
	return a, c, nil
}

func (c *QuotaCompletion) completionJSON() (string, error) {
	if c.Version == 0 {
		c.Version = 1
	}
	if c.ID == "" || c.Version < 1 || c.FinishedAt.IsZero() || c.InputTokens < 0 || c.CachedTokens < 0 ||
		c.OutputTokens < 0 || c.ReasoningTokens < 0 || !c.validUsage() || !quotaText(c.ID, c.Model, c.Result) ||
		(c.Outcome != "unsent" && c.Outcome != "possible" && c.Outcome != "billed") {
		return "", ErrQuotaInvalid
	}
	for window, cost := range c.CostsPP {
		if window == "" || !quotaText(window) || !quotaPositive(cost) {
			return "", ErrQuotaInvalid
		}
	}
	c.FinishedAt = c.FinishedAt.UTC()
	raw, err := json.Marshal(c)
	if err != nil {
		return "", ErrQuotaInvalid
	}
	return string(raw), nil
}

func (c QuotaCompletion) matchesDispatch(dispatch string) bool {
	if c.Usage == nil {
		return true
	}
	var a QuotaAttempt
	return json.Unmarshal([]byte(dispatch), &a) == nil && (a.Protocol == "" || a.Protocol == c.Usage.Protocol)
}

// FinishQuotaAttempt only replaces P when a corrected positive estimate for
// this exact window exists. A missing or zero estimate cannot undo dispatch.
func (db *DB) FinishQuotaAttempt(ctx context.Context, c QuotaCompletion) error {
	raw, err := c.completionJSON()
	if err != nil {
		return err
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		var subject string
		if err := tx.QueryRowContext(ctx, `SELECT subject FROM quota_attempt WHERE attempt_id=$1`, c.ID).Scan(&subject); err != nil {
			return err
		}
		q := `SELECT event_version,outcome,completion,started_at,dispatch FROM quota_attempt WHERE attempt_id=$1`
		if subject != "" {
			if err := db.lockQuota(ctx, tx, "subject", subject); err != nil {
				return err
			}
		} else if !db.isSQLite() {
			// Unmapped requests have no P and must not contend on a shared
			// empty subject. Serialize corrections only on the attempt itself.
			q += " FOR UPDATE"
		}
		var version, started int64
		var outcome, saved, dispatch string
		if err := tx.QueryRowContext(ctx, q, c.ID).Scan(&version, &outcome, &saved, &started, &dispatch); err != nil {
			return err
		}
		if quotaNanos(c.FinishedAt) < started {
			return ErrQuotaInvalid
		}
		if version > c.Version || (version == c.Version && saved == raw) {
			return nil
		}
		if version == c.Version || outcome == "unsent" || (outcome == "billed" && c.Outcome != "billed") {
			return ErrQuotaConflict
		}
		if !c.matchesDispatch(dispatch) {
			return ErrQuotaInvalid
		}

		if c.Outcome == "unsent" {
			var covered bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM quota_attempt_window WHERE attempt_id=$1 AND covered_version>0)`, c.ID).Scan(&covered); err != nil {
				return err
			}
			if covered {
				return ErrQuotaConflict
			}
		}
		if err := quotaChanged(tx.ExecContext(ctx, `UPDATE quota_attempt SET finished_at=$1,event_version=$2,outcome=$3,completion=$4
            WHERE attempt_id=$5 AND event_version=$6`, quotaNanos(c.FinishedAt), c.Version, c.Outcome, raw, c.ID, version)); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `UPDATE quota_attempt_window SET event_version=$1,
            pending_pp=CASE WHEN covered_version>0 OR $2='unsent' THEN 0 ELSE pending_pp END WHERE attempt_id=$3`,
			c.Version, c.Outcome, c.ID); err != nil {
			return err
		}
		if c.Outcome == "unsent" {
			return nil
		}
		for window, cost := range c.CostsPP {
			if cost == 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE quota_attempt_window SET completed_pp=$1,
                pending_pp=CASE WHEN covered_version>0 THEN 0 ELSE CAST($2 AS DOUBLE PRECISION) END WHERE attempt_id=$3 AND window_name=$4`,
				cost, cost, c.ID, window); err != nil {
				return err
			}
		}
		return nil
	})
}

func (db *DB) QuotaPendingFor(ctx context.Context, subject, window string) ([]QuotaPending, error) {
	return db.quotaAttempts(ctx, `w.subject=$1 AND w.window_name=$2 AND w.covered_version=0 AND a.outcome<>'unsent'`, subject, window)
}

func (db *DB) QuotaAttemptWindows(ctx context.Context, id string) ([]QuotaPending, error) {
	return db.quotaAttempts(ctx, `a.attempt_id=$1`, id)
}

func (db *DB) quotaAttempts(ctx context.Context, where string, args ...any) ([]QuotaPending, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT w.subject,w.window_name,w.generation,w.estimated_pp,
        w.completed_pp,w.pending_pp,w.covered_version,w.event_version,a.dispatch,a.completion
        FROM quota_attempt_window w JOIN quota_attempt a ON a.attempt_id=w.attempt_id WHERE `+where+
		` ORDER BY a.started_at,w.attempt_id,w.window_name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var windows []QuotaPending
	for rows.Next() {
		var w QuotaPending
		var covered int64
		var dispatch, completion string
		if err = rows.Scan(&w.Subject, &w.Window, &w.Generation, &w.EstimatedPP, &w.CompletedPP, &w.PendingPP, &covered, &w.Version, &dispatch, &completion); err != nil {
			return nil, err
		}
		var a QuotaAttempt
		var c QuotaCompletion
		if json.Unmarshal([]byte(dispatch), &a) != nil || (completion != "" && json.Unmarshal([]byte(completion), &c) != nil) {
			return nil, ErrQuotaInvalid
		}
		w.Covered, w.Class, w.StartedAt, w.AttemptID = covered != 0, a.Class(), a.StartedAt, a.ID
		w.FinishedAt, w.Outcome = c.FinishedAt, c.Outcome
		w.ModelReported = c.Usage != nil && c.Usage.ModelReported && c.Model != "" && c.validUsage()
		if c.Usage != nil && !c.Usage.ModelReported {
			// A compatible presentation may repeat the requested model.
			// It is not evidence of the model used for this interval.
			w.Class.Model = ""
		} else if c.Model != "" {
			w.Class.Model = c.Model
		}
		windows = append(windows, w)
	}
	return windows, rows.Err()
}
