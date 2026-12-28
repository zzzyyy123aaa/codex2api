package proxy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

func runProviderOutput(t *testing.T, body string, fromChat, stream bool) (string, error) {
	t.Helper()
	ct := "application/json"
	if strings.HasPrefix(body, "data: ") {
		ct = "text/event-stream"
	}
	resp := providerResponse(200, ct, body)
	if fromChat {
		adaptGrokProtocolResponse(resp, GrokProtocolResponses, GrokProtocolChatCompletions, "mini", true, nil)
	}
	defer resp.Body.Close()
	c, w := providerContext(t.Context(), &database.APIKeyRow{}, "")
	err := writeProviderResponse(c, resp, providerRequest{alias: "provider/test", chat: !fromChat}, stream)
	return w.Body.String(), err
}

func providerOutputFrames(parts ...string) string {
	return "data: " + strings.Join(parts, "\n\ndata: ") + "\n\n"
}

func TestProviderOutputRefusal(t *testing.T) {
	const refused = `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"declined"}]}]}`
	const terminal = `{"type":"response.completed","response":` + refused + `}`
	plain, err := runProviderOutput(t, refused, false, false)
	if err != nil || gjson.Get(plain, "choices.0.message.refusal").Str != "declined" || gjson.Get(plain, "choices.0.message.content").Str != "" {
		t.Errorf("refusal lost in JSON: %s (%v)", plain, err)
	}
	for _, raw := range []string{
		providerOutputFrames(`{"type":"response.refusal.delta","delta":"dec"}`, `{"type":"response.refusal.delta","delta":"lined"}`, `{"type":"response.refusal.done","refusal":"declined"}`, terminal, terminal),
		providerOutputFrames(terminal),
	} {
		got, err := runProviderOutput(t, raw, false, true)
		var refusal, content string
		for _, line := range strings.Split(got, "\n") {
			chunk := gjson.Get(strings.TrimPrefix(line, "data: "), "choices.0.delta")
			refusal += chunk.Get("refusal").Str
			content += chunk.Get("content").Str
		}
		if err != nil || refusal != "declined" || content != "" || strings.Count(got, "[DONE]") != 1 || strings.Count(got, `"finish_reason":"stop"`) != 1 {
			t.Errorf("refusal stream: %s (%v)", got, err)
		}
	}
	got, err := runProviderOutput(t, `{"choices":[{"message":{"refusal":"declined"},"finish_reason":"stop"}]}`, true, false)
	if err != nil || gjson.Get(got, "output.0.content.0.refusal").Str != "declined" {
		t.Fatal(got, err)
	}
}

func TestProviderOutputTruncation(t *testing.T) {
	const partial = `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","call_id":"c","name":"f","status":"incomplete","arguments":"{"}]}`
	plain, err := runProviderOutput(t, partial, false, false)
	if err != nil || gjson.Get(plain, "choices.0.finish_reason").Str != "length" || gjson.Get(plain, "choices.0.message.tool_calls.0.function.arguments").Str != "{" {
		t.Fatal(plain, err)
	}
}

func TestProviderOutputToolIdentity(t *testing.T) {
	const start = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"c","name":"f","arguments":""}}`
	const fragment = `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc","delta":"{"}`
	const closeArgs = `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc","delta":"}"}`
	const finish = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","id":"fc","call_id":"c","name":"f","arguments":"{}"}],"usage":{"input_tokens":7,"output_tokens":2}}}`
	got, err := runProviderOutput(t, providerOutputFrames(start, fragment, closeArgs, finish, finish), false, true)
	if err != nil || strings.Count(got, `"id":"c"`) != 1 || strings.Count(got, `"finish_reason":"tool_calls"`) != 1 || strings.Count(got, `"prompt_tokens":7`) != 1 || strings.Count(got, "[DONE]") != 1 {
		t.Fatal(got, err)
	}
	// A fresh attempt can report the entire call in its terminal event.
	only, err := runProviderOutput(t, providerOutputFrames(finish), false, true)
	if err != nil || strings.Count(only, `"id":"c"`) != 1 || strings.Count(only, `"arguments":"{}"`) != 1 || strings.Count(only, `"finish_reason":"tool_calls"`) != 1 {
		t.Fatal(only, err)
	}
	for _, raw := range []string{
		providerOutputFrames(start, `{"type":"response.completed","response":{"status":"completed","output":[]}}`),
		providerOutputFrames(start, `{"type":"response.function_call_arguments.done","item_id":"fc","arguments":"{\"a\":1,\"a\":2}"}`, `{"type":"response.completed","response":{"status":"completed","output":[]}}`),
		providerOutputFrames(start, start, fragment, closeArgs, finish),
		providerOutputFrames(start, fragment, closeArgs, strings.Replace(finish, `"call_id":"c"`, `"call_id":"other"`, 1)),
		providerOutputFrames(start, fragment, closeArgs, strings.Replace(finish, `"arguments":"{}"`, `"arguments":"{\"n\":1}"`, 1)),
		providerOutputFrames(start, fragment, closeArgs),
		providerOutputFrames(fragment, finish),
	} {
		if out, err := runProviderOutput(t, raw, false, true); err == nil || strings.Contains(out, "[DONE]") || strings.Contains(out, `"finish_reason":"tool_calls"`) {
			t.Errorf("tool conflict or EOF reported as success: %s", out)
		}
	}
}

