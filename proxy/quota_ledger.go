package proxy

import (
	"context"
	"crypto/sha256"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

// QuotaTerms is supplied only by the server's trusted tariff integration.
// InputCeiling must include the complete billable input (including tools and
// provider overhead). OutputCeiling is checked against the actual wire cap.
// No statistical token or pp estimate can enable paid fallback.
type QuotaTerms struct {
	// UseCatalog accepts only Unit and an optional pinned Version in
	// Price. A trusted caller still has to bound both token counts.
	UseCatalog  bool
	Price       auth.QuotaPrice
	WalletBatch string
	// Derived from the bound ledger window, never from a tariff.
	walletScale                 int64
	ValidUntil                  time.Time
	InputCeiling, OutputCeiling int64
}
type QuotaTermsSource func(database.QuotaAttempt, []byte) (QuotaTerms, error)
type quotaTermsKey struct{}

func WithQuotaTerms(ctx context.Context, source QuotaTermsSource) context.Context {
	return context.WithValue(ctx, quotaTermsKey{}, source)
}

type admissionTarget struct {
	target             database.ProviderTarget
	alias              string
	owner, host        string
	selection, version int64
}
type quotaWireDetails struct {
	admissionTarget
	body    []byte // valid only for this synchronous quote
	attempt database.QuotaAttempt
}
type quotaDetailsKey struct{}
type quotaWrittenKey struct{}

func withQuotaWriteID(ctx context.Context, q *QuotaSend) context.Context {
	if q == nil || q.permit == nil {
		return ctx
	}
	return context.WithValue(ctx, quotaWrittenKey{}, q.attempt.ID)
}

// QuotaWriteID is local transport metadata. Never forward it as a header.
func QuotaWriteID(ctx context.Context) string {
	id, _ := ctx.Value(quotaWrittenKey{}).(string)
	return id
}

type quotaLedger struct {
	groupRoute database.QuotaGroupRoute
	epoch      uint64
	keyVersion int64
	keyErr     error
	db         *database.DB
	store      *auth.Store
	key        int64
	terms      QuotaTermsSource
	quotes     sync.Map // bounded by this turn's outstanding attempts
}
type quotaQuote struct {
	// Ephemeral only. A prequoted paid payload must still be the exact
	// request at Begin, not merely another request in the same cost class.
	payload [32]byte
	r       database.QuotaReservation
	terms   QuotaTerms
}

func (l *quotaLedger) currentMode() bool {
	return l.store == nil || l.epoch%2 != 0 && l.store.QuotaModeEpoch() == l.epoch
}
func newQuotaLedger(s *auth.Store, ctx context.Context) *quotaLedger {
	l := &quotaLedger{db: s.QuotaLedger(), store: s, epoch: s.QuotaModeEpoch()}
	l.groupRoute, _ = ctx.Value(quotaGroupRouteKey{}).(database.QuotaGroupRoute)
	if mode, ok := ctx.Value(quotaModeKey{}).(quotaModeFence); ok && mode.store == s {
		l.epoch = mode.epoch
	}
	if state, _ := ctx.Value(apiKeyModelRequestContextKey{}).(*apiKeyModelRequestQuota); state != nil {
		l.key = state.keyID
		if l.key > 0 && l.db != nil {
			// Read once per turn. Reserve and Begin compare this revision
			// in the same transaction as the debit and the logical charge.
			check, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			rev, err := l.db.GetAPIKeyAuthRevision(check)
			if err != nil {
				l.keyErr = err
				return l
			}
			row, err := l.db.GetAPIKeyByID(check, l.key)
			if err != nil {
				l.keyErr = err
				return l
			}
			if row == nil || !row.Enabled || row.IsExpired(time.Now()) || state.policyDigest == ([32]byte{}) || quotaKeyPolicy(row) != state.policyDigest {
				l.keyErr = QuotaAdmissionDenied("permission_denied")
				return l
			}
			l.keyVersion = rev.Generation
		}
	}
	l.terms, _ = ctx.Value(quotaTermsKey{}).(QuotaTermsSource)
	return l
}

func ppCeiling(v float64) int64 {
	if !(v > 0 && v <= 100) {
		return 0
	}
	return int64(math.Ceil(v * float64(database.BudgetPP)))
}

// A price tier need not be monotonic. Use the most expensive input (cached
// or uncached) and output across *all* tiers reachable under the ceiling.
func quotaChargeCeiling(a database.QuotaAttempt, t QuotaTerms, body []byte, now time.Time) (int64, error) {
	p := t.Price
	if !t.ValidUntil.After(now) || t.InputCeiling <= 0 || t.OutputCeiling <= 0 || t.InputCeiling > math.MaxInt64-t.OutputCeiling ||
		p.Scale <= 0 || !p.MatchesRoute(a) || len(p.Tiers) == 0 {
		return 0, auth.ErrQuotaPrice
	}
	if !validQuotaPayload(body) {
		return 0, auth.ErrQuotaPrice
	}
	var seen bool
	for _, name := range []string{"max_output_tokens", "max_completion_tokens", "max_tokens"} {
		x := gjson.GetBytes(body, name)
		if !x.Exists() {
			continue
		}
		n, err := strconv.ParseInt(x.Raw, 10, 64)
		if seen || err != nil || x.Type != gjson.Number || n <= 0 || n > t.OutputCeiling || a.Protocol == "chat" && name == "max_output_tokens" || a.Protocol == "responses" && name != "max_output_tokens" {
			return 0, auth.ErrQuotaPrice
		}
		seen = true
	}
	if !seen {
		return 0, auth.ErrQuotaPrice
	}
	var maxIn, maxOut, prev int64
	names := map[string]bool{}
	for i, tier := range p.Tiers {
		if tier.Name == "" || names[tier.Name] || tier.InputPerMillion < 0 || tier.CachedPerMillion < 0 || tier.OutputPerMillion < 0 ||
			tier.UpToInput <= prev && !(tier.UpToInput == 0 && i == len(p.Tiers)-1) {
			return 0, auth.ErrQuotaPrice
		}
		names[tier.Name] = true
		if prev < t.InputCeiling {
			maxIn = max(maxIn, tier.InputPerMillion, tier.CachedPerMillion)
			maxOut = max(maxOut, tier.OutputPerMillion)
		}
		prev = tier.UpToInput
	}
	if prev != 0 && prev < t.InputCeiling {
		return 0, auth.ErrQuotaPrice
	}
	units := int64(100)
	if p.Unit == "credits" {
		units = t.walletScale
		if t.WalletBatch == "" || units <= 0 {
			return 0, auth.ErrQuotaPrice
		}
	} else if p.Unit != "USD" && p.Unit != "CNY" {
		return 0, auth.ErrQuotaPrice
	}
	amount := new(big.Int).Mul(big.NewInt(maxIn), big.NewInt(t.InputCeiling))
	amount.Add(amount, new(big.Int).Mul(big.NewInt(maxOut), big.NewInt(t.OutputCeiling)))
	amount.Mul(amount, big.NewInt(units))
	divisor := new(big.Int).Mul(big.NewInt(p.Scale), big.NewInt(1_000_000))
	amount.Add(amount, new(big.Int).Sub(divisor, big.NewInt(1))).Quo(amount, divisor)
	if !amount.IsInt64() || amount.Sign() <= 0 {
		return 0, auth.ErrQuotaPrice
	}
	return amount.Int64(), nil
}

func (l *quotaLedger) quote(ctx context.Context, a database.QuotaAttempt) (quotaQuote, database.BudgetPreview, error) {
	var q quotaQuote
	var preview database.BudgetPreview
	r := &q.r
	if l.keyErr != nil {
		return q, preview, l.keyErr
	}
	if l.db == nil || !l.currentMode() {
		return q, preview, QuotaAdmissionDenied("ledger_unavailable")
	}
	now := time.Now()
	b, err := auth.AdmissionBinding(ctx, l.db, a.Ref, now)
	if err != nil {
		return q, preview, err
	}
	b = b.ForModel(a.Model)
	budget, estimates, err := l.db.QuotaQuoteSnapshot(ctx, b)
	if err != nil {
		return q, preview, err
	}
	if l.store != nil && !l.store.QuotaPolicy().AllowsSubject(b.Subject) {
		return q, preview, database.ErrQuotaConflict
	}
	a.Subject, a.AppScope, a.BindingVersion = b.Subject, b.AppScope, b.Version
	details, _ := ctx.Value(quotaDetailsKey{}).(quotaWireDetails)
	*r = database.QuotaReservation{Attempt: a, KeyID: l.key, KeyModel: a.Model, SourceKey: b.SourceKey, Alias: details.alias, Target: details.target,
		PolicyVersion: budget.PolicyVersion, PersonalOwner: details.owner, PersonalHost: details.host, PersonalVersion: details.version, SelectionVersion: details.selection,
		Costs: map[string]int64{}, Generations: map[string]string{}}
	if a.Model == "" || a.Ref.CredentialGeneration < 1 || len(budget.Windows) == 0 {
		return q, preview, auth.ErrQuotaUnmapped
	}
	r.KeyVersion = l.keyVersion
	r.GroupRoute = l.groupRoute
	r.ClusterVersion = l.store.QuotaPolicyVersion()
	if l.store != nil && a.Ref.Source == "legacy" {
		acc := l.store.FindByID(a.Ref.AccountID)
		if acc == nil || auth.QuotaAccountRef(acc) != a.Ref {
			return q, preview, database.ErrQuotaConflict
		}
		budget.Limits.Safe = min(budget.Limits.Safe, l.store.QuotaSafeLimit(acc))
		r.Pauses = auth.QuotaPauses(acc)
		for i, w := range budget.Windows {
			if pause := r.Pauses[w.Dimension]; pause > 0 && (w.Pause == 0 || w.Pause > pause) {
				budget.Windows[i].Pause = pause
			}
		}
	}
	var hasCost bool
	for _, w := range budget.Windows {
		if strings.HasPrefix(w.Dimension, "spend:") || strings.HasPrefix(w.Dimension, "wallet:") {
			hasCost = true
		}
	}
	if hasCost {
		if l.terms == nil {
			return q, preview, QuotaAdmissionDenied("price_unverified")
		}
		t, e := l.terms(a, details.body)
		if e != nil {
			return q, preview, QuotaAdmissionDenied("price_unverified")
		}
		if t.UseCatalog {
			key := database.ProviderPrice{Platform: a.Ref.Platform, Product: a.Ref.Product, Model: a.Model, Unit: t.Price.Unit}
			card, err := l.db.VerifiedProviderPrice(ctx, key, now, false)
			if err != nil || card.Version < 1 || (t.Price.Version != "" && t.Price.Version != card.VersionID()) {
				return q, preview, QuotaAdmissionDenied("price_unverified")
			}
			t.Price = auth.CatalogQuotaPrice(card)
			if t.ValidUntil.After(card.ValidUntil) {
				t.ValidUntil = card.ValidUntil
			}
			r.CatalogVersion = card.Version
		}
		if t.Price.Unit == "credits" {
			t.walletScale = 0
			for _, w := range budget.Windows {
				if w.Dimension == "wallet:"+t.WalletBatch {
					t.walletScale = w.WalletScale
					r.WalletScale = w.WalletScale
				}
			}
		}
		amount, e := quotaChargeCeiling(a, t, details.body, now)
		if e != nil {
			return q, preview, QuotaAdmissionDenied("price_unverified")
		}
		t.Price.Tiers = append([]auth.QuotaPriceTier(nil), t.Price.Tiers...)
		q.terms = t
		q.payload = sha256.Sum256(details.body)
		r.PriceVersion = t.Price.Version
		r.PriceUntil = t.ValidUntil
		r.MaxChargeMinor = amount
	}
	for _, w := range budget.Windows {
		dim := w.Dimension
		r.Generations[dim] = w.Generation
		cost := w.Standard
		switch {
		case !w.HardOnly:
			// A configured standard is the trusted prior, never a shadow balance.
			// Use fresh, matching upper cost observations only for the same cycle.
			if snap, ok := estimates[dim]; ok && snap.ResetAt.Equal(w.Reset) {
				for _, prof := range snap.Profiles {
					if prof.Class == a.Class() && prof.Samples > 0 && prof.Confidence > 0 && prof.UpdatedAt.Before(now.Add(time.Second)) && now.Sub(prof.UpdatedAt) < 24*time.Hour {
						n := ppCeiling(prof.HighPP)
						if n == 0 {
							return q, preview, auth.ErrQuotaPrice
						}
						cost = max(cost, n)
					}
				}
			}
		case strings.HasPrefix(dim, "concurrency:") || strings.HasPrefix(dim, "rpm") || strings.HasPrefix(dim, "requests:"):
			cost = 1
		case strings.HasPrefix(dim, "tpm"):
			// For a non-billable route a hard TPM dimension must be
			// provisioned with a certified per-request maximum. A statistical
			// token estimate cannot substitute for a missing ceiling.
			if hasCost {
				cost = q.terms.InputCeiling + q.terms.OutputCeiling
			}
		case strings.HasPrefix(dim, "spend:"):
			if !strings.HasPrefix(dim, "spend:"+q.terms.Price.Unit+":") || q.terms.Price.Unit != r.Target.Currency {
				return q, preview, auth.ErrQuotaPrice
			}
			cost = r.MaxChargeMinor
		case strings.HasPrefix(dim, "wallet:"):
			if q.terms.Price.Unit != "credits" || dim != "wallet:"+q.terms.WalletBatch {
				return q, preview, auth.ErrQuotaPrice
			}
			cost = r.MaxChargeMinor
		}
		if cost <= 0 {
			return q, preview, auth.ErrQuotaPrice
		}
		r.Costs[dim] = cost
	}
	for _, required := range b.Windows {
		if r.Costs[required] <= 0 {
			return q, preview, auth.ErrQuotaUnmapped
		}
	}
	// A concurrent send can advance Last while this quote waits for the
	// snapshot. Compare against a fresh local clock, never a future Last.
	// ReserveQuota rechecks capacity using the database transaction clock.
	preview = database.PreviewBudget(budget.Windows, r.Costs, budget.Limits, time.Now())
	r.Limit = preview.Concurrency
	return q, preview, nil
}
func (l *quotaLedger) Reserve(ctx context.Context, a database.QuotaAttempt) (database.QuotaPermit, error) {
	q, v, err := l.quote(ctx, a)
	if err != nil {
		return database.QuotaPermit{}, err
	}
	if !v.Ready {
		return database.QuotaPermit{}, database.ErrBudgetDenied
	}
	p, err := l.db.ReserveQuota(ctx, q.r)
	if err == nil {
		l.quotes.Store(p.AttemptID, q)
	}
	return p, err
}
func (l *quotaLedger) Begin(ctx context.Context, p database.QuotaPermit) error {
	if !l.currentMode() {
		return database.ErrQuotaConflict
	}
	info, _ := ctx.Value(quotaDetailsKey{}).(quotaWireDetails)
	raw, ok := l.quotes.Load(p.AttemptID)
	if info.attempt.Model == "" || !ok {
		return database.ErrQuotaInvalid
	}
	quoted := raw.(quotaQuote)
	r := quoted.r
	a := info.attempt
	if a.ID != p.AttemptID || a.LogicalID != r.Attempt.LogicalID || a.Ref != r.Attempt.Ref || a.Class() != r.Attempt.Class() ||
		a.RouteVersion != r.Attempt.RouteVersion || a.ResourceVersion != r.Attempt.ResourceVersion ||
		info.alias != r.Alias || info.target != r.Target || info.owner != r.PersonalOwner || info.host != r.PersonalHost ||
		info.version != r.PersonalVersion || info.selection != r.SelectionVersion ||
		r.PriceVersion != "" && quoted.payload != sha256.Sum256(info.body) {
		return database.ErrQuotaConflict
	}
	if a.Ref.Source == "legacy" && l.store != nil {
		current := l.store.FindByID(a.Ref.AccountID)
		if current == nil || auth.QuotaAccountRef(current) != a.Ref || l.store.QuotaSafeLimit(current) < r.Limit {
			return database.ErrQuotaConflict
		}
		for d, pause := range auth.QuotaPauses(current) {
			if pause > 0 && (r.Pauses[d] == 0 || pause < r.Pauses[d]) {
				return database.ErrQuotaConflict
			}
		}
	}
	return l.db.BeginQuotaWrite(ctx, p, info.attempt.Transport, info.attempt.Protocol)
}
func (l *quotaLedger) Abort(ctx context.Context, p database.QuotaPermit) error {
	l.quotes.Delete(p.AttemptID)
	return l.db.AbortQuotaUnsent(ctx, p)
}
func (l *quotaLedger) Renew(ctx context.Context, p database.QuotaPermit) error {
	return l.db.RenewQuota(ctx, p)
}
func (l *quotaLedger) Settle(ctx context.Context, p database.QuotaPermit, c database.QuotaCompletion) error {
	var actual map[string]int64
	if v, ok := l.quotes.LoadAndDelete(p.AttemptID); ok {
		q := v.(quotaQuote)
		actual = q.actual(c)
	}
	return l.db.SettleQuota(ctx, p, "finish:"+p.AttemptID, actual)
}
func (q quotaQuote) actual(c database.QuotaCompletion) map[string]int64 {
	a := q.r.Attempt
	if c.Result != "completed" || c.Model != a.Model || c.ID != a.ID {
		return nil
	}
	actual := make(map[string]int64)
	for dim, n := range q.r.Costs {
		actual[dim] = n
	}
	known := false
	for dim, pp := range c.CostsPP {
		if n := ppCeiling(pp); n > 0 && actual[dim] > 0 && (dim == auth.QuotaShort || dim == auth.QuotaLong || dim == auth.QuotaSpark) {
			actual[dim] = n
			known = true
		}
	}
	if q.r.PriceVersion != "" {
		if q.terms.Price.Version != q.r.PriceVersion {
			return nil
		}
		bill, err := auth.PriceQuotaBill(database.QuotaBill{Platform: a.Ref.Platform, Product: a.Ref.Product, Model: c.Model, Usage: c.Usage,
			InputTokens: c.InputTokens, CachedTokens: c.CachedTokens, OutputTokens: c.OutputTokens, Batch: q.terms.WalletBatch}, q.terms.Price)
		if err != nil {
			return nil
		}
		// PriceQuotaBill verifies the evidence and the selected tier.
		// Its diagnostic nearest rounding is unsuitable for a hard debit.
		var amount int64
		for _, tier := range q.terms.Price.Tiers {
			if tier.Name != bill.Tier {
				continue
			}
			units := int64(100)
			if bill.Unit == "credits" {
				units = q.r.WalletScale
				if units <= 0 || units != q.terms.walletScale {
					return nil
				}
			}
			n := new(big.Int).Mul(big.NewInt(c.InputTokens), big.NewInt(tier.InputPerMillion))
			n.Add(n, new(big.Int).Mul(big.NewInt(c.CachedTokens), big.NewInt(tier.CachedPerMillion-tier.InputPerMillion)))
			n.Add(n, new(big.Int).Mul(big.NewInt(c.OutputTokens), big.NewInt(tier.OutputPerMillion)))
			n.Mul(n, big.NewInt(units))
			divisor := new(big.Int).Mul(big.NewInt(bill.Scale), big.NewInt(1_000_000))
			n.Add(n, new(big.Int).Sub(divisor, big.NewInt(1))).Quo(n, divisor)
			if !n.IsInt64() {
				return nil
			}
			amount = n.Int64()
			break
		}
		for dim := range actual {
			switch {
			case strings.HasPrefix(dim, "spend:") || strings.HasPrefix(dim, "wallet:"):
				if amount > 0 {
					actual[dim] = amount
					known = true
				}
			case strings.HasPrefix(dim, "tpm"):
				// A zero price coefficient allows billing without trustworthy
				// evidence for that field. TPM still needs both exact counts.
				if exactQuotaTokens(c.Usage.Input, a.Protocol, "input_tokens", "prompt_tokens") &&
					exactQuotaTokens(c.Usage.Output, a.Protocol, "output_tokens", "completion_tokens") &&
					c.InputTokens <= math.MaxInt64-c.OutputTokens && c.InputTokens+c.OutputTokens > 0 {
					actual[dim] = c.InputTokens + c.OutputTokens
					known = true
				}
			}
		}
	}
	if !known {
		return nil
	}
	return actual
}

func exactQuotaTokens(c database.QuotaCount, protocol, responses, chat string) bool {
	return c.State == "known" && !c.Estimated && (c.Source == "bill" || protocol == "responses" && c.Source == responses || protocol == "chat" && c.Source == chat)
}
