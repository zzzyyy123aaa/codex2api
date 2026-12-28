package admin

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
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
	"github.com/codex2api/database"
	"github.com/codex2api/internal/personalipc"
	"github.com/codex2api/internal/personaltest"
	"github.com/google/uuid"
)

// Ephemeral leaves, pinned independently by each side. Never touch the OS
// trust store, real owner files, or external HTTP endpoints.
func personalLeaf(t *testing.T, usage x509.ExtKeyUsage) ([]byte, []byte) {
	t.Helper()
	return customPersonalLeaf(t, usage, func(*x509.Certificate) {})
}

func customPersonalLeaf(t *testing.T, usage x509.ExtKeyUsage, customize func(*x509.Certificate)) ([]byte, []byte) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "local-test"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	customize(tmpl)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: secret})
}

type personalAdminFixture struct {
	mgr      *personalManager
	verifies atomic.Int32
	revokes  atomic.Int32
	revoking func()
	mu       sync.Mutex
	entries  []string
}

func (f *personalAdminFixture) Refresh(context.Context, database.PersonalGrant) (database.PersonalGrant, error) {
	return database.PersonalGrant{}, errors.New("unexpected renewal")
}
func (f *personalAdminFixture) Revoke(context.Context, string, string) error {
	f.revokes.Add(1)
	if f.revoking != nil {
		f.revoking()
	}
	return auth.ErrPersonalRevocation
}
func (f *personalAdminFixture) logText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.entries, "\n")
}

func personalOwnerServer(t *testing.T, enabled bool) *personalAdminFixture {
	t.Helper()
	dir := t.TempDir()
	for role, use := range map[string]x509.ExtKeyUsage{"OWNER": x509.ExtKeyUsageClientAuth, "TLS": x509.ExtKeyUsageServerAuth} {
		cert, key := personalLeaf(t, use)
		for name, content := range map[string][]byte{role + "_CERT": cert, role + "_KEY": key} {
			file := filepath.Join(dir, name)
			if err := os.WriteFile(file, content, 0600); err != nil {
				t.Fatal(err)
			}
			if err := personaltest.Restrict(file); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PERSONAL_OAUTH_"+name, file)
		}
	}
	cfg, err := personalipc.TLSConfig(true)
	if err != nil {
		t.Fatal(err)
	}
	db := newTestAdminDB(t)
	keys := database.PersonalKeys{Current: "k", Keys: map[string][]byte{"k": []byte(strings.Repeat("x", 32))}, Fingerprint: []byte(strings.Repeat("y", 32))}
	v, err := database.NewPersonalVault(t.Context(), db, "owner", "local", uuid.New().URN(), keys)
	if err != nil {
		t.Fatal(err)
	}
	tc := cache.NewMemory(2)
	t.Cleanup(func() { tc.Close() })
	f := &personalAdminFixture{}
	sessions, err := auth.NewPersonalSessions(t.Context(), v, tc, f, enabled)
	if err != nil {
		t.Fatal(err)
	}
	m := &personalManager{enabled: enabled, vault: v, sessions: sessions, cache: tc,
		verify: func(_ context.Context, g auth.PersonalGrant) error {
			f.verifies.Add(1)
			if g.Nonce == "" || g.Nonce != g.IDToken {
				return auth.ErrPersonalIdentity
			}
			return nil
		},
		audit: func(action, id, result string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.entries = append(f.entries, action+" "+id+" "+result)
		},
	}
	f.mgr = m
	srv := httptest.NewUnstartedServer(m)
	m.addr = srv.Listener.Addr().String()
	if !strings.HasPrefix(m.addr, "127.0.0.1:") {
		srv.Close()
		t.Fatal("test must use IPv4 loopback")
	}
	t.Setenv("PERSONAL_OAUTH_ADDR", m.addr)
	srv.TLS = cfg
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return f
}

