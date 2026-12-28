package auth

import (
	"errors"
	"github.com/codex2api/database"
	"reflect"
	"testing"
)

func TestProviderRouteReplay(t *testing.T) {
	candidates := map[int64]ProviderCandidate{}
	r := database.ProviderRoute{KeyID: 9, Version: 2, Alias: "provider/auto/coding", Mode: "auto", Enabled: true}
	for i, platform := range []string{"openai", "kilo", "codex", "deepseek", "ark", "bailian"} {
		spec := providerSpecs[platform]
		p := ProviderProfile{AccountID: int64(i + 1), Version: 1, Platform: platform, Product: spec.product, Region: spec.region, Protocol: spec.protocol, BillingScope: "personal/shared", Enabled: true, Models: []database.ProviderModel{{Model: "m", Stream: true}}}
		if ValidateResource(p) != nil {
			t.Fatal(platform)
		}
		if _, err := ResolveProviderEndpoint(p, "models"); err == nil {
			t.Fatal("unsupported operation")
		}
		target := database.ProviderTarget{AccountID: p.AccountID, Product: p.Product, Version: 1, Model: "m", Region: spec.region}
		if platform != "kilo" && platform != "codex" {
			target.Currency = spec.currency
			target.PaidLimitMinor = 10
			target.AllowPaidFallback = true
		}
		target.AllowCrossPlatformFallback = true
		r.Targets = append(r.Targets, target)
		candidates[p.AccountID] = ProviderCandidate{Resource: p}
	}
	t.Run("quota_preview", func(t *testing.T) {
		before := candidates[6]
		hidden := before
		hidden.Denied = true
		candidates[6] = hidden
		defer func() { candidates[6] = before }()
		view, events, e := ExplainRoute(r, 9, 0, ProviderBinding{}, ProviderNeeds{}, candidates)
		sent, err := ResolveRoute(r, 9, 0, ProviderBinding{}, ProviderNeeds{}, candidates)
		if e != nil || err != nil || len(view) != 4 || !reflect.DeepEqual(view, sent) {
			t.Fatalf("preview differs from route: %v %v", e, err)
		}
		var denied bool
		for _, event := range events {
			if event.AccountID == 6 || event.RouteVersion != r.Version {
				t.Fatal("hidden resource or stale preview")
			}
			if event.AccountID == 2 && event.Reason == "paid_fallback_disabled" {
				denied = true
			}
		}
		if !denied {
			t.Fatal("missing exclusion")
		}
		if _, events, err = ExplainRoute(r, 10, 0, ProviderBinding{}, ProviderNeeds{}, candidates); len(events) != 0 || !errors.Is(err, ErrProviderDenied) {
			t.Fatal("cross-key leak")
		}
		for _, invalid := range []struct {
			pin     int64
			binding ProviderBinding
		}{{pin: -1}, {binding: ProviderBinding{AccountID: -1, Alias: r.Alias, Version: r.Version}}} {
			view, events, e := ExplainRoute(r, 9, invalid.pin, invalid.binding, ProviderNeeds{}, candidates)
			sent, err := ResolveRoute(r, 9, invalid.pin, invalid.binding, ProviderNeeds{}, candidates)
			if !errors.Is(e, ErrProviderDenied) || !errors.Is(err, ErrProviderDenied) || len(events)+len(view)+len(sent) != 0 {
				t.Fatal("invalid owner fell through to automatic selection")
			}
		}
	})
	for i := 0; i < 1000; i++ {
		d, err := ResolveRoute(r, 9, 0, ProviderBinding{}, ProviderNeeds{}, candidates)
		if err != nil || len(d) != 5 || d[0].Target.AccountID != 3 || d[1].Target.AccountID != 1 {
			t.Fatal(i, d, err)
		}
	}
	if _, err := ResolveRoute(r, 9, 2, ProviderBinding{}, ProviderNeeds{}, candidates); !errors.Is(err, ErrProviderBudget) {
		t.Fatal(err)
	}
	k := candidates[2]
	k.Resource.EntitlementVerified = true
	candidates[2] = k
	d, err := ResolveRoute(r, 9, 0, ProviderBinding{}, ProviderNeeds{}, candidates)
	if err != nil || d[0].Platform != "kilo" {
		t.Fatal(err, d)
	}
	bind := ProviderBinding{AccountID: 1, Alias: r.Alias, Version: 2}
	d, err = ResolveRoute(r, 9, 0, bind, ProviderNeeds{}, candidates)
	if err != nil || len(d) != 1 || d[0].Reason != "session" {
		t.Fatal(err, d)
	}
	if _, err = ResolveRoute(r, 9, 3, bind, ProviderNeeds{}, candidates); !errors.Is(err, ErrProviderDenied) {
		t.Fatal(err)
	}
	bind.Version = 1
	if _, err = ResolveRoute(r, 9, 0, bind, ProviderNeeds{}, candidates); !errors.Is(err, ErrProviderSession) {
		t.Fatal(err)
	}
	for _, v := range []string{"https://127.0.0.1", "169.254.169.254", "cn-beijing/v1", "global@internal", "global?x=1", "cn-beijing#frag", "https://api.openai.com/v1/v1"} {
		p := k.Resource
		p.Region = v
		if _, err := ResolveProviderEndpoint(p, p.Protocol); err == nil {
			t.Fatal(v)
		}
	}
	for i := range r.Targets {
		r.Targets[i].AllowCrossPlatformFallback = false
		r.Targets[i].AllowPaidFallback = false
	}
	r.Mode = "manual"
	r.Alias = "provider/openai/m"
	r.Targets[0].AllowPaidFallback = true
	if ValidateProviderRoute(r) == nil {
		t.Fatal("manual billing upgrade permitted")
	}
	r.Targets[0].AllowPaidFallback = false
	d, err = ResolveRoute(r, 9, 0, ProviderBinding{}, ProviderNeeds{}, candidates)
	if err != nil || len(d) != 1 || d[0].Platform != "openai" {
		t.Fatal("manual cross-platform", err, d)
	}
	r.Targets[0].Currency = "CNY"
	if _, err = ResolveRoute(r, 9, 0, ProviderBinding{}, ProviderNeeds{}, candidates); !errors.Is(err, ErrProviderDenied) {
		t.Fatal(err)
	}
}
