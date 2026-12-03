package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"charm.land/fantasy"
)

const toolStream = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":12,"cache_read_input_tokens":100,"cache_creation_input_tokens":0,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Reading "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"it."}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: ping
data: {"type":"ping"}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"a.go\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":30}}

event: message_stop
data: {"type":"message_stop"}

`

func serve(t *testing.T, status int, body string, seen *map[string]any) *anthropicModel {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "key" || r.Header.Get("anthropic-version") != anthropicVersion || r.URL.Path != "/v1/messages" {
			w.WriteHeader(400)
			return
		}
		if seen != nil {
			data, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(data, seen)
		}
		w.Header().Set("retry-after", "2")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return newAnthropic("key", srv.URL, "claude-test")
}

func collect(t *testing.T, stream fantasy.StreamResponse) []fantasy.StreamPart {
	t.Helper()
	var parts []fantasy.StreamPart
	for p := range stream {
		parts = append(parts, p)
	}
	return parts
}

func TestAnthropicStreamYieldsTextToolCallAndUsage(t *testing.T) {
	m := serve(t, 200, toolStream, nil)
	stream, err := m.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	var call, finish fantasy.StreamPart
	for _, p := range collect(t, stream) {
		switch p.Type {
		case fantasy.StreamPartTypeTextDelta:
			text += p.Delta
		case fantasy.StreamPartTypeToolCall:
			call = p
		case fantasy.StreamPartTypeFinish:
			finish = p
		case fantasy.StreamPartTypeError:
			t.Fatal(p.Error)
		}
	}
	if text != "Reading it." || call.ID != "toolu_1" || call.ToolCallName != "read_file" || call.ToolCallInput != `{"path":"a.go"}` {
		t.Fatalf("text %q, call %+v", text, call)
	}
	// Fantasy's convention, as its own providers report it: cache reads apart from InputTokens.
	if finish.FinishReason != fantasy.FinishReasonToolCalls || finish.Usage.InputTokens != 12 || finish.Usage.CacheReadTokens != 100 || finish.Usage.OutputTokens != 30 {
		t.Fatalf("finish = %+v", finish)
	}
}

func TestAnthropicRequestShapeAlternatesRolesAndPlacesCacheBreakpoints(t *testing.T) {
	var seen map[string]any
	m := serve(t, 200, toolStream, &seen)
	max := int64(1000)
	prompt := fantasy.Prompt{
		fantasy.NewSystemMessage("be good"),
		fantasy.NewUserMessage("read a.go"),
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: ""}, fantasy.ToolCallPart{ToolCallID: "t1", ToolName: "read_file", Input: `{"path":"a.go"}`}}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: "t1", Output: fantasy.ToolResultOutputContentError{Error: errors.New("missing")}}}},
		fantasy.NewUserMessage("also b.go"),
	}
	stream, err := m.Stream(context.Background(), fantasy.Call{Prompt: prompt, MaxOutputTokens: &max, Tools: []fantasy.Tool{fantasy.FunctionTool{Name: "read_file", InputSchema: map[string]any{"type": "object"}}}})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, stream)
	messages := seen["messages"].([]any)
	if len(messages) != 3 {
		t.Fatalf("roles must alternate; got %d messages: %v", len(messages), messages)
	}
	last := messages[2].(map[string]any)
	blocks := last["content"].([]any)
	if last["role"] != "user" || blocks[0].(map[string]any)["type"] != "tool_result" || blocks[0].(map[string]any)["is_error"] != true || blocks[1].(map[string]any)["text"] != "also b.go" {
		t.Fatalf("tool result and the next words should share the user turn: %v", last)
	}
	assistant := messages[1].(map[string]any)["content"].([]any)
	if len(assistant) != 1 || assistant[0].(map[string]any)["cache_control"] != nil {
		t.Fatalf("the empty text block must be dropped, and the assistant message carries no breakpoint: %v", assistant)
	}
	// The last message is cached (the next step reads it), and so is the one two back, where the
	// previous request wrote; never a block in the middle of a message.
	first := messages[0].(map[string]any)["content"].([]any)
	if blocks[1].(map[string]any)["cache_control"] == nil || blocks[0].(map[string]any)["cache_control"] != nil || first[len(first)-1].(map[string]any)["cache_control"] == nil {
		t.Fatalf("breakpoints belong on the last block of the last message and of the one two back: %v", messages)
	}
	system := seen["system"].([]any)[0].(map[string]any)
	tools := seen["tools"].([]any)
	if system["text"] != "be good" || system["cache_control"] == nil || tools[0].(map[string]any)["cache_control"] == nil || seen["max_tokens"] != 1000.0 || seen["stream"] != true {
		t.Fatalf("request = %v", seen)
	}
}

func TestAnthropicErrorsAreProviderErrorsTheLoopCanJudge(t *testing.T) {
	m := serve(t, 429, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, nil)
	_, err := m.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	var pe *fantasy.ProviderError
	if !errors.As(err, &pe) || pe.StatusCode != 429 || !pe.IsRetryable() || pe.Message != "slow down" || pe.ResponseHeaders["retry-after"] != "2" {
		t.Fatalf("err = %#v", err)
	}
	m = serve(t, 400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 250000 tokens > 200000 maximum"}}`, nil)
	_, err = m.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	if !errors.As(err, &pe) || !pe.ContextTooLargeErr || pe.IsRetryable() {
		t.Fatalf("err = %#v", err)
	}
}

