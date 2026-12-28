package auth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/database"
	"github.com/coreos/go-oidc/v3/oidc"
	// OAuth parameter names are case sensitive. Reject duplicate keys rather
	// than letting a second error field invalidate a saved registration.
	"github.com/go-jose/go-jose/v4/json"
)

var (
	ErrPersonalInvalidGrant  = errors.New("personal OAuth grant unusable")
	ErrPersonalInvalidClient = errors.New("personal OAuth client configuration invalid")
	ErrPersonalNotSent       = errors.New("personal OAuth request not sent")
	ErrPersonalUncertain     = errors.New("personal OAuth outcome unconfirmed")
	ErrPersonalIdentity      = errors.New("personal OAuth identity validation failed")
	ErrPersonalRevocation    = errors.New("remote revocation unconfirmed; disconnect the app in ChatGPT settings")
	// OAuth scope tokens are ASCII and separated by a single SP (RFC 6749
	// section 3.3). An absent scope grants no inference capability.
	personalScopePattern = regexp.MustCompile(`^[\x21\x23-\x5b\x5d-\x7e]+( [\x21\x23-\x5b\x5d-\x7e]+)*$`)
)

func validPersonalScope(scope string) bool {
	return scope == "" || (len(scope) <= 4096 && personalScopePattern.MatchString(scope))
}

// PersonalOIDC is isolated from the existing Codex web backend and its proxy,
// cookie, transport and retry policies. The caller controls the feature gate.
type PersonalOIDC struct {
	client       *http.Client
	now          func() time.Time
	loginTimeout time.Duration
}

// Apply the same origin and body bound to requests made inside the OIDC
// library (especially JWKS downloads) as to the OAuth forms we submit.
type personalTransport struct{ transport http.RoundTripper }

func (t personalTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !personalTrustedEndpoint(r.URL.String()) {
		return nil, ErrPersonalNotSent
	}
	response, err := t.transport.RoundTrip(r)
	if err == nil {
		response.Body = http.MaxBytesReader(nil, response.Body, 512<<10)
	}
	return response, err
}

func NewPersonalOIDC() *PersonalOIDC {
	return &PersonalOIDC{
		client: &http.Client{
			Transport:     personalTransport{&http.Transport{DisableKeepAlives: true, DisableCompression: true, TLSHandshakeTimeout: 10 * time.Second}},
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now: time.Now, loginTimeout: 5 * time.Minute,
	}
}

func personalTrustedEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host == "auth.openai.com" && u.User == nil &&
		u.Path != "" && u.Fragment == "" && u.RawQuery == "" && !u.ForceQuery
}

// No token endpoint response, URL or raw network error escapes this boundary.
// A POST cannot be replayed by net/http, even after a broken connection.
func (p *PersonalOIDC) request(ctx context.Context, endpoint string, form url.Values) (int, []byte, error) {
	if !personalTrustedEndpoint(endpoint) || ctx.Err() != nil {
		return 0, nil, ErrPersonalNotSent
	}
	var body io.Reader
	method := http.MethodGet
	if form != nil {
		body = strings.NewReader(form.Encode())
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, nil, ErrPersonalNotSent
	}
	req.GetBody = nil
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	response, err := p.client.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return 0, nil, ErrPersonalNotSent
		}
		return 0, nil, ErrPersonalUncertain
	}
	defer response.Body.Close()
	const maxBytes = 512 << 10
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return response.StatusCode, nil, ErrPersonalUncertain
	}
	return response.StatusCode, data, nil
}

type personalDiscovery struct {
	Issuer     string   `json:"issuer"`
	JWKS       string   `json:"jwks_uri"`
	Revocation string   `json:"revocation_endpoint"`
	Algorithms []string `json:"id_token_signing_alg_values_supported"`
}

func (p *PersonalOIDC) discovery(ctx context.Context) (personalDiscovery, error) {
	status, data, err := p.request(ctx, personalIssuer+"/.well-known/openid-configuration", nil)
	if err != nil || status >= 500 {
		return personalDiscovery{}, ErrPersonalUncertain
	}
	var doc personalDiscovery
	if status != http.StatusOK || json.Unmarshal(data, &doc) != nil || doc.Issuer != personalIssuer {
		return personalDiscovery{}, ErrPersonalIdentity
	}
	return doc, nil
}

