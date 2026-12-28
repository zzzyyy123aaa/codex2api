package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

var (
	ErrPersonalUnavailable = errors.New("personal OAuth inference unavailable")
	ErrPersonalSelection   = errors.New("personal registration unavailable or changed: select the account and reload its models")
	ErrPersonalCapability  = errors.New("unsupported personal Responses request")
	ErrPersonalInterrupted = errors.New("personal Responses stream ended without completion")
	ErrPersonalUsage       = errors.New("personal usage paused: check ChatGPT Settings > Usage")
	ErrPersonalBackoff     = errors.New("personal Responses temporarily unavailable, try again later")
)

// PersonalCredentialsSource is bound to one verified owner and host. Downstream
// input never chooses the owner, credentials, registration, or billing path.
type PersonalCredentialsSource interface {
	SelectedPersonalSession(context.Context) (database.PersonalSession, error)
}

// The only implementation lives in tests. No network transport, default
// http.Client, provider adapter, inbound headers or retry loop can be installed
// through the admin API, environment variables or legacy proxy handlers.
type personalSimulation interface {
	simulatePersonal(*http.Request) (*http.Response, error)
}

type personalResponses struct {
	controller QuotaController
	observer   *auth.QuotaObserver
	enabled    bool
	source     PersonalCredentialsSource
	mock       personalSimulation
	now        func() time.Time
	mu         sync.Mutex
	current    *PersonalCatalog
	pauses     map[personalRegistration]time.Time
}

type personalRegistration struct{ owner, host, id string }
type personalSelection struct {
	personalRegistration
	version, generation, selection int64
	bearer                         [32]byte
}

type PersonalModel struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
}

// A catalog is also the opaque binding for subsequent requests. A new
// selection, even A -> B -> A, or rotating A's token invalidates the binding.
type PersonalCatalog struct {
	stamp  personalSelection
	models []PersonalModel
}

func (c *PersonalCatalog) Models() []PersonalModel { return slices.Clone(c.models) }

func (p *personalResponses) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *personalResponses) selection(ctx context.Context) (personalSelection, string, error) {
	if err := ctx.Err(); err != nil {
		return personalSelection{}, "", err
	}
	if p == nil || !p.enabled || p.source == nil || p.mock == nil {
		return personalSelection{}, "", ErrPersonalUnavailable
	}
	s, err := p.source.SelectedPersonalSession(ctx)
	if ctx.Err() != nil {
		return personalSelection{}, "", ctx.Err()
	}
	scopes := strings.Split(s.Scope, " ")
	if err != nil || s.Owner == "" || s.HostID == "" || s.RegistrationID == "" || !s.Selected ||
		s.Issuer != "https://auth.openai.com" || s.State != database.PersonalActive || s.Refreshing || s.Uncertain ||
		s.Generation <= 0 || s.Version <= 0 || s.SelectionVersion <= 0 || !s.ExpiresAt.After(p.clock()) ||
		!slices.Contains(scopes, "resource.invoke") || !slices.Contains(scopes, "chatgpt.tokens.use.direct") ||
		s.AccessToken == "" || strings.IndexFunc(s.AccessToken, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
		return personalSelection{}, "", ErrPersonalSelection
	}
	return personalSelection{personalRegistration{s.Owner, s.HostID, s.RegistrationID}, s.Version, s.Generation, s.SelectionVersion, sha256.Sum256([]byte(s.AccessToken))}, s.AccessToken, nil
}

// No implicit expiry for subscription usage holds. A 429 is not evidence
// of account-wide exhaustion or a known reset time. Only the original
// registration is affected, including if it rotates credentials.
func (p *personalResponses) paused(id personalRegistration, catalog *PersonalCatalog) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if catalog != nil && p.current != catalog {
		return ErrPersonalSelection
	}
	if until, ok := p.pauses[id]; ok {
		if until.IsZero() {
			return ErrPersonalUsage
		}
		if p.clock().Before(until) {
			return ErrPersonalBackoff
		}
		delete(p.pauses, id)
	}
	return nil
}

