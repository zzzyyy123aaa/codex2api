package wsrelay

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/cache"
	"github.com/codex2api/config"
	"github.com/codex2api/database"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

// D05 on a real downstream Upgrade and wsrelay's loopback upstream. Capture
// each send independently of the observer, then check the committed ledger
// after the connection has drained. No credentials or remote services.
func TestQuotaEndToEndRelay(t *testing.T) {
	f := newAdvertisedLimitFixture(t)
	path := filepath.ToSlash(filepath.Join(t.TempDir(), "relay.db"))
	db, err := database.New("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tc := cache.NewMemory(32)
	defer tc.Close()
	store := auth.NewStore(db, tc, &database.SystemSettings{MaxConcurrency: 4})
	defer store.Stop()
	store.SetMaxRetries(0)
	ctx := t.Context()
	id, err := db.InsertAccountWithCredentials(ctx, "ws", map[string]any{"access_token": "fixture", "account_id": "acct-989", "plan_type": "pro", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.LoadAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	a := store.FindByID(id)
	now := time.Now().Add(-time.Second)
	b, err := auth.ResolveQuotaSubject(auth.QuotaAccountRef(a), auth.QuotaEvidence{Basis: "verified", SubscriptionID: "relay", Workspace: "acct-989", Windows: []string{auth.QuotaShort, auth.QuotaLong}, ValidFrom: now})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.BindQuotaSubject(ctx, b, 0); err != nil {
		t.Fatal(err)
	}
	cfg := database.QuotaBudget{Subject: b.Subject, Limits: database.BudgetLimits{Safe: 4, Service: time.Second}}
	for _, d := range b.Windows {
		cfg.Windows = append(cfg.Windows, database.BudgetWindow{Dimension: d, Generation: "cycle", Target: 85 * database.BudgetPP, Standard: 1, Last: now, Reset: now.Add(time.Hour), FreshUntil: now.Add(30 * time.Minute)})
	}
	if err = db.ConfigureQuotaBudget(ctx, cfg, 0); err != nil {
		t.Fatal(err)
	}
	store.SetSchedulerMode(auth.SchedulerModeQuotaPaced)
	h := proxy.NewHandler(store, db, &config.Config{AllowAnonymousV1: true}, nil)
	oldExec := proxy.WebsocketExecuteFunc
	defer func() { proxy.WebsocketExecuteFunc = oldExec }()
	const rounds = 3
	writes := make(chan string, rounds)
	proxy.WebsocketExecuteFunc = func(ctx context.Context, account *auth.Account, body []byte, session, route, key string, cfg *proxy.DeviceProfileConfig, headers http.Header, pool string) (*http.Response, error) {
		witness := new(proxy.SocketWriteWitness)
		ctx = witness.WithContext(ctx)
		resp, err := f.exec.ExecuteRequestViaWebsocket(ctx, account, body, session, route, key, cfg, headers, pool)
		if err != nil {
			return nil, err
		}
		id := witness.ID.Load()
		if id == nil || witness.Count.Load() != 1 {
			t.Error("missing or duplicate socket write")
		} else {
			select {
			case writes <- *id:
			default:
				t.Error("extra relay send")
			}
		}
		return websocketResponseToHTTP(ctx, resp, http.StatusOK, nil), nil
	}
	drained := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(drained)
		c, _ := gin.CreateTestContext(w)
		c.Request = r
		h.ResponsesWebSocket(c)
	}))
	defer server.Close()
	peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = peer.Close()
		select {
		case <-drained:
		case <-time.After(5 * time.Second):
			t.Error("relay did not drain")
		}
	}()
	_ = peer.SetReadDeadline(time.Now().Add(10 * time.Second))
	for range rounds {
		if err := peer.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-5.5","input":"hello"}`)); err != nil {
			t.Fatal(err)
		}
		for {
			_, raw, err := peer.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			kind := gjson.GetBytes(raw, "type").String()
			if kind == "response.completed" {
				if gjson.GetBytes(raw, "response.id").String() != "resp_989" || gjson.GetBytes(raw, "response.status").String() != "completed" {
					t.Fatal("relay terminal does not match the loopback response")
				}
				break
			}
			if kind == "error" || kind == "response.failed" {
				t.Fatalf("relay rejected: %s", raw)
			}
		}
	}
	_ = peer.Close()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("close timed out")
	}
	if len(writes) != rounds || f.uploads.Load() != rounds || f.posts.Load() != 0 || a.ActiveRequests.Load() != 0 || a.OccupiedRequests.Load() != 0 {
		t.Fatalf("relay writes=%d received=%d fallback=%d active=%d", len(writes), f.uploads.Load(), f.posts.Load(), a.ActiveRequests.Load())
	}
	audit, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer audit.Close()
	var begun int
	if err := audit.QueryRowContext(ctx, "SELECT count(*) FROM quota_reservation WHERE began_at>0 AND state!='aborted'").Scan(&begun); err != nil || begun != rounds {
		t.Fatalf("relay begun=%d writes=%d error=%v", begun, rounds, err)
	}
	turns := map[string]bool{}
	var ids []string
	for range rounds {
		write := <-writes
		r, state, err := db.QuotaReservationByID(ctx, write)
		logical := r.Attempt.LogicalID
		if err != nil || state != "unknown" || write == "" || r.Attempt.ID != write || r.Attempt.Subject != b.Subject ||
			r.Attempt.Ref != auth.QuotaAccountRef(a) || logical == "" || turns[logical] {
			t.Fatalf("relay charge mismatch %v %s", err, state)
		}
		var count int
		if err := audit.QueryRowContext(ctx, `SELECT COUNT(*) FROM quota_settlement s JOIN quota_reservation r ON r.attempt_id=s.attempt_id
			WHERE s.attempt_id=? AND s.event_id=? AND s.outcome='unknown'
			AND r.began_at>0 AND r.written_at>0 AND r.ended_at>=r.began_at`, write, "finish:"+write).Scan(&count); err != nil || count != 1 {
			t.Fatalf("settlement count %d: %v", count, err)
		}
		turns[logical] = true
		ids = append(ids, write)
	}
	for covered := 0; covered <= 2; covered++ {
		budget, err := db.QuotaBudget(ctx, b.Subject)
		if err != nil || len(budget.Windows) != 2 || budget.Limits.Active != 0 {
			t.Fatal("relay leak", err)
		}
		for i, w := range budget.Windows {
			pending := int64(rounds)
			if i < covered {
				pending = 0
			}
			if w.Generation != "cycle" || w.Pending != pending || w.Used != rounds-pending {
				t.Fatal("wrong relay coverage", i, w.Pending, w.Used)
			}
		}
		if covered < 2 {
			w := budget.Windows[covered]
			w.Used, w.Last = rounds, time.Now()
			for range 2 {
				if err = db.ObserveQuotaWindow(ctx, b.Subject, w, ids); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}