func (p *PersonalOIDC) verify(ctx context.Context, grant *database.PersonalGrant, nonce string, importing bool) (string, error) {
	// Only an exchange for a previously verified registration may omit the
	// returned ID token. A nonce is mandatory for login and transfer.
	if grant.Issuer != personalIssuer || !personalClientValid(grant.ClientID) || !validPersonalScope(grant.Scope) ||
		(grant.IDToken == "" && (nonce != "" || importing || grant.Subject == "" || grant.AccessToken == "")) {
		return "", ErrPersonalIdentity
	}
	doc, err := p.discovery(ctx)
	if err != nil || !personalTrustedEndpoint(doc.JWKS) || !slices.Contains(doc.Algorithms, oidc.RS256) {
		return "", ErrPersonalIdentity
	}
	keys := oidc.NewRemoteKeySet(oidc.ClientContext(ctx, p.client), doc.JWKS)
	verify := func(raw, audience string) (*oidc.IDToken, error) {
		config := &oidc.Config{ClientID: audience, SupportedSigningAlgs: []string{oidc.RS256}, Now: p.now}
		t, err := oidc.NewVerifier(personalIssuer, keys, config).Verify(ctx, raw)
		if err != nil || len(t.Audience) != 1 || strings.TrimSpace(t.Subject) == "" ||
			t.IssuedAt.IsZero() || t.IssuedAt.After(p.now().Add(time.Minute)) || !t.Expiry.After(p.now()) {
			return nil, ErrPersonalIdentity
		}
		return t, nil
	}
	subject := grant.Subject
	if grant.IDToken != "" {
		id, err := verify(grant.IDToken, grant.ClientID)
		if err != nil || (nonce != "" && id.Nonce != nonce) || (subject != "" && subject != id.Subject) {
			return "", ErrPersonalIdentity
		}
		var parties struct {
			AZP string `json:"azp"`
		}
		if id.Claims(&parties) != nil || (parties.AZP != "" && parties.AZP != grant.ClientID) {
			return "", ErrPersonalIdentity
		}
		if id.AccessTokenHash != "" && id.VerifyAccessToken(grant.AccessToken) != nil {
			return "", ErrPersonalIdentity
		}
		subject = id.Subject
	}
	// Bind the bearer before it leaves the login process and independently
	// at the recipient. A valid ID token may lack an at_hash claim.
	if grant.AccessToken != "" {
		at, err := verify(grant.AccessToken, personalResource)
		if err != nil || at.Subject != subject {
			return "", ErrPersonalIdentity
		}
		var claims struct {
			ClientID string `json:"client_id"`
			Scope    string `json:"scope"`
		}
		if at.Claims(&claims) != nil || claims.ClientID != grant.ClientID || !validPersonalScope(claims.Scope) {
			return "", ErrPersonalIdentity
		}
		present := strings.Fields(claims.Scope)
		for _, scope := range strings.Fields(grant.Scope) {
			if !slices.Contains(present, scope) {
				return "", ErrPersonalIdentity
			}
		}
		// expires_in is relative to issuance, not receipt. A transferred
		// record must already respect the signed upper bound.
		if grant.ExpiresAt.After(at.Expiry) {
			if importing {
				return "", ErrPersonalIdentity
			}
			grant.ExpiresAt = at.Expiry.UTC()
		}
	}
	return subject, nil
}

// VerifyGrant independently validates the selected grant at the destination.
// The caller must first bind Nonce and the intended registration to its ticket.
func (p *PersonalOIDC) VerifyGrant(ctx context.Context, grant PersonalGrant) error {
	if !personalNoncePattern.MatchString(grant.Nonce) || grant.Subject == "" {
		return ErrPersonalIdentity
	}
	_, err := p.verify(ctx, &grant.PersonalGrant, grant.Nonce, true)
	return err
}

type personalTokenResult struct {
	Error        json.RawMessage `json:"error"`
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	IDToken      string          `json:"id_token"`
	Scope        string          `json:"scope"`
	TokenType    string          `json:"token_type"`
	ExpiresIn    int64           `json:"expires_in"`
	Earliest     json.RawMessage `json:"earliest_refresh_at"`
}

func personalTokenError(data []byte) error {
	// A response carrying both an error and credentials is ambiguous.
	// Never discard a stored grant based on a contradictory response.
	var response personalTokenResult
	if json.Unmarshal(data, &response) != nil || response.AccessToken != "" || response.RefreshToken != "" || response.IDToken != "" {
		return ErrPersonalUncertain
	}
	var code string
	if json.Unmarshal(response.Error, &code) != nil {
		var nested struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(response.Error, &nested) != nil {
			return ErrPersonalUncertain
		}
		code = nested.Code
	}
	switch code {
	case "invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused":
		return ErrPersonalInvalidGrant
	case "invalid_client":
		return ErrPersonalInvalidClient
	}
	return ErrPersonalUncertain
}

func personalEarliest(raw json.RawMessage) (time.Time, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}, nil
	}
	value := string(raw)
	if raw[0] == '"' {
		if json.Unmarshal(raw, &value) != nil {
			return time.Time{}, ErrPersonalUncertain
		}
		if t, err := time.Parse(time.RFC3339, value); err == nil {
			return t.UTC(), nil
		}
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds < 0 || seconds > 253402300799 {
		return time.Time{}, ErrPersonalUncertain
	}
	return time.Unix(seconds, 0).UTC(), nil
}

