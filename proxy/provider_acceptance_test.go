package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// This file exercises the downstream HTTP surface and the injected RoundTripper.
// The manifest contains expected wire destinations. It never constructs clients.
type acceptanceChannel struct {
	Platform, Product, Region, Protocol, Alias, Endpoint, Currency, Ledger string
	CacheState                                                             string `json:"cache_state"`
}
type acceptanceUsage struct{ Input, Cached, Output, Reasoning, Total int64 }
type acceptanceMatrix struct {
	Version               int
	Scope                 string
	Supported, Unverified []string
	Rejected              map[string]int
	Usage                 acceptanceUsage
	Channels              []acceptanceChannel
}

func acceptanceFixture(t *testing.T) acceptanceMatrix {
	t.Helper()
	data, err := os.ReadFile("testdata/provider_acceptance/v1.json")
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m acceptanceMatrix
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	if dec.Decode(new(any)) != io.EOF || !providerUniqueJSON(gjson.ParseBytes(data), 0) || m.Version != 1 || m.Scope != "offline_provider_sim" {
		t.Fatal("invalid F1 manifest version, fields or scope")
	}
	// Removing a row or test case must fail rather than silently reduce coverage.
	if len(m.Channels) != 6 || len(providerCases) != len(m.Channels) ||
		!slices.Equal(m.Supported, []string{"manual", "auto", "responses_json", "responses_sse", "chat_json", "serial_tools"}) ||
		!slices.Equal(m.Unverified, []string{"live_endpoint", "official_desktop", "real_entitlement", "real_invoice"}) ||
		!maps.Equal(m.Rejected, map[string]int{"wrong_key": 403, "unknown_alias": 403, "wrong_pin": 403, "private_parent": 400, "private_file": 400, "parallel_tools": 400, "revoked": 403}) ||
		m.Usage != (acceptanceUsage{1000, 800, 100, 30, 1100}) {
		t.Fatal("incomplete F1 v1 coverage")
	}
	seen := map[string]bool{}
	for i, c := range m.Channels {
		s := providerCases[i]
		ledger, cache := s.currency, "known"
		switch s.platform {
		case "codex":
			ledger = "dual_window"
		case "kilo":
			ledger = "credits"
		case "deepseek":
			cache = "missing"
		}
		if seen[c.Platform] || c != (acceptanceChannel{s.platform, s.product, s.region, s.protocol, "provider/" + s.prefix + "mini", s.endpoint, s.currency, ledger, cache}) {
			t.Fatalf("F1 row %d differs from the B2 catalog", i)
		}
		seen[c.Platform] = true
	}
	return m
}

