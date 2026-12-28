package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/codex2api/internal/openaiidentity"
)

// Only selected sessions on their registered host are visible here. No
// grant material, transfer ticket, or key is read into the planner.
const quotaPlanSelected = ` FROM personal_oauth_hosts h
 JOIN personal_oauth_registrations r ON r.owner=h.owner AND r.registration_id=h.selected_id
 JOIN personal_oauth_sessions s ON s.owner=h.owner AND s.host_id=h.host_id AND s.registration_id=r.registration_id`

const quotaPlanHasGrant = `s.key_id<>'' AND s.encrypted_at<>'' AND s.encrypted_rt<>'' AND s.encrypted_id<>''`

// QuotaPlanModelUsage reads the counters and provisional holds in a single
// snapshot. A retry with another attempt ID holds the same logical place.
// Keep the order of the configured rules for the route builder.
func (db *DB) QuotaPlanModelUsage(ctx context.Context, id int64, rules []APIKeyModelRequestLimit, now time.Time) ([]APIKeyModelRequestUsage, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	if id <= 0 || now.IsZero() {
		return nil, ErrQuotaPlanInvalid
	}
	// Normalization can assign IDs for new settings. Planning must use only
	// persisted IDs, since a synthetic ID would start with a full allowance.
	for _, rule := range rules {
		if strings.TrimSpace(rule.ID) == "" {
			return nil, ErrQuotaPlanInvalid
		}
	}
	rules, err := NormalizeAPIKeyModelRequestLimits(rules)
	if err != nil {
		return nil, err
	}
	tx, err := db.quotaPlanSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out := make([]APIKeyModelRequestUsage, 0, len(rules))
	for _, rule := range rules {
		start, end, err := APIKeyModelRequestWindow(rule, now)
		if err != nil {
			return nil, err
		}
		var used, held int64
		err = tx.QueryRowContext(ctx, `SELECT
		  COALESCE((SELECT used_requests FROM api_key_model_request_counters
		    WHERE api_key_id=$1 AND rule_id=$2 AND window_start=$3),0),
		  (SELECT COUNT(DISTINCT request_id) FROM quota_weekly_hold
		    WHERE api_key_id=$1 AND rule_id=$2 AND window_start=$3)`,
			id, rule.ID, start.Unix()).Scan(&used, &held)
		if err != nil {
			return nil, err
		}
		if used < 0 || held < 0 || held > math.MaxInt64-used {
			return nil, ErrQuotaPlanInvalid
		}
		out = append(out, modelRequestUsage(rule, used+held, start, end))
	}
	return out, nil
}

// QuotaPlanPersonal projects eligibility, never credentials or an instruction
// to change selection. The vault and formal admission revalidate every use.
func (db *DB) QuotaPlanPersonal(ctx context.Context) (map[string]time.Time, error) {
	tx, err := db.quotaPlanSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	selected, err := db.quotaPlanPersonal(ctx, tx)
	if err != nil {
		return nil, err
	}
	result := make(map[string]time.Time, len(selected))
	for id, expires := range selected {
		result[QuotaPlanPersonalScope(id)] = expires
	}
	return result, nil
}

