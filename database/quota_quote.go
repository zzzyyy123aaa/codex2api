package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// QuotaQuoteSnapshot reads the live debit, policy and shadow estimates in
// one statement for locally scoped windows. The returned values are only a
// proposal. ReserveQuota and BeginQuotaWrite still lock and reauthorize it.
func (db *DB) QuotaQuoteSnapshot(ctx context.Context, b QuotaBinding) (QuotaBudget, map[string]QuotaWindow, error) {
	if db == nil || db.conn == nil {
		return QuotaBudget{}, nil, sql.ErrConnDone
	}
	const q = `SELECT s.config,s.policy_version,s.active,p.payload,p.version,
 w.dimension,w.generation,w.snapshot,w.observed_at,h.snapshot
 FROM quota_subject_state s JOIN quota_policy p ON p.id=1
 LEFT JOIN quota_window_state w ON w.scope=$2 AND w.current_window=TRUE
 LEFT JOIN quota_shadow_window h ON h.subject=s.subject AND h.window_name=w.dimension
 WHERE s.subject=$1`
	rows, err := db.conn.QueryContext(ctx, q, b.Subject, "subject:"+b.Subject)
	if err != nil {
		return QuotaBudget{}, nil, err
	}
	defer rows.Close()

	var cfg budgetConfig
	var policy QuotaPolicy
	type entry struct {
		gen, raw, shadow sql.NullString
		observed         sql.NullInt64
	}
	var live map[string]entry
	var result QuotaBudget
	for rows.Next() {
		var config, raw string
		var dim sql.NullString
		var version int64
		var active int
		var item entry
		if err := rows.Scan(&config, &result.PolicyVersion, &active, &raw, &version, &dim, &item.gen, &item.raw, &item.observed, &item.shadow); err != nil {
			return QuotaBudget{}, nil, err
		}
		if live == nil {
			if json.Unmarshal([]byte(config), &cfg) != nil || len(cfg.Dimensions) == 0 || json.Unmarshal([]byte(raw), &policy) != nil || policy.Version != version {
				return QuotaBudget{}, nil, ErrQuotaInvalid
			}
			if len(cfg.Shared) > 0 {
				// Wallet/project dimensions can live under different scopes. Release
				// the reader first, including on single-connection in-memory stores.
				if err := rows.Close(); err != nil {
					return QuotaBudget{}, nil, err
				}
				return db.sharedQuoteSnapshot(ctx, b)
			}
			result.Subject = b.Subject
			result.Limits = cfg.Limits
			result.Limits.Active = active
			result.Shared = cfg.Shared
			live = make(map[string]entry, len(cfg.Dimensions))
		}
		if dim.Valid {
			live[dim.String] = item
		}
	}
	if err := rows.Err(); err != nil {
		return QuotaBudget{}, nil, err
	}
	if live == nil {
		return QuotaBudget{}, nil, sql.ErrNoRows
	}
	result.Windows = make([]BudgetWindow, 0, len(cfg.Dimensions))
	estimates := make(map[string]QuotaWindow, len(cfg.Dimensions))
	applies := policy.AllowsSubject(b.Subject)
	for _, dim := range cfg.Dimensions {
		item, ok := live[dim]
		if !ok {
			return QuotaBudget{}, nil, sql.ErrNoRows
		}
		var w BudgetWindow
		if !item.observed.Valid || json.Unmarshal([]byte(item.raw.String), &w) != nil || w.Dimension != dim || w.Generation == "" || w.Generation != item.gen.String {
			return QuotaBudget{}, nil, ErrQuotaInvalid
		}
		if applies {
			w = policy.LimitWindow(w, quotaTime(item.observed.Int64))
		}
		result.Windows = append(result.Windows, w)
		if !w.HardOnly && b.appliesToBudgetDimension(dim) && item.shadow.Valid {
			var estimate QuotaWindow
			if json.Unmarshal([]byte(item.shadow.String), &estimate) != nil {
				return QuotaBudget{}, nil, ErrQuotaInvalid
			}
			estimates[dim] = estimate
		}
	}
	return result.ForBinding(b), estimates, nil
}

func (db *DB) sharedQuoteSnapshot(ctx context.Context, b QuotaBinding) (QuotaBudget, map[string]QuotaWindow, error) {
	budget, err := db.QuotaBudget(ctx, b.Subject)
	if err != nil {
		return QuotaBudget{}, nil, err
	}
	budget = budget.ForBinding(b)
	estimates := make(map[string]QuotaWindow)
	for _, w := range budget.Windows {
		if w.HardOnly {
			continue
		}
		est, err := db.QuotaWindowState(ctx, b.Subject, w.Dimension)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return QuotaBudget{}, nil, err
		}
		estimates[w.Dimension] = est
	}
	return budget, estimates, nil
}
