package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Zero leaves the optional period unchanged. The original paid limit
// remains a hard ceiling on every spend window, including shared limits.
func (t ProviderTarget) ValidSpendLimits() bool {
	// Dashboard amounts round-trip through JSON numbers and JS. A rounded
	// integer must never silently widen an administrator's paid ceiling.
	return t.PaidLimitMinor >= 0 && t.PaidLimitMinor <= 1<<53-1 && t.DailyLimitMinor >= 0 && t.MonthlyLimitMinor >= 0 &&
		t.DailyLimitMinor <= t.PaidLimitMinor && t.MonthlyLimitMinor <= t.PaidLimitMinor &&
		(t.MonthlyLimitMinor == 0 || t.DailyLimitMinor <= t.MonthlyLimitMinor)
}

func (t ProviderTarget) AllowsSpendWindows(ws []BudgetWindow) bool {
	if !t.ValidSpendLimits() {
		return false
	}
	day, month := t.DailyLimitMinor == 0, t.MonthlyLimitMinor == 0
	prefix := "spend:" + t.Currency + ":"
	for _, w := range ws {
		if !strings.HasPrefix(w.Dimension, "spend:") {
			continue
		}
		if !strings.HasPrefix(w.Dimension, prefix) || w.Target > t.PaidLimitMinor {
			return false
		}
		switch strings.TrimPrefix(w.Dimension, prefix) {
		case "day":
			if t.DailyLimitMinor > 0 && w.Target > t.DailyLimitMinor {
				return false
			}
			day = true
		case "month":
			if t.MonthlyLimitMinor > 0 && w.Target > t.MonthlyLimitMinor {
				return false
			}
			month = true
		}
	}
	return day && month
}

