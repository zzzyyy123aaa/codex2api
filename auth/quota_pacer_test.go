package auth

import (
	"context"
	"errors"
	"math"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/codex2api/database"
)

func pacedWindow(dim string, now time.Time, hours, rate int64) BudgetWindow {
	return database.NewBudgetWindow(BudgetWindow{
		Dimension: dim, Generation: "1", Target: hours * rate * BudgetPP, Standard: BudgetPP,
		Reset: now.Add(time.Duration(hours) * time.Hour), FreshUntil: now.Add(time.Duration(hours) * time.Hour),
	}, now)
}

func TestQuotaPacedPreviewAndLimits(t *testing.T) {
	now := time.Unix(100, 0)
	for _, rate := range []int64{5, 12, 18} {
		w := []BudgetWindow{pacedWindow("5h", now, 5, rate+1), pacedWindow("week", now, 168, rate)}
		before := append([]BudgetWindow(nil), w...)
		cost := map[string]int64{"5h": BudgetPP, "week": BudgetPP}
		limits := BudgetLimits{Safe: 10, Service: 20 * time.Second}
		short := Preview(w, cost, limits, now)
		limits.Service = 300 * time.Second
		long := Preview(w, cost, limits, now)
		want := 1
		if rate > 5 {
			want = 2
		}
		if !short.Ready || !long.Ready || long.Cost != BudgetPP || short.Dimension != "week" ||
			short.Weight != float64(rate) || short.Concurrency != 1 || long.Concurrency != want {
			t.Fatalf("rate %d: short=%+v long=%+v", rate, short, long)
		}
		long.Windows[0].Balance = 42
		if !reflect.DeepEqual(w, before) {
			t.Fatal("preview mutated original")
		}
		limits.Active = want
		if p := Preview(w, cost, limits, now); p.Ready || p.Reason != "capacity" {
			t.Fatal(p)
		}
		limits.Active = 0
		limits.MixRate = 30
		limits.MaxRate = 8
		if p := Preview(w, cost, limits, now); p.Concurrency != 1 || p.Rate != min(8, float64(rate)) {
			t.Fatal(p)
		}
	}
}

func TestQuotaPacedDualWaitAndMissingEvidence(t *testing.T) {
	now := time.Unix(100, 0)
	w := []BudgetWindow{pacedWindow("5h", now, 5, 10), pacedWindow("week", now, 168, 5)}
	w[0].Balance, w[1].Balance = 0, 0
	limits := BudgetLimits{Safe: 1}
	cost := map[string]int64{"5h": BudgetPP, "week": BudgetPP}
	view := func(at time.Time) BudgetPreview { return Preview(w, cost, limits, at) }
	p := view(now)
	if p.Ready || p.Reason != "credit_wait" || p.Next.Sub(now) != 12*time.Minute || p.Dimension != "week" {
		t.Fatal(p)
	}
	if view(p.Next.Add(-time.Nanosecond)).Ready || !view(p.Next).Ready {
		t.Fatal("incorrect earliest joint deadline")
	}
	w[0].External = 8 * BudgetPP
	if p := view(now); p.Next.Sub(now) != 30*time.Minute || p.Dimension != "5h" {
		t.Fatal(p)
	}
	w[0].External = 10 * BudgetPP
	if p := view(now); p.Ready || !p.Next.IsZero() || p.Reason != "rate_zero" {
		t.Fatal(p)
	}
	w[0].External = 0
	w[1].Balance = BudgetPP
	w[0].Balance = BudgetPP
	w[1].FreshUntil = now
	if p := view(now); p.Ready || p.Reason != "observation_stale" {
		t.Fatal(p)
	}
	w[1].FreshUntil = w[1].Reset
	w[0].Reset = now
	if p := view(now); p.Ready || p.Reason != "observation_stale" {
		t.Fatal(p)
	}
	w[0].Reset = now.Add(5 * time.Hour)
	cost["week"] = 2*BudgetPP + 1
	if p := view(now); p.Ready || p.Reason != "burst_exceeded" {
		t.Fatal(p)
	}
	delete(cost, "5h")
	if p := view(now); p.Ready || p.Reason != "quote_missing" {
		t.Fatal(p)
	}
}

