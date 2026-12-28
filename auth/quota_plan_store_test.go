package auth

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/database"
	"github.com/google/uuid"
)

func TestQuotaPlanWorkerSelectionAndInvalidation(t *testing.T) {
	s, key := planRouteFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Add(-time.Second)
	id, err := s.db.InsertAccountWithCredentials(ctx, "forecast", map[string]any{"access_token": uuid.NewString(), "account_id": "work", "plan_type": "pro", "expires_at": now.Add(24 * time.Hour).Format(time.RFC3339), "models": []string{"sample"}, "allowed_api_key_ids": []int64{key}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.LoadAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	b := planRouteBinding(t, s, QuotaAccountRef(s.FindByID(id)))
	if err = s.db.ConfigureQuotaBudget(ctx, database.QuotaBudget{Subject: b.Subject, Limits: BudgetLimits{Safe: 3}, Windows: []BudgetWindow{pacedWindow("long", now, 168, 10)}}, 0); err != nil {
		t.Fatal(err)
	}
	k := DemandKey{Scope: strconv.FormatInt(key, 10), Model: "sample", Protocol: "responses", CostClass: "medium:4", Binding: "free"}
	opts := QuotaPlannerOptions{Batches: []KnownBatch{{Key: k, KnownAt: now, Start: now.Add(10 * time.Minute), Count: 1}}}
	if s.QuotaPlanningEnabled() {
		t.Fatal("planner enabled by default")
	}
	s.SetSchedulerMode(SchedulerModeQuotaPaced)
	stop := s.StartQuotaPlanning(ctx, opts)
	defer stop()
	var plan database.QuotaPlan
	until := time.Now().Add(10 * time.Second)
	for time.Now().Before(until) {
		plan, err = s.CurrentPlan(ctx)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || plan.Version != 1 || len(plan.Segments) < 168 {
		t.Fatal(err, plan.Version, len(plan.Segments), s.QuotaDecisions())
	}
	plan.Payload[0] = 0
	plan.Segments[0].Sent = 1234
	current, err := s.CurrentPlan(ctx)
	if err != nil || current.Segments[0].Sent == 1234 {
		t.Fatal(err)
	}
	// Waiting, retries and duplicate callbacks share one issuance and record.
	turn := &QuotaPlanTurn{}
	// Isolate issuance from the wall-clock cost of instrumented SQLite.
	// An expired lookup must fall back without advancing the sequence.
	expired, cancel := context.WithCancel(ctx)
	cancel()
	if o := s.planOrder(expired, nil, turn); o == nil || o.version != 0 || !o.early {
		t.Fatal("no safe fallback")
	}
	read, cancelRead := context.WithTimeout(ctx, 5*time.Second)
	defer cancelRead()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() {
			o := s.readPlanOrder(read, nil, turn)
			if o == nil || o.version != 1 {
				t.Error("no valid preference")
				return
			}
			o.record(id, false)
		})
	}
	wg.Wait()
	s.InvalidateQuotaPlan("reset")
	if _, err = s.CurrentPlan(ctx); !errors.Is(err, database.ErrQuotaPlanStale) {
		t.Fatal(err)
	}
	stop()
	if s.QuotaPlanningEnabled() {
		t.Fatal("planner survived stop")
	}
	counts, err := s.db.QuotaPlanChoices(ctx, QuotaPlanPool, 1)
	if err != nil || counts.Issued != 1 || counts.Recorded != 1 {
		t.Fatal(err, counts)
	}
	budget, err := s.db.QuotaBudget(ctx, b.Subject)
	if err != nil || budget.Windows[0].Pending != 0 {
		t.Fatal(err, "plan consumed live quota")
	}
}

func TestQuotaPlanFallbackRechecksAdmission(t *testing.T) {
	o, _, _ := quotaTestObserver(t)
	s := newPacedStore(2)
	s.db = o.db
	stop := s.StartQuotaPlanning(t.Context(), QuotaPlannerOptions{})
	defer stop()
	q := pacedHooks()
	s.SetQuotaSelection(q)
	now := time.Now()
	q.Preview = func(_ context.Context, a *Account) (BudgetPreview, error) {
		return BudgetPreview{Ready: true, Weight: 10, Concurrency: 2, Windows: []BudgetWindow{pacedWindow("long", now, 3-a.DBID, 1)}}, nil
	}
	var attempts []int64
	q.Reserve = func(_ context.Context, a *Account) (func(), error) {
		attempts = append(attempts, a.DBID)
		if a.DBID == 2 {
			return nil, database.ErrBudgetDenied
		}
		return func() {}, nil
	}
	a := s.Next()
	if a == nil || a.DBID != 1 || len(attempts) != 2 || attempts[0] != 2 {
		t.Fatal("missed weekly fallback or reservation", attempts)
	}
	s.Release(a)
	q.Reserve = func(context.Context, *Account) (func(), error) { return nil, database.ErrBudgetDenied }
	if s.Next() != nil {
		t.Fatal("budget bypass on forecast failure")
	}
	s.SetSchedulerMode("round_robin")
	if s.QuotaPlanningEnabled() {
		t.Fatal("legacy mode must not use plans")
	}
}
func TestQuotaPlanCostTrigger(t *testing.T) {
	v := database.QuotaProfile{Confidence: 1, HighPP: 1, Samples: 10}
	before := database.QuotaWindow{Profiles: []database.QuotaProfile{v}}
	if quotaCostChanged(before, before) {
		t.Fatal("stable observation triggered rebuild")
	}
	v.HighPP = 1.25
	if !quotaCostChanged(before, database.QuotaWindow{Profiles: []database.QuotaProfile{v}}) {
		t.Fatal("missing price trigger")
	}
}
func TestQuotaPlanBurstAndRetry(t *testing.T) {
	at := projectionStart
	k := freeDemand
	loads, err := ForecastDemand(ForecastInput{At: at, Hours: 1, Batches: []KnownBatch{{Key: k, Start: at.Add(50 * time.Minute), KnownAt: at, Count: 1}}})
	if err != nil || len(loads) != 1 {
		t.Fatal(err)
	}
	a := projectionAccount(1, 1)
	a.Expires = at.Add(30 * time.Minute)
	in := projectionInput(1, a)
	in.Loads = loads
	r, err := Replay(t.Context(), in, 0)
	if err != nil || r.Sent != 0 || len(r.Segments) != 3 || r.Segments[2].Misses != 1 {
		t.Fatal(r, err)
	}
	a = projectionAccount(1, 2)
	w := a.Budget.Windows[0]
	w.Dimension = "requests:logical:rule"
	w.Target = 1
	a.Budget.Windows = append(a.Budget.Windows, w)
	a.Costs[w.Dimension] = 1
	in = projectionInput(1, a)
	in.Loads[0].Attempts = 2
	r, err = Replay(t.Context(), in, 0)
	if err != nil || r.Sequence != 1 || r.Sent != 2 {
		t.Fatal(err, r)
	}
	in.Loads[0].Arrivals = 2
	r, err = Replay(t.Context(), in, 0)
	if err != nil || r.Sequence != 2 || r.Sent != 1 {
		t.Fatal(err, r)
	}
}
func TestQuotaPlanProjectedRateParity(t *testing.T) {
	r := weekAccount(1)
	for i := range r.Budget.Windows {
		r.Budget.Windows[i].FreshUntil = r.Budget.Windows[i].Reset
	}
	hits := 0
	for i := 0; i < 300; i++ {
		w := &r.Budget.Windows[1]
		w.Balance = int64(i%9) * 10000
		w.Pending = int64(i) * 50000
		at := projectionStart.Add(time.Duration(i)*time.Second + time.Duration(i)*time.Nanosecond)
		weight := projectedRate(r.Budget.Windows, r.Costs, r.Budget.Limits, at)
		if weight == 0 {
			continue
		}
		p := Preview(r.Budget.Windows, r.Costs, r.Budget.Limits, at)
		if !p.Ready || p.Weight != weight {
			t.Fatal(p, weight)
		}
		hits++
	}
	if hits < 100 {
		t.Fatal(hits)
	}
}
