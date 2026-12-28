package admin

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/security/promptfilter"
)

func TestQuotaModeBlocksReviewAnalysisAndStaleRedirect(t *testing.T) {
	h := &Handler{store: &auth.Store{}}
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			h.store.SetSchedulerMode(auth.SchedulerModeQuotaPaced)
			h.store.SetSchedulerMode("fill_first")
			http.Redirect(w, r, "/second", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	cfg := promptfilter.ReviewConfig{Enabled: true, APIKey: "review-test", BaseURL: upstream.URL, Model: "review-model",
		Adapter: promptfilter.ReviewAdapterConfig{RequestMode: promptfilter.ReviewRequestModeChatCompletions}}
	for _, mode := range []string{auth.SchedulerModeQuotaPaced, "round_robin"} {
		h.store.SetSchedulerMode(mode)
		_, _, err := h.callPromptIntelligenceAI(t.Context(), promptIntelligenceAIAnalysisRequest{Provider: promptIntelligenceAIProviderReview}, cfg, "system", "example")
		if !errors.Is(err, errUnmeteredInference) || mode == auth.SchedulerModeQuotaPaced && calls.Load() != 0 || mode == "round_robin" && calls.Load() != 1 {
			t.Fatalf("mode=%s calls=%d err=%v", mode, calls.Load(), err)
		}
	}
}

func TestQuotaModeSettingsCommitFence(t *testing.T) {
	h, db, path := newImagesSettingsHandler(t)
	put := func(patch map[string]any, status int, persisted, runtime string, epoch uint64) {
		t.Helper()
		response := invokeResponseCacheSettingsAdmin(t, h, http.MethodPut, patch)
		if response.Code != status {
			t.Fatalf("PUT %v status=%d, want %d", patch, response.Code, status)
		}
		got, err := db.GetSystemSettings(t.Context())
		if err != nil || got == nil || got.SchedulerMode != persisted {
			t.Fatalf("unexpected persisted scheduler mode after %v, want %s: %v", patch, persisted, err)
		}
		if h.store.GetSchedulerMode() != runtime || h.store.QuotaModeEpoch() != epoch {
			t.Fatalf("after %v got mode=%s epoch=%d, want %s/%d", patch, h.store.GetSchedulerMode(), h.store.QuotaModeEpoch(), runtime, epoch)
		}
	}
	for _, mode := range []string{"fill_first", "remaining_quota", auth.SchedulerModeReset5hFirst, "round_robin"} {
		put(map[string]any{"scheduler_mode": mode}, http.StatusOK, mode, mode, 0)
	}
	const paced = auth.SchedulerModeQuotaPaced
	// Stage 5 requires a paired, ready policy on first activation. Keep the
	// original rollback assertions for a pre-existing stage 3 configuration.
	put(map[string]any{"scheduler_mode": paced}, http.StatusBadRequest, "round_robin", "round_robin", 0)
	legacy, err := db.GetSystemSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	legacy.SchedulerMode = paced
	if err := db.UpdateSystemSettings(t.Context(), legacy); err == nil {
		t.Fatal("unpaired activation accepted by settings writer")
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE system_settings SET scheduler_mode='quota_paced' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	put(map[string]any{"scheduler_mode": paced}, http.StatusOK, paced, paced, 1)
	put(map[string]any{"scheduler_mode": "unknown"}, http.StatusBadRequest, paced, paced, 1)
	put(map[string]any{"scheduler_mode": "round_robin", "codex_fingerprint_default_mode": "unknown"}, http.StatusBadRequest, paced, paced, 1)
	put(map[string]any{"site_name": "partial update"}, http.StatusOK, paced, paced, 1)
	// A stale replica saving a different field must not roll back the
	// scheduler mode that another writer already committed.
	h.store.SetSchedulerMode("fill_first")
	put(map[string]any{"site_name": "another change"}, http.StatusOK, paced, "fill_first", 2)
	put(map[string]any{"scheduler_mode": paced}, http.StatusOK, paced, paced, 3)
	if _, err := raw.Exec(`CREATE TRIGGER reject_quota_mode BEFORE INSERT ON system_settings BEGIN SELECT RAISE(ABORT, 'forced settings write failure'); END`); err != nil {
		t.Fatal(err)
	}
	put(map[string]any{"scheduler_mode": "round_robin"}, http.StatusInternalServerError, paced, paced, 3)
}
