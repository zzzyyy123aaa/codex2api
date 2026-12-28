package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// facts is a projection of protocol semantics, never a golden copy of a
// converter's JSON. Preserve message order, exact numeric schemas and call IDs.
type facts map[string]string
type object = map[string]any

func parse(s string) object {
	// Decode only one complete object. A map decoder alone would silently
	// overwrite duplicate (including escape-equivalent) member names.
	if !json.Valid([]byte(s)) || !uniqueValue(json.NewDecoder(strings.NewReader(s))) {
		return nil
	}
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v object
	if d.Decode(&v) != nil {
		return nil
	}
	return v
}

func uniqueValue(d *json.Decoder) bool {
	d.UseNumber()
	t, err := d.Token()
	if err != nil {
		return false
	}
	if t != json.Delim('{') && t != json.Delim('[') {
		return true
	}
	keys := map[string]bool{}
	for d.More() {
		if t == json.Delim('{') {
			k, err := d.Token()
			key, ok := k.(string)
			if err != nil || !ok || keys[key] {
				return false
			}
			keys[key] = true
		}
		if !uniqueValue(d) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}
func canon(v any) string { raw, _ := json.Marshal(v); return string(raw) }
func obj(v any) object   { o, _ := v.(object); return o }
func str(v any) string   { s, _ := v.(string); return s }
func list(v any) []any   { a, _ := v.([]any); return a }
func content(v any) string {
	result := str(v)
	for _, part := range list(v) {
		result += str(obj(part)["text"])
	}
	return result
}
func call(id string, fn object) string {
	return id + ":" + str(fn["name"]) + ":" + str(fn["arguments"])
}
func requestFacts(o object) facts {
	var history, tools []string
	if s := str(o["instructions"]); s != "" {
		history = append(history, "system:"+s)
	}
	if s := str(o["input"]); s != "" {
		history = append(history, "user:"+s)
	}
	for _, item := range append(list(o["input"]), list(o["messages"])...) {
		m := obj(item)
		switch str(m["type"]) {
		case "function_call":
			history = append(history, "call:"+call(str(m["call_id"]), m))
			continue
		case "function_call_output":
			history = append(history, "result:"+str(m["call_id"])+":"+str(m["output"]))
			continue
		}
		role := str(m["role"])
		if role == "tool" {
			history = append(history, "result:"+str(m["tool_call_id"])+":"+content(m["content"]))
			continue
		}
		if text := content(m["content"]); text != "" || len(list(m["tool_calls"])) == 0 {
			history = append(history, role+":"+text)
		}
		for _, v := range list(m["tool_calls"]) {
			tool := obj(v)
			history = append(history, "call:"+call(str(tool["id"]), obj(tool["function"])))
		}
	}
	f := facts{"history": strings.Join(history, ";")}
	if o["model"] != "mini" {
		f["model"] = str(o["model"])
	}
	for _, v := range list(o["tools"]) {
		t := obj(v)
		if t["type"] != "function" {
			f["tool_type"] = "unexpected"
		}
		fn := obj(t["function"])
		if fn == nil {
			fn = maps.Clone(t)
			delete(fn, "type")
		}
		tools = append(tools, canon(fn))
	}
	if len(tools) > 0 {
		f["tools"] = strings.Join(tools, ";")
	}
	if v := o["tool_choice"]; v != nil {
		f["choice"] = str(v)
		if m := obj(v); m != nil {
			f["choice"] = str(m["name"])
			if fn := obj(m["function"]); fn != nil {
				f["choice"] = str(fn["name"])
			}
			if m["type"] != "function" {
				f["choice_type"] = "unexpected"
			}
		}
	}
	if v := o["parallel_tool_calls"]; v != nil {
		f["parallel"] = canon(v)
	}
	if v := o["previous_response_id"]; v != nil {
		f["parent"] = str(v)
	}
	if e := str(o["reasoning_effort"]) + str(obj(o["reasoning"])["effort"]); e != "" {
		f["effort"] = e
	}
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if n := o[key]; n != nil {
			f["limit"] += canon(n)
		}
	}
	return f
}

