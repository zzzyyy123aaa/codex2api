package auth

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/codex2api/database"
)

// One estimator belongs to one subscription subject and one window. The
// caller serializes updates with the same transaction as the window snapshot.
// No goroutine, global state or wall clock is needed to replay the estimator.
type QuotaEstimator struct {
	Generation               int64
	Through                  time.Time
	FastRate, SlowRate       float64 // total observed pp/hour, including external use
	HasRate                  bool
	RatePending, CostPending quotaSample
	Profiles                 []quotaCostHistory
	Mixture                  []quotaSample
}

// The interval must be fully contained in one verified window generation.
// A nil or empty Counts means the billing alignment is unknown. Such an
// interval contributes to consumption speed, never to a per-request price.
type QuotaInterval struct {
	From, To                         time.Time
	Generation                       int64
	DeltaPP, ExternalPP, PrecisionPP float64
	Counts                           map[database.QuotaClass]int64
}

type QuotaQuote = database.QuotaProfile

type quotaCount struct {
	Class database.QuotaClass
	N     int64
}

type quotaSample struct {
	From                 time.Time
	DeltaPP, PrecisionPP float64
	Counts               []quotaCount
}

type quotaCostHistory struct {
	database.QuotaProfile
	Generation int64
	Tail       []float64
}

var ErrQuotaInterval = errors.New("inconsistent quota observation interval")

const (
	quotaFastHalfLife = 5 * time.Minute
	quotaSlowHalfLife = time.Hour
	quotaMinInterval  = time.Minute
	quotaMixLimit     = 16
	quotaHistoryLimit = 32
	// Subtracting snapshots near 100 pp can leave a small residual when
	// an exactly equal, separately reported external debit is subtracted.
	quotaPPEpsilon = 1e-10
)

func quotaClassOrder(a, b database.QuotaClass) int {
	return cmp.Or(cmp.Compare(a.Plan, b.Plan), cmp.Compare(a.Model, b.Model),
		cmp.Compare(a.Effort, b.Effort), cmp.Compare(a.Task, b.Task), cmp.Compare(a.InputBucket, b.InputBucket))
}

func quotaEWMA(old, sample float64, elapsed, halfLife time.Duration) float64 {
	alpha := -math.Expm1(-math.Ln2 * float64(elapsed) / float64(halfLife))
	return old + alpha*(sample-old)
}

// ResetGeneration discards unaligned samples, fits and velocities, not the
// historical price. A boundary alone is not a consumption observation.
func (s *QuotaEstimator) ResetGeneration(generation int64, at time.Time) error {
	if generation <= s.Generation || at.IsZero() || at.Before(s.Through) {
		return ErrQuotaInterval
	}
	*s = QuotaEstimator{Generation: generation, Through: at, Profiles: s.Profiles}
	return nil
}

func (p *quotaSample) accumulate(i QuotaInterval, delta float64) {
	if p.From.IsZero() {
		p.From = i.From
	}
	p.DeltaPP += delta
	p.PrecisionPP = max(p.PrecisionPP, i.PrecisionPP)
}

func (p quotaSample) resolved(to time.Time) bool {
	return to.Sub(p.From) >= quotaMinInterval && p.DeltaPP > quotaPPEpsilon && p.DeltaPP+quotaPPEpsilon >= 2*p.PrecisionPP
}

func (s *QuotaEstimator) UpdateCostProfile(i QuotaInterval) error {
	if i.Generation < 1 || i.Generation < s.Generation || i.From.IsZero() || !i.To.After(i.From) || i.From.Before(s.Through) ||
		!(i.DeltaPP >= 0 && i.DeltaPP <= 100 && i.ExternalPP >= 0 && i.ExternalPP <= i.DeltaPP+quotaPPEpsilon && i.PrecisionPP >= 0 && i.PrecisionPP <= 100) {
		return ErrQuotaInterval
	}
	for _, n := range i.Counts {
		if n <= 0 {
			return ErrQuotaInterval
		}
	}
	if i.Generation != s.Generation {
		if err := s.ResetGeneration(i.Generation, i.From); err != nil {
			return err
		}
	}
	if !i.From.Equal(s.Through) {
		// Never bridge an unobserved gap or partial alignment.
		s.CostPending, s.RatePending = quotaSample{}, quotaSample{}
	}
	s.Through = i.To
	p := &s.RatePending
	p.accumulate(i, i.DeltaPP)
	elapsed := i.To.Sub(p.From)
	if p.resolved(i.To) || elapsed >= quotaFastHalfLife || (elapsed >= quotaMinInterval && p.PrecisionPP == 0) {
		rate := p.DeltaPP / elapsed.Hours()
		if s.HasRate {
			s.FastRate = quotaEWMA(s.FastRate, rate, elapsed, quotaFastHalfLife)
			s.SlowRate = quotaEWMA(s.SlowRate, rate, elapsed, quotaSlowHalfLife)
		} else {
			s.HasRate = true
			s.FastRate, s.SlowRate = rate, rate
		}
		*p = quotaSample{}
	}
	if len(i.Counts) == 0 || len(i.Counts) > quotaMixLimit {
		s.CostPending = quotaSample{}
		return nil
	}
	// Integer-rounded, zero or very close samples are pooled until the
	// accumulated local movement exceeds the measurement uncertainty.
	p = &s.CostPending
	local := i.DeltaPP - i.ExternalPP
	if local <= quotaPPEpsilon {
		local = 0
	}
	p.accumulate(i, local)
	for c, n := range i.Counts {
		idx, found := slices.BinarySearchFunc(p.Counts, c, func(v quotaCount, target database.QuotaClass) int {
			return quotaClassOrder(v.Class, target)
		})
		if !found {
			p.Counts = slices.Insert(p.Counts, idx, quotaCount{Class: c})
		}
		if len(p.Counts) > quotaMixLimit || n > math.MaxInt64-p.Counts[idx].N {
			*p = quotaSample{}
			return nil
		}
		p.Counts[idx].N += n
	}
	if !p.resolved(i.To) {
		return nil
	}
	row := *p
	*p = quotaSample{}
	s.Mixture = append(s.Mixture, row)
	if len(s.Mixture) > quotaHistoryLimit {
		s.Mixture = s.Mixture[1:]
	}
	if len(row.Counts) == 1 {
		c := row.Counts[0]
		s.learn(c, row.DeltaPP/float64(c.N), i.To.Sub(row.From), false)
	} else if prices := fitQuotaMixture(s.Mixture, row.Counts); prices != nil {
		for j, c := range row.Counts {
			s.learn(c, prices[j], i.To.Sub(row.From), true)
		}
	}
	return nil
}

