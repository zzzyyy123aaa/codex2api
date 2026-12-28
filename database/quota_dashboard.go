package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// QuotaLiveRow is internal to the admin projection. Never serialize a row:
// it also carries the opaque workspace and billing identities.
type QuotaLiveRow struct {
	Previous      map[string]QuotaClose
	Binding       QuotaBinding
	Budget        QuotaBudget
	Shadow        map[string]QuotaWindow
	Observed      map[string]time.Time
	Oldest        time.Time
	ShadowPending map[string]float64
}

func quotaList(values []string) (string, []any) {
	parts := make([]string, len(values))
	args := make([]any, len(values))
	for i, v := range values {
		parts[i] = fmt.Sprintf("$%d", i+1)
		args[i] = v
	}
	return "(" + strings.Join(parts, ",") + ")", args
}

// One read snapshot and a fixed number of statements per visible page.
// No queue reservation, cache touch, probe or budget reconciliation.
func (db *DB) QuotaLiveRows(ctx context.Context, refs map[string]QuotaRef, expected int64) (map[int64]QuotaLiveRow, time.Time, error) {
	out := map[int64]QuotaLiveRow{}
	if len(refs) == 0 {
		return out, time.Now().UTC(), nil
	}
	if len(refs) > 500 {
		return nil, time.Time{}, ErrQuotaInvalid
	}
	tx, err := db.quotaPlanSnapshot(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer tx.Rollback()
	// Do not label a newer budget with the stale policy of a lagging node.
	policy, err := readQuotaPolicy(ctx, tx, "")
	if err != nil {
		return nil, time.Time{}, err
	}
	if policy.Version != expected {
		return nil, time.Time{}, ErrQuotaPolicyVersion
	}
	now, err := db.budgetTime(ctx, tx)
	if err != nil {
		return nil, time.Time{}, err
	}
	read := func(q string, args []any, scan func(*sql.Rows) error) error {
		rows, e := tx.QueryContext(ctx, q, args...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			if e = scan(rows); e != nil {
				return e
			}
		}
		return rows.Err()
	}
	keys := make([]string, 0, len(refs))
	for k := range refs {
		keys = append(keys, k)
	}
	in, args := quotaList(keys)
	subjects := []string{}
	type projection struct {
		QuotaLiveRow
		dims []string
	}
	data := map[string]*projection{}
	bindings := map[int64]QuotaBinding{}
	seen := map[string]bool{}
	// Resolve only active native identities. Never join personal registrations
	// or recover mappings using an email, a group, or just an account ID.
	err = read(`SELECT source_key,version,identity_ref,workspace,subject,windows FROM quota_subject_binding WHERE source='legacy' AND registration_id='' AND source_key IN `+in+
		fmt.Sprintf(" AND valid_from<=$%d AND (valid_until=0 OR valid_until>$%d) ORDER BY version DESC", len(args)+1, len(args)+1),
		append(args, quotaNanos(now)), func(r *sql.Rows) error {
			b := QuotaBinding{Source: "legacy"}
			var raw string
			if e := r.Scan(&b.SourceKey, &b.Version, &b.Identity, &b.Workspace, &b.Subject, &raw); e != nil {
				return e
			}
			if seen[b.SourceKey] {
				return ErrQuotaConflict
			}
			seen[b.SourceKey] = true
			ref := refs[b.SourceKey]
			if ref.Source != "legacy" || ref.Platform != "codex" || ref.AccountID <= 0 || ref.Identity == "" || ref.Workspace == "" || ref.Identity != b.Identity || ref.Workspace != b.Workspace || b.Subject == "" {
				return nil
			}
			if _, ok := bindings[ref.AccountID]; ok {
				return ErrQuotaConflict
			}
			if json.Unmarshal([]byte(raw), &b.Windows) != nil {
				return ErrQuotaInvalid
			}
			bindings[ref.AccountID] = b
			if data[b.Subject] == nil {
				data[b.Subject] = &projection{QuotaLiveRow: QuotaLiveRow{Shadow: map[string]QuotaWindow{}, Observed: map[string]time.Time{}, ShadowPending: map[string]float64{}, Previous: map[string]QuotaClose{}}}
				subjects = append(subjects, b.Subject)
			}
			return nil
		})
	if err != nil || len(subjects) == 0 {
		return out, now, err
	}
	in, args = quotaList(subjects)
	scopes := map[string]bool{}
	err = read("SELECT subject,policy_version,active,config FROM quota_subject_state WHERE subject IN "+in, args, func(r *sql.Rows) error {
		var b QuotaBudget
		var raw string
		var cfg budgetConfig
		var active int
		if e := r.Scan(&b.Subject, &b.PolicyVersion, &active, &raw); e != nil {
			return e
		}
		if json.Unmarshal([]byte(raw), &cfg) != nil || len(cfg.Dimensions) == 0 {
			return ErrQuotaInvalid
		}
		b.Shared, b.Limits = cfg.Shared, cfg.Limits
		b.Limits.Active = active
		for _, d := range cfg.Dimensions {
			scopes[b.scope(d)] = true
		}
		data[b.Subject].dims = cfg.Dimensions
		data[b.Subject].Budget = b
		return nil
	})
	if err != nil {
		return nil, now, err
	}
	type pair struct{ scope, dim string }
	windows := map[pair]budgetRow{}
	keys = nil
	for k := range scopes {
		keys = append(keys, k)
	}
	for chunk := range slices.Chunk(keys, 500) {
		clause, bindings := quotaList(chunk)
		err = read("SELECT scope,dimension,observed_at,snapshot FROM quota_window_state WHERE current_window=TRUE AND scope IN "+clause, bindings, func(r *sql.Rows) error {
			var k pair
			var raw string
			var w budgetRow
			if e := r.Scan(&k.scope, &k.dim, &w.observed, &raw); e != nil {
				return e
			}
			if json.Unmarshal([]byte(raw), &w.BudgetWindow) != nil || w.Dimension != k.dim || !validBudgetWindow(w.BudgetWindow) {
				return ErrQuotaInvalid
			}
			windows[k] = w
			return nil
		})
		if err != nil {
			return nil, now, err
		}
	}
	err = read("SELECT subject,window_name,snapshot FROM quota_shadow_window WHERE subject IN "+in, args, func(r *sql.Rows) error {
		var subject, dim, raw string
		var w QuotaWindow
		if e := r.Scan(&subject, &dim, &raw); e != nil {
			return e
		}
		if json.Unmarshal([]byte(raw), &w) != nil || w.Subject != subject || w.Window != dim {
			return ErrQuotaInvalid
		}
		data[subject].Shadow[dim] = w
		return nil
	})
	if err != nil {
		return nil, now, err
	}
	err = read(`SELECT w.subject,w.window_name,SUM(w.pending_pp),MIN(a.started_at)
 FROM quota_attempt_window w JOIN quota_attempt a ON a.attempt_id=w.attempt_id
 JOIN quota_shadow_window s ON s.subject=w.subject AND s.window_name=w.window_name AND s.generation=w.generation
 WHERE w.covered_version=0 AND w.shadow AND a.shadow AND a.outcome<>'unsent' AND w.subject IN `+in+" GROUP BY w.subject,w.window_name", args, func(r *sql.Rows) error {
		var subject, dim string
		var pp float64
		var at int64
		if e := r.Scan(&subject, &dim, &pp, &at); e != nil {
			return e
		}
		row := data[subject]
		row.ShadowPending[dim] = pp
		if row.Oldest.IsZero() || quotaTime(at).Before(row.Oldest) {
			row.Oldest = quotaTime(at)
		}
		return nil
	})
	if err != nil {
		return nil, now, err
	}
	err = read(`SELECT a.subject,MIN(a.reserved_at) FROM quota_reservation a
 JOIN quota_reservation_dimension d ON a.attempt_id=d.attempt_id
 WHERE d.pending>0 AND d.covered_at=0 AND a.subject IN `+in+" GROUP BY a.subject", args, func(r *sql.Rows) error {
		var subject string
		var at int64
		if e := r.Scan(&subject, &at); e != nil {
			return e
		}
		row := data[subject]
		if row.Oldest.IsZero() || quotaTime(at).Before(row.Oldest) {
			row.Oldest = quotaTime(at)
		}
		return nil
	})
	if err != nil {
		return nil, now, err
	}
	err = read(`SELECT subject,window_name,used_pp,reset_at,observed_at FROM
 (SELECT subject,window_name,used_pp,reset_at,observed_at,
 ROW_NUMBER() OVER(PARTITION BY subject,window_name ORDER BY reset_at DESC,version DESC) AS rn
 FROM quota_window_observation WHERE subject IN `+in+fmt.Sprintf(" AND reset_at<=$%d AND observed_at>=$%d) x WHERE rn=1", len(args)+1, len(args)+2), append(args, quotaNanos(now), quotaNanos(now.Add(-8*24*time.Hour))), func(r *sql.Rows) error {
		var subject, dim string
		var pp float64
		var reset, at int64
		if e := r.Scan(&subject, &dim, &pp, &reset, &at); e != nil {
			return e
		}
		data[subject].Previous[dim] = QuotaClose{pp, quotaTime(reset), quotaTime(at)}
		return nil
	})
	if err != nil {
		return nil, now, err
	}
	for id, b := range bindings {
		entry := data[b.Subject]
		row := entry.QuotaLiveRow
		row.Binding = b
		for _, d := range entry.dims {
			if !b.appliesToBudgetDimension(d) {
				continue
			}
			w, ok := windows[pair{row.Budget.scope(d), d}]
			if !ok {
				row.Budget = QuotaBudget{}
				break
			}
			row.Budget.Windows = append(row.Budget.Windows, w.BudgetWindow)
			row.Observed[d] = quotaTime(w.observed)
		}
		row.Budget = row.Budget.ForBinding(b)
		out[id] = row
	}
	return out, now, nil
}

// The active ten-minute plan normally has no completed hour. Compare the
// most recent mature plan on the same policy instead, using its original clock.
func (db *DB) LastQuotaPlanError(ctx context.Context, pool string, policy int64, now time.Time, managed bool) (*QuotaPlanArrivalError, error) {
	var version int64
	var raw []byte
	err := db.conn.QueryRowContext(ctx, "SELECT version,payload FROM quota_plan WHERE pool=$1 AND policy_version=$2 AND input_at<=$3 AND input_at>$4 ORDER BY version DESC LIMIT 1", pool, policy, quotaNanos(now.Add(-time.Hour)), quotaNanos(now.Add(-24*time.Hour))).Scan(&version, &raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var source struct{ Managed bool }
	if json.Unmarshal(raw, &source) != nil || source.Managed != managed {
		return nil, nil
	}
	hours, err := db.QuotaPlanArrivalErrors(ctx, pool, version)
	if err != nil || len(hours) == 0 {
		return nil, err
	}
	return &hours[0], nil
}

type QuotaClose struct {
	Used            float64
	Reset, Observed time.Time
}
type QuotaChannelSample struct {
	Platform string
	Duration time.Duration
	Success  bool
}

func (db *DB) QuotaChannelSamples(ctx context.Context, now time.Time) ([]QuotaChannelSample, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT dispatch,completion,started_at,finished_at FROM quota_attempt WHERE started_at >= $1 AND finished_at<=$2 AND finished_at>=started_at AND outcome<>'unsent' ORDER BY started_at DESC,attempt_id LIMIT 2000`, quotaNanos(now.Add(-time.Hour)), quotaNanos(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaChannelSample
	for rows.Next() {
		var d, c string
		var from, to int64
		var attempt QuotaAttempt
		var completion QuotaCompletion
		if err := rows.Scan(&d, &c, &from, &to); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(d), &attempt) != nil || json.Unmarshal([]byte(c), &completion) != nil || attempt.Ref.Source == "personal" {
			continue
		}
		out = append(out, QuotaChannelSample{attempt.Ref.Platform, time.Duration(to - from), completion.Result == "completed"})
	}
	return out, rows.Err()
}

type QuotaActivity struct {
	Sent    int64 `json:"sent"`
	Success int64 `json:"success"`
	Timeout int64 `json:"timeout"`
	Unknown int64 `json:"unknown"`
}

// Counts physical write events and logical turn outcomes separately.
// Missing evidence remains unknown. Scope never includes a private session.
func (db *DB) QuotaActivitySince(ctx context.Context, pool string, from, to time.Time) (QuotaActivity, error) {
	var a QuotaActivity
	var events int64
	if !from.Before(to) || to.Sub(from) > 24*time.Hour {
		return a, ErrQuotaInvalid
	}
	err := db.conn.QueryRowContext(ctx, `SELECT
 COUNT(*), COUNT(CASE WHEN e.kind='write' THEN 1 END),
 COUNT(CASE WHEN e.kind='end' AND e.outcome='done' THEN 1 END),
 COUNT(CASE WHEN e.kind='end' AND e.outcome='timeout' THEN 1 END),
 COUNT(CASE WHEN e.kind='finish' AND e.outcome='possible' AND NOT EXISTS(
 SELECT 1 FROM quota_demand_bucket w WHERE w.pool=e.pool AND w.logical_ref=e.logical_ref AND w.event_ref=e.event_ref AND w.kind='write') THEN 1 END)
 FROM quota_demand_bucket e JOIN quota_demand_bucket a ON a.pool=e.pool AND a.logical_ref=e.logical_ref AND a.kind='arrival'
 WHERE e.pool=$1 AND e.at_ns>=$2 AND e.at_ns<$3 AND a.scope NOT LIKE 'personal:%'`, pool, quotaNanos(from), quotaNanos(to)).Scan(&events, &a.Sent, &a.Success, &a.Timeout, &a.Unknown)
	if err == nil && events == 0 {
		return a, sql.ErrNoRows
	}
	return a, err
}
