package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/database"
)

const (
	QuotaShort = "5h"
	QuotaLong  = "long"
	QuotaSpark = "spark"
)

var ErrQuotaUnmapped = errors.New("quota: trusted subject or workspace not established")

// QuotaEvidence is supplied only by a trusted integration or an operator. No
// request header, user identity, registration count or plan name is evidence
// of an independent budget. Windows are observations, not plan defaults.
type QuotaEvidence struct {
	Basis, SubscriptionID, Workspace, Plan, Application string
	Windows                                             []string
	ValidFrom, ValidUntil                               time.Time
}

func quotaDigest(parts ...string) string {
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func QuotaAccountRef(a *Account) database.QuotaRef {
	if a == nil {
		return database.QuotaRef{}
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return QuotaAccountRefLocked(a)
}

// QuotaAccountRefLocked is captured under the credential read lock, before
// dispatch. It intentionally does not look at email, token bytes or raw headers.
func QuotaAccountRefLocked(a *Account) database.QuotaRef {
	if a == nil {
		return database.QuotaRef{}
	}
	r := database.QuotaRef{Source: "legacy", AccountID: a.DBID, CredentialGeneration: a.CredentialGeneration}
	if !a.isNativeCodexBearerLocked() || a.isRelayStyleLocked() {
		return r
	}
	return QuotaCredentialRef(database.CodexBearer{ID: a.DBID, Generation: a.CredentialGeneration, AccountID: a.AccountID, Workspace: a.effectiveAccountIDLocked()})
}

func QuotaCredentialRef(stamp database.CodexBearer) database.QuotaRef {
	r := database.QuotaRef{Source: "legacy", AccountID: stamp.ID, CredentialGeneration: stamp.Generation, Platform: "codex", Product: "subscription"}
	if id := strings.TrimSpace(stamp.AccountID); id != "" {
		r.Identity = quotaDigest("legacy", id)
	}
	if id := strings.TrimSpace(stamp.Workspace); id != "" {
		r.Workspace = quotaDigest("workspace", id)
	}
	return r
}

func quotaSourceKey(r database.QuotaRef) string {
	switch r.Source {
	case "personal":
		if r.AccountID == 0 && providerLabel(r.RegistrationID) && r.Platform == "codex" {
			return quotaDigest(r.Source, r.RegistrationID)
		}
	case "provider", "legacy":
		// The subscription target in a 1.7 route uses its original native
		// identity. A billing label alone cannot authenticate a workspace.
		if r.Source == "provider" && r.Platform == "codex" {
			return ""
		}
		if r.AccountID > 0 && r.RegistrationID == "" && r.Platform != "" {
			return quotaDigest(r.Source, r.Platform, strconv.FormatInt(r.AccountID, 10))
		}
	}
	return ""
}

// ResolveQuotaSubject creates an opaque projection for one source. Billing
// subjects are intentionally independent of keys, routes and host identities.
func ResolveQuotaSubject(r database.QuotaRef, e QuotaEvidence) (database.QuotaBinding, error) {
	b := database.QuotaBinding{SourceKey: quotaSourceKey(r), Source: r.Source, RegistrationID: r.RegistrationID,
		Identity: r.Identity, Workspace: r.Workspace, Basis: e.Basis, ValidFrom: e.ValidFrom, ValidUntil: e.ValidUntil}
	if b.SourceKey == "" || (!b.ValidUntil.IsZero() && !b.ValidUntil.After(b.ValidFrom)) {
		return database.QuotaBinding{}, ErrQuotaUnmapped
	}
	if r.Source == "provider" && r.Platform != "codex" {
		spec, ok := providerSpecs[r.Platform]
		if !ok || spec.product != r.Product || !providerLabel(r.BillingScope) || len(e.Windows) > 0 {
			return database.QuotaBinding{}, ErrQuotaUnmapped
		}
		b.Scope = "project"
		if r.Platform == "kilo" {
			if !strings.HasPrefix(r.BillingScope, "personal/") && !strings.HasPrefix(r.BillingScope, "organization/") {
				return database.QuotaBinding{}, ErrQuotaUnmapped
			}
			b.Scope = "wallet"
		}
		b.Basis = "catalog"
		b.Subject = quotaDigest(b.Scope, r.Platform, r.Product, r.BillingScope)
		return b, nil
	}
	if r.Platform != "codex" || (e.Basis != "admin" && e.Basis != "verified") || !providerLabel(e.SubscriptionID) || !providerLabel(e.Workspace) {
		return database.QuotaBinding{}, ErrQuotaUnmapped
	}
	workspace := quotaDigest("workspace", e.Workspace)
	if r.Source == "legacy" && (r.Identity == "" || r.Workspace != workspace) {
		return database.QuotaBinding{}, ErrQuotaUnmapped
	}
	if r.Workspace != "" && r.Workspace != workspace {
		return database.QuotaBinding{}, ErrQuotaUnmapped
	}
	b.Workspace = workspace
	b.Scope = "subscription"
	b.Subject = quotaDigest(b.Scope, e.SubscriptionID, workspace)
	if e.Application != "" {
		if !providerLabel(e.Application) {
			return database.QuotaBinding{}, ErrQuotaUnmapped
		}
		b.AppScope = quotaDigest("application", b.Subject, e.Application)
	}
	for _, w := range e.Windows {
		if w != QuotaShort && w != QuotaLong && w != QuotaSpark {
			return database.QuotaBinding{}, ErrQuotaUnmapped
		}
		if r.Source == "personal" && w == QuotaShort && NormalizePlanType(e.Plan) == "pro" {
			continue
		}
		if !slices.Contains(b.Windows, w) {
			b.Windows = append(b.Windows, w)
		}
	}
	slices.Sort(b.Windows)
	return b, nil
}

// QuotaModelScope identifies a child limit without inventing more money.
func QuotaModelScope(b database.QuotaBinding, model string) string {
	if b.Subject == "" || !providerLabel(model) {
		return ""
	}
	return quotaDigest("model", b.Subject, b.AppScope, model)
}

// BindSubject is an internal control-plane operation. Existing inflight attempts
// retain the mapping version at their own start, even after an operator rebinds.
func (o *QuotaObserver) BindSubject(ctx context.Context, r database.QuotaRef, e QuotaEvidence, expected int64) error {
	if o == nil || o.db == nil {
		return ErrQuotaUnmapped
	}
	if e.ValidFrom.IsZero() {
		e.ValidFrom = o.now()
	}
	b, err := ResolveQuotaSubject(r, e)
	if err != nil {
		return err
	}
	b.Version = expected + 1
	return o.db.BindQuotaSubject(ctx, b, expected)
}

func (o *QuotaObserver) binding(ctx context.Context, r database.QuotaRef, at time.Time) (database.QuotaBinding, error) {
	key := quotaSourceKey(r)
	if key == "" {
		return database.QuotaBinding{}, ErrQuotaUnmapped
	}
	b, err := o.db.QuotaBindingAt(ctx, key, at)
	if r.Source == "provider" && r.Platform != "codex" {
		// Only the immutable catalog scope has no time-dependent identity.
		// A later send can reach the worker first, so its time cannot define
		// when the first catalog mapping became valid. Admin mappings retain
		// their real effective dates and all lookups still compare the scope.
		want, resolveErr := ResolveQuotaSubject(r, QuotaEvidence{ValidFrom: time.Unix(0, 1).UTC()})
		if resolveErr != nil {
			return database.QuotaBinding{}, resolveErr
		}
		if errors.Is(err, sql.ErrNoRows) {
			want.Version = 1
			if err = o.db.BindQuotaSubject(ctx, want, 0); err == nil {
				return want, nil
			}
			if !errors.Is(err, database.ErrQuotaConflict) {
				return database.QuotaBinding{}, err
			}
			b, err = o.db.QuotaBindingAt(ctx, key, at)
		}
		if err == nil && b.Subject != want.Subject {
			return database.QuotaBinding{}, ErrQuotaUnmapped
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return database.QuotaBinding{}, ErrQuotaUnmapped
	}
	if err != nil {
		return database.QuotaBinding{}, err
	}
	return checkedQuotaBinding(r, b)
}

func checkedQuotaBinding(r database.QuotaRef, b database.QuotaBinding) (database.QuotaBinding, error) {
	if b.Subject == "" || b.Source != r.Source || b.RegistrationID != r.RegistrationID || b.Identity != r.Identity ||
		((r.Source == "legacy" || r.Workspace != "") && b.Workspace != r.Workspace) {
		return database.QuotaBinding{}, ErrQuotaUnmapped
	}
	return b, nil
}
