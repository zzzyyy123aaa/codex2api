package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

// Read only after Close has joined the single consumer.
type quotaCapture struct {
	arrivals []database.QuotaDemand
	starts   []database.QuotaAttempt
	ends     []database.QuotaCompletion
}

func (c *quotaCapture) observer(t *testing.T, now func() time.Time) *auth.QuotaObserver {
	t.Helper()
	o := auth.NewQuotaObserver(nil, auth.QuotaOptions{
		QueueSize: 40000, Now: now,
		OnDemand: func(d database.QuotaDemand) { c.arrivals = append(c.arrivals, d) },
		OnStart:  func(a database.QuotaAttempt) { c.starts = append(c.starts, a) },
		OnFinish: func(e database.QuotaCompletion) { c.ends = append(c.ends, e) },
	})
	t.Cleanup(o.Close)
	return o
}

func TestQuotaAttemptBoundaries(t *testing.T) {
	var events quotaCapture
	now := time.Unix(1700000000, 0)
	o := events.observer(t, func() time.Time { return now })
	body := []byte(`{"model":"actual-model","reasoning":{"effort":"high"},"input":"private-contents"}`)
	a := &auth.Account{DBID: 1, AccountID: "private-id", AccessToken: "private-token", CredentialGeneration: 2, PlanType: "plus"}
	ctx := withQuotaArrival(t.Context(), o, "test", "responses", "alias", "medium", 4097)
	wire := CaptureQuotaWireLocked(ctx, a)
	old := QuotaHandshakeRef(wire.WithHandshake(ctx))
	now = now.Add(40 * time.Second) // local scheduling
	send := wire.RecordAttempt("http", body)
	a.CredentialGeneration++
	a.AccountID = "replacement"
	resp := &http.Response{Request: httptest.NewRequest("POST", "/", nil), StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: " + `{"type":"response.completed","response":{"model":"effective","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":20},"output_tokens":40,"output_tokens_details":{"reasoning_tokens":30}}}}` + "\n\n"))}
	send.response(resp, nil)
	wantRef := old
	wantRef.SentAt = now
	if ref, ok := quotaSentRef(resp); !ok || ref != wantRef || ref.CredentialGeneration != 2 || ref.Identity == "" {
		t.Fatal("late usage was retargeted")
	}
	now = now.Add(3 * time.Second)
	if err := ReadSSEStream(resp.Body, func([]byte) bool { return true }); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	send.Interrupted()
	next := CaptureQuotaWireLocked(ctx, a)
	socket := next.RecordSocketAttempt(old, body)
	socket.ObserveEvent([]byte(`{"type":"response.failed"}`))
	dial := next.RecordAttempt("http", body)
	dial.TransportFailure(&net.OpError{Op: "dial", Err: errors.New("private-diagnostic")})
	next.RecordAttempt("ws", body).TransportFailure(io.ErrUnexpectedEOF)
	next.RecordAttempt("http", body).observeJSON([]byte(`{"usage":{"prompt_tokens":43,"prompt_tokens_details":{"cached_tokens":5},"completion_tokens":9,"completion_tokens_details":{"reasoning_tokens":8}}}`))
	next.RecordAttempt("http", body).Interrupted()
	o.Close()
	if len(events.arrivals) != 1 || len(events.starts) != 6 || len(events.ends) != 6 {
		t.Fatalf("arrival/start/end = %d/%d/%d", len(events.arrivals), len(events.starts), len(events.ends))
	}
	for i, attempt := range events.starts {
		if attempt.ID == "" || attempt.ID != events.ends[i].ID || attempt.Ordinal != i+1 || attempt.LogicalID != "test" || attempt.Model != "actual-model" || attempt.Effort != "high" || attempt.Task != "responses" || attempt.InputBucket != 1 || attempt.Plan != "plus" {
			t.Fatalf("attempt %d: %+v", i, attempt)
		}
	}
	if events.starts[1].Ref != old || events.starts[2].Ref.CredentialGeneration != 3 || events.starts[2].Ref.Identity == old.Identity {
		t.Fatal("socket source not frozen or retry did not switch source")
	}
	if e := events.ends[0]; e.Outcome != "possible" || e.Result != "completed" || e.Model != "effective" || e.InputTokens != 100 || e.CachedTokens != 20 || e.OutputTokens != 40 || e.ReasoningTokens != 30 || e.FinishedAt.Sub(events.starts[0].StartedAt) != 3*time.Second {
		t.Fatalf("bad usage/duration: %+v", e)
	}
	if events.ends[1].Result != "failed" || events.ends[2].Outcome != "unsent" || events.ends[3].Outcome != "possible" || events.ends[5].Result != "interrupted" {
		t.Fatal("ambiguous vs unsent classification")
	}
	if e := events.ends[4]; e.InputTokens != 43 || e.CachedTokens != 5 || e.OutputTokens != 9 || e.ReasoningTokens != 8 {
		t.Fatalf("chat usage: %+v", e)
	}
	data, _ := json.Marshal([]any{events.arrivals, events.starts, events.ends})
	if strings.Contains(string(data), "private-") || strings.Contains(string(data), "replacement") {
		t.Fatal("content, raw identity or secret retained")
	}
}

func TestQuotaConcurrentAttempts(t *testing.T) {
	var events quotaCapture
	o := events.observer(t, nil)
	w := CaptureQuotaWireLocked(withQuotaArrival(t.Context(), o, "", "chat", "m", "low", 1), &auth.Account{DBID: 1})
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			q := w.RecordAttempt("ws", nil)
			wg.Go(q.Interrupted)
			q.ObserveEvent([]byte(`{"type":"response.completed"}`))
		})
	}
	wg.Wait()
	o.Close()
	if len(events.starts) != 100 || len(events.ends) != 100 || len(events.arrivals) != 1 {
		t.Fatal("concurrent terminal or ordinal mismatch")
	}
	ordinals, ids := map[int]bool{}, map[string]bool{}
	for _, a := range events.starts {
		if ordinals[a.Ordinal] || ids[a.ID] || a.LogicalID != events.arrivals[0].LogicalID {
			t.Fatal("duplicate or unrelated attempt")
		}
		ordinals[a.Ordinal], ids[a.ID] = true, true
	}
	for _, e := range events.ends {
		if !ids[e.ID] {
			t.Fatal("unmatched terminal")
		}
		delete(ids, e.ID)
	}
}

