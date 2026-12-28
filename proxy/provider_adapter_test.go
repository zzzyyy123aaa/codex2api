package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/cache"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type mockProvider func(*http.Request) (*http.Response, error)

func (f mockProvider) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type providerFixture struct {
	h          *Handler
	key, other *database.APIKeyRow
}

func newProviderFixture(t *testing.T) *providerFixture {
	t.Helper()
	setupOutputGuardHTTPTestEnv(t)
	t.Setenv("CODEX_PROVIDER_ROUTING", "observe")
	t.Setenv("CODEX_HTTP_AUTH_REPLAY", "")
	t.Setenv("CODEX_HTTP_AUTH_PREFLIGHT", "")
	db, err := database.New("sqlite", filepath.ToSlash(filepath.Join(t.TempDir(), "p.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tc := cache.NewMemory(32)
	t.Cleanup(func() { tc.Close() })
	s := auth.NewStore(db, tc, &database.SystemSettings{MaxConcurrency: 2})
	t.Cleanup(s.Stop)
	key := func(name string) *database.APIKeyRow {
		id, err := db.InsertAPIKey(t.Context(), name, name+"-local-fixture")
		if err != nil {
			t.Fatal(err)
		}
		row, err := db.GetAPIKeyByID(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	h := NewHandler(s, db, nil, nil)
	h.providerLab = &providerSandbox{}
	return &providerFixture{h, key("tenant"), key("other")}
}

type providerCase struct{ platform, product, region, protocol, prefix, endpoint, currency string }

var providerCases = []providerCase{
	{"codex", "subscription", "global", "codex", "codex/", "https://chatgpt.com/backend-api/codex/responses", ""},
	{"openai", "api", "global", "responses", "openai/", "https://api.openai.com/v1/responses", "USD"},
	{"deepseek", "api", "cn", "responses", "deepseek/", "https://api.deepseek.com/responses", "CNY"},
	{"bailian", "payg", "cn-beijing", "responses", "bailian/payg/", "https://dashscope.aliyuncs.com/compatible-mode/v1/responses", "CNY"},
	{"ark", "payg", "cn-beijing", "responses", "ark/payg/", "https://ark.cn-beijing.volces.com/api/v3/responses", "CNY"},
	{"kilo", "pass", "global", "chat", "kilo/", "https://ai-gateway.kilo.ai/api/v1/chat/completions", ""},
}

func (f *providerFixture) add(t *testing.T, s providerCase) (database.ProviderResource, database.ProviderRoute) {
	t.Helper()
	ctx := t.Context()
	p := database.ProviderResource{Platform: s.platform, Product: s.product, Region: s.region, Protocol: s.protocol, BillingScope: "personal/shared", Enabled: true, EntitlementVerified: s.platform == "kilo", Models: []database.ProviderModel{{Model: "mini", Stream: true, Tools: true}}}
	token := "test-" + s.platform
	var err error
	if s.platform == "codex" {
		p.AccountID, err = f.h.db.InsertAccountWithCredentials(ctx, "native", map[string]any{"access_token": token, "account_id": "workspace", "plan_type": "pro", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err = f.h.store.LoadAccountByID(ctx, p.AccountID); err != nil {
			t.Fatal(err)
		}
		token = ""
	}
	p, err = f.h.db.SaveProviderResource(ctx, p, token)
	if err != nil {
		t.Fatal(err)
	}
	if s.platform != "codex" && f.h.store.LoadAccountByID(ctx, p.AccountID) == nil {
		t.Fatal("entered legacy pool")
	}
	target := database.ProviderTarget{AccountID: p.AccountID, Product: p.Product, Model: "mini", Version: p.Version, Region: p.Region, Currency: s.currency}
	if s.currency != "" {
		target.PaidLimitMinor = 10
	}
	r, err := f.h.db.SaveProviderRoute(ctx, database.ProviderRoute{KeyID: f.key.ID, Alias: "provider/" + s.prefix + "mini", Mode: "manual", Enabled: true, Targets: []database.ProviderTarget{target}})
	if err != nil {
		t.Fatal(err)
	}
	return p, r
}

func providerContext(ctx context.Context, row *database.APIKeyRow, body string) (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Authorization", "Bearer "+row.Key)
	c.Request.Header.Set("ChatGPT-Account-Id", "client-workspace")
	c.Request.Header.Set("X-Installation-Id", "client-installation")
	c.Set(contextAPIKeyID, row.ID)
	c.Set(contextAPIKeyRow, row)
	return c, w
}
func (f *providerFixture) call(ctx context.Context, key *database.APIKeyRow, alias, fields string) *httptest.ResponseRecorder {
	c, w := providerContext(ctx, key, fmt.Sprintf(`{"model":%q,%s}`, alias, fields))
	f.h.Responses(c)
	return w
}
func providerResponse(status int, ct, body string) *http.Response {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	w.WriteString(body)
	return w.Result()
}

const providerJSON = `{"id":"test","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":2}}`

func TestProviderMatrix(t *testing.T) {
	f := newProviderFixture(t)
	for _, s := range providerCases {
		t.Run(s.platform, func(t *testing.T) {
			p, r := f.add(t, s)
			var hits atomic.Int64
			f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
				hits.Add(1)
				data, _ := io.ReadAll(req.Body)
				if req.URL.String() != s.endpoint || req.Header.Get("Authorization") != "Bearer test-"+s.platform || req.Header.Get("X-Installation-Id") != "" || req.Header.Get("ChatGPT-Account-Id") == "client-workspace" || s.platform != "codex" && req.Header.Get("ChatGPT-Account-Id") != "" || gjson.GetBytes(data, "model").String() != "mini" || strings.Contains(string(data), "private") {
					t.Error("wrong identity or target")
				}
				if s.protocol == "chat" {
					return providerResponse(200, "application/json", `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2}}`), nil
				}
				return providerResponse(200, "application/json", providerJSON), nil
			})
			for _, tc := range []struct {
				name   string
				key    *database.APIKeyRow
				fields string
				status int
			}{
				{"allowed", f.key, `"input":"hello","metadata":{"local":"private"}`, 200},
				{"unauthorized", f.other, `"input":"hello"`, 403},
				{"missing_capability", f.key, `"input":"hello","reasoning":{"effort":"high"}`, 400},
				{"revoked", f.key, `"input":"hello"`, 403},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if tc.name == "revoked" {
						p.Enabled = false
						if _, err := f.h.db.SaveProviderResource(t.Context(), p, ""); err != nil {
							t.Fatal(err)
						}
					}
					w := f.call(t.Context(), tc.key, r.Alias, tc.fields)
					if w.Code != tc.status || hits.Load() != 1 || tc.status == 200 && !strings.Contains(w.Body.String(), "ok") {
						t.Fatalf("status %d sends %d body %.250s", w.Code, hits.Load(), w.Body.String())
					}
				})
			}
		})
	}
}

func TestProviderObserveDiscoveryAndFilters(t *testing.T) {
	f := newProviderFixture(t)
	p, r := f.add(t, providerCases[1])
	f.h.providerLab = nil
	c, w := providerContext(t.Context(), f.key, "")
	f.h.ListModels(c)
	if !strings.Contains(w.Body.String(), r.Alias) {
		t.Fatal("authorized route not listed")
	}
	c, w = providerContext(t.Context(), f.other, "")
	f.h.ListModels(c)
	if strings.Contains(w.Body.String(), r.Alias) {
		t.Fatal("alias leak")
	}
	w = f.call(t.Context(), f.key, r.Alias, `"input":"hello"`)
	if w.Code != 409 || gjson.Get(w.Body.String(), "preview.platform").String() != "openai" {
		t.Fatal(w.Code, w.Body.String())
	}
	c, w = providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,"input":"hello"}`, r.Alias))
	c.Set(contextPinnedAccountID, p.AccountID+1)
	f.h.Responses(c)
	if w.Code != 403 {
		t.Fatal("pin", w.Code)
	}
	c, w = providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,"input":"hello"}`, r.Alias))
	f.h.ResponsesCompact(c)
	if w.Code != 400 {
		t.Fatal("compact allowed")
	}
	if err := f.h.db.UpdateAPIKeyAllowedGroups(t.Context(), f.key.ID, []int64{103}); err != nil {
		t.Fatal(err)
	}
	if got := f.call(t.Context(), f.key, r.Alias, `"input":"hi"`).Code; got != 403 {
		t.Fatal("group", got)
	}
	t.Setenv("CODEX_PROVIDER_ROUTING", "")
	store := auth.NewStore(f.h.db, nil, nil)
	defer store.Stop()
	if store.ProviderPreviewEnabled() {
		t.Fatal("not opt-in")
	}
}

