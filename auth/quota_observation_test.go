package auth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/database"
)

var quotaEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func quotaSampleAt(at time.Time, reset time.Time, used float64) QuotaSample {
	return QuotaSample{Source: "http", Window: QuotaShort, ObservedAt: at, ReceivedAt: at, ResetAt: reset,
		Period: 5 * time.Hour, HasUsage: true, UsedPP: used, Confidence: 1}
}

func TestQuotaShadowPermutations(t *testing.T) {
	// 200 minutes, a short reset, a partial monthly window and mirrored frames.
	var events []QuotaSample
	for i := 0; i < 200; i++ {
		at := quotaEpoch.Add(time.Duration(i) * time.Minute)
		end := quotaEpoch.Add(100 * time.Minute)
		if i >= 100 {
			end = end.Add(5 * time.Hour)
		}
		a := quotaSampleAt(at, end, float64(i%100)/2)
		a.Sequence = int64(i + 1)
		b := a
		b.Window, b.Period, b.ResetAt, b.UsedPP = QuotaLong, 30*24*time.Hour, quotaEpoch.Add(30*24*time.Hour), float64(i)/4
		mirror := a
		mirror.Source = "codex.rate_limits"
		missing := b
		missing.HasUsage = false
		partial := a
		partial.ResetAt = time.Time{}
		events = append(events, a, b, mirror, missing, partial)
	}
	if len(events) != 1000 {
		t.Fatal(len(events))
	}
	run := func() map[string]database.QuotaWindow {
		state := map[string]database.QuotaWindow{}
		for _, s := range events {
			prev := state[s.Window]
			next, accepted := ObserveWindow(prev, "subject", s)
			if !accepted {
				continue
			}
			if prev.Generation == next.Generation && next.UsedPP < prev.UsedPP {
				t.Fatal("negative increment")
			}
			state[s.Window] = next
		}
		return state
	}
	want := run()
	if want[QuotaShort].Version != 200 || want[QuotaLong].Version != 200 || want[QuotaLong].UsedPP != 49.75 || want[QuotaShort].UsedPP != 49.5 {
		t.Fatal("duplicate, missing or lost sample")
	}
	rng := rand.New(rand.NewSource(20261225))
	for range 50 {
		rng.Shuffle(len(events), func(i, j int) { events[i], events[j] = events[j], events[i] })
		got := run()
		for k, x := range want {
			y := got[k]
			if y.Generation != x.Generation || y.Sequence != x.Sequence || y.UsedPP != x.UsedPP || y.Period != x.Period || !y.ResetAt.Equal(x.ResetAt) || !y.ObservedAt.Equal(x.ObservedAt) {
				t.Fatalf("unordered %s diverged", k)
			}
		}
	}
}

func TestQuotaShadowWindowSafety(t *testing.T) {
	s := quotaSampleAt(quotaEpoch, quotaEpoch.Add(3*time.Hour), 80)
	w, ok := ObserveWindow(database.QuotaWindow{}, "subject", s)
	if !ok {
		t.Fatal("missing baseline")
	}
	a := s
	a.UsedPP = 82
	a.ObservedAt = a.ObservedAt.Add(time.Minute)
	a.ReceivedAt = a.ObservedAt
	a.ResetAt = a.ResetAt.Add(time.Minute)
	v, ok := ObserveWindow(w, w.Subject, a)
	if !ok || v.Generation != w.Generation || v.ResetAt != w.ResetAt {
		t.Fatal("drift changed boundary")
	}
	for _, change := range []func(*QuotaSample){
		func(x *QuotaSample) { x.UsedPP = 0 }, func(x *QuotaSample) { x.UsedPP = math.NaN() }, func(x *QuotaSample) { x.UsedPP = 101 },
		func(x *QuotaSample) { x.Window = QuotaLong }, func(x *QuotaSample) { x.Period = 0 }, func(x *QuotaSample) { x.ResetAt = x.ResetAt.Add(time.Second) },
		func(x *QuotaSample) { x.ProbeStartedAt = quotaEpoch.Add(-time.Hour) }, func(x *QuotaSample) { x.ObservedAt = quotaEpoch.Add(-time.Second) },
	} {
		bad := a
		change(&bad)
		if _, ok := ObserveWindow(w, w.Subject, bad); ok {
			t.Fatal("accepted invalid recovery")
		}
	}
}

