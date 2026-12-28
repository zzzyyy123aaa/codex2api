package proxy

import (
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Optional IDs may be absent in intermediate deltas. Once an ID has
// been supplied, a different ID cannot complete the same attempt.
func sameProviderID(known *string, v gjson.Result) bool {
	if !v.Exists() {
		return true
	}
	if !providerIdentifier(v) {
		return false
	}
	if *known == "" {
		*known = strings.Clone(v.Str)
	}
	return *known == v.Str
}

func validProviderIndex(v gjson.Result) bool {
	if !v.Exists() {
		return true
	}
	_, err := strconv.ParseUint(v.Raw, 10, 31)
	return err == nil
}

func (r *chatToResponsesReader) rejectProviderChat() {
	r.quota.rejectProjection()
	r.terminal = true
	r.pendingStatus = ""
	r.queue.Write(responseEvent("response.failed", map[string]any{"response": r.response("failed")}))
}

// Only the provider sandbox enables this stricter contract. Its Chat
// capability is limited to one choice and serial function calls. The
// general compatibility bridge can otherwise repair IDs or pick choice 0.
func (r *chatToResponsesReader) validProviderChat(chunk gjson.Result) bool {
	if !chunk.IsObject() || !providerUniqueJSON(chunk, 0) || !sameProviderID(&r.providerChunkID, chunk.Get("id")) || !sameProviderID(&r.providerModel, chunk.Get("model")) {
		return false
	}
	if chunk.Get("type").Str == "error" || chunk.Get("error").Exists() {
		return true
	}
	choices := chunk.Get("choices")
	if !choices.IsArray() {
		return false
	}
	items := choices.Array()
	if len(items) == 0 {
		return chunk.Get("usage").IsObject()
	}
	if len(items) != 1 || r.pendingStatus != "" {
		return false
	}
	choice := items[0]
	if idx := choice.Get("index"); idx.Exists() && idx.Raw != "0" {
		return false
	}
	msg := choice.Get("delta")
	if !msg.Exists() {
		msg = choice.Get("message")
	} else if choice.Get("message").Exists() {
		return false
	}
	if !msg.IsObject() || msg.Get("function_call").Exists() {
		return false
	}
	if role := msg.Get("role"); role.Exists() && role.Str != "assistant" {
		return false
	}
	for _, field := range []struct {
		key string
		n   int
	}{{"content", r.text.Len()}, {"refusal", r.refusal.Len()}, {"reasoning_content", r.reasoning.Len()}} {
		if v := msg.Get(field.key); v.Type != gjson.Null && (v.Type != gjson.String || len(v.Str) > maxUpstreamResponseBodyBytes-field.n) {
			return false
		}
	}
	calls := msg.Get("tool_calls")
	if calls.Type != gjson.Null && (!calls.IsArray() || len(calls.Array()) > 1) {
		return false
	}
	tool := r.lastTool
	if tc := calls.Get("0"); tc.Exists() {
		if idx := tc.Get("index"); idx.Exists() && idx.Raw != "0" {
			return false
		}
		if kind := tc.Get("type"); kind.Exists() && kind.Str != "function" {
			return false
		}
		if !tc.Get("function").IsObject() {
			return false
		}
		if id := tc.Get("id"); id.Exists() && (!providerIdentifier(id) || tool != nil && tool.id != "" && tool.id != id.Str) {
			return false
		}
		if name := tc.Get("function.name"); name.Exists() && (name.Type != gjson.String || tool != nil && tool.itemAdded && name.Str != "" && name.Str != tool.name.String()) {
			return false
		}
		if args := tc.Get("function.arguments"); args.Exists() && (args.Type != gjson.String || tool != nil && len(args.Str) > maxUpstreamResponseBodyBytes-tool.arguments.Len()) {
			return false
		}
	}
	finish := choice.Get("finish_reason")
	if finish.Type == gjson.Null {
		return true
	}
	switch finish.Str {
	case "length", "content_filter":
		return true
	case "stop":
		return tool == nil && !calls.Get("0").Exists()
	case "tool_calls":
		return tool != nil || calls.Get("0").Exists()
	default:
		return false
	}
}

// Collect only fields representable in the downstream Chat message.
// A refusal is not regular output text. Returning success for an unknown
// output item would silently discard it.
type providerParts struct{ text, reasoning, refusal strings.Builder }

func (p *providerParts) read(resp gjson.Result) bool {
	if resp.Get("status").Str == "incomplete" {
		switch resp.Get("incomplete_details.reason").Str {
		case "max_output_tokens", "content_filter":
		default:
			return false
		}
	}
	for _, item := range resp.Get("output").Array() {
		if status := item.Get("status"); status.Exists() && status.Str != "completed" && !(status.Str == "incomplete" && resp.Get("status").Str == "incomplete") {
			return false
		}
		if !p.readItem(item) {
			return false
		}
	}
	return true
}

func (p *providerParts) readItem(item gjson.Result) bool {
	switch item.Get("type").Str {
	case "function_call":
		return item.Get("arguments").Type == gjson.String
	case "message":
		if role := item.Get("role"); role.Exists() && role.Str != "assistant" || !item.Get("content").IsArray() {
			return false
		}
		for _, part := range item.Get("content").Array() {
			switch part.Get("type").Str {
			case "output_text":
				if part.Get("text").Type != gjson.String {
					return false
				}
				p.text.WriteString(part.Get("text").Str)
			case "refusal":
				if part.Get("refusal").Type != gjson.String {
					return false
				}
				p.refusal.WriteString(part.Get("refusal").Str)
			default:
				return false
			}
		}
	case "reasoning":
		for _, key := range []string{"summary", "content"} {
			for _, part := range item.Get(key).Array() {
				if part.Get("text").Type != gjson.String {
					return false
				}
				p.reasoning.WriteString(part.Get("text").Str)
			}
		}
	default:
		return false
	}
	return true
}

// Reconcile terminal-only fields and already emitted deltas before writing
// the success frame. Each attempt owns a translator and its own counters.
type providerChatStream struct {
	*StreamTranslator
	parallel                             bool
	emitted                              providerParts
	done                                 providerParts
	doneBytes                            int
	doneIDs                              map[string]bool
	calls                                []providerCall
	textPart, reasoningPart, refusalPart providerOutputPart
	incompleteItem                       bool
}

// item_id identifies the Responses output item. call_id identifies the
// invocation in the conversation. They may differ and cannot be swapped.
type providerCall struct {
	id, itemID  string
	outputIndex string
	done        bool
}

func (c *providerCall) matches(event gjson.Result) bool {
	for _, key := range []string{"call_id", "item.call_id"} {
		if !sameProviderID(&c.id, event.Get(key)) {
			return false
		}
	}
	for _, key := range []string{"item_id", "item.id"} {
		if !sameProviderID(&c.itemID, event.Get(key)) {
			return false
		}
	}
	if n := event.Get("output_index"); n.Exists() {
		if c.outputIndex != "" && c.outputIndex != n.Raw {
			return false
		}
		c.outputIndex = strings.Clone(n.Raw)
	}
	return true
}

func (p *providerChatStream) refusalChunk(delta string) []byte {
	b := newContentChunk(p.ChunkID, p.Model, p.Created, "")
	b, _ = sjson.DeleteBytes(b, "choices.0.delta.content")
	b, _ = sjson.SetBytes(b, "choices.0.delta.refusal", delta)
	return b
}

// *.done and content_part.done can repeat the same full part, or carry
// the last bytes a delta did not include. Track one open part per kind.
// A second part of the same kind starts after the previous one.
type providerOutputPart struct {
	id, output, index string
	start             int
	closed            bool
}

func (part *providerOutputPart) append(dst *strings.Builder, event, value gjson.Result, done bool) (string, error) {
	if value.Type != gjson.String {
		return "", errProviderStream
	}
	id, output := event.Get("item_id"), event.Get("output_index")
	index := event.Get("content_index")
	if !index.Exists() {
		index = event.Get("summary_index")
	}
	if !validProviderIndex(index) || id.Exists() && !providerIdentifier(id) {
		return "", errProviderStream
	}
	changed := func(prev, next string) bool { return prev != "" && next != "" && prev != next }
	if changed(part.id, id.Str) && output.Exists() && part.output == output.Raw || changed(part.output, output.Raw) && id.Exists() && part.id == id.Str {
		return "", errProviderStream
	}
	if changed(part.id, id.Str) || changed(part.output, output.Raw) || changed(part.index, index.Raw) {
		*part = providerOutputPart{start: dst.Len()}
	}
	if id.Exists() && part.id == "" {
		part.id = strings.Clone(id.Str)
	}
	if output.Exists() && part.output == "" {
		part.output = strings.Clone(output.Raw)
	}
	if index.Exists() && part.index == "" {
		part.index = strings.Clone(index.Raw)
	}
	suffix := value.Str
	if done {
		var ok bool
		suffix, ok = strings.CutPrefix(value.Str, dst.String()[part.start:])
		if !ok {
			return "", errProviderStream
		}
	}
	if part.closed && (!done || suffix != "") || len(suffix) > maxUpstreamResponseBodyBytes-dst.Len() {
		return "", errProviderStream
	}
	part.closed = done
	dst.WriteString(suffix)
	return suffix, nil
}

func (p *providerChatStream) content(root gjson.Result, kind string, value gjson.Result, done bool) ([][]byte, error) {
	var part *providerOutputPart
	var dst *strings.Builder
	switch kind {
	case "output_text":
		part, dst = &p.textPart, &p.emitted.text
	case "summary_text", "reasoning_text":
		part, dst = &p.reasoningPart, &p.emitted.reasoning
	case "refusal":
		part, dst = &p.refusalPart, &p.emitted.refusal
	default:
		return nil, errProviderStream
	}
	delta, err := part.append(dst, root, value, done)
	if err != nil || delta == "" {
		return nil, err
	}
	switch kind {
	case "output_text":
		return [][]byte{newContentChunk(p.ChunkID, p.Model, p.Created, delta)}, nil
	case "refusal":
		return [][]byte{p.refusalChunk(delta)}, nil
	default:
		return [][]byte{newReasoningChunk(p.ChunkID, p.Model, p.Created, delta)}, nil
	}
}

func (p *providerChatStream) terminalFields(resp gjson.Result) ([][]byte, error) {
	var final providerParts
	if !final.read(resp) || p.incompleteItem && resp.Get("status").Str != "incomplete" {
		return nil, errProviderStream
	}
	var extra [][]byte
	for _, part := range []struct {
		seen, done, full string
		render           func(string) []byte
	}{
		{p.emitted.text.String(), p.done.text.String(), final.text.String(), func(v string) []byte { return newContentChunk(p.ChunkID, p.Model, p.Created, v) }},
		{p.emitted.reasoning.String(), p.done.reasoning.String(), final.reasoning.String(), func(v string) []byte { return newReasoningChunk(p.ChunkID, p.Model, p.Created, v) }},
		{p.emitted.refusal.String(), p.done.refusal.String(), final.refusal.String(), p.refusalChunk},
	} {
		// Some upstreams omit output from the terminal snapshot. Preserve
		// item.done content, but never duplicate already emitted deltas.
		if part.full == "" {
			part.full = part.done
		}
		if part.done != "" && !strings.HasPrefix(part.full, part.done) {
			return nil, errProviderStream
		}
		if part.full == "" {
			continue
		}
		suffix, ok := strings.CutPrefix(part.full, part.seen)
		if !ok {
			return nil, errProviderStream
		}
		if suffix != "" {
			extra = append(extra, part.render(suffix))
		}
	}
	count := 0
	for output, item := range resp.Get("output").Array() {
		if item.Get("type").Str != "function_call" {
			continue
		}
		id, name, args := item.Get("call_id").Str, item.Get("name").Str, item.Get("arguments").Str
		if count > 0 && !p.parallel {
			return nil, errProviderStream
		}
		if count < len(p.calls) {
			call := &p.calls[count]
			if call.id != id || !sameProviderID(&call.itemID, item.Get("id")) || call.outputIndex != "" && call.outputIndex != strconv.Itoa(output) || p.toolCallNames[count] != name || !strings.HasPrefix(args, p.toolCallArguments[count]) {
				return nil, errProviderStream
			}
			args = args[len(p.toolCallArguments[count]):]
			if args != "" && p.toolCallFinalized[count] {
				return nil, errProviderStream
			}
			p.toolCallArguments[count] = item.Get("arguments").Str
		} else {
			extra = append(extra, newToolCallAnnouncementChunk(p.ChunkID, p.Model, p.Created, count, id, name))
			p.HasToolCalls = true
		}
		if args != "" {
			extra = append(extra, newToolCallDeltaChunk(p.ChunkID, p.Model, p.Created, count, args))
		}
		count++
	}
	if count < len(p.calls) {
		if count != 0 || len(resp.Get("output").Array()) != 0 {
			return nil, errProviderStream
		}
		if resp.Get("status").Str == "completed" {
			for i := range p.calls {
				if !p.toolCallFinalized[i] || !validProviderArgs(p.toolCallArguments[i]) {
					return nil, errProviderStream
				}
			}
		}
	}
	return extra, nil
}

func (p *providerChatStream) translate(root gjson.Result) ([][]byte, error) {
	var chunks [][]byte
	kind := root.Get("type").Str
	if !validProviderIndex(root.Get("output_index")) {
		return nil, errProviderStream
	}
	switch kind {
	case "response.output_text.delta", "response.output_text.done", "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done", "response.reasoning_text.delta", "response.reasoning_text.done", "response.refusal.delta", "response.refusal.done":
		name, suffix, _ := strings.Cut(strings.TrimPrefix(kind, "response."), ".")
		if name == "reasoning_summary_text" {
			name = "summary_text"
		}
		field := "delta"
		if suffix == "done" {
			field = "text"
			if name == "refusal" {
				field = name
			}
		}
		return p.content(root, name, root.Get(field), suffix == "done")
	case "response.content_part.done", "response.reasoning_summary_part.done":
		name := root.Get("part.type").Str
		value := root.Get("part.text")
		if name == "refusal" {
			value = root.Get("part.refusal")
		}
		return p.content(root, name, value, true)
	case "response.output_item.added":
		switch root.Get("item.type").Str {
		case "function_call", "reasoning", "message":
		default:
			return nil, errProviderStream
		}
		if root.Get("item.type").Str == "function_call" {
			if len(p.calls) > 0 && !p.parallel {
				return nil, errProviderStream
			}
			if output := root.Get("output_index"); output.Exists() {
				if _, duplicate := p.toolCallOutputIndexes[int(output.Int())]; duplicate {
					return nil, errProviderStream
				}
			}
			id := root.Get("item.call_id")
			if !providerIdentifier(id) || !providerIdentifier(root.Get("item.name")) {
				return nil, errProviderStream
			}
			for _, key := range []string{id.Str, root.Get("item.id").Str} {
				if _, exists := p.toolCallMap[key]; exists {
					return nil, errProviderStream
				}
			}
			call := providerCall{}
			if !call.matches(root) {
				return nil, errProviderStream
			}
			if args := root.Get("item.arguments"); args.Exists() && (args.Type != gjson.String || args.Str != "") {
				return nil, errProviderStream
			}
			p.calls = append(p.calls, call)
		}
	case "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.output_item.done":
		if kind == "response.output_item.done" {
			if status := root.Get("item.status"); status.Exists() {
				switch status.Str {
				case "incomplete":
					p.incompleteItem = true
				case "completed":
				default:
					return nil, errProviderStream
				}
			}
		}
		if kind == "response.output_item.done" && root.Get("item.type").Str != "function_call" {
			item := root.Get("item")
			if len(item.Raw) > maxUpstreamResponseBodyBytes-p.doneBytes {
				return nil, errProviderStream
			}
			if id := item.Get("id").Str; id != "" {
				if p.doneIDs == nil {
					p.doneIDs = make(map[string]bool)
				}
				if p.doneIDs[id] {
					return nil, errProviderStream
				}
				p.doneIDs[strings.Clone(id)] = true
			}
			p.doneBytes += len(item.Raw)
			if !p.done.readItem(item) {
				return nil, errProviderStream
			}
			break
		}
		idx, ok := p.toolCallIndex(root)
		if !ok || idx >= len(p.calls) || p.calls[idx].done || !p.calls[idx].matches(root) {
			return nil, errProviderStream
		}
		if id := p.calls[idx].itemID; id != "" {
			if n, found := p.toolCallMap[id]; found && n != idx {
				return nil, errProviderStream
			}
			p.toolCallMap[id] = idx
		}
		if name := root.Get("item.name"); name.Exists() && name.Str != p.toolCallNames[idx] {
			return nil, errProviderStream
		}
		if output := root.Get("output_index"); output.Exists() {
			if assigned, found := p.toolCallOutputIndexes[int(output.Int())]; found && assigned != idx {
				return nil, errProviderStream
			}
			p.toolCallOutputIndexes[int(output.Int())] = idx
		}
		if kind == "response.function_call_arguments.delta" {
			delta := root.Get("delta")
			if delta.Type != gjson.String || len(delta.Str) > maxUpstreamResponseBodyBytes-len(p.toolCallArguments[idx]) {
				return nil, errProviderStream
			}
		} else {
			args := root.Get("arguments")
			if kind == "response.output_item.done" {
				p.calls[idx].done = true
				args = root.Get("item.arguments")
				if root.Get("item.status").Str == "incomplete" {
					// A truncated argument is evidence of partial output only.
					// It must never be finalized as an executable call.
					suffix, ok := strings.CutPrefix(args.Str, p.toolCallArguments[idx])
					if args.Type != gjson.String || !ok || p.toolCallFinalized[idx] {
						return nil, errProviderStream
					}
					p.toolCallArguments[idx] = args.Str
					if suffix == "" {
						return nil, nil
					}
					return [][]byte{newToolCallDeltaChunk(p.ChunkID, p.Model, p.Created, idx, suffix)}, nil
				}
			}
			if args.Exists() && (args.Type != gjson.String || !validProviderArgs(args.Str)) {
				return nil, errProviderStream
			}
			if !args.Exists() && !validProviderArgs(p.toolCallArguments[idx]) {
				return nil, errProviderStream
			}
		}
	case "response.completed", "response.incomplete":
		var err error
		chunks, err = p.terminalFields(root.Get("response"))
		if err != nil {
			return nil, err
		}
	default:
		if strings.HasSuffix(kind, ".delta") || root.Get("delta").Exists() {
			return nil, errProviderStream
		}
	}
	chunk := p.TranslateParsedResult(root)
	if chunk.Failed {
		return nil, errProviderStream
	}
	if len(chunk.Chunk) > 0 {
		chunks = append(chunks, chunk.Chunk)
	}
	return chunks, nil
}
