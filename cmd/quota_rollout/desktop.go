package main

import (
	"regexp"
	"slices"
)

// The policy, version and method are constant across a single desktop run.
// Trace is an opaque reference to separately retained redacted evidence.
type desktop struct {
	Version, Windows, Gateway, Method, BaselineTrace string
	Policy                                           int64
	Isolated, Restored, Revoked                      bool
	PostRestoreHits                                  int
	Cases                                            map[string]desktopCase
}

type desktopCase struct {
	Trace, Downstream, Upstream, Result string
	Violations                          int
	Measured                            map[string]int
}

var version = regexp.MustCompile("^[0-9]+([.][0-9]+){1,4}$")
var trace = regexp.MustCompile("^[a-f0-9]{16,64}$")

// Exact matches except for lower bounds encoded as negative thresholds.
// Each named counter represents the complete scenario in DEVELOPMENT_PLAN,
// not just successful HTTP status codes.
var requirements = map[string]map[string]int{
	"D01": {"matched": 3, "rejected": 2, "rejected_sends": 0},
	"D02": {"tool_rounds": 5, "approval_denied": 1, "mcp_read": -1, "mcp_denied": -1, "diff_verified": 1},
	"D03": {"minutes": -60, "rounds": -30, "compact_posts": -1, "marker_retained": 1, "edit_verified": 1},
	"D04": {"terminal_streams": 3, "cancel_before": 1, "disconnect_after": 1, "active_final": 0},
	"D05": {"upgrades": -1, "response_create": -1, "pre_disconnect": 1, "post_disconnect": 1, "interrupt": 1},
	"D06": {"history_migrated": 1, "fixed_refused": 1, "parent_refused": 1, "missing_conflict": 1, "store_unavailable": 1},
	"D07": {"parallel": 5, "tracked": 15, "subagents": 2, "summary_verified": 1},
	"D08": {"old": 5, "refresh": 1, "new": 4, "completed": 4, "canceled": 1, "late_401": 1, "penalties": 0},
	"D09": {"subscription": 3, "kilo_pass": 3, "openai": 3, "deepseek": 3, "bailian": 3, "volcengine": 3, "conflicts": 2},
	"D10": {"subscription_short": 1, "unknown_wallet": 1, "paid_denied": 1, "missing_price": 1, "paid_reserved": 1, "manual_return": 1},
	"D11": {"alternating_tools": 5, "private_file_blocked": 1, "parent_blocked": 1, "stream_stop": 1},
}

func desktopTemplate() desktop {
	d := desktop{Cases: map[string]desktopCase{}}
	for id, checks := range requirements {
		c := desktopCase{Result: "unverified", Measured: map[string]int{}, Violations: -1}
		for name := range checks {
			c.Measured[name] = -1
		}
		d.Cases[id] = c
	}
	return d
}

func (d desktop) evaluate() decision {
	hold := func(reason string) decision { return decision{Action: "hold", Reason: reason} }
	if !d.Isolated || !d.Restored || !d.Revoked || d.PostRestoreHits != 0 || d.Policy <= 0 ||
		!version.MatchString(d.Version) || !version.MatchString(d.Windows) || !trace.MatchString(d.Gateway) || !trace.MatchString(d.BaselineTrace) ||
		!slices.Contains([]string{"ui", "toml"}, d.Method) || len(d.Cases) != len(requirements) {
		return hold("desktop_incomplete")
	}
	seen := map[string]bool{d.BaselineTrace: true}
	protocols := []string{"http", "sse", "ws", "http+sse", "sse+ws"}
	for _, id := range []string{"D01", "D02", "D03", "D04", "D05", "D06", "D07", "D08", "D09", "D10", "D11"} {
		c := d.Cases[id]
		checks := requirements[id]
		if c.Result != "pass" || c.Violations != 0 || !trace.MatchString(c.Trace) || seen[c.Trace] ||
			!slices.Contains(protocols, c.Downstream) || !slices.Contains(protocols, c.Upstream) ||
			len(c.Measured) != len(checks) || id == "D04" && c.Downstream != "sse" ||
			id == "D05" && c.Downstream != "ws" {
			return hold(id)
		}
		// D08 retries a clear HTTP 401 before any response was committed.
		// A successful replay can stream over HTTP. No WS leg is eligible.
		if id == "D08" && (c.Downstream != "http" || !slices.Contains([]string{"http", "http+sse", "sse"}, c.Upstream)) {
			return hold(id)
		}
		seen[c.Trace] = true
		for name, expected := range checks {
			got, ok := c.Measured[name]
			if !ok || expected >= 0 && got != expected || expected < 0 && got < -expected {
				return hold(id)
			}
		}
	}
	return decision{Action: "review", Reason: "desktop_records_complete"}
}
