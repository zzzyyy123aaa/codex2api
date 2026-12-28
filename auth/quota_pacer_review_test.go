package auth

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/codex2api/database"
)

func TestQuotaPacedExternalRateCancellationAndJointExpiry(t *testing.T) {
	now := time.Unix(100, 0)
	w := database.NewBudgetWindow(BudgetWindow{Dimension: QuotaShort, Generation: "1",
		Target: 11, Standard: 1, External: 60, Reset: now.Add(11 * time.Minute), FreshUntil: now.Add(time.Hour)}, now)
	p := Preview([]BudgetWindow{w}, map[string]int64{QuotaShort: 1}, BudgetLimits{Safe: 1}, now)
	if p.Ready || p.Reason != "rate_zero" || p.Weight != 0 {
		t.Fatal("external demand consumes the whole rate", p)
	}
	w.External = 59
	if p = Preview([]BudgetWindow{w}, map[string]int64{QuotaShort: 1}, BudgetLimits{Safe: 1}, now); !p.Ready || p.Rate != 1 {
		t.Fatal(p)
	}
	slow := pacedWindow(QuotaLong, now, 168, 5)
	slow.Balance = 0
	for _, windows := range [][]BudgetWindow{{w, slow}, {slow, w}} {
		p = Preview(windows, map[string]int64{QuotaShort: 1, QuotaLong: BudgetPP}, BudgetLimits{Safe: 1}, now)
		if p.Ready || p.Reason != "credit_wait" || !p.Next.IsZero() {
			t.Fatal("joint deadline outlives the short window", p)
		}
	}
}

func TestQuotaPacedModeEpochAndReservation(t *testing.T) {
	s := &Store{}
	for _, mode := range []string{"round_robin", "fill_first", "remaining_quota", SchedulerModeReset5hFirst} {
		s.SetSchedulerMode(mode)
		if s.QuotaModeEpoch() != 0 || s.QuotaPaced() {
			t.Fatal("legacy-only changes affected admission", mode)
		}
	}
	s = newPacedStore(1)
	epoch := s.QuotaModeEpoch()
	s.SetSchedulerMode(SchedulerModeQuotaPaced)
	if epoch%2 != 1 || s.QuotaModeEpoch() != epoch {
		t.Fatal("same mode invalidated active permits")
	}
	q := pacedHooks()
	aborts := 0
	q.Reserve = func(context.Context, *Account) (func(), error) {
		s.SetSchedulerMode("fill_first")
		s.SetSchedulerMode(SchedulerModeQuotaPaced)
		return func() { aborts++ }, nil
	}
	got, _, _ := s.NextForSessionWithDispatchGuardForProvider(SelectionOptions{Quota: q}, "", 0, nil, nil)
	if got != nil || !errors.Is(q.Err(), ErrQuotaSelectionUnavailable) || aborts != 1 || s.QuotaModeEpoch() != epoch+2 ||
		s.accounts[0].GetOccupiedRequests() != 0 || len(s.quotaPacer.staged) != 0 || len(s.quotaPacer.current) != 0 {
		t.Fatal("pre-switch reservation survived", got, q.Err(), aborts)
	}
	s.SetSchedulerMode("round_robin")
	if a, why := s.AcquirePinnedAccountWithOptions(1, 0, nil, SelectionOptions{Quota: q}); a != nil || why != PinnedAccountQuotaUnavailable {
		t.Fatal("pinned dispatch downgraded to a legacy slot")
	}
}

