package proxy

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

// Model the interval between registry.handle's lookup and the write lock.
// The previous response can have yielded its lease to a steered successor.
func TestQuotaWSReviewLateInterrupt(t *testing.T) {
	down, peer, cleanup := newDownstreamWSPair(t)
	defer cleanup()
	var writes int
	state := &responsesWSInterruptState{streamID: "main", responseID: "resp_parent", send: func([]byte, func() error) error { writes++; return nil }}
	if !state.matches("resp_parent", "main") {
		t.Fatal("expected an active parent")
	}
	state.responseID = "resp_child"
	if err := state.interrupt(down, []byte(`{"type":"response.interrupt","response_id":"resp_parent","mode":"discard_partial_items"}`)); err != nil {
		t.Fatal(err)
	}
	if writes != 0 || state.requested || state.acknowledged || state.sequence != 0 {
		t.Fatal("late interrupt changed the successor")
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	_, ack, err := peer.ReadMessage()
	if err != nil || gjson.GetBytes(ack, "response_id").String() != "resp_parent" || gjson.GetBytes(ack, "stream_id").String() != "main" {
		t.Fatalf("missing acknowledgement for old response: %v", err)
	}
}

func TestQuotaWSReviewSuccessorCreatedUsage(t *testing.T) {
	var capture quotaCapture
	o := capture.observer(t, nil)
	reg := newResponsesWSInterruptRegistry()
	ctx, turn := reg.begin(t.Context(), "main")
	next := &QuotaSend{observer: o, attempt: database.QuotaAttempt{ID: "child", Protocol: "responses", Model: "gpt-6"}}
	turn.steering.pending = next
	turn.steering.lease.Parent = "resp_parent"
	turn.steering.lease.ID = "steer_1"
	turn.steering.lease.Terminal = true
	for _, frame := range []string{
		`{"type":"response.created","response":{"id":"resp_child","previous_response_id":"resp_parent","usage":{"input_tokens":17}}}`,
		`{"type":"response.completed","response":{"id":"resp_child","usage":{"output_tokens":3}}}`,
	} {
		if _, _, err := observeWSSteer(ctx, gjson.Get(frame, "type").String(), []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	reg.finish(turn)
	o.Close()
	if len(capture.ends) != 1 || capture.ends[0].InputTokens != 17 || capture.ends[0].OutputTokens != 3 || capture.ends[0].Result != "completed" {
		t.Fatalf("lost successor usage: %+v", capture.ends)
	}
}

func TestQuotaWSReviewCloseReleasesSilentPeer(t *testing.T) {
	socket, peer, closePair := newDownstreamWSPair(t)
	defer closePair()
	pool := newOpenAIResponsesWSPool()
	a := &auth.Account{DBID: 41, CredentialGeneration: 9, UpstreamType: auth.UpstreamOpenAIResponses}
	probe := &socketLedgerProbe{t: t, mode: "allowed", lock: &pool.mu}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = context.WithValue(WithQuotaController(ctx, probe, "turn"), socketQuotaAccountKey{}, a)
	wire := CaptureQuotaWireLocked(ctx, a)
	spec := openAIResponsesWSSpec{accountID: a.ID(), quotaRef: wire.ref, headers: http.Header{}}
	leased := &openAIResponsesWSConn{spec: spec, conn: socket, created: time.Now()}
	pool.conns = []*openAIResponsesWSConn{leased}
	resp, err := pool.roundTrip(ctx, spec, []byte(`{"type":"response.create","model":"gpt-5.5","input":"hello"}`), wire)
	if err != nil {
		t.Fatal(err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := peer.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	_ = resp.Body.Close()
	for deadline := time.Now().Add(time.Second); ; {
		pool.mu.Lock()
		retired := leased.dead && !leased.busy && len(pool.conns) == 0
		pool.mu.Unlock()
		if retired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("closing the response left a silent peer leased")
		}
		time.Sleep(time.Millisecond)
	}
	if probe.ended != 1 || probe.aborted != 0 || probe.started != 1 {
		t.Fatal("ambiguous inference refunded or not settled")
	}
}

func TestQuotaWSReviewBoundedAcquire(t *testing.T) {
	for _, mode := range []string{"deadline", "downstream_cancel"} {
		t.Run(mode, func(t *testing.T) {
			pool := newOpenAIResponsesWSPool()
			spec := openAIResponsesWSSpec{accountID: 41}
			for range openAIResponsesWSMaxConns {
				pool.conns = append(pool.conns, &openAIResponsesWSConn{spec: spec, busy: true, created: time.Now()})
			}
			probe := &socketLedgerProbe{t: t, lock: &pool.mu}
			owner, cancelOwner := context.WithCancel(t.Context())
			defer cancelOwner()
			ctx := WithQuotaController(owner, probe, "waiting")
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			if mode == "deadline" {
				quotaDemandFrom(ctx).flow.deadline = time.Now().Add(30 * time.Millisecond)
			} else {
				timer := time.AfterFunc(30*time.Millisecond, cancelOwner)
				defer timer.Stop()
			}
			resp, err := pool.roundTrip(ctx, spec, []byte(`{"model":"gpt-5.5"}`))
			if resp != nil || !IsQuotaAdmissionError(err) || ctx.Err() != nil || len(pool.idleWait) != 0 || probe.attempt.ID != "" {
				t.Fatalf("unbounded wait or leaked registration: err=%v parent=%v waiters=%d", err, ctx.Err(), len(pool.idleWait))
			}
		})
	}
}

func TestQuotaWSReviewRetryDeadline(t *testing.T) {
	ctx := WithQuotaController(t.Context(), new(socketLedgerProbe), "retry")
	flow := quotaDemandFrom(ctx).flow
	if !quotaWSCanRetry(ctx) {
		t.Fatal("new turn cannot retry an explicit rejection")
	}
	flow.sealed.Store(true)
	if quotaWSCanRetry(ctx) {
		t.Fatal("sealed flow retried")
	}
	flow.sealed.Store(false)
	flow.deadline = time.Now().Add(-time.Minute)
	if quotaWSCanRetry(ctx) {
		t.Fatal("expired turn retried")
	}
}

func TestQuotaWSReviewModelBeforeMapping(t *testing.T) {
	for _, raw := range []string{
		`{"model":"allowed","model":"other"}`,
		`{"model":"allowed","Model":"other"}`,
		`{"model":"allowed","m\u006fdel":"other"}`,
		`{"model":123}`,
	} {
		if quotaWSModelUnambiguous([]byte(raw)) {
			t.Fatal("ambiguous model reached mapping")
		}
	}
	if !quotaWSModelUnambiguous([]byte(`{"model":"gpt-5.5","metadata":{"model":"other"}}`)) {
		t.Fatal("nested metadata changed model selection")
	}
}
