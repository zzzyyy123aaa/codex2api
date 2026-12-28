package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/security"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The harness is deliberately process-local. No constructor on a production
// path installs one. These are not shared budgets or production leases.
type providerSandbox struct {
	transport http.RoundTripper
	mu        sync.Mutex
	slots     map[int64]chan struct{}
	sessions  map[providerSession]auth.ProviderBinding
	holds     map[providerHold]time.Time
}
type providerSession struct {
	key         int64
	fingerprint [32]byte
}
type providerHold struct {
	account, generation int64
	model               string
}

func (q providerRequest) session() (providerSession, bool) {
	return providerSession{q.keyID, sha256.Sum256([]byte(q.identity.affinityID))}, q.identity.explicitUpstreamID != "" || q.identity.hasDownstreamAffinity
}
func (s *providerSandbox) binding(q providerRequest) auth.ProviderBinding {
	id, ok := q.session()
	if !ok {
		return auth.ProviderBinding{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}
func (s *providerSandbox) bind(q providerRequest, d auth.ProviderDecision) bool {
	id, ok := q.session()
	if !ok {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[providerSession]auth.ProviderBinding)
	}
	next := auth.ProviderBinding{AccountID: d.Target.AccountID, Version: d.Version, Alias: q.alias}
	if old, ok := s.sessions[id]; ok {
		return old == next
	}
	s.sessions[id] = next
	return true
}
func (s *providerSandbox) acquire(ctx context.Context, id int64, limit int) (func(), error) {
	s.mu.Lock()
	if s.slots == nil {
		s.slots = make(map[int64]chan struct{})
	}
	slot := s.slots[id]
	if slot == nil {
		slot = make(chan struct{}, max(1, limit))
		s.slots[id] = slot
	}
	s.mu.Unlock()
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (s *providerSandbox) blocked(c auth.ProviderCandidate, model string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, scope := range []string{"", model} {
		key := providerHold{c.Resource.AccountID, c.Generation, scope}
		if until, ok := s.holds[key]; ok {
			if until.IsZero() || time.Now().Before(until) {
				return true
			}
			delete(s.holds, key)
		}
	}
	return false
}
func (s *providerSandbox) hold(c auth.ProviderCandidate, model string, f providerFailure) {
	if !f.rejected {
		return
	}
	if !f.modelOnly {
		model = ""
	}
	k := providerHold{c.Resource.AccountID, c.Generation, model}
	var until time.Time
	if f.cooldown > 0 {
		until = time.Now().Add(f.cooldown)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.holds == nil {
		s.holds = make(map[providerHold]time.Time)
	}
	if old, ok := s.holds[k]; !ok || !old.IsZero() && (until.IsZero() || until.After(old)) {
		s.holds[k] = until
	}
}

func sameProviderSubject(a, b database.CodexBearer) bool {
	if a == b {
		return true
	}
	return a.ID == b.ID && b.Generation >= a.Generation && a.AccountID != "" && a.Workspace != "" && a.AccountID == b.AccountID && a.Workspace == b.Workspace && a.Email == b.Email
}

func (h *Handler) recordProviderArrival(c *gin.Context, q providerRequest, plan providerPlan, body []byte) {
	task := "responses"
	if q.chat {
		task = "chat"
	}
	h.recordRoutedArrival(c, q.identity, task, q.alias, extractReasoningEffort(body), len(body), providerDemandRoute(q, plan))
}

func (h *Handler) simulateProvider(c *gin.Context, q providerRequest, plan providerPlan, body []byte) {
	h.recordProviderArrival(c, q, plan, body)
	defer finishHTTPDemand(c)
	defer releaseQuotaSelection(c.Request.Context())
	// At most one retry after a definite rejection, within a manual target.
	var recovery codexAuthRetry
	for i, d := range plan.ranked {
		if i > 0 && (i > 1 || d.Platform != plan.ranked[0].Platform || d.Target.Model != plan.ranked[0].Target.Model || strings.HasPrefix(q.alias, auth.ProviderPrefix+"auto/")) {
			break
		}
		retry, err := h.providerSend(c, q, plan.candidates[d.Target.AccountID], d, body, &recovery)
		if err == nil {
			return
		}
		if QuotaEnforced(c.Request.Context()) || !retry || c.Writer.Written() || q.pinned > 0 || q.binding.AccountID != 0 || c.Request.Context().Err() != nil {
			if !c.Writer.Written() {
				providerReject(c, err)
			}
			return
		}
	}
	providerReject(c, auth.ErrProviderUnavailable)
}

func (h *Handler) providerSend(c *gin.Context, q providerRequest, candidate auth.ProviderCandidate, d auth.ProviderDecision, body []byte, recovery *codexAuthRetry) (bool, error) {
	ctx := c.Request.Context()
	id := d.Target.AccountID
	opts, err := reserveProvider(ctx, q, candidate, d, body)
	if err != nil {
		demandSelectionError(ctx, err)
		return false, err
	}
	waitCtx := ctx
	if QuotaEnforced(ctx) {
		defer releaseQuotaSelection(ctx)
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithDeadline(ctx, quotaDemandFrom(ctx).flow.deadline)
		defer cancel()
	}
	release, err := h.providerLab.acquire(waitCtx, id, h.store.GetMaxConcurrency())
	if err != nil {
		demandSelectionError(ctx, err)
		return false, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if d.Platform == "codex" {
		exact := func(a *auth.Account) bool { return a == candidate.Account }
		var a *auth.Account
		if h.store.QuotaPaced() {
			a, _ = h.store.AcquirePinnedAccountWithOptions(id, q.keyID, exact, opts)
		} else if q.pinned > 0 {
			a, _ = h.store.AcquirePinnedAccount(id, q.keyID, exact)
		} else {
			a = h.store.TakePreferredAccountWithFilter(id, q.keyID, nil, exact)
		}
		if a == nil {
			return false, auth.ErrProviderDenied
		}
		defer h.store.Release(a)
	}
	// Keep the worker isolated from Gin's live response writer during OAuth waits.
	checkContext := c.Copy()
	send := func(cred *auth.CodexCredential) (*http.Response, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if d.Platform == "codex" && cred == nil {
			snapshot := candidate.Account.CodexCredential()
			cred = &snapshot
		}
		// Validate the exact encoded attempt, after all waits and on every replay.
		attempt := &providerAttempt{alias: q.alias, resource: candidate.Resource, target: d, transport: h.providerLab.transport, chat: q.chat, credential: cred}
		attempt.recheck = func() error {
			generation := candidate.Generation
			if cred != nil {
				generation = cred.Stamp.Generation
			}
			return h.db.CheckProviderRevision(ctx, q.keyID, q.alias, d.Version, d.Target, generation)
		}
		attempt.authorize = func() error {
			fresh, err := h.planProvider(checkContext, q)
			if err != nil {
				return err
			}
			if fresh.ranked[0] != d {
				return auth.ErrProviderDenied
			}
			now := fresh.candidates[id]
			if d.Platform == "codex" {
				if now.Account != candidate.Account || cred.Stamp != now.CodexStamp || !sameProviderSubject(candidate.CodexStamp, now.CodexStamp) {
					return auth.ErrProviderDenied
				}
			} else if now.Generation != candidate.Generation || now.Account.APIKey != candidate.Account.APIKey {
				return auth.ErrProviderDenied
			}
			if err = h.db.CheckProviderRevision(ctx, q.keyID, q.alias, d.Version, d.Target, now.Generation); err != nil {
				return err
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			if !h.providerLab.bind(q, d) {
				return auth.ErrProviderSession
			}
			return nil
		}
		return ExecuteOpenAIResponsesRequest(context.WithValue(ctx, providerAttemptKey{}, attempt), candidate.Account, body, "", nil)
	}
	var resp *http.Response
	if d.Platform == "codex" {
		resp, err = recovery.execute(c, ctx, h.store, candidate.Account, q.keyID, func(a *auth.Account) bool { return a == candidate.Account }, false, send)
	} else {
		resp, err = send(nil)
	}
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			return false, err
		}
		failure := classifyProviderError(resp.StatusCode, resp.Header, raw)
		quotaRejection(resp, failure.reason, failure.cooldown)
		if d.Platform != "codex" {
			h.providerLab.hold(candidate, d.Target.Model, failure)
		}
		if failure.cooldown > 0 {
			c.Header("Retry-After", fmt.Sprint(int64(failure.cooldown.Round(time.Second)/time.Second)))
		}
		security.Info("PROVIDER_REJECTED", fmt.Sprintf("platform=%s account_id=%d generation=%d reason=%s", d.Platform, id, candidate.Generation, failure.reason))
		retries := h.store.GetMaxRetries()
		if resp.StatusCode == http.StatusTooManyRequests {
			retries = h.store.GetMaxRateLimitRetries()
		}
		if retries > 0 && failure.rejected && !q.needs.Tools && q.identity.explicitUpstreamID == "" && !q.identity.hasDownstreamAffinity && d.Platform != "codex" {
			return true, auth.ErrProviderUnavailable
		}
		return false, auth.ErrProviderUnavailable
	}
	c.Header("Retry-After", "")
	// History can require a parallel-capable resource without authorizing
	// concurrent calls on this turn. The bridge forwards the explicit flag.
	q.needs.Parallel = q.needs.Parallel && gjson.GetBytes(body, "parallel_tool_calls").Type == gjson.True
	if q.chat || candidate.Resource.Protocol == "chat" {
		q.callPolicy = newProviderCallPolicy(body, q.chat)
	}
	return false, writeProviderResponse(c, resp, q, gjson.GetBytes(body, "stream").Bool())
}

func validProviderArgs(raw string) bool {
	parsed := gjson.Parse(raw)
	return parsed.IsObject() && gjson.Valid(raw) && providerUniqueJSON(parsed, 0)
}

// A resource's tool capability does not authorize arbitrary calls. Only
// expose functions selected for this turn, never IDs already in the history.
// A nil policy is reserved for native pass-through and standalone probes.
type providerCallPolicy struct {
	names    map[string]bool
	previous map[string]bool
}

func newProviderCallPolicy(body []byte, chat bool) *providerCallPolicy {
	p := &providerCallPolicy{names: make(map[string]bool), previous: make(map[string]bool)}
	root := gjson.ParseBytes(body)
	choice := root.Get("tool_choice")
	if choice.Str == "none" {
		return p
	}
	key := "name"
	if chat {
		key = "function.name"
	}
	for _, tool := range root.Get("tools").Array() {
		name := tool.Get(key).Str
		if !choice.IsObject() || choice.Get(key).Str == name {
			p.names[name] = true
		}
	}
	if chat {
		for _, m := range root.Get("messages").Array() {
			for _, call := range m.Get("tool_calls").Array() {
				p.previous[call.Get("id").Str] = true
			}
		}
	} else {
		for _, item := range root.Get("input").Array() {
			if item.Get("type").Str == "function_call" {
				p.previous[item.Get("call_id").Str] = true
			}
		}
	}
	return p
}

func (p *providerCallPolicy) allows(item gjson.Result) bool {
	return p == nil || item.Get("type").Str != "function_call" ||
		p.names[item.Get("name").Str] && !p.previous[item.Get("call_id").Str]
}

func (p *providerCallPolicy) validResult(r gjson.Result) bool {
	if !r.IsObject() || r.Get("error").Type != gjson.Null || !r.Get("output").IsArray() {
		return false
	}
	seen := map[string]bool{}
	itemIDs := map[string]bool{}
	for _, item := range r.Get("output").Array() {
		if !item.IsObject() || !providerIdentifier(item.Get("type")) {
			return false
		}
		if id := item.Get("id"); id.Exists() {
			if !providerIdentifier(id) || itemIDs[id.Str] {
				return false
			}
			itemIDs[id.Str] = true
		}
		if item.Get("type").Str != "function_call" {
			continue
		}
		id := item.Get("call_id")
		if !providerIdentifier(id) || seen[id.Str] || !providerIdentifier(item.Get("name")) || !p.allows(item) {
			return false
		}
		seen[id.Str] = true
		if r.Get("status").Str == "completed" || item.Get("status").Str == "completed" {
			args := item.Get("arguments")
			if args.Type != gjson.String || !validProviderArgs(args.Str) {
				return false
			}
		}
	}
	s := r.Get("status").Str
	return s == "completed" || s == "incomplete"
}

// A compact endpoint waits for completed only. Generation may instead
// end with incomplete, which must retain partial text and its finish reason.
func collectProviderResult(ctx context.Context, body io.Reader, chat *providerChatStream, guard *providerFrameGuard) ([]byte, error) {
	var result []byte
	var items []json.RawMessage
	seen := map[string]struct{}{}
	size := 0
	err := guard.read(ctx, body, func(root gjson.Result, data []byte, terminal bool) bool {
		// Aggregation is also a protocol conversion. Validate the same
		// sequence as streaming before exposing a compact success.
		if chat != nil {
			if _, err := chat.translate(root); err != nil {
				return false
			}
		}
		if item, ok := extractResponseOutputItemDone(data, seen); ok {
			size += len(item)
			if size > maxUpstreamResponseBodyBytes {
				return false
			}
			items = append(items, item)
		}
		if !terminal {
			return true
		}
		r := root.Get("response")
		if chat != nil && len(r.Get("output").Array()) > 0 && len(r.Get("output").Array()) < len(items) {
			// Replacing a non-empty snapshot with a longer list can hide
			// a conflicting final item.
			return false
		}
		result = restoreMissingResponseOutputs([]byte(r.Raw), items)
		return true
	})
	if err != nil || result == nil {
		return nil, errors.Join(errProviderStream, err, ctx.Err())
	}
	return result, nil
}

// The generic SSE reader meters before its callback. Here a terminal
// first needs to survive identity checks and any protocol conversion.
// Never let a malformed or foreign final frame close this attempt.
type providerFrameGuard struct {
	policy            *providerCallPolicy
	send              *QuotaSend
	responseID, model string
	converted         bool
	final             []byte
}

func (g *providerFrameGuard) read(ctx context.Context, body io.Reader, consume func(gjson.Result, []byte, bool) bool) error {
	// Keep wrappers (including their close semantics) in place, while
	// taking ownership of observing just these validated provider frames.
	return ReadSSEStreamWithEvent(struct{ io.Reader }{body}, func(event string, data []byte) bool {
		if ctx.Err() != nil {
			return false
		}
		if !gjson.ValidBytes(data) {
			return false
		}
		root := gjson.ParseBytes(data)
		typ := root.Get("type").Str
		if !root.IsObject() || !providerUniqueJSON(root, 0) || event != "" && event != "message" && event != typ ||
			!sameProviderID(&g.responseID, root.Get("response_id")) || !sameProviderID(&g.responseID, root.Get("response.id")) ||
			!g.converted && !sameProviderID(&g.model, root.Get("response.model")) {
			return false
		}
		if typ == "response.failed" || typ == "error" {
			g.send.observeSSE(event, data)
			return false
		}
		if !strings.HasPrefix(typ, "response.") || typ == "response.cancelled" || typ == "response.error" || typ == "response.done" ||
			root.Get("error").Type != gjson.Null || root.Get("response.error").Type != gjson.Null {
			return false
		}
		terminal := typ == "response.completed" || typ == "response.incomplete"
		if terminal {
			// Aggregation may restore an omitted output array from complete
			// item.done records. An explicit invalid array cannot be repaired.
			if root.Get("response.status").Str != strings.TrimPrefix(typ, "response.") ||
				root.Get("response.output").Exists() && !root.Get("response.output").IsArray() {
				return false
			}
		} else if s := root.Get("response.status"); s.Exists() && s.Str != "in_progress" && s.Str != "queued" {
			return false
		}
		if !g.policy.allows(root.Get("item")) || !consume(root, data, terminal) {
			return false
		}
		if terminal {
			g.final = data
			return false
		}
		g.send.observeSSE(event, data)
		return true
	})
}

func writeProviderResponse(c *gin.Context, resp *http.Response, q providerRequest, stream bool) (resultErr error) {
	// Apply the restricted Chat contract only to this sandbox request.
	body := resp.Body
	guard := providerFrameGuard{send: quotaSendForReader(body), policy: q.callPolicy}
	defer func() {
		if errors.Is(resultErr, errProviderStream) && c.Request.Context().Err() == nil {
			guard.send.rejectProjection()
		}
	}()
	if b := quotaBodyForReader(body); b != nil {
		body = b.ReadCloser
	}
	if r, ok := body.(*chatToResponsesReader); ok {
		r.strictProvider = true
		guard.converted = true
	}
	isSSE := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	if !stream {
		var data []byte
		var err error
		var chat *providerChatStream
		if isSSE {
			if q.chat {
				chat = &providerChatStream{StreamTranslator: NewStreamTranslator("chatcmpl-preview", q.alias, time.Now().Unix()), parallel: q.needs.Parallel}
			}
			data, err = collectProviderResult(c.Request.Context(), resp.Body, chat, &guard)
		} else {
			data, err = io.ReadAll(io.LimitReader(resp.Body, maxUpstreamResponseBodyBytes+1))
		}
		if err != nil || len(data) > maxUpstreamResponseBodyBytes || !gjson.ValidBytes(data) || !providerUniqueJSON(gjson.ParseBytes(data), 0) {
			return errProviderStream
		}
		if !q.callPolicy.validResult(gjson.ParseBytes(data)) {
			if !isSSE && (gjson.GetBytes(data, "status").Str == "failed" || gjson.GetBytes(data, "error").IsObject()) {
				guard.send.observeJSON(data)
			}
			return errProviderStream
		}
		native := data
		data, _ = sjson.SetBytes(data, "model", q.alias)
		if q.chat {
			var parts providerParts
			if !parts.read(gjson.ParseBytes(data)) {
				return errProviderStream
			}
			envelope, _ := sjson.SetRawBytes([]byte("{}"), "response", data)
			envelope, _ = sjson.SetBytes(envelope, "type", "response."+gjson.GetBytes(data, "status").Str)
			calls, err := ExtractToolCallsFromOutputValidated(envelope)
			if err != nil || !q.needs.Parallel && len(calls) > 1 {
				return errProviderStream
			}
			if chat != nil {
				// args.done can be the only final copy. Use the exact
				// validated call identity and arguments emitted to SSE.
				if len(calls) == 0 {
					for i, call := range chat.calls {
						calls = append(calls, ToolCallResult{ID: call.id, Type: "function", Name: chat.toolCallNames[i], Arguments: chat.toolCallArguments[i]})
					}
				} else if len(calls) < len(chat.calls) {
					return errProviderStream
				}
				// Some terminal snapshots omit fields present only as deltas.
				// translate already rejected any conflicting full values.
				for _, field := range []struct{ full, done, delta *strings.Builder }{
					{&parts.text, &chat.done.text, &chat.emitted.text},
					{&parts.reasoning, &chat.done.reasoning, &chat.emitted.reasoning},
					{&parts.refusal, &chat.done.refusal, &chat.emitted.refusal},
				} {
					if field.full.Len() == 0 {
						field.full.WriteString(field.done.String())
					}
					if field.full.Len() == 0 {
						field.full.WriteString(field.delta.String())
					}
				}
			}
			reason := ""
			if gjson.GetBytes(data, "status").Str == "incomplete" {
				reason = "length"
				if gjson.GetBytes(data, "incomplete_details.reason").Str == "content_filter" {
					reason = "content_filter"
				}
			}
			data = BuildCompactResponseWithFinishReason("chatcmpl-preview", q.alias, time.Now().Unix(), parts.text.String(), parts.reasoning.String(), calls, extractUsage(envelope), reason)
			if parts.refusal.Len() > 0 {
				data, _ = sjson.SetBytes(data, "choices.0.message.refusal", parts.refusal.String())
			}
		}
		if isSSE {
			guard.send.observeSSE("", guard.final)
		} else {
			guard.send.observeJSON(native)
		}
		c.Data(200, "application/json", data)
		return nil
	}
	if !isSSE {
		return errProviderStream
	}
	translator := providerChatStream{StreamTranslator: NewStreamTranslator("chatcmpl-preview", q.alias, time.Now().Unix()), parallel: q.needs.Parallel}
	var writeErr error
	err := guard.read(c.Request.Context(), resp.Body, func(root gjson.Result, data []byte, terminal bool) bool {
		if terminal && !q.callPolicy.validResult(root.Get("response")) {
			return false
		}
		native := data
		var chunks [][]byte
		if q.chat {
			var err error
			chunks, err = translator.translate(root)
			if err != nil {
				return false
			}
		} else {
			if root.Get("response").IsObject() {
				data, _ = sjson.SetBytes(data, "response.model", q.alias)
			}
			chunks = [][]byte{data}
		}
		if terminal {
			guard.send.observeSSE("", native)
		}
		for _, chunk := range chunks {
			if !c.Writer.Written() {
				c.Header("Content-Type", "text/event-stream")
			}
			if _, writeErr = fmt.Fprintf(c.Writer, "data: %s\n\n", chunk); writeErr != nil {
				return false
			}
		}
		if terminal && q.chat && writeErr == nil {
			_, writeErr = io.WriteString(c.Writer, "data: [DONE]\n\n")
		}
		if c.Writer.Written() {
			c.Writer.Flush()
		}
		return writeErr == nil
	})
	if writeErr != nil {
		return writeErr
	}
	if guard.final == nil || err != nil {
		if c.Writer.Written() && c.Request.Context().Err() == nil {
			event := `{"type":"response.failed","response":{"status":"failed","error":{"code":"provider_stream_break"}}}`
			if q.chat {
				event = `{"error":{"code":"provider_stream_break"}}`
			}
			_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", event)
		}
		return errors.Join(errProviderStream, err)
	}
	return nil
}
