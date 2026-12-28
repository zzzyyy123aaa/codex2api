package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/codex2api/auth"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Owned by the logical handler, including any outer account changes.
type codexAuthRetry struct {
	used      map[int64]bool
	fenced401 bool
}

func (r *codexAuthRetry) claim(id int64) bool {
	if r.used[id] {
		return false
	}
	if r.used == nil {
		r.used = make(map[int64]bool)
	}
	r.used[id] = true
	return true
}

func expiredCodexBearer(body []byte, expiry time.Time) bool {
	if !gjson.ValidBytes(body) || isMissingScopeUnauthorized(body) || IsDeactivatedWorkspaceError(body) {
		return false
	}
	lower := strings.ToLower(string(body))
	for _, v := range []string{"scope", "revoked", "invalidated", "deactivated", "forbidden", "permission", "invalid_grant", "refresh_token", "disabled", "suspended", "deactivation", "invalid_client", "account_deleted", "workspace_disabled", "insufficient_quota", "access_denied"} {
		if strings.Contains(lower, v) {
			return false
		}
	}
	code := gjson.GetBytes(body, "error.code").String()
	if code == "" {
		code = gjson.GetBytes(body, "code").String()
	}
	switch strings.ToLower(code) {
	case "token_expired", "access_token_expired":
		return true
	case "":
		kind := gjson.GetBytes(body, "error.type").String()
		return !expiry.IsZero() && !expiry.After(time.Now()) && (kind == "authentication_error" || kind == "unauthorized")
	}
	return false
}

func (r *codexAuthRetry) execute(c *gin.Context, ctx context.Context, s *auth.Store, a *auth.Account, key int64, filter auth.AccountFilter, ws bool, send func(*auth.CodexCredential) (*http.Response, error)) (*http.Response, error) {
	r.fenced401 = false
	// Keepalive owns the writer while send runs. All state changes, admission
	// checks and writer inspections below run on the handler goroutine.
	dispatch := func(cred *auth.CodexCredential) (*http.Response, error) {
		return executeHTTPWithContinuousRetryKeepalive(ctx, func() (*http.Response, error) { return send(cred) })
	}
	if ws || !s.CodexHTTPRefreshEnabled() || a.IsRelayStyle() {
		return dispatch(nil)
	}
	cred := a.CodexCredential()
	if !cred.Known() || (!cred.CanRefresh && cred.Bearer == "") {
		return dispatch(nil)
	}
	client := c.Request.Context()
	// Recheck routing and budget but do not count this request's scope lease twice.
	filter = daybreakAccountFilter(c, filter)
	gate := scopeBudgetGateFromContext(c)
	wait := func(old auth.CodexCredential) (auth.CodexCredential, error) {
		releaseQuotaSelection(ctx)
		if !r.claim(old.Stamp.ID) || client.Err() != nil || ctx.Err() != nil {
			return auth.CodexCredential{}, auth.ErrCodexWait
		}
		budget := 10 * time.Second
		if QuotaEnforced(ctx) {
			f := quotaDemandFrom(ctx).flow
			budget = min(budget, time.Until(f.deadline))
			if budget <= 0 || f.cancelled() || f.sealed.Load() {
				return auth.CodexCredential{}, auth.ErrCodexWait
			}
		}
		deadline, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		stop := context.AfterFunc(client, cancel)
		defer stop()
		next, err := s.WaitForFreshCodex(deadline, a, old)
		if err != nil || gate.blocks(a) || !s.CodexCanResume(deadline, a, next, key, filter) || client.Err() != nil || deadline.Err() != nil {
			return auth.CodexCredential{}, auth.ErrCodexWait
		}
		return next, nil
	}
	if s.NeedsCodexWait(a, cred) {
		next, err := wait(cred)
		if err != nil {
			return nil, err
		}
		cred = next
	}
	for {
		sent := cred
		resp, err := dispatch(&sent)
		if err != nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			return resp, err
		}
		body, readErr := readUpstreamErrorBody(ctx, resp.Body)
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		if readErr != nil {
			return nil, auth.ErrCodexWait
		}
		if client.Err() != nil || ctx.Err() != nil || c.Writer.Written() {
			resp.Body.Close()
			return nil, auth.ErrCodexWait
		}
		// Existing usage-limit handling takes precedence even on a 401.
		if IsUsageLimitReachedError(body) {
			if a.CodexCredential().Stamp != sent.Stamp {
				resp.Body.Close()
				return nil, auth.ErrCodexWait
			}
			return resp, nil
		}
		canReplay := s.CodexHTTPReplayEnabled() && !r.used[sent.Stamp.ID] && len(body) < maxUpstreamErrorBodyBytes && expiredCodexBearer(body, sent.Expiry)
		if !canReplay {
			if !isMissingScopeUnauthorized(body) && !strings.Contains(strings.ToLower(string(body)), "missing_scope") {
				if !s.RecordCodexUnauthorizedIfCurrent(a, sent) {
					// A stale response must not unbind or exclude the replacement.
					resp.Body.Close()
					return nil, auth.ErrCodexWait
				}
			}
			r.fenced401 = true
			return resp, nil
		}
		resp.Body.Close()
		next, err := wait(sent)
		if err != nil || c.Writer.Written() {
			return nil, auth.ErrCodexWait
		}
		cred = next
	}
}

type codexSelectionDeadline struct{}

// Warm just one authorized route. Pinned requests and bound continuations
// never warm a different account. Selection still owns all slot acquisition.
func (r *codexAuthRetry) warm(c *gin.Context, h *Handler, pin *pinnedAccountDispatch, affinity string, key int64, filter auth.AccountFilter, policy auth.DispatchPolicy) bool {
	s := h.store
	if s == nil || !s.CodexPreflightEnabled() || policy != auth.DispatchPolicyStandard || h.shouldUseWebsocketForHTTP() {
		return true
	}
	target, _ := s.SessionAffinityAccountID(affinity)
	if pin != nil {
		filter = scopeBudgetGateFromContext(c).filter(filter)
		target = pin.accountID
	}
	deadline := time.Now().Add(accountSelectionTimeout)
	a := s.CodexWarmCandidate(key, target, filter)
	if a == nil {
		return true
	}
	ctx := c.Request.Context()
	old := a.CodexCredential()
	if !s.NeedsCodexWait(a, old) && old.Bearer != "" && !a.NeedsRefresh() {
		return true
	}
	if !r.claim(a.ID()) {
		return false
	}
	next, err := s.WaitForFreshCodex(ctx, a, old)
	if err != nil || !s.CodexCanResume(ctx, a, next, key, filter) {
		if ctx.Err() == nil {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"code": "codex_auth_unavailable", "message": auth.ErrCodexWait.Error()}})
		}
		return false
	}
	c.Request = c.Request.WithContext(context.WithValue(ctx, codexSelectionDeadline{}, deadline))
	return true
}

// Recovery failures have already been classified by the shared task. They
// must never flow into transport failure accounting or another auth retry.
func stopCodexAuthWait(c *gin.Context, s *auth.Store, a *auth.Account, err error, chat bool) bool {
	if !errors.Is(err, auth.ErrCodexWait) {
		return false
	}
	s.Release(a)
	if c.Request.Context().Err() != nil {
		return true
	}
	if c.Writer.Written() {
		if chat {
			writeCommittedChatRetryError(c, err.Error())
		} else {
			writeCommittedResponsesRetryError(c, err.Error())
		}
	} else {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"code": "codex_auth_unavailable", "message": err.Error()}})
	}
	return true
}
