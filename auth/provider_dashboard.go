package auth

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/database"
)

var priceSource = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// ProviderPriceQuote uses the same canonical evidence, tier selection and
// single integer rounding as immutable A4 bills. It does not persist a bill.
func ProviderPriceQuote(p database.ProviderPrice, input, cached, output int64) (database.QuotaBill, error) {
	spec, ok := providerSpecs[p.Platform]
	if !ok || !p.Valid() || !priceSource.MatchString(p.Source) || !providerLabel(p.Source) || !providerLabel(p.Model) || input < 0 || cached < 0 || cached > input || output < 0 || input > 1<<40 || output > 1<<40 {
		return database.QuotaBill{}, ErrQuotaPrice
	}
	q := CatalogQuotaPrice(p)
	known := func(v int64) database.QuotaCount {
		return database.QuotaCount{Value: v, State: "known", Source: "bill"}
	}
	u := &database.QuotaUsage{Schema: 1, Protocol: spec.protocol, ModelReported: true, Input: known(input), Cached: known(cached), Output: known(output), Reasoning: database.QuotaCount{State: "missing"}, Total: known(input + output)}
	b := database.QuotaBill{Platform: p.Platform, Product: p.Product, Model: p.Model, Usage: u, InputTokens: input, CachedTokens: cached, OutputTokens: output}
	if p.Unit == "credits" {
		b.Batch = "synthetic"
	}
	return PriceQuotaBill(b, q)
}

// CatalogQuotaPrice owns a fresh tier slice, so an in-flight quote can
// continue settling against the version captured at its admission.
func CatalogQuotaPrice(p database.ProviderPrice) QuotaPrice {
	q := QuotaPrice{Platform: p.Platform, Product: p.Product, Model: p.Model, Unit: p.Unit, Scale: p.Scale, Version: p.VersionID()}
	for _, t := range p.Tiers {
		q.Tiers = append(q.Tiers, QuotaPriceTier{Name: t.Name, UpToInput: t.UpToInput, InputPerMillion: t.InputPerMillion, CachedPerMillion: t.CachedPerMillion, OutputPerMillion: t.OutputPerMillion})
	}
	return q
}

func ProviderCurrency(p database.ProviderResource) string {
	if p.Platform == "kilo" && p.EntitlementVerified {
		return "credits"
	}
	return providerSpecs[p.Platform].currency
}

type RoutePreviewEntry struct {
	AccountID int64  `json:"account_id"`
	Action    string `json:"action"`
	Reason    string `json:"reason"`
	Source    string `json:"source"`
	WaitMS    *int64 `json:"wait_ms"`
}
type ProviderRoutePreview struct {
	PreviewOnly   bool                `json:"preview_only"`
	RouteVersion  int64               `json:"route_version"`
	PolicyVersion int64               `json:"policy_version"`
	Decision      string              `json:"decision"`
	Candidates    []RoutePreviewEntry `json:"candidates"`
}

