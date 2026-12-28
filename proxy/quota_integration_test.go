package proxy

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/cache"
	"github.com/codex2api/config"
	"github.com/codex2api/database"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// F2: inspect both sides of the transport. Neither the observer queue nor the
// reservation count on its own can prove that a physical send was authorized.
type quotaE2E struct {
	*providerFixture
	audit   *sql.DB
	path    string
	a       *auth.Account
	subject string
	mu      sync.Mutex
	sent    map[string]database.QuotaAttempt
}

func newQuotaE2E(t *testing.T, limit int64) *quotaE2E {
	t.Helper()
	return newQuotaE2EWithDriver(t, limit, "sqlite")
}

func newQuotaE2EWithDriver(t *testing.T, limit int64, driver string) *quotaE2E {
	t.Helper()
	setupOutputGuardHTTPTestEnv(t)
	t.Setenv("CODEX_HTTP_AUTH_REPLAY", "true")
	t.Setenv("CODEX_HTTP_AUTH_PREFLIGHT", "false")
	t.Setenv("CODEX_PROVIDER_ROUTING", "observe")
	var path string
	var db *database.DB
	var audit *sql.DB
	var err error
	switch driver {
	case "sqlite":
		path = filepath.ToSlash(filepath.Join(t.TempDir(), "end-to-end.db"))
		db, err = database.New("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
		audit, err = sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { audit.Close() })
	case "postgres":
		db, audit = newQuotaPerformancePostgres(t)
	default:
		t.Fatal("invalid quota fixture driver")
	}
	tc := cache.NewMemory(32)
	t.Cleanup(func() { tc.Close() })
	store := auth.NewStore(db, tc, &database.SystemSettings{MaxConcurrency: 64})
	t.Cleanup(store.Stop)
	store.SetMaxRetries(0)
	store.SetMaxRateLimitRetries(0)
	h := NewHandler(store, db, &config.Config{AllowAnonymousV1: true}, nil)
	h.providerLab = &providerSandbox{}
	ctx := t.Context()
	k, err := db.InsertAPIKeyWithOptions(ctx, database.APIKeyInput{Key: modelQuotaTestKey, Name: "e2e", Limits: database.APIKeyLimits{ModelRequestLimits: []database.APIKeyModelRequestLimit{{Model: "gpt-5.5", MaxRequests: limit}}}})
	if err != nil {
		t.Fatal(err)
	}
	key, err := db.GetAPIKeyByID(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.InsertAccountWithCredentials(ctx, "fixture", map[string]any{"access_token": "old-at", "refresh_token": uuid.NewString(), "account_id": "workspace", "email": "fixture@example.invalid", "plan_type": "pro", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.LoadAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	q := &quotaE2E{providerFixture: &providerFixture{h: h, key: key}, a: store.FindByID(id), audit: audit, path: path, sent: map[string]database.QuotaAttempt{}}
	q.subject = q.bind(t, auth.QuotaAccountRef(q.a), "workspace")
	store.SetSchedulerMode("quota_paced")
	return q
}

func (q *quotaE2E) bind(t *testing.T, ref database.QuotaRef, workspace string) string {
	t.Helper()
	now := time.Now().Add(-time.Second)
	b, err := auth.ResolveQuotaSubject(ref, auth.QuotaEvidence{Basis: "verified", SubscriptionID: "fixture-" + workspace, Workspace: workspace, Application: "fixture", Windows: []string{auth.QuotaShort, auth.QuotaLong}, ValidFrom: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.h.db.BindQuotaSubject(t.Context(), b, 0); err != nil {
		t.Fatal(err)
	}
	budget := database.QuotaBudget{Subject: b.Subject, Limits: database.BudgetLimits{Safe: 32, Service: time.Second}}
	for _, d := range b.Windows {
		duration := 5 * time.Hour
		if d == auth.QuotaLong {
			duration = 168 * time.Hour
		}
		budget.Windows = append(budget.Windows, database.BudgetWindow{Dimension: d, Generation: "cycle", Standard: 1, Burst: 32, Target: 85 * database.BudgetPP, Last: now, FreshUntil: now.Add(time.Hour), Reset: now.Add(duration)})
	}
	if err := q.h.db.ConfigureQuotaBudget(t.Context(), budget, 0); err != nil {
		t.Fatal(err)
	}
	return b.Subject
}

func (q *quotaE2E) transport(t *testing.T, rt mockProvider) {
	t.Helper()
	// Even a cache miss must never reach a real model endpoint.
	enableOutputGuardHTTPTestResin(t, "http://127.0.0.1:1")
	poolKey := fmt.Sprintf("resin|%d", q.a.ID())
	entry := &poolEntry{client: &http.Client{Transport: mockProvider(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		rec := q.record(t, QuotaWriteID(r.Context()), "sending")
		if rec.KeyID != q.key.ID || !quotaSingleHeader(r.Header, "Chatgpt-Account-Id", q.a.CodexCredential().Stamp.Workspace) || rec.Attempt.Ref.Workspace != auth.QuotaAccountRef(q.a).Workspace || rec.Attempt.Ref.AccountID != q.a.ID() {
			t.Error("request escaped its permitted identity")
		}
		return rt(r)
	})}}
	entry.touch()
	prev, loaded := clientPool.Swap(poolKey, entry)
	t.Cleanup(func() {
		if loaded {
			clientPool.Store(poolKey, prev)
		} else {
			clientPool.Delete(poolKey)
		}
	})
}

func (q *quotaE2E) record(t *testing.T, id, state string) database.QuotaReservation {
	t.Helper()
	rec, got, err := q.h.db.QuotaReservationByID(t.Context(), id)
	if err != nil || got != state || id == "" || rec.Attempt.ID != id || rec.Attempt.LogicalID == "" || rec.Attempt.Subject != q.subject {
		t.Errorf("unmatched physical write: expected %q, got %q (%v)", state, got, err)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.sent[id]; ok {
		t.Error("permit reused")
	}
	q.sent[id] = rec.Attempt
	return rec
}

// A missing subscription cost is not proof of zero spend. Verify the durable
// finish event and both pending charges, then cover one window at a time.
func (q *quotaE2E) verify(t *testing.T, writes, turns int) {
	t.Helper()
	ctx := t.Context()
	if len(q.sent) != writes {
		t.Fatalf("physical writes=%d want %d", len(q.sent), writes)
	}
	ids := make([]string, 0, writes)
	logical := map[string]bool{}
	for id, a := range q.sent {
		ids = append(ids, id)
		logical[a.LogicalID] = true
		var events int
		if err := q.audit.QueryRowContext(ctx, `SELECT count(*) FROM quota_reservation r JOIN quota_settlement s ON r.attempt_id=s.attempt_id
      WHERE r.attempt_id=? AND r.state='unknown' AND s.outcome='unknown' AND s.event_id='finish:'||r.attempt_id
      AND r.began_at>0 AND r.written_at>0 AND r.ended_at>=r.began_at`, id).Scan(&events); err != nil || events != 1 {
			t.Fatalf("write/settlement mismatch: %d (%v)", events, err)
		}
	}
	if len(logical) != turns {
		t.Fatalf("logical turns=%d want %d", len(logical), turns)
	}
	var begun int
	if err := q.audit.QueryRowContext(ctx, `SELECT count(*) FROM quota_reservation WHERE subject=? AND began_at>0 AND state!='aborted'`, q.subject).Scan(&begun); err != nil || begun != writes {
		t.Fatalf("begun=%d writes=%d err=%v", begun, writes, err)
	}
	for covered := 0; covered <= 2; covered++ {
		b, err := q.h.db.QuotaBudget(ctx, q.subject)
		if err != nil || len(b.Windows) != 2 || b.Limits.Active != 0 || q.a.ActiveRequests.Load() != 0 || q.a.OccupiedRequests.Load() != 0 {
			t.Fatalf("budget or account slot leaked (%v)", err)
		}
		for i, w := range b.Windows {
			due := int64(writes)
			if i < covered {
				due = 0
			}
			if w.Generation != "cycle" || w.Pending != due || w.Used != int64(writes)-due {
				t.Fatalf("invalid coverage after %d observations: %+v", covered, w)
			}
		}
		if covered == 2 || writes == 0 {
			break
		}
		next := b.Windows[covered]
		next.Last = time.Now()
		next.Used = int64(writes)
		for range 2 {
			if err := q.h.db.ObserveQuotaWindow(ctx, q.subject, next, ids); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func (q *quotaE2E) usage(t *testing.T, n int) {
	t.Helper()
	usage, err := q.h.db.GetAPIKeyModelRequestUsage(t.Context(), q.key.ID, q.key.Limits.ModelRequestLimits, time.Now())
	if err != nil || len(usage) != 1 || int(usage[0].Used) != n {
		t.Fatalf("logical counter=%v want %d err=%v", usage, n, err)
	}
}

func quotaE2EStream(job string) *http.Response {
	return providerResponse(200, "text/event-stream", outputGuardTestDelta("msg", job)+outputGuardTestEvent(map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_" + job, "status": "completed", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": job}}}}}}))
}

func TestQuotaEndToEnd(t *testing.T) {
	t.Run("retry_budget", func(t *testing.T) {
		s := auth.NewStore(nil, nil, &database.SystemSettings{MaxRetries: 0})
		defer s.Stop()
		if s.GetMaxRetries() != 2 {
			t.Fatal("restart default changed, revisit retry expectations")
		}
		s.SetMaxRetries(0)
		if s.GetMaxRetries() != 0 {
			t.Fatal("runtime zero must disable normal retries")
		}
	})
	t.Run("provider", quotaE2EProvider)
	t.Run("personal", quotaE2EPersonal)
	t.Run("D05_pooled", quotaE2EPooled)
	t.Run("D04_sse", quotaE2EHTTP)
	t.Run("D06_continuation", quotaE2EContinuation)
	t.Run("wrong_workspace", func(t *testing.T) { quotaE2EWriteFence(t, false) })
	t.Run("ledger_write_failure", func(t *testing.T) { quotaE2EWriteFence(t, true) })
	t.Run("D07_parallel", quotaE2EParallel)
	t.Run("snapshot", quotaE2ESnapshot)
	t.Run("D08_refresh", quotaE2ERefresh)
}

func quotaE2ERefresh(t *testing.T) {
	const n = 5
	q := newQuotaE2E(t, n)

	q.awaitCredit(t, 2*n-1)
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	waiter, cancel := context.WithCancel(ctx)
	defer cancel()
	var oauth, old, fresh atomic.Int32
	var attempts [n][]database.QuotaAttempt // protected by q.mu during the requests
	firstGeneration := auth.QuotaAccountRef(q.a).CredentialGeneration
	all, rotated := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oauth.Add(1)

		// Hold the response until every non-late request is waiting, then
		// cancel just one waiter. No reliance on goroutine scheduling order.
		for {
			waits, _, _, _ := q.h.store.QuotaDiagnostics()
			if waits >= n-1 {
				break
			}
			select {
			case <-ctx.Done():
				t.Error("refresh barrier expired")
				return
			case <-time.After(time.Millisecond):
			}
		}
		cancel()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"new-at","refresh_token":"new-rt","expires_in":3600}`)
	}))
	defer server.Close()
	prev := auth.ResinRequestDecorator
	auth.ResinRequestDecorator = func(string, string) string { return server.URL }
	defer func() { auth.ResinRequestDecorator = prev }()
	q.transport(t, func(r *http.Request) (*http.Response, error) {
		body := string(readUpstreamRequestBody(r))
		job := -1
		for i := range n {
			if strings.Contains(body, fmt.Sprintf("job-%d-", i)) {
				if job != -1 {
					return nil, fmt.Errorf("mixed request bodies")
				}
				job = i
			}
		}
		if job == -1 {
			return nil, fmt.Errorf("unrecognized request")
		}
		q.mu.Lock()
		attempts[job] = append(attempts[job], q.sent[QuotaWriteID(r.Context())])
		q.mu.Unlock()
		if r.Header.Get("Authorization") == "Bearer old-at" {
			if old.Add(1) == n {
				close(all)
			}
			barrier := all
			if job == 4 {
				barrier = rotated
			}
			select {
			case <-barrier:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return providerResponse(401, "application/json", `{"error":{"code":"token_expired"}}`), nil
		}
		if r.Header.Get("Authorization") != "Bearer new-at" || job == 0 {
			t.Error("bad replay")
		}
		if fresh.Add(1) == 1 {
			close(rotated)
		}
		return quotaE2EStream(fmt.Sprintf("job-%d-", job)), nil
	})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			req := ctx
			if i == 0 {
				req = waiter
			}
			job := fmt.Sprintf("job-%d-", i)
			w := q.call(req, q.key, "gpt-5.5", fmt.Sprintf(`"input":%q,"stream":false`, job))
			if i != 0 && (w.Code != 200 || !strings.Contains(w.Body.String(), job)) {
				t.Errorf("job %d: status %d or incorrect output", i, w.Code)
			}
		})
	}
	wg.Wait()
	if got := [3]int32{oauth.Load(), old.Load(), fresh.Load()}; got != [3]int32{1, n, n - 1} || !q.a.IsAvailable() {
		t.Fatalf("OAuth/old/new=%v available=%v", got, q.a.IsAvailable())
	}
	q.usage(t, n)
	q.verify(t, 2*n-1, n)
	lastGeneration := auth.QuotaAccountRef(q.a).CredentialGeneration
	if waiter.Err() != context.Canceled || firstGeneration <= 0 || lastGeneration <= firstGeneration {
		t.Fatal("refresh or waiter cancellation not observed")
	}
	for i, sent := range attempts {
		want := 2
		if i == 0 {
			want = 1
		}
		if len(sent) != want || sent[0].Ordinal != 1 || sent[0].Ref.CredentialGeneration != firstGeneration {
			t.Fatalf("job %d has incorrect first attempt or replay count", i)
		}
		if want == 2 && (sent[1].Ordinal != 2 || sent[0].LogicalID != sent[1].LogicalID || sent[1].Ref.CredentialGeneration != lastGeneration) {
			t.Fatalf("job %d replay changed turns or used stale credentials", i)
		}
	}
}

// D04: successful SSE, terminal loss after a visible delta, and cancellation
// after dispatch but before the model supplies any output. Deliberately leave
// retries enabled for ambiguous sends so a blind replay would be observable.
func quotaE2EHTTP(t *testing.T) {
	q := newQuotaE2E(t, 100)
	q.h.store.SetMaxRetries(2)
	mode := "success"
	var cancel context.CancelFunc
	q.transport(t, func(r *http.Request) (*http.Response, error) {
		switch mode {
		case "compact":
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Error("unexpected compact path")
			}
			return providerResponse(200, "application/json", providerJSON), nil
		case "cancel":
			cancel()
			d := quotaDemandFrom(r.Context())
			if d == nil || d.flow == nil || !d.flow.cancelled() {
				t.Error("detached upstream lost downstream cancellation")
			}
			return providerResponse(200, "text/event-stream", ""), nil
		case "drop":
			return providerResponse(200, "text/event-stream", outputGuardTestDelta("item", "VISIBLE")), nil
		case "timeout":
			if trace := httptrace.ContextClientTrace(r.Context()); trace != nil && trace.WroteRequest != nil {
				trace.WroteRequest(httptrace.WroteRequestInfo{})
			}
			return nil, context.DeadlineExceeded
		}
		return quotaE2EStream("complete"), nil
	})
	for range 3 {
		w := q.call(t.Context(), q.key, "gpt-5.5", `"stream":true,"input":"hello"`)
		if w.Code != 200 || strings.Count(w.Body.String(), `"type":"response.completed"`) != 1 || strings.Count(w.Body.String(), `"type":"response.output_text.delta"`) != 1 {
			t.Fatalf("incomplete SSE: %d %s", w.Code, w.Body.String())
		}
	}
	mode = "compact"
	c, w := providerContext(t.Context(), q.key, `{"model":"gpt-5.5","input":"compact"}`)
	c.Request.URL.Path = "/v1/responses/compact"
	q.h.ResponsesCompact(c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"completed"`) {
		t.Fatalf("compact: %d %s", w.Code, w.Body.String())
	}
	rng := rand.New(rand.NewSource(621))
	for round := range 20 {
		modes := []string{"cancel", "drop", "timeout"}
		rng.Shuffle(len(modes), func(i, j int) { modes[i], modes[j] = modes[j], modes[i] })
		for _, mode = range modes {
			ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			cancel = stop
			before := len(q.sent)
			w := q.call(ctx, q.key, "gpt-5.5", `"input":"hello","stream":true`)
			if mode == "cancel" && ctx.Err() != context.Canceled {
				t.Error("cancel not propagated")
			}
			stop()
			if len(q.sent) != before+1 || strings.Contains(w.Body.String(), `"type":"response.completed"`) || (mode == "drop" && strings.Count(w.Body.String(), "VISIBLE") != 1) {
				t.Fatalf("%d %s writes=%d response=%d %s", round, mode, len(q.sent)-before, w.Code, w.Body.String())
			}
		}
	}
	q.usage(t, 64)
	q.verify(t, 64, 64)
}

