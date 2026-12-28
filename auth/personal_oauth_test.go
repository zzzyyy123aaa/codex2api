package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/database"
	"github.com/google/uuid"
)

type personalOIDCTestTransport func(*http.Request) (*http.Response, error)

func (f personalOIDCTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func personalReply(status int, body any) *http.Response {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}
}

func personalJWT(key *rsa.PrivateKey, claims map[string]any) string {
	encode := base64.RawURLEncoding.EncodeToString
	raw, _ := json.Marshal(claims)
	msg := encode([]byte(`{"alg":"RS256","kid":"mock"}`)) + "." + encode(raw)
	sum := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return msg + "." + encode(sig)
}

type personalTestIssuer struct {
	client             *PersonalOIDC
	key                *rsa.PrivateKey
	now                time.Time
	issue              func(url.Values) (*http.Response, error)
	revoke             func(url.Values) (*http.Response, error)
	discovery          map[string]any
	exchanges, revokes atomic.Int32
}

func personalOIDCFixture(t *testing.T) *personalTestIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	m := &personalTestIssuer{client: NewPersonalOIDC(), key: key, now: time.Unix(1800000000, 0).UTC(),
		discovery: map[string]any{"issuer": personalIssuer, "id_token_signing_alg_values_supported": []string{"RS256"},
			"jwks_uri": personalIssuer + "/keys", "revocation_endpoint": personalIssuer + "/revoke"}}
	m.client.now = func() time.Time { return m.now }
	m.client.loginTimeout = 10 * time.Second
	// No live DNS, JWKS, browser, credentials or inference requests.
	m.client.client.Transport = personalOIDCTestTransport(func(r *http.Request) (*http.Response, error) {
		if !personalTrustedEndpoint(r.URL.String()) || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unsafe issuer request")
			return nil, ErrPersonalIdentity
		}
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/.well-known/openid-configuration":
				return personalReply(200, m.discovery), nil
			case "/keys":
				return personalReply(200, map[string]any{"keys": []any{map[string]any{"kty": "RSA", "use": "sig", "alg": "RS256", "kid": "mock",
					"e": "AQAB", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes())}}}), nil
			}
		}
		if r.Method != http.MethodPost || r.GetBody != nil || r.ParseForm() != nil || r.Form.Has("client_secret") {
			t.Error("invalid token form")
			return nil, ErrPersonalIdentity
		}
		switch r.URL.Path {
		case "/api/accounts/oauth/token":
			m.exchanges.Add(1)
			if r.PostForm.Get("resource") != personalResource || !personalClientValid(r.PostForm.Get("client_id")) {
				t.Error("missing grant binding")
			}
			if m.issue != nil {
				return m.issue(r.PostForm)
			}
		case "/revoke":
			m.revokes.Add(1)
			if m.revoke != nil {
				return m.revoke(r.PostForm)
			}
		}
		t.Error("unexpected issuer request")
		return nil, ErrPersonalIdentity
	})
	return m
}

func (m *personalTestIssuer) claims(client, subject, nonce string) map[string]any {
	return map[string]any{"iss": personalIssuer, "aud": client, "sub": subject, "nonce": nonce, "iat": m.now.Unix(),
		"exp": m.now.Unix() + 3600, "email": "shared@example.invalid"}
}

func (m *personalTestIssuer) credentials(client, subject, nonce, scope string) map[string]any {
	claims := m.claims(personalResource, subject, nonce)
	claims["scope"] = scope
	claims["client_id"] = client
	return map[string]any{"id_token": personalJWT(m.key, m.claims(client, subject, nonce)), "scope": scope,
		"access_token": personalJWT(m.key, claims), "refresh_token": "demo-renewal", "token_type": "Bearer",
		"expires_in": 3600, "earliest_refresh_at": m.now.Unix() + 3000}
}

