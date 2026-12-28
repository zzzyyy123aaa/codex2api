package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

func TestQuotaWhamUsesDispatchWorkspace(t *testing.T) {
	for _, mode := range []string{"early-probe", "manual-refresh"} {
		t.Run(mode, func(t *testing.T) {
			store := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 1})
			defer store.Stop()
			var got []auth.QuotaSample
			observer := auth.NewQuotaObserver(nil, auth.QuotaOptions{OnSample: func(s auth.QuotaSample) {
				got = append(got, s)
			}})
			store.SetQuotaObserver(observer)
			account := &auth.Account{DBID: 17, AccessToken: "mock", AccountID: "native", CredentialGeneration: 1}
			// A caller may have started resolving a proxy before the credential changed.
			early := BeginQuotaProbe(store, account, time.Now().Add(-time.Minute))
			rotate := func(workspace string) {
				account.Mu().Lock()
				defer account.Mu().Unlock()
				account.CustomHeaders = map[string]string{"chatgpt-account-id": workspace}
				account.CredentialGeneration++
			}
			rotate("wire-workspace")
			want := auth.QuotaAccountRef(account)
			before := time.Now()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Chatgpt-Account-Id") != "wire-workspace" {
					t.Error("WHAM did not use the selected workspace")
				}
				rotate("next-workspace")
				_, _ = io.WriteString(w, `{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":23,"reset_after_seconds":600}}}`)
			}))
			defer server.Close()
			usage, _, err := queryWhamUsageWithURL(t.Context(), account, "", server.URL)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(usage)
			if err != nil || strings.Contains(string(raw), want.Workspace) || strings.Contains(string(raw), "wire-workspace") {
				t.Fatal("local dispatch identity leaked into WHAM JSON")
			}
			if mode == "early-probe" {
				ApplyWhamUsageFromProbe(store, account, usage, early)
			} else {
				ApplyWhamUsage(store, account, usage)
			}
			observer.Close()
			if len(got) != 1 || got[0].Ref != want || got[0].ProbeStartedAt.Before(before) ||
				got[0].Source != "wham" || got[0].UsedPP != 23 {
				t.Fatal("WHAM sample was not bound to the credentials and time of the actual send")
			}
		})
	}
}
