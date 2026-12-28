package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/google/uuid"
)

type testPermitBook struct {
	mu                      sync.Mutex
	state                   map[string]string
	attempts                []database.QuotaAttempt
	fail                    string
	hook                    func()
	writes, aborts, settles int
}

func (b *testPermitBook) Reserve(_ context.Context, a database.QuotaAttempt) (database.QuotaPermit, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == nil {
		b.state = map[string]string{}
	}
	if b.fail == "deny" || a.ID == "" || a.LogicalID == "" || b.state[a.ID] != "" {
		return database.QuotaPermit{}, database.ErrBudgetDenied
	}
	if b.fail == "unavailable" {
		return database.QuotaPermit{}, io.ErrClosedPipe
	}
	b.state[a.ID] = "reserved"
	b.attempts = append(b.attempts, a)
	return database.QuotaPermit{AttemptID: a.ID, Lease: "lease-" + a.ID, ExpiresAt: time.Now().Add(time.Minute)}, nil
}
func (b *testPermitBook) Begin(_ context.Context, p database.QuotaPermit) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state[p.AttemptID] != "reserved" || b.fail == "revoke" {
		return database.ErrQuotaConflict
	}
	b.state[p.AttemptID] = "sending"
	if b.hook != nil {
		b.hook()
	}
	return nil
}
func (b *testPermitBook) write(t *testing.T, r *http.Request) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	id := QuotaWriteID(r.Context())
	if id == "" || b.state[id] != "sending" {
		t.Fatalf("unauthorized or repeated write %q", id)
	}
	b.state[id] = "written"
	b.writes++
}
func (b *testPermitBook) Abort(_ context.Context, p database.QuotaPermit) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.state[p.AttemptID]; s != "sending" && s != "reserved" {
		panic("duplicate or late abort")
	}
	b.state[p.AttemptID] = "aborted"
	b.aborts++
	return nil
}
func (b *testPermitBook) Settle(_ context.Context, p database.QuotaPermit, c database.QuotaCompletion) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c.ID != p.AttemptID || b.state[p.AttemptID] != "written" {
		panic("unexpected settlement")
	}
	b.state[p.AttemptID] = c.Result
	b.settles++
	return nil
}
func (*testPermitBook) Renew(context.Context, database.QuotaPermit) error { return nil }

func quotaTestWire(ctx context.Context) *QuotaWire {
	return &QuotaWire{demand: quotaDemandFrom(ctx), ref: database.QuotaRef{Source: "legacy", AccountID: 1, CredentialGeneration: 1, Platform: "codex"}}
}
func quotaTestPost(ctx context.Context) *http.Request {
	r, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://fixture.invalid/responses", strings.NewReader(`{"model":"mini"}`))
	r.Header.Set("Idempotency-Key", "synthetic")
	return r
}