// Use copied catalog and ledger windows only. No scheduler, maintenance
// client, redis lookup, cursor allocation or authorization callback.
func (s *Store) PreviewProviderRoute(ctx context.Context, id int64, alias, ip string, expected, policyVersion int64, needs ProviderNeeds, bucket int, effort string) (ProviderRoutePreview, error) {
	empty := ProviderRoutePreview{}
	if !s.ProviderPreviewEnabled() || s.db == nil || id <= 0 || !ValidProviderAlias(alias) {
		return empty, ErrProviderDenied
	}
	// The wire encoder requires reasoning even when the caller omitted
	// capabilities.reasoning but explicitly selected an effort.
	needs.Reasoning = needs.Reasoning || effort != ""
	initial, err := s.db.QuotaPlanStamp(ctx)
	if err != nil {
		return empty, err
	}
	now, err := s.db.QuotaPlanTime(ctx)
	if err != nil {
		return empty, err
	}
	src := planSource{s: s, at: now, rows: map[int64]*database.AccountRow{}, accounts: map[int64]*Account{}, keys: map[int64]*database.APIKeyRow{}, usage: map[int64][]database.APIKeyModelRequestUsage{}, profiles: map[[2]string]database.QuotaWindow{}, budgets: map[string]database.QuotaBudget{}, bindings: map[database.QuotaRef]database.QuotaBinding{}}
	key, err := src.key(ctx, id)
	if err != nil {
		return empty, err
	}
	k := DemandKey{Scope: "provider:" + strconv.FormatInt(id, 10), Model: alias, Protocol: "responses", Binding: "free", CostClass: effort + ":" + strconv.Itoa(bucket)}
	if key == nil || key.Limits.ExternalScheduler || !key.Limits.AllowsIP(ip) || !src.allows(key, k, alias) {
		return empty, ErrProviderDenied
	}
	routes, err := s.db.ProviderRoutes(ctx, id, alias)
	if err != nil {
		return empty, err
	}
	if len(routes) != 1 || !routes[0].Enabled || ValidateProviderRoute(routes[0]) != nil {
		return empty, ErrProviderDenied
	}
	route := routes[0]
	targetIDs := make([]int64, 0, len(route.Targets))
	for _, target := range route.Targets {
		targetIDs = append(targetIDs, target.AccountID)
	}
	// A remote cooldown may be committed before this replica observes it.
	// Do not pull scheduler cache entries or mutate a local cooldown here.
	holds, err := s.db.ListActiveModelCooldownsForAccounts(ctx, targetIDs)
	if err != nil {
		return empty, err
	}
	settings, err := s.db.GetSystemSettings(ctx)
	if err != nil {
		return empty, err
	}
	if settings != nil {
		src.allowlists = settings.CodexPlanModelAllowlists
	}
	candidates := map[int64]ProviderCandidate{}
	visible := false
	for _, t := range route.Targets {
		p, err := s.db.ProviderResource(ctx, t.AccountID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return empty, err
		}
		candidates[t.AccountID] = ProviderCandidate{Resource: p, Denied: true}
		if !p.Enabled || CheckProviderTarget(route, t, p) != nil || !src.allows(key, k, t.Model) {
			continue
		}
		if channel := key.Limits.ResolveUpstreamChannel(); channel != "" && (channel != database.UpstreamChannelCodex || p.Platform != "codex") {
			continue
		}
		row, err := src.account(ctx, key, t.AccountID)
		if planUnavailable(err) {
			continue
		}
		if err != nil {
			return empty, err
		}
		c := ProviderCandidate{Resource: p, Generation: row.CredentialGeneration}
		if p.Platform == "codex" {
			a := s.FindByID(t.AccountID)
			if a == nil || !APIKeyRowAllowsAccount(key, a) || !a.SupportsCodexModel(t.Model) || !src.accounts[t.AccountID].SupportsCodexModel(t.Model) {
				continue
			}
			ref := QuotaAccountRef(a)
			if ref.Platform != "codex" || ref.Identity == "" || ref.Workspace == "" || ref.Identity != row.GetCredential("quota_identity") || ref.Workspace != row.GetCredential("quota_workspace") || ref.CredentialGeneration != row.CredentialGeneration {
				continue
			}
			if strings.EqualFold(t.Model, "gpt-5.3-codex-spark") {
				if slices.Contains([]string{"free", "api"}, NormalizePlanType(a.GetPlanType())) || slices.Contains([]string{"free", "api"}, NormalizePlanType(row.GetCredential("plan_type"))) {
					continue
				}
			}
			c.Account = a
			cred := a.CodexCredential()
			c.Unavailable = cred.Bearer == "" || (!cred.Expiry.IsZero() && !now.Before(cred.Expiry)) ||
				!a.IsAvailable() || !s.accountHasUsableEgress(a) || a.dispatchCountExhausted(now) ||
				a.IsModelRateLimited(t.Model) || s.QuotaSafeLimit(a) <= 0
		} else if row.Type != database.ProviderAccountType || row.Platform != p.Platform || row.GetCredential("upstream_type") != database.ProviderAccountType {
			continue
		}
		for _, hold := range holds {
			if hold.AccountID == t.AccountID && hold.ResetAt.After(now) && normalizeModelCooldownKey(hold.Model) == normalizeModelCooldownKey(t.Model) {
				c.Unavailable = true
				break
			}
		}
		visible = true
		candidates[t.AccountID] = c
	}
	// A guessed inaccessible route never becomes a version oracle.
	if !visible {
		return empty, ErrProviderDenied
	}
	policy, err := s.db.GetQuotaPolicy(ctx)
	if err != nil {
		return empty, err
	}
	if expected != route.Version || policyVersion != policy.Version || policy.Version != s.QuotaPolicyVersion() {
		return empty, database.ErrProviderConflict
	}
	ranked, _, _ := ExplainRoute(route, id, 0, ProviderBinding{}, needs, candidates)
	blocked := map[int64]RoutePreviewEntry{}
	for _, d := range ranked {
		t := d.Target
		c := candidates[t.AccountID]
		reason, next, err := src.previewBudget(ctx, policy, k, t, c)
		if err != nil {
			return empty, err
		}
		if reason == "" {
			continue
		}
		c.BudgetBlocked = true
		candidates[t.AccountID] = c
		e := RoutePreviewEntry{AccountID: t.AccountID, Action: "excluded", Reason: reason, Source: "budget"}
		if next.After(now) {
			ms := (next.Sub(now) + time.Millisecond - 1).Milliseconds()
			e.WaitMS = &ms
		}
		blocked[t.AccountID] = e
	}
	ranked, events, _ := ExplainRoute(route, id, 0, ProviderBinding{}, needs, candidates)
	if len(events) == 0 {
		return empty, ErrProviderDenied
	}
	if len(ranked) > 1 && route.Mode == "auto" && s.QuotaPaced() && s.QuotaPlanningEnabled() {
		// Avoid planHead's invalidation wake on this read-only endpoint.
		if head, err := s.db.QuotaPlanHead(ctx, QuotaPlanPool); err == nil {
			var report PlanReport
			if s.planMetadata(head, &report) == nil && initial == report.Stamp {
				for _, ch := range report.Channels {
					if ch.KeyID == id && ch.Version == route.Version && ch.Alias == alias {
						ranked, events = report.Policy.orderProviders(ranked, events, ch.Metrics)
						break
					}
				}
			}
		}
	}
	out := ProviderRoutePreview{PreviewOnly: true, RouteVersion: route.Version, PolicyVersion: policy.Version, Decision: "rejected"}
	for _, v := range events {
		e := RoutePreviewEntry{AccountID: v.AccountID, Action: v.Action, Reason: v.Reason, Source: v.Source}
		if b, ok := blocked[v.AccountID]; ok && v.Reason == "budget_exhausted" {
			e = b
		}
		if e.Action == "selected" {
			out.Decision = "selected"
			zero := int64(0)
			e.WaitMS = &zero
		}
		out.Candidates = append(out.Candidates, e)
	}
	// A concurrent revocation or policy edit invalidates a mixed snapshot.
	latest, err := s.db.QuotaPlanStamp(ctx)
	if err != nil {
		return empty, err
	}
	current, err := s.db.GetQuotaPolicy(ctx)
	if err != nil {
		return empty, err
	}
	if latest != initial || current.Version != policyVersion || current.Version != s.QuotaPolicyVersion() {
		return empty, database.ErrProviderConflict
	}
	return out, nil
}