func (db *DB) migrateProviderDashboard(ctx context.Context) error {
	id := "BIGSERIAL PRIMARY KEY"
	if db.isSQLite() {
		id = "INTEGER PRIMARY KEY"
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`CREATE TABLE IF NOT EXISTS provider_audit (seq ` + id + `,at_ns BIGINT NOT NULL,action TEXT NOT NULL,account_id BIGINT NOT NULL,key_id BIGINT NOT NULL,version BIGINT NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS provider_model_history (account_id BIGINT NOT NULL,version BIGINT NOT NULL,models TEXT NOT NULL,PRIMARY KEY(account_id,version))`,
			`CREATE TABLE IF NOT EXISTS provider_price_head (platform TEXT NOT NULL,product TEXT NOT NULL,model TEXT NOT NULL,unit TEXT NOT NULL,version BIGINT NOT NULL,PRIMARY KEY(platform,product,model,unit))`,
			`CREATE TABLE IF NOT EXISTS provider_price_card (seq ` + id + `,platform TEXT NOT NULL,product TEXT NOT NULL,model TEXT NOT NULL,unit TEXT NOT NULL,version BIGINT NOT NULL,
 valid_from BIGINT NOT NULL,valid_until BIGINT NOT NULL,verified BOOLEAN NOT NULL,card TEXT NOT NULL, UNIQUE(platform,product,model,unit,version))`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
}

type ProviderAuditEvent struct {
	At        time.Time `json:"at"`
	Action    string    `json:"action"`
	AccountID int64     `json:"account_id"`
	KeyID     int64     `json:"key_id"`
	Version   int64     `json:"version"`
}

// Allowlisted actions and identifiers only. Never include a request,
// billing scope, alias, price source, or untrusted SQL error.
func (db *DB) auditProvider(ctx context.Context, tx *sql.Tx, action string, accountID, keyID, version int64) error {
	at, err := db.budgetTime(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO provider_audit(at_ns,action,account_id,key_id,version) VALUES($1,$2,$3,$4,$5)`, quotaNanos(at), action, accountID, keyID, version)
	return err
}

func (db *DB) ProviderAudit(ctx context.Context, limit, offset int) ([]ProviderAuditEvent, int, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT at_ns,action,account_id,key_id,version,COUNT(*) OVER() FROM provider_audit ORDER BY seq DESC LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []ProviderAuditEvent{}
	var total int
	for rows.Next() {
		var v ProviderAuditEvent
		var at int64
		if err := rows.Scan(&at, &v.Action, &v.AccountID, &v.KeyID, &v.Version, &total); err != nil {
			return nil, 0, err
		}
		v.At = quotaTime(at).UTC()
		out = append(out, v)
	}
	return out, total, rows.Err()
}

func saveProviderModels(ctx context.Context, tx *sql.Tx, id, version int64, models []ProviderModel) error {
	raw, err := json.Marshal(models)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO provider_model_history(account_id,version,models) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, id, version, string(raw))
	return err
}

// Also preserve the pre-upgrade catalog on the first edit.
func archiveProviderModels(ctx context.Context, tx *sql.Tx, r ProviderResource) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT capabilities FROM provider_models WHERE account_id=$1 AND version=$2 ORDER BY model`, r.AccountID, r.Version)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var prior []ProviderModel
	for rows.Next() {
		var raw string
		var m ProviderModel
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return false, err
		}
		prior = append(prior, m)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(prior) == 0 {
		return false, ErrProviderConflict
	}
	next := slices.Clone(r.Models)
	slices.SortFunc(next, func(a, b ProviderModel) int { return strings.Compare(a.Model, b.Model) })
	return !slices.Equal(prior, next), saveProviderModels(ctx, tx, r.AccountID, r.Version, prior)
}

type ProviderModelRevision struct {
	Version int64           `json:"version"`
	Models  []ProviderModel `json:"models"`
}

func (db *DB) ProviderModelHistory(ctx context.Context, id int64, limit, offset int) ([]ProviderModelRevision, int, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT version,models,COUNT(*) OVER() FROM provider_model_history WHERE account_id=$1 ORDER BY version DESC LIMIT $2 OFFSET $3`, id, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var total int
	out := []ProviderModelRevision{}
	for rows.Next() {
		var item ProviderModelRevision
		var raw string
		if err := rows.Scan(&item.Version, &raw, &total); err != nil {
			return nil, 0, err
		}
		if err := json.Unmarshal([]byte(raw), &item.Models); err != nil {
			return nil, 0, err
		}
		out = append(out, item)
	}
	return out, total, rows.Err()
}

type ProviderModelChange struct {
	Model         string   `json:"model"`
	Change        string   `json:"change"`
	Aliases       []string `json:"aliases"`
	PriceVersions []int64  `json:"price_versions"`
}

// Return impacts only for the exact account and model under review.
func (db *DB) ProviderModelDiff(ctx context.Context, p ProviderResource, next []ProviderModel) ([]ProviderModelChange, error) {
	before, after := map[string]ProviderModel{}, map[string]ProviderModel{}
	for _, m := range p.Models {
		before[m.Model] = m
	}
	for _, m := range next {
		after[m.Model] = m
	}
	out := []ProviderModelChange{}
	add := func(name, kind string) { out = append(out, ProviderModelChange{name, kind, []string{}, []int64{}}) }
	for k, v := range after {
		if orig, ok := before[k]; !ok {
			add(k, "added")
		} else if v != orig {
			add(k, "changed")
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			add(k, "removed")
		}
	}
	slices.SortFunc(out, func(a, b ProviderModelChange) int { return strings.Compare(a.Model, b.Model) })
	if len(out) == 0 {
		return out, nil
	}
	tx, err := db.quotaPlanSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var version int64
	if err = tx.QueryRowContext(ctx, `SELECT version FROM provider_resources WHERE account_id=$1`, p.AccountID).Scan(&version); err != nil {
		return nil, err
	}
	if version != p.Version {
		return nil, ErrProviderConflict
	}
	changed := map[string]*ProviderModelChange{}
	for i := range out {
		changed[out[i].Model] = &out[i]
	}
	rows, err := tx.QueryContext(ctx, `SELECT alias,targets FROM provider_routes WHERE enabled=TRUE ORDER BY alias`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var alias, data string
		if err = rows.Scan(&alias, &data); err != nil {
			return nil, err
		}
		var targets []ProviderTarget
		if json.Unmarshal([]byte(data), &targets) != nil {
			return nil, ErrProviderConflict
		}
		for _, t := range targets {
			if c := changed[t.Model]; t.AccountID == p.AccountID && c != nil && !slices.Contains(c.Aliases, alias) {
				c.Aliases = append(c.Aliases, alias)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	prices, err := tx.QueryContext(ctx, `SELECT model,version FROM provider_price_card WHERE platform=$1 AND product=$2 ORDER BY version DESC`, p.Platform, p.Product)
	if err != nil {
		return nil, err
	}
	defer prices.Close()
	for prices.Next() {
		var name string
		var v int64
		if err = prices.Scan(&name, &v); err != nil {
			return nil, err
		}
		if c := changed[name]; c != nil {
			c.PriceVersions = append(c.PriceVersions, v)
		}
	}
	return out, prices.Err()
}

func (db *DB) ProviderResourcePage(ctx context.Context, platform string, limit, offset int) ([]ProviderResource, int, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT p.account_id,p.version,p.platform,p.product,p.region,p.billing_scope,p.protocol,p.enabled,p.entitlement_verified,p.total,m.capabilities FROM (
 SELECT r.*,COUNT(*) OVER() AS total FROM provider_resources r JOIN accounts a ON a.id=r.account_id
 WHERE ($1='' OR r.platform=$1) AND a.deleted_at IS NULL AND a.status<>'deleted' AND COALESCE(a.error_message,'')<>'deleted'
 ORDER BY r.account_id LIMIT $2 OFFSET $3) p JOIN provider_models m ON p.account_id=m.account_id AND p.version=m.version ORDER BY p.account_id,m.model`, platform, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var total int
	out := []ProviderResource{}
	for rows.Next() {
		var r ProviderResource
		var raw string
		var m ProviderModel
		if err = rows.Scan(&r.AccountID, &r.Version, &r.Platform, &r.Product, &r.Region, &r.BillingScope, &r.Protocol, &r.Enabled, &r.EntitlementVerified, &total, &raw); err != nil {
			return nil, 0, err
		}
		if err = json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, 0, err
		}
		if len(out) == 0 || out[len(out)-1].AccountID != r.AccountID {
			out = append(out, r)
		}
		p := &out[len(out)-1]
		p.Models = append(p.Models, m)
	}
	return out, total, rows.Err()
}

