package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/cache"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func providerDashboardFixture(t *testing.T) (*database.DB, *gin.Engine) {
	t.Helper()
	t.Setenv("CODEX_PROVIDER_ROUTING", "observe")
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "provider.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tc := cache.NewMemory(8)
	t.Cleanup(func() { tc.Close() })
	store := auth.NewStore(db, tc, nil)
	t.Cleanup(store.Stop)
	h := &Handler{db: db, store: store, adminSecretEnv: "fixture-admin", adminAuthThrottle: newAdminAuthThrottle()}
	g := gin.New()
	api := g.Group("/api/admin", h.adminAuthMiddleware())
	api.GET("/provider-routes", h.getProviderRoutes)
	api.PUT("/provider-routes", h.putProviderRoute)
	h.registerResourceDashboardRoutes(api)
	return db, g
}

func providerHTTP(g *gin.Engine, method, path string, v any) *httptest.ResponseRecorder {
	payload, _ := json.Marshal(v)
	r := httptest.NewRequest(method, "/api/admin"+path, bytes.NewReader(payload))
	r.Header.Set("X-Admin-Key", "fixture-admin")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func checkProviderResponse(t *testing.T, g *gin.Engine, method, path string, v any, code int) gjson.Result {
	t.Helper()
	w := providerHTTP(g, method, path, v)
	if w.Code != code {
		t.Fatalf("%s returned %d, want %d", path, w.Code, code)
	}
	if strings.Contains(w.Body.String(), "fixture-secret") || strings.Contains(w.Body.String(), "fixture-key") || strings.Contains(w.Body.String(), "fixture-admin") {
		t.Fatal("credential disclosure")
	}
	return gjson.ParseBytes(w.Body.Bytes())
}

func TestProviderDashboardAdmin(t *testing.T) {
	db, g := providerDashboardFixture(t)
	ctx := t.Context()
	key, err := db.InsertAPIKey(ctx, "test", "fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/provider-resources", "/provider-prices", "/provider-audit"} {
		req := httptest.NewRequest("GET", "/api/admin"+path, nil)
		req.Header.Set("Authorization", "Bearer fixture-key")
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s accepted ordinary key: %d", path, rec.Code)
		}
	}
	check := func(method, path string, v any, code int) gjson.Result {
		return checkProviderResponse(t, g, method, path, v, code)
	}
	original := database.ProviderResource{Platform: "ark", Product: "payg", Region: "cn-beijing", BillingScope: "project", Protocol: "responses", Enabled: true, Models: []database.ProviderModel{{Model: "sample", Stream: true}}}
	input := gin.H{"provider": original, "api_key": "fixture-secret"}
	check("PUT", "/provider-resources", json.RawMessage(`{"confirmed":false,"Confirmed":true,"provider":{}}`), 400)
	check("PUT", "/provider-resources", input, 400)
	input["confirmed"] = true
	saved := check("PUT", "/provider-resources", input, 200)
	id := saved.Get("id").Int()
	original.AccountID = id
	original.Version = 1
	list := check("GET", "/provider-resources?platform=ark&page_size=1", nil, 200)
	if list.Get("total").Int() != 1 || list.Get("resources.0.account_id").Int() != id || list.Get("resources.0.balance").Type != gjson.Null {
		t.Fatal("resource projection")
	}
	check("GET", "/provider-resources?page_size=101", nil, 400)
	r := database.ProviderRoute{KeyID: key, Alias: "provider/auto/test", Mode: "auto", Enabled: true, Targets: []database.ProviderTarget{{AccountID: id, Version: 1, Model: "sample", Region: original.Region, Product: original.Product, Currency: "CNY", PaidLimitMinor: 100, DailyLimitMinor: 101}}}
	check("PUT", "/provider-routes", r, 400)
	r.Targets[0].DailyLimitMinor = 50
	check("PUT", "/provider-routes", r, 200)
	preview := gin.H{"key_id": key, "alias": r.Alias, "expected_version": 1, "policy_version": 0, "input_bucket": 4, "effort": "medium", "capabilities": gin.H{"stream": true}}
	if v := check("POST", "/provider-routes/preview", preview, 200); v.Get("decision").String() != "rejected" || v.Get("candidates.0.reason").String() != "capability" {
		t.Fatal("explicit effort must require reasoning capability")
	}
	delete(preview, "effort")
	v := check("POST", "/provider-routes/preview", preview, 200)
	encoded, _ := json.Marshal(preview)
	duplicated := bytes.Replace(encoded, []byte(`"stream":true`), []byte(`"stream":false,"Stream":true`), 1)
	check("POST", "/provider-routes/preview", json.RawMessage(duplicated), 400)
	// Unicode long s aliases S in encoding/json but not strings.ToLower.
	duplicated = bytes.Replace(encoded, []byte(`"stream":true`), []byte(`"stream":false,"\u017ftream":true`), 1)
	check("POST", "/provider-routes/preview", json.RawMessage(duplicated), 400)
	if !v.Get("preview_only").Bool() || v.Get("candidates.0.reason").String() != "budget_unknown" || v.Get("candidates.0.wait_ms").Type != gjson.Null {
		t.Fatal("unknown budget must remain unknown")
	}
	for _, field := range []string{"input", "headers", "api_key", "body", "upstream_url", "url", "token"} {
		preview[field] = "fixture-secret"
		check("POST", "/provider-routes/preview", preview, 400)
		delete(preview, field)
	}
	preview["expected_version"] = 99
	check("POST", "/provider-routes/preview", preview, 409)
	preview["expected_version"] = 1
	preview["policy_version"] = 99
	check("POST", "/provider-routes/preview", preview, 409)
	preview["policy_version"] = 0
	preview["key_id"] = 9999
	check("POST", "/provider-routes/preview", preview, 404)
	preview["key_id"] = key
	changes := []database.ProviderModel{{Model: "sample"}, {Model: "addition", Stream: true}}
	wrong := original
	wrong.Models = changes
	check("PUT", "/provider-resources", gin.H{"provider": wrong, "confirmed": true}, 400)
	q := gin.H{"account_id": id, "expected_version": 1, "models": changes}
	diff := check("POST", "/provider-models/diff", q, 200)
	if diff.Get("changes.0.change").String() != "added" || diff.Get("changes.1.aliases.0").String() != r.Alias {
		t.Fatal("diff missed change")
	}
	q["model"] = "sample"
	q["confirmed"] = true
	approved := check("POST", "/provider-models/approve", q, 200)
	if approved.Get("provider.models.#").Int() != 1 || approved.Get("provider.models.0.stream").Bool() {
		t.Fatal("unreviewed change applied")
	}
	check("POST", "/provider-models/approve", q, 409)
	check("POST", "/provider-routes/preview", preview, 404)
	current, err := db.ProviderResource(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.CheckProviderRevision(ctx, key, r.Alias, 1, r.Targets[0], 1); err == nil {
		t.Fatal("downgrade retained old authorization")
	}
	history := check("GET", fmt.Sprintf("/provider-models/history?account_id=%d", id), nil, 200)
	if history.Get("total").Int() != 2 || !history.Get("history.1.models.0.stream").Bool() {
		t.Fatal("prior catalog missing")
	}
	update := gin.H{"provider": current, "api_key": "fixture-secret-new", "confirmed": true}
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	for range 2 {
		wg.Go(func() { statuses <- providerHTTP(g, "PUT", "/provider-resources", update).Code })
	}
	wg.Wait()
	a, b := <-statuses, <-statuses
	if min(a, b) != 200 || max(a, b) != 409 {
		t.Fatalf("rotation %d/%d", a, b)
	}
	r.Enabled = false
	r.Version = 1
	for range 2 {
		wg.Go(func() { statuses <- providerHTTP(g, "PUT", "/provider-routes", r).Code })
	}
	wg.Wait()
	a, b = <-statuses, <-statuses
	if min(a, b) != 200 || max(a, b) != 409 {
		t.Fatalf("revocation %d/%d", a, b)
	}
	audit := check("GET", "/provider-audit", nil, 200)
	if audit.Get("total").Int() != 5 || audit.Get("events.0.action").String() != "revoke" {
		t.Fatal("audit missing or read-only preview wrote")
	}
}

func TestProviderDashboardPrices(t *testing.T) {
	db, g := providerDashboardFixture(t)
	check := func(method, path string, v any, code int) gjson.Result {
		return checkProviderResponse(t, g, method, path, v, code)
	}
	at := time.Now().UTC().Truncate(time.Second)
	p := database.ProviderPrice{Platform: "openai", Product: "api", Model: "model", Unit: "USD", Scale: 100, ValidFrom: at, ValidUntil: at.Add(time.Hour), Source: "official-test", Tiers: []database.ProviderPriceTier{{Name: "base", InputPerMillion: 100, CachedPerMillion: 40, OutputPerMillion: 200}}}
	put := func(status int) { check("PUT", "/provider-prices", gin.H{"price": p, "confirmed": true}, status) }
	put(200)
	if _, err := db.VerifiedProviderPrice(t.Context(), p, at, false); err == nil {
		t.Fatal("draft used for admission")
	}
	p.Version = 1
	p.Verified = true
	put(200)
	put(409) // stale
	p.Version = 2
	put(409) // overlapping effective intervals
	p.ValidFrom = p.ValidUntil
	p.ValidUntil = p.ValidUntil.Add(time.Hour)
	p.Tiers[0].InputPerMillion = 200
	preview := check("POST", "/provider-prices/preview", gin.H{"price": p, "input_tokens": 1_000_000, "output_tokens": 10, "cached_tokens": 500_000}, 200)
	if preview.Get("amount").Int() != 120 || preview.Get("previous_amount").Int() != 70 || preview.Get("delta").Int() != 50 {
		t.Fatal("wrong synthetic difference")
	}
	put(200)
	if old, err := db.VerifiedProviderPrice(t.Context(), p, at, false); err != nil || old.Version != 2 || old.Tiers[0].InputPerMillion != 100 {
		t.Fatal("history changed", err)
	}
	if current, err := db.VerifiedProviderPrice(t.Context(), p, p.ValidFrom, false); err != nil || current.Version != 3 {
		t.Fatal("wrong boundary", err)
	}
	list := check("GET", "/provider-prices?platform=openai&product=api&model=model&unit=USD", nil, 200)
	if list.Get("total").Int() != 3 || list.Get("prices.0.version").Int() != 3 {
		t.Fatal("price version history")
	}
	if n := check("GET", "/provider-audit", nil, 200).Get("total").Int(); n != 3 {
		t.Fatal("non-atomic audit", n)
	}
}
