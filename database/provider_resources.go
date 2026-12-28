package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// AccountID is also the resource ID. A dedicated API credential lives only in
// accounts.credentials. No token is copied into the routing projection.
const ProviderAccountType = "provider_api"

var ErrProviderConflict = errors.New("provider revision or account conflict")

// Scheduler metadata may update an account's ACL, never replace the
// dedicated provider identity. Rotation also changes the resource revision
// and invalidates wallet verification in SaveProviderResource.
func providerMetadataConflict(current, updates map[string]any) bool {
	if current["upstream_type"] != ProviderAccountType {
		return false
	}
	for _, field := range []string{"api_key", "upstream_type", "plan_type", "access_token", "refresh_token", "session_token", "id_token"} {
		if _, present := updates[field]; present {
			return true
		}
	}
	return false
}

type ProviderModel struct {
	Model     string `json:"model"`
	Stream    bool   `json:"stream"`
	Tools     bool   `json:"tools"`
	Parallel  bool   `json:"parallel"`
	Vision    bool   `json:"vision"`
	Reasoning bool   `json:"reasoning"`
}
type ProviderResource struct {
	AccountID           int64           `json:"account_id"`
	Version             int64           `json:"version"`
	Platform            string          `json:"platform"`
	Product             string          `json:"product"`
	Region              string          `json:"region"`
	BillingScope        string          `json:"billing_scope"`
	Protocol            string          `json:"protocol"`
	Enabled             bool            `json:"enabled"`
	EntitlementVerified bool            `json:"entitlement_verified"`
	Models              []ProviderModel `json:"models"`
}
type ProviderTarget struct {
	AccountID int64  `json:"account_id"`
	Version   int64  `json:"version"`
	Model     string `json:"model"`
	Region    string `json:"region"`
	Product   string `json:"product"`
	// The ceiling authorizes direct use only, never a change of billing source.
	AllowPaidFallback          bool   `json:"allow_paid_fallback,omitempty"`
	AllowCrossPlatformFallback bool   `json:"allow_cross_platform_fallback,omitempty"`
	PaidLimitMinor             int64  `json:"paid_limit_minor"`
	DailyLimitMinor            int64  `json:"daily_limit_minor,omitempty"`
	MonthlyLimitMinor          int64  `json:"monthly_limit_minor,omitempty"`
	Currency                   string `json:"currency,omitempty"`
}
type ProviderRoute struct {
	KeyID   int64            `json:"key_id"`
	Alias   string           `json:"alias"`
	Mode    string           `json:"mode"`
	Version int64            `json:"version"`
	Enabled bool             `json:"enabled"`
	Targets []ProviderTarget `json:"targets"`
}