func TestProviderRevokeWhileWaiting(t *testing.T) {
	f := newProviderFixture(t)
	p, r := f.add(t, providerCases[1])
	var sends atomic.Int64
	f.h.providerLab.transport = mockProvider(func(*http.Request) (*http.Response, error) {
		sends.Add(1)
		return providerResponse(200, "application/json", providerJSON), nil
	})
	release, err := f.h.providerLab.acquire(t.Context(), p.AccountID, 1)
	if err != nil {
		t.Fatal(err)
	}
	var wg, ready sync.WaitGroup
	var failures atomic.Int64
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for i := range 100 {
		ready.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			parent := t.Context()
			if i%2 == 0 {
				parent = ctx
			}
			c, _ := providerContext(parent, f.key, "")
			q := providerRequest{alias: r.Alias, keyID: f.key.ID}
			plan, err := f.h.planProvider(c, q)
			ready.Done()
			if err != nil {
				failures.Add(1)
				return
			}
			h := f.h
			h.simulateProvider(c, q, plan, []byte(`{"input":"hi"}`))
			if c.Writer.Status() != 403 && c.Writer.Status() != 499 {
				failures.Add(1)
			}
		}()
	}
	ready.Wait()
	cancel()
	r.Enabled = false
	if _, err = f.h.db.SaveProviderRoute(t.Context(), r); err != nil {
		t.Error(err)
	}
	if err = f.h.db.DeleteAPIKey(t.Context(), f.key.ID); err != nil {
		t.Error(err)
	}
	release()
	wg.Wait()
	if failures.Load() != 0 || sends.Load() != 0 || len(f.h.providerLab.slots[p.AccountID]) != 0 {
		t.Fatal(failures.Load(), sends.Load(), "slot leak or stale send")
	}
}
func TestProviderToolAndStream(t *testing.T) {
	f := newProviderFixture(t)
	_, r := f.add(t, providerCases[5])
	const fields = `"instructions":"sys","input":[{"role":"developer","content":"dev"},{"type":"function_call","call_id":"prev","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"prev","output":"done"}],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"stream":true`
	const delta = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-test","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}}]}}]}