func TestQuotaProviderAndPersonalIsolation(t *testing.T) {
	f := newProviderFixture(t)
	var events quotaCapture
	o := events.observer(t, nil)
	f.h.store.SetQuotaObserver(o)
	for _, s := range providerCases {
		p, r := f.add(t, s)
		f.h.providerLab.transport = mockProvider(func(*http.Request) (*http.Response, error) {
			if s.protocol == "chat" {
				return providerResponse(200, "application/json", `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2}}`), nil
			}
			return providerResponse(200, "application/json", providerJSON), nil
		})
		if w := f.call(t.Context(), f.key, r.Alias, `"input":"private"`); w.Code != 200 {
			t.Fatalf("%s status %d", p.Platform, w.Code)
		}
	}
	s := personalTestSession("a", 17)
	p := personalHarness(&s, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			return personalDirectory("a"), nil
		}
		return personalReply(200, "text/event-stream", personalCompleted), nil
	})
	p.observer = o
	if err := personalStream(p, personalList(t, p), personalExample); err != nil {
		t.Fatal(err)
	}
	o.Close()
	n := len(providerCases)
	if len(events.arrivals) != n+1 || len(events.starts) != n+1 || len(events.ends) != n+1 {
		t.Fatalf("discovery recorded or inference missed: %d/%d/%d", len(events.arrivals), len(events.starts), len(events.ends))
	}
	for i, s := range providerCases {
		a := events.starts[i]
		source := "provider"
		if s.platform == "codex" {
			source = "legacy"
		}
		protocol := "responses"
		if s.protocol == "chat" {
			protocol = "chat"
		}
		if a.Model != "mini" || a.Transport != "provider_sim" || a.Ref.Source != source || a.Ref.Platform != s.platform || a.RouteVersion <= 0 || a.ResourceVersion <= 0 || a.Protocol != protocol || events.ends[i].Result != "completed" {
			t.Fatalf("provider lost routing: %+v %+v", a, events.ends[i])
		}
	}
	last := events.starts[n]
	if last.Ref.Source != "personal" || last.Ref.AccountID != 0 || last.Ref.RegistrationID != "a" || last.Ref.CredentialGeneration != 1 || last.RouteVersion != 17 || last.Transport != "personal_sim" || last.Protocol != "responses" || events.ends[n].Result != "completed" {
		t.Fatalf("registration source lost: %+v", last)
	}
}

