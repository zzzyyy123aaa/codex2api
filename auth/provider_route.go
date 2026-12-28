package auth

import (
	"errors"
	"sort"

	"github.com/codex2api/database"
)

var (
	ErrProviderDenied      = errors.New("provider_access_denied")
	ErrProviderCapability  = errors.New("provider_capability_missing")
	ErrProviderBudget      = errors.New("provider_budget_unavailable")
	ErrProviderUnavailable = errors.New("provider_unavailable")
	ErrProviderSession     = errors.New("provider_new_session_required")
)

type ProviderNeeds struct {
	Stream, Tools, Parallel, Vision, Reasoning bool
}

func (n ProviderNeeds) supportedBy(m database.ProviderModel) bool {
	return (!n.Stream || m.Stream) && (!n.Tools || m.Tools) && (!n.Parallel || m.Parallel) &&
		(!n.Vision || m.Vision) && (!n.Reasoning || m.Reasoning)
}

func (n ProviderNeeds) SupportedByResource(p ProviderProfile, model string) bool {
	for _, m := range p.Models {
		if m.Model == model && n.supportedBy(m) && (p.Protocol != "codex" || m.Stream) {
			return true
		}
	}
	return false
}

type ProviderBinding struct {
	AccountID, Version int64
	Alias              string
}
type ProviderCandidate struct {
	Resource                           ProviderProfile
	Account                            *Account
	Generation                         int64
	CodexStamp                         database.CodexBearer
	Denied, Unavailable, BudgetBlocked bool
}
type ProviderDecision struct {
	Target   database.ProviderTarget
	Platform string
	Version  int64
	Reason   string
}

func CheckProviderTarget(r database.ProviderRoute, t database.ProviderTarget, p ProviderProfile) error {
	if t.AccountID != p.AccountID || t.Version != p.Version || t.Region != p.Region || t.Product != p.Product || ValidateResource(p) != nil {
		return ErrProviderDenied
	}
	s := providerSpecs[p.Platform]
	if r.Mode == "manual" && r.Alias != ProviderPrefix+s.prefix+t.Model {
		return ErrProviderDenied
	}
	if t.PaidLimitMinor > 0 && (s.currency == "" || t.Currency != s.currency) {
		return ErrProviderDenied
	}
	if t.PaidLimitMinor == 0 && t.Currency != "" {
		return ErrProviderDenied
	}
	return nil
}

// Determine the preferred billing class before removing denied, unavailable
// or pinned-out accounts. A missing Pass revision cannot prove paid intent.
func providerPrimary(r database.ProviderRoute, candidates map[int64]ProviderCandidate) (int64, string, bool) {
	var id int64
	var platform string
	var subscription bool
	for _, t := range r.Targets {
		p := candidates[t.AccountID].Resource
		known := p.Version == t.Version && p.AccountID == t.AccountID
		sub := t.Product == "subscription" || t.Product == "pass" && (!known || p.EntitlementVerified)
		if id == 0 || sub && !subscription || sub == subscription && t.AccountID < id {
			id, subscription, platform = t.AccountID, sub, ""
			if known {
				platform = p.Platform
			}
		}
	}
	return id, platform, subscription
}

// ResolveRoute is a pure operation over an immutable per-request snapshot.
// Session continuity never grants authority. A changed binding requires a
// fresh history; phase 1 cannot certify migration of a private continuation.
func ResolveRoute(route database.ProviderRoute, keyID, pinned int64, session ProviderBinding, needs ProviderNeeds, candidates map[int64]ProviderCandidate) ([]ProviderDecision, error) {
	result, _, err := ExplainRoute(route, keyID, pinned, session, needs, candidates)
	return result, err
}

// ExplainRoute uses the exact same authorization and ordering as execution.
// It has no access to the store, the ledger or any scheduling cursor.
// Do not disclose the existence of candidates filtered by authorization.
func ExplainRoute(route database.ProviderRoute, keyID, pinned int64, session ProviderBinding, needs ProviderNeeds, candidates map[int64]ProviderCandidate) ([]ProviderDecision, []QuotaDecision, error) {
	var events []QuotaDecision
	note := func(id int64, action, reason string) {
		events = append(events, QuotaDecision{Action: action, Reason: reason, Source: "provider", Stage: "route", RouteVersion: route.Version, AccountID: id})
	}
	if !route.Enabled || keyID != route.KeyID || pinned < 0 || session.AccountID < 0 || ValidateProviderRoute(route) != nil {
		return nil, events, ErrProviderDenied
	}
	if session.AccountID != 0 && (session.Alias != route.Alias || session.Version != route.Version) {
		return nil, events, ErrProviderSession
	}
	primary, platform, preferSubscription := providerPrimary(route, candidates)
	var decisions []ProviderDecision
	var unsupported, unavailable, budget bool
	for _, t := range route.Targets {
		if (pinned > 0 && t.AccountID != pinned) || (session.AccountID > 0 && t.AccountID != session.AccountID) {
			continue
		}
		c, ok := candidates[t.AccountID]
		p := c.Resource
		if !ok || c.Denied || !p.Enabled || CheckProviderTarget(route, t, p) != nil {
			continue
		}
		if !needs.SupportedByResource(p, t.Model) {
			unsupported = true
			note(t.AccountID, "excluded", "capability")
			continue
		}
		if c.Unavailable {
			unavailable = true
			note(t.AccountID, "excluded", "unavailable")
			continue
		}
		subscription := p.Platform == "codex" || (p.Platform == "kilo" && p.EntitlementVerified)
		if t.AccountID != primary && route.Mode == "auto" && p.Platform != platform && !t.AllowCrossPlatformFallback {
			note(t.AccountID, "excluded", "cross_platform_disabled")
			continue
		}
		// Within a manual alias, equivalent paid accounts can rotate. A Pass
		// account without verified entitlement must never replace a verified one.
		mixed := preferSubscription && (route.Mode == "auto" || p.Platform == "kilo")
		if c.BudgetBlocked || (!subscription && (t.PaidLimitMinor <= 0 || mixed && !t.AllowPaidFallback)) {
			budget = true
			if c.BudgetBlocked {
				note(t.AccountID, "excluded", "budget_exhausted")
			} else {
				note(t.AccountID, "excluded", "paid_fallback_disabled")
			}
			continue
		}
		reason := "stable_id"
		switch {
		case pinned != 0:
			reason = "pinned"
		case session.AccountID != 0:
			reason = "session"
		case route.Mode == "manual":
			reason = "manual"
		case subscription:
			reason = "subscription"
		}
		decisions = append(decisions, ProviderDecision{Target: t, Platform: p.Platform, Version: route.Version, Reason: reason})
	}
	sort.Slice(decisions, func(i, j int) bool {
		a, b := decisions[i], decisions[j]
		if (a.Reason == "subscription") != (b.Reason == "subscription") {
			return a.Reason == "subscription"
		}
		return a.Target.AccountID < b.Target.AccountID
	})
	switch {
	case len(decisions) > 0:
		for i, d := range decisions {
			action := "eligible"
			if i == 0 {
				action = "selected"
			}
			note(d.Target.AccountID, action, d.Reason)
		}
		return decisions, events, nil
	case budget:
		return nil, events, ErrProviderBudget
	case unavailable:
		return nil, events, ErrProviderUnavailable
	case unsupported:
		return nil, events, ErrProviderCapability
	default:
		return nil, events, ErrProviderDenied
	}
}