func TestProviderOutputDoneOnly(t *testing.T) {
	const done = `{"type":"response.output_item.done","output_index":0,"item":{"id":"m1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"declined"}]}}`
	const end = `{"type":"response.completed","response":{"status":"completed","output":[]}}`
	body := providerOutputFrames(done, end)
	for _, stream := range []bool{false, true} {
		got, err := runProviderOutput(t, body, false, stream)
		if err != nil || strings.Count(got, `"refusal":"declined"`) != 1 {
			t.Errorf("stream %t missing done-only refusal %v", stream, err)
		}
	}
}

func TestProviderOutputInvalidChat(t *testing.T) {
	badTool := `{"choices":[{"message":{"tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{"}}]},"finish_reason":"tool_calls"}]}`
	if got, err := runProviderOutput(t, badTool, true, true); err == nil || strings.Contains(got, "arguments.done") || strings.Contains(got, "output_item.done") {
		t.Errorf("invalid tool finalized: %s", got)
	}
	for _, raw := range []string{
		`{"choices":[{"message":{"tool_calls":[{"type":"function","id":"a","function":{"name":"f","arguments":"{}"}},{"type":"function","id":"b","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"choices":[{"message":{"content":"a","content":"b"},"finish_reason":"stop"}]}`,
		`{"choices":[{"message":{"content":"x"},"finish_reason":"unknown"}]}`,
		`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"},{"message":{"content":"y"},"finish_reason":"stop"}]}`,
		`{"choices":[{"message":{"tool_calls":[{"type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
		providerOutputFrames(`{"choices":[{"delta":{"content":"x"}}]}`, "[DONE]", `{"choices":[{"delta":{},"finish_reason":"stop"}]}`),
		providerOutputFrames(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","function":{"name":"f","arguments":"{"}}]}}]}`, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"other","function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`, "[DONE]"),
	} {
		if got, err := runProviderOutput(t, raw, true, true); err == nil || strings.Contains(got, `"response.completed"`) {
			t.Errorf("invalid chat reported as success: %s", got)
		}
	}
}

func TestProviderOutputNoReplay(t *testing.T) {
	f := newProviderFixture(t)
	_, r := f.add(t, providerCases[1])
	hits := 0
	f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
		hits++
		return providerResponse(200, "text/event-stream", providerOutputFrames(`{"type":"response.output_text.delta","delta":"partial"}`)), nil
	})
	c, w := providerContext(t.Context(), f.key, `{"model":"`+r.Alias+`","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	f.h.ChatCompletions(c)
	if hits != 1 || strings.Count(w.Body.String(), "provider_stream_break") != 1 || strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatal(hits, w.Body.String())
	}
}

func TestProviderOutputAggregateParity(t *testing.T) {
	const start = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"c","name":"f","arguments":""}}`
	const fragment = `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc","delta":"{"}`
	const item = `{"type":"function_call","id":"fc","call_id":"c","name":"f","status":"incomplete","arguments":"{"}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":` + item + `}`
	const partial = `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[` + item + `]}}`
	const completed = `{"type":"response.completed","response":{"status":"completed","output":[]}}`
	const refusal = `{"type":"response.refusal.delta","delta":"declined"}`
	for _, stream := range []bool{false, true} {
		for _, bad := range []string{
			providerOutputFrames(start, completed),
			providerOutputFrames(start, fragment, done, completed),
			providerOutputFrames(`{"type":"response.output_item.done","item":{"type":"message","status":"failed","content":[]}}`, completed),
			providerOutputFrames(refusal, strings.Replace(completed, `[]`, `[{"type":"message","content":[{"type":"refusal","refusal":"different"}]}]`, 1)),
		} {
			if out, err := runProviderOutput(t, bad, false, stream); err == nil || strings.Contains(out, "[DONE]") || !stream && out != "" {
				t.Errorf("invalid stream accepted (%t): %s", stream, out)
			}
		}
		if out, err := runProviderOutput(t, providerOutputFrames(refusal, completed), false, stream); err != nil || strings.Count(out, `"refusal":"declined"`) != 1 {
			t.Errorf("lost refusal (%t): %s %v", stream, out, err)
		}
		if out, err := runProviderOutput(t, providerOutputFrames(start, fragment, done, partial), false, stream); err != nil || strings.Count(out, `"finish_reason":"length"`) != 1 || strings.Count(out, `"arguments":"{"`) != 1 {
			t.Errorf("lost partial call (%t): %s %v", stream, out, err)
		}
	}
}