func TestQuotaPacedWaitCannotDowngradeOrMigrate(t *testing.T) {
	for _, event := range []string{"mode", "rebind", "cancel"} {
		t.Run(event, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newPacedStore(2)
				defer s.schedulerAvailabilityHub().stop()
				s.SetAffinityMode(AffinityModeStrict)
				s.bindSessionAffinity("k", s.accounts[0], "")
				q := pacedHooks()
				other, cancel := context.WithCancel(t.Context())
				defer cancel()
				q.Context = other
				q.Preview = func(_ context.Context, a *Account) (BudgetPreview, error) {
					if a.DBID != 1 {
						t.Fatal("followed a new session owner while waiting")
					}
					return BudgetPreview{Reason: "capacity"}, nil
				}
				now := time.Now()
				time.AfterFunc(5*time.Millisecond, func() {
					switch event {
					case "mode":
						s.SetSchedulerMode("round_robin")
					case "rebind":
						s.bindSessionAffinity("k", s.accounts[1], "")
						s.notifySchedulerAvailability()
					case "cancel":
						cancel()
					}
				})
				got, _, _, err := s.WaitForDispatchAvailableForProvider(t.Context(), "k", time.Minute, 0, nil, nil, SelectionOptions{Quota: q}, false)
				want := ErrQuotaSelectionUnavailable
				if event == "cancel" {
					want = context.Canceled
				}
				if got != nil || !errors.Is(err, want) || time.Since(now) != 5*time.Millisecond || s.schedulerAvailabilityHub().waiters.Load() != 0 {
					t.Fatal(got, err, time.Since(now))
				}
			})
		})
	}
}

func TestQuotaPacedStrictRebindDuringReserve(t *testing.T) {
	s := newPacedStore(2)
	s.SetAffinityMode(AffinityModeStrict)
	s.bindSessionAffinity("k", s.accounts[0], "")
	q := pacedHooks()
	aborts := 0
	q.Reserve = func(context.Context, *Account) (func(), error) {
		s.bindSessionAffinity("k", s.accounts[1], "")
		return func() { aborts++ }, nil
	}
	a, _, _ := s.NextForSessionWithDispatchGuardForProvider(SelectionOptions{Quota: q}, "k", 0, nil, nil)
	if a != nil || !errors.Is(q.Err(), ErrQuotaSelectionUnavailable) || aborts != 1 ||
		s.accounts[0].GetOccupiedRequests() != 0 || s.accounts[1].GetOccupiedRequests() != 0 {
		t.Fatal("strict owner changed during hold", a, q.Err(), aborts)
	}
}

func TestQuotaPacedLastDispatchCanBegin(t *testing.T) {
	s := newPacedStore(1)
	a := s.accounts[0]
	a.SetDispatchCountLimit(1)
	q := pacedHooks()
	q.Preview = func(context.Context, *Account) (BudgetPreview, error) {
		return BudgetPreview{Ready: true, Weight: 1, Concurrency: 3}, nil
	}
	s.SetQuotaSelection(q)
	if got := s.Next(); got != a {
		t.Fatal("lost last valid dispatch")
	}
	defer s.Release(a)
	if s.Next() != nil || s.QuotaSafeLimit(a) != 3 || !a.GetDispatchCountSnapshot().Limited || a.Status == StatusCooldown {
		t.Fatal("dispatch count either escaped or blocked its own BeginSend")
	}
}

func TestQuotaPacedSlotBelongsToAccountInstance(t *testing.T) {
	s := newPacedStore(1)
	s.SetQuotaSelection(pacedHooks())
	s.SetSessionSlotBuffer(time.Second)
	s.SetSessionSlotBufferEnabled(true)
	defer s.SetSessionSlotBufferEnabled(false)
	old := s.Next()
	s.ReleaseForSession(old, "k")
	s.RemoveAccount(1)
	fresh := newFastSchedulerTestAccount(1, HealthTierHealthy, 100, 3)
	s.AddAccount(fresh)
	got, _ := s.NextForSessionWithFilter("k", 0, nil, nil)
	if got != fresh || fresh.OccupiedRequests.Load() != 1 || old.OccupiedRequests.Load() != 1 {
		t.Fatal("reloaded account stole a buffered slot")
	}
	s.SetSessionSlotBufferEnabled(false)
	if fresh.OccupiedRequests.Load() != 1 || old.OccupiedRequests.Load() != 0 {
		t.Fatal("buffer drain released a live slot")
	}
	s.Release(fresh)
}

