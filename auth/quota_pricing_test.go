package auth

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/codex2api/database"
)

func quotaCardForTest() (database.QuotaBill, QuotaPrice) {
	b := database.QuotaBill{ID: "line", Subject: "scope", Platform: "openai", Product: "api", Model: "model-a", RouteVersion: 3,
		InputTokens: 5000, CachedTokens: 2000, OutputTokens: 500, OccurredAt: time.Unix(1_700_000_000, 0).UTC()}
	p := QuotaPrice{Platform: b.Platform, Product: b.Product, Model: b.Model, Unit: "USD", Version: "v1", Scale: 1_000_000,
		Tiers: []QuotaPriceTier{
			{Name: "normal", UpToInput: 5000, InputPerMillion: 2_000_000, CachedPerMillion: 250_000, OutputPerMillion: 8_000_000},
			{Name: "long", InputPerMillion: 4_000_000, CachedPerMillion: 500_000, OutputPerMillion: 10_000_000},
		}}
	return b, p
}

func quotaTestPriceInputs(b database.QuotaBill) database.QuotaBill {
	b.Usage = &database.QuotaUsage{Schema: 1, Protocol: providerSpecs[b.Platform].protocol, ModelReported: true,
		Input:     database.QuotaCount{Value: b.InputTokens, State: "known", Source: "bill"},
		Cached:    database.QuotaCount{Value: b.CachedTokens, State: "known", Source: "bill"},
		Output:    database.QuotaCount{Value: b.OutputTokens, State: "known", Source: "bill"},
		Reasoning: database.QuotaCount{State: "missing"}, Total: database.QuotaCount{State: "missing"}}
	return b
}

func TestQuotaPricingRequiresEvidence(t *testing.T) {
	b, card := quotaCardForTest()
	if _, err := PriceQuotaBill(b, card); !errors.Is(err, ErrQuotaPrice) {
		t.Fatal("bare counts accepted", err)
	}
	b = quotaTestPriceInputs(b)
	b.Usage.Cached.Value++
	if _, err := PriceQuotaBill(b, card); !errors.Is(err, ErrQuotaPrice) {
		t.Fatal("projection mismatch accepted", err)
	}
}