func personalLoopback(t *testing.T, uri string, params url.Values, host string) int {
	t.Helper()
	req, err := http.NewRequest("GET", uri+"?"+params.Encode(), nil)
	if err != nil {
		t.Fatal("bad redirect")
	}
	if host != "" {
		req.Host = host
	}
	if req.URL.Hostname() != "127.0.0.1" || req.URL.Port() == "" || req.URL.Scheme != "http" || req.URL.Path != personalCallbackPath {
		t.Fatal("non-loopback redirect")
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, err := client.Do(req)
	if err != nil {
		t.Error("loopback failed")
		return 0
	}
	defer r.Body.Close()
	data, _ := io.ReadAll(r.Body)
	if r.Header.Get("Cache-Control") != "no-store" || r.Header.Get("Referrer-Policy") != "no-referrer" ||
		!strings.Contains(r.Header.Get("Content-Security-Policy"), "default-src 'none'") || strings.Contains(string(data), "demo-code") {
		t.Error("unsafe callback body")
	}
	return r.StatusCode
}

func TestPersonalOAuthOIDCSignIn(t *testing.T) {
	m := personalOIDCFixture(t)
	ctx := t.Context()
	target := PersonalAuthorizationTarget{Owner: "owner", HostID: uuid.New().URN()}
	var previousState, previousNonce, previousChallenge string
	var first PersonalGrant
	for _, entry := range []struct {
		client, sub, scope string
		returning          bool
	}{
		{"account-a", "a", personalScopes, false}, {"workspace-a", "a", personalScopes, false},
		{"account-b", "b", "openid profile email", false}, {"account-a", "a", personalScopes, true},
	} {
		if entry.returning {
			target.ClientID = entry.client
			target.Subject = entry.sub
			target.RegistrationID = "first"
			target.Version = 2
			target.IDTokenHint = first.IDToken
			target.RequestConsent = true
		}
		var q url.Values
		m.issue = func(f url.Values) (*http.Response, error) {
			sum := sha256.Sum256([]byte(f.Get("code_verifier")))
			if f.Get("grant_type") != "authorization_code" || f.Get("client_id") != entry.client || f.Get("code") != "demo-code" ||
				f.Get("redirect_uri") != q.Get("redirect_uri") || q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) ||
				f.Has("scope") || f.Has("id_token_hint") {
				t.Error("incorrect code exchange")
			}
			return personalReply(200, m.credentials(entry.client, entry.sub, q.Get("nonce"), entry.scope)), nil
		}
		result, err := m.client.BeginAuthorization(ctx, target, func(raw string) error {
			u, _ := url.Parse(raw)
			q = u.Query()
			if !strings.HasPrefix(raw, personalAuthorize+"?") || q.Get("scope") != personalScopes || q.Get("resource") != personalResource ||
				q.Get("response_type") != "code" || q.Get("ext_agent_host_id") != target.HostID ||
				q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == previousChallenge ||
				q.Get("state") == previousState || q.Get("nonce") == previousNonce || q.Get("state") == q.Get("nonce") {
				t.Fatal("invalid registration URL")
			}
			previousState, previousNonce, previousChallenge = q.Get("state"), q.Get("nonce"), q.Get("code_challenge")
			back := url.Values{"state": {previousState}, "code": {"demo-code"}, "scope": {personalScopes}}
			if entry.returning {
				if q.Get("client_id") != target.ClientID || q.Has("agent_name_hint") || q.Get("id_token_hint") != first.IDToken || q.Get("prompt") != "consent" {
					t.Fatal("returning account mixed")
				}
			} else {
				if q.Get("client_id") != personalBootstrap || q.Get("agent_name_hint") != "Codex2API" || q.Has("id_token_hint") || q.Has("prompt") {
					t.Fatal("bootstrap invalid")
				}
				back.Set("client_id", entry.client)
			}
			uri := q.Get("redirect_uri")
			if personalLoopback(t, uri, url.Values{"state": {"not-my-state"}}, "") != 400 ||
				personalLoopback(t, uri, back, "localhost:1455") != 400 ||
				personalLoopback(t, uri, url.Values{"state": {previousState}, "code": {"one", "two"}}, "") != 400 ||
				personalLoopback(t, uri, back, "") != 200 {
				t.Fatal("callback validation")
			}
			return nil
		})
		if err != nil || result.ClientID != entry.client || result.Subject != entry.sub || result.Scope != entry.scope ||
			!result.ExpiresAt.Equal(m.now.Add(time.Hour)) || !result.EarliestRefreshAt.Equal(m.now.Add(3000*time.Second)) {
			t.Fatalf("bad sign-in: %v", err)
		}
		if err = m.client.VerifyGrant(ctx, result); err != nil {
			t.Fatal(err)
		}
		if raw, _ := json.Marshal(result); string(raw) != "{}" || strings.Contains(fmt.Sprintf("%#v", result), "demo-renewal") {
			t.Error("grant leaked")
		}
		if first.ClientID == "" {
			first = result
		} else if entry.client != first.ClientID {
			result.AccessToken = first.AccessToken
			if !errors.Is(m.client.VerifyGrant(ctx, result), ErrPersonalIdentity) {
				t.Error("cross-client token substitution accepted")
			}
		}
	}
	if m.exchanges.Load() != 4 {
		t.Error("unexpected exchange count")
	}
}

func TestPersonalOAuthOIDCOneShot(t *testing.T) {
	m := personalOIDCFixture(t)
	m.issue = func(f url.Values) (*http.Response, error) {
		return personalReply(400, map[string]any{"error": "invalid_grant", "error_description": "demo-code"}), nil
	}
	target := PersonalAuthorizationTarget{Owner: "owner", HostID: uuid.New().URN()}
	grant, err := m.client.BeginAuthorization(t.Context(), target, func(raw string) error {
		u, _ := url.Parse(raw)
		q := u.Query()
		var accepted, rejected atomic.Int32
		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() {
				status := personalLoopback(t, q.Get("redirect_uri"), url.Values{"state": {q.Get("state")}, "code": {"demo-code"}, "client_id": {"issued"}}, "")
				switch status {
				case 200:
					accepted.Add(1)
				case 400:
					rejected.Add(1)
				}
			})
		}
		wg.Wait()
		if accepted.Load() != 1 || rejected.Load() != 99 {
			t.Error("duplicate callbacks accepted")
		}
		return nil
	})
	if !errors.Is(err, ErrPersonalInvalidGrant) || m.exchanges.Load() != 1 || grant.PersonalGrant != (database.PersonalGrant{ClientID: "issued"}) ||
		grant.Nonce != "" || strings.Contains(err.Error(), "demo-code") {
		t.Fatal("bad code reuse or disclosure")
	}
}

