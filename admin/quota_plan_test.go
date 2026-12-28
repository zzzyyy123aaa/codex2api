package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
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

func dashboardGet(h *Handler, path string, admin bool) *httptest.ResponseRecorder {
	r := gin.New()
	group := r.Group("/api/admin", h.adminAuthMiddleware())
	h.registerQuotaDashboardRoutes(group)
	group.GET("/accounts/live", h.GetAccountLiveState)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/admin"+path, nil)
	if admin {
		req.Header.Set("X-Admin-Key", "admin-secret")
	} else {
		req.Header.Set("Authorization", "Bearer ordinary-key")
	}
	r.ServeHTTP(rr, req)
	return rr
}
func TestQuotaDashboardAccess(t *testing.T) {
	h, _, _ := newImagesSettingsHandler(t)
	r := gin.New()
	api := r.Group("/api/admin", h.adminAuthMiddleware())
	h.registerQuotaDashboardRoutes(api)
	h.registerResourceDashboardRoutes(api)
	for _, name := range []string{"X-Admin-Key", "Authorization"} {
		for _, path := range []string{"/quota/decisions", "/quota/forecast", "/provider-resources", "/provider-audit", "/provider-prices"} {
			req := httptest.NewRequest("GET", "/api/admin"+path, nil)
			prefix := ""
			if name == "Authorization" {
				prefix = "Bearer "
			}
			req.Header.Add(name, prefix+"admin-secret")
			req.Header.Add(name, prefix+"ordinary-key")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != 401 || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal(path, w.Code)
			}
		}
	}
	h.store.AddAccount(&auth.Account{DBID: 1, AccessToken: "sensitive-value"})
	for _, path := range []string{"/quota/decisions", "/quota/forecast", "/accounts/live?ids=1&quota=1"} {
		if rr := dashboardGet(h, path, false); rr.Code < 400 || strings.Contains(rr.Body.String(), "sensitive") {
			t.Fatal(path, rr.Code)
		}
	}
	for _, p := range []string{"/quota/forecast?hours=169", "/quota/forecast?hours=2&offset=167", "/quota/decisions?limit=101", "/quota/decisions?hours=169"} {
		if got := dashboardGet(h, p, true); got.Code != 400 {
			t.Fatal(p, got.Code)
		}
	}
	if rr := dashboardGet(h, "/quota/forecast", true); rr.Code != 200 || !strings.Contains(rr.Body.String(), "planner_disabled") {
		t.Fatal(rr.Code)
	}
	for _, e := range []auth.QuotaDecision{
		{AccountID: 1, Action: "wait", Reason: "credit_wait", LogicalID: "sensitive-value", AttemptID: "sensitive-value", Stage: "preview"},
		{AccountID: 2, Action: "rejected", Reason: "policy_changed"},
		{Source: "personal", Reason: "pinned"},
		{AccountID: 1, Action: "sensitive-value", Reason: "sensitive-value", Source: "sensitive-value", Stage: "sensitive-value"},
	} {
		h.store.RecordQuotaDecision(e)
	}
	rr := dashboardGet(h, "/quota/decisions", true)
	var out struct {
		Total     int
		Decisions []struct{ Reason string }
	}
	if rr.Code != 200 || strings.Contains(rr.Body.String(), "sensitive") || json.Unmarshal(rr.Body.Bytes(), &out) != nil || out.Total != 2 || out.Decisions[0].Reason != "unknown" || out.Decisions[1].Reason != "credit_wait" {
		t.Fatal("invalid projection", rr.Code, out)
	}
}
func TestQuotaDashboardUpstream(t *testing.T) {
	h, _, _ := newImagesSettingsHandler(t)
	h.store.AddAccount(&auth.Account{DBID: 1})
	h.store.RecordQuotaDecision(auth.QuotaDecision{AccountID: 1, Stage: "upstream", Action: "cooldown", Source: "legacy", Reason: "model_rate"})
	h.store.RecordQuotaDecision(auth.QuotaDecision{AccountID: 1, Stage: "upstream", Action: "rejected", Source: "legacy", Reason: "permission_denied"})
	var out struct {
		Decisions []struct{ Reason, Secondary string }
		Reasons   map[string]int
	}
	rr := dashboardGet(h, "/quota/decisions?account_id=1", true)
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil || len(out.Decisions) != 2 ||
		out.Decisions[0].Reason != "permission_denied" || out.Decisions[1].Reason != "upstream_cooldown" ||
		out.Decisions[1].Secondary != "model_rate" || out.Reasons["upstream_cooldown"] != 1 {
		t.Fatal(rr.Code, out)
	}
}
func TestQuotaDashboardAttribution(t *testing.T) {
	t.Setenv("CODEX_PROVIDER_ROUTING", "observe")
	h, db, _ := newImagesSettingsHandler(t)
	p, err := db.SaveProviderResource(t.Context(), database.ProviderResource{Platform: "openai", Product: "api", Region: "global", Protocol: "responses", BillingScope: "test", Enabled: true, Models: []database.ProviderModel{{Model: "m", Stream: true}}}, uuid.NewString())
	if err != nil || h.store.FindByID(p.AccountID) != nil {
		t.Fatal("dedicated resource fixture", err)
	}
	h.store.RecordQuotaDecision(auth.QuotaDecision{AccountID: p.AccountID, Stage: "route", Action: "eligible", Source: "provider", Reason: "plan_balanced", PolicyVersion: 2, SubjectPolicyVersion: 19, Dimension: "spend:USD:day"})
	path := fmt.Sprintf("/quota/decisions?account_id=%d", p.AccountID)
	got := dashboardGet(h, path, true)
	var out struct{ Decisions []map[string]any }
	if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &out) != nil || len(out.Decisions) != 1 {
		t.Fatal(got.Code)
	}
	x := out.Decisions[0]
	if x["action"] != "eligible" || x["reason"] != "plan_balanced" || x["policy_version"] != float64(2) || x["subject_policy_version"] != float64(19) || x["dimension"] != "spend" {
		t.Fatal(x)
	}
	p.Enabled = false
	if _, err = db.SaveProviderResource(t.Context(), p, ""); err != nil {
		t.Fatal(err)
	}
	if got = dashboardGet(h, path, true); got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &out) != nil || len(out.Decisions) != 0 {
		t.Fatal("disabled resource remained visible")
	}
	if _, _, err := db.QuotaLiveRows(t.Context(), map[string]database.QuotaRef{"legacy": {Source: "legacy"}}, 1); err != database.ErrQuotaPolicyVersion {
		t.Fatal("stale projection", err)
	}
}

