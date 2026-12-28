package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/codex2api/database"
)

const quotaResetTolerance = time.Minute

// QuotaSample contains only the fields actually present in ONE source window.
// A missing value is different from a zero observation. CoveredIDs are accepted
// only from a trusted billing integration, never from client headers.
type QuotaSample struct {
	Ref                                             database.QuotaRef
	Window, Source                                  string
	ObservedAt, ReceivedAt, ProbeStartedAt, ResetAt time.Time
	Sequence                                        int64
	Period                                          time.Duration
	HasUsage                                        bool
	UsedPP, Confidence, PrecisionPP, ExternalPP     float64
	CoveredIDs                                      []string
	// The integration certifies a complete attribution of the measured interval.
	Aligned bool
	// A reported zero is evidence of no external use. A missing value is not.
	HasExternalPP bool
}

func (o *QuotaObserver) Now() time.Time {
	if o == nil {
		return time.Now()
	}
	return o.now()
}

func (s QuotaSample) at() time.Time {
	if !s.ObservedAt.IsZero() {
		return s.ObservedAt
	}
	if !s.ProbeStartedAt.IsZero() {
		return s.ProbeStartedAt
	}
	return s.ReceivedAt
}
func (s QuotaSample) valid() bool {
	at := s.at()
	if !s.HasUsage || s.ReceivedAt.IsZero() || at.IsZero() || at.After(s.ReceivedAt.Add(time.Minute)) ||
		!s.ResetAt.After(at) || s.ResetAt.Sub(at) > s.Period+quotaResetTolerance ||
		s.ResetAt.Unix() <= 0 || s.Sequence < 0 || !(s.UsedPP >= 0 && s.UsedPP <= 100) ||
		!(s.Confidence > 0 && s.Confidence <= 1) || !(s.PrecisionPP >= 0 && s.PrecisionPP <= 100) ||
		!(s.ExternalPP >= 0 && s.ExternalPP <= 100) || !providerLabel(s.Source) || s.ProbeStartedAt.After(s.ReceivedAt) {
		return false
	}
	switch s.Window {
	case QuotaShort:
		return s.Period == 5*time.Hour
	case QuotaLong:
		return s.Period == 7*24*time.Hour || IsMonthlyWindowSeconds(int64(s.Period/time.Second))
	case QuotaSpark:
		return s.Period > 0 && s.Period <= 31*24*time.Hour
	}
	return false
}

// ObserveWindow orders a single window. It neither changes the other windows
// nor touches the old account/scheduler. Replays are safe across instances.
// An unconfirmed rollover is not a grant of a fresh window.
func ObserveWindow(prev database.QuotaWindow, subject string, s QuotaSample) (database.QuotaWindow, bool) {
	if subject == "" || !s.valid() {
		return prev, false
	}
	at, reset := s.at().UTC(), s.ResetAt.UTC()
	first := prev.Version == 0
	gen := reset.Unix()
	stable := at
	seq := s.Sequence
	if !first {
		if prev.Subject != subject || prev.Window != s.Window {
			return prev, false
		}
		diff := reset.Sub(prev.ResetAt)
		if diff > quotaResetTolerance {
			// A future boundary alone could represent jitter or a changed plan.
			// Both observation and any unsequenced probe must cross the old end.
			if at.Before(prev.ResetAt) || (!s.ProbeStartedAt.IsZero() && s.ProbeStartedAt.Before(prev.ResetAt)) {
				return prev, false
			}
		} else {
			if diff < -quotaResetTolerance || s.Period != prev.Period || !at.Before(prev.ResetAt) || s.UsedPP < prev.UsedPP {
				return prev, false
			}
			if seq > 0 && prev.Sequence > 0 {
				if seq < prev.Sequence || seq == prev.Sequence && (len(s.CoveredIDs) == 0 || !at.Equal(prev.ObservedAt) || s.UsedPP != prev.UsedPP) {
					return prev, false
				}
				if at.Before(prev.ObservedAt) {
					at = prev.ObservedAt
				}
			} else {
				if !s.ProbeStartedAt.IsZero() && s.ProbeStartedAt.Before(prev.ObservedAt) {
					return prev, false
				}
				if at.Before(prev.ObservedAt) || at.Equal(prev.ObservedAt) && s.UsedPP == prev.UsedPP && len(s.CoveredIDs) == 0 {
					return prev, false
				}
				seq = max(seq, prev.Sequence)
			}
			reset, gen = prev.ResetAt, prev.Generation
			if s.UsedPP == prev.UsedPP && !prev.StableSince.IsZero() {
				stable = prev.StableSince
			}
		}
	}
	next := database.QuotaWindow{Subject: subject, Window: s.Window, Generation: gen, Source: s.Source, Version: prev.Version + 1,
		ReceivedAt: s.ReceivedAt.UTC(), ObservedAt: at, ProbeStartedAt: s.ProbeStartedAt.UTC(), ResetAt: reset, StableSince: stable,
		Period: s.Period, UsedPP: s.UsedPP, Confidence: s.Confidence, Sequence: seq}
	// Do not include the transport or receipt time when the upstream supplies
	// a timestamp. A mirror of the same sample has the very same identity.
	next.DedupKey = quotaDigest(subject, s.Window, strconv.FormatInt(gen, 10), strconv.FormatInt(seq, 10),
		strconv.FormatInt(at.UnixNano(), 10), strconv.FormatFloat(s.UsedPP, 'g', -1, 64))
	if len(s.CoveredIDs) > 0 {
		ids := slices.Clone(s.CoveredIDs)
		slices.Sort(ids)
		next.DedupKey = quotaDigest(next.DedupKey, quotaDigest(slices.Compact(ids)...))
	}
	if next.DedupKey == prev.DedupKey {
		return prev, false
	}
	return next, true
}