func quotaTestObserver(t *testing.T) (*QuotaObserver, database.QuotaRef, database.QuotaBinding) {
	t.Helper()
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "observer.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	o := NewQuotaObserver(db, QuotaOptions{Now: func() time.Time { return quotaEpoch.Add(time.Hour) }, Prior: func(database.QuotaClass, string) float64 { return .5 }})
	t.Cleanup(o.Close)
	ref := QuotaAccountRef(&Account{DBID: 1, AccountID: "w1", CredentialGeneration: 1})
	e := QuotaEvidence{Workspace: "w1", SubscriptionID: "plan1", Basis: "verified", Windows: []string{QuotaShort, QuotaLong}, ValidFrom: quotaEpoch.Add(-time.Hour)}
	b, err := ResolveQuotaSubject(ref, e)
	if err != nil {
		t.Fatal(err)
	}
	if err = o.BindSubject(t.Context(), ref, e, 0); err != nil {
		t.Fatal(err)
	}
	return o, ref, b
}

func TestQuotaShadowMappings(t *testing.T) {
	o, old, b := quotaTestObserver(t)
	ctx := t.Context()
	for i := range 100 {
		for _, id := range []string{"registration-A", "registration-B"} {
			r := database.QuotaRef{Source: "personal", RegistrationID: id, Platform: "codex", CredentialGeneration: int64(i + 1)}
			e := QuotaEvidence{Basis: "admin", SubscriptionID: "plan1", Workspace: "w1", Plan: "plus", Application: id, Windows: []string{QuotaShort}}
			mapped, err := ResolveQuotaSubject(r, e)
			if err != nil || mapped.Subject != b.Subject || mapped.AppScope == "" || !slices.Equal(mapped.Windows, []string{QuotaShort}) {
				t.Fatal("registration created quota", err)
			}
			if i == 0 {
				e.ValidFrom = quotaEpoch.Add(-time.Minute)
				if err = o.BindSubject(ctx, r, e, 0); err != nil {
					t.Fatal(err)
				}
			}
			s := quotaSampleAt(quotaEpoch, quotaEpoch.Add(time.Hour), 70)
			s.Ref, s.Source = r, "personal"
			o.RecordObservation(s)
			e.Plan = "pro"
			v, err := ResolveQuotaSubject(r, e)
			if err != nil || len(v.Windows) != 0 {
				t.Fatal("invented pro window")
			}
			e.SubscriptionID = "another"
			independent, err := ResolveQuotaSubject(r, e)
			if err != nil || independent.Subject == b.Subject {
				t.Fatal("merged independent subscriber")
			}
			if _, err = ResolveQuotaSubject(r, QuotaEvidence{}); !errors.Is(err, ErrQuotaUnmapped) {
				t.Fatal("inferred subscription")
			}
		}
	}
	o.Close()
	state, err := o.db.QuotaWindowState(ctx, b.Subject, QuotaShort)
	if err != nil || state.UsedPP != 70 || state.Version != 1 || o.Stats().Failed != 0 {
		t.Fatalf("duplicate registration usage: %v %+v", err, o.Stats())
	}
	changed := old
	changed.Workspace = quotaDigest("workspace", "w2")
	if _, err = o.binding(ctx, changed, quotaEpoch); !errors.Is(err, ErrQuotaUnmapped) {
		t.Fatal("unverified change")
	}
	if _, err = ResolveQuotaSubject(database.QuotaRef{Source: "provider", AccountID: 1, Platform: "codex"}, QuotaEvidence{SubscriptionID: "plan1", Workspace: "w1", Basis: "admin"}); err == nil {
		t.Fatal("unverified route")
	}
}