func TestQuotaPricingLegacyEvidence(t *testing.T) {
	o, _, _ := quotaTestObserver(t)
	ctx := t.Context()
	ref := database.QuotaRef{Source: "provider", AccountID: 13, Platform: "openai", Product: "api", BillingScope: "project"}
	a := database.QuotaAttempt{ID: "historical", LogicalID: "d", Ref: ref, StartedAt: quotaEpoch}
	if err := o.start(ctx, a); err != nil {
		t.Fatal(err)
	}
	legacy := database.QuotaCompletion{ID: a.ID, Model: "model-a", Outcome: "billed", FinishedAt: quotaEpoch.Add(time.Second), InputTokens: 1000, OutputTokens: 100}
	if err := o.db.FinishQuotaAttempt(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	_, card := quotaCardForTest()
	if err := o.RecordPricedAttempt(ctx, a.ID, "charge", "", time.Time{}, card); !errors.Is(err, ErrQuotaPrice) {
		t.Fatalf("historical cache absence used as a known zero, got %v", err)
	}
}

func quotaTestUsageEvidence() database.QuotaUsage {
	return database.QuotaUsage{Schema: 1, Protocol: "responses", ModelReported: true,
		Input:     database.QuotaCount{Value: 1000, State: "known", Source: "input_tokens"},
		Cached:    database.QuotaCount{Value: 800, State: "known", Source: "input_tokens_details.cached_tokens"},
		Output:    database.QuotaCount{Value: 100, State: "known", Source: "output_tokens"},
		Reasoning: database.QuotaCount{Value: 80, State: "known", Source: "output_tokens_details.reasoning_tokens"},
		Total:     database.QuotaCount{Value: 1100, State: "known", Source: "total_tokens"}}
}

func TestQuotaPricingEvidence(t *testing.T) {
	o, _, _ := quotaTestObserver(t)
	verified := NewQuotaObserver(o.db, QuotaOptions{CacheAliases: []QuotaCacheAlias{{Platform: "deepseek", Protocol: "responses", Model: "actual", ResourceVersion: 5, Field: "prompt_cache_hit_tokens"}}})
	t.Cleanup(verified.Close)
	ctx := t.Context()
	ref := database.QuotaRef{Source: "provider", AccountID: 12, Platform: "deepseek", Product: "api", BillingScope: "project"}
	binding, err := o.binding(ctx, ref, quotaEpoch)
	if err != nil {
		t.Fatal(err)
	}
	card := QuotaPrice{Platform: ref.Platform, Product: ref.Product, Model: "actual", Unit: "CNY", Version: "v1", Scale: 1_000_000,
		Tiers: []QuotaPriceTier{{Name: "flat", InputPerMillion: 10_000_000, CachedPerMillion: 2_000_000, OutputPerMillion: 20_000_000}}}
	missing := database.QuotaCount{State: "missing"}
	for _, tc := range []struct {
		name   string
		change func(*database.QuotaUsage, *QuotaPrice)
		amount int64
	}{
		{"normal", nil, 5600},
		{"verified-alias", func(u *database.QuotaUsage, p *QuotaPrice) { u.Cached.Source = "prompt_cache_hit_tokens" }, 5600},
		{"reported-zero", func(u *database.QuotaUsage, p *QuotaPrice) { u.Cached.Value = 0 }, 12000},
		{"absent", func(u *database.QuotaUsage, p *QuotaPrice) { u.Cached = missing }, -1},
		{"invalid", func(u *database.QuotaUsage, p *QuotaPrice) {
			u.Cached = database.QuotaCount{State: "invalid", Source: "cached_tokens"}
		}, -1},
		{"conflict", func(u *database.QuotaUsage, p *QuotaPrice) {
			u.Cached = database.QuotaCount{State: "conflict", Source: "mixed"}
		}, -1},
		{"estimated", func(u *database.QuotaUsage, p *QuotaPrice) { u.Cached.Estimated = true }, -1},
		{"wrong-protocol", func(u *database.QuotaUsage, p *QuotaPrice) { u.Input.Source = "prompt_tokens" }, -1},
		{"unverified-alias", func(u *database.QuotaUsage, p *QuotaPrice) { u.Cached.Source = "prompt_cache_hit_tokens" }, -1},
		{"model", func(u *database.QuotaUsage, p *QuotaPrice) { u.ModelReported = false }, -1},
		{"no-input", func(u *database.QuotaUsage, p *QuotaPrice) { u.Input = missing }, -1},
		{"no-output", func(u *database.QuotaUsage, p *QuotaPrice) { u.Output = missing }, -1},
		{"irrelevant-output", func(u *database.QuotaUsage, p *QuotaPrice) { u.Output = missing; p.Tiers[0].OutputPerMillion = 0 }, 3600},
		{"irrelevant-input", func(u *database.QuotaUsage, p *QuotaPrice) { u.Input = missing; p.Tiers[0].InputPerMillion = 0 }, 3600},
		{"same-rate", func(u *database.QuotaUsage, p *QuotaPrice) {
			u.Cached = missing
			p.Tiers[0].CachedPerMillion = 10_000_000
		}, 12000},
		{"price-tier", func(u *database.QuotaUsage, p *QuotaPrice) {
			u.Input = missing
			u.Cached = missing
			p.Tiers[0].InputPerMillion = 0
			p.Tiers[0].CachedPerMillion = 0
			p.Tiers[0].UpToInput = 4000
		}, -1},
		{"too-much-cache", func(u *database.QuotaUsage, p *QuotaPrice) { u.Cached.Value = 1001 }, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, p := quotaTestUsageEvidence(), card
			p.Tiers = []QuotaPriceTier{card.Tiers[0]}
			if tc.change != nil {
				tc.change(&u, &p)
			}
			a := database.QuotaAttempt{ID: tc.name, LogicalID: "request", Model: "actual", Protocol: u.Protocol, ResourceVersion: 5, Ref: ref, StartedAt: quotaEpoch}
			if err := o.start(ctx, a); err != nil {
				t.Fatal(err)
			}
			c := database.QuotaCompletion{ID: a.ID, Outcome: "billed", Version: 1, Model: "actual", FinishedAt: quotaEpoch.Add(time.Minute),
				InputTokens: u.Input.Value, CachedTokens: u.Cached.Value, OutputTokens: u.Output.Value, ReasoningTokens: u.Reasoning.Value, Usage: &u}
			if err := o.db.FinishQuotaAttempt(ctx, c); err != nil {
				t.Fatal(err)
			}
			reconciler := o
			if tc.name == "verified-alias" {
				reconciler = verified
			}
			err := reconciler.RecordPricedAttempt(ctx, a.ID, a.ID, "", time.Time{}, p)
			if tc.amount < 0 && !errors.Is(err, ErrQuotaPrice) || tc.amount >= 0 && err != nil {
				t.Fatalf("price result %v, want amount %d", err, tc.amount)
			}
			records, err := o.db.QuotaBills(ctx, binding.Subject, "CNY")
			if err != nil {
				t.Fatal(err)
			}
			actual := int64(-1)
			for _, row := range records {
				if row.ID == tc.name {
					actual = row.Amount
				}
			}
			if actual != tc.amount {
				t.Fatalf("bill amount=%d want=%d", actual, tc.amount)
			}
		})
	}
}

