package auth

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/codex2api/database"
	"github.com/google/uuid"
)

// The mode, application revision and admission epoch are published together.
// Readers never see a new scheduler with the old policy.
func (s *Store) activeQuotaPolicy() *database.QuotaPolicy {
	if s != nil {
		if v := s.schedulerMode.Load(); v != nil {
			return v.policy
		}
	}
	return nil
}
func (s *Store) QuotaPolicy() database.QuotaPolicy {
	_, p := s.QuotaPolicySnapshot()
	return p
}

// QuotaPolicySnapshot reads the mode and managed policy from the same
// publication. The caller owns the returned slices.
func (s *Store) QuotaPolicySnapshot() (string, database.QuotaPolicy) {
	mode := "round_robin"
	if s != nil {
		if v := s.schedulerMode.Load(); v != nil {
			if v.mode != "" {
				mode = v.mode
			}
			if v.policy != nil {
				return mode, v.policy.Clone()
			}
		}
	}
	p := database.DefaultQuotaPolicy()
	if s != nil {
		p.RefreshPreflight = s.codexHTTP.preflight
		p.RefreshReplay = s.codexHTTP.replay
	}
	return mode, p
}
func (s *Store) QuotaPolicyVersion() int64 {
	if p := s.activeQuotaPolicy(); p != nil {
		return p.Version
	}
	return 0
}

// A missed settings event must not let a legacy sender on a live replica skip
// a newly enabled ledger. Check before acquiring a socket write lock.
func (s *Store) LegacyQuotaAllowed(ctx context.Context) bool {
	if s == nil || !s.quotaSyncStarted.Load() {
		return true
	}
	check, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return !s.QuotaPaced() && s.db.LegacyQuotaAllowedAt(check, s.QuotaPolicyVersion())
}

func (s *Store) publishPolicy(mode string, p database.QuotaPolicy) {
	s.schedulerModeMu.Lock()
	old := s.schedulerMode.Load()
	epoch := s.QuotaModeEpoch()
	if old != nil && old.policy != nil && old.policy.Version >= p.Version {
		s.schedulerModeMu.Unlock()
		return
	}
	if (epoch%2 == 1) != (mode == SchedulerModeQuotaPaced) {
		epoch++
	} else if mode == SchedulerModeQuotaPaced {
		// A new enforcement policy invalidates outstanding grants even
		// when the mode stays the same. Advisory changes never abort a
		// legacy request or interfere with session affinity.
		epoch += 2
	}
	snapshot := p.Clone()
	s.schedulerMode.Store(&schedulerModeSnapshot{mode: mode, epoch: epoch, policy: &snapshot})
	if fs := s.getFastScheduler(); fs != nil {
		fs.SetSchedulerMode(mode)
	}
	s.invalidateRoutingSchedulers()
	s.schedulerModeMu.Unlock()
	if hub := s.availability.Load(); hub != nil {
		hub.notify()
	}
}

// Caller serializes reloads. The scheduler's locks are never held during
// observer shutdown, planning or heartbeat I/O.
func (s *Store) applyPolicy(settings *database.SystemSettings) {
	if s.quotaPlanningStopped.Load() {
		return
	}
	p := settings.QuotaPolicy
	if p == nil || p.Version == 0 {
		if s.activeQuotaPolicy() == nil && s.GetSchedulerMode() != settings.SchedulerMode {
			s.SetSchedulerMode(settings.SchedulerMode)
		}
		return
	}
	if p.Version < s.QuotaPolicyVersion() {
		return
	}
	if p.Version > s.QuotaPolicyVersion() {
		s.publishPolicy(settings.SchedulerMode, *p)
	}
	if old := s.quotaPlanning.Load(); old != nil && (!p.PlannerEnabled || old.opts.PolicyVersion != p.Version || !old.opts.Managed) {
		old.stop()
	}
	if p.Mode == "off" {
		if s.QuotaObserver() != nil {
			s.SetQuotaObserver(nil)
		}
		return
	}
	if s.QuotaObserver() == nil && s.db != nil {
		s.SetQuotaObserver(NewQuotaObserver(s.db, QuotaOptions{}))
	}
	if p.PlannerEnabled && s.quotaPlanning.Load() == nil && s.backgroundCtx != nil {
		s.StartQuotaPlanning(s.backgroundCtx, QuotaPlannerOptions{PolicyVersion: p.Version, Managed: true, Observe: p.Mode == "observe",
			HorizonHours: p.HorizonHours, RecalcMinutes: p.RecalcMinutes, StressScenarios: p.StressScenarios})
	}
}

