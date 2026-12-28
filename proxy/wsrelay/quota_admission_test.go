package wsrelay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/config"
	"github.com/codex2api/database"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

type wsPermitRecorder struct {
	witness                 proxy.SocketWriteWitness
	mu                      sync.Mutex
	reserved                []database.QuotaAttempt
	begun, aborted, settled []string
	begin                   func() error
	deny                    bool
	ttl                     time.Duration
}

func (r *wsPermitRecorder) Reserve(_ context.Context, a database.QuotaAttempt) (database.QuotaPermit, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reserved = append(r.reserved, a)
	if r.deny {
		return database.QuotaPermit{}, database.ErrBudgetDenied
	}
	ttl := r.ttl
	if ttl <= 0 {
		ttl = time.Minute
	}
	return database.QuotaPermit{AttemptID: a.ID, Lease: "test/" + a.ID, ExpiresAt: time.Now().Add(ttl)}, nil
}

func (r *wsPermitRecorder) Begin(_ context.Context, p database.QuotaPermit) error {
	if r.begin != nil {
		if err := r.begin(); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.begun = append(r.begun, p.AttemptID)
	return nil
}

func (r *wsPermitRecorder) Renew(context.Context, database.QuotaPermit) error { return nil }

func (r *wsPermitRecorder) Abort(_ context.Context, p database.QuotaPermit) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.aborted = append(r.aborted, p.AttemptID)
	return nil
}

func (r *wsPermitRecorder) Settle(_ context.Context, p database.QuotaPermit, c database.QuotaCompletion) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.ID != p.AttemptID {
		return errors.New("settled different attempt")
	}
	r.settled = append(r.settled, c.ID)
	return nil
}

func TestQuotaWSRelayAdmittedTurns(t *testing.T) {
	f := newAdvertisedLimitFixture(t)
	f.account.CredentialGeneration = 7
	const body = `{"model":"gpt-5.5","input":"hi"}`
	run := func(ctx context.Context, r *wsPermitRecorder) (*WsResponse, error) {
		ctx = r.witness.WithContext(proxy.WithQuotaController(ctx, r, "logical"))
		return f.exec.ExecuteRequestViaWebsocket(ctx, f.account, []byte(body), "session-989", "", "key", nil, http.Header{}, "")
	}
	a := new(wsPermitRecorder)
	response, err := run(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	first := response.conn
	if id := a.witness.ID.Load(); a.witness.Count.Load() != 1 || id == nil || *id == "" || *id != response.quota.AttemptID() {
		t.Fatal("unmatched physical write")
	}
	if len(a.begun) != 1 || response.quota.AttemptID() == "" || a.begun[0] != response.quota.AttemptID() || a.reserved[0].ID != a.begun[0] {
		t.Fatal("physical write without corresponding successful Begin")
	}
	httpResp := websocketResponseToHTTP(t.Context(), response, http.StatusOK, nil)
	_, err = io.Copy(io.Discard, httpResp.Body)
	httpResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	if len(a.settled) != 1 || a.settled[0] != a.begun[0] || len(a.aborted) != 0 {
		t.Error("terminal did not settle the admitted attempt exactly once")
	}
	a.mu.Unlock()
	for _, failure := range []string{"deny", "revoked", "cancel", "expired", "changed"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := &wsPermitRecorder{deny: failure == "deny"}
			if failure == "expired" {
				r.ttl = 100 * time.Millisecond
			}
			r.begin = func() error {
				if !first.writeMu.TryLock() {
					t.Error("database call held WS write lock")
				} else {
					first.writeMu.Unlock()
				}
				switch failure {
				case "revoked":
					return database.ErrBudgetDenied
				case "cancel":
					cancel()
				case "expired":
					first.writeMu.Lock()
					time.AfterFunc(2*r.ttl, first.writeMu.Unlock)
				case "changed":
					f.account.Mu().Lock()
					f.account.CredentialGeneration++
					f.account.Mu().Unlock()
				}
				return nil
			}
			ws, err := run(ctx, r)
			if r.witness.Count.Load() != 0 {
				t.Fatal("rejected turn reached the write boundary")
			}
			if ws != nil || err == nil || !proxy.IsQuotaAdmissionError(err) || shouldRetryWebsocketSendError(err) {
				t.Fatalf("unsafe rejection %v", err)
			}
			if len(r.settled) != 0 || (failure != "deny" && len(r.aborted) != 1) {
				t.Errorf("abort=%v settled=%v", r.aborted, r.settled)
			}
			if first.session.PendingCount() != 0 || !canReuseConnection(first) {
				t.Error("unsent reservation stranded pending or read lease")
			}
			if f.handshakes.Load() != 1 || f.uploads.Load() != 1 || f.posts.Load() != 0 {
				t.Fatal("rejection emitted a frame, reconnected or fell back")
			}
		})
	}
}