// VisibleProviderIDs projects only IDs, never secrets. Callers pass at most
// the bounded diagnostic ring. Dedicated resources bypass the legacy store.
func (db *DB) VisibleProviderIDs(ctx context.Context, ids map[int64]bool) (map[int64]bool, error) {
	visible := make(map[int64]bool, len(ids))
	if len(ids) == 0 {
		return visible, nil
	}
	args := make([]any, 0, len(ids))
	for id := range ids {
		args = append(args, id)
	}
	ph := strings.Join(dbPlaceholders(db.isSQLite(), 1, len(args)), ",")
	rows, err := db.conn.QueryContext(ctx, `SELECT r.account_id FROM provider_resources r JOIN accounts a ON a.id=r.account_id
		WHERE r.enabled AND a.deleted_at IS NULL AND a.status<>'deleted' AND COALESCE(a.error_message,'')<>'deleted'
		AND r.account_id IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		visible[id] = true
	}
	return visible, rows.Err()
}

type ProviderHealth struct {
	Rate    *float64 `json:"success_rate"`
	P95     *int64   `json:"p95_ms"`
	Samples int      `json:"samples"`
}

// Bounded recent physical completions per visible resource. Ignore unknown
// outcomes and never count a different credential's historical attempts.
func (db *DB) ProviderHealthPage(ctx context.Context, resources []ProviderResource, now time.Time) (map[int64]ProviderHealth, error) {
	if len(resources) == 0 {
		return map[int64]ProviderHealth{}, nil
	}
	versions := map[int64]int64{}
	for _, p := range resources {
		versions[p.AccountID] = p.Version
	}
	rows, err := db.conn.QueryContext(ctx, `SELECT dispatch,completion,started_at,finished_at FROM quota_attempt
 WHERE started_at>=$1 AND finished_at<=$2 AND finished_at>=started_at AND outcome<>'unsent'
 ORDER BY started_at DESC, attempt_id LIMIT 4096`, quotaNanos(now.Add(-24*time.Hour)), quotaNanos(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	success := map[int64]int{}
	elapsed := map[int64][]int64{}
	for rows.Next() {
		var raw, completion string
		var start, end int64
		if err = rows.Scan(&raw, &completion, &start, &end); err != nil {
			return nil, err
		}
		var a QuotaAttempt
		var c QuotaCompletion
		if json.Unmarshal([]byte(raw), &a) != nil || a.Ref.Source == "personal" || a.ResourceVersion <= 0 || versions[a.Ref.AccountID] != a.ResourceVersion || end < start || json.Unmarshal([]byte(completion), &c) != nil || c.Result == "" {
			continue
		}
		id := a.Ref.AccountID
		if c.Result == "completed" {
			success[id]++
		}
		elapsed[id] = append(elapsed[id], (end-start)/int64(time.Millisecond))
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out := map[int64]ProviderHealth{}
	for id, d := range elapsed {
		slices.Sort(d)
		rate := float64(success[id]) / float64(len(d))
		p95 := d[(95*len(d)-1)/100]
		out[id] = ProviderHealth{&rate, &p95, len(d)}
	}
	return out, nil
}

// A wallet may have several active batches. Returning the latest batch as
// the wallet total would invent a balance, so report unknown in that case.
func (db *DB) ProviderLatestBalance(ctx context.Context, subject, unit string, now time.Time) (QuotaBalance, error) {
	rows, err := db.conn.QueryContext(ctx, `SELECT balance,scale,observed_at,expires_at,source FROM (
 SELECT balance,scale,observed_at,expires_at,source,ROW_NUMBER() OVER(PARTITION BY batch ORDER BY observed_at DESC) AS n
 FROM quota_balance WHERE subject=$1 AND unit=$2 AND observed_at<=$3) b WHERE n=1 ORDER BY observed_at DESC`, subject, unit, quotaNanos(now))
	if err != nil {
		return QuotaBalance{}, err
	}
	defer rows.Close()
	var live, latest QuotaBalance
	for rows.Next() {
		var at, end int64
		v := QuotaBalance{Unit: unit}
		if err := rows.Scan(&v.Balance, &v.Scale, &at, &end, &v.Source); err != nil {
			return QuotaBalance{}, err
		}
		v.At, v.ExpiresAt = quotaTime(at), quotaTime(end)
		if latest.At.IsZero() {
			latest = v
		}
		if v.ExpiresAt.IsZero() || now.Before(v.ExpiresAt) {
			if !live.At.IsZero() {
				return QuotaBalance{}, sql.ErrNoRows
			}
			live = v
		}
	}
	if err := rows.Err(); err != nil {
		return QuotaBalance{}, err
	}
	if !live.At.IsZero() {
		return live, nil
	}
	if latest.At.IsZero() {
		return QuotaBalance{}, sql.ErrNoRows
	}
	return latest, nil
}