func quotaE2EContinuation(t *testing.T) {
	resetResponseCacheStateForTest(testResponseCacheConfig())
	t.Cleanup(resetResponseCacheForTest)
	q := newQuotaE2E(t, 25)
	q.h.store.SetMaxRateLimitRetries(2)
	q.transport(t, func(r *http.Request) (*http.Response, error) {
		return providerResponse(429, "application/json", `{"error":{"message":"Too many requests","type":"rate_limit_error"}}`), nil
	})
	const body = `"previous_response_id":"resp_missing_f2","input":"continue"`
	for _, status := range []int{409, 503} {
		if status == 503 {
			backend := newRecordingResponseContextBackend(true)
			backend.boundedErr = errSyntheticBackend
			SetResponseContextCache(backend)
			t.Cleanup(func() { SetResponseContextCache(nil); _ = backend.TokenCache.Close() })
		}
		for range 20 {
			w := q.call(t.Context(), q.key, "gpt-5.5", body)
			if w.Code != status || len(q.sent) != 0 {
				t.Fatalf("unsafe continuation: %d (expected %d), writes %d", w.Code, status, len(q.sent))
			}
		}
	}
	SetResponseContextCache(nil)
	ctx := t.Context()
	sibling, err := q.h.db.InsertAccountWithCredentials(ctx, "other", map[string]any{"access_token": "other-at", "account_id": "other", "plan_type": "pro", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = q.h.store.LoadAccountByID(ctx, sibling); err != nil {
		t.Fatal(err)
	}
	other := q.h.store.FindByID(sibling)
	otherSubject := q.bind(t, auth.QuotaAccountRef(other), "other")
	const session = "f2-sticky"
	affinity := sessionAffinityKey(session, q.key.ID)
	q.h.store.BindSessionAffinity(affinity, q.a, "")
	c, w := providerContext(ctx, q.key, `{"model":"gpt-5.5","input":"pinned"}`)
	c.Set(contextPinnedAccountID, q.a.ID())
	c.Request.Header.Set("Session-Id", session)
	q.h.Responses(c)
	if w.Code != 429 {
		t.Fatalf("pinned 429 was lost: %d %s", w.Code, w.Body.String())
	}
	b, err := q.h.db.QuotaBudget(ctx, otherSubject)
	if err != nil || b.Limits.Active != 0 || len(b.Windows) != 2 || b.Windows[0].Pending+b.Windows[1].Pending != 0 {
		t.Fatal("pinned turn switched identity", err)
	}
	q.usage(t, 1)
	q.verify(t, 1, 1)

	// Replay is safe only with complete, independently supplied history. The
	// affinity still names A, which is now rate limited. No opaque ID may be
	// forwarded to B in place of that history.
	q.h.store.MarkResponsesRateLimited(q.a, time.Hour)
	second := &quotaE2E{providerFixture: q.providerFixture, a: other, subject: otherSubject, audit: q.audit, sent: map[string]database.QuotaAttempt{}}
	second.transport(t, func(r *http.Request) (*http.Response, error) {
		body := string(readUpstreamRequestBody(r))
		if !strings.Contains(body, "first-marker") || !strings.Contains(body, "second-marker") || !strings.Contains(body, "third-marker") || strings.Contains(body, "previous_response_id") {
			t.Error("portable history lost or leaked")
		}
		return quotaE2EStream("portable"), nil
	})
	c, w = providerContext(ctx, q.key, `{"model":"gpt-5.5","input":[{"role":"user","content":"first-marker"},{"role":"assistant","content":"second-marker"},{"role":"user","content":"third-marker"}]}`)
	c.Request.Header.Set("Session-Id", session)
	q.h.Responses(c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "portable") {
		t.Fatalf("portable replay status %d", w.Code)
	}
	second.usage(t, 2)
	second.verify(t, 1, 1)

}

// Five independent ordinary tasks with the same key, each using its own
// session. This checks isolation only, not desktop multi-agent behavior.
func quotaE2EParallel(t *testing.T) {
	q := newQuotaE2E(t, 15)
	q.transport(t, func(r *http.Request) (*http.Response, error) {
		body := string(readUpstreamRequestBody(r))
		at := strings.Index(body, "job-")
		if at < 0 || at+7 > len(body) {
			return nil, fmt.Errorf("job marker lost")
		}
		return quotaE2EStream(body[at : at+7]), nil
	})
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			for round := range 3 {
				job := fmt.Sprintf("job-%d-%d", i, round)
				c, w := providerContext(ctx, q.key, fmt.Sprintf(`{"model":"gpt-5.5","input":%q}`, job))
				c.Request.Header.Set("Session-Id", fmt.Sprintf("f2-task-%d", i))
				q.h.Responses(c)
				if w.Code != 200 || !strings.Contains(w.Body.String(), job) {
					t.Errorf("%s: status %d or mixed output", job, w.Code)
				}
			}
		})
	}
	wg.Wait()
	q.usage(t, 15)
	q.verify(t, 15, 15)
}

