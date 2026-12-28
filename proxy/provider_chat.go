package proxy

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/codex2api/auth"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// gjson and the decoder used by a bridge must see the same fields.
// Check decoded keys (including escaped spellings) before any conversion.
func providerUniqueJSON(v gjson.Result, depth int) bool {
	if !v.IsObject() && !v.IsArray() {
		return true
	}
	if depth > 64 {
		return false
	}
	seen := map[string]bool{}
	ok := true
	v.ForEach(func(k, child gjson.Result) bool {
		if k.Exists() {
			name := k.String()
			if seen[name] {
				ok = false
				return false
			}
			seen[name] = true
		}
		ok = providerUniqueJSON(child, depth+1)
		return ok
	})
	return ok
}

func providerFields(v gjson.Result, names ...string) bool {
	if !v.IsObject() {
		return false
	}
	ok := true
	v.ForEach(func(k, _ gjson.Result) bool { ok = slices.Contains(names, k.String()); return ok })
	return ok
}
func providerIdentifier(v gjson.Result) bool {
	return v.Type == gjson.String && v.Str != "" && strings.TrimSpace(v.Str) == v.Str
}
func providerBool(v gjson.Result) bool {
	return !v.Exists() || v.Type == gjson.True || v.Type == gjson.False
}
func providerTools(root gjson.Result, chat bool) bool {
	tools := root.Get("tools")
	if tools.Exists() && !tools.IsArray() {
		return false
	}
	names := map[string]bool{}
	for _, tool := range tools.Array() {
		if tool.Get("type").String() != "function" {
			return false
		}
		fn := tool
		if chat {
			if !providerFields(tool, "type", "function") {
				return false
			}
			fn = tool.Get("function")
			if !providerFields(fn, "name", "parameters", "description", "strict") {
				return false
			}
		} else if !providerFields(fn, "type", "name", "parameters", "description", "strict") {
			return false
		}
		name := fn.Get("name")
		params, desc := fn.Get("parameters"), fn.Get("description")
		if !providerIdentifier(name) || names[name.Str] || params.Exists() && !params.IsObject() || desc.Exists() && desc.Type != gjson.String || !providerBool(fn.Get("strict")) {
			return false
		}
		names[name.Str] = true
	}
	choice := root.Get("tool_choice")
	if !choice.Exists() {
		return true
	}
	if choice.Type == gjson.String {
		return choice.Str == "none" || len(names) > 0 && (choice.Str == "auto" || choice.Str == "required")
	}
	if choice.Get("type").String() != "function" {
		return false
	}
	if chat {
		return providerFields(choice, "type", "function") && providerFields(choice.Get("function"), "name") && names[choice.Get("function.name").Str]
	}
	return providerFields(choice, "type", "name") && names[choice.Get("name").Str]
}

