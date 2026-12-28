package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Every table uses at most six parameters per row. Split window details
// separately: one dispatch can affect up to three windows. The queue stays
// bounded independently of this per-transaction limit.
const QuotaShadowBatchLimit = 160

// The timestamp belongs to a particular dispatch. Resolving once per source
// would misattribute requests on opposite sides of a rebind.
type QuotaBindingLookup struct {
	SourceKey string
	At        time.Time
}

type QuotaStartSnapshot struct {
	Binding QuotaBinding
	Windows map[string]QuotaWindow
}

// quotaValues generates only placeholders. SQLite's positional ? avoids a
// named parameter lookup per value. PG needs explicit types for VALUES in CTEs.
func (db *DB) quotaValues(rows int, casts ...string) string {
	vars := dbPlaceholders(db.isSQLite(), 1, rows*len(casts))
	var b strings.Builder
	for i, param := range vars {
		if i > 0 {
			b.WriteByte(',')
		}
		col := i % len(casts)
		if col == 0 {
			b.WriteByte('(')
		}
		b.WriteString(param)
		if casts[col] != "" && !db.isSQLite() {
			b.WriteString("::")
			b.WriteString(casts[col])
		}
		if col == len(casts)-1 {
			b.WriteByte(')')
		}
	}
	return b.String()
}

