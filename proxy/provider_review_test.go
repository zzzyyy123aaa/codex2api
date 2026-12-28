package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/codex2api/api"
	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

func TestProviderReviewPolicyChanged(t *testing.T) {
	f := newProviderFixture(t)
	_, r := f.add(t, providerCases[1])
	if err := f.h.db.UpdateAPIKeyLimits(t.Context(), f.key.ID, database.APIKeyLimits{ChatCompletionsPolicy: database.ChatCompletionsPolicyBlock}); err != nil {
		t.Fatal(err)
	}
	c, w := providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, r.Alias))
	f.h.providerLab.transport = mockProvider(func(*http.Request) (*http.Response, error) {
		t.Error("sent after revocation")
		return providerResponse(200, "application/json", providerJSON), nil
	})
	f.h.ChatCompletions(c)
	if w.Code != 403 {
		t.Errorf("stale policy: %d", w.Code)
	}
}

func TestProviderReviewPaidFallback(t *testing.T) {
	f := newProviderFixture(t)
	_, paid := f.add(t, providerCases[1])
	sub, k := f.add(t, providerCases[5])
	auto, err := f.h.db.SaveProviderRoute(t.Context(), database.ProviderRoute{KeyID: f.key.ID, Enabled: true, Mode: "auto", Alias: "provider/auto/mixed", Targets: []database.ProviderTarget{paid.Targets[0], k.Targets[0]}})
	if err != nil {
		t.Fatal(err)
	}
	sub.Enabled = false
	if _, err = f.h.db.SaveProviderResource(t.Context(), sub, ""); err != nil {
		t.Fatal(err)
	}
	hits := 0
	f.h.providerLab.transport = mockProvider(func(*http.Request) (*http.Response, error) {
		hits++
		return providerResponse(200, "application/json", providerJSON), nil
	})
	for _, pin := range []int64{0, paid.Targets[0].AccountID} {
		c, w := providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,"input":"hello"}`, auto.Alias))
		if pin != 0 {
			c.Set(contextPinnedAccountID, pin)
		}
		f.h.Responses(c)
		if w.Code == 200 || hits != 0 {
			t.Errorf("payment fallback without consent: pin=%d hits=%d", pin, hits)
		}
	}
}

func TestProviderReviewProtocol(t *testing.T) {
	for _, tc := range []struct {
		chat bool
		body string
	}{
		{false, `{"input":[{"role":"user","content":[{"type":"input_text","text":"x","type":"input_image"}]}]}`},
		{false, `{"input":[{"role":"user","content":"x","metadata":{"file_id":"private"}}]}`},
		{false, `{"input":"x","tools":{"type":"function","name":"f"}}`},
		{false, `{"input":"x","tools":[{"type":"function","name":""}]}`},
		{false, `{"input":"x","tool_choice":"bad"}`},
		{false, `{"input":"x","stream":"true"}`},
		{false, `{"input":"x","temperature":{"file_id":"private"}}`},
		{false, `{"input":"x","input":"y"}`},
		{false, `{"input":[{"type":"function_call","name":"f","call_id":"a","arguments":"{"},{"type":"function_call_output","call_id":"a","output":"x"}]}`},
		{false, `{"input":[{"type":"function_call","name":"f","call_id":"a","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"x"},{"type":"function_call","name":"f","call_id":"a","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"x"}]}`},
		{true, `{"messages":[{"role":"assistant","tool_calls":[{"type":"function","id":"c","function":{"name":"f","arguments":"{}","file_id":"private"}}]},{"role":"tool","tool_call_id":"c","content":"hi"}]}`},
		{true, `{"messages":[{"role":"user","content":"hi"}],"stop":["end"]}`},
	} {
		if _, err := providerPayload([]byte(tc.body), tc.chat, auth.ProviderProfile{Protocol: "responses", Models: []database.ProviderModel{{Model: "mini", Stream: true, Tools: true, Vision: true}}}, "mini"); err == nil {
			t.Errorf("unsafe conversion accepted: %s", tc.body)
		}
	}
	b, err := providerPayload([]byte(`{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f"}}]}`), true, auth.ProviderProfile{Protocol: "responses", Models: []database.ProviderModel{{Model: "mini", Stream: true, Tools: true}}}, "mini")
	if err != nil || gjson.GetBytes(b, "parallel_tool_calls").Type != gjson.False {
		t.Errorf("implicit parallel tools: %s %v", b, err)
	}
}
func TestProviderReviewResponse(t *testing.T) {
	for _, data := range []string{`{"error":{"message":"private"}}`, `{"status":"failed","output":[]}`,
		`{"status":"completed","output":[{"type":"function_call","call_id":"x","name":"f","arguments":"{}"},{"type":"function_call","call_id":"x","name":"f","arguments":"{}"}]}`,
		`{"status":"completed","output":[{"type":"function_call","call_id":"x","name":"f","arguments":"{"}]}`, `{}`, "data: {\"type\":\"response.completed\"}\n\n", "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"failed\",\"error\":{\"message\":\"private\"}}}\n\n"} {
		stream := strings.HasPrefix(data, "data:")
		ct := "application/json"
		if stream {
			ct = "text/event-stream"
		}
		c, w := providerContext(context.Background(), &database.APIKeyRow{}, "")
		resp := providerResponse(200, ct, data)
		err := writeProviderResponse(c, resp, providerRequest{alias: "provider/auto/x"}, stream)
		resp.Body.Close()
		if err == nil || strings.Contains(w.Body.String(), "private") || c.Writer.Written() || w.Header().Get("Content-Type") == "text/event-stream" {
			t.Errorf("accepted malformed upstream response %s", data)
		}
	}
}
func TestProviderReviewCapabilityAndCredential(t *testing.T) {
	f := newProviderFixture(t)
	p, r := f.add(t, providerCases[1])
	c, _ := providerContext(t.Context(), f.key, "")
	plan, err := f.h.planProvider(c, providerRequest{alias: r.Alias, keyID: f.key.ID})
	if err != nil {
		t.Fatal(err)
	}
	a := &providerAttempt{resource: p, target: plan.ranked[0]}
	a.target.Target.Model = "not-authorized"
	req, err := a.BuildRequest(t.Context(), plan.candidates[p.AccountID].Account, []byte(`{"input":"x"}`))
	if err == nil {
		io.Copy(io.Discard, req.Body)
		req.Body.Close()
		t.Error("unauthorized target received credential")
	}
}

func TestProviderReviewFallbackPermissions(t *testing.T) {
	f := newProviderFixture(t)
	_, paid := f.add(t, providerCases[1])
	p, k := f.add(t, providerCases[5])
	r := database.ProviderRoute{KeyID: f.key.ID, Enabled: true, Mode: "auto", Alias: "provider/auto/mix", Targets: []database.ProviderTarget{paid.Targets[0], k.Targets[0]}}
	// Keep the Pass candidate registered but temporarily unavailable.
	f.h.providerLab.hold(auth.ProviderCandidate{Resource: p, Generation: 1}, "mini", classifyProviderError(401, nil, nil))
	hits := 0
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		hits++
		if req.URL.Host != "api.openai.com" {
			t.Error("wrong target")
		}
		return providerResponse(200, "application/json", providerJSON), nil
	})
	for _, tc := range []struct{ paid, cross, ok bool }{{false, false, false}, {true, false, false}, {false, true, false}, {true, true, true}} {
		r.Targets[0].AllowPaidFallback = tc.paid
		r.Targets[0].AllowCrossPlatformFallback = tc.cross
		var err error
		r, err = f.h.db.SaveProviderRoute(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		w := f.call(t.Context(), f.key, r.Alias, `"input":"hi"`)
		if (w.Code == 200) != tc.ok || (!tc.ok && hits != 0) || (tc.ok && hits != 1) {
			t.Fatalf("flags %v, got %d sends %d", tc, w.Code, hits)
		}
	}
	rotated, err := f.h.db.SaveProviderResource(t.Context(), p, "test-replacement")
	if err != nil || rotated.EntitlementVerified {
		t.Fatal("wallet verification survived rotation", err)
	}
}

