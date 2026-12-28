package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/internal/openaiidentity"
)

// The fingerprints are the same opaque projections used by auth's
// QuotaCredentialRef. No access token, API key, or plaintext account identity
// is stored in the formal reservation.
func admissionDigest(parts ...string) string {
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type admissionAuth struct {
	limits        APIKeyLimits
	groups        []int64
	excludeGroups bool
	from, until   time.Time
	binding       QuotaBinding
	paid          bool
}

func (a *admissionAuth) restrict(t time.Time) {
	if !t.IsZero() && (a.until.IsZero() || a.until.After(t)) {
		a.until = t
	}
}

// Once a lease has been handed out the transport cannot shorten it locally.
// A changed deadline therefore requires a new reservation before BeginSend.
func (a *admissionAuth) restrictWindows(windows []BudgetWindow) {
	for _, w := range windows {
		a.restrict(w.Reset)
		a.restrict(w.FreshUntil)
	}
}

func budgetModelAllowed(limits APIKeyLimits, model string) bool {
	match := func(name string) bool { return strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(model)) }
	if len(limits.ModelAllow) != 0 {
		return slices.ContainsFunc(limits.ModelAllow, match)
	}
	return !slices.ContainsFunc(limits.ModelDeny, match)
}

// Account overrides take precedence over inherited text-model allowlists.
// These edits do not bump the bearer generation. Check the committed policy
// even if the scheduler has not consumed the corresponding outbox event.
func (db *DB) checkBudgetCodexModel(ctx context.Context, tx *sql.Tx, row AccountRow, model string) error {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "gpt-image-") {
		return nil
	}
	models := row.GetCredentialStringSlice("models")
	plan := strings.TrimSpace(row.GetCredential("plan_type"))
	if len(models) == 0 && plan != "" {
		query := `SELECT codex_plan_model_allowlists FROM system_settings WHERE id=1`
		if !db.isSQLite() {
			query += " FOR SHARE"
		}
		var raw string
		err := tx.QueryRowContext(ctx, query).Scan(&raw)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		var byPlan map[string][]string
		if json.Unmarshal([]byte(raw), &byPlan) != nil {
			return ErrQuotaInvalid
		}
		for name, allowed := range byPlan {
			if strings.EqualFold(strings.TrimSpace(name), plan) {
				models = allowed
				break
			}
		}
	}
	if !budgetModelAllowed(APIKeyLimits{ModelAllow: models}, model) {
		return ErrBudgetDenied
	}
	return nil
}

