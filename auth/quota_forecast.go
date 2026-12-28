package auth

import (
	"errors"
	"math"
	"math/bits"
	"slices"
	"strings"
	"time"

	"github.com/codex2api/database"
)

const (
	QuotaPlanPool = "default"
	QuotaHorizon  = 168
)

var ErrForecast = errors.New("invalid or incomplete quota forecast")

// DemandKey describes interchangeable requests, never a client or session token.
// Subject is a constraint on a pinned turn, not a new source of capacity.
type DemandKey struct {
	Scope, Model, Protocol, CostClass, Binding, Subject string
}

func demandKey(b database.QuotaDemandBucket) DemandKey {
	return DemandKey{b.Scope, b.Model, b.Protocol, b.CostClass, b.Binding, b.Subject}
}
func (g DemandKey) locked() bool { return g.Binding != "free" || g.Subject != "" }
func compareDemand(a, b DemandKey) int {
	if a.locked() != b.locked() {
		if a.locked() {
			return -1
		}
		return 1
	}
	return slices.Compare([]string{a.Scope, a.Model, a.Protocol, a.CostClass, a.Binding, a.Subject}, []string{b.Scope, b.Model, b.Protocol, b.CostClass, b.Binding, b.Subject})
}

type KnownBatch struct {
	Key            DemandKey
	KnownAt, Start time.Time
	Count          int
}
type ForecastInput struct {
	At, Since time.Time
	Hours     int
	History   []database.QuotaDemandBucket
	Batches   []KnownBatch
	// Regression reproduces the offline four-hour arrival estimator. Only a
	// named synthetic cohort may use the 30/h cold start.
	Regression bool
	Fixture    DemandKey
}
type ForecastLoad struct {
	Key                DemandKey
	Hour               int // relative to At
	Arrivals, Attempts int
	Service            time.Duration
	ScheduledAt        time.Time // exact timestamp for a known burst
}
type demandSeries struct {
	hours                           map[int]int64
	writes, first, service, samples int64
	batches                         []KnownBatch
}

