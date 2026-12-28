package proxy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

// These are local catalog permissions. No fixture grants access to a real
// model, wallet, workspace or transport. Versions deliberately differ so
// the route revision cannot be mistaken for the resource revision.
func matrixResource(t *testing.T, f *providerFixture, s providerCase) (database.ProviderResource, database.ProviderRoute) {
	t.Helper()
	ctx := t.Context()
	model, scope := "compat-mini", "project/fixture"
	switch s.platform {
	case "codex":
		model, scope = "mini", "personal/shared"
	case "deepseek":
		model = "compat-mini-2026"
	case "bailian":
		scope = "workspace/fixture"
	case "ark":
		model = "ep-fixture-v3"
	case "kilo":
		scope = "personal/fixture"
	}
	p := database.ProviderResource{
		Platform: s.platform, Product: s.product, Region: s.region, Protocol: s.protocol, BillingScope: scope,
		Enabled: true, EntitlementVerified: s.platform == "kilo",
		Models: []database.ProviderModel{{Model: model, Stream: true, Tools: true}},
	}
	var err error
	if s.platform == "codex" {
		p, _ = f.add(t, s)
	} else {
		p, err = f.h.db.SaveProviderResource(ctx, p, "test-"+s.platform)
		if err != nil {
			t.Fatal(err)
		}
	}
	p.Models[0].Reasoning = s.platform == "deepseek"
	p, err = f.h.db.SaveProviderResource(ctx, p, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Version != 2 || auth.ValidateResource(p) != nil {
		t.Fatal("unexpected catalog revision")
	}
	target := database.ProviderTarget{AccountID: p.AccountID, Model: model, Region: s.region, Product: s.product, Version: p.Version, Currency: s.currency}
	if s.currency != "" {
		target.PaidLimitMinor = 10
	}
	r, err := f.h.db.SaveProviderRoute(ctx, database.ProviderRoute{
		KeyID: f.key.ID, Alias: "provider/auto/" + s.platform + "-display",
		Mode: "auto", Enabled: true, Targets: []database.ProviderTarget{target},
	})
	if err != nil || r.Version != 1 {
		t.Fatal("failed to create route", err)
	}
	return p, r
}

const matrixHistory = `"input":[{"role":"user","content":"fixture"},{"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"result"}],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"parallel_tool_calls":false,"max_output_tokens":128`

func TestProviderMatrixPrivateContinuation(t *testing.T) {
	f := newProviderFixture(t)
	var sends int
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		req.Body.Close()
		sends++
		return providerResponse(200, "application/json", providerJSON), nil
	})
	for _, s := range providerCases {
		t.Run(s.platform, func(t *testing.T) {
			_, route := f.add(t, s)
			for _, chat := range []bool{false, true} {
				fields := `"input":"x"`
				if chat {
					fields = `"messages":[{"role":"user","content":"x"}]`
				}
				c, w := providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,%s}`, route.Alias, fields))
				if chat {
					c.Request.Header.Add(codexTurnStateHeader, "")
				}
				c.Request.Header.Add(codexTurnStateHeader, "opaque-turn")
				if chat {
					f.h.ChatCompletions(c)
				} else {
					f.h.Responses(c)
				}
				if w.Code != 400 || gjson.Get(w.Body.String(), "error.code").Str != auth.ErrProviderCapability.Error() || sends != 0 {
					t.Fatalf("private turn was not rejected before routing: chat=%t status=%d sends=%d", chat, w.Code, sends)
				}
			}
		})
	}
}

func TestProviderMatrixExactTarget(t *testing.T) {
	f := newProviderFixture(t)
	ctx := t.Context()
	p, r := matrixResource(t, f, providerCases[1])
	const model = "gemini-3.7-flash-high"
	p.Models[0].Model = model
	p, err := f.h.db.SaveProviderResource(ctx, p, "")
	if err != nil {
		t.Fatal(err)
	}
	r.Targets[0].Version = p.Version
	r.Targets[0].Model = model
	r, err = f.h.db.SaveProviderRoute(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	f.h.providerLab = nil
	for _, tc := range []struct {
		allowed string
		want    int
	}{
		{"gemini-3.7-flash", 403}, {model, 409},
	} {
		if err := f.h.db.UpdateAPIKeyLimits(ctx, f.key.ID, database.APIKeyLimits{ModelAllow: []string{r.Alias, tc.allowed}}); err != nil {
			t.Fatal(err)
		}
		c, _ := providerContext(ctx, f.key, "")
		listed := len(f.h.providerModelChoices(c, f.key, nil)) != 0
		w := f.call(ctx, f.key, r.Alias, `"input":"x"`)
		if listed != (tc.want == 409) || w.Code != tc.want {
			t.Errorf("allow=%s listed=%v status=%d", tc.allowed, listed, w.Code)
		}
	}
}

func TestProviderMatrixCodexWorkspaceSnapshot(t *testing.T) {
	f := newProviderFixture(t)
	ctx := t.Context()
	p, route := f.add(t, providerCases[0])
	// A metadata write can replace the effective workspace without changing
	// the bearer generation. Keep the scheduler copy intentionally stale.
	sends := 0
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		sends++
		if req.Header.Get("ChatGPT-Account-Id") != "workspace" {
			t.Error("unexpected workspace")
		}
		return providerResponse(200, "application/json", providerJSON), nil
	})
	for _, tc := range []struct {
		headers     map[string]string
		want, sends int
	}{
		{map[string]string{"chatgpt-account-id": "new-workspace"}, 403, 0},
		{map[string]string{"chatgpt-account-id": "new-workspace", "ChatGPT-Account-Id": "workspace"}, 403, 0},
		{map[string]string{"chatgpt-account-id": "workspace"}, 200, 1},
	} {
		if err := f.h.db.UpdateAccountCustomHeaders(ctx, p.AccountID, tc.headers); err != nil {
			t.Fatal(err)
		}
		w := f.call(ctx, f.key, route.Alias, `"input":"x"`)
		if w.Code != tc.want || sends != tc.sends {
			t.Errorf("workspace snapshot: status=%d sends=%d", w.Code, sends)
		}
	}
}

func TestProviderMatrixPinnedSamePlatform(t *testing.T) {
	f := newProviderFixture(t)
	ctx := t.Context()
	_, route := matrixResource(t, f, providerCases[1])
	_, same := f.add(t, providerCases[1])
	_, other := f.add(t, providerCases[2])
	route.Targets = append(route.Targets, same.Targets[0], other.Targets[0])
	route, err := f.h.db.SaveProviderRoute(ctx, route)
	if err != nil {
		t.Fatal(err)
	}
	f.h.providerLab = nil
	for _, tc := range []struct {
		pin  int64
		want int
	}{
		{same.Targets[0].AccountID, 409}, {other.Targets[0].AccountID, 403},
	} {
		c, w := providerContext(ctx, f.key, fmt.Sprintf(`{"model":%q,"input":"x"}`, route.Alias))
		c.Set(contextPinnedAccountID, tc.pin)
		f.h.Responses(c)
		if w.Code != tc.want || tc.want == 409 && gjson.Get(w.Body.String(), "preview.platform").Str != "openai" {
			t.Errorf("pin=%d status=%d", tc.pin, w.Code)
		}
	}
}

func matrixReply(platform string, stream bool) *http.Response {
	if platform == "kilo" {
		const usage = `"usage":{"prompt_tokens":1000,"prompt_tokens_details":{"cached_tokens":800},"completion_tokens":100,"completion_tokens_details":{"reasoning_tokens":30},"total_tokens":1100}`
		if stream {
			return providerResponse(200, "text/event-stream", `data: {"model":"reported","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"b","type":"function","function":{"name":"lookup","arguments":"{\"n\":"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],`+usage+`}

data: [DONE]

`)
		}
		return providerResponse(200, "application/json", `{"model":"reported","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"b","type":"function","function":{"name":"lookup","arguments":"{\"n\":1}"}}]},"finish_reason":"tool_calls"}],`+usage+`}`)
	}
	cache := `"input_tokens_details":{"cached_tokens":800}`
	if platform == "deepseek" {
		cache = `"prompt_cache_hit_tokens":800`
	}
	reply := `{"id":"resp_fixture","model":"reported","status":"completed","output":[{"type":"function_call","name":"lookup","call_id":"b","arguments":"{\"n\":1}"}],"usage":{"input_tokens":1000,` + cache + `,"output_tokens":100,"output_tokens_details":{"reasoning_tokens":30},"total_tokens":1100}}`
	if stream || platform == "codex" {
		return providerResponse(200, "text/event-stream", `data: {"type":"response.completed","response":`+reply+"}\n\n")
	}
	return providerResponse(200, "application/json", reply)
}

func matrixWire(t *testing.T, req *http.Request, s providerCase, target database.ProviderTarget, stream bool) {
	t.Helper()
	defer req.Body.Close()
	data, err := io.ReadAll(req.Body)
	if err != nil || req.URL.String() != s.endpoint || req.Method != http.MethodPost || req.Header.Get("Authorization") != "Bearer test-"+s.platform {
		t.Fatal("incorrect endpoint, method or credential")
	}
	wantWorkspace := ""
	if s.platform == "codex" {
		wantWorkspace = "workspace"
	}
	if req.Header.Get("ChatGPT-Account-Id") != wantWorkspace {
		t.Fatal("wrong workspace")
	}
	for _, key := range []string{"X-Installation-Id", "OpenAI-Project", "OpenAI-Organization", "X-DashScope-SSE", "X-DashScope-WorkSpace", "X-Fixture"} {
		if req.Header.Get(key) != "" {
			t.Fatalf("unexpected %s", key)
		}
	}
	b := gjson.ParseBytes(data)
	sse := stream || s.protocol != "responses"
	if b.Get("model").Str != target.Model || b.Get("stream").Bool() != sse || (req.Header.Get("Accept") == "text/event-stream") != sse || b.Get("parallel_tool_calls").Type != gjson.False {
		t.Fatal("wire model, stream or tool policy changed")
	}
	if s.protocol == "chat" {
		if b.Get("messages.1.tool_calls.0.id").Str != "a" || b.Get("messages.2.tool_call_id").Str != "a" ||
			b.Get("messages.2.content").Str != "result" || b.Get("tools.0.function.name").Str != "lookup" ||
			b.Get("max_completion_tokens").Int() != 128 || !b.Get("stream_options.include_usage").Bool() {
			t.Fatal("chat history or limits lost")
		}
	} else if b.Get("input.1.call_id").Str != "a" || b.Get("input.2.call_id").Str != "a" ||
		b.Get("input.2.output").Str != "result" || b.Get("tools.0.name").Str != "lookup" ||
		b.Get("max_output_tokens").Int() != 128 || b.Get("store").Type != gjson.False {
		t.Fatal("responses history or limits lost")
	}
	if s.platform == "deepseek" && b.Get("reasoning.effort").Str != "high" {
		t.Fatal("reasoning lost")
	}
}

// Reconcile a synthetic provider bill only after independent confirmation.
// The display alias, target and returned model are distinct by design.
func matrixBill(t *testing.T, db *database.DB, o *auth.QuotaObserver, s providerCase, a database.QuotaAttempt, c database.QuotaCompletion, i int) {
	t.Helper()
	ctx := t.Context()
	if c.Outcome != "possible" || c.Result != "completed" || c.Model != "reported" || c.Usage == nil || !c.Usage.ModelReported ||
		c.InputTokens != 1000 || c.OutputTokens != 100 || c.ReasoningTokens != 30 || c.Usage.Total.Value != 1100 {
		t.Fatal("native evidence lost")
	}
	if s.platform == "deepseek" {
		if c.Usage.Cached.State != "missing" {
			t.Fatal("unverified cache alias trusted")
		}
	} else if c.CachedTokens != 800 || c.Usage.Cached.State != "known" {
		t.Fatal("cache lost")
	}
	card := auth.QuotaPrice{
		Platform: s.platform, Product: s.product, Version: "fixture", Model: c.Model, Unit: s.currency, Scale: 1_000_000,
		Tiers: []auth.QuotaPriceTier{{Name: "base", InputPerMillion: 10_000_000, CachedPerMillion: 2_000_000, OutputPerMillion: 20_000_000}},
	}
	var expiry time.Time
	var batch string
	if s.platform == "kilo" {
		batch = fmt.Sprintf("batch-%d", i)
		expiry = c.FinishedAt.Add(time.Duration(i+1) * time.Hour)
		card.Unit = "credits"
	}
	event := fmt.Sprintf("line-%d", i)
	record := func(p auth.QuotaPrice) error { return o.RecordPricedAttempt(ctx, a.ID, event, batch, expiry, p) }
	if !errors.Is(record(card), auth.ErrQuotaPrice) {
		t.Fatal("response authorized billing")
	}
	if s.platform == "codex" {
		if a.Ref.Source != "legacy" || a.Ref.Workspace == "" || a.Subject != "" {
			t.Fatal("unmapped subscription inferred")
		}
		return
	}
	c.Outcome = "billed"
	c.Version++
	if err := db.FinishQuotaAttempt(ctx, c); err != nil {
		t.Fatal(err)
	}
	if s.platform == "kilo" {
		if err := o.RecordPricedAttempt(ctx, a.ID, event, batch, c.FinishedAt, card); !errors.Is(err, auth.ErrQuotaPrice) {
			t.Fatal("expired batch accepted")
		}
	}
	wrong := card
	wrong.Model = a.Model
	if !errors.Is(record(wrong), auth.ErrQuotaPrice) {
		t.Fatal("target mistaken for billing model")
	}
	err := record(card)
	if s.platform == "deepseek" {
		bills, readErr := db.QuotaBills(ctx, a.Subject, card.Unit)
		if !errors.Is(err, auth.ErrQuotaPrice) || readErr != nil || len(bills) != 0 {
			t.Fatal("unverified alias priced")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	bills, err := db.QuotaBills(ctx, a.Subject, card.Unit)
	if err != nil || len(bills) != i+1 {
		t.Fatal("incorrect ledger count", err)
	}
	if s.platform == "kilo" {
		usd, err := db.QuotaBills(ctx, a.Subject, "USD")
		if err != nil || len(usd) != 0 {
			t.Fatal("credits leaked into USD")
		}
	}
	for _, b := range bills {
		if b.ID == event && b.Model == c.Model && b.Amount == 5600 && b.BillingScope == a.Ref.BillingScope &&
			b.Batch == batch && b.ExpiresAt.Equal(expiry) && b.AttemptID == a.ID {
			return
		}
	}
	t.Fatal("missing exact ledger line or reasoning billed twice")
}

func TestProviderProtocolMatrix(t *testing.T) {
	for _, s := range providerCases {
		t.Run(s.platform, func(t *testing.T) {
			f := newProviderFixture(t)
			p, r := matrixResource(t, f, s)
			var ids []string
			o := auth.NewQuotaObserver(f.h.db, auth.QuotaOptions{
				Now:     func() time.Time { return time.Unix(1_700_000_000, 0) },
				OnStart: func(a database.QuotaAttempt) { ids = append(ids, a.ID) },
			})
			t.Cleanup(o.Close)
			f.h.store.SetQuotaObserver(o)
			hits := 0
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
					f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
						hits++
						matrixWire(t, req, s, r.Targets[0], stream)
						return matrixReply(s.platform, stream), nil
					})
					body := fmt.Sprintf(`{"model":%q,"stream":%t,%s`, r.Alias, stream, matrixHistory)
					if s.platform == "deepseek" {
						body += `,"reasoning":{"effort":"high"}`
					}
					c, w := providerContext(t.Context(), f.key, body+"}")
					for _, key := range []string{"OpenAI-Project", "OpenAI-Organization", "X-DashScope-SSE", "X-DashScope-WorkSpace", "X-Fixture"} {
						c.Request.Header.Set(key, "untrusted")
					}
					before := hits
					f.h.Responses(c)
					if w.Code != 200 || hits != before+1 {
						t.Fatalf("status=%d sends=%d code=%s", w.Code, hits-before, gjson.Get(w.Body.String(), "error.code").Str)
					}
					out := gjson.Parse(w.Body.String())
					if stream {
						var terminal int
						err := ReadSSEStream(w.Body, func(data []byte) bool {
							switch gjson.GetBytes(data, "type").Str {
							case "response.completed":
								terminal++
								out = gjson.GetBytes(data, "response")
							case "response.failed", "response.incomplete":
								t.Fatal("unsuccessful terminal")
							}
							return true
						})
						if err != nil || terminal != 1 {
							t.Fatal("missing or duplicate terminal", err)
						}
					}
					if out.Get("model").Str != r.Alias || out.Get("output.0.call_id").Str != "b" ||
						out.Get("output.0.name").Str != "lookup" || out.Get("output.0.arguments").Str != `{"n":1}` ||
						out.Get("usage.input_tokens").Int() != 1000 {
						t.Fatal("alias, serial tool or terminal usage lost")
					}
				})
			}
			f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
				req.Body.Close()
				hits++
				t.Error("rejected request reached transport")
				return nil, auth.ErrProviderDenied
			})
			for _, tc := range []struct{ name, fields string }{
				{"private_parent", `"input":"x","previous_response_id":"resp_parent"`},
				{"parallel", `"input":"x","parallel_tool_calls":true`},
				{"orphan", `"input":[{"type":"function_call_output","call_id":"a","output":"x"}]`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if w := f.call(t.Context(), f.key, r.Alias, tc.fields); w.Code != 400 || gjson.Get(w.Body.String(), "error.code").Str != auth.ErrProviderCapability.Error() {
						t.Fatalf("status %d", w.Code)
					}
				})
			}
			if s.platform == "bailian" {
				t.Run("workspace_rebind", func(t *testing.T) {
					other := p
					other.BillingScope = "workspace/other"
					if _, err := f.h.db.SaveProviderResource(t.Context(), other, ""); !errors.Is(err, database.ErrProviderConflict) {
						t.Fatal("workspace changed in place", err)
					}
				})
			}
			// A credential rotation invalidates the previous Pass entitlement.
			secret := ""
			if s.platform == "kilo" {
				secret = "rotated-fixture"
			}
			updated, err := f.h.db.SaveProviderResource(t.Context(), p, secret)
			if err != nil {
				t.Fatal(err)
			}
			t.Run("stale_resource", func(t *testing.T) {
				if w := f.call(t.Context(), f.key, r.Alias, `"input":"x"`); w.Code != 403 {
					t.Fatalf("status %d", w.Code)
				}
			})
			if s.platform == "kilo" {
				t.Run("rotated_unverified", func(t *testing.T) {
					if updated.EntitlementVerified {
						t.Fatal("rotated key retained Pass permissions")
					}
					r.Targets[0].Version = updated.Version
					if _, err := f.h.db.SaveProviderRoute(t.Context(), r); err != nil {
						t.Fatal(err)
					}
					if w := f.call(t.Context(), f.key, r.Alias, `"input":"x"`); w.Code != 429 || gjson.Get(w.Body.String(), "error.code").Str != auth.ErrProviderBudget.Error() {
						t.Fatalf("unexpected subscription gate: %d", w.Code)
					}
				})
			}
			o.Close()
			if hits != 2 || len(ids) != 2 || o.Stats().Failed != 0 || o.Stats().Dropped != 0 {
				t.Fatalf("sends=%d ids=%d stats=%+v", hits, len(ids), o.Stats())
			}
			for i, id := range ids {
				a, c, err := f.h.db.QuotaAttemptByID(t.Context(), id)
				protocol := s.protocol
				if protocol == "codex" {
					protocol = "responses"
				}
				if err != nil || a.Protocol != protocol || a.RouteVersion != r.Version || a.ResourceVersion != p.Version ||
					a.Model != r.Targets[0].Model || a.Ref.Platform != s.platform || a.Ref.AccountID != p.AccountID ||
					a.Ref.Product != s.product || (s.platform != "codex" && a.Ref.BillingScope != p.BillingScope) {
					t.Fatal("incorrect attempt identity", err)
				}
				d, err := f.h.db.QuotaDemandByID(t.Context(), a.LogicalID)
				if err != nil || d.Model != r.Alias {
					t.Fatal("logical alias lost", err)
				}
				matrixBill(t, f.h.db, o, s, a, c, i)
			}
		})
	}
}