func (o *QuotaObserver) apply(ctx context.Context, s QuotaSample) error {
	when := s.at()
	if !s.ProbeStartedAt.IsZero() {
		when = s.ProbeStartedAt
	} else if !s.Ref.SentAt.IsZero() {
		// Responses can arrive after a binding was replaced. Server Date
		// can also have lower precision than the original dispatch time.
		when = s.Ref.SentAt
	}
	b, err := o.binding(ctx, s.Ref, when)
	if err != nil {
		return err
	}
	if !slices.Contains(b.Windows, s.Window) || (s.Ref.Source == "personal" && (s.Source == "wham" || s.Source == "wham_snapshot")) {
		o.ignored.Add(1)
		return nil
	}
	for range 6 {
		prev, err := o.db.QuotaWindowState(ctx, b.Subject, s.Window)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		next, ok := ObserveWindow(prev, b.Subject, s)
		if !ok {
			o.ignored.Add(1)
			return nil
		}
		var pending []database.QuotaPending
		if len(s.CoveredIDs) > 0 || (s.Source == "wham" && prev.Source == "wham" && prev.UsedPP == s.UsedPP) {
			pending, err = o.db.QuotaPendingFor(ctx, b.Subject, s.Window)
			if err != nil {
				return err
			}
		}
		covered, counts := quotaCoverage(prev, &next, s, pending, o.opts.Delay)
		if len(covered) == 0 && prev.Version > 0 && prev.ObservedAt.Equal(next.ObservedAt) && prev.UsedPP == next.UsedPP && prev.Sequence == next.Sequence {
			o.ignored.Add(1)
			return nil
		}
		if err = quotaEstimate(prev, &next, s, counts); err != nil {
			return err
		}
		err = o.db.ReconcileWindow(ctx, next, prev.Version, covered)
		if err == nil {
			if s := o.planner.Load(); s != nil && s.QuotaPlanningEnabled() && quotaCostChanged(prev, next) {
				s.InvalidateQuotaPlan("cost_change")
			}
		}
		if !errors.Is(err, database.ErrQuotaConflict) {
			return err
		}
	}
	return database.ErrQuotaConflict
}

// A stable reading is eligible for calibration only after *two* observations
// after the last completion plus the reporting delay. The store rechecks for
// concurrent attempts under its subject lock. Time alone never removes P.
func quotaCoverage(prev database.QuotaWindow, next *database.QuotaWindow, s QuotaSample, pending []database.QuotaPending, delay time.Duration) ([]string, map[database.QuotaClass]int64) {
	if prev.Generation != next.Generation {
		return nil, nil
	}
	ids := make(map[string]bool, len(s.CoveredIDs))
	for _, id := range s.CoveredIDs {
		ids[id] = true
	}
	explicit := len(ids) > 0
	aligned := explicit && s.Aligned && (s.HasExternalPP || s.ExternalPP > 0)
	stable := !explicit && next.ObservedAt.After(prev.ObservedAt) && next.UsedPP == prev.UsedPP && next.Source == "wham" && prev.Source == "wham"
	counts := make(map[database.QuotaClass]int64)
	versions := make(map[string]int64)
	var covered []string
	for _, p := range pending {
		if p.Generation != next.Generation {
			continue
		}
		if p.FinishedAt.IsZero() || prev.ObservedAt.Before(p.FinishedAt.Add(delay)) {
			stable = false
		}
		if explicit && !ids[p.AttemptID] {
			continue
		}
		if p.StartedAt.After(next.ObservedAt) {
			aligned = false
			continue
		}
		covered = append(covered, p.AttemptID)
		versions[p.AttemptID] = p.Version
		if p.Outcome != "billed" || !p.ModelReported || p.Class.Model == "" || p.FinishedAt.IsZero() || p.FinishedAt.After(next.ObservedAt) || p.StartedAt.Before(prev.ObservedAt) {
			aligned = false
		}
		counts[p.Class]++
	}
	if len(covered) == 0 {
		return nil, nil
	}
	if explicit {
		next.Coverage = "explicit"
		next.CoverageVersions = versions
		if aligned && len(covered) == len(ids) {
			return covered, counts
		}
		return covered, nil
	}
	if stable {
		next.Coverage = "calibrated"
		next.CoverageVersions = versions
		next.StableSince = prev.ObservedAt
		return covered, nil
	}
	return nil, nil
}