const personalAPI = "https://api.openai.com/v1/"

func (p *personalResponses) send(ctx context.Context, catalog *PersonalCatalog, body []byte) (*http.Response, personalSelection, error) {
	stamp, at, err := p.selection(ctx)
	if err != nil {
		return nil, stamp, err
	}
	if catalog != nil && stamp != catalog.stamp {
		return nil, stamp, ErrPersonalSelection
	}
	var req *http.Request
	if catalog == nil {
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, personalAPI+"models", nil)
	} else {
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, personalAPI+"responses", bytes.NewReader(body))
	}
	if err != nil {
		return nil, stamp, ErrPersonalUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+at)
	if catalog == nil {
		req.Header.Set("Accept", "application/json")
	} else {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		req.GetBody = nil // A private inference POST must never be replayable.
		defer req.Body.Close()
	}
	if err = p.paused(stamp.personalRegistration, catalog); err != nil {
		return nil, stamp, err
	}
	if err = ctx.Err(); err != nil {
		return nil, stamp, err
	}
	var send *QuotaSend
	if catalog != nil && (p.observer != nil || QuotaEnforced(ctx)) {
		if d, _ := ctx.Value(quotaDemandKey{}).(*quotaDemand); d != nil {
			w := QuotaWire{demand: d, plan: "unknown", routeVersion: stamp.selection, ref: database.QuotaRef{
				Source: "personal", RegistrationID: stamp.id, Platform: "codex", Product: "chatgpt_direct", CredentialGeneration: stamp.generation,
			}}
			w.admissionTarget = admissionTarget{owner: stamp.owner, host: stamp.host, version: stamp.version, selection: stamp.selection}
			permit, err := w.prepare(ctx, "personal_sim", body)
			if err != nil {
				return nil, stamp, err
			}
			defer permit.Abort()
			if permit.Enforced() {
				current, _, err := p.selection(ctx)
				if err != nil || current != stamp || p.paused(stamp.personalRegistration, catalog) != nil {
					return nil, stamp, ErrPersonalSelection
				}
			}
			send, err = permit.Consume()
			if err != nil {
				return nil, stamp, err
			}
			req = req.WithContext(withQuotaWriteID(req.Context(), send))
		}
	}
	res, err := p.mock.simulatePersonal(req)
	if res != nil {
		send.ConfirmWrite()
	}
	send.response(res, err)
	if err != nil || res == nil || res.Body == nil {
		if res != nil && res.Body != nil {
			res.Body.Close()
		}
		if ctx.Err() != nil {
			return nil, stamp, ctx.Err()
		}
		return nil, stamp, ErrPersonalUnavailable
	}
	if res.StatusCode != http.StatusOK {
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return nil, stamp, p.failure(stamp, res, "http", raw)
	}
	return res, stamp, nil
}

