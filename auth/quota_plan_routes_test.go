package auth

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/cache"
	"github.com/codex2api/database"
	"github.com/google/uuid"
)

func planRouteFixture(t *testing.T) (*Store, int64) {
	t.Helper()
	t.Setenv("CODEX_PROVIDER_ROUTING", "observe")
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "routes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := cache.NewMemory(32)
	t.Cleanup(func() { c.Close() })
	s := NewStore(db, c, &database.SystemSettings{MaxConcurrency: 2})
	t.Cleanup(s.Stop)
	key, err := db.InsertAPIKey(t.Context(), "fixture", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	return s, key
}

func planRouteBinding(t *testing.T, s *Store, ref database.QuotaRef) database.QuotaBinding {
	t.Helper()
	e := QuotaEvidence{ValidFrom: time.Now().Add(-time.Hour)}
	if ref.Platform == "codex" {
		e.Basis, e.SubscriptionID, e.Workspace = "verified", "test-sub", "work"
		e.Windows = []string{QuotaLong}
	}
	b, err := ResolveQuotaSubject(ref, e)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.db.BindQuotaSubject(t.Context(), b, 0); err != nil {
		t.Fatal(err)
	}
	return b
}

func readPlanRoutes(t *testing.T, s *Store, opts QuotaPlannerOptions, keys ...DemandKey) ReplayInput {
	t.Helper()
	in := ReplayInput{At: time.Now().UTC(), Hours: 1, PolicyVersion: 1, Policy: opts.Policy}
	for _, k := range keys {
		in.Loads = append(in.Loads, ForecastLoad{Key: k, Arrivals: 1, Attempts: 1, Service: time.Second})
	}
	if err := s.populatePlanRoutes(t.Context(), &in, opts); err != nil {
		t.Fatal(err)
	}
	return in
}

func TestQuotaPlanRoutesNativeAndPersonal(t *testing.T) {
	s, key := planRouteFixture(t)
	ctx := t.Context()
	expires := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	id, err := s.db.InsertAccountWithCredentials(ctx, "native", map[string]any{
		"access_token": uuid.NewString(), "account_id": "work", "plan_type": "pro", "expires_at": expires.Format(time.RFC3339),
		"models": []string{"sample"}, "allowed_api_key_ids": []int64{key},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.LoadAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	b := planRouteBinding(t, s, QuotaAccountRef(s.FindByID(id)))
	now := time.Now().Add(-time.Second)
	long := pacedWindow(QuotaLong, now, 168, 1)
	long.Target = BudgetPP // one call across all aliases
	if err = s.db.ConfigureQuotaBudget(ctx, database.QuotaBudget{Subject: b.Subject, Limits: BudgetLimits{Safe: 3}, Windows: []BudgetWindow{long, pacedWindow(QuotaShort, now, 5, 1)}}, 0); err != nil {
		t.Fatal(err)
	}
	before, err := s.db.QuotaBudget(ctx, b.Subject)
	if err != nil {
		t.Fatal(err)
	}
	regular := DemandKey{Scope: strconv.FormatInt(key, 10), Model: "sample", Protocol: "responses", CostClass: "medium:4", Binding: "free"}
	pinned := regular
	pinned.Binding, pinned.Subject = "pinned", accountPlanKey(id)
	strict := regular
	strict.Binding, strict.Subject = "strict", accountPlanKey(id+1)
	denied := regular
	denied.Model = "other"
	extra, err := s.db.InsertAPIKey(ctx, "other", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	foreign := regular
	foreign.Scope = strconv.FormatInt(extra, 10)
	input := readPlanRoutes(t, s, QuotaPlannerOptions{}, regular, pinned, strict, denied, foreign)
	if len(input.Routes[regular]) != 1 || len(input.Routes[pinned]) != 1 || len(input.Routes[strict])+len(input.Routes[denied])+len(input.Routes[foreign]) != 0 {
		t.Fatalf("native=%d pinned=%d strict=%d unsupported=%d foreign=%d", len(input.Routes[regular]), len(input.Routes[pinned]), len(input.Routes[strict]), len(input.Routes[denied]), len(input.Routes[foreign]))
	}
	edge := input.Routes[regular][0]
	if edge.ID != id || !edge.Expires.Equal(expires) || len(edge.Budget.Windows) != 1 || edge.Costs[QuotaLong] != BudgetPP || edge.Budget.Limits.Safe > 2 {
		t.Fatal("wrong scope, expiry, price or safe limit")
	}
	keys := database.PersonalKeys{Current: "k", Keys: map[string][]byte{"k": []byte(strings.Repeat("a", 32))}, Fingerprint: []byte(strings.Repeat("b", 32))}
	v, err := database.NewPersonalVault(ctx, s.db, "self", "local", uuid.New().URN(), keys)
	if err != nil {
		t.Fatal(err)
	}
	first, second := personalEnroll(t, v, "one"), personalEnroll(t, v, "two")
	personalKey := func(session database.PersonalSession) DemandKey {
		binding := planRouteBinding(t, s, database.QuotaRef{Source: "personal", Platform: "codex", RegistrationID: session.RegistrationID})
		if binding.Subject != b.Subject {
			t.Fatal("alias did not share subscription")
		}
		k := regular
		k.Scope = fmt.Sprintf("personal:%x", sha256.Sum256([]byte(session.RegistrationID)))
		k.Subject, k.Binding = k.Scope, "personal"
		return k
	}
	one, two := personalKey(first), personalKey(second)
	for i, session := range []database.PersonalSession{first, second} {
		curr, err := v.Session(ctx, session.RegistrationID)
		if err != nil {
			t.Fatal(err)
		}
		if err = v.SelectRegistration(ctx, curr.RegistrationID, curr.Version, curr.SelectionVersion); err != nil {
			t.Fatal(err)
		}
		in := readPlanRoutes(t, s, QuotaPlannerOptions{}, regular, one, two)
		want, other := []DemandKey{one, two}[i], []DemandKey{two, one}[i]
		if len(in.Routes[want]) != 1 || len(in.Routes[other]) != 0 || in.Routes[want][0].Expires.After(curr.ExpiresAt) {
			t.Fatalf("selection %d current=%d other=%d", i, len(in.Routes[want]), len(in.Routes[other]))
		}
		missing, wrong, alias := want, want, want
		missing.Subject, wrong.Subject = "", other.Subject
		alias.Model = "provider/auto/test"
		if hasPlanCapacity(readPlanRoutes(t, s, QuotaPlannerOptions{}, missing, wrong, alias)) {
			t.Fatal("personal demand lost its selected owner")
		}
		result, err := Replay(ctx, in, 16)
		if err != nil || result.Sent != 1 || result.Misses != 2 {
			t.Fatalf("duplicated capacity: sent=%d missed=%d err=%v", result.Sent, result.Misses, err)
		}
	}
	after, err := s.db.QuotaBudget(ctx, b.Subject)
	if err != nil || !reflect.DeepEqual(before, after) || s.FindByID(id).ActiveRequests.Load() != 0 {
		t.Fatal("planning changed live state", err)
	}
	profile := database.QuotaProfile{Class: database.QuotaClass{Plan: "pro", Task: "responses", Model: regular.Model, Effort: "medium", InputBucket: 4}, HighPP: 1.5, Confidence: 1, Samples: 10, UpdatedAt: now}
	future := profile
	future.Class.InputBucket, future.HighPP, future.UpdatedAt = 1, 5, now.Add(time.Hour)
	snap := database.QuotaWindow{Subject: b.Subject, Window: QuotaLong, Source: "wham", Generation: 1, Version: 1, ObservedAt: now, ReceivedAt: now, ResetAt: long.Reset,
		Period: 168 * time.Hour, DedupKey: "test", UsedPP: 1, Confidence: 1, Profiles: []database.QuotaProfile{profile, future}}
	if err = s.db.ReconcileWindow(ctx, snap, 0, nil); err != nil {
		t.Fatal(err)
	}
	ws, steer, small := regular, regular, regular
	ws.Protocol, steer.Protocol, small.CostClass = "responses_ws", "responses_ws_steer", "medium:1"
	quoted := readPlanRoutes(t, s, QuotaPlannerOptions{}, regular, ws, steer, small)
	for _, k := range []DemandKey{regular, ws, steer, small} {
		expected := int64(1500000)
		if k == small {
			expected = BudgetPP
		}
		if len(quoted.Routes[k]) != 1 || quoted.Routes[k][0].Costs[QuotaLong] != expected {
			t.Fatalf("wrong cost projection for %s %s", k.Protocol, k.CostClass)
		}
	}
	// An outbox notification may be delayed. The committed model cooldown
	// must still exclude the first request from the projection.
	if err = s.db.SetModelCooldown(ctx, id, regular.Model, "limited", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	blocked := readPlanRoutes(t, s, QuotaPlannerOptions{}, regular)
	if res, e := Replay(ctx, blocked, 0); e != nil || res.Misses != 1 || res.Sent != 0 {
		t.Fatal("committed cooldown bypassed", e)
	}
	if err = s.db.UpdateAPIKeyLimits(ctx, key, database.APIKeyLimits{ModelDeny: []string{"sample"}}); err != nil {
		t.Fatal(err)
	}
	if in := readPlanRoutes(t, s, QuotaPlannerOptions{}, regular, pinned); hasPlanCapacity(in) {
		t.Fatal("stale Key permissions")
	}
}

func TestQuotaPlanRoutesProvider(t *testing.T) {
	s, key := planRouteFixture(t)
	ctx := t.Context()
	route := database.ProviderRoute{KeyID: key, Alias: "provider/auto/test", Mode: "auto", Enabled: true}
	for i, platform := range []string{"openai", "deepseek", "kilo"} {
		spec := providerSpecs[platform]
		resource := database.ProviderResource{Platform: platform, Region: spec.region, Protocol: spec.protocol, Product: spec.product, Enabled: true, EntitlementVerified: platform == "kilo",
			BillingScope: "personal/fixture", Models: []database.ProviderModel{{Model: "sample", Stream: platform != "deepseek", Tools: i == 0}}}
		p, err := s.db.SaveProviderResource(ctx, resource, uuid.NewString())
		if err != nil {
			t.Fatal(err)
		}
		tgt := database.ProviderTarget{AccountID: p.AccountID, Version: p.Version, Product: p.Product, Region: p.Region, Model: "sample", AllowCrossPlatformFallback: true}
		dim := "wallet:batch"
		if platform != "kilo" {
			tgt.PaidLimitMinor, tgt.Currency, tgt.AllowPaidFallback = 100, spec.currency, true
			dim = "spend:" + spec.currency + ":day"
		}
		route.Targets = append(route.Targets, tgt)
		b := planRouteBinding(t, s, database.QuotaRef{Source: "provider", AccountID: p.AccountID, Platform: platform, Product: p.Product, BillingScope: p.BillingScope})
		end := time.Now().Add(time.Hour)
		w := BudgetWindow{Dimension: dim, Target: 100, HardOnly: true, Reset: end, FreshUntil: end, Generation: "1"}
		if platform == "kilo" {
			w.WalletScale = 100
		}
		if err = s.db.ConfigureQuotaBudget(ctx, database.QuotaBudget{Subject: b.Subject, Limits: BudgetLimits{Safe: 2}, Windows: []BudgetWindow{w}}, 0); err != nil {
			t.Fatal(err)
		}
	}
	route, err := s.db.SaveProviderRoute(ctx, route)
	if err != nil {
		t.Fatal(err)
	}
	k := DemandKey{Scope: fmt.Sprintf("provider:%d", key), Model: route.Alias, Protocol: "responses", CostClass: "low:4:0", Binding: "free"}
	if in := readPlanRoutes(t, s, QuotaPlannerOptions{}, k); hasPlanCapacity(in) {
		t.Fatal("missing quote contributed capacity")
	}
	// A retry follows the first attempt within the original turn's
	// deadline. Keep the synthetic price valid through both attempts.
	expires := time.Now().Add(45 * time.Minute)
	opts := QuotaPlannerOptions{Policy: ChannelPolicy{Mode: "performance"}, ChannelQuote: func(_ context.Context, _ database.ProviderRoute, tgt database.ProviderTarget, _ DemandKey) (ChannelMetrics, map[string]int64, time.Time, error) {
		currency, dim := tgt.Currency, "spend:"+tgt.Currency+":day"
		if tgt.Product == "pass" {
			currency, dim = "credits", "wallet:batch"
		}
		return ChannelMetrics{Currency: currency, CostMinor: 7, P95Millis: float64(tgt.AccountID)}, map[string]int64{dim: 7}, expires, nil
	}}
	in := readPlanRoutes(t, s, opts, k)
	if len(in.Routes[k]) != 3 || len(in.Channels) != 1 || len(in.Channels[0].Metrics) != 3 {
		t.Fatalf("expected three quoted choices, got %d", len(in.Routes[k]))
	}
	for _, r := range in.Routes[k] {
		if !r.Expires.Equal(expires) || r.PaidAllowed == (r.Platform == "kilo") {
			t.Fatal("wrong price expiry or charge class")
		}
	}
	t.Run("chat_bridge_and_conflicting_classes", func(t *testing.T) {
		chat := k
		chat.Protocol, chat.CostClass = "chat", "low:4"
		plan := readPlanRoutes(t, s, opts, k, chat)
		if len(plan.Routes[k]) != 3 || len(plan.Routes[chat]) != 2 || len(plan.Channels) != 0 {
			t.Fatal("chat must require streaming and cannot reuse a different capability set")
		}
		for _, edge := range plan.Routes[chat] {
			if edge.Platform == "deepseek" {
				t.Fatal("non-streaming model was offered to chat")
			}
		}
	})
	t.Run("alias_and_target_permissions", func(t *testing.T) {
		defer func() {
			if e := s.db.UpdateAPIKeyLimits(ctx, key, database.APIKeyLimits{}); e != nil {
				t.Error(e)
			}
		}()
		for _, allowed := range [][]string{{k.Model}, {"sample"}, {k.Model, "sample"}} {
			if e := s.db.UpdateAPIKeyLimits(ctx, key, database.APIKeyLimits{ModelAllow: allowed}); e != nil {
				t.Fatal(e)
			}
			plan := readPlanRoutes(t, s, opts, k)
			if hasPlanCapacity(plan) != (len(allowed) == 2) {
				t.Fatalf("need permission for both alias and actual model: %v", allowed)
			}
		}
	})
	t.Run("quote_over_ceiling", func(t *testing.T) {
		over := opts
		over.ChannelQuote = func(ctx context.Context, route database.ProviderRoute, tgt database.ProviderTarget, key DemandKey) (ChannelMetrics, map[string]int64, time.Time, error) {
			m, costs, until, e := opts.ChannelQuote(ctx, route, tgt, key)
			if tgt.PaidLimitMinor > 0 {
				m.CostMinor = tgt.PaidLimitMinor + 1
				costs["spend:"+tgt.Currency+":day"] = m.CostMinor
			}
			return m, costs, until, e
		}
		plan := readPlanRoutes(t, s, over, k)
		if len(plan.Routes[k]) != 1 || plan.Routes[k][0].Platform != "kilo" || len(plan.Channels) != 0 {
			t.Fatal("over-limit quote contributed paid capacity")
		}
	})
	t.Run("published_order", func(t *testing.T) {
		s.SetSchedulerMode(SchedulerModeQuotaPaced)
		// Install a reader without a background writer. Publish one
		// immutable plan through the real fenced SQLite transaction.
		opts.PolicyVersion = 1
		s.quotaPlanning.Store(&quotaPlanning{s: s, opts: opts})
		defer s.quotaPlanning.Store(nil)
		lease, e := s.db.AcquireQuotaPlanLease(ctx, QuotaPlanPool, "routes", 1, time.Minute)
		if e != nil {
			t.Fatal(e)
		}
		in.Stamp, e = s.db.QuotaPlanStamp(ctx)
		if e != nil {
			t.Fatal(e)
		}
		plan, e := Build(ctx, in)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = s.PublishPlan(ctx, lease, plan); e != nil {
			t.Fatal(e)
		}
		candidates := map[int64]ProviderCandidate{}
		for _, target := range route.Targets {
			p, e := s.db.ProviderResource(ctx, target.AccountID)
			if e != nil {
				t.Fatal(e)
			}
			candidates[target.AccountID] = ProviderCandidate{Resource: p}
		}
		ranked, events, e := ExplainRoute(route, key, 0, ProviderBinding{}, ProviderNeeds{}, candidates)
		if e != nil || len(ranked) != 3 || ranked[0].Platform != "kilo" {
			t.Fatal("bad baseline", e)
		}
		got, report := s.OrderPlannedProviders(ctx, route, 0, ProviderBinding{}, ranked, events)
		if got[0].Platform != "openai" || report[0].AccountID != got[0].Target.AccountID || report[0].Action != "selected" {
			t.Fatal("preview did not follow the plan", got, report)
		}
		s.InvalidateQuotaPlan("test")
		got, report = s.OrderPlannedProviders(ctx, route, 0, ProviderBinding{}, ranked, events)
		if !reflect.DeepEqual(got, ranked) || !reflect.DeepEqual(report, events) {
			t.Fatal("used an invalidated plan")
		}
	})
	tools := k
	tools.CostClass = "low:4:2"
	pinned := k
	pinned.Binding, pinned.Subject = "strict", accountPlanKey(route.Targets[1].AccountID)
	in = readPlanRoutes(t, s, opts, tools, pinned)
	if len(in.Routes[tools]) != 1 || in.Routes[tools][0].Platform != "openai" || len(in.Routes[pinned]) != 1 || in.Routes[pinned][0].Platform != "deepseek" {
		t.Fatal("capability or strict owner bypass")
	}
	t.Run("manual", func(t *testing.T) {
		manual := k
		manual.Binding = "manual"
		if hasPlanCapacity(readPlanRoutes(t, s, opts, manual)) {
			t.Fatal("manual demand used an auto alias")
		}
		target := route.Targets[0]
		target.AllowPaidFallback, target.AllowCrossPlatformFallback = false, false
		manual.Model = "provider/openai/sample"
		if _, e := s.db.SaveProviderRoute(ctx, database.ProviderRoute{KeyID: key, Alias: manual.Model, Enabled: true, Mode: "manual", Targets: []database.ProviderTarget{target}}); e != nil {
			t.Fatal(e)
		}
		wrong := manual
		wrong.Subject = accountPlanKey(route.Targets[1].AccountID)
		auto := manual
		auto.Binding = "free"
		plan := readPlanRoutes(t, s, opts, manual, wrong, auto)
		if len(plan.Routes[manual]) != 1 || plan.Routes[manual][0].ID != target.AccountID || len(plan.Routes[wrong])+len(plan.Routes[auto]) != 0 || len(plan.Channels) != 0 {
			t.Fatal("manual demand migrated between targets")
		}
	})
	t.Run("model_rule", func(t *testing.T) {
		rules := []database.APIKeyModelRequestLimit{{ID: "one", Model: "*", MaxRequests: 2, Timezone: "UTC", ResetWeekday: 1 + (int(time.Now().UTC().Weekday())+1)%7}}
		if e := s.db.UpdateAPIKeyLimits(ctx, key, database.APIKeyLimits{ModelRequestLimits: rules}); e != nil {
			t.Fatal(e)
		}
		defer func() {
			if e := s.db.UpdateAPIKeyLimits(ctx, key, database.APIKeyLimits{}); e != nil {
				t.Error(e)
			}
		}()
		if exhausted, e := s.db.ConsumeAPIKeyModelRequest(ctx, key, "before", "sample", rules, time.Now()); e != nil || exhausted != nil {
			t.Fatal("seed usage", e)
		}
		plan := readPlanRoutes(t, s, opts, k, tools)
		var dim string
		for _, r := range append(plan.Routes[k], plan.Routes[tools]...) {
			if len(r.Budget.Windows) != 2 {
				t.Fatal("alias and actual model must use one matching rule")
			}
			w := r.Budget.Windows[1]
			if !w.HardOnly || w.Remaining() != 1 || !strings.HasPrefix(w.Dimension, "requests:logical:") || r.Budget.Shared[w.Dimension] == "" || (dim != "" && w.Dimension != dim) {
				t.Fatal("missing or inconsistent shared weekly limit")
			}
			dim = w.Dimension
		}
		if len(plan.Routes[k]) != 3 || len(plan.Routes[tools]) != 1 {
			t.Fatal("wrong eligible set")
		}
		res, e := Replay(ctx, plan, 0)
		if e != nil || res.Sent != 1 || res.Misses != 1 {
			t.Fatalf("repeated allowance: sent=%d misses=%d err=%v", res.Sent, res.Misses, e)
		}
		plan.Loads = plan.Loads[:1]
		plan.Loads[0].Attempts = 2
		res, e = Replay(ctx, plan, 0)
		if e != nil || res.Sent != 2 || res.Misses != 0 {
			t.Fatalf("logical retry: sent=%d misses=%d err=%v segments=%+v", res.Sent, res.Misses, e, res.Segments)
		}
		used, e := s.db.GetAPIKeyModelRequestUsage(ctx, key, rules, time.Now())
		if e != nil || len(used) != 1 || used[0].Used != 1 {
			t.Fatal("projection touched the weekly counter", e)
		}
	})
	expires = time.Now().Add(-time.Second)
	if in = readPlanRoutes(t, s, opts, k); hasPlanCapacity(in) {
		t.Fatal("expired quote contributed capacity")
	}
	expires = time.Now().Add(time.Hour)
	route.Targets[0].AllowPaidFallback = false
	route.Targets[1].AllowCrossPlatformFallback = false
	if _, err = s.db.SaveProviderRoute(ctx, route); err != nil {
		t.Fatal(err)
	}
	in = readPlanRoutes(t, s, opts, k)
	if len(in.Routes[k]) != 1 || in.Routes[k][0].Platform != "kilo" || len(in.Channels) != 0 {
		t.Fatal("paid or cross-platform fallback bypass")
	}
}

func TestQuotaPlanRoutesNativeEligibility(t *testing.T) {
	s, key := planRouteFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Add(-time.Second)
	id, err := s.db.InsertAccountWithCredentials(ctx, "native", map[string]any{
		"access_token": uuid.NewString(), "account_id": "work", "plan_type": "pro",
		"expires_at": now.Add(time.Hour).Format(time.RFC3339),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.LoadAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	a := s.FindByID(id)
	b := planRouteBinding(t, s, QuotaAccountRef(a))
	if err = s.db.ConfigureQuotaBudget(ctx, database.QuotaBudget{Subject: b.Subject, Limits: BudgetLimits{Safe: 2}, Windows: []BudgetWindow{pacedWindow(QuotaLong, now, 168, 2), pacedWindow(QuotaSpark, now, 5, 2)}}, 0); err != nil {
		t.Fatal(err)
	}
	k := DemandKey{Scope: strconv.FormatInt(key, 10), Model: "gpt-5.3-codex-spark", Protocol: "responses", CostClass: "medium:4", Binding: "free"}
	if hasPlanCapacity(readPlanRoutes(t, s, QuotaPlannerOptions{}, k)) {
		t.Fatal("Spark used the ordinary long window before confirmation")
	}
	b.Windows, b.ValidFrom = append(b.Windows, QuotaSpark), now
	if err = s.db.BindQuotaSubject(ctx, b, 1); err != nil {
		t.Fatal(err)
	}
	unsupported := k
	unsupported.Protocol = "realtime"
	plan := readPlanRoutes(t, s, QuotaPlannerOptions{}, k, unsupported)
	if len(plan.Routes[k]) != 1 || len(plan.Routes[unsupported]) != 0 {
		t.Fatal("unsupported protocol or missing eligible Spark plan")
	}
	for _, plans := range [][2]string{{"free", "pro"}, {"pro", "api"}, {"pro", "pro"}} {
		a.mu.Lock()
		a.PlanType = plans[0]
		a.mu.Unlock()
		if err = s.db.UpdateCredentials(ctx, id, map[string]any{"plan_type": plans[1]}); err != nil {
			t.Fatal(err)
		}
		if hasPlanCapacity(readPlanRoutes(t, s, QuotaPlannerOptions{}, k)) != (plans == [2]string{"pro", "pro"}) {
			t.Fatalf("Spark eligibility mismatch on local and persisted plans %v", plans)
		}
	}
	accountEnd, modelEnd := now.Add(2*time.Minute), now.Add(5*time.Minute)
	s.setCachedAccountCooldown(id, "rate_limited", accountEnd)
	s.setCachedModelCooldown(id, ModelCooldown{Model: k.Model, ResetAt: modelEnd})
	normal := k
	normal.Model = "sample"
	plan = readPlanRoutes(t, s, QuotaPlannerOptions{}, k, normal)
	for demand, want := range map[DemandKey]time.Time{k: modelEnd, normal: accountEnd} {
		edges := plan.Routes[demand]
		if len(edges) != 1 || len(edges[0].Offline) != 1 || !edges[0].Offline[0].End.Equal(want) {
			t.Fatalf("wrong cached cooldown on %s", demand.Model)
		}
		only := QuotaLong
		if demand == k {
			only = QuotaSpark
		}
		if len(edges[0].Costs) != 1 || edges[0].Costs[only] <= 0 {
			t.Fatalf("wrong subscription family on %s", demand.Model)
		}
	}
	if !a.IsAvailable() || a.IsModelRateLimited(k.Model) {
		t.Fatal("projection changed live cooldowns")
	}
}