func quotaE2EPooled(t *testing.T) {
	q := newQuotaE2E(t, 100)
	for _, mode := range []string{"normal", "pre_send", "peer_lost", "interrupt", "steer"} {
		t.Run(mode, func(t *testing.T) {
			for n := range 20 {
				q.awaitCredit(t, 1)
				quotaE2ESocket(t, q, mode, n)
			}
		})
	}
	q.verify(t, 80, 80)
	q.usage(t, 80)
}

func quotaE2ESocket(t *testing.T, q *quotaE2E, mode string, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	socket, peer, closePair := newDownstreamWSPair(t)
	defer closePair()
	witness := new(SocketWriteWitness)
	ctx = witness.WithContext(ctx)
	c, _ := providerContext(ctx, q.key, "")
	q.h.attachAPIKeyModelRequestQuota(c, false)
	ctx = c.Request.Context()
	ctx = context.WithValue(ctx, socketQuotaAccountKey{}, q.a)
	ctx = withStoreQuotaArrival(ctx, q.h.store, uuid.NewString(), "responses", "gpt-5.5", "", 0)
	q.a.Mu().RLock()
	wire := CaptureQuotaWireLocked(ctx, q.a)
	q.a.Mu().RUnlock()
	verifyFrame := func(body []byte) database.QuotaReservation {
		t.Helper()
		id := witness.ID.Load()
		if witness.Count.Load() != 1 || id == nil {
			t.Fatal("expected exactly one socket write")
		}
		_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, raw, err := peer.ReadMessage(); err != nil || string(raw) != string(body) {
			t.Fatal("mismatched socket frame", err)
		}
		r := q.record(t, *id, "sending")
		if r.Attempt.Ref != wire.ref || r.KeyID != q.key.ID {
			t.Fatal("socket identity mismatch")
		}
		return r
	}
	if mode == "steer" {
		down, _, clean := newDownstreamWSPair(t)
		defer clean()
		reg := newResponsesWSInterruptRegistry()
		parent, turn := reg.begin(ctx, "stream")
		turn.responseID = "resp_parent"
		turn.steering.createdID = turn.responseID
		turn.steering.target = &responsesWSSteerTarget{account: q.a, generation: wire.ref.CredentialGeneration, publicModel: "gpt-5.5", upstreamModel: "gpt-5.5", cancel: cancel}
		control := new(openAIResponsesWSInterrupt)
		unregister := RegisterResponsesWSInterruptWriter(wire.WithHandshake(parent), func(payload []byte, gate func() error) error { return control.send(parent, socket, payload, gate) })
		defer unregister()
		c.Request = httptest.NewRequestWithContext(parent, http.MethodGet, "/v1/responses", nil)
		body := []byte(`{"type":"response.steer","previous_response_id":"resp_parent","input":"more"}`)
		if err := q.h.handleWSSteer(c, down, reg, responsesWSInboundMessage{payload: body, turn: n + 2}); err != nil {
			t.Fatal(err)
		}
		r := verifyFrame(body)
		if r.Attempt.Transport != "ws_steer" || turn.steering.pending.AttemptID() != r.Attempt.ID {
			t.Fatal("steer charged parent")
		}
		reg.finish(turn)
		return
	}
	pool := newOpenAIResponsesWSPool()
	spec := openAIResponsesWSSpec{accountID: q.a.ID(), quotaRef: wire.ref}
	leased := &openAIResponsesWSConn{spec: spec, conn: socket, created: time.Now()}
	pool.conns = []*openAIResponsesWSConn{leased}
	body := []byte(`{"type":"response.create","model":"gpt-5.5","input":"hi"}`)
	if mode == "pre_send" {
		cancel()
	}
	resp, err := pool.roundTrip(ctx, spec, body, wire)
	if mode == "pre_send" {
		if resp != nil || err == nil || witness.Count.Load() != 0 || leased.busy {
			t.Fatal("cancelled turn sent or lease leaked")
		}
		return
	}
	if err != nil || resp == nil {
		t.Fatal("pool failed", err)
	}
	verifyFrame(body)
	switch mode {
	case "normal":
		if err := peer.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_fixture","status":"completed","output":[]}}`)); err != nil {
			t.Fatal(err)
		}
	case "peer_lost":
		_ = peer.Close()
	case "interrupt":
		cancel()
		_ = resp.Body.Close()
	}
	_, err = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_ = resp.Body.Close()
	// A cancelled pipe can report its close before the reader goroutine
	// retires the upstream socket. Observe lease state under the pool lock.
	if mode == "normal" && err != nil || witness.Count.Load() != 1 {
		t.Fatal("unexpected stream outcome or replay", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		pool.mu.Lock()
		busy := leased.busy
		pool.mu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket slot leaked")
		}
		time.Sleep(time.Millisecond)
	}
}

