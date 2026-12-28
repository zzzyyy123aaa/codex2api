package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/database"
)

func TestPersonalOAuthOIDCIdentityAndTransfer(t *testing.T) {
	m := personalOIDCFixture(t)
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	nonce := strings.Repeat("n", 43)
	base := m.credentials("selected", "owner", nonce, personalScopes)
	grant := PersonalGrant{Nonce: nonce, PersonalGrant: database.PersonalGrant{
		Issuer: personalIssuer, ClientID: "selected", Subject: "owner", Scope: personalScopes, ExpiresAt: m.now.Add(time.Hour),
		AccessToken: base["access_token"].(string), IDToken: base["id_token"].(string), RefreshToken: "demo-renewal",
	}}
	if err = m.client.VerifyGrant(t.Context(), grant); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sig", "iss", "aud", "azp", "nonce", "future", "expire", "sub", "empty", "at-hash", "scope", "access-sig", "access-expiry", "access-owner", "changed-id", "cross-host-jwks", "discovery", "alg", "wrong-ticket"} {
		t.Run(name, func(t *testing.T) {
			g := grant
			payload := m.claims(g.ClientID, g.Subject, nonce)
			key := m.key
			switch name {
			case "sig":
				key = otherKey
			case "iss":
				payload["iss"] = "https://untrusted.invalid"
			case "aud":
				payload["aud"] = "someone-else"
			case "azp":
				payload["azp"] = "someone-else"
			case "nonce":
				payload["nonce"] = "another"
			case "future":
				payload["iat"] = m.now.Unix() + 400
			case "expire":
				payload["exp"] = m.now.Unix() - 1
			case "sub":
				payload["sub"] = "other-owner"
			case "empty":
				payload["sub"] = ""
			case "at-hash":
				payload["at_hash"] = "invalid"
			case "scope":
				g.Scope += " other.permission"
			case "access-sig":
				g.AccessToken = "invalid"
			case "access-expiry":
				g.ExpiresAt = g.ExpiresAt.Add(time.Second)
			case "access-owner":
				g.AccessToken = m.credentials("selected", "other", nonce, personalScopes)["access_token"].(string)
			case "changed-id":
				g.ClientID = "other"
			case "wrong-ticket":
				g.Nonce = strings.Repeat("f", 43)
			case "cross-host-jwks":
				m.discovery["jwks_uri"] = "https://auth.openai.com@untrusted.invalid/keys"
				defer func() { m.discovery["jwks_uri"] = personalIssuer + "/keys" }()
			case "discovery":
				m.discovery["issuer"] = "https://wrong.invalid"
				defer func() { m.discovery["issuer"] = personalIssuer }()
			case "alg":
				m.discovery["id_token_signing_alg_values_supported"] = []string{"HS256"}
				defer func() { m.discovery["id_token_signing_alg_values_supported"] = []string{"RS256"} }()
			}
			g.IDToken = personalJWT(key, payload)
			if err := m.client.VerifyGrant(t.Context(), g); !errors.Is(err, ErrPersonalIdentity) {
				t.Fatal("accepted untrusted identity")
			}
		})
	}
}

