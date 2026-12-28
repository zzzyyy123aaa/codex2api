package proxy

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/google/uuid"
)

func (d *quotaDemand) decision(action, reason, stage string, at time.Time, a database.QuotaAttempt, policy int64) {
	d.budgetDecision(action, reason, stage, at, a, policy, 0, "")
}

func (d *quotaDemand) budgetDecision(action, reason, stage string, at time.Time, a database.QuotaAttempt, policy, cluster int64, dim string) {
	if d == nil || d.flow == nil {
		return
	}
	l, ok := d.flow.ctl.(*quotaLedger)
	if !ok {
		return
	}
	if a.ID != "" {
		if metadata, found := l.quotes.Load(a.ID); found {
			q := metadata.(quotaQuote).r
			policy, cluster = q.PolicyVersion, q.ClusterVersion
		}
	}
	e := auth.QuotaDecision{Action: action, Reason: reason, Stage: stage, Source: a.Ref.Source, AccountID: a.Ref.AccountID, LogicalID: d.arrival.LogicalID, AttemptID: a.ID, RouteVersion: a.RouteVersion, PolicyVersion: cluster, SubjectPolicyVersion: policy, Dimension: dim}
	if at.After(time.Now()) {
		e.WaitMS = time.Until(at).Milliseconds()
	}
	l.store.RecordQuotaDecision(e)
}
func (d *quotaDemand) candidate(a *auth.Account) database.QuotaAttempt {
	a.Mu().RLock()
	ref := auth.QuotaAccountRefLocked(a)
	plan := quotaLabel(a.PlanType)
	a.Mu().RUnlock()
	if plan == "" {
		plan = "unknown"
	}
	return database.QuotaAttempt{Ref: ref, LogicalID: d.arrival.LogicalID, Model: d.arrival.Model, Plan: plan, Task: d.arrival.Task, Effort: d.arrival.Effort, InputBucket: d.arrival.InputBucket, StartedAt: d.observer.Now()}
}

// Reserve before taking the local slot. Only the matching physical attempt
// may claim it. A mapped model, different cost class or new generation must
// return the old hold first. A failed local acquire never commits a cursor.
func (d *quotaDemand) hold(ctx context.Context, a database.QuotaAttempt) (func(), error) {
	f := d.flow
	if f.cancelled() {
		return nil, context.Canceled
	}
	if f.sealed.Load() {
		return nil, QuotaAdmissionDenied("write_unknown")
	}
	w := QuotaWire{demand: d}
	a = w.numberAttempt(a)
	p, err := f.ctl.Reserve(ctx, a)
	if err != nil {
		return nil, err
	}
	h := &quotaHeld{a: a, p: p}
	f.mu.Lock()
	if f.reserved != nil || f.cancelled() || ctx.Err() != nil || p.AttemptID != a.ID || p.Lease == "" || !time.Now().Before(p.ExpiresAt) {
		f.mu.Unlock()
		f.abort(p)
		return nil, database.ErrQuotaConflict
	}
	f.reserved = h
	// Only outstanding reservations need cancellation callbacks. A turn on
	// a long-lived socket must not retain its ledger until the socket closes.
	h.stop = context.AfterFunc(f.downstream, f.release)
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		if f.reserved != h {
			f.mu.Unlock()
			return
		}
		f.reserved = nil
		h.stop()
		f.mu.Unlock()
		f.abort(p)
	}, nil
}
func selectionQuota(ctx context.Context) *auth.QuotaSelection {
	d := quotaDemandFrom(ctx)
	if d == nil || d.flow == nil {
		return nil
	}
	return &auth.QuotaSelection{
		PlanTurn: &d.planTurn,
		Context:  ctx,
		Bound: func(id int64) {
			if d.capture != nil && id > 0 {
				var route demandRoute
				route.lock("strict", id)
				d.capture.record(database.QuotaDemandEvent{Kind: "bound", Binding: route.binding, Subject: route.subject})
			}
		},
		Affinity: func(eligible, hit bool) {
			if d.capture != nil && eligible {
				d.capture.record(database.QuotaDemandEvent{Kind: "selection", ID: uuid.NewString(), Eligible: true, Hit: hit})
			}
		},
		Preview: func(ctx context.Context, a *auth.Account) (database.BudgetPreview, error) {
			if d.flow.sealed.Load() {
				return database.BudgetPreview{}, QuotaAdmissionDenied("write_unknown")
			}
			if l, ok := d.flow.ctl.(*quotaLedger); ok {
				q, v, err := l.quote(ctx, d.candidate(a))
				if errors.Is(err, auth.ErrQuotaUnmapped) || errors.Is(err, sql.ErrNoRows) || errors.Is(err, auth.ErrQuotaPrice) {
					return database.BudgetPreview{Reason: "quote_missing"}, nil
				}
				if err == nil && !v.Ready {
					d.budgetDecision("wait", v.Reason, "preview", v.Next, q.r.Attempt, q.r.PolicyVersion, q.r.ClusterVersion, v.Dimension)
				}
				return v, err
			}
			// A server-injected controller still must grant the actual reservation.
			return database.BudgetPreview{Ready: true, Concurrency: 1, Weight: 1}, nil
		},
		Reserve: func(ctx context.Context, a *auth.Account) (func(), error) { return d.hold(ctx, d.candidate(a)) },
		Decide: func(a *auth.Account, action, reason string, next time.Time) {
			var attempt database.QuotaAttempt
			if a != nil {
				attempt = d.candidate(a)
			}
			d.decision(action, reason, "selection", next, attempt, 0)
		},
	}
}
func takeQuotaPreferred(ctx context.Context, s *auth.Store, id, key int64, exclude map[int64]bool, filter auth.AccountFilter, policy auth.DispatchPolicy) *auth.Account {
	if !s.QuotaPaced() {
		return s.TakePreferredAccountWithDispatch(id, key, exclude, filter, policy)
	}
	if !QuotaEnforced(ctx) || exclude[id] {
		return nil
	}
	releaseQuotaSelection(ctx)
	opts := auth.SelectionOptions{Policy: policy, Quota: selectionQuota(ctx)}
	exact := func(a *auth.Account) bool { return a.ID() == id && (filter == nil || filter(a)) }
	a, _, _ := s.NextForSessionWithDispatchGuardForProvider(opts, "", key, exclude, exact)
	return a
}
