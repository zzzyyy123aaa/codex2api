package proxy

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

func TestQuotaBridgeProvider(t *testing.T) {
	const first = "data: " + `{"model":"reported","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n"
	const done = "data: [DONE]\n\n"
	const tail = "data: " + `{"choices":[],"usage":{"prompt_tokens":1000,"prompt_tokens_details":{"cached_tokens":800},"completion_tokens":100,"total_tokens":1100}}` + "\n\n"
	const reply = `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]`
	for _, tc := range []struct {
		name, contentType, response, result, cacheState string
		cache                                           int64
	}{
		{"usage_only", "text/event-stream", first + tail + tail + done, "completed", "known", 800},
		{"no_usage", "text/event-stream", first + done, "completed", "missing", 0},
		{"json_zero", "application/json", reply + `,"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens":1}}`, "completed", "known", 0},
		{"json_absent", "application/json", reply + `,"usage":{"prompt_tokens":10,"completion_tokens":1}}`, "completed", "missing", 0},
		{"json_invalid", "application/json", reply + `,"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":-1},"completion_tokens":1}}`, "completed", "invalid", 0},
		{"json_null", "application/json", reply + `,"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":null},"completion_tokens":1}}`, "completed", "invalid", 0},
		{"json_duplicate", "application/json", reply + `,"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":0,"cached_tokens":8},"completion_tokens":1}}`, "completed", "conflict", 0},
		{"abrupt_eof", "text/event-stream", strings.Replace(first, `"stop"`, "null", 1) + tail, "interrupted", "known", 800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c quotaCapture
			o := c.observer(t, nil)
			body := []byte(`{"model":"alias","input":"hi","metadata":{"private-marker":"` + strings.Repeat("x", 1100) + `"}}`)
			ctx := withQuotaArrival(t.Context(), o, "logical", "responses", "alias", "high", len(body))
			p := database.ProviderResource{Platform: "kilo", Product: "pass", Region: "global", Protocol: "chat", BillingScope: "personal/shared", Enabled: true, EntitlementVerified: true, Models: []database.ProviderModel{{Model: "mini", Stream: true}}, Version: 17, AccountID: 1}
			target := auth.ProviderDecision{Target: database.ProviderTarget{AccountID: 1, Product: p.Product, Region: p.Region, Model: "mini", Version: p.Version}, Platform: p.Platform, Version: 23}
			account := &auth.Account{DBID: 1, UpstreamType: p.Platform, APIKey: "private-token"}
			a := providerAttempt{resource: p, target: target, authorize: func() error { return nil }, transport: mockProvider(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				data, err := io.ReadAll(r.Body)
				if err != nil || len(data) > 1024 || gjson.GetBytes(data, "model").String() != "mini" || !gjson.GetBytes(data, "messages").IsArray() {
					t.Fatal("fixture failed to cross the size bucket on conversion")
				}
				return providerResponse(200, tc.contentType, tc.response), nil
			})}
			resp, err := a.execute(ctx, account, body)
			if err != nil {
				t.Fatal(err)
			}
			var terminal string
			var projected string
			err = ReadSSEStream(resp.Body, func(data []byte) bool {
				switch kind := gjson.GetBytes(data, "type").String(); kind {
				case "response.completed", "response.failed":
					terminal = kind
					projected = gjson.GetBytes(data, "response.usage").Raw
				}
				return true
			})
			resp.Body.Close()
			o.Close()
			if err != nil || (tc.result == "completed" && terminal != "response.completed") || (tc.result == "interrupted" && terminal != "response.failed") {
				t.Fatalf("changed downstream terminal %q, err %v", terminal, err)
			}
			if len(c.arrivals) != 1 || len(c.starts) != 1 || len(c.ends) != 1 {
				t.Fatalf("demand/start/end %d/%d/%d", len(c.arrivals), len(c.starts), len(c.ends))
			}
			d, s, e := c.arrivals[0], c.starts[0], c.ends[0]
			if d.Model != "alias" || d.InputBucket != 4 || d.Effort != "high" || s.Model != "mini" || s.InputBucket != 1 || s.Protocol != "chat" || s.Effort != "unknown" || s.ResourceVersion != 17 || s.RouteVersion != 23 {
				t.Errorf("request and wire features mixed: %+v %+v", d, s)
			}
			u := e.Usage
			if e.Result != tc.result || u == nil || !u.Valid() || u.Protocol != "chat" || u.Cached.State != tc.cacheState || (tc.cacheState == "known" && u.Cached.Value != tc.cache) {
				t.Fatalf("result=%q usage=%+v", e.Result, u)
			}
			if tc.cache == 800 && (u.Input.Value != 1000 || u.Output.Value != 100 || u.Total.Value != 1100 || !u.ModelReported || e.Model != "reported" || u.Cached.Source != "prompt_tokens_details.cached_tokens") {
				t.Fatalf("lost native fields: %s %+v", e.Model, u)
			}
			if tc.contentType == "application/json" && (u.ModelReported || u.Total.State != "missing") {
				t.Fatalf("bridge defaults mistaken for native model or total: %+v", u)
			}
			if tc.name == "json_null" && gjson.Get(projected, "input_tokens_details.cached_tokens").Raw != "0" {
				t.Fatalf("changed downstream null projection: %s", projected)
			}
			if tc.name == "no_usage" {
				for _, field := range []string{"input_tokens", "output_tokens", "total_tokens"} {
					if gjson.Get(projected, field).Raw != "0" {
						t.Fatalf("legacy downstream projection changed: %s", projected)
					}
				}
				if u.Input.State != "missing" || u.Output.State != "missing" || u.Total.State != "missing" {
					t.Fatalf("synthetic fields replaced missing usage: %+v", u)
				}
			}
			raw, err := json.Marshal([]any{d, s, e})
			if err != nil || strings.Contains(string(raw), "private-") {
				t.Fatal("private data retained by observer")
			}
		})
	}
}

// A decoder may close the compressed body before the projection is even
// installed. In either case the observer must see exactly one completion.
func TestQuotaBridgeLegacyDecoding(t *testing.T) {
	const message = "data: " + `{"type":"message_start","message":{"model":"actual","usage":{"input_tokens":19,"output_tokens":1}}}` + "\n\n" +
		"data: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}` + "\n\n" +
		"data: " + `{"type":"message_stop"}` + "\n\n"
	const chat = `{"model":"actual","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":19,"completion_tokens":4}}`
	for _, protocol := range []string{"chat", "messages"} {
		t.Run(protocol, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Encoding", "gzip")
				body := chat
				w.Header().Set("Content-Type", "application/json")
				if protocol == "messages" {
					body = message
					w.Header().Set("Content-Type", "text/event-stream")
				}
				gz := gzip.NewWriter(w)
				_, _ = io.WriteString(gz, body)
				_ = gz.Close()
			}))
			defer srv.Close()
			var c quotaCapture
			o := c.observer(t, nil)
			ctx := withQuotaArrival(t.Context(), o, "logical", "responses", "alias", "high", 4100)
			acc := &auth.Account{DBID: 901, APIKey: "test", BaseURL: srv.URL + "/v1"}
			var resp *http.Response
			var err error
			if protocol == "messages" {
				acc.UpstreamType = auth.UpstreamGrok
				acc.SetGrokRoutingState(auth.GrokRoutingState{Models: []auth.GrokModelRoute{{ModelID: "grok-4.5", BaseURL: acc.BaseURL, APIBackend: auth.GrokProtocolMessages}}})
				resp, err = ExecuteGrokProtocolRequest(ctx, acc, GrokProtocolResponses, nil, []byte(`{"model":"grok-4.5","stream":true,"input":"hi"}`), "", nil)
			} else {
				acc.UpstreamType = auth.UpstreamOpenCode
				acc.OpenCode = auth.OpenCodeCredential{Mode: auth.OpenCodeModeZen}
				body := []byte(`{"model":"deepseek-v4-flash","input":"hi","stream":true}`)
				resp, err = ExecuteOpenCodeProtocolRequest(ctx, acc, GrokProtocolResponses, body, body, "", nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			var completed bool
			err = ReadSSEStream(resp.Body, func(data []byte) bool {
				if gjson.GetBytes(data, "type").String() == "response.completed" {
					completed = true
				}
				return true
			})
			resp.Body.Close()
			o.Close()
			if err != nil || !completed || len(c.starts) != 1 || len(c.ends) != 1 || c.starts[0].Protocol != protocol || c.starts[0].Model == "alias" || c.ends[0].Result != "completed" {
				t.Fatalf("protocol %s projection=%t starts=%+v ends=%+v err=%v", protocol, completed, c.starts, c.ends, err)
			}
			u := c.ends[0].Usage
			if u == nil || !u.Valid() || u.Protocol != protocol || u.Input.Value != 19 || u.Output.Value != 4 || u.Total.State != "missing" || u.Cached.State != "missing" {
				t.Fatalf("projected defaults or computed total replaced native counters: %+v", u)
			}
		})
	}
}