func TestQuotaAdmissionHTTPBoundary(t *testing.T) {
	for _, failure := range []string{"allow", "deny", "unavailable", "revoke", "cancel", "disconnect", "redirect", "closed", "full"} {
		t.Run(failure, func(t *testing.T) {
			book := &testPermitBook{fail: failure}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = WithQuotaController(ctx, book, "one")
			if failure == "cancel" {
				book.hook = cancel
			}
			if failure == "closed" || failure == "full" {
				blocked, release := make(chan struct{}), make(chan struct{})
				obs := auth.NewQuotaObserver(nil, auth.QuotaOptions{QueueSize: 1, OnDemand: func(database.QuotaDemand) { close(blocked); <-release }})
				if failure == "closed" {
					obs.Close()
				} else {
					obs.RecordDemand(database.QuotaDemand{LogicalID: "occupy", Model: "mini", ArrivedAt: time.Now()})
					select {
					case <-blocked:
					case <-time.After(time.Second):
						t.Fatal("queue not blocked")
					}
					obs.StartAttempt(database.QuotaAttempt{ID: "occupy", LogicalID: "occupy"})
					t.Cleanup(func() { close(release); obs.Close() })
				}
				quotaDemandFrom(ctx).observer = obs
			}
			client := &http.Client{Transport: mockProvider(func(r *http.Request) (*http.Response, error) {
				book.write(t, r)
				if r.GetBody != nil || r.Header.Get("Idempotency-Key") != "" {
					t.Fatal("replayable request")
				}
				if failure == "disconnect" {
					return nil, &net.OpError{Op: "dial", Err: io.EOF}
				}
				if failure == "redirect" {
					res := providerResponse(307, "text/plain", "")
					res.Header.Set("Location", "https://redirect.invalid")
					return res, nil
				}
				return providerResponse(200, "application/json", providerJSON), nil
			})}
			w := quotaTestWire(ctx)
			send := func() error {
				res, err := w.doHTTP(client, quotaTestPost(ctx), nil, "", []byte(`{"model":"mini"}`))
				if res != nil {
					defer res.Body.Close()
					quotaSendForReader(res.Body).observeJSON([]byte(providerJSON))
				}
				return err
			}
			err := send()
			switch failure {
			case "deny", "unavailable", "revoke", "cancel":
				if err == nil || book.writes != 0 || book.settles != 0 {
					t.Fatalf("sent on %s", failure)
				}
				if (failure == "revoke" || failure == "cancel") && book.aborts != 1 {
					t.Fatal("hold leaked")
				}
			case "disconnect":
				if !IsQuotaAdmissionError(err) || send() == nil || book.writes != 1 || book.aborts != 0 || book.settles != 1 {
					t.Fatalf("ambiguous retry: %v", err)
				}
			default:
				if err != nil || book.writes != 1 || book.settles != 1 || book.aborts != 0 {
					t.Fatalf("invalid close: %v", err)
				}
			}
		})
	}
}

