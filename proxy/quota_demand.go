package proxy

import (
	"context"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

type quotaDemandKey struct{}
type quotaGroupRouteKey struct{}

// Shared by physical attempts, never across WS turns. No body, headers,
// principal or authorisation data are saved on the observer's work queue.
type quotaDemand struct {
	planTurn auth.QuotaPlanTurn
	capture  *demandCapture
	flow     *quotaFlow
	observer *auth.QuotaObserver
	arrival  database.QuotaDemand
	ordinal  atomic.Int64
}

// Payload bytes rounded up to a bounded KiB class. In particular a prompt,
// input token estimate or a prefix hash is never a bucket key.
func quotaInputBucket(size int) int {
	for _, k := range [...]int{1, 4, 16, 64, 256, 1024} {
		if size <= k*1024 {
			return k
		}
	}
	return 1025
}

var quotaLabelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/+@~-]{0,159}$`)

func quotaLabel(s string) string {
	if !quotaLabelPattern.MatchString(s) || strings.HasPrefix(s, "sk-") || strings.HasPrefix(s, "eyJ") {
		return ""
	}
	// A string from a JSON field must not pin the rest of an envelope.
	return strings.Clone(s)
}

func quotaEffort(effort string) string {
	switch strings.ToLower(effort) {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "auto":
		return strings.Clone(strings.ToLower(effort))
	default:
		return "unknown"
	}
}

// Keep only the split decision used by the local account filter. The
// transaction re-reads actual groups, including changes not yet delivered
// to this process by the scheduler outbox.
func (h *Handler) recordRoutedArrival(c *gin.Context, identity requestSessionIdentity, task, model, effort string, size int, routes ...demandRoute) {
	if key := apiKeyRowFromContext(c); key != nil && len(key.Limits.NoAffinityGroupIDs) != 0 && h.store.QuotaPaced() {
		group := database.QuotaGroupNoAffinity
		if identity.hasRequestFingerprint {
			group = database.QuotaGroupOriginal
		}
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), quotaGroupRouteKey{}, group))
	}
	h.recordArrival(c, task, model, effort, size, routes...)
}

// recordArrival runs once, after eligibility checks and before the first
// scheduling loop. An exhausted pool has demand even without any attempts.
func (h *Handler) recordArrival(c *gin.Context, task, model, effort string, size int, routes ...demandRoute) {
	mode := quotaModeFence{h.store, h.store.QuotaModeEpoch()}
	if mode.epoch%2 != 0 && c.Request.Context().Value(apiKeyModelRequestContextKey{}) == nil {
		h.attachAPIKeyModelRequestQuota(c, false)
	}
	ctx := c.Request.Context()
	id := snapshotUpstreamTrace(ctx).RequestID
	if id == "" {
		if key, _ := ctx.Value(apiKeyModelRequestContextKey{}).(*apiKeyModelRequestQuota); key != nil {
			id = key.requestID
		}
	}
	c.Request = c.Request.WithContext(mode.arrival(ctx, id, task, model, effort, size))
	if h.store != nil && h.store.QuotaPlanningEnabled() {
		var route demandRoute
		if len(routes) > 0 {
			route = routes[0]
		}
		if pinned, ok := pinnedAccountIDFromContext(c); ok {
			route.lock("pinned", pinned)
		}
		keyID := requestAPIKeyID(c)
		if key, _ := ctx.Value(apiKeyModelRequestContextKey{}).(*apiKeyModelRequestQuota); key != nil {
			keyID = key.keyID
		}
		quotaDemandFrom(c.Request.Context()).captureArrival(h.store, keyID, route)
	}
}

func withQuotaArrival(ctx context.Context, o *auth.QuotaObserver, id, task, model, effort string, size int) context.Context {
	if o == nil {
		return ctx
	}
	return newQuotaArrival(ctx, o, nil, id, task, model, effort, size)
}

// QuotaWire is a read-only snapshot of the source selected for a send. A late
// response, a token change or a workspace switch cannot retarget this attempt.
type QuotaWire struct {
	admissionTarget
	demand                        *quotaDemand
	ref                           database.QuotaRef
	plan, model, protocol, effort string
	inputBucket                   int
	routeVersion, resourceVersion int64
}

// CaptureQuotaWireLocked must run under the same account read lock used
// to load the outbound credential. All I/O is deferred to the consumer.
func CaptureQuotaWireLocked(ctx context.Context, a *auth.Account) *QuotaWire {
	if ctx == nil || a == nil {
		return nil
	}
	d, _ := ctx.Value(quotaDemandKey{}).(*quotaDemand)
	if d == nil {
		return nil
	}
	ref := auth.QuotaAccountRefLocked(a)
	plan := quotaLabel(a.PlanType)
	if plan == "" {
		plan = "unknown"
	}
	return &QuotaWire{demand: d, ref: ref, plan: plan}
}

// Relay credentials are read by a pre-existing accessor before the proxy
// snapshot. If the account changed in between, do not claim the new generation.
func captureQuotaRelayLocked(ctx context.Context, a *auth.Account, baseURL, key string) *QuotaWire {
	w := CaptureQuotaWireLocked(ctx, a)
	if w != nil && (strings.TrimRight(strings.TrimSpace(a.BaseURL), "/") != baseURL || strings.TrimSpace(a.APIKey) != key) {
		w.ref = database.QuotaRef{Source: "legacy", AccountID: a.DBID}
		w.plan = "unknown"
	}
	return w
}

// Only the handshake's immutable source belongs on a pooled connection. A
// subsequent turn has a different logical request, even on that same socket.
type quotaHandshakeKey struct{}

func (w *QuotaWire) WithHandshake(ctx context.Context) context.Context {
	if w == nil {
		return ctx
	}
	return context.WithValue(ctx, quotaHandshakeKey{}, w.ref)
}

// WithSocketSource keeps control messages on the original connection's
// credential even when the account refreshes during a long-lived socket.
func (q *QuotaSend) WithSocketSource(ctx context.Context) context.Context {
	if q == nil {
		return ctx
	}
	return context.WithValue(ctx, quotaHandshakeKey{}, q.attempt.Ref)
}

func QuotaHandshakeRef(ctx context.Context) database.QuotaRef {
	ref, _ := ctx.Value(quotaHandshakeKey{}).(database.QuotaRef)
	return ref
}

func unknownSocketSource(accountID int64) database.QuotaRef {
	return database.QuotaRef{Source: "legacy", AccountID: accountID}
}

func (w *QuotaWire) RecordSocketAttempt(ref database.QuotaRef, body []byte) *QuotaSend {
	return w.forSocket(ref).RecordAttempt("ws", body)
}

func (w *QuotaWire) forSocket(ref database.QuotaRef) *QuotaWire {
	if w == nil {
		return nil
	}
	current := *w
	current.ref = ref
	if ref.AccountID == 0 || ref.AccountID != w.ref.AccountID {
		// Pool entry predates observation. Never infer its workspace or credential.
		current.ref = unknownSocketSource(w.ref.AccountID)
	}
	return &current
}

// capturePayload reads the final JSON before transport compression. Keep only
// bounded attributes, including when a queued request discards the plaintext.
func (w *QuotaWire) capturePayload(body []byte) {
	if w.model == "" {
		w.model = quotaLabel(gjson.GetBytes(body, "model").Str)
	}
	if w.protocol == "" {
		w.protocol = "responses"
	}
	w.effort = quotaEffort(extractReasoningEffort(body))
	w.inputBucket = quotaInputBucket(len(body))
}

// RecordAttempt is called at the last application send boundary, after all
// queueing and charge admission. Internal retries keep the same demand.
func (w *QuotaWire) RecordAttempt(transport string, body []byte) *QuotaSend {
	if w == nil || w.demand.flow != nil {
		return nil
	}
	d := w.demand
	a := w.newAttempt(transport, body)
	d.observer.StartAttempt(a)
	return &QuotaSend{observer: d.observer, attempt: a, capture: d.capture}
}

func (w *QuotaWire) newAttempt(transport string, body []byte) database.QuotaAttempt {
	return w.numberAttempt(w.attemptFields(transport, body))
}
func (w *QuotaWire) numberAttempt(a database.QuotaAttempt) database.QuotaAttempt {
	// Keep new ledger rows adjacent in the attempt, window and settlement
	// indexes. This identifier is only for correlation. Send leases continue
	// to use independent random values.
	a.ID = uuid.Must(uuid.NewV7()).String()
	a.Ordinal = int(w.demand.ordinal.Add(1))
	return a
}
func (w *QuotaWire) attemptFields(transport string, body []byte) database.QuotaAttempt {
	d := w.demand
	current := *w // concurrent retries may have different final payloads
	if len(body) > 0 {
		current.capturePayload(body)
	} else if current.inputBucket == 0 {
		// A legacy adapter may not supply a wire snapshot. Leave the model,
		// protocol and bucket unknown rather than borrowing ingress features.
		current.effort = "unknown"
	}
	return database.QuotaAttempt{LogicalID: d.arrival.LogicalID,
		Ref: w.ref, RouteVersion: w.routeVersion, ResourceVersion: w.resourceVersion, Protocol: current.protocol,
		Transport: transport, Model: current.model, Task: d.arrival.Task, Plan: w.plan,
		Effort: current.effort, InputBucket: current.inputBucket, StartedAt: d.observer.Now()}
}