func TestQuotaShadowReconcileAndEstimate(t *testing.T) {
	o, ref, b := quotaTestObserver(t)
	ctx := t.Context()
	first := quotaSampleAt(quotaEpoch, quotaEpoch.Add(5*time.Hour), 70)
	first.Ref = ref
	first.Sequence = 1
	o.RecordObservation(first)
	class := database.QuotaClass{Plan: "plus", Model: "model", Task: "responses", Effort: "high", InputBucket: 1}
	next := first
	next.Sequence = 2
	next.UsedPP = 70.7
	next.ObservedAt, next.ReceivedAt = quotaEpoch.Add(5*time.Minute), quotaEpoch.Add(5*time.Minute)
	next.Aligned = true
	next.ExternalPP = .2
	for i := range 10 {
		id := fmt.Sprintf("attempt-%d", i)
		next.CoveredIDs = append(next.CoveredIDs, id)
		a := database.QuotaAttempt{ID: id, LogicalID: "d", Ordinal: i + 1, Ref: ref, Plan: class.Plan, Effort: class.Effort, Model: "requested", Task: class.Task, InputBucket: 1, StartedAt: quotaEpoch.Add(time.Minute)}
		o.StartAttempt(a)
		u := quotaTestUsageEvidence()
		o.FinishAttempt(database.QuotaCompletion{ID: id, Outcome: "billed", Model: class.Model, FinishedAt: quotaEpoch.Add(2 * time.Minute), Version: 1,
			Usage: &u, InputTokens: u.Input.Value, CachedTokens: u.Cached.Value, OutputTokens: u.Output.Value, ReasoningTokens: u.Reasoning.Value})
	}
	for range 10 {
		o.RecordObservation(next)
	}
	o.Close()
	if stats := o.Stats(); stats.Failed+stats.Dropped+stats.Unmapped != 0 {
		t.Fatalf("%+v", stats)
	}
	r, err := o.Report(ctx, b.Subject, QuotaShort)
	if err != nil || r.PendingPP != 0 || r.UsedPP != 70.7 || math.Abs(r.FastRate-8.4) > 1e-6 || len(r.Profiles) != 1 {
		t.Fatalf("report %+v err=%v", r, err)
	}
	q := r.Profiles[0]
	if q.Class != class || math.Abs(q.MeanPP-.05) > 1e-6 || q.Samples != 10 {
		t.Fatal("invalid estimate", q)
	}
}

func TestQuotaShadowProfileEvidence(t *testing.T) {
	for _, tc := range []struct {
		name                                         string
		aligned, externalKnown, modelReported, train bool
	}{
		{"unverified-attribution", false, true, true, false},
		{"unknown-external", true, false, true, false},
		{"missing-model", true, true, false, false},
		{"legacy-unverified-model", true, true, false, false},
		{"verified-external-zero", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, ref, b := quotaTestObserver(t)
			ctx := t.Context()
			s := quotaSampleAt(quotaEpoch, quotaEpoch.Add(5*time.Hour), 10)
			s.Ref = ref
			if err := o.apply(ctx, s); err != nil {
				t.Fatal(err)
			}
			a := database.QuotaAttempt{ID: "train", LogicalID: "d", Ref: ref, StartedAt: quotaEpoch.Add(time.Minute), Model: "requested"}
			if err := o.start(ctx, a); err != nil {
				t.Fatal(err)
			}
			// Token counts do not certify pp. Conversely, an independently
			// attributed pp interval does not require a token-based price.
			missing := database.QuotaCount{State: "missing"}
			u := database.QuotaUsage{Schema: 1, Protocol: "responses", ModelReported: tc.modelReported,
				Input: missing, Cached: missing, Output: missing, Reasoning: missing, Total: missing}
			c := database.QuotaCompletion{ID: a.ID, Outcome: "billed", FinishedAt: quotaEpoch.Add(2 * time.Minute), Model: "actual", Usage: &u}
			if !tc.modelReported {
				c.Model = a.Model
			}
			if tc.name == "legacy-unverified-model" {
				c.Usage = nil
			}
			if err := o.db.FinishQuotaAttempt(ctx, c); err != nil {
				t.Fatal(err)
			}
			s.ObservedAt = quotaEpoch.Add(5 * time.Minute)
			s.ReceivedAt = s.ObservedAt
			s.UsedPP = 11
			s.CoveredIDs = []string{a.ID}
			s.Aligned = tc.aligned
			s.HasExternalPP = tc.externalKnown
			if err := o.apply(ctx, s); err != nil {
				t.Fatal(err)
			}
			r, err := o.Report(ctx, b.Subject, s.Window)
			if err != nil || r.PendingPP != 0 || r.UsedPP != 11 || (len(r.Profiles) == 1) != tc.train {
				t.Fatalf("trusted coverage and model training confused: %+v %v", r, err)
			}
		})
	}
}

