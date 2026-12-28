package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gorilla/websocket"
)

func collectTestDemand(t *testing.T, f *providerFixture) func() []database.QuotaDemandBucket {
	t.Helper()
	from := time.Now().UTC().Truncate(time.Hour)
	stop := sync.OnceFunc(f.h.store.StartQuotaPlanning(t.Context(), auth.QuotaPlannerOptions{CollectOnly: true}))
	t.Cleanup(stop)
	if !f.h.store.QuotaPlanningEnabled() {
		t.Fatal("collector failed to start")
	}
	return func() []database.QuotaDemandBucket {
		t.Helper()
		stop()
		rows, err := f.h.db.QuotaDemandBuckets(t.Context(), auth.QuotaPlanPool, from, from.Add(2*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
}

// Exercise the actual C1 reserve/begin/consume/settle path. The mock transport
// checks the permit on every inference independently of the collector.
func TestQuotaDemandHTTP(t *testing.T) {
	f := newProviderFixture(t)
	f.h.store.SetSchedulerMode("quota_paced")
	read := collectTestDemand(t, f)
	const body = `{"model":"mini"}`
	writes := 0
	for i := range 100 {
		book := &testPermitBook{}
		if i >= 90 {
			book.fail = "deny"
		}
		c, _ := providerContext(WithQuotaController(t.Context(), book, "outer"), f.key, body)
		c.Request.Header.Set("X-Request-Id", "same-untrusted-id")
		f.h.recordArrival(c, "responses", "mini", "low", len(body))
		ctx := c.Request.Context()
		if i < 10 {
			selectionQuota(ctx).Affinity(true, i < 6)
		}
		if i == 10 {
			selectionQuota(ctx).Affinity(false, false)
		}
		client := &http.Client{Transport: mockProvider(func(r *http.Request) (*http.Response, error) {
			book.write(t, r)
			writes++
			if i < 5 && book.writes == 1 {
				return providerResponse(429, "application/json", "{}"), nil
			}
			return providerResponse(200, "application/json", `{"model":"mini","status":"completed","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":8}}}`), nil
		})}
		for {
			res, err := quotaTestWire(ctx).doHTTP(client, quotaTestPost(ctx), nil, "", []byte(body))
			if i >= 90 {
				if !IsQuotaAdmissionError(err) || res != nil {
					t.Fatalf("denied turn %d: %v", i, err)
				}
				c.Status(http.StatusTooManyRequests)
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			send := quotaSendForReader(res.Body)
			send.ConfirmWrite()
			send.observeJSON(data)
			res.Body.Close()
			if res.StatusCode != http.StatusTooManyRequests {
				break
			}
			if book.writes != 1 {
				t.Fatal("unexpected third send")
			}
		}
		finishHTTPDemand(c)
	}
	rows := read()
	if len(rows) != 1 {
		t.Fatalf("cohort: %+v", rows)
	}
	b := rows[0]
	if writes != 95 || b.Writes != 95 || b.FirstWrites != 90 || b.ExtraWrites != 5 || b.Arrivals != 100 ||
		b.Unsent != 10 || b.Rejected != 10 || b.UnknownWrites != 0 || b.Services != 95 || b.AffinityEligible != 10 || b.AffinityHits != 6 ||
		b.InputTokens != 900 || b.CachedTokens != 720 || b.CacheKnown != 90 || b.CacheMissing != 5 || b.Scope != strconv.FormatInt(f.key.ID, 10) || b.CostClass != "low:1" {
		t.Fatalf("writes=%d bucket=%+v", writes, b)
	}
}

func TestQuotaDemandOutcomes(t *testing.T) {
	f := newProviderFixture(t)
	f.h.store.SetSchedulerMode("quota_paced")
	read := collectTestDemand(t, f)
	for _, mode := range []string{"timeout", "cancelled", "unknown", "partial", "confirmed"} {
		book := &testPermitBook{}
		base, cancel := context.WithCancel(t.Context())
		c, _ := providerContext(WithQuotaController(base, book, "outer"), f.key, "")
		f.h.recordArrival(c, "responses", "mini", "", 10)
		ctx := c.Request.Context()
		selectionQuota(ctx).Bound(9)
		switch mode {
		case "timeout":
			if !writeSchedulerQueueError(c, context.DeadlineExceeded, continuousRetryProtocolResponses) {
				t.Fatal("unhandled deadline")
			}
		case "cancelled":
			cancel()
		default:
			client := &http.Client{Transport: mockProvider(func(r *http.Request) (*http.Response, error) {
				book.write(t, r)
				trace := httptrace.ContextClientTrace(r.Context())
				switch mode {
				case "partial":
					trace.WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrShortWrite})
				case "confirmed":
					trace.WroteRequest(httptrace.WroteRequestInfo{})
				}
				return nil, io.ErrUnexpectedEOF
			})}
			_, err := quotaTestWire(ctx).doHTTP(client, quotaTestPost(ctx), nil, "", []byte(`{"model":"mini"}`))
			if !IsQuotaAdmissionError(err) {
				t.Fatalf("%s: %v", mode, err)
			}
		}
		finishHTTPDemand(c)
		cancel()
	}
	rows := read()
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	b := rows[0]
	if b.Binding != "strict" || b.Subject != "account:9" || b.Arrivals != 5 || b.Unsent != 2 || b.UnknownWrites != 2 || b.FirstWrites != 1 || b.Writes != 1 || b.Timeouts != 1 || b.Cancelled != 1 {
		t.Fatalf("ambiguous write or queue outcome: %+v", b)
	}
}

func TestQuotaDemandStreamTerminal(t *testing.T) {
	f := newProviderFixture(t)
	read := collectTestDemand(t, f)
	for _, mode := range []string{"deadline", "cancel", "failed", "retried", "successor"} {
		parent, cancel := context.WithCancelCause(t.Context())
		c, _ := providerContext(parent, f.key, "")
		f.h.recordArrival(c, "responses", "mini", "", 10)
		ctx := c.Request.Context()
		c.Writer.WriteHeaderNow() // heartbeat already committed HTTP 200
		send := quotaTestWire(ctx).RecordAttempt("http", []byte(`{"model":"mini"}`))
		send.ConfirmWrite()
		send.Interrupted()
		switch mode {
		case "deadline":
			cancel(errContinuousRetryDeadlineExceeded)
		case "cancel":
			cancel(nil)
		case "successor":
			finishDemand(ctx, http.StatusOK, nil)
			cancel(nil)
		default:
			f.h.logUsageForRequest(c, &database.UsageLogInput{Stream: true, StatusCode: 502, IsRetryAttempt: mode == "retried"})
			if mode == "retried" {
				quotaTestWire(ctx).RecordAttempt("http", []byte(`{"model":"mini"}`)).observeJSON([]byte(`{"status":"completed"}`))
			}
		}
		finishHTTPDemand(c)
		cancel(nil)
	}
	rows := read()
	if len(rows) != 1 || rows[0].Arrivals != 5 || rows[0].Writes != 6 || rows[0].FirstWrites != 5 ||
		rows[0].Timeouts != 1 || rows[0].Cancelled != 1 || rows[0].Rejected != 1 {
		t.Fatalf("committed stream terminal: %+v", rows)
	}
}

func TestQuotaDemandProviderRoute(t *testing.T) {
	f := newProviderFixture(t)
	resource, route := f.add(t, providerCases[0])
	quotaFixtureBudget(t, f, resource, "")
	f.h.providerLab.transport = mockProvider(func(r *http.Request) (*http.Response, error) {
		if QuotaWriteID(r.Context()) == "" {
			t.Fatal("missing admission")
		}
		return providerResponse(200, "application/json", providerJSON), nil
	})
	read := collectTestDemand(t, f)
	if w := f.call(t.Context(), f.key, route.Alias, `"input":"test"`); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := f.call(t.Context(), f.other, route.Alias, `"input":"test"`); w.Code == 200 {
		t.Fatal("unauthorized request")
	}
	// Keep the route authorized, with exactly the same capabilities, while
	// exhausting its available capacity. A preview does not count as demand.
	lab := f.h.providerLab
	f.h.providerLab = nil
	if w := f.call(t.Context(), f.key, route.Alias, `"input":"test"`); w.Code != 409 {
		t.Fatal("preview", w.Code)
	}
	f.h.providerLab = lab
	generation := f.h.store.FindByID(resource.AccountID).GetCredentialGeneration()
	lab.hold(auth.ProviderCandidate{Resource: resource, Generation: generation}, "mini", providerFailure{rejected: true})
	if w := f.call(t.Context(), f.key, route.Alias, `"input":"test"`); w.Code != 503 {
		t.Fatal("capacity", w.Code)
	}
	rows := read()
	if len(rows) != 1 || rows[0].Model != route.Alias || rows[0].Binding != "manual" || rows[0].Scope != "provider:"+strconv.FormatInt(f.key.ID, 10) ||
		rows[0].Arrivals != 2 || rows[0].Writes != 1 || rows[0].Rejected != 1 || rows[0].Unsent != 1 || rows[0].Subject != "account:"+strconv.FormatInt(resource.AccountID, 10) {
		t.Fatalf("manual/unauthorized: %+v", rows)
	}
	if r := personalDemandRoute("private-registration"); strings.Contains(r.scope, "private") || r.binding != "personal" {
		t.Fatal("personal identity exposed")
	}
}

func TestQuotaDemandSocketTurns(t *testing.T) {
	f := newProviderFixture(t)
	f.h.store.SetSchedulerMode("quota_paced")
	read := collectTestDemand(t, f)
	socket, peer, closePair := newDownstreamWSPair(t)
	defer closePair()
	pool := newOpenAIResponsesWSPool()
	a := &auth.Account{DBID: 41, CredentialGeneration: 9, UpstreamType: auth.UpstreamOpenAIResponses}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, socketQuotaAccountKey{}, a)
	spec := openAIResponsesWSSpec{accountID: a.ID(), quotaRef: auth.QuotaAccountRef(a)}
	leased := &openAIResponsesWSConn{spec: spec, conn: socket, created: time.Now()}
	pool.conns = []*openAIResponsesWSConn{leased}
	seen := make(map[string]bool)
	for _, mode := range []string{"allowed", "allowed", "denied", "unknown"} {
		book := &socketLedgerProbe{t: t, mode: mode, lock: &pool.mu}
		if mode == "unknown" {
			book.onBegin = func() { _ = socket.Close() }
		}
		c, _ := providerContext(WithQuotaController(ctx, book, "not-a-turn"), f.key, "")
		body := []byte(`{"type":"response.create","model":"gpt-5.5","input":"hi"}`)
		f.h.recordArrival(c, "responses", "gpt-5.5", "", len(body), demandRoute{protocol: "responses_ws"})
		turn := c.Request.Context()
		a.Mu().RLock()
		wire := CaptureQuotaWireLocked(turn, a)
		a.Mu().RUnlock()
		res, err := pool.roundTrip(turn, spec, body, wire)
		if mode == "allowed" {
			if err != nil {
				t.Fatal(err)
			}
			_ = peer.SetReadDeadline(time.Now().Add(time.Second))
			_, raw, err := peer.ReadMessage()
			if err != nil || string(raw) != string(body) {
				t.Fatal("socket write", err)
			}
			if err := peer.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`)); err != nil {
				t.Fatal(err)
			}
			if _, err = io.Copy(io.Discard, res.Body); err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
		} else if !IsQuotaAdmissionError(err) {
			t.Fatal(mode, err)
		}
		if id := book.attempt.LogicalID; id == "" || seen[id] {
			t.Fatal("sibling turn shared demand")
		} else {
			seen[id] = true
		}
		finishDemand(turn, 0, err)
	}
	rows := read()
	if len(rows) != 1 || rows[0].Protocol != "responses_ws" || rows[0].Arrivals != 4 || rows[0].Writes != 2 || rows[0].Unsent != 1 || rows[0].UnknownWrites != 1 || rows[0].Rejected != 1 {
		t.Fatal(rows)
	}
}

func TestQuotaDemandCacheEvidence(t *testing.T) {
	q := &QuotaSend{attempt: database.QuotaAttempt{Model: "mini", Protocol: "responses"}}
	for _, tc := range []struct{ flag, want string }{{"trusted", "known"}, {"incomplete", "missing"}, {"missingModel", "missing"}, {"wrongModel", "conflict"}, {"alias", "conflict"}, {"estimated", "estimated"}, {"subset", "conflict"}, {"wrongProtocol", "conflict"}, {"badTotal", "conflict"}, {"contradiction", "conflict"}} {
		u := database.QuotaUsage{Schema: 1, Protocol: "responses", ModelReported: true,
			Input:  database.QuotaCount{State: "known", Value: 10, Source: "input_tokens"},
			Cached: database.QuotaCount{State: "known", Value: 8, Source: "input_tokens_details.cached_tokens"},
			Output: database.QuotaCount{State: "missing"}, Reasoning: database.QuotaCount{State: "missing"}, Total: database.QuotaCount{State: "missing"}}
		c := database.QuotaCompletion{Result: "completed", Model: "mini", Usage: &u, InputTokens: 10, CachedTokens: 8}
		switch tc.flag {
		case "incomplete":
			c.Result = "interrupted"
		case "wrongModel":
			c.Model = "other"
		case "missingModel":
			u.ModelReported = false
		case "alias":
			u.Cached.Source = "cached_tokens"
		case "estimated":
			u.Input.Estimated = true
		case "subset":
			u.Cached.Value = 11
			c.CachedTokens = 11
		case "wrongProtocol":
			u.Input.Source = "prompt_tokens"
		case "badTotal":
			u.Total = database.QuotaCount{State: "invalid", Source: "total_tokens"}
		case "contradiction":
			u.Total = database.QuotaCount{State: "known", Source: "total_tokens", Value: 5}
		}
		if actual := q.planCacheEvidence(c); actual != tc.want {
			t.Fatalf("%s got %s", tc.flag, actual)
		}
	}
}

// The connection and trace survive both calls. Admission creates a fresh
// server turn for each valid frame, even without a shadow observer.
func TestQuotaDemandWSIngress(t *testing.T) {
	f := newProviderFixture(t)
	f.h.store.AddAccount(&auth.Account{DBID: 1, AccessToken: "synthetic", AccountID: "synthetic", PlanType: "plus", CredentialGeneration: 1})
	read := collectTestDemand(t, f)
	previous := WebsocketExecuteFunc
	defer func() { WebsocketExecuteFunc = previous }()
	ids := make(map[string]bool)
	WebsocketExecuteFunc = func(ctx context.Context, a *auth.Account, body []byte, _, _, _ string, _ *DeviceProfileConfig, _ http.Header, _ string) (*http.Response, error) {
		a.Mu().RLock()
		wire := CaptureQuotaWireLocked(ctx, a)
		a.Mu().RUnlock()
		if wire == nil {
			t.Error("no demand at WS boundary")
			return nil, io.ErrClosedPipe
		}
		send := wire.RecordSocketAttempt(wire.ref, body)
		if send == nil || send.attempt.LogicalID == "" || ids[send.attempt.LogicalID] {
			t.Error("missing turn or repeated logical ID")
			return nil, io.ErrClosedPipe
		}
		ids[send.attempt.LogicalID] = true
		send.ConfirmWrite()
		send.ObserveEvent([]byte(`{"type":"response.completed","response":{"status":"completed","output":[]}}`))
		return nativeWSResponse("resp_demand_" + strconv.Itoa(len(ids))), nil
	}
	down, peer, closePair := newDownstreamWSPair(t)
	defer closePair()
	c := newResponsesWSPreemptTestContext(f.key.ID, f.key)
	c.Request.Header.Set("X-Request-Id", "shared")
	c.Request.Header.Set("Session-Id", "shared")
	for i := range 3 {
		raw := []byte(`{"type":"response.create","model":"gpt-5.5","input":"synthetic"}`)
		if i == 2 {
			raw = []byte(`{"type":"response.create","input":"invalid"}`)
		}
		err := f.h.forwardResponsesWebSocketTurn(c, down, raw, "", nil)
		if (err != nil) != (i == 2) {
			t.Fatalf("turn %d error %v", i, err)
		}
		_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
		readResponsesWSTerminalEvent(t, peer)
	}
	rows := read()
	if len(ids) != 2 || len(rows) != 1 || rows[0].Protocol != "responses_ws" || rows[0].Arrivals != 2 || rows[0].FirstWrites != 2 || rows[0].Writes != 2 {
		t.Fatalf("unexpected WS demand %+v", rows)
	}
}

func TestQuotaDemandOptInAndDimensions(t *testing.T) {
	f := newProviderFixture(t)
	c, _ := providerContext(t.Context(), f.key, "")
	f.h.recordArrival(c, "responses", "mini", "", 50)
	if d := quotaDemandFrom(c.Request.Context()); d != nil && d.capture != nil {
		t.Fatal("default enabled")
	}
	finishHTTPDemand(c)
	read := collectTestDemand(t, f)
	q := providerRequest{keyID: f.key.ID, alias: "provider/auto/sample", needs: auth.ProviderNeeds{Stream: true, Vision: true, Reasoning: true}}
	c, _ = providerContext(t.Context(), f.key, "")
	f.h.recordArrival(c, "chat", q.alias, "high", 1025, providerDemandRoute(q, providerPlan{}))
	finishHTTPDemand(c)
	c, _ = providerContext(t.Context(), f.key, "")
	c.Set(contextPinnedAccountID, int64(41))
	f.h.recordArrival(c, "messages", "sk-no-label", "private", 4097)
	finishHTTPDemand(c)
	rows := read()
	if len(rows) != 2 {
		t.Fatalf("default or grouping: %+v", rows)
	}
	for _, b := range rows {
		switch b.Protocol {
		case "chat":
			if b.Binding != "free" || b.CostClass != "high:4:25" || b.Subject != "" {
				t.Fatal(b)
			}
		case "messages":
			if b.Model != "unknown" || b.CostClass != "unknown:16" || b.Subject != "account:41" || b.Binding != "pinned" {
				t.Fatal(b)
			}
		default:
			t.Fatal(b)
		}
	}
}

func TestQuotaDemandSteer(t *testing.T) {
	f := newProviderFixture(t)
	a := &auth.Account{DBID: 41, CredentialGeneration: 9, AccessToken: "synthetic", AccountID: "owner", PlanType: "pro"}
	f.h.store.AddAccount(a)
	read := collectTestDemand(t, f)
	down, _, clean := newDownstreamWSPair(t)
	defer clean()
	up, peer, closePair := newDownstreamWSPair(t)
	defer closePair()
	reg := newResponsesWSInterruptRegistry()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	ctx, turn := reg.begin(ctx, "stream")
	ledger := &socketLedgerProbe{t: t, mode: "allowed", lock: &turn.mu}
	ctx = WithQuotaController(ctx, ledger, "parent")
	turn.responseID = "resp_parent"
	turn.steering.createdID = turn.responseID
	turn.steering.target = &responsesWSSteerTarget{account: a, generation: 9, publicModel: "gpt-6.3-astra", upstreamModel: "gpt-6.3-astra", cancel: cancel}
	control := new(openAIResponsesWSInterrupt)
	a.Mu().RLock()
	wire := CaptureQuotaWireLocked(ctx, a)
	a.Mu().RUnlock()
	unregister := RegisterResponsesWSInterruptWriter(wire.WithHandshake(ctx), func(payload []byte, gate func() error) error { return control.send(ctx, up, payload, gate) })
	defer unregister()
	c := newResponsesWSPreemptTestContext(0, nil)
	c.Request = c.Request.WithContext(ctx)
	body := []byte(`{"type":"response.steer","previous_response_id":"resp_parent","input":"update"}`)
	if err := f.h.handleWSSteer(c, down, reg, responsesWSInboundMessage{payload: body, turn: 1}); err != nil {
		t.Fatal(err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, raw, err := peer.ReadMessage(); err != nil || string(raw) != string(body) {
		t.Fatal("rejected steer write", err)
	}
	failure, err := control.accept([]byte(`{"type":"response.steer.failed","steer":{"previous_response_id":"resp_parent"},"error":{"code":"invalid_input"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := observeWSSteer(ctx, "response.steer.failed", failure); err != nil {
		t.Fatal(err)
	}
	if ledger.ended != 1 || ledger.attempt.LogicalID == "parent" {
		t.Fatal("rejected steering attempt did not settle independently")
	}
	ledger = &socketLedgerProbe{t: t, mode: "allowed", lock: &turn.mu}
	c.Request = c.Request.WithContext(WithQuotaController(ctx, ledger, "parent"))
	if err := f.h.handleWSSteer(c, down, reg, responsesWSInboundMessage{payload: body, turn: 2}); err != nil {
		t.Fatal(err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	_, raw, err := peer.ReadMessage()
	if err != nil || string(raw) != string(body) {
		t.Fatal("steer", err)
	}
	cancel()
	reg.finish(turn)
	rows := read()
	if len(rows) != 1 || rows[0].Protocol != "responses_ws_steer" || rows[0].Binding != "strict" || rows[0].Subject != "account:41" || rows[0].Arrivals != 2 || rows[0].Writes != 2 || rows[0].Services != 2 || rows[0].Cancelled != 1 || rows[0].Rejected != 1 || ledger.attempt.LogicalID == "parent" {
		t.Fatal(rows)
	}
}
