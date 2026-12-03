package llm

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"charm.land/fantasy"
)

// The Chat Completions wire format as the free gateway and the hosted exchange speak it
// (openai-compatible.ts): a Fantasy prompt as wire messages, and a reply, streamed or whole,
// folded into one turn. Both providers make their own HTTP calls, because each needs what
// Fantasy's client does not show: response headers, in-stream error events, the exchange's receipt.

// chatMessages is a prompt as Chat Completions messages.
//
// A `tool` message can only carry text there, so images a tool returned travel in one `user`
// message placed after that step's run of tool messages: after the run, not between its members,
// because every tool_call_id must be answered before anything else is said.
func chatMessages(prompt fantasy.Prompt) []map[string]any {
	wire := []map[string]any{}
	names := map[string]string{}
	var images []map[string]any
	flush := func() {
		if len(images) == 0 {
			return
		}
		content := append([]map[string]any{{"type": "text", "text": "Images returned by the tool calls above."}}, images...)
		wire = append(wire, map[string]any{"role": "user", "content": content})
		images = nil
	}
	imageURL := func(mediaType, data string) map[string]any {
		return map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:" + mediaType + ";base64," + data}}
	}
	for _, msg := range prompt {
		if msg.Role != fantasy.MessageRoleTool {
			flush()
		}
		var text []string
		var attached, calls []map[string]any
		for _, part := range msg.Content {
			switch p := part.(type) {
			case fantasy.TextPart:
				text = append(text, p.Text)
			case fantasy.FilePart:
				if strings.HasPrefix(p.MediaType, "image/") {
					attached = append(attached, imageURL(p.MediaType, base64.StdEncoding.EncodeToString(p.Data)))
				}
			case fantasy.ToolCallPart:
				names[p.ToolCallID] = p.ToolName
				input := p.Input
				if !json.Valid([]byte(input)) {
					input = "{}"
				}
				calls = append(calls, map[string]any{"id": p.ToolCallID, "type": "function", "function": map[string]any{"name": p.ToolName, "arguments": input}})
			case fantasy.ToolResultPart:
				result := map[string]any{"role": "tool", "tool_call_id": p.ToolCallID}
				if name := names[p.ToolCallID]; name != "" {
					result["name"] = name
				}
				switch out := p.Output.(type) {
				case fantasy.ToolResultOutputContentText:
					result["content"] = nonEmpty(out.Text)
				case fantasy.ToolResultOutputContentError:
					result["content"] = nonEmpty(out.Error.Error())
				case fantasy.ToolResultOutputContentMedia:
					result["content"] = nonEmpty(out.Text)
					if strings.HasPrefix(out.MediaType, "image/") {
						images = append(images, imageURL(out.MediaType, out.Data))
					}
				default:
					result["content"] = "(no output)"
				}
				wire = append(wire, result)
			}
		}
		joined := strings.Join(text, "\n\n")
		switch msg.Role {
		case fantasy.MessageRoleSystem:
			if strings.TrimSpace(joined) != "" {
				wire = append(wire, map[string]any{"role": "system", "content": joined})
			}
		case fantasy.MessageRoleUser:
			if len(attached) == 0 {
				wire = append(wire, map[string]any{"role": "user", "content": joined})
				continue
			}
			wire = append(wire, map[string]any{"role": "user", "content": append([]map[string]any{{"type": "text", "text": joined}}, attached...)})
		case fantasy.MessageRoleAssistant:
			if len(calls) == 0 {
				wire = append(wire, map[string]any{"role": "assistant", "content": joined})
				continue
			}
			var content any
			if joined != "" {
				content = joined
			}
			wire = append(wire, map[string]any{"role": "assistant", "content": content, "tool_calls": calls})
		}
	}
	flush()
	return wire
}

// chatTools is a call's function tools as Chat Completions tool definitions.
func chatTools(tools []fantasy.Tool) []map[string]any {
	var out []map[string]any
	for _, t := range tools {
		if f, ok := t.(fantasy.FunctionTool); ok {
			out = append(out, map[string]any{"type": "function", "function": map[string]any{"name": f.Name, "description": f.Description, "parameters": f.InputSchema}})
		}
	}
	return out
}

