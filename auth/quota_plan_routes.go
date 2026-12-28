package auth

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/database"
)

// One read-only build. Cache by account and by actual billing subject, so
// that aliases see the same starting balances, including active holds.
type planSource struct {
	s           *Store
	at          time.Time
	opts        QuotaPlannerOptions
	accounts    map[int64]*Account
	rows        map[int64]*database.AccountRow
	keys        map[int64]*database.APIKeyRow
	usage       map[int64][]database.APIKeyModelRequestUsage
	budgets     map[string]database.QuotaBudget
	bindings    map[database.QuotaRef]database.QuotaBinding
	cachedUntil map[[2]string]time.Time
	profiles    map[[2]string]database.QuotaWindow
	personal    map[string]database.QuotaBinding
	cooldowns   map[int64]map[string]time.Time
	allowlists  map[string][]string
	disableChat bool
}

func planUnavailable(err error) bool {
	return errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrQuotaUnmapped) || errors.Is(err, database.ErrQuotaConflict) || errors.Is(err, database.ErrBudgetDenied)
}

func (s *Store) populatePlanRoutes(ctx context.Context, in *ReplayInput, opts QuotaPlannerOptions) error {
	if s == nil || s.db == nil || in == nil || in.At.IsZero() {
		return ErrForecast
	}
	src := planSource{s: s, at: in.At, opts: opts, accounts: map[int64]*Account{}, rows: map[int64]*database.AccountRow{},
		keys: map[int64]*database.APIKeyRow{}, usage: map[int64][]database.APIKeyModelRequestUsage{}, budgets: map[string]database.QuotaBudget{},
		profiles: map[[2]string]database.QuotaWindow{}, bindings: map[database.QuotaRef]database.QuotaBinding{},
		cachedUntil: map[[2]string]time.Time{}}
	settings, err := s.db.GetSystemSettings(ctx)
	if err != nil {
		return err
	}
	if settings != nil {
		src.allowlists, src.disableChat = settings.CodexPlanModelAllowlists, settings.DisableChatCompletions
	}
	cooldowns, err := s.db.ListActiveModelCooldowns(ctx)
	if err != nil {
		return err
	}
	src.cooldowns = map[int64]map[string]time.Time{}
	for _, c := range cooldowns {
		if src.cooldowns[c.AccountID] == nil {
			src.cooldowns[c.AccountID] = map[string]time.Time{}
		}
		src.cooldowns[c.AccountID][normalizeModelCooldownKey(c.Model)] = c.ResetAt
	}
	unique := map[DemandKey]bool{}
	for _, l := range in.Loads {
		unique[l.Key] = true
	}
	routes := make(map[DemandKey][]PlanRoute, len(unique))
	type channelKey struct {
		id    int64
		alias string
	}
	index := map[channelKey]int{}
	var channels []PlanChannels
	for _, k := range slices.SortedFunc(maps.Keys(unique), compareDemand) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if k.Model == "" || k.Model == "unknown" {
			continue
		}
		if strings.HasPrefix(k.Scope, "personal:") {
			if k.Binding != "personal" || k.Subject != k.Scope || k.Protocol != "responses" || IsProviderAlias(k.Model) {
				continue
			}
			if src.personal == nil {
				b, err := s.db.QuotaPlanPersonalBindings(ctx)
				if err != nil {
					return err
				}
				src.personal = b
			}
			b, ok := src.personal[k.Scope]
			if !ok || b.ValidFrom.After(in.At) || !b.ValidUntil.After(in.At) {
				continue
			}
			// A synthetic local ID is only needed for SWRR bookkeeping.
			// The budget is shared by subscription, never by registration.
			id := int64(math.MaxInt64) - int64(slices.Index(slices.Sorted(maps.Keys(src.personal)), k.Scope))
			r := PlanRoute{ID: id, Platform: "codex", PersonalScope: k.Scope, Expires: b.ValidUntil, Metrics: ChannelMetrics{Subscription: true}}
			if err := src.price(ctx, k, b, "unknown", k.Model, database.ProviderTarget{}, nil, &r); err == nil {
				routes[k] = []PlanRoute{r}
			} else if !planUnavailable(err) {
				return err
			}
			continue
		}
		scope, provider := strings.CutPrefix(k.Scope, "provider:")
		keyID, err := strconv.ParseInt(scope, 10, 64)
		if err != nil || keyID <= 0 || strconv.FormatInt(keyID, 10) != scope || provider != IsProviderAlias(k.Model) {
			continue
		}
		if (k.Binding == "strict" || k.Binding == "pinned") && !strings.HasPrefix(k.Subject, "account:") ||
			k.Binding == "free" && k.Subject != "" || !slices.Contains([]string{"free", "manual", "strict", "pinned"}, k.Binding) {
			continue
		}
		key, err := src.key(ctx, keyID)
		if err != nil {
			return err
		}
		if key == nil || key.Limits.ExternalScheduler && k.Binding != "pinned" || !src.allows(key, k, k.Model) {
			continue
		}
		if provider {
			if !s.ProviderPreviewEnabled() || k.Protocol != "responses" && k.Protocol != "chat" {
				continue
			}
			edges, channel, err := src.provider(ctx, k, key)
			if err != nil {
				return err
			}
			routes[k] = edges
			if channel.KeyID == 0 {
				continue
			}
			// Runtime ordering has only an alias and route revision. If two
			// cost classes disagree it must use the original stable ranking.
			id := channelKey{key.ID, k.Model}
			if i, seen := index[id]; seen {
				if channels[i].Version != channel.Version || !maps.Equal(channels[i].Metrics, channel.Metrics) {
					channels[i].Metrics = nil
				}
			} else {
				index[id] = len(channels)
				channels = append(channels, channel)
			}
			continue
		}
		if k.Binding == "manual" || !slices.Contains([]string{"responses", "responses_ws", "responses_ws_steer", "chat", "compact", "messages", "images"}, k.Protocol) {
			continue
		}
		for _, a := range s.Accounts() {
			if a == nil || !pinnedSubject(k, a.DBID, "") {
				continue
			}
			r, err := src.native(ctx, k, key, a, k.Model)
			if err == nil {
				if src.modelWindows(key.ID, k.Model, k.Model, &r) {
					routes[k] = append(routes[k], r)
				}
			} else if !planUnavailable(err) {
				return err
			}
		}
		slices.SortFunc(routes[k], func(a, b PlanRoute) int { return cmp.Compare(a.ID, b.ID) })
	}
	in.Routes = routes
	in.Channels = slices.DeleteFunc(channels, func(c PlanChannels) bool { return len(c.Metrics) < 2 })
	return ctx.Err()
}

