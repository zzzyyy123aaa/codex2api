package auth

import (
	"crypto/sha256"
	"fmt"
	"math"
	"slices"
	"testing"
)

func referenceFortnight(low, high int) []int {
	arrivals := make([]int, 14*24)
	for h := range arrivals {
		arrivals[h] = low
		if h%24 >= 12 {
			arrivals[h] = high
		}
	}
	return arrivals
}

func runReference(t *testing.T, arrivals []int, cfg referenceOptions) referenceResult {
	t.Helper()
	r, err := replayReference(arrivals, cfg)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, n := range arrivals {
		total += n
	}
	if r.offered != total || r.sent+r.lost != total || r.maxWait > 30 {
		t.Fatalf("offered=%d sent=%d lost=%d maxWait=%d, demand=%d", r.offered, r.sent, r.lost, r.maxWait, total)
	}
	if len(r.history) != len(arrivals)*6 || len(r.snapshots) != len(arrivals) || len(r.plans) != (len(arrivals)+3)/4 {
		t.Fatalf("history=%d snapshots=%d plans=%d", len(r.history), len(r.snapshots), len(r.plans))
	}
	return r
}

// Rebuild the three goldens with Node at zhongzhuanfangan f7d2ec3. Run
// node simulations/rolling.cjs --verify first to compare the SWRR history
// with the per-second simulator. From that repository root run this JS:
//
//	const sim = require("./simulations/rolling.cjs")
//	for (const mode of ["swrr","early","rolling"]) {
//	  const hash = require("node:crypto").createHash("sha256")
//	  for (const p of sim.replay({mode}).history) {
//	    const rows = p.rows.flatMap(([id,n,s,w])=>[id,n,Math.round(s*1e5),Math.round(w*1e5)])
//	    hash.update([p.minutes,...rows].join(",")+"\n")
//	  }
//	  console.log(mode,hash.digest("hex"))
//	}
func referenceDigest(history []referenceObservation) string {
	h := sha256.New()
	for _, p := range history {
		fmt.Fprint(h, p.minutes)
		for i, row := range p.rows {
			fmt.Fprintf(h, ",%c,%d,%d,%d", 'A'+i, row[0], row[1]*1000, row[2]*1000)
		}
		fmt.Fprint(h, "\n")
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func TestQuotaReferenceFortnight(t *testing.T) {
	arrivals := referenceFortnight(30, 30)
	for _, tc := range []struct {
		mode                             string
		at48, upper, sent48to100, weekly [3]int
		sent, lost, delayed, wait, peak  int
		firstLost, lastLost              int
		digest                           string
	}{
		{"swrr", [3]int{136, 718, 586}, [3]int{363, 526, 542}, [3]int{363, 526, 542},
			[3]int{8490, 8485, 8485}, 9951, 129, 119, 30, 8900, 48, 99,
			"a92131ccdd2db6ec820fa596b5585fc426054557ca2300428b266c516f40dc49"},
		{"early", [3]int{1, 720, 719}, [3]int{498, 526, 553}, [3]int{498, 509, 553},
			[3]int{8495, 8495, 8495}, 10080, 0, 0, 0, 8950, -1, -1,
			"8bd974ea3b014a967043ee695c07ab71d52f54afe88f2e17ff557d81657d644a"},
		{"rolling", [3]int{16, 703, 721}, [3]int{483, 526, 552}, [3]int{483, 525, 552},
			[3]int{8480, 8475, 8475}, 10080, 0, 0, 0, 8850, -1, -1,
			"5d12714bb1141ea109da41494c7ffeaf453b8ce07998f559cf2a4e2547285c12"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			r := runReference(t, arrivals, referenceOptions{mode: tc.mode})
			if r.offered != 10080 || r.sent != tc.sent || r.lost != tc.lost || r.delayed != tc.delayed ||
				r.maxWait != tc.wait || r.firstLostHour != tc.firstLost || r.lastLostHour != tc.lastLost {
				t.Fatalf("offered=%d sent=%d lost=%d delayed=%d maxWait=%d lostHours=%d..%d",
					r.offered, r.sent, r.lost, r.delayed, r.maxWait, r.firstLostHour, r.lastLostHour)
			}
			peak := 0
			for i, point := range r.history {
				if point.minutes != 10*(i+1) {
					t.Fatalf("sample %d at minute %d", i, point.minutes)
				}
				for _, row := range point.rows {
					peak = max(peak, row[1])
				}
			}
			if digest := referenceDigest(r.history); len(r.history) != 2016 || digest != tc.digest || peak != tc.peak {
				t.Fatalf("samples=%d digest=%s peak=%d", len(r.history), digest, peak)
			}
			var weekly [3]int
			var counts [2]int
			next := [3][2]int{{2, 100}, {3, 48}, {4, 40}}
			for _, event := range r.resets {
				i, w := event.account, event.window
				if event.at != next[i][w]*3600 || event.used < 0 || event.used >= [2]int{9000, 8500}[w] {
					t.Fatalf("unexpected reset %+v, next=%v", event, next)
				}
				if w == 1 && event.at >= 168*3600 {
					weekly[i] = event.used
				}
				next[i][w] += [2]int{5, 168}[w]
				counts[w]++
			}
			if counts != [2]int{201, 6} || weekly != tc.weekly {
				t.Fatalf("resets=%v weekly=%v", counts, weekly)
			}
			before, after := r.snapshots[48], r.snapshots[100]
			var at48, sent48to100 [3]int
			for i, a := range before.accounts {
				at48[i] = a.served
				sent48to100[i] = after.accounts[i].served - a.served
			}
			demand := 0
			for _, n := range arrivals[48:100] {
				demand += n
			}
			last := arrivals[99]
			deadline := (99-48)*3600 + referenceOffset(last-1, last) + referenceDeadline
			upper, ok := before.weeklyUpper(deadline)
			if demand != 1560 || deadline != 187110 || !ok || upper != tc.upper || at48 != tc.at48 ||
				sent48to100 != tc.sent48to100 || sent48to100[0]+sent48to100[1]+sent48to100[2]+r.lost != demand {
				t.Fatalf("demand=%d span=%ds at48=%v upper=%v sent48to100=%v", demand, deadline, at48, upper, sent48to100)
			}
			if _, ok := before.weeklyUpper(52 * 3600); ok {
				t.Fatal("applied upper bound across a weekly reset")
			}
			for i, plan := range r.plans {
				want := 0
				if tc.mode == "rolling" && i < 12 {
					want = 15
				} else if tc.mode == "early" {
					want = 16
				}
				if plan.hour != i*4 || plan.k != want || plan.rate != 30 {
					t.Fatalf("unexpected plan %+v, want k=%d", plan, want)
				}
			}
		})
	}
}

func TestQuotaReferenceHorizonAndActivation(t *testing.T) {
	arrivals := referenceFortnight(30, 30)
	for _, tc := range []struct{ horizon, first, lost int }{
		{12, 40, 101}, {24, 28, 74}, {48, 4, 0}, {72, 0, 0}, {168, 0, 0},
	} {
		r := runReference(t, arrivals, referenceOptions{horizon: tc.horizon})
		first := slices.IndexFunc(r.plans, func(p referencePlan) bool { return p.k != 0 })
		if first < 0 || r.plans[first].hour != tc.first || r.lost != tc.lost {
			t.Fatalf("horizon=%d first plan index=%d lost=%d", tc.horizon, first, r.lost)
		}
	}
	for _, tc := range []struct{ activate, lost int }{
		{0, 0}, {4, 0}, {5, 4}, {12, 27}, {24, 63}, {40, 99}, {48, 129},
	} {
		r := runReference(t, arrivals, referenceOptions{mode: "early", activate: tc.activate})
		if r.lost != tc.lost {
			t.Fatalf("activate=%d lost=%d", tc.activate, r.lost)
		}
	}
}

func TestQuotaReferenceStressAndSeasonality(t *testing.T) {
	surge := referenceFortnight(30, 30)
	for h := 48; h < 100; h++ {
		surge[h] = 31
	}
	for _, tc := range []struct {
		name                       string
		arrivals                   []int
		initial, forecast, offered int
		lost                       [4]int // swrr, early, rolling, rolling with +2/h stress
	}{
		{"steady", referenceFortnight(30, 30), 30, 0, 10080, [4]int{129, 0, 0, 0}},
		{"underestimate", referenceFortnight(30, 30), 30, 28, 10080, [4]int{129, 0, 104, 0}},
		{"surge", surge, 30, 0, 10132, [4]int{181, 36, 51, 35}},
		{"daily", referenceFortnight(24, 36), 24, 0, 10080, [4]int{359, 247, 266, 266}},
		{"light", referenceFortnight(20, 20), 20, 0, 6720, [4]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i, mode := range []string{"swrr", "early", "rolling", "rolling"} {
				cfg := referenceOptions{mode: mode, initial: tc.initial, forecast: tc.forecast}
				if i == 3 {
					cfg.stress = 2
				}
				r := runReference(t, tc.arrivals, cfg)
				if r.offered != tc.offered || r.lost != tc.lost[i] {
					t.Fatalf("%+v offered=%d lost=%d want %d", cfg, r.offered, r.lost, tc.lost[i])
				}
				if tc.name == "surge" && (r.plans[12].rate != 30 || r.plans[13].rate != 31 || r.plans[25].rate != 31 || r.plans[26].rate != 30) {
					t.Fatal("forecast must only use completed arrivals, including timeouts")
				}
			}
		})
	}
	for _, tc := range []struct{ low, high, recent, seasonal int }{
		{28, 32, 77, 55}, {24, 36, 266, 298},
	} {
		arrivals := referenceFortnight(tc.low, tc.high)
		cfg := referenceOptions{initial: tc.low}
		recent := runReference(t, arrivals, cfg)
		cfg.seasonal = true
		seasonal := runReference(t, arrivals, cfg)
		if recent.lost != tc.recent || seasonal.lost != tc.seasonal || !slices.Equal(recent.plans[:6], seasonal.plans[:6]) {
			t.Fatalf("daily %d/%d recent=%d seasonal=%d", tc.low, tc.high, recent.lost, seasonal.lost)
		}
	}
}

