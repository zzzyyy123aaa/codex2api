package auth

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/codex2api/database"
)

func quotaCostCheck(t *testing.T, got, want float64) {
	t.Helper()
	if math.IsNaN(got) || math.Abs(got-want) > 1e-6 {
		t.Fatalf("got %.12g, want %.12g", got, want)
	}
}

func quotaClassForTest() database.QuotaClass {
	return database.QuotaClass{Plan: "plus", Model: "model-a", Effort: "high", Task: "responses", InputBucket: 4}
}

func quotaCostStep(t *testing.T, s *QuotaEstimator, dt time.Duration, used, external, precision float64, counts map[database.QuotaClass]int64) {
	t.Helper()
	from := s.Through
	if from.IsZero() {
		from = time.Unix(1_700_000_000, 0).UTC()
	}
	if err := s.UpdateCostProfile(QuotaInterval{Generation: max(s.Generation, 1), From: from, To: from.Add(dt),
		DeltaPP: used, ExternalPP: external, PrecisionPP: precision, Counts: counts}); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaCostHalfLives(t *testing.T) {
	var s QuotaEstimator
	a := quotaClassForTest()
	counts := map[database.QuotaClass]int64{a: 10}
	quotaCostStep(t, &s, 5*time.Minute, 0.5, 0, 0, counts)
	q := s.Quote(a, 0)
	if q.Samples != 10 || q.Confidence <= 0 || q.UpdatedAt != s.Through {
		t.Fatal(q)
	}
	quotaCostCheck(t, q.MeanPP, 0.05)
	quotaCostCheck(t, q.HighPP, 0.05)
	quotaCostCheck(t, s.FastRate, 6)
	quotaCostCheck(t, s.SlowRate, 6)
	for j := 1; j <= 12; j++ {
		quotaCostStep(t, &s, 5*time.Minute, 1, 0, 0, counts)
		q = s.Quote(a, 0)
		switch j {
		case 1:
			quotaCostCheck(t, s.FastRate, 9)
			quotaCostCheck(t, q.MeanPP, 0.075)
			quotaCostCheck(t, q.HighPP, 0.1)
		case 5:
			if math.Abs(q.MeanPP-0.1) > 0.05*0.032 || math.Abs(s.FastRate-12) > 6*0.032 {
				t.Fatal(q, s.FastRate)
			}
		case 12:
			quotaCostCheck(t, s.SlowRate, 9)
		}
	}
	for range quotaHistoryLimit + 2 {
		quotaCostStep(t, &s, 5*time.Minute, 0.5, 0, 0, counts)
	}
	q = s.Quote(a, 0)
	if !(q.HighPP > 0.08 && q.HighPP < 0.1) {
		t.Fatal("expected conservative release of a shock", q)
	}
}

func TestQuotaCostExternalPrecisionGeneration(t *testing.T) {
	var s QuotaEstimator
	a := quotaClassForTest()
	counts := map[database.QuotaClass]int64{a: 5}
	quotaCostStep(t, &s, 5*time.Minute, 0, 0, 0.1, counts)
	if s.Quote(a, 0).HighPP != 0 {
		t.Fatal("free or fabricated quote")
	}
	if _, ok := s.HoursToTarget(10); ok {
		t.Fatal("zero velocity predicted a deadline")
	}
	quotaCostStep(t, &s, 5*time.Minute, 1.5, 1, 0.1, counts)
	q := s.Quote(a, 0)
	quotaCostCheck(t, q.MeanPP, 0.05)
	quotaCostCheck(t, s.FastRate, 9) // gross velocity includes the external delta
	h, ok := s.HoursToTarget(18)
	if !ok {
		t.Fatal("missing horizon")
	}
	quotaCostCheck(t, h, 2)
	quotaCostStep(t, &s, time.Second, 0.8, 0, 0, counts)
	if s.Quote(a, 0) != q || s.FastRate != 9 {
		t.Fatal("sub-minute spike not merged")
	}
	if err := s.ResetGeneration(2, s.Through.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	history := s.Quote(a, 0)
	if s.HasRate || history.HighPP != q.HighPP || history.Confidence >= q.Confidence {
		t.Fatal(history)
	}
	quotaCostStep(t, &s, time.Minute, 0.2, 0, 0, counts)
	quotaCostCheck(t, s.FastRate, 12)
	if s.Quote(a, 0).Samples != 15 {
		t.Fatal("counted pending attempt across generation")
	}
	// Aligned costs and unknown spans must not be combined.
	quotaCostStep(t, &s, time.Minute, 0.1, 0, 0.1, counts)
	quotaCostStep(t, &s, time.Minute, 1, 0, 0, nil)
	quotaCostStep(t, &s, time.Minute, 0.2, 0, 0.1, counts)
	if s.Quote(a, 0).Samples != 20 {
		t.Fatal("misaligned cost sample")
	}
}

func TestQuotaCostRoundingAndReplay(t *testing.T) {
	var s QuotaEstimator
	a := quotaClassForTest()
	counts := map[database.QuotaClass]int64{a: 2}
	for j := range 3 {
		quotaCostStep(t, &s, 20*time.Second, 0.1, 0, 0.1, counts)
		if j < 2 && (s.HasRate || len(s.Classes()) != 0) {
			t.Fatal("premature price")
		}
	}
	quotaCostCheck(t, s.Quote(a, 0).HighPP, 0.05)
	quotaCostCheck(t, s.FastRate, 18)
	quotaCostStep(t, &s, time.Minute, 0.1, 0, 0.1, counts)
	data, err := json.Marshal(&s)
	if err != nil {
		t.Fatal(err)
	}
	var restored QuotaEstimator
	if err = json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	for _, x := range []*QuotaEstimator{&s, &restored} {
		quotaCostStep(t, x, time.Minute, 0.1, 0, 0.1, counts)
	}
	if !reflect.DeepEqual(s, restored) {
		t.Fatal("replay drift")
	}
	if s.Quote(a, 0).Samples != 10 {
		t.Fatal("precision pooling failed")
	}
}

func TestQuotaCostMixtureAndPrior(t *testing.T) {
	var s QuotaEstimator
	a := quotaClassForTest()
	b := a
	b.Effort = "low"
	for range 3 {
		quotaCostStep(t, &s, 5*time.Minute, 0.8, 0.1, 0, map[database.QuotaClass]int64{a: 5, b: 5})
	}
	if len(s.Classes()) != 0 || s.Quote(a, 0).HighPP != 0 || s.Quote(b, 0.2).HighPP != 0.2 {
		t.Fatal("proportional mixtures inferred a price")
	}
	quotaCostStep(t, &s, 5*time.Minute, 1.1, 0.1, 0, map[database.QuotaClass]int64{a: 5, b: 10})
	if len(s.Classes()) != 2 {
		t.Fatal("identifiable classes were missed")
	}
	quotaCostCheck(t, s.Quote(a, 0).MeanPP, 0.08)
	quotaCostCheck(t, s.Quote(b, 0).MeanPP, 0.06)
	for _, change := range []func(*database.QuotaClass){
		func(c *database.QuotaClass) { c.Plan = "pro" },
		func(c *database.QuotaClass) { c.Model = "model-b" },
		func(c *database.QuotaClass) { c.InputBucket = 16 },
		func(c *database.QuotaClass) { c.Task = "compact" },
	} {
		other := a
		change(&other)
		if s.Quote(other, 0).HighPP != 0 {
			t.Fatal("borrowed cost from another class")
		}
	}
	var small QuotaEstimator
	quotaCostStep(t, &small, 5*time.Minute, 0.2, 0, 0, map[database.QuotaClass]int64{a: 1})
	if small.Quote(a, 0).HighPP != 0 || small.Quote(a, 0.1).HighPP != 0.2 {
		t.Fatal("insufficient samples must require a prior and respect observed shocks")
	}
}

func TestQuotaCostMixedNegativeFitFallsBack(t *testing.T) {
	var s QuotaEstimator
	a := quotaClassForTest()
	b := a
	b.Model = "model-b"
	// These observations would require a negative price for A in an
	// unconstrained fit. Its projection to zero is not a usable quote.
	quotaCostStep(t, &s, time.Minute, 0.1, 0, 0, map[database.QuotaClass]int64{a: 8, b: 2})
	quotaCostStep(t, &s, time.Minute, 2, 0, 0, map[database.QuotaClass]int64{a: 2, b: 8})
	if q := s.Quote(a, 0.12); q.HighPP != 0.12 || q.Samples != 0 {
		t.Fatal("lost fallback after projected fit", q)
	}
	quotaCostCheck(t, s.Quote(b, 0).MeanPP, (2*0.1+8*2)/(2*2+8*8))
}

func TestQuotaCostInvalidIntervals(t *testing.T) {
	var s QuotaEstimator
	quotaCostStep(t, &s, time.Minute, 0.1, 0, 0, nil)
	from := s.Through
	before, _ := json.Marshal(&s)
	for _, change := range []func(*QuotaInterval){
		func(i *QuotaInterval) { i.Generation = 0 },
		func(i *QuotaInterval) { i.To = i.From },
		func(i *QuotaInterval) { i.From = i.From.Add(-time.Second) },
		func(i *QuotaInterval) { i.DeltaPP = -1 },
		func(i *QuotaInterval) { i.DeltaPP = math.NaN() },
		func(i *QuotaInterval) { i.ExternalPP = i.DeltaPP + 0.1 },
		func(i *QuotaInterval) { i.PrecisionPP = math.Inf(1) },
		func(i *QuotaInterval) { i.Counts = map[database.QuotaClass]int64{quotaClassForTest(): 0} },
	} {
		i := QuotaInterval{Generation: 1, From: from, To: from.Add(time.Minute), DeltaPP: 0.1}
		change(&i)
		if !errors.Is(s.UpdateCostProfile(i), ErrQuotaInterval) {
			t.Fatal("invalid interval accepted")
		}
		after, _ := json.Marshal(&s)
		if string(before) != string(after) {
			t.Fatal("invalid interval mutated estimator")
		}
	}
}

func TestQuotaCostExternalOnlyIsNotFree(t *testing.T) {
	var s QuotaEstimator
	a := quotaClassForTest()
	before := 70.0
	for _, after := range []float64{70.1, 70.2} {
		quotaCostStep(t, &s, 5*time.Minute, after-before, 0.1, 0, map[database.QuotaClass]int64{a: 10})
		before = after
	}
	if q := s.Quote(a, 0.1); q.HighPP != 0.1 || q.Samples != 0 || q.MeanPP != 0 {
		t.Fatal("floating residual counted as a local charge", q)
	}
}
