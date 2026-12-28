package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

func (h *Handler) registerQuotaDashboardRoutes(api *gin.RouterGroup) {
	api.GET("/quota/forecast", h.GetQuotaForecast)
	api.GET("/quota/decisions", h.GetQuotaDecisions)
}
func quotaEnum(raw, allowed string) string {
	for _, v := range strings.Fields(allowed) {
		if raw == v {
			return v
		}
	}
	return "unknown"
}
func quotaDimension(raw string) string {
	if raw == "" {
		return ""
	}
	k, _, _ := strings.Cut(raw, ":")
	return quotaEnum(k, "5h long spark wallet spend tpm rpm requests concurrency")
}
func quotaReason(raw string) string {
	switch raw {
	case "credential_refreshing":
		return "auth_wait"
	case "capacity":
		return "concurrency"
	case "observation_stale":
		return "stale_sample"
	case "plan_unavailable":
		return "plan_fallback"
	case "plan_subscription", "plan_cost", "plan_performance", "plan_balanced":
		return raw
	}
	return quotaEnum(raw, "ready pinned session manual subscription stable_id capability cross_platform_disabled paid_fallback_disabled unavailable short_credit long_budget stale_sample concurrency auth_wait upstream_cooldown plan_fallback credit_wait budget_exhausted rate_zero burst_exceeded quote_missing sample_dropped retirement_failed ledger_unavailable usage_conflict price_unverified permit_expired write_unknown binding_changed binding_missing policy_changed reservation_failed reservation_conflict budget_unknown unknown_charge model_rate account_rate subscription_limit wallet_limit application_limit permission_denied effects_unknown credential_rejected limit cancelled retry model_rate_limit account_rate_limit provider_rate_limit key_exhausted no_eligible_route mapping_missing cooldown 429_model 429_account 429_subscription 429_wallet 429_application")
}
func quotaBound(c *gin.Context, name string, def, minN, maxN int) (int, bool) {
	if _, ok := c.GetQuery(name); !ok {
		return def, true
	}
	n, e := strconv.Atoi(c.Query(name))
	if e != nil || n < minN || n > maxN {
		writeError(c, 400, "invalid_"+name)
		return 0, false
	}
	return n, true
}
func quotaTag(s string) string {
	if s == "" {
		return ""
	}
	d := sha256.Sum256([]byte(s))
	return hex.EncodeToString(d[:8])
}

type dashboardHour struct {
	At       time.Time `json:"at"`
	Demand   int       `json:"demand"`
	Sent     int       `json:"sent"`
	Misses   int       `json:"gap"`
	Arrivals int       `json:"arrivals"`
}

