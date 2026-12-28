package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/proxy/internal/jsonbody"
	"github.com/tidwall/gjson"
)

// QuotaSend represents one application-level inference send. Neither success
// nor a usage envelope proves a subscription debit. Keep it pending until an
// independent authoritative record can reconcile the attempt by ID.
type QuotaSend struct {
	capture   *demandCapture
	planWrite atomic.Bool
	permit    *QuotaWritePermit
	confirm   sync.Once
	done      chan struct{}
	observer  *auth.QuotaObserver
	attempt   database.QuotaAttempt
	finished  atomic.Bool
	wrote     atomic.Bool
	mu        sync.Mutex // protects meter; never held during queue submission
	meter     usageAccumulator
	spooledAt atomic.Pointer[time.Time]
}

func (q *QuotaSend) finish(outcome, result string) {
	q.record(usageFrame{}, outcome, result)
}

// Serialize partial frames with terminal snapshots, including error paths
// racing the reader. Only the winner is allowed to publish a completion.
func (q *QuotaSend) record(frame usageFrame, outcome, result string) {
	if q == nil || q.finished.Load() {
		return
	}
	q.mu.Lock()
	if q.finished.Load() {
		q.mu.Unlock()
		return
	}
	q.merge(frame)
	if result == "" {
		q.mu.Unlock()
		return
	}
	if result == "chat_done" {
		result = "interrupted"
		if q.meter.chatStopped {
			result = "completed"
		}
	}
	q.finished.Store(true)
	u := q.meter.snapshot(q.attempt.Protocol)
	model := q.meter.model
	q.mu.Unlock()
	if model == "" {
		model = q.attempt.Model
	}
	end := q.observer.Now()
	if at := q.spooledAt.Load(); at != nil {
		end = *at
	}
	c := database.QuotaCompletion{
		ID: q.attempt.ID, Version: 1, Outcome: outcome, Result: result, Model: model, FinishedAt: end,
		InputTokens: u.Input.Value, CachedTokens: u.Cached.Value, OutputTokens: u.Output.Value, ReasoningTokens: u.Reasoning.Value,
	}
	if u.Protocol != "" && outcome != "unsent" {
		c.Usage = &u
	}
	q.captureCompletion(c)
	q.settle(c)
	q.observer.FinishAttempt(c)
}

// ObserveEvent runs in the existing decoded SSE/WS read loop. There is no
// stream pre-read, extra buffer, sibling reader or dependency on client writes.
func (q *QuotaSend) ObserveEvent(data []byte) { q.observeSSE("", data) }

func (q *QuotaSend) observeSSE(event string, data []byte) {
	if q == nil || q.finished.Load() {
		return
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		if q.attempt.Protocol == "chat" {
			q.finish("possible", "chat_done")
		}
		return
	}
	kind := gjson.GetBytes(data, "type").Str
	if kind == "" {
		kind = event
	}
	var result string
	switch kind {
	case "response.completed", "response.done":
		result = "completed"
	case "response.incomplete":
		result = "incomplete"
	case "response.failed", "error":
		result = "failed"
	case "response.created", "response.in_progress", "response.usage":
	case "message_start", "message_delta", "message_stop":
		if q.attempt.Protocol == "messages" && gjson.ValidBytes(data) {
			q.observeNativeMessages(jsonbody.View(data))
			if kind == "message_stop" {
				q.finish("possible", "completed")
			}
		}
		return
	default:
		if q.attempt.Protocol == "chat" && (kind == "" || kind == "message") && gjson.ValidBytes(data) {
			q.observeNativeChat(jsonbody.View(data))
		}
		return
	}
	if !gjson.ValidBytes(data) {
		return
	}
	// Extract only the metering fields, not an envelope containing images.
	f := readUsageFrame(jsonbody.View(data), "response")
	if result == "" && f.usage.Type == gjson.Null {
		f.usage = gjson.Result{}
	}
	q.record(f, "possible", result)
}

func (q *QuotaSend) observeJSON(data []byte) {
	if q == nil || q.finished.Load() || !gjson.ValidBytes(data) {
		return
	}
	if raw := bytes.TrimSpace(data); len(raw) == 0 || raw[0] != '{' {
		return
	}
	result := "completed"
	status := gjson.GetBytes(data, "status").Str
	if gjson.GetBytes(data, "error").IsObject() || status == "failed" {
		result = "failed"
	} else if status == "incomplete" {
		result = "incomplete"
	} else if status == "queued" || status == "in_progress" {
		result = "accepted"
	}
	q.record(readUsageFrame(jsonbody.View(data), ""), "possible", result)
}

func (q *QuotaSend) Interrupted() { q.finish("possible", "interrupted") }

func (q *QuotaSend) TransportFailure(err error) {
	if q == nil {
		return
	}
	outcome := "possible"
	var opErr *net.OpError
	// A dial failure after a redirect or a transport retry does not prove
	// that the original request was never written.
	if q.permit == nil && !q.wrote.Load() && errors.As(err, &opErr) && opErr.Op == "dial" {
		outcome = "unsent"
	}
	q.finish(outcome, "transport_error")
}

type quotaSentKey struct{}

func applyQuotaUsageFrame(store *auth.Store, account *auth.Account, eventType string, frame gjson.Result, observedAt time.Time, resp *http.Response) {
	if ref, ok := quotaSentRef(resp); ok {
		ApplyCodexUsageEventFrameForRef(store, account, eventType, frame, observedAt, ref)
		return
	}
	ApplyCodexUsageEventFrame(store, account, eventType, frame, observedAt)
}