`
	const tail = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2}}

data: [DONE]

`
	hits := 0
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		hits++
		raw, _ := io.ReadAll(req.Body)
		b := gjson.ParseBytes(raw)
		if b.Get("messages.0.role").String() != "system" || b.Get("messages.1.role").String() != "developer" || b.Get("messages.2.tool_calls.0.id").String() != "prev" || b.Get("messages.3.tool_call_id").String() != "prev" || b.Get("tools.0.function.name").String() != "lookup" {
			t.Errorf("bridge: %s", raw)
		}
		stream := delta
		if hits == 1 {
			stream += tail
		}
		return providerResponse(200, "text/event-stream", stream), nil
	})
	w := f.call(t.Context(), f.key, r.Alias, fields)
	s := w.Body.String()
	if w.Code != 200 || strings.Count(s, "response.completed") != 1 || strings.Count(s, `"input_tokens":7`) != 1 || !strings.Contains(s, `"arguments":"{\"q\":1}"`) || !strings.Contains(s, "call-test") {
		t.Fatal(w.Code, s)
	}
	w = f.call(t.Context(), f.key, r.Alias, fields)
	if hits != 2 || strings.Count(w.Body.String(), "response.failed") != 1 || strings.Contains(w.Body.String(), "response.completed") {
		t.Fatal("broken stream", hits, w.Body.String())
	}
	for _, in := range []string{
		`"input":"a","previous_response_id":"private"`,
		`"input":[{"type":"function_call_output","call_id":"missing","output":"xx"}]`,
		`"input":[{"type":"reasoning","encrypted_content":"private"}]`,
		`"input":[{"role":"user","content":[{"type":"input_image","file_id":"private"}]}]`,
		`"input":"a","background":true`, `"input":"a","parallel_tool_calls":true`,
		`"input":[{"type":"compaction_trigger"}]`,
	} {
		if got := f.call(t.Context(), f.key, r.Alias, in); got.Code != 400 || hits != 2 {
			t.Fatal(in, got.Code, hits)
		}
	}
}