func TestPersonalOAuthOwnerEntryDefaultOff(t *testing.T) {
	t.Setenv("PERSONAL_OAUTH_ENABLED", "")
	t.Setenv("PERSONAL_OAUTH_CLEANUP_ONLY", "")
	t.Setenv("PERSONAL_OAUTH_ADDR", "0.0.0.0:1234")
	t.Setenv("PERSONAL_OAUTH_OWNER_CERT", "")
	t.Setenv("CODEX_PROVIDER_ROUTING", "observe")
	t.Setenv("PERSONAL_OAUTH_TLS_CERT", "")
	h := &Handler{}
	if stopped, err := h.StartPersonalOAuth(t.Context()); err != nil || stopped != nil {
		t.Fatal("disabled manager accessed private config")
	}
	t.Setenv("PERSONAL_OAUTH_ENABLED", "true")
	for _, addr := range []string{"0.0.0.0:1234", "[::]:1234", "localhost:1234", "127.0.0.1:0", "127.0.0.1:65536", "[127.0.0.1]:1234"} {
		t.Setenv("PERSONAL_OAUTH_ADDR", addr)
		if _, err := personalipc.Address(); err == nil {
			t.Fatal("untrusted listener address accepted")
		}
	}
	t.Setenv("PERSONAL_OAUTH_ADDR", "127.0.0.1:45678")
	if stopped, err := h.StartPersonalOAuth(t.Context()); stopped != nil || !errors.Is(err, personalipc.ErrChannel) {
		t.Fatal("missing independent owner accepted")
	}
	t.Setenv("PERSONAL_OAUTH_CLEANUP_ONLY", "true")
	if stopped, err := h.StartPersonalOAuth(t.Context()); stopped != nil || !errors.Is(err, personalipc.ErrChannel) {
		t.Fatal("conflicting modes accepted")
	}
}

func TestPersonalOAuthOwnerMutualTLSAndCSRF(t *testing.T) {
	f := personalOwnerServer(t, true)
	cfg, err := personalipc.TLSConfig(false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.InsecureSkipVerify || cfg.MinVersion < tls.VersionTLS13 || cfg.VerifyConnection == nil {
		t.Fatal("missing peer verification")
	}
	url := "https://" + f.mgr.addr
	csrf := uuid.Must(uuid.NewV7()).String()
	request := func(conf *tls.Config, token string, change func(*http.Request), want int) {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+personalipc.Path, strings.NewReader(`{"Action":"list"}`))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Origin", url)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Personal-CSRF", token)
		r.Header.Set("X-Admin-Key", "mock-admin")
		r.Header.Set("Authorization", "Bearer mock-downstream")
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		if change != nil {
			change(r)
		}
		tr := &http.Transport{TLSClientConfig: conf, DisableKeepAlives: true}
		client := http.Client{Transport: tr, Timeout: 5 * time.Second}
		res, err := client.Do(r)
		if res != nil {
			defer res.Body.Close()
		}
		if want == 0 {
			if err == nil || res != nil {
				t.Fatal("untrusted peer reached the HTTP handler")
			}
			return
		}
		if err != nil || res.StatusCode != want || res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("owner request status mismatch, want %d", want)
		}
	}
	noCert := cfg.Clone()
	noCert.Certificates = nil
	request(noCert, csrf, nil, 0)
	other := cfg.Clone()
	cert, key := personalLeaf(t, x509.ExtKeyUsageClientAuth)
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	other.Certificates = []tls.Certificate{pair}
	request(other, csrf, nil, 0)
	wrongServer := cfg.Clone()
	wrongServer.RootCAs = x509.NewCertPool()
	request(wrongServer, csrf, nil, 0)
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Origin", "https://other.invalid") },
		func(r *http.Request) { r.Header.Add("Origin", url) },
		func(r *http.Request) { r.Header.Add("X-Personal-CSRF", csrf) },
		func(r *http.Request) { r.Header.Del("X-Personal-CSRF") },
		func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
		func(r *http.Request) { r.Header.Add("Content-Type", "application/json") },
		func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") },
		func(r *http.Request) { r.Host = "other.invalid" },
		func(r *http.Request) { r.Method = http.MethodGet },
		func(r *http.Request) { r.URL.RawQuery = "query=forbidden" },
	} {
		request(cfg, csrf, mutate, http.StatusForbidden)
	}
	old := uuid.Must(uuid.NewV7())
	clear(old[:6])
	request(cfg, old.String(), nil, http.StatusForbidden)
	request(cfg, uuid.MustParse(csrf).URN(), nil, http.StatusForbidden)
	request(cfg, uuid.NewString(), nil, http.StatusForbidden)
	if f.logText() != "" {
		t.Fatal("untrusted request reached owner actions")
	}
	request(cfg, csrf, nil, http.StatusOK)
	request(cfg, csrf, nil, http.StatusForbidden)
	if f.logText() != "list - ok" {
		t.Fatal("CSRF replay or audit leak")
	}
}