func (db *DB) quotaPlanPersonal(ctx context.Context, tx *sql.Tx) (map[string]time.Time, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.registration_id,s.scope,s.expires_at`+quotaPlanSelected+`
	 WHERE h.owner<>'' AND h.host_id<>'' AND h.selected_id<>'' AND h.selection_version>0
	 AND r.version>0 AND s.generation>0 AND s.state='active' AND s.refresh_started=0 AND s.uncertain=FALSE
	 AND `+quotaPlanHasGrant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]time.Time)
	for rows.Next() {
		var id, scope string
		var expires int64
		if err := rows.Scan(&id, &scope, &expires); err != nil {
			return nil, err
		}
		scopes := strings.Split(scope, " ")
		if !slices.Contains(scopes, "resource.invoke") || !slices.Contains(scopes, "chatgpt.tokens.use.direct") {
			continue
		}
		result[id] = fromPersonalTime(expires)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	now, err := db.budgetTime(ctx, tx)
	if err != nil {
		return nil, err
	}
	for id, expires := range result {
		if !now.Before(expires) {
			delete(result, id)
		}
	}
	return result, nil
}

// QuotaPlanPersonalBindings restricts the current bindings to eligible
// selections in the same snapshot and caps each at its session lifetime.
func (db *DB) QuotaPlanPersonalBindings(ctx context.Context) (map[string]QuotaBinding, error) {
	tx, err := db.quotaPlanSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	selected, err := db.quotaPlanPersonal(ctx, tx)
	if err != nil {
		return nil, err
	}
	result := make(map[string]QuotaBinding, len(selected))
	if len(selected) == 0 {
		return result, nil
	}
	now, err := db.budgetTime(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT source_key,registration_id,version,subject,basis,workspace,scope,app_scope,windows,valid_from,valid_until
	 FROM quota_subject_binding WHERE source='personal' AND identity_ref='' AND subject<>'' AND valid_from<=$1
	 AND (valid_until=0 OR valid_until>$1)`, quotaNanos(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		b := QuotaBinding{Source: "personal"}
		var id, windows string
		var from, until int64
		if err := rows.Scan(&b.SourceKey, &id, &b.Version, &b.Subject, &b.Basis, &b.Workspace, &b.Scope, &b.AppScope, &windows, &from, &until); err != nil {
			return nil, err
		}
		expires, ok := selected[id]
		if !ok || !now.Before(expires) || b.SourceKey != admissionDigest("personal", id) {
			continue
		}
		if json.Unmarshal([]byte(windows), &b.Windows) != nil {
			return nil, ErrQuotaPlanInvalid
		}
		if len(b.Windows) == 0 {
			continue
		}
		b.ValidFrom, b.ValidUntil = quotaTime(from), quotaTime(until)
		if b.ValidUntil.IsZero() || expires.Before(b.ValidUntil) {
			b.ValidUntil = expires
		}
		key := QuotaPlanPersonalScope(id)
		if _, exists := result[key]; exists {
			return nil, ErrQuotaPlanInvalid
		}
		result[key] = b
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// QuotaPlanAccount returns a fresh allowlisted projection, never the account's
// token, API key, identity, custom headers, proxy, label or error text.
func (db *DB) QuotaPlanAccount(ctx context.Context, id int64) (*AccountRow, error) {
	tx, err := db.quotaPlanSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	row := &AccountRow{ID: id, Enabled: true}
	var raw, cooldown any
	err = tx.QueryRowContext(ctx, `SELECT platform,type,credential_generation,status,cooldown_until,credentials FROM accounts
	  WHERE id=$1 AND enabled=TRUE AND status NOT IN ('error','deleted') AND COALESCE(error_message,'')<>'deleted'
	  AND deleted_at IS NULL AND credential_generation>0`, id).Scan(&row.Platform, &row.Type, &row.CredentialGeneration, &row.Status, &cooldown, &raw)
	if err != nil {
		return nil, err
	}
	row.CooldownUntil, err = parseDBNullTimeValue(cooldown)
	if err != nil {
		return nil, err
	}
	now, err := db.budgetTime(ctx, tx)
	if err != nil {
		return nil, err
	}
	if row.CooldownUntil.Valid && now.Before(row.CooldownUntil.Time) {
		return nil, sql.ErrNoRows
	}
	c := AccountRow{Credentials: decodeCredentials(raw)}
	row.Credentials = map[string]any{
		"plan_type": c.GetCredential("plan_type"), "allowed_api_key_ids": c.GetCredentialInt64Slice("allowed_api_key_ids"),
		"models": c.GetCredentialStringSlice("models"), "upstream_type": c.GetCredential("upstream_type"),
	}
	if row.Type == ProviderAccountType && row.Platform != "codex" {
		secret := c.GetCredential("api_key")
		if secret == "" || strings.HasPrefix(secret, "enc:") || strings.ContainsAny(secret, " \r\n\t") {
			return nil, sql.ErrNoRows
		}
		return row, nil
	}
	account := strings.TrimSpace(c.GetCredential("account_id"))
	bearer := strings.TrimSpace(c.GetCredential("access_token"))
	if row.Type != "oauth" || row.Platform != "openai" || account == "" || bearer == "" || strings.HasPrefix(bearer, "enc:") ||
		strings.ContainsAny(bearer, " \r\n\t") || c.GetCredential("api_key") != "" ||
		!slices.Contains([]string{"", "codex"}, strings.ToLower(c.GetCredential("upstream_type"))) || strings.EqualFold(c.GetCredential("auth_mode"), "agentIdentity") {
		return nil, sql.ErrNoRows
	}
	workspace, err := openaiidentity.WorkspaceOverrideFromHeadersChecked(c.GetCredentialStringMap("custom_headers"))
	if err != nil {
		return nil, sql.ErrNoRows
	}
	if workspace == "" {
		workspace = account
	}
	if rawExpiry := strings.TrimSpace(c.GetCredential("expires_at")); rawExpiry != "" {
		expiry, err := time.Parse(time.RFC3339Nano, rawExpiry)
		if err != nil || !now.Before(expiry) {
			return nil, sql.ErrNoRows
		}
		row.Credentials["expires_at"] = rawExpiry
	}
	row.Credentials["quota_identity"] = admissionDigest("legacy", account)
	row.Credentials["quota_workspace"] = admissionDigest("workspace", workspace)
	return row, nil
}

// A workspace override may change without a new credential generation.
// Select the routing header only, including case variants that would
// conflict at admission. Never fetch unrelated headers or bearer values.
func (db *DB) quotaPlanAccountStampQuery() string {
	headers := `LATERAL jsonb_each_text(CASE WHEN jsonb_typeof(a.credentials->'custom_headers')='object'
	 THEN a.credentials->'custom_headers' ELSE '{}'::jsonb END)`
	if db.isSQLite() {
		headers = `json_each(a.credentials,'$.custom_headers')`
	}
	return `SELECT a.id,a.platform,a.type,a.credential_generation,a.enabled,a.status,a.cooldown_until,
		  a.base_concurrency_override,a.credentials->>'scheduler_priority',a.credentials->>'dispatch_count_limit',
		  a.credentials->>'auto_pause_5h_threshold',a.credentials->>'auto_pause_7d_threshold',
		  a.credentials->>'auto_pause_5h_disabled',a.credentials->>'auto_pause_7d_disabled',a.credentials->>'keep_concurrency_on_degrade',
		  a.credentials->>'plan_type',a.credentials->>'models',a.credentials->>'allowed_api_key_ids',
		  a.credentials->>'auth_mode',a.credentials->>'upstream_type',a.credentials->>'account_id',
		  a.credentials->>'expires_at',COALESCE(a.credentials->>'access_token','')<>'',
		  COALESCE(a.credentials->>'api_key','')<>'',h.key,h.value
		  FROM accounts a LEFT JOIN ` + headers + ` AS h ON LOWER(TRIM(h.key))='chatgpt-account-id'
		  WHERE a.deleted_at IS NULL AND COALESCE(a.error_message,'')<>'deleted' ORDER BY a.id,h.key`
}

// QuotaPlanStamp fingerprints the topology and eligibility of all pools in
// one consistent snapshot. Usage, in-flight counts and credit revisions
// deliberately stay out. Those remain subject to real-time admission.
func (db *DB) QuotaPlanStamp(ctx context.Context) (string, error) {
	tx, err := db.quotaPlanSnapshot(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	return db.quotaPlanStamp(ctx, tx)
}
func (db *DB) quotaPlanStamp(ctx context.Context, tx *sql.Tx) (string, error) {
	now, err := db.budgetTime(ctx, tx)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	enc := json.NewEncoder(sum)
	// Every query has a fixed projection and a unique ordering. Encode the
	// query index even for empty sets to distinguish table and row boundaries.
	for i, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT subject,policy_version,config FROM quota_subject_state ORDER BY subject`, nil},
		{`SELECT scope,dimension,generation FROM quota_window_state WHERE current_window=TRUE ORDER BY scope,dimension`, nil},
		{`SELECT source_key,version,subject,scope,app_scope,windows,valid_from,valid_until FROM quota_subject_binding
		  WHERE valid_from<=$1 AND (valid_until=0 OR valid_until>$1) ORDER BY source_key,version`, []any{quotaNanos(now)}},
		{`SELECT namespace,generation,key_count FROM api_key_auth_cache_state WHERE id=1`, nil},
		{`SELECT scheduler_mode,codex_plan_model_allowlists,disable_chat_completions,max_concurrency,
		   auto_pause_5h_threshold,auto_pause_7d_threshold,auto_pause_5h_guard_band_percent,auto_pause_5h_guard_concurrency
		   FROM system_settings WHERE id=1`, nil},
		{db.quotaPlanAccountStampQuery(), nil},
		{`SELECT account_id,model,reset_at FROM account_model_cooldowns WHERE reset_at>$1 ORDER BY account_id,model`, []any{db.timeArg(now)}},
		{`SELECT account_id,group_id FROM account_group_members ORDER BY account_id,group_id`, nil},
		{`SELECT id,base_concurrency_override,auto_pause_5h_threshold,auto_pause_7d_threshold FROM account_groups ORDER BY id`, nil},
		{`SELECT account_id,version,billing_scope,enabled,entitlement_verified FROM provider_resources ORDER BY account_id`, nil},
		{`SELECT account_id,model,version FROM provider_models ORDER BY account_id,model`, nil},
		{`SELECT key_id,alias,version,enabled FROM provider_routes ORDER BY key_id,alias`, nil},
		// A newly verified or expired catalog version changes the applicable
		// price even without an edit to a route. Drafts cannot affect routing.
		{`SELECT platform,product,model,unit,version FROM provider_price_card
		 WHERE verified=TRUE AND valid_from<=$1 AND valid_until>$1
		 ORDER BY platform,product,model,unit,version`, []any{quotaNanos(now)}},
		{`SELECT owner,host_id,selected_id,selection_version FROM personal_oauth_hosts ORDER BY owner,host_id`, nil},
		{`SELECT r.registration_id,r.version,s.generation,s.refresh_round,s.refresh_started,s.uncertain,s.state,
		  s.scope,s.expires_at,s.expires_at>$1,(` + quotaPlanHasGrant + `)` + quotaPlanSelected + `
		  ORDER BY r.registration_id`, []any{personalTime(now)}},
	} {
		if err := enc.Encode(i); err != nil {
			return "", err
		}
		if err := quotaPlanStampRows(ctx, tx, enc, q.sql, q.args...); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func quotaPlanStampRows(ctx context.Context, tx *sql.Tx, enc *json.Encoder, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	fields, err := rows.Columns()
	if err != nil {
		return err
	}
	values := make([]any, len(fields))
	dest := make([]any, len(fields))
	for i := range values {
		dest[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		for i, v := range values {
			if at, ok := v.(time.Time); ok {
				values[i] = at.UTC()
			}
		}
		if err := enc.Encode(values); err != nil {
			return err
		}
	}
	return rows.Err()
}
