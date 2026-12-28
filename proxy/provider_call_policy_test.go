package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestProviderTurnCallPolicy(t *testing.T) {
	const lookup = `{"name":"lookup","arguments":"{}"}`
	const call = `{"type":"function_call","id":"fc","call_id":"c","name":"lookup","arguments":"{}"}`
	for _, incomingChat := range []bool{false, true} {
		p := providerCases[5]
		if incomingChat {
			p = providerCases[1]
		}
		f := newProviderFixture(t)
		_, route := f.add(t, p)
		for _, stream := range []bool{false, true} {
			for _, mode := range []string{"undeclared", "none", "wrong-choice", "reuse-id", "valid"} {
				t.Run(fmt.Sprintf("%s/%t/%s", p.platform, stream, mode), func(t *testing.T) {
					input := `"input":"hi"`
					tools := `"tools":[{"type":"function","name":"lookup"},{"type":"function","name":"other"}]`
					choice := `"tool_choice":{"type":"function","name":"other"}`

					if incomingChat {
						input = `"messages":[{"role":"user","content":"hi"}]`
						tools = `"tools":[{"type":"function","function":{"name":"lookup"}},{"type":"function","function":{"name":"other"}}]`
						choice = `"tool_choice":{"type":"function","function":{"name":"other"}}`
					}
					switch mode {
					case "undeclared":
						tools = ""
					case "none":
						tools += `,"tool_choice":"none"`
					case "wrong-choice":
						tools += "," + choice
					case "reuse-id":
						input = `"input":[{"type":"function_call","name":"lookup","call_id":"c","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"result"}]`
						if incomingChat {
							input = `"messages":[{"role":"assistant","tool_calls":[{"type":"function","function":` + lookup + `,"id":"c"}]},{"role":"tool","tool_call_id":"c","content":"result"}]`
						}
					case "valid":
						tools += "," + strings.ReplaceAll(choice, "other", "lookup")
					}
					if tools != "" {
						input += "," + tools
					}
					hits := 0
					f.h.providerLab.transport = mockProvider(func(req *http.Request) (*http.Response, error) {
						hits++
						req.Body.Close()
						if !incomingChat {
							return providerResponse(200, "application/json", `{"choices":[{"message":{"tool_calls":[{"id":"c","function":`+lookup+`,"type":"function"}]},"finish_reason":"tool_calls"}]}`), nil
						}
						raw := `{"id":"r","status":"completed","output":[` + call + `]}`
						if stream {
							start := `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc","call_id":"c","name":"lookup","type":"function_call","arguments":""}}`
							return providerResponse(200, "text/event-stream", providerOutputFrames(start, `{"type":"response.completed","response":`+raw+`}`)), nil
						}
						return providerResponse(200, "application/json", raw), nil
					})
					c, w := providerContext(t.Context(), f.key, fmt.Sprintf(`{"model":%q,"stream":%t,%s}`, route.Alias, stream, input))
					if incomingChat {
						f.h.ChatCompletions(c)
					} else {
						f.h.Responses(c)
					}
					result := w.Body.String()
					valid := mode == "valid"
					if hits != 1 || strings.Contains(result, `"lookup"`) != valid || !valid && (strings.Contains(result, "[DONE]") || strings.Contains(result, "response.completed")) || valid && w.Code != 200 {
						t.Fatalf("sends=%d status=%d tool=%t", hits, w.Code, strings.Contains(result, `"lookup"`))
					}
				})
			}
		}
	}
}