func TestQuotaAdmissionConsumeFence(t *testing.T) {
	b := &testPermitBook{}
	ctx := WithQuotaController(t.Context(), b, "one")
	w := quotaTestWire(ctx)
	p, err := w.prepare(ctx, "http", []byte(`{"model":"mini"}`))
	if err != nil {
		t.Fatal(err)
	}
	twin := *p
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			candidate := p
			if i%2 == 0 {
				candidate = &twin
			}
			if send, err := candidate.Consume(); err == nil {
				winners.Add(1)
				b.write(t, quotaTestPost(withQuotaWriteID(ctx, send)))
				for range 10 {
					send.Interrupted()
					candidate.Abort()
				}
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 || b.settles != 1 || b.aborts != 0 {
		t.Fatal("duplicate send or release")
	}
}

func TestQuotaAdmissionPersonal(t *testing.T) {
	for _, tc := range []string{"allow", "deny", "revoke", "cancel", "switched", "disconnect"} {
		t.Run(tc, func(t *testing.T) {
			b := &testPermitBook{fail: tc}
			s := personalTestSession("a", 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc == "switched" {
				b.hook = func() { s.SelectionVersion++ }
			}
			if tc == "cancel" {
				b.hook = cancel
			}
			p := personalHarness(&s, func(r *http.Request) (*http.Response, error) {
				if r.Method == "GET" {
					if QuotaWriteID(r.Context()) != "" {
						t.Fatal("catalog charged")
					}
					return personalDirectory("a"), nil
				}
				b.write(t, r)
				if tc == "disconnect" {
					return nil, io.ErrUnexpectedEOF
				}
				return personalReply(200, "text/event-stream", personalCompleted), nil
			})
			p.controller = b
			cat := personalList(t, p)
			ctx = WithQuotaController(ctx, b, "turn")
			resp, _, err := p.send(ctx, cat, []byte(personalExample))
			if resp != nil {
				resp.Body.Close()
			}
			if tc == "allow" || tc == "disconnect" {
				if b.writes != 1 || b.aborts != 0 || b.settles != 1 || (tc == "allow") != (err == nil) {
					t.Fatalf("write/settlement: %v", err)
				}
			} else if err == nil || b.writes != 0 || b.aborts > 1 {
				t.Fatalf("unexpected send: %v", err)
			}
		})
	}
}

func TestQuotaAdmissionProviderBoundary(t *testing.T) {
	for _, failure := range []string{"allow", "deny", "revoke", "cancel", "disconnect"} {
		t.Run(failure, func(t *testing.T) {
			f := newProviderFixture(t)
			s := providerCases[1]
			_, route := f.add(t, s)
			b := &testPermitBook{fail: failure}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if failure == "cancel" {
				b.hook = cancel
			}
			f.h.providerLab.transport = mockProvider(func(r *http.Request) (*http.Response, error) {
				b.write(t, r)
				if failure == "disconnect" {
					return nil, io.ErrUnexpectedEOF
				}
				return providerResponse(200, "application/json", providerJSON), nil
			})
			w := f.call(WithQuotaController(ctx, b, "turn"), f.key, route.Alias, `"input":"test"`)
			if failure == "allow" || failure == "disconnect" {
				if (w.Code == 200) != (failure == "allow") || b.writes != 1 || b.aborts != 0 || b.settles != 1 {
					t.Fatalf("outcome %d writes %d", w.Code, b.writes)
				}
			} else if w.Code == 200 || b.writes != 0 || b.aborts > 1 {
				t.Fatalf("denied request sent: %v", failure)
			}
		})
	}
}

func quotaFixtureBudget(t *testing.T, f *providerFixture, p database.ProviderResource, scope string) database.QuotaBinding {
	t.Helper()
	ctx := t.Context()
	now := time.Now().Add(-time.Second)
	ref := database.QuotaRef{Source: "provider", AccountID: p.AccountID, Platform: p.Platform, Product: p.Product, BillingScope: p.BillingScope, CredentialGeneration: 1}
	if p.Platform == "codex" {
		ref = auth.QuotaAccountRef(f.h.store.FindByID(p.AccountID))
	}
	b, err := auth.ResolveQuotaSubject(ref, auth.QuotaEvidence{Basis: "verified", SubscriptionID: "subscription", Workspace: "workspace", Windows: func() []string {
		if p.Platform == "codex" {
			return []string{auth.QuotaShort, auth.QuotaLong}
		}
		return nil
	}(), ValidFrom: now})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.h.db.BindQuotaSubject(ctx, b, 0); err != nil {
		t.Fatal(err)
	}
	budget := database.QuotaBudget{Subject: b.Subject, Limits: database.BudgetLimits{Safe: 2, Service: time.Second}}
	dims := b.Windows
	if len(dims) == 0 {
		dims = []string{scope}
	}
	for _, d := range dims {
		w := database.BudgetWindow{Dimension: d, Generation: "cycle", Target: 90 * database.BudgetPP, Standard: 1000, Last: now, FreshUntil: now.Add(time.Hour), Reset: now.Add(5 * time.Hour)}
		if d == auth.QuotaLong {
			w.Reset = now.Add(168 * time.Hour)
		}
		if scope == "last" {
			w.Target = 2 * w.Standard
		}
		if d == scope {
			w.Standard = 0
			w.HardOnly = true
			w.Target = 10
			if p.Platform == "kilo" {
				w.WalletScale = 100
			}
		}
		budget.Windows = append(budget.Windows, w)
	}
	if err = f.h.db.ConfigureQuotaBudget(ctx, budget, 0); err != nil {
		t.Fatal(err)
	}
	f.h.store.SetSchedulerMode("quota_paced")
	return b
}
func TestQuotaAdmissionProviderLedger(t *testing.T) {
	for _, s := range providerCases {
		t.Run(s.platform, func(t *testing.T) {
			f := newProviderFixture(t)
			p, route := f.add(t, s)
			dim := "spend:" + s.currency + ":day"
			unit := s.currency
			if s.platform == "kilo" {
				dim = "wallet:test"
				unit = "credits"
			}
			binding := quotaFixtureBudget(t, f, p, dim)
			hits := 0
			var written string
			f.h.providerLab.transport = mockProvider(func(r *http.Request) (*http.Response, error) {
				hits++
				written = QuotaWriteID(r.Context())
				rec, state, err := f.h.db.QuotaReservationByID(t.Context(), written)
				if err != nil || state != "sending" || rec.Attempt.Ref.Platform != s.platform || rec.Target != route.Targets[0] || rec.KeyID != f.key.ID {
					t.Fatalf("permit: %s %v", state, err)
				}
				if s.platform == "kilo" {
					if rec.WalletScale != 100 || rec.MaxChargeMinor != 1 {
						t.Fatalf("unexpected wallet scale %d or charge %d", rec.WalletScale, rec.MaxChargeMinor)
					}
					return providerResponse(200, "application/json", `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`), nil
				}
				return providerResponse(200, "application/json", providerJSON), nil
			})
			if s.platform != "codex" {
				if w := f.call(t.Context(), f.key, route.Alias, `"input":"test","max_output_tokens":10`); w.Code == 200 || hits != 0 {
					t.Fatal("allowed without price")
				}
			}
			ctx := WithQuotaTerms(t.Context(), func(a database.QuotaAttempt, _ []byte) (QuotaTerms, error) {
				return QuotaTerms{Price: auth.QuotaPrice{Platform: s.platform, Product: s.product, Model: "mini", Version: "v1", Scale: 100, Unit: unit, Tiers: []auth.QuotaPriceTier{{Name: "base", InputPerMillion: 1000, OutputPerMillion: 1000}}}, WalletBatch: "test", ValidUntil: time.Now().Add(time.Minute), InputCeiling: 100, OutputCeiling: 10}, nil
			})
			w := f.call(ctx, f.key, route.Alias, `"input":"test","max_output_tokens":10`)
			if hits != 1 || w.Code != 200 {
				t.Fatalf("status=%d writes=%d: %s decisions=%+v", w.Code, hits, w.Body.String(), f.h.store.QuotaDecisions())
			}
			budget, err := f.h.db.QuotaBudget(ctx, binding.Subject)
			if err != nil || budget.Limits.Active != 0 || budget.Windows[0].Pending <= 0 {
				t.Fatalf("state %+v %v", budget, err)
			}
			_, state, err := f.h.db.QuotaReservationByID(ctx, written)
			if err != nil || state != "unknown" && state != "settled" {
				t.Fatalf("state=%s: %v", state, err)
			}
		})
	}
}
func TestQuotaAdmissionRetryActions(t *testing.T) {
	for label, want := range map[string]string{"http_401": "", "http_403": "permission_denied", "http_429": "", "interrupted": "write_unknown", "failed": "effects_unknown", "http_500": "write_unknown"} {
		if got := quotaAttemptRisk(database.QuotaCompletion{Result: label}); got != want {
			t.Fatal(label, got)
		}
	}
	if !errors.Is(quotaDenial(context.Canceled), context.Canceled) {
		t.Fatal("cancellation lost")
	}
	if code := apiKeyModelRequestError(QuotaAdmissionDenied("ledger_unavailable")); code == nil || code.status != 503 {
		t.Fatal(fmt.Sprint(code))
	}
}

func TestQuotaAdmissionNativeSelection(t *testing.T) {
	for _, mode := range []string{"send", "revoke", "cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			f := newProviderFixture(t)
			p, _ := f.add(t, providerCases[0])
			b := quotaFixtureBudget(t, f, p, "")
			base, cancel := context.WithCancel(t.Context())
			defer cancel()
			body := []byte(`{"model":"mini"}`)
			c, _ := providerContext(base, f.key, string(body))
			f.h.recordArrival(c, "responses", "mini", "", len(body))
			ctx := c.Request.Context()
			flow := quotaDemandFrom(ctx).flow
			if mode == "deadline" {
				flow.deadline = time.Now().Add(-time.Second)
			}
			defer releaseQuotaSelection(ctx)
			pick, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			a, _, _, err := f.h.nextRetryAccountWithGuard(pick, "", f.key.ID, newRetryAccountExclusions(), nil, false, auth.SelectionOptions{Model: "mini"})
			if mode == "deadline" {
				if a != nil || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("selection deadline reset", err)
				}
				return
			}
			if err != nil || a == nil {
				t.Fatalf("selection %v: %+v", err, f.h.store.QuotaDecisions())
			}
			defer f.h.store.Release(a)
			flow.mu.Lock()
			held := flow.reserved
			flow.mu.Unlock()
			if held == nil {
				t.Fatal("slot without shared reservation")
			}
			check := func(active int, pending int64) {
				t.Helper()
				state, e := f.h.db.QuotaBudget(t.Context(), b.Subject)
				if e != nil || state.Limits.Active != active || len(state.Windows) != 2 {
					t.Fatal("active", e, state.Limits)
				}
				for _, w := range state.Windows {
					if w.Pending != pending {
						t.Fatal(w.Dimension, w.Pending)
					}
				}
			}
			check(1, 1000)
			a.Mu().RLock()
			w := CaptureQuotaWireLocked(ctx, a)
			a.Mu().RUnlock()
			switch mode {
			case "revoke":
				if err = f.h.db.DeleteAPIKey(ctx, f.key.ID); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				cancel()
				ctx = context.WithoutCancel(ctx)
			}
			hits := 0
			res, err := w.doHTTP(&http.Client{Transport: mockProvider(func(r *http.Request) (*http.Response, error) {
				hits++
				id := QuotaWriteID(r.Context())
				rec, state, e := f.h.db.QuotaReservationByID(t.Context(), id)
				if err := e; err != nil || id != held.a.ID || state != "sending" || rec.Attempt.LogicalID != held.a.LogicalID || rec.KeyID != f.key.ID {
					t.Fatal("unmatched Begin", err, state)
				}
				return providerResponse(200, "application/json", providerJSON), nil
			})}, quotaNativeRequest(ctx, a), a, "", body)
			if mode != "send" {
				if err == nil || hits != 0 {
					t.Fatal("unexpected send")
				}
				for end := time.Now().Add(time.Second); time.Now().Before(end); {
					_, state, _ := f.h.db.QuotaReservationByID(t.Context(), held.a.ID)
					if state == "aborted" {
						break
					}
					time.Sleep(time.Millisecond)
				}
				check(0, 0)
				return
			}
			if err != nil || hits != 1 {
				t.Fatal(err, hits)
			}
			quotaSendForReader(res.Body).observeJSON([]byte(providerJSON))
			res.Body.Close()
			check(0, 1000)
			// A trusted WHAM snapshot updates U but it cannot release P.
			now := time.Now()
			s := &WhamUsageWindow{UsedPercent: 7.125, LimitWindowSeconds: 18000, ResetAt: now.Add(5*time.Hour - time.Second).Unix()}
			observeWhamWindows(f.h.store, a, BeginQuotaProbe(f.h.store, a, now.Add(-time.Millisecond)), now, s, nil, nil)
			s.UsedPercent = 11
			observeWhamWindows(f.h.store, a, QuotaProbe{}, now, s, nil, nil)
			st, e := f.h.db.QuotaBudget(t.Context(), b.Subject)
			if e != nil {
				t.Fatal(e)
			}
			for _, w := range st.Windows {
				if (w.Dimension == auth.QuotaShort && w.Used != 7125000) || (w.Dimension == auth.QuotaLong && w.Used != 0) {
					t.Fatalf("probe: %+v %+v", w, f.h.store.QuotaDecisions())
				}
			}
			check(0, 1000)
		})
	}
}

