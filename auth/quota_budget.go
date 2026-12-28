package auth

import (
	"time"

	"github.com/codex2api/database"
)

// The write transaction and the read-only planner share a single arithmetic
// implementation. Neither can silently round a quote by a different rule.
type BudgetWindow = database.BudgetWindow
type BudgetLimits = database.BudgetLimits
type BudgetPreview = database.BudgetPreview

const BudgetPP = database.BudgetPP

func AdvanceWindow(w BudgetWindow, now time.Time) BudgetWindow {
	return database.AdvanceWindow(w, now)
}
