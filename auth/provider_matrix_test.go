package auth

import (
	"errors"
	"testing"

	"github.com/codex2api/database"
)

// Adding a product or origin requires an explicit compatibility review.
// These are the pinned, local protocol contracts, not inferred cloud features.
func TestProviderProtocolMatrixCatalog(t *testing.T) {
	catalog := []struct{ platform, product, region, protocol string }{
		{"codex", "subscription", "global", "codex"},
		{"openai", "api", "global", "responses"},
		{"deepseek", "api", "cn", "responses"},
		{"bailian", "payg", "cn-beijing", "responses"},
		{"ark", "payg", "cn-beijing", "responses"},
		{"kilo", "pass", "global", "chat"},
	}
	if len(providerSpecs) != len(catalog) {
		t.Fatal("unreviewed provider catalogue change")
	}
	for _, x := range catalog {
		t.Run(x.platform, func(t *testing.T) {
			p := ProviderProfile{
				Platform: x.platform, Product: x.product, Region: x.region, Protocol: x.protocol,
				BillingScope: "personal/fixture", Enabled: true, AccountID: 1, Version: 2,
				Models: []database.ProviderModel{{Model: "fixture", Stream: true, Tools: true}},
			}
			if err := ValidateResource(p); err != nil {
				t.Fatal(err)
			}
			for _, mutate := range []func(*ProviderProfile){
				func(q *ProviderProfile) { q.Region = "unverified" },
				func(q *ProviderProfile) { q.Protocol = "unverified" },
				func(q *ProviderProfile) { q.Product = "coding-plan" },
			} {
				q := p
				mutate(&q)
				if err := ValidateResource(q); !errors.Is(err, ErrProviderPolicy) {
					t.Fatal("unreviewed catalog entry accepted")
				}
			}
			for _, operation := range []string{"compact", "ws", "models"} {
				if _, err := ResolveProviderEndpoint(p, operation); !errors.Is(err, ErrProviderPolicy) {
					t.Fatalf("unreviewed operation accepted: %s", operation)
				}
			}
			n := ProviderNeeds{Stream: true, Tools: true}
			if !n.SupportedByResource(p, "fixture") || n.SupportedByResource(p, "other") {
				t.Fatal("model grants not exact")
			}
			n.Parallel = true
			if n.SupportedByResource(p, "fixture") {
				t.Fatal("parallelism inferred from tool support")
			}
		})
	}
}

func TestProviderProtocolMatrixWalletScope(t *testing.T) {
	const model = "compat-mini"
	var previousSubject string
	for _, scope := range []string{"personal/fixture", "organization/fixture"} {
		ref := database.QuotaRef{AccountID: 1, Source: "provider", Platform: "kilo", Product: "pass", BillingScope: scope}
		b, err := ResolveQuotaSubject(ref, QuotaEvidence{})
		if err != nil || b.Scope != "wallet" || b.Subject == "" || b.Subject == previousSubject {
			t.Fatal("wallet scopes coalesced", err)
		}
		previousSubject = b.Subject
		resource := ProviderProfile{
			Platform: "kilo", Product: "pass", Region: "global", Protocol: "chat", BillingScope: scope,
			Enabled: true, AccountID: 1, Version: 2, Models: []database.ProviderModel{{Model: model, Stream: true}},
		}
		route := database.ProviderRoute{
			KeyID: 5, Version: 1, Mode: "auto", Enabled: true, Alias: "provider/auto/kilo-display",
			Targets: []database.ProviderTarget{{AccountID: 1, Version: 2, Product: "pass", Region: "global", Model: model}},
		}
		for _, verified := range []bool{false, true} {
			resource.EntitlementVerified = verified
			d, err := ResolveRoute(route, 5, 0, ProviderBinding{}, ProviderNeeds{Stream: true}, map[int64]ProviderCandidate{1: {Resource: resource}})
			if !verified && (!errors.Is(err, ErrProviderBudget) || len(d) != 0) {
				t.Fatal("unverified wallet entered subscription-only pool")
			}
			if verified && (err != nil || len(d) != 1 || d[0].Reason != "subscription") {
				t.Fatal("verified pass unavailable", err)
			}
		}
	}
}
