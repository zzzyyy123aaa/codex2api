package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/config"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// This ledger has no observer. A denied frame must not need an asynchronous
// event to stop it; the leased upstream peer is the independent write witness.
type socketLedgerProbe struct {
	t                       *testing.T
	lock                    *sync.Mutex
	mode                    string
	onBegin                 func()
	attempt                 database.QuotaAttempt
	started, aborted, ended int
}

func (r *socketLedgerProbe) checkLock() {
	if !r.lock.TryLock() {
		r.t.Error("ledger operation inside pool/turn lock")
		return
	}
	r.lock.Unlock()
}

func (r *socketLedgerProbe) Reserve(_ context.Context, a database.QuotaAttempt) (database.QuotaPermit, error) {
	r.checkLock()
	if r.attempt.ID != "" {
		r.t.Error("unexpected transparent replay")
	}
	r.attempt = a
	if r.mode == "denied" {
		return database.QuotaPermit{}, database.ErrBudgetDenied
	}
	return database.QuotaPermit{AttemptID: a.ID, Lease: "synthetic/" + a.ID, ExpiresAt: time.Now().Add(time.Minute)}, nil
}
func (r *socketLedgerProbe) Begin(_ context.Context, p database.QuotaPermit) error {
	r.checkLock()
	if r.mode == "revoked" {
		return database.ErrBudgetDenied
	}
	if p.AttemptID == "" || p.AttemptID != r.attempt.ID {
		r.t.Error("invalid write ID")
	}
	r.started++
	if r.onBegin != nil {
		r.onBegin()
	}
	return nil
}
func (r *socketLedgerProbe) Abort(_ context.Context, p database.QuotaPermit) error {
	r.checkLock()
	if p.AttemptID != r.attempt.ID {
		r.t.Error("wrong abort")
	}
	r.aborted++
	return nil
}
func (r *socketLedgerProbe) Renew(context.Context, database.QuotaPermit) error { return nil }
func (r *socketLedgerProbe) Settle(_ context.Context, p database.QuotaPermit, c database.QuotaCompletion) error {
	r.checkLock()
	if c.ID != r.attempt.ID || p.AttemptID != c.ID || c.Outcome == "unsent" {
		r.t.Error("wrong settlement/refund")
	}
	r.ended++
	return nil
}

func (r *socketLedgerProbe) verifyWitness(w *SocketWriteWitness) {
	r.t.Helper()
	want := uint64(0)
	if r.mode == "allowed" || r.mode == "unknown" {
		want = 1
	}
	id := w.ID.Load()
	if w.Count.Load() != want || (want == 1 && (r.started != 1 || id == nil || *id == "" || *id != r.attempt.ID)) {
		r.t.Fatalf("unmatched writes %d, expected %d, begin=%d", w.Count.Load(), want, r.started)
	}
}

func TestQuotaWSOpenAIPooledTurn(t *testing.T) {
	for _, mode := range []string{"allowed", "denied", "revoked", "cancelled", "detached", "stale", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			socket, peer, closePair := newDownstreamWSPair(t)
			defer closePair()
			pool := newOpenAIResponsesWSPool()
			a := &auth.Account{DBID: 41, CredentialGeneration: 9, UpstreamType: auth.UpstreamOpenAIResponses}
			ledger := &socketLedgerProbe{t: t, mode: mode, lock: &pool.mu}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx = context.WithValue(WithQuotaController(ctx, ledger, "direct-turn"), socketQuotaAccountKey{}, a)
			witness := new(SocketWriteWitness)
			ctx = witness.WithContext(ctx)
			a.Mu().RLock()
			wire := CaptureQuotaWireLocked(ctx, a)
			a.Mu().RUnlock()
			spec := openAIResponsesWSSpec{accountID: a.ID(), quotaRef: wire.ref}
			leased := &openAIResponsesWSConn{spec: spec, conn: socket, created: time.Now()}
			pool.conns = []*openAIResponsesWSConn{leased}
			switch mode {
			case "cancelled":
				ledger.onBegin = cancel
			case "detached":
				// A drain can outlive the downstream but must not start a turn.
				ctx = context.WithoutCancel(ctx)
				ledger.onBegin = cancel
			case "stale":
				leased.spec.quotaRef.CredentialGeneration--
			case "unknown":
				ledger.onBegin = func() { _ = socket.Close() }
			}
			body := []byte(`{"type":"response.create","model":"gpt-5.5","input":"hi"}`)
			resp, err := pool.roundTrip(ctx, spec, body, wire)
			ledger.verifyWitness(witness)
			if mode == "allowed" {
				if err != nil || resp == nil {
					t.Fatalf("admit: %v", err)
				}
				_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
				_, raw, err := peer.ReadMessage()
				if err != nil || string(raw) != string(body) || ledger.started != 1 {
					t.Fatalf("wrong write: %v", err)
				}
				if err := peer.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_live","status":"completed","output":[]}}`)); err != nil {
					t.Fatal(err)
				}
				if _, err := io.Copy(io.Discard, resp.Body); err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if ledger.ended != 1 || ledger.aborted != 0 || leased.busy || leased.dead {
					t.Fatal("completed stream leaked its permit or lease")
				}
				return
			}
			if resp != nil || !IsQuotaAdmissionError(err) || leased.busy {
				t.Fatalf("unsafe result: %v", err)
			}
			if mode == "unknown" {
				if !leased.dead || ledger.ended != 1 || ledger.aborted != 0 || ledger.started != 1 {
					t.Fatal("ambiguous send refunded or recovered")
				}
				return
			}
			if ledger.ended != 0 || ((mode == "cancelled" || mode == "detached" || mode == "revoked") && ledger.aborted != 1) {
				t.Fatalf("bad abort/settle %d/%d", ledger.aborted, ledger.ended)
			}
			if mode == "stale" && (!leased.dead || ledger.attempt.ID != "") {
				t.Fatal("stale handshake accepted")
			}
			_ = socket.Close()
			_ = peer.SetReadDeadline(time.Now().Add(time.Second))
			if _, _, err := peer.ReadMessage(); err == nil {
				t.Fatal("upstream peer saw a rejected inference")
			}
		})
	}
}

