package auth

import (
	"github.com/codex2api/database"
	"testing"
	"time"
)

func TestQuotaDashboardPrivateResets(t *testing.T) {
	now := time.Now().UTC()
	route := PlanRoute{PersonalScope: "private", Budget: database.QuotaBudget{Windows: []database.BudgetWindow{{Dimension: QuotaShort, Reset: now.Add(time.Hour)}}}}
	in := ReplayInput{At: now, Hours: 5, Routes: map[DemandKey][]PlanRoute{{}: {route}}}
	if len(planResetTimes(in)) != 0 {
		t.Fatal("personal reset exposed")
	}
	route.PersonalScope = ""
	in.Routes[DemandKey{}] = []PlanRoute{route, route}
	if got := planResetTimes(in); len(got) != 1 || !got[0].At.Equal(now.Add(time.Hour)) {
		t.Fatal(got)
	}
}

func TestQuotaDashboardRetention(t *testing.T) {
	s := new(Store)
	for i := range 513 {
		s.RecordQuotaDecision(QuotaDecision{AccountID: int64(i + 1)})
	}
	if items := s.QuotaDecisions(); len(items) != 512 || items[0].AccountID != 2 || items[511].AccountID != 513 {
		t.Fatal("ring order")
	}
	s.pruneQuotaDecisions(time.Now().Add(169 * time.Hour))
	if len(s.QuotaDecisions()) != 0 {
		t.Fatal("expired decision")
	}
	s.RecordQuotaDecision(QuotaDecision{AccountID: 900})
	if items := s.QuotaDecisions(); len(items) != 1 || items[0].AccountID != 900 {
		t.Fatal("expired ring was not reusable")
	}
}