// SetResponseRef preserves the actual send generation for usage headers.
func (q *QuotaSend) SetResponseRef(resp *http.Response) {
	if q == nil || resp == nil || resp.Request == nil {
		return
	}
	req := resp.Request
	resp.Request = req.WithContext(context.WithValue(req.Context(), quotaSentKey{}, q.feedbackRef()))
}

func (q *QuotaSend) feedbackRef() database.QuotaRef {
	ref := q.attempt.Ref
	ref.SentAt = q.attempt.StartedAt
	return ref
}

func quotaSentRef(resp *http.Response) (database.QuotaRef, bool) {
	if resp != nil {
		if resp.Request != nil {
			if ref, ok := resp.Request.Context().Value(quotaSentKey{}).(database.QuotaRef); ok {
				return ref, true
			}
		}
		if q := quotaSendForReader(resp.Body); q != nil {
			return q.feedbackRef(), true
		}
	}
	return database.QuotaRef{}, false
}

type quotaResponseBody struct {
	io.ReadCloser
	send     *QuotaSend
	spooling atomic.Bool
}

func (b *quotaResponseBody) Close() error {
	if !b.spooling.Load() {
		b.send.Interrupted()
	}
	return b.ReadCloser.Close()
}

func quotaSendForReader(r io.Reader) *QuotaSend {
	if b := quotaBodyForReader(r); b != nil {
		return b.send
	}
	return nil
}

func quotaBodyForReader(r io.Reader) *quotaResponseBody {
	for {
		switch b := r.(type) {
		case *encryptedErrorObserver:
			r = b.ReadCloser
		case *codexTelemetryBody:
			r = b.ReadCloser
		case *anthropicSearchStreamBody:
			r = b.ReadCloser
		case *quotaResponseBody:
			return b
		default:
			return nil
		}
	}
}

func (q *QuotaSend) response(resp *http.Response, err error) {
	if q == nil {
		return
	}
	q.SetResponseRef(resp)
	if err != nil || resp == nil || resp.Body == nil {
		q.TransportFailure(err)
		return
	}
	resp.Body = &quotaResponseBody{ReadCloser: resp.Body, send: q}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		q.finish("possible", "http_"+strconv.Itoa(resp.StatusCode))
	}
}

// Values() canonicalizes its lookup key and can miss a second spelling
// installed through a raw header map. Check the complete outbound map.
func quotaSingleHeader(h http.Header, name, value string) bool {
	seen := false
	for k, v := range h {
		if !strings.EqualFold(k, name) {
			continue
		}
		if seen || len(v) != 1 || v[0] != value {
			return false
		}
		seen = true
	}
	return seen
}

func (w *QuotaWire) matchesHTTP(account *auth.Account, req *http.Request) bool {
	if w == nil || w.ref.Source != "legacy" || account == nil {
		return true
	}
	if w.ref.Platform != "codex" {
		return auth.QuotaAccountRef(account) == w.ref
	}
	c := account.CodexCredential()
	return c.Known() && c.Bearer != "" && auth.QuotaCredentialRef(c.Stamp) == w.ref &&
		quotaSingleHeader(req.Header, "Authorization", "Bearer "+c.Bearer) &&
		quotaSingleHeader(req.Header, "Chatgpt-Account-Id", c.Stamp.Workspace)
}

func (w *QuotaWire) doHTTP(client *http.Client, req *http.Request, account *auth.Account, proxyURL string, body []byte) (*http.Response, error) {
	sent := false
	defer func() {
		if !sent && req.Body != nil {
			_ = req.Body.Close()
		}
	}()
	if QuotaEnforced(req.Context()) {
		if !w.matchesHTTP(account, req) {
			releaseQuotaSelection(req.Context())
			return nil, QuotaAdmissionDenied("usage_conflict")
		}
		if req.Method != http.MethodPost || req.Body == nil || req.Body == http.NoBody {
			releaseQuotaSelection(req.Context())
			return nil, QuotaAdmissionDenied("unsupported_transport")
		}
	}
	permit, err := w.prepare(req.Context(), "http", body)
	if err != nil {
		return nil, err
	}
	defer permit.Abort()
	if permit.Enforced() {
		if !w.matchesHTTP(account, req) {
			return nil, QuotaAdmissionDenied("usage_conflict")
		}
		// One non-rewindable inference POST. Even a same-host redirect
		// would require a fresh authorization and physical attempt.
		single := *client
		single.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &single
		req = req.Clone(req.Context())
		req.GetBody = nil
		deleteHeaderCaseInsensitive(req.Header, "Idempotency-Key")
		deleteHeaderCaseInsensitive(req.Header, "X-Idempotency-Key")
	}
	send, err := permit.Consume()
	if err != nil {
		return nil, err
	}
	if send != nil {
		req = req.WithContext(withQuotaWriteID(req.Context(), send))
		trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
			send.wrote.Store(true)
			if info.Err == nil {
				send.confirmPlanWrite()
			}
		}}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	}
	sent = true
	resp, err := doTracedHTTP(client, req, account, proxyURL)
	if resp != nil {
		send.ConfirmWrite()
	} else if send != nil && send.wrote.Load() {
		// Preserve the ledger's conservative charge even when WroteRequest
		// reported a partial write. Only a successful write is evidence for D1.
		send.confirmLedgerWrite()
	}
	send.response(resp, err)
	if permit.Enforced() && err != nil {
		return nil, QuotaAdmissionDenied("write_unknown")
	}
	return resp, err
}