func (p *PersonalOIDC) tokens(ctx context.Context, clientID string, form url.Values) (database.PersonalGrant, error) {
	form.Set("resource", personalResource)
	form.Set("client_id", clientID)
	status, data, err := p.request(ctx, personalTokenEndpoint, form)
	if err != nil {
		return database.PersonalGrant{}, err
	}
	if status == 400 || status == 401 || status == 403 {
		return database.PersonalGrant{}, personalTokenError(data)
	}
	var result personalTokenResult
	if status != http.StatusOK || json.Unmarshal(data, &result) != nil || len(result.Error) != 0 ||
		(result.AccessToken != "" && !strings.EqualFold(result.TokenType, "Bearer")) {
		return database.PersonalGrant{}, ErrPersonalUncertain
	}
	earliest, err := personalEarliest(result.Earliest)
	if err != nil {
		return database.PersonalGrant{}, err
	}
	g := database.PersonalGrant{Issuer: personalIssuer, ClientID: clientID, AccessToken: result.AccessToken, RefreshToken: result.RefreshToken,
		IDToken: result.IDToken, Scope: result.Scope, EarliestRefreshAt: earliest}
	// Absence of a usable lifetime never implies an indefinite grant.
	if result.ExpiresIn > 0 && result.ExpiresIn <= 86400 {
		g.ExpiresAt = p.now().Add(time.Duration(result.ExpiresIn) * time.Second).UTC()
	}
	return g, nil
}

func (p *PersonalOIDC) ExchangeAndVerify(ctx context.Context, a *personalAttempt, cb personalCallback) (PersonalGrant, error) {
	g, err := p.tokens(ctx, cb.clientID, url.Values{"grant_type": {"authorization_code"}, "code": {cb.code}, "code_verifier": {a.verifier}, "redirect_uri": {a.redirectURI()}})
	if errors.Is(err, ErrPersonalInvalidGrant) {
		return PersonalGrant{PersonalGrant: database.PersonalGrant{ClientID: cb.clientID}}, err
	}
	if err != nil {
		return PersonalGrant{}, err
	}
	g.Subject = a.target.Subject
	sub, err := p.verify(ctx, &g, a.target.Nonce, false)
	if err != nil {
		return PersonalGrant{}, err
	}
	g.Subject = sub
	return PersonalGrant{PersonalGrant: g, Nonce: a.target.Nonce}, nil
}

// Refresh performs one exchange only. A failed verification after sending
// cannot prove that the old refresh token is safe to consume again.
func (p *PersonalOIDC) Refresh(ctx context.Context, current database.PersonalGrant) (database.PersonalGrant, error) {
	if current.Issuer != personalIssuer || !personalClientValid(current.ClientID) || current.Subject == "" {
		return database.PersonalGrant{}, ErrPersonalInvalidClient
	}
	if current.RefreshToken == "" {
		return database.PersonalGrant{}, ErrPersonalInvalidGrant
	}
	if p.now().Before(current.EarliestRefreshAt) {
		return database.PersonalGrant{}, ErrPersonalNotSent
	}
	g, err := p.tokens(ctx, current.ClientID, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {current.RefreshToken}})
	if err != nil {
		return database.PersonalGrant{}, err
	}
	if g.AccessToken == "" || g.RefreshToken == "" || g.RefreshToken == current.RefreshToken || g.ExpiresAt.IsZero() {
		return database.PersonalGrant{}, ErrPersonalUncertain
	}
	g.Subject = current.Subject
	if _, err = p.verify(ctx, &g, "", false); err != nil {
		return database.PersonalGrant{}, ErrPersonalUncertain
	}
	if g.IDToken == "" {
		g.IDToken = current.IDToken
	}
	return g, nil
}

// Revoke is idempotent. Only an empty HTTP 200 confirms the remote result.
func (p *PersonalOIDC) Revoke(ctx context.Context, clientID, refreshToken string) error {
	if !personalClientValid(clientID) || refreshToken == "" {
		return ErrPersonalRevocation
	}
	form := url.Values{"token": {refreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {clientID}}
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ErrPersonalRevocation
			case <-time.After(time.Duration(attempt) * 150 * time.Millisecond):
			}
		}
		doc, err := p.discovery(ctx)
		if errors.Is(err, ErrPersonalUncertain) {
			continue
		}
		if err != nil || !personalTrustedEndpoint(doc.Revocation) {
			break
		}
		status, data, err := p.request(ctx, doc.Revocation, form)
		if err != nil || status >= 500 {
			continue
		}
		if status == http.StatusOK && len(data) == 0 {
			return nil
		}
		break
	}
	return ErrPersonalRevocation
}