// Reject unrepresentable history instead of repairing or dropping tool calls.
func providerNeeds(body []byte, chat bool) (auth.ProviderNeeds, error) {
	root := gjson.ParseBytes(body)
	bad := auth.ErrProviderCapability
	n := auth.ProviderNeeds{Stream: root.Get("stream").Bool() || chat, Tools: len(root.Get("tools").Array()) > 0 || root.Get("tool_choice").Exists(), Parallel: root.Get("parallel_tool_calls").Bool(), Reasoning: root.Get("reasoning").Exists() || root.Get("reasoning_effort").Exists()}
	if !root.IsObject() || !utf8.Valid(body) || !gjson.ValidBytes(body) || !providerUniqueJSON(root, 0) {
		return n, bad
	}
	fields := []string{"model", "stream", "tools", "tool_choice", "parallel_tool_calls", "temperature", "top_p", "store", "metadata", "user", "prompt_cache_key", "safety_identifier"}
	if chat {
		fields = append(fields, "messages", "stream_options", "n", "max_tokens", "max_completion_tokens", "stop", "seed", "response_format", "presence_penalty", "frequency_penalty", "reasoning_effort")
		if v := root.Get("n"); v.Exists() && v.Raw != "1" {
			return n, bad
		}
		if v := root.Get("stream_options"); v.Exists() && (!providerFields(v, "include_usage") || !providerBool(v.Get("include_usage"))) {
			return n, bad
		}
	} else {
		fields = append(fields, "input", "instructions", "max_output_tokens", "reasoning", "text", "background")
		if v := root.Get("instructions"); v.Exists() && v.Type != gjson.String {
			return n, bad
		}
		if v := root.Get("reasoning"); v.Exists() && !providerFields(v, "effort", "summary") {
			return n, bad
		}
		if v := root.Get("text"); v.Exists() && !providerFields(v, "format", "verbosity") {
			return n, bad
		}
	}
	if !providerFields(root, fields...) || root.Get("background").Bool() || root.Get("store").Bool() || !providerTools(root, chat) {
		return n, bad
	}
	for _, key := range []string{"temperature", "top_p", "max_tokens", "max_completion_tokens", "max_output_tokens", "presence_penalty", "frequency_penalty", "seed"} {
		if v := root.Get(key); v.Exists() && v.Type != gjson.Number {
			return n, bad
		}
	}
	for _, key := range []string{"reasoning_effort", "reasoning.effort", "reasoning.summary", "text.verbosity"} {
		if v := root.Get(key); v.Exists() && !providerIdentifier(v) {
			return n, bad
		}
	}
	if stop := root.Get("stop"); stop.Exists() && stop.Type != gjson.String {
		if !stop.IsArray() {
			return n, bad
		}
		for _, entry := range stop.Array() {
			if entry.Type != gjson.String {
				return n, bad
			}
		}
	}
	for _, key := range []string{"stream", "store", "background", "parallel_tool_calls"} {
		if !providerBool(root.Get(key)) {
			return n, bad
		}
	}
	input := root.Get("input")
	if chat {
		input = root.Get("messages")
	} else if input.Type == gjson.String {
		return n, nil
	}
	if !input.IsArray() || len(input.Array()) == 0 {
		return n, bad
	}
	calls, seen := map[string]bool{}, map[string]bool{}
	register := func(id, fn gjson.Result) bool {
		args := fn.Get("arguments")
		if !providerIdentifier(id) || seen[id.Str] || !providerIdentifier(fn.Get("name")) || args.Type != gjson.String || !validProviderArgs(args.Str) {
			return false
		}
		if len(calls) > 0 {
			n.Parallel = true
		}
		calls[id.Str], seen[id.Str], n.Tools = true, true, true
		return true
	}
	for _, item := range input.Array() {
		switch item.Get("type").String() {
		case "function_call":
			if chat || !providerFields(item, "type", "name", "call_id", "arguments") || !register(item.Get("call_id"), item) {
				return n, bad
			}
			continue
		case "function_call_output":
			id := item.Get("call_id").Str
			if chat || !providerFields(item, "type", "call_id", "output") || !calls[id] || item.Get("output").Type != gjson.String {
				return n, bad
			}
			delete(calls, id)
			continue
		case "", "message":
		default:
			return n, bad
		}
		role := item.Get("role").Str
		if len(calls) != 0 && role != "tool" {
			return n, bad
		}
		switch role {
		case "system", "developer", "assistant", "user":
			if chat {
				if !providerFields(item, "role", "content", "tool_calls") {
					return n, bad
				}
			} else if !providerFields(item, "type", "role", "content") {
				return n, bad
			}
		case "tool":
			id := item.Get("tool_call_id").Str
			if !chat || !providerFields(item, "role", "content", "tool_call_id") || !calls[id] || item.Get("content").Type != gjson.String {
				return n, bad
			}
			delete(calls, id)
			continue
		default:
			return n, bad
		}
		toolCalls := item.Get("tool_calls")
		if toolCalls.Exists() && (role != "assistant" || !toolCalls.IsArray() || len(toolCalls.Array()) == 0) {
			return n, bad
		}
		for _, call := range toolCalls.Array() {
			if !providerFields(call, "type", "id", "function") || !providerFields(call.Get("function"), "name", "arguments") || call.Get("type").Str != "function" || !register(call.Get("id"), call.Get("function")) {
				return n, bad
			}
		}
		content := item.Get("content")
		if content.Type == gjson.String || content.Type == gjson.Null && toolCalls.Exists() {
			continue
		}
		if !content.IsArray() || len(content.Array()) == 0 {
			return n, bad
		}
		for _, part := range content.Array() {
			kind := part.Get("type").Str
			switch kind {
			case "input_text", "output_text", "text":
				if !providerFields(part, "type", "text") || part.Get("text").Type != gjson.String || chat != (kind == "text") || !chat && (role == "assistant") != (kind == "output_text") {
					return n, bad
				}
			case "input_image", "image_url":
				if role != "user" || chat != (kind == "image_url") {
					return n, bad
				}
				n.Vision = true
				url := part.Get("image_url")
				detail := part.Get("detail")
				if chat {
					if !providerFields(part, "type", "image_url") || !providerFields(url, "url", "detail") {
						return n, bad
					}
					detail = url.Get("detail")
					url = url.Get("url")
				} else if !providerFields(part, "type", "image_url", "detail") {
					return n, bad
				}
				if !strings.HasPrefix(url.Str, "data:image/") || detail.Exists() && detail.Str != "auto" && detail.Str != "low" && detail.Str != "high" {
					return n, bad
				}
			default:
				return n, bad
			}
		}
	}
	if len(calls) != 0 {
		return n, bad
	}
	return n, nil
}

