package proxy

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	perfWorkers  = 100
	perfUpstream = 100 * time.Millisecond
	perfPayload  = `{"model":"mini"}`
)

type quotaPerfAccount struct {
	id                 int64
	workspace, subject string
}

// Keep samples per request. Stage percentiles are independent and must
// never be added to reconstruct the end-to-end admission percentile.
const (
	perfAdmission = iota
	perfArrival
	perfPreview
	perfReserve
	perfBeforeWrite
	perfConfirm
	perfCompletion
	perfStageCount
)

type quotaPerfTiming [perfStageCount]time.Duration

func (v quotaPerfTiming) String() string {
	return fmt.Sprintf("arrival_p95=%s preview_p95=%s reserve_p95=%s before_write_p95=%s confirm_p95=%s completion_p95=%s",
		v[perfArrival], v[perfPreview], v[perfReserve], v[perfBeforeWrite], v[perfConfirm], v[perfCompletion])
}

type quotaPerfResult struct {
	rate      float64
	p95       quotaPerfTiming
	count     int
	perWorker []int
}

// Opt in explicitly. A full comparison takes 153 minutes before setup/drain.
// QUOTA_TEST_PERFORMANCE=full go test -count=1 -timeout 3h -v -run '^TestQuotaPerformance$' ./proxy
// Set QUOTA_PERFORMANCE_DRIVER=postgres and an isolated QUOTA_TEST_POSTGRES URL
// for PostgreSQL. The local test cluster and TMPDIR must share the test disk.
// Neither smoke nor profile certifies performance.
func TestQuotaPerformance(t *testing.T) {
	profile := os.Getenv("QUOTA_TEST_PERFORMANCE")
	warm, stable, rounds := 500*time.Millisecond, time.Second, 1
	switch profile {
	case "":
		t.Skip("opt in with QUOTA_TEST_PERFORMANCE=smoke, profile or full")
	case "smoke":
	case "profile":
		warm, stable = 5*time.Second, 30*time.Second
	case "full":
		warm, stable, rounds = 2*time.Minute, 15*time.Minute, 3
		if deadline, ok := t.Deadline(); ok && time.Until(deadline) <= 9*(warm+stable) {
			t.Fatal("full requires a test timeout over 153 minutes, e.g. -timeout 3h")
		}
	default:
		t.Fatal("invalid QUOTA_TEST_PERFORMANCE")
	}
	driver := os.Getenv("QUOTA_PERFORMANCE_DRIVER")
	switch driver {
	case "", "sqlite":
		driver = "sqlite"
	case "postgres":
		if os.Getenv("QUOTA_TEST_POSTGRES") == "" {
			t.Fatal("postgres requires isolated QUOTA_TEST_POSTGRES")
		}
	default:
		t.Fatal("QUOTA_PERFORMANCE_DRIVER must be sqlite or postgres")
	}
	t.Logf("profile=%s driver=%s go=%s os=%s arch=%s cpus=%d gomaxprocs=%d selection=pinned subjects=%d workers=%d upstream=%v warm=%v stable=%v rounds=%d",
		profile, driver, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.GOMAXPROCS(0), perfWorkers, perfWorkers, perfUpstream, warm, stable, rounds)
	modes := []string{"off", "observe", "enforce"}
	samples := map[string][]quotaPerfResult{}
	invalid := map[string]int{}
	for round := range rounds {
		// Rotate order to share thermal/cache effects. Each subtest owns its
		// database so earlier trials cannot contribute backlog, credits or rows.
		for i := range modes {
			mode := modes[(round+i)%len(modes)]
			ok := t.Run(fmt.Sprintf("round_%d/%s", round+1, mode), func(t *testing.T) {
				q, accounts := newQuotaPerformanceFixture(t, mode, driver)
				t.Logf("driver=%s round=%d mode=%s max_open_conns=%d", driver, round+1, mode, q.h.db.Stats().MaxOpenConnections)
				pre := runQuotaPerformance(t, q, accounts, mode, "warm", warm)
				trial := runQuotaPerformance(t, q, accounts, mode, "stable", stable)
				verifyQuotaPerformance(t, q, accounts, mode, pre, trial)
				if !t.Failed() {
					samples[mode] = append(samples[mode], trial)
				}
			})
			if !ok {
				// Keep the failed subtest red, but collect the independent
				// modes and rounds too. An incomplete trial cannot qualify.
				invalid[mode]++
			}
		}
	}
	med := map[string]quotaPerfResult{}
	for _, mode := range modes {
		if invalid[mode] > 0 || len(samples[mode]) != rounds {
			t.Errorf("profile=%s driver=%s mode=%s invalid=%d valid=%d expected=%d", profile, driver, mode, invalid[mode], len(samples[mode]), rounds)
			continue
		}
		var rates []float64
		for _, r := range samples[mode] {
			rates = append(rates, r.rate)
		}
		slices.Sort(rates)
		var p95 quotaPerfTiming
		for stage := range p95 {
			var latencies []time.Duration
			for _, r := range samples[mode] {
				latencies = append(latencies, r.p95[stage])
			}
			slices.Sort(latencies)
			p95[stage] = latencies[rounds/2]
		}
		med[mode] = quotaPerfResult{rate: rates[rounds/2], p95: p95}
		t.Logf("profile=%s driver=%s mode=%s median_success_per_sec=%.6f median_admission_p95=%s median_stages=(%s)", profile, driver, mode, med[mode].rate, p95[perfAdmission], p95)
	}
	base, ok := med["off"]
	if !ok || base.rate <= 0 {
		t.Fatal("invalid control, comparison blocked")
	}
	for _, mode := range modes[1:] {
		trial, ok := med[mode]
		if !ok {
			continue
		}
		extra := trial.p95[perfAdmission] - base.p95[perfAdmission]
		t.Logf("profile=%s driver=%s mode=%s throughput_drop=%.6f%% added_admission_p95=%s thresholds_applied=%t", profile, driver, mode, 100*(1-trial.rate/base.rate), extra, profile == "full")
		if profile == "full" && (mode == "observe" && trial.rate < .95*base.rate || mode == "enforce" && (trial.rate < .85*base.rate || extra > 20*time.Millisecond)) {
			t.Errorf("%s performance gate failed", mode)
		}
	}
}

