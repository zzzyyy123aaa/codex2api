package auth

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/codex2api/database"
	"github.com/google/uuid"
)

func TestQuotaPolicyReplicaConvergence(t *testing.T) {
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	runQuotaConvergence(t, []*database.DB{db, db, db})
}

func TestQuotaPolicyPostgresConvergence(t *testing.T) {
	raw := os.Getenv("QUOTA_TEST_POSTGRES")
	if raw == "" {
		t.Skip("isolated PostgreSQL required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "postgres" && u.Scheme != "postgresql" {
		t.Fatal("isolated PostgreSQL URL required")
	}
	conn, err := sql.Open("pgx", raw)
	if err != nil {
		t.Fatal("test driver")
	}
	t.Cleanup(func() { _ = conn.Close() })
	schema := "quota_policy_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := conn.ExecContext(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal("test schema", err)
	}
	t.Cleanup(func() {
		if _, err := conn.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	var pools []*database.DB
	for range 3 {
		db, err := database.New("postgres", u.String(), schema)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if !db.DrainBackgroundTasks(30 * time.Second) {
			t.Fatal("migration timeout")
		}
		pools = append(pools, db)
	}
	runQuotaConvergence(t, pools)
}

func runQuotaConvergence(t *testing.T, pools []*database.DB) {
	ctx := t.Context()
	db := pools[0]
	var err error
	settings := &database.SystemSettings{SchedulerMode: "round_robin", MaxConcurrency: 2, SmartPacingEnabled: true, SmartPacingWindows: "5h", SmartPacingMinConcurrency: 2}
	if err := db.UpdateSystemSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	var replicas []*Store
	for _, pool := range pools {
		s := NewStore(pool, nil, settings)
		t.Cleanup(s.Stop)
		if err := s.Init(ctx); err != nil {
			t.Fatal(err)
		}
		stop, err := s.StartQuotaPolicySync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stop)
		replicas = append(replicas, s)
	}
	converge := func(rev int64, mode string, deadline time.Duration) time.Duration {
		t.Helper()
		start := time.Now()
		for time.Since(start) < deadline {
			ready := true
			for _, s := range replicas {
				if s.QuotaPolicyVersion() != rev || s.GetSchedulerMode() != mode {
					ready = false
					break
				}
			}
			if ready {
				return time.Since(start)
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("did not converge to %d", rev)
		return 0
	}
	p := database.DefaultQuotaPolicy()
	var timings []time.Duration
	for i := 0; i < 100; i++ {
		p.Mode = "observe"
		p.RefreshPreflight = i%2 == 0
		p.RefreshReplay = i%3 == 0
		mode := []string{"round_robin", "fill_first", "remaining_quota", "reset_5h_first"}[i%4]
		start := time.Now()
		p, err = db.SaveQuotaPolicy(ctx, mode, p, 3)
		if err != nil {
			t.Fatal(err)
		}
		converge(p.Version, mode, 10*time.Second)
		timings = append(timings, time.Since(start))
		for _, s := range replicas {
			if s.CodexHTTPReplayEnabled() != p.RefreshReplay || s.CodexPreflightEnabled() != p.RefreshPreflight || !s.GetSmartPacingEnabled() || s.GetSmartPacingWindows() != "5h" || s.GetSmartPacingMinConcurrency() != 2 || s.QuotaPaced() {
				t.Fatal("incorrect runtime state")
			}
		}
	}
	slices.Sort(timings)
	t.Logf("100 rounds, 3 stores, P95=%v max=%v", timings[94], timings[99])
	if timings[94] > 5*time.Second {
		t.Fatal("slow propagation")
	}
	// No consumer on this replica. Only the independent reconciliation loop
	// can discover the next version.
	settings, err = db.GetSystemSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(db, nil, settings)
	t.Cleanup(s.Stop)
	if s.QuotaPolicyVersion() != p.Version || s.GetSchedulerMode() != settings.SchedulerMode {
		t.Fatal("restart lost revision")
	}
	stop, err := s.StartQuotaPolicySync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	replicas = []*Store{s}
	p.Mode = "off"
	p, err = db.SaveQuotaPolicy(ctx, "round_robin", p, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("missed-event repair=%v", converge(p.Version, "round_robin", 60*time.Second))
	if s.QuotaObserver() != nil {
		t.Fatal("observer still active")
	}
}

func TestQuotaPolicyObserveOnly(t *testing.T) {
	ctx := t.Context()
	db, err := database.New("sqlite", filepath.Join(t.TempDir(), "policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p := database.DefaultQuotaPolicy()
	p.Mode = "observe"
	p.PlannerEnabled = true
	p.HorizonHours = 36
	p.RecalcMinutes = 3
	p.StressScenarios = []string{"traffic"}
	p, err = db.SaveQuotaPolicy(ctx, "fill_first", p, 1)
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(db, nil, nil)
	defer s.Stop()
	if err := s.ReloadQuotaPolicy(ctx); err != nil {
		t.Fatal(err)
	}
	got := s.QuotaPolicy()
	got.StressScenarios[0] = "other"
	if s.QuotaPolicy().StressScenarios[0] != "traffic" || s.QuotaPaced() || s.QuotaObserver() == nil || !s.QuotaPlanningEnabled() {
		t.Fatal("observe configuration did not apply")
	}
	pl := s.quotaPlanning.Load()
	if pl.horizon() != 36 || pl.period() != 3*time.Minute {
		t.Fatal("wrong planner interval")
	}
	if s.QuotaModeEpoch() != 0 || s.readPlanOrder(ctx, nil, nil) != nil {
		t.Fatal("advisory policy changed legacy admission or dispatch")
	}
	s.SetSchedulerMode("quota_paced")
	if s.QuotaPaced() {
		t.Fatal("manual activation bypassed policy")
	}
}