func TestQuotaAdmissionTariffAndCaps(t *testing.T) {
	now := time.Now()
	a := database.QuotaAttempt{ID: "attempt", Model: "mini", Protocol: "responses", Ref: database.QuotaRef{Platform: "openai", Product: "api"}}
	price := auth.QuotaPrice{Platform: "openai", Product: "api", Model: a.Model, Version: "p1", Unit: "USD", Scale: 100,
		Tiers: []auth.QuotaPriceTier{{Name: "small", UpToInput: 2, InputPerMillion: 1000001, CachedPerMillion: 1000001}, {Name: "next", InputPerMillion: 1, OutputPerMillion: 2}}}
	terms := QuotaTerms{Price: price, ValidUntil: now.Add(time.Minute), InputCeiling: 10, OutputCeiling: 20}
	for _, wire := range []string{`{}`, `{"max_output_tokens":1,"max_tokens":1}`, `{"max_output_tokens":1,"max_output_tokens":2}`, `{"max_output_tokens":1e0}`, `{"max_output_tokens":18446744073709551617}`, `{"max_output_tokens":21}`, `{"max_output_tokens":-1}`, `{"max_completion_tokens":1}`} {
		if _, err := quotaChargeCeiling(a, terms, []byte(wire), now); err == nil {
			t.Fatalf("invalid cap: %s", wire)
		}
	}
	body := []byte(`{"max_output_tokens":20}`)
	if ceiling, err := quotaChargeCeiling(a, terms, body, now); err != nil || ceiling != 11 {
		t.Fatal("nonmonotonic price", ceiling, err)
	}
	if _, err := quotaChargeCeiling(a, terms, body, terms.ValidUntil); err == nil {
		t.Fatal("expired quote")
	}
	missing := database.QuotaCount{State: "missing"}
	one := database.QuotaCount{State: "known", Source: "bill", Value: 1}
	usage := &database.QuotaUsage{Schema: 1, Protocol: "responses", ModelReported: true, Input: one, Output: one, Cached: missing, Reasoning: missing, Total: missing}
	comp := database.QuotaCompletion{ID: a.ID, Model: a.Model, Result: "completed", InputTokens: 1, OutputTokens: 1, Usage: usage}
	q := quotaQuote{terms: terms, r: database.QuotaReservation{Attempt: a, PriceVersion: "p1", Costs: map[string]int64{"spend:USD:day": 11, "tpm": 30}}}
	if actual := q.actual(comp); actual["spend:USD:day"] != 2 || actual["tpm"] != 2 {
		t.Fatalf("rounded down: %v", actual)
	}
	usage.Input.Estimated = true
	if q.actual(comp) != nil {
		t.Fatal("released risk using estimate")
	}
	usage.Input.Estimated = false
	usage.Output.Estimated = true
	if got := q.actual(comp); got["spend:USD:day"] != 2 || got["tpm"] != 30 {
		t.Fatalf("free output released estimated TPM: %v", got)
	}
	terms.Price.Tiers[0].Name = "invalid tier"
	if _, err := quotaChargeCeiling(a, terms, body, now); err == nil {
		t.Fatal("unsettleable tier")
	}
}