func TestProviderReviewFailedConversionDoesNotBind(t *testing.T) {
	f := newProviderFixture(t)
	_, a := f.add(t, providerCases[1])
	_, b := f.add(t, providerCases[2])
	hits := 0
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		hits++
		if req.URL.Host != "api.deepseek.com" {
			t.Error("wrong target")
		}
		return providerResponse(200, "application/json", providerJSON), nil
	})
	c, w := providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stop":"x"}`, a.Alias))
	c.Request.Header.Set("Session_id", "same")
	f.h.ChatCompletions(c)
	if w.Code != 400 || hits != 0 {
		t.Fatal(w.Code, hits)
	}
	c, w = providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,"input":"hi"}`, b.Alias))
	c.Request.Header.Set("Session_id", "same")
	f.h.Responses(c)
	if w.Code != 200 || hits != 1 {
		t.Fatal(w.Code, hits)
	}
}

func TestProviderReviewCodexSlot(t *testing.T) {
	f := newProviderFixture(t)
	p, r := f.add(t, providerCases[0])
	a := f.h.store.FindByID(p.AccountID)
	hits := 0
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		hits++
		if a.ActiveRequests.Load() != 1 || a.OccupiedRequests.Load() != 1 {
			t.Error("missing scheduler reservation")
		}
		return providerResponse(200, "application/json", providerJSON), nil
	})
	w := f.call(t.Context(), f.key, r.Alias, `"input":"hi"`)
	if w.Code != 200 || hits != 1 || a.ActiveRequests.Load() != 0 || a.OccupiedRequests.Load() != 0 {
		t.Fatalf("slot lifecycle status %d hits %d", w.Code, hits)
	}
}

func TestProviderReviewDisabledLegacyAndAnonymous(t *testing.T) {
	f := newProviderFixture(t)
	_, r := f.add(t, providerCases[1])
	c, w := providerContext(t.Context(), f.key, "")
	models := []api.Model{{ID: r.Alias}, {ID: "legacy"}}
	if got := f.h.providerModelChoices(c, nil, models); len(got) != 1 || got[0].ID != "legacy" {
		t.Fatal("reserved alias leaked")
	}
	t.Setenv("CODEX_PROVIDER_ROUTING", "")
	off := auth.NewStore(f.h.db, nil, nil)
	defer off.Stop()
	legacy := &Handler{store: off, db: f.h.db}
	if got := legacy.providerModelChoices(c, nil, models); len(got) != 2 {
		t.Fatal("legacy model hidden")
	}
	if legacy.handleProvider(c, []byte(`{"model":"provider/openai/mini","input":"hi"}`), false) || w.Body.Len() != 0 {
		t.Fatal("legacy intercepted")
	}
}

func TestProviderReviewInstructionRoles(t *testing.T) {
	b, err := providerPayload([]byte(`{"messages":[{"role":"system","content":"first"},{"role":"developer","content":"second"},{"role":"user","content":"next"}]}`), true, auth.ProviderProfile{Protocol: "responses", Models: []database.ProviderModel{{Model: "mini", Stream: true}}}, "mini")
	if err != nil || gjson.GetBytes(b, "input.0.role").Str != "system" || gjson.GetBytes(b, "input.1.role").Str != "developer" || gjson.GetBytes(b, "input.2.role").Str != "user" {
		t.Fatalf("role/order changed: %s %v", b, err)
	}
}
func TestProviderReviewIncompleteBridge(t *testing.T) {
	f := newProviderFixture(t)
	_, r := f.add(t, providerCases[5])
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		return providerResponse(200, "application/json", `{"choices":[{"message":{"role":"assistant","content":"partial"},"finish_reason":"length"}],"usage":{"prompt_tokens":2,"completion_tokens":1}}`), nil
	})
	c, w := providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, r.Alias))
	f.h.ChatCompletions(c)
	if w.Code != 200 || gjson.Get(w.Body.String(), "choices.0.finish_reason").Str != "length" || gjson.Get(w.Body.String(), "choices.0.message.content").Str != "partial" || gjson.Get(w.Body.String(), "usage.prompt_tokens").Int() != 2 {
		t.Fatalf("incomplete result: %d %s", w.Code, w.Body.String())
	}
}
func TestProviderReviewConcurrentTenants(t *testing.T) {
	f := newProviderFixture(t)
	_, r := f.add(t, providerCases[1])
	_, second := f.add(t, providerCases[2])
	for i, route := range []database.ProviderRoute{r, second} {
		route.Alias, route.Mode, route.Version = "provider/auto/same", "auto", 0
		if i == 1 {
			route.KeyID = f.other.ID
		}
		if _, err := f.h.db.SaveProviderRoute(t.Context(), route); err != nil {
			t.Fatal(err)
		}
	}
	var hits, fail atomic.Int64
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(req.Body)
		hits.Add(1)
		name := gjson.GetBytes(data, "input").Str
		if req.URL.Host != "api."+name+".com" || req.Header.Get("Authorization") != "Bearer test-"+name || req.Header.Get("Session_id") != "" {
			fail.Add(1)
		}
		return providerResponse(200, "application/json", providerJSON), nil
	})
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			key, platform := f.key, "openai"
			if i%2 != 0 {
				key, platform = f.other, "deepseek"
			}
			c, w := providerContext(t.Context(), key, fmt.Sprintf(`{"model":"provider/auto/same","input":%q}`, platform))
			c.Request.Header.Set("Session_id", "shared-downstream-id")
			f.h.Responses(c)
			if w.Code != 200 {
				fail.Add(1)
			}
		})
	}
	wg.Wait()
	if fail.Load() != 0 || hits.Load() != 100 {
		t.Fatalf("tenant isolation: failures %d, sends %d", fail.Load(), hits.Load())
	}
}

func TestProviderReviewAmbiguousModel(t *testing.T) {
	f := newProviderFixture(t)
	raw := `{"model":"legacy","Model":"provider/auto/hidden","input":"x"}`
	body, _, apiErr := normalizeResponsesWebSocketClientPayload([]byte(raw))
	if apiErr == nil && !containsProviderModel(body) {
		t.Fatal("ambiguous WebSocket model passed")
	}
	c, w := providerContext(t.Context(), f.key, raw)
	if !f.h.handleProvider(c, []byte(raw), false) || w.Code != 400 {
		t.Fatal("ambiguous HTTP model passed")
	}
	if containsProviderModel([]byte(`{"model":"legacy","input":"provider/auto/x"}`)) {
		t.Fatal("ordinary input intercepted")
	}
}