// QuotaStartSnapshots reads the same half-open history as QuotaBindingAt.
// No lookup, including a negative lookup, is cached across batches.
func (db *DB) QuotaStartSnapshots(ctx context.Context, keys []QuotaBindingLookup) ([]QuotaStartSnapshot, error) {
	if len(keys) == 0 || len(keys) > QuotaShadowBatchLimit {
		return nil, ErrQuotaInvalid
	}
	args := make([]any, 0, 3*len(keys))
	for i, k := range keys {
		args = append(args, i, k.SourceKey, quotaNanos(k.At))
	}
	rows, err := db.conn.QueryContext(ctx, `WITH requests(idx,source_key,at_ns) AS (VALUES `+db.quotaValues(len(keys), "integer", "text", "bigint")+`)
        SELECT r.idx,b.version,b.source,b.registration_id,b.identity_ref,b.workspace,b.subject,
               b.basis,b.scope,b.app_scope,b.windows,b.valid_from,b.valid_until,h.window_name,h.snapshot
        FROM requests r JOIN quota_subject_binding b ON b.source_key=r.source_key
          AND b.valid_from<=r.at_ns AND (b.valid_until=0 OR b.valid_until>r.at_ns)
        LEFT JOIN quota_shadow_window h ON h.subject=b.subject`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	snapshots := make([]QuotaStartSnapshot, len(keys))
	for rows.Next() {
		var i int
		var b QuotaBinding
		var from, until int64
		var windows string
		var name, snapshot sql.NullString
		if err := rows.Scan(&i, &b.Version, &b.Source, &b.RegistrationID, &b.Identity, &b.Workspace, &b.Subject,
			&b.Basis, &b.Scope, &b.AppScope, &windows, &from, &until, &name, &snapshot); err != nil {
			return nil, err
		}
		s := &snapshots[i]
		if s.Binding.Version > b.Version {
			continue
		}
		if s.Binding.Version != b.Version {
			b.SourceKey = keys[i].SourceKey
			b.ValidFrom, b.ValidUntil = quotaTime(from), quotaTime(until)
			if json.Unmarshal([]byte(windows), &b.Windows) != nil {
				return nil, ErrQuotaInvalid
			}
			*s = QuotaStartSnapshot{Binding: b, Windows: make(map[string]QuotaWindow)}
		}
		if name.Valid && slices.Contains(s.Binding.Windows, name.String) {
			var w QuotaWindow
			if json.Unmarshal([]byte(snapshot.String), &w) != nil {
				return nil, ErrQuotaInvalid
			}
			s.Windows[name.String] = w
		}
	}
	return snapshots, rows.Err()
}

// QuotaShadowEvent is one immutable queued operation. A dispatch and its
// pending windows must always commit together, including on individual retry.
type QuotaShadowEvent struct {
	Demand  *QuotaDemand
	Start   *QuotaAttempt
	Windows []QuotaPending
	Finish  *QuotaCompletion
}

type quotaShadowBatch struct {
	demands, starts, windows, finishes []any
	subjects                           []string
	finishIDs, existingIDs             []any
	completions                        map[string]*QuotaCompletion
}

func (b *quotaShadowBatch) prepare(events []QuotaShadowEvent) error {
	if len(events) < 1 || len(events) > QuotaShadowBatchLimit {
		return ErrQuotaInvalid
	}
	starts := make(map[string]string)
	b.completions = make(map[string]*QuotaCompletion)
	for _, e := range events {
		switch {
		case e.Demand != nil && e.Start == nil && e.Finish == nil && len(e.Windows) == 0:
			d := e.Demand
			if !d.valid() {
				return ErrQuotaInvalid
			}
			b.demands = append(b.demands, d.LogicalID, d.Model, d.Effort, d.Task, d.InputBucket, quotaNanos(d.ArrivedAt))
		case e.Start != nil && e.Demand == nil && e.Finish == nil:
			a := e.Start
			// Do not move a finish ahead of its required dispatch or open
			// a window on a replay. These cases use the ordered single path.
			if starts[a.ID] != "" || b.completions[a.ID] != nil {
				return ErrQuotaConflict
			}
			if len(e.Windows) > 3 {
				return ErrQuotaInvalid
			}
			raw, err := a.dispatchJSON(e.Windows)
			if err != nil {
				return err
			}
			starts[a.ID] = raw
			if a.Subject != "" {
				b.subjects = append(b.subjects, a.Subject)
			}
			b.starts = append(b.starts, a.ID, a.LogicalID, a.Subject, quotaNanos(a.StartedAt), raw)
			for _, w := range e.Windows {
				b.windows = append(b.windows, a.ID, a.Subject, w.Window, w.Generation, w.EstimatedPP, w.EstimatedPP)
			}
		case e.Finish != nil && e.Demand == nil && e.Start == nil && len(e.Windows) == 0:
			c := *e.Finish
			raw, err := c.completionJSON()
			if err != nil {
				return err
			}
			if c.Version != 1 || c.Outcome == "unsent" || len(c.CostsPP) > 0 || b.completions[c.ID] != nil {
				return ErrQuotaConflict
			}
			if dispatch, ok := starts[c.ID]; !ok {
				b.existingIDs = append(b.existingIDs, c.ID)
			} else if !c.matchesDispatch(dispatch) {
				return ErrQuotaInvalid
			}
			b.completions[c.ID] = e.Finish
			b.finishIDs = append(b.finishIDs, c.ID)
			b.finishes = append(b.finishes, c.ID, quotaNanos(c.FinishedAt), c.Outcome, raw)
		default:
			return ErrQuotaInvalid
		}
	}
	return nil
}

// TryQuotaShadowBatch groups independent rows by table. An unexpected version,
// replay or missing dispatch aborts the entire transaction. The observer then
// uses the original idempotent methods in FIFO order with the same snapshots.
func (db *DB) TryQuotaShadowBatch(ctx context.Context, events []QuotaShadowEvent) error {
	var b quotaShadowBatch
	if err := b.prepare(events); err != nil {
		return err
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if len(b.existingIDs) > 0 {
			if err := db.matchQuotaDispatches(ctx, tx, &b); err != nil {
				return err
			}
		}
		if !db.isSQLite() && len(b.subjects) > 0 {
			if err := db.lockQuotaSubjects(ctx, tx, b.subjects); err != nil {
				return err
			}
		}
		if n := len(b.demands) / 6; n > 0 {
			_, err := tx.ExecContext(ctx, `INSERT INTO quota_demand(logical_id,model,effort,task,input_bucket,arrived_at)
                VALUES `+db.quotaValues(n, "", "", "", "", "", "")+` ON CONFLICT(logical_id) DO NOTHING`, b.demands...)
			if err != nil {
				return err
			}
		}
		if n := len(b.starts) / 5; n > 0 {
			res, err := tx.ExecContext(ctx, `INSERT INTO quota_attempt(attempt_id,logical_id,subject,started_at,dispatch)
                VALUES `+db.quotaValues(n, "", "", "", "", "")+` ON CONFLICT(attempt_id) DO NOTHING`, b.starts...)
			if err := quotaBatchChanged(n, res, err); err != nil {
				return err
			}
		}
		for len(b.windows) > 0 {
			n := min(len(b.windows)/6, QuotaShadowBatchLimit)
			res, err := tx.ExecContext(ctx, `INSERT INTO quota_attempt_window(attempt_id,subject,window_name,generation,estimated_pp,pending_pp)
                VALUES `+db.quotaValues(n, "", "", "", "", "", ""), b.windows[:6*n]...)
			if err := quotaBatchChanged(n, res, err); err != nil {
				return err
			}
			b.windows = b.windows[6*n:]
		}
		if n := len(b.finishIDs); n > 0 {
			// Only first, non-refunding completions reach this statement.
			// The conditional update also serializes unmapped corrections.
			res, err := tx.ExecContext(ctx, `WITH finished(id,at_ns,outcome,raw) AS (VALUES `+db.quotaValues(n, "text", "bigint", "text", "text")+`)
                UPDATE quota_attempt AS a SET finished_at=f.at_ns,event_version=1,outcome=f.outcome,completion=f.raw
                FROM finished f WHERE a.attempt_id=f.id AND a.started_at<=f.at_ns AND a.event_version=0 AND a.outcome=''`, b.finishes...)
			if err := quotaBatchChanged(n, res, err); err != nil {
				return err
			}
			ids := strings.Join(dbPlaceholders(db.isSQLite(), 1, n), ",")
			_, err = tx.ExecContext(ctx, `UPDATE quota_attempt_window SET event_version=1,
                pending_pp=CASE WHEN covered_version>0 THEN 0 ELSE pending_pp END WHERE attempt_id IN (`+ids+")", b.finishIDs...)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func quotaBatchChanged(n int, res sql.Result, err error) error {
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err == nil && rows != int64(n) {
		return ErrQuotaConflict
	}
	return err
}

// Dispatch identity and protocol are immutable. The version guard at UPDATE
// handles a concurrent completion between this lookup and subject locking.
func (db *DB) matchQuotaDispatches(ctx context.Context, tx *sql.Tx, b *quotaShadowBatch) error {
	ids := strings.Join(dbPlaceholders(db.isSQLite(), 1, len(b.existingIDs)), ",")
	rows, err := tx.QueryContext(ctx, `SELECT attempt_id,subject,dispatch FROM quota_attempt WHERE attempt_id IN (`+ids+")", b.existingIDs...)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var id, subject, dispatch string
		if err := rows.Scan(&id, &subject, &dispatch); err != nil {
			return err
		}
		if !b.completions[id].matchesDispatch(dispatch) {
			return ErrQuotaInvalid
		}
		if subject != "" {
			b.subjects = append(b.subjects, subject)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != len(b.existingIDs) {
		return sql.ErrNoRows
	}
	return nil
}

// Use the same durable lock rows as lockQuota and a consistent order across
// processes, even when independent observers receive events in reverse order.
func (db *DB) lockQuotaSubjects(ctx context.Context, tx *sql.Tx, subjects []string) error {
	slices.Sort(subjects)
	subjects = slices.Compact(subjects)
	args := make([]any, len(subjects))
	for i, s := range subjects {
		args[i] = s
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO quota_shadow_lock(kind,ref)
        SELECT 'subject',v.ref FROM (VALUES `+db.quotaValues(len(args), "text")+`) AS v(ref)
        ORDER BY v.ref COLLATE "C" ON CONFLICT DO NOTHING`, args...)
	if err != nil {
		return err
	}
	ids := strings.Join(dbPlaceholders(false, 1, len(args)), ",")
	res, err := tx.ExecContext(ctx, `SELECT ref FROM quota_shadow_lock WHERE kind='subject' AND ref IN (`+ids+`)
        ORDER BY ref COLLATE "C" FOR UPDATE`, args...)
	return quotaBatchChanged(len(args), res, err)
}