func (src *planSource) previewBudget(ctx context.Context, policy database.QuotaPolicy, k DemandKey, t database.ProviderTarget, c ProviderCandidate) (string, time.Time, error) {
	none := time.Time{}
	p := c.Resource
	// Kilo requires a verified Pass wallet at admission. A monetary
	// ceiling alone cannot replace that evidence.
	if p.Platform == "kilo" && !p.EntitlementVerified {
		return "budget_unknown", none, nil
	}
	ref := database.QuotaRef{Source: "provider", AccountID: t.AccountID, CredentialGeneration: c.Generation, Platform: p.Platform, Product: p.Product, BillingScope: p.BillingScope}
	if p.Platform == "codex" {
		ref = QuotaAccountRef(c.Account)
	}
	b, err := src.binding(ctx, ref)
	if planUnavailable(err) || err == nil && !policy.AllowsSubject(b.Subject) {
		return "budget_unknown", none, nil
	}
	if err != nil {
		return "", none, err
	}
	budget, err := src.s.db.QuotaBudget(ctx, b.Subject)
	if planUnavailable(err) {
		return "budget_unknown", none, nil
	}
	if err != nil {
		return "", none, err
	}
	src.budgets[b.Subject] = budget
	windows := budget.ForBinding(b.ForModel(t.Model)).Windows
	if len(windows) == 0 {
		return "budget_unknown", none, nil
	}
	metrics := ChannelMetrics{Subscription: p.Platform == "codex" || p.Platform == "kilo" && p.EntitlementVerified}
	r := PlanRoute{ID: t.AccountID, Platform: p.Platform, Metrics: metrics, PaidAllowed: !metrics.Subscription}
	quoted := map[string]int64{}
	for _, w := range windows {
		if strings.HasPrefix(w.Dimension, "wallet:") && w.WalletScale <= 0 {
			return "budget_unknown", none, nil
		}
		if !w.Reset.After(src.at) || !w.FreshUntil.After(src.at) {
			return "stale_sample", none, nil
		}
		// A preview has no request body or output limit. Use only the operator's
		// configured standard task and do not derive a charge from a byte bucket.
		if strings.HasPrefix(w.Dimension, "spend:") || strings.HasPrefix(w.Dimension, "wallet:") {
			unit := ProviderCurrency(p)
			card, e := src.s.db.VerifiedProviderPrice(ctx, database.ProviderPrice{Platform: p.Platform, Product: p.Product, Model: t.Model, Unit: unit}, src.at, false)
			if errors.Is(e, sql.ErrNoRows) {
				return "price_unverified", none, nil
			}
			if e != nil {
				return "", none, e
			}
			if _, e = ProviderPriceQuote(card, 0, 0, 0); e != nil || w.Standard <= 0 || !slices.ContainsFunc(card.Tiers, func(t database.ProviderPriceTier) bool {
				return t.InputPerMillion > 0 || t.CachedPerMillion > 0 || t.OutputPerMillion > 0
			}) {
				return "price_unverified", none, nil
			}
			if r.Metrics.CostMinor != 0 && r.Metrics.CostMinor != w.Standard {
				return "usage_conflict", none, nil
			}
			r.Metrics.Currency, r.Metrics.CostMinor = unit, w.Standard
		}
		quoted[w.Dimension] = w.Standard
	}
	row := src.rows[t.AccountID]
	if err = src.price(ctx, k, b, row.GetCredential("plan_type"), t.Model, t, quoted, &r); err != nil {
		if planUnavailable(err) {
			return "budget_unknown", none, nil
		}
		return "", none, err
	}
	if c.Account != nil {
		r.Budget.Limits.Safe = min(r.Budget.Limits.Safe, src.s.QuotaSafeLimit(c.Account))
		r.Pauses = QuotaPauses(c.Account)
	}
	private := slices.Clone(r.Budget.Windows)
	for i, w := range private {
		if pause := r.Pauses[w.Dimension]; pause > 0 && (w.Pause == 0 || pause < w.Pause) {
			w.Pause = pause
		}
		private[i] = w
	}
	v := Preview(private, r.Costs, r.Budget.Limits, src.at)
	if v.Ready {
		return "", none, nil
	}
	reason := v.Reason
	switch reason {
	case "observation_stale":
		reason = "stale_sample"
	case "capacity":
		reason = "concurrency"
	case "credit_wait", "budget_exhausted":
		if v.Dimension == "5h" {
			reason = "short_credit"
		} else if v.Dimension == "long" {
			reason = "long_budget"
		}
	}
	return reason, v.Next, nil
}
