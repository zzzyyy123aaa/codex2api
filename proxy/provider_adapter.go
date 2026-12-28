package proxy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/codex2api/auth"
	"github.com/tidwall/gjson"
)

type providerAttemptKey struct{}

// Only the isolated contract harness supplies a transport. There is no
// fallback to http.DefaultTransport, environment proxy, or the relay pool.
type providerAttempt struct {
	alias      string
	resource   auth.ProviderProfile
	target     auth.ProviderDecision
	transport  http.RoundTripper
	chat       bool
	credential *auth.CodexCredential
	authorize  func() error
	recheck    func() error
}

// The wire slice is the same buffer as req.Body. Reuse it for the send
// snapshot and tool name projection without opening a second body reader.
type preparedProviderRequest struct {
	req   *http.Request
	wire  []byte
	quota *QuotaWire
}

func (a *providerAttempt) BuildRequest(ctx context.Context, account *auth.Account, body []byte) (*http.Request, error) {
	prepared, err := a.prepareRequest(ctx, account, body)
	if err != nil {
		return nil, err
	}
	return prepared.req, nil
}

func (a *providerAttempt) prepareRequest(ctx context.Context, account *auth.Account, body []byte) (*preparedProviderRequest, error) {
	p := a.resource
	if account == nil || a.target.Platform != p.Platform || a.target.Target.Region != p.Region || a.target.Target.Product != p.Product || account.ID() != p.AccountID || a.target.Target.AccountID != p.AccountID || a.target.Target.Version != p.Version || !p.Enabled || auth.ValidateResource(p) != nil {
		return nil, auth.ErrProviderDenied
	}
	url, err := auth.ResolveProviderEndpoint(p, p.Protocol)
	if err != nil {
		return nil, err
	}
	wire, err := providerPayload(body, a.chat, p, a.target.Target.Model)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(wire))
	if err != nil {
		return nil, err
	}
	var secret string
	var quota *QuotaWire
	if p.Platform == "codex" {
		cred := account.CodexCredential()
		if a.credential == nil || a.credential.Stamp != cred.Stamp {
			return nil, auth.ErrProviderDenied
		}
		cred = *a.credential
		if !cred.Expiry.IsZero() && !cred.Expiry.After(time.Now()) {
			return nil, auth.ErrProviderUnavailable
		}
		secret = cred.Bearer
		if d, _ := ctx.Value(quotaDemandKey{}).(*quotaDemand); d != nil {
			account.Mu().RLock()
			quota = CaptureQuotaWireLocked(ctx, account)
			account.Mu().RUnlock()
			quota.ref = auth.QuotaCredentialRef(cred.Stamp)
		}
		if cred.Stamp.Workspace != "" {
			req.Header.Set("ChatGPT-Account-Id", cred.Stamp.Workspace)
		}
	} else {
		account.Mu().RLock()
		if account.UpstreamType == p.Platform {
			secret = account.APIKey
			quota = CaptureQuotaWireLocked(ctx, account)
			if quota != nil {
				quota.ref.Source, quota.ref.Platform = "provider", p.Platform
				quota.ref.Product, quota.ref.BillingScope = p.Product, p.BillingScope
			}
		}
		account.Mu().RUnlock()
	}
	if secret == "" || strings.ContainsAny(secret, " \t\r\n") || strings.HasPrefix(secret, "enc:") {
		return nil, auth.ErrProviderDenied
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	if quota != nil {
		quota.routeVersion, quota.resourceVersion = a.target.Version, p.Version
		quota.target = a.target.Target
		quota.alias = a.alias
		quota.protocol = p.Protocol
		if quota.protocol == "codex" {
			quota.protocol = "responses"
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if gjson.GetBytes(wire, "stream").Bool() {
		req.Header.Set("Accept", "text/event-stream")
	}
	return &preparedProviderRequest{req: req, wire: wire, quota: quota}, nil
}

func (a *providerAttempt) execute(ctx context.Context, account *auth.Account, body []byte) (*http.Response, error) {
	if a.transport == nil || a.authorize == nil {
		return nil, auth.ErrProviderDenied
	}
	prepared, err := a.prepareRequest(ctx, account, body)
	if err != nil {
		return nil, err
	}
	req := prepared.req
	if err = a.authorize(); err != nil {
		req.Body.Close()
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		req.Body.Close()
		return nil, err
	}
	// RoundTrip exactly once. Never follow an upstream Location or forward
	// arbitrary inbound headers (including Authorization and installation ID).
	permit, err := prepared.quota.prepare(ctx, "provider_sim", prepared.wire)
	if err != nil {
		req.Body.Close()
		return nil, err
	}
	defer permit.Abort()
	if permit.Enforced() && a.recheck != nil {
		if err = a.recheck(); err != nil {
			req.Body.Close()
			return nil, err
		}
	}
	send, err := permit.Consume()
	if err != nil {
		req.Body.Close()
		return nil, err
	}
	req = req.WithContext(withQuotaWriteID(req.Context(), send))
	resp, err := a.transport.RoundTrip(req)
	if resp != nil {
		send.ConfirmWrite()
	}
	send.response(resp, err)
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return nil, err
	}
	if resp == nil || resp.Body == nil {
		return nil, auth.ErrProviderUnavailable
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		return nil, auth.ErrProviderDenied
	}
	if a.resource.Protocol == "chat" && resp.StatusCode == 200 {
		if resp.Header == nil {
			resp.Header = make(http.Header)
		}
		adaptGrokProtocolResponse(resp, GrokProtocolResponses, GrokProtocolChatCompletions, a.target.Target.Model, true, prepared.wire)
	}
	return resp, nil
}

type providerFailure struct {
	reason    string
	cooldown  time.Duration
	modelOnly bool
	rejected  bool
}

func classifyProviderError(status int, header http.Header, body []byte) providerFailure {
	reason := "upstream_unknown"
	wait := parseRetryAfterHeader(header.Get("Retry-After"))
	code := strings.ToLower(gjson.GetBytes(body, "error.code").String())
	if code == "" {
		code = strings.ToLower(gjson.GetBytes(body, "error.type").String())
	}
	switch status {
	case 401:
		return providerFailure{"credential_rejected", 0, false, true}
	case 403:
		return providerFailure{"permission_denied", 0, true, true}
	case 429:
		if wait <= 0 {
			wait = time.Minute
		}
		switch code {
		case "insufficient_balance", "balance_exhausted", "billing_hard_limit_reached":
			reason = "balance"
		case "insufficient_quota", "quota_exhausted", "usage_limit_reached":
			reason = "quota"
		case "model_rate_limit", "model_overloaded", "model_capacity":
			return providerFailure{"model_rate", wait, true, true}
		default:
			reason = "rate"
		}
		return providerFailure{reason, wait, false, true}
	default:
		return providerFailure{reason: reason}
	}
}

var errProviderStream = errors.New("provider stream interrupted")