// The compatibility translator folds instruction roles, stringifies assistant
// arrays accompanying calls, and drops image detail. Restore the validated
// message fields in order, without modifying any call or result item.
func restoreProviderMessages(messages gjson.Result, wire []byte) ([]byte, error) {
	var source []gjson.Result
	restore := false
	for _, msg := range messages.Array() {
		role, content := msg.Get("role").Str, msg.Get("content")
		if role == "tool" || msg.Get("tool_calls").Exists() && !content.IsArray() && content.Str == "" {
			continue
		}
		source = append(source, msg)
		restore = restore || role == "system" || content.IsArray()
	}
	if !restore {
		return wire, nil
	}
	var input []json.RawMessage
	for _, item := range gjson.GetBytes(wire, "input").Array() {
		raw := []byte(item.Raw)
		if item.Get("type").Str == "message" {
			if len(source) == 0 {
				return nil, auth.ErrProviderCapability
			}
			role, content := source[0].Get("role").Str, source[0].Get("content")
			source = source[1:]
			var err error
			if role == "system" {
				raw, err = sjson.SetBytes(raw, "role", role)
				if err != nil {
					return nil, auth.ErrProviderCapability
				}
			}
			if content.IsArray() {
				var parts []map[string]string
				for _, part := range content.Array() {
					entry := map[string]string{"type": "input_text", "text": part.Get("text").Str}
					if role == "assistant" {
						entry["type"] = "output_text"
					}
					if image := part.Get("image_url"); image.Exists() {
						entry = map[string]string{"type": "input_image", "image_url": image.Get("url").Str}
						if detail := image.Get("detail"); detail.Exists() {
							entry["detail"] = detail.Str
						}
					}
					parts = append(parts, entry)
				}
				raw, err = sjson.SetBytes(raw, "content", parts)
				if err != nil {
					return nil, auth.ErrProviderCapability
				}
			}
		}
		input = append(input, raw)
	}
	if len(source) > 0 {
		return nil, auth.ErrProviderCapability
	}
	return sjson.SetBytes(wire, "input", input)
}

// Provider payloads use an allowlist. Caller metadata, cache keys and private
// identity fields are never copied to another platform.
func providerPayload(body []byte, chat bool, p auth.ProviderProfile, model string) ([]byte, error) {
	needs, err := providerNeeds(body, chat)
	if err != nil {
		return nil, err
	}
	root := gjson.ParseBytes(body)
	if !needs.SupportedByResource(p, model) {
		return nil, auth.ErrProviderCapability
	}
	fromChat := chat
	original := root
	if chat != (p.Protocol == "chat") && !providerBridgeControls(root, chat, model) {
		return nil, auth.ErrProviderCapability
	}
	if chat && p.Protocol != "chat" {
		for _, key := range []string{"stop", "seed", "presence_penalty", "frequency_penalty"} {
			if root.Get(key).Exists() {
				return nil, auth.ErrProviderCapability
			}
		}
		body, err = TranslateChatToResponsesForGrok(body)
		if err != nil {
			return nil, auth.ErrProviderCapability
		}
		body, err = restoreProviderMessages(root.Get("messages"), body)
		if err != nil {
			return nil, auth.ErrProviderCapability
		}
		if !root.Get("reasoning_effort").Exists() {
			body, _ = sjson.DeleteBytes(body, "reasoning")
		}
		root = gjson.ParseBytes(body)
		chat = false
	}
	fields := []string{"tools", "tool_choice", "parallel_tool_calls", "temperature", "top_p", "stream"}
	if chat {
		fields = append(fields, "messages", "max_tokens", "max_completion_tokens", "stop", "seed", "response_format", "presence_penalty", "frequency_penalty")
	} else {
		fields = append(fields, "input", "instructions", "max_output_tokens", "reasoning", "text")
	}
	out, err := sjson.SetBytes([]byte("{}"), "model", model)
	if err != nil {
		return nil, err
	}
	for _, field := range fields {
		if v := root.Get(field); v.Exists() {
			out, err = sjson.SetRawBytes(out, field, []byte(v.Raw))
			if err != nil {
				return nil, err
			}
		}
	}
	if original.Get("tools").Exists() && !gjson.GetBytes(out, "parallel_tool_calls").Exists() {
		out, _ = sjson.SetBytes(out, "parallel_tool_calls", false)
	}
	if p.Protocol == "chat" {
		if root.Get("text.verbosity").Exists() {
			return nil, auth.ErrProviderCapability
		}
		if chat {
			out, _ = sjson.SetBytes(out, "stream", true)
			out, _ = sjson.SetBytes(out, "stream_options.include_usage", true)
		} else {
			out, err = convertResponsesToChatRequest(out)
			if err != nil {
				return nil, auth.ErrProviderCapability
			}
			return providerBridgeSchemas(original, out, false)
		}
		return out, nil
	}
	out, _ = sjson.SetBytes(out, "store", false)
	if p.Protocol == "codex" {
		out, _ = sjson.SetBytes(out, "stream", true)
	}
	if fromChat {
		return providerBridgeSchemas(original, out, true)
	}
	return out, nil
}