func TestProviderChatAndAutomatic(t *testing.T) {
	f := newProviderFixture(t)
	_, a := f.add(t, providerCases[1])
	_, k := f.add(t, providerCases[5])
	auto, err := f.h.db.SaveProviderRoute(t.Context(), database.ProviderRoute{KeyID: f.key.ID, Enabled: true, Mode: "auto", Alias: "provider/auto/coding", Targets: []database.ProviderTarget{a.Targets[0], k.Targets[0]}})
	if err != nil {
		t.Fatal(err)
	}
	hits := 0
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		hits++
		data, _ := io.ReadAll(req.Body)
		if req.URL.Host != "ai-gateway.kilo.ai" || gjson.GetBytes(data, "messages.0.content").String() != "hi" {
			t.Fatal("wrong platform or body")
		}
		return providerResponse(200, "text/event-stream", `data: {"choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":1}}

data: [DONE]

`), nil
	})
	for _, stream := range []bool{false, true} {
		c, w := providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":%t}`, auto.Alias, stream))
		c.Request.Header.Set("Session_id", "test-session")
		f.h.ChatCompletions(c)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") || strings.Contains(w.Body.String(), "[DONE]") != stream {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	auto.Targets = auto.Targets[:1]
	if _, err = f.h.db.SaveProviderRoute(t.Context(), auto); err != nil {
		t.Fatal(err)
	}
	c, w := providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,"input":"hi"}`, auto.Alias))
	c.Request.Header.Set("Session_id", "test-session")
	f.h.Responses(c)
	if w.Code != 409 || hits != 2 {
		t.Fatal("session switch", w.Code, hits)
	}
}

func TestProviderFailureIsolation(t *testing.T) {
	for _, tc := range []struct {
		status       int
		code, reason string
		model        bool
	}{
		{401, "", "credential_rejected", false}, {403, "", "permission_denied", true}, {429, "model_rate_limit", "model_rate", true}, {429, "insufficient_balance", "balance", false}, {429, "quota_exhausted", "quota", false}, {429, "unknown", "rate", false},
	} {
		failure := classifyProviderError(tc.status, http.Header{"Retry-After": {"70"}}, []byte(fmt.Sprintf(`{"error":{"code":%q}}`, tc.code)))
		if failure.reason != tc.reason || failure.modelOnly != tc.model || !failure.rejected || tc.status == 429 && failure.cooldown != 70*time.Second {
			t.Fatal(failure)
		}
		var s providerSandbox
		old := auth.ProviderCandidate{Generation: 1, Resource: auth.ProviderProfile{AccountID: 5, Version: 2}}
		s.hold(old, "m", failure)
		if !s.blocked(old, "m") || s.blocked(old, "other") == tc.model {
			t.Fatal("hold scope")
		}
		old.Generation++
		if s.blocked(old, "m") {
			t.Fatal("poisoned next generation")
		}
	}
	f := newProviderFixture(t)
	p, r := f.add(t, providerCases[1])
	sends := 0
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		sends++
		switch sends {
		case 1:
			resp := providerResponse(307, "application/json", "{}")
			resp.Header.Set("Location", "http://169.254.169.254/latest")
			return resp, nil
		case 2:
			return nil, context.DeadlineExceeded
		case 3:
			var err error
			p, err = f.h.db.SaveProviderResource(t.Context(), p, "test-rotated")
			if err != nil {
				t.Fatal(err)
			}
			r.Targets[0].Version = p.Version
			r, err = f.h.db.SaveProviderRoute(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			return providerResponse(401, "application/json", `{"error":{"message":"private_error"}}`), nil
		default:
			if req.Header.Get("Authorization") != "Bearer test-rotated" {
				t.Fatal("old credential")
			}
			return providerResponse(200, "application/json", providerJSON), nil
		}
	})
	for i, status := range []int{403, 504, 503, 200} {
		w := f.call(t.Context(), f.key, r.Alias, `"input":"hello"`)
		if w.Code != status || sends != i+1 || strings.Contains(w.Body.String(), "private_error") {
			t.Fatal(i, w.Code, sends, w.Body.String())
		}
	}
}
func TestProviderPolicyDuringRetry(t *testing.T) {
	f := newProviderFixture(t)
	p, r := f.add(t, providerCases[1])
	p.AccountID = 0
	p.Version = 0
	p, err := f.h.db.SaveProviderResource(t.Context(), p, "test-secondary")
	if err != nil {
		t.Fatal(err)
	}
	second := r.Targets[0]
	second.AccountID = p.AccountID
	r.Targets = append(r.Targets, second)
	r, err = f.h.db.SaveProviderRoute(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	f.h.store.SetMaxRetries(1)
	hits := 0
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		hits++
		if hits == 1 {
			if req.Header.Get("Authorization") != "Bearer test-openai" {
				t.Fatal("unexpected primary")
			}
			return providerResponse(401, "application/json", "{}"), nil
		}
		if req.Header.Get("Authorization") != "Bearer test-secondary" {
			t.Fatal("credential mixup")
		}
		return providerResponse(200, "application/json", providerJSON), nil
	})
	if w := f.call(t.Context(), f.key, r.Alias, `"input":"x"`); w.Code != 200 || hits != 2 {
		t.Fatal(w.Code, hits)
	}
	if w := f.call(t.Context(), f.key, r.Alias, `"input":"x"`); w.Code != 200 || hits != 3 {
		t.Fatal(w.Code, hits)
	}
	rules := []database.APIKeyModelRequestLimit{{ID: "test_model", Model: "mini", MaxRequests: 1, Window: "week", Timezone: "UTC", ResetWeekday: 1, ResetTime: "00:00"}}
	if err = f.h.db.UpdateAPIKeyLimits(t.Context(), f.key.ID, database.APIKeyLimits{ModelRequestLimits: rules}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.h.db.ConsumeAPIKeyModelRequest(t.Context(), f.key.ID, "used", "mini", rules, time.Now()); err != nil {
		t.Fatal(err)
	}
	if w := f.call(t.Context(), f.key, r.Alias, `"input":"x"`); w.Code != 429 || hits != 3 {
		t.Fatal("budget", w.Code, hits, w.Body.String())
	}
}

func TestProviderNoReplayAfterAmbiguousResult(t *testing.T) {
	f := newProviderFixture(t)
	p, r := f.add(t, providerCases[2])
	p.AccountID = 0
	p.Version = 0
	p, err := f.h.db.SaveProviderResource(t.Context(), p, "test-fallback")
	if err != nil {
		t.Fatal(err)
	}
	second := r.Targets[0]
	second.AccountID = p.AccountID
	r.Targets = append(r.Targets, second)
	r, err = f.h.db.SaveProviderRoute(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	hits := 0
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		hits++
		if req.Header.Get("Authorization") != "Bearer test-deepseek" {
			t.Fatal("unexpected fallback")
		}
		if hits == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		if hits == 2 {
			return providerResponse(500, "application/json", "{}"), nil
		}
		resp := providerResponse(429, "application/json", `{"error":{"code":"model_rate_limit"}}`)
		resp.Header.Set("Retry-After", "17")
		return resp, nil
	})
	for i := 1; i <= 3; i++ {
		w := f.call(t.Context(), f.key, r.Alias, `"input":"x","tools":[{"type":"function","name":"f"}]`)
		if w.Code != 503 || hits != i {
			t.Fatal(w.Code, hits)
		}
		if i == 3 && w.Header().Get("Retry-After") != "17" {
			t.Fatal(w.Header())
		}
	}
}
func TestProviderAuthenticatedHTTP(t *testing.T) {
	f := newProviderFixture(t)
	f.h.providerLab = nil
	_, route := f.add(t, providerCases[3])
	engine := gin.New()
	f.h.RegisterRoutes(engine)
	for _, tc := range []struct {
		key, path, body string
		status          int
	}{
		{f.key.Key, "/v1/models", "", 200},
		{f.key.Key, "/v1/responses", `{"model":"provider/bailian/payg/mini","input":"hello"}`, 409},
		{f.key.Key, "/chat/completions", `{"model":"provider/bailian/payg/mini","messages":[{"role":"user","content":"hello"}]}`, 409},
		{f.other.Key, "/v1/responses", `{"model":"provider/bailian/payg/mini","input":"hello"}`, 403},
	} {
		method := "POST"
		if tc.body == "" {
			method = "GET"
		}
		req := httptest.NewRequest(method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != tc.status || tc.status == 200 && !strings.Contains(w.Body.String(), route.Alias) || tc.status == 409 && gjson.Get(w.Body.String(), "error.code").String() != "provider_preview_only" {
			t.Fatalf("%s %d %.200s", tc.path, w.Code, w.Body.String())
		}
	}
}
