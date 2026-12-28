package proxy

import (
	"strings"
	"testing"

	"github.com/codex2api/database"
)

// Observe the same body the production response writer sees. Reading a frame
// is not enough to accept its identity, terminal status or pricing evidence.
func TestProviderMeterValidatedTerminal(t *testing.T) {
	const created = `{"type":"response.created","response":{"id":"r1","model":"reported","status":"in_progress","usage":{"input_tokens":9}}}`
	const complete = `{"type":"response.completed","response":{"id":"r1","model":"reported","status":"completed","output":[],"usage":{"input_tokens":30,"output_tokens":7}}}`
	const failure = `{"type":"response.failed","response":{"id":"r1","model":"reported","status":"failed","usage":{"input_tokens":11}}}`
	const chat = `{"id":"c1","model":"reported","choices":[{"index":0,"delta":{"content":"a"},"finish_reason":"stop"}],"usage":null}`
	const tail = `{"id":"c1","model":"reported","choices":[],"usage":{"prompt_tokens":30,"completion_tokens":7}}`
	const broken = `{"type":"response.output_text.delta","response_id":"r1","delta":"a"}`
	const deltaConflict = `{"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"b"}]}],"usage":{"input_tokens":400}}}`
	for _, tc := range []struct {
		name, protocol, raw, result string
		in, out                     int64
		reported                    bool
	}{
		{"responses", "responses", providerOutputFrames(created, complete), "completed", 30, 7, true},
		{"upstream-failure", "responses", providerOutputFrames(created, failure), "failed", 11, 0, true},
		{"foreign-id", "responses", providerOutputFrames(created, strings.Replace(complete, "r1", "r2", 1)), "interrupted", 9, 0, false},
		{"foreign-model", "responses", providerOutputFrames(created, strings.Replace(complete, "reported", "other", 1)), "interrupted", 9, 0, false},
		{"foreign-event", "responses", providerOutputFrames(created) + "event: error\n" + providerOutputFrames(complete), "interrupted", 9, 0, false},
		{"conflicting-content", "responses", providerOutputFrames(created, broken, deltaConflict), "interrupted", 9, 0, false},
		{"chat", "chat", providerOutputFrames(chat, tail, "[DONE]"), "completed", 30, 7, true},
		{"foreign-tail", "chat", providerOutputFrames(chat, strings.Replace(tail, "c1", "c2", 1), "[DONE]"), "interrupted", 0, 0, false},
		{"foreign-tail-model", "chat", providerOutputFrames(chat, strings.Replace(tail, "reported", "other", 1), "[DONE]"), "interrupted", 0, 0, false},
		{"no-tail", "chat", providerOutputFrames(chat, "[DONE]"), "completed", 0, 0, true},
	} {
		for _, stream := range []bool{false, true} {
			mode := "aggregate"
			if stream {
				mode = "stream"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				var captured quotaCapture
				obs := captured.observer(t, nil)
				send := &QuotaSend{observer: obs, attempt: database.QuotaAttempt{ID: "a", Protocol: tc.protocol, Model: "target"}}
				resp := providerResponse(200, "text/event-stream", tc.raw)
				send.response(resp, nil)
				if tc.protocol == "chat" {
					adaptGrokProtocolResponse(resp, GrokProtocolResponses, GrokProtocolChatCompletions, "target", true, nil)
				}
				c, w := providerContext(t.Context(), &database.APIKeyRow{}, "")
				err := writeProviderResponse(c, resp, providerRequest{chat: tc.protocol == "responses", alias: "alias"}, stream)
				resp.Body.Close()
				send.ObserveEvent([]byte(complete))
				obs.Close()
				if (err == nil) != (tc.result == "completed") || len(captured.ends) != 1 {
					t.Fatalf("err=%v completions=%d", err, len(captured.ends))
				}
				if err != nil && (strings.Contains(w.Body.String(), "[DONE]") || !stream && w.Body.Len() != 0) {
					t.Fatal("invalid terminal committed")
				}
				end := captured.ends[0]
				u := end.Usage
				if end.Outcome != "possible" || end.Result != tc.result || end.InputTokens != tc.in || end.OutputTokens != tc.out || u == nil || !u.Valid() || u.Protocol != tc.protocol || u.ModelReported != tc.reported || tc.reported && end.Model != "reported" {
					t.Fatalf("result=%s model=%s usage=%+v", end.Result, end.Model, u)
				}
				if u.Total.State != "missing" || u.Reasoning.State != "missing" || u.Cached.State != "missing" || tc.in == 0 && u.Input.State != "missing" || tc.out == 0 && u.Output.State != "missing" {
					t.Fatalf("projection became evidence: %+v", u)
				}
			})
		}
	}
}
