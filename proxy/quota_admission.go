package proxy

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codex2api/api"
	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// QuotaController is injected by the server. An asynchronous observer can
// never return a permit. Each operation below is synchronous and idempotent
// except Begin, which must have exactly one winner.
type QuotaController interface {
	Reserve(context.Context, database.QuotaAttempt) (database.QuotaPermit, error)
	Begin(context.Context, database.QuotaPermit) error
	Abort(context.Context, database.QuotaPermit) error
	Settle(context.Context, database.QuotaPermit, database.QuotaCompletion) error
	Renew(context.Context, database.QuotaPermit) error
}

type admissionError struct {
	reason string
	quota  *apiKeyModelRequestQuotaError
}

func (e *admissionError) Error() string    { return "quota admission: " + e.reason }
func (e *admissionError) Unwrap() error    { return e.quota }
func IsQuotaAdmissionError(err error) bool { var e *admissionError; return errors.As(err, &e) }
func QuotaAdmissionDenied(reason string) error {
	status, code, kind := http.StatusServiceUnavailable, api.ErrCodeServiceUnavailable, api.ErrorTypeServer
	if reason == "limit" {
		status, code, kind = http.StatusTooManyRequests, api.ErrCodeRateLimitReached, api.ErrorTypeRateLimit
	}
	return &admissionError{reason, &apiKeyModelRequestQuotaError{status, api.NewAPIError(code, "Inference admission unavailable", kind)}}
}
func quotaDenial(err error) error {
	var limit *database.APIKeyModelRequestExhaustion
	switch {
	case err == nil, IsQuotaAdmissionError(err), errors.Is(err, context.Canceled):
		return err
	case errors.As(err, &limit), errors.Is(err, database.ErrBudgetDenied):
		return QuotaAdmissionDenied("limit")
	case errors.Is(err, database.ErrPermitExpired):
		return QuotaAdmissionDenied("permit_expired")
	case errors.Is(err, database.ErrQuotaConflict):
		return QuotaAdmissionDenied("usage_conflict")
	default:
		return QuotaAdmissionDenied("ledger_unavailable")
	}
}

type quotaFlow struct {
	downstream context.Context
	ctl        QuotaController
	deadline   time.Time
	mu         sync.Mutex
	reserved   *quotaHeld
	admitted   atomic.Bool
	sealed     atomic.Bool
}
type quotaHeld struct {
	a    database.QuotaAttempt
	p    database.QuotaPermit
	stop func() bool
}

// WithQuotaController starts one logical turn. The ID must come from the
// server. It is deliberately not extracted from a request header.
func WithQuotaController(ctx context.Context, ctl QuotaController, logicalID string) context.Context {
	if ctl == nil {
		return ctx
	}
	return newQuotaArrival(ctx, nil, ctl, logicalID, "responses", "", "", 0)
}

func quotaDemandFrom(ctx context.Context) *quotaDemand {
	if ctx == nil {
		return nil
	}
	d, _ := ctx.Value(quotaDemandKey{}).(*quotaDemand)
	return d
}
func QuotaEnforced(ctx context.Context) bool {
	d := quotaDemandFrom(ctx)
	return d != nil && d.flow != nil
}

// A request that started with observation disabled must also see a switch
// into enforcement. Preserve that boundary without starting a shadow turn.
type quotaModeKey struct{}
type quotaModeFence struct {
	store *auth.Store
	epoch uint64
}

func (m quotaModeFence) changed() bool { return m.store != nil && m.store.QuotaModeEpoch() != m.epoch }

