package proxy

import (
	"sync"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
	"github.com/tidwall/gjson"
)

func TestQuotaUsageAmbiguousEnvelopes(t *testing.T) {
	var events quotaCapture
	o := events.observer(t, nil)
	send := func(protocol string) *QuotaSend {
		return &QuotaSend{observer: o, attempt: database.QuotaAttempt{Protocol: protocol, ID: protocol}}
	}
	send("responses").observeJSON([]byte(`{"model":"m","usage":{"input_tokens":0},"usage":{"input_tokens":1000}}`))
	send("responses").ObserveEvent([]byte(`{"type":"response.completed","response":{"model":"m","usage":{"input_tokens":0}},"response":{"model":"m","usage":{"input_tokens":1000}}}`))
	send("responses").ObserveEvent([]byte(`{"type":"response.done","response":{"model":"m","usage":{"input_tokens":0}},"usage":{"input_tokens":1000}}`))
	q := send("chat")
	q.observeNativeChat(gjson.Parse(`{"model":"m","usage":{"prompt_tokens":0},"usage":{"prompt_tokens":1000}}`))
	q.Interrupted()
	send("responses").observeJSON([]byte(`{"model":"cheap","model":"expensive","usage":{"input_tokens":10}}`))
	q = send("messages")
	q.observeNativeMessages(gjson.Parse(`{"type":"message_start","message":{"model":"m","usage":{"input_tokens":19}}}`))
	q.observeNativeMessages(gjson.Parse(`{"type":"content_block_delta","usage":{"input_tokens":900}}`))
	q.observeNativeMessages(gjson.Parse(`{"type":"message_delta","usage":{"output_tokens":4}}`))
	q.Interrupted()
	o.Close()
	if len(events.ends) != 6 {
		t.Fatal(len(events.ends))
	}
	for i, c := range events.ends[:4] {
		if c.Usage.Input.State != "conflict" {
			t.Errorf("ambiguous container %d: %+v", i, c.Usage)
		}
	}
	if events.ends[4].Usage.ModelReported || events.ends[5].InputTokens != 19 {
		t.Fatal("duplicate model or unrelated Messages event trusted")
	}
}

func TestQuotaUsageAliasScope(t *testing.T) {
	scope := auth.QuotaCacheAlias{Platform: "deepseek", Model: "mini", Protocol: "responses", ResourceVersion: 7, Field: "prompt_cache_hit_tokens"}
	var ends []database.QuotaCompletion
	aliases := []auth.QuotaCacheAlias{scope}
	o := auth.NewQuotaObserver(nil, auth.QuotaOptions{CacheAliases: aliases, OnFinish: func(c database.QuotaCompletion) { ends = append(ends, c) }})
	aliases[0].Field = "bad"
	for _, name := range []string{"http", "sse", "ws", "collision", "platform", "protocol", "version", "model", "legacy", "absent", "field", "target"} {
		a := database.QuotaAttempt{ID: name, Protocol: scope.Protocol, Model: scope.Model, ResourceVersion: 7, Ref: database.QuotaRef{Source: "provider", Platform: scope.Platform}}
		model, field, extra := `"model":"mini",`, scope.Field, ""
		switch name {
		case "platform":
			a.Ref.Platform = "openai"
		case "protocol":
			a.Protocol = "chat"
		case "version":
			a.ResourceVersion++
		case "model":
			model = `"model":"other",`
		case "target":
			a.Model = "other"
		case "legacy":
			a.Ref.Source = "legacy"
		case "absent":
			model = ""
		case "field":
			field = "cache_read_input_tokens"
		case "collision":
			extra = `,"input_tokens_details":{"cached_tokens":0}`
		}
		q := &QuotaSend{observer: o, attempt: a}
		raw := `{` + model + `"usage":{"input_tokens":1000,"output_tokens":100,"` + field + `":800` + extra + `}}`
		switch name {
		case "ws":
			q.ObserveEvent([]byte(`{"type":"response.completed","response":` + raw + `}`))
		case "sse":
			q.observeSSE("response.completed", []byte(`{"response":`+raw+`}`))
		default:
			q.observeJSON([]byte(raw))
		}
	}
	o.Close()
	if len(ends) != 12 {
		t.Fatal(len(ends))
	}
	for _, c := range ends {
		got := c.Usage.Cached
		switch c.ID {
		case "http", "sse", "ws":
			if got.State != "known" || got.Value != 800 || got.Source != scope.Field || c.InputTokens-got.Value != 200 {
				t.Errorf("%s %+v", c.ID, got)
			}
		case "collision":
			if got.State != "conflict" {
				t.Fatal(got)
			}
		default:
			if got.State != "missing" {
				t.Errorf("%s leaked verification %+v", c.ID, got)
			}
		}
	}
}

