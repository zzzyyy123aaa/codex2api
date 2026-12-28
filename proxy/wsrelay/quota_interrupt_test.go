package wsrelay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/config"
	"github.com/codex2api/database"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

// Exercise the real pooled read pump and the downstream control handler.
// An interrupted parent can finish before its ACK or before a steered successor.
func TestQuotaPooledControlParentTerminal(t *testing.T) {
	for _, mode := range []string{"steer", "interrupt"} {
		t.Run(mode, func(t *testing.T) {
			const model = "gpt-6.3-astra"
			const parent = `{"type":"response.incomplete","response":{"id":"resp_parent","status":"incomplete","output":[],"usage":{"input_tokens":11,"output_tokens":1,"total_tokens":12}}}`
			control := `{"type":"response.interrupt","response_id":"resp_parent","mode":"discard_partial_items"}`
			frames := []string{parent, `{"type":"response.interrupt.accepted","response_id":"resp_parent","sequence_number":2}`}
			if mode == "steer" {
				control = `{"type":"response.steer","previous_response_id":"resp_parent","input":"update"}`
				frames = []string{
					`{"type":"response.steer.accepted","steer":{"id":"steer_1","previous_response_id":"resp_parent"}}`,
					parent,
					`{"type":"response.created","response":{"id":"resp_child","previous_response_id":"resp_parent","status":"in_progress"}}`,
					`{"type":"response.completed","response":{"id":"resp_child","status":"completed","output":[],"usage":{"input_tokens":22,"output_tokens":2,"total_tokens":24}}}`,
				}
			}
			ready := make(chan struct{})
			manager, wc := newReadPumpTestConnection(t, func(conn *websocket.Conn) {
				select {
				case <-ready:
				case <-t.Context().Done():
					return
				}
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_parent","status":"in_progress"}}`)); err != nil {
					t.Error(err)
					return
				}
				_, payload, err := conn.ReadMessage()
				if err != nil || gjson.GetBytes(payload, "type").String() != "response."+mode {
					t.Errorf("expected control frame: %v", err)
					return
				}
				for _, frame := range frames {
					if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
						t.Error(err)
						return
					}
				}
				_, _, _ = conn.ReadMessage()
			})
			const lease = "quota-control"
			commitReadPumpTestLease(t, wc, lease)
			old := proxy.WebsocketExecuteFunc
			t.Cleanup(func() { proxy.WebsocketExecuteFunc = old })
			proxy.WebsocketExecuteFunc = func(ctx context.Context, a *auth.Account, body []byte, _, _, _ string, _ *proxy.DeviceProfileConfig, _ http.Header, _ string) (*http.Response, error) {
				a.Mu().RLock()
				wire := proxy.CaptureQuotaWireLocked(ctx, a)
				ref := auth.QuotaAccountRefLocked(a)
				a.Mu().RUnlock()
				resp := &WsResponse{conn: wc, manager: manager, pendingReq: &PendingRequest{RequestID: lease}, model: model, quota: wire.RecordSocketAttempt(ref, body)}
				close(ready)
				return websocketResponseToHTTP(ctx, resp, http.StatusOK, nil), nil
			}

			store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 2})
			defer store.Stop()
			var starts []database.QuotaAttempt
			var ends []database.QuotaCompletion
			o := auth.NewQuotaObserver(nil, auth.QuotaOptions{
				OnStart:  func(a database.QuotaAttempt) { starts = append(starts, a) },
				OnFinish: func(c database.QuotaCompletion) { ends = append(ends, c) },
			})
			store.SetQuotaObserver(o)
			store.AddAccount(&auth.Account{DBID: 1, AccessToken: "synthetic", PlanType: "pro", Models: []string{model}})
			h := proxy.NewHandler(store, nil, &config.Config{UseWebsocket: true}, nil)
			r := gin.New()
			done := make(chan struct{})
			r.GET("/v1/responses", func(c *gin.Context) { defer close(done); h.ResponsesWebSocket(c) })
			server := httptest.NewServer(r)
			defer server.Close()
			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			_ = client.SetReadDeadline(time.Now().Add(6 * time.Second))
			read := func() string {
				t.Helper()
				_, frame, err := client.ReadMessage()
				if err != nil || gjson.GetBytes(frame, "type").String() == "error" {
					t.Fatalf("downstream control response failed: %v %s", err, frame)
				}
				return gjson.GetBytes(frame, "type").String()
			}
			if err := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra","store":false,"input":"hi"}`)); err != nil || read() != "response.created" {
				t.Fatalf("could not start parent: %v", err)
			}
			if err := client.WriteMessage(websocket.TextMessage, []byte(control)); err != nil {
				t.Fatal(err)
			}
			for range frames {
				read()
			}
			_ = client.Close()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("WS handler did not exit")
			}
			o.Close()
			want := 1
			if mode == "steer" {
				want = 2
			}
			if len(starts) != want || len(ends) != want || starts[0].ID != ends[0].ID || ends[0].Result != "incomplete" || ends[0].InputTokens != 11 ||
				want == 2 && (starts[1].ID != ends[1].ID || ends[1].Result != "completed" || ends[1].InputTokens != 22) {
				t.Fatalf("incorrect parent/successor charges: %d starts, %+v", len(starts), ends)
			}
			for i, c := range ends {
				u := c.Usage
				if u == nil || !u.Valid() || u.Protocol != "responses" || u.Input.State != "known" || u.Input.Value != c.InputTokens ||
					u.Total.State != "known" || u.Total.Value != int64((i+1)*12) || u.Cached.State != "missing" {
					t.Fatalf("lost native usage on turn %d: %+v", i, u)
				}
			}
		})
	}
}

