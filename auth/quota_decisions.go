package auth

import (
	"sync"
	"sync/atomic"
	"time"
)

// QuotaDecision is a local diagnostic, never a transferable capability. Only
// authorized internal consumers may read this ring. It contains no payload,
// headers, token, raw error, URL or free-form upstream identifier.
type QuotaDecision struct {
	SubjectPolicyVersion                int64
	Dimension                           string
	At                                  time.Time
	Action, Reason, Source, Stage       string
	WaitMS, PolicyVersion, RouteVersion int64
	LogicalID, AttemptID                string
	AccountID                           int64
}
type quotaDecisionLog struct {
	waits, workers atomic.Uint64
	sync.Mutex
	entries []QuotaDecision
	next    int
}

func (s *Store) RecordQuotaDecision(e QuotaDecision) {
	if s == nil {
		return
	}
	if e.Action == "cooldown" && e.Stage == "upstream" {
		s.InvalidateQuotaPlan("cooldown")
	}
	q := &s.quotaDecisions
	if e.PolicyVersion == 0 {
		e.PolicyVersion = s.QuotaPolicyVersion()
	}
	q.Lock()
	defer q.Unlock()
	e.At = time.Now()
	if len(q.entries) < 512 {
		q.entries = append(q.entries, e)
		return
	}
	q.entries[q.next] = e
	q.next = (q.next + 1) % len(q.entries)
}
func (s *Store) QuotaDecisions() []QuotaDecision {
	if s == nil {
		return nil
	}
	q := &s.quotaDecisions
	q.Lock()
	defer q.Unlock()
	out := make([]QuotaDecision, 0, len(q.entries))
	out = append(out, q.entries[q.next:]...)
	out = append(out, q.entries[:q.next]...)
	cut := time.Now().Add(-7 * 24 * time.Hour)
	for i := range out {
		if !out[i].At.Before(cut) {
			return out[i:]
		}
	}
	return nil
}

// Run on the existing instance heartbeat, also on quiet instances.
func (s *Store) pruneQuotaDecisions(now time.Time) {
	q := &s.quotaDecisions
	q.Lock()
	defer q.Unlock()
	for i := range q.entries {
		if q.entries[i].At.Before(now.Add(-7 * 24 * time.Hour)) {
			q.entries[i] = QuotaDecision{}
		}
	}
}
