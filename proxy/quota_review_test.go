package proxy

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

func quotaNativeRequest(ctx context.Context, a *auth.Account) *http.Request {
	r := quotaTestPost(ctx)
	c := a.CodexCredential()
	r.Header.Set("Authorization", "Bearer "+c.Bearer)
	r.Header.Set("Chatgpt-Account-Id", c.Stamp.Workspace)
	return r
}

func TestQuotaReviewWriteBoundary(t *testing.T) {
	for _, mode := range []string{"aba", "legacy", "different-token", "duplicate-workspace", "duplicate-model", "stale-feedback"} {
		t.Run(mode, func(t *testing.T) {
			f := newProviderFixture(t)
			p, _ := f.add(t, providerCases[0])
			b := quotaFixtureBudget(t, f, p, "")
			s := f.h.store
			if mode == "legacy" {
				s.SetSchedulerMode("round_robin")
			}
			body := []byte(`{"model":"mini"}`)
			c, _ := providerContext(t.Context(), f.key, string(body))
			f.h.recordArrival(c, "responses", "mini", "", len(body))
			ctx := c.Request.Context()
			a := s.FindByID(p.AccountID)
			a.Mu().RLock()
			w := CaptureQuotaWireLocked(ctx, a)
			a.Mu().RUnlock()
			r := quotaNativeRequest(ctx, a)
			switch mode {
			case "aba", "legacy":
				permit, err := w.prepare(ctx, "http", body)
				if err != nil {
					t.Fatal(err)
				}
				s.SetSchedulerMode("round_robin")
				s.SetSchedulerMode("quota_paced")
				q, err := permit.Consume()
				if q != nil {
					q.Interrupted()
				}
				permit.Abort()
				if !IsQuotaAdmissionError(err) {
					t.Error("accepted permit from previous scheduler mode", err)
				}
			case "stale-feedback":
				ref := auth.QuotaAccountRef(a)
				ref.CredentialGeneration++
				ApplyWhamUsageFromProbe(s, a, &WhamUsage{PlanType: "free", quotaProbe: QuotaProbe{ref: ref}}, BeginQuotaProbe(s, a, time.Now()))
				a.Mu().RLock()
				plan := a.PlanType
				a.Mu().RUnlock()
				if plan != "pro" {
					t.Error("stale probe changed plan", plan)
				}
				q := &QuotaSend{attempt: database.QuotaAttempt{Ref: ref, StartedAt: time.Now()}}
				resp := &http.Response{Request: r, Header: make(http.Header)}
				resp.Header.Set("x-codex-rate-limit-reached-type", "workspace")
				q.SetResponseRef(resp)
				syncCodexUsageState(s, a, resp, time.Now(), codexUsageSyncOptions{})
				if a.GetRateLimitReachedType() != "" {
					t.Error("stale response changed current credentials")
				}
			default:
				switch mode {
				case "different-token":
					r.Header.Set("Authorization", "Bearer different")
				case "duplicate-workspace":
					r.Header["chatgpt-account-id"] = []string{"other"}
				case "duplicate-model":
					body = []byte(`{"model":"mini","mod\u0065l":"heavy"}`)
				}
				hits := 0
				resp, err := w.doHTTP(&http.Client{Transport: mockProvider(func(*http.Request) (*http.Response, error) {
					hits++
					return providerResponse(200, "application/json", providerJSON), nil
				})}, r, a, "", body)
				if resp != nil {
					resp.Body.Close()
				}
				if hits != 0 || !IsQuotaAdmissionError(err) {
					t.Error("unsafe write", hits, err)
				}
			}
			state, e := f.h.db.QuotaBudget(t.Context(), b.Subject)
			if e != nil || state.Limits.Active != 0 {
				t.Fatal(e, state.Limits)
			}
			for _, dim := range state.Windows {
				if dim.Pending != 0 {
					t.Error(dim.Dimension, dim.Pending)
				}
			}
		})
	}
}

func TestQuotaReviewRetryDeadline(t *testing.T) {
	ctx := WithQuotaController(t.Context(), &quotaLedger{}, "deadline")
	h := &Handler{}
	flow := quotaDemandFrom(ctx).flow
	flow.deadline = time.Now().Add(-time.Second)
	if h.waitBeforeRetryWithBudget(ctx, 1, 2) {
		t.Fatal("expired retry")
	}
	flow.deadline = time.Now().Add(200 * time.Millisecond)
	r := &http.Response{Header: http.Header{"Retry-After": {"2"}}}
	if h.waitBeforeRetryWithBudget(ctx, 1, -1, r) {
		t.Fatal("retry would exceed remaining time")
	}
	flow.sealed.Store(true)
	if h.waitBeforeRetryWithBudget(ctx, 1, 2) {
		t.Fatal("sealed retry")
	}
	if !h.waitBeforeRetryWithBudget(t.Context(), 1, 2) {
		t.Fatal("legacy retry changed")
	}
}
