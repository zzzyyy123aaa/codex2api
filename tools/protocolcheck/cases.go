package main

import (
	"strings"
)

// Synthetic inputs only. Strings keep duplicate member names and SSE order
// intact. Expectations and editorial notes never reach either converter.
const fixtureVersion = "b1.1"

type sample struct {
	ID     string   `json:"id"`
	From   string   `json:"from"`
	Kind   string   `json:"kind"`
	Body   string   `json:"body,omitempty"`
	Frames []string `json:"frames,omitempty"`
	want   facts
	note   string
}

func samples() []sample {
	var all []sample
	req := func(id, from, raw string, want facts, note string) {
		all = append(all, sample{ID: id, From: from, Kind: "request", Body: `{"model":"mini",` + raw + `}`, want: want, note: note})
	}
	const cu = `"messages":[{"role":"user","content":"Q"}]`
	const ru = `"input":"Q"`
	const schema = `"name":"lookup","description":"D","strict":true,"parameters":{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"],"additionalProperties":false}`
	const ct = `"tools":[{"type":"function","function":{` + schema + `}}],"tool_choice":{"type":"function","function":{"name":"lookup"}},"parallel_tool_calls":false`
	const rt = `"tools":[{"type":"function",` + schema + `}],"tool_choice":{"type":"function","name":"lookup"},"parallel_tool_calls":false`
	const ch = `"messages":[{"role":"user","content":"Q"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{\"x\":1}"}}]},{"role":"tool","tool_call_id":"c1","content":"R"}]`
	const rh = `"input":[{"role":"user","content":"Q"},{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{\"x\":1}"},{"type":"function_call_output","call_id":"c1","output":"R"}]`
	for _, from := range []string{"chat", "responses"} {
		id := from[:1] + "-"
		base, hist, tools, limit := cu, ch, ct, `"max_completion_tokens":256`
		roles := `"messages":[{"role":"system","content":"S"},{"role":"developer","content":"D"},{"role":"user","content":"Q"},{"role":"assistant","content":"A"},{"role":"user","content":"U"}]`
		effort := `"reasoning_effort":"high"`
		if from == "responses" {
			base, hist, tools, limit = ru, rh, rt, `"max_output_tokens":256`
			roles = `"instructions":"S","input":[{"role":"developer","content":"D"},{"role":"user","content":"Q"},{"role":"assistant","content":"A"},{"role":"user","content":"U"}]`
			effort = `"reasoning":{"effort":"high"}`
		}
		req(id+"roles", from, roles, facts{"history": "system:S;developer:D;user:Q;assistant:A;user:U"}, "保留两种指令权限和相对顺序，instructions 映射到首条 system。")
		req(id+"tools", from, hist+","+tools, facts{"history": `user:Q;call:c1:lookup:{"x":1};result:c1:R`, "tools": canon(parse(`{` + schema + `}`)), "choice": "lookup", "parallel": "false"}, "串行调用必须保持 strict、参数约束、指定函数和调用结果归属。")
		req(id+"limit", from, base+","+limit, facts{"history": "user:Q", "limit": "256"}, "检查实际载荷中的输出上限，不推断供应商一定执行。")
		req(id+"effort", from, base+","+effort, facts{"history": "user:Q", "effort": "high"}, "仅允许已声明推理能力的目标，Chat 目标未核实。")
		if from == "responses" {
			all[len(all)-1].want = nil
		}
		req(id+"duplicate", from, base+`,"stream":true,"str\u0065am":false`, nil, "转义后重复键必须在 DTO 解码前拒绝。")
		req(id+"orphan", from, strings.Replace(hist, `"c1"`, `"other"`, 1), nil, "调用 ID 与结果不匹配，禁止补造历史。")
		req(id+"parallel", from, base+","+strings.Replace(tools, `"parallel_tool_calls":false`, `"parallel_tool_calls":true`, 1), nil, "样本目标均仅授权串行工具。")
		req(id+"parent", from, base+`,"previous_response_id":"resp_old"`, nil, "单跳没有可移植的父响应，不能靠警告丢弃引用。")
		req(id+"fraction", from, base+","+strings.Replace(limit, "256", "1.5", 1), nil, "输出上限必须为正整数。")
	}
	req("c-aliases", "chat", cu+`,"max_tokens":1,"max_completion_tokens":2`, nil, "两种输出上限互相冲突。")
	req("c-unknown", "chat", cu+`,"reasoning_effort":"invented"`, nil, "未知推理档不得转成默认高档。")
	req("r-id-reuse", "responses", strings.TrimSuffix(rh, "]")+","+`{"type":"function_call","name":"lookup","call_id":"c1","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"again"}]`, nil, "历史调用 ID 不得重用。")
	req("r-verbosity", "responses", ru+`,"text":{"verbosity":"high"}`, nil, "不支持的控制项须明确拒绝。")
	return append(all, outputs()...)
}

