package proxy

import (
	"net/http"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

// The admin catalog can price a trusted bound, but a price alone must
// never grant permission, act as a token ceiling or enable an adapter.
func TestProviderDashboardPriceAtAdmission(t *testing.T) {
	ctx := t.Context()
	f := newProviderFixture(t)
	p, route := f.add(t, providerCases[1])
	quotaFixtureBudget(t, f, p, "spend:USD:day")
	at := time.Now().UTC().Add(-time.Minute)
	card := database.ProviderPrice{Platform: p.Platform, Product: p.Product, Model: "mini", Unit: "USD", Scale: 100, ValidFrom: at, ValidUntil: at.Add(time.Hour), Source: "fixture", Tiers: []database.ProviderPriceTier{{Name: "base", InputPerMillion: 10000, CachedPerMillion: 10000, OutputPerMillion: 10000}}}
	save := func() {
		t.Helper()
		var err error
		card, err = f.h.db.SaveProviderPrice(ctx, card)
		if err != nil {
			t.Fatal(err)
		}
	}
	save()
	lockedUntil := card.ValidUntil
	hits := 0
	f.h.providerLab.transport = mockProvider(func(r *http.Request) (*http.Response, error) {
		hits++
		rec, state, err := f.h.db.QuotaReservationByID(ctx, QuotaWriteID(r.Context()))
		if err != nil || state != "sending" || rec.CatalogVersion != 2 || rec.PriceVersion != "card-2" || !rec.PriceUntil.Equal(lockedUntil) || rec.MaxChargeMinor != 2 {
			t.Fatalf("catalog pin missing %v %d %s %d", err, rec.CatalogVersion, rec.PriceVersion, rec.MaxChargeMinor)
		}
		// Publish the next immutable version before the response settles.
		card.ValidFrom = card.ValidUntil
		card.ValidUntil = card.ValidFrom.Add(time.Hour)
		card.Tiers[0].InputPerMillion = 3_000_000
		save()
		return providerResponse(200, "application/json", `{"id":"fixture","status":"completed","model":"mini","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":2}}`), nil
	})
	call := func(pin string, ceiling int64) int {
		req := WithQuotaTerms(ctx, func(a database.QuotaAttempt, _ []byte) (QuotaTerms, error) {
			return QuotaTerms{UseCatalog: true, Price: auth.QuotaPrice{Unit: "USD", Version: pin}, ValidUntil: at.Add(2 * time.Hour), InputCeiling: ceiling, OutputCeiling: 10}, nil
		})
		return f.call(req, f.key, route.Alias, `"input":"test","max_output_tokens":10`).Code
	}
	if call("", 100) == 200 || hits != 0 {
		t.Fatal("draft used for debit")
	}
	card.Verified = true
	save()
	if call("card-1", 100) == 200 || call("card-2", 0) == 200 || hits != 0 {
		t.Fatal("stale or unbounded tariff used for debit")
	}
	if code := call("card-2", 100); code != 200 || hits != 1 {
		t.Fatalf("trusted tariff: status %d hits %d", code, hits)
	}
}

func TestProviderDashboardSettlementVersion(t *testing.T) {
	p := database.ProviderPrice{Platform: "openai", Product: "api", Model: "mini", Unit: "USD", Scale: 100, Version: 1, Tiers: []database.ProviderPriceTier{{Name: "one", InputPerMillion: 1_000_000, CachedPerMillion: 1_000_000}}}
	a := database.QuotaAttempt{ID: "fixture", Model: p.Model, Protocol: "responses", Ref: database.QuotaRef{Platform: p.Platform, Product: p.Product}}
	q := quotaQuote{terms: QuotaTerms{UseCatalog: true, Price: auth.CatalogQuotaPrice(p)}, r: database.QuotaReservation{Attempt: a, PriceVersion: p.VersionID(), Costs: map[string]int64{"spend:USD:day": 10}}}
	p.Version++
	p.Tiers[0].InputPerMillion = 3_000_000
	one := database.QuotaCount{State: "known", Source: "bill", Value: 1}
	missing := database.QuotaCount{State: "missing"}
	c := database.QuotaCompletion{ID: a.ID, Model: a.Model, Result: "completed", InputTokens: 1, OutputTokens: 1, Usage: &database.QuotaUsage{Schema: 1, Protocol: "responses", ModelReported: true, Input: one, Output: one, Cached: missing, Reasoning: missing, Total: missing}}
	if q.actual(c)["spend:USD:day"] != 1 {
		t.Fatal("old debit repriced")
	}
	q.terms.Price = auth.CatalogQuotaPrice(p)
	if q.actual(c) != nil {
		t.Fatal("settled with a different version")
	}
}

func TestProviderWalletUnitsAcrossTariffs(t *testing.T) {
	now := time.Now().UTC()
	body := []byte(`{"model":"mini","messages":[{"role":"user","content":"fixture"}],"max_tokens":1}`)
	a := database.QuotaAttempt{ID: "fixture", Model: "mini", Protocol: "chat", Ref: database.QuotaRef{Platform: "kilo", Product: "pass"}}
	one := database.QuotaCount{State: "known", Source: "bill", Value: 1}
	missing := database.QuotaCount{State: "missing"}
	c := database.QuotaCompletion{ID: a.ID, Model: a.Model, Result: "completed", InputTokens: 1, OutputTokens: 1, Usage: &database.QuotaUsage{Schema: 1, Protocol: "chat", ModelReported: true, Input: one, Output: one, Cached: missing, Reasoning: missing, Total: missing}}
	for i, scale := range []int64{100, 1000, 1_000_000} {
		// 0.010001 credit per input token. The tariff's diagnostic amount
		// can round to 0.01, but a hard debit must reserve two wallet units.
		rate := scale * 10001
		card := database.ProviderPrice{Platform: "kilo", Product: "pass", Model: a.Model, Unit: "credits", Scale: scale, Version: int64(i + 1), Tiers: []database.ProviderPriceTier{{Name: "base", InputPerMillion: rate, CachedPerMillion: rate}}}
		terms := QuotaTerms{UseCatalog: true, Price: auth.CatalogQuotaPrice(card), WalletBatch: "test", InputCeiling: 1, OutputCeiling: 1, ValidUntil: now.Add(time.Hour)}
		if _, err := quotaChargeCeiling(a, terms, body, now); err == nil {
			t.Fatal("trusted wallet scale missing")
		}
		terms.walletScale = 100
		n, err := quotaChargeCeiling(a, terms, body, now)
		if err != nil || n != 2 {
			t.Fatalf("scale=%d ceiling=%d err=%v", scale, n, err)
		}
		q := quotaQuote{terms: terms, r: database.QuotaReservation{Attempt: a, PriceVersion: card.VersionID(), WalletScale: 100, Costs: map[string]int64{"wallet:test": 5}}}
		if got := q.actual(c)["wallet:test"]; got != 2 {
			t.Fatalf("scale=%d debit=%d", scale, got)
		}
		q.r.WalletScale = 1000
		if q.actual(c) != nil {
			t.Fatal("wallet scale mismatch allowed a refund")
		}
	}
}