func TestQuotaUsageSnapshots(t *testing.T) {
	var c quotaCapture
	o := c.observer(t, nil)
	send := func(id, protocol string) *QuotaSend {
		return &QuotaSend{observer: o, attempt: database.QuotaAttempt{ID: id, Protocol: protocol}}
	}
	q := send("ws", "responses")
	frame := []byte(`{"type":"response.in_progress","sequence_number":4,"response":{"model":"mini","usage":{"input_tokens":1000,"cached_tokens":800,"output_tokens":10}}}`)
	q.ObserveEvent(frame)
	q.ObserveEvent(frame)
	q.ObserveEvent([]byte(`{"type":"response.usage","sequence_number":3,"usage":{"input_tokens":9}}`))
	q.ObserveEvent([]byte(`{"type":"response.usage","sequence_number":5,"usage":{"output_tokens":0}}`))
	q.ObserveEvent([]byte(`{"type":"response.completed","sequence_number":4,"response":{"usage":{"output_tokens":50}}}`))
	q.ObserveEvent([]byte(`{"type":"response.failed"}`))
	q.Interrupted()
	chat := send("chat", "chat")
	chat.ObserveEvent([]byte(`{"model":"mini","choices":[{"delta":{},"finish_reason":"stop"}],"usage":null}`))
	chat.ObserveEvent([]byte(`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":7}}`))
	chat.ObserveEvent([]byte("[DONE]"))
	q = send("model", "responses")
	q.ObserveEvent(frame)
	q.ObserveEvent([]byte(`{"type":"response.completed","response":{"model":42}}`))
	q = send("invalid", "responses")
	q.observeJSON([]byte(`{"usage":{"input_tokens":10,"output_tokens":6,"reasoning_tokens":7,"total_tokens":17}}`))
	q = send("race", "responses")
	q.ObserveEvent(frame)
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(q.Interrupted)
		wg.Go(func() { q.ObserveEvent([]byte(`{"type":"response.completed"}`)) })
	}
	wg.Wait()
	o.Close()
	if len(c.ends) != 5 {
		t.Fatal(len(c.ends))
	}
	if v := c.ends[0]; v.Result != "completed" || v.InputTokens != 1000 || v.CachedTokens != 800 || v.OutputTokens != 0 || v.Usage.Output.State != "known" {
		t.Fatal(v)
	}
	if v := c.ends[1]; v.Result != "completed" || v.InputTokens != 12 || v.OutputTokens != 7 || !v.Usage.ModelReported {
		t.Fatal(v)
	}
	if c.ends[2].Usage.ModelReported {
		t.Fatal("bad model inherited earlier identity")
	}
	if u := c.ends[3].Usage; u.Reasoning.State != "invalid" || u.Total.State != "conflict" {
		t.Fatal(u)
	}
	if v := c.ends[4]; v.InputTokens != 1000 || v.CachedTokens != 800 || v.OutputTokens != 10 {
		t.Fatal(v)
	}
}

func TestQuotaUsageSequencedDeltas(t *testing.T) {
	var c quotaCapture
	o := c.observer(t, nil)
	for _, name := range []string{"ok", "gap", "no-seq", "overflow"} {
		q := &QuotaSend{observer: o, attempt: database.QuotaAttempt{ID: name, Protocol: "responses"}}
		add := func(seq, n string) {
			q.record(usageFrame{delta: true, sequence: gjson.Parse(seq), usage: gjson.Parse(`{"output_tokens":` + n + `}`)}, "", "")
		}
		add("1", "8")
		add("1", "8")
		switch name {
		case "ok":
			add("2", "4")
			add("1", "8")
		case "gap":
			add("3", "4")
		case "no-seq":
			add("", "4")
		case "overflow":
			add("2", "9223372036854775807")
		}
		q.Interrupted()
	}
	o.Close()
	if len(c.ends) != 4 {
		t.Fatal(len(c.ends))
	}
	for _, end := range c.ends {
		if end.ID == "ok" {
			if end.OutputTokens != 12 || end.Usage.Output.State != "known" {
				t.Fatal(end)
			}
		} else if end.OutputTokens != 0 || end.Usage.Output.State != "invalid" {
			t.Fatal(end)
		}
	}
}

func TestQuotaUsageEvidence(t *testing.T) {
	var events quotaCapture
	o := events.observer(t, nil)
	tests := []struct {
		name, fields, state string
		value               int64
	}{
		{"standard", `"input_tokens_details":{"cached_tokens":800}`, "known", 800},
		{"alias not verified", `"prompt_cache_hit_tokens":800`, "missing", 0},
		{"omitted", `"total_tokens":1100`, "missing", 0},
		{"zero", `"input_tokens_details":{"cached_tokens":0}`, "known", 0},
		{"null", `"input_tokens_details":{"cached_tokens":null}`, "invalid", 0},
		{"negative", `"cached_tokens":-1`, "invalid", 0},
		{"overflow", `"cached_tokens":9223372036854775808`, "invalid", 0},
		{"more than input", `"cached_tokens":1001`, "invalid", 0},
		{"fraction", `"cached_tokens":1.01`, "invalid", 0},
		{"invalid type", `"cached_tokens":"7"`, "invalid", 0},
		{"multiple", `"input_tokens_details":{"cached_tokens":0},"cached_tokens":12`, "conflict", 0},
		{"duplicate", `"cached_tokens":40,"cached_tokens":30`, "conflict", 0},
	}
	for _, tc := range tests {
		q := &QuotaSend{observer: o, attempt: database.QuotaAttempt{ID: tc.name, Protocol: "responses"}}
		q.observeJSON([]byte(`{"model":"test","usage":{"input_tokens":1000,"output_tokens":100,"output_tokens_details":{"reasoning_tokens":33},` + tc.fields + `}}`))
	}
	o.Close()
	if len(events.ends) != len(tests) {
		t.Fatal(len(events.ends))
	}
	for i, c := range events.ends {
		tc := tests[i]
		if u := c.Usage; u == nil || !u.Valid() || !u.ModelReported || u.Cached.State != tc.state || u.Cached.Value != tc.value || c.CachedTokens != tc.value || c.InputTokens != 1000 || c.OutputTokens != 100 || c.ReasoningTokens != 33 {
			t.Errorf("%s: got %+v", tc.name, u)
		}
	}
}