func TestPersonalOAuthOIDCRejected(t *testing.T) {
	m := personalOIDCFixture(t)
	target := PersonalAuthorizationTarget{Owner: "owner", HostID: uuid.New().URN()}
	for _, bad := range []string{"missing", "bootstrap", "declined", "issuer", "control", "changed"} {
		if bad == "changed" {
			target.ClientID = "issued"
			target.Subject = "user"
			target.Version = 1
			target.RegistrationID = "r"
		}
		_, err := m.client.BeginAuthorization(t.Context(), target, func(raw string) error {
			u, _ := url.Parse(raw)
			q := u.Query()
			back := url.Values{"state": {q.Get("state")}, "code": {"demo-code"}, "client_id": {"other"}}
			switch bad {
			case "missing":
				back.Del("client_id")
			case "bootstrap":
				back.Set("client_id", personalBootstrap)
			case "declined":
				back.Set("error", "access_denied")
			case "issuer":
				back.Set("iss", "https://wrong.invalid")
			case "control":
				back.Set("code", "demo-code\x00extra")
			}
			if personalLoopback(t, q.Get("redirect_uri"), back, "") != 400 {
				t.Error("accepted invalid callback")
			}
			return nil
		})
		if err == nil || (bad == "declined" && !errors.Is(err, ErrPersonalDenied)) {
			t.Errorf("bad error %s", bad)
		}
	}
	a := personalAttempt{state: "expected", host: "127.0.0.1:43322"}
	for _, attack := range []string{"method", "peer", "path", "encoded", "duplicate", "state"} {
		r := httptest.NewRequest(http.MethodGet, "/auth/callback?state=expected&code=demo-code&client_id=issued", nil)
		r.RemoteAddr = "127.0.0.1:43321"
		r.Host = a.host
		switch attack {
		case "method":
			r.Method = "POST"
		case "peer":
			r.RemoteAddr = "192.0.2.1:12345"
		case "path":
			r.URL.Path = "/callback"
		case "encoded":
			r.URL.RawPath = "/auth/%63allback"
		case "duplicate":
			r.URL.RawQuery += "&state=expected"
		case "state":
			r.URL.RawQuery = "state=wrong"
		}
		if _, ok := a.ClaimCallback(r); ok {
			t.Fatalf("accepted %s", attack)
		}
	}
	if m.exchanges.Load() != 0 {
		t.Fatal("unexpected exchange")
	}
}

func TestPersonalOAuthOIDCHostAndLifetime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "host")
	var wg sync.WaitGroup
	ids := make(chan string, 32)
	for range 32 {
		wg.Go(func() {
			id, err := LoadOrCreateHostID(path)
			if err != nil {
				t.Error(err)
			}
			ids <- id
		})
	}
	wg.Wait()
	close(ids)
	id, err := LoadOrCreateHostID(path)
	if err != nil || !personalHostValid(id) {
		t.Fatal("host persistence")
	}
	for other := range ids {
		if other != id {
			t.Fatal("host mismatch")
		}
	}
	if err = os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadOrCreateHostID(path); err == nil {
		t.Fatal("silent host replacement")
	}
	m := personalOIDCFixture(t)
	target := PersonalAuthorizationTarget{Owner: "owner", HostID: id}
	occupied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	for _, mode := range []string{"cancel", "open-error", "timeout"} {
		var address string
		ctx, cancel := context.WithCancel(t.Context())
		if mode == "timeout" {
			m.client.loginTimeout = 80 * time.Millisecond
		}
		_, err = m.client.BeginAuthorization(ctx, target, func(raw string) error {
			u, _ := url.Parse(raw)
			callback, _ := url.Parse(u.Query().Get("redirect_uri"))
			address = callback.Host
			if address == occupied.Addr().String() || callback.Hostname() != "127.0.0.1" {
				t.Error("unsafe listener")
			}
			if mode == "cancel" {
				cancel()
			}
			if mode == "open-error" {
				return errors.New("demo-code")
			}
			return nil
		})
		cancel()
		if err == nil || strings.Contains(err.Error(), "demo-code") || (mode == "timeout" && !errors.Is(err, context.DeadlineExceeded)) ||
			(mode == "cancel" && !errors.Is(err, context.Canceled)) {
			t.Errorf("bad %s result %v", mode, err)
		}
		listener, err := net.Listen("tcp4", address)
		if err != nil {
			t.Error("loopback still bound")
		} else {
			listener.Close()
		}
	}
	if m.exchanges.Load() != 0 {
		t.Fatal("exchange after cancellation")
	}
}
