package proxy

import (
	"math"
	"strconv"
	"strings"

	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

// Only fixed-size counters and one bounded label survive a call to record.
// A native bridge can emit synthetic zeroes, totals and model names. Once it
// attaches, projected frames may close the attempt but never supply evidence.
type usageAccumulator struct {
	counts                                        database.QuotaUsage
	model                                         string
	native, modelConflict, sequenced, chatStopped bool
	sequence                                      int64
}

type usageFrame struct {
	model               string
	usage, sequence     gjson.Result
	native, stop, delta bool
	conflict, badModel  bool
}

// A rejected projection cannot certify the model or terminal for billing.
// Retain previously observed native counters as partial evidence and never
// turn a possibly sent attempt into an unsent one. record also handles Close
// racing this call and prevents a late terminal from replacing it.
func (q *QuotaSend) rejectProjection() {
	q.record(usageFrame{native: true, badModel: true}, "possible", "interrupted")
}

// Visit just the envelope and the named protocol wrapper. gjson.Get alone
// would pick the first duplicate container, potentially the cheaper one.
// All results are borrowed for the duration of record only.
func readUsageFrame(root gjson.Result, wrapper string) (f usageFrame) {
	var nested gjson.Result
	var sawModel, sawType bool
	visit := func(k, v gjson.Result) bool {
		switch k.Str {
		case "model":
			f.model = v.Str
			f.badModel = sawModel || v.Type != gjson.String || f.model == ""
			sawModel = true
		case "usage":
			f.conflict = f.conflict || f.usage.Exists()
			f.usage = v
		}
		return true
	}
	root.ForEach(func(k, v gjson.Result) bool {
		switch {
		case wrapper != "" && k.Str == wrapper:
			f.conflict = f.conflict || nested.Exists()
			nested = v
		case k.Str == "sequence_number":
			f.conflict = f.conflict || f.sequence.Exists()
			f.sequence = v
		case k.Str == "type":
			f.conflict = f.conflict || sawType
			sawType = true
		default:
			visit(k, v)
		}
		return true
	})
	if nested.IsObject() {
		nested.ForEach(visit)
	}
	return f
}

func readCount(dst *database.QuotaCount, source string, x gjson.Result) {
	n, err := strconv.ParseInt(x.Raw, 10, 64)
	c := database.QuotaCount{State: "known", Source: strings.Clone(source), Value: n}
	if x.Type != gjson.Number || err != nil || n < 0 {
		c.State, c.Value = "invalid", 0
	}
	if dst.State != "" {
		if dst.State != c.State || dst.Value != c.Value {
			*dst = database.QuotaCount{State: "conflict", Source: "mixed"}
		}
		return
	}
	*dst = c
}

// Visit every occurrence including duplicate keys. Do not use a map or a
// first-nonzero fallback: both can hide a conflict with an explicit zero.
func (q *QuotaSend) decodeUsage(raw gjson.Result, model string) (u database.QuotaUsage) {
	if !raw.IsObject() {
		if raw.Exists() {
			for _, field := range quotaFields(&u) {
				*field = database.QuotaCount{State: "invalid", Source: "mixed"}
			}
		}
		return
	}
	raw.ForEach(func(key, v gjson.Result) bool {
		switch k := key.Str; k {
		case "input_tokens", "prompt_tokens":
			readCount(&u.Input, k, v)
		case "output_tokens", "completion_tokens":
			readCount(&u.Output, k, v)
		case "total_tokens":
			readCount(&u.Total, k, v)
		case "cached_tokens":
			readCount(&u.Cached, k, v)
		case "reasoning_tokens":
			readCount(&u.Reasoning, k, v)
		case "prompt_cache_hit_tokens", "cache_read_input_tokens":
			if q.observer.VerifiedCacheAlias(q.attempt, model, k) {
				readCount(&u.Cached, k, v)
			}
		case "input_tokens_details", "prompt_tokens_details", "output_tokens_details", "completion_tokens_details":
			field, name := &u.Cached, "cached_tokens"
			if k == "output_tokens_details" || k == "completion_tokens_details" {
				field, name = &u.Reasoning, "reasoning_tokens"
			}
			if !v.IsObject() {
				readCount(field, k+"."+name, gjson.Result{})
				break
			}
			v.ForEach(func(n, x gjson.Result) bool {
				if n.Str == name {
					readCount(field, k+"."+name, x)
				}
				return true
			})
		}
		return true
	})
	return
}

func quotaFields(u *database.QuotaUsage) [5]*database.QuotaCount {
	return [5]*database.QuotaCount{&u.Input, &u.Cached, &u.Output, &u.Reasoning, &u.Total}
}

// Snapshot numbers replace previous numbers, including zero. A provider
// adapter may explicitly opt into deltas only with contiguous per-usage
// sequence numbers starting at one. No delta semantics are inferred from
// "message_delta" (its usage is cumulative) or from untrusted JSON flags.
func (q *QuotaSend) merge(f usageFrame) {
	a := &q.meter
	if a.native && !f.native {
		return
	}
	if f.native {
		a.native = true
	}
	if f.stop {
		a.chatStopped = true
	}
	if f.conflict {
		for _, dst := range quotaFields(&a.counts) {
			*dst = database.QuotaCount{State: "conflict", Source: "mixed"}
		}
		a.modelConflict = true
		return
	}
	gap := false
	if f.sequence.Exists() || f.delta {
		seq, err := strconv.ParseInt(f.sequence.Raw, 10, 64)
		if f.sequence.Type != gjson.Number || err != nil || seq < 0 || (f.delta && seq == 0) {
			gap = true
		} else {
			if a.sequenced && seq <= a.sequence {
				return
			}
			gap = f.delta && seq != a.sequence+1
			a.sequenced, a.sequence = true, seq
		}
	}
	model := quotaLabel(f.model)
	if f.badModel || (f.model != "" && model == "") {
		a.modelConflict = true
	}
	if model != "" {
		if a.model != "" && model != a.model {
			a.modelConflict = true
		}
		a.model = model
	}
	if !f.usage.Exists() && !gap {
		return
	}
	incoming := q.decodeUsage(f.usage, a.model)
	existing := quotaFields(&a.counts)
	for i, next := range quotaFields(&incoming) {
		dst := existing[i]
		switch {
		case gap:
			*dst = database.QuotaCount{State: "invalid", Source: "mixed"}
		case next.State == "", dst.State == "conflict", dst.State == "invalid":
			continue
		case !f.delta || dst.State == "" || next.State != "known":
			*dst = *next
		case dst.Value > math.MaxInt64-next.Value:
			*dst = database.QuotaCount{State: "invalid", Source: next.Source}
		default:
			dst.Value += next.Value
			if dst.Source != next.Source {
				dst.Source = "mixed"
			}
		}
	}
}

func (a *usageAccumulator) snapshot(protocol string) database.QuotaUsage {
	u := a.counts
	u.Schema, u.Protocol, u.ModelReported = 1, protocol, a.model != "" && !a.modelConflict
	for _, f := range quotaFields(&u) {
		if f.State == "" {
			f.State = "missing"
		}
	}
	// Validate subsets after merging partial snapshots. Reasoning is already
	// included in output and is never added to the total a second time.
	for _, pair := range [][2]*database.QuotaCount{{&u.Cached, &u.Input}, {&u.Reasoning, &u.Output}} {
		if sub, all := pair[0], pair[1]; sub.State == "known" && all.State == "known" && sub.Value > all.Value {
			sub.State, sub.Value = "invalid", 0
		}
	}
	if u.Total.State == "known" && u.Input.State == "known" && u.Output.State == "known" && u.Total.Value-u.Input.Value != u.Output.Value {
		u.Total.State, u.Total.Value = "conflict", 0
	}
	return u
}

func (q *QuotaSend) observeNativeChat(chunk gjson.Result) {
	if q == nil || q.finished.Load() {
		return
	}
	f := readUsageFrame(chunk, "")
	f.native = true
	f.stop = chunk.Get("choices.0.finish_reason").Str != ""
	// Streaming Chat uses usage:null as a placeholder until the final chunk.
	if f.usage.Type == gjson.Null && chunk.Get("choices.0.delta").Exists() {
		f.usage = gjson.Result{}
	}
	q.record(f, "", "")
}

func (q *QuotaSend) observeNativeMessages(event gjson.Result) {
	if q == nil || q.finished.Load() {
		return
	}
	var f usageFrame
	switch event.Get("type").Str {
	case "message_start":
		f = readUsageFrame(event, "message")
	case "message_delta", "message":
		f = readUsageFrame(event, "")
	}
	f.native = true
	q.record(f, "", "")
}
