package admin

import (
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/cache"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestProviderAdmin(t *testing.T) {
	t.Setenv("CODEX_PROVIDER_ROUTING", "observe")
	db, err := database.New("sqlite", filepath.ToSlash(filepath.Join(t.TempDir(), "admin.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tc := cache.NewMemory(8)
	defer tc.Close()
	s := auth.NewStore(db, tc, nil)
	defer s.Stop()
	h := &Handler{store: s, db: db}
	var id int64
	invoke := func(fn gin.HandlerFunc, body string, status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/admin/test", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(id)}}
		fn(c)
		if w.Code != status || strings.Contains(w.Body.String(), "fixture-secret") {
			t.Fatalf("status=%d expected=%d or leaked credential", w.Code, status)
		}
		return w.Body.String()
	}
	payload := `{"api_key":"fixture-secret","provider":{"platform":"ark","product":"payg","region":"cn-beijing","protocol":"responses","billing_scope":"project","enabled":true,"models":[{"model":"ep-test","stream":true}]}}`
	invoke(h.AddOpenAIResponsesAccount, strings.Replace(payload, "cn-beijing", "127.0.0.1", 1), 400)
	invoke(h.AddOpenAIResponsesAccount, strings.Replace(payload, "project", "fixture-secret", 1), 400)
	invoke(h.AddOpenAIResponsesAccount, strings.Replace(payload, `"provider"`, `"base_url":"https://example.invalid","provider"`, 1), 400)
	added := invoke(h.AddOpenAIResponsesAccount, payload, 200)
	id = gjson.Get(added, "id").Int()
	if id <= 0 || s.FindByID(id) != nil {
		t.Fatal("wrong pool")
	}
	row, err := db.GetAccountByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := accountRowToExportEntry(row, exportProxyResolver{}); ok {
		t.Fatal("exported")
	}
	key, err := db.InsertAPIKey(t.Context(), "test", "fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	route := fmt.Sprintf(`{"alias":"provider/ark/payg/ep-test","key_id":%d,"mode":"manual","enabled":true,"targets":[{"account_id":%d,"version":1,"product":"payg","model":"ep-test","region":"cn-beijing","paid_limit_minor":15,"currency":"CNY"}]}`, key, id)
	invoke(h.putProviderRoute, route, 200)
	invoke(h.putProviderRoute, route, 409)
	invoke(h.putProviderRoute, strings.Replace(route, "ark/payg", "openai", 1), 400)
	get := fmt.Sprintf(`{"provider_catalog":true,"account_id":%d}`, id)
	if !strings.Contains(invoke(h.FetchOpenAIResponsesModels, get, 200), "ep-test") {
		t.Fatal("catalog")
	}
	invoke(h.FetchOpenAIResponsesModels, strings.Replace(get, `"account_id"`, `"base_url":"http://169.254.169.254","account_id"`, 1), 400)
	update := strings.Replace(strings.Replace(payload, "fixture-secret", "fixture-secret-2", 1), `"platform"`, `"version":1,"platform"`, 1)
	invoke(h.UpdateOpenAIResponsesAccount, strings.Replace(strings.Replace(update, `"api_key":"fixture-secret-2",`, "", 1), "ep-test", "fixture-secret", 1), 400)
	invoke(h.UpdateOpenAIResponsesAccount, update, 200)
	invoke(h.UpdateOpenAIResponsesAccount, update, 409)
	if gjson.Get(invoke(h.getProviderResource, "", 200), "version").Int() != 2 {
		t.Fatal("rotation")
	}
	invoke(h.putProviderRoute, route, 409)
	t.Setenv("CODEX_PROVIDER_ROUTING", "")
	off := auth.NewStore(db, tc, nil)
	defer off.Stop()
	h.store = off
	invoke(h.AddOpenAIResponsesAccount, payload, 404)
}