func TestPersonalOAuthOwnerRejectsInvalidLeavesBeforeStartup(t *testing.T) {
	personalOwnerServer(t, true)
	for _, tc := range []struct {
		name, role string
		change     func(*x509.Certificate)
	}{
		{"missing_client_role", "OWNER", func(c *x509.Certificate) { c.ExtKeyUsage = nil }},
		{"unrestricted_role", "OWNER", func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageAny} }},
		{"wrong_role", "TLS", func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} }},
		{"expired", "OWNER", func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Second) }},
		{"wrong_server_ip", "TLS", func(c *x509.Certificate) { c.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 2)} }},
		{"cannot_sign", "TLS", func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageKeyEncipherment }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := x509.ExtKeyUsageClientAuth
			if tc.role == "TLS" {
				usage = x509.ExtKeyUsageServerAuth
			}
			cert, key := customPersonalLeaf(t, usage, tc.change)
			for suffix, data := range map[string][]byte{"_CERT": cert, "_KEY": key} {
				name := "PERSONAL_OAUTH_" + tc.role + suffix
				file := filepath.Join(t.TempDir(), name)
				if os.WriteFile(file, data, 0600) != nil || personaltest.Restrict(file) != nil {
					t.Fatal("temporary leaf fixture")
				}
				t.Setenv(name, file)
			}
			for _, server := range []bool{false, true} {
				if cfg, err := personalipc.TLSConfig(server); cfg != nil || !errors.Is(err, personalipc.ErrChannel) {
					t.Fatal("malformed owner or server leaf accepted")
				}
			}
		})
	}
}