// chatUsage is the usage block of a completion.
type chatUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	PromptDetails    struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionDetails struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	// Cost is what OpenRouter says the request cost; absent from most providers.
	Cost json.RawMessage `json:"cost"`
}

// fantasy is the usage in Fantasy's convention: cache reads apart from the input (the loop adds
// them back).
func (u chatUsage) fantasy() fantasy.Usage {
	return fantasy.Usage{
		InputTokens: max(0, u.PromptTokens-u.PromptDetails.CachedTokens), OutputTokens: u.CompletionTokens, TotalTokens: u.TotalTokens,
		ReasoningTokens: u.CompletionDetails.ReasoningTokens, CacheReadTokens: u.PromptDetails.CachedTokens, CacheCreationTokens: u.PromptDetails.CacheWriteTokens,
	}
}

func (u chatUsage) valid() bool {
	return u.PromptTokens >= 0 && u.CompletionTokens >= 0 && u.TotalTokens >= 0 &&
		u.PromptDetails.CachedTokens >= 0 && u.PromptDetails.CacheWriteTokens >= 0 && u.CompletionDetails.ReasoningTokens >= 0
}

type chatToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatBody struct {
	Content          string         `json:"content"`
	Refusal          string         `json:"refusal"`
	Reasoning        string         `json:"reasoning"`
	ReasoningContent string         `json:"reasoning_content"`
	ToolCalls        []chatToolCall `json:"tool_calls"`
}

// chatChunk is one streamed chunk, or a whole buffered completion (its choices then carry
// `message` instead of `delta`). Every field is absent on some chunk.
type chatChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		FinishReason *string  `json:"finish_reason"`
		Delta        chatBody `json:"delta"`
		Message      chatBody `json:"message"`
	} `json:"choices"`
	Usage *chatUsage      `json:"usage"`
	Error json.RawMessage `json:"error"`
	// Archymedes is present only from the hosted exchange.
	Archymedes struct {
		RoutingReceipt json.RawMessage `json:"routing_receipt"`
	} `json:"archymedes"`
}

// chatCall is one tool call of a turn, with its arguments as the model wrote them.
type chatCall struct{ id, name, args string }

// chatTurn is a reply folded from its chunks.
type chatTurn struct {
	id, model        string
	content, refusal strings.Builder
	finish           *string
	usage            *chatUsage
	receipt          json.RawMessage
	calls            []*chatCall
	byIndex          map[int]*chatCall
}

// add folds one chunk into the turn and hands emit the parts worth showing as they arrive. Tool
// calls come as fragments keyed by index, with the name on the first and the arguments across
// many; providers send `"name": ""` and `"id": null` on the later ones, so an empty value never
// replaces a known one. It reports whether to go on.
func (t *chatTurn) add(chunk chatChunk, emit func(fantasy.StreamPart) bool) bool {
	if chunk.ID != "" {
		t.id = chunk.ID
	}
	if chunk.Model != "" {
		t.model = chunk.Model
	}
	if chunk.Usage != nil {
		t.usage = chunk.Usage
	}
	if len(chunk.Archymedes.RoutingReceipt) > 0 {
		t.receipt = chunk.Archymedes.RoutingReceipt
	}
	if len(chunk.Choices) == 0 {
		return true
	}
	choice := chunk.Choices[0]
	if choice.FinishReason != nil && *choice.FinishReason != "" {
		t.finish = choice.FinishReason
	}
	for _, body := range []chatBody{choice.Delta, choice.Message} {
		t.refusal.WriteString(body.Refusal)
		if reasoning := firstNonBlank(body.Reasoning, body.ReasoningContent); reasoning != "" && !emit(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningDelta, Delta: reasoning}) {
			return false
		}
		if body.Content != "" {
			t.content.WriteString(body.Content)
			if !emit(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, Delta: body.Content}) {
				return false
			}
		}
		for _, fragment := range body.ToolCalls {
			call := t.byIndex[fragment.Index]
			if call == nil {
				call = &chatCall{id: firstNonBlank(fragment.ID, fmt.Sprintf("call_%d", fragment.Index)), name: fragment.Function.Name}
				if t.byIndex == nil {
					t.byIndex = map[int]*chatCall{}
				}
				t.byIndex[fragment.Index] = call
				t.calls = append(t.calls, call)
				if !emit(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputStart, ID: call.id, ToolCallName: call.name}) {
					return false
				}
			} else if call.name == "" {
				call.name = fragment.Function.Name
			}
			if fragment.Function.Arguments != "" {
				call.args += fragment.Function.Arguments
				if !emit(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolInputDelta, ID: call.id, Delta: fragment.Function.Arguments}) {
					return false
				}
			}
		}
	}
	return true
}

