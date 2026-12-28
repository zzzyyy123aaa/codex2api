package proxy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/codex2api/api"
	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/internal/openaiidentity"
	"github.com/codex2api/security"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type providerRequest struct {
	alias         string
	keyID, pinned int64
	identity      requestSessionIdentity
	binding       auth.ProviderBinding
	needs         auth.ProviderNeeds
	chat          bool
	callPolicy    *providerCallPolicy
}
type providerPlan struct {
	route      database.ProviderRoute
	decisions  []auth.QuotaDecision
	ranked     []auth.ProviderDecision
	candidates map[int64]auth.ProviderCandidate
}

// A different provider's model-family mapping cannot confer permission
// for an explicit wire target. Preserve existing deny rules.
func providerTargetAllowed(model string, limits database.APIKeyLimits) bool {
	if len(limits.ModelAllow) == 0 {
		return checkAPIKeyModel(model, limits) == ""
	}
	for _, name := range limits.ModelAllow {
		if strings.EqualFold(strings.TrimSpace(name), model) {
			return true
		}
	}
	return false
}

func (h *Handler) providerCandidate(ctx context.Context, key *database.APIKeyRow, t database.ProviderTarget, p auth.ProviderProfile, affinity auth.AccountFilter) (auth.ProviderCandidate, error) {
	denied := auth.ProviderCandidate{Denied: true}
	if p.Version != t.Version || !p.Enabled || !providerTargetAllowed(t.Model, key.Limits) {
		return denied, nil
	}
	if channel := key.Limits.ResolveUpstreamChannel(); channel != "" && (channel != database.UpstreamChannelCodex || p.Platform != "codex") {
		return denied, nil
	}
	row, err := h.db.GetAccountByID(ctx, p.AccountID)
	if err != nil {
		return denied, err
	}
	if !row.Enabled || row.DeletedAt.Valid {
		return denied, nil
	}
	groups, err := h.db.GetAccountGroupIDs(ctx, p.AccountID)
	if err != nil {
		return denied, err
	}
	// Use current DB ACLs even if a scheduler outbox delivery is delayed.
	snapshot := &auth.Account{DBID: p.AccountID, GroupIDs: groups, PlanType: row.GetCredential("plan_type"), CredentialGeneration: row.CredentialGeneration}
	snapshot.SetAllowedAPIKeyIDs(row.GetCredentialInt64Slice("allowed_api_key_ids"))
	if !auth.APIKeyRowAllowsAccount(key, snapshot) || affinity != nil && !affinity(snapshot) {
		return denied, nil
	}
	a := snapshot
	var stamp database.CodexBearer
	unavailable := row.Status == "error" || row.CooldownUntil.Valid && row.CooldownUntil.Time.After(time.Now())
	if p.Platform == "codex" {
		if row.Type != "oauth" || row.Platform != "openai" || row.GetCredential("api_key") != "" {
			return denied, nil
		}
		a = h.store.FindByID(p.AccountID)
		if a == nil || !auth.APIKeyRowAllowsAccount(key, a) || !a.SupportsCodexModel(t.Model) || isProOnlyModel(t.Model) && !isSparkPlanCandidate(a.GetPlanType()) {
			return denied, nil
		}
		cred := a.CodexCredential()
		stamp = cred.Stamp
		// The workspace override may change independently of the bearer.
		// Reject ambiguous headers or stale scheduler snapshots before send.
		if _, err := openaiidentity.WorkspaceOverrideFromHeadersChecked(row.GetCredentialStringMap("custom_headers")); err != nil || !cred.Stamp.Matches(row) {
			return denied, nil
		}
		unavailable = unavailable || !a.IsAvailable() || a.IsModelRateLimited(t.Model) || cred.Bearer == "" || !cred.Expiry.IsZero() && !cred.Expiry.After(time.Now()) && !h.store.CodexPreflightEnabled()
	} else {
		if row.Type != database.ProviderAccountType || row.Platform != p.Platform || row.GetCredential("upstream_type") != database.ProviderAccountType {
			return denied, nil
		}
		a.UpstreamType = p.Platform
		secret := row.GetCredential("api_key")
		unavailable = unavailable || secret == "" || strings.HasPrefix(secret, "enc:") || strings.ContainsAny(secret, " \r\n\t")
		if h.providerLab != nil {
			a.APIKey = secret
		}
	}
	return auth.ProviderCandidate{Resource: p, Account: a, Generation: row.CredentialGeneration, CodexStamp: stamp, Unavailable: unavailable}, nil
}

