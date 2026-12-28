package auth

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/database"
)

func TestQuotaPlanStopAndRestart(t *testing.T) {
	s, _ := planRouteFixture(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			stop := s.StartQuotaPlanning(t.Context(), QuotaPlannerOptions{CollectOnly: true})
			for range 50 {
				s.RecordPlanDemand(database.QuotaDemandEvent{At: time.Now(), Kind: "arrival", Model: "demo", Scope: "1", Binding: "free", Protocol: "chat", LogicalID: "req"})
			}
			stop()
		})
	}
	wg.Go(s.Stop)
	wg.Wait()
	stop := s.StartQuotaPlanning(context.Background(), QuotaPlannerOptions{CollectOnly: true})
	defer stop()
	if s.QuotaPlanningEnabled() || s.quotaPlanning.Load() != nil {
		t.Fatal("orphan planner after Store.Stop")
	}
}

func TestQuotaPlanFollowerAndWaiterReuse(t *testing.T) {
	ctx := t.Context()
	observer, _, _ := quotaTestObserver(t)
	s := newPacedStore(3)
	s.db = observer.db
	defer s.schedulerAvailabilityHub().stop()
	p := &quotaPlanning{s: s, owner: "second", opts: QuotaPlannerOptions{PolicyVersion: 1}, wake: make(chan struct{}, 1), choices: make(chan planChoice, 3)}
	s.quotaPlanning.Store(p)
	defer s.quotaPlanning.Store(nil)
	now, err := s.db.QuotaPlanTime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.db.AcquireQuotaPlanLease(ctx, QuotaPlanPool, "first", 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := s.db.QuotaPlanStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(PlanReport{Stamp: stamp})
	plan := database.QuotaPlan{Pool: QuotaPlanPool, K: 0, PolicyVersion: 1, InputAt: now, StartsAt: now, ExpiresAt: now.Add(10 * time.Minute), Payload: payload, Segments: []database.QuotaPlanSegment{{Start: now, End: now.Add(time.Hour)}}}
	if _, err = s.PublishPlan(ctx, lease, plan); err != nil {
		t.Fatal(err)
	}
	if head, err := p.recompute(ctx); err != nil || head.Version != 1 || head.Term != lease.Term {
		t.Fatal("follower republished", head.Version, err)
	}
	q := pacedHooks()
	seen := 0
	q.Preview = func(_ context.Context, a *Account) (BudgetPreview, error) {
		seen++
		if seen <= 3 {
			return BudgetPreview{Reason: "credit_wait", Next: time.Now().Add(time.Millisecond)}, nil
		}
		return BudgetPreview{Ready: true, Weight: float64(4 - a.DBID), Concurrency: 1, Windows: []BudgetWindow{pacedWindow("long", now, 4-a.DBID, 1)}}, nil
	}
	var attempted []int64
	q.Reserve = func(_ context.Context, a *Account) (func(), error) {
		attempted = append(attempted, a.DBID)
		if a.DBID == 1 {
			s.InvalidateQuotaPlan("cooldown")
			return nil, database.ErrBudgetDenied
		}
		return func() {}, nil
	}
	a, _, _, err := s.WaitForDispatchAvailableForProvider(ctx, "", 3*time.Second, 0, nil, nil, SelectionOptions{Quota: q}, false)
	if err != nil || a == nil || a.DBID != 3 || len(attempted) != 2 || attempted[0] != 1 {
		t.Fatalf("expected weighted 1, then fallback 3, got %v err %v", attempted, err)
	}
	s.Release(a)
	counts, err := s.db.QuotaPlanChoices(ctx, QuotaPlanPool, 1)
	if err != nil || counts.Issued != 1 || len(p.choices) != 0 {
		t.Fatal("wrong issuance or stale choice", counts, err)
	}
}
func TestQuotaPlanDriftAndRetirement(t *testing.T) {
	s, _ := planRouteFixture(t)
	s.SetSchedulerMode(SchedulerModeQuotaPaced)
	p := &quotaPlanning{s: s, opts: QuotaPlannerOptions{PolicyVersion: 2}, wake: make(chan struct{}, 1)}
	s.quotaPlanning.Store(p)
	defer s.quotaPlanning.Store(nil)
	body := PlanReport{Stamp: "fingerprint", Policy: ChannelPolicy{Mode: "performance"}}
	plan := database.QuotaPlan{PolicyVersion: 2, Pool: QuotaPlanPool, InputAt: time.Now().Add(time.Hour)}
	plan.Payload, _ = json.Marshal(body)
	if err := s.planMetadata(plan, &PlanReport{}); !errors.Is(err, database.ErrQuotaPlanStale) {
		t.Fatal("accepted drift at same version")
	}
	p.opts.Policy = body.Policy
	for range 100 {
		s.InvalidateQuotaPlan("cooldown")
	}
	if !p.pending() || len(p.wake) != 1 {
		t.Fatal("lost wake or unbounded notifications")
	}
	if err := s.planMetadata(plan, &PlanReport{}); !errors.Is(err, database.ErrQuotaPlanStale) {
		t.Fatal("clock skew bypassed local retirement")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if p.retire(ctx) == nil || !p.pending() {
		t.Fatal("lost invalidation on failed write")
	}
	if err := p.retire(t.Context()); err != nil || p.pending() {
		t.Fatal("retirement recovery", err)
	}
}