func TestQuotaDashboardWindowsAndPlan(t *testing.T) {
	at := time.Now().UTC()
	p := database.DefaultQuotaPolicy()
	w := database.BudgetWindow{Dimension: "5h", Generation: "1", Last: at, FreshUntil: at.Add(time.Minute), Reset: at.Add(time.Hour), Target: 90 * auth.BudgetPP, Used: 80 * auth.BudgetPP, Standard: auth.BudgetPP, Balance: -auth.BudgetPP}
	row := database.QuotaLiveRow{Binding: database.QuotaBinding{Subject: "sub", Windows: []string{"5h"}}, Budget: database.QuotaBudget{Windows: []database.BudgetWindow{w}, Limits: database.BudgetLimits{Safe: 2}}, Observed: map[string]time.Time{"5h": at}, Shadow: map[string]database.QuotaWindow{"5h": {ObservedAt: at, ResetAt: w.Reset, Estimator: json.RawMessage(`{"HasRate":true,"FastRate":10,"SlowRate":4}`)}}}
	usage := auth.AccountLiveUsageSnapshot{Threshold5h: .85, Threshold5hSource: "group"}
	view := quotaView(row, usage, p, at, 2)
	if !reflect.DeepEqual(row.Budget.Windows[0], w) {
		t.Fatal("projection modified snapshot")
	}
	v := view.Windows[0]
	if v.ValidUntil == nil || *v.ValidUntil != *optionalLiveTime(w.FreshUntil) {
		t.Fatal("missing sample deadline")
	}
	row.Previous = map[string]database.QuotaClose{"5h": {Used: 82, Reset: at, Observed: at.Add(-time.Second)}}
	delayed := row.Shadow["5h"]
	delayed.ObservedAt = at.Add(-10 * time.Minute)
	row.Shadow["5h"] = delayed
	late := quotaView(row, usage, p, at, 2).Windows[0]
	if late.Fast != nil || late.Slow != nil || late.Hit != nil || late.Residual == nil || *late.Residual != 18 {
		t.Fatal("expired estimator or revised historical residual")
	}
	if v.Credit == nil || *v.Credit != -1 || *v.Remaining != 5 || *v.Target != 85 || v.Early == nil || *v.Early != 30 || v.ThresholdSource != "group" {
		t.Fatal("wrong units, pace or pause", v)
	}
	if old := quotaView(row, usage, p, at.Add(time.Minute), 2); old.Windows[0].Credit != nil || old.Reason != "stale_sample" {
		t.Fatal("stale balance", old)
	}
	if x := quotaView(database.QuotaLiveRow{}, usage, p, at, 2); len(x.Windows) > 0 || x.Reason != "budget_unknown" {
		t.Fatal(x)
	}
	plan := database.QuotaPlan{InputAt: at, Segments: []database.QuotaPlanSegment{{Start: at, Demand: 4, Sent: 3, Misses: 1}, {Start: at.Add(time.Minute), Demand: 1, Sent: 1}, {Start: at.Add(time.Hour), Demand: 2, Misses: 2}}}
	report := auth.PlanReport{Arrivals: make([]int, 168)}
	if hours := dashboardHours(plan, report, 0, 168); len(hours) != 168 || hours[0].Sent != 4 || hours[0].Demand != 5 || hours[1].Misses != 2 {
		t.Fatal("segmentation")
	}
	if page := dashboardHours(plan, report, 1, 1); len(page) != 1 || page[0].Misses != 2 {
		t.Fatal("paging")
	}
}