func quotaE2EProvider(t *testing.T) {
	q := newQuotaE2E(t, 30)
	p, route := q.add(t, providerCases[0])
	q.a = q.h.store.FindByID(p.AccountID)
	// Same verified workspace and subscription: the route shares the native
	// account's subject but must retain its own selected account and target.
	b, err := auth.ResolveQuotaSubject(auth.QuotaAccountRef(q.a), auth.QuotaEvidence{Basis: "verified", SubscriptionID: "fixture-workspace", Workspace: "workspace", Application: "fixture", Windows: []string{auth.QuotaShort, auth.QuotaLong}, ValidFrom: time.Now().Add(-time.Second)})
	if err != nil || b.Subject != q.subject {
		t.Fatal("subscription did not aggregate", err)
	}
	if err := q.h.db.BindQuotaSubject(t.Context(), b, 0); err != nil {
		t.Fatal(err)
	}
	q.h.providerLab.transport = mockProvider(func(r *http.Request) (*http.Response, error) {
		rec := q.record(t, QuotaWriteID(r.Context()), "sending")
		if rec.KeyID != q.key.ID || rec.Target != route.Targets[0] || rec.Attempt.Ref.AccountID != q.a.ID() {
			t.Fatal("route identity mismatch")
		}
		return providerResponse(200, "application/json", providerJSON), nil
	})
	w := q.call(t.Context(), q.key, route.Alias, `"input":"fixture"`)
	if w.Code != 200 {
		t.Fatalf("provider status=%d %s", w.Code, w.Body.String())
	}
	q.verify(t, 1, 1)
}