func TestQuotaWSRelayGatePrecedesLeaseWrite(t *testing.T) {
	_, wc := newReadPumpTestConnection(t, func(conn *websocket.Conn) {
		if _, _, err := conn.ReadMessage(); err == nil {
			t.Error("denied frame reached socket")
		}
	})
	if err := wc.BeginReadLease("turn"); err != nil {
		t.Fatal(err)
	}
	called := 0
	check := func() error { called++; return proxy.QuotaAdmissionDenied("permit_expired") }
	if err := wc.writeMessage(websocket.TextMessage, []byte("rejected"), "other", check); err == nil || called != 0 {
		t.Fatal("wrong lease consumed permit")
	}
	if err := wc.writeMessage(websocket.TextMessage, []byte("rejected"), "turn", check); !proxy.IsQuotaAdmissionError(err) || called != 1 {
		t.Fatalf("gate result %v/%d", err, called)
	}
	if !wc.cancelUnsentReadLease("turn") {
		t.Fatal("gate entered writing before rejection")
	}
}

func TestQuotaWSRelayPeerReceivedBeforeLoss(t *testing.T) {
	t.Setenv("CODEX_DISABLE_GENERATED_ATTESTATION", "true")
	old := proxy.GetResinConfig()
	t.Cleanup(func() { proxy.SetResinConfig(old) })
	var dials, receives atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		socket, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.Close()
		if _, _, err := socket.ReadMessage(); err == nil {
			receives.Add(1)
		}
	}))
	defer srv.Close()
	proxy.SetResinConfig(&proxy.ResinConfig{BaseURL: srv.URL, PlatformName: "test"})
	manager := NewManager()
	defer manager.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ledger := new(wsPermitRecorder)
	ctx = proxy.WithQuotaController(ctx, ledger, "unknown-turn")
	a := &auth.Account{DBID: 88, CredentialGeneration: 9, AccountID: "owner", AccessToken: "fixture", PlanType: "pro"}
	resp, err := NewExecutorWithManager(manager).ExecuteRequestViaWebsocket(ctx, a, []byte(`{"model":"gpt-5.5","input":"hi"}`), "drop-session", "", "key", nil, http.Header{}, "")
	if err == nil {
		err = resp.ReadStream(func([]byte) bool { return true })
		_ = resp.Close()
		_ = resp.Close()
	}
	if err == nil || receives.Load() != 1 || dials.Load() != 1 || len(ledger.begun) != 1 || len(ledger.settled) != 1 || ledger.settled[0] != ledger.begun[0] || len(ledger.aborted) != 0 {
		t.Fatalf("read loss replayed or refunded: err=%v dials=%d writes=%d begun=%v settled=%v abort=%v", err, dials.Load(), receives.Load(), ledger.begun, ledger.settled, ledger.aborted)
	}
}

func TestQuotaWSRelaySteerGate(t *testing.T) {
	const lease = "current"
	const frame = `{"type":"response.steer","previous_response_id":"resp_parent","input":"hi"}`
	manager, wc := newReadPumpTestConnection(t, func(conn *websocket.Conn) {
		if _, _, err := conn.ReadMessage(); err == nil {
			t.Error("rejected steer reached socket")
		}
	})
	commitReadPumpTestLease(t, wc, lease)
	resp := &WsResponse{conn: wc, manager: manager, pendingReq: &PendingRequest{RequestID: lease}}
	called := 0
	if err := resp.interruptWithPermit([]byte(frame), func() error { called++; return proxy.QuotaAdmissionDenied("permit_expired") }); !proxy.IsQuotaAdmissionError(err) || called != 1 {
		t.Fatalf("gate result %v/%d", err, called)
	}
	state := wc.ensureReadState()
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.steer.Parent != "" || resp.steer.Parent != "" || state.activeLease != lease || state.leasePhase != readLeaseCommitted {
		t.Fatal("rejected steer changed parent state")
	}
}

