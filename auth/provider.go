package auth

import (
	"errors"
	"regexp"
	"strings"

	"github.com/codex2api/database"
)

type ProviderProfile = database.ProviderResource

// Paths are complete. Never append the generic relay /v1 prefix, accept
// caller-supplied hosts, or use model discovery to infer protocol support.
type providerSpec struct {
	product, region, protocol, endpoint, prefix, currency string
}

var providerSpecs = map[string]providerSpec{
	"codex":    {"subscription", "global", "codex", "https://chatgpt.com/backend-api/codex/responses", "codex/", ""},
	"openai":   {"api", "global", "responses", "https://api.openai.com/v1/responses", "openai/", "USD"},
	"deepseek": {"api", "cn", "responses", "https://api.deepseek.com/responses", "deepseek/", "CNY"},
	"bailian":  {"payg", "cn-beijing", "responses", "https://dashscope.aliyuncs.com/compatible-mode/v1/responses", "bailian/payg/", "CNY"},
	"ark":      {"payg", "cn-beijing", "responses", "https://ark.cn-beijing.volces.com/api/v3/responses", "ark/payg/", "CNY"},
	"kilo":     {"pass", "global", "chat", "https://ai-gateway.kilo.ai/api/v1/chat/completions", "kilo/", "USD"},
}
var providerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:+-]{0,95}(/[a-zA-Z0-9][a-zA-Z0-9._:+-]{0,95}){0,3}$`)
var ErrProviderPolicy = errors.New("invalid provider policy")

func providerLabel(v string) bool {
	return providerName.MatchString(v) && !strings.Contains(strings.ToLower(v), "sk-") && !strings.Contains(strings.ToLower(v), "bearer")
}

func ResolveProviderEndpoint(r ProviderProfile, operation string) (string, error) {
	s, ok := providerSpecs[r.Platform]
	if !ok || s.product != r.Product || s.protocol != r.Protocol || s.region != r.Region || operation != s.protocol {
		return "", ErrProviderPolicy
	}
	return s.endpoint, nil
}
func ValidateResource(r ProviderProfile) error {
	if _, err := ResolveProviderEndpoint(r, r.Protocol); err != nil {
		return err
	}
	if r.Version < 0 || r.AccountID < 0 || !providerLabel(r.BillingScope) || len(r.Models) == 0 || len(r.Models) > 128 || (r.Platform != "kilo" && r.EntitlementVerified) {
		return ErrProviderPolicy
	}
	if r.Platform == "codex" && r.AccountID == 0 {
		return ErrProviderPolicy
	}
	if r.Platform == "kilo" && !strings.HasPrefix(r.BillingScope, "personal/") && !strings.HasPrefix(r.BillingScope, "organization/") {
		return ErrProviderPolicy
	}
	seen := map[string]bool{}
	for _, m := range r.Models {
		if !providerLabel(m.Model) || seen[m.Model] || (m.Parallel && !m.Tools) || (r.Protocol == "chat" && (!m.Stream || m.Vision || m.Reasoning || m.Parallel)) {
			return ErrProviderPolicy
		}
		seen[m.Model] = true
	}
	return nil
}

// A separate namespace avoids shadowing existing OpenAI-style model IDs.
const ProviderPrefix = "provider/"

func IsProviderAlias(s string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(s)), ProviderPrefix)
}

// ValidProviderAlias enforces the same exact static name at creation and
// preview. IsProviderAlias only detects the reserved namespace.
func ValidProviderAlias(s string) bool {
	return strings.HasPrefix(s, ProviderPrefix) && providerLabel(strings.TrimPrefix(s, ProviderPrefix))
}

func ValidateProviderRoute(r database.ProviderRoute) error {
	if r.KeyID <= 0 || r.Version < 0 || !ValidProviderAlias(r.Alias) || len(r.Targets) > 32 || (r.Enabled && len(r.Targets) == 0) {
		return ErrProviderPolicy
	}
	if (r.Mode != "manual" && r.Mode != "auto") || (r.Mode == "auto") != strings.HasPrefix(r.Alias, ProviderPrefix+"auto/") {
		return ErrProviderPolicy
	}
	seen := map[int64]bool{}
	for _, t := range r.Targets {
		if t.AccountID <= 0 || seen[t.AccountID] || t.Version <= 0 || !providerLabel(t.Model) || !providerLabel(t.Region) || !providerLabel(t.Product) || !t.ValidSpendLimits() {
			return ErrProviderPolicy
		}
		if (t.AllowCrossPlatformFallback || t.AllowPaidFallback) && r.Mode != "auto" || t.AllowPaidFallback && t.PaidLimitMinor <= 0 {
			return ErrProviderPolicy
		}
		if t.Currency != "" && t.Currency != "CNY" && t.Currency != "USD" {
			return ErrProviderPolicy
		}
		seen[t.AccountID] = true
	}
	return nil
}
func (s *Store) ProviderPreviewEnabled() bool { return s != nil && s.providerPreview }