func TestQuotaDashboardPublishedForecast(t *testing.T) {
	t.Setenv("CODEX_PROVIDER_ROUTING", "observe")
	h, db, _ := newImagesSettingsHandler(t)
	ctx := t.Context()
	key, err := db.InsertAPIKey(ctx, "synthetic", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Second)
	id, err := db.InsertAccountWithCredentials(ctx, "dashboard", map[string]any{"access_token": uuid.NewString(), "account_id": "work", "plan_type": "pro", "expires_at": now.Add(24 * time.Hour).Format(time.RFC3339), "models": []string{"sample"}, "allowed_api_key_ids": []int64{key}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = h.store.LoadAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	ref := auth.QuotaAccountRef(h.store.FindByID(id))
	b, err := auth.ResolveQuotaSubject(ref, auth.QuotaEvidence{ValidFrom: now.Add(-time.Hour), Basis: "verified", SubscriptionID: "private-test", Workspace: "work", Windows: []string{auth.QuotaLong}})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.BindQuotaSubject(ctx, b, 0); err != nil {
		t.Fatal(err)
	}
	// Only resets within a usable authorization interval may appear. This
	// subscription renews in three hours and the access grant lasts for 24.
	w := database.NewBudgetWindow(database.BudgetWindow{Dimension: auth.QuotaLong, Generation: "1", Target: 85 * auth.BudgetPP, Standard: auth.BudgetPP, Reset: now.Add(3 * time.Hour), FreshUntil: now.Add(3 * time.Hour)}, now)
	if err = db.ConfigureQuotaBudget(ctx, database.QuotaBudget{Subject: b.Subject, Limits: database.BudgetLimits{Safe: 3}, Windows: []database.BudgetWindow{w}}, 0); err != nil {
		t.Fatal(err)
	}
	k := auth.DemandKey{Scope: fmt.Sprint(key), Model: "sample", Protocol: "responses", CostClass: "medium:4", Binding: "free"}
	h.store.SetSchedulerMode(auth.SchedulerModeQuotaPaced)
	stop := h.store.StartQuotaPlanning(ctx, auth.QuotaPlannerOptions{Batches: []auth.KnownBatch{{Key: k, KnownAt: now, Start: now.Add(10 * time.Minute), Count: 1}}})
	defer stop()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err = h.store.CurrentPlan(ctx); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("planner unavailable", err, h.store.QuotaDecisions())
		}
		time.Sleep(20 * time.Millisecond)
	}
	var out struct {
		Active bool
		Hours  []dashboardHour
		Resets []auth.PlanReset
		Stress []auth.PlanComparison
	}
	rr := dashboardGet(h, "/quota/forecast", true)
	var versions struct {
		Policy  int64 `json:"policy_version"`
		Planner int64 `json:"plan_policy_version"`
	}
	if json.Unmarshal(rr.Body.Bytes(), &versions) != nil || versions.Policy != 0 || versions.Planner != 1 {
		t.Fatal("legacy pilot differs from cluster revision", versions)
	}
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil || !out.Active || len(out.Hours) != 168 || out.Hours[0].Arrivals != 1 || len(out.Stress) == 0 || len(out.Resets) != 1 || !out.Resets[0].At.Equal(w.Reset) || out.Resets[0].Window != auth.QuotaLong || strings.Contains(rr.Body.String(), b.Subject) || strings.Contains(rr.Body.String(), "medium:4") {
		t.Fatalf("active=%v hours=%d stress=%d resets=%d", out.Active, len(out.Hours), len(out.Stress), len(out.Resets))
	}
	h.store.InvalidateQuotaPlan("cooldown")
	if rr = dashboardGet(h, "/quota/forecast", true); rr.Code != 200 || !strings.Contains(rr.Body.String(), "\"active\":false") {
		t.Fatal("invalidated projection")
	}
}

