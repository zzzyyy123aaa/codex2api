package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/cache"
	"github.com/codex2api/database"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
)

func TestQuotaPolicySettings(t *testing.T) {
	h, db, _ := newImagesSettingsHandler(t)
	get := invokeResponseCacheSettingsAdmin(t, h, http.MethodGet, nil)
	p := decodeResponseCacheSettingsResponse(t, get).QuotaPolicy
	if p.Version != 0 || p.Mode != "off" || p.ShortTarget != .9 || p.LongTarget != .85 {
		t.Fatal("incorrect defaults")
	}
	for _, set := range []func(*database.QuotaPolicy){
		func(p *database.QuotaPolicy) { p.Mode = "enforce" },
		func(p *database.QuotaPolicy) { p.Mode = "unknown" },
		func(p *database.QuotaPolicy) { p.ShortTarget = 90 },
		func(p *database.QuotaPolicy) { p.LongTarget = 0 },
		func(p *database.QuotaPolicy) { p.Reserve = .85 },
		func(p *database.QuotaPolicy) { p.Burst = 0 },
		func(p *database.QuotaPolicy) { p.QueueSeconds = 31 },
		func(p *database.QuotaPolicy) { p.SampleTTLSeconds = 0 },
		func(p *database.QuotaPolicy) { p.HorizonHours = 169 },
		func(p *database.QuotaPolicy) { p.RecalcMinutes = -1 },
		func(p *database.QuotaPolicy) { p.PlannerEnabled = true },
		func(p *database.QuotaPolicy) { p.StressScenarios = []string{"unknown"} },
		func(p *database.QuotaPolicy) { p.Subjects = []string{"a", "a"} },
		func(p *database.QuotaPolicy) { p.Fallback = "permit" },
	} {
		bad := p.Clone()
		set(&bad)
		rec := invokeResponseCacheSettingsAdmin(t, h, http.MethodPut, map[string]any{"scheduler_mode": "fill_first", "quota_policy": bad})
		if rec.Code != http.StatusBadRequest || !bytes.Contains(rec.Body.Bytes(), []byte("field")) {
			t.Fatal("invalid policy accepted or no field", rec.Code)
		}
	}
	p.Mode = "observe"
	p.RefreshPreflight = true
	p.RefreshReplay = true
	body := map[string]any{"scheduler_mode": "fill_first", "quota_policy": p}
	if c := invokeResponseCacheSettingsAdmin(t, h, http.MethodPut, body).Code; c != 200 {
		t.Fatal("save", c)
	}
	if !h.store.CodexPreflightEnabled() || !h.store.CodexHTTPReplayEnabled() || h.store.QuotaPaced() || h.store.GetSchedulerMode() != "fill_first" || h.store.QuotaObserver() == nil {
		t.Fatal("invalid apply")
	}
	got, err := db.GetSystemSettings(t.Context())
	if err != nil || got.QuotaPolicy.Version != 1 || got.QuotaPolicy.ShortTarget != .9 || got.QuotaPolicy.LongTarget != .85 {
		t.Fatal("invalid roundtrip", err)
	}
	if c := invokeResponseCacheSettingsAdmin(t, h, http.MethodPut, body).Code; c != 409 {
		t.Fatal("stale accepted", c)
	}
	if c := invokeResponseCacheSettingsAdmin(t, h, http.MethodPut, map[string]any{"scheduler_mode": "round_robin"}).Code; c != 409 {
		t.Fatal("unversioned mode accepted", c)
	}
	if c := invokeResponseCacheSettingsAdmin(t, h, http.MethodPut, map[string]any{"site_name": "legacy"}).Code; c != 200 {
		t.Fatal("unrelated legacy update failed", c)
	}
}

func TestQuotaPolicyAdminCAS(t *testing.T) {
	h, db, _ := newImagesSettingsHandler(t)
	second := auth.NewStore(db, nil, nil)
	defer second.Stop()
	tc := cache.NewMemory(4)
	defer tc.Close()
	h2 := NewHandler(second, db, tc, proxy.NewRateLimiter(0), "admin-secret")
	makeRouter := func(h *Handler) *gin.Engine {
		r := gin.New()
		api := r.Group("/api/admin")
		api.Use(h.adminAuthMiddleware())
		api.PUT("/quota/policy", h.PutQuotaPolicy)
		api.PUT("/settings", h.UpdateSettings)
		api.GET("/quota/policy", h.GetQuotaPolicy)
		return r
	}
	routers := []*gin.Engine{makeRouter(h), makeRouter(h2)}
	for _, method := range []string{"GET", "PUT"} {
		rec := httptest.NewRecorder()
		routers[0].ServeHTTP(rec, httptest.NewRequest(method, "/api/admin/quota/policy", nil))
		if rec.Code != 401 && rec.Code != 403 {
			t.Fatal("anonymous access", rec.Code)
		}
		if bytes.Contains(rec.Body.Bytes(), []byte("subjects")) {
			t.Fatal("policy leaked")
		}
	}
	in, err := json.Marshal(map[string]any{"scheduler_mode": "remaining_quota", "quota_policy": database.DefaultQuotaPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{
		bytes.Replace(in, []byte(`"version":0`), []byte(`"version":3,"version":0`), 1),
		bytes.Replace(in, []byte(`"version":0`), []byte(`"VERSION":0`), 1),
		bytes.Replace(in, []byte(`"refresh_replay":false`), []byte(`"refresh_replay":null`), 1),
		bytes.Replace(in, []byte(`"refresh_replay":false,`), nil, 1),
		bytes.Replace(in, []byte(`"scheduler_mode":`), []byte(`"scheduler_mode":"quota_paced","scheduler_mode":`), 1),
		bytes.Replace(in, []byte(`"quota_policy":`), []byte(`"quota_policy":{},"quota_policy":`), 1),
		bytes.Replace(in, []byte(`"quota_policy":`), []byte(`"QUOTA_POLICY":`), 1),
		bytes.Replace(in, []byte(`"quota_policy":`), []byte(`"other_setting":null,"quota_policy":`), 1),
		append(bytes.Clone(in), []byte("{}")...),
	} {
		for _, path := range []string{"/api/admin/quota/policy", "/api/admin/settings"} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("PUT", path, bytes.NewReader(bad))
			req.Header.Set("X-Admin-Key", "admin-secret")
			routers[0].ServeHTTP(rec, req)
			if rec.Code != 400 {
				t.Fatalf("ambiguous policy %s %d", path, rec.Code)
			}
		}
	}
	var wg sync.WaitGroup
	results := make(chan int, 2)
	for _, router := range routers {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("PUT", "/api/admin/quota/policy", bytes.NewReader(in))
			req.Header.Set("X-Admin-Key", "admin-secret")
			router.ServeHTTP(rec, req)
			results <- rec.Code
		})
	}
	wg.Wait()
	a, b := <-results, <-results
	if !(a == 200 && b == 409 || a == 409 && b == 200) {
		t.Fatal("writers", a, b)
	}
	p, err := db.GetQuotaPolicy(t.Context())
	if err != nil || p.Version != 1 {
		t.Fatal("partial commit", err)
	}
}
