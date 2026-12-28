package database

import (
	"errors"
	"slices"
	"strings"
	"time"
)

var (
	ErrBudgetDenied  = errors.New("quota admission denied")
	ErrPermitExpired = errors.New("quota permit expired")
)

// QuotaBudget contains only formal state. Shared maps dimensions to their
// billing/rate scope. Names absent from it are local to Subject.
type QuotaBudget struct {
	Subject       string
	PolicyVersion int64
	Limits        BudgetLimits
	Windows       []BudgetWindow
	Shared        map[string]string
}

func subscriptionWindow(d string) bool {
	return d == "5h" || d == "long" || d == "spark"
}

// ForModel selects only the confirmed subscription family of the effective
// upstream model. Never mutate the binding cached for other routes, infer a
// missing window, or drop an unrecognized dimension from validation.
// Non-subscription limits are applied separately by QuotaBudget.ForBinding.
func (binding QuotaBinding) ForModel(model string) QuotaBinding {
	if binding.Source != "legacy" && binding.Source != "personal" {
		return binding
	}
	spark := strings.EqualFold(strings.TrimSpace(model), "gpt-5.3-codex-spark")
	if !spark && !slices.Contains(binding.Windows, "spark") {
		return binding
	}
	windows := make([]string, 0, len(binding.Windows))
	for _, d := range binding.Windows {
		if !subscriptionWindow(d) || (d == "spark") == spark {
			windows = append(windows, d)
		}
	}
	binding.Windows = windows
	return binding
}

func (binding QuotaBinding) appliesToBudgetDimension(d string) bool {
	return !subscriptionWindow(d) || slices.Contains(binding.Windows, d)
}

// ForBinding selects the confirmed subscription windows for this credential.
// A subject can serve different entitlements. Its other dimensions (including
// shared rate, concurrency, and billing limits) always apply. Missing required
// windows close admission rather than silently dropping a constraint.
func (b QuotaBudget) ForBinding(binding QuotaBinding) QuotaBudget {
	if b.Subject == "" || b.Subject != binding.Subject || binding.Source != "provider" && len(binding.Windows) == 0 {
		return QuotaBudget{}
	}
	for _, d := range binding.Windows {
		if !subscriptionWindow(d) || !slices.ContainsFunc(b.Windows, func(w BudgetWindow) bool { return w.Dimension == d && !w.HardOnly }) {
			return QuotaBudget{}
		}
	}
	selected := make([]BudgetWindow, 0, len(b.Windows))
	for _, w := range b.Windows {
		if binding.appliesToBudgetDimension(w.Dimension) {
			selected = append(selected, w)
		}
	}
	b.Windows = selected
	return b
}

// QuotaGroupRoute is the server's decision for a split API Key. Never
// persist the header, session identifier or fingerprint that selected it.
type QuotaGroupRoute string

const (
	QuotaGroupOriginal   QuotaGroupRoute = "original"
	QuotaGroupNoAffinity QuotaGroupRoute = "no_affinity"
)

// QuotaReservation is a server-generated quote, never a client-supplied JSON
// object. Prices and charge ceilings are in the native unit of each dimension.
type QuotaReservation struct {
	GroupRoute                                                          QuotaGroupRoute `json:",omitempty"`
	WalletScale                                                         int64           `json:",omitempty"`
	CatalogVersion                                                      int64           `json:",omitempty"`
	ClusterVersion                                                      int64           `json:",omitempty"`
	Attempt                                                             QuotaAttempt
	PolicyVersion, KeyID, KeyVersion, PersonalVersion, SelectionVersion int64
	Alias, SourceKey, KeyModel, PersonalOwner, PersonalHost             string
	Target                                                              ProviderTarget
	Costs                                                               map[string]int64
	Pauses                                                              map[string]int64
	Generations                                                         map[string]string
	Limit                                                               int
	PriceVersion                                                        string
	PriceUntil                                                          time.Time
	MaxChargeMinor                                                      int64
}

type QuotaPermit struct {
	AttemptID, Lease string
	ExpiresAt        time.Time
}

const (
	quotaReserved = "reserved"
	quotaSending  = "sending"
	quotaUnknown  = "unknown"
	quotaAborted  = "aborted"
	quotaSettled  = "settled"
	quotaIsolated = "isolated"

	QuotaPermitLifetime = 5 * time.Second
	QuotaActiveLifetime = 90 * time.Second
)