func quotaE2EPersonal(t *testing.T) {
	q := newQuotaE2E(t, 1)
	ctx := t.Context()
	keys := database.PersonalKeys{Current: "k", Keys: map[string][]byte{"k": []byte(strings.Repeat("x", 32))}, Fingerprint: []byte(strings.Repeat("y", 32))}
	v, err := database.NewPersonalVault(ctx, q.h.db, "owner", "local", uuid.New().URN(), keys)
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := v.BeginTransfer(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	g := personalTestSession("a", 1).PersonalGrant
	g.ExpiresAt = time.Now().Add(time.Hour)
	g.RefreshToken, g.IDToken = uuid.NewString(), uuid.NewString()
	r, err := v.CommitTransfer(ctx, ticket, "a", g)
	if err != nil {
		t.Fatal(err)
	}
	if err = v.SelectRegistration(ctx, r.RegistrationID, r.Version, 0); err != nil {
		t.Fatal(err)
	}
	s, err := v.Session(ctx, r.RegistrationID)
	if err != nil {
		t.Fatal(err)
	}
	ref := database.QuotaRef{Source: "personal", Platform: "codex", Product: "chatgpt_direct", RegistrationID: r.RegistrationID, CredentialGeneration: s.Generation}
	q.subject = q.bind(t, ref, "personal")
	p := personalHarness(&s, func(req *http.Request) (*http.Response, error) {
		if req.Method == "GET" {
			return personalDirectory("a"), nil
		}
		rec := q.record(t, QuotaWriteID(req.Context()), "sending")
		if rec.PersonalHost != s.HostID || rec.PersonalOwner != s.Owner || rec.KeyID != 0 || rec.Attempt.Ref != ref {
			t.Fatal("personal identity mismatch")
		}
		return personalReply(200, "text/event-stream", personalCompleted), nil
	})
	p.controller = newQuotaLedger(q.h.store, ctx)
	cat := personalList(t, p)
	if err = personalStream(p, cat, personalExample); err != nil {
		t.Fatal(err)
	}
	q.verify(t, 1, 1)
}

// Trigger a concurrent committed observation between the binding timestamp
// and the snapshot query. The second connection is independent of the reader.
type quotaQuoteBarrier struct {
	context.Context
	once    sync.Once
	advance func()
}

func (b *quotaQuoteBarrier) Done() <-chan struct{} {
	b.once.Do(b.advance)
	return b.Context.Done()
}

func quotaE2ESnapshot(t *testing.T) {
	q := newQuotaE2E(t, 1)
	writer, err := database.New("sqlite", q.path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	b, err := writer.QuotaBudget(t.Context(), q.subject)
	if err != nil {
		t.Fatal(err)
	}
	next := b.Windows[0]
	var advanced bool
	gate := &quotaQuoteBarrier{Context: t.Context(), advance: func() {
		// Wait only for the wall clock to advance past the start of this query.
		start := time.Now()
		for !time.Now().After(start) {
			time.Sleep(time.Millisecond)
		}
		next.Last = time.Now()
		if err := writer.ObserveQuotaWindow(t.Context(), q.subject, next, nil); err != nil {
			t.Fatal(err)
		}
		advanced = true
	}}
	ledger := newQuotaLedger(q.h.store, t.Context())
	_, p, err := ledger.quote(gate, database.QuotaAttempt{Ref: auth.QuotaAccountRef(q.a), Model: "gpt-5.5"})
	if !advanced || err != nil || !p.Ready {
		t.Fatalf("snapshot rejected after concurrent observation: %s %v", p.Reason, err)
	}
	// Never use the observation as a substitute for the local clock.
	next.Last = time.Now().Add(time.Minute)
	if database.PreviewBudget([]database.BudgetWindow{next}, map[string]int64{next.Dimension: 1}, b.Limits, time.Now()).Ready {
		t.Fatal("future snapshot accepted")
	}
}

func quotaE2EWriteFence(t *testing.T, failWrite bool) {
	q := newQuotaE2E(t, 1)
	if failWrite {
		// Selection succeeds. The atomic transition right before the
		// physical write must fail without losing the unsent refund.
		if _, err := q.audit.ExecContext(t.Context(), `CREATE TRIGGER fail_begin BEFORE UPDATE OF state ON quota_reservation
 WHEN NEW.state='sending' BEGIN SELECT RAISE(ABORT,'test ledger write unavailable'); END`); err != nil {
			t.Fatal(err)
		}
	}
	client := &http.Client{Transport: mockProvider(func(*http.Request) (*http.Response, error) {
		t.Fatal("rejected write reached transport")
		return nil, nil
	})}
	body := []byte(`{"model":"gpt-5.5"}`)
	for range 20 {
		c, _ := providerContext(t.Context(), q.key, string(body))
		q.h.recordArrival(c, "responses", "gpt-5.5", "", len(body))
		ctx := c.Request.Context()
		a, _, _, err := q.h.nextRetryAccountWithGuard(ctx, "", q.key.ID, newRetryAccountExclusions(), nil, false, auth.SelectionOptions{Model: "gpt-5.5"})
		if err != nil || a == nil {
			t.Fatal("no reservation", err)
		}
		a.Mu().RLock()
		wire := CaptureQuotaWireLocked(ctx, a)
		a.Mu().RUnlock()
		req := quotaNativeRequest(ctx, a)
		req.Body = io.NopCloser(strings.NewReader(string(body)))
		req.ContentLength = int64(len(body))
		req.GetBody = nil
		if !failWrite {
			req.Header.Set("Chatgpt-Account-Id", "another-workspace")
		}
		resp, err := wire.doHTTP(client, req, a, "", body)
		q.h.store.Release(a)
		if resp != nil || !IsQuotaAdmissionError(err) {
			t.Fatal("write fence did not fail closed", err)
		}
		q.verify(t, 0, 0)
	}
	q.usage(t, 0)
}

// Direct socket sends and OAuth replays do not queue in account selection.
// Wait for actual credit instead of assuming test execution takes >=7ms.
func (q *quotaE2E) awaitCredit(t *testing.T, needed int64) {
	t.Helper()
	b, err := q.h.db.QuotaBudget(t.Context(), q.subject)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range b.Windows {
		end := time.Now().Add(2 * time.Second)
		for database.AdvanceWindow(w, time.Now()).Balance < needed {
			if time.Now().After(end) {
				t.Fatal("burst credit unavailable")
			}
			time.Sleep(time.Millisecond)
		}
	}

}