func quotaEstimate(prev database.QuotaWindow, next *database.QuotaWindow, s QuotaSample, counts map[database.QuotaClass]int64) error {
	var est QuotaEstimator
	if len(prev.Estimator) > 0 && json.Unmarshal(prev.Estimator, &est) != nil {
		return ErrQuotaInterval
	}
	if next.Generation != prev.Generation {
		if err := est.ResetGeneration(next.Generation, next.ObservedAt); err != nil {
			return err
		}
	} else {
		delta := next.UsedPP - prev.UsedPP
		if s.ExternalPP > delta+quotaPPEpsilon {
			return ErrQuotaInterval
		}
		interval := QuotaInterval{From: prev.ObservedAt, To: next.ObservedAt, Generation: next.Generation,
			DeltaPP: delta, ExternalPP: min(delta, s.ExternalPP), PrecisionPP: s.PrecisionPP, Counts: counts}
		if next.ObservedAt.Equal(prev.ObservedAt) {
			// A coarse server clock can report several increases in one tick.
			// Retain all of them for the next measurable rate interval, but
			// never train against an unmeasurable attribution interval.
			if delta > 0 {
				est.RatePending.accumulate(interval, delta)
				est.CostPending = quotaSample{}
			}
		} else if err := est.UpdateCostProfile(interval); err != nil {
			return err
		}
	}
	for _, c := range est.Classes() {
		next.Profiles = append(next.Profiles, est.Quote(c, 0))
	}
	raw, err := json.Marshal(est)
	next.Estimator = raw
	return err
}

// QuotaReport describes a possible hold. It is not an authorization, and
// nobody in the dispatch path consults it. Old unresolved costs remain visible.
type QuotaReport struct {
	UsedPP, PendingPP, PreviousPP, FastRate, SlowRate float64
	Unpriced, InFlight                                int
	Age, OldestPending                                time.Duration
	WouldPause, ProbeDue                              bool
	Profiles                                          []database.QuotaProfile
}

func (o *QuotaObserver) Report(ctx context.Context, subject, window string) (QuotaReport, error) {
	var r QuotaReport
	if o == nil || o.db == nil {
		return r, ErrQuotaUnmapped
	}
	// Optimistic read: never pair an old U with P already removed by a
	// concurrent reconciliation. Report contention rather than a torn view.
	var w database.QuotaWindow
	var ps []database.QuotaPending
	var err error
	for i := 0; ; i++ {
		if i >= 6 {
			return r, database.ErrQuotaConflict
		}
		if w, err = o.db.QuotaWindowState(ctx, subject, window); err != nil {
			return r, err
		}
		if ps, err = o.db.QuotaPendingFor(ctx, subject, window); err != nil {
			return r, err
		}
		check, err := o.db.QuotaWindowState(ctx, subject, window)
		if err != nil {
			return r, err
		}
		if check.Version == w.Version {
			break
		}
	}
	var est QuotaEstimator
	if len(w.Estimator) > 0 && json.Unmarshal(w.Estimator, &est) != nil {
		return r, ErrQuotaInterval
	}
	now := o.now()
	r.UsedPP, r.Age, r.FastRate, r.SlowRate = w.UsedPP, max(0, now.Sub(w.ObservedAt)), est.FastRate, est.SlowRate
	r.ProbeDue = !now.Before(w.ResetAt)
	r.Profiles = w.Profiles
	for _, p := range ps {
		if p.Generation == w.Generation {
			r.PendingPP += p.PendingPP
		} else {
			r.PreviousPP += p.PendingPP
		}
		if p.PendingPP == 0 {
			r.Unpriced++
		}
		if p.FinishedAt.IsZero() {
			r.InFlight++
		}
		r.OldestPending = max(r.OldestPending, now.Sub(p.StartedAt))
	}
	r.WouldPause = r.OldestPending >= o.opts.MaxPendingAge
	return r, nil
}
