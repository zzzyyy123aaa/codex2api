package proxy

import (
	"math/rand"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

type quotaShadowRun struct {
	selected          [10000]int64
	byAccount         [3]int
	attempts, refused int
	counted           int64
}

// Synthetic choices exercise the real preferred-account scheduler and the
// existing SQLite weekly API key ledger. No external requests or OAuth.
func runShadowSelection(t *testing.T, enabled bool) quotaShadowRun {
	t.Helper()
	db, err := database.New("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	const model = "gpt-5.5"
	id, err := db.InsertAPIKeyWithOptions(ctx, database.APIKeyInput{Key: modelQuotaTestKey, Name: "shadow", Limits: database.APIKeyLimits{ModelRequestLimits: []database.APIKeyModelRequestLimit{{Model: model, MaxRequests: 10000}}}})
	if err != nil {
		t.Fatal(err)
	}
	key, err := db.GetAPIKeyByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	s := auth.NewStore(db, nil, &database.SystemSettings{MaxConcurrency: 2})
	defer s.Stop()
	for id := int64(1); id <= 3; id++ {
		s.AddAccount(&auth.Account{DBID: id, PlanType: "plus", AccessToken: "mock", Models: []string{model}})
	}
	h := &Handler{db: db, store: s}
	var events quotaCapture
	var observer *auth.QuotaObserver
	if enabled {
		observer = events.observer(t, nil)
		s.SetQuotaObserver(observer)
	}
	rng := rand.New(rand.NewSource(20261225))
	var out quotaShadowRun
	for i := 1; i <= len(out.selected); i++ {
		c := &gin.Context{Request: (&http.Request{}).WithContext(ctx)}
		c.Set(contextAPIKeyRow, key)
		h.attachAPIKeyModelRequestQuota(c, true)
		task := [...]string{"responses", "chat", "compact"}[i%3]
		h.recordArrival(c, task, model, "medium", 512)
		reqCtx := c.Request.Context()
		preferred := int64(1 + rng.Intn(3))
		if i%10 == 0 {
			preferred = 4
		}
		a := s.TakePreferredAccountWithFilter(preferred, key.ID, nil, nil)
		if a == nil {
			out.refused++
			continue
		}
		out.selected[i-1] = a.ID()
		out.byAccount[a.ID()-1]++
		for attempt := 0; ; attempt++ {
			if err := ConsumeAPIKeyModelRequestQuota(reqCtx, model); err != nil {
				t.Fatalf("admission %d: %v", i, err)
			}
			a.Mu().RLock()
			wire := CaptureQuotaWireLocked(reqCtx, a)
			a.Mu().RUnlock()
			send := wire.RecordAttempt("http", nil)
			out.attempts++
			if attempt == 0 && i%10 == 1 {
				send.Interrupted()
				continue
			}
			send.observeJSON([]byte(`{"status":"completed","usage":{"input_tokens":10,"output_tokens":2}}`))
			break
		}
		s.Release(a)
	}
	observer.Close()
	usage, err := db.GetAPIKeyModelRequestUsage(ctx, key.ID, key.Limits.ModelRequestLimits, time.Now())
	if err != nil || len(usage) != 1 {
		t.Fatalf("weekly usage: %v %v", usage, err)
	}
	out.counted = usage[0].Used
	for id := int64(1); id <= 3; id++ {
		a := s.FindByID(id)
		if a.ActiveRequests.Load() != 0 || a.OccupiedRequests.Load() != 0 {
			t.Fatal("account slot leaked")
		}
	}
	if enabled {
		if len(events.arrivals) != 10000 || len(events.starts) != 10000 || len(events.ends) != 10000 || observer.Stats().Dropped != 0 || observer.Stats().Failed != 0 {
			t.Fatalf("shadow events: %d/%d/%d stats=%+v", len(events.arrivals), len(events.starts), len(events.ends), observer.Stats())
		}
		demands := make(map[string]int)
		attempts := make(map[string]bool)
		for i, d := range events.arrivals {
			if _, exists := demands[d.LogicalID]; exists || d.LogicalID == "" || d.Task != [...]string{"responses", "chat", "compact"}[(i+1)%3] {
				t.Fatal("duplicate arrival or task lost")
			}
			demands[d.LogicalID] = 0
		}
		for i, a := range events.starts {
			n, ok := demands[a.LogicalID]
			if !ok || n+1 != a.Ordinal || attempts[a.ID] || a.ID == "" || events.ends[i].ID != a.ID {
				t.Fatalf("unmatched attempt %d", i)
			}
			attempts[a.ID] = true
			demands[a.LogicalID]++
		}
		for i, d := range events.arrivals {
			expected := 1
			if (i+1)%10 == 1 {
				expected = 2
			} else if (i+1)%10 == 0 {
				expected = 0
			}
			if demands[d.LogicalID] != expected {
				t.Fatalf("attempt count mismatch for request %d", i+1)
			}
		}
	}
	t.Logf("observer=%t arrivals=10000 preferred=%v charged=%d refused=%d sends=%d retries=%d dropped=%d", enabled, out.byAccount, out.counted, out.refused, out.attempts, out.attempts-int(out.counted), observer.Stats().Dropped)
	return out
}

func TestQuotaShadowSelection10000(t *testing.T) {
	if testing.Short() {
		t.Skip("10,000-request SQLite comparison")
	}
	// Start both groups on the same virtual clock, including the legacy
	// weekly Key ledger. The machine's local reset boundary must not matter.
	var off, on quotaShadowRun
	synctest.Test(t, func(t *testing.T) { off = runShadowSelection(t, false) })
	synctest.Test(t, func(t *testing.T) { on = runShadowSelection(t, true) })
	if off != on || on.counted != 9000 || on.refused != 1000 || on.attempts != 10000 {
		t.Fatal("shadow mode altered selection, charge count, retries or refusals")
	}
}