func TestQuotaPacedDebtMarginAndFraction(t *testing.T) {
	now := time.Unix(100, 0)
	w := pacedWindow("5h", now, 5, 10)
	w.Pause, w.Limit = 44*BudgetPP, 40*BudgetPP
	w.Used, w.Pending, w.Reserve = 34*BudgetPP, 3*BudgetPP, 2*BudgetPP
	if w.Remaining() != BudgetPP {
		t.Fatal(w.Remaining())
	}
	w.Used, w.Pending = math.MaxInt64, math.MaxInt64
	if w.Remaining() != 0 {
		t.Fatal("overflow")
	}
	w = pacedWindow("5h", now, 5, 10)
	w.Balance = -BudgetPP
	advanced := AdvanceWindow(w, now.Add(time.Minute))
	if advanced.Balance >= 0 || advanced.Balance <= w.Balance {
		t.Fatal("debt wasn't repaid before positive credit", advanced)
	}
	if p := Preview([]BudgetWindow{advanced}, map[string]int64{"5h": 1}, BudgetLimits{Safe: 1}, advanced.Last); p.Ready {
		t.Fatal(p)
	}
	advanced = AdvanceWindow(w, now.Add(2*time.Hour))
	if advanced.Balance != 2*BudgetPP || advanced.Remainder != 0 {
		t.Fatal("cap", advanced)
	}
	advanced.Pending = advanced.Target
	if got := AdvanceWindow(advanced, advanced.Last); got.Balance != 0 {
		t.Fatal("post-event clamp", got)
	}
	w = pacedWindow("week", now, 168, 1)
	w.Target = 2
	w.Standard = 1
	w.Balance = 0
	// Each of 10,000 advances is less than a unit. Losing the fixed
	// fraction at each write would keep the balance at zero forever.
	for n := 1; n <= 10000; n++ {
		w = AdvanceWindow(w, now.Add(time.Duration(n)*36*time.Second))
	}
	if w.Balance != 1 || w.Remainder <= 0 {
		t.Fatal("lost subunit credit", w)
	}
	last := AdvanceWindow(w, w.Reset.Add(20*time.Hour))
	if !last.Last.Equal(w.Reset) || last.Generation != w.Generation || last.Balance > 2 {
		t.Fatal("manufactured reset", last)
	}
	if AdvanceWindow(last, now) != last {
		t.Fatal("time moved backward")
	}
}

func TestQuotaPacedSpendBoundAndHardDimension(t *testing.T) {
	now := time.Unix(100, 0)
	w := pacedWindow("5h", now, 5, 5)
	hard := database.NewBudgetWindow(BudgetWindow{Dimension: "wallet", Generation: "2", Target: 3, HardOnly: true,
		Reset: w.Reset, FreshUntil: w.Reset}, now)
	limits := BudgetLimits{Safe: 1}
	if !Preview([]BudgetWindow{w, hard}, map[string]int64{"5h": BudgetPP, "wallet": 3}, limits, now).Ready {
		t.Fatal("wallet must not need bucket")
	}
	hard.Pending = 1
	if p := Preview([]BudgetWindow{w, hard}, map[string]int64{"5h": BudgetPP, "wallet": 3}, limits, now); p.Ready || p.Dimension != "wallet" {
		t.Fatal(p)
	}
	spent := 0
	for minElapsed := 0; minElapsed < 300; minElapsed++ {
		at := now.Add(time.Duration(minElapsed) * time.Minute)
		p := Preview([]BudgetWindow{w}, map[string]int64{"5h": BudgetPP}, limits, at)
		w = p.Windows[0]
		if p.Ready {
			w.Pending += BudgetPP
			w.Balance -= BudgetPP
			spent++
		}
		if spent > 1+minElapsed*5/60 {
			t.Fatalf("minute %d spent %d", minElapsed, spent)
		}
	}
	// The initial task spends the first of 25 units, leaving 24 to
	// accrue uniformly over five hours. The last fraction becomes a
	// whole task only at reset, where an observation is required.
	if want := 1 + 24*299/300; spent != want {
		t.Fatalf("spent %d, want %d before reset", spent, want)
	}
}

