package proxy

import (
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

func TestProviderBridgeSchema(t *testing.T) {
	const def = `"name":"result","description":"D","strict":false,"schema":{"type":"integer","enum":[9007199254740993]}`
	for _, fromChat := range []bool{true, false} {
		p := auth.ProviderProfile{Protocol: "chat", Models: []database.ProviderModel{{Model: "mini", Stream: true}}}
		raw := `{"input":"x","text":{"format":{"type":"json_schema",` + def + `}}}`
		path := "response_format.json_schema"
		if fromChat {
			p.Protocol = "responses"
			raw = `{"messages":[{"role":"user","content":"x"}],"response_format":{"type":"json_schema","json_schema":{` + def + `}}}`
			path = "text.format"
		}
		wire, err := providerPayload([]byte(raw), fromChat, p, "mini")
		if err != nil || gjson.GetBytes(wire, path+".schema.enum.0").Raw != "9007199254740993" || gjson.GetBytes(wire, path+".strict").Type != gjson.False || gjson.GetBytes(wire, path+".description").Str != "D" {
			t.Fatalf("schema mismatch fromChat=%t: %v", fromChat, err)
		}
	}
}

func TestProviderBridgeHistoryAndControls(t *testing.T) {
	model := database.ProviderModel{Model: "mini", Stream: true, Tools: true, Vision: true}
	responses := auth.ProviderProfile{Protocol: "responses", Models: []database.ProviderModel{model}}
	chat := auth.ProviderProfile{Protocol: "chat", Models: []database.ProviderModel{model}}
	fromChat := func(t *testing.T, body string) gjson.Result {
		t.Helper()
		data, err := providerPayload([]byte(body), true, responses, "mini")
		if err != nil {
			t.Fatal(err)
		}
		return gjson.ParseBytes(data)
	}
	t.Run("assistant_parts_and_call", func(t *testing.T) {
		got := fromChat(t, `{"messages":[{"role":"system","content":"first"},{"role":"assistant","content":[{"type":"text","text":"one"},{"type":"text","text":"two"}],"tool_calls":[{"type":"function","id":"c","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"result"}]}`).Get("input")
		if got.Get("0.role").Str != "system" || got.Get("1.role").Str != "assistant" || got.Get("1.content.0.type").Str != "output_text" || got.Get("1.content.0.text").Str != "one" || got.Get("1.content.1.text").Str != "two" || got.Get("2.call_id").Str != "c" || got.Get("3.call_id").Str != "c" || got.Get("3.output").Str != "result" {
			t.Fatal("history changed", got.Raw)
		}
	})
	t.Run("vision_detail", func(t *testing.T) {
		const src = `{"messages":[{"role":"user","content":[{"type":"text","text":"Q"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA==","detail":"low"}}]}]}`
		got := fromChat(t, src)
		if got.Get("input.0.content.1.detail").Str != "low" {
			t.Error("lost image detail")
		}
		if _, err := providerPayload([]byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA==","detail":{"private":"x"}}}]}]}`), true, responses, "mini"); err == nil {
			t.Error("invalid detail accepted")
		}
	})
	t.Run("sampling_precision", func(t *testing.T) {
		const raw = `0.10000000000000001`
		got := fromChat(t, `{"messages":[{"role":"user","content":"Q"}],"temperature":`+raw+`}`)
		if got.Get("temperature").Raw != raw {
			t.Error("temperature rounded")
		}
		out, err := providerPayload([]byte(`{"input":"Q","top_p":`+raw+`}`), false, chat, "mini")
		if err != nil || gjson.GetBytes(out, "top_p").Raw != raw {
			t.Error("top_p rounded", err)
		}
	})
	t.Run("schema_serial_default", func(t *testing.T) {
		// This legal schema number cannot be decoded into a float64.
		wire, err := providerPayload([]byte(`{"messages":[{"role":"user","content":"Q"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"maximum":1e309}}}]}`), true, responses, "mini")
		if err == nil && (gjson.GetBytes(wire, "parallel_tool_calls").Type != gjson.False || gjson.GetBytes(wire, "tools.0.parameters.maximum").Raw != "1e309") {
			t.Fatalf("serial constraint lost: %s", wire)
		}
	})
}

func TestProviderBridgeRequestContract(t *testing.T) {
	model := database.ProviderModel{Model: "mini", Tools: true, Stream: true, Reasoning: true}
	responses := auth.ProviderProfile{Protocol: "responses", Models: []database.ProviderModel{model}}
	model.Reasoning = false
	chat := auth.ProviderProfile{Protocol: "chat", Models: []database.ProviderModel{model}}
	for _, tc := range []struct {
		name, raw string
		chat      bool
	}{
		{"zero", `{"input":"x","max_output_tokens":0}`, false},
		{"negative", `{"messages":[{"role":"user","content":"x"}],"max_tokens":-1}`, true},
		{"fractional", `{"messages":[{"role":"user","content":"x"}],"max_completion_tokens":1.5}`, true},
		{"rounded", `{"input":"x","max_output_tokens":9007199254740993}`, false},
		{"aliases", `{"messages":[{"role":"user","content":"x"}],"max_tokens":4,"max_completion_tokens":5}`, true},
		{"effort-default", `{"messages":[{"role":"user","content":"x"}],"reasoning_effort":"invented"}`, true},
		{"duplicate-field", `{"messages":[{"role":"user","content":"x","c\u006fntent":"y"}]}`, true},
		{"duplicate-tool-args", `{"input":[{"type":"function_call","name":"f","call_id":"a","arguments":"{\"v\":1,\"v\":2}"},{"type":"function_call_output","call_id":"a","output":"one"}]}`, false},
		{"parent", `{"input":"x","previous_response_id":"resp_old"}`, false},
		{"parallel", `{"input":"x","parallel_tool_calls":true}`, false},
		{"nested-control", `{"messages":[{"role":"user","content":"x"}],"response_format":{"type":"unsupported"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := chat
			if tc.chat {
				p = responses
			}
			if !gjson.Valid(tc.raw) {
				t.Fatal("invalid fixture")
			}
			if _, err := providerPayload([]byte(tc.raw), tc.chat, p, "mini"); err == nil {
				t.Fatal("ambiguous or unrepresentable field accepted")
			}
		})
	}
	const schema = `{"type":"object","properties":{"n":{"const":9007199254740993}}}`
	for _, incomingChat := range []bool{true, false} {
		p, path := chat, "tools.0.function"
		source := `{"model":"mini","input":"x","tools":[{"type":"function","name":"f","strict":true,"parameters":` + schema + `}],"parallel_tool_calls":false,"max_output_tokens":8}`
		limit := "max_completion_tokens"
		if incomingChat {
			p, path = responses, "tools.0"
			source = `{"model":"mini","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f","strict":true,"parameters":` + schema + `}}],"parallel_tool_calls":false,"max_completion_tokens":8}`
			limit = "max_output_tokens"
		}
		b, err := providerPayload([]byte(source), incomingChat, p, "mini")
		if err != nil || !gjson.GetBytes(b, path+".strict").Bool() || gjson.GetBytes(b, path+".parameters.properties.n.const").Raw != "9007199254740993" || gjson.GetBytes(b, "parallel_tool_calls").Type != gjson.False || gjson.GetBytes(b, limit).Raw != "8" {
			t.Errorf("chat input %v: tool definition or limit changed (%v)", incomingChat, err)
		}
	}
}