func (h *Handler) planProvider(c *gin.Context, q providerRequest) (providerPlan, error) {
	var plan providerPlan
	if !h.store.ProviderPreviewEnabled() || h.db == nil || q.keyID <= 0 || !auth.IsProviderAlias(q.alias) {
		return plan, auth.ErrProviderDenied
	}
	ctx := c.Request.Context()
	key, err := h.db.GetAPIKeyByID(ctx, q.keyID)
	if err != nil {
		return plan, err
	}
	original := apiKeyRowFromContext(c)
	if original == nil || original.ID != key.ID || original.Key != key.Key || !key.Enabled || key.IsExpired(time.Now()) || checkAPIKeyIP(c, key) != nil || checkAPIKeyModel(q.alias, key.Limits) != "" || key.Limits.ExternalScheduler && q.pinned == 0 || original.Limits.ExternalScheduler != key.Limits.ExternalScheduler {
		return plan, auth.ErrProviderDenied
	}
	if key.IsQuotaExhausted() {
		return plan, auth.ErrProviderBudget
	}
	routes, err := h.db.ProviderRoutes(ctx, key.ID, q.alias)
	if err != nil {
		return plan, err
	}
	if len(routes) != 1 || !routes[0].Enabled || auth.ValidateProviderRoute(routes[0]) != nil {
		return plan, auth.ErrProviderDenied
	}
	route := routes[0]
	// Read-only evaluation must not consume RPM, leases or request quotas.
	local := c.Copy()
	local.Set(contextAPIKeyRow, key)
	if q.chat {
		if allowed, _ := h.chatCompletionsAllowed(local); !allowed {
			return plan, auth.ErrProviderDenied
		}
	}
	if status, _ := h.enforceAPIKeyLimitsChecks(local, q.alias, false); status != 0 {
		if status == 403 {
			return plan, auth.ErrProviderDenied
		}
		return plan, auth.ErrProviderBudget
	}
	gate := scopeBudgetGateFromContext(local)
	usage, err := h.db.GetAPIKeyModelRequestUsage(ctx, key.ID, key.Limits.ModelRequestLimits, time.Now())
	if err != nil {
		return plan, err
	}
	plan.candidates = make(map[int64]auth.ProviderCandidate, len(route.Targets))
	affinity := applyAffinityGroupRouting(local, q.identity, nil)
	for _, t := range route.Targets {
		p, err := h.db.ProviderResource(ctx, t.AccountID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return plan, err
		}
		// Preserve the catalog identity for primary billing/platform checks
		// even when the account is pinned out. Never load its credential.
		plan.candidates[t.AccountID] = auth.ProviderCandidate{Resource: p, Denied: true}
		if q.pinned != 0 && q.pinned != t.AccountID {
			continue
		}
		if key.Limits.ResolveImageGenerationPolicy() == database.ImageGenerationPolicyBlock && checkAPIKeyImageGeneration(local, t.Model) != "" {
			continue
		}
		cand, err := h.providerCandidate(ctx, key, t, p, affinity)
		if errors.Is(err, sql.ErrNoRows) || cand.Denied {
			continue
		}
		if err != nil {
			return plan, err
		}
		filter := h.applyUpstreamChannelFilterWithGate(local, t.Model, affinity, enforceModelRateLimits)
		if filter != nil && !filter(cand.Account) {
			continue
		}
		cand.BudgetBlocked = gate.blocks(cand.Account) || gate.concurrencyFullFor(cand.Account)
		for _, u := range usage {
			// A charged same-turn replay may be using the final logical
			// request. The transactional per-rule check remains mandatory.
			if u.Remaining <= 0 && !(QuotaEnforced(ctx) && quotaDemandFrom(ctx).flow.admitted.Load()) && (database.MatchAPIKeyModelRequestLimit(u.Model, t.Model) || database.MatchAPIKeyModelRequestLimit(u.Model, q.alias)) {
				cand.BudgetBlocked = true
				break
			}
		}
		if h.providerLab != nil && h.providerLab.blocked(cand, t.Model) {
			cand.Unavailable = true
		}
		plan.candidates[t.AccountID] = cand
	}
	plan.route = route
	plan.ranked, plan.decisions, err = auth.ExplainRoute(route, key.ID, q.pinned, q.binding, q.needs, plan.candidates)
	if err == nil {
		plan.ranked, plan.decisions = h.store.OrderPlannedProviders(ctx, route, q.pinned, q.binding, plan.ranked, plan.decisions)
	}
	return plan, err
}