func TestQuotaAdmissionUnsupportedSearch(t *testing.T) {
	b := &testPermitBook{}
	ctx := WithQuotaController(t.Context(), b, "search")
	if _, e := ForwardCodexAlphaSearch(ctx, nil, "", nil, nil, nil, ""); !IsQuotaAdmissionError(e) {
		t.Fatal(e)
	}
	body := []byte(`{"model":"mini","tools":[{"type":"web_search"}]}`)
	if _, e := executeAnthropicCodexRequest(ctx, nil, body, nil, "", "", "", nil, nil, false); !IsQuotaAdmissionError(e) {
		t.Fatal(e)
	}
	if len(b.attempts) != 0 {
		t.Fatal("unmetered search")
	}
}

func TestQuotaAdmissionRateScopes(t *testing.T) {
	f := newProviderFixture(t)
	f.h.store.SetSchedulerMode("quota_paced")
	ctx := withStoreQuotaArrival(t.Context(), f.h.store, "local", "responses", "mini", "", 0)
	d := quotaDemandFrom(ctx)
	send := &QuotaSend{permit: &QuotaWritePermit{wire: &QuotaWire{demand: d}}, attempt: database.QuotaAttempt{ID: "one", Ref: database.QuotaRef{Source: "legacy", AccountID: 1}}}
	res := &http.Response{StatusCode: 429, Body: &quotaResponseBody{send: send}}
	recordQuotaRateLimit(f.h.store, 1, res, codex429Decision{Scope: "model"})
	recordQuotaRateLimit(f.h.store, 1, res, codex429Decision{Scope: "account"})
	recordQuotaRateLimit(f.h.store, 1, res, codex429Decision{Scope: "account", Reason: "rate_limited_5h"})
	quotaRejection(res, "balance", time.Minute)
	quotaRejection(res, "application_limit", 0)
	quotaRejection(res, "untrusted-private-value", 0)
	for i, want := range []string{"model_rate", "account_rate", "subscription_limit", "wallet_limit", "application_limit", "write_unknown"} {
		v := f.h.store.QuotaDecisions()
		if len(v) != 6 || v[i].Reason != want || v[i].AttemptID != "one" || v[i].LogicalID != "local" {
			t.Fatal(v)
		}
	}
	c, _ := providerContext(ctx, f.key, "")
	if !quotaHTTPRetryAllowed(c, 429) || quotaHTTPRetryAllowed(c, 401) || quotaHTTPRetryAllowed(c, 503) {
		t.Fatal("unexpected HTTP migration")
	}
	c.Writer.WriteHeaderNow()
	if quotaHTTPRetryAllowed(c, 429) {
		t.Fatal("committed SSE replay")
	}
}

