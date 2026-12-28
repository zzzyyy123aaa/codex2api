package wsrelay

import (
	"errors"
	"fmt"
	"testing"

	"github.com/gorilla/websocket"
)

// The peer reads the whole request and closes before the writer publishes
// the successful write. This ordering must not trigger an extra inner dial.
func TestSuccessfulWriteWithEarlyCloseDoesNotRedial(t *testing.T) {
	wc := &WsConnection{}
	wc.state.Store(int32(StateConnected))
	if err := wc.BeginReadLease("early-close"); err != nil {
		t.Fatal(err)
	}
	id, tracked, err := wc.beginReadLeaseWrite(websocket.TextMessage)
	if err != nil || !tracked {
		t.Fatal("begin write", err)
	}
	cause := &websocket.CloseError{Code: websocket.CloseAbnormalClosure}
	wc.finishReadPump(cause, true)
	err = wc.completeReadLeaseWrite(id, nil)
	if !errors.Is(err, cause) {
		t.Fatalf("lost close cause: %v", err)
	}
	if shouldRetryWebsocketSendError(fmt.Errorf("send: %w", err)) {
		t.Fatal("request was already written, inner retry would replay it")
	}
	if !shouldRetryWebsocketSendError(cause) {
		t.Fatal("uncommitted transport error must keep its normal policy")
	}
}