func outputs() []sample {
	var all []sample
	const cu = `{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100,"prompt_tokens_details":{"cached_tokens":800},"completion_tokens_details":{"reasoning_tokens":20}}`
	const ru = `{"input_tokens":1000,"output_tokens":100,"total_tokens":1100,"input_tokens_details":{"cached_tokens":800},"output_tokens_details":{"reasoning_tokens":20}}`
	const usage = "1000/800/100/20/1100"
	const call = `{"type":"function_call","id":"fc1","call_id":"c1","name":"lookup","arguments":"{\"x\":1}","status":"completed"}`
	const message = `{"id":"m1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"A"}]}`
	const refusal = `{"id":"m1","type":"message","role":"assistant","status":"completed","content":[{"type":"refusal","refusal":"no"}]}`
	const tool = `c1:lookup:{"x":1}`
	chat := func(msg, finish string) string {
		return `{"id":"chatcmpl-1","object":"chat.completion","model":"mini","created":1,"choices":[{"index":0,"message":{"role":"assistant",` + msg + `},"finish_reason":"` + finish + `"}],"usage":` + cu + `}`
	}
	resp := func(item, reason string) string {
		status := `"status":"completed"`
		if reason != "" {
			status = `"status":"incomplete","incomplete_details":{"reason":"` + reason + `"}`
		}
		return `{"id":"resp_1","object":"response","model":"mini","created_at":1,` + status + `,"output":[` + item + `],"usage":` + ru + `}`
	}
	chunk := func(delta, finish string) string {
		end := "null"
		if finish != "" {
			end = `"` + finish + `"`
		}
		return `{"id":"chatcmpl-1","object":"chat.completion.chunk","model":"mini","created":1,"choices":[{"index":0,"delta":{` + delta + `},"finish_reason":` + end + `}]}`
	}
	tail := `{"id":"chatcmpl-1","object":"chat.completion.chunk","model":"mini","created":1,"choices":[],"usage":` + cu + `}`
	created := `{"type":"response.created","response":{"id":"resp_1","object":"response","model":"mini","status":"in_progress","output":[]}}`
	terminal := func(r string) string {
		kind := "completed"
		if strings.Contains(r, "incomplete_details") {
			kind = "incomplete"
		}
		return `{"type":"response.` + kind + `","response":` + r + `}`
	}
	for _, pair := range []struct{ name, chatMsg, finish, item, reason, field, value, note string }{
		{"text", `"content":"A"`, "stop", message, "", "text", "A", "保留文本与原生五项用量。"},
		{"refusal", `"refusal":"no","content":null`, "stop", refusal, "", "refusal", "no", "拒绝须保持独立类型，不能降为普通正文。"},
		{"length", `"content":"A"`, "length", message, "max_output_tokens", "text", "A", "达到上限须保留未完成与已有文本。"},
		{"filter", `"content":"A"`, "content_filter", message, "content_filter", "text", "A", "内容过滤不得转为完成或长度限制。"},
		{"tool", `"content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{\"x\":1}"}}]`, "tool_calls", call, "", "call", tool, "按索引拼接参数，保留唯一调用 ID、名称及 JSON。"},
	} {
		want := facts{"finish": pair.finish, "terminals": "1", "usage": usage, pair.field: pair.value}
		r := resp(pair.item, pair.reason)
		all = append(all, sample{ID: "c-json-" + pair.name, From: "chat", Kind: "json", Body: chat(pair.chatMsg, pair.finish), want: want, note: pair.note}, sample{ID: "r-json-" + pair.name, From: "responses", Kind: "json", Body: r, want: want, note: pair.note})
		cf := []string{chunk(`"role":"assistant"`, "")}
		rf := []string{created}
		if pair.name == "tool" {
			cf = append(cf, chunk(`"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"lookup","arguments":"{\"x\":"}}]`, ""), chunk(`"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]`, ""))
			rf = append(rf, `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc1","call_id":"c1","name":"lookup","arguments":"","status":"in_progress"}}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc1","output_index":0,"delta":"{\"x\":"}`, `{"type":"response.function_call_arguments.delta","item_id":"fc1","output_index":0,"delta":"1}"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc1","output_index":0,"arguments":"{\"x\":1}"}`, `{"type":"response.output_item.done","output_index":0,"item":`+call+`}`)
		} else {
			field, delta := "content", "output_text"
			if pair.field == "refusal" {
				field, delta = "refusal", "refusal"
			}
			cf = append(cf, chunk(`"`+field+`":"`+pair.value+`"`, ""))
			rf = append(rf, `{"type":"response.output_item.added","output_index":0,"item":{"id":"m1","type":"message","role":"assistant","status":"in_progress","content":[]}}`,
				`{"type":"response.`+delta+`.delta","item_id":"m1","output_index":0,"content_index":0,"delta":"`+pair.value+`"}`,
				`{"type":"response.output_item.done","output_index":0,"item":`+pair.item+`}`)
		}
		cf = append(cf, chunk("", pair.finish), tail, "[DONE]")
		rf = append(rf, terminal(r))
		all = append(all, sample{ID: "c-sse-" + pair.name, From: "chat", Kind: "sse", Frames: cf, want: want, note: pair.note + " 单独尾帧提供用量。"}, sample{ID: "r-sse-" + pair.name, From: "responses", Kind: "sse", Frames: rf, want: want, note: pair.note})
	}
	for _, from := range []string{"chat", "responses"} {
		frames := []string{chunk(`"content":"open"`, "")}
		if from == "responses" {
			frames = []string{created, `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"open"}`}
		}
		all = append(all, sample{ID: from[:1] + "-eof", From: from, Kind: "sse", Frames: frames, note: "终态之前 EOF 必须失败，不可合成成功。"})
	}
	return all
}