func TestPersonalOAuthOwnerShutdownDrainsRevocation(t *testing.T) {
	f := personalOwnerServer(t, false)
	m := *f.mgr
	v := m.vault
	ticket, err := v.BeginTransfer(t.Context(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := v.CommitTransfer(t.Context(), ticket, "test", personalAdminGrant(ticket))
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	f.revoking = func() {
		close(entered)
		select {
		case <-release:
		case <-t.Context().Done():
		}
	}
	cfg, err := personalipc.TLSConfig(true)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m.addr = raw.Addr().String()
	t.Setenv("PERSONAL_OAUTH_ADDR", m.addr)
	life, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := m.serve(life, cancel, tls.NewListener(raw, cfg))
	result := make(chan error, 1)
	go func() {
		_, err := personalipc.Call(t.Context(), personalipc.Request{Action: "signout", RegistrationID: receipt.RegistrationID, Version: receipt.Version})
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatal("signout did not reach the mock issuer", err)
	case <-time.After(5 * time.Second):
		t.Fatal("signout blocked")
	}
	cancel()
	select {
	case <-done:
		t.Fatal("private server returned before fenced sign-out completed")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("private server did not shut down")
	}
	if err := <-result; err != nil {
		t.Fatal("in-flight revocation lost its response", err)
	}
	s, err := v.Session(t.Context(), receipt.RegistrationID)
	if err != nil || s.State != database.PersonalSignedOut || s.RefreshToken != "" || f.revokes.Load() != 1 {
		t.Fatal("drain did not finish credential cleanup")
	}
}

func personalAdminCall(t *testing.T, in personalipc.Request) personalipc.Reply {
	t.Helper()
	reply, err := personalipc.Call(t.Context(), in)
	if err != nil {
		t.Fatalf("private action %s failed: %v", in.Action, err)
	}
	return reply
}
func personalAdminDenied(t *testing.T, in personalipc.Request) {
	t.Helper()
	if _, err := personalipc.Call(t.Context(), in); !errors.Is(err, personalipc.ErrChannel) {
		t.Fatal("management request should have failed closed")
	}
}
func personalAdminGrant(ticket database.PersonalTicket) database.PersonalGrant {
	return database.PersonalGrant{Issuer: "https://auth.openai.com", ClientID: uuid.NewString(), Subject: "private-subject", AccessToken: uuid.NewString(), RefreshToken: uuid.NewString(), IDToken: personalipc.Nonce(ticket), Scope: "openid resource.invoke chatgpt.tokens.use.direct", ExpiresAt: time.Now().Add(time.Hour)}
}

func TestPersonalOAuthOwnerTransferAndLifecycle(t *testing.T) {
	f := personalOwnerServer(t, true)
	begin := personalipc.Request{Action: "begin"}
	ticket := personalAdminCall(t, begin).Ticket
	if ticket == nil || ticket.Secret == "" {
		t.Fatal("missing private transfer capability")
	}
	g := personalAdminGrant(*ticket)
	commit := personalipc.Request{Action: "commit", Ticket: ticket, Grant: &g, Label: "private-label"}
	for _, change := range []func(*database.PersonalTicket){
		func(x *database.PersonalTicket) { x.Owner = "wrong" },
		func(x *database.PersonalTicket) { x.HostID = uuid.New().URN() },
		func(x *database.PersonalTicket) { x.Secret = uuid.NewString() },
		func(x *database.PersonalTicket) { x.Version++ },
	} {
		copy := *ticket
		change(&copy)
		altered := commit
		altered.Ticket = &copy
		personalAdminDenied(t, altered)
	}
	if f.verifies.Load() != 0 {
		t.Fatal("invalid ticket reached OIDC verifier")
	}
	bad := g
	bad.IDToken = uuid.NewString()
	personalAdminDenied(t, personalipc.Request{Action: "commit", Ticket: ticket, Grant: &bad})
	if f.verifies.Load() != 1 || len(personalAdminCall(t, personalipc.Request{Action: "list"}).Accounts) != 0 {
		t.Fatal("unverified grant saved")
	}
	receipt := personalAdminCall(t, commit).Receipt
	if receipt == nil || receipt.Status != "committed" || receipt.RegistrationID == "" {
		t.Fatal("no receipt")
	}
	if replay := personalAdminCall(t, commit).Receipt; replay == nil || *replay != *receipt || f.verifies.Load() != 2 {
		t.Fatal("replay exchanged credentials")
	}
	status := personalAdminCall(t, personalipc.Request{Action: "status", TransferID: ticket.ID}).Receipt
	if status == nil || *status != *receipt {
		t.Fatal("lost transfer receipt")
	}
	reauth := personalAdminCall(t, personalipc.Request{Action: "begin", RegistrationID: receipt.RegistrationID, Version: receipt.Version})
	if reauth.Ticket == nil || reauth.Subject != g.Subject || reauth.ClientID != g.ClientID {
		t.Fatal("reauthorization lost identity binding")
	}
	cancelled := personalAdminCall(t, personalipc.Request{Action: "cancel", TransferID: reauth.Ticket.ID}).Receipt
	if cancelled == nil || cancelled.Status != "cancelled" {
		t.Fatal("missing cancellation receipt")
	}
	personalAdminDenied(t, personalipc.Request{Action: "commit", Ticket: reauth.Ticket, Grant: &g})
	if f.verifies.Load() != 2 {
		t.Fatal("cancelled ticket reached verifier")
	}
	list := personalipc.Request{Action: "list"}
	first := personalAdminCall(t, list)
	if len(first.Accounts) != 1 || first.Accounts[0].Selected || first.Accounts[0].State != database.PersonalActive {
		t.Fatal("implicit selection or inactive grant")
	}
	choose := personalipc.Request{Action: "select", RegistrationID: receipt.RegistrationID, Version: receipt.Version, SelectionVersion: first.Accounts[0].SelectionVersion}
	personalAdminCall(t, choose)
	personalAdminDenied(t, choose)
	second := personalAdminCall(t, list)
	if !second.Accounts[0].Selected || second.Accounts[0].SelectionVersion == choose.SelectionVersion {
		t.Fatal("selection not versioned")
	}
	personalAdminDenied(t, personalipc.Request{Action: g.AccessToken, RegistrationID: g.IDToken})
	personalAdminDenied(t, personalipc.Request{Action: "list", RegistrationID: g.RefreshToken})
	personalAdminDenied(t, personalipc.Request{Action: "cancel", TransferID: ticket.ID, RegistrationID: g.AccessToken})
	personalAdminDenied(t, personalipc.Request{Action: "begin", TransferID: ticket.ID})
	personalAdminDenied(t, personalipc.Request{Action: "commit", Ticket: ticket, Grant: &g, RegistrationID: receipt.RegistrationID})
	personalAdminDenied(t, personalipc.Request{Action: "list", Grant: &g})
	for _, msg := range []personalipc.Reply{first, second, {Receipt: receipt}} {
		data, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		for _, sensitive := range []string{g.AccessToken, g.RefreshToken, g.IDToken, g.Subject, g.ClientID, ticket.Secret, "mock-admin", "mock-downstream"} {
			if strings.Contains(string(data), sensitive) || strings.Contains(f.logText(), sensitive) {
				t.Fatal("sensitive data in audit or public projection")
			}
		}
	}
	if strings.Contains(f.logText(), commit.Label) || !strings.Contains(f.logText(), "invalid - denied") {
		t.Fatal("unsafe audit fields")
	}
	restrictedTicket := personalAdminCall(t, begin).Ticket
	restricted := personalAdminGrant(*restrictedTicket)
	restricted.Scope = "openid profile"
	limited := personalAdminCall(t, personalipc.Request{Action: "commit", Ticket: restrictedTicket, Grant: &restricted}).Receipt
	found := false
	for _, a := range personalAdminCall(t, list).Accounts {
		if a.ID != limited.RegistrationID {
			continue
		}
		if a.State != database.PersonalRestricted || a.Selected || a.Reason != "已登录，未授权使用订阅" {
			t.Fatal("restricted scope not explained")
		}
		personalAdminDenied(t, personalipc.Request{Action: "select", RegistrationID: a.ID, Version: a.Version, SelectionVersion: a.SelectionVersion})
		found = true
	}
	if !found {
		t.Fatal("restricted sign-in lost")
	}
	personalAdminCall(t, personalipc.Request{Action: "disable", RegistrationID: receipt.RegistrationID, Version: receipt.Version})
	leave := personalipc.Request{Action: "signout", RegistrationID: receipt.RegistrationID, Version: receipt.Version}
	personalAdminDenied(t, leave)
	stopped, err := f.mgr.vault.Session(t.Context(), receipt.RegistrationID)
	if err != nil || stopped.Selected || stopped.State != database.PersonalDisabled {
		t.Fatal("disable did not fence usage")
	}
	leave.Version = stopped.Version
	if !strings.Contains(personalAdminCall(t, leave).Notice, "远端撤销未确认") || f.revokes.Load() != 1 {
		t.Fatal("uncertain revocation presented as success")
	}
	signedOut, err := f.mgr.vault.Session(t.Context(), receipt.RegistrationID)
	if err != nil || signedOut.State != database.PersonalSignedOut || signedOut.AccessToken != "" || signedOut.RefreshToken != "" || signedOut.IDToken != "" || signedOut.ClientID != g.ClientID {
		t.Fatal("sign-out cleanup failed")
	}
}

func TestPersonalOAuthOwnerCleanupOnly(t *testing.T) {
	f := personalOwnerServer(t, false)
	v := f.mgr.vault
	ticket, err := v.BeginTransfer(t.Context(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	g := personalAdminGrant(ticket)
	receipt, err := v.CommitTransfer(t.Context(), ticket, "test", g)
	if err != nil {
		t.Fatal(err)
	}
	personalAdminDenied(t, personalipc.Request{Action: "begin"})
	personalAdminDenied(t, personalipc.Request{Action: "commit", Ticket: &ticket, Grant: &g})
	personalAdminDenied(t, personalipc.Request{Action: "select", RegistrationID: receipt.RegistrationID, Version: receipt.Version})
	if f.verifies.Load() != 0 || len(personalAdminCall(t, personalipc.Request{Action: "list"}).Accounts) != 1 {
		t.Fatal("cleanup-only boundary lost")
	}
	personalAdminCall(t, personalipc.Request{Action: "signout", RegistrationID: receipt.RegistrationID, Version: receipt.Version})
	if f.revokes.Load() != 1 {
		t.Fatal("cleanup did not attempt revoke")
	}
}

func TestPersonalOAuthOwnerDecodeBounds(t *testing.T) {
	for _, body := range []string{
		`{"unknown":true}`, `{"Action":"list"}{}`, `null`, "{\"Action\":\"\xff\"}",
		`{"Action":"list","Action":"select"}`,
		`{"Action":"list","act\u0069on":"signout"}`,
		`{"Ticket":{"Owner":"one","owner":"two"}}`,
		`{"Ticket":{"Owner":"one"},"Tic\u212aet":{"Owner":"two"}}`,
		strings.Repeat(" ", personalipc.Limit) + `{}`,
	} {
		if !errors.Is(personalipc.Decode(strings.NewReader(body), new(personalipc.Request)), personalipc.ErrChannel) {
			t.Fatal("unexpected private request shape accepted")
		}
	}
}