// firstNonBlank is the first value that is not empty, as it is (firstNonEmpty trims).
func firstNonBlank(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// finishReason is the wire's finish_reason as Fantasy's. Every provider spells these differently,
// and `length` must never be read as a stop: that hands a half-written answer on as a whole one.
// A reason that is absent is read from the payload (calls mean a tool turn, text a finished one),
// since several gateways drop the final chunk that carries it; ok is false for a word nobody has
// seen and for a turn with no reason and no output.
func (t *chatTurn) finishReason() (reason fantasy.FinishReason, ok bool) {
	switch {
	case t.refusal.Len() > 0:
		return fantasy.FinishReasonContentFilter, true
	case t.finish == nil:
		switch {
		case len(t.calls) > 0:
			return fantasy.FinishReasonToolCalls, true
		case t.content.Len() > 0:
			return fantasy.FinishReasonStop, true
		}
		return fantasy.FinishReasonUnknown, false
	}
	switch *t.finish {
	case "stop", "end_turn":
		// Some gateways report a tool-call turn as a plain stop; the payload decides.
		if len(t.calls) > 0 {
			return fantasy.FinishReasonToolCalls, true
		}
		return fantasy.FinishReasonStop, true
	case "tool_calls", "function_call", "tool_use":
		return fantasy.FinishReasonToolCalls, true
	case "length", "max_tokens", "model_length":
		return fantasy.FinishReasonLength, true
	case "content_filter":
		return fantasy.FinishReasonContentFilter, true
	}
	return fantasy.FinishReasonUnknown, false
}

// finishParts are the parts that end a turn: its tool calls, then the finish with its usage. A
// turn cut off at the output cap or refused carries no calls forward: whatever arrived was being
// written when it stopped, and its arguments are a fragment the model never finished choosing.
func (t *chatTurn) finishParts(reason fantasy.FinishReason, repair func(string) string) []fantasy.StreamPart {
	var parts []fantasy.StreamPart
	if reason != fantasy.FinishReasonLength && reason != fantasy.FinishReasonContentFilter {
		for _, call := range t.calls {
			args := call.args
			if repair != nil {
				args = repair(args)
			}
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			parts = append(parts, fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall, ID: call.id, ToolCallName: call.name, ToolCallInput: args})
		}
	}
	return append(parts, fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: reason, Usage: t.usage.fantasy()})
}

// readChatStream folds a server-sent stream into turn. It returns the error event a gateway ended
// the stream with (nil when there was none), or the read error of a connection that broke; onData
// is told of every event that carried data. A comment line only shows the stream is alive.
func readChatStream(body io.Reader, turn *chatTurn, emit func(fantasy.StreamPart) bool, onData func()) (event json.RawMessage, err error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, ":") {
			if !emit(fantasy.StreamPart{Type: fantasy.StreamPartTypeKeepalive}) {
				return nil, nil
			}
			continue
		}
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return nil, nil
		}
		var chunk chatChunk
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		onData()
		if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
			return chunk.Error, nil
		}
		// A chunk with nothing to show (a role, the usage) is still life on the connection.
		shown := false
		if !turn.add(chunk, func(part fantasy.StreamPart) bool { shown = true; return emit(part) }) {
			return nil, nil
		}
		if !shown && !emit(fantasy.StreamPart{Type: fantasy.StreamPartTypeKeepalive}) {
			return nil, nil
		}
	}
	return nil, scanner.Err()
}