func TestQuotaPooledHandshakeIsNotATurnSample(t *testing.T) {
	store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 1})
	defer store.Stop()
	account := &auth.Account{DBID: 11, AccountID: "mock", PlanType: "plus"}
	var samples []auth.QuotaSample
	o := auth.NewQuotaObserver(nil, auth.QuotaOptions{OnSample: func(s auth.QuotaSample) {
		samples = append(samples, s)
	}})
	store.SetQuotaObserver(o)
	headers := http.Header{}
	headers.Set("X-Codex-Primary-Used-Percent", "12")
	headers.Set("X-Codex-Primary-Window-Minutes", "300")
	headers.Set("X-Codex-Primary-Reset-After-Seconds", "600")
	for range 2 {
		// A pooled socket reuses the handshake on every simulated response.
		resp := websocketResponseToHTTP(t.Context(), &WsResponse{upstreamUserAgent: "mock"}, http.StatusOK, headers)
		state := proxy.SyncCodexUsageState(store, account, resp)
		_ = resp.Body.Close()
		if !state.HasUsage5h || state.UsagePct5h != 12 {
			t.Fatal("legacy handshake handling changed")
		}
	}
	// Genuine per-turn frames and real HTTP responses remain observable.
	frame := gjson.Parse(`{"rate_limits":{"primary":{"used_percent":17,"window_minutes":300,"reset_after_seconds":599}}}`)
	proxy.ApplyCodexUsageEventFrame(store, account, "codex.rate_limits", frame, time.Now())
	fresh := headers.Clone()
	fresh.Set("Content-Type", "text/event-stream")
	fresh.Set("X-Codex-Primary-Used-Percent", "19")
	proxy.SyncCodexUsageState(store, account, &http.Response{
		Request: httptest.NewRequest(http.MethodGet, "/mock", nil), StatusCode: http.StatusOK, Header: fresh,
	})
	o.Close()
	if len(samples) != 2 || samples[0].Source != "codex.rate_limits" || samples[0].UsedPP != 17 ||
		samples[1].Source != "http" || samples[1].UsedPP != 19 {
		t.Fatalf("expected only the fresh frame and HTTP response, got %d samples", len(samples))
	}
}