func dashboardHours(plan database.QuotaPlan, r auth.PlanReport, offset, count int) []dashboardHour {
	out := make([]dashboardHour, 0, count)
	for i := offset; i < min(offset+count, len(r.Arrivals), 168); i++ {
		out = append(out, dashboardHour{At: plan.InputAt.Add(time.Duration(i) * time.Hour), Arrivals: r.Arrivals[i]})
	}
	for _, s := range plan.Segments {
		i := int(s.Start.Sub(plan.InputAt)/time.Hour) - offset
		if i >= 0 && i < len(out) {
			out[i].Demand += s.Demand
			out[i].Sent += s.Sent
			out[i].Misses += s.Misses
		}
	}
	return out
}
func (h *Handler) GetQuotaForecast(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	n, ok := quotaBound(c, "hours", 168, 1, 168)
	if !ok {
		return
	}
	offset, ok := quotaBound(c, "offset", 0, 0, 167)
	if !ok {
		return
	}
	if offset+n > 168 {
		writeError(c, 400, "invalid_span")
		return
	}
	p := h.store.QuotaPolicy()
	out := gin.H{"active": false, "fallback": p.Fallback, "policy_version": p.Version, "reason": "plan_fallback", "hours": []dashboardHour{}}
	if !h.store.QuotaPlanningEnabled() || h.db == nil {
		out["reason"] = "planner_disabled"
		c.JSON(200, out)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	plan, err := h.store.CurrentPlan(ctx)
	var report auth.PlanReport
	if err != nil || json.Unmarshal(plan.Payload, &report) != nil || len(report.Arrivals) == 0 || len(report.Arrivals) > 168 || p.Version > 0 && plan.PolicyVersion != p.Version {
		c.JSON(200, out)
		return
	}
	now, err := h.db.QuotaPlanTime(ctx)
	if err != nil || !now.Before(plan.ExpiresAt) {
		c.JSON(200, out)
		return
	}
	out["active"] = true
	out["reason"] = "ready"
	out["version"] = plan.Version
	out["plan_policy_version"] = plan.PolicyVersion
	out["as_of"] = plan.InputAt
	out["expires_at"] = plan.ExpiresAt
	out["k"] = plan.K
	out["stress"] = report.Candidates
	out["stress_enabled"] = p.StressScenarios
	out["hours"] = dashboardHours(plan, report, offset, n)
	out["nominal_gap"] = plan.NominalMisses
	out["stress_gap"] = plan.StressMisses
	start := plan.InputAt.Add(time.Duration(offset) * time.Hour)
	var resets []auth.PlanReset
	for _, r := range report.Resets {
		if (r.Window == "5h" || r.Window == "long") && !r.At.Before(start) && r.At.Before(start.Add(time.Duration(n)*time.Hour)) {
			resets = append(resets, r)
		}
	}
	out["resets"] = resets
	if stats, e := h.db.QuotaPlanChoices(ctx, plan.Pool, plan.Version); e == nil {
		if ratio, ok := stats.EarlyRatio(); ok {
			out["early_ratio"] = ratio
		}
	}
	if delta, e := h.db.LastQuotaPlanError(ctx, plan.Pool, plan.PolicyVersion, now, report.Managed); e == nil && delta != nil {
		out["last_error"] = delta
	}
	// The optional aggregates may wait on the database. Never serve the
	// previous generation as active after an expiry, withdrawal or swap.
	if !h.store.QuotaDashboardPlanCurrent(ctx, plan) || h.store.QuotaPolicyVersion() != p.Version {
		current := h.store.QuotaPolicy()
		c.JSON(200, gin.H{"active": false, "policy_version": current.Version, "fallback": current.Fallback, "reason": "plan_fallback", "hours": []dashboardHour{}})
		return
	}
	// No plan payload, provider keys, cost classes, registration or grant identifiers.
	c.JSON(200, out)
}

func (h *Handler) GetQuotaDecisions(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	n, ok := quotaBound(c, "limit", 50, 1, 100)
	if !ok {
		return
	}
	start, ok := quotaBound(c, "offset", 0, 0, 512)
	if !ok {
		return
	}
	hours, ok := quotaBound(c, "hours", 24, 1, 168)
	if !ok {
		return
	}
	filter, ok := quotaBound(c, "account_id", 0, 1, 1<<53-1)
	if !ok {
		return
	}
	now := time.Now().UTC()
	events := h.store.QuotaDecisions()
	since := now.Add(-time.Duration(hours) * time.Hour)
	var providers map[int64]bool
	if h.store.ProviderPreviewEnabled() && h.db != nil {
		ids := make(map[int64]bool)
		for _, e := range events {
			if e.Source == "provider" && e.AccountID > 0 && !e.At.Before(since) && (filter == 0 || int64(filter) == e.AccountID) {
				ids[e.AccountID] = true
			}
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		var err error
		providers, err = h.db.VisibleProviderIDs(ctx, ids)
		cancel()
		if err != nil {
			writeError(c, http.StatusServiceUnavailable, "decision_visibility_unavailable")
			return
		}
	}
	rows := make([]gin.H, 0, n)
	total := 0
	reasons := map[string]int{}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.At.Before(since) || e.Source == "personal" || e.AccountID < 0 || filter > 0 && int64(filter) != e.AccountID {
			continue
		}
		if e.Source == "provider" {
			if !providers[e.AccountID] {
				continue
			}
		} else if e.AccountID > 0 && h.store.FindByID(e.AccountID) == nil {
			continue
		}
		reason := quotaReason(e.Reason)
		primary := reason
		if e.Stage == "upstream" && e.Action == "cooldown" {
			primary = "upstream_cooldown"
		}
		reasons[primary]++
		total++
		if total <= start || len(rows) >= n {
			continue
		}
		stage := quotaEnum(e.Stage, "route provider forecast recovery preview upstream selection reserve begin mark renew completion settle probe")
		source := quotaEnum(e.Source, "provider legacy")
		if stage == "forecast" || stage == "recovery" {
			source = "local"
		}
		action := quotaEnum(e.Action, "selected eligible excluded candidate rejected wait permitted fallback cooldown retry reselected")
		var delay *int64
		if e.WaitMS > 0 {
			delay = &e.WaitMS
		}
		row := gin.H{"at": e.At, "action": action, "reason": reason, "stage": stage, "source": source, "upstream": stage == "upstream", "wait_ms": delay, "policy_version": e.PolicyVersion, "route_version": e.RouteVersion, "account_id": e.AccountID, "turn": quotaTag(e.LogicalID), "attempt": quotaTag(e.AttemptID)}
		row["subject_policy_version"] = e.SubjectPolicyVersion
		row["dimension"] = quotaDimension(e.Dimension)
		if primary != reason {
			row["secondary"] = reason
			row["reason"] = primary
		}
		rows = append(rows, row)
	}
	waits, workers, calls, queue := h.store.QuotaDiagnostics()
	stats := gin.H{"waiters": waits, "oauth_calls": calls, "queue_p95_upper_ms": queue}
	if waits > 0 && workers <= waits {
		stats["coalesced_ratio"] = float64(waits-workers) / float64(waits)
	}
	if h.db != nil && filter == 0 {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		if h.store.QuotaPlanningEnabled() {
			if activity, e := h.db.QuotaActivitySince(ctx, auth.QuotaPlanPool, now.Add(-time.Hour), now); e == nil {
				stats["activity"] = activity
			}
		}
		if samples, e := h.db.QuotaChannelSamples(ctx, now); e == nil {
			stats["channels"] = channelStats(samples)
		}
	}
	c.JSON(http.StatusOK, gin.H{"as_of": now, "policy_version": h.store.QuotaPolicy().Version, "total": total, "decisions": rows, "metrics": stats, "reasons": reasons})
}
func channelStats(samples []database.QuotaChannelSample) map[string]gin.H {
	elapsed := map[string][]time.Duration{}
	success := map[string]int{}
	for _, s := range samples {
		platform := quotaEnum(s.Platform, "codex kilo openai deepseek ark bailian")
		if platform == "unknown" {
			continue
		}
		elapsed[platform] = append(elapsed[platform], s.Duration)
		if s.Success {
			success[platform]++
		}
	}
	out := map[string]gin.H{}
	for platform, v := range elapsed {
		slices.Sort(v)
		n := len(v)
		out[platform] = gin.H{"samples": n, "success_ratio": float64(success[platform]) / float64(n), "p95_ms": v[n-1-n/20].Milliseconds()}
	}
	return out
}