func (p *personalResponses) ListPersonalModels(ctx context.Context) (*PersonalCatalog, error) {
	res, stamp, err := p.send(ctx, nil, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(body) > limit || !utf8.Valid(body) || !gjson.ValidBytes(body) {
		return nil, ErrPersonalUnavailable
	}
	root := gjson.ParseBytes(body)
	models := root.Get("models")
	if !models.IsArray() || !providerUniqueJSON(root, 0) {
		return nil, ErrPersonalUnavailable
	}
	c := &PersonalCatalog{stamp: stamp}
	seen := map[string]bool{}
	for _, m := range models.Array() {
		if m.Get("visibility").Str != "list" {
			continue
		}
		slug, name := m.Get("slug"), m.Get("display_name")
		if !providerIdentifier(slug) || !providerIdentifier(name) || seen[slug.Str] {
			return nil, ErrPersonalUnavailable
		}
		seen[slug.Str] = true
		c.models = append(c.models, PersonalModel{slug.Str, name.Str})
	}
	// The owner may have selected another registration during model discovery.
	latest, _, err := p.selection(ctx)
	if err != nil {
		return nil, err
	}
	if stamp != latest {
		return nil, ErrPersonalSelection
	}
	p.mu.Lock()
	p.current = c
	p.mu.Unlock()
	return c, nil
}

// PersonalResponseError preserves routing diagnostics without carrying an
// upstream error message, response body or arbitrary transport error.
type PersonalResponseError struct {
	Status                        int
	Shape, Code, Param, RequestID string
	Reason                        error
}

func (e *PersonalResponseError) Error() string { return e.Reason.Error() }
func (e *PersonalResponseError) Unwrap() error { return e.Reason }

// Preserve only known protocol metadata. A printable error code, parameter
// or request ID can still be an upstream echo of a credential.
var (
	personalRequestID = regexp.MustCompile(`^req_[A-Za-z0-9_-]{1,124}$`)
	personalParam     = regexp.MustCompile(`^(model|input|instructions|store|stream|tools|parallel_tool_calls|reasoning)(\[[0-9]+\]|\.(type|role|content|text|name|namespace|tools|description|parameters|strict|call_id|arguments|input|output|effort|summary))*$`)
)

func (p *personalResponses) failure(stamp personalSelection, res *http.Response, event string, data []byte) error {
	e := &PersonalResponseError{Status: res.StatusCode, Shape: event, Reason: ErrPersonalUnavailable}
	if id := res.Header.Get("X-Request-ID"); personalRequestID.MatchString(id) && sha256.Sum256([]byte(id)) != stamp.bearer {
		e.RequestID = id
	}
	if utf8.Valid(data) && gjson.ValidBytes(data) && providerUniqueJSON(gjson.ParseBytes(data), 0) {
		root := gjson.ParseBytes(data)
		if event == "response.failed" {
			root = root.Get("response")
		}
		if detail := root.Get("error"); detail.IsObject() {
			root = detail
			if event == "http" {
				e.Shape = "error"
			}
		} else if event == "http" && root.Get("detail").Exists() {
			e.Shape = "detail"
		}
		switch code := root.Get("code").Str; code {
		case "subscription_sharing_usage_limit_exceeded", "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable",
			"subscription_sharing_invalid_user", "subscription_sharing_user_not_eligible", "subscription_sharing_unsupported_capability", "subscription_sharing_route_not_supported":
			e.Code = code
		}
		if param := root.Get("param").Str; len(param) <= 128 && personalParam.MatchString(param) {
			e.Param = param
		}
	}
	switch {
	case e.Status == 401 || e.Status == 403 || e.Code == "subscription_sharing_invalid_user" || e.Code == "subscription_sharing_user_not_eligible":
		e.Reason = ErrPersonalSelection
		// A late rejection belongs to the exact request identity. It cannot
		// invalidate a newer selection or trigger an automatic auth replay.
		p.mu.Lock()
		if p.current != nil && p.current.stamp == stamp {
			p.current = nil
		}
		p.mu.Unlock()
	case e.Status == 429 || e.Code == "subscription_sharing_usage_limit_exceeded":
		quotaRejection(res, "application_limit", 0)
		e.Reason = ErrPersonalUsage
	case e.Status == 503 || e.Code == "subscription_sharing_usage_unavailable" || e.Code == "subscription_sharing_user_unavailable":
		e.Reason = ErrPersonalBackoff
	case e.Status == 400 || e.Code == "subscription_sharing_unsupported_capability" || e.Code == "subscription_sharing_route_not_supported":
		e.Reason = ErrPersonalCapability
	}
	if e.Reason == ErrPersonalUsage || e.Reason == ErrPersonalBackoff {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.pauses == nil {
			p.pauses = make(map[personalRegistration]time.Time)
		}
		key := stamp.personalRegistration
		if e.Reason == ErrPersonalUsage {
			p.pauses[key] = time.Time{}
		} else if existing, ok := p.pauses[key]; !ok || !existing.IsZero() {
			p.pauses[key] = p.clock().Add(5 * time.Second)
		}
	}
	return e
}

// Only events for the supported text, reasoning and local-tool contract may
// reach the consumer. In particular a response.* prefix is not evidence that
// a frame is safe to forward or that a terminal response actually succeeded.
func personalDeliverableEvent(kind string, v gjson.Result) bool {
	switch kind {
	case "response.created", "response.queued", "response.in_progress", "response.completed",
		"response.output_item.added", "response.output_item.done", "response.content_part.added", "response.content_part.done",
		"response.output_text.delta", "response.output_text.done", "response.output_text.annotation.added",
		"response.refusal.delta", "response.refusal.done", "response.function_call_arguments.delta", "response.function_call_arguments.done",
		"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done",
		"response.reasoning_summary_part.added", "response.reasoning_summary_part.done",
		"response.reasoning_summary_text.delta", "response.reasoning_summary_text.done",
		"response.reasoning_text.delta", "response.reasoning_text.done":
	default:
		return false
	}
	if response := v.Get("response"); response.Exists() && !response.IsObject() {
		return false
	}
	for _, envelope := range []gjson.Result{v, v.Get("response")} {
		if envelope.Get("error").Type != gjson.Null || envelope.Get("detail").Type != gjson.Null || envelope.Get("message").Type != gjson.Null {
			return false
		}
		if status := envelope.Get("status"); status.Exists() {
			if status.Str == "failed" || status.Str == "incomplete" || status.Str == "cancelled" || kind == "response.completed" && status.Str != "completed" {
				return false
			}
		}
	}
	return true
}

// No replay, including after a transient error or an interrupted stream. A
// previously sent stream and any late usage hold stay on its original stamp.
func (p *personalResponses) StreamPersonalResponse(ctx context.Context, catalog *PersonalCatalog, method, path string, body []byte, emit func([]byte) error) (result error) {
	if emit == nil {
		return ErrPersonalCapability
	}
	wire := bytes.Clone(body)
	if err := ValidatePersonalRequest(method, path, wire, catalog); err != nil {
		return err
	}
	if p != nil && p.controller != nil {
		ctx = newQuotaArrival(ctx, p.observer, p.controller, "", "responses", gjson.GetBytes(wire, "model").Str, extractReasoningEffort(wire), len(wire))
		if l, ok := p.controller.(*quotaLedger); ok && catalog != nil && l.store != nil && l.store.QuotaPlanningEnabled() {
			quotaDemandFrom(ctx).captureArrival(l.store, 0, personalDemandRoute(catalog.stamp.id))
			defer func() { finishDemand(ctx, 0, result) }()
		}
	} else if p != nil && p.observer != nil && !QuotaEnforced(ctx) {
		ctx = withQuotaArrival(ctx, p.observer, "", "responses", gjson.GetBytes(wire, "model").Str, extractReasoningEffort(wire), len(wire))
	}
	res, stamp, err := p.send(ctx, catalog, wire)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "text/event-stream" {
		return ErrPersonalUnavailable
	}
	done := false
	var failure error
	err = ReadSSEStreamWithEvent(res.Body, func(event string, data []byte) bool {
		if ctx.Err() != nil || !utf8.Valid(data) || !gjson.ValidBytes(data) {
			return false
		}
		v := gjson.ParseBytes(data)
		kind := v.Get("type").Str
		if !v.IsObject() || !providerUniqueJSON(v, 0) || kind == "" || event != "" && event != kind {
			return false
		}
		switch kind {
		case "response.failed", "response.incomplete", "error":
			failure = p.failure(stamp, res, kind, data)
			return false
		}
		if !personalDeliverableEvent(kind, v) {
			return false
		}
		done = kind == "response.completed"
		failure = emit(data)
		return !done && failure == nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if failure != nil {
		return failure
	}
	if err != nil || !done {
		return ErrPersonalInterrupted
	}
	return nil
}
