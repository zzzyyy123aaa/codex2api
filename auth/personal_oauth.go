package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/codex2api/database"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

const (
	personalIssuer        = "https://auth.openai.com"
	personalAuthorize     = personalIssuer + "/api/accounts/authorize"
	personalTokenEndpoint = personalIssuer + "/api/accounts/oauth/token"
	personalResource      = "https://api.openai.com/v1"
	personalBootstrap     = "dynamic_agent_client"
	personalCallbackPath  = "/auth/callback"
	personalScopes        = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
)

var (
	errPersonalHost       = errors.New("personal OAuth host ID unavailable")
	errPersonalTarget     = errors.New("invalid personal OAuth authorization target")
	errPersonalCallback   = errors.New("invalid personal OAuth callback")
	ErrPersonalDenied     = errors.New("personal OAuth authorization declined")
	personalClientPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,256}$`)
	personalNoncePattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)
	personalCodePattern   = regexp.MustCompile(`^[\x20-\x7e]+$`) // RFC 6749, Appendix A.11
)

func personalHostValid(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id.Version() == 4 && id.Variant() == uuid.RFC4122 && value == id.URN()
}

func personalClientValid(id string) bool {
	return id != personalBootstrap && personalClientPattern.MatchString(id)
}

// LoadOrCreateHostID stores a public runtime identifier, never a credential.
// Exclusive creation prevents replacement across concurrent first starts.
// A short read while another process is writing is retried, never regenerated.
func LoadOrCreateHostID(path string) (string, error) {
	if os.MkdirAll(filepath.Dir(path), 0700) != nil {
		return "", errPersonalHost
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		id, genErr := uuid.NewRandom()
		if genErr == nil {
			_, genErr = f.WriteString(id.URN() + "\n")
		}
		if genErr == nil {
			genErr = f.Sync()
		}
		if closeErr := f.Close(); genErr != nil || closeErr != nil {
			return "", errPersonalHost
		}
		return id.URN(), nil
	}
	if !errors.Is(err, os.ErrExist) {
		return "", errPersonalHost
	}
	for range 50 {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 64 {
			return "", errPersonalHost
		}
		if info.Size() == 0 {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		b, err := os.ReadFile(path)
		id := strings.TrimSpace(string(b))
		if err != nil || !personalHostValid(id) {
			return "", errPersonalHost
		}
		return id, nil
	}
	return "", errPersonalHost
}

// PersonalAuthorizationTarget comes from the owner-bound ticket, never the browser.
// ClientID alone is allowed only as the pending ID for a fresh invalid_grant retry.
type PersonalAuthorizationTarget struct {
	Owner, HostID, RegistrationID, ClientID, Subject string
	Version                                          int64
	IDTokenHint                                      string `json:"-"`
	Nonce                                            string `json:"-"` // optionally derived from a fresh transfer ticket
	RequestConsent                                   bool
}

func (PersonalAuthorizationTarget) String() string   { return "[private authorization target]" }
func (PersonalAuthorizationTarget) GoString() string { return "[private authorization target]" }

func (target PersonalAuthorizationTarget) valid() bool {
	if strings.TrimSpace(target.Owner) == "" || !personalHostValid(target.HostID) ||
		(target.Nonce != "" && !personalNoncePattern.MatchString(target.Nonce)) ||
		(target.ClientID != "" && !personalClientValid(target.ClientID)) {
		return false
	}
	if target.RegistrationID == "" {
		return target.Version == 0 && target.Subject == "" && target.IDTokenHint == "" && !target.RequestConsent
	}
	return target.Version > 0 && target.ClientID != "" && strings.TrimSpace(target.Subject) != ""
}

// PersonalGrant is process-private. The authorized transfer transport must
// explicitly serialize the selected record, never an entire account store.
type PersonalGrant struct {
	database.PersonalGrant `json:"-"`
	Nonce                  string `json:"-"`
}

func (PersonalGrant) String() string   { return "[private personal authorization]" }
func (PersonalGrant) GoString() string { return "[private personal authorization]" }

type personalCallback struct {
	code, clientID string
	err            error
}

type personalAttempt struct {
	target                PersonalAuthorizationTarget
	state, verifier, host string
	claimed               atomic.Bool
	result                chan personalCallback
}

func (a *personalAttempt) redirectURI() string { return "http://" + a.host + personalCallbackPath }

func (a *personalAttempt) authorizationURL() string {
	config := oauth2.Config{ClientID: a.target.ClientID, Endpoint: oauth2.Endpoint{AuthURL: personalAuthorize},
		RedirectURL: a.redirectURI(), Scopes: strings.Fields(personalScopes)}
	options := []oauth2.AuthCodeOption{
		oauth2.S256ChallengeOption(a.verifier),
		oidc.Nonce(a.target.Nonce),
		oauth2.SetAuthURLParam("ext_agent_host_id", a.target.HostID),
		oauth2.SetAuthURLParam("resource", personalResource),
	}
	if config.ClientID == "" {
		config.ClientID = personalBootstrap
		options = append(options, oauth2.SetAuthURLParam("agent_name_hint", "Codex2API"))
	} else {
		if a.target.IDTokenHint != "" {
			options = append(options, oauth2.SetAuthURLParam("id_token_hint", a.target.IDTokenHint))
		}
		if a.target.RequestConsent {
			options = append(options, oauth2.SetAuthURLParam("prompt", "consent"))
		}
	}
	return config.AuthCodeURL(a.state, options...)
}

// ClaimCallback never consumes a different tab's attempt on bad state.
// A valid state with an OAuth denial is terminal, even if a code also appears.
func (a *personalAttempt) ClaimCallback(r *http.Request) (personalCallback, bool) {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || remote != "127.0.0.1" || r.Method != http.MethodGet || r.Host != a.host ||
		r.URL.IsAbs() || r.URL.Host != "" || r.URL.EscapedPath() != personalCallbackPath || r.Context().Err() != nil {
		return personalCallback{}, false
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return personalCallback{}, false
	}
	for _, v := range q {
		if len(v) != 1 {
			return personalCallback{}, false
		}
	}
	if subtle.ConstantTimeCompare([]byte(a.state), []byte(q.Get("state"))) != 1 || !a.claimed.CompareAndSwap(false, true) {
		return personalCallback{}, false
	}
	if q.Has("error") {
		return personalCallback{err: ErrPersonalDenied}, true
	}
	id := q.Get("client_id")
	if a.target.ClientID != "" && !q.Has("client_id") {
		id = a.target.ClientID
	}
	code := q.Get("code")
	if (q.Has("iss") && q.Get("iss") != personalIssuer) || !personalClientValid(id) ||
		(a.target.ClientID != "" && id != a.target.ClientID) || !personalCodePattern.MatchString(code) || strings.TrimSpace(code) == "" {
		return personalCallback{err: errPersonalCallback}, true
	}
	return personalCallback{clientID: id, code: code}, true
}

func (a *personalAttempt) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	result, claimed := a.ClaimCallback(r)
	if !claimed || result.err != nil {
		w.WriteHeader(http.StatusBadRequest)
	}
	_, _ = io.WriteString(w, "请返回 Codex2API 查看授权结果。可关闭此页。")
	if claimed {
		_ = http.NewResponseController(w).Flush()
		a.result <- result
	}
}

// BeginAuthorization listens only for this one login. The supplied opener must
// launch the system browser without logging the authorization URL or waiting
// for the browser process to exit.
func (p *PersonalOIDC) BeginAuthorization(ctx context.Context, target PersonalAuthorizationTarget, openBrowser func(string) error) (PersonalGrant, error) {
	if p == nil || p.client == nil || !target.valid() || openBrowser == nil {
		return PersonalGrant{}, errPersonalTarget
	}
	ctx, cancel := context.WithTimeout(ctx, p.loginTimeout)
	defer cancel()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return PersonalGrant{}, errors.New("personal OAuth loopback unavailable")
	}
	if target.Nonce == "" {
		target.Nonce = oauth2.GenerateVerifier()
	}
	a := &personalAttempt{target: target, state: oauth2.GenerateVerifier(), verifier: oauth2.GenerateVerifier(), host: ln.Addr().String(), result: make(chan personalCallback, 1)}
	s := &http.Server{Handler: a, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
		MaxHeaderBytes: 32 << 10, ErrorLog: log.New(io.Discard, "", 0), BaseContext: func(net.Listener) context.Context { return ctx }}
	s.SetKeepAlivesEnabled(false)
	stopped := make(chan struct{})
	go func() { _ = s.Serve(ln); close(stopped) }()
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer func() { stop(); _ = s.Close(); <-stopped }()
	if err = ctx.Err(); err != nil {
		return PersonalGrant{}, err
	}
	if openBrowser(a.authorizationURL()) != nil {
		return PersonalGrant{}, errors.New("could not open personal OAuth browser")
	}
	var result personalCallback
	select {
	case <-ctx.Done():
		return PersonalGrant{}, ctx.Err()
	case <-stopped:
		if ctx.Err() != nil {
			return PersonalGrant{}, ctx.Err()
		}
		return PersonalGrant{}, errPersonalCallback
	case result = <-a.result:
	}
	_ = s.Close()
	if result.err != nil {
		return PersonalGrant{}, result.err
	}
	if err = ctx.Err(); err != nil {
		return PersonalGrant{}, err
	}
	return p.ExchangeAndVerify(ctx, a, result)
}