func usageFacts(u object, chat bool) string {
	in, out := "input_tokens", "output_tokens"
	if chat {
		in, out = "prompt_tokens", "completion_tokens"
	}
	fields := []any{u[in], obj(u[in+"_details"])["cached_tokens"], u[out], obj(u[out+"_details"])["reasoning_tokens"], u["total_tokens"]}
	counts := make([]string, len(fields))
	for i, v := range fields {
		if v == nil {
			counts[i] = "?"
		} else {
			counts[i] = canon(v)
		}
	}
	return strings.Join(counts, "/")
}

func project(tc sample, r observation) facts {
	if tc.Kind == "request" {
		if len(r.Outputs) != 1 {
			return facts{"outputs": strconv.Itoa(len(r.Outputs))}
		}
		payload := parse(string(r.Outputs[0]))
		f := requestFacts(payload)
		required, forbidden := "input", []string{"messages", "max_tokens", "max_completion_tokens", "reasoning_effort"}
		if tc.From == "responses" {
			required, forbidden = "messages", []string{"input", "max_output_tokens", "reasoning", "instructions"}
		}
		if payload[required] == nil {
			f["missing_target"] = required
		}
		for _, k := range forbidden {
			if _, present := payload[k]; present {
				f["source_field"] += k + " "
			}
		}
		return f
	}
	f := facts{}
	terminals := 0
	// Compare the assembled Chat stream and the final Responses snapshot.
	// When Responses also sends deltas, they must agree with the snapshot.
	var id, name, args, text, refusal, toolArgs string
	var callID, toolName, itemID string
	// Single serial tool fixture. Identity is metadata, not a fragment.
	identity := func(dst *string, value any) {
		if s := str(value); s != "" {
			if *dst != "" && *dst != s {
				f["tool_identity"] = "conflict"
			}
			*dst = s
		}
	}
	toolEvent := func(event, item object) {
		identity(&callID, item["call_id"])
		identity(&itemID, item["id"])
		identity(&itemID, event["item_id"])
		identity(&toolName, item["name"])
		if i := event["output_index"]; i != nil && canon(i) != "0" {
			f["call_index"] = canon(i)
		}
	}
	for _, frame := range r.Outputs {
		if string(frame) == `"[DONE]"` {
			continue
		}
		root := parse(string(frame))
		if root == nil {
			f["malformed"] = "true"
			continue
		}
		if root["error"] != nil {
			f["error"] = "true"
			continue
		}
		if tc.From == "responses" {
			choices := list(root["choices"])
			if len(choices) > 1 {
				f["multiple_choices"] = "true"
			}
			if terminals > 0 && len(choices) > 0 {
				f["post_terminal"] = "true"
			}
			if u := obj(root["usage"]); u != nil {
				next := usageFacts(u, true)
				if prev, ok := f["usage"]; ok && prev != next {
					f["usage_conflict"] = "true"
				}
				f["usage"] = next
			}
			for _, choice := range choices {
				c := obj(choice)
				if idx, ok := c["index"]; ok && canon(idx) != "0" {
					f["choice_index"] = canon(idx)
				}
				m := obj(c["message"])
				if m == nil {
					m = obj(c["delta"])
				}
				if s := content(m["content"]); s != "" {
					f["text"] += s
				}
				if s := str(m["refusal"]); s != "" {
					f["refusal"] += s
				}
				for _, v := range list(m["tool_calls"]) {
					tool := obj(v)
					fn := obj(tool["function"])
					identity(&id, tool["id"])
					name += str(fn["name"])
					args += str(fn["arguments"])
					if i := tool["index"]; i != nil && canon(i) != "0" {
						f["call_index"] = canon(i)
					}
				}
				if end := str(c["finish_reason"]); end != "" {
					terminals++
					f["finish"] = end
				}
			}
			continue
		}
		if tc.Kind == "sse" {
			if terminals > 0 {
				f["post_terminal"] = "true"
			}
			switch str(root["type"]) {
			case "response.output_text.delta":
				text += str(root["delta"])
			case "response.refusal.delta":
				refusal += str(root["delta"])
			case "response.output_item.added", "response.output_item.done":
				if item := obj(root["item"]); item["type"] == "function_call" {
					toolEvent(root, item)
				}
			case "response.function_call_arguments.delta":
				toolEvent(root, nil)
				toolArgs += str(root["delta"])
			case "response.function_call_arguments.done":
				toolEvent(root, nil)
				if v := str(root["arguments"]); toolArgs != "" && v != toolArgs {
					f["tool_delta"] = "conflict"
				}
			case "response.failed", "error":
				f["error"] = "true"
			case "response.completed", "response.incomplete":
				if root["type"] != "response."+str(obj(root["response"])["status"]) {
					f["inconsistent"] = "true"
				}
			default:
				continue
			}
			root = obj(root["response"])
		}
		status := str(root["status"])
		if status == "completed" || status == "incomplete" {
			terminals++
			finish := "stop"
			if status == "incomplete" {
				finish = str(obj(root["incomplete_details"])["reason"])
				if finish == "max_output_tokens" {
					finish = "length"
				}
			}
			if u := obj(root["usage"]); u != nil {
				f["usage"] = usageFacts(u, false)
			}
			for _, item := range list(root["output"]) {
				m := obj(item)
				if m["type"] == "function_call" {
					toolEvent(nil, m)
					f["call"] += call(str(m["call_id"]), m)
					if toolArgs != "" && toolArgs != str(m["arguments"]) {
						f["tool_delta"] = toolArgs
					}
					if status == "completed" {
						finish = "tool_calls"
					}
				}
				for _, p := range list(m["content"]) {
					part := obj(p)
					if s := str(part["text"]); s != "" {
						f["text"] += s
					}
					if s := str(part["refusal"]); s != "" {
						f["refusal"] += s
					}
				}
			}
			f["finish"] = finish
		}
	}
	if id+name+args != "" {
		f["call"] = id + ":" + name + ":" + args
	}
	if (callID != "" || toolArgs != "") && f["call"] == "" {
		f["tool_identity"] = "missing"
	}
	if text != "" && f["text"] != text {
		f["text_delta"] = text
	}
	if refusal != "" && f["refusal"] != refusal {
		f["refusal_delta"] = refusal
	}
	f["terminals"] = strconv.Itoa(terminals)
	return f
}