func (db *DB) migrateProviders(ctx context.Context) error {
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS provider_resources (
 account_id BIGINT PRIMARY KEY, platform TEXT NOT NULL, product TEXT NOT NULL,
 region TEXT NOT NULL, billing_scope TEXT NOT NULL, protocol TEXT NOT NULL,
 enabled BOOLEAN NOT NULL, entitlement_verified BOOLEAN NOT NULL, version BIGINT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS provider_models (
 account_id BIGINT NOT NULL, model TEXT NOT NULL, capabilities TEXT NOT NULL,
 version BIGINT NOT NULL, PRIMARY KEY(account_id,model))`,
		`CREATE TABLE IF NOT EXISTS provider_routes (
 key_id BIGINT NOT NULL, alias TEXT NOT NULL, mode TEXT NOT NULL,
 enabled BOOLEAN NOT NULL, targets TEXT NOT NULL, version BIGINT NOT NULL,
 PRIMARY KEY(key_id,alias))`,
	} {
		if _, err := db.conn.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return db.migrateProviderDashboard(ctx)
}

// SaveProviderResource performs a full, versioned replacement. Static accounts
// have no relay base URL or OAuth credentials, even on a downgraded binary.
func (db *DB) SaveProviderResource(ctx context.Context, r ProviderResource, secret string) (ProviderResource, error) {
	var saved ProviderResource
	err := db.withSQLiteWriteLock(ctx, func() error {
		var err error
		saved, err = db.saveProviderResource(ctx, r, secret)
		return err
	})
	return saved, err
}

func (db *DB) saveProviderResource(ctx context.Context, r ProviderResource, secret string) (ProviderResource, error) {
	if r.Version > 0 && secret != "" {
		// Verification belongs to the previous wallet credential.
		r.EntitlementVerified = false
	}
	if r.Version < 0 || len(r.Models) == 0 || (r.Platform == "codex" && (r.AccountID <= 0 || secret != "")) || (r.Platform != "codex" && r.Version == 0 && (r.AccountID != 0 || secret == "")) {
		return ProviderResource{}, ErrProviderConflict
	}
	tx, err := db.conn.BeginTx(ctx, nil)
	if err != nil {
		return ProviderResource{}, err
	}
	defer tx.Rollback()
	var credentials string
	if secret != "" {
		data, err := json.Marshal(encryptSensitiveCredentials(map[string]interface{}{"upstream_type": ProviderAccountType, "api_key": secret, "plan_type": "api"}))
		if err != nil {
			return ProviderResource{}, err
		}
		credentials = string(data)
	}
	if r.AccountID == 0 {
		err = tx.QueryRowContext(ctx, `INSERT INTO accounts(name,platform,type,credentials,proxy_url) VALUES($1,$2,$3,$4,'') RETURNING id`, r.Platform, r.Platform, ProviderAccountType, credentials).Scan(&r.AccountID)
		if err != nil {
			return ProviderResource{}, err
		}
	}
	var kind, platform string
	var raw any
	err = tx.QueryRowContext(ctx, `SELECT type,platform,credentials FROM accounts WHERE id=$1 AND deleted_at IS NULL AND status<>'deleted' AND COALESCE(error_message,'')<>'deleted'`, r.AccountID).Scan(&kind, &platform, &raw)
	if err != nil {
		return ProviderResource{}, err
	}
	row := AccountRow{Credentials: decodeCredentials(raw)}
	if (r.Platform == "codex" && (kind != "oauth" || platform != "openai" || row.GetCredential("api_key") != "" || (row.GetCredential("access_token") == "" && row.GetCredential("refresh_token") == ""))) || (r.Platform != "codex" && (kind != ProviderAccountType || platform != r.Platform)) {
		return ProviderResource{}, ErrProviderConflict
	}
	labels := []string{r.BillingScope}
	for _, m := range r.Models {
		labels = append(labels, m.Model)
	}
	if providerLabelContainsSecret(labels, &row, secret) {
		return ProviderResource{}, ErrProviderLabel
	}
	args := []any{r.AccountID, r.Platform, r.Product, r.Region, r.BillingScope, r.Protocol, r.Enabled, r.EntitlementVerified}
	query := `INSERT INTO provider_resources(account_id,platform,product,region,billing_scope,protocol,enabled,entitlement_verified,version)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,1) ON CONFLICT(account_id) DO NOTHING`
	if r.Version > 0 {
		query = `UPDATE provider_resources SET enabled=$7,entitlement_verified=$8,version=version+1
 WHERE account_id=$1 AND platform=$2 AND product=$3 AND region=$4 AND billing_scope=$5 AND protocol=$6 AND version=$9`
		args = append(args, r.Version)
	}
	if err = providerCAS(ctx, tx, query, args...); err != nil {
		return ProviderResource{}, err
	}
	if r.Version > 0 && secret != "" {
		// Merge only the secret. Do not erase account-level ACLs on rotation.
		q := `UPDATE accounts SET credentials=credentials || $1::jsonb,credential_generation=credential_generation+1,updated_at=CURRENT_TIMESTAMP WHERE id=$2 AND type=$3`
		if db.isSQLite() {
			q = `UPDATE accounts SET credentials=json_patch(credentials,$1),credential_generation=credential_generation+1,updated_at=CURRENT_TIMESTAMP WHERE id=$2 AND type=$3`
		}
		if err = providerCAS(ctx, tx, q, credentials, r.AccountID, ProviderAccountType); err != nil {
			return ProviderResource{}, err
		}
	}
	action := "resource"
	if r.Version > 0 {
		changed, e := archiveProviderModels(ctx, tx, r)
		if e != nil {
			return ProviderResource{}, e
		}
		if changed {
			action = "model"
		}
		if secret != "" {
			action = "rotate"
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM provider_models WHERE account_id=$1`, r.AccountID); err != nil {
		return ProviderResource{}, err
	}
	r.Version++
	for _, m := range r.Models {
		data, err := json.Marshal(m)
		if err != nil {
			return ProviderResource{}, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO provider_models(account_id,model,capabilities,version) VALUES($1,$2,$3,$4)`, r.AccountID, m.Model, string(data), r.Version); err != nil {
			return ProviderResource{}, err
		}
	}
	if err = saveProviderModels(ctx, tx, r.AccountID, r.Version, r.Models); err != nil {
		return ProviderResource{}, err
	}
	if err = db.auditProvider(ctx, tx, action, r.AccountID, 0, r.Version); err != nil {
		return ProviderResource{}, err
	}
	if err = insertSchedulerOutboxEventTx(ctx, tx, "provider_resource", r.AccountID, "updated"); err != nil {
		return ProviderResource{}, err
	}
	return r, tx.Commit()
}

var ErrProviderLabel = errors.New("unsafe provider label")

func providerLabelContainsSecret(labels []string, row *AccountRow, key string) bool {
	secrets := []string{key}
	if row != nil {
		for _, name := range []string{"api_key", "access_token", "refresh_token", "id_token"} {
			secrets = append(secrets, row.GetCredential(name))
		}
	}
	for _, s := range secrets {
		if s == "" {
			continue
		}
		for _, v := range labels {
			if strings.Contains(v, s) {
				return true
			}
		}
	}
	return false
}

func providerCAS(ctx context.Context, tx *sql.Tx, q string, args ...any) error {
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrProviderConflict
	}
	return nil
}

func (db *DB) ProviderResource(ctx context.Context, id int64) (ProviderResource, error) {
	var r ProviderResource
	rows, err := db.conn.QueryContext(ctx, `SELECT r.account_id,r.platform,r.product,r.region,r.billing_scope,r.protocol,r.enabled,r.entitlement_verified,r.version,m.capabilities
 FROM provider_resources r JOIN provider_models m ON r.account_id=m.account_id AND r.version=m.version
 JOIN accounts a ON a.id=r.account_id AND a.deleted_at IS NULL AND a.status<>'deleted' AND COALESCE(a.error_message,'')<>'deleted'
 WHERE r.account_id=$1 ORDER BY m.model`, id)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	for rows.Next() {
		var data string
		if err = rows.Scan(&r.AccountID, &r.Platform, &r.Product, &r.Region, &r.BillingScope, &r.Protocol, &r.Enabled, &r.EntitlementVerified, &r.Version, &data); err != nil {
			return r, err
		}
		var m ProviderModel
		if err = json.Unmarshal([]byte(data), &m); err != nil {
			return r, err
		}
		r.Models = append(r.Models, m)
	}
	if err = rows.Err(); err != nil {
		return r, err
	}
	if r.AccountID == 0 {
		return r, sql.ErrNoRows
	}
	return r, nil
}

func (db *DB) SaveProviderRoute(ctx context.Context, r ProviderRoute) (ProviderRoute, error) {
	var saved ProviderRoute
	err := db.withSQLiteWriteLock(ctx, func() error {
		var err error
		saved, err = db.saveProviderRoute(ctx, r)
		return err
	})
	return saved, err
}

func (db *DB) saveProviderRoute(ctx context.Context, r ProviderRoute) (ProviderRoute, error) {
	if !r.Enabled && r.Version == 0 || r.KeyID <= 0 || r.Version < 0 || strings.TrimSpace(r.Alias) == "" || (r.Enabled && len(r.Targets) == 0) {
		return ProviderRoute{}, ErrProviderConflict
	}
	data, err := json.Marshal(r.Targets)
	if err != nil {
		return ProviderRoute{}, err
	}
	tx, err := db.conn.BeginTx(ctx, nil)
	if err != nil {
		return ProviderRoute{}, err
	}
	defer tx.Rollback()
	if !r.Enabled {
		// A revocation must still work after deleting the key or its accounts.
		r.Targets = nil
		data = []byte("[]")
	} else {
		var key string
		if err = tx.QueryRowContext(ctx, `SELECT key FROM api_keys WHERE id=$1 AND enabled=TRUE`, r.KeyID).Scan(&key); err != nil {
			return ProviderRoute{}, err
		}
		// Serialize publication with a concurrent rotation or model edit.
		// Acquiring share locks only on the revision rows avoids holding
		// credential rows in the reverse order to SaveProviderResource.
		resourceLock := ""
		if !db.isSQLite() {
			resourceLock = " FOR SHARE OF r"
		}
		for _, t := range r.Targets {
			if !t.ValidSpendLimits() {
				return ProviderRoute{}, ErrProviderConflict
			}
			var raw any
			if err = tx.QueryRowContext(ctx, `SELECT a.credentials FROM provider_resources r JOIN provider_models m ON r.account_id=m.account_id AND r.version=m.version JOIN accounts a ON a.id=r.account_id
 WHERE r.account_id=$1 AND r.version=$2 AND r.region=$3 AND r.product=$4 AND m.model=$5 AND r.enabled=TRUE
 AND a.deleted_at IS NULL AND a.status<>'deleted' AND COALESCE(a.error_message,'')<>'deleted'`+resourceLock, t.AccountID, t.Version, t.Region, t.Product, t.Model).Scan(&raw); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ProviderRoute{}, ErrProviderConflict
				}
				return ProviderRoute{}, err
			}
			row := AccountRow{Credentials: decodeCredentials(raw)}
			if providerLabelContainsSecret([]string{r.Alias, t.Model}, &row, key) {
				return ProviderRoute{}, ErrProviderLabel
			}
		}
	}
	q := `INSERT INTO provider_routes(key_id,alias,mode,enabled,targets,version) VALUES($1,$2,$3,$4,$5,1) ON CONFLICT(key_id,alias) DO NOTHING`
	args := []any{r.KeyID, r.Alias, r.Mode, r.Enabled, string(data)}
	if r.Version > 0 {
		q = `UPDATE provider_routes SET mode=$3,enabled=$4,targets=$5,version=version+1 WHERE key_id=$1 AND alias=$2 AND version=$6`
		args = append(args, r.Version)
	}
	if err = providerCAS(ctx, tx, q, args...); err != nil {
		return ProviderRoute{}, err
	}
	action := "route"
	if !r.Enabled {
		action = "revoke"
	}
	if err = db.auditProvider(ctx, tx, action, 0, r.KeyID, r.Version+1); err != nil {
		return ProviderRoute{}, err
	}
	if err = insertSchedulerOutboxEventTx(ctx, tx, "provider_route", r.KeyID, "updated"); err != nil {
		return ProviderRoute{}, err
	}
	r.Version++
	return r, tx.Commit()
}

// CheckProviderRevision reads the route, resource, account and key in one
// database snapshot. No transaction spans the network call.
func (db *DB) CheckProviderRevision(ctx context.Context, keyID int64, alias string, routeVersion int64, t ProviderTarget, generation int64) error {
	var raw string
	err := db.conn.QueryRowContext(ctx, `SELECT r.targets FROM provider_routes r
 JOIN api_keys k ON k.id=r.key_id AND k.enabled=TRUE
 JOIN provider_resources p ON p.account_id=$4 AND p.enabled=TRUE AND p.version=$5
 JOIN accounts a ON a.id=p.account_id AND a.enabled=TRUE AND a.credential_generation=$6
 JOIN provider_models m ON m.account_id=p.account_id AND m.version=p.version AND m.model=$7
 WHERE r.key_id=$1 AND r.alias=$2 AND r.version=$3 AND r.enabled=TRUE
 AND p.product=$8 AND p.region=$9
 AND a.deleted_at IS NULL AND a.status NOT IN ('error','deleted') AND COALESCE(a.error_message,'')<>'deleted'`, keyID, alias, routeVersion, t.AccountID, t.Version, generation, t.Model, t.Product, t.Region).Scan(&raw)
	if err != nil {
		return err
	}
	// Matching revisions alone do not prove this exact account, model and
	// paid fallback policy belong to the named key's route.
	var targets []ProviderTarget
	if json.Unmarshal([]byte(raw), &targets) != nil || !slices.Contains(targets, t) {
		return sql.ErrNoRows
	}
	return nil
}

// Each target pins a resource revision. A concurrent update can invalidate
// the route but cannot silently redirect it to a new credential or product.
func (db *DB) ProviderRoutes(ctx context.Context, keyID int64, alias string) ([]ProviderRoute, error) {
	q := `SELECT key_id,alias,mode,enabled,targets,version FROM provider_routes WHERE key_id=$1`
	args := []any{keyID}
	if alias != "" {
		q += " AND alias=$2"
		args = append(args, alias)
	}
	rows, err := db.conn.QueryContext(ctx, q+" ORDER BY alias", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProviderRoute
	for rows.Next() {
		var r ProviderRoute
		var data string
		if err = rows.Scan(&r.KeyID, &r.Alias, &r.Mode, &r.Enabled, &data, &r.Version); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(data), &r.Targets); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
