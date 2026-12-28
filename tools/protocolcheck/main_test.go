package main

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

func TestLocalContract(t *testing.T) {
	if err := run("", "", false); err != nil {
		t.Fatal(err)
	}
}

func TestCorpus(t *testing.T) {
	ids := map[string]bool{}
	counts := map[string]int{}
	for _, s := range samples() {
		if s.ID == "" || ids[s.ID] || s.note == "" {
			t.Fatalf("bad case %q", s.ID)
		}
		ids[s.ID] = true
		counts[s.From+"/"+s.Kind]++
		if s.Kind == "sse" {
			if s.Body != "" || len(s.Frames) == 0 {
				t.Fatal(s.ID)
			}
			for _, f := range s.Frames {
				if f != "[DONE]" && !json.Valid([]byte(f)) {
					t.Fatal(s.ID)
				}
			}
		} else if !json.Valid([]byte(s.Body)) || len(s.Frames) != 0 {
			t.Fatal(s.ID)
		}
		if s.Kind == "request" && s.want != nil {
			if why := check(s, observation{Outputs: []json.RawMessage{json.RawMessage(s.Body)}}); why == "" {
				t.Fatalf("%s source payload treated as converted", s.ID)
			}
		}
	}
	want := map[string]int{}
	for _, d := range []string{"responses", "chat"} {
		want[d+"/sse"] = 6
		want[d+"/request"] = 11
		want[d+"/json"] = 5
	}
	if !maps.Equal(counts, want) {
		t.Fatalf("incomplete corpus: %v", counts)
	}
}

func TestStreamProjection(t *testing.T) {
	const a = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"one","function":{"name":"f","arguments":"{"}}]}}]}`
	const b = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"one","function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`
	tc := sample{Kind: "sse", From: "responses", want: facts{"terminals": "1", "call": "one:f:{}", "finish": "tool_calls"}}
	obs := func(frames ...string) observation {
		r := observation{}
		for _, v := range frames {
			r.Outputs = append(r.Outputs, json.RawMessage(v))
		}
		return r
	}
	const marker = `"[DONE]"`
	good := obs(a, b, marker)
	if reason := check(tc, good); reason != "" {
		t.Fatal(reason)
	}
	for _, r := range []observation{obs(a, marker), obs(a, b, b, marker), obs(a, strings.Replace(b, "one", "two", 1), marker), obs(a, strings.Replace(b, `"index":0`, `"index":1`, 1), marker)} {
		if check(tc, r) == "" {
			t.Fatal("accepted invalid stream")
		}
	}
	tc.want = nil
	good = obs(a, b)
	good.Rejected = true
	good.Diagnostics = []string{"interrupted"}
	if check(tc, good) == "" {
		t.Fatal("completed and rejected the same stream")
	}
	if check(tc, observation{Rejected: true}) == "" {
		t.Fatal("missing diagnosis")
	}
	if usageFacts(parse(`{"completion_tokens_details":{"reasoning_tokens":0}}`), true) == usageFacts(nil, true) {
		t.Fatal("missing usage treated as zero")
	}
}

func TestProjectionRejectsHiddenProtocolChanges(t *testing.T) {
	mk := func(frames ...string) observation {
		var r observation
		for _, frame := range frames {
			r.Outputs = append(r.Outputs, json.RawMessage(frame))
		}
		return r
	}
	request := sample{Kind: "request", From: "chat", want: facts{"history": "user:Q", "limit": "256"}}
	resp := sample{Kind: "sse", From: "chat", want: facts{"terminals": "1", "finish": "stop", "text": "A"}}
	chat := sample{Kind: "sse", From: "responses", want: resp.want}
	const terminal = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"A"}]}]}}`
	const end = `{"choices":[{"delta":{},"finish_reason":"stop"}]}`
	const delta = `{"choices":[{"delta":{"content":"A"}}]}`
	const marker = `"[DONE]"`
	for _, test := range []struct {
		name string
		tc   sample
		r    observation
	}{
		{"duplicate_target", request, mk(`{"model":"mini","input":"Q","max_output_tokens":1,"max_output_tokens":256}`)},
		{"response_after_terminal", resp, mk(terminal, `{"type":"response.output_text.delta","delta":"A"}`)},
		{"chat_after_terminal", chat, mk(end, delta, marker)},
		{"chat_early_marker", chat, mk(marker, delta, end)},
		{"chat_duplicate_marker", chat, mk(delta, end, marker, marker)},
		{"chat_missing_marker", chat, mk(delta, end)},
		{"chat_extra_choice", chat, mk(`{"choices":[{"delta":{"content":"A"}},{"delta":{}}]}`, end, marker)},
		{"chat_wrong_index", chat, mk(`{"choices":[{"index":2,"delta":{"content":"A"}}]}`, end, marker)},
		{"chat_usage_conflict", sample{Kind: "sse", From: "responses", want: facts{"text": "A", "finish": "stop", "terminals": "1", "usage": "2/?/?/?/?"}}, mk(delta, `{"usage":{"prompt_tokens":1},"choices":[{"delta":{},"finish_reason":"stop"}]}`, `{"usage":{"prompt_tokens":2},"choices":[]}`, marker)},
		{"rejected_but_signaled_done", sample{Kind: "sse", From: "responses"}, observation{Rejected: true, Diagnostics: []string{"EOF"}, Outputs: mk(marker).Outputs}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if check(test.tc, test.r) == "" {
				t.Fatal("projection missed violation")
			}
		})
	}
	if why := check(chat, mk(delta, end, marker)); why != "" {
		t.Fatal(why)
	}
}