func TestQuotaObserverDisabled(t *testing.T) {
	ctx := context.Background()
	if ctx != withQuotaArrival(ctx, nil, "", "", "", "", 0) || CaptureQuotaWireLocked(ctx, nil) != nil {
		t.Fatal("disabled recording installed state")
	}
	if quotaLabel("sk-private") != "" || quotaLabel("Bearer private") != "" || quotaLabel("eyJheader.payload") != "" || quotaEffort("private") != "unknown" {
		t.Fatal("untrusted labels accepted")
	}
}

func TestQuotaHTTPObservationAndDurability(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/compact") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_compact","object":"response.compaction","output":[],"usage":{"input_tokens":17,"output_tokens":4}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, modelQuotaSSE)
	}))
	defer upstream.Close()
	h, _, router := newModelQuotaTestHandler(t, 3, upstream.URL, false)
	var shadow quotaCapture
	o := auth.NewQuotaObserver(h.db, auth.QuotaOptions{
		QueueSize: 256,
		OnDemand:  func(d database.QuotaDemand) { shadow.arrivals = append(shadow.arrivals, d) },
		OnStart:   func(a database.QuotaAttempt) { shadow.starts = append(shadow.starts, a) },
	})
	defer o.Close()
	h.store.SetQuotaObserver(o)
	for _, tc := range []struct {
		path, body string
		expected   int
	}{
		{"/v1/responses", `{"model":"team-model","input":"private","stream":true}`, 200},
		{"/v1/chat/completions", `{"model":"team-model","messages":[{"role":"user","content":"private"}]}`, 200},
		{"/v1/responses/compact", `{"model":"team-model","input":[{"role":"user","content":"private"}]}`, 200},
		{"/v1/responses", `{"model":"team-model","input":"private","stream":true}`, 429},
	} {
		if got := performModelQuotaRequest(router, tc.path, tc.body); got.Code != tc.expected {
			t.Fatalf("%s status %d", tc.path, got.Code)
		}
	}
	o.Close()
	if len(shadow.arrivals) != 4 || len(shadow.starts) != 3 || o.Stats().Failed != 0 || o.Stats().Dropped != 0 {
		t.Fatalf("demand/sends %d/%d %+v", len(shadow.arrivals), len(shadow.starts), o.Stats())
	}
	for i, sent := range shadow.starts {
		a, c, err := h.db.QuotaAttemptByID(t.Context(), sent.ID)
		if err != nil || a.LogicalID != shadow.arrivals[i].LogicalID || a.Model != "gpt-6-astra" || a.Task != [...]string{"responses", "chat", "compact"}[i] || a.Subject != "" || c.Outcome != "possible" || c.Result != "completed" || c.InputTokens != [...]int64{1, 1, 17}[i] {
			t.Fatalf("unmapped relay observation %d %+v %+v %v", i, a, c, err)
		}
	}
}