func TestQuotaPacedRetireFractionalProposals(t *testing.T) {
	var p quotaPacer
	layer := []QuotaWeight{{ID: 1, Weight: 0.1}, {ID: 2, Weight: 0.2}}
	_, first := p.propose(layer, 1)
	_, second := p.propose(layer, 2)
	_, third := p.propose(layer, 2)
	second(false)
	first(true)
	if len(p.staged) != 2 || p.staged[1].pending != 1 || p.staged[2].pending != 1 {
		t.Fatalf("lost outstanding reservation: %+v", p.staged)
	}
	before := p.current[1]
	for id := int64(3); id <= 5000; id++ {
		_, finish := p.propose([]QuotaWeight{{ID: id, Weight: 1}}, 0)
		finish(true)
	}
	if len(p.current) > 4097 || p.current[1] != before || before == 0 {
		t.Fatalf("history not bounded or live score pruned: count=%d before=%v after=%v", len(p.current), before, p.current[1])
	}
	third(false)
	if len(p.staged) != 0 {
		t.Fatalf("fractional proposals retained after release: %+v", p.staged)
	}
}

func TestQuotaPacedFairness(t *testing.T) {
	layer := []QuotaWeight{{1, 5, 0}, {2, 12, 0}, {3, 18, 0}}
	p := &quotaPacer{}
	id, cancel := p.propose(layer, 0)
	cancel(false)
	if again, finish := p.propose(layer, 0); again != id {
		t.Fatal("conflict advanced history")
	} else {
		finish(false)
	}
	got := [4]int{}
	for i := 0; i < 3500; i++ {
		id, commit := p.propose(layer, 0)
		commit(true)
		got[id]++
	}
	if got != [4]int{0, 500, 1200, 1800} {
		t.Fatal(got)
	}
	large := make([]QuotaWeight, 193)
	for i := range large {
		large[i] = QuotaWeight{ID: int64(i + 1), Weight: 1}
	}
	counts := map[int64]int{}
	p = &quotaPacer{}
	for range 1930 {
		id, commit := p.propose(large, 0)
		commit(true)
		counts[id]++
	}
	for i := range large {
		if counts[int64(i+1)] != 10 {
			t.Fatal("segment starvation", i, counts)
		}
	}
}

func newPacedStore(n int) *Store {
	s := (&Store{}).withMaxConcurrency(3)
	for i := 1; i <= n; i++ {
		s.accounts = append(s.accounts, newFastSchedulerTestAccount(int64(i), HealthTierHealthy, float64(110-i), 3))
	}
	s.SetSchedulerMode(SchedulerModeQuotaPaced)
	return s
}

func pacedHooks() *QuotaSelection {
	return &QuotaSelection{
		Preview: func(context.Context, *Account) (BudgetPreview, error) {
			return BudgetPreview{Ready: true, Weight: 1, Concurrency: 1}, nil
		},
		Reserve: func(context.Context, *Account) (func(), error) { return func() {}, nil },
	}
}

func TestQuotaPacedEnginesAndPriority(t *testing.T) {
	for _, engine := range []string{"legacy", "shadow", "indexed"} {
		t.Run(engine, func(t *testing.T) {
			s := newPacedStore(15)
			s.SetSchedulerEngine(engine)
			if s.Next() != nil {
				t.Fatal("unconfigured callbacks bypass")
			}
			if fast := s.getFastScheduler(); fast != nil && fast.Acquire() != nil {
				t.Fatal("index bypass")
			}
			q := pacedHooks()
			s.SetQuotaSelection(q)
			for _, lazy := range []bool{false, true} {
				s.SetLazyMode(lazy)
				seen := map[int64]int{}
				for range 30 {
					a := s.Next()
					if a == nil {
						t.Fatal("no ready candidate")
					}
					seen[a.DBID]++
					s.Release(a)
				}
				for i := int64(1); i <= 15; i++ {
					if seen[i] != 2 {
						t.Fatal("prefix or rank bias", seen)
					}
				}
			}
			s.accounts[14].SetSchedulerPriority(20)
			a := s.Next()
			if a != s.accounts[14] {
				t.Fatal("lost priority")
			}
			s.Release(a)
			s.accounts[14].DispatchPaused = 1
			a = s.NextExcludingWithFilter(0, map[int64]bool{1: true}, func(a *Account) bool { return a.DBID == 13 || a.DBID == 15 })
			if a != s.accounts[12] {
				t.Fatal("filter bypass")
			}
			s.Release(a)
			s.SetQuotaSelection(nil)
			for _, old := range []string{"round_robin", "remaining_quota", "fill_first", SchedulerModeReset5hFirst} {
				s.SetSchedulerMode(old)
				if s.QuotaPaced() || s.GetSchedulerMode() != old {
					t.Fatal(old)
				}
				a = s.Next()
				if a == nil {
					t.Fatal("legacy dispatch broken", old)
				}
				s.Release(a)
			}
		})
	}
}

