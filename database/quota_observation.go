package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// QuotaAdvisory is a read-only indication for one subject. It never starts a
// probe, blocks an attempt or infers a new period from the wall clock.
type QuotaAdvisory struct {
	Subject              string
	ProbeDue, WouldPause bool
}

func (db *DB) QuotaAdvisories(ctx context.Context, now time.Time, maxAge time.Duration) ([]QuotaAdvisory, error) {
	if now.IsZero() || maxAge <= 0 {
		return nil, ErrQuotaInvalid
	}
	// Only the current window head can request a probe. Unresolved attempts,
	// including unpriced and prior-generation ones, remain visible until
	// covered or positively identified as unsent. One statement gives both
	// signals a consistent snapshot without holding the subject writer lock.
	// Visit only the next subject in quota_shadow_pending, then stop at its
	// first eligible attempt (quota_attempt_subject). Joining every pending
	// window to every dispatch on the minute tick can starve the consumer.
	rows, err := db.conn.QueryContext(ctx, `WITH RECURSIVE actors(subject) AS (
			SELECT MIN(subject) FROM quota_attempt_window WHERE covered_version=0
			UNION ALL
			SELECT (SELECT MIN(w.subject) FROM quota_attempt_window w
			        WHERE w.covered_version=0 AND w.subject>s.subject)
			FROM actors s WHERE s.subject IS NOT NULL
		)
		SELECT subject, MAX(probe_due), MAX(would_pause)
		FROM (
			SELECT h.subject, 1 AS probe_due, 0 AS would_pause
			FROM quota_shadow_window h
			JOIN quota_window_observation o ON o.subject=h.subject AND o.window_name=h.window_name AND o.version=h.version
			WHERE o.reset_at<=$1
			UNION ALL
			SELECT s.subject, 0, 1 FROM actors s
			WHERE s.subject IS NOT NULL AND EXISTS (
				SELECT 1 FROM quota_attempt a WHERE a.subject=s.subject AND a.started_at<=$2
				  AND a.shadow AND a.outcome<>'unsent' AND EXISTS (
					SELECT 1 FROM quota_attempt_window w WHERE w.attempt_id=a.attempt_id
						AND w.shadow AND w.covered_version=0
				  )
			)
		) AS signals GROUP BY subject ORDER BY subject`, quotaNanos(now), quotaNanos(now.Add(-maxAge)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []QuotaAdvisory
	for rows.Next() {
		var a QuotaAdvisory
		var probe, pause int
		if err = rows.Scan(&a.Subject, &probe, &pause); err != nil {
			return nil, err
		}
		a.ProbeDue, a.WouldPause = probe != 0, pause != 0
		result = append(result, a)
	}
	return result, rows.Err()
}

func (db *DB) QuotaWindowState(ctx context.Context, subject, window string) (QuotaWindow, error) {
	var snap string
	var w QuotaWindow
	err := db.conn.QueryRowContext(ctx, `SELECT snapshot FROM quota_shadow_window WHERE subject=$1 AND window_name=$2`, subject, window).Scan(&snap)
	if err != nil {
		return w, err
	}
	if json.Unmarshal([]byte(snap), &w) != nil {
		return QuotaWindow{}, ErrQuotaInvalid
	}
	return w, nil
}

// ReconcileWindow atomically advances U, saves the estimator and tombstones
// covered P. Dispatches and completions serialize on the same subject row.
// Coverage is never inferred from a high-water mark or arrival order alone.
func (db *DB) ReconcileWindow(ctx context.Context, next QuotaWindow, expectedVersion int64, coveredIDs []string) error {
	if next.Subject == "" || next.Window == "" || next.Source == "" || next.DedupKey == "" ||
		next.Generation <= 0 || next.Version <= 0 || expectedVersion < 0 ||
		next.ObservedAt.IsZero() || next.ReceivedAt.IsZero() || !next.ResetAt.After(next.ObservedAt) || next.Period <= 0 ||
		next.Sequence < 0 || next.Confidence <= 0 ||
		!quotaPositive(next.UsedPP) || next.UsedPP > 100 || !quotaPositive(next.Confidence) || next.Confidence > 1 ||
		!quotaText(next.Subject, next.Window, next.Source, next.DedupKey, next.Coverage) ||
		(len(coveredIDs) > 0 && next.Coverage != "explicit" && next.Coverage != "calibrated") {
		return ErrQuotaInvalid
	}
	if next.Version != expectedVersion+1 {
		return ErrQuotaConflict
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return ErrQuotaInvalid
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := db.lockQuota(ctx, tx, "subject", next.Subject); err != nil {
			return err
		}
		var version int64
		var prev string
		err := tx.QueryRowContext(ctx, `SELECT version,snapshot FROM quota_shadow_window WHERE subject=$1 AND window_name=$2`,
			next.Subject, next.Window).Scan(&version, &prev)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if version == next.Version && prev == string(raw) {
			return nil
		}
		if version != expectedVersion {
			return ErrQuotaConflict
		}
		if version > 0 {
			var w QuotaWindow
			if json.Unmarshal([]byte(prev), &w) != nil {
				return ErrQuotaInvalid
			}
			// A larger generation alone cannot reset U. A sample must be from
			// after the old boundary, including the start of an overlapping probe.
			if next.Generation < w.Generation || next.ObservedAt.Before(w.ObservedAt) {
				return ErrQuotaConflict
			}
			if next.Generation == w.Generation {
				if !next.ResetAt.Equal(w.ResetAt) || next.Period != w.Period || next.UsedPP < w.UsedPP || next.Sequence < w.Sequence {
					return ErrQuotaConflict
				}
			} else if next.ObservedAt.Before(w.ResetAt) || (!next.ProbeStartedAt.IsZero() && next.ProbeStartedAt.Before(w.ResetAt)) {
				return ErrQuotaConflict
			}
			if next.Coverage == "calibrated" && (w.Generation != next.Generation || w.UsedPP != next.UsedPP) {
				return ErrQuotaConflict
			}
		}
		if len(coveredIDs) > 0 && next.Coverage == "calibrated" {
			if version == 0 || next.StableSince.IsZero() || !next.StableSince.Before(next.ObservedAt) {
				return ErrQuotaConflict
			}
			// Recheck after locking. Another instance may have dispatched
			// or completed a request since the caller decided it was idle.
			var busy bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM quota_attempt_window w
                JOIN quota_attempt a ON w.attempt_id=a.attempt_id
                WHERE w.subject=$1 AND w.window_name=$2 AND w.generation=$3 AND a.outcome<>'unsent'
                AND (a.finished_at=0 OR a.finished_at>$4))`,
				next.Subject, next.Window, next.Generation, quotaNanos(next.StableSince)).Scan(&busy)
			if err != nil {
				return err
			}
			if busy {
				return ErrQuotaConflict
			}
		}
		if err = quotaChanged(tx.ExecContext(ctx, `INSERT INTO quota_window_observation(subject,window_name,generation,version,source,
            dedup_key,seq,observed_at,received_at,probe_started,reset_at,period_ns,used_pp,confidence,coverage,stable_since)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) ON CONFLICT DO NOTHING`,
			next.Subject, next.Window, next.Generation, next.Version, next.Source, next.DedupKey, next.Sequence, quotaNanos(next.ObservedAt),
			quotaNanos(next.ReceivedAt), quotaNanos(next.ProbeStartedAt), quotaNanos(next.ResetAt), int64(next.Period), next.UsedPP,
			next.Confidence, next.Coverage, quotaNanos(next.StableSince))); err != nil {
			return err
		}
		if err = quotaChanged(tx.ExecContext(ctx, `INSERT INTO quota_shadow_window(subject,window_name,generation,version,snapshot)
            VALUES($1,$2,$3,$4,$5) ON CONFLICT(subject,window_name) DO UPDATE SET generation=excluded.generation,
            version=excluded.version,snapshot=excluded.snapshot WHERE quota_shadow_window.version=$6`,
			next.Subject, next.Window, next.Generation, next.Version, string(raw), expectedVersion)); err != nil {
			return err
		}
		if err = saveQuotaProfiles(ctx, tx, next); err != nil {
			return err
		}
		return coverQuotaAttempts(ctx, tx, next, coveredIDs)
	})
}

// A completion received later still sees covered_version, even when its
// corrected completion cost exceeds the original estimate. Restrict every
// update to the exact window and generation. Unknown IDs create no rows.
func coverQuotaAttempts(ctx context.Context, tx *sql.Tx, w QuotaWindow, ids []string) error {
	for len(ids) > 0 {
		chunk := ids[:min(len(ids), 256)]
		ids = ids[len(chunk):]
		args := []any{w.Version, w.Subject, w.Window, w.Generation, quotaNanos(w.ObservedAt)}
		params := make([]string, len(chunk))
		for i, id := range chunk {
			if id == "" || !quotaText(id) {
				return ErrQuotaInvalid
			}
			if w.CoverageVersions != nil {
				version, ok := w.CoverageVersions[id]
				if !ok || version < 0 {
					return ErrQuotaInvalid
				}
				params[i] = fmt.Sprintf("($%d,CAST($%d AS BIGINT))", len(args)+1, len(args)+2)
				args = append(args, id, version)
			} else {
				params[i] = fmt.Sprintf("$%d", len(args)+1)
				args = append(args, id)
			}
		}
		// A newer completion can change the model/class while the caller
		// computes an estimator. Roll back the snapshot and *all* coverage
		// when one of the event versions used by that computation changed.
		predicate := "attempt_id IN ("
		if w.CoverageVersions != nil {
			predicate = "(attempt_id,event_version) IN (VALUES "
		}
		res, err := tx.ExecContext(ctx, `UPDATE quota_attempt_window SET covered_version=$1,pending_pp=0
            WHERE subject=$2 AND window_name=$3 AND generation=$4 AND covered_version=0
            AND attempt_id IN (SELECT attempt_id FROM quota_attempt WHERE started_at<=$5 AND outcome<>'unsent' AND `+
			predicate+strings.Join(params, ",")+`))`, args...)
		if err != nil {
			return err
		}
		if w.CoverageVersions != nil {
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != int64(len(chunk)) {
				return ErrQuotaConflict
			}
		}
	}
	return nil
}

func saveQuotaProfiles(ctx context.Context, tx *sql.Tx, w QuotaWindow) error {
	for _, p := range w.Profiles {
		c := p.Class
		if p.Samples < 0 || !quotaPositive(p.MeanPP) || !quotaPositive(p.HighPP) || !quotaPositive(p.Confidence) || p.Confidence > 1 ||
			!quotaText(c.Plan, c.Model, c.Effort, c.Task) {
			return ErrQuotaInvalid
		}
		if err := quotaChanged(tx.ExecContext(ctx, `INSERT INTO quota_cost_profile(subject,window_name,plan_type,model,effort,task,
            input_bucket,mean_pp,high_pp,samples,confidence,updated_at,version)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
            ON CONFLICT(subject,window_name,plan_type,model,effort,task,input_bucket) DO UPDATE SET
            mean_pp=excluded.mean_pp,high_pp=excluded.high_pp,samples=excluded.samples,confidence=excluded.confidence,
            updated_at=excluded.updated_at,version=excluded.version WHERE quota_cost_profile.version<excluded.version`,
			w.Subject, w.Window, c.Plan, c.Model, c.Effort, c.Task, c.InputBucket, p.MeanPP, p.HighPP, p.Samples, p.Confidence,
			quotaNanos(p.UpdatedAt), w.Version)); err != nil {
			return err
		}
	}
	return nil
}