func TestQuotaAdmissionFixedCompetition(t *testing.T) {
	f := newProviderFixture(t)
	p, _ := f.add(t, providerCases[0])
	b := quotaFixtureBudget(t, f, p, "last")
	var wg sync.WaitGroup
	start := make(chan struct{})
	var wins atomic.Int32
	for range 100 {
		wg.Go(func() {
			c, _ := providerContext(t.Context(), f.key, "")
			f.h.recordArrival(c, "responses", "mini", "", 2)
			ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
			defer cancel()
			<-start
			// No waiter retries: all contenders inspect the same last unit.
			a, _ := f.h.store.AcquirePinnedAccountWithOptions(p.AccountID, f.key.ID, nil, auth.SelectionOptions{Model: "mini", Quota: selectionQuota(ctx)})
			if a == nil {
				return
			}
			defer f.h.store.Release(a)
			defer releaseQuotaSelection(ctx)
			a.Mu().RLock()
			w := CaptureQuotaWireLocked(ctx, a)
			a.Mu().RUnlock()
			permit, e := w.prepare(ctx, "http", []byte(`{"model":"mini"}`))
			if e != nil {
				t.Error(e)
				return
			}
			defer permit.Abort()
			q, e := permit.Consume()
			if e != nil {
				t.Error(e)
				return
			}
			wins.Add(1)
			q.Interrupted()
		})
	}
	close(start)
	wg.Wait()
	s, err := f.h.db.QuotaBudget(t.Context(), b.Subject)
	if err != nil || wins.Load() != 1 || s.Limits.Active != 0 || s.Windows[0].Pending != 1000 || s.Windows[1].Pending != 1000 {
		t.Fatal("fixed", wins.Load(), s, err)
	}
}