func (db *DB) lockBudgetKey(ctx context.Context, tx *sql.Tx, r *QuotaReservation, a *admissionAuth) error {
	if r.KeyID < 0 {
		return ErrQuotaInvalid
	}
	if r.KeyID == 0 && r.Attempt.Ref.Source == "personal" {
		return nil
	}
	var count int
	var generation int64
	if r.KeyID > 0 {
		var raw, expiry, groups any
		const query = `SELECT COALESCE(k.limits,'{}'),k.expires_at,COALESCE(k.allowed_group_ids,'[]'),a.generation,a.key_count
			FROM api_keys k CROSS JOIN api_key_auth_cache_state a
			WHERE k.id=$1 AND a.id=1 AND k.enabled=TRUE AND (COALESCE(k.quota_limit,0)<=0 OR COALESCE(k.quota_used,0)<k.quota_limit)`
		read := func(suffix string) error {
			return tx.QueryRowContext(ctx, query+suffix, r.KeyID).Scan(&raw, &expiry, &groups, &generation, &count)
		}
		var err error
		if db.isSQLite() {
			err = read("")
		} else {
			// An empty limits object cannot own a weekly rule. A shared
			// row lock still fences revocation, generation and policy edits
			// without serializing independent subjects using the same Key.
			// Never upgrade a shared lock: configured Keys take the original
			// exclusive lock before checking or changing any weekly holds.
			err = read(` AND COALESCE(k.limits,'{}')='{}' FOR SHARE OF k,a`)
			if err == sql.ErrNoRows {
				err = read(` FOR UPDATE OF k FOR SHARE OF a`)
			}
		}
		if err != nil {
			return budgetLookup(err)
		}
		at, err := parseDBNullTimeValue(expiry)
		if err != nil {
			return err
		}
		a.restrict(at.Time)
		a.limits = decodeAPIKeyLimits(raw)
		if !budgetModelAllowed(a.limits, r.Attempt.Model) || r.Alias != "" && !budgetModelAllowed(a.limits, r.Alias) {
			return ErrBudgetDenied
		}
		if json.Unmarshal(bytesFromDBValue(groups), &a.groups) != nil {
			return ErrQuotaInvalid
		}
		invalidGroup := func(id int64) bool { return id <= 0 }
		split := a.limits.NoAffinityGroupIDs
		if slices.ContainsFunc(a.groups, invalidGroup) || slices.ContainsFunc(split, invalidGroup) {
			return ErrQuotaInvalid
		}
		// Match applyAffinityGroupRouting on both sides of a reservation.
		// A membership edit does not necessarily advance the Key revision.
		if len(split) != 0 {
			switch r.GroupRoute {
			case QuotaGroupNoAffinity:
				a.groups = split
			case QuotaGroupOriginal:
				if len(a.groups) == 0 {
					a.groups = split
					a.excludeGroups = true
				}
			default:
				return ErrBudgetDenied
			}
		} else if r.GroupRoute != "" {
			return ErrQuotaConflict
		}
	} else {
		recheck := `SELECT generation,key_count FROM api_key_auth_cache_state WHERE id=1`
		if !db.isSQLite() {
			recheck += " FOR SHARE"
		}
		if err := tx.QueryRowContext(ctx, recheck).Scan(&generation, &count); err != nil {
			return err
		}
	}
	if r.KeyID == 0 && count != 0 || r.KeyVersion != 0 && generation != r.KeyVersion {
		return ErrQuotaConflict
	}
	r.KeyVersion = generation
	return nil
}

func (db *DB) lockBudgetRoute(ctx context.Context, tx *sql.Tx, r QuotaReservation, a *admissionAuth) error {
	t, att := r.Target, r.Attempt
	if r.KeyID <= 0 || t.AccountID != att.Ref.AccountID || att.ResourceVersion != t.Version || att.Model != t.Model || r.Alias == "" {
		return ErrQuotaConflict
	}
	var raw string
	var verified bool
	var billing string
	err := tx.QueryRowContext(ctx, `SELECT r.targets,p.billing_scope,p.entitlement_verified FROM provider_routes r
		JOIN provider_resources p ON p.account_id=$4 AND p.version=$5 AND p.enabled=TRUE
		JOIN provider_models m ON m.account_id=p.account_id AND m.version=p.version AND m.model=$6
		WHERE r.key_id=$1 AND r.alias=$2 AND r.version=$3 AND r.enabled=TRUE
		AND p.region=$7 AND p.product=$8 AND p.platform=$9`+db.budgetLock(true),
		r.KeyID, r.Alias, att.RouteVersion, t.AccountID, t.Version, t.Model, t.Region, t.Product, att.Ref.Platform).Scan(&raw, &billing, &verified)
	if err != nil {
		return budgetLookup(err)
	}
	var targets []ProviderTarget
	if json.Unmarshal([]byte(raw), &targets) != nil || !slices.Contains(targets, t) {
		return ErrQuotaConflict
	}
	if att.Ref.Source == "provider" {
		if billing != att.Ref.BillingScope || att.Ref.Product != t.Product {
			return ErrQuotaConflict
		}
		a.paid = att.Ref.Platform != "kilo" || !verified
	}
	return nil
}

