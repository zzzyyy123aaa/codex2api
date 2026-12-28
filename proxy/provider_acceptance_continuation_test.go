package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/codex2api/auth"
	"github.com/codex2api/database"
)

// D11: carry only the actual public tool call and its result to a new
// session. Neither the provider response ID nor an opaque turn token travels.
func TestProviderAcceptanceContinuation(t *testing.T) {
	m := acceptanceFixture(t)
	f := newProviderFixture(t)
	indexes := []int{1, 5} // Responses and Chat respectively.
	for _, i := range indexes {
		f.add(t, providerCases[i])
	}
	history := []map[string]string{{"role": "user", "content": "seed"}}
	for turn := 1; turn <= 5; turn++ {
		row := m.Channels[indexes[(turn-1)%2]]
		id := fmt.Sprintf("call_%d", turn)
		input, err := json.Marshal(history)
		if err != nil {
			t.Fatal(err)
		}
		hits := 0
		f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
			hits++
			b := acceptanceWire(t, req, row)
			items := b.Get("input").Array()
			chat := row.Protocol == "chat"
			if chat {
				items = b.Get("messages").Array()
			}
			if b.Get("previous_response_id").Exists() || len(items) != len(history) || items[0].Get("role").Str != "user" || items[0].Get("content").Str != "seed" {
				t.Fatalf("turn %d: missing or private history", turn)
			}
			for j := 1; j < turn; j++ {
				tool, reply := items[2*j-1], items[2*j]
				callID, replyID, output := tool.Get("call_id").Str, reply.Get("call_id").Str, reply.Get("output").Str
				if chat {
					if tool.Get("role").Str != "assistant" || reply.Get("role").Str != "tool" || tool.Get("tool_calls.#").Int() != 1 {
						t.Fatal("invalid chat roles or tool count")
					}
					callID, replyID, output = tool.Get("tool_calls.0.id").Str, reply.Get("tool_call_id").Str, reply.Get("content").Str
					tool = tool.Get("tool_calls.0.function")
				} else if tool.Get("type").Str != "function_call" || reply.Get("type").Str != "function_call_output" {
					t.Fatal("invalid response item types")
				}
				if callID != fmt.Sprintf("call_%d", j) || callID != replyID || output != fmt.Sprintf("result_%d", j) || tool.Get("name").Str != "lookup" || tool.Get("arguments").Str != `{"n":1}` {
					t.Fatalf("turn %d: history pair %d lost or duplicated", turn, j)
				}
			}
			reply := matrixReply(row.Platform, true)
			defer reply.Body.Close()
			data, err := io.ReadAll(reply.Body)
			if err != nil {
				t.Fatal(err)
			}
			return providerResponse(200, "text/event-stream", strings.ReplaceAll(string(data), `"b"`, `"`+id+`"`)), nil
		})
		w := f.call(t.Context(), f.key, row.Alias, fmt.Sprintf(`"stream":true,"input":%s,"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`, input))
		out := acceptanceOutput(t, w, true)
		call := out.Get("output.0")
		if hits != 1 || out.Get("output.#").Int() != 1 || call.Get("type").Str != "function_call" || call.Get("call_id").Str != id || call.Get("name").Str != "lookup" || call.Get("arguments").Str != `{"n":1}` {
			t.Fatalf("turn %d: missing or duplicate tool", turn)
		}
		history = append(history, map[string]string{"type": "function_call", "call_id": call.Get("call_id").Str, "name": call.Get("name").Str, "arguments": call.Get("arguments").Str}, map[string]string{"type": "function_call_output", "call_id": id, "output": fmt.Sprintf("result_%d", turn)})
	}
	for _, i := range indexes {
		row := m.Channels[i]
		t.Run("committed_"+row.Platform, func(t *testing.T) {
			f := newProviderFixture(t)
			p, r := f.add(t, providerCases[i])
			// A second authorized target makes accidental same-platform replay observable.
			p.AccountID, p.Version = 0, 0
			second, err := f.h.db.SaveProviderResource(t.Context(), p, "test-secondary")
			if err != nil {
				t.Fatal(err)
			}
			backup := r.Targets[0]
			backup.AccountID = second.AccountID
			r.Targets = append(r.Targets, backup)
			if _, err = f.h.db.SaveProviderRoute(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			var ids []string
			o := auth.NewQuotaObserver(f.h.db, auth.QuotaOptions{OnStart: func(a database.QuotaAttempt) { ids = append(ids, a.ID) }})
			t.Cleanup(o.Close)
			f.h.store.SetQuotaObserver(o)
			hits := 0
			f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
				hits++
				acceptanceWire(t, req, row)
				partial := `{"type":"response.output_text.delta","delta":"partial"}`
				if row.Protocol == "chat" {
					partial = `{"choices":[{"index":0,"delta":{"content":"partial"}}]}`
				}
				return providerResponse(200, "text/event-stream", providerOutputFrames(partial)), nil
			})
			w := f.call(t.Context(), f.key, row.Alias, `"stream":true,"input":"x"`)
			o.Close()
			body := w.Body.String()
			if w.Code != 200 || hits != 1 || len(ids) != 1 || strings.Count(body, `"delta":"partial"`) != 1 || strings.Count(body, "provider_stream_break") != 1 || strings.Contains(body, "response.completed") || strings.Contains(body, "[DONE]") {
				t.Fatalf("post-commit status=%d writes=%d attempts=%d", w.Code, hits, len(ids))
			}
			a, c, err := f.h.db.QuotaAttemptByID(t.Context(), ids[0])
			if err != nil || a.Ref.AccountID != r.Targets[0].AccountID || c.Result != "interrupted" || c.Outcome != "possible" {
				t.Fatalf("wrong interruption evidence: %s/%s %v", c.Result, c.Outcome, err)
			}
		})
	}
}