func TestQuotaAdmissionStaleIngressPolicy(t *testing.T) {
	f := newProviderFixture(t)
	p, _ := f.add(t, providerCases[0])
	b := quotaFixtureBudget(t, f, p, "")
	c, _ := providerContext(t.Context(), f.key, "")
	f.h.attachAPIKeyModelRequestQuota(c, false)
	if err := f.h.db.UpdateAPIKeyLimits(t.Context(), f.key.ID, database.APIKeyLimits{ModelDeny: []string{"mini"}}); err != nil {
		t.Fatal(err)
	}
	f.h.recordArrival(c, "responses", "mini", "", 2)
	ctx := c.Request.Context()
	d := quotaDemandFrom(ctx)
	a := f.h.store.FindByID(p.AccountID)
	_, err := d.hold(ctx, d.candidate(a))
	if !IsQuotaAdmissionError(err) || admissionReason(err) != "permission_denied" {
		t.Fatalf("stale policy: %v", err)
	}
	state, err := f.h.db.QuotaBudget(ctx, b.Subject)
	if err != nil || state.Limits.Active != 0 || state.Windows[0].Pending != 0 {
		t.Fatal("stale hold", err)
	}
}

func TestQuotaAdmissionPersonalLedger(t *testing.T) {
	f := newProviderFixture(t)
	ctx := t.Context()
	now := time.Now().Add(-time.Second)
	keys := database.PersonalKeys{Current: "k", Keys: map[string][]byte{"k": []byte(strings.Repeat("x", 32))}, Fingerprint: []byte(strings.Repeat("y", 32))}
	v, err := database.NewPersonalVault(ctx, f.h.db, "owner", "local", uuid.New().URN(), keys)
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := v.BeginTransfer(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	g := personalTestSession("a", 1).PersonalGrant
	g.ExpiresAt = now.Add(time.Hour)
	g.RefreshToken, g.IDToken = uuid.NewString(), uuid.NewString()
	r, err := v.CommitTransfer(ctx, ticket, "a", g)
	if err != nil {
		t.Fatal(err)
	}
	if err = v.SelectRegistration(ctx, r.RegistrationID, r.Version, 0); err != nil {
		t.Fatal(err)
	}
	s, err := v.Session(ctx, r.RegistrationID)
	if err != nil {
		t.Fatal(err)
	}
	ref := database.QuotaRef{Source: "personal", Platform: "codex", Product: "chatgpt_direct", RegistrationID: r.RegistrationID, CredentialGeneration: s.Generation}
	b, err := auth.ResolveQuotaSubject(ref, auth.QuotaEvidence{Basis: "verified", SubscriptionID: "personal", Workspace: "workspace", Application: "app", Windows: []string{"5h", "long"}, ValidFrom: now})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.h.db.BindQuotaSubject(ctx, b, 0); err != nil {
		t.Fatal(err)
	}
	cfg := database.QuotaBudget{Subject: b.Subject, Limits: database.BudgetLimits{Safe: 1}}
	for _, dim := range b.Windows {
		duration := 5 * time.Hour
		if dim == "long" {
			duration = 168 * time.Hour
		}
		cfg.Windows = append(cfg.Windows, database.BudgetWindow{Dimension: dim, Generation: "initial", Standard: 1000, Target: 90 * database.BudgetPP, FreshUntil: now.Add(time.Hour), Reset: now.Add(duration), Last: now})
	}
	if err = f.h.db.ConfigureQuotaBudget(ctx, cfg, 0); err != nil {
		t.Fatal(err)
	}
	f.h.store.SetSchedulerMode("quota_paced")
	sends := 0
	p := personalHarness(&s, func(req *http.Request) (*http.Response, error) {
		if req.Method == "GET" {
			return personalDirectory("a"), nil
		}
		sends++
		row, state, e := f.h.db.QuotaReservationByID(ctx, QuotaWriteID(req.Context()))
		if e != nil || row.PersonalHost != s.HostID || row.PersonalOwner != s.Owner || row.KeyID != 0 || state != "sending" {
			t.Fatal(e, state)
		}
		return personalReply(200, "text/event-stream", personalCompleted), nil
	})
	p.controller = newQuotaLedger(f.h.store, ctx)
	cat := personalList(t, p)
	if err = personalStream(p, cat, personalExample); err != nil {
		t.Fatal(err)
	}
	if err = v.DisableRegistration(ctx, s.RegistrationID, s.Version); err != nil {
		t.Fatal(err)
	}
	// The mock still returns the old selection. Only the DB fence can deny it.
	if err = personalStream(p, cat, personalExample); err == nil || sends != 1 {
		t.Fatal("stale private session sent")
	}
	state, err := f.h.db.QuotaBudget(ctx, b.Subject)
	if err != nil || state.Limits.Active != 0 || state.Windows[0].Pending != 1000 || state.Windows[1].Pending != 1000 {
		t.Fatal("personal ledger", err)
	}
}