func TestQuotaPacedStrictReclaimAndPinned(t *testing.T) {
	s := newPacedStore(2)
	a := s.accounts[0]
	s.SetSessionSlotBuffer(time.Second)
	s.SetSessionSlotBufferEnabled(true)
	defer s.SetSessionSlotBufferEnabled(false)
	s.SetAffinityMode(AffinityModeStrict)
	s.bindSessionAffinity("k", a, "")
	var reserved int
	q := pacedHooks()
	q.Reserve = func(ctx context.Context, acc *Account) (func(), error) { reserved++; return func() {}, nil }
	opts := SelectionOptions{Quota: q}
	next := func() *Account {
		got, _, _ := s.NextForSessionWithDispatchGuardForProvider(opts, "k", 0, nil, nil)
		return got
	}
	if next() != a {
		t.Fatal("binding ignored")
	}
	s.ReleaseForSession(a, "k")
	orig := q.Preview
	q.Preview = func(ctx context.Context, acc *Account) (BudgetPreview, error) {
		if acc == a {
			return BudgetPreview{Reason: "budget_exhausted"}, nil
		}
		return orig(ctx, acc)
	}
	if next() != nil {
		t.Fatal("strict binding escaped")
	}
	if got, _ := s.NextForContinuationWithDispatchForProvider(opts, "k", 0, nil, nil); got != nil {
		t.Fatal("continuation bypass")
	}
	if got, why := s.AcquirePinnedAccountWithOptions(1, 0, nil, opts); got != nil || why != PinnedAccountQuotaUnavailable {
		t.Fatal("pin bypass", why)
	}
	if a.GetActiveRequests() != 0 || a.GetOccupiedRequests() != 1 || reserved != 1 {
		t.Fatal("reserved blocked slot")
	}
	q.Preview = orig
	if next() != a || reserved != 2 || a.GetActiveRequests() != 1 || a.GetOccupiedRequests() != 1 {
		t.Fatal("slot reclaimed without reservation")
	}
	if got, _ := s.AcquirePinnedAccountWithOptions(1, 0, nil, opts); got != nil {
		t.Fatal("pin exceeded concurrency")
	}
	s.Release(a)
	if got, why := s.AcquirePinnedAccountWithOptions(1, 0, nil, opts); got != a || why != "" || reserved != 3 {
		t.Fatal("pin missed reservation")
	}
	s.Release(a)
}

func TestQuotaPacedRecheckAndConflict(t *testing.T) {
	s := newPacedStore(2)
	q := pacedHooks()
	opts := SelectionOptions{Quota: q}
	var abort int
	q.Reserve = func(ctx context.Context, a *Account) (func(), error) {
		if !s.quotaPacer.mu.TryLock() {
			t.Fatal("scheduler lock held during reservation")
		}
		s.quotaPacer.mu.Unlock()
		if a.DBID == 1 {
			atomic.StoreInt32(&a.Disabled, 1)
		}
		return func() { abort++ }, nil
	}
	a, _, _ := s.NextForSessionWithDispatchGuardForProvider(opts, "", 0, nil, nil)
	if a != s.accounts[1] || abort != 1 || s.accounts[0].GetOccupiedRequests() != 0 {
		t.Fatal("scope changed without compensation")
	}
	s.Release(a)
	q.Reserve = func(ctx context.Context, a *Account) (func(), error) { return nil, ErrQuotaSelectionUnavailable }
	if a, _, _ := s.NextForSessionWithDispatchGuardForProvider(opts, "", 0, nil, nil); a != nil || !errors.Is(q.Err(), ErrQuotaSelectionUnavailable) {
		t.Fatal("ledger failure bypass")
	}
}

func TestQuotaPacedWaitDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newPacedStore(2)
		defer s.schedulerAvailabilityHub().stop()
		now := time.Now()
		q := pacedHooks()
		orig := q.Preview
		q.Preview = func(ctx context.Context, a *Account) (BudgetPreview, error) {
			next := now.Add(time.Duration(3-a.DBID) * 100 * time.Millisecond)
			if time.Now().Before(next) {
				if a.GetOccupiedRequests() != 0 {
					t.Fatal("slot held while waiting")
				}
				return BudgetPreview{Reason: "credit_wait", Next: next}, nil
			}
			return orig(ctx, a)
		}
		opts := SelectionOptions{Quota: q}
		a, _, _, err := s.WaitForDispatchAvailableForProvider(t.Context(), "", time.Minute, 0, nil, nil, opts, false)
		if err != nil || a != s.accounts[1] || time.Since(now) != 100*time.Millisecond {
			t.Fatal(err, time.Since(now))
		}
		s.Release(a)
		q.Preview = func(context.Context, *Account) (BudgetPreview, error) { return BudgetPreview{Reason: "capacity"}, nil }
		now = time.Now()
		a, _, _, err = s.WaitForDispatchAvailableForProvider(t.Context(), "", time.Minute, 0, nil, nil, opts, false)
		if a != nil || err != nil && !errors.Is(err, context.DeadlineExceeded) || time.Since(now) != 30*time.Second {
			t.Fatal(err, time.Since(now))
		}
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(5*time.Millisecond, cancel)
		now = time.Now()
		a, _, _, err = s.WaitForDispatchAvailableForProvider(ctx, "", time.Minute, 0, nil, nil, opts, false)
		if a != nil || !errors.Is(err, context.Canceled) || time.Since(now) != 5*time.Millisecond {
			t.Fatal(err, time.Since(now))
		}
	})
}

func TestQuotaPacedConcurrentHandoff(t *testing.T) {
	s := newPacedStore(1)
	var acquired, aborted, grants atomic.Int64
	var group, ready sync.WaitGroup
	ready.Add(32)
	for range 32 {
		group.Go(func() {
			q := pacedHooks()
			q.Reserve = func(context.Context, *Account) (func(), error) {
				grants.Add(1)
				ready.Done()
				ready.Wait()
				return func() { aborted.Add(1) }, nil
			}
			a, _, _ := s.NextForSessionWithDispatchGuardForProvider(SelectionOptions{Quota: q}, "", 0, nil, nil)
			if a != nil {
				acquired.Add(1)
			}
		})
	}
	group.Wait()
	if acquired.Load() != 1 || grants.Load() != 32 || aborted.Load() != 31 {
		t.Fatal(acquired.Load(), grants.Load(), aborted.Load())
	}
	s.Release(s.accounts[0])
}

func TestQuotaPacedAutoPauseAndSafeLimit(t *testing.T) {
	s := newPacedStore(1)
	a := s.accounts[0]
	a.smartPacingEnabled = true
	a.DynamicConcurrencyLimit = 1
	a.groupBaseConcurrency = 6
	a.HealthTier = HealthTierWarm
	if limit := s.QuotaSafeLimit(a); limit != 3 {
		t.Fatalf("legacy pacing applied twice: %d", limit)
	}
	a.effectiveAutoPause5h = 0.9
	a.effectiveAutoPause7d = 0.85123456789
	a.autoPause5hGuardBandPercent = 5
	a.autoPause5hGuardConcurrency = 1
	a.CreditEnabled, a.CreditSkipUsageWindow, a.CreditsValid, a.CreditsUnlimited = true, true, true, true
	a.ignoreUsageLimitStatus = true
	a.UsagePercent5hValid = true
	a.UsagePercent5h = 88
	if limits := QuotaPauses(a); limits[QuotaShort] != 90*BudgetPP || limits[QuotaLong] != 85_123_456 {
		t.Fatal(limits)
	}
	if limit := s.QuotaSafeLimit(a); limit != 1 {
		t.Fatal("credit override bypassed critical band", limit)
	}
	a.UsagePercent5h = 90
	if limit := s.QuotaSafeLimit(a); limit != 0 {
		t.Fatal("credit override bypassed pause", limit)
	}
	a.AutoPause5hDisabled = true
	if _, exists := QuotaPauses(a)[QuotaShort]; exists {
		t.Fatal("disabled pause still active")
	}
	a.UsagePercent7dValid, a.UsagePercent7d = true, 100
	if limit := s.QuotaSafeLimit(a); limit != 0 {
		t.Fatal("ignored exhausted subscription", limit)
	}
}