// ForecastDemand discards the unfinished UTC hour and any later observations.
// A rejection affects the success ratio, never the number of arrivals.
// Production combines recent activity, the matching weekday and a bounded
// short trend. Known batches are additive, and must have been known at At.
func ForecastDemand(in ForecastInput) ([]ForecastLoad, error) {
	if in.At.IsZero() || in.Hours < 1 || in.Hours > QuotaHorizon || in.Since.After(in.At) {
		return nil, ErrForecast
	}
	end := in.At.UTC().Truncate(time.Hour)
	groups := map[DemandKey]*demandSeries{}
	get := func(k DemandKey) *demandSeries {
		if groups[k] == nil {
			groups[k] = &demandSeries{hours: map[int]int64{}}
		}
		return groups[k]
	}
	if in.Regression {
		if in.Fixture.Model == "" {
			return nil, ErrForecast
		}
		get(in.Fixture)
	}
	for _, b := range in.History {
		if !b.Hour.Before(end) || b.Hour.Before(in.Since) || b.Hour.Before(end.Add(-8*24*time.Hour)) {
			continue
		}
		k := demandKey(b)
		if in.Regression && k != in.Fixture {
			continue
		}
		if !b.Hour.Equal(b.Hour.Truncate(time.Hour)) || k.Model == "" || k.Scope == "" || b.Arrivals < 0 || b.FirstWrites < 0 || b.Writes < b.FirstWrites || b.FirstWrites > b.Arrivals || b.Services < 0 || b.ServiceMillis < 0 {
			return nil, ErrForecast
		}
		s := get(k)
		h := int(end.Sub(b.Hour) / time.Hour)
		if b.Arrivals > math.MaxInt32 || b.Writes > math.MaxInt32 || b.Services > math.MaxInt32 || s.service > math.MaxInt64-b.ServiceMillis {
			return nil, ErrForecast
		}
		s.hours[h] += b.Arrivals
		s.writes += b.Writes
		s.first += b.FirstWrites
		s.service += b.ServiceMillis
		s.samples += b.Services
	}
	for _, b := range in.Batches {
		if b.KnownAt.IsZero() || b.KnownAt.After(in.At) || b.Start.Before(in.At) || !b.Start.Before(in.At.Add(time.Duration(in.Hours)*time.Hour)) {
			continue
		}
		if b.Count < 0 || b.Count > math.MaxInt32 || b.Key.Model == "" || b.Key.Scope == "" {
			return nil, ErrForecast
		}
		s := get(b.Key)
		s.batches = append(s.batches, b)
	}
	keys := make([]DemandKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, compareDemand)
	var out []ForecastLoad
	for _, k := range keys {
		s := groups[k]
		lookback := min(4, int(end.Sub(in.Since)/time.Hour))
		var mean float64
		for i := 1; i <= lookback; i++ {
			mean += float64(s.hours[i]) / float64(lookback)
		}
		if in.Regression {
			mean = math.Round(mean)
			if lookback < 4 || len(s.hours) == 0 {
				mean = 30
			}
		}
		var service time.Duration
		if s.samples > 0 {
			service = time.Duration(min(int64(time.Hour/time.Millisecond), s.service/s.samples)) * time.Millisecond
		}
		var arrivals float64
		var offered int
		start := len(out)
		for h := 0; h < in.Hours; h++ {
			rate := mean
			if !in.Regression {
				if lookback == 4 {
					trend := float64(s.hours[1]+s.hours[2]-s.hours[3]-s.hours[4]) / 4
					rate += max(-mean*.5, min(mean*.5, trend)) * math.Exp(-float64(h)/4)
				}
				// A relative hour starting at e.g. 12:40 overlaps two UTC
				// buckets. Only blend the portion with completed evidence.
				offset := in.At.Sub(end).Hours()
				season := func(hour int) float64 {
					if past, ok := s.hours[hour]; ok {
						return 0.5 * (rate + float64(past))
					}
					return rate
				}
				rate = (1-offset)*season(QuotaHorizon-h) + offset*season(QuotaHorizon-h-1)
			}
			arrivals += rate
			if arrivals > math.MaxInt32 || arrivals < 0 {
				return nil, ErrForecast
			}
			n := int(math.Round(arrivals)) - offered
			if n == 0 {
				continue
			}
			offered += n
			out = append(out, ForecastLoad{Key: k, Hour: h, Arrivals: n, Service: service})
		}
		for _, b := range s.batches {
			if b.Count == 0 {
				continue
			}
			out = append(out, ForecastLoad{Key: k, Hour: int(b.Start.Sub(in.At) / time.Hour), Arrivals: b.Count, Service: service, ScheduledAt: b.Start})
		}
		// Round the cumulative physical load once per cohort. Splitting a
		// burst into single-turn batches must not manufacture extra retries.
		loads := out[start:]
		var order []int
		if len(s.batches) > 0 {
			order = make([]int, len(loads))
			for i := range order {
				order[i] = i
			}
			slices.SortStableFunc(order, func(i, j int) int {
				a, b := loads[i], loads[j]
				if a.Hour != b.Hour {
					return a.Hour - b.Hour
				}
				return a.ScheduledAt.Compare(b.ScheduledAt)
			})
		}
		var logical, physical uint64
		for i := range loads {
			if order != nil {
				i = order[i]
			}
			l := &loads[i]
			logical += uint64(l.Arrivals)
			if logical > math.MaxInt32 {
				return nil, ErrForecast
			}
			total := logical
			if s.first > 0 {
				hi, lo := bits.Mul64(logical, uint64(s.writes))
				if hi >= uint64(s.first) {
					return nil, ErrForecast
				}
				q, rem := bits.Div64(hi, lo, uint64(s.first))
				if q > math.MaxInt32 || q == math.MaxInt32 && rem != 0 {
					return nil, ErrForecast
				}
				total = q
				if rem != 0 {
					total++
				}
			}
			l.Attempts = int(total - physical)
			physical = total
		}
	}
	return out, nil
}

func pinnedSubject(k DemandKey, id int64, subject string) bool {
	if k.Subject == "" {
		return k.Binding != "strict" && k.Binding != "pinned" && k.Binding != "personal"
	}
	if strings.HasPrefix(k.Subject, "account:") {
		return k.Subject == accountPlanKey(id)
	}
	return k.Subject == subject
}