func withStoreQuotaArrival(ctx context.Context, s *auth.Store, id, task, model, effort string, size int) context.Context {
	return (quotaModeFence{s, s.QuotaModeEpoch()}).arrival(ctx, id, task, model, effort, size)
}
func (m quotaModeFence) arrival(ctx context.Context, id, task, model, effort string, size int) context.Context {
	s := m.store
	ctx = context.WithValue(ctx, quotaModeKey{}, m)
	var ctl QuotaController
	if d := quotaDemandFrom(ctx); d != nil && d.flow != nil {
		ctl = d.flow.ctl
	}
	if _, fromDB := ctl.(*quotaLedger); fromDB || ctl == nil && m.epoch%2 != 0 {
		ctl = newQuotaLedger(s, ctx)
	}
	if ctl == nil && (s == nil || !s.QuotaPlanningEnabled()) {
		return withQuotaArrival(ctx, s.QuotaObserver(), id, task, model, effort, size)
	}
	if key, _ := ctx.Value(apiKeyModelRequestContextKey{}).(*apiKeyModelRequestQuota); key != nil && key.requestID != "" {
		id = key.requestID
	}
	return newQuotaArrival(ctx, s.QuotaObserver(), ctl, id, task, model, effort, size)
}
func newQuotaArrival(ctx context.Context, o *auth.QuotaObserver, ctl QuotaController, id, task, model, effort string, size int) context.Context {
	if id == "" {
		id = uuid.Must(uuid.NewV7()).String()
	}
	a := database.QuotaDemand{LogicalID: id, Model: quotaLabel(model), Task: task, Effort: quotaEffort(effort), InputBucket: quotaInputBucket(size), ArrivedAt: o.Now()}
	if o != nil {
		o.RecordDemand(a)
	}
	d := &quotaDemand{observer: o, arrival: a}
	if ctl != nil {
		limit := accountSelectionTimeout
		if l, ok := ctl.(*quotaLedger); ok && l.store != nil {
			limit = min(limit, time.Duration(l.store.QuotaPolicy().QueueSeconds)*time.Second)
		}
		d.flow = &quotaFlow{downstream: ctx, ctl: ctl, deadline: time.Now().Add(limit)}
	}
	return context.WithValue(ctx, quotaDemandKey{}, d)
}

// A detached drain context may finish a previously sent stream. It cannot
// authorize a new inference after the downstream has left.
func (f *quotaFlow) cancelled() bool {
	return f.downstream != nil && f.downstream.Err() != nil
}

func (f *quotaFlow) take() *quotaHeld {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := f.reserved
	f.reserved = nil
	if h != nil && h.stop != nil {
		h.stop()
	}
	return h
}
func (f *quotaFlow) release() {
	if f != nil {
		if h := f.take(); h != nil {
			f.abort(h.p)
		}
	}
}
func releaseQuotaSelection(ctx context.Context) {
	if d := quotaDemandFrom(ctx); d != nil {
		d.flow.release()
	}
}
func (f *quotaFlow) abort(p database.QuotaPermit) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := f.ctl.Abort(ctx, p); err != nil {
		f.sealed.Store(true)
	}
}

// QuotaWritePermit is consumed at the final write instruction. No database
// or transport operation is allowed while a socket's write lock is held.
type QuotaWritePermit struct {
	mode    quotaModeFence
	ctx     context.Context
	wire    *QuotaWire
	attempt database.QuotaAttempt
	grant   database.QuotaPermit
	flow    *quotaFlow
	once    *atomic.Uint32 // copies share one consumption fence
}

func (p *QuotaWritePermit) Enforced() bool { return p != nil && p.flow != nil }
func (p *QuotaWritePermit) AttemptID() string {
	if p == nil {
		return ""
	}
	return p.attempt.ID
}
func (q *QuotaSend) AttemptID() string {
	if q == nil {
		return ""
	}
	return q.attempt.ID
}
func (p *QuotaWritePermit) Abort() {
	if p.Enforced() && p.once.CompareAndSwap(0, 2) {
		p.flow.abort(p.grant)
	}
}
func (w *QuotaWire) PrepareSocket(ctx context.Context, ref database.QuotaRef, body []byte, transport ...string) (*QuotaWritePermit, error) {
	name := "ws"
	if len(transport) > 0 {
		name = transport[0]
	}
	if QuotaEnforced(ctx) && (w == nil || w.ref != ref || ref.AccountID <= 0 || ref.CredentialGeneration <= 0) {
		releaseQuotaSelection(ctx)
		return nil, QuotaAdmissionDenied("socket_identity")
	}
	return w.forSocket(ref).prepare(ctx, name, body)
}