// Force failure after the server read the inference but before its first
// response byte. Both the normal transport fallback and the dedicated 1009
// size path must stop; a fresh HTTP request would be a second inference.
func TestQuotaWSRelayHTTPIngressNoReplay(t *testing.T) {
	for _, failure := range []string{"disconnect", "close1009", "denied"} {
		t.Run(failure, func(t *testing.T) {
			f := newAdvertisedLimitFixture(t)
			f.account.CredentialGeneration = 7
			settings := proxy.CurrentRuntimeSettings()
			settings.WSFallback.Enabled = true
			proxy.ApplyRuntimeSettings(settings)
			committed := make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(committed) })
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					f.posts.Add(1)
					http.Error(w, "unexpected fallback", http.StatusBadRequest)
					return
				}
				f.handshakes.Add(1)
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if _, _, err = conn.ReadMessage(); err != nil {
					return
				}
				f.uploads.Add(1)
				select {
				case <-committed:
				case <-time.After(5 * time.Second):
					return
				}
				if failure == "close1009" {
					_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "large"), time.Now().Add(time.Second))
				}
			}))
			defer upstream.Close()
			proxy.SetResinConfig(&proxy.ResinConfig{BaseURL: upstream.URL, PlatformName: "test"})
			previous := proxy.WebsocketExecuteFunc
			t.Cleanup(func() { proxy.WebsocketExecuteFunc = previous })
			proxy.WebsocketExecuteFunc = func(ctx context.Context, a *auth.Account, body []byte, session, route, key string, cfg *proxy.DeviceProfileConfig, headers http.Header, pool string) (*http.Response, error) {
				resp, err := f.exec.ExecuteRequestViaWebsocket(ctx, a, body, session, route, key, cfg, headers, pool)
				if err != nil {
					return nil, err
				}
				once.Do(func() { close(committed) })
				return websocketResponseToHTTP(ctx, resp, http.StatusOK, nil), nil
			}
			store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 1, MaxRetries: 0})
			defer store.Stop()
			store.AddAccount(f.account)
			store.SetSchedulerMode(auth.SchedulerModeQuotaPaced)
			handler := proxy.NewHandler(store, nil, &config.Config{AllowAnonymousV1: true}, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			ledger := new(wsPermitRecorder)
			if failure == "denied" {
				ledger.begin = func() error { return database.ErrBudgetDenied }
			}
			ctx = ledger.witness.WithContext(proxy.WithQuotaController(ctx, ledger, "ingress-turn"))
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.5","input":"hi"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = req
			handler.Responses(c)
			want := int32(1)
			if failure == "denied" {
				want = 0
			}
			ledger.mu.Lock()
			defer ledger.mu.Unlock()
			if f.handshakes.Load() != 1 || f.uploads.Load() != want || f.posts.Load() != 0 || f.account.ActiveRequests.Load() != 0 || len(ledger.reserved) != 1 || len(ledger.begun) != int(want) {
				t.Fatalf("unexpected retry or leaked lease handshakes=%d uploads=%d http=%d active=%d reservations=%d grants=%d response=%d %s", f.handshakes.Load(), f.uploads.Load(), f.posts.Load(), f.account.ActiveRequests.Load(), len(ledger.reserved), len(ledger.begun), rec.Code, rec.Body.String())
			}
			if len(ledger.settled) != int(want) || len(ledger.aborted) != 1-int(want) {
				t.Fatalf("ambiguous turn refunded or permit leaked: settled=%d aborted=%d", len(ledger.settled), len(ledger.aborted))
			}
			if id := ledger.witness.ID.Load(); ledger.witness.Count.Load() != uint64(want) || (want > 0 && (id == nil || *id != ledger.begun[0] || *id != ledger.settled[0])) {
				t.Fatal("physical write, Begin and settlement do not match")
			}
		})
	}
}