func TestQuotaPricingFixedPoint(t *testing.T) {
	for _, tc := range []struct{ platform, product, unit string }{
		{"openai", "api", "USD"}, {"deepseek", "api", "CNY"}, {"bailian", "payg", "CNY"}, {"ark", "payg", "CNY"}, {"kilo", "pass", "credits"},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			b, p := quotaCardForTest()
			b.Platform, b.Product = tc.platform, tc.product
			p.Platform, p.Product, p.Unit = tc.platform, tc.product, tc.unit
			if tc.unit == "credits" {
				b.Batch = "wallet-1"
				b.ExpiresAt = b.OccurredAt.Add(time.Hour)
			}
			for i := int64(0); i < 100; i++ {
				b.InputTokens = 5000 + i
				b.CachedTokens = 2000 + i
				got, err := PriceQuotaBill(quotaTestPriceInputs(b), p)
				expect, tier := int64(18_000)+(i+1)/2, "long"
				if i == 0 {
					expect, tier = 10500, "normal"
				}
				if err != nil || got.Tier != tier || got.Amount != expect || got.Scale != p.Scale || got.Unit != p.Unit ||
					got.PriceVersion != p.Version || got.Batch != b.Batch || got.ExpiresAt != b.ExpiresAt {
					t.Fatal(i, got, err)
				}
				again, err := PriceQuotaBill(got, p)
				if err != nil || got != again {
					t.Fatal("replay repriced the same line", err)
				}
			}
		})
	}
}

func TestQuotaPricingRoundingAndOverflow(t *testing.T) {
	b, p := quotaCardForTest()
	b.InputTokens, b.CachedTokens, b.OutputTokens = 2, 1, 1
	p.Tiers = []QuotaPriceTier{{Name: "standard", InputPerMillion: 200_000, CachedPerMillion: 200_000, OutputPerMillion: 200_000}}
	got, err := PriceQuotaBill(quotaTestPriceInputs(b), p)
	if err != nil || got.Amount != 1 {
		t.Fatal("per-component rounding drift", got, err)
	}
	b.InputTokens, b.CachedTokens, b.OutputTokens = 1_000_000, 0, 0
	p.Tiers[0].InputPerMillion = math.MaxInt64
	got, err = PriceQuotaBill(quotaTestPriceInputs(b), p)
	if err != nil || got.Amount != math.MaxInt64 {
		t.Fatal("intermediate overflow", got, err)
	}
	b.InputTokens++
	if _, err = PriceQuotaBill(quotaTestPriceInputs(b), p); !errors.Is(err, ErrQuotaPrice) {
		t.Fatal("final overflow accepted")
	}
}

func TestQuotaPricingRejectsConflicts(t *testing.T) {
	for _, change := range []func(*database.QuotaBill, *QuotaPrice){
		func(b *database.QuotaBill, p *QuotaPrice) { b.CachedTokens = b.InputTokens + 1 },
		func(b *database.QuotaBill, p *QuotaPrice) { b.InputTokens = -1 },
		func(b *database.QuotaBill, p *QuotaPrice) { b.OutputTokens = -1 },
		func(b *database.QuotaBill, p *QuotaPrice) { b.Unit = "CNY" },
		func(b *database.QuotaBill, p *QuotaPrice) { b.External = true },
		func(b *database.QuotaBill, p *QuotaPrice) { b.PriceVersion = "v2" },
		func(b *database.QuotaBill, p *QuotaPrice) { b.Tier = "long" },
		func(b *database.QuotaBill, p *QuotaPrice) { b.Scale = 100 },
		func(b *database.QuotaBill, p *QuotaPrice) { b.ExpiresAt = b.OccurredAt },
		func(b *database.QuotaBill, p *QuotaPrice) { b.Amount = 100 },
		func(b *database.QuotaBill, p *QuotaPrice) { p.Model = "model-b" },
		func(b *database.QuotaBill, p *QuotaPrice) { p.Tiers[1].InputPerMillion = -1 },
		func(b *database.QuotaBill, p *QuotaPrice) { p.Tiers[0].UpToInput = 0 },
		func(b *database.QuotaBill, p *QuotaPrice) { p.Tiers[1].UpToInput = 1 },
		func(b *database.QuotaBill, p *QuotaPrice) { p.Tiers[1].Name = "normal" },
		func(b *database.QuotaBill, p *QuotaPrice) { p.Tiers = nil },
		func(b *database.QuotaBill, p *QuotaPrice) { p.Tiers = p.Tiers[:1]; b.InputTokens++ },
		func(b *database.QuotaBill, p *QuotaPrice) { p.Unit = "credits" },
		func(b *database.QuotaBill, p *QuotaPrice) {
			p.Platform, b.Platform = "codex", "codex"
			p.Product, b.Product = "subscription", "subscription"
			p.Unit = "pp"
		},
	} {
		b, p := quotaCardForTest()
		change(&b, &p)
		if got, err := PriceQuotaBill(quotaTestPriceInputs(b), p); !errors.Is(err, ErrQuotaPrice) || got != (database.QuotaBill{}) {
			t.Fatal("bad charge", got, err)
		}
	}
}