func (src *planSource) key(ctx context.Context, id int64) (*database.APIKeyRow, error) {
	if key, ok := src.keys[id]; ok {
		return key, nil
	}
	key, err := src.s.db.GetAPIKeyByID(ctx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if key == nil || !key.Enabled || key.IsExpired(src.at) || key.IsQuotaExhausted() {
		src.keys[id] = nil
		return nil, nil
	}
	key.Key = ""
	src.keys[id] = key
	if len(key.Limits.ModelRequestLimits) > 0 {
		src.usage[id], err = src.s.db.QuotaPlanModelUsage(ctx, id, key.Limits.ModelRequestLimits, src.at)
	}
	return key, err
}

// All aliases, accounts and demand classes under a key share each matched
// logical counter. These dimensions exist only on the replay copy. A
// calendar week can straddle DST, so never infer renewal after ResetAt.
func (src *planSource) modelWindows(keyID int64, alias, model string, r *PlanRoute) bool {
	cloned := false
	for _, u := range src.usage[keyID] {
		if !database.MatchAPIKeyModelRequestLimit(u.Model, alias) && !database.MatchAPIKeyModelRequestLimit(u.Model, model) {
			continue
		}
		if u.RuleID == "" || u.Limit <= 0 || u.Used < 0 || u.Remaining <= 0 || u.WindowStart.IsZero() || u.WindowStart.After(src.at) || !u.ResetAt.After(src.at) {
			return false
		}
		digest := quotaDigest("weekly", strconv.FormatInt(keyID, 10), u.RuleID)
		dim := "requests:logical:" + digest
		if _, exists := r.Costs[dim]; exists {
			return false
		}
		if !cloned {
			r.Budget.Shared = maps.Clone(r.Budget.Shared)
			if r.Budget.Shared == nil {
				r.Budget.Shared = map[string]string{}
			}
			cloned = true
		}
		r.Budget.Shared[dim] = digest
		r.Budget.Windows = append(r.Budget.Windows, BudgetWindow{
			Dimension: dim, Generation: strconv.FormatInt(u.WindowStart.Unix(), 10),
			Target: u.Limit, Used: u.Used, Standard: 1, HardOnly: true,
			Last: src.at, Reset: u.ResetAt, FreshUntil: u.ResetAt,
		})
		r.Costs[dim] = 1
	}
	return true
}

func (src *planSource) allows(key *database.APIKeyRow, k DemandKey, model string) bool {
	l := key.Limits
	match := func(m string) bool { return strings.EqualFold(strings.TrimSpace(m), model) }
	if len(l.ModelAllow) > 0 && !slices.ContainsFunc(l.ModelAllow, match) || len(l.ModelAllow) == 0 && slices.ContainsFunc(l.ModelDeny, match) {
		return false
	}
	chat := l.ResolveChatCompletionsPolicy()
	if l.ResolveImageGenerationPolicy() == database.ImageGenerationPolicyBlock && (k.Protocol == "images" || strings.HasPrefix(strings.ToLower(model), "gpt-image-")) ||
		k.Protocol == "chat" && (chat == database.ChatCompletionsPolicyBlock || chat == database.ChatCompletionsPolicyInherit && src.disableChat) {
		return false
	}
	for _, u := range src.usage[key.ID] {
		if u.Remaining <= 0 && database.MatchAPIKeyModelRequestLimit(u.Model, model) {
			return false
		}
	}
	return true
}

func (src *planSource) account(ctx context.Context, key *database.APIKeyRow, id int64) (*database.AccountRow, error) {
	row, seen := src.rows[id]
	if !seen {
		var err error
		row, err = src.s.db.QuotaPlanAccount(ctx, id)
		if err != nil && !planUnavailable(err) {
			return nil, err
		}
		src.rows[id] = row
		if row != nil {
			groups, err := src.s.db.GetAccountGroupIDs(ctx, id)
			if err != nil {
				return nil, err
			}
			a := &Account{DBID: id, GroupIDs: groups, PlanType: row.GetCredential("plan_type"), Models: row.GetCredentialStringSlice("models")}
			if len(a.Models) == 0 && a.PlanType != "" {
				for plan, models := range src.allowlists {
					if strings.EqualFold(strings.TrimSpace(plan), strings.TrimSpace(a.PlanType)) {
						a.Models = models
						break
					}
				}
			}
			a.SetAllowedAPIKeyIDs(row.GetCredentialInt64Slice("allowed_api_key_ids"))
			src.accounts[id] = a
		}
	}
	a := src.accounts[id]
	if row == nil || !APIKeyRowAllowsAccount(key, a) {
		return nil, ErrQuotaUnmapped
	}
	// The demand bucket has no fingerprint. Only count capacity common
	// to both sides of a configured fingerprint split.
	if len(key.Limits.NoAffinityGroupIDs) > 0 && (!a.InAnyGroup(int64Set(key.Limits.NoAffinityGroupIDs)) || !a.InAnyGroup(int64Set(key.AllowedGroupIDs))) {
		return nil, ErrQuotaUnmapped
	}
	return row, nil
}

// One binding per credential snapshot, including negative lookups. Different
// models and aliases must not multiply the database work for an unmapped pool.
func (src *planSource) binding(ctx context.Context, ref database.QuotaRef) (database.QuotaBinding, error) {
	if b, seen := src.bindings[ref]; seen {
		if b.Subject == "" {
			return b, ErrQuotaUnmapped
		}
		return b, nil
	}
	b, err := AdmissionBinding(ctx, src.s.db, ref, src.at)
	if err == nil || planUnavailable(err) {
		src.bindings[ref] = b
	}
	return b, err
}

// Read cross-instance holds without applying them to the live scheduler or
// cleaning up cache entries. Read each account/model once per build.
func (src *planSource) cachedCooldown(ctx context.Context, namespace, key string) (time.Time, error) {
	if src.s.tokenCache == nil {
		return time.Time{}, nil
	}
	index := [2]string{namespace, key}
	if until, seen := src.cachedUntil[index]; seen {
		return until, nil
	}
	run, cancel := context.WithTimeout(ctx, runtimeCooldownCacheTimeout)
	defer cancel()
	raw, ok, err := src.s.tokenCache.GetRuntime(run, namespace, key)
	if err != nil {
		return time.Time{}, err
	}
	var record runtimeCooldownRecord
	if ok && (json.Unmarshal(raw, &record) != nil || record.ResetAt.IsZero()) {
		return time.Time{}, ErrForecast
	}
	src.cachedUntil[index] = record.ResetAt
	return record.ResetAt, nil
}

func (src *planSource) native(ctx context.Context, k DemandKey, key *database.APIKeyRow, a *Account, model string) (PlanRoute, error) {
	var r PlanRoute
	if a == nil || !src.s.accountAllowedForAPIKey(a, key.ID) || !APIKeyRowAllowsAccount(key, a) || !a.SupportsCodexModel(model) ||
		a.dispatchCountExhausted(src.at) || !src.s.accountHasUsableEgress(a) {
		return r, ErrQuotaUnmapped
	}
	a.mu.RLock()
	ref := QuotaAccountRefLocked(a)
	localExpiry, localPlan := a.ExpiresAt, a.PlanType
	a.mu.RUnlock()
	if ref.Platform != "codex" || ref.CredentialGeneration <= 0 || !localExpiry.IsZero() && !localExpiry.After(src.at) {
		return r, ErrQuotaUnmapped
	}
	row, err := src.account(ctx, key, a.DBID)
	if err != nil {
		return r, err
	}
	if row.CredentialGeneration != ref.CredentialGeneration || ref.Identity == "" || ref.Identity != row.GetCredential("quota_identity") ||
		ref.Workspace == "" || ref.Workspace != row.GetCredential("quota_workspace") || !src.accounts[a.DBID].SupportsCodexModel(model) {
		return r, ErrQuotaUnmapped
	}
	policy := DispatchPolicyStandard
	if strings.EqualFold(model, "gpt-5.3-codex-spark") {
		for _, plan := range []string{localPlan, row.GetCredential("plan_type")} {
			switch NormalizePlanType(plan) {
			case "free", "api":
				return r, ErrQuotaUnmapped
			}
		}
		policy = DispatchPolicySpark
	}
	tier, limit := src.s.pacedLocalCapacity(a, policy)
	if limit <= 0 {
		return r, ErrQuotaUnmapped
	}
	b, err := src.binding(ctx, ref)
	if err != nil {
		return r, err
	}
	expiry, _ := time.Parse(time.RFC3339Nano, row.GetCredential("expires_at"))
	expiry = sooner(expiry, localExpiry)
	r = PlanRoute{ID: a.DBID, Platform: "codex", Priority: a.schedulerPriority(), Tier: tier, Pauses: QuotaPauses(a), Metrics: ChannelMetrics{Subscription: true}, Expires: sooner(expiry, key.ExpiresAt.Time)}
	modelKey := normalizeModelCooldownKey(model)
	reset := src.cooldowns[a.DBID][modelKey]
	a.mu.RLock()
	local := a.ModelCooldowns[modelKey].ResetAt
	a.mu.RUnlock()
	if local.After(reset) {
		reset = local
	}
	accountUntil, err := src.cachedCooldown(ctx, accountCooldownCacheNamespace, accountCooldownRuntimeKey(a.DBID))
	if err != nil {
		return r, err
	}
	modelUntil, err := src.cachedCooldown(ctx, modelCooldownCacheNamespace, modelCooldownRuntimeKey(a.DBID, modelKey))
	if err != nil {
		return r, err
	}
	if accountUntil.After(reset) {
		reset = accountUntil
	}
	if modelUntil.After(reset) {
		reset = modelUntil
	}
	if reset.After(src.at) {
		r.Offline = []PlanInterval{{Start: src.at, End: reset}}
	}
	if err := src.price(ctx, k, b, row.GetCredential("plan_type"), model, database.ProviderTarget{}, nil, &r); err != nil {
		return r, err
	}
	r.Budget.Limits.Safe = min(r.Budget.Limits.Safe, int(limit), src.s.QuotaSafeLimit(a))
	if r.Budget.Limits.Safe <= 0 {
		return r, ErrQuotaUnmapped
	}
	return r, nil
}

func (src *planSource) provider(ctx context.Context, k DemandKey, key *database.APIKeyRow) ([]PlanRoute, PlanChannels, error) {
	var ch PlanChannels
	var needs ProviderNeeds
	if _, size, ok := strings.Cut(k.CostClass, ":"); ok {
		if _, raw, found := strings.Cut(size, ":"); found {
			mask, err := strconv.ParseUint(raw, 10, 5)
			if err != nil {
				return nil, ch, nil
			}
			needs = ProviderNeeds{Stream: mask&1 != 0, Tools: mask&2 != 0, Parallel: mask&4 != 0, Vision: mask&8 != 0, Reasoning: mask&16 != 0}
		}
	}
	// The Chat bridge requires upstream streaming even for a buffered reply.
	needs.Stream = needs.Stream || k.Protocol == "chat"
	list, err := src.s.db.ProviderRoutes(ctx, key.ID, k.Model)
	if err != nil || len(list) != 1 {
		return nil, ch, err
	}
	route := list[0]
	if route.Alias != k.Model || !route.Enabled || ValidateProviderRoute(route) != nil || route.Mode == "manual" && k.Binding == "free" || route.Mode == "auto" && k.Binding == "manual" {
		return nil, ch, nil
	}
	candidates := map[int64]ProviderCandidate{}
	for _, t := range route.Targets {
		p, err := src.s.db.ProviderResource(ctx, t.AccountID)
		if planUnavailable(err) {
			continue
		}
		if err != nil {
			return nil, ch, err
		}
		candidates[t.AccountID] = ProviderCandidate{Resource: p, Denied: true}
		if !pinnedSubject(k, t.AccountID, "") || !src.allows(key, k, t.Model) {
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
			return nil, ch, err
		}
		if p.Platform != "codex" && (row.Type != database.ProviderAccountType || row.Platform != p.Platform || row.GetCredential("upstream_type") != database.ProviderAccountType) {
			continue
		}
		candidates[t.AccountID] = ProviderCandidate{Resource: p, Generation: row.CredentialGeneration}
	}
	ranked, _, err := ExplainRoute(route, key.ID, 0, ProviderBinding{}, needs, candidates)
	if err != nil {
		return nil, ch, nil
	}
	if k.locked() {
		ranked = ranked[:1]
	} else {
		ch = PlanChannels{KeyID: key.ID, Version: route.Version, Alias: route.Alias, Metrics: map[int64]ChannelMetrics{}}
	}
	var edges []PlanRoute
	for _, d := range ranked {
		t := d.Target
		c := candidates[t.AccountID]
		p := c.Resource
		r := PlanRoute{ID: t.AccountID, Platform: p.Platform, Expires: key.ExpiresAt.Time}
		if p.Platform == "codex" {
			r, err = src.native(ctx, k, key, src.s.FindByID(t.AccountID), t.Model)
			if planUnavailable(err) {
				continue
			}
			if err != nil {
				return nil, ch, err
			}
			r.Priority, r.Tier = 0, 0
		}
		if src.opts.ChannelQuote != nil {
			metrics, costs, expires, e := src.opts.ChannelQuote(ctx, route, t, k)
			if e != nil || !expires.After(src.at) {
				continue
			}
			r.Expires = sooner(r.Expires, expires)
			metrics.Subscription = p.Platform == "codex" || p.Platform == "kilo" && p.EntitlementVerified
			r.Metrics = metrics
			if p.Platform != "codex" {
				ref := database.QuotaRef{Source: "provider", AccountID: r.ID, Platform: p.Platform, Product: p.Product, BillingScope: p.BillingScope, CredentialGeneration: c.Generation}
				b, e := src.binding(ctx, ref)
				if planUnavailable(e) {
					continue
				}
				if e != nil {
					return nil, ch, e
				}
				r.PaidAllowed = !metrics.Subscription && t.Currency == metrics.Currency && t.PaidLimitMinor >= metrics.CostMinor
				e = src.price(ctx, k, b, "unknown", t.Model, t, costs, &r)
				if planUnavailable(e) {
					continue
				}
				if e != nil {
					return nil, ch, e
				}
			} else if metrics.CostMinor != 0 {
				continue
			}
		} else if p.Platform != "codex" {
			continue
		}
		if !src.modelWindows(key.ID, k.Model, t.Model, &r) {
			continue
		}
		edges = append(edges, r)
		if ch.Metrics != nil {
			ch.Metrics[r.ID] = r.Metrics
		}
	}
	return edges, ch, nil
}

func (src *planSource) price(ctx context.Context, k DemandKey, b database.QuotaBinding, plan, model string, t database.ProviderTarget, quoted map[string]int64, r *PlanRoute) error {
	if src.s != nil && !src.s.QuotaPolicy().AllowsSubject(b.Subject) {
		return ErrQuotaUnmapped
	}
	budget, ok := src.budgets[b.Subject]
	if !ok {
		var err error
		budget, err = src.s.db.QuotaBudget(ctx, b.Subject)
		if err != nil {
			return err
		}
		src.budgets[b.Subject] = budget
	}
	r.Expires = sooner(r.Expires, b.ValidUntil)
	r.Budget = budget.ForBinding(b.ForModel(model))
	if len(r.Budget.Windows) == 0 || r.Budget.Limits.Safe <= 0 || !r.Expires.IsZero() && !r.Expires.After(src.at) {
		return ErrQuotaUnmapped
	}
	if plan == "" {
		plan = "unknown"
	}
	effort, raw, _ := strings.Cut(k.CostClass, ":")
	sizeRaw, _, _ := strings.Cut(raw, ":")
	size, _ := strconv.Atoi(sizeRaw)
	class := database.QuotaClass{Plan: plan, Task: k.Protocol, Model: model, Effort: effort, InputBucket: size}
	// WS demand is tracked separately, while its physical attempts use
	// the same responses task in the cost estimator.
	if class.Task == "responses_ws" || class.Task == "responses_ws_steer" {
		class.Task = "responses"
	}
	r.Costs = map[string]int64{}
	var billed bool
	for _, w := range r.Budget.Windows {
		if w.Last.After(src.at) || !w.FreshUntil.After(src.at) || !w.Reset.After(src.at) {
			return ErrQuotaUnmapped
		}
		d, n := w.Dimension, w.Standard
		switch {
		case !w.HardOnly:
			index := [2]string{b.Subject, d}
			snap, seen := src.profiles[index]
			if !seen {
				var err error
				snap, err = src.s.db.QuotaWindowState(ctx, b.Subject, d)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				src.profiles[index] = snap
			}
			if snap.ResetAt.Equal(w.Reset) && !snap.ObservedAt.After(src.at) && !snap.ReceivedAt.After(src.at) {
				for _, p := range snap.Profiles {
					if p.Class == class && p.Samples > 0 && p.Confidence > 0 && !p.UpdatedAt.After(src.at) && src.at.Sub(p.UpdatedAt) < 24*time.Hour {
						if !(p.HighPP > 0 && p.HighPP <= 100) {
							return ErrQuotaUnmapped
						}
						n = max(n, int64(math.Ceil(p.HighPP*float64(BudgetPP))))
					}
				}
			}
		case strings.HasPrefix(d, "rpm"), strings.HasPrefix(d, "requests:"), strings.HasPrefix(d, "concurrency:"):
			n = 1
		case strings.HasPrefix(d, "tpm"):
			if b.Source == "provider" {
				n = quoted[d]
			}
		case strings.HasPrefix(d, "wallet:"):
			// One physical attempt can only pin a single verified wallet
			// batch. Different batches may also use different ledger units.
			if billed || w.WalletScale <= 0 || r.Platform != "kilo" || !r.Metrics.Subscription || r.Metrics.Currency != "credits" || quoted[d] != r.Metrics.CostMinor {
				return ErrQuotaUnmapped
			}
			n, billed = quoted[d], true
		case strings.HasPrefix(d, "spend:"):
			if !r.PaidAllowed || r.Platform == "kilo" || !strings.HasPrefix(d, "spend:"+t.Currency+":") || w.Target > t.PaidLimitMinor || quoted[d] != r.Metrics.CostMinor {
				return ErrQuotaUnmapped
			}
			n, billed = quoted[d], true
		}
		if n <= 0 {
			return ErrQuotaUnmapped
		}
		r.Costs[d] = n
	}
	// Kilo can only pass admission against a verified wallet. An ordinary
	// spend window cannot substitute for the Pass entitlement.
	if r.Platform == "kilo" && !r.Metrics.Subscription {
		return ErrQuotaUnmapped
	}
	if b.Source == "provider" && (!billed || r.PaidAllowed && !t.AllowsSpendWindows(r.Budget.Windows)) {
		return ErrQuotaUnmapped
	}
	return nil
}