// A rejected stream may have emitted safe partial content. It must never
// have committed a successful terminal before declaring failure.
func check(tc sample, r observation) string {
	// The local probe sees real wire framing. RelayKit returns DTOs; do not
	// require a transport marker when interpreting its observations.
	if tc.Kind == "sse" {
		wantDone := tc.From == "responses" && tc.want != nil
		for i, frame := range r.Outputs {
			if string(frame) == `"[DONE]"` {
				if !wantDone || i != len(r.Outputs)-1 {
					return "unexpected [DONE]"
				}
				wantDone = false
			}
		}
		if wantDone {
			return "missing [DONE]"
		}
	}
	got := project(tc, r)
	if tc.want == nil {
		if !r.Rejected {
			return "expected rejection"
		}
		if len(r.Diagnostics) == 0 {
			return "rejection without diagnosis"
		}
		if tc.Kind == "request" && len(r.Outputs) != 0 || tc.Kind != "request" && got["terminals"] != "0" {
			return "result committed before rejection"
		}
		return ""
	}
	if r.Rejected {
		return "unexpected rejection: " + strings.Join(r.Diagnostics, ",")
	}
	if !maps.Equal(got, tc.want) {
		return diff(tc.want, got)
	}
	return ""
}

func diff(want, got facts) string {
	keys := maps.Clone(want)
	if keys == nil {
		keys = facts{}
	}
	maps.Copy(keys, got)
	var fields []string
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		a, x := want[k]
		b, y := got[k]
		if a == b && x == y {
			continue
		}
		if !x {
			a = "∅"
		}
		if !y {
			b = "∅"
		}
		fields = append(fields, fmt.Sprintf("%s %s → %s", k, a, b))
	}
	return strings.Join(fields, "，")
}
