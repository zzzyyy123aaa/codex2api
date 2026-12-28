package main

import "slices"

// IDs are stable positive surrogate numbers from the frozen inventory. The
// same subscription may be bound more than once, but can enter only once.
type writer struct{ ID, Version int64 }

type evidence struct {
	ObservationDropped, ObservationFailed                                                         int64
	ExpectedWriters                                                                               []int64
	OfflineVerified, PerformanceVerified, RollbackVerified                                        bool
	Version                                                                                       int64
	Writers                                                                                       []writer
	Subjects, Active                                                                              []int
	BackupVerified, InventoryVerified, IsolationVerified                                          bool
	LedgerHealthy, PlannerHealthy, PlannerBenefit                                                 bool
	FullObservation, FullComparison, ShortReset                                                   bool
	BatchHours                                                                                    int
	WrongIdentity, Overspend, Duplicate, StalePenalty, Corruption, Bypass, UnauthorizedPaid, Leak int
	Windows                                                                                       []comparison
}

type sample struct {
	Arrivals, Success, Upstream429, WaitP95MS int64
}

type comparison struct {
	StartMinute, Minutes int64
	Comparable           bool
	Control, Trial       sample
}

func gateTemplate() evidence {
	return evidence{ExpectedWriters: []int64{}, Writers: []writer{}, Subjects: []int{}, Active: []int{}, Windows: make([]comparison, 2)}
}

func (s sample) valid() bool {
	return s.Arrivals >= 200 && s.Arrivals <= 1_000_000_000 && s.Success >= 0 && s.Success <= s.Arrivals && s.Upstream429 >= 0 && s.Upstream429 <= s.Arrivals && s.WaitP95MS >= 0 && s.WaitP95MS <= 30000
}

func (c comparison) valid() bool {
	return c.Comparable && c.StartMinute > 0 && c.StartMinute < 1<<40 && c.Minutes >= 15 && c.Minutes < 1<<30 && c.Trial.valid() && c.Control.valid()
}

func (c comparison) degraded() bool {
	a, b := c.Control, c.Trial
	// Keep exact strict thresholds at the boundary. Divide the denominator
	// instead of multiplying the numerator of a large rate by 100 or 200.
	return a.Success*b.Arrivals-b.Success*a.Arrivals > a.Arrivals*b.Arrivals/100 ||
		b.Upstream429*a.Arrivals-a.Upstream429*b.Arrivals > a.Arrivals*b.Arrivals/200 ||
		b.WaitP95MS-a.WaitP95MS > 5000
}

func (e evidence) evaluate() decision {
	hold := func(reason string) decision { return decision{Action: "hold", Reason: reason} }
	if !e.LedgerHealthy || e.WrongIdentity != 0 || e.Overspend != 0 || e.Duplicate != 0 || e.StalePenalty != 0 || e.Corruption != 0 || e.Bypass != 0 || e.UnauthorizedPaid != 0 || e.Leak != 0 {
		return decision{Action: "isolate", Reason: "safety_stop"}
	}
	if e.ObservationDropped != 0 || e.ObservationFailed != 0 {
		return hold("observation_incomplete")
	}
	if !e.PlannerHealthy {
		return decision{Action: "fallback", Reason: "keep_dual_windows"}
	}
	if !e.OfflineVerified || !e.PerformanceVerified || !e.RollbackVerified || len(e.ExpectedWriters) != len(e.Writers) ||
		!e.BackupVerified || !e.InventoryVerified || !e.IsolationVerified || e.Version < 1 || len(e.Writers) == 0 {
		return hold("readiness")
	}
	roster := make(map[int64]bool, len(e.ExpectedWriters))
	for _, id := range e.ExpectedWriters {
		if id <= 0 || roster[id] {
			return hold("writer_inventory")
		}
		roster[id] = true
	}
	for _, v := range e.Writers {
		if !roster[v.ID] {
			return hold("writer_inventory")
		}
		delete(roster, v.ID)
		if v.Version != e.Version {
			return hold("writer_version")
		}
	}
	if !e.FullObservation {
		return hold("observe_long_window")
	}
	ids := slices.Clone(e.Subjects)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	n := len(ids)
	active := slices.Clone(e.Active)
	slices.Sort(active)
	cur := len(active)
	if n == 0 || ids[0] <= 0 || cur > n || !slices.Equal(ids[:cur], active) {
		return hold("cohort")
	}
	steps := slices.Compact([]int{0, 1, (n + 9) / 10, (n + 1) / 2, n})
	i := slices.Index(steps, cur)
	if i < 0 {
		return hold("cohort")
	}
	if cur > 0 {
		if len(e.Windows) != 2 || !e.Windows[0].valid() || !e.Windows[1].valid() || e.Windows[0].StartMinute+e.Windows[0].Minutes != e.Windows[1].StartMinute {
			return hold("comparison")
		}
		if e.Windows[0].degraded() && e.Windows[1].degraded() {
			return hold("two_degraded_windows")
		}
		if e.BatchHours < 24 || !e.ShortReset {
			return hold("batch_observation")
		}
	}
	next := steps[min(i+1, len(steps)-1)]
	if next == n && !e.FullComparison {
		return hold("compare_long_window")
	}
	reason := "basic_order"
	if e.PlannerBenefit {
		reason = "review_planner"
	}
	if cur == n {
		reason = "maintain"
	}
	return decision{Action: "review", Reason: reason, NextSize: next}
}
