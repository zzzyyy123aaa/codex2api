package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/cache"
	"github.com/codex2api/config"
	"github.com/codex2api/database"
	"github.com/google/uuid"
)

func TestCodexHTTPRefresh(t *testing.T) {
	for _, scenario := range []string{"expired", "preflight", "late", "cancel", "failed", "rejected", "disabled", "scope", "chat", "cold", "pinned", "indexed", "stream", "quota"} {
		t.Run(scenario, func(t *testing.T) { testCodexHTTPRefresh(t, scenario, nil) })
	}
}

// Keep connections alive across the 600 barriers to avoid exhausting
// ephemeral ports on Windows. Each subtest installs its own handler.
type refreshCluster struct {
	db      *database.DB
	caches  [2]cache.TokenCache
	server  *httptest.Server
	handler atomic.Value
}

// Requires a disposable PostgreSQL database and Redis DB 15.
func TestCodexHTTPRefreshCluster(t *testing.T) {
	dsn := os.Getenv("CODEX2API_TEST_POSTGRES_DSN")
	if dsn == "" || os.Getenv("CODEX2API_TEST_REDIS_ADDR") == "" {
		t.Skip("requires isolated Postgres and Redis")
	}
	db, err := database.New("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	fixture := &refreshCluster{db: db}
	for i := range fixture.caches {
		tc, err := cache.NewRedis(os.Getenv("CODEX2API_TEST_REDIS_ADDR"), "", 15)
		if err != nil {
			t.Fatal(err)
		}
		fixture.caches[i] = tc
		t.Cleanup(func() { tc.Close() })
	}
	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fixture.handler.Load().(http.HandlerFunc)(w, r) }))
	fixture.server.Client().Transport.(*http.Transport).MaxIdleConnsPerHost = 32
	t.Cleanup(fixture.server.Close)
	for i := range 100 {
		for _, scenario := range []string{"expired", "late", "cancel", "preflight", "failed", "rejected"} {
			if !t.Run(fmt.Sprintf("%d/%s", i, scenario), func(t *testing.T) { testCodexHTTPRefresh(t, scenario, fixture) }) {
				return
			}
		}
	}
}