func TestAnthropicStreamThatEndsEarlyIsAnError(t *testing.T) {
	cut := toolStream[:strings.Index(toolStream, "event: message_delta")]
	m := serve(t, 200, cut, nil)
	stream, _ := m.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	parts := collect(t, stream)
	if last := parts[len(parts)-1]; last.Type != fantasy.StreamPartTypeError {
		t.Fatalf("last part = %+v", last)
	}
	m = serve(t, 200, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n", nil)
	stream, _ = m.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	parts = collect(t, stream)
	var pe *fantasy.ProviderError
	if !errors.As(parts[0].Error, &pe) || !pe.IsRetryable() {
		t.Fatalf("an overloaded stream should be retryable: %+v", parts)
	}
}

func TestPingsAndCommentsAreLife(t *testing.T) {
	body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n: keepalive\n\nevent: ping\ndata: {\"type\":\"ping\"}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	m := serve(t, 200, body, nil)
	stream, _ := m.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	alive := 0
	for _, p := range collect(t, stream) {
		if p.Type == fantasy.StreamPartTypeKeepalive {
			alive++
		}
	}
	if alive != 4 { // message_start, the comment, the ping, message_delta
		t.Fatalf("keepalives = %d", alive)
	}
}

func TestAnImageTravelsAsAnImageBlock(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	m := newAnthropic("k", srv.URL, "claude-x")
	stream, err := m.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("look", fantasy.FilePart{Data: []byte("png"), MediaType: "image/png"}, fantasy.FilePart{Data: []byte("pdf"), MediaType: "application/pdf"})}})
	if err != nil {
		t.Fatal(err)
	}
	for range stream {
	}
	content := body["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 3 || content[1].(map[string]any)["type"] != "image" || content[2].(map[string]any)["type"] != "document" {
		t.Fatalf("content %v", content)
	}
	src := content[1].(map[string]any)["source"].(map[string]any)
	if src["media_type"] != "image/png" || src["data"] != "cG5n" {
		t.Fatalf("source %v", src)
	}
}

// breakpointEnds lists, for a request body, how many message blocks precede and include each
// message-level cache breakpoint: the length of the cached prefix each one names.
func breakpointEnds(body map[string]any) (ends []int, last int) {
	count := 0
	for _, m := range body["messages"].([]map[string]any) {
		for _, b := range m["content"].([]map[string]any) {
			count++
			if b["cache_control"] != nil {
				ends = append(ends, count)
			}
		}
	}
	return ends, count
}

// Invariants of the rolling breakpoints over a growing tool loop, for steps of 1 to 16 calls:
// every request caches all of what it sends; each request names exactly the prefix the previous
// one wrote (an exact hit, however many blocks a step added); and with system and tools the
// request never carries more than the four breakpoints the API accepts.
func TestAnthropicBreakpointsReadWhatThePreviousRequestWrote(t *testing.T) {
	tools := []fantasy.Tool{fantasy.FunctionTool{Name: "read_file", InputSchema: map[string]any{"type": "object"}}}
	for _, callsPerStep := range []int{1, 3, 16} {
		prompt := fantasy.Prompt{fantasy.NewSystemMessage("be good"), fantasy.NewUserMessage("go")}
		wrote := 0
		for step := 0; step < 6; step++ {
			body := anthropicRequest(fantasy.Call{Prompt: prompt, Tools: tools}, "m")
			ends, total := breakpointEnds(body)
			if len(ends) == 0 || ends[len(ends)-1] != total {
				t.Fatalf("%d calls, step %d: the last block sent must be a breakpoint (ends %v of %d)", callsPerStep, step, ends, total)
			}
			if len(ends) > 2 {
				t.Fatalf("%d calls, step %d: %d message breakpoints; with system and tools that is over the API's four", callsPerStep, step, len(ends))
			}
			if wrote > 0 && ends[0] != wrote {
				t.Fatalf("%d calls, step %d: the previous request wrote a prefix of %d blocks, this one reads %v", callsPerStep, step, wrote, ends)
			}
			wrote = total
			var calls, results []fantasy.MessagePart
			for c := 0; c < callsPerStep; c++ {
				id := fmt.Sprintf("t%d_%d", step, c)
				calls = append(calls, fantasy.ToolCallPart{ToolCallID: id, ToolName: "read_file", Input: `{}`})
				results = append(results, fantasy.ToolResultPart{ToolCallID: id, Output: fantasy.ToolResultOutputContentText{Text: "x"}})
			}
			prompt = append(prompt, fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: calls}, fantasy.Message{Role: fantasy.MessageRoleTool, Content: results})
		}
	}
}