func (s *Store) refreshPolicyFields(settings *database.SystemSettings) {
	if settings.MaxConcurrency > 0 && s.GetMaxConcurrency() != settings.MaxConcurrency {
		s.SetMaxConcurrency(settings.MaxConcurrency)
	}
	if s.GetSmartPacingEnabled() != settings.SmartPacingEnabled {
		s.SetSmartPacingEnabled(settings.SmartPacingEnabled)
	}
	if s.GetSmartPacingMinConcurrency() != settings.SmartPacingMinConcurrency {
		s.SetSmartPacingMinConcurrency(settings.SmartPacingMinConcurrency)
	}
	if s.GetSmartPacingWindows() != settings.SmartPacingWindows {
		s.SetSmartPacingWindows(settings.SmartPacingWindows)
	}
	if s.IgnoreUsageLimitStatus() != settings.IgnoreUsageLimitStatus {
		s.SetIgnoreUsageLimitStatus(settings.IgnoreUsageLimitStatus)
	}
	if s.GetGlobalAutoPause5hThreshold() != settings.AutoPause5hThreshold || s.GetGlobalAutoPause7dThreshold() != settings.AutoPause7dThreshold {
		s.SetGlobalAutoPauseThresholds(settings.AutoPause5hThreshold, settings.AutoPause7dThreshold)
	}
	if s.GetAutoPause5hGuardBandPercent() != settings.AutoPause5hGuardBandPercent {
		s.SetAutoPause5hGuardBandPercent(settings.AutoPause5hGuardBandPercent)
	}
	if s.GetAutoPause5hGuardConcurrency() != settings.AutoPause5hGuardConcurrency {
		s.SetAutoPause5hGuardConcurrency(settings.AutoPause5hGuardConcurrency)
	}
}

func (s *Store) ReloadQuotaPolicy(ctx context.Context) error {
	if s == nil || s.db == nil {
		return database.ErrQuotaInvalid
	}
	return s.reloadSchedulerSettings(ctx)
}

// StartQuotaPolicySync is called before the listener opens. The outbox is
// the fast path. A 15 second independent read also covers missed events and
// a stopped or backlogged outbox. Heartbeats are acknowledgements, not votes.
func (s *Store) StartQuotaPolicySync(ctx context.Context) (func(), error) {
	if s == nil || s.db == nil || ctx == nil || s.quotaPlanningStopped.Load() || !s.quotaSyncStarted.CompareAndSwap(false, true) {
		return nil, errors.New("quota synchronization unavailable")
	}
	s.quotaPolicyMu.Lock()
	s.quotaInstanceID = uuid.NewString()
	s.quotaPolicyMu.Unlock()
	run := func() error {
		read, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		return s.ReloadQuotaPolicy(read)
	}
	if err := run(); err != nil {
		s.quotaSyncStarted.Store(false)
		return nil, err
	}
	if s.QuotaPolicyVersion() == 0 && strings.TrimSpace(os.Getenv("CODEX_QUOTA_PLANNER")) == "1" {
		s.quotaPolicyMu.Lock()
		if s.QuotaPolicyVersion() == 0 {
			s.StartQuotaPlanning(s.backgroundCtx, QuotaPlannerOptions{})
		}
		s.quotaPolicyMu.Unlock()
	}
	wait, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-wait.Done():
				return
			case <-s.stopCh:
				return
			case <-tick.C:
				s.pruneQuotaDecisions(time.Now())
				if err := run(); err != nil {
					s.RecordQuotaDecision(QuotaDecision{Stage: "recovery", Action: "rejected", Reason: "ledger_unavailable"})
				}
			}
		}
	}()
	return func() { cancel(); <-done }, nil
}
