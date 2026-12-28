package proxy

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

// Only validated, server-owned dimensions survive arrival. A route describes
// eligibility, never a claim on capacity or permission to replay.
type demandRoute struct {
	protocol, scope, binding, subject string
	needs                             int
}

func (r *demandRoute) lock(binding string, accountID int64) {
	r.binding = binding
	if accountID > 0 {
		r.subject = "account:" + strconv.FormatInt(accountID, 10)
	}
}

func responseDemandRoute(parent *database.ResponseBinding, owner int64) demandRoute {
	var r demandRoute
	if parent != nil {
		owner = parent.AccountID
	}
	if owner > 0 {
		r.lock("strict", owner)
	}
	return r
}

func providerDemandRoute(q providerRequest, plan providerPlan) demandRoute {
	r := demandRoute{scope: "provider:" + strconv.FormatInt(q.keyID, 10)}
	// Same key and alias can require different reachable model sets.
	for bit, needed := range [...]bool{q.needs.Stream, q.needs.Tools, q.needs.Parallel, q.needs.Vision, q.needs.Reasoning} {
		if needed {
			r.needs |= 1 << bit
		}
	}
	switch {
	case q.pinned > 0:
		r.lock("pinned", q.pinned)
	case q.binding.AccountID > 0:
		r.lock("strict", q.binding.AccountID)
	case !strings.HasPrefix(q.alias, auth.ProviderPrefix+"auto/"):
		r.binding = "manual"
		if len(plan.route.Targets) == 1 {
			r.lock("manual", plan.route.Targets[0].AccountID)
		}
	}
	return r
}

// An empty live set may still be valid demand. Test only declared eligibility
// on a copy, including the payload projection and paid fallback policy. Never
// pass these candidates to dispatch. Preview and key rejection produce none.
func providerCapacityDemand(q providerRequest, plan providerPlan, body []byte, err error) bool {
	if len(plan.decisions) == 0 || !(errors.Is(err, auth.ErrProviderBudget) || errors.Is(err, auth.ErrProviderUnavailable)) {
		return false
	}
	candidates := make(map[int64]auth.ProviderCandidate, len(plan.candidates))
	for id, c := range plan.candidates {
		c.Unavailable, c.BudgetBlocked = false, false
		candidates[id] = c
	}
	eligible, err := auth.ResolveRoute(plan.route, q.keyID, q.pinned, q.binding, q.needs, candidates)
	if err != nil || len(eligible) == 0 {
		return false
	}
	choice := eligible[0].Target
	_, err = providerPayload(body, q.chat, candidates[choice.AccountID].Resource, choice.Model)
	return err == nil
}

func personalDemandRoute(registration string) demandRoute {
	ref := database.QuotaPlanPersonalScope(registration)
	return demandRoute{scope: ref, binding: "personal", subject: ref}
}

type demandCapture struct {
	store                                *auth.Store
	observer                             *auth.QuotaObserver
	logical                              string
	written, timedOut, unknown, rejected atomic.Bool
	streamStatus                         atomic.Int64
	ended                                atomic.Bool
	// Published under the turn lock only after a successful control write.
	// Keep just the cancellation signal, never the request or its body.
	steerSent bool
	steerDone <-chan struct{}
}

func (d *quotaDemand) captureArrival(s *auth.Store, key int64, route demandRoute) {
	if d == nil || s == nil || !s.QuotaPlanningEnabled() {
		return
	}
	a := d.arrival
	if route.scope == "" {
		route.scope = strconv.FormatInt(key, 10)
	}
	if route.protocol == "" {
		route.protocol = a.Task
	}
	if route.binding == "" {
		route.binding = "free"
	}
	if a.Model == "" {
		a.Model = "unknown"
	}
	d.capture = &demandCapture{store: s, observer: d.observer, logical: a.LogicalID}
	class := a.Effort + ":" + strconv.Itoa(a.InputBucket)
	if route.needs != 0 {
		class += ":" + strconv.Itoa(route.needs)
	}
	s.RecordPlanDemand(database.QuotaDemandEvent{
		Pool: auth.QuotaPlanPool, LogicalID: a.LogicalID, Kind: "arrival", At: a.ArrivedAt,
		Model: a.Model, Protocol: route.protocol, Binding: route.binding, Subject: route.subject, Scope: route.scope,
		CostClass: class,
	})
}

func (p *demandCapture) record(e database.QuotaDemandEvent) {
	if p == nil {
		return
	}
	e.Pool, e.LogicalID, e.At = auth.QuotaPlanPool, p.logical, p.observer.Now()
	p.store.RecordPlanDemand(e)
}

func (q *QuotaSend) confirmPlanWrite() {
	if q == nil || q.capture == nil || !q.planWrite.CompareAndSwap(false, true) {
		return
	}
	q.capture.written.Store(true)
	q.capture.record(database.QuotaDemandEvent{Kind: "write", ID: q.attempt.ID})
}

