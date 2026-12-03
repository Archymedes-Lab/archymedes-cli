package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"charm.land/fantasy"
)

// requestBodyFor opens model on OpenRouter against a stub and returns the body one call sent.
func requestBodyFor(t *testing.T, model string) map[string]any {
	t.Helper()
	var seen map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &seen)
		w.Header().Set("content-type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	env := Env{"OPENROUTER_API_KEY": "k", "OPENROUTER_BASE_URL": server.URL}
	sel, err := Resolve(env, "openrouter", model)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := OpenModel(context.Background(), sel, env, model)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := opened.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	for range stream {
	}
	if seen == nil {
		t.Fatal("the stub saw no request")
	}
	return seen
}

func TestClaudeThroughOpenRouterAsksForPromptCaching(t *testing.T) {
	for _, model := range []string{"anthropic/claude-sonnet-5", "~anthropic/claude-sonnet-latest"} {
		body := requestBodyFor(t, model)
		control, _ := body["cache_control"].(map[string]any)
		if control["type"] != "ephemeral" {
			t.Fatalf("%s: the request must carry a top-level cache_control, got %v", model, body["cache_control"])
		}
		if body["model"] != model || body["messages"] == nil {
			t.Fatalf("%s: the rest of the request must be untouched: %v", model, body)
		}
	}
}

func TestModelsThatCacheOnTheirOwnAreSentNothingExtra(t *testing.T) {
	for _, model := range []string{"openai/gpt-5.6", "deepseek/deepseek-chat", "openrouter/auto", "meta-llama/llama-3.3-70b-instruct:free"} {
		if body := requestBodyFor(t, model); body["cache_control"] != nil {
			t.Fatalf("%s: no cache_control expected, got %v", model, body["cache_control"])
		}
	}
}
