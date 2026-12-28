package proxy

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

func TestQuotaShadowUsageIngress(t *testing.T) {
	s := auth.NewStore(nil, nil, &database.SystemSettings{MaxConcurrency: 2})
	defer s.Stop()
	var samples []auth.QuotaSample
	o := auth.NewQuotaObserver(nil, auth.QuotaOptions{OnSample: func(x auth.QuotaSample) { samples = append(samples, x) }})
	s.SetQuotaObserver(o)
	acc := newUsageFrameTestAccount()
	acc.AccountID = "workspace"
	ref := auth.QuotaAccountRef(acc)
	before := time.Now().Add(-time.Minute)
	resp := &http.Response{Header: make(http.Header)}
	resp.Header.Set("x-codex-primary-used-percent", "11")
	resp.Header.Set("x-codex-primary-window-minutes", "300")
	resp.Header.Set("x-codex-primary-reset-after-seconds", "600")
	resp.Header.Set("x-codex-secondary-used-percent", "7")
	resp.Header.Set("x-codex-secondary-window-minutes", "43200")
	resp.Header.Set("x-codex-secondary-reset-after-seconds", "5000")
	syncCodexUsageState(s, acc, resp, before, codexUsageSyncOptions{})
	partial := gjson.Parse(`{"rate_limits":{"primary":{"used_percent":12,"window_minutes":300,"reset_after_seconds":599}}}`)
	ApplyCodexUsageEventFrameForRef(s, acc, "codex.rate_limits", partial, before.Add(time.Second), ref)
	ApplyCodexUsageEventFrame(s, acc, "codex.rate_limits", partial, before) // stale, not published
	resp.Header.Del("x-codex-primary-reset-after-seconds")
	resp.Header.Del("x-codex-secondary-used-percent")
	syncCodexUsageState(s, acc, resp, before.Add(2*time.Second), codexUsageSyncOptions{})
	var usage WhamUsage
	if err := json.Unmarshal([]byte(`{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"reset_after_seconds":560},"secondary_window":{"limit_window_seconds":2592000,"used_percent":9,"reset_after_seconds":4960}}}`), &usage); err != nil {
		t.Fatal(err)
	}
	probe := BeginQuotaProbe(s, acc, before.Add(40*time.Second))
	ApplyWhamUsageFromProbe(s, acc, &usage, probe)
	o.Close()
	if len(samples) != 6 || samples[0].Source != "http" || samples[1].Period != 30*24*time.Hour ||
		samples[2].Source != "codex.rate_limits" || samples[2].UsedPP != 12 || samples[2].Ref != ref ||
		!samples[3].ResetAt.IsZero() || samples[4].HasUsage || samples[5].Source != "wham" || !samples[5].ProbeStartedAt.Equal(probe.started) {
		t.Fatalf("wrong window provenance or invented fields (%d)", len(samples))
	}
	if st := o.Stats(); st.MissingSamples != 2 || st.MissingRate() != 2.0/6 {
		t.Fatal(st)
	}
}

func TestQuotaShadowUsageGate(t *testing.T) {
	db, err := database.New("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, mode := range []string{"", "enforce", "observe"} {
		t.Setenv("CODEX_QUOTA_OBSERVATION", mode)
		s := auth.NewStore(db, nil, &database.SystemSettings{MaxConcurrency: 2})
		if (s.QuotaObserver() != nil) != (mode == "observe") {
			t.Fatal("unexpected activation")
		}
		s.Stop()
		if s.QuotaObserver() != nil {
			t.Fatal("observer retained after shutdown")
		}
	}
}