func TestProviderAcceptanceContract(t *testing.T) {
	m := acceptanceFixture(t)
	f := newProviderFixture(t)
	for i, row := range m.Channels {
		_, manual := f.add(t, providerCases[i])
		if manual.Alias != row.Alias {
			t.Fatal("incorrect manual alias")
		}
		_, err := f.h.db.SaveProviderRoute(t.Context(), database.ProviderRoute{
			KeyID: f.key.ID, Mode: "auto", Enabled: true, Alias: "provider/auto/" + row.Platform, Targets: manual.Targets,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The production handler must remain preview-only, including when opted in.
	f.h.providerLab = nil
	for _, row := range m.Channels {
		for _, alias := range []string{row.Alias, "provider/auto/" + row.Platform} {
			w := f.call(t.Context(), f.key, alias, `"input":"x"`)
			r := gjson.Parse(w.Body.String())
			if w.Code != 409 || r.Get("error.code").Str != "provider_preview_only" || r.Get("preview.platform").Str != row.Platform || r.Get("preview.model").Str != "mini" {
				t.Fatalf("preview %s: status=%d", alias, w.Code)
			}
		}
	}
}

func acceptanceWire(t *testing.T, req *http.Request, row acceptanceChannel) gjson.Result {
	t.Helper()
	defer req.Body.Close()
	body, err := io.ReadAll(req.Body)
	if err != nil || req.Method != http.MethodPost || req.URL.String() != row.Endpoint || !acceptanceWireValid(req.Header, body, row) {
		t.Fatal("wrong destination, credential, workspace, model or metadata")
	}
	return gjson.ParseBytes(body)
}

func acceptanceWireValid(h http.Header, body []byte, row acceptanceChannel) bool {
	if !quotaSingleHeader(h, "Authorization", "Bearer test-"+row.Platform) ||
		row.Platform == "codex" && !quotaSingleHeader(h, "ChatGPT-Account-Id", "workspace") {
		return false
	}
	// Header.Get sees only one canonical spelling and the first value.
	for name := range h {
		if strings.EqualFold(name, "X-Installation-Id") || strings.EqualFold(name, "OpenAI-Project") ||
			row.Platform != "codex" && strings.EqualFold(name, "ChatGPT-Account-Id") {
			return false
		}
	}
	return validQuotaPayload(body) && gjson.GetBytes(body, "model").Str == "mini" && !bytes.Contains(body, []byte("private-fixture"))
}

func TestProviderAcceptanceWireIsolation(t *testing.T) {
	const body = `{"model":"mini"}`
	for _, row := range acceptanceFixture(t).Channels {
		h := http.Header{}
		h.Set("Authorization", "Bearer test-"+row.Platform)
		if row.Platform == "codex" {
			h.Set("ChatGPT-Account-Id", "workspace")
		}
		if !acceptanceWireValid(h, []byte(body), row) {
			t.Fatalf("%s valid request rejected", row.Platform)
		}
		for _, name := range []string{"Authorization", "ChatGPT-Account-Id", "X-Installation-Id", "OpenAI-Project"} {
			for _, spelling := range []string{http.CanonicalHeaderKey(name), strings.ToLower(name)} {
				dup := h.Clone()
				dup[spelling] = append(dup[spelling], "private-fixture")
				if acceptanceWireValid(dup, []byte(body), row) {
					t.Fatalf("%s accepted conflicting %s", row.Platform, spelling)
				}
			}
		}
		for _, invalid := range []string{`{"model":"mini","model":"other"}`, `{"model":"mini","input":{"id":1,"\u0069d":2}}`} {
			if acceptanceWireValid(h, []byte(invalid), row) {
				t.Fatalf("%s accepted ambiguous payload", row.Platform)
			}
		}
	}
}

func acceptanceOutput(t *testing.T, w *httptest.ResponseRecorder, stream bool) gjson.Result {
	t.Helper()
	if w.Code != 200 {
		t.Fatalf("status=%d code=%s", w.Code, gjson.Get(w.Body.String(), "error.code").Str)
	}
	if !stream {
		if !gjson.ValidBytes(w.Body.Bytes()) || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			t.Fatal("invalid JSON response")
		}
		return gjson.Parse(w.Body.String())
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatal("missing SSE content type")
	}
	var result gjson.Result
	err := ReadSSEStream(w.Body, func(data []byte) bool {
		if result.Exists() || !gjson.ValidBytes(data) {
			t.Fatal("invalid SSE or frame after terminal")
		}
		switch gjson.GetBytes(data, "type").Str {
		case "response.completed":
			result = gjson.GetBytes(data, "response")
			if result.Get("status").Str != "completed" {
				t.Fatal("bad terminal status")
			}
		case "response.failed", "response.incomplete":
			t.Fatal("failed SSE terminal")
		}
		return true
	})
	if err != nil || !result.Exists() {
		t.Fatal("missing terminal", err)
	}
	return result
}

// D09: a single authenticated Key, six aliases, three new sessions per alias.
func TestProviderAcceptanceManual(t *testing.T) {
	m := acceptanceFixture(t)
	f := newProviderFixture(t)
	engine := gin.New()
	f.h.RegisterRoutes(engine)
	var ids []string
	o := auth.NewQuotaObserver(f.h.db, auth.QuotaOptions{OnStart: func(a database.QuotaAttempt) { ids = append(ids, a.ID) }})
	t.Cleanup(o.Close)
	f.h.store.SetQuotaObserver(o)
	var accounts []int64
	var routes []database.ProviderRoute
	for i := range m.Channels {
		p, r := f.add(t, providerCases[i])
		accounts = append(accounts, p.AccountID)
		routes = append(routes, r)
	}
	const chatHistory = `"messages":[{"role":"user","content":"fixture"},{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"result"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"parallel_tool_calls":false,"max_completion_tokens":128`
	for i, row := range m.Channels {
		t.Run(row.Platform, func(t *testing.T) {
			sends := 0
			for _, kind := range []string{"responses_json", "responses_sse", "chat_json"} {
				t.Run(kind, func(t *testing.T) {
					chat, stream := kind == "chat_json", kind == "responses_sse"
					path, fields := "/v1/responses", matrixHistory
					if chat {
						path, fields = "/v1/chat/completions", chatHistory
					}
					f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
						sends++
						b := acceptanceWire(t, req, row)
						// Chat input uses the streaming bridge even for a compact downstream reply.
						if b.Get("stream").Bool() != (chat || stream || row.Protocol != "responses") || b.Get("parallel_tool_calls").Type != gjson.False {
							t.Fatal("stream or tool policy")
						}
						if row.Protocol == "chat" {
							if b.Get("messages.0.role").Str != "user" || b.Get("messages.1.role").Str != "assistant" || b.Get("messages.2.role").Str != "tool" ||
								b.Get("messages.1.tool_calls.0.id").Str != "a" || b.Get("messages.2.tool_call_id").Str != "a" || b.Get("messages.2.content").Str != "result" ||
								b.Get("max_completion_tokens").Int() != 128 || !b.Get("stream_options.include_usage").Bool() {
								t.Fatal("chat roles, tools or limits changed")
							}
						} else if b.Get("input.0.role").Str != "user" || b.Get("input.1.call_id").Str != "a" || b.Get("input.2.call_id").Str != "a" ||
							b.Get("input.2.output").Str != "result" || b.Get("max_output_tokens").Int() != 128 || b.Get("store").Type != gjson.False {
							t.Fatal("responses roles, tools or limits changed")
						}
						return matrixReply(row.Platform, b.Get("stream").Bool()), nil
					})
					body := fmt.Sprintf(`{"model":%q,"stream":%t,"metadata":{"local":"private-fixture"},%s}`, row.Alias, stream, fields)
					req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Authorization", "Bearer "+f.key.Key)
					req.Header.Set("Session_id", "fixture-"+row.Platform+"-"+kind)
					for _, k := range []string{"ChatGPT-Account-Id", "OpenAI-Project", "X-Installation-Id"} {
						req.Header.Set(k, "private-fixture")
					}
					w := httptest.NewRecorder()
					before := sends
					engine.ServeHTTP(w, req)
					out := acceptanceOutput(t, w, stream)
					if before+1 != sends || out.Get("model").Str != row.Alias || out.Get("usage.total_tokens").Int() != m.Usage.Total {
						t.Fatal("attempt count, alias or usage mismatch")
					}
					call, id := out.Get("output.0"), out.Get("output.0.call_id").Str
					if chat {
						if out.Get("choices.0.finish_reason").Str != "tool_calls" || out.Get("choices.0.message.role").Str != "assistant" {
							t.Fatal("missing chat assistant/tool terminal")
						}
						call = out.Get("choices.0.message.tool_calls.0.function")
						id = out.Get("choices.0.message.tool_calls.0.id").Str
					}
					if id != "b" || call.Get("name").Str != "lookup" || call.Get("arguments").Str != `{"n":1}` {
						t.Fatal("tool projection mismatch")
					}
				})
			}
			for _, test := range []string{"wrong_key", "unknown_alias", "wrong_pin", "private_parent", "private_file", "parallel_tools", "revoked"} {
				t.Run(test, func(t *testing.T) {
					key, alias, fields := f.key, row.Alias, `"input":"x"`
					switch test {
					case "wrong_key":
						key = f.other
					case "unknown_alias":
						alias += "-missing"
					case "private_parent":
						fields += `,"previous_response_id":"private-fixture"`
					case "private_file":
						fields = `"input":[{"role":"user","content":[{"type":"input_file","file_id":"private-fixture"}]}]`
					case "parallel_tools":
						fields += `,"parallel_tool_calls":true`
					case "revoked":
						r := routes[i]
						r.Enabled = false
						if _, err := f.h.db.SaveProviderRoute(t.Context(), r); err != nil {
							t.Fatal(err)
						}
					}
					c, w := providerContext(t.Context(), key, fmt.Sprintf(`{"model":%q,%s}`, alias, fields))
					if test == "wrong_pin" {
						c.Set(contextPinnedAccountID, accounts[(i+1)%len(accounts)])
					}
					before := sends
					f.h.Responses(c)
					if sends != before || w.Code != m.Rejected[test] {
						t.Fatalf("status=%d unexpected sends=%d", w.Code, sends-before)
					}
				})
			}
		})
	}
	o.Close()
	if len(ids) != 3*len(m.Channels) || o.Stats().Failed != 0 || o.Stats().Dropped != 0 {
		t.Fatalf("attempts=%d stats=%+v", len(ids), o.Stats())
	}
	seen := map[string]bool{}
	for i, id := range ids {
		row := m.Channels[i/3]
		a, c, err := f.h.db.QuotaAttemptByID(t.Context(), id)
		if err != nil || a.LogicalID == "" || seen[a.LogicalID] || a.Ref.AccountID != accounts[i/3] || a.Ref.Product != row.Product || a.Ref.Platform != row.Platform ||
			c.Result != "completed" || c.Outcome != "possible" || c.Model != "reported" || c.Usage == nil || !c.Usage.ModelReported || c.Usage.Cached.State != row.CacheState ||
			c.InputTokens != m.Usage.Input || c.OutputTokens != m.Usage.Output || c.ReasoningTokens != m.Usage.Reasoning ||
			c.Usage.Total.Value != m.Usage.Total || row.CacheState == "known" && c.CachedTokens != m.Usage.Cached {
			t.Fatalf("%s/%d: logical identity or native evidence mismatch: %v", row.Platform, i%3, err)
		}
		seen[a.LogicalID] = true
	}
}