func TestQuotaReferencePlanning(t *testing.T) {
	levels := forecastLevels()
	if !slices.Equal(levels, []int{0, 4, 8, 12, 14, 15, 16}) {
		t.Fatal(levels)
	}
	pool := newReferencePool()
	want := []int{129, 99, 73, 38, 14, 0, 0}
	for i, k := range levels {
		count := 0
		for n := range 64 {
			if PreferEarly(int64(n), k) {
				count++
			}
			if count != (n+1)*k/16 {
				t.Fatalf("k=%d n=%d chose early %d times", k, n, count)
			}
		}
		got := pool.preview(referenceFortnight(30, 30)[:168], k, 0, math.MaxInt)
		if got != want[i] || pool != newReferencePool() {
			t.Fatalf("k=%d lost=%d, expected isolated preview with %d timeouts", k, got, want[i])
		}
	}
	if !betterForecast(0, 3, 16, 1, 0, 0) || !betterForecast(1, 1, 16, 1, 2, 0) || !betterForecast(1, 1, 4, 1, 1, 8) ||
		betterForecast(1, 0, 0, 0, 1, 16) || betterForecast(0, 1, 0, 0, 0, 16) || betterForecast(0, 0, 4, 0, 0, 4) {
		t.Fatal("forecast order must minimize nominal losses, stress losses, then intervention")
	}
	r := runReference(t, []int{30, 30, 30, 32, 1, 1, 1, 1, 60}, referenceOptions{horizon: 12})
	if r.plans[0].rate != 30 || r.plans[1].rate != 31 || r.plans[2].rate != 1 {
		t.Fatalf("wrong four-hour mean or future leakage: %+v", r.plans)
	}
}

