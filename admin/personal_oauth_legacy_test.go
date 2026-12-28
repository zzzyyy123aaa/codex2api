package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
)

// Exercise the original UI contract end to end. The legacy routes keep their
// fixed client, process-local state and email+workspace merge semantics.
func TestPersonalOAuthLegacyContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newTestAdminDB(t)
	h := &Handler{db: db}
	ctx := context.Background()
	idToken := makeOAuthTestIDToken("legacy@example.invalid", "legacy-workspace", "plus")
	seed := tokenCredentialSeed{idToken: idToken, accessToken: "fake-legacy-at", refreshToken: "fake-legacy-rt"}
	account, updated, err := h.upsertOAuthIdentityAccount(ctx, "legacy", "", seed, "test")
	if err != nil || updated || account == 0 {
		t.Fatal("seed legacy account")
	}
	for _, test := range []struct {
		token         string
		exclude, want int64
	}{
		{idToken, 0, account}, {idToken, account, 0},
		{makeOAuthTestIDToken("legacy@example.invalid", "another-workspace", "plus"), 0, 0},
	} {
		got, err := h.findOAuthIdentityDuplicate(ctx, tokenCredentialSeed{idToken: test.token}, test.exclude)
		if err != nil || got != test.want {
			t.Errorf("legacy identity lookup returned %d, want %d", got, test.want)
		}
	}

	var exchanges atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/codex2api/https/auth.openai.com/oauth/token" ||
			r.ParseForm() != nil || len(r.PostForm) != 5 || r.PostForm.Get("grant_type") != "authorization_code" ||
			r.PostForm.Get("client_id") != oauthClientID || r.PostForm.Get("redirect_uri") != "http://localhost:1455/auth/callback" ||
			r.PostForm.Get("code_verifier") == "" || r.PostForm.Get("code") != "legacy-code" {
			t.Error("legacy OAuth token exchange contract changed")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n := exchanges.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "fake-at", "refresh_token": "fake-rt-" + strconv.Itoa(int(n)), "id_token": idToken, "expires_in": 3600})
	}))
	t.Cleanup(server.Close)
	before := proxy.GetResinConfig()
	proxy.SetResinConfig(&proxy.ResinConfig{BaseURL: server.URL, PlatformName: "codex2api"})
	t.Cleanup(func() { proxy.SetResinConfig(before) })
	t.Cleanup(func() { db.DrainBackgroundTasks(5 * time.Second) })

	// No logging middleware. The browser and UI receive no credentials or verifier.
	router := gin.New()
	router.POST("/api/admin/oauth/generate-auth-url", h.GenerateOAuthURL)
	router.POST("/api/admin/oauth/exchange-code", h.ExchangeOAuthCode)
	router.POST("/api/admin/accounts/:id/oauth/exchange-code", h.UpdateOAuthAccountCode)
	router.GET("/api/admin/oauth/poll-callback", h.PollOAuthCallback)
	router.GET("/auth/callback", h.OAuthCallback)
	run := func(method, path string, body map[string]string, want int) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, strings.NewReader(string(b)))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Fatalf("legacy %s returned %d, want %d", r.URL.Path, rec.Code, want)
		}
		for _, secret := range []string{"fake-at", "fake-rt-", idToken, "code_verifier"} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatal("legacy payload leaked credentials")
			}
		}
		return rec
	}
	start := func() (string, string) {
		t.Helper()
		rec := run(http.MethodPost, "/api/admin/oauth/generate-auth-url", map[string]string{"proxy_url": server.URL, "timezone": "Asia/Tokyo"}, 200)
		var payload map[string]string
		if json.Unmarshal(rec.Body.Bytes(), &payload) != nil || len(payload) != 2 {
			t.Fatal("legacy generate response changed")
		}
		session := payload["session_id"]
		s, ok := globalOAuthStore.get(session)
		if !ok || session == "" || s.Timezone != "Asia/Tokyo" || s.ProxyURL != server.URL || s.State == "" || s.CodeVerifier == "" {
			t.Fatal("legacy session missing")
		}
		t.Cleanup(func() { globalOAuthStore.delete(session) })
		u, err := url.Parse(payload["auth_url"])
		if err != nil || u.Scheme != "https" || u.Host != "auth.openai.com" || u.Path != "/oauth/authorize" {
			t.Fatal("wrong legacy authorize endpoint")
		}
		q := u.Query()
		if q.Get("state") != s.State || q.Get("client_id") != oauthClientID || q.Get("client_id") == "dynamic_agent_client" ||
			q.Get("scope") != "openid profile email offline_access" || q.Get("redirect_uri") != "http://localhost:1455/auth/callback" ||
			q.Get("code_challenge") != oauthCodeChallenge(s.CodeVerifier) || q.Get("code_challenge_method") != "S256" ||
			q.Has("ext_agent_host_id") || q.Has("resource") || q.Has("agent_name_hint") {
			t.Fatal("legacy authorize parameters changed")
		}
		return session, s.State
	}

	for i, path := range []string{"/api/admin/oauth/exchange-code", "/api/admin/accounts/" + strconv.FormatInt(account, 10) + "/oauth/exchange-code"} {
		session, state := start()
		body := map[string]string{"session_id": session, "state": "unrelated", "code": "legacy-code"}
		run(http.MethodPost, path, body, 400)
		if exchanges.Load() != int32(i) {
			t.Fatal("wrong state triggered token exchange")
		}
		body["state"] = state
		rec := run(http.MethodPost, path, body, 200)
		var got struct {
			ID      int64
			Updated bool
		}
		if json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.ID != account || i == 0 && !got.Updated {
			t.Fatal("manual exchange did not preserve the account")
		}
		run(http.MethodPost, path, body, 400)
	}

	session, state := start()
	poll := "/api/admin/oauth/poll-callback?session_id=" + session
	if !strings.Contains(run(http.MethodGet, poll, nil, 200).Body.String(), `"waiting"`) {
		t.Fatal("initial callback status changed")
	}
	callback := "/auth/callback?code=legacy-code&state=" + state
	run(http.MethodGet, callback, nil, 200)
	run(http.MethodGet, callback, nil, 400)
	rec := run(http.MethodGet, poll, nil, 200)
	var got struct {
		Status string
		Result oauthExchangeResult
	}
	if json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Status != "completed" || !got.Result.Success || got.Result.ID != account {
		t.Fatal("legacy poll failed")
	}
	run(http.MethodGet, poll, nil, 404)
	n, err := db.CountAll(ctx)
	if err != nil || n != 1 || exchanges.Load() != 3 {
		t.Fatal("unexpected legacy insert or replay")
	}
	row, err := db.GetAccountByID(ctx, account)
	if err != nil || row.Type != "oauth" || row.GetCredential("refresh_token") != "fake-rt-3" {
		t.Fatal("legacy account was not updated in place")
	}
}