// Both legacy translators decode numeric controls through float64. Limit
// validation applies only at protocol boundaries, not to native pass-through.
func providerBridgeControls(root gjson.Result, fromChat bool, model string) bool {
	for _, key := range []string{"temperature", "top_p"} {
		if v := root.Get(key); v.Exists() {
			if _, err := strconv.ParseFloat(v.Raw, 64); err != nil {
				return false
			}
		}
	}
	var limit uint64
	for _, name := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if v := root.Get(name); v.Exists() {
			n, err := strconv.ParseUint(v.Raw, 10, 53)
			if err != nil || n == 0 || limit != 0 && n != limit {
				return false
			}
			limit = n
		}
	}
	if fromChat {
		if e := root.Get("reasoning_effort"); e.Exists() && (normalizeReasoningEffortForModel(e.Str, model) != e.Str || normalizeReasoningEffortForModel(e.Str, root.Get("model").Str) != e.Str) {
			return false
		}
	} else if root.Get("reasoning.summary").Exists() {
		return false
	}
	return true
}

// providerTools already validated the closed function shape. Re-wrap the
// original schemas instead of round-tripping JSON numbers or losing strict.
func providerBridgeSchemas(root gjson.Result, wire []byte, fromChat bool) ([]byte, error) {
	for _, key := range []string{"temperature", "top_p"} {
		if v := root.Get(key); v.Exists() {
			var err error
			wire, err = sjson.SetRawBytes(wire, key, []byte(v.Raw))
			if err != nil {
				return nil, auth.ErrProviderCapability
			}
		}
	}
	var tools []json.RawMessage
	for _, tool := range root.Get("tools").Array() {
		var out []byte
		var err error
		if fromChat {
			out, err = sjson.SetBytes([]byte(tool.Get("function").Raw), "type", "function")
		} else {
			var fn []byte
			fn, err = sjson.DeleteBytes([]byte(tool.Raw), "type")
			if err == nil {
				out, err = sjson.SetRawBytes([]byte(`{"type":"function"}`), "function", fn)
			}
		}
		if err != nil {
			return nil, auth.ErrProviderCapability
		}
		tools = append(tools, out)
	}
	if len(tools) > 0 {
		var err error
		wire, err = sjson.SetBytes(wire, "tools", tools)
		if err != nil {
			return nil, auth.ErrProviderCapability
		}
	}
	src, dst := "text.format", "response_format"
	if fromChat {
		src, dst = dst, src
	}
	format := root.Get(src)
	if !format.Exists() {
		return wire, nil
	}
	switch format.Get("type").Str {
	case "text", "json_object":
		if !providerFields(format, "type") {
			return nil, auth.ErrProviderCapability
		}
		return sjson.SetRawBytes(wire, dst, []byte(format.Raw))
	case "json_schema":
		def := format
		if fromChat {
			if !providerFields(format, "type", "json_schema") {
				return nil, auth.ErrProviderCapability
			}
			def = format.Get("json_schema")
			if def.Get("type").Exists() {
				return nil, auth.ErrProviderCapability
			}
		}
		if !providerFields(def, "type", "name", "schema", "description", "strict") || !providerIdentifier(def.Get("name")) ||
			!def.Get("schema").IsObject() || !providerBool(def.Get("strict")) || def.Get("description").Exists() && def.Get("description").Type != gjson.String {
			return nil, auth.ErrProviderCapability
		}
		raw := []byte(def.Raw)
		var err error
		if fromChat {
			raw, err = sjson.SetBytes(raw, "type", "json_schema")
		} else {
			raw, err = sjson.DeleteBytes(raw, "type")
			if err == nil {
				raw, err = sjson.SetRawBytes([]byte(`{"type":"json_schema"}`), "json_schema", raw)
			}
		}
		if err != nil {
			return nil, auth.ErrProviderCapability
		}
		return sjson.SetRawBytes(wire, dst, raw)
	}
	return nil, auth.ErrProviderCapability
}