func (w *QuotaWire) prepare(ctx context.Context, transport string, body []byte) (*QuotaWritePermit, error) {
	mode, _ := ctx.Value(quotaModeKey{}).(quotaModeFence)
	if mode.changed() || mode.epoch%2 == 0 && !mode.store.LegacyQuotaAllowed(ctx) {
		releaseQuotaSelection(ctx)
		return nil, QuotaAdmissionDenied("policy_changed")
	}
	if (QuotaEnforced(ctx) || w != nil && w.demand != nil && w.demand.flow != nil) && (w == nil || w.demand != quotaDemandFrom(ctx)) {
		releaseQuotaSelection(ctx)
		return nil, QuotaAdmissionDenied("missing_attempt")
	}
	if w == nil {
		if mode.store != nil {
			return &QuotaWritePermit{mode: mode}, nil
		}
		return nil, nil
	}
	d := w.demand
	p := &QuotaWritePermit{mode: mode, ctx: ctx, wire: w, flow: d.flow, once: new(atomic.Uint32)}
	if !p.Enforced() {
		p.attempt = w.newAttempt(transport, body)
		return p, nil
	}
	f := d.flow
	if len(body) > 0 && !validQuotaPayload(body) {
		f.release()
		return nil, QuotaAdmissionDenied("ambiguous_payload")
	}
	h := f.take()
	if ctx.Err() != nil || f.cancelled() || f.sealed.Load() {
		if h != nil {
			f.abort(h.p)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if f.cancelled() {
			return nil, context.Canceled
		}
		return nil, QuotaAdmissionDenied("write_unknown")
	}
	a := w.attemptFields(transport, body)
	ctx = context.WithValue(ctx, quotaDetailsKey{}, quotaWireDetails{w.admissionTarget, body, a})
	if h != nil && (h.a.Ref != a.Ref || h.a.Class() != a.Class() || h.a.RouteVersion != a.RouteVersion || h.a.ResourceVersion != a.ResourceVersion || !h.p.ExpiresAt.After(time.Now())) {
		f.abort(h.p)
		h = nil
	}
	if f.sealed.Load() {
		return nil, QuotaAdmissionDenied("ledger_unavailable")
	}
	if !time.Now().Before(f.deadline) {
		if h != nil {
			f.abort(h.p)
		}
		return nil, QuotaAdmissionDenied("permit_expired")
	}
	admit, cancel := context.WithDeadline(ctx, f.deadline)
	defer cancel()
	ctx = admit
	if h != nil {
		p.attempt, p.grant = a, h.p
		p.attempt.ID, p.attempt.Ordinal = h.a.ID, h.a.Ordinal
	} else {
		p.attempt = w.numberAttempt(a)
		grant, err := f.ctl.Reserve(ctx, p.attempt)
		if err != nil {
			d.decision("rejected", admissionReason(err), "reserve", time.Time{}, p.attempt, 0)
			return nil, quotaDenial(err)
		}
		p.grant = grant
	}
	if p.grant.AttemptID != p.attempt.ID || p.grant.Lease == "" || !p.grant.ExpiresAt.After(time.Now()) {
		p.Abort()
		return nil, QuotaAdmissionDenied("permit_expired")
	}
	if f.cancelled() {
		p.Abort()
		return nil, context.Canceled
	}
	ctx = context.WithValue(ctx, quotaDetailsKey{}, quotaWireDetails{w.admissionTarget, body, p.attempt})
	if err := f.ctl.Begin(ctx, p.grant); err != nil {
		d.decision("rejected", admissionReason(err), "begin", time.Time{}, p.attempt, 0)
		// An ambiguous commit never authorizes network I/O. This path still
		// owns the only local writer and can prove it never reached Consume.
		p.Abort()
		return nil, quotaDenial(err)
	}
	var policy int64
	if ledger, ok := f.ctl.(*quotaLedger); ok {
		if metadata, found := ledger.quotes.Load(p.grant.AttemptID); found {
			r := metadata.(quotaQuote).r
			policy = r.PolicyVersion
			p.attempt.BindingVersion, p.attempt.Subject, p.attempt.AppScope = r.Attempt.BindingVersion, r.Attempt.Subject, r.Attempt.AppScope
		}
	}
	d.decision("permitted", "ready", "begin", time.Time{}, p.attempt, policy)
	return p, nil
}
func (p *QuotaWritePermit) Consume() (*QuotaSend, error) {
	if p == nil {
		return nil, nil
	}
	if p.mode.changed() {
		return nil, QuotaAdmissionDenied("policy_changed")
	}
	if p.wire == nil && !p.Enforced() {
		return nil, nil
	}
	if p.Enforced() {
		if p.flow.cancelled() {
			return nil, context.Canceled
		}
		if err := p.ctx.Err(); err != nil {
			return nil, err
		}
		if l, ok := p.flow.ctl.(*quotaLedger); ok && !l.currentMode() {
			return nil, QuotaAdmissionDenied("policy_changed")
		}
		if p.flow.sealed.Load() || !time.Now().Before(p.grant.ExpiresAt) || !time.Now().Before(p.flow.deadline) {
			return nil, QuotaAdmissionDenied("permit_expired")
		}
	}
	if !p.once.CompareAndSwap(0, 1) {
		return nil, QuotaAdmissionDenied("permit_consumed")
	}
	d := p.wire.demand
	a := p.attempt
	a.StartedAt = d.observer.Now()
	q := &QuotaSend{observer: d.observer, attempt: a, capture: d.capture}
	if p.Enforced() {
		p.flow.admitted.Store(true)
		q.permit = p
		q.done = make(chan struct{})
		go q.renewPermit()
	}
	d.observer.StartAttempt(a)
	return q, nil
}

// ConfirmWrite runs after dropping write locks and only on positive evidence.
func (q *QuotaSend) ConfirmWrite() {
	q.confirmPlanWrite()
	q.confirmLedgerWrite()
}
func (q *QuotaSend) confirmLedgerWrite() {
	if q == nil || q.permit == nil {
		return
	}
	if l, ok := q.permit.flow.ctl.(*quotaLedger); ok {
		q.confirm.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := l.db.MarkQuotaWritten(ctx, q.permit.grant); err != nil {
				q.permit.flow.sealed.Store(true)
				q.permit.wire.demand.decision("rejected", "ledger_unavailable", "mark", time.Time{}, q.attempt, 0)
			}
		})
	}
}
func (q *QuotaSend) renewPermit() {
	timer := time.NewTicker(database.QuotaActiveLifetime / 3)
	defer timer.Stop()
	for {
		select {
		case <-q.done:
			return
		case <-timer.C:
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err := q.permit.flow.ctl.Renew(ctx, q.permit.grant)
			cancel()
			if err != nil {
				if !q.finished.Load() {
					q.permit.flow.sealed.Store(true)
					q.permit.wire.demand.decision("rejected", "ledger_unavailable", "renew", time.Time{}, q.attempt, 0)
				}
				return
			}
		}
	}
}
func validQuotaPayload(body []byte) bool {
	if !gjson.ValidBytes(body) {
		return false
	}
	v := gjson.ParseBytes(body)
	return v.IsObject() && providerUniqueJSON(v, 0)
}

func (q *QuotaSend) settle(c database.QuotaCompletion) {
	p := q.permit
	if p == nil {
		return
	}
	close(q.done)
	if c.Result != "transport_error" && c.Result != "interrupted" && c.Outcome != "unsent" {
		q.ConfirmWrite()
	}
	if c.Outcome == "unsent" {
		p.flow.abort(p.grant)
		return
	}
	if risk := quotaAttemptRisk(c); risk != "" {
		p.flow.sealed.Store(true)
		p.wire.demand.decision("rejected", risk, "completion", time.Time{}, q.attempt, 0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.flow.ctl.Settle(ctx, p.grant, c); err != nil {
		p.flow.sealed.Store(true)
		p.wire.demand.decision("rejected", "ledger_unavailable", "settle", time.Time{}, q.attempt, 0)
	}
}