func TestProviderOutputOmittedSnapshot(t *testing.T) {
	const item = `{"type":"response.output_item.done","item":{"type":"message","id":"m1","content":[{"type":"output_text","text":"complete"}]}}`
	const end = `{"type":"response.completed","response":{"id":"response_a","status":"completed"}}`
	const start = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"lookup","call_id":"a","id":"fc","arguments":""}}`
	const args = `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc","arguments":"{}"}`
	const empty = `{"type":"response.completed","response":{"status":"completed","output":[]}}`
	out, err := runProviderOutput(t, providerOutputFrames(item, end), false, false)
	if err != nil || gjson.Get(out, "choices.0.message.content").Str != "complete" {
		t.Fatalf("lost item from abbreviated terminal: %v", err)
	}
	if _, err = runProviderOutput(t, providerOutputFrames(item, strings.Replace(end, `"status"`, `"output":{},"status"`, 1)), false, false); err == nil {
		t.Fatal("invalid output type accepted")
	}
	for _, stream := range []bool{false, true} {
		out, err = runProviderOutput(t, providerOutputFrames(start, args, empty), false, stream)
		if err != nil || strings.Count(out, `"arguments":"{}"`) != 1 || !strings.Contains(out, `"finish_reason":"tool_calls"`) {
			t.Errorf("stream=%t lost final arguments: %v", stream, err)
		}
		if _, err = runProviderOutput(t, providerOutputFrames(start, `{"type":"response.function_call_arguments.delta","item_id":"fc","delta":"{}"}`, empty), false, stream); err == nil {
			t.Errorf("stream=%t accepted unconfirmed tool", stream)
		}
	}
}

func TestProviderOutputParallelPolicy(t *testing.T) {
	const payload = `{"status":"completed","output":[{"type":"function_call","call_id":"a","name":"f","arguments":"{}"},{"type":"function_call","call_id":"b","name":"g","arguments":"{}"}]}`
	const terminal = `{"type":"response.completed","response":` + payload + `}`
	for _, allow := range []bool{false, true} {
		for _, mode := range []string{"json", "aggregate", "stream"} {
			kind, data := "application/json", payload
			if mode != "json" {
				kind, data = "text/event-stream", providerOutputFrames(terminal)
			}
			c, w := providerContext(t.Context(), &database.APIKeyRow{}, "")
			r := providerResponse(200, kind, data)
			q := providerRequest{chat: true, alias: "provider/test"}
			q.needs.Parallel = allow
			err := writeProviderResponse(c, r, q, mode == "stream")
			r.Body.Close()
			if (err == nil) != allow || !allow && w.Body.Len() != 0 || allow && (!strings.Contains(w.Body.String(), `"id":"a"`) || !strings.Contains(w.Body.String(), `"id":"b"`)) {
				t.Errorf("allow=%v mode=%s err=%v", allow, mode, err)
			}
		}
	}
}