func (db *DB) lockBudgetAccount(ctx context.Context, tx *sql.Tx, r QuotaReservation, a *admissionAuth) error {
	ref := r.Attempt.Ref
	if ref.AccountID <= 0 || ref.RegistrationID != "" || ref.Platform == "" ||
		r.SourceKey != admissionDigest(ref.Source, ref.Platform, strconv.FormatInt(ref.AccountID, 10)) {
		return ErrQuotaConflict
	}
	if ref.Source == "provider" || r.Target.AccountID > 0 || r.Attempt.ResourceVersion != 0 || r.Alias != "" {
		if err := db.lockBudgetRoute(ctx, tx, r, a); err != nil {
			return err
		}
	}
	var raw, until any
	var platform, kind string
	var bypass bool
	err := tx.QueryRowContext(ctx, `SELECT credentials,platform,type,cooldown_until,COALESCE(credit_enabled,FALSE) OR COALESCE(credit_skip_usage_window,FALSE) FROM accounts WHERE id=$1 AND credential_generation=$2
		AND enabled=TRUE AND status NOT IN ('error','deleted') AND COALESCE(error_message,'')<>'deleted' AND deleted_at IS NULL`+
		db.budgetLock(true), ref.AccountID, ref.CredentialGeneration).Scan(&raw, &platform, &kind, &until, &bypass)
	if err != nil {
		return budgetLookup(err)
	}
	row := AccountRow{Credentials: decodeCredentials(raw)}
	if r.ClusterVersion > 0 && (bypass || row.GetCredentialBool("ignore_usage_limit_status_override")) {
		return ErrBudgetDenied
	}
	cooldown, err := parseDBNullTimeValue(until)
	if err != nil {
		return err
	}
	a.from = cooldown.Time
	if channel := a.limits.ResolveUpstreamChannel(); channel != "" && (channel != UpstreamChannelCodex || ref.Platform != "codex") {
		return ErrBudgetDenied
	}
	if len(a.limits.PlanAllow) > 0 && !slices.ContainsFunc(a.limits.PlanAllow, func(plan string) bool {
		return strings.TrimSpace(plan) != "" && strings.EqualFold(strings.TrimSpace(plan), strings.TrimSpace(row.GetCredential("plan_type")))
	}) {
		return ErrBudgetDenied
	}
	if len(a.groups) > 0 {
		if a.excludeGroups && !db.isSQLite() {
			// Even an ungrouped account qualifies here. This table has
			// no FK to the locked account, so a row lock cannot prevent a
			// concurrent insert into the excluded set. Fence membership
			// edits only until this admission transaction commits.
			if _, err := tx.ExecContext(ctx, "LOCK TABLE account_group_members IN SHARE MODE"); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT group_id FROM account_group_members WHERE account_id=$1 ORDER BY group_id`+db.budgetLock(true), ref.AccountID)
		if err != nil {
			return err
		}
		defer rows.Close()
		member := false
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			member = member || slices.Contains(a.groups, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if member == a.excludeGroups {
			return ErrBudgetDenied
		}
	}
	if ids := row.GetCredentialInt64Slice("allowed_api_key_ids"); len(ids) > 0 && !slices.Contains(ids, r.KeyID) {
		return ErrBudgetDenied
	}
	if ref.Source == "provider" {
		if kind != ProviderAccountType || platform != ref.Platform || ref.Platform == "codex" || row.GetCredential("api_key") == "" {
			return ErrQuotaConflict
		}
		return nil
	}
	id := strings.TrimSpace(row.GetCredential("account_id"))
	workspace, err := openaiidentity.WorkspaceOverrideFromHeadersChecked(row.GetCredentialStringMap("custom_headers"))
	if err != nil {
		return ErrQuotaConflict
	}
	if workspace == "" {
		workspace = id
	}
	if ref.Platform != "codex" || ref.Product != "subscription" || platform != "openai" || kind != "oauth" || id == "" || admissionDigest("legacy", id) != ref.Identity ||
		admissionDigest("workspace", workspace) != ref.Workspace || strings.TrimSpace(row.GetCredential("access_token")) == "" ||
		!slices.Contains([]string{"", "codex"}, strings.ToLower(row.GetCredential("upstream_type"))) || strings.EqualFold(row.GetCredential("auth_mode"), "agentIdentity") {
		return ErrQuotaConflict
	}
	if value := strings.TrimSpace(row.GetCredential("expires_at")); value != "" {
		expiry, err := time.Parse(time.RFC3339Nano, value)
		if err != nil || expiry.IsZero() {
			return ErrQuotaConflict
		}
		a.restrict(expiry)
	}
	return db.checkBudgetCodexModel(ctx, tx, row, r.Attempt.Model)
}

func (db *DB) lockBudgetPersonal(ctx context.Context, tx *sql.Tx, r QuotaReservation, a *admissionAuth) error {
	ref := r.Attempt.Ref
	if ref.RegistrationID == "" || ref.AccountID != 0 || ref.Platform != "codex" || ref.Product != "chatgpt_direct" || r.SourceKey != admissionDigest("personal", ref.RegistrationID) ||
		r.KeyID != 0 || r.Alias != "" || r.Target != (ProviderTarget{}) || r.SelectionVersion <= 0 || r.PersonalVersion <= 0 || r.PersonalOwner == "" || r.PersonalHost == "" {
		return ErrQuotaConflict
	}
	var expiry int64
	var owner, host, scope string
	err := tx.QueryRowContext(ctx, `SELECT h.owner,h.host_id,s.scope,s.expires_at FROM personal_oauth_hosts h
		JOIN personal_oauth_registrations r ON r.owner=h.owner AND r.registration_id=h.selected_id
		JOIN personal_oauth_sessions s ON s.owner=h.owner AND s.registration_id=r.registration_id AND s.host_id=h.host_id
		WHERE r.registration_id=$1 AND r.version=$2 AND s.generation=$3 AND h.selection_version=$4
		AND s.state='active' AND s.refresh_started=0 AND s.uncertain=FALSE`+db.budgetLock(true),
		ref.RegistrationID, r.PersonalVersion, ref.CredentialGeneration, r.SelectionVersion).Scan(&owner, &host, &scope, &expiry)
	if err != nil {
		return budgetLookup(err)
	}
	scopes := strings.Split(scope, " ")
	if r.PersonalOwner != owner || r.PersonalHost != host || expiry <= 0 ||
		!slices.Contains(scopes, "resource.invoke") || !slices.Contains(scopes, "chatgpt.tokens.use.direct") {
		return ErrQuotaConflict
	}
	a.restrict(fromPersonalTime(expiry))
	return nil
}

func (db *DB) authorizeQuota(ctx context.Context, tx *sql.Tx, r *QuotaReservation) (admissionAuth, error) {
	var a admissionAuth
	ref := r.Attempt.Ref
	if r.KeyModel != r.Attempt.Model {
		return a, ErrQuotaConflict
	}
	if err := db.lockBudgetKey(ctx, tx, r, &a); err != nil {
		return a, err
	}
	switch ref.Source {
	case "legacy", "provider":
		if err := db.lockBudgetAccount(ctx, tx, *r, &a); err != nil {
			return a, err
		}
	case "personal":
		if err := db.lockBudgetPersonal(ctx, tx, *r, &a); err != nil {
			return a, err
		}
	default:
		return a, ErrQuotaConflict
	}
	if err := db.lockQuota(ctx, tx, "binding", r.SourceKey); err != nil {
		return a, err
	}
	var from, until int64
	var workspace, win, app string
	err := tx.QueryRowContext(ctx, `SELECT valid_from,valid_until,workspace,windows,app_scope FROM quota_subject_binding
		WHERE source_key=$1 AND version=$2 AND subject=$3 AND source=$4 AND identity_ref=$5 AND registration_id=$6`+db.budgetLock(true),
		r.SourceKey, r.Attempt.BindingVersion, r.Attempt.Subject, ref.Source, ref.Identity, ref.RegistrationID).Scan(&from, &until, &workspace, &win, &app)
	if err != nil {
		return a, budgetLookup(err)
	}
	a.binding = QuotaBinding{Source: ref.Source, Subject: r.Attempt.Subject}
	if (ref.Source == "legacy" || ref.Workspace != "") && ref.Workspace != workspace || r.Attempt.AppScope != app || json.Unmarshal([]byte(win), &a.binding.Windows) != nil {
		return a, ErrQuotaConflict
	}
	// Use the persisted mapping and actual model at both reserve and Begin.
	// The proposed costs and downstream alias cannot select a different pool.
	a.binding = a.binding.ForModel(r.Attempt.Model)
	if ref.Source != "provider" && len(a.binding.Windows) == 0 {
		return a, ErrBudgetDenied
	}
	if t := quotaTime(from); t.After(a.from) {
		a.from = t
	}
	a.restrict(quotaTime(until))
	a.restrict(r.PriceUntil)
	if r.CatalogVersion != 0 {
		// Never rely on the quoting process's clock for an effective tariff.
		// These immutable rows are checked at both reserve and BeginSend.
		unit := r.Target.Currency
		if ref.Platform == "kilo" && !a.paid {
			unit = "credits"
		}
		if ref.Source != "provider" || r.CatalogVersion < 1 || (ProviderPrice{Version: r.CatalogVersion}).VersionID() != r.PriceVersion {
			return a, ErrQuotaConflict
		}
		var start, end int64
		err := tx.QueryRowContext(ctx, `SELECT valid_from,valid_until FROM provider_price_card WHERE `+providerPriceKey+` AND version=$5 AND verified=TRUE`, ref.Platform, ref.Product, r.Attempt.Model, unit, r.CatalogVersion).Scan(&start, &end)
		if err != nil {
			return a, budgetLookup(err)
		}
		if t := quotaTime(start); t.After(a.from) {
			a.from = t
		}
		if r.PriceUntil.After(quotaTime(end)) {
			return a, ErrQuotaConflict
		}
	}
	return a, nil
}

func (a admissionAuth) validate(r QuotaReservation, b QuotaBudget, now time.Time) error {
	if now.Before(a.from) || !a.until.IsZero() && !now.Before(a.until) || b.PolicyVersion != r.PolicyVersion || len(b.Windows) != len(r.Costs) || len(r.Generations) != len(r.Costs) {
		return ErrQuotaConflict
	}
	for _, d := range a.binding.Windows {
		if r.Costs[d] <= 0 {
			return ErrBudgetDenied
		}
	}
	for _, v := range r.Pauses {
		if v <= 0 {
			return ErrQuotaInvalid
		}
	}
	var wallet, spend bool
	for _, w := range b.Windows {
		if r.Generations[w.Dimension] != w.Generation || !now.Before(w.Reset) || !now.Before(w.FreshUntil) {
			return ErrQuotaConflict
		}
		if !validBudgetWindow(w) {
			return ErrQuotaInvalid
		}
		if strings.HasPrefix(w.Dimension, "tpm") && !a.paid && r.Attempt.Ref.Platform != "kilo" &&
			(w.Standard <= 0 || r.Costs[w.Dimension] < w.Standard) {
			return ErrBudgetDenied
		}
		if strings.HasPrefix(w.Dimension, "wallet:") {
			if r.WalletScale <= 0 || r.WalletScale != w.WalletScale {
				return ErrQuotaConflict
			}
			if r.Attempt.Ref.Platform != "kilo" || a.paid || r.MaxChargeMinor <= 0 || r.PriceVersion == "" || r.PriceUntil.IsZero() || r.Costs[w.Dimension] < r.MaxChargeMinor {
				return ErrBudgetDenied
			}
			wallet = true
		}
		if strings.HasPrefix(w.Dimension, "spend:") {
			if !a.paid || !strings.HasPrefix(w.Dimension, "spend:"+r.Target.Currency+":") || r.Costs[w.Dimension] < r.MaxChargeMinor || w.Target > r.Target.PaidLimitMinor {
				return ErrBudgetDenied
			}
			spend = true
		}
	}
	if r.Attempt.Ref.Platform == "kilo" && !wallet {
		return ErrBudgetDenied
	}
	if a.paid && (!spend || !r.Target.AllowsSpendWindows(b.Windows) || r.PriceVersion == "" || r.PriceUntil.IsZero() || r.MaxChargeMinor <= 0 || r.Target.Currency == "" || r.Target.PaidLimitMinor < r.MaxChargeMinor) {
		return ErrBudgetDenied
	}
	return nil
}