func TestQuotaBridgeMissingWire(t *testing.T) {
	var c quotaCapture
	o := c.observer(t, nil)
	ctx := withQuotaArrival(t.Context(), o, "id", "chat", "alias", "high", 4097)
	wire := CaptureQuotaWireLocked(ctx, &auth.Account{DBID: 1})
	wire.RecordAttempt("http", nil).Interrupted()
	o.Close()
	if len(c.arrivals) != 1 || len(c.starts) != 1 || c.arrivals[0].Model != "alias" || c.arrivals[0].InputBucket != 16 {
		t.Fatal("logical request features lost")
	}
	if a := c.starts[0]; a.Model != "" || a.InputBucket != 0 || a.Protocol != "" || a.Effort != "unknown" {
		t.Fatalf("missing adapter context borrowed ingress features: %+v", a)
	}
}

func TestQuotaBridgeConcurrentSnapshots(t *testing.T) {
	var c quotaCapture
	o := c.observer(t, nil)
	ctx := withQuotaArrival(t.Context(), o, "id", "chat", "alias", "high", 4097)
	wire := CaptureQuotaWireLocked(ctx, &auth.Account{DBID: 1})
	spooled := *wire
	payload := []byte(`{"model":"image","reasoning":{"effort":"low"},"input":"` + strings.Repeat("x", 1200) + `"}`)
	spooled.capturePayload(payload)
	clear(payload)
	spooled.RecordAttempt("http", nil).Interrupted()
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			body := []byte(`{"model":"first"}`)
			if i%2 == 0 {
				body = []byte(`{"model":"second","reasoning":{"effort":"medium"}}`)
			}
			wire.RecordAttempt("ws", body).Interrupted()
		})
	}
	wg.Wait()
	o.Close()
	if len(c.starts) != 65 || len(c.ends) != 65 {
		t.Fatalf("lost starts or completions: %d / %d", len(c.starts), len(c.ends))
	}
	for _, a := range c.starts {
		if a.Protocol != "responses" || !(a.Model == "image" && a.Effort == "low" && a.InputBucket == 4 ||
			a.Model == "first" && a.Effort == "unknown" && a.InputBucket == 1 ||
			a.Model == "second" && a.Effort == "medium" && a.InputBucket == 1) {
			t.Fatalf("wire snapshot contaminated by ingress, retry or spool: %+v", a)
		}
	}
}
