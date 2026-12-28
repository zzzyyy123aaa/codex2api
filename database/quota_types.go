package database

import (
	"encoding/json"
	"slices"
	"time"
)

// QuotaRef carries only routing metadata. Identity and Workspace are opaque
// fingerprints. Neither credentials nor request content belong in this event.
type QuotaRef struct {
	// Only populated on feedback from a specific send. Do not carry this
	// through pooled handshakes, which can outlive several mapping versions.
	SentAt                                                                       time.Time `json:"-"`
	Source, RegistrationID, Platform, Product, BillingScope, Identity, Workspace string
	AccountID, CredentialGeneration                                              int64
}

type QuotaBinding struct {
	SourceKey, Source, RegistrationID, Identity, Workspace string
	Subject, Basis, Scope, AppScope                        string
	Windows                                                []string
	Version                                                int64
	ValidFrom, ValidUntil                                  time.Time
}

type QuotaClass struct {
	Plan, Model, Effort, Task string
	InputBucket               int
}

type QuotaDemand struct {
	LogicalID, Model, Effort, Task string
	InputBucket                    int
	ArrivedAt                      time.Time
}

type QuotaAttempt struct {
	ID, LogicalID, Plan, Model, Effort, Task, Transport string
	Subject, AppScope                                   string
	Ref                                                 QuotaRef
	InputBucket, Ordinal                                int
	BindingVersion, RouteVersion                        int64
	StartedAt                                           time.Time
	Protocol                                            string `json:",omitempty"`
	ResourceVersion                                     int64  `json:",omitempty"`
}

func (a QuotaAttempt) Class() QuotaClass {
	return QuotaClass{Plan: a.Plan, Model: a.Model, Effort: a.Effort, Task: a.Task, InputBucket: a.InputBucket}
}

// QuotaCount records evidence for one number independently of the other
// fields. Only a known, non-estimated value may serve as a billing input.
type QuotaCount struct {
	Value         int64
	State, Source string
	Estimated     bool
}

// QuotaUsage.Schema is the payload format, independent of the completion
// event version. A nil usage on an older completion has unknown provenance.
type QuotaUsage struct {
	Schema                                  int
	Protocol                                string
	ModelReported                           bool
	Input, Cached, Output, Reasoning, Total QuotaCount
}

func validQuotaProtocol(s string) bool {
	return s == "responses" || s == "chat" || s == "messages"
}

func (n QuotaCount) valid(sources ...string) bool {
	switch n.State {
	case "known":
		if n.Value < 0 {
			return false
		}
	case "missing", "invalid", "conflict":
		if n.Value != 0 || n.Estimated {
			return false
		}
		if n.State == "missing" && n.Source == "" {
			return true
		}
	default:
		return false
	}
	return n.Source == "mixed" || n.Source == "bill" || slices.Contains(sources, n.Source)
}

// Valid checks the storage contract, including the field-specific allowlist.
// Invalid observations and conflicts are legitimate diagnostic records.
func (u QuotaUsage) Valid() bool {
	return u.Schema == 1 && validQuotaProtocol(u.Protocol) &&
		u.Input.valid("input_tokens", "prompt_tokens") &&
		u.Cached.valid("input_tokens_details.cached_tokens", "prompt_tokens_details.cached_tokens", "cached_tokens", "prompt_cache_hit_tokens", "cache_read_input_tokens") &&
		u.Output.valid("output_tokens", "completion_tokens") &&
		u.Reasoning.valid("output_tokens_details.reasoning_tokens", "completion_tokens_details.reasoning_tokens", "reasoning_tokens") &&
		u.Total.valid("total_tokens")
}

type QuotaCompletion struct {
	ID, Outcome, Model, Result                                        string
	Version, InputTokens, CachedTokens, OutputTokens, ReasoningTokens int64
	FinishedAt                                                        time.Time
	// Optional independent corrected costs per window. Never a refund signal.
	CostsPP map[string]float64
	Usage   *QuotaUsage `json:",omitempty"`
}

func (c QuotaCompletion) validUsage() bool {
	u := c.Usage
	return u == nil || u.Valid() && (!u.ModelReported || c.Model != "") &&
		c.InputTokens == u.Input.Value && c.CachedTokens == u.Cached.Value &&
		c.OutputTokens == u.Output.Value && c.ReasoningTokens == u.Reasoning.Value
}

type QuotaPending struct {
	AttemptID, Subject, Window, Outcome string
	Generation, Version                 int64
	Class                               QuotaClass
	EstimatedPP, CompletedPP, PendingPP float64
	Covered                             bool
	// Derived at read time. Old completion labels remain available for
	// diagnostics but are not proof of the model that incurred a charge.
	ModelReported         bool
	StartedAt, FinishedAt time.Time
}

type QuotaProfile struct {
	Class                      QuotaClass
	MeanPP, HighPP, Confidence float64
	Samples                    int64
	UpdatedAt                  time.Time
}

// Each window owns an independent monotonic history and cost distribution.
// Generation is based on its confirmed boundary, never on a credential version.
type QuotaWindow struct {
	Subject, Window, Source, DedupKey               string
	Generation, Version, Sequence                   int64
	ObservedAt, ReceivedAt, ProbeStartedAt, ResetAt time.Time
	Period                                          time.Duration
	UsedPP, Confidence                              float64
	Coverage                                        string
	StableSince                                     time.Time
	Estimator                                       json.RawMessage
	Profiles                                        []QuotaProfile
	// Optimistic guards for pending rows read before computing this update.
	// They expire at commit, and are not part of the durable snapshot.
	CoverageVersions map[string]int64 `json:"-"`
}