func (h *Handler) providerModelChoices(c *gin.Context, row *database.APIKeyRow, models []api.Model) []api.Model {
	if !h.store.ProviderPreviewEnabled() {
		return models
	}
	visible := make([]api.Model, 0, len(models))
	for _, m := range models {
		if !auth.IsProviderAlias(m.ID) {
			visible = append(visible, m)
		}
	}
	if h.db == nil || row == nil || row.ID <= 0 {
		return visible
	}
	routes, err := h.db.ProviderRoutes(c.Request.Context(), row.ID, "")
	if err != nil {
		return visible
	}
	pinned, _ := pinnedAccountIDFromContext(c)
	for _, r := range routes {
		if !r.Enabled {
			continue
		}
		q := providerRequest{keyID: row.ID, alias: r.Alias, pinned: pinned, identity: resolveRequestSessionIdentity(c.Request.Header, nil)}
		if _, err := h.planProvider(c, q); err == nil {
			visible = append(visible, api.Model{ID: r.Alias, Object: "model", OwnedBy: "provider-preview", Created: modelCompatibilityCreatedUnix})
		}
	}
	return visible
}

func providerReject(c *gin.Context, err error) {
	if IsQuotaAdmissionError(err) {
		sendAPIKeyModelRequestQuotaError(c, err)
		return
	}
	status := http.StatusServiceUnavailable
	code := auth.ErrProviderUnavailable.Error()
	switch {
	case errors.Is(err, auth.ErrProviderDenied), errors.Is(err, sql.ErrNoRows):
		status = 403
		code = auth.ErrProviderDenied.Error()
	case errors.Is(err, auth.ErrProviderBudget):
		status = 429
		code = auth.ErrProviderBudget.Error()
	case errors.Is(err, auth.ErrProviderSession):
		status = 409
		code = auth.ErrProviderSession.Error()
	case errors.Is(err, auth.ErrProviderCapability):
		status = 400
		code = auth.ErrProviderCapability.Error()
	case errors.Is(err, context.DeadlineExceeded):
		status = 504
		code = "provider_timeout"
	case errors.Is(err, context.Canceled):
		status = 499
		code = "provider_canceled"
	}
	c.JSON(status, gin.H{"error": gin.H{"code": code, "message": code}})
}

// Look at every spelling before legacy routing can interpret a different
// occurrence of model from the one checked by gjson.
func containsProviderModel(body []byte) bool {
	reserved := false
	gjson.ParseBytes(body).ForEach(func(k, v gjson.Result) bool {
		reserved = strings.EqualFold(k.Str, "model") && auth.IsProviderAlias(v.Str)
		return !reserved
	})
	return reserved
}

// A preview cannot look like a successful generation or silently fall back
// to a legacy account. No config option constructs a physical transport.
func (h *Handler) handleProvider(c *gin.Context, body []byte, chat bool) bool {
	if !h.store.ProviderPreviewEnabled() || !containsProviderModel(body) {
		return false
	}
	if rejectDuplicateJSONField(c, body, "model") {
		return true
	}
	alias := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	if !auth.IsProviderAlias(alias) {
		providerReject(c, auth.ErrProviderDenied)
		return true
	}
	// Private Codex continuation state is neither portable nor optional.
	// Reject every non-empty value before preview, selection or sending.
	for _, value := range c.Request.Header.Values(codexTurnStateHeader) {
		if strings.TrimSpace(value) != "" {
			providerReject(c, auth.ErrProviderCapability)
			return true
		}
	}
	needs, err := providerNeeds(body, chat)
	if err != nil {
		providerReject(c, err)
		return true
	}
	pinned, _ := pinnedAccountIDFromContext(c)
	q := providerRequest{alias: alias, keyID: requestAPIKeyID(c), pinned: pinned, needs: needs, chat: chat, identity: resolveRequestSessionIdentity(c.Request.Header, body)}
	if h.providerLab != nil {
		q.binding = h.providerLab.binding(q)
	}
	plan, err := h.planProvider(c, q)
	if h.providerLab != nil && h.store.QuotaPaced() {
		for _, event := range plan.decisions {
			h.store.RecordQuotaDecision(event)
		}
	}
	if err != nil {
		if h.providerLab != nil && h.store.QuotaPlanningEnabled() && providerCapacityDemand(q, plan, body, err) {
			h.recordProviderArrival(c, q, plan, body)
			defer finishHTTPDemand(c)
		}
		providerReject(c, err)
		return true
	}
	best := plan.ranked[0]
	if h.providerLab == nil {
		if _, err = providerPayload(body, chat, plan.candidates[best.Target.AccountID].Resource, best.Target.Model); err != nil {
			providerReject(c, err)
			return true
		}
		security.Info("PROVIDER_PREVIEW", fmt.Sprintf("platform=%s account_id=%d route_version=%d resource_version=%d reason=%s", best.Platform, best.Target.AccountID, best.Version, best.Target.Version, best.Reason))
		c.JSON(409, gin.H{"error": gin.H{"code": "provider_preview_only", "message": "Routing preview only. No upstream request was sent."}, "preview": gin.H{"platform": best.Platform, "model": best.Target.Model, "route_version": best.Version, "resource_version": best.Target.Version, "reason": best.Reason}})
		return true
	}
	h.simulateProvider(c, q, plan, body)
	return true
}