func newQuotaPerformancePostgres(t *testing.T) (*database.DB, *sql.DB) {
	t.Helper()
	raw := os.Getenv("QUOTA_TEST_POSTGRES")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("expected an isolated PostgreSQL URL")
	}
	owner, err := sql.Open("pgx", raw)
	if err != nil {
		t.Fatal("cannot open isolated PostgreSQL")
	}
	t.Cleanup(func() { owner.Close() })
	schema := "perf_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := owner.ExecContext(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal("cannot create isolated performance schema")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := owner.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error("failed to clean up performance schema", schema)
		}
	})

	// All connections, including migrations, use only this schema. Do not
	// pass a schema argument to New: its deployment fallback adds public.
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	audit, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal("cannot open performance audit connection")
	}
	t.Cleanup(func() { audit.Close() })
	var current, path string
	if err := audit.QueryRowContext(t.Context(), "SELECT current_schema(), current_setting('search_path')").Scan(&current, &path); err != nil || current != schema || path != schema {
		t.Fatal("performance schema not isolated")
	}
	db, err := database.New("postgres", u.String())
	if err != nil {
		t.Fatalf("cannot initialize isolated PostgreSQL fixture (%T)", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("failed to close PostgreSQL fixture")
		}
	})
	var tables int
	if err := audit.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_catalog.pg_tables
		WHERE schemaname=current_schema() AND tablename IN ('accounts','api_keys','quota_subject_binding',
		'quota_shadow_window','quota_demand','quota_attempt','quota_attempt_window','quota_subject_state',
		'quota_window_state','quota_reservation','quota_reservation_dimension','quota_settlement')`).Scan(&tables); err != nil || tables != 12 {
		t.Fatalf("incomplete PostgreSQL performance schema: tables=%d", tables)
	}
	return db, audit
}

func newQuotaPerformanceFixture(t *testing.T, mode, driver string) (*quotaE2E, []quotaPerfAccount) {
	t.Helper()
	q := newQuotaE2EWithDriver(t, 2_000_000, driver)
	s := q.h.store
	s.SetSchedulerMode("round_robin")
	s.SetQuotaObserver(nil)
	// No per-model rule in this comparison. All modes use the same ordinary Key.
	id, err := q.h.db.InsertAPIKey(t.Context(), "perf", "perf-local-fixture")
	if err != nil {
		t.Fatal(err)
	}
	q.key, err = q.h.db.GetAPIKeyByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	accounts := []quotaPerfAccount{{q.a.ID(), "workspace", q.subject}}
	for i := 1; i < perfWorkers; i++ {
		workspace := fmt.Sprintf("perf-%03d", i)
		id, err := q.h.db.InsertAccountWithCredentials(t.Context(), workspace, map[string]any{
			"access_token": "test-" + workspace, "account_id": workspace, "plan_type": "pro", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err = s.LoadAccountByID(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		subject := q.bind(t, auth.QuotaAccountRef(s.FindByID(id)), workspace)
		accounts = append(accounts, quotaPerfAccount{id, workspace, subject})
	}
	// Seed both shadow window heads before timing, including in the control.
	subjects := map[string]bool{}
	for _, a := range accounts {
		if a.subject == "" || subjects[a.subject] {
			t.Fatal("duplicate quota subject")
		}
		subjects[a.subject] = true
		b, err := q.h.db.QuotaBudget(t.Context(), a.subject)
		if err != nil || len(b.Windows) != 2 {
			t.Fatal("invalid budget", err)
		}
		for _, w := range b.Windows {
			period := 5 * time.Hour
			if w.Dimension == auth.QuotaLong {
				period = 168 * time.Hour
			}
			now := time.Now()
			sample := auth.QuotaSample{Window: w.Dimension, Source: "wham", ObservedAt: now, ReceivedAt: now, ResetAt: w.Reset, Period: period, Confidence: 1, HasUsage: true}
			window, ok := auth.ObserveWindow(database.QuotaWindow{}, a.subject, sample)
			if !ok {
				t.Fatal("invalid observation")
			}
			if err = q.h.db.ReconcileWindow(t.Context(), window, 0, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	if mode != "off" {
		// Match the fixture's Standard=1 in ledger units. Missing estimates
		// must not make observation look cheaper than a mapped workload.
		s.SetQuotaObserver(auth.NewQuotaObserver(q.h.db, auth.QuotaOptions{
			Prior: func(database.QuotaClass, string) float64 { return 1.0 / float64(database.BudgetPP) },
		}))
	}
	if mode == "enforce" {
		s.SetSchedulerMode("quota_paced")
	}
	if s.QuotaPaced() != (mode == "enforce") || (s.QuotaObserver() != nil) != (mode != "off") {
		t.Fatal("unexpected scheduler or observer")
	}
	return q, accounts
}

// Exercise the same arrival, pinned selection, permit, HTTP and completion
// code as a native request. Only the in-process RoundTripper can send. This
// isolates admission from TLS, the outer Gin router and payload translation.
func quotaPerformanceRequest(parent context.Context, q *quotaE2E, account quotaPerfAccount, mode string, physical *int) (quotaPerfTiming, bool, string) {
	var timing quotaPerfTiming
	started := time.Now()
	base, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	c := &gin.Context{Request: httptest.NewRequestWithContext(base, "POST", "/v1/responses", strings.NewReader(perfPayload))}
	c.Set(contextAPIKeyID, q.key.ID)
	c.Set(contextAPIKeyRow, q.key)
	c.Set(contextPinnedAccountID, account.id)
	q.h.recordRoutedArrival(c, resolveRequestSessionIdentity(c.Request.Header, []byte(perfPayload)), "responses", "mini", "", len(perfPayload))
	timing[perfArrival] = time.Since(started)
	ctx := c.Request.Context()
	defer releaseQuotaSelection(ctx)
	opts := auth.SelectionOptions{Model: "mini", Quota: selectionQuota(ctx)}
	blocked := false
	if opts.Quota != nil {
		// Time the original callbacks. Replacing the controller would bypass
		// the concrete *quotaLedger checks in selection and ConfirmWrite.
		preview, reserve := opts.Quota.Preview, opts.Quota.Reserve
		opts.Quota.Preview = func(ctx context.Context, a *auth.Account) (database.BudgetPreview, error) {
			at := time.Now()
			v, err := preview(ctx, a)
			timing[perfPreview] += time.Since(at)
			if err == nil && !v.Ready {
				blocked = true
			}
			return v, err
		}
		opts.Quota.Reserve = func(ctx context.Context, a *auth.Account) (func(), error) {
			at := time.Now()
			abort, err := reserve(ctx, a)
			timing[perfReserve] += time.Since(at)
			return abort, err
		}
	}
	// A no-wait selection is deliberate. A preview requiring credit invalidates
	// the ample-credit trial instead of silently entering the latency sample.
	s := q.h.store
	a, _ := s.AcquirePinnedAccountWithOptions(account.id, q.key.ID, nil, opts)
	if a == nil {
		return timing, blocked, "selection"
	}
	defer s.Release(a)
	if blocked || a.ID() != account.id {
		return timing, blocked, "identity_or_budget"
	}
	a.Mu().RLock()
	wire := CaptureQuotaWireLocked(ctx, a)
	a.Mu().RUnlock()
	var beforeWrite, replied time.Time
	// On Windows a fast request can reach the transport in the same
	// monotonic clock tick. Keep that zero latency in the sample.
	sent := false
	client := &http.Client{Transport: mockProvider(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		(*physical)++
		if sent || (QuotaWriteID(req.Context()) != "") != (mode == "enforce") || !quotaSingleHeader(req.Header, "ChatGPT-Account-Id", account.workspace) {
			return nil, fmt.Errorf("invalid simulated write")
		}
		sent = true
		now := time.Now()
		timing[perfAdmission] = now.Sub(started)
		timing[perfBeforeWrite] = now.Sub(beforeWrite)
		timer := time.NewTimer(perfUpstream)
		defer timer.Stop()
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-timer.C:
			replied = time.Now()
			return providerResponse(http.StatusOK, "application/json", providerJSON), nil
		}
	})}
	req := quotaNativeRequest(ctx, a)
	beforeWrite = time.Now()
	resp, err := wire.doHTTP(client, req, a, "", []byte(perfPayload))
	if err != nil {
		return timing, false, "send"
	}
	timing[perfConfirm] = time.Since(replied)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || string(data) != providerJSON || !sent {
		return timing, false, "response"
	}
	send := quotaSendForReader(resp.Body)
	if (send != nil) != (mode != "off") {
		return timing, false, "meter"
	}
	if send != nil {
		at := time.Now()
		send.observeJSON(data)
		timing[perfCompletion] = time.Since(at)
	}
	return timing, false, ""
}

// Two phases at 100 workers and >=100ms per request yield <=1,020,200
// successes. Allow roughly 12 KiB per request for both ledgers and indexes,
// with a separate free-space floor for WAL, temporary files and cleanup.
const (
	perfStorageLimit = 12 << 30
	perfStorageFloor = 2 << 30
)

func quotaPerformanceStorage(parent context.Context, q *quotaE2E) (int64, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	var size int64
	if q.h.db.Driver() == "postgres" {
		err := q.audit.QueryRowContext(ctx, `SELECT sum(pg_total_relation_size(oid)) FROM pg_catalog.pg_class
			WHERE relnamespace=current_schema()::regnamespace AND relkind='r'`).Scan(&size)
		if err != nil || size <= 0 {
			return 0, fmt.Errorf("cannot measure isolated PostgreSQL schema")
		}
	} else {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			stat, err := os.Stat(q.path + suffix)
			if err == nil {
				size += stat.Size()
			} else if suffix == "" || !os.IsNotExist(err) {
				return 0, fmt.Errorf("cannot measure SQLite fixture")
			}
		}
	}
	if size > perfStorageLimit {
		return size, fmt.Errorf("trial exceeded the %d GiB safety limit", perfStorageLimit>>30)
	}
	return size, nil
}

func quotaPerformanceFreeSpace(parent context.Context) error {
	// The isolated PostgreSQL cluster and SQLite trials use the same local
	// filesystem as TMPDIR. A stalled filesystem probe must fail the trial
	// independently of the schema query and the request deadlines.
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		free, err := quotaPerformanceFreeBytes(ctx, os.TempDir())
		switch {
		case err != nil:
			done <- fmt.Errorf("cannot check test disk")
		case free < perfStorageFloor:
			done <- fmt.Errorf("test disk below %d GiB free space", perfStorageFloor>>30)
		default:
			done <- nil
		}
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("test disk probe interrupted: %w", ctx.Err())
	}
}

func runQuotaPerformance(t *testing.T, q *quotaE2E, accounts []quotaPerfAccount, mode, phase string, duration time.Duration) quotaPerfResult {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	check := func() error {
		if _, err := quotaPerformanceStorage(t.Context(), q); err != nil {
			return err
		}
		return quotaPerformanceFreeSpace(t.Context())
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	// Bound disk growth during a long trial. Never delete rows or truncate a
	// live ledger to massage the benchmark. Abandon the trial cleanly instead.
	var monitor sync.WaitGroup
	var monitorErr error
	monitor.Go(func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := check(); err != nil {
					monitorErr = err
					cancel()
					return
				}
			}
		}
	})
	// Closed loop, one independent subject per worker. At 100 ms per
	// successful response there can be at most 901k stable latency samples.
	type worker struct {
		samples  []quotaPerfTiming
		physical int
		blocked  int
		failures map[string]int
	}
	results := make([]worker, len(accounts))
	start := make(chan struct{})
	var wg, ready sync.WaitGroup
	var deadline time.Time
	ready.Add(len(accounts))
	for i, a := range accounts {
		wg.Go(func() {
			w := &results[i]
			w.samples = make([]quotaPerfTiming, 0, duration/perfUpstream+1)
			ready.Done()
			<-start
			for ctx.Err() == nil && time.Now().Before(deadline) {
				d, blocked, reason := quotaPerformanceRequest(ctx, q, a, mode, &w.physical)
				if blocked {
					w.blocked++
				}
				if reason != "" {
					// Never let a failure silently reduce the next minute's load.
					// Count it and start a distinct logical request after at least
					// the simulated service time, bounding a fast rejection loop.
					if w.failures == nil {
						w.failures = make(map[string]int)
					}
					w.failures[reason]++
					time.Sleep(perfUpstream)
					continue
				}
				w.samples = append(w.samples, d)
			}
		})
	}
	ready.Wait()
	beforeDB := q.h.db.Stats()
	began := time.Now()
	deadline = began.Add(duration)
	close(start)
	wg.Wait()
	elapsed := time.Since(began)
	afterDB := q.h.db.Stats()
	cancel()
	monitor.Wait()
	if monitorErr != nil {
		t.Fatal(monitorErr)
	}
	size, err := quotaPerformanceStorage(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]int{}
	var blocked, failed, idle, successes, physical int
	perWorker := make([]int, len(accounts))
	for i, w := range results {
		blocked += w.blocked
		physical += w.physical
		for reason, n := range w.failures {
			failed += n
			reasons[reason] += n
		}
		if len(w.samples) == 0 {
			idle++
		}
		successes += len(w.samples)
		perWorker[i] = len(w.samples)
	}
	t.Logf("mode=%s phase=%s elapsed_with_drain=%s successes=%d errors=%d reasons=%v budget_wait_required=%d workers_without_success=%d db_bytes=%d", mode, phase, elapsed, successes, failed, reasons, blocked, idle, size)
	t.Logf("mode=%s phase=%s pool_open=%d pool_wait_count=%d pool_wait_duration=%s", mode, phase, afterDB.OpenConnections, afterDB.WaitCount-beforeDB.WaitCount, afterDB.WaitDuration-beforeDB.WaitDuration)
	logical := successes + failed
	if logical > 0 {
		t.Logf("mode=%s phase=%s logical=%d physical=%d success_pct=%.6f attempts_per_request=%.6f observer_cumulative=%+v",
			mode, phase, logical, physical, 100*float64(successes)/float64(logical), float64(physical)/float64(logical), q.h.store.QuotaObserver().Stats())
	}
	if t.Context().Err() != nil || elapsed <= 0 {
		t.Fatal("interrupted performance trial")
	}
	if failed > 0 || blocked > 0 || idle > 0 || elapsed < duration || physical != successes {
		// Retain the raw metrics and still audit both phases, but never add
		// an incomplete trial to the comparison.
		t.Error("invalid ample-credit trial")
	}
	result := quotaPerfResult{rate: float64(successes) / elapsed.Seconds(), count: successes, perWorker: perWorker}
	if successes == 0 {
		return result
	}
	latencies := make([]time.Duration, 0, successes)
	for stage := range result.p95 {
		latencies = latencies[:0]
		for _, w := range results {
			for _, sample := range w.samples {
				latencies = append(latencies, sample[stage])
			}
		}
		slices.Sort(latencies)
		result.p95[stage] = latencies[(95*successes-1)/100]
	}
	t.Logf("mode=%s phase=%s success_per_sec=%.6f admission_p95=%s %s", mode, phase, result.rate, result.p95[perfAdmission], result.p95)
	return result
}

func verifyQuotaPerformance(t *testing.T, q *quotaE2E, accounts []quotaPerfAccount, mode string, pre, trial quotaPerfResult) {
	t.Helper()
	writes := pre.count + trial.count
	observer := q.h.store.QuotaObserver()
	drainStart := time.Now()
	q.h.store.SetQuotaObserver(nil)
	drain := time.Since(drainStart)
	stats := observer.Stats()
	size, err := quotaPerformanceStorage(t.Context(), q)
	if err != nil {
		t.Error(err)
	}
	t.Logf("mode=%s writes=%d db_bytes_after_drain=%d drain=%s drained_observer=%+v", mode, writes, size, drain, stats)
	timings := observer.Timings()
	t.Logf("mode=%s observer_timings=%+v", mode, timings)
	wantShadow, wantLedger := 0, 0
	if mode != "off" {
		wantShadow = writes
	}
	if mode == "enforce" {
		wantLedger = writes
	}
	if stats.Accepted != uint64(3*wantShadow) || timings.Events != stats.Accepted ||
		stats.Failed+stats.Dropped+stats.Unmapped+stats.Incomplete+stats.MissingSamples != 0 {
		t.Error("incomplete quota observation")
	}
	// Count both total and valid rows in one scan. Extra unfinished attempts,
	// missing window details and failed confirmations also invalidate the run.
	for _, check := range []struct {
		table, valid string
		want         int
	}{
		{"quota_demand", "arrived_at>0", wantShadow},
		{"quota_attempt", "finished_at>0 AND outcome='possible' AND subject<>'' AND event_version=1", wantShadow},
		{"quota_attempt_window", "event_version=1 AND pending_pp>0 AND covered_version=0", 2 * wantShadow},
		{"quota_reservation", "state='unknown' AND began_at>0 AND written_at>0 AND ended_at>=began_at", wantLedger},
		{"quota_reservation_dimension", "reserved=1 AND pending=1 AND covered_at=0", 2 * wantLedger},
		{"quota_settlement", "outcome='unknown' AND event_id='finish:'||attempt_id", wantLedger},
	} {
		query := "SELECT count(*), count(*) FILTER (WHERE " + check.valid + ") FROM " + check.table
		var count, valid int
		if err := q.audit.QueryRowContext(t.Context(), query).Scan(&count, &valid); err != nil {
			t.Errorf("cannot audit %s: %v", check.table, err)
			continue
		}
		t.Logf("mode=%s table=%s rows=%d valid=%d expected=%d", mode, check.table, count, valid, check.want)
		if count != check.want || valid != check.want {
			t.Errorf("invalid %s count", check.table)
		}
	}
	pending := map[string]int64{}
	for i, a := range accounts {
		b, err := q.h.db.QuotaBudget(t.Context(), a.subject)
		acc := q.h.store.FindByID(a.id)
		if err != nil || b.Limits.Active != 0 || len(b.Windows) != 2 || acc == nil || acc.ActiveRequests.Load() != 0 || acc.OccupiedRequests.Load() != 0 {
			t.Fatal("leaked account or ledger slot", err)
		}
		var want int64
		if mode == "enforce" {
			want = int64(pre.perWorker[i] + trial.perWorker[i])
		}
		for _, w := range b.Windows {
			pending[w.Dimension] += w.Pending
			if w.Pending != want || w.Used != 0 || w.Generation != "cycle" {
				t.Errorf("worker=%d dimension=%s pending=%d expected=%d used=%d", i, w.Dimension, w.Pending, want, w.Used)
			}
		}
	}
	t.Logf("mode=%s pending=%v expected_per_window=%d active=0", mode, pending, wantLedger)
	if pending[auth.QuotaShort] != int64(wantLedger) || pending[auth.QuotaLong] != int64(wantLedger) {
		t.Errorf("wrong dual-window charges: %v", pending)
	}
}