func (s *QuotaEstimator) profileIndex(c database.QuotaClass) (int, bool) {
	return slices.BinarySearchFunc(s.Profiles, c, func(p quotaCostHistory, target database.QuotaClass) int {
		return quotaClassOrder(p.Class, target)
	})
}

func (s *QuotaEstimator) learn(c quotaCount, cost float64, dt time.Duration, fitted bool) {
	if !(cost > 0 && cost <= 100) {
		return
	}
	idx, found := s.profileIndex(c.Class)
	if !found {
		s.Profiles = slices.Insert(s.Profiles, idx, quotaCostHistory{})
	}
	h := &s.Profiles[idx]
	mean := cost
	if h.Samples > 0 {
		mean = quotaEWMA(h.MeanPP, cost, dt, quotaFastHalfLife)
	}
	h.Tail = append(h.Tail, cost)
	if len(h.Tail) > quotaHistoryLimit {
		h.Tail = h.Tail[1:]
	}
	ordered := slices.Clone(h.Tail)
	slices.Sort(ordered)
	p95 := ordered[(95*len(ordered)-1)/100]
	// Apply an upward shock immediately. Once the shock leaves the
	// empirical tail, recover conservatively over the slower half-life.
	high := max(p95, mean, cost)
	if high < h.HighPP {
		high = quotaEWMA(h.HighPP, high, dt, quotaSlowHalfLife)
	}
	n := h.Samples + min(c.N, math.MaxInt64-h.Samples)
	confidence := min(1, float64(n)/20)
	if fitted {
		confidence *= 0.75
	}
	h.Generation = s.Generation
	h.QuotaProfile = database.QuotaProfile{Class: c.Class, MeanPP: mean, HighPP: high,
		Samples: n, Confidence: confidence, UpdatedAt: s.Through}
}

func (s *QuotaEstimator) Classes() []database.QuotaClass {
	out := make([]database.QuotaClass, len(s.Profiles))
	for j := range s.Profiles {
		out[j] = s.Profiles[j].Class
	}
	return out
}

// priorPP must be a trusted conservative prior for the same plan, task and
// window. A zero HighPP is an unavailable quote, never permission to send.
func (s *QuotaEstimator) Quote(class database.QuotaClass, priorPP float64) QuotaQuote {
	if !(priorPP > 0 && priorPP <= 100) {
		priorPP = 0
	}
	idx, ok := s.profileIndex(class)
	if !ok {
		return QuotaQuote{Class: class, HighPP: priorPP}
	}
	h := s.Profiles[idx]
	q := h.QuotaProfile
	if h.Generation != s.Generation {
		q.Confidence = min(q.Confidence, 0.25)
		q.HighPP = max(q.HighPP, priorPP)
	}
	if q.Samples < 5 {
		if priorPP == 0 {
			q.HighPP = 0
		} else {
			q.HighPP = max(q.HighPP, priorPP)
		}
	}
	return q
}

// HoursToTarget uses total observed velocity. External use is already
// represented in this rate and must not be added a second time.
func (s *QuotaEstimator) HoursToTarget(remainingPP float64) (float64, bool) {
	if !s.HasRate || !(s.FastRate > 0) || !(remainingPP >= 0 && remainingPP <= 100) {
		return 0, false
	}
	h := remainingPP / s.FastRate
	return h, !math.IsInf(h, 0)
}