func TestPersonalOAuthOIDCExchangeBinding(t *testing.T) {
	m := personalOIDCFixture(t)
	nonce := strings.Repeat("n", 43)
	attempt := &personalAttempt{target: PersonalAuthorizationTarget{Nonce: nonce}, host: "127.0.0.1:43322", verifier: "test-only"}
	cb := personalCallback{code: "demo-code", clientID: "selected"}
	for _, tc := range []struct {
		name     string
		expected error
	}{
		{"other-client", ErrPersonalIdentity}, {"other-owner", ErrPersonalIdentity}, {"missing-invoke", ErrPersonalIdentity},
		{"duplicate-token", ErrPersonalUncertain}, {"mixed-error", ErrPersonalUncertain},
		{"scope-separator", ErrPersonalIdentity}, {"claim-separator", ErrPersonalIdentity},
		{"identity-only", nil}, {"expiry-bound", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.issue = func(url.Values) (*http.Response, error) {
				reply := m.credentials(cb.clientID, "owner", nonce, personalScopes)
				switch tc.name {
				case "other-client":
					reply["access_token"] = m.credentials("other", "owner", nonce, personalScopes)["access_token"]
				case "other-owner":
					reply["access_token"] = m.credentials(cb.clientID, "other", nonce, personalScopes)["access_token"]
				case "missing-invoke":
					reply["access_token"] = m.credentials(cb.clientID, "owner", nonce, "openid")["access_token"]
				case "scope-separator":
					reply["scope"] = strings.ReplaceAll(personalScopes, " ", "\u00a0")
				case "claim-separator":
					reply["access_token"] = m.credentials(cb.clientID, "owner", nonce, strings.ReplaceAll(personalScopes, " ", "\t"))["access_token"]
				case "identity-only":
					reply["scope"] = "openid profile"
					delete(reply, "access_token")
					delete(reply, "refresh_token")
				case "expiry-bound":
					reply["expires_in"] = 3605 // Exchange latency must not extend the signed lifetime.
				case "duplicate-token":
					data, _ := json.Marshal(reply)
					r := personalReply(200, nil)
					r.Body = io.NopCloser(strings.NewReader(`{"access_token":"duplicate",` + string(data[1:])))
					return r, nil
				case "mixed-error":
					reply["error"] = "invalid_grant"
				}
				return personalReply(200, reply), nil
			}
			got, err := m.client.ExchangeAndVerify(t.Context(), attempt, cb)
			if !errors.Is(err, tc.expected) || (err != nil && got != (PersonalGrant{})) {
				t.Fatalf("unexpected exchange outcome: %v", err)
			}
			if tc.name == "identity-only" && (got.AccessToken != "" || got.Subject != "owner") {
				t.Fatal("lost identity-only grant")
			}
			if tc.name == "expiry-bound" && !got.ExpiresAt.Equal(m.now.Add(time.Hour)) {
				t.Fatal("expiry exceeds signed token lifetime")
			}
		})
	}
}

func TestPersonalOAuthOIDCAmbiguousErrors(t *testing.T) {
	for _, data := range []string{
		`{"error":"server_error","error":"invalid_grant"}`,
		`{"error":{"code":"unavailable","code":"invalid_grant"}}`,
		`{"ERROR":"invalid_grant"}`,
		`{"error":{"CODE":"invalid_grant"}}`,
		`{"error":"invalid_grant","refresh_token":"conflicting-result"}`,
		`{"error":"invalid_client","access_token":"conflicting-result"}`,
	} {
		if !errors.Is(personalTokenError([]byte(data)), ErrPersonalUncertain) {
			t.Error("ambiguous provider response must not invalidate a saved registration")
		}
	}
}

