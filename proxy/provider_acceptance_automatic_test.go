package proxy

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

const acceptancePrompt = `"input":"fixture","max_output_tokens":10`

// D10. A missing balance is not an empty balance. The first is a failure
// to obtain evidence, the second a known refusal. Neither implies permission
// to spend from the next account after selection.
func TestProviderAcceptanceAutomatic(t *testing.T) {
	m := acceptanceFixture(t)
	t.Run("subscription_exhausted", func(t *testing.T) {
		f := newProviderFixture(t)
		ctx := t.Context()
		p, sub := f.add(t, providerCases[0])
		_, paid := f.add(t, providerCases[1])
		fallback := paid.Targets[0]
		fallback.AllowPaidFallback = true
		fallback.AllowCrossPlatformFallback = true
		r, err := f.h.db.SaveProviderRoute(ctx, database.ProviderRoute{KeyID: f.key.ID, Mode: "auto", Enabled: true, Alias: "provider/auto/empty", Targets: []database.ProviderTarget{sub.Targets[0], fallback}})
		if err != nil {
			t.Fatal(err)
		}
		b := quotaFixtureBudget(t, f, p, "last")
		budget, err := f.h.db.QuotaBudget(ctx, b.Subject)
		if err != nil {
			t.Fatal(err)
		}
		budget.Windows[0].Reserve = budget.Windows[0].Target
		if err := f.h.db.ConfigureQuotaBudget(ctx, budget, budget.PolicyVersion); err != nil {
			t.Fatal(err)
		}
		f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
			req.Body.Close()
			t.Fatal("exhausted subscription reached transport")
			return nil, auth.ErrProviderBudget
		})
		w := f.call(ctx, f.key, r.Alias, acceptancePrompt)
		if w.Code != 429 || gjson.Get(w.Body.String(), "error.code").Str != auth.ErrProviderBudget.Error() {
			t.Fatalf("empty window status=%d code=%s", w.Code, gjson.Get(w.Body.String(), "error.code").Str)
		}
	})
	for i, row := range m.Channels {
		t.Run(row.Platform, func(t *testing.T) {
			ctx := t.Context()
			f := newProviderFixture(t)
			sub, manual := f.add(t, providerCases[0])
			// Give Codex an alternative even when it is the expected winner.
			candidate, other := f.add(t, providerCases[max(1, i)])
			quotaFixtureBudget(t, f, sub, "")
			r := database.ProviderRoute{KeyID: f.key.ID, Mode: "auto", Enabled: true, Alias: "provider/auto/select", Targets: []database.ProviderTarget{manual.Targets[0], other.Targets[0]}}
			policy := func(cross, paid bool) {
				t.Helper()
				r.Targets[1].AllowCrossPlatformFallback = cross
				r.Targets[1].AllowPaidFallback = paid
				var err error
				r, err = f.h.db.SaveProviderRoute(ctx, r)
				if err != nil {
					t.Fatal(err)
				}
			}
			dim := "spend:" + row.Currency + ":day"
			if row.Platform == "kilo" {
				dim = "wallet:test"
			}
			priced := WithQuotaTerms(ctx, func(a database.QuotaAttempt, _ []byte) (QuotaTerms, error) {
				return QuotaTerms{Price: auth.QuotaPrice{Platform: row.Platform, Product: row.Product, Model: "mini", Version: "v1", Scale: 100, Unit: row.Ledger, Tiers: []auth.QuotaPriceTier{{Name: "base", InputPerMillion: 1000, OutputPerMillion: 1000}}}, WalletBatch: "test", ValidUntil: time.Now().Add(time.Minute), InputCeiling: 100, OutputCeiling: 10}, nil
			})
			seen := map[string]bool{}
			run := func(name string, c context.Context, route database.ProviderRoute, index, status int, reason string) {
				t.Helper()
				before := len(f.h.store.QuotaDecisions())
				var id string
				f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
					if index < 0 || id != "" {
						req.Body.Close()
						t.Fatalf("%s: forbidden or repeated send", name)
					}
					want, expected := route.Targets[index], m.Channels[0]
					if index == 1 {
						expected = row
					}
					acceptanceWire(t, req, expected)
					id = QuotaWriteID(req.Context())
					rec, state, err := f.h.db.QuotaReservationByID(ctx, id)
					if err != nil || id == "" || seen[id] || state != "sending" || rec.Target != want || rec.KeyID != f.key.ID || rec.Alias != route.Alias || rec.Attempt.Ref.Platform != expected.Platform || rec.Attempt.RouteVersion != route.Version {
						t.Fatalf("%s: wrong permit identity or state %s: %v", name, state, err)
					}
					seen[id] = true
					if index == 0 {
						if len(rec.Costs) != 2 || rec.Costs[auth.QuotaShort] != 1000 || rec.Costs[auth.QuotaLong] != 1000 || rec.MaxChargeMinor != 0 {
							t.Fatal("wrong subscription reservation")
						}
					} else if len(rec.Costs) != 1 || rec.Costs[dim] != 1 || rec.MaxChargeMinor != 1 || rec.PriceVersion != "v1" || (row.Platform == "kilo" && rec.WalletScale != 100) {
						t.Fatal("wrong native-unit reservation")
					}
					if expected.Platform == "kilo" {
						return providerResponse(200, "application/json", `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`), nil
					}
					return providerResponse(200, "application/json", providerJSON), nil
				})
				w := f.call(c, f.key, route.Alias, acceptancePrompt)
				if w.Code != status || (id != "") != (index >= 0) {
					t.Fatalf("%s: status=%d sent=%t code=%s", name, w.Code, id != "", gjson.Get(w.Body.String(), "error.code").Str)
				}
				decisions := f.h.store.QuotaDecisions()[before:]
				wantID := route.Targets[0].AccountID
				if index != 0 {
					wantID = route.Targets[1].AccountID
				}
				if !slices.ContainsFunc(decisions, func(d auth.QuotaDecision) bool {
					return d.Stage == "route" && d.RouteVersion == route.Version && d.Reason == reason && d.AccountID == wantID
				}) {
					t.Fatalf("%s: missing route reason %s", name, reason)
				}
				if id != "" {
					rec, state, err := f.h.db.QuotaReservationByID(ctx, id)
					if err != nil || (state != "settled" && state != "unknown") {
						t.Fatalf("%s: completion state=%s %v", name, state, err)
					}
					b, err := f.h.db.QuotaBudget(ctx, rec.Attempt.Subject)
					if err != nil || b.Limits.Active != 0 {
						t.Fatalf("%s: active lease after completion %v", name, err)
					}
					for _, w := range b.Windows {
						if w.Pending != rec.Costs[w.Dimension] {
							t.Fatalf("%s: possible charge must remain pending", name)
						}
					}
				}
			}
			policy(false, false)
			if row.Platform == "codex" {
				policy(true, true)
				run("prefer_subscription", ctx, r, 0, 200, "subscription")
				return
			}
			f.h.store.FindByID(sub.AccountID).SetCooldownWithReason(time.Hour, "rate_limited_5h")
			run("cross_platform_disabled", priced, r, -1, 503, "cross_platform_disabled")
			policy(true, false)
			if row.Platform == "kilo" {
				run("wallet_unknown", priced, r, -1, 503, "subscription")
			} else {
				run("paid_disabled", priced, r, -1, 429, "paid_fallback_disabled")
				policy(true, true)
			}
			quotaFixtureBudget(t, f, candidate, dim)
			reason := "stable_id"
			if row.Platform == "kilo" {
				reason = "subscription"
			}
			run("price_missing", ctx, r, -1, 503, reason)
			run("allowed", priced, r, 1, 200, reason)
			policy(false, false)
			run("revoked", priced, r, -1, 503, "cross_platform_disabled")
			// A fresh manual request is authorized by its own unchanged target.
			f.h.store.ClearCooldown(f.h.store.FindByID(sub.AccountID))
			run("manual_again", ctx, manual, 0, 200, "manual")
		})
	}
}
