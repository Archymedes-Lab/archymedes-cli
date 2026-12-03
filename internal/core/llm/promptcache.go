package llm

import (
	"context"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
)

// Prompt caching through OpenRouter.
//
// An agent run resends its whole conversation on every step, so whether the provider caches the
// unchanged prefix decides most of what a run costs. OpenAI, DeepSeek, Grok, Moonshot and Gemini
// 2.5+ cache on their own. Claude does not: through OpenRouter it caches only when the request
// asks, and one top-level `cache_control` field asks for the whole request (OpenRouter places the
// breakpoint at the end and moves it forward each step; see its prompt-caching guide). Without it
// every step of a Claude session on OpenRouter paid full price for the entire conversation.

// wantsCacheControl reports whether a model reached through OpenRouter caches only when asked.
func wantsCacheControl(model string) bool {
	id := strings.ToLower(strings.TrimPrefix(model, "~"))
	return strings.HasPrefix(id, "anthropic/") || strings.Contains(id, "claude")
}

// withPromptCache wraps an OpenRouter model so every call asks for caching when the model needs
// to be asked; any other model is returned as it is.
func withPromptCache(model fantasy.LanguageModel, id string) fantasy.LanguageModel {
	if !wantsCacheControl(id) {
		return model
	}
	return &cachedModel{LanguageModel: model}
}

type cachedModel struct{ fantasy.LanguageModel }

// cacheCall is call with the top-level cache_control field added to the request body, keeping
// whatever options the caller set.
func (m *cachedModel) cacheCall(call fantasy.Call) fantasy.Call {
	name := m.Provider()
	options := &openaicompat.ProviderOptions{}
	if set, ok := call.ProviderOptions[name].(*openaicompat.ProviderOptions); ok && set != nil {
		copied := *set
		options = &copied
	} else if call.ProviderOptions[name] != nil {
		return call // options of a kind this wrapper does not know: leave the call alone
	}
	body := map[string]any{"cache_control": map[string]any{"type": "ephemeral"}}
	for k, v := range options.ExtraBody {
		body[k] = v
	}
	options.ExtraBody = body
	merged := fantasy.ProviderOptions{}
	for k, v := range call.ProviderOptions {
		merged[k] = v
	}
	merged[name] = options
	call.ProviderOptions = merged
	return call
}

func (m *cachedModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	return m.LanguageModel.Stream(ctx, m.cacheCall(call))
}

func (m *cachedModel) Generate(ctx context.Context, call fantasy.Call) (*fantasy.Response, error) {
	return m.LanguageModel.Generate(ctx, m.cacheCall(call))
}
