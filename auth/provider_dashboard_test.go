package auth

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/codex2api/database"
	"github.com/google/uuid"
)

func TestProviderDashboardSixChannels(t *testing.T) {
	s, key := planRouteFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Add(-time.Minute)
	until := now.Add(2 * time.Hour)
	route := database.ProviderRoute{KeyID: key, Alias: "provider/auto/fixture", Mode: "auto", Enabled: true}
	budgets := map[string]database.QuotaBudget{}
	for _, platform := range []string{"codex", "kilo", "openai", "deepseek", "bailian", "ark"} {
		spec := providerSpecs[platform]
		p := database.ProviderResource{Platform: platform, Region: spec.region, Protocol: spec.protocol, Product: spec.product, Enabled: true, EntitlementVerified: platform == "kilo", BillingScope: "personal/project", Models: []database.ProviderModel{{Model: "fixture-" + platform, Stream: true, Tools: true}}}
		secret := uuid.NewString()
		var err error
		if platform == "codex" {
			p.AccountID, err = s.db.InsertAccountWithCredentials(ctx, "subscription", map[string]any{"access_token": secret, "account_id": "work", "plan_type": "pro", "expires_at": until.Format(time.RFC3339), "models": []string{p.Models[0].Model}}, "")
			if err != nil {
				t.Fatal(err)
			}
			if err = s.LoadAccountByID(ctx, p.AccountID); err != nil {
				t.Fatal(err)
			}
			secret = ""
		}
		p, err = s.db.SaveProviderResource(ctx, p, secret)
		if err != nil {
			t.Fatal(err)
		}
		target := database.ProviderTarget{AccountID: p.AccountID, Model: p.Models[0].Model, Region: p.Region, Product: p.Product, Version: p.Version, AllowCrossPlatformFallback: true}
		ref := database.QuotaRef{AccountID: p.AccountID, Source: "provider", Platform: p.Platform, Product: p.Product, BillingScope: p.BillingScope}
		var ws []BudgetWindow
		if platform == "codex" {
			ref = QuotaAccountRef(s.FindByID(p.AccountID))
			ws = []BudgetWindow{pacedWindow(QuotaLong, now, 168, 1)}
		} else {
			unit := ProviderCurrency(p)
			dim := "wallet:sample"
			if platform != "kilo" {
				target.PaidLimitMinor, target.DailyLimitMinor, target.Currency, target.AllowPaidFallback = 200, 100, unit, true
				dim = "spend:" + unit + ":day"
			}
			ws = []BudgetWindow{{Dimension: dim, Target: 100, Standard: 1, HardOnly: true, Last: now, Reset: until, FreshUntil: until, Generation: "1"}}
			if platform == "kilo" {
				ws[0].WalletScale = 1000
			}
			_, err = s.db.SaveProviderPrice(ctx, database.ProviderPrice{Platform: p.Platform, Product: p.Product, Model: target.Model, Unit: unit, Scale: 100, Source: "fixture", ValidFrom: now, ValidUntil: until, Verified: true, Tiers: []database.ProviderPriceTier{{Name: "basic", InputPerMillion: 10, OutputPerMillion: 15}}})
			if err != nil {
				t.Fatal(err)
			}
		}
		b := planRouteBinding(t, s, ref)
		if err = s.db.ConfigureQuotaBudget(ctx, database.QuotaBudget{Subject: b.Subject, Limits: BudgetLimits{Safe: 2}, Windows: ws}, 0); err != nil {
			t.Fatal(err)
		}
		snapshot, err := s.db.QuotaBudget(ctx, b.Subject)
		if err != nil {
			t.Fatal(err)
		}
		budgets[b.Subject] = snapshot
		route.Targets = append(route.Targets, target)
	}
	route, err := s.db.SaveProviderRoute(ctx, route)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.db.GetAPIKeyByID(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	_, auditBefore, err := s.db.ProviderAudit(ctx, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	view := func(version int64) (ProviderRoutePreview, error) {
		return s.PreviewProviderRoute(ctx, key, route.Alias, "127.0.0.1", version, 0, ProviderNeeds{Stream: true, Tools: true}, 4, "")
	}
	first, err := view(1)
	if err != nil || !first.PreviewOnly || first.Decision != "selected" || len(first.Candidates) != 6 {
		t.Fatalf("preview: %v %+v", err, first)
	}
	for _, entry := range first.Candidates {
		if entry.Action != "selected" && entry.Action != "eligible" {
			t.Fatalf("unexpected rejection %+v", entry)
		}
	}
	for range 99 {
		got, e := view(1)
		if e != nil || !reflect.DeepEqual(first, got) {
			t.Fatal("non-repeatable preview", e, got)
		}
	}
	for subject, before := range budgets {
		b, e := s.db.QuotaBudget(ctx, subject)
		if e != nil || !reflect.DeepEqual(b, before) {
			t.Fatal("preview mutated budget", e)
		}
	}
	after, err := s.db.GetAPIKeyByID(ctx, key)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("preview altered key usage", err)
	}
	if _, n, err := s.db.ProviderAudit(ctx, 100, 0); err != nil || n != auditBefore {
		t.Fatal("unexpected audit write", n, err)
	}
	if _, err = view(2); !errors.Is(err, database.ErrProviderConflict) {
		t.Fatal("stale preview", err)
	}
	native := route.Targets[0]
	acc := s.FindByID(native.AccountID)
	assertHeld := func() {
		t.Helper()
		res, e := view(1)
		if e != nil {
			t.Fatal(e)
		}
		for _, v := range res.Candidates {
			if v.AccountID != native.AccountID {
				continue
			}
			if v.Action != "excluded" || v.Reason != "unavailable" {
				t.Fatal("unsafe preview", v)
			}
			return
		}
		t.Fatal("missing authorized candidate")
	}
	if err = s.db.SetModelCooldown(ctx, native.AccountID, native.Model, "limited", until); err != nil {
		t.Fatal(err)
	}
	assertHeld()
	if acc.IsModelRateLimited(native.Model) {
		t.Fatal("preview changed local cooldown")
	}
	if err = s.db.ClearModelCooldown(ctx, native.AccountID, native.Model); err != nil {
		t.Fatal(err)
	}
	acc.mu.Lock()
	expiry := acc.ExpiresAt
	acc.ExpiresAt = now
	acc.mu.Unlock()
	assertHeld()
	acc.mu.Lock()
	acc.ExpiresAt = expiry
	acc.mu.Unlock()
	acc.SetDispatchCountLimit(1)
	if !acc.reserveDispatchCount(time.Now()).HitLimit {
		t.Fatal("invalid dispatch fixture")
	}
	assertHeld()
	acc.SetDispatchCountLimit(0)
	if !ResinEgressEnabled() {
		s.SetProxyPoolEnabled(true)
		assertHeld()
		s.SetProxyPoolEnabled(false)
	}
	if resumed, e := view(1); e != nil || !reflect.DeepEqual(first, resumed) {
		t.Fatal("stale eligibility after recovery", resumed, e)
	}
	for i, only := range route.Targets {
		if err = s.db.UpdateAPIKeyLimits(ctx, key, database.APIKeyLimits{ModelAllow: []string{route.Alias, only.Model}}); err != nil {
			t.Fatal(err)
		}
		v, e := view(1)
		if e != nil || len(v.Candidates) != 1 || v.Candidates[0].AccountID != only.AccountID {
			t.Fatalf("key leaks target %d: %v %+v", i, e, v)
		}
	}
	if err = s.db.UpdateAPIKeyLimits(ctx, key, database.APIKeyLimits{ModelAllow: []string{"unrelated"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = view(99); !errors.Is(err, ErrProviderDenied) {
		t.Fatal("stale check before scope", err)
	}
	if _, err = s.db.VerifiedProviderPrice(ctx, database.ProviderPrice{Platform: "deepseek", Product: "api", Unit: "USD", Model: "fixture-deepseek"}, now, false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("cross-currency price lookup", err)
	}
}

func TestProviderDashboardSyntheticBills(t *testing.T) {
	now := time.Now()
	for _, platform := range []string{"kilo", "deepseek", "openai", "bailian", "ark"} {
		p := database.ProviderPrice{Platform: platform, Product: providerSpecs[platform].product, Model: "m", Unit: providerSpecs[platform].currency, Scale: 1_000_000, Source: "operator", ValidFrom: now, ValidUntil: now.Add(time.Hour), Tiers: []database.ProviderPriceTier{{Name: "basic", UpToInput: 100, InputPerMillion: 1_000_000, CachedPerMillion: 500_000, OutputPerMillion: 2_000_000}, {Name: "large", InputPerMillion: 3_000_000}}}
		if platform == "kilo" {
			p.Unit = "credits"
		}
		b, err := ProviderPriceQuote(p, 100, 50, 20)
		if err != nil || b.Amount != 115 {
			t.Fatal(platform, b.Amount, err)
		}
		b, err = ProviderPriceQuote(p, 101, 0, 0)
		if err != nil || b.Amount != 303 {
			t.Fatal(platform, b.Amount, err)
		}
		for j, change := range []func(*database.ProviderPrice){func(p *database.ProviderPrice) { p.Source = "sk-private" }, func(p *database.ProviderPrice) { p.Unit = "pp" }, func(p *database.ProviderPrice) { p.Scale = -1 }, func(p *database.ProviderPrice) { p.Tiers = p.Tiers[:1] }, func(p *database.ProviderPrice) { p.Product = "other" }} {
			bad := p
			change(&bad)
			if _, err := ProviderPriceQuote(bad, 10, 0, 0); err == nil {
				t.Fatal(fmt.Sprintf("accepted invalid price %s/%d", platform, j))
			}
		}
	}
}