// Only a matched terminal with native, exact input and cache evidence can
// contribute either side of the token ratio. The observer validates provider
// aliases before accepting them into the usage accumulator.
func (q *QuotaSend) planCacheEvidence(c database.QuotaCompletion) string {
	a := q.attempt
	u := c.Usage
	if u == nil {
		return "missing"
	}
	if !u.Valid() || u.Protocol != a.Protocol || q.meter.modelConflict ||
		u.ModelReported && c.Model != a.Model || c.InputTokens != u.Input.Value || c.CachedTokens != u.Cached.Value {
		return "conflict"
	}
	for _, field := range quotaFields(u) {
		if field.State == "invalid" || field.State == "conflict" {
			return "conflict"
		}
	}
	if u.Input.Estimated || u.Cached.Estimated {
		return "estimated"
	}
	if c.Result != "completed" || !u.ModelReported || u.Input.State != "known" || u.Cached.State != "known" {
		return "missing"
	}
	if u.Input.Value < u.Cached.Value || u.Total.State == "known" && !u.Total.Estimated && u.Total.Value < u.Input.Value {
		return "conflict"
	}
	if u.Input.Source == "bill" && u.Cached.Source == "bill" {
		return "known"
	}
	alias := q.observer.VerifiedCacheAlias(a, c.Model, u.Cached.Source)
	ok := false
	switch u.Protocol {
	case "responses":
		ok = u.Input.Source == "input_tokens" && (u.Cached.Source == "input_tokens_details.cached_tokens" || alias)
	case "chat":
		ok = u.Input.Source == "prompt_tokens" && (u.Cached.Source == "prompt_tokens_details.cached_tokens" || alias)
	}
	if !ok {
		return "conflict"
	}
	return "known"
}

func (q *QuotaSend) captureCompletion(c database.QuotaCompletion) {
	if q.capture == nil {
		return
	}
	if q.capture.steerSent || c.Outcome != "unsent" && c.Result != "transport_error" && c.Result != "interrupted" {
		q.confirmPlanWrite()
	} else if c.Outcome != "unsent" && !q.planWrite.Load() {
		q.capture.unknown.Store(true)
	}
	e := database.QuotaDemandEvent{Kind: "finish", ID: c.ID, Outcome: c.Outcome,
		ServiceMillis: max(0, c.FinishedAt.Sub(q.attempt.StartedAt).Milliseconds()), Cache: q.planCacheEvidence(c)}
	if e.Cache == "known" {
		e.InputTokens, e.CachedTokens = c.InputTokens, c.CachedTokens
	}
	q.capture.record(e)
	if q.capture.steerSent {
		// A successful steering write is not a successful successor. The
		// lease reports rejection, completion or interruption asynchronously.
		status := http.StatusOK
		switch c.Result {
		case "failed":
			status = http.StatusBadGateway
		case "interrupted":
			select {
			case <-q.capture.steerDone:
				status = logStatusClientClosed
			default:
				status = http.StatusBadGateway
			}
		}
		q.capture.finish(status, nil, nil)
	}
}

// A committed HTTP stream can fail after its 200 header. Only consider
// terminal outcomes, never the failed attempt preceding a transparent retry.
func demandStreamStatus(c *gin.Context, input *database.UsageLogInput) {
	if input == nil || !input.Stream || input.IsRetryAttempt || c == nil || c.Request == nil {
		return
	}
	if d := quotaDemandFrom(c.Request.Context()); d != nil && d.capture != nil {
		d.capture.streamStatus.Store(int64(input.StatusCode))
	}
}

func demandSelectionError(ctx context.Context, err error) {
	if d := quotaDemandFrom(ctx); d != nil && d.capture != nil && errors.Is(err, context.DeadlineExceeded) {
		d.capture.timedOut.Store(true)
	}
}

func finishDemand(ctx context.Context, status int, err error) {
	d := quotaDemandFrom(ctx)
	if d == nil || d.capture == nil {
		return
	}
	ctxErr := ctx.Err()
	if continuousRetryDeadlineExceeded(ctx) {
		ctxErr = context.DeadlineExceeded
	}
	d.capture.finish(status, ctxErr, err)
}

func (p *demandCapture) finish(status int, ctxErr, err error) {
	if !p.ended.CompareAndSwap(false, true) {
		return
	}
	if terminal := int(p.streamStatus.Load()); status < 400 && terminal >= 400 {
		status = terminal
	}
	outcome := "done"
	switch {
	case p.timedOut.Load() || errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		outcome = "timeout"
	case errors.Is(ctxErr, context.Canceled) || errors.Is(err, context.Canceled) || errors.Is(err, errResponsesWSClientGone) || status == logStatusClientClosed:
		outcome = "cancelled"
	case !p.written.Load() && p.unknown.Load():
		// The client saw a failure. There is no proof the server rejected it.
	case !p.written.Load() || status >= 400 || err != nil || p.rejected.Load():
		outcome = "rejected"
	}
	p.record(database.QuotaDemandEvent{Kind: "end", Outcome: outcome})
}

func finishHTTPDemand(c *gin.Context) {
	if d := quotaDemandFrom(c.Request.Context()); d != nil && d.capture != nil && c.Writer != nil {
		finishDemand(c.Request.Context(), c.Writer.Status(), nil)
	}
}