func TestQuotaPacedLegacyScanStopsAtModeChange(t *testing.T) {
	for _, engine := range []string{"legacy", "shadow", "indexed", "pinned"} {
		t.Run(engine, func(t *testing.T) {
			s := newPacedStore(1)
			s.SetSchedulerMode("round_robin")
			filter := func(*Account) bool {
				s.SetSchedulerMode(SchedulerModeQuotaPaced)
				return true
			}
			var got *Account
			if engine == "pinned" {
				got, _ = s.AcquirePinnedAccount(1, 0, filter)
			} else {
				s.SetSchedulerEngine(engine)
				got = s.NextExcludingWithFilter(0, nil, filter)
			}
			if got != nil || s.accounts[0].GetOccupiedRequests() != 0 || !s.QuotaPaced() {
				t.Fatal("legacy admission escaped into quota mode")
			}
		})
	}
}

func TestQuotaPacedWeightedLayersAcrossEngines(t *testing.T) {
	for _, engine := range []string{"legacy", "shadow", "indexed"} {
		t.Run(engine, func(t *testing.T) {
			s := newPacedStore(3)
			s.SetSchedulerEngine(engine)
			q := pacedHooks()
			weight := [4]int{0, 5, 12, 18}
			q.Preview = func(_ context.Context, a *Account) (BudgetPreview, error) {
				return BudgetPreview{Ready: true, Weight: float64(weight[a.DBID]), Concurrency: 1}, nil
			}
			s.SetQuotaSelection(q)
			var counts [4]int
			for range 3500 {
				a := s.Next()
				if a == nil {
					t.Fatal("ready layer made no progress")
				}
				counts[a.DBID]++
				s.Release(a)
			}
			if counts != [4]int{0, 500, 1200, 1800} {
				t.Fatalf("weighted share %v", counts)
			}
		})
	}
}

func TestQuotaPacedInvalidSegmentCannotStageHistory(t *testing.T) {
	layer := make([]QuotaWeight, 65)
	for i := range layer {
		layer[i] = QuotaWeight{ID: int64(i + 1), Weight: 1}
	}
	var p quotaPacer
	for _, broken := range []QuotaWeight{{ID: 1, Weight: 1}, {ID: -1, Weight: 1}, {ID: 65, Weight: 0}} {
		layer[64] = broken
		id, _ := p.propose(layer, 0)
		if id != 0 || len(p.staged) != 0 || len(p.current) != 0 {
			t.Fatal("invalid layer changed history", id)
		}
	}
}

func TestQuotaPacedProbeCannotRefreshUnboundWindow(t *testing.T) {
	o, ref, binding := quotaTestObserver(t)
	ctx := t.Context()
	now := time.Now().UTC().Add(-time.Second)
	if err := o.BindSubject(ctx, ref, QuotaEvidence{Basis: "verified", SubscriptionID: "plan1", Workspace: "w1",
		Windows: []string{QuotaLong}, ValidFrom: now.Add(-time.Hour)}, 1); err != nil {
		t.Fatal(err)
	}
	w := pacedWindow(QuotaShort, now, 5, 5)
	long := pacedWindow(QuotaLong, now, 168, 1)
	if err := o.db.ConfigureQuotaBudget(ctx, database.QuotaBudget{Subject: binding.Subject, Limits: BudgetLimits{Safe: 1},
		Windows: []BudgetWindow{w, long}}, 0); err != nil {
		t.Fatal(err)
	}
	s := newPacedStore(1)
	s.db = o.db
	a := s.accounts[0]
	a.AccountID, a.CredentialGeneration = "w1", 1
	if QuotaAccountRef(a) != ref {
		t.Fatal("incorrect fixture identity")
	}
	sample := quotaSampleAt(time.Now().UTC(), w.Reset, 23)
	sample.Ref, sample.Source, sample.ProbeStartedAt = ref, "wham", sample.ReceivedAt
	if err := s.ObserveQuotaProbe(ctx, sample); !errors.Is(err, ErrQuotaUnmapped) {
		t.Fatal("probe refreshed a window outside the binding", err)
	}
	b, err := o.db.QuotaBudget(ctx, binding.Subject)
	if err != nil || len(b.Windows) != 2 || b.Windows[0].Used != 0 || b.Windows[1].Used != 0 {
		t.Fatal("unexpected ledger mutation", b, err)
	}
}