func TestQuotaPacedRetryableReservationConflict(t *testing.T) {
	for _, err := range []error{database.ErrBudgetDenied, database.ErrQuotaConflict} {
		s := newPacedStore(2)
		s.accounts[0].SetSchedulerPriority(10)
		q := pacedHooks()
		var reserves []int64
		q.Reserve = func(_ context.Context, a *Account) (func(), error) {
			reserves = append(reserves, a.DBID)
			if a.DBID == 1 {
				return nil, err
			}
			return func() {}, nil
		}
		a, _, _ := s.NextForSessionWithDispatchGuardForProvider(SelectionOptions{Quota: q}, "", 0, nil, nil)
		if a != s.accounts[1] || q.Err() != nil || !reflect.DeepEqual(reserves, []int64{1, 2}) {
			t.Fatal("stale preview wasn't discarded", q.Err(), reserves)
		}
		s.Release(a)
	}
}

func TestQuotaPacedBindingCountsAgainstAllocation(t *testing.T) {
	s := newPacedStore(2)
	s.SetQuotaSelection(pacedHooks())
	s.SetAffinityMode(AffinityModeBounded)
	s.bindSessionAffinity("k", s.accounts[1], "")
	got, _ := s.NextForSessionWithFilter("k", 0, nil, nil)
	if got != s.accounts[1] {
		t.Fatal("soft binding lost")
	}
	s.Release(got)
	if got = s.Next(); got != s.accounts[0] {
		t.Fatal("soft binding did not debit share")
	}
	s.Release(got)
	q := pacedHooks()
	at := time.Now().Add(time.Minute)
	q.Preview = func(ctx context.Context, a *Account) (BudgetPreview, error) {
		if a.DBID == 2 {
			return BudgetPreview{Reason: "credit_wait", Next: at}, nil
		}
		return BudgetPreview{Ready: true, Weight: 1, Concurrency: 1}, nil
	}
	got, _, guard := s.NextForSessionWithDispatchGuardForProvider(SelectionOptions{Quota: q}, "k", 0, nil, nil)
	if got != s.accounts[0] || !guard.PreservesExisting() {
		t.Fatal("soft fallback lost binding guard")
	}
	s.Release(got)
}

func TestQuotaPacedCanceledReservationAborts(t *testing.T) {
	s := newPacedStore(1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q := pacedHooks()
	q.Context = ctx
	aborts := 0
	q.Reserve = func(context.Context, *Account) (func(), error) {
		cancel()
		return func() { aborts++ }, nil
	}
	a, _, _ := s.NextForSessionWithDispatchGuardForProvider(SelectionOptions{Quota: q}, "", 0, nil, nil)
	if a != nil || aborts != 1 || s.accounts[0].GetOccupiedRequests() != 0 || !errors.Is(q.Err(), context.Canceled) {
		t.Fatal("cancel leaked", aborts, q.Err())
	}
}

func TestQuotaPacedWeightedSegmentsAcrossEngines(t *testing.T) {
	// Three full segments and a singleton tail. Each segment has to
	// earn the sum of its member rates, including the tail segment.
	for _, engine := range []string{"legacy", "shadow", "indexed"} {
		t.Run(engine, func(t *testing.T) {
			s := newPacedStore(193)
			s.SetSchedulerEngine(engine)
			q := pacedHooks()
			rate := func(id int64) int { return int((id-1)%3) + 1 }
			q.Preview = func(_ context.Context, a *Account) (BudgetPreview, error) {
				return BudgetPreview{Ready: true, Concurrency: 1, Weight: float64(rate(a.DBID))}, nil
			}
			s.SetQuotaSelection(q)
			total := 0
			for _, a := range s.accounts {
				total += rate(a.DBID)
			}
			count := make(map[int64]int)
			for i := 0; i < 2*total; i++ {
				a := s.Next()
				if a == nil {
					t.Fatalf("no selection at %d", i)
				}
				count[a.DBID]++
				s.Release(a)
			}
			for _, a := range s.accounts {
				if count[a.DBID] != 2*rate(a.DBID) {
					t.Fatalf("id=%d allocated=%d want=%d", a.DBID, count[a.DBID], 2*rate(a.DBID))
				}
			}
		})
	}
}

func TestQuotaPacedMissingContinuationDoesNotMigrate(t *testing.T) {
	s := newPacedStore(2)
	q := pacedHooks()
	q.Reserve = func(context.Context, *Account) (func(), error) {
		t.Fatal("continuation reached Reserve without a binding")
		return nil, nil
	}
	a, _ := s.NextForContinuationWithDispatchForProvider(SelectionOptions{Quota: q}, "lost", 0, nil, nil)
	if a != nil || !errors.Is(q.Err(), ErrQuotaSelectionUnavailable) {
		t.Fatal("unbound continuation was routable")
	}
}
