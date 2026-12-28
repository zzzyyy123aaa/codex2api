package admin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/codex2api/proxy"
	"github.com/gin-gonic/gin"
)

func TestQuotaPacedAdminManualProbes(t *testing.T) {
	h := &Handler{store: auth.NewStore(nil, nil, nil)}
	h.store.SetSchedulerMode(auth.SchedulerModeQuotaPaced)
	h.store.AddAccount(&auth.Account{DBID: 1, CodexAuthMode: auth.CodexAuthModeAgentIdentity, AgentRuntimeID: "test", AgentPrivateKey: "test"})
	h.executeUsageProbe = func(context.Context, *auth.Account, []byte, string, string, string, *proxy.DeviceProfileConfig, http.Header, ...bool) (*http.Response, error) {
		return nil, errors.New("unexpected generation")
	}
	for name, handler := range map[string]gin.HandlerFunc{
		"agent_usage":  h.RefreshAccountUsage,
		"connection":   h.TestConnection,
		"batch":        h.BatchTest,
		"recycle":      h.RecycleBinBatchTest,
		"models":       h.ProbeAccountModels,
		"fingerprint":  h.DetectCodexModel,
		"quality":      h.CreateQualityTestJob,
		"intelligence": h.CreateIntelligenceRuns,
		"grok":         h.ProbeGrokAccountCapabilities,
		"antigravity":  h.ProbeAntigravityAccountCapabilities,
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/accounts/1/test", nil)
			c.Params = gin.Params{{Key: "id", Value: "1"}}
			handler(c)
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "quota_paced") {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestQuotaPacedAdminBackgroundProbes(t *testing.T) {
	h := &Handler{store: auth.NewStore(nil, nil, nil)}
	h.store.SetSchedulerMode(auth.SchedulerModeQuotaPaced)
	ctx := t.Context()
	a := &auth.Account{DBID: 1, AccessToken: "test", Status: auth.StatusReady}
	h.store.AddAccount(a)
	if err := h.syncSingleAccountPlanOnReset(ctx, a); !errors.Is(err, errUnmeteredInference) {
		t.Fatalf("reset probe: %v", err)
	}
	h.activate5hWindow = func(context.Context, *auth.Account) error {
		t.Fatal("5h activation reached executor")
		return nil
	}
	if err := h.activate5hWindowRequest(ctx, a); !errors.Is(err, errUnmeteredInference) {
		t.Fatalf("5h activation: %v", err)
	}
	for _, run := range []func(context.Context, *auth.Account) (string, string){h.runSingleBatchTest, h.runRecycleBinSingleTest} {
		if status, reason := run(ctx, a); status == "success" || reason != errUnmeteredInference.Error() {
			t.Fatalf("batch test: %s %s", status, reason)
		}
	}
	if res := h.probeResponsesChannel(ctx, a, "gpt-5.4"); res.Status != database.ChannelMonitorStatusUnknown || res.Message != errUnmeteredInference.Error() {
		t.Fatalf("channel health: %+v", res)
	}
	if res := h.executeIntelligenceCheck(ctx, a, "gpt-5.4", "", "test"); !res.Interrupted || res.CredentialRejected || res.Error != errUnmeteredInference.Error() {
		t.Fatalf("intelligence result: %+v", res)
	}
	if a.HasActiveCooldown() || a.ActiveRequests.Load() != 0 || a.OccupiedRequests.Load() != 0 {
		t.Fatal("local rejection affected account health or occupancy")
	}
}

func TestQuotaPacedAdminUsageMetadataOnly(t *testing.T) {
	var wham atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/wham" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if wham.Add(1) > 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"plan_type":"plus","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":37,"limit_window_seconds":18000,"reset_after_seconds":1800}}}`)
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(proxy.SetWhamUsageURLForTest(upstream.URL + "/wham"))
	t.Cleanup(proxy.SetSubscriptionsURLForTest(upstream.URL + "/subscriptions"))
	store := auth.NewStore(nil, nil, nil)
	store.SetSchedulerMode(auth.SchedulerModeQuotaPaced)
	store.SetUsageProbeResponsesFallbackEnabled(true)
	store.SetLazyMode(false)
	account := &auth.Account{DBID: 1, AccessToken: "test", PlanType: "plus", Status: auth.StatusReady}
	store.AddAccount(account)
	calls := 0
	mock := errors.New("mock generation")
	h := &Handler{store: store,
		executeUsageProbe: func(context.Context, *auth.Account, []byte, string, string, string, *proxy.DeviceProfileConfig, http.Header, ...bool) (*http.Response, error) {
			calls++
			return nil, mock
		},
		executeClaudeUsageProbe: func(context.Context, *auth.Account, []byte) (*http.Response, error) {
			calls++
			return nil, mock
		},
	}
	if err := h.ProbeUsageSnapshot(t.Context(), account); err != nil {
		t.Fatal(err)
	}
	if pct, _, ok := account.GetUsageSnapshot5h(); !ok || pct != 37 {
		t.Fatalf("5h metadata: ok=%t pct=%v", ok, pct)
	}
	if err := h.ProbeUsageSnapshot(t.Context(), account); !errors.Is(err, errWhamUnauthorized) {
		t.Fatalf("expected WHAM-only rejection: %v", err)
	}
	claude := &auth.Account{DBID: 2, UpstreamType: auth.UpstreamClaude, AccessToken: "test", Status: auth.StatusReady}
	if err := h.ProbeUsageSnapshot(t.Context(), claude); !errors.Is(err, errUnmeteredInference) {
		t.Fatalf("Claude Messages fallback: %v", err)
	}
	if wham.Load() != 2 || calls != 0 || account.HasActiveCooldown() {
		t.Fatalf("wham=%d generation=%d cooldown=%t", wham.Load(), calls, account.HasActiveCooldown())
	}
	for i, mode := range []string{"round_robin", "remaining_quota", "fill_first", auth.SchedulerModeReset5hFirst} {
		store.SetSchedulerMode(mode)
		if err := h.ProbeUsageSnapshot(t.Context(), account); !errors.Is(err, mock) || calls != i+1 {
			t.Fatalf("%s fallback: err=%v calls=%d", mode, err, calls)
		}
	}
}