func TestPersonalOAuthOIDCRotation(t *testing.T) {
	m := personalOIDCFixture(t)
	before := database.PersonalGrant{Issuer: personalIssuer, ClientID: "client", Subject: "owner", Scope: personalScopes,
		IDToken: "retained", RefreshToken: "original", EarliestRefreshAt: m.now.Add(time.Minute)}
	if _, err := m.client.Refresh(t.Context(), before); !errors.Is(err, ErrPersonalNotSent) || m.exchanges.Load() != 0 {
		t.Error("refreshed before earliest time")
	}
	m.now = m.now.Add(time.Minute)
	for _, tc := range []struct {
		name     string
		expected error
	}{
		{"rotate", nil}, {"expiry-bound", nil}, {"retain-id", nil}, {"restricted", nil}, {"wrong-sub", ErrPersonalUncertain}, {"reused", ErrPersonalUncertain},
		{"renew-other-access", ErrPersonalUncertain},
		{"truncated", ErrPersonalUncertain}, {"ambiguous", ErrPersonalUncertain}, {"redirect", ErrPersonalUncertain},
		{"invalid_grant", ErrPersonalInvalidGrant}, {"refresh_token_reused", ErrPersonalInvalidGrant},
		{"invalid_client", ErrPersonalInvalidClient}, {"server", ErrPersonalUncertain}, {"too-large", ErrPersonalUncertain},
		{"invalid-schedule", ErrPersonalUncertain}, {"no-expiry", ErrPersonalUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.issue = func(f url.Values) (*http.Response, error) {
				if len(f) != 4 || f.Get("grant_type") != "refresh_token" || f.Get("client_id") != before.ClientID || f.Get("refresh_token") != before.RefreshToken || f.Has("scope") {
					t.Error("wrong rotation form")
				}
				reply := m.credentials(before.ClientID, before.Subject, "", personalScopes)
				reply["earliest_refresh_at"] = m.now.Add(time.Minute * 50).Format(time.RFC3339)
				switch tc.name {
				case "retain-id":
					delete(reply, "id_token")
				case "expiry-bound":
					reply["expires_in"] = 3605
				case "renew-other-access":
					delete(reply, "id_token")
					reply["access_token"] = m.credentials("other", before.Subject, "", personalScopes)["access_token"]
				case "restricted":
					reply["scope"] = "openid profile"
				case "wrong-sub":
					reply["id_token"] = personalJWT(m.key, m.claims(before.ClientID, "else", ""))
				case "reused":
					reply["refresh_token"] = before.RefreshToken
				case "no-expiry":
					delete(reply, "expires_in")
				case "invalid-schedule":
					reply["earliest_refresh_at"] = "invalid"
				case "truncated":
					return personalReply(200, nil), nil
				case "ambiguous":
					return nil, io.ErrUnexpectedEOF
				case "redirect":
					r := personalReply(http.StatusTemporaryRedirect, nil)
					r.Header.Set("Location", "https://untrusted.invalid/token")
					return r, nil
				case "invalid_grant", "invalid_client":
					return personalReply(400, map[string]string{"error": tc.name}), nil
				case "refresh_token_reused":
					return personalReply(401, map[string]any{"error": map[string]string{"code": tc.name}}), nil
				case "server":
					return personalReply(503, map[string]string{"error": "invalid_grant"}), nil
				case "too-large":
					return personalReply(200, strings.Repeat("x", 600<<10)), nil
				}
				return personalReply(200, reply), nil
			}
			n := m.exchanges.Load()
			got, err := m.client.Refresh(t.Context(), before)
			if !errors.Is(err, tc.expected) || m.exchanges.Load() != n+1 {
				t.Fatalf("unexpected result %v", err)
			}
			if err != nil {
				if got != (database.PersonalGrant{}) {
					t.Error("error returned credentials")
				}
				return
			}
			if got.Subject != before.Subject || got.ClientID != before.ClientID || got.RefreshToken != "demo-renewal" ||
				!got.EarliestRefreshAt.Equal(m.now.Add(50*time.Minute)) || !got.ExpiresAt.Equal(m.now.Add(time.Hour)) {
				t.Fatal("missing replacement metadata")
			}
			if (got.IDToken == "retained") != (tc.name == "retain-id") || (got.Scope == "openid profile") != (tc.name == "restricted") {
				t.Error("scope or hint mismatch")
			}
		})
	}
}

func TestPersonalOAuthOIDCRevocation(t *testing.T) {
	m := personalOIDCFixture(t)
	m.revoke = func(f url.Values) (*http.Response, error) {
		if len(f) != 3 || f.Get("client_id") != "client" || f.Get("token") != "mock" || f.Get("token_type_hint") != "refresh_token" {
			t.Error("revocation form")
		}
		switch m.revokes.Load() {
		case 1:
			return nil, io.ErrUnexpectedEOF
		case 2:
			return personalReply(502, nil), nil
		}
		return personalReply(200, nil), nil
	}
	if err := m.client.Revoke(t.Context(), "client", "mock"); err != nil || m.revokes.Load() != 3 {
		t.Fatal("revocation retries")
	}
	for _, status := range []int{200, 400, 503} {
		n := m.revokes.Load()
		m.revoke = func(url.Values) (*http.Response, error) {
			return personalReply(status, map[string]string{"error": "mock-error"}), nil
		}
		if err := m.client.Revoke(t.Context(), "client", "mock"); !errors.Is(err, ErrPersonalRevocation) || !strings.Contains(err.Error(), "ChatGPT settings") {
			t.Fatal("unconfirmed revocation not surfaced")
		}
		expected := int32(1)
		if status >= 500 {
			expected = 3
		}
		if m.revokes.Load() != n+expected {
			t.Fatal("wrong retry count")
		}
	}
	m.revoke = func(url.Values) (*http.Response, error) {
		r := personalReply(200, nil)
		r.Body = io.NopCloser(strings.NewReader(" \n"))
		return r, nil
	}
	if err := m.client.Revoke(t.Context(), "client", "mock"); !errors.Is(err, ErrPersonalRevocation) {
		t.Fatal("non-empty revocation response accepted")
	}
	n := m.revokes.Load()
	m.discovery["revocation_endpoint"] = "https://untrusted.invalid/revoke"
	if err := m.client.Revoke(t.Context(), "client", "mock"); !errors.Is(err, ErrPersonalRevocation) || m.revokes.Load() != n {
		t.Fatal("unsafe revocation target")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.client.Revoke(ctx, "client", "mock"); !errors.Is(err, ErrPersonalRevocation) {
		t.Fatal("revocation after cancellation")
	}
}