func TestQuotaWSSteerTurnAdmission(t *testing.T) {
	for _, mode := range []string{"allowed", "denied", "revoked", "cancelled", "rebound", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 2})
			defer store.Stop()
			a := &auth.Account{DBID: 41, CredentialGeneration: 9, AccessToken: "synthetic", AccountID: "owner", PlanType: "pro"}
			store.AddAccount(a)
			h := NewHandler(store, nil, &config.Config{AllowAnonymousV1: true}, nil)
			down, _, clean := newDownstreamWSPair(t)
			defer clean()
			up, peer, cleanUp := newDownstreamWSPair(t)
			defer cleanUp()
			reg := newResponsesWSInterruptRegistry()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			ctx, turn := reg.begin(ctx, "stream")
			ledger := &socketLedgerProbe{t: t, mode: mode, lock: &turn.mu}
			ctx = WithQuotaController(ctx, ledger, "parent-turn")
			witness := new(SocketWriteWitness)
			ctx = witness.WithContext(ctx)
			turn.responseID = "resp_parent"
			turn.steering.createdID = turn.responseID
			turn.steering.target = &responsesWSSteerTarget{account: a, generation: 9, publicModel: "gpt-6.3-astra", upstreamModel: "gpt-6.3-astra", cancel: cancel}
			control := new(openAIResponsesWSInterrupt)
			a.Mu().RLock()
			wire := CaptureQuotaWireLocked(ctx, a)
			a.Mu().RUnlock()
			unregister := RegisterResponsesWSInterruptWriter(wire.WithHandshake(ctx), func(payload []byte, gate func() error) error {
				return control.send(ctx, up, payload, gate)
			})
			defer unregister()
			switch mode {
			case "cancelled":
				ledger.onBegin = cancel
			case "rebound":
				ledger.onBegin = func() { turn.mu.Lock(); turn.binding++; turn.mu.Unlock() }
			case "unknown":
				ledger.onBegin = func() { _ = up.Close() }
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/responses", nil)
			body := []byte(`{"type":"response.steer","previous_response_id":"resp_parent","input":"update"}`)
			if err := h.handleWSSteer(c, down, reg, responsesWSInboundMessage{payload: body, turn: 2}); err != nil {
				t.Fatal(err)
			}
			ledger.verifyWitness(witness)
			if ledger.attempt.Transport != "ws_steer" || ledger.attempt.LogicalID == "" || ledger.attempt.LogicalID == "parent-turn" || ledger.attempt.Model != "gpt-6.3-astra" {
				t.Fatalf("invalid steer admission %+v", ledger.attempt)
			}
			if mode == "allowed" {
				_ = peer.SetReadDeadline(time.Now().Add(time.Second))
				_, raw, err := peer.ReadMessage()
				if err != nil || string(raw) != string(body) || ledger.started != 1 || turn.steering.pending.AttemptID() != ledger.attempt.ID {
					t.Fatalf("unmatched steer %v", err)
				}
				reg.finish(turn)
				if ledger.ended != 1 || ledger.aborted != 0 {
					t.Fatal("pending steer settlement")
				}
				return
			}
			reg.finish(turn)
			if mode == "unknown" {
				if ledger.started != 1 || ledger.ended != 1 || ledger.aborted != 0 {
					t.Fatal("steer with unknown write was refunded")
				}
				return
			}
			if ledger.ended != 0 || (mode != "denied" && ledger.aborted != 1) || control.steer.Parent != "" {
				t.Fatalf("bad lease or settlement, end=%d abort=%d", ledger.ended, ledger.aborted)
			}
			_ = up.Close()
			_ = peer.SetReadDeadline(time.Now().Add(time.Second))
			if _, _, err := peer.ReadMessage(); err == nil {
				t.Fatal("rejected steer delivered")
			}
		})
	}
}
