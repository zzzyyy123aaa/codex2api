package auth

import (
	"errors"
	"math/big"

	"github.com/codex2api/database"
)

var ErrQuotaPrice = errors.New("invalid or unavailable quota price")

// Rates are integer multiples of 1/Scale of Unit per million tokens.
// A tier applies to the whole request based on total input including cache.
// The last tier may use UpToInput=0 for an explicitly unbounded range.
type QuotaPrice struct {
	Platform, Product, Model, Unit, Version string
	Scale                                   int64
	Tiers                                   []QuotaPriceTier
}

type QuotaPriceTier struct {
	Name                                                           string
	UpToInput, InputPerMillion, CachedPerMillion, OutputPerMillion int64
}

// MatchesRoute checks the dimensions that will also be required to settle
// the quote. The caller checks numeric tier boundaries and rate ceilings.
func (p QuotaPrice) MatchesRoute(a database.QuotaAttempt) bool {
	spec, ok := providerSpecs[p.Platform]
	if !ok || p.Platform == "codex" || p.Platform != a.Ref.Platform || p.Product != spec.product || p.Product != a.Ref.Product ||
		a.Protocol != spec.protocol || p.Model != a.Model || !providerLabel(p.Model) || !providerLabel(p.Version) ||
		(p.Unit != spec.currency && !(p.Platform == "kilo" && p.Unit == "credits")) {
		return false
	}
	for _, tier := range p.Tiers {
		if !providerLabel(tier.Name) {
			return false
		}
	}
	return true
}

// A count may be absent only when the selected price cannot depend on it.
// Reasoning tokens are an output detail; this card never bills them twice.
func canPriceQuotaUsage(b database.QuotaBill, tier QuotaPriceTier, protocol string, singleTier, verifiedAlias bool) bool {
	u := b.Usage
	if u == nil || !u.Valid() || !u.ModelReported || u.Protocol != protocol ||
		u.Input.Value != b.InputTokens || u.Output.Value != b.OutputTokens || u.Cached.Value != b.CachedTokens {
		return false
	}
	// Keep legacy numeric projections readable, but a Chat field cannot
	// certify a Responses charge (or vice versa). External bill evidence is
	// already canonical. Provider-specific aliases need a fresh scope check.
	trusted := func(c database.QuotaCount) bool {
		if c.State != "known" || c.Estimated {
			return false
		}
		switch c.Source {
		case "bill":
			return true
		case "input_tokens", "output_tokens", "input_tokens_details.cached_tokens":
			return protocol == "responses"
		case "prompt_tokens", "completion_tokens", "prompt_tokens_details.cached_tokens":
			return protocol == "chat"
		case "prompt_cache_hit_tokens", "cache_read_input_tokens", "cached_tokens":
			return verifiedAlias
		}
		return false
	}
	// Unknown input also prevents determining the applicable tier.
	if !trusted(u.Input) && (!singleTier || tier.UpToInput != 0 || tier.InputPerMillion != 0) {
		return false
	}
	if trusted(u.Input) && trusted(u.Cached) && b.CachedTokens > b.InputTokens {
		return false
	}
	if !trusted(u.Output) && tier.OutputPerMillion != 0 {
		return false
	}
	if !trusted(u.Input) && !trusted(u.Output) && !trusted(u.Cached) {
		return false
	}
	return trusted(u.Cached) || tier.InputPerMillion == tier.CachedPerMillion || (trusted(u.Input) && u.Input.Value == 0 && u.Cached.State == "missing")
}

// PriceQuotaBill builds a shadow charge from an explicit versioned price
// card. It does not infer subscription pp from tokens, convert Kilo credits
// to currency, or reprice provider-reported external debits.
func PriceQuotaBill(b database.QuotaBill, p QuotaPrice) (database.QuotaBill, error) {
	return priceQuotaBill(b, p, false)
}

func priceQuotaBill(b database.QuotaBill, p QuotaPrice, verifiedAlias bool) (database.QuotaBill, error) {
	var empty database.QuotaBill
	spec, ok := providerSpecs[p.Platform]
	if !ok || p.Platform == "codex" || p.Product != spec.product ||
		(p.Unit != spec.currency && !(p.Platform == "kilo" && p.Unit == "credits")) ||
		p.Platform != b.Platform || p.Product != b.Product || p.Model != b.Model ||
		!providerLabel(p.Model) || !providerLabel(p.Version) || p.Scale <= 0 ||
		b.External || b.InputTokens < 0 || b.CachedTokens < 0 || b.OutputTokens < 0 ||
		(b.Unit != "" && b.Unit != p.Unit) || (b.Scale != 0 && b.Scale != p.Scale) ||
		(b.PriceVersion != "" && b.PriceVersion != p.Version) ||
		(p.Unit == "credits" && b.Batch == "") ||
		(!b.ExpiresAt.IsZero() && !b.OccurredAt.Before(b.ExpiresAt)) {
		return empty, ErrQuotaPrice
	}
	var tier QuotaPriceTier
	seen := make(map[string]bool, len(p.Tiers))
	var prev int64
	for j, t := range p.Tiers {
		if !providerLabel(t.Name) || seen[t.Name] || t.InputPerMillion < 0 || t.CachedPerMillion < 0 || t.OutputPerMillion < 0 ||
			(t.UpToInput <= prev && !(t.UpToInput == 0 && j == len(p.Tiers)-1)) {
			return empty, ErrQuotaPrice
		}
		seen[t.Name] = true
		prev = t.UpToInput
		if tier.Name == "" && (t.UpToInput == 0 || b.InputTokens <= t.UpToInput) {
			tier = t
		}
	}
	if tier.Name == "" || (b.Tier != "" && b.Tier != tier.Name) || !canPriceQuotaUsage(b, tier, spec.protocol, len(p.Tiers) == 1, verifiedAlias) {
		return empty, ErrQuotaPrice
	}
	// Round once after summing all exact products, ties upward. This
	// prevents both per-component rounding drift and int64 intermediate
	// overflow on large, high-precision rate cards.
	var amount, part big.Int
	add := func(count, rate int64) {
		part.Mul(big.NewInt(count), big.NewInt(rate))
		amount.Add(&amount, &part)
	}
	// Split the input price into the full base rate and the cache
	// adjustment. Unknown counts are usable only with a zero coefficient.
	add(b.InputTokens, tier.InputPerMillion)
	add(b.CachedTokens, tier.CachedPerMillion-tier.InputPerMillion)
	add(b.OutputTokens, tier.OutputPerMillion)
	amount.Add(&amount, big.NewInt(500_000))
	amount.Quo(&amount, big.NewInt(1_000_000))
	if !amount.IsInt64() || (b.Amount != 0 && b.Amount != amount.Int64()) {
		return empty, ErrQuotaPrice
	}
	b.Amount = amount.Int64()
	b.Scale, b.Unit, b.PriceVersion, b.Tier = p.Scale, p.Unit, p.Version, tier.Name
	return b, nil
}