func TestQuotaReferenceDispatchAndReset(t *testing.T) {
	pool := newReferencePool()
	for i := range pool.accounts {
		pool.accounts[i].busyUntil = 31
	}
	pool.accounts[0].busyUntil = 30
	copyPool := pool
	copyPool.accounts[0].busyUntil = 31
	if a, wait := copyPool.dispatch(0, true, nil); a != nil || wait != -1 || copyPool.now != 30 {
		t.Fatal("allowed a send beyond the deadline")
	}
	a, wait := pool.dispatch(0, true, nil)
	if a == nil || wait != 30 || a.busyUntil != 50 || a.remaining != [2]int{39, 499} {
		t.Fatal("excluded the last second or failed to debit both windows")
	}
	pool.advance(2*3600, nil)
	if a.remaining != [2]int{180, 499} || a.credit != [2]float64{1, 2} || a.reset != [2]int{7 * 3600, 100 * 3600} {
		t.Fatalf("short reset changed weekly balance: %+v", a)
	}
	for w := range 2 {
		pool := newReferencePool()
		for i := range pool.accounts {
			pool.accounts[i].credit[w] = 0
		}
		if a := pool.choose(true); a != nil {
			t.Fatalf("early ordering bypassed credit of window %d", w)
		}
	}
	for _, rate := range []int{0, 61} {
		if _, err := replayReference([]int{rate}, referenceOptions{mode: "early"}); err == nil {
			t.Fatalf("accepted rate %d outside the reference model", rate)
		}
	}
}