func testCodexHTTPRefresh(t *testing.T, scenario string, fixture *refreshCluster) {
	const n = 20
	t.Setenv("CODEX_HTTP_AUTH_REPLAY", fmt.Sprint(scenario != "disabled"))
	t.Setenv("CODEX_HTTP_AUTH_PREFLIGHT", fmt.Sprint(scenario == "preflight" || scenario == "cold" || scenario == "pinned" || scenario == "indexed"))
	setupOutputGuardHTTPTestEnv(t)
	replays := make(chan struct{})
	var oauth, old, fresh atomic.Int32
	barrier, rotated := make(chan struct{}), make(chan struct{})
	firstCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var canceled atomic.Bool
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if oauth.Add(1) == 1 && scenario == "cancel" {
			canceled.Store(true)
			cancel()
		}
		w.Header().Set("Content-Type", "application/json")
		if scenario == "failed" {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
			return
		}
		fmt.Fprint(w, `{"access_token":"new-at","refresh_token":"new-rt","expires_in":3600}`)
	}))
	t.Cleanup(provider.Close)
	orig := auth.ResinRequestDecorator
	auth.ResinRequestDecorator = func(string, string) string { return provider.URL }
	t.Cleanup(func() { auth.ResinRequestDecorator = orig })
	modelHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readUpstreamRequestBody(r)
		switch r.Header.Get("Authorization") {
		case "Bearer old-at":
			if old.Add(1) == n {
				close(barrier)
			}
			if scenario != "preflight" {
				select {
				case <-barrier:
				case <-time.After(10 * time.Second):
					t.Error("old dispatch barrier timed out")
					return
				}
			}
			if scenario == "late" && strings.Contains(string(body), "job-00-") {
				select {
				case <-rotated:
				case <-time.After(5 * time.Second):
					t.Error("late rejection timed out")
				}
			}
			w.WriteHeader(401)
			if scenario == "scope" {
				fmt.Fprint(w, `{"error":{"code":"missing_scope","message":"Missing scopes: model.request"}}`)
				return
			}
			fmt.Fprint(w, `{"error":{"code":"token_expired"}}`)
		case "Bearer new-at":
			count := fresh.Add(1)
			if count == n {
				close(replays)
			}
			if count == 1 {
				close(rotated)
			}
			if scenario == "rejected" {
				select {
				case <-replays:
				case <-time.After(5 * time.Second):
					t.Error("replay barrier timed out")
				}
				w.WriteHeader(401)
				fmt.Fprint(w, `{"error":{"code":"token_expired"}}`)
				return
			}
			pos := strings.Index(string(body), "job-")
			if pos < 0 {
				t.Error("missing request ID")
				return
			}
			id := string(body[pos : pos+7])
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, outputGuardTestDelta("msg", id), outputGuardTestEvent(map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_" + id, "status": "completed", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": id}}}}}}))
		default:
			t.Error("unexpected authorization")
		}
	})
	var db *database.DB
	var upstream *httptest.Server
	if fixture != nil {
		fixture.handler.Store(modelHandler)
		upstream = fixture.server
		db = fixture.db
	} else {
		upstream = httptest.NewServer(modelHandler)
		t.Cleanup(upstream.Close)
	}
	enableOutputGuardHTTPTestResin(t, upstream.URL)
	cluster := db != nil
	if !cluster {
		var err error
		db, err = database.New("sqlite", filepath.ToSlash(filepath.Join(t.TempDir(), "refresh.db")))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
	}
	expiry := time.Now().Add(time.Hour)
	at := "old-at"
	if scenario == "cold" {
		at = ""
	}
	if scenario == "preflight" || scenario == "pinned" || scenario == "indexed" {
		expiry = time.Now().Add(-time.Second)
	}
	id, err := db.InsertAccountWithCredentials(t.Context(), "fixture", map[string]any{"access_token": at, "refresh_token": uuid.NewString(), "account_id": "workspace", "email": "fixture@example.invalid", "plan_type": "pro", "expires_at": expiry.Format(time.RFC3339)}, "")
	if err != nil {
		t.Fatal(err)
	}
	var stores []*auth.Store
	for i := 0; i < 2; i++ {
		var tc cache.TokenCache
		if cluster {
			tc = fixture.caches[i]
		} else {
			tc = cache.NewMemory(32)
		}
		store := auth.NewStore(db, tc, &database.SystemSettings{MaxConcurrency: 64})
		if scenario == "cold" || scenario == "pinned" {
			store.SetLazyMode(true)
		}
		if scenario == "indexed" {
			store.SetSchedulerEngine("indexed")
		}
		t.Cleanup(store.Stop)
		store.SetMaxRetries(0)
		if err := store.LoadAccountByID(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		stores = append(stores, store)
		if !cluster {
			break
		}
	}
	// The production Resin transport caps each account at ten connections.
	poolKey := fmt.Sprintf("resin|%d", id)
	entry := &poolEntry{client: upstream.Client()}
	entry.touch()
	prev, loaded := clientPool.Swap(poolKey, entry)
	t.Cleanup(func() {
		if loaded {
			clientPool.Store(poolKey, prev)
		} else {
			clientPool.Delete(poolKey)
		}
	})
	var quota *database.APIKeyRow
	var quotaDB *database.DB
	var shadow quotaCapture
	var observer *auth.QuotaObserver
	if scenario == "quota" {
		observer = shadow.observer(t, nil)
		for _, store := range stores {
			store.SetQuotaObserver(observer)
		}
		quotaDB = db
		k, err := db.InsertAPIKeyWithOptions(t.Context(), database.APIKeyInput{Key: modelQuotaTestKey, Name: "fixture", Limits: database.APIKeyLimits{ModelRequestLimits: []database.APIKeyModelRequestLimit{{Model: "gpt-5.5", MaxRequests: n}}}})
		if err != nil {
			t.Fatal(err)
		}
		quota, err = db.GetAPIKeyByID(t.Context(), k)
		if err != nil {
			t.Fatal(err)
		}
	}
	var handlers []*Handler
	for _, store := range stores {
		handlers = append(handlers, NewHandler(store, quotaDB, &config.Config{AllowAnonymousV1: true}, nil))
	}
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			job := fmt.Sprintf("job-%02d-", i)
			c, w := newOutputGuardResponsesTestContext(t, fmt.Sprintf(`{"model":"gpt-5.5","stream":false,"input":%q}`, job))
			if i == 0 {
				c.Request = c.Request.WithContext(firstCtx)
			}
			h := handlers[i%len(handlers)]
			if quota != nil {
				c.Set(contextScopeBudgetGate, newScopeBudgetGate(quota.ID, []database.APIKeyScopeLimit{{ScopeType: database.APIKeyScopeTypeAccount, ScopeID: id, MaxConcurrency: n}}))
				c.Set(contextAPIKeyRow, quota)
				h.attachAPIKeyModelRequestQuota(c, false)
			}
			if scenario == "pinned" {
				c.Set(contextPinnedAccountID, id)
			}
			if scenario == "stream" {
				c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":"gpt-5.5","stream":true,"input":%q}`, job)))
			}
			if scenario == "chat" {
				c.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"gpt-5.5","messages":[{"role":"user","content":%q}]}`, job)))
				h.ChatCompletions(c)
			} else {
				h.Responses(c)
			}
			if scenario == "failed" || scenario == "rejected" || scenario == "disabled" || scenario == "scope" {
				if w.Code == 200 {
					t.Error("unexpected success")
				}
				return
			}
			if i == 0 && canceled.Load() {
				return
			}
			if w.Code != 200 || !strings.Contains(w.Body.String(), job) {
				t.Errorf("request %d status=%d or mismatched result", i, w.Code)
			}
		})
	}
	wg.Wait()
	if quota != nil {
		observer.Close()
		if len(shadow.arrivals) != n || len(shadow.starts) != 2*n || len(shadow.ends) != 2*n {
			t.Fatalf("OAuth replay observation counts: %d/%d/%d", len(shadow.arrivals), len(shadow.starts), len(shadow.ends))
		}
		result := make(map[string]string)
		for _, end := range shadow.ends {
			result[end.ID] = end.Result
		}
		first := make(map[string]database.QuotaAttempt)
		for _, a := range shadow.starts {
			if a.Ordinal == 1 && result[a.ID] == "http_401" {
				first[a.LogicalID] = a
			} else if old, ok := first[a.LogicalID]; !ok || a.Ordinal != 2 || a.Ref.CredentialGeneration <= old.Ref.CredentialGeneration || old.Ref.Workspace != a.Ref.Workspace || result[a.ID] != "completed" {
				t.Fatalf("incorrect OAuth attempt lineage: ordinal=%d result=%q", a.Ordinal, result[a.ID])
			}
		}
		if len(first) != n {
			t.Fatal("OAuth replay created another logical arrival")
		}
		if inflight := APIKeyScopeInflight(quota.ID, database.APIKeyScopeTypeAccount, id); inflight != 0 {
			t.Fatalf("scope slots leaked: %d", inflight)
		}
		usage, err := db.GetAPIKeyModelRequestUsage(t.Context(), quota.ID, quota.Limits.ModelRequestLimits, time.Now())
		if err != nil || len(usage) != 1 || usage[0].Used != n {
			t.Fatalf("weekly usage=%v err=%v", usage, err)
		}
	}
	for _, store := range stores {
		a := store.FindByID(id)
		if a == nil || a.ActiveRequests.Load() != 0 || a.OccupiedRequests.Load() != 0 {
			t.Fatal("account removed or slot leaked")
		}
	}
	a := stores[0].FindByID(id)
	want := [3]int32{1, n, n}
	switch scenario {
	case "preflight", "pinned", "cold", "indexed":
		want[1] = 0
	case "cancel":
		want[2]--
	case "failed":
		want[2] = 0
	case "scope", "disabled":
		want = [3]int32{0, n, 0}
	}
	if got := [3]int32{oauth.Load(), old.Load(), fresh.Load()}; got != want {
		t.Fatalf("oauth/old/new=%v want %v", got, want)
	}
	row, err := db.GetAccountByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if scenario == "failed" && row.CooldownReason != "unauthorized" {
		t.Error("missing permanent failure cooldown")
	}
	if scenario == "rejected" && (row.CooldownReason != "unauthorized" || time.Until(row.CooldownUntil.Time) > 7*time.Hour) {
		t.Fatal("expected single first rejection")
	}
	if want[2] > 0 && scenario != "rejected" && !a.IsAvailable() {
		t.Error("stale failure penalized replacement")
	}
}

func TestCodexAuthSignals(t *testing.T) {
	for _, body := range []string{`{"error":{"code":"missing_scope"}}`, `{"error":{"code":"token_expired","message":"revoked"}}`, `{"error":{"code":"invalid_grant"}}`, `{"error":{"type":"unknown"}}`, `{"error":{"code":"token_expired"}`} {
		if expiredCodexBearer([]byte(body), time.Now().Add(-time.Hour)) {
			t.Error("unsafe expiry inference")
		}
	}
	if !expiredCodexBearer([]byte(`{"error":{"type":"authentication_error"}}`), time.Now().Add(-time.Minute)) {
		t.Fatal("expired credential not recognized")
	}
}

func TestCodexAuthBoundaries(t *testing.T) {
	t.Setenv("CODEX_HTTP_AUTH_REPLAY", "true")
	for _, mode := range []string{"committed", "ws", "429", "403", "cancel", "preflightUsed", "stale"} {
		t.Run(mode, func(t *testing.T) {
			s := auth.NewStore(nil, nil, nil)
			t.Cleanup(s.Stop)
			a := &auth.Account{DBID: 1, AccountID: "workspace", AccessToken: "at", RefreshToken: "rt"}
			s.AddAccount(a)
			c, _ := newOutputGuardResponsesTestContext(t, "{}")
			client, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.Request = c.Request.WithContext(client)
			if mode == "committed" {
				c.Writer.WriteHeaderNow()
			}
			var r codexAuthRetry
			if mode == "preflightUsed" {
				r.claim(a.ID())
			}
			calls := 0
			resp, err := r.execute(c, t.Context(), s, a, 0, nil, mode == "ws", func(cred *auth.CodexCredential) (*http.Response, error) {
				calls++
				if (cred == nil) != (mode == "ws") {
					t.Fatal("unexpected credential snapshot")
				}
				status := 401
				switch mode {
				case "429":
					status = 429
				case "403":
					status = 403
				case "stale":
					a.Mu().Lock()
					a.AccessToken = "replacement"
					a.CredentialGeneration++
					a.Mu().Unlock()
					return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"invalid_grant"}}`))}, nil
				case "cancel":
					cancel()
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"token_expired"}}`))}, nil
			})
			if resp != nil {
				resp.Body.Close()
			}
			blocked := mode == "committed" || mode == "cancel" || mode == "stale"
			if calls != 1 || blocked != (err == auth.ErrCodexWait) || (!blocked && resp == nil) || r.used[a.ID()] != (mode == "preflightUsed") {
				t.Fatalf("sends=%d err=%v", calls, err)
			}
		})
	}
}