func TestQuotaShadowStableAndBusy(t *testing.T) {
	o, ref, b := quotaTestObserver(t)
	ctx := t.Context()
	s := quotaSampleAt(quotaEpoch, quotaEpoch.Add(5*time.Hour), 70)
	s.Ref, s.Source = ref, "wham"
	apply := func(minute int) {
		s.ObservedAt = quotaEpoch.Add(time.Duration(minute) * time.Minute)
		s.ProbeStartedAt, s.ReceivedAt = s.ObservedAt, s.ObservedAt
		if err := o.apply(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want float64, busy bool) {
		t.Helper()
		r, err := o.Report(ctx, b.Subject, s.Window)
		if err != nil || r.PendingPP != want || r.WouldPause != busy {
			t.Fatalf("report %+v %v", r, err)
		}
		if err := o.checkAdvisories(ctx); err != nil {
			t.Fatal(err)
		}
		rows := o.Advisories()
		if busy && (len(rows) != 1 || rows[0].Subject != b.Subject || !rows[0].WouldPause || rows[0].ProbeDue) || !busy && len(rows) != 0 {
			t.Fatalf("advisories after pending=%g: %+v", want, rows)
		}
	}
	apply(0)
	if err := o.start(ctx, database.QuotaAttempt{ID: "a", LogicalID: "x", StartedAt: quotaEpoch.Add(time.Minute), Ref: ref}); err != nil {
		t.Fatal(err)
	}
	apply(2)
	apply(3)
	check(.5, true)
	if err := o.db.FinishQuotaAttempt(ctx, database.QuotaCompletion{ID: "a", Outcome: "possible", CostsPP: map[string]float64{QuotaShort: .7}, FinishedAt: quotaEpoch.Add(4 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	apply(4)
	apply(5)
	check(.7, true)
	apply(6)
	check(0, false)
}

func TestQuotaShadowDelayedDispatchAndCompletion(t *testing.T) {
	o, ref, b := quotaTestObserver(t)
	ctx := t.Context()
	first := quotaSampleAt(quotaEpoch, quotaEpoch.Add(5*time.Hour), 70)
	first.Ref = ref
	if err := o.apply(ctx, first); err != nil {
		t.Fatal(err)
	}
	// The queue is behind the control plane: an operator changes the mapping
	// before the worker processes the old start. The original subject wins.
	switchAt := quotaEpoch.Add(4 * time.Minute)
	newRef := QuotaAccountRef(&Account{DBID: 1, AccountID: "w2", CredentialGeneration: 2})
	e := QuotaEvidence{Basis: "admin", Workspace: "w2", SubscriptionID: "plan2", ValidFrom: switchAt, Windows: []string{QuotaShort}}
	if err := o.BindSubject(ctx, newRef, e, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := o.binding(ctx, ref, switchAt); !errors.Is(err, ErrQuotaUnmapped) {
		t.Fatal("old workspace still maps", err)
	}
	if err := o.start(ctx, database.QuotaAttempt{ID: "old", LogicalID: "req", StartedAt: switchAt.Add(-time.Minute), Ref: ref}); err != nil {
		t.Fatal(err)
	}
	a, _, err := o.db.QuotaAttemptByID(ctx, "old")
	if err != nil || a.Subject != b.Subject || a.BindingVersion != 1 {
		t.Fatal("incorrect attribution", err)
	}
	late := quotaSampleAt(switchAt.Add(time.Minute), first.ResetAt, 71)
	late.Ref = ref
	late.Ref.SentAt = a.StartedAt
	if err := o.apply(ctx, late); err != nil {
		t.Fatal(err)
	}
	if r, err := o.Report(ctx, b.Subject, QuotaShort); err != nil || r.UsedPP != 71 {
		t.Fatalf("late response attributed to replacement: %+v %v", r, err)
	}
	// Another account sharing the old subscription observes the next reset.
	peer := ref
	peer.AccountID = 2
	e.SubscriptionID, e.Workspace = "plan1", "w1"
	if err := o.BindSubject(ctx, peer, e, 0); err != nil {
		t.Fatal(err)
	}
	next := quotaSampleAt(first.ResetAt, first.ResetAt.Add(5*time.Hour), 2)
	next.Ref = peer
	if err := o.apply(ctx, next); err != nil {
		t.Fatal(err)
	}
	if err := o.db.FinishQuotaAttempt(ctx, database.QuotaCompletion{ID: "old", Version: 1, Outcome: "possible", CostsPP: map[string]float64{QuotaShort: .7}, FinishedAt: first.ResetAt.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	report, err := o.Report(ctx, b.Subject, QuotaShort)
	if err != nil || report.PendingPP != 0 || report.PreviousPP != .7 || report.UsedPP != 2 || report.InFlight != 0 {
		t.Fatalf("old completion leaked across reset: %+v %v", report, err)
	}
}

func TestQuotaShadowQueueClose(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	o := NewQuotaObserver(nil, QuotaOptions{QueueSize: 1, OnDemand: func(database.QuotaDemand) { once.Do(func() { close(entered); <-release }) }})
	o.RecordDemand(database.QuotaDemand{})
	<-entered
	o.RecordDemand(database.QuotaDemand{})
	o.RecordDemand(database.QuotaDemand{})
	if o.Stats().Dropped != 1 {
		t.Fatal("overflow not observable")
	}
	close(release)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { o.Close(); o.FinishAttempt(database.QuotaCompletion{}) })
	}
	wg.Wait()
	if o.Stats().Dropped != 21 {
		t.Fatal("late submit not counted")
	}
}

func TestQuotaShadowPricedLedger(t *testing.T) {
	o, _, _ := quotaTestObserver(t)
	ctx := context.Background()
	ref := database.QuotaRef{Source: "provider", AccountID: 11, Platform: "deepseek", Product: "api", BillingScope: "project-one"}
	a := database.QuotaAttempt{ID: "charged", LogicalID: "d", RouteVersion: 9, Ref: ref, StartedAt: quotaEpoch}
	o.StartAttempt(a)
	usage := quotaTestUsageEvidence()
	usage.Cached.Value = 200
	o.FinishAttempt(database.QuotaCompletion{ID: a.ID, Model: "actual", Outcome: "billed", FinishedAt: quotaEpoch.Add(time.Second), InputTokens: 1000, CachedTokens: 200, OutputTokens: 100, ReasoningTokens: usage.Reasoning.Value, Usage: &usage})
	o.Close()
	if o.Stats().Failed != 0 {
		t.Fatal(o.Stats())
	}
	card := QuotaPrice{Platform: ref.Platform, Product: ref.Product, Model: "actual", Unit: "CNY", Version: "v1", Scale: 1000000,
		Tiers: []QuotaPriceTier{{Name: "base", InputPerMillion: 1000000, CachedPerMillion: 500000, OutputPerMillion: 2000000}}}
	for range 2 {
		if err := o.RecordPricedAttempt(ctx, a.ID, "bill1", "", time.Time{}, card); err != nil {
			t.Fatal(err)
		}
	}
	ref.AccountID = 12
	b, err := ResolveQuotaSubject(ref, QuotaEvidence{})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := o.db.QuotaBills(ctx, b.Subject, "CNY")
	if err != nil || len(rows) != 1 || rows[0].Amount != 1100 || rows[0].RouteVersion != 9 || rows[0].AttemptID != a.ID {
		t.Fatal("wrong cumulative charges", err)
	}
	if QuotaModelScope(b, "m1") == QuotaModelScope(b, "m2") {
		t.Fatal("model scope collapsed")
	}
	if err := o.RecordPricedAttempt(ctx, a.ID, "another", "", time.Time{}, card); !errors.Is(err, database.ErrQuotaConflict) {
		t.Fatal("different event charged the entire attempt twice", err)
	}
}

func TestQuotaShadowProviderOutOfOrder(t *testing.T) {
	o, _, _ := quotaTestObserver(t)
	ref := database.QuotaRef{Source: "provider", AccountID: 22, Platform: "deepseek", Product: "api", BillingScope: "project"}
	later, err := o.binding(t.Context(), ref, quotaEpoch.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	earlier, err := o.binding(t.Context(), ref, quotaEpoch)
	if err != nil || earlier.Subject != later.Subject || earlier.Version != later.Version {
		t.Fatalf("delayed attempt lost immutable scope: %v", err)
	}
	ref.BillingScope = "changed"
	if _, err = o.binding(t.Context(), ref, quotaEpoch); !errors.Is(err, ErrQuotaUnmapped) {
		t.Fatal("retargeted provider scope")
	}
}

func TestQuotaShadowSameTimestamp(t *testing.T) {
	o, ref, b := quotaTestObserver(t)
	ctx := t.Context()
	s := quotaSampleAt(quotaEpoch, quotaEpoch.Add(5*time.Hour), 10)
	s.Ref = ref
	if err := o.apply(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.UsedPP, s.ExternalPP = 12, 3
	if err := o.apply(ctx, s); !errors.Is(err, ErrQuotaInterval) {
		t.Errorf("external use greater than same-timestamp delta: %v", err)
	}
	s.ExternalPP = 0
	if err := o.apply(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.ObservedAt = quotaEpoch.Add(time.Minute)
	s.ReceivedAt = s.ObservedAt
	s.UsedPP = 13
	if err := o.apply(ctx, s); err != nil {
		t.Fatal(err)
	}
	r, err := o.Report(ctx, b.Subject, QuotaShort)
	if err != nil || math.Abs(r.FastRate-180) > 1e-6 {
		t.Fatalf("same timestamp rate %v, want 180: %v", r.FastRate, err)
	}
}