func TestProviderOutputRejectContradictions(t *testing.T) {
	const created = `{"type":"response.created","response":{"id":"r1","status":"in_progress"}}`
	const end = `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[]}}`
	const start = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"c","name":"f","arguments":""}}`
	const argument = `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc","call_id":"c","delta":"{}"}`
	const call = `{"type":"function_call","status":"completed","id":"fc","call_id":"c","name":"f","arguments":"{}"}`
	const completed = `{"type":"response.completed","response":{"status":"completed","output":[` + call + `]}}`
	const first = `{"id":"chat_a","choices":[{"delta":{"content":"a"}}]}`
	const stop = `{"id":"chat_a","choices":[{"delta":{},"finish_reason":"stop"}]}`
	const repeated = `{"type":"response.output_text.delta","item_id":"m","content_index":0,"delta":"abc"}`
	for _, tc := range []struct {
		name, raw string
		chat      bool
	}{
		{"response_id", providerOutputFrames(created, strings.Replace(end, "r1", "r2", 1)), false},
		{"response_delta_id", providerOutputFrames(created, `{"type":"response.output_text.delta","response_id":"r2","delta":"x"}`, end), false},
		{"chat_id", providerOutputFrames(first, strings.Replace(stop, "chat_a", "chat_b", 1)), true},
		{"chat_model", providerOutputFrames(strings.Replace(first, `"id":`, `"model":"alpha","id":`, 1), strings.Replace(stop, `"id":`, `"model":"beta","id":`, 1)), true},
		{"response_model", providerOutputFrames(strings.Replace(created, `"id":`, `"model":"alpha","id":`, 1), strings.Replace(end, `"id":`, `"model":"beta","id":`, 1)), false},
		{"message_index", providerOutputFrames(`{"type":"response.output_text.delta","item_id":"m","output_index":0,"delta":"p"}`, `{"type":"response.output_text.done","item_id":"n","output_index":0,"text":"part"}`, end), false},
		{"duplicate_item_id", providerOutputFrames(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"m1","content":[]},{"type":"message","id":"m1","content":[]}]}}`), false},
		{"chat_tail_id", providerOutputFrames(first, stop, `{"id":"chat_b","choices":[],"usage":{"prompt_tokens":100}}`), true},
		{"response_sse_error", providerOutputFrames(created) + "event: error\n" + providerOutputFrames(end), false},
		{"chat_sse_error", providerOutputFrames(first) + "event: error\n" + providerOutputFrames(stop), true},
		{"response_cancelled", providerOutputFrames(created, `{"type":"response.cancelled"}`, end), false},
		{"response_hidden_error", providerOutputFrames(created, `{"type":"response.in_progress","response":{"status":"failed"}}`, end), false},
		{"tool_call_item_swapped", providerOutputFrames(start, strings.Replace(argument, `"item_id":"fc","call_id":"c"`, `"item_id":"c","call_id":"fc"`, 1), completed), false},
		{"tool_index_change", providerOutputFrames(start, strings.Replace(argument, `"output_index":0`, `"output_index":1`, 1), completed), false},
		{"tool_negative_index", providerOutputFrames(strings.Replace(start, `"output_index":0`, `"output_index":-1`, 1), completed), false},
		{"tool_item_change", providerOutputFrames(start, argument, strings.Replace(completed, `"id":"fc"`, `"id":"other"`, 1)), false},
		{"text_done", providerOutputFrames(repeated, `{"type":"response.output_text.done","item_id":"m","content_index":0,"text":"other"}`, end), false},
		{"refusal_bad_type", providerOutputFrames(`{"type":"response.refusal.done","refusal":42}`, end), false},
		{"tool_completed_on_partial", providerOutputFrames(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","call_id":"c","name":"f","status":"completed","arguments":"{\"a\":1,\"a\":2}"}]}}`), false},
		{"mixed_payload", providerOutputFrames(`{"type":"response.output_item.added","item":{"type":"web_search_call"}}`, end), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				out, err := runProviderOutput(t, tc.raw, tc.chat, stream)
				if err == nil || strings.Contains(out, "[DONE]") || strings.Contains(out, `"response.completed"`) || !stream && out != "" {
					t.Errorf("accepted inconsistent upstream stream=%v", stream)
				}
			}
		})
	}
}

func TestProviderOutputDoneFields(t *testing.T) {
	const end = `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[]}}`
	for _, tc := range []struct {
		name, field string
		parts       []string
	}{
		{"partial_text", "content", []string{`{"type":"response.output_text.delta","delta":"p"}`, `{"type":"response.output_text.done","text":"part"}`}},
		{"summary", "reasoning_content", []string{`{"type":"response.reasoning_summary_text.done","text":"part"}`}},
		{"reasoning", "reasoning_content", []string{`{"type":"response.reasoning_text.done","text":"part"}`}},
		{"refusal", "refusal", []string{`{"type":"response.content_part.done","part":{"type":"refusal","refusal":"part"}}`}},
		{"part", "content", []string{`{"type":"response.content_part.done","part":{"type":"output_text","text":"part"}}`}},
		{"parts", "content", []string{`{"type":"response.output_text.done","item_id":"m","content_index":0,"text":"pa"}`, `{"type":"response.content_part.done","item_id":"m","content_index":0,"part":{"type":"output_text","text":"pa"}}`, `{"type":"response.output_text.done","item_id":"m","content_index":1,"text":"rt"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				out, err := runProviderOutput(t, providerOutputFrames(append(tc.parts, end)...), false, stream)
				got := gjson.Get(out, "choices.0.message."+tc.field).Str
				if stream {
					got = ""
					for _, line := range strings.Split(out, "\n") {
						got += gjson.Get(strings.TrimPrefix(line, "data: "), "choices.0.delta."+tc.field).Str
					}
				}
				if err != nil || got != "part" {
					t.Errorf("stream=%v got %q %v", stream, got, err)
				}
			}
		})
	}
}
