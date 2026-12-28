package proxy

import (
	"net/http"
	"slices"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// Keep the preview's HTTP contract separate from native Codex and pay-as-you-go
// Responses. Reject rather than silently dropping unsupported request fields.
func ValidatePersonalRequest(method, path string, body []byte, catalog *PersonalCatalog) error {
	if method != http.MethodPost || path != "/v1/responses" || catalog == nil || !utf8.Valid(body) || !gjson.ValidBytes(body) {
		return ErrPersonalCapability
	}
	root := gjson.ParseBytes(body)
	if !providerUniqueJSON(root, 0) || !providerFields(root, "model", "input", "instructions", "store", "stream", "tools", "parallel_tool_calls", "reasoning") ||
		root.Get("store").Type != gjson.False || root.Get("stream").Type != gjson.True || !providerBool(root.Get("parallel_tool_calls")) {
		return ErrPersonalCapability
	}
	slug := root.Get("model").Str
	if !slices.ContainsFunc(catalog.models, func(m PersonalModel) bool { return m.Slug == slug }) {
		return ErrPersonalCapability
	}
	if v := root.Get("instructions"); v.Exists() && v.Type != gjson.String {
		return ErrPersonalCapability
	}
	if v := root.Get("reasoning"); v.Exists() && (!providerFields(v, "effort", "summary") || !optionalPersonalName(v.Get("effort")) || !optionalPersonalName(v.Get("summary"))) {
		return ErrPersonalCapability
	}
	if tools := root.Get("tools"); tools.Exists() && !personalTools(tools, true, false) {
		return ErrPersonalCapability
	}
	if !personalInput(root.Get("input")) {
		return ErrPersonalCapability
	}
	return nil
}

func optionalPersonalName(v gjson.Result) bool { return !v.Exists() || providerIdentifier(v) }

// Function/custom declarations belong in a namespace or additional_tools.
// Hosted tools and web search require separate capabilities not assumed here.
func personalTools(tools gjson.Result, allowNamespace, allowLeaf bool) bool {
	if !tools.IsArray() {
		return false
	}
	seen := map[string]bool{}
	for _, tool := range tools.Array() {
		name, desc := tool.Get("name"), tool.Get("description")
		if !providerIdentifier(name) || seen[name.Str] || desc.Exists() && desc.Type != gjson.String {
			return false
		}
		seen[name.Str] = true
		switch tool.Get("type").Str {
		case "namespace":
			nested := tool.Get("tools")
			if !allowNamespace || !providerFields(tool, "type", "name", "description", "tools") || len(nested.Array()) == 0 || !personalTools(nested, false, true) {
				return false
			}
		case "function":
			params := tool.Get("parameters")
			if !allowLeaf || !providerFields(tool, "type", "name", "description", "parameters", "strict") || params.Exists() && !params.IsObject() || !providerBool(tool.Get("strict")) {
				return false
			}
		case "custom":
			if !allowLeaf || !providerFields(tool, "type", "name", "description") {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func personalMessage(item gjson.Result) bool {
	if !providerFields(item, "type", "role", "content") {
		return false
	}
	switch item.Get("role").Str {
	case "user", "assistant", "developer":
	default:
		return false
	}
	content := item.Get("content")
	if content.Type == gjson.String {
		return content.Str != ""
	}
	if !content.IsArray() || len(content.Array()) == 0 {
		return false
	}
	for _, part := range content.Array() {
		kind := part.Get("type").Str
		if !providerFields(part, "type", "text") || part.Get("text").Type != gjson.String ||
			kind != "input_text" && !(kind == "output_text" && item.Get("role").Str == "assistant") {
			return false
		}
	}
	return true
}

func personalInput(input gjson.Result) bool {
	if !input.IsArray() {
		return false
	}
	seen := map[string]bool{}
	pending := map[string]string{}
	history := false
	for _, item := range input.Array() {
		kind := item.Get("type")
		id := item.Get("call_id")
		switch kind.Str {
		case "", "message":
			if kind.Exists() && kind.Str != "message" || len(pending) > 0 || !personalMessage(item) {
				return false
			}
			history = true
		case "additional_tools":
			if !providerFields(item, "type", "role", "tools") || item.Get("role").Exists() && item.Get("role").Str != "developer" || !personalTools(item.Get("tools"), true, true) {
				return false
			}
		case "function_call", "custom_tool_call":
			if !providerIdentifier(id) || seen[id.Str] || !providerIdentifier(item.Get("name")) || !optionalPersonalName(item.Get("namespace")) {
				return false
			}
			if kind.Str == "function_call" {
				args := item.Get("arguments")
				if !providerFields(item, "type", "name", "namespace", "call_id", "arguments") || args.Type != gjson.String || !gjson.Valid(args.Str) || !gjson.Parse(args.Str).IsObject() || !providerUniqueJSON(gjson.Parse(args.Str), 0) {
					return false
				}
			} else if !providerFields(item, "type", "name", "namespace", "call_id", "input") || item.Get("input").Type != gjson.String {
				return false
			}
			seen[id.Str] = true
			pending[id.Str] = kind.Str + "_output"
		case "function_call_output", "custom_tool_call_output":
			if !providerFields(item, "type", "call_id", "output") || pending[id.Str] != kind.Str || item.Get("output").Type != gjson.String {
				return false
			}
			delete(pending, id.Str)
		default:
			return false
		}
	}
	return history && len(pending) == 0
}