func TestQuotaDashboardPageIsolation(t *testing.T) {
	ref := database.QuotaRef{Source: "legacy", AccountID: 9, CredentialGeneration: 1, Identity: "owner", Workspace: "a", Platform: "codex"}
	refs := map[int64]quotaPageIdentity{9: {Ref: ref, Usage: true}}
	key := quotaPageKey(refs, 1)
	if key == quotaPageKey(refs, 2) {
		t.Fatal("policy omitted")
	}
	for _, change := range []func(*database.QuotaRef){
		func(r *database.QuotaRef) { r.Workspace = "other" },
		func(r *database.QuotaRef) { r.CredentialGeneration++ },
		func(r *database.QuotaRef) { r.Identity = "new" },
		func(r *database.QuotaRef) { r.AccountID++ },
	} {
		v := ref
		change(&v)
		if key == quotaPageKey(map[int64]quotaPageIdentity{9: {Ref: v, Usage: true}}, 1) {
			t.Fatal("page identity collision")
		}
	}
	if key == quotaPageKey(map[int64]quotaPageIdentity{9: {Ref: ref}}, 1) ||
		key == quotaPageKey(map[int64]quotaPageIdentity{9: {Ref: ref, Usage: true}, 10: {}}, 1) {
		t.Fatal("status-only or unmapped account omitted from full-page key")
	}
	h, _, _ := newImagesSettingsHandler(t)
	a := &auth.Account{DBID: 9, AccountID: "work", CredentialGeneration: 1, AccessToken: "test-only"}
	h.store.AddAccount(a)
	rows := map[int64]quotaPageIdentity{9: {Ref: auth.QuotaAccountRef(a), Usage: true}}
	accounts := map[int64]*auth.Account{9: a}
	if !h.quotaPageCurrent(accounts, rows, 0) || h.quotaPageCurrent(accounts, rows, 1) || h.quotaPageCurrent(map[int64]*auth.Account{9: {DBID: 9}}, rows, 0) {
		t.Fatal("account pointer or policy not rechecked")
	}
	a.Mu().Lock()
	a.CredentialGeneration++
	a.Mu().Unlock()
	if h.quotaPageCurrent(accounts, rows, 0) {
		t.Fatal("accepted a page after credential rotation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.readQuotaPage(ctx, nil, nil, nil); err != context.Canceled {
		t.Fatal(err)
	}
}

func TestQuotaDashboardLiveReadOnly(t *testing.T) {
	if testing.Short() {
		t.Skip("1,000 concurrent admin reads")
	}
	gin.SetMode(gin.TestMode)
	h, db, _ := newImagesSettingsHandler(t)
	now := time.Now().UTC()
	var pages [2][]string
	var first string
	for i := 1; i <= 100; i++ {
		id := fmt.Sprint(i)
		a := &auth.Account{DBID: int64(i), AccountID: "work", CredentialGeneration: 1, AccessToken: "test-only", PlanType: "pro"}
		h.store.AddAccount(a)
		b, err := auth.ResolveQuotaSubject(auth.QuotaAccountRef(a), auth.QuotaEvidence{ValidFrom: now.Add(-time.Hour), Basis: "verified", SubscriptionID: "sub" + id, Workspace: "work", Windows: []string{"5h", "long"}})
		if err != nil {
			t.Fatal(err)
		}
		if err = db.BindQuotaSubject(t.Context(), b, 0); err != nil {
			t.Fatal(err)
		}
		budget := database.QuotaBudget{Subject: b.Subject, Limits: database.BudgetLimits{Safe: 3, Service: time.Second}}
		for _, name := range b.Windows {
			budget.Windows = append(budget.Windows, database.BudgetWindow{Dimension: name, Generation: "1", Target: 85 * auth.BudgetPP, Standard: auth.BudgetPP, Last: now, Reset: now.Add(time.Hour), FreshUntil: now.Add(time.Hour)})
		}
		if err = db.ConfigureQuotaBudget(t.Context(), budget, 0); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			first = b.Subject
		}
		pages[(i-1)/50] = append(pages[(i-1)/50], id)
	}
	read := func(ctx context.Context) []database.QuotaBudget {
		var out []database.QuotaBudget
		for _, page := range pages {
			for _, id := range page {
				var aid int64
				fmt.Sscan(id, &aid)
				b, e := auth.AdmissionBinding(ctx, db, auth.QuotaAccountRef(h.store.FindByID(aid)), now)
				if e != nil {
					t.Fatal(e)
				}
				current, e := db.QuotaBudget(ctx, b.Subject)
				if e != nil {
					t.Fatal(e)
				}
				out = append(out, current)
			}
		}
		return out
	}
	before := read(t.Context())
	router := gin.New()
	router.GET("/accounts/live", h.adminAuthMiddleware(), h.GetAccountLiveState)
	query := func(i int) bool {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/accounts/live?quota=1&ids="+strings.Join(pages[i%2], ","), nil)
		req.Header.Set("X-Admin-Key", "admin-secret")
		router.ServeHTTP(rr, req)
		return rr.Code == 200 && strings.Count(rr.Body.String(), "\"source\":\"ledger\"") == 100 && strings.Contains(rr.Body.String(), first) == (i%2 == 0) && !strings.Contains(rr.Body.String(), "test-only")
	}
	if !query(0) || !query(1) {
		t.Fatal("invalid projection")
	}
	var durations [1000]time.Duration
	var wg sync.WaitGroup
	for k := range 10 {
		wg.Go(func() {
			for j := range 100 {
				i := k*100 + j
				at := time.Now()
				if !query(i) {
					t.Errorf("failed page %d", i)
					return
				}
				durations[i] = time.Since(at)
			}
		})
	}
	wg.Wait()
	slices.Sort(durations[:])
	t.Logf("100 accounts, 50/page, concurrency 10, 1000 queries p95=%s", durations[949])
	if durations[949] > 500*time.Millisecond {
		t.Error("read latency gate")
	}
	if !reflect.DeepEqual(before, read(t.Context())) {
		t.Fatal("query changed budget")
	}
}
