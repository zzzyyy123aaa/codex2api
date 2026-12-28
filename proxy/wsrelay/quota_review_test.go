package wsrelay

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/proxy"
	"github.com/gorilla/websocket"
)

func TestQuotaWSReviewLateReadFailure(t *testing.T) {
	t.Run("cancel_wins", func(t *testing.T) {
		manager := NewManager()
		defer manager.Stop()
		wc := newBoundTestConn(t, manager, 7, "same")
		manager.BindResponseConn("resp_first", wc, "same", 7, "key")
		resp := &WsResponse{conn: wc, manager: manager}
		err := resp.handleMessage([]byte(`{"type":"response.output_text.delta","delta":"x"}`), func([]byte) bool {
			// Cancellation closes the lease before the blocked pipe writer
			// returns its failure to the read loop.
			_ = resp.Close()
			return false
		})
		if err != io.EOF || !resp.closed || !resp.connBroken || manager.ConnectionCount() != 0 || responseBindingCount(manager) != 0 {
			t.Fatalf("lost cancellation: err=%v closed=%t broken=%t", err, resp.closed, resp.connBroken)
		}
	})
	t.Run("successor_owns_socket", func(t *testing.T) {
		manager := NewManager()
		defer manager.Stop()
		manager.probeFunc = func(*WsConnection) bool { return true }
		wc := newBoundTestConn(t, manager, 7, "same")
		manager.BindResponseConn("resp_first", wc, "same", 7, "key")
		first := &WsResponse{conn: wc, manager: manager, streamCompleted: true}
		_ = first.Close()
		next, pending, _ := manager.AcquirePreferredConnection("resp_first", 7, "key")
		if next != wc || pending == nil {
			t.Fatal("successor did not acquire the released socket")
		}
		defer (&WsResponse{conn: next, manager: manager, pendingReq: pending}).Close()
		first.markConnBroken()
		if !first.connBroken || !next.IsConnected() || next.session.PendingCount() != 1 || manager.ConnectionCount() != 1 || responseBindingCount(manager) != 1 {
			t.Fatal("late callback discarded the successor's lease")
		}
	})
}

func TestQuotaWSReviewHandshakeOverride(t *testing.T) {
	f := newAdvertisedLimitFixture(t)
	f.account.CredentialGeneration = 7
	f.account.CustomHeaders = map[string]string{"Authorization": "Bearer different-fixture"}
	probe := new(wsPermitRecorder)
	ctx := proxy.WithQuotaController(t.Context(), probe, "turn")
	resp, err := f.exec.ExecuteRequestViaWebsocket(ctx, f.account, []byte(`{"model":"gpt-5.5","input":"hi"}`), "session-989", "", "key", nil, http.Header{}, "")
	if resp != nil {
		_ = resp.Close()
	}
	if !proxy.IsQuotaAdmissionError(err) || f.handshakes.Load() != 0 || f.uploads.Load() != 0 || len(probe.begun) != 0 {
		t.Fatalf("mismatched credential reached the network: %v handshakes=%d writes=%d", err, f.handshakes.Load(), f.uploads.Load())
	}
}

func TestQuotaWSReviewCloseReleasesSilentPeer(t *testing.T) {
	manager, wc := newReadPumpTestConnection(t, func(peer *websocket.Conn) { _, _, _ = peer.ReadMessage() })
	const lease = "silent"
	commitReadPumpTestLease(t, wc, lease)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	probe := new(wsPermitRecorder)
	ctx = proxy.WithQuotaController(ctx, probe, "turn")
	a := &auth.Account{DBID: 1, CredentialGeneration: 2, AccountID: "owner", AccessToken: "fixture"}
	wire := proxy.CaptureQuotaWireLocked(ctx, a)
	permit, err := wire.PrepareSocket(ctx, auth.QuotaAccountRef(a), []byte(`{"type":"response.create","model":"gpt-5.5"}`))
	if err != nil {
		t.Fatal(err)
	}
	send, err := permit.Consume()
	if err != nil {
		t.Fatal(err)
	}
	resp := &WsResponse{conn: wc, manager: manager, pendingReq: &PendingRequest{RequestID: lease}, quota: send}
	stream := websocketResponseToHTTP(ctx, resp, http.StatusOK, nil)
	_ = stream.Body.Close()
	_ = stream.Body.Close()
	select {
	case <-wc.ensureReadState().readerDone:
	case <-time.After(time.Second):
		t.Fatal("closing the response left a silent peer leased")
	}
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if len(probe.begun) != 1 || len(probe.settled) != 1 || len(probe.aborted) != 0 {
		t.Fatal("ambiguous inference refunded or not settled")
	}
}

func TestQuotaWSReviewIdleFeedbackGeneration(t *testing.T) {
	for _, mode := range []string{"current", "rotated", "workspace"} {
		t.Run(mode, func(t *testing.T) {
			var seen atomic.Int32
			SetIdleMetadataObserver(func(*auth.Account, string, []byte) { seen.Add(1) })
			t.Cleanup(func() { SetIdleMetadataObserver(nil) })
			a := &auth.Account{DBID: 43, AccountID: "owner", CredentialGeneration: 4, AccessToken: "fixture"}
			ready := make(chan struct{})
			_, wc := newReadPumpTestConnectionWithAccount(t, func(peer *websocket.Conn) {
				<-ready
				if err := peer.WriteMessage(websocket.TextMessage, []byte(`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":90}}}`)); err != nil {
					t.Error(err)
				}
			}, a)
			state := wc.ensureReadState()
			// Publish the fixture handshake before the idle frame is captured.
			state.mu.Lock()
			wc.quotaRef = auth.QuotaAccountRef(a)
			state.mu.Unlock()
			a.Mu().Lock()
			switch mode {
			case "rotated":
				a.CredentialGeneration++
			case "workspace":
				a.CustomHeaders = map[string]string{"Chatgpt-Account-Id": "other"}
			}
			a.Mu().Unlock()
			close(ready)
			select {
			case <-state.readerDone:
			case <-time.After(readPumpTestTimeout):
				t.Fatal("idle read did not terminate")
			}
			if got := seen.Load(); (mode == "current" && got != 1) || (mode != "current" && got != 0) {
				t.Fatalf("unexpected feedback count %d", got)
			}
		})
	}
}
